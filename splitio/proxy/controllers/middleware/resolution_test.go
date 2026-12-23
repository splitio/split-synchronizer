package middleware

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	proxyconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
)

func TestRequestCredentialFailureMatrix(t *testing.T) {
	gin.SetMode(gin.TestMode)
	registry, err := NewCredentialRegistry([]proxyconf.CredentialBinding{
		{Credential: "sdk-secret", CellReference: "cell-a", Scopes: []string{proxyconf.ScopeSDK}},
		{Credential: "events-secret", CellReference: "cell-a", Scopes: []string{proxyconf.ScopeEvents}},
		{Credential: "telemetry-secret", CellReference: "cell-a", Scopes: []string{proxyconf.ScopeTelemetry}},
		{Credential: "all-secret", CellReference: "cell-a", Scopes: proxyconf.ValidRouteScopes()},
		{Credential: "uninitialized-secret", CellReference: "cell-b", Scopes: proxyconf.ValidRouteScopes()},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	routes := []struct {
		method string
		path   string
		scope  string
	}{
		{method: http.MethodGet, path: "/api/splitChanges", scope: proxyconf.ScopeSDK},
		{method: http.MethodGet, path: "/api/segmentChanges/segment-a", scope: proxyconf.ScopeSDK},
		{method: http.MethodGet, path: "/api/mySegments/user-a", scope: proxyconf.ScopeSDK},
		{method: http.MethodGet, path: "/api/memberships/user-a", scope: proxyconf.ScopeSDK},
		{method: http.MethodGet, path: "/api/auth", scope: proxyconf.ScopeSDK},
		{method: http.MethodGet, path: "/api/v2/auth", scope: proxyconf.ScopeSDK},
		{method: http.MethodPost, path: "/api/testImpressions/bulk", scope: proxyconf.ScopeEvents},
		{method: http.MethodPost, path: "/api/testImpressions/count", scope: proxyconf.ScopeEvents},
		{method: http.MethodPost, path: "/api/events/bulk", scope: proxyconf.ScopeEvents},
		{method: http.MethodPost, path: "/api/testImpressions/beacon", scope: proxyconf.ScopeEvents},
		{method: http.MethodPost, path: "/api/metrics/config", scope: proxyconf.ScopeTelemetry},
		{method: http.MethodPost, path: "/api/metrics/usage", scope: proxyconf.ScopeTelemetry},
		{method: http.MethodPost, path: "/api/metrics/usage/beacon", scope: proxyconf.ScopeTelemetry},
	}
	for _, route := range routes {
		t.Run(route.method+" "+route.path, func(t *testing.T) {
			for _, tc := range []struct {
				name           string
				credentials    []string
				rawHeader      string
				wantStatus     int
				wantLookups    int32
				wantRetryAfter string
			}{
				{name: "unknown credential", credentials: []string{"unknown-secret"}, wantStatus: http.StatusUnauthorized},
				{name: "malformed credential", rawHeader: "Basic sdk-secret", wantStatus: http.StatusUnauthorized},
				{name: "missing credential", rawHeader: "", wantStatus: http.StatusUnauthorized},
				{name: "duplicate selectors", credentials: []string{"all-secret", "all-secret"}, wantStatus: http.StatusUnauthorized},
				{name: "conflicting selectors", credentials: []string{"all-secret", "unknown-secret"}, wantStatus: http.StatusUnauthorized},
				{name: "mismatched cell selectors", credentials: []string{"all-secret", "uninitialized-secret"}, wantStatus: http.StatusUnauthorized},
				{name: "forbidden scope", credentials: []string{forbiddenCredential(route.scope)}, wantStatus: http.StatusForbidden},
				{name: "uninitialized cell", credentials: []string{"uninitialized-secret"}, wantStatus: http.StatusServiceUnavailable, wantLookups: 1, wantRetryAfter: "1"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var dataAccess atomic.Int32
					var lookups atomic.Int32
					resolver := NewRequestResolver(registry, func(reference string) (any, bool) {
						lookups.Add(1)
						if reference != "cell-a" {
							return nil, false
						}
						return reference, true
					})
					router := gin.New()
					router.Handle(route.method, route.path,
						resolver.ResolveCredentials(route.scope),
						resolver.BindResolvedCell(),
						func(ctx *gin.Context) {
							dataAccess.Add(1)
							if ResolvedCellReference(ctx) != "cell-a" {
								t.Errorf("resolved peer cell %q", ResolvedCellReference(ctx))
							}
							ctx.Status(http.StatusNoContent)
						},
					)
					request := httptest.NewRequest(route.method, route.path, nil)
					if tc.rawHeader != "" {
						request.Header.Set("Authorization", tc.rawHeader)
					}
					for _, credential := range tc.credentials {
						request.Header.Add("Authorization", "Bearer "+credential)
					}
					response := httptest.NewRecorder()
					router.ServeHTTP(response, request)
					if response.Code != tc.wantStatus {
						t.Fatalf("status = %d, want %d; body = %q", response.Code, tc.wantStatus, response.Body.String())
					}
					if response.Header().Get("Retry-After") != tc.wantRetryAfter {
						t.Fatalf("Retry-After = %q, want %q", response.Header().Get("Retry-After"), tc.wantRetryAfter)
					}
					if dataAccess.Load() != 0 {
						t.Fatal("rejected request reached state, cache, listener, queue or other data access")
					}
					if lookups.Load() != tc.wantLookups {
						t.Fatalf("cell lookups = %d, want %d", lookups.Load(), tc.wantLookups)
					}
					if response.Body.Len() != 0 {
						t.Fatalf("rejected response exposed a payload: %q", response.Body.String())
					}
				})
			}

			t.Run("resolved exact cell", func(t *testing.T) {
				resolver := NewRequestResolver(registry, func(reference string) (any, bool) { return reference, reference == "cell-a" })
				router := gin.New()
				router.Handle(route.method, route.path, resolver.ResolveCredentials(route.scope), resolver.BindResolvedCell(), func(ctx *gin.Context) {
					runtime, ok := ResolvedCell(ctx)
					if !ok || runtime != "cell-a" {
						t.Fatalf("resolved runtime = %#v, %v", runtime, ok)
					}
					ctx.Status(http.StatusNoContent)
				})
				request := httptest.NewRequest(route.method, route.path, nil)
				request.Header.Set("Authorization", "Bearer all-secret")
				response := httptest.NewRecorder()
				router.ServeHTTP(response, request)
				if response.Code != http.StatusNoContent {
					t.Fatalf("valid resolved request status = %d", response.Code)
				}
			})
		})
	}
}

func forbiddenCredential(scope string) string {
	if scope == proxyconf.ScopeEvents {
		return "telemetry-secret"
	}
	return "events-secret"
}

// TestConflictingCredentialSelectorExactStatus is the focused OI10 contract proof; the matrix separately covers every route.
func TestConflictingCredentialSelectorExactStatus(t *testing.T) {
	gin.SetMode(gin.TestMode)
	registry, err := NewCredentialRegistry([]proxyconf.CredentialBinding{
		{Credential: "all-secret", CellReference: "cell-a", Scopes: proxyconf.ValidRouteScopes()},
		{Credential: "other-secret", CellReference: "cell-b", Scopes: proxyconf.ValidRouteScopes()},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name        string
		credentials []string
	}{
		{name: "duplicate selectors", credentials: []string{"all-secret", "all-secret"}},
		{name: "conflicting selectors", credentials: []string{"all-secret", "unknown-secret"}},
		{name: "mismatched cell selectors", credentials: []string{"all-secret", "other-secret"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dataAccess atomic.Int32
			var lookups atomic.Int32
			resolver := NewRequestResolver(registry, func(reference string) (any, bool) {
				lookups.Add(1)
				return reference, true
			})
			router := gin.New()
			router.GET("/api/splitChanges", resolver.ResolveCredentials(proxyconf.ScopeSDK), resolver.BindResolvedCell(), func(ctx *gin.Context) {
				dataAccess.Add(1)
				ctx.Status(http.StatusNoContent)
			})
			request := httptest.NewRequest(http.MethodGet, "/api/splitChanges", nil)
			for _, credential := range tc.credentials {
				request.Header.Add("Authorization", "Bearer "+credential)
			}
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			if response.Code != http.StatusUnauthorized || response.Body.Len() != 0 {
				t.Fatalf("rejected response = %d, body %q; want empty 401", response.Code, response.Body.String())
			}
			if dataAccess.Load() != 0 || lookups.Load() != 0 {
				t.Fatalf("rejected request accessed data or cell state: data %d, lookups %d", dataAccess.Load(), lookups.Load())
			}
		})
	}
}
