package admin

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	adminCommon "github.com/splitio/split-synchronizer/v5/splitio/admin/common"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/observability"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/controllers/middleware"

	"github.com/gin-gonic/gin"
	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/storage/mocks"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/application"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"
	"github.com/stretchr/testify/require"
)

type warningRecorder struct {
	warnings []string
}

func (r *warningRecorder) Error(msg ...interface{})   {}
func (r *warningRecorder) Info(msg ...interface{})    {}
func (r *warningRecorder) Debug(msg ...interface{})   {}
func (r *warningRecorder) Verbose(msg ...interface{}) {}
func (r *warningRecorder) Warning(msg ...interface{}) {
	r.warnings = append(r.warnings, fmt.Sprint(msg...))
}

func TestWarnIfAdminUnauthenticated(t *testing.T) {
	cases := []struct {
		name     string
		username string
		password string
		wantWarn bool
	}{
		{name: "both empty", username: "", password: "", wantWarn: true},
		{name: "only username", username: "u", password: "", wantWarn: true},
		{name: "only password", username: "", password: "p", wantWarn: true},
		{name: "both set", username: "u", password: "p", wantWarn: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &warningRecorder{}
			warnIfAdminUnauthenticated(rec, "0.0.0.0", 3010, tc.username, tc.password)

			if !tc.wantWarn {
				if len(rec.warnings) != 0 {
					t.Fatalf("expected no warning, got %d: %v", len(rec.warnings), rec.warnings)
				}
				return
			}

			if len(rec.warnings) != 1 {
				t.Fatalf("expected exactly 1 warning, got %d: %v", len(rec.warnings), rec.warnings)
			}
			msg := rec.warnings[0]
			for _, want := range []string{"/admin", "/info", "/shutdown", "admin-username", "admin-password", "0.0.0.0:3010"} {
				if !strings.Contains(msg, want) {
					t.Errorf("warning %q does not contain %q", msg, want)
				}
			}
		})
	}
}

func TestWarnIfAdminUnauthenticatedDoesNotLeakValues(t *testing.T) {
	rec := &warningRecorder{}
	warnIfAdminUnauthenticated(rec, "0.0.0.0", 3010, "", "s3cret-test-value")

	if len(rec.warnings) != 1 {
		t.Fatalf("expected exactly 1 warning, got %d", len(rec.warnings))
	}
	if strings.Contains(rec.warnings[0], "s3cret-test-value") {
		t.Errorf("warning leaks the password value: %q", rec.warnings[0])
	}
}

func TestWarnIfAdminUnauthenticatedNilLogger(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("unexpected panic with nil logger: %v", r)
		}
	}()
	warnIfAdminUnauthenticated(nil, "0.0.0.0", 3010, "", "")
}

// extSplitMock adds the error-reporting method the observability wrapper requires.
type extSplitMock struct {
	*mocks.MockSplitStorage
}

func (e *extSplitMock) UpdateWithErrors([]dtos.SplitDTO, []dtos.SplitDTO, int64) error { return nil }

// extSegmentMock adds the summary-reporting method the observability wrapper requires.
type extSegmentMock struct {
	*mocks.MockSegmentStorage
}

func (e *extSegmentMock) Size(string) (int, error) { return 0, nil }

func (e *extSegmentMock) UpdateWithSummary(string, *set.ThreadUnsafeSet, *set.ThreadUnsafeSet, int64) (int, int, error) {
	return 0, 0, nil
}

// newObservableTestStorages wraps minimal mock storages so the observability controller
// accepts them. NewServer rejects nil storages at construction time.
func newObservableTestStorages(logger *warningRecorder) (observability.ObservableSplitStorage, observability.ObservableSegmentStorage) {
	splitMock := &extSplitMock{MockSplitStorage: &mocks.MockSplitStorage{
		SplitNamesCall:         func() []string { return nil },
		SegmentNamesCall:       func() *set.ThreadUnsafeSet { return set.NewSet() },
		GetAllFlagSetNamesCall: func() []string { return nil },
	}}
	segmentMock := &extSegmentMock{MockSegmentStorage: &mocks.MockSegmentStorage{}}

	oSplit, err := observability.NewObservableSplitStorage(splitMock, logging.NewLogger(nil))
	if err != nil {
		panic(err)
	}
	oSegment, err := observability.NewObservableSegmentStorage(logging.NewLogger(nil), splitMock, segmentMock)
	if err != nil {
		panic(err)
	}
	return oSplit, oSegment
}

