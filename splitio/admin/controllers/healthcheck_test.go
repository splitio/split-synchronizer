package controllers

import (
	"encoding/json"
	"io/ioutil"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/application"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/services"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/services/counter"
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
