package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/service"
	"github.com/splitio/go-split-commons/v10/service/api/specs"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/caching"
	proxyconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/controllers/middleware"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/flagsets"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	psmocks "github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/mocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type testCellRuntime struct {
	mu                         sync.Mutex
	identity                   caching.GenerationIdentity
	cursors                    caching.CursorBounds
	deps                       SDKDependencies
	pins                       []caching.GenerationIdentity
	releases                   int
	reads                      atomic.Int32
	onRead                     func()
	onPin                      func()
	onRelease                  func()
	releaseErr                 error
	baseOnly                   bool
	invalidGenerationSelection bool
	controller                 *SdkServerController
	admission                  *middleware.CellAdmission
	responses                  map[uint64]*caching.ResponseMap
	exitProbe                  chan controllerExitProbe
	onPermit                   func(*middleware.CellPermit)
	responseContentType        string
}

type testGenerationPin struct {
	runtime   *testCellRuntime
	identity  caching.GenerationIdentity
	cursors   caching.CursorBounds
	deps      SDKDependencies
	responses *caching.ResponseMap
	once      sync.Once
}

func (p *testGenerationPin) Identity() caching.GenerationIdentity {
	return p.identity
}

func (p *testGenerationPin) UpperCursors() caching.CursorBounds {
	bounds := make(caching.CursorBounds, len(p.cursors))
	for name, cursor := range p.cursors {
		bounds[name] = cursor
	}
	return bounds
}

func (p *testGenerationPin) Responses() *caching.ResponseMap {
	return p.responses
}

func (r *testCellRuntime) responsesForGenerationLocked(generation uint64) *caching.ResponseMap {
	responses := r.responses[generation]
	if responses == nil {
		responses = caching.NewResponseMap(64, 1<<20)
		r.responses[generation] = responses
	}
	return responses
}

func (r *testCellRuntime) responsesForGeneration(generation uint64) *caching.ResponseMap {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.responsesForGenerationLocked(generation)
}

func (f cellRouterFixture) cachedResponseCount(runtime *testCellRuntime) int {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	count := 0
	for _, responses := range runtime.responses {
		entries, _ := responses.Stats()
		count += entries
	}
	return count
}

func (p *testGenerationPin) SDKDependencies() SDKDependencies {
	return p.deps
}

func (p *testGenerationPin) Release() error {
	p.once.Do(func() {
		p.runtime.mu.Lock()
		p.runtime.releases++
		onRelease := p.runtime.onRelease
		p.runtime.mu.Unlock()
		if onRelease != nil {
			onRelease()
		}
	})
	p.runtime.mu.Lock()
	defer p.runtime.mu.Unlock()
	return p.runtime.releaseErr
}

type baseOnlyGenerationPin struct {
	GenerationPin
}

func (r *testCellRuntime) Pin(ctx context.Context) (GenerationPin, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.pins = append(r.pins, r.identity)
	pin := GenerationPin(&testGenerationPin{runtime: r, identity: r.identity, cursors: make(caching.CursorBounds, len(r.cursors)), deps: r.deps, responses: r.responsesForGenerationLocked(r.identity.Generation)})
	baseOnly := r.baseOnly
	onPin := r.onPin
	for name, cursor := range r.cursors {
		pin.(*testGenerationPin).cursors[name] = cursor
	}
	r.mu.Unlock()
	if onPin != nil {
		onPin()
	}
	if baseOnly {
		return baseOnlyGenerationPin{GenerationPin: pin}, nil
	}
	return pin, nil
}

func (r *testCellRuntime) identitySnapshot() caching.GenerationIdentity {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.identity
}

func (r *testCellRuntime) setIdentity(identity caching.GenerationIdentity) {
	r.mu.Lock()
	r.identity = identity
	r.mu.Unlock()
}

func (r *testCellRuntime) counts() (int, int, []caching.GenerationIdentity) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pins), r.releases, append([]caching.GenerationIdentity(nil), r.pins...)
}

func newSplitCellRuntime(cell string, generation uint64) *testCellRuntime {
	runtime := &testCellRuntime{
		identity:  caching.GenerationIdentity{Cell: cell, Generation: generation, Revision: 1, Spec: specs.FLAG_V1_3},
		cursors:   caching.CursorBounds{"flags": 1, "rules": 1},
		responses: make(map[uint64]*caching.ResponseMap),
	}
	splits := &psmocks.ProxySplitStorageMock{}
	splits.On("ChangesSince", int64(-1), []string(nil)).
		Return(&dtos.SplitChangesDTO{Since: -1, Till: int64(generation), Splits: []dtos.SplitDTO{}}, nil).
		Run(func(mock.Arguments) {
			runtime.reads.Add(1)
			if runtime.onRead != nil {
				runtime.onRead()
			}
		})
	for _, selection := range [][]string{{"a"}, {"b"}, {"a", "b"}} {
		splits.On("ChangesSince", int64(-1), selection).
			Return(&dtos.SplitChangesDTO{Since: -1, Till: int64(generation), Splits: []dtos.SplitDTO{}}, nil).
			Run(func(mock.Arguments) { runtime.reads.Add(1) })
	}
	ruleBased := &psmocks.MockProxyRuleBasedSegmentStorage{}
	ruleBased.On("ChangesSince", int64(-1)).Return(&dtos.RuleBasedSegmentsDTO{}, nil)
	runtime.deps = SDKDependencies{
		SplitStorage:            splits,
		RuleBasedSegmentStorage: ruleBased,
		FlagSetMatcher:          flagsets.NewMatcher(false, nil),
		SpecVersion:             specs.FLAG_V1_3,
	}
	return runtime
}

type cellRequestObserver struct {
	mu     sync.Mutex
	events []string
	keys   []caching.GenerationKey
}

func (o *cellRequestObserver) record(event string) {
	o.mu.Lock()
	o.events = append(o.events, event)
	o.mu.Unlock()
}

func (o *cellRequestObserver) recordKey(key caching.GenerationKey) {
	o.mu.Lock()
	o.keys = append(o.keys, key)
	o.mu.Unlock()
}

func (o *cellRequestObserver) snapshot() ([]string, []caching.GenerationKey) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.events...), append([]caching.GenerationKey(nil), o.keys...)
}

type cellRouterFixture struct {
	router    *gin.Engine
	admission *middleware.CellAdmission
	coalescer *caching.Coalescer
	observer  *cellRequestObserver
}

func newCellRouterFixture(t *testing.T, runtimes map[string]*testCellRuntime, requestLimit int64) cellRouterFixture {
	t.Helper()
	return newCellRouterFixtureWithOptions(t, runtimes, requestLimit, 1<<20, logging.NewLogger(nil))
}

func newCellRouterFixtureWithOptions(t *testing.T, runtimes map[string]*testCellRuntime, requestLimit, byteLimit int64, logger logging.LoggerInterface) cellRouterFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	registry, err := middleware.NewCredentialRegistry([]proxyconf.CredentialBinding{
		{Credential: "sdk-a", CellReference: "cell-a", Scopes: []string{proxyconf.ScopeSDK}},
		{Credential: "sdk-b", CellReference: "cell-b", Scopes: []string{proxyconf.ScopeSDK}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	resolver := middleware.NewRequestResolver(registry, func(reference string) (any, bool) {
		runtime, ok := runtimes[reference]
		return runtime, ok
	})
	admission, err := middleware.NewCellAdmission(middleware.CellAdmissionLimits{Requests: requestLimit, Bytes: byteLimit})
	if err != nil {
		t.Fatal(err)
	}
	coalescer, err := caching.NewCoalescer(caching.CoalescerLimits{MaxFlights: 32, MaxWaiters: 32})
	if err != nil {
		t.Fatal(err)
	}
	controller := NewSdkServerController(logger, nil, nil, nil, nil, flagsets.NewMatcher(false, nil), nil, specs.FLAG_V1_3)
	if configured := runtimes["cell-a"]; configured != nil && configured.controller != nil {
		controller = configured.controller
	}
	observer := &cellRequestObserver{}
	router := gin.New()
	router.Use(gin.RecoveryWithWriter(io.Discard))
	router.NoRoute(resolver.ResolveCredentials(""), func(ctx *gin.Context) { ctx.Status(http.StatusNotFound) })
	router.GET("/health", func(ctx *gin.Context) { ctx.Status(http.StatusNoContent) })
	router.GET("/admin/health", func(ctx *gin.Context) { ctx.Status(http.StatusNoContent) })
	api := router.Group("/api")
	api.Use(resolver.ResolveCredentials(proxyconf.ScopeSDK))
	api.Use(resolver.BindResolvedCell())
	api.Use(admission.Middleware())
	api.Use(func(ctx *gin.Context) {
		observer.record("admission")
		cell := middleware.ResolvedCellReference(ctx)
		configured := runtimes[cell]
		if configured != nil && configured.onPermit != nil {
			if permit, ok := middleware.CellPermitFromContext(ctx); ok {
				configured.onPermit(permit)
			}
		}
		if configured != nil && configured.exitProbe != nil {
			defer func() {
				_, charged := admission.Usage(cell)
				probe := controllerExitProbe{charged: charged}
				for _, err := range ctx.Errors {
					probe.errors = append(probe.errors, err.Err)
				}
				configured.exitProbe <- probe
			}()
		}
		ctx.Next()
	})
	api.Use(PinResolvedGeneration(logger))
	api.Use(func(ctx *gin.Context) {
		observer.record("pin")
		ctx.Next()
	})
	api.Use(CacheGenerationResponses(coalescer, logger))
	api.Use(func(ctx *gin.Context) {
		if configured := runtimes["cell-a"]; configured != nil && configured.invalidGenerationSelection {
			ctx.Set(generationFlagSetsContextKey, "invalid")
		}
		if value, ok := ctx.Get(generationKeyContextKey); ok {
			observer.recordKey(value.(caching.GenerationKey))
		}
		observer.record("handler")
		cell := middleware.ResolvedCellReference(ctx)
		if configured := runtimes[cell]; configured != nil && configured.responseContentType != "" {
			ctx.Writer.Header().Set("Content-Type", configured.responseContentType)
		}
		ctx.Next()
	})
	controller.Register(api)
	api.GET("/flush", func(ctx *gin.Context) {
		ctx.String(http.StatusOK, "flush")
		ctx.Writer.Flush()
	})
	return cellRouterFixture{router: router, admission: admission, coalescer: coalescer, observer: observer}
}

func cellRequest(method, path, credential string) *http.Request {
	request := httptest.NewRequest(method, path, nil)
	request.Header.Set("Authorization", "Bearer "+credential)
	return request
}

func TestUnknownRouteNotFound(t *testing.T) {
	runtimeA := newSplitCellRuntime("cell-a", 1)
	fixture := newCellRouterFixture(t, map[string]*testCellRuntime{"cell-a": runtimeA}, 2)
	response := httptest.NewRecorder()
	fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, "/api/not-a-route", "sdk-a"))
	if response.Code != http.StatusNotFound {
		t.Fatalf("unknown route status = %d", response.Code)
	}
	if pins, _, _ := runtimeA.counts(); pins != 0 || runtimeA.reads.Load() != 0 {
		t.Fatalf("unknown route touched cell state: pins %d, reads %d", pins, runtimeA.reads.Load())
	}
	if fixture.cachedResponseCount(runtimeA) != 0 || fixture.coalescer.Stats().Flights != 0 {
		t.Fatal("unknown route touched cache or flight state")
	}
	response = httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/api/not-a-route", nil)
	request.Header.Add("Authorization", "Bearer sdk-a")
	request.Header.Add("Authorization", "Bearer sdk-a")
	fixture.router.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("malformed selectors on unknown route status = %d", response.Code)
	}
}

type releaseCheckingWriter struct {
	*httptest.ResponseRecorder
	runtime        *testCellRuntime
	admission      *middleware.CellAdmission
	t              *testing.T
	writes         int
	releaseSeen    bool
	readsAtRelease int32
}

func (w *releaseCheckingWriter) checkRelease() {
	_, releases, _ := w.runtime.counts()
	requests, _ := w.admission.Usage("cell-a")
	if releases != 1 || requests != 1 {
		w.t.Errorf("client write pin/permit state: releases %d, admissions %d", releases, requests)
	}
	reads := w.runtime.reads.Load()
	if !w.releaseSeen {
		w.releaseSeen = true
		w.readsAtRelease = reads
	} else if reads != w.readsAtRelease {
		w.t.Errorf("storage reads after pin release: before %d, after %d", w.readsAtRelease, reads)
	}
}

func (w *releaseCheckingWriter) Write(body []byte) (int, error) {
	w.checkRelease()
	w.writes++
	return w.ResponseRecorder.Write(body)
}

func (w *releaseCheckingWriter) WriteHeader(status int) {
	w.checkRelease()
	w.ResponseRecorder.WriteHeader(status)
}

type recordingLogger struct {
	mu      sync.Mutex
	entries []string
}

func (l *recordingLogger) record(msg ...interface{}) {
	l.mu.Lock()
	l.entries = append(l.entries, fmt.Sprint(msg...))
	l.mu.Unlock()
}

func (l *recordingLogger) Error(msg ...interface{})   { l.record(msg...) }
func (l *recordingLogger) Warning(msg ...interface{}) { l.record(msg...) }
func (l *recordingLogger) Info(msg ...interface{})    { l.record(msg...) }
func (l *recordingLogger) Debug(msg ...interface{})   { l.record(msg...) }
func (l *recordingLogger) Verbose(msg ...interface{}) { l.record(msg...) }

func (l *recordingLogger) contains(value string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Contains(strings.Join(l.entries, "\n"), value)
}

// containsEntry reports whether one log entry holds every value.
func (l *recordingLogger) containsEntry(values ...string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.ContainsFunc(l.entries, func(entry string) bool {
		return !slices.ContainsFunc(values, func(value string) bool { return !strings.Contains(entry, value) })
	})
}

func (l *recordingLogger) count(value string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	count := 0
	for _, entry := range l.entries {
		if strings.Contains(entry, value) {
			count++
		}
	}
	return count
}

func assertGenerationDiagnostic(t *testing.T, logger *recordingLogger, cause string) {
	t.Helper()
	if got := logger.count(cause); got != 1 {
		t.Errorf("diagnostic cause %q logged %d times, want once; entries %v", cause, got, logger.entries)
	}
	if !logger.containsEntry(cause, "/api/splitChanges", "cell-a") {
		t.Errorf("diagnostic lacks route or opaque cell identity: %v", logger.entries)
	}
	if logger.contains("sdk-a") || logger.contains("Authorization") || logger.contains("since=-1") {
		t.Errorf("diagnostic leaked request credentials or raw query: %v", logger.entries)
	}
}

