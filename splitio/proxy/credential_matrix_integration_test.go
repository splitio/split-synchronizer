package proxy

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/service/api/specs"
	"github.com/splitio/split-synchronizer/v5/splitio/common/impressionlistener"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/caching"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/controllers"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/controllers/middleware"
	pstorageMocks "github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/mocks"
	"github.com/stretchr/testify/require"
)

type countingGenerationSource struct {
	delegate *cellGenerationSource
	calls    *atomic.Int32
}

func (s *countingGenerationSource) Pin(ctx context.Context) (controllers.GenerationPin, error) {
	s.calls.Add(1)
	return s.delegate.Pin(ctx)
}

type cellProxyMount struct {
	handler   http.Handler
	pins      map[string]*atomic.Int32
	resolves  map[string]*atomic.Int32
	coalescer *caching.Coalescer
}

type countingRecordingTask struct {
	calls atomic.Int32
}

type countingImpressionListener struct {
	calls *atomic.Int32
}

func (l *countingImpressionListener) Submit([]impressionlistener.ImpressionsForListener, *dtos.Metadata) error {
	l.calls.Add(1)
	return nil
}
func (l *countingImpressionListener) Start() error    { return nil }
func (l *countingImpressionListener) Stop(bool) error { return nil }

func (t *countingRecordingTask) Stage(any) error {
	t.calls.Add(1)
	return nil
}
func (t *countingRecordingTask) Start()          {}
func (t *countingRecordingTask) Stop(bool) error { return nil }
func (t *countingRecordingTask) IsRunning() bool { return false }

func mountCellProxy(t *testing.T, options *Options, runtime *MultiEnvironmentRuntime) cellProxyMount {
	t.Helper()
	pins := map[string]*atomic.Int32{}
	resolves := map[string]*atomic.Int32{}
	for _, reference := range runtime.order {
		resolves[reference] = &atomic.Int32{}
	}
	resolver := middleware.NewRequestResolver(runtime.credentials, func(reference string) (any, bool) {
		cell, ok := runtime.cells[reference]
		if !ok {
			return nil, false
		}
		resolves[reference].Add(1)
		counter := pins[reference]
		if counter == nil {
			counter = &atomic.Int32{}
			pins[reference] = counter
		}
		return &countingGenerationSource{delegate: cell.source, calls: counter}, true
	})
	admission, err := middleware.NewCellAdmission(middleware.CellAdmissionLimits{Requests: 32, Bytes: 1 << 20})
	require.NoError(t, err)
	coalescer, err := caching.NewCoalescer(caching.CoalescerLimits{MaxFlights: 32, MaxWaiters: 32})
	require.NoError(t, err)
	options.CellResolver = resolver
	options.CellAdmission = admission
	options.CellCoalescer = coalescer
	return cellProxyMount{handler: New(options).server.Handler, pins: pins, resolves: resolves, coalescer: coalescer}
}