// newTestServerOptions returns Options with only the fields NewServer needs to build
// a router. Storages are left empty: the controllers only retain them at construction.
func newTestServerOptions(logger *warningRecorder, username, password string) *Options {
	splitStorage, segmentStorage := newObservableTestStorages(logger)
	return &Options{
		Storages: adminCommon.Storages{
			SplitStorage:   splitStorage,
			SegmentStorage: segmentStorage,
		},
		Host:     "127.0.0.1",
		Port:     3010,
		Name:     "test",
		Proxy:    false,
		Username: username,
		Password: password,
		Logger:   logger,
	}
}

func TestNewServerPreAuthTimeouts(t *testing.T) {
	server, err := NewServer(newTestServerOptions(&warningRecorder{}, "user", "password"))
	if err != nil {
		t.Fatalf("NewServer returned error: %v", err)
	}
	if got := server.server.ReadHeaderTimeout; got != 10*time.Second {
		t.Errorf("ReadHeaderTimeout = %s, want 10s", got)
	}
	if got := server.server.IdleTimeout; got != 60*time.Second {
		t.Errorf("IdleTimeout = %s, want 60s", got)
	}
	if got := server.server.WriteTimeout; got != 0 {
		t.Errorf("WriteTimeout = %s, want no write timeout for snapshot downloads", got)
	}
}

func TestNewServerWarnsWhenCredentialsUnset(t *testing.T) {
	rec := &warningRecorder{}
	if _, err := NewServer(newTestServerOptions(rec, "", "")); err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if len(rec.warnings) != 1 {
		t.Fatalf("expected exactly 1 warning from NewServer, got %d: %v", len(rec.warnings), rec.warnings)
	}
}

func TestNewServerNoWarningWhenCredentialsSet(t *testing.T) {
	rec := &warningRecorder{}
	if _, err := NewServer(newTestServerOptions(rec, "u", "p")); err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if len(rec.warnings) != 0 {
		t.Fatalf("expected no warning when credentials are set, got %v", rec.warnings)
	}
}

func TestNewServerRouteAuthBehaviour(t *testing.T) {
	cases := []struct {
		name       string
		username   string
		password   string
		auth       bool
		wantStatus int
	}{
		{name: "open without credentials", username: "", password: "", auth: false, wantStatus: http.StatusOK},
		{name: "401 without auth header", username: "u", password: "p", auth: false, wantStatus: http.StatusUnauthorized},
		{name: "200 with valid auth header", username: "u", password: "p", auth: true, wantStatus: http.StatusOK},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, err := NewServer(newTestServerOptions(&warningRecorder{}, tc.username, tc.password))
			if err != nil {
				t.Fatalf("NewServer: %v", err)
			}

			req := httptest.NewRequest(http.MethodGet, "/info/ping", nil)
			if tc.auth {
				req.SetBasicAuth(tc.username, tc.password)
			}
			resp := httptest.NewRecorder()
			srv.server.Handler.ServeHTTP(resp, req)

			if resp.Code != tc.wantStatus {
				t.Errorf("GET /info/ping status = %d, want %d", resp.Code, tc.wantStatus)
			}
		})
	}
}

// healthStubMonitor reports a healthy application for the health route.
type healthStubMonitor struct{}

func (healthStubMonitor) GetHealthStatus() application.HealthDto {
	return application.HealthDto{Healthy: true}
}
func (healthStubMonitor) NotifyEvent(int) {}
func (healthStubMonitor) Reset(int, int)  {}
func (healthStubMonitor) Start()          {}
func (healthStubMonitor) Stop()           {}

// healthStubRedisState is a StatusReporter stub; only its presence matters to the health route.
type healthStubRedisState struct{}

func (healthStubRedisState) Status() redisstate.Status { return redisstate.Status{Healthy: true} }

// healthStubBootReport is a BootReporter stub with a fixed boot report.
type healthStubBootReport struct{}

func (healthStubBootReport) BootReport() redisstate.BootReport {
	return redisstate.BootReport{Source: "redis", Reason: "stub"}
}

