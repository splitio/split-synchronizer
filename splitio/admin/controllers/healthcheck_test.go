package controllers

import (
	"encoding/json"
	"io/ioutil"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	hc "github.com/splitio/go-split-commons/v10/healthcheck/application"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/application"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/application/counter"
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

func applicationHealthRequest(router *gin.Engine) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/health/application", nil)
	router.ServeHTTP(response, request)
	return response
}

func assertApplicationHealthResponse(t *testing.T, response *httptest.ResponseRecorder, expectedCode int) application.HealthDto {
	t.Helper()
	if response.Code != expectedCode {
		t.Errorf("application health status should be %d, got %d", expectedCode, response.Code)
	}
	var status application.HealthDto
	if err := json.Unmarshal(response.Body.Bytes(), &status); err != nil {
		t.Fatalf("application health response should decode: %v", err)
	}
	var topLevel map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &topLevel); err != nil {
		t.Fatalf("application health response should be a JSON object: %v", err)
	}
	for _, field := range []string{"healthy", "healthySince", "items"} {
		if _, ok := topLevel[field]; !ok {
			t.Errorf("application health response should retain %q", field)
		}
	}
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(topLevel["items"], &items); err != nil {
		t.Fatalf("application health items should decode: %v", err)
	}
	for _, item := range items {
		for _, field := range []string{"name", "healthy"} {
			if _, ok := item[field]; !ok {
				t.Errorf("application health item should retain %q", field)
			}
		}
		if _, ok := item["severity"]; ok {
			t.Error("application health item should not expose severity")
		}
	}
	return status
}

func applicationHealthItem(items []application.ItemDto, name string) (application.ItemDto, bool) {
	for _, item := range items {
		if item.Name == name {
			return item, true
		}
	}
	return application.ItemDto{}, false
}

func waitForApplicationItems(monitor *application.MonitorImp, expected map[string]bool) bool {
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		items := monitor.GetHealthStatus().Items
		matched := true
		for name, healthy := range expected {
			item, ok := applicationHealthItem(items, name)
			if !ok || item.Healthy != healthy {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

func TestTC07ApplicationRouteRecoversWithoutRestart(t *testing.T) {
	splitsConfig := counter.ThresholdConfig{Name: "Splits", Period: 1, Severity: counter.Critical}
	segmentsConfig := counter.ThresholdConfig{Name: "Segments", Period: 3600, Severity: counter.Critical}
	monitor := application.NewMonitorImp(splitsConfig, segmentsConfig, nil, nil, logging.NewLogger(nil))
	monitor.Start()
	defer monitor.Stop()
	controller := NewHealthCheckController(logging.NewLogger(nil), monitor, nil)
	router := gin.New()
	controller.Register(router)

	if !waitForApplicationItems(monitor, map[string]bool{"Splits": false}) {
		t.Fatal("Splits did not expire")
	}
	before := assertApplicationHealthResponse(t, applicationHealthRequest(router), http.StatusInternalServerError)
	if before.Healthy {
		t.Error("tripped critical item should make application health false")
	}
	monitor.NotifyEvent(hc.Splits)
	after := assertApplicationHealthResponse(t, applicationHealthRequest(router), http.StatusOK)
	if !after.Healthy {
		t.Error("TC-07: the same application route should return healthy after a Splits event")
	}
	splits, ok := applicationHealthItem(after.Items, "Splits")
	if !ok || !splits.Healthy || splits.LastHit == nil {
		t.Error("TC-07: recovered Splits item should be healthy with LastHit populated")
	}
	if _, ok := applicationHealthItem(after.Items, "LargeSegments"); ok {
		t.Error("LargeSegments should remain absent")
	}
}

func TestTC08RecoveredItemDoesNotHideAnotherCriticalFailure(t *testing.T) {
	splitsConfig := counter.ThresholdConfig{Name: "Splits", Period: 1, Severity: counter.Critical}
	segmentsConfig := counter.ThresholdConfig{Name: "Segments", Period: 1, Severity: counter.Critical}
	largeSegmentsConfig := counter.ThresholdConfig{Name: "LargeSegments", Period: 3600, Severity: counter.Critical}
	monitor := application.NewMonitorImp(splitsConfig, segmentsConfig, &largeSegmentsConfig, nil, logging.NewLogger(nil))
	monitor.Start()
	defer monitor.Stop()
	controller := NewHealthCheckController(logging.NewLogger(nil), monitor, nil)
	router := gin.New()
	controller.Register(router)

	if !waitForApplicationItems(monitor, map[string]bool{"Splits": false, "Segments": false}) {
		t.Fatal("Splits and Segments did not expire")
	}
	assertApplicationHealthResponse(t, applicationHealthRequest(router), http.StatusInternalServerError)
	monitor.NotifyEvent(hc.Splits)
	status := assertApplicationHealthResponse(t, applicationHealthRequest(router), http.StatusInternalServerError)
	splits, ok := applicationHealthItem(status.Items, "Splits")
	if !ok || !splits.Healthy {
		t.Error("TC-08: Splits should recover independently")
	}
	segments, ok := applicationHealthItem(status.Items, "Segments")
	if !ok || segments.Healthy {
		t.Error("TC-08: Segments should remain unhealthy")
	}
	if status.Healthy {
		t.Error("TC-08: one recovered item should not hide another critical failure")
	}
}
