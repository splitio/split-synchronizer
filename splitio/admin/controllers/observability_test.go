package controllers

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	adminCommon "github.com/splitio/split-synchronizer/v5/splitio/admin/common"
	"github.com/splitio/split-synchronizer/v5/splitio/admin/views/dashboard"
	"github.com/splitio/split-synchronizer/v5/splitio/common"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/observability"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/storage/mocks"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSyncObservabilityEndpoint(t *testing.T) {
	logger := logging.NewLogger(nil)

	extSplitStorage := &extMockSplitStorage{
		&mocks.MockSplitStorage{
			SplitNamesCall: func() []string {
				return []string{"split1", "split2", "split3"}
			},
			SegmentNamesCall: func() *set.ThreadUnsafeSet {
				return set.NewSet("segment1")
			},
			GetAllFlagSetNamesCall: func() []string {
				return []string{"fSet1", "fSet2"}
			},
		},
		nil,
	}

	extSegmentStorage := &extMockSegmentStorage{
		MockSegmentStorage: &mocks.MockSegmentStorage{},
		SizeCall: func(name string) (int, error) {
			switch name {
			case "segment1":
				return 10, nil
			case "segment2":
				return 20, nil
			}
			return 0, nil
		},
	}

	oSplitStorage, err := observability.NewObservableSplitStorage(extSplitStorage, logger)
	if err != nil {
		t.Error(err)
		return
	}

	oSegmentStorage, err := observability.NewObservableSegmentStorage(logger, extSplitStorage, extSegmentStorage)
	if err != nil {
		t.Error(err)
		return
	}

	storages := adminCommon.Storages{
		SplitStorage:   oSplitStorage,
		SegmentStorage: oSegmentStorage,
	}

	ctrl, err := NewObservabilityController(false, logger, storages)

	if err != nil {
		t.Error(err)
		return
	}

	resp := httptest.NewRecorder()
	ctx, router := gin.CreateTestContext(resp)
	ctrl.Register(router)

	ctx.Request, _ = http.NewRequest(http.MethodGet, "/observability", nil)
	router.ServeHTTP(resp, ctx.Request)

	if resp.Code != 200 {
		t.Errorf("Something went wrong. Status Code %v", resp.Code)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Error(err)
		return
	}

	var result ObservabilityDto
	if err := json.Unmarshal(body, &result); err != nil {
		t.Error("there should be no error ", err)
	}

	if len(result.ActiveFlagSets) != 2 {
		t.Errorf("Active flag sets should be 2. Actual %d", len(result.ActiveFlagSets))
	}

	if len(result.ActiveSplits) != 3 {
		t.Errorf("Active splits should be 3. Actual %d", len(result.ActiveSplits))
	}

	if len(result.ActiveSegments) != 1 {
		t.Errorf("Active segments should be 1. Actual %d", len(result.ActiveSegments))
	}
}

// TODO: should unify this classes
type extMockSplitStorage struct {
	*mocks.MockSplitStorage
	UpdateWithErrorsCall func([]dtos.SplitDTO, []dtos.SplitDTO, int64) error
}

func (e *extMockSplitStorage) UpdateWithErrors(toAdd []dtos.SplitDTO, toRemove []dtos.SplitDTO, cn int64) error {
	return e.UpdateWithErrorsCall(toAdd, toRemove, cn)
}

type extMockSegmentStorage struct {
	*mocks.MockSegmentStorage
	UpdateWithSummaryCall func(string, *set.ThreadUnsafeSet, *set.ThreadUnsafeSet, int64) (int, int, error)
	SizeCall              func(string) (int, error)
}

func (e *extMockSegmentStorage) UpdateWithSummary(name string, toAdd *set.ThreadUnsafeSet, toRemove *set.ThreadUnsafeSet, till int64) (added int, removed int, err error) {
	return e.UpdateWithSummaryCall(name, toAdd, toRemove, till)
}

func (e *extMockSegmentStorage) Size(name string) (int, error) {
	return e.SizeCall(name)
}