func TestSDKHandlersPinResolvedGeneration(t *testing.T) {
	runtimeA := newSplitCellRuntime("cell-a", 1)
	runtimeB := newSplitCellRuntime("cell-b", 9)
	runtimeA.onRead = func() {
		next := runtimeA.identitySnapshot()
		next.Generation++
		runtimeA.setIdentity(next)
	}
	fixture := newCellRouterFixture(t, map[string]*testCellRuntime{"cell-a": runtimeA, "cell-b": runtimeB}, 2)
	writer := &releaseCheckingWriter{ResponseRecorder: httptest.NewRecorder(), runtime: runtimeA, admission: fixture.admission, t: t}
	fixture.router.ServeHTTP(writer, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
	if writer.Code != http.StatusOK || writer.writes == 0 {
		t.Fatalf("splitChanges response = %d, writes %d, body %q", writer.Code, writer.writes, writer.Body.String())
	}
	pinsA, releasesA, identitiesA := runtimeA.counts()
	pinsB, releasesB, _ := runtimeB.counts()
	if pinsA != 1 || releasesA != 1 || len(identitiesA) != 1 || identitiesA[0].Generation != 1 {
		t.Fatalf("cell-a pins/releases = %d/%d, identities %#v", pinsA, releasesA, identitiesA)
	}
	if pinsB != 0 || releasesB != 0 {
		t.Fatalf("resolved request touched peer cell: pins %d, releases %d", pinsB, releasesB)
	}
	if runtimeA.reads.Load() != 1 {
		t.Fatalf("store reads = %d, want one pinned read", runtimeA.reads.Load())
	}
	if fixture.cachedResponseCount(runtimeA) != 1 {
		t.Fatalf("generation-fenced insertions = %d, want one", fixture.cachedResponseCount(runtimeA))
	}
	if requests, bytes := fixture.admission.Usage("cell-a"); requests != 0 || bytes != 0 {
		t.Fatalf("completed request retained admission: %d requests, %d bytes", requests, bytes)
	}
	testSDKHandlersPinResolvedGenerationDependencyFailures(t)
}

func TestGenerationPinReleasedBeforeSlowWrite(t *testing.T) {
	runtime := newSplitCellRuntime("cell-a", 1)
	fixture := newCellRouterFixture(t, map[string]*testCellRuntime{"cell-a": runtime}, 1)
	started := make(chan struct{}, 1)
	releaseWriter := make(chan struct{})
	writer := &channelBlockingWriter{ResponseRecorder: httptest.NewRecorder(), started: started, release: releaseWriter}
	done := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(releaseWriter) }) }
	go func() {
		defer close(done)
		fixture.router.ServeHTTP(writer, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
	}()
	defer func() { unblock(); <-done }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("response write did not start")
	}
	_, releases, _ := runtime.counts()
	requests, _ := fixture.admission.Usage("cell-a")
	require.Equal(t, 1, releases, "generation pin must be released before the blocked write")
	require.Equal(t, int64(1), requests, "admission permit must remain held through the write")
	unblock()
	<-done
	_, releases, _ = runtime.counts()
	require.Equal(t, 1, releases, "deferred cleanup must be exact-once")
	requests, bytes := fixture.admission.Usage("cell-a")
	require.Zero(t, requests)
	require.Zero(t, bytes)
}

func newAllRouteCellRuntime() *testCellRuntime {
	runtime := newSplitCellRuntime("cell-a", 1)
	segments := &psmocks.ProxySegmentStorageMock{}
	segments.On("SegmentsFor", "user").Return([]string{}, nil).
		Run(func(mock.Arguments) { runtime.reads.Add(1) })
	segments.On("ChangesSince", "segment", int64(-1)).Return(&dtos.SegmentChangesDTO{}, nil).
		Run(func(mock.Arguments) { runtime.reads.Add(1) })
	largeSegments := &psmocks.ProxyLargeSegmentStorageMock{}
	largeSegments.On("LargeSegmentsForUser", "user").Return([]string{}).
		Run(func(mock.Arguments) { runtime.reads.Add(1) })
	ruleBased := &psmocks.MockProxyRuleBasedSegmentStorage{}
	ruleBased.On("ChangesSince", int64(-1)).Return(&dtos.RuleBasedSegmentsDTO{}, nil).
		Run(func(mock.Arguments) { runtime.reads.Add(1) })
	runtime.deps.SegmentStorage = segments
	runtime.deps.LargeSegmentStorage = largeSegments
	runtime.deps.RuleBasedSegmentStorage = ruleBased
	return runtime
}

func TestAllPinnedRoutesReleasePinBeforeWrite(t *testing.T) {
	newFixture := func(t *testing.T) (*testCellRuntime, cellRouterFixture) {
		runtime := newAllRouteCellRuntime()
		return runtime, newCellRouterFixture(t, map[string]*testCellRuntime{"cell-a": runtime}, 1)
	}
	warmBodySize := func(t *testing.T, acceptEncoding string) int64 {
		t.Helper()
		_, fixture := newFixture(t)
		request := cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a")
		if acceptEncoding != "" {
			request.Header.Set("Accept-Encoding", acceptEncoding)
		}
		response := httptest.NewRecorder()
		fixture.router.ServeHTTP(response, request)
		require.Equal(t, http.StatusOK, response.Code)
		require.NotEmpty(t, response.Body)
		return int64(response.Body.Len())
	}
	responseSize := measuredIdentityGenerationResponseSize(t)
	testCases := []struct {
		name           string
		target         string
		acceptEncoding string
		wantStatus     int
		wantEmptyBody  bool
		blockHeader    bool
		setup          func(*testing.T) (*testCellRuntime, cellRouterFixture)
	}{
		{name: "splitChanges success", target: "/api/splitChanges?since=-1", wantStatus: http.StatusOK},
		{name: "segmentChanges success", target: "/api/segmentChanges/segment?since=-1", wantStatus: http.StatusOK},
		{name: "mySegments success", target: "/api/mySegments/user", wantStatus: http.StatusOK},
		{name: "memberships success", target: "/api/memberships/user", wantStatus: http.StatusOK},
		{name: "key error", target: "/api/splitChanges?since=-1&sets=a&sets=b", wantStatus: http.StatusBadRequest, wantEmptyBody: true, blockHeader: true},
		{
			name: "cache charge error", target: "/api/splitChanges?since=-1", wantStatus: http.StatusServiceUnavailable, wantEmptyBody: true, blockHeader: true,
			setup: func(t *testing.T) (*testCellRuntime, cellRouterFixture) {
				runtime, warmFixture := newFixture(t)
				warm := httptest.NewRecorder()
				warmFixture.router.ServeHTTP(warm, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
				require.Equal(t, http.StatusOK, warm.Code)
				return runtime, newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 1, responseSize-1, logging.NewLogger(nil))
			},
		},
		{
			name: "coalescer insertion charge error", target: "/api/splitChanges?since=-1", wantStatus: http.StatusServiceUnavailable, wantEmptyBody: true, blockHeader: true,
			setup: func(t *testing.T) (*testCellRuntime, cellRouterFixture) {
				runtime := newAllRouteCellRuntime()
				return runtime, newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 1, warmBodySize(t, ""), logging.NewLogger(nil))
			},
		},
		{
			name: "final response charge error", target: "/api/splitChanges?since=-1", acceptEncoding: "gzip;q=0", wantStatus: http.StatusServiceUnavailable, wantEmptyBody: true, blockHeader: true,
			setup: func(t *testing.T) (*testCellRuntime, cellRouterFixture) {
				runtime := newAllRouteCellRuntime()
				return runtime, newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 1, warmBodySize(t, "gzip;q=0"), logging.NewLogger(nil))
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			setup := newFixture
			if tc.setup != nil {
				setup = tc.setup
			}
			runtime, fixture := setup(t)
			beforePins, beforeReleases, _ := runtime.counts()
			beforeReads := runtime.reads.Load()
			var readsAtRelease atomic.Int32
			readsAtRelease.Store(beforeReads)
			runtime.onRelease = func() { readsAtRelease.Store(runtime.reads.Load()) }
			started := make(chan struct{}, 1)
			releaseWrite := make(chan struct{})
			writer := &channelBlockingWriter{ResponseRecorder: httptest.NewRecorder(), started: started, release: releaseWrite, blockHeader: tc.blockHeader}
			request := cellRequest(http.MethodGet, tc.target, "sdk-a")
			if tc.acceptEncoding != "" {
				request.Header.Set("Accept-Encoding", tc.acceptEncoding)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				fixture.router.ServeHTTP(writer, request)
			}()
			var once sync.Once
			unblock := func() { once.Do(func() { close(releaseWrite) }) }
			defer func() { unblock(); <-done }()
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("client response did not reach its blocked write")
			}
			pins, releases, _ := runtime.counts()
			require.Equal(t, beforePins+1, pins)
			require.Equal(t, beforeReleases+1, releases, "pin must be released before the client write")
			requests, _ := fixture.admission.Usage("cell-a")
			require.Equal(t, int64(1), requests, "admission permit must remain held through the write")
			require.Equal(t, readsAtRelease.Load(), runtime.reads.Load(), "storage read followed pin release")
			unblock()
			<-done
			pins, releases, _ = runtime.counts()
			require.Equal(t, beforePins+1, pins)
			require.Equal(t, beforeReleases+1, releases, "deferred cleanup must be exact-once")
			require.Equal(t, readsAtRelease.Load(), runtime.reads.Load(), "storage read followed the client write")
			require.Equal(t, tc.wantStatus, writer.Code)
			if tc.wantEmptyBody {
				require.Empty(t, writer.Body.String())
			} else {
				require.NotEmpty(t, writer.Body.String())
			}
			requests, bytes := fixture.admission.Usage("cell-a")
			require.Zero(t, requests)
			require.Zero(t, bytes)
		})
	}
}

func TestNewGenerationSeesNoOldResponse(t *testing.T) {
	runtime := newSplitCellRuntime("cell-a", 1)
	fixture := newCellRouterFixture(t, map[string]*testCellRuntime{"cell-a": runtime}, 1)
	path := "/api/splitChanges?since=-1&s=1.3"
	first := httptest.NewRecorder()
	fixture.router.ServeHTTP(first, cellRequest(http.MethodGet, path, "sdk-a"))
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	require.Equal(t, int64(1), decodeRuleChanges(t, first).FeatureFlags.Till)

	next := runtime.identitySnapshot()
	next.Generation++
	runtime.setIdentity(next)
	replacement := &psmocks.ProxySplitStorageMock{}
	replacement.On("ChangesSince", int64(-1), []string(nil)).Return(&dtos.SplitChangesDTO{Since: -1, Till: 2, Splits: []dtos.SplitDTO{}}, nil).Run(func(mock.Arguments) { runtime.reads.Add(1) }).Once()
	runtime.deps.SplitStorage = replacement
	second := httptest.NewRecorder()
	fixture.router.ServeHTTP(second, cellRequest(http.MethodGet, path, "sdk-a"))
	require.Equal(t, http.StatusOK, second.Code, second.Body.String())
	require.Equal(t, int64(2), decodeRuleChanges(t, second).FeatureFlags.Till)
	require.Equal(t, int32(2), runtime.reads.Load(), "new generation reused the old response")
	require.Equal(t, 2, fixture.cachedResponseCount(runtime))
}

func testSDKHandlersPinResolvedGenerationDependencyFailures(t *testing.T) {
	t.Run("invalid effective selection falls back to pinned matcher", func(t *testing.T) {
		serve := func(invalid bool) (*testCellRuntime, cellRouterFixture, *httptest.ResponseRecorder) {
			runtime := newSplitCellRuntime("cell-a", 1)
			runtime.invalidGenerationSelection = invalid
			runtime.deps.FlagSetMatcher = flagsets.NewMatcher(true, []string{"a"})
			fixture := newCellRouterFixture(t, map[string]*testCellRuntime{"cell-a": runtime}, 1)
			response := httptest.NewRecorder()
			fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, "/api/splitChanges?since=-1&sets=unsupported,a", "sdk-a"))
			return runtime, fixture, response
		}
		_, baselineFixture, baselineResponse := serve(false)
		runtime, fixture, response := serve(true)
		require.Equal(t, http.StatusOK, baselineResponse.Code)
		require.Equal(t, http.StatusOK, response.Code)
		require.Equal(t, baselineResponse.Body.String(), response.Body.String())
		require.Equal(t, int32(1), runtime.reads.Load())
		_, baselineKeys := baselineFixture.observer.snapshot()
		_, keys := fixture.observer.snapshot()
		require.Len(t, baselineKeys, 1)
		require.Len(t, keys, 1)
		require.Equal(t, baselineKeys[0], keys[0])
		require.Equal(t, "a", keys[0].Selection)
		storage := runtime.deps.SplitStorage.(*psmocks.ProxySplitStorageMock)
		require.Len(t, storage.Calls, 1)
		require.Equal(t, "ChangesSince", storage.Calls[0].Method)
		require.Equal(t, []string{"a"}, storage.Calls[0].Arguments.Get(1))
		pins, releases, _ := runtime.counts()
		require.Equal(t, 1, pins)
		require.Equal(t, 1, releases)
	})

	t.Run("pin release failure is logged after a successful response", func(t *testing.T) {
		runtime := newSplitCellRuntime("cell-a", 1)
		logger := &recordingLogger{}
		fixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 1, 1<<20, logger)
		baseline := httptest.NewRecorder()
		fixture.router.ServeHTTP(baseline, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
		if baseline.Code != http.StatusOK || baseline.Body.Len() == 0 {
			t.Fatalf("release failure baseline = %d, body %d", baseline.Code, baseline.Body.Len())
		}
		runtime.releaseErr = errors.New("release failed")
		response := httptest.NewRecorder()
		fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
		if response.Code != baseline.Code || response.Body.String() != baseline.Body.String() {
			t.Fatalf("release failure changed successful response: %d/%q, want %d/%q", response.Code, response.Body.String(), baseline.Code, baseline.Body.String())
		}
		if pins, releases, _ := runtime.counts(); pins != 2 || releases != 2 {
			t.Fatalf("release failure pin cleanup = %d/%d", pins, releases)
		}
		assertGenerationDiagnostic(t, logger, "release failed")
	})

	t.Run("base-only pin fails before non-nil legacy stores", func(t *testing.T) {
		runtime := newSplitCellRuntime("cell-a", 1)
		runtime.baseOnly = true
		logger := &recordingLogger{}
		runtime.controller = NewSdkServerController(
			logger, nil, runtime.deps.SplitStorage, nil, runtime.deps.RuleBasedSegmentStorage,
			flagsets.NewMatcher(false, nil), nil, specs.FLAG_V1_3,
		)
		fixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 1, 1<<20, logger)
		response := httptest.NewRecorder()
		fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
		if response.Code != http.StatusInternalServerError {
			t.Fatalf("base-only pin status = %d", response.Code)
		}
		if runtime.reads.Load() != 0 || fixture.cachedResponseCount(runtime) != 0 {
			t.Fatalf("base-only pin read legacy state: reads %d, entries %d", runtime.reads.Load(), fixture.cachedResponseCount(runtime))
		}
		if pins, releases, _ := runtime.counts(); pins != 1 || releases != 1 {
			t.Fatalf("base-only pin cleanup = %d/%d", pins, releases)
		}
		assertGenerationDiagnostic(t, logger, "missing SDK dependency view")
	})
}

