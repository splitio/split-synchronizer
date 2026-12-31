package caching_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/service/api/specs"
	"github.com/splitio/go-toolkit/v5/logging"
	. "github.com/splitio/split-synchronizer/v5/splitio/proxy/caching"
	proxyconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/controllers"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/controllers/middleware"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/flagsets"
	proxystorage "github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	psmocks "github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/mocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// cancellationOnCompletionContext forces the flight-completion select branch while Err models cancellation immediately afterward.
type cancellationOnCompletionContext struct {
	context.Context
	cancelled atomic.Bool
}

func (c *cancellationOnCompletionContext) Done() <-chan struct{} { return nil }
func (c *cancellationOnCompletionContext) Err() error {
	if c.cancelled.Load() {
		return context.Canceled
	}
	return nil
}

type mountedCellRuntime struct {
	identity      GenerationIdentity
	responses     *ResponseMap
	liveResponses bool
	deps          controllers.SDKDependencies
	reads         atomic.Int32
	failedReads   atomic.Int32
	negativeReads atomic.Int32
	beforeRead    func()
	pins          atomic.Int32
	releases      atomic.Int32
}

type mountedGenerationPin struct {
	runtime   *mountedCellRuntime
	identity  GenerationIdentity
	responses *ResponseMap
	once      sync.Once
}

func (p *mountedGenerationPin) Identity() GenerationIdentity { return p.identity }
func (p *mountedGenerationPin) UpperCursors() CursorBounds {
	return CursorBounds{"flags": 1, "rules": 1}
}

func (p *mountedGenerationPin) Responses() *ResponseMap {
	if p.runtime.liveResponses {
		return p.runtime.responses
	}
	return p.responses
}
func (p *mountedGenerationPin) SDKDependencies() controllers.SDKDependencies { return p.runtime.deps }
func (p *mountedGenerationPin) Release() error {
	p.once.Do(func() { p.runtime.releases.Add(1) })
	return nil
}

func (r *mountedCellRuntime) Pin(ctx context.Context) (controllers.GenerationPin, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.pins.Add(1)
	return &mountedGenerationPin{runtime: r, identity: r.identity, responses: r.responses}, nil
}

type mountedCacheFixture struct {
	router    *gin.Engine
	runtime   *mountedCellRuntime
	admission *middleware.CellAdmission
	coalescer *Coalescer
}

