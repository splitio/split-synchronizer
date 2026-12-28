package proxy

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/admin"
	adminCommon "github.com/splitio/split-synchronizer/v5/splitio/admin/common"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type exportGuardSnapshotter struct {
	calls int
}

func (s *exportGuardSnapshotter) GetRawSnapshot() ([]byte, error) {
	s.calls++
	return []byte("payload"), nil
}

func TestOnlineSnapshotExportGuardWiredThroughAdminOptions(t *testing.T) {
	splits := &storage.ProxySplitStorageImpl{}
	rbs := &storage.ProxyRuleBasedSegmentsStorageImpl{}
	segments := &storage.ProxySegmentStorageImpl{}
	snapshotter := &exportGuardSnapshotter{}
	splits.CapServedTill(10)

	server, err := admin.NewServer(&admin.Options{
		Logger:      logging.NewLogger(nil),
		Snapshotter: snapshotter,
		Storages: adminCommon.Storages{
			SplitStorage:   splits,
			SegmentStorage: segments,
		},
		SnapshotExportGuard: onlineSnapshotExportGuard(splits, rbs, segments),
	})
	require.NoError(t, err)

	request := httptest.NewRequest(http.MethodGet, "/admin/snapshot", nil)
	refused := httptest.NewRecorder()
	server.Handler().ServeHTTP(refused, request)
	assert.Equal(t, http.StatusServiceUnavailable, refused.Code)
	assert.JSONEq(t, `{"error":"snapshot export is temporarily unavailable"}`, refused.Body.String())
	assert.Zero(t, snapshotter.calls)

	splits.LiftServedTillCap()
	allowed := httptest.NewRecorder()
	server.Handler().ServeHTTP(allowed, request)
	assert.Equal(t, http.StatusOK, allowed.Code)
	assert.Equal(t, 1, snapshotter.calls)
}

func TestWarmBootRefusesExportUntilFirstSync(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}

	retryInFlight := make(chan struct{})
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	var splitRequests atomic.Int32
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasSuffix(r.URL.Path, "/splitChanges") {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		switch splitRequests.Add(1) {
		case 1:
			w.WriteHeader(http.StatusInternalServerError)
			return
		case 2:
			close(retryInFlight)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		since := r.URL.Query().Get("since")
		_, _ = fmt.Fprintf(w, `{"splits":[],"since":%s,"till":%s}`, since, since)
	}))
	defer cloud.Close()
	defer releaseOnce()

	cfg := startTestConfig(t, cloud.URL, startTestPrefix(t))
	startSeedRedisFlags(t, cfg)

	logger := &startTestLogger{}
	done := make(chan error, 1)
	go func() { done <- Start(logger, cfg) }()

	select {
	case <-retryInFlight:
	case err := <-done:
		t.Fatalf("Start returned before the retry splitChanges request: %v\nlogs:\n%s", err, logger.dump())
	case <-time.After(60 * time.Second):
		t.Fatalf("the retry splitChanges request never reached the cloud\nlogs:\n%s", logger.dump())
	}

	base := fmt.Sprintf("http://127.0.0.1:%d", cfg.Admin.Port)
	bootReportWaitAdmin(t, base)
	status, observability := bootReportGetJSON(t, base+"/admin/observability")
	require.Equal(t, http.StatusOK, status)
	report := bootReportField(t, observability, "bootReport")
	require.Equal(t, "redis", report["source"], "observability bootReport.source")
	require.Equal(t, false, report["initialSyncComplete"], "observability bootReport.initialSyncComplete")

	client := &http.Client{Timeout: time.Second}
	snapshotURL := base + "/admin/snapshot"
	getSnapshot := func() (int, string, error) {
		resp, err := client.Get(snapshotURL)
		if err != nil {
			return 0, "", err
		}
		body, readErr := io.ReadAll(resp.Body)
		closeErr := resp.Body.Close()
		if err := errors.Join(readErr, closeErr); err != nil {
			return 0, "", err
		}
		return resp.StatusCode, string(body), nil
	}

	const guardBody = `{"error":"snapshot export is temporarily unavailable"}`
	require.Eventually(t, func() bool {
		status, body, err := getSnapshot()
		return err == nil &&
			status == http.StatusServiceUnavailable &&
			strings.TrimSpace(body) == guardBody
	}, 20*time.Second, 50*time.Millisecond, "the real admin route did not return the exact snapshot guard response during the first sync")

	releaseOnce()
	waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)

	require.Eventually(t, func() bool {
		status, body, err := getSnapshot()
		return err == nil && status == http.StatusOK && body != ""
	}, 20*time.Second, 50*time.Millisecond, "the real admin route did not return a non-empty snapshot after the first sync")
}