func TestGenerationErrorLoggingSkipsExpectedTermination(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
	}{
		{name: "admission overload", err: middleware.ErrAdmissionOverloaded, status: http.StatusServiceUnavailable},
		{name: "flight overload", err: caching.ErrTooManyFlights, status: http.StatusServiceUnavailable},
		{name: "waiter overload", err: caching.ErrTooManyWaiters, status: http.StatusServiceUnavailable},
		{name: "cancellation", err: context.Canceled, status: http.StatusOK},
		{name: "deadline", err: context.DeadlineExceeded, status: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := &recordingLogger{}
			recorder := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(recorder)
			ctx.Request = httptest.NewRequest(http.MethodGet, "/api/splitChanges?since=-1", nil)
			serveGenerationError(ctx, tc.err, logger)
			if recorder.Code != tc.status || recorder.Body.Len() != 0 {
				t.Fatalf("expected termination = %d, body %q, want %d and empty", recorder.Code, recorder.Body.String(), tc.status)
			}
			if len(logger.entries) != 0 {
				t.Fatalf("expected termination logged entries: %v", logger.entries)
			}
			if tc.status == http.StatusServiceUnavailable && recorder.Header().Get("Retry-After") != "1" {
				t.Fatalf("overload Retry-After = %q, want 1", recorder.Header().Get("Retry-After"))
			}
		})
	}
}

func TestRepeatedSetsCannotAliasDifferentPayloads(t *testing.T) {
	for _, target := range []string{
		"/api/splitChanges?since=-1&sets=a&sets=b",
		"/api/splitChanges?since=-1&sets=b&sets=a",
	} {
		t.Run(target, func(t *testing.T) {
			runtime := newSplitCellRuntime("cell-a", 1)
			fixture := newCellRouterFixture(t, map[string]*testCellRuntime{"cell-a": runtime}, 1)
			response := httptest.NewRecorder()
			fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, target, "sdk-a"))
			if response.Code != http.StatusBadRequest {
				t.Fatalf("repeated sets status = %d", response.Code)
			}
			if runtime.reads.Load() != 0 || fixture.cachedResponseCount(runtime) != 0 || fixture.coalescer.Stats().Flights != 0 {
				t.Fatalf("repeated sets touched serving state: reads %d, entries %d", runtime.reads.Load(), fixture.cachedResponseCount(runtime))
			}
		})
	}

	runtime := newSplitCellRuntime("cell-a", 1)
	fixture := newCellRouterFixture(t, map[string]*testCellRuntime{"cell-a": runtime}, 1)
	response := httptest.NewRecorder()
	fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, "/api/splitChanges?since=-1&sets=a,b", "sdk-a"))
	if response.Code != http.StatusOK || runtime.reads.Load() != 1 || fixture.cachedResponseCount(runtime) != 1 {
		t.Fatalf("single effective selection response = %d, reads %d, entries %d", response.Code, runtime.reads.Load(), fixture.cachedResponseCount(runtime))
	}
}

func TestMySegmentsStorageErrorWritesOnlyErrorResponse(t *testing.T) {
	runtime := newSplitCellRuntime("cell-a", 1)
	segments := &psmocks.ProxySegmentStorageMock{}
	segments.On("SegmentsFor", "user").Return([]string(nil), errors.New("forced segment lookup failure")).Once()
	runtime.deps.SegmentStorage = segments
	fixture := newCellRouterFixture(t, map[string]*testCellRuntime{"cell-a": runtime}, 1)
	response := httptest.NewRecorder()
	fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, "/api/mySegments/user", "sdk-a"))
	if response.Code != http.StatusInternalServerError || response.Body.String() != "{}" {
		t.Fatalf("segment lookup error response = %d, body %q; want only the empty 500 object", response.Code, response.Body.String())
	}
	segments.AssertExpectations(t)
}

func TestSDKHandlersDoNotLogCredentials(t *testing.T) {
	runtime := newSplitCellRuntime("cell-a", 1)
	segments := &psmocks.ProxySegmentStorageMock{}
	segments.On("SegmentsFor", "user").Return([]string{}, nil)
	segments.On("ChangesSince", "segment", int64(-1)).Return(&dtos.SegmentChangesDTO{}, nil)
	largeSegments := &psmocks.ProxyLargeSegmentStorageMock{}
	largeSegments.On("LargeSegmentsForUser", "user").Return([]string{})
	runtime.deps.SegmentStorage = segments
	runtime.deps.LargeSegmentStorage = largeSegments
	logger := &recordingLogger{}
	fixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 1, 1<<20, logger)
	for _, target := range []string{
		"/api/splitChanges?since=-1",
		"/api/segmentChanges/segment?since=-1",
		"/api/mySegments/user",
		"/api/memberships/user",
	} {
		response := httptest.NewRecorder()
		fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, target, "sdk-a"))
		if response.Code != http.StatusOK {
			t.Fatalf("%s status = %d", target, response.Code)
		}
	}
	if logger.contains("sdk-a") || logger.contains("Authorization") {
		t.Fatal("SDK credential or authorization header reached the logger sink")
	}
}

func TestGzipQualityFailuresDoNotShareIdentityState(t *testing.T) {
	runtime := newSplitCellRuntime("cell-a", 1)
	fixture := newCellRouterFixture(t, map[string]*testCellRuntime{"cell-a": runtime}, 1)
	warm := httptest.NewRecorder()
	fixture.router.ServeHTTP(warm, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
	if warm.Code != http.StatusOK || runtime.reads.Load() != 1 {
		t.Fatalf("identity warm response = %d, reads %d", warm.Code, runtime.reads.Load())
	}
	for _, encoding := range []string{"gzip;q=bad", "gzip;q=2", "gzip;q=-1", "gzip;q=.5", "gzip;q=1e-1", "gzip;q=0.1234", "gzip;q"} {
		response := httptest.NewRecorder()
		request := cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a")
		request.Header.Set("Accept-Encoding", encoding)
		fixture.router.ServeHTTP(response, request)
		if response.Code != http.StatusBadRequest || runtime.reads.Load() != 1 {
			t.Fatalf("invalid encoding %q status = %d, reads %d", encoding, response.Code, runtime.reads.Load())
		}
	}
	response := httptest.NewRecorder()
	request := cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a")
	request.Header.Set("Accept-Encoding", "gzip;q=0")
	fixture.router.ServeHTTP(response, request)
	if response.Code != http.StatusOK || runtime.reads.Load() != 2 {
		t.Fatalf("zero-quality passthrough status = %d, reads %d", response.Code, runtime.reads.Load())
	}
	if fixture.cachedResponseCount(runtime) != 1 {
		t.Fatalf("invalid or zero-quality encoding changed identity cache entries: %d", fixture.cachedResponseCount(runtime))
	}
}

func TestServingAdmissionShedsWithRetryAfterAndRecovers(t *testing.T) {
	runtimeA := newSplitCellRuntime("cell-a", 1)
	runtimeB := newSplitCellRuntime("cell-b", 1)
	var fixture cellRouterFixture
	runtimeA.onPin = func() {
		if requests, _ := fixture.admission.Usage("cell-a"); requests != 1 {
			t.Errorf("pin acquired before cell admission: requests %d", requests)
		}
	}
	fixture = newCellRouterFixture(t, map[string]*testCellRuntime{"cell-a": runtimeA, "cell-b": runtimeB}, 1)
	response := httptest.NewRecorder()
	fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
	if response.Code != http.StatusOK {
		t.Fatalf("warm request status = %d", response.Code)
	}
	blocked, err := fixture.admission.TryAcquire(context.Background(), "cell-a")
	if err != nil {
		t.Fatal(err)
	}
	response = httptest.NewRecorder()
	fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
	if response.Code != http.StatusServiceUnavailable || response.Header().Get("Retry-After") != "1" || response.Body.Len() != 0 {
		t.Fatalf("cache-hit overload = %d, Retry-After %q, body %q", response.Code, response.Header().Get("Retry-After"), response.Body.String())
	}
	response = httptest.NewRecorder()
	fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-b"))
	if response.Code != http.StatusOK {
		t.Fatalf("hot cell starved idle cell: %d", response.Code)
	}
	response = httptest.NewRecorder()
	fixture.router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/health", nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("health consumed or was blocked by SDK admission: %d", response.Code)
	}
	response = httptest.NewRecorder()
	fixture.router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/admin/health", nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("admin health consumed or was blocked by SDK admission: %d", response.Code)
	}
	blocked.Release()
	response = httptest.NewRecorder()
	fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
	if response.Code != http.StatusOK {
		t.Fatalf("admission did not recover: %d", response.Code)
	}
	if runtimeA.reads.Load() != 1 {
		t.Fatalf("cache hit repeated the store read: %d", runtimeA.reads.Load())
	}
	if requests, bytes := fixture.admission.Usage("cell-a"); requests != 0 || bytes != 0 {
		t.Fatalf("admission leaked after recovery: %d requests, %d bytes", requests, bytes)
	}
	testServingAdmissionByteAndUncachedOrdering(t)
}

func testServingAdmissionByteAndUncachedOrdering(t *testing.T) {
	t.Run("uncached passthrough retains admission pin handler order", func(t *testing.T) {
		runtime := newSplitCellRuntime("cell-a", 1)
		var fixture cellRouterFixture
		runtime.onPin = func() {
			if requests, _ := fixture.admission.Usage("cell-a"); requests != 1 {
				t.Errorf("uncached pin acquired before admission: requests %d", requests)
			}
		}
		fixture = newCellRouterFixture(t, map[string]*testCellRuntime{"cell-a": runtime}, 1)
		request := cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a")
		request.Header.Set("Accept-Encoding", "gzip;q=0")
		response := httptest.NewRecorder()
		fixture.router.ServeHTTP(response, request)
		if response.Code != http.StatusOK || runtime.reads.Load() != 1 || fixture.cachedResponseCount(runtime) != 0 {
			t.Fatalf("uncached response = %d, reads %d, entries %d", response.Code, runtime.reads.Load(), fixture.cachedResponseCount(runtime))
		}
		events, _ := fixture.observer.snapshot()
		if strings.Join(events, ",") != "admission,pin,handler" {
			t.Fatalf("uncached request order = %v", events)
		}
	})

	t.Run("uncached over-limit response is empty and releases every owner", func(t *testing.T) {
		warmRuntime := newSplitCellRuntime("cell-a", 1)
		warmFixture := newCellRouterFixture(t, map[string]*testCellRuntime{"cell-a": warmRuntime}, 1)
		warmRequest := cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a")
		warmRequest.Header.Set("Accept-Encoding", "gzip;q=0")
		warm := httptest.NewRecorder()
		warmFixture.router.ServeHTTP(warm, warmRequest)
		if warm.Code != http.StatusOK || warm.Body.Len() == 0 {
			t.Fatalf("uncached byte fixture = %d, body %d", warm.Code, warm.Body.Len())
		}

		runtime := newSplitCellRuntime("cell-a", 1)
		fixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 1, int64(warm.Body.Len()), logging.NewLogger(nil))
		request := cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a")
		request.Header.Set("Accept-Encoding", "gzip;q=0")
		response := httptest.NewRecorder()
		fixture.router.ServeHTTP(response, request)
		if response.Code != http.StatusServiceUnavailable || response.Body.Len() != 0 || response.Header().Get("Retry-After") != "1" {
			t.Fatalf("uncached over-limit response = %d, body %d, Retry-After %q", response.Code, response.Body.Len(), response.Header().Get("Retry-After"))
		}
		if runtime.reads.Load() != 1 || fixture.cachedResponseCount(runtime) != 0 {
			t.Fatalf("uncached over-limit reads/insertions = %d/%d", runtime.reads.Load(), fixture.cachedResponseCount(runtime))
		}
		pins, releases, _ := runtime.counts()
		if pins != 1 || releases != 1 {
			t.Fatalf("uncached over-limit pins/releases = %d/%d", pins, releases)
		}
		if fixture.coalescer.Stats().Flights != 0 {
			t.Fatalf("uncached over-limit leaked flight: %#v", fixture.coalescer.Stats())
		}
		if requests, bytes := fixture.admission.Usage("cell-a"); requests != 0 || bytes != 0 {
			t.Fatalf("uncached over-limit leaked admission: %d requests, %d bytes", requests, bytes)
		}
	})

	t.Run("raw JSON gzip construction and retained copies are charged", func(t *testing.T) {
		runtime := newSplitCellRuntime("cell-a", 1)
		fixture := newCellRouterFixture(t, map[string]*testCellRuntime{"cell-a": runtime}, 1)
		identity := httptest.NewRecorder()
		fixture.router.ServeHTTP(identity, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
		compressed := httptest.NewRecorder()
		gzipRequest := cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a")
		gzipRequest.Header.Set("Accept-Encoding", "gzip")
		fixture.router.ServeHTTP(compressed, gzipRequest)
		if identity.Code != http.StatusOK || compressed.Code != http.StatusOK || compressed.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("encoding fixtures = identity %d, gzip %d, encoding %q", identity.Code, compressed.Code, compressed.Header().Get("Content-Encoding"))
		}

		identityRuntime := newSplitCellRuntime("cell-a", 1)
		identityFixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": identityRuntime}, 1, int64(identity.Body.Len()), logging.NewLogger(nil))
		identityLimited := httptest.NewRecorder()
		identityFixture.router.ServeHTTP(identityLimited, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
		if identityLimited.Code != http.StatusServiceUnavailable || identityLimited.Body.Len() != 0 || identityFixture.cachedResponseCount(identityRuntime) != 0 {
			t.Errorf("identity allocation refusal retained or served data: %d, body %d, entries %d", identityLimited.Code, identityLimited.Body.Len(), identityFixture.cachedResponseCount(identityRuntime))
		}
		if requests, bytes := identityFixture.admission.Usage("cell-a"); requests != 0 || bytes != 0 {
			t.Fatalf("identity allocation refusal leaked admission: %d/%d", requests, bytes)
		}

		gzipRuntime := newSplitCellRuntime("cell-a", 1)
		gzipFixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": gzipRuntime}, 1, int64(identity.Body.Len()+compressed.Body.Len()), logging.NewLogger(nil))
		gzipRuntime.admission = gzipFixture.admission
		gzipLimited := httptest.NewRecorder()
		limitedRequest := cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a")
		limitedRequest.Header.Set("Accept-Encoding", "gzip")
		gzipFixture.router.ServeHTTP(gzipLimited, limitedRequest)
		if gzipLimited.Code != http.StatusServiceUnavailable || gzipLimited.Body.Len() != 0 || gzipFixture.cachedResponseCount(gzipRuntime) != 0 {
			t.Errorf("gzip allocation refusal retained or served data: %d, body %d, entries %d", gzipLimited.Code, gzipLimited.Body.Len(), gzipFixture.cachedResponseCount(gzipRuntime))
		}
		if requests, bytes := gzipFixture.admission.Usage("cell-a"); requests != 0 || bytes != 0 {
			t.Fatalf("gzip allocation refusal leaked admission: %d/%d", requests, bytes)
		}

		tightRuntime := newSplitCellRuntime("cell-a", 1)
		tightFixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": tightRuntime}, 1, int64(identity.Body.Len()+compressed.Body.Len()-1), logging.NewLogger(nil))
		tightResponse := httptest.NewRecorder()
		tightRequest := cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a")
		tightRequest.Header.Set("Accept-Encoding", "gzip")
		tightFixture.router.ServeHTTP(tightResponse, tightRequest)
		if tightResponse.Code != http.StatusServiceUnavailable || tightFixture.cachedResponseCount(tightRuntime) != 0 {
			t.Errorf("gzip output was allocated before its charge: status %d, entries %d", tightResponse.Code, tightFixture.cachedResponseCount(tightRuntime))
		}
		if requests, bytes := tightFixture.admission.Usage("cell-a"); requests != 0 || bytes != 0 {
			t.Fatalf("tight gzip refusal leaked admission: %d/%d", requests, bytes)
		}

		_, keys := fixture.observer.snapshot()
		if len(keys) != 2 {
			t.Fatalf("encoding fixture observed %d keys", len(keys))
		}
		retained, ok := runtime.responsesForGeneration(keys[1].Generation).Get(keys[1])
		if !ok {
			t.Fatal("gzip encoding fixture was not retained")
		}
		feasibleLimit := int64(identity.Body.Len()) + 3*caching.RetainedGenerationResponseSize(retained)
		feasibleRuntime := newSplitCellRuntime("cell-a", 1)
		feasibleFixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": feasibleRuntime}, 1, feasibleLimit, logging.NewLogger(nil))
		feasibleResponse := httptest.NewRecorder()
		feasibleRequest := cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a")
		feasibleRequest.Header.Set("Accept-Encoding", "gzip")
		feasibleFixture.router.ServeHTTP(feasibleResponse, feasibleRequest)
		if feasibleResponse.Code != http.StatusOK || feasibleFixture.cachedResponseCount(feasibleRuntime) != 1 {
			t.Fatalf("exact allocation charges rejected a feasible response: %d, entries %d", feasibleResponse.Code, feasibleFixture.cachedResponseCount(feasibleRuntime))
		}
		if requests, bytes := feasibleFixture.admission.Usage("cell-a"); requests != 0 || bytes != 0 {
			t.Fatalf("feasible gzip response leaked admission: %d/%d", requests, bytes)
		}
	})
}