func newMountedCacheFixture(t *testing.T, maxBytes int64) mountedCacheFixture {
	t.Helper()
	runtime := &mountedCellRuntime{identity: GenerationIdentity{Cell: "cell-a", Generation: 1, Revision: 1, Spec: specs.FLAG_V1_3}, responses: NewResponseMap(8, maxBytes)}
	splits := &psmocks.ProxySplitStorageMock{}
	splits.On("ChangesSince", int64(-1), mock.Anything).
		Return(&dtos.SplitChangesDTO{Since: -1, Till: 1, Splits: []dtos.SplitDTO{}}, nil).
		Run(func(mock.Arguments) {
			runtime.reads.Add(1)
			if runtime.beforeRead != nil {
				runtime.beforeRead()
			}
		})
	splits.On("ChangesSince", int64(500), mock.Anything).
		Return(&dtos.SplitChangesDTO{}, errors.New("forced split storage failure")).
		Run(func(mock.Arguments) { runtime.failedReads.Add(1) })
	ruleBased := &psmocks.MockProxyRuleBasedSegmentStorage{}
	ruleBased.On("ChangesSince", int64(-1)).Return(&dtos.RuleBasedSegmentsDTO{}, nil)
	ruleBased.On("ChangesSince", int64(500)).Return(&dtos.RuleBasedSegmentsDTO{}, nil)
	segments := &psmocks.ProxySegmentStorageMock{}
	segments.On("SegmentsFor", "user").Return([]string{}, nil)
	segments.On("ChangesSince", "segment", int64(-1)).Return(&dtos.SegmentChangesDTO{}, nil)
	segments.On("ChangesSince", "missing", int64(-1)).
		Return(&dtos.SegmentChangesDTO{}, proxystorage.ErrSegmentNotFound).
		Run(func(mock.Arguments) { runtime.negativeReads.Add(1) })
	largeSegments := &psmocks.ProxyLargeSegmentStorageMock{}
	largeSegments.On("LargeSegmentsForUser", "user").Return([]string{})
	runtime.deps = controllers.SDKDependencies{
		SplitStorage: splits, SegmentStorage: segments, RuleBasedSegmentStorage: ruleBased,
		FlagSetMatcher: flagsets.NewMatcher(false, nil), LargeSegmentStorage: largeSegments, SpecVersion: specs.FLAG_V1_3,
	}
	registry, err := middleware.NewCredentialRegistry([]proxyconf.CredentialBinding{
		{Credential: "sdk-a", CellReference: "cell-a", Scopes: []string{proxyconf.ScopeSDK}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	resolver := middleware.NewRequestResolver(registry, func(string) (any, bool) { return runtime, true })
	admission, err := middleware.NewCellAdmission(middleware.CellAdmissionLimits{Requests: 32, Bytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	coalescer, err := NewCoalescer(CoalescerLimits{MaxFlights: 32, MaxWaiters: 32})
	if err != nil {
		t.Fatal(err)
	}
	controller := controllers.NewSdkServerController(logging.NewLogger(nil), nil, nil, nil, nil, flagsets.NewMatcher(false, nil), nil, specs.FLAG_V1_3)
	router := gin.New()
	router.NoRoute(resolver.ResolveCredentials(""), func(ctx *gin.Context) { ctx.Status(http.StatusNotFound) })
	api := router.Group("/api")
	api.Use(resolver.ResolveCredentials(proxyconf.ScopeSDK))
	api.Use(resolver.BindResolvedCell())
	api.Use(admission.Middleware())
	api.Use(controllers.PinResolvedGeneration(logging.NewLogger(nil)))
	api.Use(controllers.CacheGenerationResponses(coalescer, logging.NewLogger(nil)))
	controller.Register(api)
	return mountedCacheFixture{router: router, runtime: runtime, admission: admission, coalescer: coalescer}
}

func mountedRequest(target string) *http.Request {
	request := httptest.NewRequest(http.MethodGet, target, nil)
	request.Header.Set("Authorization", "Bearer sdk-a")
	return request
}

func assertMountedCacheRoutes(t *testing.T, maxBytes int64) {
	t.Helper()
	fixture := newMountedCacheFixture(t, maxBytes)
	if fixture.runtime.deps.SplitStorage == nil || fixture.runtime.deps.SegmentStorage == nil ||
		fixture.runtime.deps.RuleBasedSegmentStorage == nil || fixture.runtime.deps.LargeSegmentStorage == nil ||
		fixture.admission.ProcessPermitCapacity() != 0 {
		t.Fatal("mounted ME routes lack complete pinned dependencies or gained a process concurrency permit")
	}
	serve := func(target, encoding string) *httptest.ResponseRecorder {
		t.Helper()
		request := mountedRequest(target)
		if encoding != "" {
			request.Header.Set("Accept-Encoding", encoding)
		}
		response := httptest.NewRecorder()
		fixture.router.ServeHTTP(response, request)
		return response
	}
	identity := serve("/api/splitChanges?since=-1&sets=b,a", "")
	if identity.Code != http.StatusOK || identity.Header().Get("Content-Encoding") != "" || fixture.runtime.reads.Load() != 1 {
		t.Fatalf("mounted identity response = %d, encoding %q, reads %d", identity.Code, identity.Header().Get("Content-Encoding"), fixture.runtime.reads.Load())
	}
	alias := serve("/api/splitChanges?sets=a,b&since=-1", "")
	if alias.Code != http.StatusOK || fixture.runtime.reads.Load() != 1 {
		t.Fatalf("handler-equivalent alias missed controller cache: %d, reads %d", alias.Code, fixture.runtime.reads.Load())
	}
	compressed := serve("/api/splitChanges?sets=b,a&since=-1", "gzip")
	encodings := compressed.Header().Values("Content-Encoding")
	if compressed.Code != http.StatusOK || len(encodings) != 1 || encodings[0] != "gzip" || fixture.runtime.reads.Load() != 2 {
		t.Fatalf("mounted gzip response = %d, encodings %v, reads %d", compressed.Code, encodings, fixture.runtime.reads.Load())
	}
	if cached := serve("/api/splitChanges?since=-1&sets=a,b", "gzip"); cached.Code != http.StatusOK || fixture.runtime.reads.Load() != 2 {
		t.Fatalf("gzip alias missed its own encoding: %d, reads %d", cached.Code, fixture.runtime.reads.Load())
	}
	for _, target := range []string{
		"/api/splitChanges?since=-1&sets=a&sets=b",
		"/api/splitChanges?since=-1&sets=b&sets=a",
	} {
		if response := serve(target, ""); response.Code != http.StatusBadRequest || fixture.runtime.reads.Load() != 2 {
			t.Fatalf("repeated selection touched identity state: %d, reads %d", response.Code, fixture.runtime.reads.Load())
		}
	}
	for _, encoding := range []string{"gzip;q=bad", "gzip;q=2"} {
		if response := serve("/api/splitChanges?since=-1", encoding); response.Code != http.StatusBadRequest || fixture.runtime.reads.Load() != 2 {
			t.Fatalf("invalid encoding %q = %d, reads %d", encoding, response.Code, fixture.runtime.reads.Load())
		}
	}
	if response := serve("/api/splitChanges?since=-1", "gzip;q=0"); response.Code != http.StatusOK || fixture.runtime.reads.Load() != 3 {
		t.Fatalf("zero-quality encoding shared identity state: %d, reads %d", response.Code, fixture.runtime.reads.Load())
	}
	pins := fixture.runtime.pins.Load()
	if response := serve("/api/not-a-route", ""); response.Code != http.StatusNotFound || fixture.runtime.pins.Load() != pins {
		t.Fatalf("unknown route touched mounted cell state: %d", response.Code)
	}
	for _, target := range []string{"/api/mySegments/user", "/api/memberships/user", "/api/segmentChanges/segment?since=-1"} {
		if response := serve(target, ""); response.Code != http.StatusOK {
			t.Fatalf("mounted ME route %s = %d", target, response.Code)
		}
	}
	for i := 0; i < 16; i++ {
		if response := serve("/api/splitChanges?since=-1&hot="+strconv.Itoa(i), ""); response.Code != http.StatusOK {
			t.Fatalf("hot-key request %d = %d", i, response.Code)
		}
	}
	if fixture.runtime.reads.Load() != 19 {
		t.Fatalf("hot keys shared distinct request payloads: reads %d", fixture.runtime.reads.Load())
	}
	entries, retained := fixture.runtime.responses.Stats()
	if entries != 8 || retained <= 0 || retained > maxBytes {
		t.Fatalf("retained state after hot keys = %d entries/%d bytes, want 8 entries within %d bytes", entries, retained, maxBytes)
	}
	if stats := fixture.coalescer.Stats(); stats.Flights != 0 || stats.Waiters != 0 {
		t.Fatalf("mounted controller flights leaked: %#v", stats)
	}
	if requests, bytes := fixture.admission.Usage("cell-a"); requests != 0 || bytes != 0 {
		t.Fatalf("mounted routes leaked admission: %d/%d", requests, bytes)
	}
	for i := 0; i < 2; i++ {
		if response := serve("/api/splitChanges?since=500", ""); response.Code != http.StatusInternalServerError {
			t.Fatalf("failed handler request %d = %d", i, response.Code)
		}
		if response := serve("/api/segmentChanges/missing?since=-1", ""); response.Code != http.StatusNotFound {
			t.Fatalf("negative handler request %d = %d", i, response.Code)
		}
	}
	if fixture.runtime.failedReads.Load() != 2 || fixture.runtime.negativeReads.Load() != 2 {
		t.Fatalf("failed or negative result shared successful state: failed reads %d, negative reads %d", fixture.runtime.failedReads.Load(), fixture.runtime.negativeReads.Load())
	}
	if flightStats := fixture.coalescer.Stats(); flightStats.Flights != 0 || flightStats.Waiters != 0 {
		t.Fatalf("failed or negative result left successful flight state: %#v", flightStats)
	}
	if gotEntries, gotBytes := fixture.runtime.responses.Stats(); gotEntries != entries || gotBytes != retained {
		t.Fatalf("failed or negative result changed retained state: %d/%d, want %d/%d", gotEntries, gotBytes, entries, retained)
	}
	if requests, bytes := fixture.admission.Usage("cell-a"); requests != 0 || bytes != 0 {
		t.Fatalf("failed or negative routes leaked admission: %d/%d", requests, bytes)
	}
	if pins, releases := fixture.runtime.pins.Load(), fixture.runtime.releases.Load(); pins != releases {
		t.Fatalf("generation pins = %d, releases = %d, want every pin released", pins, releases)
	}
}

func TestCacheMissCoalescingPerCellGenerationKey(t *testing.T) {
	t.Run("one leader and bounded cancellable waiters", func(t *testing.T) {
		coalescer, err := NewCoalescer(CoalescerLimits{MaxFlights: 2, MaxWaiters: 2})
		if err != nil {
			t.Fatal(err)
		}
		key := testGenerationKey(t)
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		leaderFn := func(ctx context.Context) (GenerationResponse, error) {
			calls.Add(1)
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return GenerationResponse{}, ctx.Err()
			}
			return cacheableGenerationResponse(key, "shared"), nil
		}
		type result struct {
			response GenerationResponse
			err      error
		}
		leaderResult := make(chan result, 1)
		go func() {
			response, err := coalescer.Do(context.Background(), key, leaderFn)
			leaderResult <- result{response: response, err: err}
		}()
		<-started

		waiterResults := make(chan result, 2)
		for i := 0; i < 2; i++ {
			go func() {
				response, err := coalescer.Do(context.Background(), key, func(context.Context) (GenerationResponse, error) {
					t.Error("a waiter ran without a leader cancellation")
					return GenerationResponse{}, nil
				})
				waiterResults <- result{response: response, err: err}
			}()
		}
		require.Eventually(t, func() bool { return coalescer.Stats().Waiters == 2 }, 2*time.Second, time.Millisecond)
		if _, err := coalescer.Do(context.Background(), key, leaderFn); !errors.Is(err, ErrTooManyWaiters) {
			t.Fatalf("third waiter error = %v, want ErrTooManyWaiters", err)
		}

		otherCell := key
		otherCell.Cell = "cell-b"
		otherStarted := make(chan struct{})
		otherDone := make(chan struct{})
		go func() {
			defer close(otherDone)
			_, err := coalescer.Do(context.Background(), otherCell, func(context.Context) (GenerationResponse, error) {
				close(otherStarted)
				return cacheableGenerationResponse(otherCell, "other"), nil
			})
			if err != nil {
				t.Error(err)
			}
		}()
		<-otherStarted
		<-otherDone
		if calls.Load() != 1 {
			t.Fatal("an equivalent waiter started a duplicate leader")
		}
		close(release)
		for i := 0; i < 3; i++ {
			var got result
			if i == 0 {
				got = <-leaderResult
			} else {
				got = <-waiterResults
			}
			if got.err != nil || string(got.response.Body) != "shared" {
				t.Fatalf("coalesced result = %q, %v", got.response.Body, got.err)
			}
		}
		if stats := coalescer.Stats(); stats.Flights != 0 || stats.Waiters != 0 {
			t.Fatalf("flight capacity leaked: %#v", stats)
		}
	})

	t.Run("charged leader and waiter completion reserve exact clone size", func(t *testing.T) {
		coalescer, err := NewCoalescer(CoalescerLimits{MaxFlights: 1, MaxWaiters: 1})
		if err != nil {
			t.Fatal(err)
		}
		key := testGenerationKey(t)
		response := cacheableGenerationResponse(key, "charged shared")
		wantCharge := RetainedGenerationResponseSize(response)
		type chargedResult struct {
			response   GenerationResponse
			err        error
			chargeSize int64
			calls      int
		}
		newCharge := func(result *chargedResult) func(int64) error {
			return func(size int64) error {
				result.calls++
				result.chargeSize = size
				_ = coalescer.Stats()
				return nil
			}
		}
		started := make(chan struct{})
		release := make(chan struct{})
		leaderResult := make(chan *chargedResult, 1)
		go func() {
			result := &chargedResult{}
			result.response, result.err = coalescer.DoCharged(context.Background(), key, func(context.Context) (GenerationResponse, error) {
				close(started)
				<-release
				return response, nil
			}, newCharge(result))
			leaderResult <- result
		}()
		<-started
		waiterResult := make(chan *chargedResult, 1)
		go func() {
			result := &chargedResult{}
			result.response, result.err = coalescer.DoCharged(context.Background(), key, func(context.Context) (GenerationResponse, error) {
				t.Error("waiter unexpectedly became leader")
				return GenerationResponse{}, nil
			}, newCharge(result))
			waiterResult <- result
		}()
		require.Eventually(t, func() bool { return coalescer.Stats().Waiters == 1 }, 2*time.Second, time.Millisecond)
		close(release)
		for _, result := range []*chargedResult{<-leaderResult, <-waiterResult} {
			if result.err != nil || string(result.response.Body) != "charged shared" || result.calls != 1 || result.chargeSize != wantCharge {
				t.Fatalf("charged completion = %q, %v, calls %d, size %d; want size %d", result.response.Body, result.err, result.calls, result.chargeSize, wantCharge)
			}
		}
		if stats := coalescer.Stats(); stats.Flights != 0 || stats.Waiters != 0 {
			t.Fatalf("charged completion leaked flight state: %#v", stats)
		}

		refusal := errors.New("returned clone charge refused")
		leader, err := coalescer.DoCharged(context.Background(), key, func(context.Context) (GenerationResponse, error) {
			return response, nil
		}, func(size int64) error {
			if size != wantCharge {
				t.Errorf("refused leader charge = %d, want %d", size, wantCharge)
			}
			return refusal
		})
		if !errors.Is(err, refusal) || leader.Body != nil || leader.Header != nil || leader.UpperCursors != nil {
			t.Fatalf("refused leader completion = %#v, %v", leader, err)
		}

		started = make(chan struct{})
		release = make(chan struct{})
		leaderDone := make(chan error, 1)
		go func() {
			_, err := coalescer.DoCharged(context.Background(), key, func(context.Context) (GenerationResponse, error) {
				close(started)
				<-release
				return response, nil
			}, nil)
			leaderDone <- err
		}()
		<-started
		waiterDone := make(chan *chargedResult, 1)
		go func() {
			result := &chargedResult{}
			result.response, result.err = coalescer.DoCharged(context.Background(), key, func(context.Context) (GenerationResponse, error) {
				t.Error("refused waiter unexpectedly became leader")
				return GenerationResponse{}, nil
			}, func(size int64) error {
				result.calls++
				result.chargeSize = size
				return refusal
			})
			waiterDone <- result
		}()
		require.Eventually(t, func() bool { return coalescer.Stats().Waiters == 1 }, 2*time.Second, time.Millisecond)
		close(release)
		if err := <-leaderDone; err != nil {
			t.Fatal(err)
		}
		waiter := <-waiterDone
		if !errors.Is(waiter.err, refusal) || waiter.response.Body != nil || waiter.response.Header != nil || waiter.response.UpperCursors != nil || waiter.calls != 1 || waiter.chargeSize != wantCharge {
			t.Fatalf("refused waiter completion = %#v, %v, calls %d, size %d", waiter.response, waiter.err, waiter.calls, waiter.chargeSize)
		}
		if stats := coalescer.Stats(); stats.Flights != 0 || stats.Waiters != 0 {
			t.Fatalf("charge refusal leaked flight state: %#v", stats)
		}
	})

	t.Run("charge panic preserves its cause and releases the flight", func(t *testing.T) {
		coalescer, err := NewCoalescer(CoalescerLimits{MaxFlights: 1, MaxWaiters: 1})
		require.NoError(t, err)
		key := testGenerationKey(t)
		panicValue := errors.New("charge callback panic")
		require.PanicsWithValue(t, panicValue, func() {
			_, _ = coalescer.DoCharged(context.Background(), key, func(context.Context) (GenerationResponse, error) {
				return cacheableGenerationResponse(key, "panic"), nil
			}, func(int64) error {
				panic(panicValue)
			})
		})
		if stats := coalescer.Stats(); stats.Flights != 0 || stats.Waiters != 0 {
			t.Fatalf("charge panic leaked flight state: %#v", stats)
		}
		response, err := coalescer.Do(context.Background(), key, func(context.Context) (GenerationResponse, error) {
			return cacheableGenerationResponse(key, "recovered"), nil
		})
		require.NoError(t, err)
		if string(response.Body) != "recovered" {
			t.Fatalf("subsequent flight response = %q", response.Body)
		}
	})

	t.Run("cancelled promoted waiter returns before callback", func(t *testing.T) {
		coalescer, err := NewCoalescer(CoalescerLimits{MaxFlights: 1, MaxWaiters: 1})
		require.NoError(t, err)
		key := testGenerationKey(t)
		leaderCtx, cancelLeader := context.WithCancel(context.Background())
		leaderStarted := make(chan struct{})
		leaderResult := make(chan error, 1)
		go func() {
			_, err := coalescer.Do(leaderCtx, key, func(ctx context.Context) (GenerationResponse, error) {
				close(leaderStarted)
				<-ctx.Done()
				return GenerationResponse{}, ctx.Err()
			})
			leaderResult <- err
		}()
		<-leaderStarted

		waiterCtx := &cancellationOnCompletionContext{Context: context.Background()}
		var waiterCalls atomic.Int32
		waiterResult := make(chan error, 1)
		go func() {
			_, err := coalescer.Do(waiterCtx, key, func(context.Context) (GenerationResponse, error) {
				waiterCalls.Add(1)
				return cacheableGenerationResponse(key, "unexpected promotion"), nil
			})
			waiterResult <- err
		}()
		require.Eventually(t, func() bool { return coalescer.Stats().Waiters == 1 }, 2*time.Second, time.Millisecond)
		waiterCtx.cancelled.Store(true)
		cancelLeader()
		require.ErrorIs(t, <-leaderResult, context.Canceled)
		require.ErrorIs(t, <-waiterResult, context.Canceled)
		require.Zero(t, waiterCalls.Load(), "cancelled promoted waiter invoked its callback")
		require.Equal(t, CoalescerStats{}, coalescer.Stats())

		response, err := coalescer.Do(context.Background(), key, func(context.Context) (GenerationResponse, error) {
			return cacheableGenerationResponse(key, "healthy"), nil
		})
		require.NoError(t, err)
		require.Equal(t, "healthy", string(response.Body))
	})

	t.Run("leader cancellation promotes exactly one healthy waiter", func(t *testing.T) {
		coalescer, _ := NewCoalescer(CoalescerLimits{MaxFlights: 1, MaxWaiters: 2})
		key := testGenerationKey(t)
		leaderCtx, cancel := context.WithCancel(context.Background())
		leaderStarted := make(chan struct{})
		var calls atomic.Int32
		leaderDone := make(chan error, 1)
		go func() {
			_, err := coalescer.Do(leaderCtx, key, func(ctx context.Context) (GenerationResponse, error) {
				calls.Add(1)
				close(leaderStarted)
				<-ctx.Done()
				return cacheableGenerationResponse(key, "must not escape"), ctx.Err()
			})
			leaderDone <- err
		}()
		<-leaderStarted

		var wg sync.WaitGroup
		results := make(chan GenerationResponse, 2)
		errs := make(chan error, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				response, err := coalescer.Do(context.Background(), key, func(context.Context) (GenerationResponse, error) {
					calls.Add(1)
					return cacheableGenerationResponse(key, "promoted"), nil
				})
				results <- response
				errs <- err
			}()
		}
		require.Eventually(t, func() bool { return coalescer.Stats().Waiters == 2 }, 2*time.Second, time.Millisecond)
		cancel()
		if err := <-leaderDone; !errors.Is(err, context.Canceled) {
			t.Fatalf("leader error = %v, want context.Canceled", err)
		}
		wg.Wait()
		close(results)
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		for response := range results {
			if string(response.Body) != "promoted" {
				t.Fatalf("waiter received stale leader body %q", response.Body)
			}
		}
		if calls.Load() != 2 {
			t.Fatalf("leader calls = %d, want one original and one promotion", calls.Load())
		}
		if stats := coalescer.Stats(); stats.Flights != 0 || stats.Waiters != 0 {
			t.Fatalf("cancellation leaked capacity: %#v", stats)
		}
	})

	t.Run("panic releases and promotes without sharing panic result", func(t *testing.T) {
		coalescer, _ := NewCoalescer(CoalescerLimits{MaxFlights: 1, MaxWaiters: 1})
		key := testGenerationKey(t)
		started := make(chan struct{})
		release := make(chan struct{})
		panicObserved := make(chan interface{}, 1)
		go func() {
			defer func() { panicObserved <- recover() }()
			_, _ = coalescer.Do(context.Background(), key, func(context.Context) (GenerationResponse, error) {
				close(started)
				<-release
				panic("leader failed")
			})
		}()
		<-started
		result := make(chan GenerationResponse, 1)
		errResult := make(chan error, 1)
		go func() {
			response, err := coalescer.Do(context.Background(), key, func(context.Context) (GenerationResponse, error) {
				return cacheableGenerationResponse(key, "healthy"), nil
			})
			result <- response
			errResult <- err
		}()
		require.Eventually(t, func() bool { return coalescer.Stats().Waiters == 1 }, 2*time.Second, time.Millisecond)
		close(release)
		if recovered := <-panicObserved; recovered != "leader failed" {
			t.Fatalf("recovered panic = %#v", recovered)
		}
		if err := <-errResult; err != nil {
			t.Fatal(err)
		}
		if response := <-result; string(response.Body) != "healthy" {
			t.Fatalf("promoted response = %q", response.Body)
		}
		if stats := coalescer.Stats(); stats.Flights != 0 || stats.Waiters != 0 {
			t.Fatalf("panic leaked capacity: %#v", stats)
		}
	})

	t.Run("flight bound and mutable result isolation", func(t *testing.T) {
		coalescer, _ := NewCoalescer(CoalescerLimits{MaxFlights: 1, MaxWaiters: 1})
		key := testGenerationKey(t)
		started := make(chan struct{})
		release := make(chan struct{})
		leaderDone := make(chan struct{})
		go func() {
			defer close(leaderDone)
			_, _ = coalescer.Do(context.Background(), key, func(context.Context) (GenerationResponse, error) {
				close(started)
				<-release
				return cacheableGenerationResponse(key, "one"), nil
			})
		}()
		<-started
		other := key
		other.Cell = "cell-b"
		if _, err := coalescer.Do(context.Background(), other, func(context.Context) (GenerationResponse, error) {
			return GenerationResponse{}, nil
		}); !errors.Is(err, ErrTooManyFlights) {
			t.Fatalf("second flight error = %v, want ErrTooManyFlights", err)
		}
		close(release)
		<-leaderDone

		response := cacheableGenerationResponse(key, "original")
		first, err := coalescer.Do(context.Background(), key, func(context.Context) (GenerationResponse, error) {
			return response, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		first.Body[0] = 'X'
		first.UpperCursors["flags"] = 99
		if response.Body[0] != 'o' || response.UpperCursors["flags"] != 1 {
			t.Fatal("coalescer retained mutable caller-owned result data")
		}
	})

	t.Run("waiter cancellation does not promote or detach work", func(t *testing.T) {
		coalescer, _ := NewCoalescer(CoalescerLimits{MaxFlights: 1, MaxWaiters: 1})
		key := testGenerationKey(t)
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		leaderResult := make(chan error, 1)
		go func() {
			_, err := coalescer.Do(context.Background(), key, func(context.Context) (GenerationResponse, error) {
				calls.Add(1)
				close(started)
				<-release
				return cacheableGenerationResponse(key, "leader"), nil
			})
			leaderResult <- err
		}()
		<-started
		waiterCtx, cancelWaiter := context.WithCancel(context.Background())
		waiterResult := make(chan error, 1)
		go func() {
			_, err := coalescer.Do(waiterCtx, key, func(context.Context) (GenerationResponse, error) {
				calls.Add(1)
				return cacheableGenerationResponse(key, "unexpected promotion"), nil
			})
			waiterResult <- err
		}()
		require.Eventually(t, func() bool { return coalescer.Stats().Waiters == 1 }, 2*time.Second, time.Millisecond)
		cancelWaiter()
		if err := <-waiterResult; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled waiter error = %v", err)
		}
		if stats := coalescer.Stats(); stats.Flights != 1 || stats.Waiters != 0 {
			t.Fatalf("waiter cancellation changed leader ownership: %#v", stats)
		}
		close(release)
		if err := <-leaderResult; err != nil {
			t.Fatal(err)
		}
		if calls.Load() != 1 {
			t.Fatalf("waiter cancellation promoted %d leaders", calls.Load())
		}
		if stats := coalescer.Stats(); stats.Flights != 0 || stats.Waiters != 0 {
			t.Fatalf("waiter cancellation leaked flights: %#v", stats)
		}
	})

	t.Run("strict supported-set cache aliases", func(t *testing.T) {
		fixture := newMountedCacheFixture(t, 32768)
		fixture.runtime.deps.FlagSetMatcher = flagsets.NewMatcher(true, []string{"a", "c"})
		targets := []string{
			"/api/splitChanges?since=-1&sets=c,unsupported1,a",
			"/api/splitChanges?since=-1&sets=a,c,unsupported2",
			"/api/splitChanges?since=-1&sets=a,c",
		}
		responses := make([]*httptest.ResponseRecorder, 0, len(targets))
		for _, target := range targets {
			response := httptest.NewRecorder()
			fixture.router.ServeHTTP(response, mountedRequest(target))
			require.Equal(t, http.StatusOK, response.Code)
			responses = append(responses, response)
		}
		for _, response := range responses[1:] {
			require.Equal(t, responses[0].Body.String(), response.Body.String())
		}
		require.Equal(t, int32(1), fixture.runtime.reads.Load())
	})

	t.Run("strict all-unsupported cache aliases", func(t *testing.T) {
		fixture := newMountedCacheFixture(t, 32768)
		fixture.runtime.deps.FlagSetMatcher = flagsets.NewMatcher(true, []string{"a", "c"})
		targets := []string{
			"/api/splitChanges?since=-1&sets=unsupported1",
			"/api/splitChanges?since=-1&sets=unsupported2",
			"/api/splitChanges?since=-1",
		}
		responses := make([]*httptest.ResponseRecorder, 0, len(targets))
		for _, target := range targets {
			response := httptest.NewRecorder()
			fixture.router.ServeHTTP(response, mountedRequest(target))
			require.Equal(t, http.StatusOK, response.Code)
			responses = append(responses, response)
		}
		for _, response := range responses[1:] {
			require.Equal(t, responses[0].Body.String(), response.Body.String())
		}
		require.Equal(t, int32(1), fixture.runtime.reads.Load())
	})

	t.Run("strict aliases share flight", func(t *testing.T) {
		fixture := newMountedCacheFixture(t, 32768)
		fixture.runtime.deps.FlagSetMatcher = flagsets.NewMatcher(true, []string{"a", "c"})
		readStarted := make(chan struct{}, 2)
		releaseRead := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseRead) }) }
		t.Cleanup(release)
		fixture.runtime.beforeRead = func() {
			readStarted <- struct{}{}
			<-releaseRead
		}
		type requestResult struct {
			response *httptest.ResponseRecorder
		}
		results := make(chan requestResult, 2)
		serve := func(target string) {
			response := httptest.NewRecorder()
			fixture.router.ServeHTTP(response, mountedRequest(target))
			results <- requestResult{response: response}
		}
		go serve("/api/splitChanges?since=-1&sets=c,unsupported1,a")
		require.Eventually(t, func() bool { return len(readStarted) == 1 }, 2*time.Second, time.Millisecond)
		go serve("/api/splitChanges?since=-1&sets=a,c,unsupported2")
		require.Eventually(t, func() bool { return fixture.coalescer.Stats().Waiters == 1 }, 2*time.Second, time.Millisecond)
		release()
		require.Eventually(t, func() bool { return len(results) == 2 }, 2*time.Second, time.Millisecond)
		first := <-results
		second := <-results
		require.Equal(t, http.StatusOK, first.response.Code)
		require.Equal(t, http.StatusOK, second.response.Code)
		require.Equal(t, first.response.Body.String(), second.response.Body.String())
		require.Equal(t, int32(1), fixture.runtime.reads.Load())
		require.Equal(t, CoalescerStats{}, fixture.coalescer.Stats())
	})

	t.Run("mounted ME routes preserve aliases encodings and bounds", func(t *testing.T) {
		assertMountedCacheRoutes(t, 32768)
	})
}

