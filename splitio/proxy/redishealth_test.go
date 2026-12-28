package proxy

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/storage/mocks"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	adminCommon "github.com/splitio/split-synchronizer/v5/splitio/admin/common"
	"github.com/splitio/split-synchronizer/v5/splitio/admin/controllers"
	hcApplication "github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/application"
	hcAppCounter "github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/application/counter"
	hcServices "github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/services"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/observability"
	pstorage "github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
)

type fakeRedisHealth struct {
	healthy bool
	msg     string
}

func (f *fakeRedisHealth) DependencyHealth() (bool, string) { return f.healthy, f.msg }

func TestRedisHealthCounterDegradedWhenWriterUnhealthy(t *testing.T) {
	src := &fakeRedisHealth{healthy: true}
	monitor := hcServices.NewMonitorImp(nil, logging.NewLogger(nil))
	registerRedisHealth(monitor, src)
	require.Len(t, monitor.Counters, 1)

	got := monitor.GetHealthStatus()
	assert.Equal(t, "healthy", got.Status)
	require.Len(t, got.Items, 1)
	assert.Equal(t, "redis", got.Items[0].Service)
	assert.True(t, got.Items[0].Healthy)
	assert.Nil(t, got.Items[0].HealthySince, "no reliable transition time, so none is reported")

	src.healthy, src.msg = false, "redis down"
	got = monitor.GetHealthStatus()
	assert.Equal(t, "degraded", got.Status, "an unhealthy mirror degrades the proxy, it never takes it down")
	assert.False(t, got.Items[0].Healthy)
	assert.Equal(t, "redis down", got.Items[0].Message)

	src.healthy, src.msg = true, ""
	got = monitor.GetHealthStatus()
	assert.Equal(t, "healthy", got.Status)
}

// A Redis that is down at startup, while the proxy waits for its first cloud sync, is degraded and not healthy.
func TestDependencyHealthRedisUnreachableAtStartup(t *testing.T) {
	reach := fakeRedisReachabilityFactory(t, false)
	logger, splits, rbs, segments := newRedisStateTestStorages(t)
	cfg := redisStateTestConfig(t)

	gate := newSourceGate(false)
	sup, err := setupRedisState(cfg, logger, splits, rbs, segments, gate)
	require.NoError(t, err)
	t.Cleanup(sup.Stop)
	waitForCondition(t, "the role loop to report its state", func() bool { return sup.Status().LastError != "" })

	healthy, msg := sup.DependencyHealth()
	assert.False(t, healthy)
	assert.Equal(t, healthReasonUnreachable, msg)
	assert.Equal(t, int32(1), int32(reach.calls.Load()))

	// Once the gate opens the role loop makes a real attempt, which reports its own result.
	gate.open()
	waitForCondition(t, "a real acquire attempt", func() bool { _, m := sup.DependencyHealth(); return m != healthReasonUnreachable })
}

// TestRedisDownDegradesDependenciesNotApplication wires the real supervisor, the real services monitor and the real
// health controller: the writer going unhealthy shows in /health/dependencies and leaves /health/application at 200.
func TestRedisDownDegradesDependenciesNotApplication(t *testing.T) {
	h := newRoleHarness(t, false, true)
	h.awaitStarted(1)

	services := hcServices.NewMonitorImp(nil, logging.NewLogger(nil))
	registerRedisHealth(services, h.sup)
	splits, segments, ls := getAppCounterConfigs()
	app := hcApplication.NewMonitorImp(splits, segments, &ls, (*hcAppCounter.PeriodicConfig)(nil), logging.NewLogger(nil))

	router := gin.New()
	controllers.NewHealthCheckController(logging.NewLogger(nil), app, services).Register(router)
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}
	var deps hcServices.HealthDto

	rec := get("/health/dependencies")
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &deps))
	assert.Equal(t, "healthy", deps.Status)

	h.writerAt(0).unhealthy.Store(true) // Redis went away: the writer reports failed rounds

	rec = get("/health/dependencies")
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &deps))
	assert.Equal(t, "degraded", deps.Status)
	require.Len(t, deps.Items, 1)
	assert.Equal(t, "redis", deps.Items[0].Service)
	assert.False(t, deps.Items[0].Healthy)

	assert.Equal(t, http.StatusOK, get("/health/application").Code, "degraded must not fail readiness")
}