func assertPinIdentitySequence(t *testing.T, runtime *testCellRuntime, want caching.GenerationIdentity, count int) {
	t.Helper()
	pins, releases, identities := runtime.counts()
	if pins != count || releases != count || len(identities) != count {
		t.Fatalf("pin identity sequence length/releases = %d/%d/%d, want %d", pins, releases, len(identities), count)
	}
	for index, identity := range identities {
		if identity != want {
			t.Fatalf("pin identity %d changed after recovery: %#v, want %#v", index, identity, want)
		}
	}
}

func measuredIdentityGenerationResponseSize(t *testing.T) int64 {
	t.Helper()
	runtime := newSplitCellRuntime("cell-a", 1)
	fixture := newCellRouterFixture(t, map[string]*testCellRuntime{"cell-a": runtime}, 1)
	response := httptest.NewRecorder()
	fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
	require.Equal(t, http.StatusOK, response.Code)
	_, keys := fixture.observer.snapshot()
	require.Len(t, keys, 1)
	retained, ok := runtime.responsesForGeneration(keys[0].Generation).Get(keys[0])
	require.True(t, ok)
	return caching.RetainedGenerationResponseSize(retained)
}

type channelBlockingWriter struct {
	*httptest.ResponseRecorder
	started     chan<- struct{}
	release     <-chan struct{}
	blockHeader bool
	once        sync.Once
}

func (w *channelBlockingWriter) block() {
	w.once.Do(func() {
		w.started <- struct{}{}
		<-w.release
	})
}

func (w *channelBlockingWriter) WriteHeader(status int) {
	if w.blockHeader {
		w.block()
	}
	w.ResponseRecorder.WriteHeader(status)
}

func (w *channelBlockingWriter) Write(body []byte) (int, error) {
	w.block()
	return w.ResponseRecorder.Write(body)
}

type generationRouteResult struct {
	status int
	header http.Header
	body   string
}

func TestChargedCacheAndFlightResponses(t *testing.T) {
	accounting := warmControllerResponseAccounting(t)
	responseSize := accounting.cloneCharge

	t.Run("coalesced waiter charges one returned clone", func(t *testing.T) {
		runtime := newSplitCellRuntime("cell-a", 1)
		fixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 2, 4*responseSize, logging.NewLogger(nil))
		storageStarted := make(chan struct{})
		releaseStorage := make(chan struct{})
		runtime.onRead = func() {
			close(storageStarted)
			<-releaseStorage
		}
		leaderWriteStarted := make(chan struct{}, 1)
		releaseLeaderWrite := make(chan struct{})
		var releaseOnce sync.Once
		unblockLeader := func() { releaseOnce.Do(func() { close(releaseLeaderWrite) }) }
		defer unblockLeader()
		results := make(chan generationRouteResult, 2)
		go func() {
			writer := &channelBlockingWriter{ResponseRecorder: httptest.NewRecorder(), started: leaderWriteStarted, release: releaseLeaderWrite}
			fixture.router.ServeHTTP(writer, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
			results <- generationRouteResult{status: writer.Code, header: writer.Header().Clone(), body: writer.Body.String()}
		}()
		select {
		case <-storageStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("leader did not reach its storage read")
		}
		go func() {
			writer := httptest.NewRecorder()
			fixture.router.ServeHTTP(writer, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
			results <- generationRouteResult{status: writer.Code, header: writer.Header().Clone(), body: writer.Body.String()}
		}()
		require.Eventually(t, func() bool { return fixture.coalescer.Stats().Waiters == 1 }, 2*time.Second, time.Millisecond)
		close(releaseStorage)
		select {
		case <-leaderWriteStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("leader did not reach its charged final write")
		}
		var waiter generationRouteResult
		select {
		case waiter = <-results:
		case <-time.After(2 * time.Second):
			t.Fatal("coalesced waiter did not finish while leader write was blocked")
		}
		if waiter.status != http.StatusOK || waiter.body == "" {
			unblockLeader()
			<-results
			t.Fatalf("coalesced waiter = %d, body %q; one returned clone should fit", waiter.status, waiter.body)
		}
		unblockLeader()
		leader := <-results
		if leader.status != http.StatusOK || leader.body == "" {
			t.Fatalf("coalesced leader = %d, body %q", leader.status, leader.body)
		}
		if runtime.reads.Load() != 1 || fixture.cachedResponseCount(runtime) != 1 {
			t.Fatalf("coalesced responses read/retained unexpected state: reads %d, entries %d", runtime.reads.Load(), fixture.cachedResponseCount(runtime))
		}
		if requests, bytes := fixture.admission.Usage("cell-a"); requests != 0 || bytes != 0 {
			t.Fatalf("coalesced responses leaked admission: %d/%d", requests, bytes)
		}
		if stats := fixture.coalescer.Stats(); stats.Flights != 0 || stats.Waiters != 0 {
			t.Fatalf("coalesced responses leaked flights: %#v", stats)
		}
	})

	t.Run("uncacheable response charges capture return copy and overhead", func(t *testing.T) {
		runtime := newSplitCellRuntime("cell-a", 1)
		fixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 2, 4*responseSize, logging.NewLogger(nil))
		writeStarted := make(chan struct{}, 1)
		releaseWrite := make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(releaseWrite) }) }
		defer unblock()
		results := make(chan generationRouteResult, 1)
		go func() {
			writer := &channelBlockingWriter{ResponseRecorder: httptest.NewRecorder(), started: writeStarted, release: releaseWrite}
			request := cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a")
			request.Header.Set("Accept-Encoding", "gzip;q=0")
			fixture.router.ServeHTTP(writer, request)
			results <- generationRouteResult{status: writer.Code, header: writer.Header().Clone(), body: writer.Body.String()}
		}()
		select {
		case <-writeStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("uncacheable response did not reach its final write")
		}
		_, charged := fixture.admission.Usage("cell-a")
		unblock()
		result := <-results
		if result.status != http.StatusOK || result.body == "" {
			t.Fatalf("uncacheable response = %d, body %q", result.status, result.body)
		}
		wantCharge := accounting.captureCharge + accounting.cloneCharge + accounting.overheadCharge
		if charged != wantCharge {
			t.Fatalf("uncacheable response held %d bytes at final write, want C+S+O %d", charged, wantCharge)
		}
		if fixture.cachedResponseCount(runtime) != 0 {
			t.Fatalf("uncacheable response was retained: %d entries", fixture.cachedResponseCount(runtime))
		}
		if requests, bytes := fixture.admission.Usage("cell-a"); requests != 0 || bytes != 0 {
			t.Fatalf("uncacheable response leaked admission: %d/%d", requests, bytes)
		}
	})

	t.Run("concurrent warm cache responses respect exact byte capacity", func(t *testing.T) {
		runtime := newSplitCellRuntime("cell-a", 1)
		fixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 4, 3*responseSize, logging.NewLogger(nil))
		warm := httptest.NewRecorder()
		fixture.router.ServeHTTP(warm, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
		if warm.Code != http.StatusOK || warm.Body.Len() == 0 || runtime.reads.Load() != 1 {
			t.Fatalf("warm response = %d, body %d, reads %d", warm.Code, warm.Body.Len(), runtime.reads.Load())
		}

		const requestCount = 4
		writeStarted := make(chan struct{}, requestCount)
		releaseWrites := make(chan struct{})
		results := make(chan generationRouteResult, requestCount)
		var wg sync.WaitGroup
		wg.Add(requestCount)
		for i := 0; i < requestCount; i++ {
			go func() {
				defer wg.Done()
				writer := &channelBlockingWriter{ResponseRecorder: httptest.NewRecorder(), started: writeStarted, release: releaseWrites}
				fixture.router.ServeHTTP(writer, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
				results <- generationRouteResult{status: writer.Code, header: writer.Header().Clone(), body: writer.Body.String()}
			}()
		}
		for i := 0; i < requestCount-1; i++ {
			select {
			case <-writeStarted:
			case <-time.After(2 * time.Second):
				close(releaseWrites)
				t.Fatal("feasible warm-cache responses did not reach their writes")
			}
		}
		var overloaded generationRouteResult
		select {
		case overloaded = <-results:
		case <-time.After(2 * time.Second):
			close(releaseWrites)
			t.Fatal("over-limit warm-cache response did not finish")
		}
		if overloaded.status != http.StatusServiceUnavailable || overloaded.header.Get("Retry-After") != "1" || overloaded.body != "" {
			close(releaseWrites)
			t.Fatalf("warm-cache overload = %d, Retry-After %q, body %q", overloaded.status, overloaded.header.Get("Retry-After"), overloaded.body)
		}
		if requests, bytes := fixture.admission.Usage("cell-a"); requests != requestCount-1 || bytes != (requestCount-1)*responseSize {
			close(releaseWrites)
			t.Fatalf("blocked warm-cache admission = %d requests/%d bytes, want %d/%d", requests, bytes, requestCount-1, (requestCount-1)*responseSize)
		}
		close(releaseWrites)
		for i := 0; i < requestCount-1; i++ {
			result := <-results
			if result.status != http.StatusOK || result.body == "" {
				t.Fatalf("feasible warm-cache response = %d, body %q", result.status, result.body)
			}
		}
		wg.Wait()
		if runtime.reads.Load() != 1 {
			t.Fatalf("warm-cache requests repeated storage reads: %d", runtime.reads.Load())
		}
		if fixture.cachedResponseCount(runtime) != 1 {
			t.Fatalf("warm-cache requests changed cached response count: %d", fixture.cachedResponseCount(runtime))
		}
		if stats := fixture.coalescer.Stats(); stats.Flights != 0 || stats.Waiters != 0 {
			t.Fatalf("warm-cache requests leaked flights: %#v", stats)
		}
		if requests, bytes := fixture.admission.Usage("cell-a"); requests != 0 || bytes != 0 {
			t.Fatalf("warm-cache requests leaked admission: %d/%d", requests, bytes)
		}
		pins, releases, _ := runtime.counts()
		if pins != requestCount+1 || releases != requestCount+1 {
			t.Fatalf("warm-cache pin cleanup = %d/%d, want %d", pins, releases, requestCount+1)
		}
	})
}

type controllerExitProbe struct {
	charged int64
	errors  []error
}

type fixedPrefixErrorWriter struct {
	*httptest.ResponseRecorder
	err         error
	beforeError func()
}

// gatedHeaderWriter holds a request at its first header access.
type gatedHeaderWriter struct {
	*httptest.ResponseRecorder
	gate <-chan struct{}
}

func (w *gatedHeaderWriter) Header() http.Header {
	<-w.gate
	return w.ResponseRecorder.Header()
}

type panicAfterWriteWriter struct {
	*httptest.ResponseRecorder
}

func (w *panicAfterWriteWriter) Write(body []byte) (int, error) {
	written, err := w.ResponseRecorder.Write(body)
	if err != nil {
		return written, err
	}
	panic("panic after response write")
}

func newFixedPrefixErrorWriter(err error) *fixedPrefixErrorWriter {
	recorder := httptest.NewRecorder()
	recorder.Body = bytes.NewBufferString("router-prefix:")
	return &fixedPrefixErrorWriter{ResponseRecorder: recorder, err: err}
}

func (w *fixedPrefixErrorWriter) Write([]byte) (int, error) {
	if w.beforeError != nil {
		w.beforeError()
	}
	return 0, w.err
}

type blockingCellWriter struct {
	*httptest.ResponseRecorder
	started     chan struct{}
	release     chan struct{}
	startOnce   sync.Once
	releaseOnce sync.Once
}

func newBlockingCellWriter() *blockingCellWriter {
	return &blockingCellWriter{ResponseRecorder: httptest.NewRecorder(), started: make(chan struct{}), release: make(chan struct{})}
}

func (w *blockingCellWriter) Write(body []byte) (int, error) {
	w.startOnce.Do(func() { close(w.started) })
	<-w.release
	return w.ResponseRecorder.Write(body)
}

func (w *blockingCellWriter) releaseWrite() {
	w.releaseOnce.Do(func() { close(w.release) })
}

type recheckCancelContext struct {
	context.Context
	mu               sync.Mutex
	armed            bool
	cancelled        bool
	cancelAfterFirst bool
	chargeReached    func() bool
	done             chan struct{}
}

func newRecheckCancelContext(cancelAfterFirst bool) *recheckCancelContext {
	return &recheckCancelContext{Context: context.Background(), cancelAfterFirst: cancelAfterFirst, done: make(chan struct{})}
}

func (c *recheckCancelContext) arm() {
	c.mu.Lock()
	c.armed = true
	c.mu.Unlock()
}

func (c *recheckCancelContext) Done() <-chan struct{} {
	return c.done
}

func (c *recheckCancelContext) Err() error {
	c.mu.Lock()
	if !c.armed {
		err := c.Context.Err()
		c.mu.Unlock()
		return err
	}
	callback := c.chargeReached
	cancelAfterFirst := c.cancelAfterFirst
	cancelled := c.cancelled
	c.mu.Unlock()
	if cancelled {
		return context.Canceled
	}
	chargeReached := callback != nil && callback()
	if cancelAfterFirst && chargeReached {
		c.mu.Lock()
		if !c.cancelled {
			c.cancelled = true
			close(c.done)
		}
		c.mu.Unlock()
		return context.Canceled
	}
	return nil
}