func TestCoalescerChargedCloneOrdering(t *testing.T) {
	type result struct {
		response  GenerationResponse
		err       error
		recovered any
	}
	awaitResult := func(t *testing.T, results <-chan result) result {
		t.Helper()
		select {
		case got := <-results:
			return got
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for coalescer result")
			return result{}
		}
	}
	awaitSignal := func(t *testing.T, signal <-chan struct{}, description string) {
		t.Helper()
		select {
		case <-signal:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for %s", description)
		}
	}
	releaseOnCleanup := func(t *testing.T, signal chan struct{}) func() {
		t.Helper()
		var once sync.Once
		release := func() { once.Do(func() { close(signal) }) }
		t.Cleanup(release)
		return release
	}
	assertEmpty := func(t *testing.T, coalescer *Coalescer) {
		t.Helper()
		if stats := coalescer.Stats(); stats.Flights != 0 || stats.Waiters != 0 {
			t.Fatalf("coalescer capacity leaked: %#v", stats)
		}
	}

	t.Run("leader and waiter charge before cloning", func(t *testing.T) {
		coalescer, err := NewCoalescer(CoalescerLimits{MaxFlights: 1, MaxWaiters: 1})
		require.NoError(t, err)
		key := testGenerationKey(t)
		response := cacheableGenerationResponse(key, "aa")
		wantCharge := RetainedGenerationResponseSize(response)
		started := make(chan struct{})
		releaseSignal := make(chan struct{})
		release := releaseOnCleanup(t, releaseSignal)
		leaderResult := make(chan result, 1)
		leaderChargeCalls := 0
		var leaderChargeBytes int64
		go func() {
			got, err := coalescer.DoCharged(context.Background(), key, func(ctx context.Context) (GenerationResponse, error) {
				close(started)
				select {
				case <-releaseSignal:
				case <-ctx.Done():
					return GenerationResponse{}, ctx.Err()
				}
				return response, nil
			}, func(size int64) error {
				leaderChargeCalls++
				leaderChargeBytes = size
				_ = coalescer.Stats()
				response.Body[0] = 'L'
				response.UpperCursors["flags"] = 2
				return nil
			})
			leaderResult <- result{response: got, err: err}
		}()
		awaitSignal(t, started, "leader start")

		waiterResult := make(chan result, 1)
		waiterChargeCalls := 0
		var waiterChargeBytes int64
		var waiterStats CoalescerStats
		go func() {
			got, err := coalescer.DoCharged(context.Background(), key, func(context.Context) (GenerationResponse, error) {
				t.Error("waiter ran without promotion")
				return GenerationResponse{}, nil
			}, func(size int64) error {
				waiterChargeCalls++
				waiterChargeBytes = size
				waiterStats = coalescer.Stats()
				if response.Body[0] == 'L' {
					response.Body[1] = 'W'
				}
				response.UpperCursors["rules"] = 2
				return nil
			})
			waiterResult <- result{response: got, err: err}
		}()
		require.Eventually(t, func() bool { return coalescer.Stats().Waiters == 1 }, 2*time.Second, time.Millisecond)
		release()

		leader := awaitResult(t, leaderResult)
		waiter := awaitResult(t, waiterResult)
		if leader.err != nil || string(leader.response.Body) != "La" || leader.response.UpperCursors["flags"] != 2 {
			t.Fatalf("leader result = %#v, %v; want clone after leader charge", leader.response, leader.err)
		}
		if waiter.err != nil || string(waiter.response.Body) != "LW" || waiter.response.UpperCursors["rules"] != 2 {
			t.Fatalf("waiter result = %#v, %v; want clone after waiter charge", waiter.response, waiter.err)
		}
		if leaderChargeCalls != 1 || waiterChargeCalls != 1 || leaderChargeBytes != wantCharge || waiterChargeBytes != wantCharge {
			t.Fatalf("leader/waiter charges = %d/%d bytes %d/%d, want one charge of %d each", leaderChargeCalls, waiterChargeCalls, leaderChargeBytes, waiterChargeBytes, wantCharge)
		}
		if waiterStats.Waiters != 0 {
			t.Fatalf("waiter charge ran before waiter release: %#v", waiterStats)
		}
		leader.response.Body[0] = 'X'
		leader.response.UpperCursors["flags"] = 99
		if response.Body[0] != 'L' || response.UpperCursors["flags"] != 2 || waiter.response.Body[0] != 'L' {
			t.Fatal("leader result aliases the flight or waiter response")
		}
		waiter.response.Body[1] = 'X'
		waiter.response.UpperCursors["rules"] = 99
		if response.Body[1] != 'W' || response.UpperCursors["rules"] != 2 {
			t.Fatal("waiter result aliases the flight response")
		}
		assertEmpty(t, coalescer)
	})

	t.Run("leader refusal finishes flight for succeeding waiter", func(t *testing.T) {
		coalescer, err := NewCoalescer(CoalescerLimits{MaxFlights: 1, MaxWaiters: 1})
		require.NoError(t, err)
		key := testGenerationKey(t)
		refused := errors.New("leader charge refused")
		started := make(chan struct{})
		releaseSignal := make(chan struct{})
		release := releaseOnCleanup(t, releaseSignal)
		leaderResult := make(chan result, 1)
		go func() {
			got, err := coalescer.DoCharged(context.Background(), key, func(context.Context) (GenerationResponse, error) {
				close(started)
				<-releaseSignal
				return cacheableGenerationResponse(key, "shared"), nil
			}, func(int64) error { return refused })
			leaderResult <- result{response: got, err: err}
		}()
		awaitSignal(t, started, "leader start")

		waiterResult := make(chan result, 1)
		waiterCharges := 0
		go func() {
			got, err := coalescer.DoCharged(context.Background(), key, func(context.Context) (GenerationResponse, error) {
				t.Error("waiter ran without promotion")
				return GenerationResponse{}, nil
			}, func(int64) error {
				waiterCharges++
				return nil
			})
			waiterResult <- result{response: got, err: err}
		}()
		require.Eventually(t, func() bool { return coalescer.Stats().Waiters == 1 }, 2*time.Second, time.Millisecond)
		release()

		leader := awaitResult(t, leaderResult)
		require.Equal(t, GenerationResponse{}, leader.response)
		if leader.err != refused {
			t.Fatalf("leader refusal error = %v, want original refusal", leader.err)
		}
		waiter := awaitResult(t, waiterResult)
		if waiter.err != nil || string(waiter.response.Body) != "shared" || waiterCharges != 1 {
			t.Fatalf("waiter after leader refusal = %q, %v, charges %d", waiter.response.Body, waiter.err, waiterCharges)
		}
		assertEmpty(t, coalescer)
	})

	t.Run("failed flight waiters preserve charged and ordinary contracts", func(t *testing.T) {
		coalescer, err := NewCoalescer(CoalescerLimits{MaxFlights: 1, MaxWaiters: 2})
		require.NoError(t, err)
		key := testGenerationKey(t)
		flightErr := errors.New("flight failed with response")
		response := cacheableGenerationResponse(key, "fa")
		started := make(chan struct{})
		releaseSignal := make(chan struct{})
		release := releaseOnCleanup(t, releaseSignal)
		leaderResult := make(chan result, 1)
		go func() {
			got, err := coalescer.Do(context.Background(), key, func(context.Context) (GenerationResponse, error) {
				close(started)
				<-releaseSignal
				return response, flightErr
			})
			leaderResult <- result{response: got, err: err}
		}()
		awaitSignal(t, started, "leader start")

		chargedResult := make(chan result, 1)
		chargedCalls := 0
		go func() {
			got, err := coalescer.DoCharged(context.Background(), key, func(context.Context) (GenerationResponse, error) {
				t.Error("charged waiter ran without promotion")
				return GenerationResponse{}, nil
			}, func(int64) error {
				chargedCalls++
				return nil
			})
			chargedResult <- result{response: got, err: err}
		}()
		ordinaryResult := make(chan result, 1)
		go func() {
			got, err := coalescer.Do(context.Background(), key, func(context.Context) (GenerationResponse, error) {
				t.Error("ordinary waiter ran without promotion")
				return GenerationResponse{}, nil
			})
			ordinaryResult <- result{response: got, err: err}
		}()
		require.Eventually(t, func() bool { return coalescer.Stats().Waiters == 2 }, 2*time.Second, time.Millisecond)
		release()

		leader := awaitResult(t, leaderResult)
		charged := awaitResult(t, chargedResult)
		ordinary := awaitResult(t, ordinaryResult)
		if leader.err != flightErr || string(leader.response.Body) != "fa" {
			t.Fatalf("ordinary leader = %q, %v", leader.response.Body, leader.err)
		}
		require.Equal(t, GenerationResponse{}, charged.response)
		if charged.err != flightErr || chargedCalls != 0 {
			t.Fatalf("charged failed-flight waiter = %#v, %v, charges %d", charged.response, charged.err, chargedCalls)
		}
		if ordinary.err != flightErr || string(ordinary.response.Body) != "fa" {
			t.Fatalf("ordinary failed-flight waiter = %q, %v", ordinary.response.Body, ordinary.err)
		}
		ordinary.response.Body[0] = 'X'
		ordinary.response.Header.Set("Content-Type", "text/plain")
		ordinary.response.UpperCursors["flags"] = 99
		if leader.response.Body[0] != 'f' || response.Body[0] != 'f' ||
			response.Header.Get("Content-Type") != "application/json" || response.UpperCursors["flags"] != 1 {
			t.Fatal("ordinary waiter clone aliases another response")
		}
		assertEmpty(t, coalescer)
	})

	t.Run("charged leader preserves flight error", func(t *testing.T) {
		refused := errors.New("charge refused")
		for _, tc := range []struct {
			name      string
			chargeErr error
			wantBody  string
		}{
			{name: "successful charge returns independent response", wantBody: "La"},
			{name: "flight error wins over refused charge", chargeErr: refused},
		} {
			t.Run(tc.name, func(t *testing.T) {
				coalescer, err := NewCoalescer(CoalescerLimits{MaxFlights: 1, MaxWaiters: 1})
				require.NoError(t, err)
				key := testGenerationKey(t)
				response := cacheableGenerationResponse(key, "aa")
				wantCharge := RetainedGenerationResponseSize(response)
				flightErr := errors.New("flight error")
				chargeCalls := 0
				var chargedBytes int64
				got, err := coalescer.DoCharged(context.Background(), key, func(context.Context) (GenerationResponse, error) {
					return response, flightErr
				}, func(size int64) error {
					chargeCalls++
					chargedBytes = size
					response.Body[0] = 'L'
					response.UpperCursors["flags"] = 2
					return tc.chargeErr
				})
				if err != flightErr {
					t.Fatalf("DoCharged() error = %v, want original flight error %v", err, flightErr)
				}
				if chargeCalls != 1 || chargedBytes != wantCharge {
					t.Fatalf("charge calls/bytes = %d/%d, want 1/%d", chargeCalls, chargedBytes, wantCharge)
				}
				if tc.chargeErr != nil {
					require.Equal(t, GenerationResponse{}, got)
				} else {
					if string(got.Body) != tc.wantBody || got.UpperCursors["flags"] != 2 {
						t.Fatalf("charged leader response = %#v, want post-charge clone", got)
					}
					got.Body[1] = 'X'
					got.UpperCursors["flags"] = 99
					if response.Body[1] != 'a' || response.UpperCursors["flags"] != 2 {
						t.Fatal("charged leader result aliases the flight response")
					}
				}
				assertEmpty(t, coalescer)
			})
		}
	})

	t.Run("charged cancellation returns context error", func(t *testing.T) {
		t.Run("leader", func(t *testing.T) {
			coalescer, err := NewCoalescer(CoalescerLimits{MaxFlights: 1, MaxWaiters: 1})
			require.NoError(t, err)
			key := testGenerationKey(t)
			ctx, cancel := context.WithCancel(context.Background())
			started := make(chan struct{})
			leaderResult := make(chan result, 1)
			chargeCalls := 0
			go func() {
				got, err := coalescer.DoCharged(ctx, key, func(ctx context.Context) (GenerationResponse, error) {
					close(started)
					<-ctx.Done()
					return cacheableGenerationResponse(key, "cancelled"), ctx.Err()
				}, func(int64) error {
					chargeCalls++
					return nil
				})
				leaderResult <- result{response: got, err: err}
			}()
			awaitSignal(t, started, "leader start")
			cancel()
			got := awaitResult(t, leaderResult)
			if got.err != context.Canceled || got.response.Body != nil || chargeCalls != 0 {
				t.Fatalf("cancelled charged leader = %#v, %v, charges %d", got.response, got.err, chargeCalls)
			}
			assertEmpty(t, coalescer)
		})
		t.Run("waiter", func(t *testing.T) {
			coalescer, err := NewCoalescer(CoalescerLimits{MaxFlights: 1, MaxWaiters: 1})
			require.NoError(t, err)
			key := testGenerationKey(t)
			started := make(chan struct{})
			releaseSignal := make(chan struct{})
			release := releaseOnCleanup(t, releaseSignal)
			leaderResult := make(chan result, 1)
			go func() {
				got, err := coalescer.Do(context.Background(), key, func(context.Context) (GenerationResponse, error) {
					close(started)
					<-releaseSignal
					return cacheableGenerationResponse(key, "leader"), nil
				})
				leaderResult <- result{response: got, err: err}
			}()
			awaitSignal(t, started, "leader start")

			waiterCtx, cancelWaiter := context.WithCancel(context.Background())
			defer cancelWaiter()
			waiterResult := make(chan result, 1)
			chargeCalls := 0
			go func() {
				got, err := coalescer.DoCharged(waiterCtx, key, func(context.Context) (GenerationResponse, error) {
					t.Error("cancelled waiter ran without promotion")
					return GenerationResponse{}, nil
				}, func(int64) error {
					chargeCalls++
					return nil
				})
				waiterResult <- result{response: got, err: err}
			}()
			require.Eventually(t, func() bool { return coalescer.Stats().Waiters == 1 }, 2*time.Second, time.Millisecond)
			cancelWaiter()
			waiter := awaitResult(t, waiterResult)
			if waiter.err != context.Canceled || waiter.response.Body != nil || chargeCalls != 0 {
				t.Fatalf("cancelled charged waiter = %#v, %v, charges %d", waiter.response, waiter.err, chargeCalls)
			}
			release()
			if leader := awaitResult(t, leaderResult); leader.err != nil {
				t.Fatal(leader.err)
			}
			assertEmpty(t, coalescer)
		})
	})

	t.Run("leader charge panic finishes once and promotes", func(t *testing.T) {
		coalescer, err := NewCoalescer(CoalescerLimits{MaxFlights: 1, MaxWaiters: 1})
		require.NoError(t, err)
		key := testGenerationKey(t)
		started := make(chan struct{})
		releaseSignal := make(chan struct{})
		release := releaseOnCleanup(t, releaseSignal)
		leaderResult := make(chan result, 1)
		go func() {
			defer func() { leaderResult <- result{recovered: recover()} }()
			_, _ = coalescer.DoCharged(context.Background(), key, func(context.Context) (GenerationResponse, error) {
				close(started)
				<-releaseSignal
				return cacheableGenerationResponse(key, "panic"), nil
			}, func(int64) error {
				panic("leader charge panic")
			})
		}()
		awaitSignal(t, started, "leader start")

		waiterResult := make(chan result, 1)
		waiterCharges := 0
		go func() {
			got, err := coalescer.DoCharged(context.Background(), key, func(context.Context) (GenerationResponse, error) {
				return cacheableGenerationResponse(key, "healthy"), nil
			}, func(int64) error {
				waiterCharges++
				return nil
			})
			waiterResult <- result{response: got, err: err}
		}()
		require.Eventually(t, func() bool { return coalescer.Stats().Waiters == 1 }, 2*time.Second, time.Millisecond)
		release()
		if leader := awaitResult(t, leaderResult); leader.recovered != "leader charge panic" {
			t.Fatalf("leader recovered panic = %#v", leader.recovered)
		}
		waiter := awaitResult(t, waiterResult)
		if waiter.err != nil || string(waiter.response.Body) != "healthy" || waiterCharges != 1 {
			t.Fatalf("promoted waiter = %q, %v, charges %d", waiter.response.Body, waiter.err, waiterCharges)
		}
		assertEmpty(t, coalescer)
	})

	t.Run("waiter charge panic preserves progress", func(t *testing.T) {
		coalescer, err := NewCoalescer(CoalescerLimits{MaxFlights: 1, MaxWaiters: 1})
		require.NoError(t, err)
		key := testGenerationKey(t)
		started := make(chan struct{})
		releaseSignal := make(chan struct{})
		release := releaseOnCleanup(t, releaseSignal)
		leaderResult := make(chan result, 1)
		go func() {
			got, err := coalescer.Do(context.Background(), key, func(context.Context) (GenerationResponse, error) {
				close(started)
				<-releaseSignal
				return cacheableGenerationResponse(key, "leader"), nil
			})
			leaderResult <- result{response: got, err: err}
		}()
		awaitSignal(t, started, "leader start")

		waiterResult := make(chan result, 1)
		go func() {
			defer func() { waiterResult <- result{recovered: recover()} }()
			_, _ = coalescer.DoCharged(context.Background(), key, func(context.Context) (GenerationResponse, error) {
				t.Error("waiter ran without promotion")
				return GenerationResponse{}, nil
			}, func(int64) error {
				_ = coalescer.Stats()
				panic("waiter charge panic")
			})
		}()
		require.Eventually(t, func() bool { return coalescer.Stats().Waiters == 1 }, 2*time.Second, time.Millisecond)
		release()
		if waiter := awaitResult(t, waiterResult); waiter.recovered != "waiter charge panic" {
			t.Fatalf("waiter recovered panic = %#v", waiter.recovered)
		}
		if leader := awaitResult(t, leaderResult); leader.err != nil {
			t.Fatal(leader.err)
		}
		assertEmpty(t, coalescer)

		later, err := coalescer.Do(context.Background(), key, func(context.Context) (GenerationResponse, error) {
			return cacheableGenerationResponse(key, "later"), nil
		})
		if err != nil || string(later.Body) != "later" {
			t.Fatalf("later Do() = %q, %v", later.Body, err)
		}
		assertEmpty(t, coalescer)
	})
}
func TestCoalescerSharesLeaderDeadlineErrorWithHealthyContext(t *testing.T) {
	coalescer, err := NewCoalescer(CoalescerLimits{MaxFlights: 1, MaxWaiters: 2})
	require.NoError(t, err)
	key := testGenerationKey(t)
	release := make(chan struct{})
	var calls atomic.Int32
	fn := func(context.Context) (GenerationResponse, error) {
		calls.Add(1)
		<-release
		return GenerationResponse{}, context.DeadlineExceeded
	}
	results := make(chan error, 3)
	serve := func() {
		_, err := coalescer.Do(context.Background(), key, fn)
		results <- err
	}
	go serve()
	require.Eventually(t, func() bool { return calls.Load() == 1 }, 2*time.Second, time.Millisecond)
	go serve()
	go serve()
	require.Eventually(t, func() bool { return coalescer.Stats().Waiters == 2 }, 2*time.Second, time.Millisecond)
	close(release)
	for i := 0; i < 3; i++ {
		require.ErrorIs(t, <-results, context.DeadlineExceeded)
	}
	require.Equal(t, int32(1), calls.Load())
}