func TestAdminHealthBootReportGatedOnRedisState(t *testing.T) {
	cases := map[string]struct {
		redisState redisstate.StatusReporter
		wantRedis  bool
	}{
		"redis state disabled": {redisState: nil, wantRedis: false},
		"redis state enabled":  {redisState: healthStubRedisState{}, wantRedis: true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			rec := &warningRecorder{}
			opts := newTestServerOptions(rec, "", "")
			opts.HcAppMonitor = healthStubMonitor{}
			opts.Storages.RedisState = c.redisState
			opts.Storages.BootReport = healthStubBootReport{}
			srv, err := NewServer(opts)
			if err != nil {
				t.Fatalf("NewServer: %v", err)
			}

			resp := httptest.NewRecorder()
			srv.server.Handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/health/application", nil))

			if resp.Code != http.StatusOK {
				t.Fatalf("status %d, want 200", resp.Code)
			}
			body := resp.Body.String()
			if got := strings.Contains(body, `"redis"`); got != c.wantRedis {
				t.Fatalf("redis key present=%v, want %v; body: %s", got, c.wantRedis, body)
			}
		})
	}
}

type adminCellSnapshotProviderFunc func(context.Context, string) (adminCommon.CellSnapshotSource, error)

func (f adminCellSnapshotProviderFunc) CellSnapshot(ctx context.Context, reference string) (adminCommon.CellSnapshotSource, error) {
	return f(ctx, reference)
}

type adminCellHealthProviderFunc func() []adminCommon.CellHealth

func (f adminCellHealthProviderFunc) CellHealth() []adminCommon.CellHealth { return f() }

func TestNewServerCellSnapshotRequiresAuthAndReference(t *testing.T) {
	provider := adminCellSnapshotProviderFunc(func(context.Context, string) (adminCommon.CellSnapshotSource, error) {
		return adminCommon.CellSnapshotSource{}, errors.New("not reached")
	})
	for _, testCase := range []struct {
		name      string
		configure func(*Options)
	}{
		{name: "missing authentication", configure: func(options *Options) {
			options.CellSnapshotReference = func(*gin.Context) string { return "cell-a" }
		}},
		{name: "missing authenticated reference", configure: func(options *Options) {
			options.CellSnapshotAuth = func(ctx *gin.Context) { ctx.Next() }
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			options := newTestServerOptions(&warningRecorder{}, "", "")
			options.CellSnapshotProvider = provider
			testCase.configure(options)
			if _, err := NewServer(options); err == nil {
				t.Fatal("NewServer accepted a cell snapshot provider without complete authentication wiring")
			}
		})
	}
}