func awaitCellSignal(t *testing.T, signal <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
	}
}

func awaitCellRequest(t *testing.T, done <-chan struct{}) {
	t.Helper()
	awaitCellSignal(t, done, "HTTP request completion")
}

func awaitCellError(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for flight result")
		return nil
	}
}

func awaitControllerExitProbe(t *testing.T, probes <-chan controllerExitProbe) controllerExitProbe {
	t.Helper()
	select {
	case probe := <-probes:
		return probe
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for controller exit probe")
		return controllerExitProbe{}
	}
}

func cellReleaseOnCleanup(t *testing.T, signal chan struct{}) func() {
	t.Helper()
	var once sync.Once
	release := func() { once.Do(func() { close(signal) }) }
	t.Cleanup(release)
	return release
}

func serveCellRequestAsync(router *gin.Engine, writer http.ResponseWriter, request *http.Request) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		router.ServeHTTP(writer, request)
	}()
	return done
}

func startCanceledCellFlight(t *testing.T, coalescer *caching.Coalescer, key caching.GenerationKey) (context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	started := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		_, err := coalescer.Do(ctx, key, func(ctx context.Context) (caching.GenerationResponse, error) {
			close(started)
			<-ctx.Done()
			return caching.GenerationResponse{}, ctx.Err()
		})
		result <- err
	}()
	awaitCellSignal(t, started, "test-managed flight start")
	return cancel, result
}

func controllerGenerationKey(runtime *testCellRuntime) caching.GenerationKey {
	return caching.GenerationKey{
		GenerationIdentity: runtime.identitySnapshot(),
		Route:              "/api/splitChanges",
		Path:               "/api/splitChanges",
		Query:              "since=-1",
		Representation:     "/api/splitChanges:legacy",
		Encoding:           "identity",
	}
}

func seedControllerResponse(t *testing.T, runtime *testCellRuntime, key caching.GenerationKey, response caching.GenerationResponse) {
	t.Helper()
	response = response.Clone()
	response.Key = key
	require.True(t, runtime.responsesForGeneration(key.Generation).Put(response))
}

func assertControllerAdmissionIdle(t *testing.T, fixture cellRouterFixture, runtime *testCellRuntime) {
	t.Helper()
	if requests, charged := fixture.admission.Usage("cell-a"); requests != 0 || charged != 0 {
		t.Fatalf("admission retained after release: requests %d, charged %d", requests, charged)
	}
	if stats := fixture.coalescer.Stats(); stats.Flights != 0 || stats.Waiters != 0 {
		t.Fatalf("request retained flight state: %#v", stats)
	}
	pins, releases, _ := runtime.counts()
	if pins == 0 || pins != releases {
		t.Fatalf("request pin cleanup = pins %d, releases %d", pins, releases)
	}
}

type controllerResponseAccounting struct {
	retained        caching.GenerationResponse
	body            string
	captureCharge   int64
	cloneCharge     int64
	insertionCharge int64
	overheadCharge  int64
	leaderCharge    int64
}

const controllerIdentityBodySize = 100 << 10

func newControllerIdentityRuntime(t *testing.T) *testCellRuntime {
	t.Helper()
	runtime := newSplitCellRuntime("cell-a", 1)
	changes := &dtos.SplitChangesDTO{
		Since:  -1,
		Till:   1,
		Splits: []dtos.SplitDTO{{Name: strings.Repeat("x", controllerIdentityBodySize)}},
	}
	encoded, err := json.Marshal(changes)
	if err != nil {
		t.Fatal(err)
	}
	padding := controllerIdentityBodySize - (len(encoded) - controllerIdentityBodySize)
	if padding < 0 {
		t.Fatalf("identity fixture overhead exceeds body size: %d", len(encoded))
	}
	changes.Splits[0].Name = strings.Repeat("x", padding)
	encoded, err = json.Marshal(changes)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) != controllerIdentityBodySize {
		t.Fatalf("identity fixture size = %d, want %d", len(encoded), controllerIdentityBodySize)
	}
	splits := &psmocks.ProxySplitStorageMock{}
	splits.On("ChangesSince", int64(-1), []string(nil)).
		Return(changes, nil).
		Run(func(mock.Arguments) {
			runtime.reads.Add(1)
			if runtime.onRead != nil {
				runtime.onRead()
			}
		})
	runtime.deps.SplitStorage = splits
	runtime.responseContentType = "application/json"
	runtime.cursors = caching.CursorBounds{}
	return runtime
}

func warmControllerResponseAccounting(t *testing.T) controllerResponseAccounting {
	t.Helper()
	return warmControllerResponseAccountingForRuntime(t, newSplitCellRuntime("cell-a", 1))
}

func warmControllerIdentityResponseAccounting(t *testing.T) controllerResponseAccounting {
	t.Helper()
	accounting := warmControllerResponseAccountingForRuntime(t, newControllerIdentityRuntime(t))
	// PR5 removed GenerationIdentity.Incarnation; the PR40 fixture's cell-a-inc value accounted for 10 bytes.
	// Pin the equivalent PR5 fixture explicitly instead of deriving expectations in each subtest.
	if accounting.captureCharge != 102400 || accounting.cloneCharge != 102511 || accounting.insertionCharge != 102511 || accounting.overheadCharge != 111 {
		t.Fatalf("identity fixture accounting = C %d, S %d, I %d, O %d, want C 102400, S 102511, I 102511, O 111", accounting.captureCharge, accounting.cloneCharge, accounting.insertionCharge, accounting.overheadCharge)
	}
	return accounting
}

func warmControllerResponseAccountingForRuntime(t *testing.T, runtime *testCellRuntime) controllerResponseAccounting {
	t.Helper()
	runtime.exitProbe = make(chan controllerExitProbe, 1)
	fixture := newCellRouterFixture(t, map[string]*testCellRuntime{"cell-a": runtime}, 1)
	response := httptest.NewRecorder()
	fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
	require.Equal(t, http.StatusOK, response.Code)
	require.NotEmpty(t, response.Body)
	_, keys := fixture.observer.snapshot()
	require.Len(t, keys, 1)
	retained, hit := runtime.responsesForGeneration(keys[0].Generation).Get(keys[0])
	require.True(t, hit)
	accounting := controllerResponseAccounting{
		retained:       retained,
		body:           response.Body.String(),
		captureCharge:  int64(response.Body.Len()),
		cloneCharge:    caching.RetainedGenerationResponseSize(retained),
		overheadCharge: caching.RetainedGenerationResponseSize(retained) - int64(response.Body.Len()),
	}
	accounting.insertionCharge = accounting.cloneCharge
	accounting.leaderCharge = accounting.captureCharge + accounting.insertionCharge + accounting.cloneCharge + accounting.overheadCharge
	probe := awaitControllerExitProbe(t, runtime.exitProbe)
	if probe.charged != accounting.leaderCharge || len(probe.errors) != 0 {
		t.Fatalf("warm success exit = charge %d, errors %v, want %d and no errors", probe.charged, probe.errors, accounting.leaderCharge)
	}
	assertControllerAdmissionIdle(t, fixture, runtime)
	return accounting
}

