package middleware

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/gin-gonic/gin"
	proxyconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
)

func TestLatencyMiddleWare(t *testing.T) {
	gin.SetMode(gin.TestMode)
	resp := httptest.NewRecorder()
	ctx, router := gin.CreateTestContext(resp)

	tStorage := storage.NewProxyTelemetryFacade()
	tMw := NewProxyMetricsMiddleware(tStorage)

	router.GET("/api/test", tMw.Track, func(ctx *gin.Context) { ctx.Set(EndpointKey, storage.ImpressionsBulkEndpoint) })

	ctx.Request, _ = http.NewRequest(http.MethodGet, "/api/test", nil)
	router.ServeHTTP(resp, ctx.Request)
	if resp.Code != 200 {
		t.Error("Status code should be 200 and is ", resp.Code)
	}

	occurrences := int64(0)
	for _, i := range tStorage.PeekEndpointLatency(storage.ImpressionsBulkEndpoint) {
		occurrences += i
	}
	if occurrences != 1 {
		t.Error("there should be one latency recorded for impressions bulk posting")
	}
}

func TestCellTelemetryMiddlewareAttributesOnlyResolvedCell(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const (
		cellA       = "cell-a"
		cellB       = "cell-b"
		credentialA = "test-credential-a"
		credentialB = "test-credential-b"
	)

	newRegistry := func(t *testing.T) (*storage.CellTelemetryRegistry, *storage.ProxyTelemetryFacadeImpl) {
		t.Helper()
		global := storage.NewProxyTelemetryFacade()
		registry, err := storage.NewCellTelemetryRegistry(global, storage.CellTelemetryRegistryConfig{
			MaxCells:       2,
			MaxStatusCodes: 4,
		})
		if err != nil {
			t.Fatalf("construct cell telemetry: %v", err)
		}
		return registry, global
	}
	newResolver := func(t *testing.T) *RequestResolver {
		t.Helper()
		credentials, err := NewCredentialRegistry([]proxyconf.CredentialBinding{
			{Credential: credentialA, CellReference: cellA, Scopes: []string{"sdk"}},
			{Credential: credentialB, CellReference: cellB, Scopes: []string{"sdk"}},
		}, nil)
		if err != nil {
			t.Fatalf("construct credentials: %v", err)
		}
		return NewRequestResolver(credentials, func(string) (any, bool) { return &struct{}{}, true })
	}
	request := func(router *gin.Engine, path, credential string) int {
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if credential != "" {
			req.Header.Set("Authorization", "Bearer "+credential)
		}
		router.ServeHTTP(recorder, req)
		return recorder.Code
	}

	tests := []struct {
		name             string
		path             string
		credential       string
		scope            string
		bindCell         bool
		downstreamStatus int
		wantCell         string
		wantStatus       int
		wantHTTP         int
	}{
		{name: "resolved cell", path: "/api/splitChanges", credential: credentialA, scope: "sdk", bindCell: true, downstreamStatus: http.StatusOK, wantCell: cellA, wantStatus: http.StatusOK, wantHTTP: http.StatusOK},
		{name: "peer cell", path: "/api/splitChanges", credential: credentialB, scope: "sdk", bindCell: true, downstreamStatus: http.StatusOK, wantCell: cellB, wantStatus: http.StatusOK, wantHTTP: http.StatusOK},
		{name: "post resolution rejection", path: "/api/splitChanges", credential: credentialA, scope: "sdk", bindCell: true, downstreamStatus: http.StatusServiceUnavailable, wantCell: cellA, wantStatus: http.StatusServiceUnavailable, wantHTTP: http.StatusServiceUnavailable},
		{name: "pre auth rejection", path: "/api/splitChanges", credential: "not-a-configured-credential", scope: "sdk", bindCell: true, downstreamStatus: http.StatusOK, wantHTTP: http.StatusUnauthorized},
		{name: "forbidden rejection", path: "/api/splitChanges", credential: credentialA, scope: "admin", bindCell: true, downstreamStatus: http.StatusOK, wantHTTP: http.StatusForbidden},
		{name: "unknown route", path: "/api/not-a-route", credential: credentialA, wantHTTP: http.StatusNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			registry, global := newRegistry(t)
			resolver := newResolver(t)
			tracker := NewProxyMetricsMiddleware(registry)
			router := gin.New()
			router.Use(SetEndpoint)
			handlers := []gin.HandlerFunc{tracker.Track, resolver.ResolveCredentials(tc.scope)}
			if tc.bindCell {
				handlers = append(handlers, resolver.BindResolvedCell())
			}
			handlers = append(handlers, func(ctx *gin.Context) {
				ctx.Status(tc.downstreamStatus)
			})
			router.GET("/api/splitChanges", handlers...)
			router.NoRoute(tracker.Track)

			if got := request(router, tc.path, tc.credential); got != tc.wantHTTP {
				t.Errorf("HTTP status = %d, want %d", got, tc.wantHTTP)
			}
			var wantReferences []string
			if tc.wantCell != "" {
				wantReferences = []string{tc.wantCell}
			}
			if got := registry.CellReferences(); !reflect.DeepEqual(got, wantReferences) {
				t.Fatalf("attributed cells = %v, want %v", got, wantReferences)
			}
			for _, cell := range []string{cellA, cellB, credentialA, credentialB, "not-a-configured-credential"} {
				statuses := registry.PeekCellEndpointStatus(cell, storage.SplitChangesEndpoint)
				var latencies int64
				for _, count := range registry.PeekCellEndpointLatency(cell, storage.SplitChangesEndpoint) {
					latencies += count
				}
				if cell == tc.wantCell {
					if statuses[tc.wantStatus] != 1 || len(statuses) != 1 || latencies != 1 {
						t.Errorf("resolved cell metrics = %v, %d latencies; want only %d:1 and one latency", statuses, latencies, tc.wantStatus)
					}
					continue
				}
				if len(statuses) != 0 || latencies != 0 {
					t.Errorf("unexpected attribution for %q: %v, %d latencies", cell, statuses, latencies)
				}
			}
			if got := global.PeekEndpointStatus(storage.SplitChangesEndpoint); len(got) != 0 {
				t.Errorf("multi-cell request leaked into global self telemetry: %v", got)
			}
		})
	}
}
