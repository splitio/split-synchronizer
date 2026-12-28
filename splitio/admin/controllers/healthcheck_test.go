package controllers

import (
	"encoding/json"
	"io/ioutil"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/application"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/services"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/services/counter"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"
)

type monitorMock struct {
	statusCall func() application.HealthDto
}

func (m *monitorMock) GetHealthStatus() application.HealthDto {
	return m.statusCall()
}

func (m *monitorMock) NotifyEvent(counterType int)      {}
func (m *monitorMock) Reset(counterType int, value int) {}
func (m *monitorMock) Start()                           {}
func (m *monitorMock) Stop()                            {}

func TestApplicationHealthCheckEndpointErr(t *testing.T) {

	appHC := &monitorMock{}
	appHC.statusCall = func() application.HealthDto {
		return application.HealthDto{
			Healthy: false,
		}
	}

	ctrl := NewHealthCheckController(logging.NewLogger(nil), appHC, nil)

	resp := httptest.NewRecorder()
	ctx, router := gin.CreateTestContext(resp)
	ctrl.Register(router)

	ctx.Request, _ = http.NewRequest(http.MethodGet, "/health/application", nil)
	router.ServeHTTP(resp, ctx.Request)
	if resp.Code != 500 {
		t.Error("status code should be 500.")
	}

	responseBody, err := ioutil.ReadAll(resp.Body)
	if err != nil {
		t.Error(err)
		return
	}

	var result application.HealthDto
	if err := json.Unmarshal(responseBody, &result); err != nil {
		t.Error("there should be no error ", err)
	}
}

func TestApplicationHealthCheckEndpointOk(t *testing.T) {

	appHC := &monitorMock{}
	appHC.statusCall = func() application.HealthDto {
		return application.HealthDto{
			Healthy: true,
		}
	}

	ctrl := NewHealthCheckController(logging.NewLogger(nil), appHC, nil)

	resp := httptest.NewRecorder()
	ctx, router := gin.CreateTestContext(resp)
	ctrl.Register(router)

	ctx.Request, _ = http.NewRequest(http.MethodGet, "/health/application", nil)
	router.ServeHTTP(resp, ctx.Request)
	if resp.Code != 200 {
		t.Error("status code should be 200.")
	}

	responseBody, err := ioutil.ReadAll(resp.Body)
	if err != nil {
		t.Error(err)
		return
	}

	var result application.HealthDto
	if err := json.Unmarshal(responseBody, &result); err != nil {
		t.Error("there should be no error ", err)
	}
}

type degradedCounter struct{}

func (degradedCounter) NotifyHit(int, string) {}
func (degradedCounter) Start()                {}
func (degradedCounter) Stop()                 {}
func (degradedCounter) IsHealthy() counter.HealthyResult {
	return counter.HealthyResult{URL: "redis", Severity: counter.Degraded, Healthy: false, LastMessage: "redis down"}
}

func TestDependenciesDegradedRedisKeepsApplicationHealthy(t *testing.T) {
	appHC := &monitorMock{statusCall: func() application.HealthDto { return application.HealthDto{Healthy: true} }}
	deps := &services.MonitorImp{Counters: []counter.ServicesCounterInterface{degradedCounter{}}}

	ctrl := NewHealthCheckController(logging.NewLogger(nil), appHC, deps)
	router := gin.New()
	ctrl.Register(router)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health/dependencies", nil))
	if rec.Code != 200 {
		t.Fatalf("dependencies status code should be 200. Actual %d", rec.Code)
	}
	var raw map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if raw["serviceStatus"] != "degraded" {
		t.Errorf("serviceStatus should be degraded. Actual %v", raw["serviceStatus"])
	}
	item := raw["dependencies"].([]interface{})[0].(map[string]interface{})
	for _, key := range []string{"service", "healthy", "message"} {
		if _, ok := item[key]; !ok {
			t.Errorf("item should keep the %q field", key)
		}
	}
	if len(item) != 3 {
		t.Errorf("item should keep its existing shape. Actual %v", item)
	}

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health/application", nil))
	if rec.Code != 200 {
		t.Errorf("application status code should stay 200. Actual %d", rec.Code)
	}
}

type readinessStub bool

func (r readinessStub) Ready() bool { return bool(r) }

func TestProxyProbeSchemaAndLegacyIndependence(t *testing.T) {
	for _, ready := range []bool{false, true} {
		app := &monitorMock{statusCall: func() application.HealthDto { return application.HealthDto{Healthy: false} }}
		ctrl := NewHealthCheckController(logging.NewLogger(nil), app, nil).WithProxyProbes(readinessStub(ready))
		code, body := healthBody(t, ctrl, "/health/liveness")
		if code != http.StatusOK || body["live"] != true || len(body) != 1 {
			t.Errorf("liveness = %d %v", code, body)
		}
		code, body = healthBody(t, ctrl, "/health/readiness")
		wantCode := http.StatusServiceUnavailable
		if ready {
			wantCode = http.StatusOK
		}
		if code != wantCode || body["ready"] != ready || len(body) != 1 {
			t.Errorf("readiness = %d %v, want %d ready=%v", code, body, wantCode, ready)
		}
	}

	ctrl := NewHealthCheckController(logging.NewLogger(nil), &monitorMock{}, nil)
	router := gin.New()
	ctrl.Register(router)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health/liveness", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("non-proxy controller exposed liveness: %d", rec.Code)
	}
}

// bootReportFake is a fixed boot reporter.
type bootReportFake struct{ report redisstate.BootReport }

func (b bootReportFake) BootReport() redisstate.BootReport { return b.report }

func healthBody(t *testing.T, ctrl *HealthCheckController, path string) (int, map[string]interface{}) {
	t.Helper()
	router := gin.New()
	ctrl.Register(router)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	var raw map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	return rec.Code, raw
}

// TestHealthBodyAdditiveOnly compares each body with and without a boot report: only the redis key may differ, and
// the status codes stay.
func TestHealthBodyAdditiveOnly(t *testing.T) {
	report := redisstate.BootReport{Source: "snapshotFile", Reason: "valid snapshot file", Flags: 2, Segments: 1, BootDurationMs: 5, InitialSyncComplete: true}
	for _, healthy := range []bool{true, false} {
		appHC := &monitorMock{statusCall: func() application.HealthDto {
			return application.HealthDto{Healthy: healthy, Items: []application.ItemDto{{Name: "Splits", Healthy: healthy}}}
		}}
		deps := &services.MonitorImp{Counters: []counter.ServicesCounterInterface{degradedCounter{}}}

		for _, path := range []string{"/health/application", "/health/dependencies"} {
			plainCode, plain := healthBody(t, NewHealthCheckController(logging.NewLogger(nil), appHC, deps), path)
			withCode, with := healthBody(t, NewHealthCheckController(logging.NewLogger(nil), appHC, deps).WithBootReport(bootReportFake{report}), path)

			if plainCode != withCode {
				t.Errorf("%s healthy=%v: status code changed from %d to %d", path, healthy, plainCode, withCode)
			}
			if _, ok := plain["redis"]; ok {
				t.Errorf("%s: redis key must be absent without a boot report", path)
			}
			redis, ok := with["redis"].(map[string]interface{})
			if !ok || redis["source"] != "snapshotFile" || redis["initialSyncComplete"] != true || redis["flags"] != 2.0 {
				t.Errorf("%s: redis object = %v", path, with["redis"])
			}
			delete(with, "redis")
			if !reflect.DeepEqual(plain, with) {
				t.Errorf("%s: existing keys changed: %v vs %v", path, plain, with)
			}
		}
	}
}