func TestConcurrentResponseCloneAdmission(t *testing.T) {
	accounting := warmControllerIdentityResponseAccounting(t)
	captureCharge := accounting.captureCharge
	cloneCharge := accounting.cloneCharge
	insertionCharge := accounting.insertionCharge
	overheadCharge := accounting.overheadCharge
	leaderCharge := accounting.leaderCharge
	retained := accounting.retained

	t.Run("captured_leader_write_error", func(t *testing.T) {
		runtime := newControllerIdentityRuntime(t)
		runtime.exitProbe = make(chan controllerExitProbe, 1)
		fixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 1, leaderCharge, logging.NewLogger(nil))
		writeErr := errors.New("captured leader write failed")
		writer := newFixedPrefixErrorWriter(writeErr)
		fixture.router.ServeHTTP(writer, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
		if writer.Code != http.StatusOK || writer.Body.String() != "router-prefix:" {
			t.Errorf("write failure changed the response: status %d, body %q", writer.Code, writer.Body.String())
		}
		probe := awaitControllerExitProbe(t, runtime.exitProbe)
		if len(probe.errors) != 1 || probe.errors[0] != writeErr {
			t.Errorf("write failure errors = %v, want direct error %v", probe.errors, writeErr)
		}
		wantCharge := captureCharge + insertionCharge + overheadCharge
		if probe.charged != wantCharge {
			t.Errorf("write failure charge = %d, want %d after return-copy rollback", probe.charged, wantCharge)
		}
		assertControllerAdmissionIdle(t, fixture, runtime)
	})

	t.Run("cache_hit_write_error", func(t *testing.T) {
		runtime := newControllerIdentityRuntime(t)
		runtime.exitProbe = make(chan controllerExitProbe, 1)
		fixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 1, cloneCharge, logging.NewLogger(nil))
		seedControllerResponse(t, runtime, retained.Key, retained)
		writeErr := errors.New("cache hit write failed")
		writer := newFixedPrefixErrorWriter(writeErr)
		fixture.router.ServeHTTP(writer, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
		if writer.Code != http.StatusOK || writer.Body.String() != "router-prefix:" {
			t.Errorf("cache-hit write failure changed the response: status %d, body %q", writer.Code, writer.Body.String())
		}
		probe := awaitControllerExitProbe(t, runtime.exitProbe)
		if len(probe.errors) != 1 || probe.errors[0] != writeErr {
			t.Errorf("cache-hit write failure errors = %v, want direct error %v", probe.errors, writeErr)
		}
		if probe.charged != 0 {
			t.Errorf("cache-hit write failure charge = %d, want zero after rollback", probe.charged)
		}
		assertControllerAdmissionIdle(t, fixture, runtime)
	})

	t.Run("panic_after_write_rolls_back_reservation", func(t *testing.T) {
		runtime := newControllerIdentityRuntime(t)
		runtime.exitProbe = make(chan controllerExitProbe, 1)
		fixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 1, cloneCharge, logging.NewLogger(nil))
		seedControllerResponse(t, runtime, retained.Key, retained)
		writer := &panicAfterWriteWriter{ResponseRecorder: httptest.NewRecorder()}
		fixture.router.ServeHTTP(writer, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
		if writer.Body.Len() != int(captureCharge) {
			t.Errorf("panic fixture wrote %d bytes, want %d before the panic", writer.Body.Len(), captureCharge)
		}
		probe := awaitControllerExitProbe(t, runtime.exitProbe)
		if probe.charged != 0 {
			t.Errorf("panic after write charge = %d, want zero after rollback", probe.charged)
		}
		assertControllerAdmissionIdle(t, fixture, runtime)
	})

	t.Run("cache_hit_refusal", func(t *testing.T) {
		runtime := newControllerIdentityRuntime(t)
		runtime.exitProbe = make(chan controllerExitProbe, 1)
		fixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 1, cloneCharge-1, logging.NewLogger(nil))
		seedControllerResponse(t, runtime, retained.Key, retained)
		response := httptest.NewRecorder()
		fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
		if response.Code != http.StatusServiceUnavailable || response.Body.Len() != 0 || response.Header().Get("Retry-After") != "1" {
			t.Errorf("cache-hit refusal = status %d, body %d, Retry-After %q", response.Code, response.Body.Len(), response.Header().Get("Retry-After"))
		}
		probe := awaitControllerExitProbe(t, runtime.exitProbe)
		if probe.charged != 0 {
			t.Errorf("cache-hit refusal charge = %d, want zero", probe.charged)
		}
		if _, hit := runtime.responsesForGeneration(retained.Key.Generation).Get(retained.Key); !hit {
			t.Error("cache-hit refusal evicted the retained entry")
		}
		assertControllerAdmissionIdle(t, fixture, runtime)
	})

	t.Run("final_overhead_refusal", func(t *testing.T) {
		runtime := newControllerIdentityRuntime(t)
		runtime.exitProbe = make(chan controllerExitProbe, 1)
		limit := captureCharge + insertionCharge + cloneCharge
		fixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 1, limit, logging.NewLogger(nil))
		response := httptest.NewRecorder()
		fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
		if response.Code != http.StatusServiceUnavailable || response.Body.Len() != 0 || response.Header().Get("Retry-After") != "1" {
			t.Errorf("final-overhead refusal = status %d, body %d, Retry-After %q", response.Code, response.Body.Len(), response.Header().Get("Retry-After"))
		}
		probe := awaitControllerExitProbe(t, runtime.exitProbe)
		wantCharge := captureCharge + insertionCharge
		if probe.charged != wantCharge {
			t.Errorf("final-overhead refusal charge = %d, want %d after return-copy rollback", probe.charged, wantCharge)
		}
		assertControllerAdmissionIdle(t, fixture, runtime)
	})

	t.Run("insertion_failure", func(t *testing.T) {
		runtime := newControllerIdentityRuntime(t)
		runtime.exitProbe = make(chan controllerExitProbe, 1)
		limit := captureCharge + insertionCharge - 1
		fixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 1, limit, logging.NewLogger(nil))
		response := httptest.NewRecorder()
		fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
		if response.Code != http.StatusServiceUnavailable || response.Body.Len() != 0 || response.Header().Get("Retry-After") != "1" {
			t.Errorf("insertion failure = status %d, body %d, Retry-After %q", response.Code, response.Body.Len(), response.Header().Get("Retry-After"))
		}
		probe := awaitControllerExitProbe(t, runtime.exitProbe)
		if probe.charged != captureCharge {
			t.Errorf("insertion failure charge = %d, want capture only %d with zero return-copy charge", probe.charged, captureCharge)
		}
		if fixture.cachedResponseCount(runtime) != 0 || fixture.coalescer.Stats().Flights != 0 {
			t.Errorf("insertion failure retained state: entries %d, flights %#v", fixture.cachedResponseCount(runtime), fixture.coalescer.Stats())
		}
		assertControllerAdmissionIdle(t, fixture, runtime)
	})

	for _, test := range []struct {
		name      string
		mapLimits func(previousSize, candidateSize int64) (int, int64)
	}{
		{name: "entry_full_insertion_refusal", mapLimits: func(_, _ int64) (int, int64) { return 1, 1 << 20 }},
		{name: "byte_full_insertion_refusal", mapLimits: func(previousSize, candidateSize int64) (int, int64) {
			return 8, previousSize + candidateSize - 1
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime := newControllerIdentityRuntime(t)
			runtime.exitProbe = make(chan controllerExitProbe, 1)
			previous := retained.Clone()
			previous.Key.Query = "since=0"
			maxEntries, maxBytes := test.mapLimits(caching.RetainedGenerationResponseSize(previous), cloneCharge)
			responses := caching.NewResponseMap(maxEntries, maxBytes)
			require.True(t, responses.Put(previous))
			runtime.mu.Lock()
			runtime.responses[runtime.identity.Generation] = responses
			runtime.mu.Unlock()
			fixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 1, leaderCharge, logging.NewLogger(nil))
			response := httptest.NewRecorder()
			fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
			if response.Code != http.StatusOK || response.Body.String() != accounting.body {
				t.Errorf("insertion refusal changed the servable response: status %d, body %q", response.Code, response.Body.String())
			}
			probe := awaitControllerExitProbe(t, runtime.exitProbe)
			wantCharge := captureCharge + cloneCharge + overheadCharge
			if probe.charged != wantCharge || len(probe.errors) != 0 {
				t.Errorf("insertion refusal exit = charge %d, errors %v, want %d and no errors", probe.charged, probe.errors, wantCharge)
			}
			if _, hit := responses.Get(retained.Key); hit {
				t.Error("insertion refusal retained the refused candidate")
			}
			if _, hit := responses.Get(previous.Key); !hit {
				t.Error("insertion refusal evicted the prior response")
			}
			assertControllerAdmissionIdle(t, fixture, runtime)
		})
	}

	t.Run("uncacheable_success", func(t *testing.T) {
		runtime := newControllerIdentityRuntime(t)
		runtime.exitProbe = make(chan controllerExitProbe, 1)
		limit := captureCharge + cloneCharge + overheadCharge
		fixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 1, limit, logging.NewLogger(nil))
		request := cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a")
		request.Header.Set("Accept-Encoding", "gzip;q=0")
		response := httptest.NewRecorder()
		fixture.router.ServeHTTP(response, request)
		if response.Code != http.StatusOK || response.Body.Len() != int(captureCharge) {
			t.Errorf("uncacheable response = status %d, body %d", response.Code, response.Body.Len())
		}
		probe := awaitControllerExitProbe(t, runtime.exitProbe)
		if probe.charged != limit {
			t.Errorf("uncacheable success charge = %d, want C+S+O %d", probe.charged, limit)
		}
		if fixture.cachedResponseCount(runtime) != 0 {
			t.Errorf("uncacheable response retained cache entries: %d", fixture.cachedResponseCount(runtime))
		}
		assertControllerAdmissionIdle(t, fixture, runtime)
	})

	for _, test := range []struct {
		name       string
		writer     func() http.ResponseWriter
		wantLogged bool
	}{
		{name: "uncacheable_write_error", writer: func() http.ResponseWriter {
			return newFixedPrefixErrorWriter(errors.New("uncacheable write failed"))
		}, wantLogged: true},
		{name: "uncacheable_panic_after_write", writer: func() http.ResponseWriter {
			return &panicAfterWriteWriter{ResponseRecorder: httptest.NewRecorder()}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime := newControllerIdentityRuntime(t)
			runtime.exitProbe = make(chan controllerExitProbe, 1)
			logger := &recordingLogger{}
			fixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 1, leaderCharge, logger)
			request := cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a")
			request.Header.Set("Accept-Encoding", "gzip;q=0")
			fixture.router.ServeHTTP(test.writer(), request)
			probe := awaitControllerExitProbe(t, runtime.exitProbe)
			if want := captureCharge + overheadCharge; probe.charged != want {
				t.Errorf("uncacheable failed write charge = %d, want C+O %d after return-copy rollback", probe.charged, want)
			}
			if logged := logger.contains("generation response write failed"); logged != test.wantLogged {
				t.Errorf("write failure logged = %v, want %v", logged, test.wantLogged)
			}
			assertControllerAdmissionIdle(t, fixture, runtime)
		})
	}

	for _, test := range []struct {
		name  string
		limit int64
	}{
		{name: "uncacheable_copy_refusal", limit: captureCharge + cloneCharge - 1},
		{name: "uncacheable_overhead_refusal", limit: captureCharge + cloneCharge + overheadCharge - 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime := newControllerIdentityRuntime(t)
			runtime.exitProbe = make(chan controllerExitProbe, 1)
			fixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 1, test.limit, logging.NewLogger(nil))
			request := cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a")
			request.Header.Set("Accept-Encoding", "gzip;q=0")
			response := httptest.NewRecorder()
			fixture.router.ServeHTTP(response, request)
			if response.Code != http.StatusServiceUnavailable || response.Body.Len() != 0 || response.Header().Get("Retry-After") != "1" {
				t.Errorf("uncacheable refusal = status %d, body %d, Retry-After %q", response.Code, response.Body.Len(), response.Header().Get("Retry-After"))
			}
			probe := awaitControllerExitProbe(t, runtime.exitProbe)
			if probe.charged != captureCharge {
				t.Errorf("uncacheable refusal charge = %d, want capture only %d", probe.charged, captureCharge)
			}
			assertControllerAdmissionIdle(t, fixture, runtime)
		})
	}

	t.Run("rollback_error_recorded", func(t *testing.T) {
		runtime := newControllerIdentityRuntime(t)
		runtime.exitProbe = make(chan controllerExitProbe, 1)
		var permit *middleware.CellPermit
		runtime.onPermit = func(acquired *middleware.CellPermit) { permit = acquired }
		logger := &recordingLogger{}
		fixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 1, cloneCharge, logger)
		seedControllerResponse(t, runtime, retained.Key, retained)
		writeErr := errors.New("rollback probe write failed")
		writer := newFixedPrefixErrorWriter(writeErr)
		var externalRollback error
		writer.beforeError = func() {
			externalRollback = permit.Rollback(cloneCharge)
		}
		fixture.router.ServeHTTP(writer, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
		if externalRollback != nil {
			t.Fatalf("external rollback failed: %v", externalRollback)
		}
		if writer.Code != http.StatusOK || writer.Body.String() != "router-prefix:" {
			t.Errorf("rollback failure changed the response: status %d, body %q", writer.Code, writer.Body.String())
		}
		probe := awaitControllerExitProbe(t, runtime.exitProbe)
		if len(probe.errors) != 2 || probe.errors[0] != writeErr || probe.errors[1] != middleware.ErrInvalidAdmissionCharge {
			t.Errorf("rollback failure errors = %v, want direct write error followed by ErrInvalidAdmissionCharge", probe.errors)
		}
		if probe.charged != 0 {
			t.Errorf("rollback failure charge = %d, want externally refunded zero", probe.charged)
		}
		if !logger.contains("generation response charge rollback failed") {
			t.Error("rollback failure was not logged")
		}
		assertControllerAdmissionIdle(t, fixture, runtime)
	})

	t.Run("waiter_write_error", func(t *testing.T) {
		runtime := newControllerIdentityRuntime(t)
		runtime.exitProbe = make(chan controllerExitProbe, 2)
		readStarted := make(chan struct{})
		readGate := make(chan struct{})
		releaseRead := cellReleaseOnCleanup(t, readGate)
		runtime.onRead = func() {
			if runtime.reads.Load() == 1 {
				close(readStarted)
				<-readGate
			}
		}
		fixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 2, leaderCharge+cloneCharge, logging.NewLogger(nil))
		leaderWriter := newBlockingCellWriter()
		t.Cleanup(leaderWriter.releaseWrite)
		leaderDone := serveCellRequestAsync(fixture.router, leaderWriter, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
		awaitCellSignal(t, readStarted, "captured leader storage read")

		writeErr := errors.New("waiter write failed")
		waiterWriter := newFixedPrefixErrorWriter(writeErr)
		waiterWriteStarted := make(chan struct{})
		waiterGate := make(chan struct{})
		releaseWaiterWrite := cellReleaseOnCleanup(t, waiterGate)
		waiterWriter.beforeError = func() {
			close(waiterWriteStarted)
			<-waiterGate
		}
		waiterDone := serveCellRequestAsync(fixture.router, waiterWriter, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
		require.Eventually(t, func() bool { return fixture.coalescer.Stats().Waiters == 1 }, 2*time.Second, time.Millisecond)
		releaseRead()
		awaitCellSignal(t, leaderWriter.started, "held leader response write")
		awaitCellSignal(t, waiterWriteStarted, "waiter response write")
		releaseWaiterWrite()
		awaitCellRequest(t, waiterDone)

		waiterProbe := awaitControllerExitProbe(t, runtime.exitProbe)
		if len(waiterProbe.errors) != 1 || waiterProbe.errors[0] != writeErr {
			t.Errorf("waiter write failure errors = %v, want direct error %v", waiterProbe.errors, writeErr)
		}
		if waiterProbe.charged != leaderCharge {
			t.Errorf("waiter write failure charge = %d, want held leader %d after waiter rollback", waiterProbe.charged, leaderCharge)
		}
		if waiterWriter.Code != http.StatusOK || waiterWriter.Body.String() != "router-prefix:" {
			t.Errorf("waiter write failure changed the response: status %d, body %q", waiterWriter.Code, waiterWriter.Body.String())
		}

		leaderWriter.releaseWrite()
		awaitCellRequest(t, leaderDone)
		leaderProbe := awaitControllerExitProbe(t, runtime.exitProbe)
		if leaderWriter.Code != http.StatusOK || leaderWriter.Body.Len() != int(captureCharge) || leaderProbe.charged != leaderCharge {
			t.Errorf("held leader exit = status %d, body %d, charge %d", leaderWriter.Code, leaderWriter.Body.Len(), leaderProbe.charged)
		}
		pins, releases, _ := runtime.counts()
		if pins != 2 || releases != 2 || runtime.reads.Load() != 1 || fixture.cachedResponseCount(runtime) != 1 {
			t.Errorf("waiter write failure owners = pins %d, releases %d, reads %d, entries %d", pins, releases, runtime.reads.Load(), fixture.cachedResponseCount(runtime))
		}
		assertControllerAdmissionIdle(t, fixture, runtime)
	})

	t.Run("waiter_refusal", func(t *testing.T) {
		runtime := newControllerIdentityRuntime(t)
		runtime.exitProbe = make(chan controllerExitProbe, 2)
		readStarted := make(chan struct{})
		readGate := make(chan struct{})
		releaseRead := cellReleaseOnCleanup(t, readGate)
		runtime.onRead = func() {
			if runtime.reads.Load() == 1 {
				close(readStarted)
				<-readGate
			}
		}
		fixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 2, leaderCharge, logging.NewLogger(nil))
		leaderWriter := newBlockingCellWriter()
		t.Cleanup(leaderWriter.releaseWrite)
		leaderDone := serveCellRequestAsync(fixture.router, leaderWriter, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
		awaitCellSignal(t, readStarted, "captured leader storage read")
		waiterResponse := httptest.NewRecorder()
		waiterGate := make(chan struct{})
		releaseWaiter := cellReleaseOnCleanup(t, waiterGate)
		waiterDone := serveCellRequestAsync(fixture.router, &gatedHeaderWriter{ResponseRecorder: waiterResponse, gate: waiterGate}, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
		require.Eventually(t, func() bool { return fixture.coalescer.Stats().Waiters == 1 }, 2*time.Second, time.Millisecond)
		releaseRead()
		awaitCellSignal(t, leaderWriter.started, "held leader response write")
		// The flight finishes before the leader charges O, so hold the waiter until the leader is writing.
		releaseWaiter()
		awaitCellRequest(t, waiterDone)
		if waiterResponse.Code != http.StatusServiceUnavailable || waiterResponse.Body.Len() != 0 || waiterResponse.Header().Get("Retry-After") != "1" {
			t.Errorf("waiter refusal = status %d, body %d, Retry-After %q", waiterResponse.Code, waiterResponse.Body.Len(), waiterResponse.Header().Get("Retry-After"))
		}
		waiterProbe := awaitControllerExitProbe(t, runtime.exitProbe)
		if waiterProbe.charged != leaderCharge {
			t.Errorf("waiter refusal charge = %d, want held leader baseline %d", waiterProbe.charged, leaderCharge)
		}
		if requests, charged := fixture.admission.Usage("cell-a"); requests != 1 || charged != leaderCharge {
			t.Errorf("waiter refusal left requests %d and charge %d, want one leader at %d", requests, charged, leaderCharge)
		}
		leaderWriter.releaseWrite()
		awaitCellRequest(t, leaderDone)
		leaderProbe := awaitControllerExitProbe(t, runtime.exitProbe)
		if leaderWriter.Code != http.StatusOK || leaderProbe.charged != leaderCharge {
			t.Errorf("refusal leader exit = status %d, charge %d, want 200 and %d", leaderWriter.Code, leaderProbe.charged, leaderCharge)
		}
		assertControllerAdmissionIdle(t, fixture, runtime)
	})

	t.Run("inner_recheck_refusal_shared", func(t *testing.T) {
		runtime := newControllerIdentityRuntime(t)
		runtime.exitProbe = make(chan controllerExitProbe, 2)
		fixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 2, cloneCharge-1, logging.NewLogger(nil))
		key := controllerGenerationKey(runtime)
		cancel, flightResult := startCanceledCellFlight(t, fixture.coalescer, key)
		responses := []*httptest.ResponseRecorder{httptest.NewRecorder(), httptest.NewRecorder()}
		done := make([]<-chan struct{}, len(responses))
		for i := range responses {
			done[i] = serveCellRequestAsync(fixture.router, responses[i], cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
		}
		require.Eventually(t, func() bool { return fixture.coalescer.Stats().Waiters == 2 }, 2*time.Second, time.Millisecond)
		seedControllerResponse(t, runtime, key, retained)
		cancel()
		if err := awaitCellError(t, flightResult); !errors.Is(err, context.Canceled) {
			t.Fatalf("managed flight error = %v, want context.Canceled", err)
		}
		for i := range responses {
			awaitCellRequest(t, done[i])
			if responses[i].Code != http.StatusServiceUnavailable || responses[i].Body.Len() != 0 || responses[i].Header().Get("Retry-After") != "1" {
				t.Errorf("shared recheck waiter %d = status %d, body %d, Retry-After %q", i, responses[i].Code, responses[i].Body.Len(), responses[i].Header().Get("Retry-After"))
			}
			probe := awaitControllerExitProbe(t, runtime.exitProbe)
			if probe.charged != 0 {
				t.Errorf("shared recheck waiter %d charge = %d, want zero", i, probe.charged)
			}
		}
		if runtime.reads.Load() != 0 {
			t.Errorf("shared recheck unexpectedly captured: reads %d", runtime.reads.Load())
		}
		assertControllerAdmissionIdle(t, fixture, runtime)
	})
}

func TestCacheRecheckCloneReservation(t *testing.T) {
	accounting := warmControllerIdentityResponseAccounting(t)
	cloneCharge := accounting.cloneCharge
	retained := accounting.retained

	t.Run("success", func(t *testing.T) {
		runtime := newControllerIdentityRuntime(t)
		runtime.exitProbe = make(chan controllerExitProbe, 1)
		fixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 1, 2*cloneCharge, logging.NewLogger(nil))
		key := controllerGenerationKey(runtime)
		cancel, flightResult := startCanceledCellFlight(t, fixture.coalescer, key)
		response := httptest.NewRecorder()
		done := serveCellRequestAsync(fixture.router, response, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
		require.Eventually(t, func() bool { return fixture.coalescer.Stats().Waiters == 1 }, 2*time.Second, time.Millisecond)
		seedControllerResponse(t, runtime, key, retained)
		cancel()
		if err := awaitCellError(t, flightResult); !errors.Is(err, context.Canceled) {
			t.Fatalf("managed flight error = %v, want context.Canceled", err)
		}
		awaitCellRequest(t, done)
		if response.Code != http.StatusOK || response.Body.String() != accounting.body {
			t.Errorf("recheck success response = status %d, body %q", response.Code, response.Body.String())
		}
		probe := awaitControllerExitProbe(t, runtime.exitProbe)
		if probe.charged != 2*cloneCharge || len(probe.errors) != 0 {
			t.Errorf("recheck success exit = charge %d, errors %v, want %d and no errors", probe.charged, probe.errors, 2*cloneCharge)
		}
		if runtime.reads.Load() != 0 {
			t.Errorf("recheck success unexpectedly captured: reads %d", runtime.reads.Load())
		}
		assertControllerAdmissionIdle(t, fixture, runtime)
	})

	for _, test := range []struct {
		name             string
		cancelAfterFirst bool
		limit            int64
	}{
		{name: "second_charge_refusal", limit: cloneCharge},
		{name: "cancellation_after_first_charge", cancelAfterFirst: true, limit: 2 * cloneCharge},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime := newControllerIdentityRuntime(t)
			runtime.exitProbe = make(chan controllerExitProbe, 1)
			recheckCtx := newRecheckCancelContext(test.cancelAfterFirst)
			runtime.onPin = recheckCtx.arm
			var fixture cellRouterFixture
			var afterFirstCharge atomic.Int64
			recheckCtx.chargeReached = func() bool {
				_, charged := fixture.admission.Usage("cell-a")
				afterFirstCharge.Store(charged)
				return charged == cloneCharge
			}
			fixture = newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 1, test.limit, logging.NewLogger(nil))
			key := controllerGenerationKey(runtime)
			cancel, flightResult := startCanceledCellFlight(t, fixture.coalescer, key)
			response := httptest.NewRecorder()
			request := cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a").WithContext(recheckCtx)
			done := serveCellRequestAsync(fixture.router, response, request)
			require.Eventually(t, func() bool { return fixture.coalescer.Stats().Waiters == 1 }, 2*time.Second, time.Millisecond)
			seedControllerResponse(t, runtime, key, retained)
			cancel()
			if err := awaitCellError(t, flightResult); !errors.Is(err, context.Canceled) {
				t.Fatalf("managed flight error = %v, want context.Canceled", err)
			}
			awaitCellRequest(t, done)
			probe := awaitControllerExitProbe(t, runtime.exitProbe)
			if charged := afterFirstCharge.Load(); charged != cloneCharge {
				t.Errorf("charge after inner recheck = %d, want first return copy %d", charged, cloneCharge)
			}
			if test.cancelAfterFirst {
				if response.Body.Len() != 0 {
					t.Errorf("cancellation returned %d payload bytes, want none", response.Body.Len())
				}
			} else if response.Code != http.StatusServiceUnavailable || response.Body.Len() != 0 || response.Header().Get("Retry-After") != "1" {
				t.Errorf("second-charge refusal = status %d, body %d, Retry-After %q", response.Code, response.Body.Len(), response.Header().Get("Retry-After"))
			}
			if probe.charged != 0 {
				t.Errorf("recheck failure charge = %d, want zero after rollback", probe.charged)
			}
			assertControllerAdmissionIdle(t, fixture, runtime)
		})
	}
}