func TestRedisHealthCounterRegistration(t *testing.T) {
	t.Run("nil supervisor adds no counter", func(t *testing.T) {
		monitor := hcServices.NewMonitorImp(nil, logging.NewLogger(nil))
		registerRedisHealthIfWriter(monitor, nil)
		assert.Empty(t, monitor.Counters)
	})

	t.Run("a supervisor adds exactly one counter", func(t *testing.T) {
		h := newRoleHarness(t, false, true)
		monitor := hcServices.NewMonitorImp(nil, logging.NewLogger(nil))
		registerRedisHealthIfWriter(monitor, h.sup)
		require.Len(t, monitor.Counters, 1)
		assert.IsType(t, &redisHealthCounter{}, monitor.Counters[0])
	})
}

type obsExtSplitStorage struct {
	*mocks.MockSplitStorage
}

func (o *obsExtSplitStorage) UpdateWithErrors([]dtos.SplitDTO, []dtos.SplitDTO, int64) error {
	return nil
}

type obsExtSegmentStorage struct {
	*mocks.MockSegmentStorage
}

func (o *obsExtSegmentStorage) UpdateWithSummary(string, *set.ThreadUnsafeSet, *set.ThreadUnsafeSet, int64) (int, int, error) {
	return 0, 0, nil
}

func (o *obsExtSegmentStorage) Size(string) (int, error) { return 0, nil }

// TestObservabilityRedisStateLeaseFromRealSupervisor serves /observability from the real admin controller with the
// real supervisor as its Redis state reporter, so the lease JSON comes from live supervisor state.
func TestObservabilityRedisStateLeaseFromRealSupervisor(t *testing.T) {
	h := newRoleHarness(t, false, true)
	h.awaitStarted(1)

	logger := logging.NewLogger(nil)
	splitsMock := &obsExtSplitStorage{&mocks.MockSplitStorage{
		SplitNamesCall:         func() []string { return []string{"split1"} },
		SegmentNamesCall:       func() *set.ThreadUnsafeSet { return set.NewSet("segment1") },
		GetAllFlagSetNamesCall: func() []string { return nil },
	}}
	oSplits, err := observability.NewObservableSplitStorage(splitsMock, logger)
	require.NoError(t, err)
	oSegments, err := observability.NewObservableSegmentStorage(logger, splitsMock, &obsExtSegmentStorage{&mocks.MockSegmentStorage{}})
	require.NoError(t, err)

	ctrl, err := controllers.NewObservabilityController(true, logger, adminCommon.Storages{
		SplitStorage:          oSplits,
		SegmentStorage:        oSegments,
		LocalTelemetryStorage: pstorage.NewTimeslicedProxyEndpointTelemetry(pstorage.NewProxyTelemetryFacade(), 50, 5),
		RedisState:            h.sup,
	})
	require.NoError(t, err)

	router := gin.New()
	ctrl.Register(router)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/observability", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	var body map[string]interface{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	state, ok := body["redisState"].(map[string]interface{})
	require.True(t, ok, "redisState should be an object")
	assert.Contains(t, state, "healthy", "existing keys stay at the top level")
	lease, ok := state["lease"].(map[string]interface{})
	require.True(t, ok, "redisState.lease should be an object")
	assert.Equal(t, "writer", state["role"])
	assert.Nil(t, state["errorCode"])
	assert.Equal(t, "unknown", state["maxmemoryPolicyState"])
	assert.Equal(t, true, lease["holder"])
	assert.Equal(t, float64(1), lease["fence"])
	assert.Equal(t, float64(1), lease["term"])
	assert.Nil(t, lease["lastRenewUnixMs"])
	assert.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(h.sup.owner))), lease["ownerHash"])
	assert.NotNil(t, lease["ownerObservedAtUnixMs"])
	assert.NotContains(t, lease, "owner", "the owner id carries the host name and process id")
	assert.NotContains(t, rec.Body.String(), h.sup.owner, "the owner id appears nowhere in the response")
}
