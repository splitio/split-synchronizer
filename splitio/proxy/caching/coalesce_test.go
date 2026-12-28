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

func (p *mountedGenerationPin) Responses() *ResponseMap                      { return p.responses }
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
	if requests, bytes := fixture.admission.Usage("cell-a"); requests != 0 || bytes != 0 {
		t.Fatalf("failed or negative routes leaked admission: %d/%d", requests, bytes)
	}
}

type chargedCloneResult struct {
	response GenerationResponse
	err      error
	charges  []int64
}

func receiveCoalescerResult[T any](t *testing.T, results <-chan T) T {
	t.Helper()
	select {
	case result := <-results:
		return result
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for coalescer result")
		var zero T
		return zero
	}
}

func TestCoalescerChargedCloneOrdering(t *testing.T) {
	t.Run("leader charge and clone before finish", func(t *testing.T) {
		coalescer, err := NewCoalescer(CoalescerLimits{MaxFlights: 1, MaxWaiters: 1})
		require.NoError(t, err)
		response := GenerationResponse{Body: []byte("leader")}
		var charges []int64
		got, err := coalescer.DoCharged(context.Background(), GenerationKey{}, func(context.Context) (GenerationResponse, error) {
			return response, nil
		}, func(size int64) error {
			charges = append(charges, size)
			if stats := coalescer.Stats(); stats.Flights != 1 || stats.Waiters != 0 {
				t.Errorf("leader charge observed stats %#v; charge and clone must precede finish", stats)
			}
			response.Body[0] = 'L'
			return nil
		})
		require.NoError(t, err)
		if string(got.Body) != "Leader" {
			t.Fatalf("leader clone body = %q, want charge mutation before clone", got.Body)
		}
		if len(charges) != 1 || charges[0] != 6 {
			t.Fatalf("leader charges = %v, want [6]", charges)
		}
		got.Body[1] = 'X'
		if string(response.Body) != "Leader" {
			t.Fatalf("leader result aliases flight body %q", response.Body)
		}
		require.Equal(t, CoalescerStats{}, coalescer.Stats())
	})

	t.Run("leader refusal and waiter charge before clone", func(t *testing.T) {
		coalescer, err := NewCoalescer(CoalescerLimits{MaxFlights: 1, MaxWaiters: 1})
		require.NoError(t, err)
		key := GenerationKey{}
		response := GenerationResponse{Body: []byte("shared")}
		refusal := errors.New("leader clone refused")
		started := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseLeader := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(releaseLeader)
		leaderResult := make(chan chargedCloneResult, 1)
		go func() {
			result := chargedCloneResult{}
			result.response, result.err = coalescer.DoCharged(context.Background(), key, func(context.Context) (GenerationResponse, error) {
				close(started)
				<-release
				return response, nil
			}, func(size int64) error {
				result.charges = append(result.charges, size)
				return refusal
			})
			leaderResult <- result
		}()
		receiveCoalescerResult(t, started)

		var waiterFnCalls atomic.Int32
		waiterResult := make(chan chargedCloneResult, 1)
		go func() {
			result := chargedCloneResult{}
			result.response, result.err = coalescer.DoCharged(context.Background(), key, func(context.Context) (GenerationResponse, error) {
				waiterFnCalls.Add(1)
				return GenerationResponse{Body: []byte("unexpected")}, nil
			}, func(size int64) error {
				result.charges = append(result.charges, size)
				response.Body[0] = 'W'
				return nil
			})
			waiterResult <- result
		}()
		require.Eventually(t, func() bool { return coalescer.Stats().Waiters == 1 }, 2*time.Second, time.Millisecond)
		releaseLeader()
		leader := receiveCoalescerResult(t, leaderResult)
		waiter := receiveCoalescerResult(t, waiterResult)
		if leader.err != refusal || leader.response.Body != nil || leader.response.Header != nil || leader.response.UpperCursors != nil {
			t.Fatalf("leader refusal = %#v, %v", leader.response, leader.err)
		}
		if len(leader.charges) != 1 || leader.charges[0] != 6 {
			t.Fatalf("leader refusal charges = %v, want [6]", leader.charges)
		}
		require.NoError(t, waiter.err)
		if string(waiter.response.Body) != "Whared" {
			t.Fatalf("waiter clone body = %q, want charge mutation before clone", waiter.response.Body)
		}
		if len(waiter.charges) != 1 || waiter.charges[0] != 6 || waiterFnCalls.Load() != 0 {
			t.Fatalf("waiter charges = %v, callback calls = %d", waiter.charges, waiterFnCalls.Load())
		}
		require.Equal(t, CoalescerStats{}, coalescer.Stats())
	})

	t.Run("flight error returns charged clone and original error", func(t *testing.T) {
		coalescer, err := NewCoalescer(CoalescerLimits{MaxFlights: 1, MaxWaiters: 1})
		require.NoError(t, err)
		flightErr := errors.New("flight failed with a response")
		var charges []int64
		got, err := coalescer.DoCharged(context.Background(), GenerationKey{}, func(context.Context) (GenerationResponse, error) {
			return GenerationResponse{Body: []byte("failed")}, flightErr
		}, func(size int64) error {
			charges = append(charges, size)
			return nil
		})
		if err != flightErr || string(got.Body) != "failed" {
			t.Fatalf("flight error result = %q, %v", got.Body, err)
		}
		if len(charges) != 1 || charges[0] != 6 {
			t.Fatalf("flight error charges = %v, want one caller-owned charge [6]", charges)
		}
		require.Equal(t, CoalescerStats{}, coalescer.Stats())
	})

	t.Run("charged_cancellation_returns_context_error", func(t *testing.T) {
		coalescer, err := NewCoalescer(CoalescerLimits{MaxFlights: 1, MaxWaiters: 1})
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(context.Background())
		charges := 0
		got, err := coalescer.DoCharged(ctx, GenerationKey{}, func(context.Context) (GenerationResponse, error) {
			cancel()
			return GenerationResponse{Body: []byte("cancelled")}, nil
		}, func(int64) error {
			charges++
			return nil
		})
		if err != context.Canceled || got.Body != nil || charges != 0 {
			t.Fatalf("cancelled charged result = %#v, %v, charges %d", got, err, charges)
		}
		require.Equal(t, CoalescerStats{}, coalescer.Stats())
	})

	t.Run("panic-once charge preserves panic and promotes waiter", func(t *testing.T) {
		coalescer, err := NewCoalescer(CoalescerLimits{MaxFlights: 1, MaxWaiters: 1})
		require.NoError(t, err)
		key := GenerationKey{}
		panicValue := errors.New("charge callback panic")
		var chargeCalls atomic.Int32
		chargeSizes := make(chan int64, 2)
		charge := func(size int64) error {
			chargeSizes <- size
			if chargeCalls.Add(1) == 1 {
				panic(panicValue)
			}
			return nil
		}
		started := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseLeader := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(releaseLeader)
		panicObserved := make(chan interface{}, 1)
		go func() {
			defer func() { panicObserved <- recover() }()
			_, _ = coalescer.DoCharged(context.Background(), key, func(context.Context) (GenerationResponse, error) {
				close(started)
				<-release
				return GenerationResponse{Body: []byte("leader")}, nil
			}, charge)
		}()
		receiveCoalescerResult(t, started)

		var waiterFnCalls atomic.Int32
		waiterResult := make(chan chargedCloneResult, 1)
		go func() {
			result := chargedCloneResult{}
			result.response, result.err = coalescer.DoCharged(context.Background(), key, func(context.Context) (GenerationResponse, error) {
				waiterFnCalls.Add(1)
				return GenerationResponse{Body: []byte("healthy")}, nil
			}, charge)
			waiterResult <- result
		}()
		require.Eventually(t, func() bool { return coalescer.Stats().Waiters == 1 }, 2*time.Second, time.Millisecond)
		releaseLeader()
		if recovered := receiveCoalescerResult(t, panicObserved); recovered != panicValue {
			t.Fatalf("recovered panic = %#v, want original %#v", recovered, panicValue)
		}
		waiter := receiveCoalescerResult(t, waiterResult)
		require.NoError(t, waiter.err)
		if string(waiter.response.Body) != "healthy" || waiterFnCalls.Load() != 1 {
			t.Fatalf("promoted waiter = %q, callback calls %d", waiter.response.Body, waiterFnCalls.Load())
		}
		if chargeCalls.Load() != 2 {
			t.Fatalf("panic-once charge calls = %d, want 2", chargeCalls.Load())
		}
		firstSize := receiveCoalescerResult(t, chargeSizes)
		secondSize := receiveCoalescerResult(t, chargeSizes)
		if firstSize != 6 || secondSize != 7 {
			t.Fatalf("panic promotion charge sizes = [%d %d], want [6 7]", firstSize, secondSize)
		}
		require.Equal(t, CoalescerStats{}, coalescer.Stats())
	})

	t.Run("ordinary Do compatibility", func(t *testing.T) {
		coalescer, err := NewCoalescer(CoalescerLimits{MaxFlights: 1, MaxWaiters: 1})
		require.NoError(t, err)
		original := GenerationResponse{Body: []byte("plain")}
		got, err := coalescer.Do(context.Background(), GenerationKey{}, func(context.Context) (GenerationResponse, error) {
			return original, nil
		})
		require.NoError(t, err)
		if string(got.Body) != "plain" {
			t.Fatalf("ordinary Do body = %q", got.Body)
		}
		got.Body[0] = 'X'
		if string(original.Body) != "plain" {
			t.Fatalf("ordinary Do aliases callback body %q", original.Body)
		}
		require.Equal(t, CoalescerStats{}, coalescer.Stats())
	})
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