func TestOverloadRecoveryAfterStressRemoved(t *testing.T) {
	runtimeA := newSplitCellRuntime("cell-a", 1)
	runtimeB := newSplitCellRuntime("cell-b", 1)
	initialA := runtimeA.identitySnapshot()
	initialB := runtimeB.identitySnapshot()
	fixture := newCellRouterFixture(t, map[string]*testCellRuntime{"cell-a": runtimeA, "cell-b": runtimeB}, 2)
	permitA, _ := fixture.admission.TryAcquire(context.Background(), "cell-a")
	permitA2, _ := fixture.admission.TryAcquire(context.Background(), "cell-a")
	permitB, _ := fixture.admission.TryAcquire(context.Background(), "cell-b")
	permitB2, _ := fixture.admission.TryAcquire(context.Background(), "cell-b")
	for _, credential := range []string{"sdk-a", "sdk-b"} {
		response := httptest.NewRecorder()
		fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", credential))
		if response.Code != http.StatusServiceUnavailable || response.Header().Get("Retry-After") != "1" {
			t.Fatalf("synchronized overload for %s = %d", credential, response.Code)
		}
	}
	permitA.Release()
	permitA2.Release()
	permitB.Release()
	permitB2.Release()
	var wg sync.WaitGroup
	statuses := make(chan int, 4)
	for i := 0; i < 4; i++ {
		credential := "sdk-a"
		if i%2 == 1 {
			credential = "sdk-b"
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			response := httptest.NewRecorder()
			fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", credential))
			if response.Code != http.StatusOK {
				statuses <- response.Code
			}
		}()
	}
	wg.Wait()
	close(statuses)
	for status := range statuses {
		t.Errorf("request after stress removal status = %d", status)
	}
	for _, cell := range []string{"cell-a", "cell-b"} {
		if requests, bytes := fixture.admission.Usage(cell); requests != 0 || bytes != 0 {
			t.Fatalf("%s retained %d requests and %d bytes", cell, requests, bytes)
		}
	}
	if stats := fixture.coalescer.Stats(); stats.Flights != 0 || stats.Waiters != 0 {
		t.Fatalf("flights leaked after stress removal: %#v", stats)
	}
	assertPinIdentitySequence(t, runtimeA, initialA, 2)
	assertPinIdentitySequence(t, runtimeB, initialB, 2)
	testOverloadPanicAndCancellationPromotion(t)
}

func testOverloadPanicAndCancellationPromotion(t *testing.T) {
	t.Run("leader panic promotes one healthy route leader", func(t *testing.T) {
		runtime := newSplitCellRuntime("cell-a", 1)
		initial := runtime.identitySnapshot()
		fixture := newCellRouterFixture(t, map[string]*testCellRuntime{"cell-a": runtime}, 3)
		started := make(chan struct{})
		release := make(chan struct{})
		runtime.onRead = func() {
			if runtime.reads.Load() == 1 {
				close(started)
				<-release
				panic("route leader failed")
			}
		}
		results := make(chan *httptest.ResponseRecorder, 3)
		go func() {
			response := httptest.NewRecorder()
			fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
			results <- response
		}()
		<-started
		for i := 0; i < 2; i++ {
			go func() {
				response := httptest.NewRecorder()
				fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
				results <- response
			}()
		}
		require.Eventually(t, func() bool { return fixture.coalescer.Stats().Waiters == 2 }, 2*time.Second, time.Millisecond)
		close(release)
		ok := 0
		failed := 0
		for i := 0; i < 3; i++ {
			response := <-results
			switch response.Code {
			case http.StatusOK:
				ok++
				if response.Body.Len() == 0 {
					t.Fatal("healthy promotion returned an empty success")
				}
			case http.StatusInternalServerError:
				failed++
			default:
				t.Fatalf("unexpected panic-route status %d", response.Code)
			}
		}
		events, keys := fixture.observer.snapshot()
		if ok != 2 || failed != 1 || runtime.reads.Load() != 2 || fixture.cachedResponseCount(runtime) != 1 {
			t.Fatalf("panic promotion ok/failed/reads/entries = %d/%d/%d/%d, events %v, keys %#v", ok, failed, runtime.reads.Load(), fixture.cachedResponseCount(runtime), events, keys)
		}
		pins, releases, _ := runtime.counts()
		if pins != 3 || releases != 3 {
			t.Fatalf("panic promotion pin cleanup = %d/%d", pins, releases)
		}
		assertPinIdentitySequence(t, runtime, initial, 3)
		if requests, bytes := fixture.admission.Usage("cell-a"); requests != 0 || bytes != 0 {
			t.Fatalf("panic promotion admission cleanup = %d/%d", requests, bytes)
		}
		if stats := fixture.coalescer.Stats(); stats.Flights != 0 || stats.Waiters != 0 {
			t.Fatalf("panic promotion flight cleanup = %#v", stats)
		}
	})

	t.Run("leader cancellation promotes one healthy route leader", func(t *testing.T) {
		runtime := newSplitCellRuntime("cell-a", 1)
		initial := runtime.identitySnapshot()
		fixture := newCellRouterFixture(t, map[string]*testCellRuntime{"cell-a": runtime}, 3)
		leaderCtx, cancelLeader := context.WithCancel(context.Background())
		started := make(chan struct{})
		runtime.onRead = func() {
			if runtime.reads.Load() == 1 {
				close(started)
				<-leaderCtx.Done()
			}
		}
		leaderResult := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			response := httptest.NewRecorder()
			request := cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a").WithContext(leaderCtx)
			fixture.router.ServeHTTP(response, request)
			leaderResult <- response
		}()
		<-started
		waiterResults := make(chan *httptest.ResponseRecorder, 2)
		for i := 0; i < 2; i++ {
			go func() {
				response := httptest.NewRecorder()
				fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
				waiterResults <- response
			}()
		}
		require.Eventually(t, func() bool { return fixture.coalescer.Stats().Waiters == 2 }, 2*time.Second, time.Millisecond)
		cancelLeader()
		if response := <-leaderResult; response.Code != http.StatusOK || response.Body.Len() != 0 {
			t.Fatalf("cancelled leader response = %d, body %d, want nothing written (recorder default 200)", response.Code, response.Body.Len())
		}
		for i := 0; i < 2; i++ {
			response := <-waiterResults
			if response.Code != http.StatusOK || response.Body.Len() == 0 {
				t.Fatalf("cancelled leader waiter response = %d, body %d", response.Code, response.Body.Len())
			}
		}
		events, keys := fixture.observer.snapshot()
		if runtime.reads.Load() != 2 || fixture.cachedResponseCount(runtime) != 1 {
			t.Fatalf("cancellation promotion reads/entries = %d/%d, events %v, keys %#v", runtime.reads.Load(), fixture.cachedResponseCount(runtime), events, keys)
		}
		pins, releases, _ := runtime.counts()
		if pins != 3 || releases != 3 {
			t.Fatalf("cancellation promotion pin cleanup = %d/%d", pins, releases)
		}
		assertPinIdentitySequence(t, runtime, initial, 3)
		if requests, bytes := fixture.admission.Usage("cell-a"); requests != 0 || bytes != 0 {
			t.Fatalf("cancellation promotion admission cleanup = %d/%d", requests, bytes)
		}
		if stats := fixture.coalescer.Stats(); stats.Flights != 0 || stats.Waiters != 0 {
			t.Fatalf("cancellation promotion flight cleanup = %#v", stats)
		}
	})
}

type blockingCancellationWriter struct {
	mu      sync.Mutex
	header  http.Header
	status  int
	started chan struct{}
	once    sync.Once
	ctx     context.Context
}

func newBlockingCancellationWriter(ctx context.Context) *blockingCancellationWriter {
	return &blockingCancellationWriter{header: make(http.Header), started: make(chan struct{}), ctx: ctx}
}

func (w *blockingCancellationWriter) Header() http.Header { return w.header }

func (w *blockingCancellationWriter) WriteHeader(status int) {
	w.mu.Lock()
	w.status = status
	w.mu.Unlock()
}

func (w *blockingCancellationWriter) Write(body []byte) (int, error) {
	w.once.Do(func() { close(w.started) })
	<-w.ctx.Done()
	return 0, w.ctx.Err()
}

func TestRequestCancellationReleasesAdmissionAndPins(t *testing.T) {
	runtimeA := newSplitCellRuntime("cell-a", 1)
	fixture := newCellRouterFixture(t, map[string]*testCellRuntime{"cell-a": runtimeA}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	request := cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a").WithContext(ctx)
	request.Header.Set("Accept-Encoding", "gzip")
	writer := newBlockingCancellationWriter(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		fixture.router.ServeHTTP(writer, request)
	}()
	select {
	case <-writer.started:
	case <-time.After(2 * time.Second):
		t.Fatal("response write did not start")
	}
	_, releases, _ := runtimeA.counts()
	requests, _ := fixture.admission.Usage("cell-a")
	if releases != 1 || requests != 1 {
		t.Fatalf("blocked write pin/permit state: releases %d, admissions %d", releases, requests)
	}
	next := runtimeA.identitySnapshot()
	next.Generation++
	runtimeA.setIdentity(next)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation did not release the blocked response")
	}
	pins, releases, identities := runtimeA.counts()
	if pins != 1 || releases != 1 || len(identities) != 1 || identities[0].Generation != 1 {
		t.Fatalf("cancellation pins/releases = %d/%d, identities %#v", pins, releases, identities)
	}
	if requests, bytes := fixture.admission.Usage("cell-a"); requests != 0 || bytes != 0 {
		t.Fatalf("cancellation retained admission: %d requests, %d bytes", requests, bytes)
	}
	if runtimeA.reads.Load() != 1 {
		t.Fatalf("post-release store reads = %d", runtimeA.reads.Load())
	}
	if values := writer.Header().Values("Content-Encoding"); len(values) != 1 || values[0] != "gzip" {
		t.Fatalf("final response encoding owners = %#v, want one gzip", values)
	}
	if stats := fixture.coalescer.Stats(); stats.Flights != 0 || stats.Waiters != 0 {
		t.Fatalf("cancellation leaked flights: %#v", stats)
	}
	testFlushCancellationBoundsPinAge(t)
}

type blockingFlushWriter struct {
	mu      sync.Mutex
	header  http.Header
	status  int
	started chan struct{}
	ctx     context.Context
	once    sync.Once
	writes  int
	flushes int
}

func newBlockingFlushWriter(ctx context.Context) *blockingFlushWriter {
	return &blockingFlushWriter{header: make(http.Header), status: http.StatusOK, started: make(chan struct{}), ctx: ctx}
}

func (w *blockingFlushWriter) Header() http.Header { return w.header }
func (w *blockingFlushWriter) WriteHeader(status int) {
	w.mu.Lock()
	w.status = status
	w.mu.Unlock()
}
func (w *blockingFlushWriter) Write(body []byte) (int, error) {
	w.mu.Lock()
	w.writes++
	w.mu.Unlock()
	return len(body), nil
}
func (w *blockingFlushWriter) Flush() {
	w.mu.Lock()
	w.flushes++
	w.mu.Unlock()
	w.once.Do(func() { close(w.started) })
	<-w.ctx.Done()
}