func TestCredentialFailureMatrixAcrossAllRoutes(t *testing.T) {
	cfg, advancedByCell, upstreams := newRefreshConfig(t)
	upstreams["cell-b"].update(func() { upstreams["cell-b"].legacySpec = true })
	cfg.MultiEnvironment.Cells[1].FlagSpecVersion = specs.FLAG_V1_2
	cellBAdvanced := advancedByCell["cell-b"]
	cellBAdvanced.AuthSpecVersion = specs.FLAG_V1_2
	cellBAdvanced.FlagsSpecVersion = specs.FLAG_V1_2
	advancedByCell["cell-b"] = cellBAdvanced
	cfg.MultiEnvironment.Credentials = append(cfg.MultiEnvironment.Credentials,
		pconf.CredentialBinding{Credential: "cell-a-events", CellReference: "cell-a", Scopes: []string{pconf.ScopeEvents, pconf.ScopeTelemetry}},
		pconf.CredentialBinding{Credential: "cell-b-sdk", CellReference: "cell-b", Scopes: []string{pconf.ScopeSDK}},
	)
	require.NoError(t, pconf.ValidateMultiEnvironment(cfg))
	runtime, reference, err := newMultiEnvironmentRuntime(context.Background(), cfg, advancedByCell, nil)
	require.NoError(t, err, reference)
	t.Cleanup(func() { require.NoError(t, runtime.Close()) })
	for _, reference := range runtime.order {
		require.NoError(t, runtime.refreshCell(context.Background(), reference))
	}

	options := makeOpts()
	eventsSink := &countingRecordingTask{}
	impressionsSink := &countingRecordingTask{}
	configSink := &countingRecordingTask{}
	usageSink := &countingRecordingTask{}
	options.EventsSink = eventsSink
	options.ImpressionsSink = impressionsSink
	options.TelemetryConfigSink = configSink
	options.TelemetryUsageSink = usageSink
	var listenerCalls atomic.Int32
	options.ImpressionListener = &countingImpressionListener{calls: &listenerCalls}
	mount := mountCellProxy(t, options, runtime)
	legacySplits := options.ProxySplitStorage.(*pstorageMocks.ProxySplitStorageMock)
	legacySegments := options.ProxySegmentStorage.(*pstorageMocks.ProxySegmentStorageMock)

	eventBody := []byte(`[{"key":"alice","trafficTypeName":"user","eventTypeId":"test","value":1,"timestamp":123}]`)
	configBody := []byte(`{"operationMode":1,"streamingEnabled":true,"storage":"memory"}`)
	for _, test := range []struct {
		name       string
		method     string
		path       string
		credential string
		body       []byte
		spec       string
		contains   string
		pinCell    string
		cell       string
	}{
		{name: "auth cell a", method: http.MethodGet, path: "/api/auth", credential: "refresh-secret-sdk-credential", spec: specs.FLAG_V1_3, pinCell: "cell-a", cell: "cell-a"},
		{name: "auth cell b", method: http.MethodGet, path: "/api/auth", credential: "cell-b-sdk", spec: specs.FLAG_V1_2, pinCell: "cell-b", cell: "cell-b"},
		{name: "splits cell a", method: http.MethodGet, path: "/api/splitChanges?since=-1", credential: "refresh-secret-sdk-credential", spec: specs.FLAG_V1_3, contains: "startFlag", pinCell: "cell-a", cell: "cell-a"},
		{name: "splits cell b", method: http.MethodGet, path: "/api/splitChanges?since=-1", credential: "cell-b-sdk", spec: specs.FLAG_V1_2, contains: "startFlag", pinCell: "cell-b", cell: "cell-b"},
		{name: "membership cell a", method: http.MethodGet, path: "/api/memberships/alice", credential: "refresh-secret-sdk-credential", spec: specs.FLAG_V1_3, contains: "startSeg", pinCell: "cell-a", cell: "cell-a"},
		{name: "membership cell b", method: http.MethodGet, path: "/api/memberships/alice", credential: "cell-b-sdk", spec: specs.FLAG_V1_2, contains: "startSeg", pinCell: "cell-b", cell: "cell-b"},
		{name: "segment cell a", method: http.MethodGet, path: "/api/segmentChanges/startSeg?since=-1", credential: "refresh-secret-sdk-credential", spec: specs.FLAG_V1_3, contains: "alice", pinCell: "cell-a", cell: "cell-a"},
		{name: "segment cell b", method: http.MethodGet, path: "/api/segmentChanges/startSeg?since=-1", credential: "cell-b-sdk", spec: specs.FLAG_V1_2, contains: "alice", pinCell: "cell-b", cell: "cell-b"},
		{name: "events cell a", method: http.MethodPost, path: "/api/events/bulk", credential: "cell-a-events", body: eventBody, cell: "cell-a"},
		{name: "events cell b", method: http.MethodPost, path: "/api/events/bulk", credential: "refresh-secret-events-credential", body: eventBody, cell: "cell-b"},
		{name: "telemetry cell a", method: http.MethodPost, path: "/api/metrics/config", credential: "cell-a-events", body: configBody, cell: "cell-a"},
		{name: "telemetry cell b", method: http.MethodPost, path: "/api/v1/metrics/config", credential: "refresh-secret-events-credential", body: configBody, cell: "cell-b"},
	} {
		t.Run("success "+test.name, func(t *testing.T) {
			before := map[string]int32{}
			for reference, counter := range mount.pins {
				before[reference] = counter.Load()
			}
			resolvesBefore := map[string]int32{}
			for reference, counter := range mount.resolves {
				resolvesBefore[reference] = counter.Load()
			}
			request := httptest.NewRequest(test.method, test.path, bytes.NewReader(test.body))
			request.Header.Set("Authorization", "Bearer "+test.credential)
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			mount.handler.ServeHTTP(response, request)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			if test.spec != "" {
				require.Equal(t, test.spec, response.Header().Get("Harness-FME-FlagSpec"))
			}
			if test.contains != "" {
				require.Contains(t, response.Body.String(), test.contains)
			}
			for reference, counter := range mount.pins {
				want := before[reference]
				if reference == test.pinCell {
					want++
				}
				require.Equal(t, want, counter.Load(), "generation pin cell = %s", reference)
			}
			for reference, counter := range mount.resolves {
				if reference == test.cell {
					require.Greater(t, counter.Load(), resolvesBefore[reference], "credential did not resolve to %s", reference)
				} else {
					require.Equal(t, resolvesBefore[reference], counter.Load(), "credential resolved to %s", reference)
				}
			}
		})
	}

	for _, test := range []struct {
		name          string
		method        string
		path          string
		authorization []string
		body          []byte
		wantStatus    int
	}{
		{name: "missing", method: http.MethodGet, path: "/api/splitChanges?since=-1", wantStatus: http.StatusUnauthorized},
		{name: "duplicate", method: http.MethodGet, path: "/api/splitChanges?since=-1", authorization: []string{"Bearer refresh-secret-sdk-credential", "Bearer cell-b-sdk"}, wantStatus: http.StatusUnauthorized},
		{name: "unknown", method: http.MethodGet, path: "/api/splitChanges?since=-1", authorization: []string{"Bearer unknown"}, wantStatus: http.StatusUnauthorized},
		{name: "legacy fallback", method: http.MethodGet, path: "/api/splitChanges?since=-1", authorization: []string{"Bearer someApiKey"}, wantStatus: http.StatusUnauthorized},
		{name: "events scope", method: http.MethodPost, path: "/api/events/bulk", authorization: []string{"Bearer refresh-secret-sdk-credential"}, body: eventBody, wantStatus: http.StatusForbidden},
		{name: "impression listener scope", method: http.MethodPost, path: "/api/testImpressions/bulk", authorization: []string{"Bearer refresh-secret-sdk-credential"}, body: []byte("[]"), wantStatus: http.StatusForbidden},
		{name: "telemetry scope", method: http.MethodPost, path: "/api/metrics/config", authorization: []string{"Bearer refresh-secret-sdk-credential"}, body: configBody, wantStatus: http.StatusForbidden},
		{name: "beacon scope", method: http.MethodPost, path: "/api/metrics/usage/beacon", authorization: []string{"Bearer refresh-secret-sdk-credential"}, body: []byte("{}"), wantStatus: http.StatusForbidden},
		{name: "valid auth unknown route", method: http.MethodGet, path: "/api/not-a-route", authorization: []string{"Bearer refresh-secret-sdk-credential"}, wantStatus: http.StatusNotFound},
	} {
		t.Run("reject "+test.name, func(t *testing.T) {
			pinsBefore := map[string]int32{}
			for reference, counter := range mount.pins {
				pinsBefore[reference] = counter.Load()
			}
			callsBefore := int(eventsSink.calls.Load()+impressionsSink.calls.Load()+configSink.calls.Load()+usageSink.calls.Load()+listenerCalls.Load()) + len(legacySplits.Calls) + len(legacySegments.Calls)
			request := httptest.NewRequest(test.method, test.path, bytes.NewReader(test.body))
			for _, value := range test.authorization {
				request.Header.Add("Authorization", value)
			}
			response := httptest.NewRecorder()
			mount.handler.ServeHTTP(response, request)
			require.Equal(t, test.wantStatus, response.Code)
			if test.wantStatus != http.StatusNotFound {
				require.Empty(t, response.Body.String())
			}
			callsAfter := int(eventsSink.calls.Load()+impressionsSink.calls.Load()+configSink.calls.Load()+usageSink.calls.Load()+listenerCalls.Load()) + len(legacySplits.Calls) + len(legacySegments.Calls)
			require.Equal(t, callsBefore, callsAfter, "rejected request accessed state, a sink or the listener")
			for reference, counter := range mount.pins {
				require.Equal(t, pinsBefore[reference], counter.Load(), "rejected request pinned %s", reference)
			}
		})
	}
	require.Equal(t, int32(2), eventsSink.calls.Load())
	require.Equal(t, int32(2), configSink.calls.Load())
	require.Zero(t, impressionsSink.calls.Load())
	require.Zero(t, usageSink.calls.Load())
	require.Zero(t, listenerCalls.Load())
}