func TestProxyObservabilityEndpoint(t *testing.T) {
	logger := logging.NewLogger(nil)
	extSplitStorage := &extMockSplitStorage{
		&mocks.MockSplitStorage{
			SplitNamesCall: func() []string {
				return []string{"split1", "split2", "split3"}
			},
			SegmentNamesCall: func() *set.ThreadUnsafeSet {
				return set.NewSet("segment1")
			},
			GetAllFlagSetNamesCall: func() []string {
				return []string{"fSet1", "fSet2"}
			},
		},
		nil,
	}

	extSegmentStorage := &extMockSegmentStorage{
		MockSegmentStorage: &mocks.MockSegmentStorage{},
		SizeCall: func(name string) (int, error) {
			switch name {
			case "segment1":
				return 10, nil
			case "segment2":
				return 20, nil
			}
			return 0, nil
		},
	}

	oSplitStorage, err := observability.NewObservableSplitStorage(extSplitStorage, logger)
	if err != nil {
		t.Error(err)
		return
	}

	oSegmentStorage, err := observability.NewObservableSegmentStorage(logger, extSplitStorage, extSegmentStorage)
	if err != nil {
		t.Error(err)
		return
	}

	localTelemetryStorage := storage.NewTimeslicedProxyEndpointTelemetry(
		storage.NewProxyTelemetryFacade(),
		50,
		5,
	)

	storages := adminCommon.Storages{
		SplitStorage:          oSplitStorage,
		SegmentStorage:        oSegmentStorage,
		LocalTelemetryStorage: localTelemetryStorage,
	}

	ctrl, err := NewObservabilityController(true, logger, storages)
	if err != nil {
		t.Error(err)
		return
	}

	resp := httptest.NewRecorder()
	ctx, router := gin.CreateTestContext(resp)
	ctrl.Register(router)

	ctx.Request, _ = http.NewRequest(http.MethodGet, "/observability", nil)
	router.ServeHTTP(resp, ctx.Request)

	if resp.Code != 200 {
		t.Errorf("Something went wrong. Status Code %v", resp.Code)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Error(err)
		return
	}

	var result ObservabilityDto
	if err := json.Unmarshal(body, &result); err != nil {
		t.Error("there should be no error ", err)
	}

	if len(result.ActiveFlagSets) != 2 {
		t.Errorf("Active flag sets should be 2. Actual %d", len(result.ActiveFlagSets))
	}

	if len(result.ActiveSplits) != 3 {
		t.Errorf("Active splits should be 3. Actual %d", len(result.ActiveSplits))
	}

	if len(result.ActiveSegments) != 1 {
		t.Errorf("Active segments should be 1. Actual %d", len(result.ActiveSegments))
	}
}

type fakeRedisStateReporter struct {
	status redisstate.Status
}

func (f *fakeRedisStateReporter) Status() redisstate.Status {
	return f.status
}

func (f *fakeRedisStateReporter) Snapshot() redisstate.StateSnapshot {
	return redisstate.StateSnapshot{Status: f.status, Role: "waiting"}
}

func proxyObservabilityBody(t *testing.T, redisState redisstate.SnapshotReporter) map[string]interface{} {
	t.Helper()
	return proxyObservabilityBodyWithBoot(t, redisState, nil)
}