func testFlushCancellationBoundsPinAge(t *testing.T) {
	runtime := newSplitCellRuntime("cell-a", 1)
	fixture := newCellRouterFixture(t, map[string]*testCellRuntime{"cell-a": runtime}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	request := cellRequest(http.MethodGet, "/api/flush", "sdk-a").WithContext(ctx)
	writer := newBlockingFlushWriter(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		fixture.router.ServeHTTP(writer, request)
	}()
	select {
	case <-writer.started:
	case <-time.After(2 * time.Second):
		t.Fatal("final response flush did not start")
	}
	_, releases, _ := runtime.counts()
	requests, _ := fixture.admission.Usage("cell-a")
	if releases != 1 || requests != 1 {
		t.Fatalf("blocked flush pin/permit state: releases %d, admissions %d", releases, requests)
	}
	next := runtime.identitySnapshot()
	next.Generation++
	runtime.setIdentity(next)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation did not release the blocked flush")
	}
	pins, releases, identities := runtime.counts()
	if pins != 1 || releases != 1 || len(identities) != 1 || identities[0].Generation != 1 {
		t.Fatalf("flush pins/releases = %d/%d, identities %#v", pins, releases, identities)
	}
	if requests, bytes := fixture.admission.Usage("cell-a"); requests != 0 || bytes != 0 {
		t.Fatalf("flush retained admission: %d requests, %d bytes", requests, bytes)
	}
	writer.mu.Lock()
	writes, flushes := writer.writes, writer.flushes
	writer.mu.Unlock()
	if writes != 1 || flushes != 1 {
		t.Fatalf("final response write/flush owners = %d/%d", writes, flushes)
	}
	if runtime.reads.Load() != 0 {
		t.Fatalf("flush route unexpectedly read storage: %d", runtime.reads.Load())
	}
	response := httptest.NewRecorder()
	fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, "/api/splitChanges?since=-1", "sdk-a"))
	if response.Code != http.StatusOK {
		t.Fatalf("request after flush cancellation status = %d", response.Code)
	}
	pins, releases, identities = runtime.counts()
	if pins != 2 || releases != 2 || len(identities) != 2 || identities[0].Generation != 1 || identities[1].Generation != 2 {
		t.Fatalf("old pin outlived its bounded request: pins/releases %d/%d, identities %#v", pins, releases, identities)
	}
	if runtime.reads.Load() != 1 {
		t.Fatalf("new pin did not perform exactly one current store read: %d", runtime.reads.Load())
	}
	if stats := fixture.coalescer.Stats(); stats.Flights != 0 || stats.Waiters != 0 {
		t.Fatalf("flush cancellation leaked flights: %#v", stats)
	}
}

type upstreamFetcherFunc func(*service.FlagRequestParams) (dtos.FFResponse, error)

func (f upstreamFetcherFunc) Fetch(params *service.FlagRequestParams) (dtos.FFResponse, error) {
	return f(params)
}

func (f upstreamFetcherFunc) IsProxy() bool { return false }

type testUpstreamResponse struct {
	ffSince int64
	ffTill  int64
	rbSince int64
	rbTill  int64
}

func (r testUpstreamResponse) NeedsAnotherFetch() bool { return false }
func (r testUpstreamResponse) RuleBasedSegments() []dtos.RuleBasedSegmentDTO {
	return []dtos.RuleBasedSegmentDTO{}
}
func (r testUpstreamResponse) FeatureFlags() []dtos.SplitDTO { return []dtos.SplitDTO{} }
func (r testUpstreamResponse) FFTill() int64                 { return r.ffTill }
func (r testUpstreamResponse) RBTill() int64                 { return r.rbTill }
func (r testUpstreamResponse) FFSince() int64                { return r.ffSince }
func (r testUpstreamResponse) RBSince() int64                { return r.rbSince }

func decodeRuleChanges(t *testing.T, response *httptest.ResponseRecorder) dtos.RuleChangesDTO {
	t.Helper()
	var changes dtos.RuleChangesDTO
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &changes))
	return changes
}

func TestOldSinceRoutesUpstreamWithoutCaching(t *testing.T) {
	t.Run("feature_flags", func(t *testing.T) {
		runtime := newSplitCellRuntime("cell-a", 1)
		splits := runtime.deps.SplitStorage.(*psmocks.ProxySplitStorageMock)
		splits.On("ChangesSince", int64(5), []string(nil)).Return(&dtos.SplitChangesDTO{}, storage.ErrSinceParamTooOld).Twice()
		var calls atomic.Int32
		runtime.deps.Fetcher = upstreamFetcherFunc(func(params *service.FlagRequestParams) (dtos.FFResponse, error) {
			calls.Add(1)
			if params.ChangeNumber() != 5 {
				t.Errorf("upstream feature-flag cursor = %d, want 5", params.ChangeNumber())
			}
			return testUpstreamResponse{ffSince: 5, ffTill: 105, rbSince: -1, rbTill: 1}, nil
		})
		fixture := newCellRouterFixture(t, map[string]*testCellRuntime{"cell-a": runtime}, 1)
		for i := 0; i < 2; i++ {
			response := httptest.NewRecorder()
			fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, "/api/splitChanges?since=5&rbSince=-1&s=1.3", "sdk-a"))
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			changes := decodeRuleChanges(t, response)
			require.Equal(t, int64(105), changes.FeatureFlags.Till)
		}
		require.Equal(t, int32(2), calls.Load(), "upstream old-since response was retained")
		splits.AssertNumberOfCalls(t, "ChangesSince", 2)
	})

	t.Run("rule_based_segments", func(t *testing.T) {
		runtime := newSplitCellRuntime("cell-a", 1)
		ruleBased := runtime.deps.RuleBasedSegmentStorage.(*psmocks.MockProxyRuleBasedSegmentStorage)
		ruleBased.On("ChangesSince", int64(7)).Return(&dtos.RuleBasedSegmentsDTO{}, storage.ErrSinceParamTooOld).Twice()
		var calls atomic.Int32
		runtime.deps.Fetcher = upstreamFetcherFunc(func(params *service.FlagRequestParams) (dtos.FFResponse, error) {
			calls.Add(1)
			if params.ChangeNumberRB() != 7 {
				t.Errorf("upstream rule-based cursor = %d, want 7", params.ChangeNumberRB())
			}
			return testUpstreamResponse{ffSince: -1, ffTill: 1, rbSince: 7, rbTill: 107}, nil
		})
		fixture := newCellRouterFixture(t, map[string]*testCellRuntime{"cell-a": runtime}, 1)
		for i := 0; i < 2; i++ {
			response := httptest.NewRecorder()
			fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, "/api/splitChanges?since=-1&rbSince=7&s=1.3", "sdk-a"))
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			changes := decodeRuleChanges(t, response)
			require.Equal(t, int64(107), changes.RuleBasedSegments.Till)
		}
		require.Equal(t, int32(2), calls.Load(), "upstream old-since response was retained")
		ruleBased.AssertNumberOfCalls(t, "ChangesSince", 2)
	})

	t.Run("identical_requests", func(t *testing.T) {
		runtime := newSplitCellRuntime("cell-a", 1)
		splits := runtime.deps.SplitStorage.(*psmocks.ProxySplitStorageMock)
		splits.On("ChangesSince", int64(5), []string(nil)).Return(&dtos.SplitChangesDTO{}, storage.ErrSinceParamTooOld).Twice()
		var calls atomic.Int32
		started := make(chan struct{})
		release := make(chan struct{})
		var startOnce sync.Once
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		runtime.deps.Fetcher = upstreamFetcherFunc(func(params *service.FlagRequestParams) (dtos.FFResponse, error) {
			calls.Add(1)
			startOnce.Do(func() { close(started) })
			<-release
			return testUpstreamResponse{ffSince: 5, ffTill: 105, rbSince: -1, rbTill: 1}, nil
		})
		fixture := newCellRouterFixture(t, map[string]*testCellRuntime{"cell-a": runtime}, 2)
		responses := []*httptest.ResponseRecorder{httptest.NewRecorder(), httptest.NewRecorder()}
		var wg sync.WaitGroup
		wg.Add(1)
		t.Cleanup(func() { unblock(); wg.Wait() })
		go func() {
			defer wg.Done()
			fixture.router.ServeHTTP(responses[0], cellRequest(http.MethodGet, "/api/splitChanges?since=5&rbSince=-1&s=1.3", "sdk-a"))
		}()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("old-since request did not reach upstream")
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			fixture.router.ServeHTTP(responses[1], cellRequest(http.MethodGet, "/api/splitChanges?since=5&rbSince=-1&s=1.3", "sdk-a"))
		}()
		require.Eventually(t, func() bool { return fixture.coalescer.Stats().Waiters == 1 }, 2*time.Second, time.Millisecond)
		unblock()
		wg.Wait()
		for _, response := range responses {
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			require.Equal(t, int64(105), decodeRuleChanges(t, response).FeatureFlags.Till)
		}
		require.Equal(t, int32(1), calls.Load(), "identical old-since requests did not coalesce")
		third := httptest.NewRecorder()
		fixture.router.ServeHTTP(third, cellRequest(http.MethodGet, "/api/splitChanges?since=5&rbSince=-1&s=1.3", "sdk-a"))
		require.Equal(t, http.StatusOK, third.Code, third.Body.String())
		require.Equal(t, int32(2), calls.Load(), "coalesced upstream response was retained")
	})

	t.Run("different_cursors", func(t *testing.T) {
		runtime := newSplitCellRuntime("cell-a", 1)
		splits := runtime.deps.SplitStorage.(*psmocks.ProxySplitStorageMock)
		for _, since := range []int64{5, 6} {
			splits.On("ChangesSince", since, []string(nil)).Return(&dtos.SplitChangesDTO{}, storage.ErrSinceParamTooOld).Once()
		}
		var calls atomic.Int32
		bothStarted := make(chan struct{})
		var once sync.Once
		runtime.deps.Fetcher = upstreamFetcherFunc(func(params *service.FlagRequestParams) (dtos.FFResponse, error) {
			if calls.Add(1) == 2 {
				once.Do(func() { close(bothStarted) })
			}
			select {
			case <-bothStarted:
			case <-time.After(2 * time.Second):
				return nil, errors.New("different cursors were incorrectly coalesced")
			}
			since := params.ChangeNumber()
			return testUpstreamResponse{ffSince: since, ffTill: 100 + since, rbSince: -1, rbTill: 1}, nil
		})
		fixture := newCellRouterFixture(t, map[string]*testCellRuntime{"cell-a": runtime}, 2)
		responses := []*httptest.ResponseRecorder{httptest.NewRecorder(), httptest.NewRecorder()}
		var wg sync.WaitGroup
		wg.Add(2)
		for i, since := range []int64{5, 6} {
			go func(i int, since int64) {
				defer wg.Done()
				path := fmt.Sprintf("/api/splitChanges?since=%d&rbSince=-1&s=1.3", since)
				fixture.router.ServeHTTP(responses[i], cellRequest(http.MethodGet, path, "sdk-a"))
			}(i, since)
		}
		wg.Wait()
		require.Equal(t, int32(2), calls.Load())
		for i, wantTill := range []int64{105, 106} {
			require.Equal(t, http.StatusOK, responses[i].Code, responses[i].Body.String())
			require.Equal(t, wantTill, decodeRuleChanges(t, responses[i]).FeatureFlags.Till)
		}
	})
}

func TestSDKFailuresLogCellAndRoute(t *testing.T) {
	tests := []struct {
		name   string
		path   string
		route  string
		status int
		cause  string
		setup  func(*testCellRuntime)
	}{
		{
			name:   "split_storage",
			path:   "/api/splitChanges?since=5&rbSince=-1&s=1.3",
			route:  "/api/splitChanges",
			status: http.StatusInternalServerError,
			cause:  "forced split storage failure",
			setup: func(runtime *testCellRuntime) {
				splits := runtime.deps.SplitStorage.(*psmocks.ProxySplitStorageMock)
				splits.On("ChangesSince", int64(5), []string(nil)).Return((*dtos.SplitChangesDTO)(nil), errors.New("forced split storage failure")).Once()
			},
		},
		{
			name:   "split_upstream",
			path:   "/api/splitChanges?since=5&rbSince=-1&s=1.3",
			route:  "/api/splitChanges",
			status: http.StatusInternalServerError,
			cause:  "forced upstream failure",
			setup: func(runtime *testCellRuntime) {
				splits := runtime.deps.SplitStorage.(*psmocks.ProxySplitStorageMock)
				splits.On("ChangesSince", int64(5), []string(nil)).Return((*dtos.SplitChangesDTO)(nil), storage.ErrSinceParamTooOld).Once()
				runtime.deps.Fetcher = upstreamFetcherFunc(func(*service.FlagRequestParams) (dtos.FFResponse, error) {
					return nil, errors.New("forced upstream failure")
				})
			},
		},
		{
			name:   "segment_not_found",
			path:   "/api/segmentChanges/segment-a?since=-1",
			route:  "/api/segmentChanges/:name",
			status: http.StatusNotFound,
			cause:  "not present",
			setup: func(runtime *testCellRuntime) {
				segments := &psmocks.ProxySegmentStorageMock{}
				segments.On("ChangesSince", "segment-a", int64(-1)).Return((*dtos.SegmentChangesDTO)(nil), storage.ErrSegmentNotFound).Once()
				runtime.deps.SegmentStorage = segments
			},
		},
		{
			name:   "segment_storage",
			path:   "/api/segmentChanges/segment-a?since=-1",
			route:  "/api/segmentChanges/:name",
			status: http.StatusInternalServerError,
			cause:  "forced segment changes failure",
			setup: func(runtime *testCellRuntime) {
				segments := &psmocks.ProxySegmentStorageMock{}
				segments.On("ChangesSince", "segment-a", int64(-1)).Return((*dtos.SegmentChangesDTO)(nil), errors.New("forced segment changes failure")).Once()
				runtime.deps.SegmentStorage = segments
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runtime := newSplitCellRuntime("cell-a", 1)
			tc.setup(runtime)
			logger := &recordingLogger{}
			fixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 1, 1<<20, logger)
			response := httptest.NewRecorder()
			fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, tc.path, "sdk-a"))
			require.Equal(t, tc.status, response.Code)
			require.Equal(t, 1, logger.count(tc.cause), "underlying failure was not logged exactly once")
			require.True(t, logger.containsEntry(tc.cause, tc.route, "cell-a"), "cause, registered route and resolved cell were not logged together")
			require.False(t, logger.contains("sdk-a"), "credential reached the log sink")
			require.False(t, logger.contains("Authorization"), "credential header reached the log sink")
		})
	}
}

func TestSDKHandlersDoNotLogUserKey(t *testing.T) {
	const userKey = "raw-user-key-that-must-not-be-logged"
	for _, tc := range []struct {
		name  string
		path  string
		route string
	}{
		{name: "my_segments", path: "/api/mySegments/" + userKey, route: "/api/mySegments/:key"},
		{name: "memberships", path: "/api/memberships/" + userKey, route: "/api/memberships/:key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime := newSplitCellRuntime("cell-a", 1)
			segments := &psmocks.ProxySegmentStorageMock{}
			segments.On("SegmentsFor", userKey).Return([]string(nil), errors.New("forced segment lookup failure")).Once()
			runtime.deps.SegmentStorage = segments
			logger := &recordingLogger{}
			fixture := newCellRouterFixtureWithOptions(t, map[string]*testCellRuntime{"cell-a": runtime}, 1, 1<<20, logger)
			response := httptest.NewRecorder()
			fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, tc.path, "sdk-a"))
			require.Equal(t, http.StatusInternalServerError, response.Code)
			require.True(t, logger.contains("forced segment lookup failure"), "underlying error was not logged")
			require.True(t, logger.containsEntry(tc.route, "cell-a"), "registered route and resolved cell were not logged together")
			require.False(t, logger.contains(userKey), "raw user key reached the log sink")
			require.False(t, logger.contains("sdk-a"), "credential reached the log sink")
			require.False(t, logger.contains("Authorization"), "credential header reached the log sink")
			segments.AssertExpectations(t)
		})
	}
}
