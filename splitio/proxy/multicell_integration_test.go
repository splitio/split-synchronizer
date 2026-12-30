package proxy

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/splitio/go-split-commons/v10/dtos"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/tasks"
	"github.com/stretchr/testify/require"
)

func TestTwoCellsIdenticalNamesAndCursorsHaveZeroCrossCellEffects(t *testing.T) {
	originalAdmission := newFetchAdmission
	admissionCalls := 0
	var sharedAdmission fetchAdmissionStarter
	newFetchAdmission = func(resources pconf.ResourceConfig) (fetchAdmissionStarter, error) {
		admissionCalls++
		admission, err := originalAdmission(resources)
		sharedAdmission = admission
		return admission, err
	}
	t.Cleanup(func() { newFetchAdmission = originalAdmission })

	cfg, advancedByCell, _ := newRefreshConfig(t)
	cfg.MultiEnvironment.Credentials = append(cfg.MultiEnvironment.Credentials,
		pconf.CredentialBinding{Credential: "cell-b-sdk", CellReference: "cell-b", Scopes: []string{pconf.ScopeSDK}},
	)
	require.NoError(t, pconf.ValidateMultiEnvironment(cfg))
	runtime := newRefreshRuntimeFrom(t, cfg, advancedByCell)
	require.Equal(t, 1, admissionCalls, "all cells must share one admission constructed through the startup seam")
	for _, cell := range runtime.cells {
		require.Same(t, sharedAdmission, cell.fetchAdmission)
	}
	for _, reference := range runtime.order {
		require.NoError(t, runtime.refreshCell(context.Background(), reference))
	}

	options := makeOpts()
	options.ImpressionListener = nil
	mount := mountCellProxy(t, options, runtime)
	for _, test := range []struct {
		path     string
		contains string
	}{
		{path: "/api/splitChanges?since=-1", contains: "startFlag"},
		{path: "/api/memberships/alice", contains: "startSeg"},
		{path: "/api/segmentChanges/startSeg?since=-1", contains: "alice"},
	} {
		var want string
		for _, credential := range []string{"refresh-secret-sdk-credential", "cell-b-sdk"} {
			for attempt := 0; attempt < 4; attempt++ {
				request := httptest.NewRequest(http.MethodGet, test.path, nil)
				request.Header.Set("Authorization", "Bearer "+credential)
				request.Header.Set("Accept-Encoding", "gzip")
				response := httptest.NewRecorder()
				mount.handler.ServeHTTP(response, request)
				require.Equal(t, http.StatusOK, response.Code, response.Body.String())
				require.Equal(t, "gzip", response.Header().Get("Content-Encoding"))
				reader, err := gzip.NewReader(response.Body)
				require.NoError(t, err)
				decoded, err := io.ReadAll(reader)
				require.NoError(t, err)
				require.NoError(t, reader.Close())
				require.Contains(t, string(decoded), test.contains)
				if want == "" {
					want = string(decoded)
				} else {
					require.Equal(t, want, string(decoded), "identical cell inputs must not change response bytes")
				}
			}
		}
	}

	snapshotA := servingGeneration(t, runtime, "cell-a")
	snapshotB := servingGeneration(t, runtime, "cell-b")
	require.Equal(t, snapshotA.Cursors, snapshotB.Cursors)
	for _, store := range []string{"flags", "segments", "ruleBasedSegments", "largeSegments"} {
		require.NotSame(t, snapshotA.Stores[store], snapshotB.Stores[store], "shared store class %s", store)
	}
	pinA, err := runtime.cells["cell-a"].generations.Pin()
	require.NoError(t, err)
	pinB, err := runtime.cells["cell-b"].generations.Pin()
	require.NoError(t, err)
	require.NotSame(t, pinA.Responses(), pinB.Responses())
	require.NoError(t, pinA.Release())
	_, err = pinB.Snapshot()
	require.NoError(t, err, "releasing cell-a must not affect a cell-b pin")
	require.NoError(t, pinB.Release())

	delivered := map[string]chan tasks.AttributedPayload{"cell-a": make(chan tasks.AttributedPayload, 1), "cell-b": make(chan tasks.AttributedPayload, 1)}
	queue, err := tasks.NewAttributedQueue(context.Background(), tasks.AttributedQueueConfig{
		Limits: tasks.AttributedQueueLimits{Items: 4, Bytes: 1024},
		Recorders: map[string]tasks.AttributedRecorder{
			"cell-a": tasks.AttributedRecorderFunc(func(_ context.Context, payload tasks.AttributedPayload) error {
				delivered["cell-a"] <- payload
				return nil
			}),
			"cell-b": tasks.AttributedRecorderFunc(func(_ context.Context, payload tasks.AttributedPayload) error {
				delivered["cell-b"] <- payload
				return nil
			}),
		},
	})
	require.NoError(t, err)
	queue.Start()
	drained := false
	t.Cleanup(func() {
		if !drained {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			require.NoError(t, queue.Drain(ctx))
		}
	})
	for _, reference := range runtime.order {
		payload, err := tasks.NewAttributedPayload(reference, tasks.AttributedEvents, "/api/events/bulk", dtos.Metadata{}, []byte(`[{"key":"alice"}]`), nil)
		require.NoError(t, err)
		require.NoError(t, queue.Stage(context.Background(), payload))
	}
	for _, reference := range runtime.order {
		select {
		case payload := <-delivered[reference]:
			require.Equal(t, reference, payload.Cell())
			require.Equal(t, `[{"key":"alice"}]`, string(payload.Body()))
		case <-time.After(time.Second):
			t.Fatalf("cell %s queue did not deliver", reference)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	require.NoError(t, queue.Drain(ctx))
	cancel()
	drained = true
	for _, reference := range runtime.order {
		require.Equal(t, tasks.AttributedAccounting{}, queue.Accounting(reference))
	}

	beforeA, beforeAOK := runtime.metrics.Snapshot("cell-a")
	beforeB, beforeBOK := runtime.metrics.Snapshot("cell-b")
	t.Logf("before cell-a-only refresh: cell-a=%+v (ok=%t), cell-b=%+v (ok=%t)", beforeA, beforeAOK, beforeB, beforeBOK)
	require.NoError(t, runtime.refreshCell(context.Background(), "cell-a"))
	afterA, afterAOK := runtime.metrics.Snapshot("cell-a")
	afterB, afterBOK := runtime.metrics.Snapshot("cell-b")
	t.Logf("after cell-a-only refresh: cell-a=%+v (ok=%t), cell-b=%+v (ok=%t)", afterA, afterAOK, afterB, afterBOK)
	require.Equal(t, beforeA.Refresh.Succeeded+1, afterA.Refresh.Succeeded, "cell-a refresh must record exactly one real success")
	require.Equal(t, beforeB, afterB, "cell-a refresh must leave every cell-b metric unchanged")
	require.True(t, beforeAOK && beforeBOK && afterAOK && afterBOK, "runtime metrics must contain both actual cells")

	healths := runtime.Health()
	require.Len(t, healths, 2)
	for _, health := range healths {
		require.True(t, health.Ready)
		require.NotContains(t, fmt.Sprintf("%+v", health), cfg.MultiEnvironment.Cells[0].UpstreamAPIKey)
		require.NotContains(t, fmt.Sprintf("%+v", health), cfg.MultiEnvironment.Cells[1].UpstreamAPIKey)
	}
	require.NoError(t, runtime.cells["cell-a"].generations.Close())
	_, err = runtime.cells["cell-a"].generations.Pin()
	require.ErrorIs(t, err, ErrGenerationClosed)
	pinB, err = runtime.cells["cell-b"].generations.Pin()
	require.NoError(t, err, "closing cell-a must not close cell-b")
	require.NoError(t, pinB.Release())
	require.True(t, cellHealth(t, runtime, "cell-b").Ready)
}