func proxyObservabilityBodyWithBoot(t *testing.T, redisState redisstate.SnapshotReporter, boot redisstate.BootReporter) map[string]interface{} {
	t.Helper()
	logger := logging.NewLogger(nil)
	extSplitStorage := &extMockSplitStorage{
		&mocks.MockSplitStorage{
			SplitNamesCall: func() []string { return []string{"split1"} },
			SegmentNamesCall: func() *set.ThreadUnsafeSet {
				return set.NewSet("segment1")
			},
			GetAllFlagSetNamesCall: func() []string { return []string{"fSet1"} },
		},
		nil,
	}
	extSegmentStorage := &extMockSegmentStorage{
		MockSegmentStorage: &mocks.MockSegmentStorage{},
		SizeCall:           func(name string) (int, error) { return 0, nil },
	}

	oSplitStorage, err := observability.NewObservableSplitStorage(extSplitStorage, logger)
	if err != nil {
		t.Fatal(err)
	}
	oSegmentStorage, err := observability.NewObservableSegmentStorage(logger, extSplitStorage, extSegmentStorage)
	if err != nil {
		t.Fatal(err)
	}

	storages := adminCommon.Storages{
		SplitStorage:          oSplitStorage,
		SegmentStorage:        oSegmentStorage,
		LocalTelemetryStorage: storage.NewTimeslicedProxyEndpointTelemetry(storage.NewProxyTelemetryFacade(), 50, 5),
		RedisState:            redisState,
		BootReport:            boot,
	}

	ctrl, err := NewObservabilityController(true, logger, storages)
	if err != nil {
		t.Fatal(err)
	}

	resp := httptest.NewRecorder()
	ctx, router := gin.CreateTestContext(resp)
	ctrl.Register(router)
	req, err := http.NewRequest(http.MethodGet, "/observability", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx.Request = req
	router.ServeHTTP(resp, ctx.Request)

	if resp.Code != 200 {
		t.Fatalf("Status Code %v", resp.Code)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var result map[string]interface{}
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestProxyObservabilityIncludesRedisState(t *testing.T) {
	reporter := &fakeRedisStateReporter{status: redisstate.Status{Healthy: true, PendingChanges: 7, LagMs: 42, LastError: "dial tcp 192.0.2.10:6379: connection refused"}}
	result := proxyObservabilityBody(t, reporter)

	raw, ok := result["redisState"]
	if !ok {
		t.Fatal("redisState should be present when the proxy writes to Redis")
	}
	state, ok := raw.(map[string]interface{})
	if !ok {
		t.Fatalf("redisState should be an object. Actual %T", raw)
	}
	if state["healthy"] != true {
		t.Errorf("redisState.healthy should be true. Actual %v", state["healthy"])
	}
	if state["pendingChanges"] != float64(7) {
		t.Errorf("redisState.pendingChanges should be 7. Actual %v", state["pendingChanges"])
	}
	if state["lagMs"] != float64(42) {
		t.Errorf("redisState.lagMs should be 42. Actual %v", state["lagMs"])
	}
	if state["errorCode"] != nil || state["lastError"] != "" {
		t.Errorf("informational lastError must not fabricate an error code. Actual %v", state)
	}
	if _, ok := state["role"]; !ok {
		t.Errorf("redisState.role is missing. Actual %v", state)
	}
	if _, ok := state["maxmemoryPolicyState"]; !ok {
		t.Errorf("redisState.maxmemoryPolicyState is missing. Actual %v", state)
	}
	if _, ok := result["proxyEndpointStats"]; !ok {
		t.Error("proxyEndpointStats should still be present")
	}
}

type fakeLeaseReporter struct {
	fakeRedisStateReporter
	lease redisstate.LeaseInfo
}

func (f *fakeLeaseReporter) Lease() redisstate.LeaseInfo { return f.lease }
func (f *fakeLeaseReporter) Snapshot() redisstate.StateSnapshot {
	return redisstate.StateSnapshot{Status: f.status, Role: "waiting", Lease: f.lease}
}

func TestObservabilityRedisStateIncludesLease(t *testing.T) {
	t.Run("lease is added beside the existing keys", func(t *testing.T) {
		reporter := &fakeLeaseReporter{
			fakeRedisStateReporter: fakeRedisStateReporter{status: redisstate.Status{Healthy: true, PendingChanges: 7}},
			lease:                  redisstate.LeaseInfo{Holder: true, Fence: 3, Term: 3, LastRenewUnixMs: 1700000002000},
		}
		state := proxyObservabilityBody(t, reporter)["redisState"].(map[string]interface{})
		if state["healthy"] != true || state["pendingChanges"] != float64(7) {
			t.Errorf("existing redisState keys must stay at the top level. Actual %v", state)
		}
		lease, ok := state["lease"].(map[string]interface{})
		if !ok {
			t.Fatalf("redisState.lease should be an object. Actual %T", state["lease"])
		}
		want := map[string]interface{}{"holder": true, "fence": float64(3), "lastRenewUnixMs": float64(1700000002000)}
		for k, v := range want {
			if lease[k] != v {
				t.Errorf("lease.%s should be %v. Actual %v", k, v, lease[k])
			}
		}
	})

	t.Run("owner is never serialized, in holder, standby and self-fenced views", func(t *testing.T) {
		for name, tc := range map[string]redisstate.LeaseInfo{
			"holder":      {Holder: true, Fence: 3, Term: 3, LastRenewUnixMs: 1700000002000},
			"standby":     {},
			"self-fenced": {Holder: false, Fence: 0, LastRenewUnixMs: 0},
		} {
			reporter := &fakeLeaseReporter{fakeRedisStateReporter: fakeRedisStateReporter{status: redisstate.Status{Healthy: true}}, lease: tc}
			lease := proxyObservabilityBody(t, reporter)["redisState"].(map[string]interface{})["lease"].(map[string]interface{})
			if _, ok := lease["owner"]; ok {
				t.Errorf("%s: lease.owner must be absent. Actual %v", name, lease)
			}
			for _, key := range []string{"holder", "ownerHash", "ownerObservedAtUnixMs", "fence", "term", "lastRenewUnixMs"} {
				if _, ok := lease[key]; !ok {
					t.Errorf("%s: lease.%s must be present. Actual %v", name, key, lease)
				}
			}
			if len(lease) != 6 {
				t.Errorf("%s: lease should have only the safe lease fields. Actual %v", name, lease)
			}
			if lease["holder"] != tc.Holder {
				t.Errorf("%s: lease holder = %v", name, lease["holder"])
			}
			if tc.Holder {
				if lease["fence"] != float64(tc.Fence) || lease["term"] != float64(tc.Fence) || lease["lastRenewUnixMs"] != float64(tc.LastRenewUnixMs) {
					t.Errorf("%s: held lease should match %+v. Actual %v", name, tc, lease)
				}
			} else if lease["fence"] != nil || lease["term"] != nil || lease["lastRenewUnixMs"] != nil {
				t.Errorf("%s: non-held numeric fields must be null. Actual %v", name, lease)
			}
		}
	})

	t.Run("a reporter without an observation keeps nullable lease keys", func(t *testing.T) {
		state := proxyObservabilityBody(t, &fakeRedisStateReporter{status: redisstate.Status{Healthy: true}})["redisState"].(map[string]interface{})
		lease, ok := state["lease"].(map[string]interface{})
		if !ok || lease["holder"] != false || lease["ownerHash"] != nil || lease["fence"] != nil || lease["term"] != nil {
			t.Errorf("unknown lease = %v", state["lease"])
		}
	})
}

func TestProxyObservabilityWithoutRedisStateUnchanged(t *testing.T) {
	result := proxyObservabilityBody(t, nil)

	if _, ok := result["redisState"]; ok {
		t.Error("redisState should be absent when the proxy does not write to Redis")
	}
	for _, key := range []string{"activeSplits", "activeSegments", "activeFlagSets", "proxyEndpointStats", "proxyEndpointStatsTotal"} {
		if _, ok := result[key]; !ok {
			t.Errorf("key %s should be present", key)
		}
	}
	if len(result) != 5 {
		t.Errorf("expected exactly 5 keys. Actual %d", len(result))
	}
}

func TestProxyObservabilityUsesFixedRedisErrors(t *testing.T) {
	want := map[string]string{
		redisstate.ErrorCodeRedisUnavailable:    "Redis is unavailable",
		redisstate.ErrorCodeLeaseAcquireFailed:  "Cannot acquire the Redis writer lease",
		redisstate.ErrorCodeRedisReadOnly:       "Redis endpoint is read-only",
		redisstate.ErrorCodeEnvironmentMismatch: "Redis state belongs to another environment",
		redisstate.ErrorCodeWriterStartFailed:   "Redis writer could not start",
		redisstate.ErrorCodeWriterUnhealthy:     "Redis writes are degraded",
		redisstate.ErrorCodeLeaseSelfFenced:     "Redis writer self-fenced",
		redisstate.ErrorCodeLeaseLost:           "Redis writer lease was lost",
		redisstate.ErrorCodeLeaseRenewFailed:    "Redis writer lease renewal failed",
		redisstate.ErrorCodeWriterStopped:       "Redis writer stopped unexpectedly",
		redisstate.ErrorCodeRoleLoopStopped:     "Redis writer role loop stopped unexpectedly",
	}
	require.Len(t, redisErrorTexts, len(want), "a new errorCode needs a literal expectation here")
	for code, text := range want {
		t.Run(code, func(t *testing.T) {
			reporter := &fixedErrorReporter{code: code}
			raw, err := json.Marshal(proxyObservabilityBody(t, reporter)["redisState"])
			require.NoError(t, err)
			var state map[string]interface{}
			require.NoError(t, json.Unmarshal(raw, &state))
			assert.Equal(t, text, state["lastError"])
			assert.Equal(t, code, state["errorCode"])
			assert.NotContains(t, string(raw), "192.0.2.10", "the raw LastError must never reach the response")
		})
	}
}

func TestProxyObservabilityErrorClass(t *testing.T) {
	const rawHost = "192.0.2.10"
	const rawError = "OOM command not allowed when used memory > 'maxmemory'; replica " + rawHost + ":6379"
	reporter := &wireRedisStateReporter{snapshot: redisstate.StateSnapshot{
		Status: redisstate.Status{
			Healthy:              false,
			PendingChanges:       7,
			LagMs:                42,
			LastSuccessUnixMs:    1700000000000,
			LastError:            rawError,
			ErrorClass:           "oom",
			FailedRounds:         3,
			DroppedChanges:       2,
			MaxmemoryPolicy:      "noeviction",
			MaxmemoryPolicyState: redisstate.MaxmemoryStateObserved,
		},
		Role:      "writer",
		ErrorCode: "writer-unhealthy",
	}}

	result := proxyObservabilityBody(t, reporter)
	state, ok := result["redisState"].(map[string]interface{})
	require.True(t, ok, "redisState should be an object")
	raw, err := json.Marshal(state)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"errorClass":"oom"`)
	assert.NotContains(t, string(raw), rawHost, "the injected host must never reach the response")
	assert.NotContains(t, string(raw), rawError, "the raw Redis error must never reach the response")

	assert.Equal(t, false, state["healthy"])
	assert.Equal(t, float64(7), state["pendingChanges"])
	assert.Equal(t, float64(42), state["lagMs"])
	assert.Equal(t, float64(1700000000000), state["lastSuccessUnixMs"])
	assert.Equal(t, float64(3), state["failedRounds"])
	assert.Equal(t, float64(2), state["droppedChanges"])
	assert.Equal(t, "noeviction", state["maxmemoryPolicy"])
	assert.Equal(t, redisstate.MaxmemoryStateObserved, state["maxmemoryPolicyState"])
	assert.Equal(t, "Redis writes are degraded", state["lastError"])
	assert.Equal(t, "writer-unhealthy", state["errorCode"])
	assert.Equal(t, "writer", state["role"])
	assert.Contains(t, result, "proxyEndpointStats")
}

func TestProxyObservabilityUnknownErrorCodeStillHasText(t *testing.T) {
	state := proxyObservabilityBody(t, &fixedErrorReporter{code: "a_future_code"})["redisState"].(map[string]interface{})
	assert.Equal(t, redisErrorUnknownText, state["lastError"])
	assert.Equal(t, "a_future_code", state["errorCode"])
}

type fixedErrorReporter struct{ code string }

func (f *fixedErrorReporter) Status() redisstate.Status { return redisstate.Status{} }
func (f *fixedErrorReporter) Snapshot() redisstate.StateSnapshot {
	return redisstate.StateSnapshot{Status: redisstate.Status{LastError: "raw hostname pid 192.0.2.10:6379"}, Role: "fault", ErrorCode: f.code}
}

type wireRedisStateReporter struct{ snapshot redisstate.StateSnapshot }

func (r *wireRedisStateReporter) Status() redisstate.Status { return r.snapshot.Status }
func (r *wireRedisStateReporter) Snapshot() redisstate.StateSnapshot {
	return r.snapshot
}

func TestProxyObservabilityEmptyErrorCodeIgnoresInformationalLastError(t *testing.T) {
	for _, tc := range []struct {
		role      string
		lastError string
	}{
		{role: "waiting", lastError: "not writer: waiting for the initial sync"},
		{role: "standby", lastError: "not writer: another proxy holds the lease"},
		{role: "stopped", lastError: "the redis writer stopped normally"},
	} {
		t.Run(tc.role, func(t *testing.T) {
			reporter := &wireRedisStateReporter{snapshot: redisstate.StateSnapshot{
				Role:      tc.role,
				ErrorCode: "",
				Status:    redisstate.Status{Healthy: true, LastError: tc.lastError},
			}}
			state := proxyObservabilityBody(t, reporter)["redisState"].(map[string]interface{})
			if state["role"] != tc.role {
				t.Errorf("role = %v, want %s", state["role"], tc.role)
			}
			if state["errorCode"] != nil || state["lastError"] != "" {
				t.Errorf("empty explicit error code must produce null code and empty text. Actual %v", state)
			}
		})
	}
}

func TestProxyObservabilityWithoutBootReportUnchanged(t *testing.T) {
	result := proxyObservabilityBodyWithBoot(t, nil, nil)
	if _, ok := result["bootReport"]; ok {
		t.Error("bootReport should be absent without a boot report")
	}
	if len(result) != 5 {
		t.Errorf("expected exactly 5 keys. Actual %d", len(result))
	}
}

func TestProxyObservabilityIncludesBootReport(t *testing.T) {
	holder := &redisstate.BootReportHolder{}
	holder.Set(redisstate.BootReport{Source: "redis", BootMode: "online", Reason: "newer", SkippedSegments: 1, Flags: 4, RuleBasedSegments: 2, Segments: 3, BootDurationMs: 12})
	holder.MarkInitialSyncComplete()
	result := proxyObservabilityBodyWithBoot(t, &fakeRedisStateReporter{}, holder)

	for _, key := range []string{"activeSplits", "activeSegments", "activeFlagSets", "proxyEndpointStats", "proxyEndpointStatsTotal", "redisState"} {
		if _, ok := result[key]; !ok {
			t.Errorf("existing key %s must stay", key)
		}
	}
	report, ok := result["bootReport"].(map[string]interface{})
	if !ok {
		t.Fatalf("bootReport should be an object. Actual %v", result["bootReport"])
	}
	want := map[string]interface{}{"source": "redis", "bootMode": "online", "reason": "newer", "skippedSegments": 1.0, "flags": 4.0, "ruleBasedSegments": 2.0, "segments": 3.0, "bootDurationMs": 12.0, "initialSyncComplete": true}
	if !reflect.DeepEqual(report, want) {
		t.Errorf("bootReport = %v, want %v", report, want)
	}
}

func TestDashboardStatsKeepsEpochForPreloadedEmptySegment(t *testing.T) {
	logger := logging.NewLogger(nil)
	db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	seeded := storage.NewProxySegmentStorage(db, logger, false)
	require.NoError(t, seeded.Update("empty", set.NewSet(), set.NewSet(), 500))
	require.NoError(t, seeded.Update("members", set.NewSet("key"), set.NewSet(), 1000))
	require.NoError(t, seeded.Update("tombstones", set.NewSet(), set.NewSet("old"), 1000))

	splits := &mocks.SplitStorageMock{}
	splits.On("SplitNames").Return([]string{})
	splits.On("All").Return([]dtos.SplitDTO{})
	splits.On("SegmentNames").Return(set.NewSet("empty", "members", "tombstones"))
	splits.On("LargeSegmentNames").Return(set.NewSet())
	splits.On("RuleBasedSegmentNames").Return(set.NewSet())
	splits.On("GetAllFlagSetNames").Return([]string{})
	splits.On("GetNamesByFlagSets", []string{}).Return(map[string][]string{})

	ctrl, err := NewDashboardController("test", true, logger, adminCommon.Storages{
		SplitStorage:          splits,
		SegmentStorage:        storage.NewProxySegmentStorage(db, logger, true),
		LocalTelemetryStorage: storage.NewProxyTelemetryFacade(),
	}, nil, nil, &common.RuntimeImpl{}, nil, "1.3", "")
	require.NoError(t, err)
	_, router := gin.CreateTestContext(httptest.NewRecorder())
	ctrl.Register(router)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/dashboard/stats", nil))
	require.Equal(t, http.StatusOK, response.Code)

	var stats struct {
		Segments []dashboard.SegmentSummary `json:"segments"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &stats))
	got := map[string]string{}
	for _, summary := range stats.Segments {
		got[summary.Name] = summary.LastModified
	}
	assert.Equal(t, map[string]string{
		"empty":      "Thu Jan  1 00:00:00 UTC 1970",
		"members":    "Thu Jan  1 00:00:01 UTC 1970",
		"tombstones": "Thu Jan  1 00:00:01 UTC 1970",
	}, got)
}