func TestNewServerCellRoutesUseSeparateAuthentication(t *testing.T) {
	options := newTestServerOptions(&warningRecorder{}, "admin", "password")
	options.HcAppMonitor = healthStubMonitor{}
	providerCalls := 0
	providerReference := ""
	options.CellSnapshotProvider = adminCellSnapshotProviderFunc(func(_ context.Context, reference string) (adminCommon.CellSnapshotSource, error) {
		providerCalls++
		providerReference = reference
		return adminCommon.CellSnapshotSource{}, errors.New("provider secret")
	})
	registry, err := middleware.NewCredentialRegistry([]pconf.CredentialBinding{
		{Credential: "sdk-secret", CellReference: "cell-a", Scopes: []string{pconf.ScopeSDK}},
		{Credential: "events-secret", CellReference: "cell-a", Scopes: []string{pconf.ScopeEvents}},
	}, nil)
	require.NoError(t, err)
	resolver := middleware.NewRequestResolver(registry, nil)
	options.CellSnapshotAuth = resolver.ResolveCredentials(pconf.ScopeSDK)
	options.CellSnapshotReference = middleware.ResolvedCellReference
	options.CellHealthProvider = adminCellHealthProviderFunc(func() []adminCommon.CellHealth {
		return []adminCommon.CellHealth{{Cell: "cell-a", Ready: true}}
	})

	server, err := NewServer(options)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	request := func(path, authorization string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		response := httptest.NewRecorder()
		server.server.Handler.ServeHTTP(response, req)
		return response
	}

	cellResponse := request("/admin/cells/cell-a/snapshot", "Bearer sdk-secret")
	if cellResponse.Code != http.StatusInternalServerError {
		t.Fatalf("cell snapshot without Basic Auth status = %d, want provider result 500", cellResponse.Code)
	}
	if providerCalls != 1 || providerReference != "cell-a" {
		t.Fatalf("provider calls/reference = %d/%q, want 1/cell-a", providerCalls, providerReference)
	}
	if strings.Contains(cellResponse.Body.String(), "provider secret") {
		t.Fatalf("cell snapshot response leaked provider error: %s", cellResponse.Body.String())
	}

	basicOnly := request("/admin/cells/cell-a/snapshot", "Basic YWRtaW46cGFzc3dvcmQ=")
	if basicOnly.Code != http.StatusUnauthorized || providerCalls != 1 {
		t.Fatalf("Basic Auth replaced cell Bearer auth: status/calls = %d/%d", basicOnly.Code, providerCalls)
	}
	forbiddenScope := request("/admin/cells/cell-a/snapshot", "Bearer events-secret")
	if forbiddenScope.Code != http.StatusForbidden || providerCalls != 1 {
		t.Fatalf("non-SDK scope status/calls = %d/%d, want 403/1", forbiddenScope.Code, providerCalls)
	}
	unknownCredential := request("/admin/cells/cell-a/snapshot", "Bearer unknown")
	if unknownCredential.Code != http.StatusUnauthorized || providerCalls != 1 {
		t.Fatalf("unknown credential status/calls = %d/%d, want 401/1", unknownCredential.Code, providerCalls)
	}
	wrongScope := request("/admin/cells/cell-b/snapshot", "Bearer sdk-secret")
	if wrongScope.Code != http.StatusForbidden || providerCalls != 1 {
		t.Fatalf("wrong cell scope status/calls = %d/%d, want 403/1", wrongScope.Code, providerCalls)
	}

	healthWithoutBasic := request("/admin/health/cells", "")
	if healthWithoutBasic.Code != http.StatusUnauthorized {
		t.Fatalf("cell health without Basic Auth status = %d, want 401", healthWithoutBasic.Code)
	}
	healthWithBasic := request("/admin/health/cells", "Basic YWRtaW46cGFzc3dvcmQ=")
	if healthWithBasic.Code != http.StatusOK {
		t.Fatalf("cell health with Basic Auth status = %d, want 200", healthWithBasic.Code)
	}
	wantHealth := `[{"cell":"cell-a","ready":true,"serving":false,"degraded":false,"restartRequired":false,"lastError":"","lastSuccess":null}]`
	if strings.TrimSpace(healthWithBasic.Body.String()) != wantHealth {
		t.Fatalf("cell health body = %s, want %s", healthWithBasic.Body.String(), wantHealth)
	}
	if rootHealth := request("/health/cells", ""); rootHealth.Code != http.StatusNotFound {
		t.Fatalf("root /health/cells status = %d, want 404", rootHealth.Code)
	}
	if legacy := request("/admin/snapshot", "Basic YWRtaW46cGFzc3dvcmQ="); legacy.Code != http.StatusNotFound {
		t.Fatalf("nil legacy snapshot route status = %d, want 404", legacy.Code)
	}
	if rootApplication := request("/health/application", ""); rootApplication.Code != http.StatusOK {
		t.Fatalf("existing root application health status = %d, want 200", rootApplication.Code)
	}
}

func TestAdminServerShutdownDrainsRequests(t *testing.T) {
	requestStarted := make(chan struct{})
	releaseRequest := make(chan struct{})
	admin := &AdminServer{server: &http.Server{Handler: http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/probe" { // answer intake probes so only the in-flight request blocks
			response.WriteHeader(http.StatusNoContent)
			return
		}
		close(requestStarted)
		<-releaseRequest
		response.WriteHeader(http.StatusNoContent)
	})}}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	serveDone := make(chan error, 1)
	go func() { serveDone <- admin.server.Serve(listener) }()
	url := "http://" + listener.Addr().String()
	requestDone := make(chan error, 1)
	go func() {
		response, err := http.Get(url)
		if err == nil {
			err = response.Body.Close()
		}
		requestDone <- err
	}()
	select {
	case <-requestStarted:
	case <-time.After(time.Second):
		t.Fatal("request did not reach the admin handler")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- admin.Shutdown(ctx) }()
	freshClient := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	require.Eventually(t, func() bool {
		response, err := freshClient.Get(url + "/probe")
		if err != nil {
			return true
		}
		_ = response.Body.Close()
		return false
	}, time.Second, 5*time.Millisecond, "admin shutdown must close new intake")
	select {
	case err := <-shutdownDone:
		t.Fatalf("admin shutdown returned before request drain: %v", err)
	default:
	}
	close(releaseRequest)
	require.NoError(t, <-requestDone)
	require.NoError(t, <-shutdownDone)
	require.ErrorIs(t, <-serveDone, http.ErrServerClosed)
}
