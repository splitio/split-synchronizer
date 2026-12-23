package controllers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/splitio/split-synchronizer/v5/splitio/proxy/caching"
	"github.com/stretchr/testify/require"
)

func recoveryRequest() caching.RequestIdentity {
	return caching.RequestIdentity{
		Route:          "splitChanges",
		Path:           "/api/splitChanges",
		Query:          url.Values{"since": {"5"}, "sets": {"b,a"}},
		Selection:      []string{"a", "b"},
		Representation: "rules",
		Encoding:       "identity",
	}
}

func recoveryResponse(pin GenerationPin, request caching.RequestIdentity, body string) (caching.GenerationResponse, error) {
	key, err := caching.NewGenerationKey(pin.Identity(), request)
	if err != nil {
		return caching.GenerationResponse{}, err
	}
	return caching.GenerationResponse{
		Key:          key,
		UpperCursors: pin.UpperCursors(),
		StatusCode:   http.StatusOK,
		Header:       http.Header{"Content-Type": {"application/json"}},
		Body:         []byte(body),
		Successful:   true,
		Equivalent:   true,
		Published:    true,
	}, nil
}

func newRecoveryCache(t *testing.T) (*caching.GenerationCache, *caching.Coalescer) {
	t.Helper()
	cache, err := caching.NewGenerationCache(caching.GenerationCacheLimits{MaxBytes: 4096, MaxCellBytes: 2048, MaxEntries: 32})
	if err != nil {
		t.Fatal(err)
	}
	coalescer, err := caching.NewCoalescer(caching.CoalescerLimits{MaxFlights: 16, MaxWaiters: 16})
	if err != nil {
		t.Fatal(err)
	}
	return cache, coalescer
}

func TestOldSinceRecoveryCollapsesPerCell(t *testing.T) {
	t.Run("equivalent old-pin waiters collapse only within full identity", func(t *testing.T) {
		runtimeA := newSplitCellRuntime("cell-a", 1)
		runtimeB := newSplitCellRuntime("cell-b", 1)
		pinA, _ := runtimeA.Pin(context.Background())
		pinB, _ := runtimeB.Pin(context.Background())
		defer pinA.Release()
		defer pinB.Release()
		cache, coalescer := newRecoveryCache(t)
		request := recoveryRequest()
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		loader := func(context.Context) (caching.GenerationResponse, error) {
			calls.Add(1)
			close(started)
			<-release
			return recoveryResponse(pinA, request, "cell-a-old")
		}
		type result struct {
			response caching.GenerationResponse
			err      error
		}
		results := make(chan result, 4)
		go func() {
			response, err := RecoverOldSince(context.Background(), cache, coalescer, pinA, request, ResetOnMismatch, loader)
			results <- result{response: response, err: err}
		}()
		<-started
		for i := 0; i < 3; i++ {
			go func() {
				response, err := RecoverOldSince(context.Background(), cache, coalescer, pinA, request, ResetOnMismatch, loader)
				results <- result{response: response, err: err}
			}()
		}
		require.Eventually(t, func() bool { return coalescer.Stats().Waiters == 3 }, 2*time.Second, time.Millisecond)
		otherResult := make(chan result, 1)
		go func() {
			response, err := RecoverOldSince(context.Background(), cache, coalescer, pinB, request, ResetOnMismatch, func(context.Context) (caching.GenerationResponse, error) {
				return recoveryResponse(pinB, request, "cell-b-old")
			})
			otherResult <- result{response: response, err: err}
		}()
		other := <-otherResult
		if other.err != nil || string(other.response.Body) != "cell-b-old" {
			t.Fatalf("peer cell joined old flight: %q, %v", other.response.Body, other.err)
		}
		close(release)
		for i := 0; i < 4; i++ {
			got := <-results
			if got.err != nil || string(got.response.Body) != "cell-a-old" {
				t.Fatalf("old-pin result = %q, %v", got.response.Body, got.err)
			}
			got.response.Body[0] = 'X'
		}
		if calls.Load() != 1 {
			t.Fatalf("old-pin loader calls = %d, want one", calls.Load())
		}
		key, _ := caching.NewGenerationKey(pinA.Identity(), request)
		retained, ok := cache.Get(key)
		if !ok || string(retained.Body) != "cell-a-old" {
			t.Fatalf("equivalent old response was not safely retained: %q, %v", retained.Body, ok)
		}
	})

	t.Run("complete cursor and identity mismatches fail closed or reset without insertion", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(*caching.GenerationResponse)
		}{
			{name: "cursor ahead", mutate: func(r *caching.GenerationResponse) { r.UpperCursors["flags"]++ }},
			{name: "cursor behind", mutate: func(r *caching.GenerationResponse) { r.UpperCursors["flags"]-- }},
			{name: "missing cursor", mutate: func(r *caching.GenerationResponse) { delete(r.UpperCursors, "rules") }},
			{name: "cell", mutate: func(r *caching.GenerationResponse) { r.Key.Cell = "cell-b" }},
			{name: "incarnation", mutate: func(r *caching.GenerationResponse) { r.Key.Incarnation = "other" }},
			{name: "generation", mutate: func(r *caching.GenerationResponse) { r.Key.Generation++ }},
			{name: "spec", mutate: func(r *caching.GenerationResponse) { r.Key.Spec = "1.2" }},
			{name: "selection", mutate: func(r *caching.GenerationResponse) { r.Key.Selection = "a" }},
			{name: "representation", mutate: func(r *caching.GenerationResponse) { r.Key.Representation = "legacy" }},
			{name: "unpublished", mutate: func(r *caching.GenerationResponse) { r.Published = false }},
			{name: "negative", mutate: func(r *caching.GenerationResponse) { r.Negative = true }},
			{name: "rejected", mutate: func(r *caching.GenerationResponse) { r.Successful = false }},
			{name: "non-equivalent", mutate: func(r *caching.GenerationResponse) { r.Equivalent = false }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				runtime := newSplitCellRuntime("cell-a", 1)
				pin, _ := runtime.Pin(context.Background())
				defer pin.Release()
				cache, coalescer := newRecoveryCache(t)
				request := recoveryRequest()
				response, err := RecoverOldSince(context.Background(), cache, coalescer, pin, request, ResetOnMismatch, func(context.Context) (caching.GenerationResponse, error) {
					candidate, err := recoveryResponse(pin, request, "must not escape")
					if err != nil {
						return caching.GenerationResponse{}, err
					}
					tc.mutate(&candidate)
					return candidate, nil
				})
				if err != nil || !response.Reset || len(response.Body) != 0 || response.Successful {
					t.Fatalf("mismatch response = %#v, %v; want empty reset", response, err)
				}
				key, _ := caching.NewGenerationKey(pin.Identity(), request)
				if _, ok := cache.Get(key); ok {
					t.Fatal("mismatched response entered retained cache")
				}
			})
		}
	})

	t.Run("mixed mismatch actions stay caller-local on one flight", func(t *testing.T) {
		for _, test := range []struct {
			name         string
			leaderAction RecoveryMismatchAction
			waiterAction RecoveryMismatchAction
		}{
			{name: "fail-closed leader reset waiter", leaderAction: FailClosedOnMismatch, waiterAction: ResetOnMismatch},
			{name: "reset leader fail-closed waiter", leaderAction: ResetOnMismatch, waiterAction: FailClosedOnMismatch},
		} {
			t.Run(test.name, func(t *testing.T) {
				runtime := newSplitCellRuntime("cell-a", 1)
				pin, _ := runtime.Pin(context.Background())
				defer pin.Release()
				cache, coalescer := newRecoveryCache(t)
				request := recoveryRequest()
				candidate, err := recoveryResponse(pin, request, "newer")
				require.NoError(t, err)
				candidate.Key.Generation++
				started := make(chan struct{})
				release := make(chan struct{})
				var calls atomic.Int32
				loader := func(context.Context) (caching.GenerationResponse, error) {
					calls.Add(1)
					close(started)
					<-release
					return candidate, nil
				}
				type result struct {
					response caching.GenerationResponse
					err      error
				}
				leaderResult := make(chan result, 1)
				go func() {
					response, err := RecoverOldSince(context.Background(), cache, coalescer, pin, request, test.leaderAction, loader)
					leaderResult <- result{response: response, err: err}
				}()
				<-started
				waiterResult := make(chan result, 1)
				go func() {
					response, err := RecoverOldSince(context.Background(), cache, coalescer, pin, request, test.waiterAction, loader)
					waiterResult <- result{response: response, err: err}
				}()
				require.Eventually(t, func() bool { return coalescer.Stats().Waiters == 1 }, 2*time.Second, time.Millisecond)
				close(release)
				results := []struct {
					name   string
					action RecoveryMismatchAction
					got    result
				}{
					{name: "leader", action: test.leaderAction, got: <-leaderResult},
					{name: "waiter", action: test.waiterAction, got: <-waiterResult},
				}
				for _, got := range results {
					if got.action == FailClosedOnMismatch {
						if !errors.Is(got.got.err, ErrRecoveryGenerationMismatch) {
							t.Fatalf("%s error = %v, want ErrRecoveryGenerationMismatch", got.name, got.got.err)
						}
					} else if got.got.err != nil || !got.got.response.Reset || len(got.got.response.Body) != 0 || got.got.response.Successful {
						t.Fatalf("%s reset response = %#v, %v", got.name, got.got.response, got.got.err)
					}
				}
				if calls.Load() != 1 {
					t.Fatalf("loader calls = %d, want one shared flight", calls.Load())
				}
				key, _ := caching.NewGenerationKey(pin.Identity(), request)
				if _, ok := cache.Get(key); ok {
					t.Fatal("mismatched response entered retained cache")
				}
			})
		}
	})

	t.Run("fail-closed action and cancelled leader promotion", func(t *testing.T) {
		runtime := newSplitCellRuntime("cell-a", 1)
		pin, _ := runtime.Pin(context.Background())
		defer pin.Release()
		cache, coalescer := newRecoveryCache(t)
		request := recoveryRequest()
		if _, err := RecoverOldSince(context.Background(), cache, coalescer, pin, request, FailClosedOnMismatch, func(context.Context) (caching.GenerationResponse, error) {
			response, err := recoveryResponse(pin, request, "newer")
			if err != nil {
				return caching.GenerationResponse{}, err
			}
			response.Key.Generation++
			return response, nil
		}); !errors.Is(err, ErrRecoveryGenerationMismatch) {
			t.Fatalf("fail-closed error = %v, want ErrRecoveryGenerationMismatch", err)
		}

		leaderCtx, cancel := context.WithCancel(context.Background())
		started := make(chan struct{})
		var calls atomic.Int32
		leaderDone := make(chan error, 1)
		go func() {
			_, err := RecoverOldSince(leaderCtx, cache, coalescer, pin, request, ResetOnMismatch, func(ctx context.Context) (caching.GenerationResponse, error) {
				calls.Add(1)
				close(started)
				<-ctx.Done()
				return caching.GenerationResponse{}, ctx.Err()
			})
			leaderDone <- err
		}()
		<-started
		var wg sync.WaitGroup
		responses := make(chan caching.GenerationResponse, 2)
		errs := make(chan error, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				response, err := RecoverOldSince(context.Background(), cache, coalescer, pin, request, ResetOnMismatch, func(context.Context) (caching.GenerationResponse, error) {
					calls.Add(1)
					return recoveryResponse(pin, request, "healthy-old")
				})
				responses <- response
				errs <- err
			}()
		}
		require.Eventually(t, func() bool { return coalescer.Stats().Waiters == 2 }, 2*time.Second, time.Millisecond)
		cancel()
		if err := <-leaderDone; !errors.Is(err, context.Canceled) {
			t.Fatalf("leader cancellation error = %v", err)
		}
		wg.Wait()
		close(responses)
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		for response := range responses {
			if string(response.Body) != "healthy-old" || response.Reset {
				t.Fatalf("waiter received non-equivalent result: %#v", response)
			}
		}
		if calls.Load() != 2 {
			t.Fatalf("recovery leader calls = %d, want one healthy promotion", calls.Load())
		}
	})

	t.Run("continuous advances never retain or return newer data under an old pin", func(t *testing.T) {
		runtime := newSplitCellRuntime("cell-a", 1)
		pin, _ := runtime.Pin(context.Background())
		defer pin.Release()
		cache, coalescer := newRecoveryCache(t)
		request := recoveryRequest()
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		type result struct {
			response caching.GenerationResponse
			err      error
		}
		results := make(chan result, 3)
		loader := func(context.Context) (caching.GenerationResponse, error) {
			calls.Add(1)
			close(started)
			<-release
			return recoveryResponse(pin, request, "old-equivalent")
		}
		go func() {
			response, err := RecoverOldSince(context.Background(), cache, coalescer, pin, request, ResetOnMismatch, loader)
			results <- result{response: response, err: err}
		}()
		<-started
		for i := 0; i < 2; i++ {
			go func() {
				response, err := RecoverOldSince(context.Background(), cache, coalescer, pin, request, ResetOnMismatch, loader)
				results <- result{response: response, err: err}
			}()
		}
		require.Eventually(t, func() bool { return coalescer.Stats().Waiters == 2 }, 2*time.Second, time.Millisecond)
		for generation := uint64(2); generation <= 4; generation++ {
			next := runtime.identitySnapshot()
			next.Generation = generation
			runtime.setIdentity(next)
			if !cache.Publish(next) {
				t.Fatalf("continuous publication G%d was rejected", generation)
			}
		}
		close(release)
		for i := 0; i < 3; i++ {
			got := <-results
			if got.err != nil || got.response.Reset || string(got.response.Body) != "old-equivalent" || got.response.Key.Generation != 1 {
				t.Fatalf("old waiter crossed a continuous generation advance: %#v, %v", got.response, got.err)
			}
		}
		if calls.Load() != 1 {
			t.Fatalf("continuous advances started %d old recovery leaders", calls.Load())
		}
		key, _ := caching.NewGenerationKey(pin.Identity(), request)
		if _, ok := cache.Get(key); ok {
			t.Fatal("old recovery inserted after a newer publication")
		}
	})

	t.Run("panic releases old recovery and promotes exactly one healthy waiter", func(t *testing.T) {
		runtime := newSplitCellRuntime("cell-a", 1)
		pin, _ := runtime.Pin(context.Background())
		defer pin.Release()
		cache, coalescer := newRecoveryCache(t)
		request := recoveryRequest()
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		panicResult := make(chan interface{}, 1)
		go func() {
			defer func() { panicResult <- recover() }()
			_, _ = RecoverOldSince(context.Background(), cache, coalescer, pin, request, ResetOnMismatch, func(context.Context) (caching.GenerationResponse, error) {
				calls.Add(1)
				close(started)
				<-release
				panic("old recovery failed")
			})
		}()
		<-started
		var wg sync.WaitGroup
		responses := make(chan caching.GenerationResponse, 2)
		errs := make(chan error, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				response, err := RecoverOldSince(context.Background(), cache, coalescer, pin, request, ResetOnMismatch, func(context.Context) (caching.GenerationResponse, error) {
					calls.Add(1)
					return recoveryResponse(pin, request, "healthy-after-panic")
				})
				responses <- response
				errs <- err
			}()
		}
		require.Eventually(t, func() bool { return coalescer.Stats().Waiters == 2 }, 2*time.Second, time.Millisecond)
		close(release)
		if recovered := <-panicResult; recovered != "old recovery failed" {
			t.Fatalf("old recovery panic = %#v", recovered)
		}
		wg.Wait()
		close(responses)
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		for response := range responses {
			if response.Reset || string(response.Body) != "healthy-after-panic" {
				t.Fatalf("panic result crossed to an old waiter: %#v", response)
			}
		}
		if calls.Load() != 2 {
			t.Fatalf("panic recovery leaders = %d, want one healthy promotion", calls.Load())
		}
	})

	t.Run("cancelled old waiters leave no promotion for a later request", func(t *testing.T) {
		runtime := newSplitCellRuntime("cell-a", 1)
		pin, _ := runtime.Pin(context.Background())
		defer pin.Release()
		cache, coalescer := newRecoveryCache(t)
		request := recoveryRequest()
		leaderCtx, cancelLeader := context.WithCancel(context.Background())
		waiterCtx, cancelWaiter := context.WithCancel(context.Background())
		started := make(chan struct{})
		var calls atomic.Int32
		leaderDone := make(chan error, 1)
		go func() {
			_, err := RecoverOldSince(leaderCtx, cache, coalescer, pin, request, ResetOnMismatch, func(ctx context.Context) (caching.GenerationResponse, error) {
				calls.Add(1)
				close(started)
				<-ctx.Done()
				return caching.GenerationResponse{}, ctx.Err()
			})
			leaderDone <- err
		}()
		<-started
		waiterDone := make(chan error, 1)
		go func() {
			_, err := RecoverOldSince(waiterCtx, cache, coalescer, pin, request, ResetOnMismatch, func(context.Context) (caching.GenerationResponse, error) {
				calls.Add(1)
				return recoveryResponse(pin, request, "unexpected-old-promotion")
			})
			waiterDone <- err
		}()
		require.Eventually(t, func() bool { return coalescer.Stats().Waiters == 1 }, 2*time.Second, time.Millisecond)
		cancelWaiter()
		if err := <-waiterDone; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled old waiter error = %v", err)
		}
		cancelLeader()
		if err := <-leaderDone; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled old leader error = %v", err)
		}
		if stats := coalescer.Stats(); stats.Flights != 0 || stats.Waiters != 0 {
			t.Fatalf("cancelled old waiters retained a promotion: %#v", stats)
		}
		response, err := RecoverOldSince(context.Background(), cache, coalescer, pin, request, ResetOnMismatch, func(context.Context) (caching.GenerationResponse, error) {
			calls.Add(1)
			return recoveryResponse(pin, request, "fresh-old-leader")
		})
		if err != nil || response.Reset || string(response.Body) != "fresh-old-leader" || calls.Load() != 2 {
			t.Fatalf("fresh request inherited cancelled old flight: %#v, %v, calls %d", response, err, calls.Load())
		}
	})
}

func TestOldPinResetUsesNewAdmissionPinAndFlight(t *testing.T) {
	runtime := newSplitCellRuntime("cell-a", 1)
	fixture := newCellRouterFixture(t, map[string]*testCellRuntime{"cell-a": runtime}, 2)
	oldPin, _ := runtime.Pin(context.Background())
	request := recoveryRequest()
	request.Route = "/api/splitChanges"
	request.Query = url.Values{"since": {"-1"}, "sets": {"b,a"}}
	request.Representation = "/api/splitChanges:legacy"
	const target = "/api/splitChanges?since=-1&sets=b,a"
	oldKey, err := caching.NewGenerationKey(oldPin.Identity(), request)
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	var oldCalls atomic.Int32
	type recoveryResult struct {
		response caching.GenerationResponse
		err      error
	}
	oldResults := make(chan recoveryResult, 2)
	loader := func(context.Context) (caching.GenerationResponse, error) {
		oldCalls.Add(1)
		close(started)
		<-release
		response, err := recoveryResponse(oldPin, request, "old-payload")
		if err != nil {
			return caching.GenerationResponse{}, err
		}
		response.Reset = true
		return response, nil
	}
	go func() {
		response, err := RecoverOldSince(context.Background(), fixture.cache, fixture.coalescer, oldPin, request, ResetOnMismatch, loader)
		oldResults <- recoveryResult{response: response, err: err}
	}()
	<-started
	go func() {
		response, err := RecoverOldSince(context.Background(), fixture.cache, fixture.coalescer, oldPin, request, ResetOnMismatch, loader)
		oldResults <- recoveryResult{response: response, err: err}
	}()
	require.Eventually(t, func() bool { return fixture.coalescer.Stats().Waiters == 1 }, 2*time.Second, time.Millisecond)
	runtime.onPin = func() {
		if requests, _ := fixture.admission.Usage("cell-a"); requests != 1 {
			t.Errorf("full request pinned before fresh admission: requests %d", requests)
		}
	}

	serveFull := func(generation uint64, rejectedPublication bool) caching.GenerationKey {
		t.Helper()
		next := runtime.identitySnapshot()
		next.Generation = generation
		runtime.setIdentity(next)
		if rejectedPublication {
			future := next
			future.Generation++
			if !fixture.cache.Publish(future) {
				t.Fatal("failed to install the future rejected-publication fence")
			}
		}
		fixture.observer.reset()
		response := httptest.NewRecorder()
		fixture.router.ServeHTTP(response, cellRequest(http.MethodGet, target, "sdk-a"))
		if response.Code != http.StatusOK || response.Body.String() == "old-payload" {
			t.Fatalf("identical full request reused old reset state: %d, %q", response.Code, response.Body.String())
		}
		events, keys := fixture.observer.snapshot()
		if strings.Join(events, ",") != "admission,pin,handler" {
			t.Fatalf("full request admission/pin/cache/flight order = %v", events)
		}
		if len(keys) != 1 {
			t.Fatalf("router observed %d generation keys", len(keys))
		}
		actual := keys[0]
		if actual.Generation != generation || actual == oldKey || actual.Path != oldKey.Path || actual.Query != oldKey.Query ||
			actual.Selection != oldKey.Selection || actual.Representation != oldKey.Representation || actual.Encoding != oldKey.Encoding {
			t.Fatalf("router key did not preserve the identical request under a new generation: %#v", actual)
		}
		return actual
	}

	rejectedKey := serveFull(2, true)
	if _, ok := fixture.cache.Get(rejectedKey); ok {
		t.Fatal("rejected G2 publication became a retained response")
	}
	currentKey := serveFull(4, false)
	if currentKey == rejectedKey {
		t.Fatal("continuous generation advance reused the rejected request key")
	}
	if _, ok := fixture.cache.Get(currentKey); !ok {
		t.Fatal("published current generation did not retain its own response")
	}
	close(release)
	for i := 0; i < 2; i++ {
		got := <-oldResults
		if got.err != nil || !got.response.Reset || len(got.response.Body) != 0 || got.response.Successful {
			t.Fatalf("old-pin waiter crossed reset handoff: %#v, %v", got.response, got.err)
		}
	}
	if err := oldPin.Release(); err != nil {
		t.Fatal(err)
	}
	if _, ok := fixture.cache.Get(oldKey); ok {
		t.Fatal("reset became a successful cached payload")
	}
	pins, releases, identities := runtime.counts()
	if pins != 3 || releases != 3 || len(identities) != 3 || identities[0].Generation != 1 || identities[1].Generation != 2 || identities[2].Generation != 4 {
		t.Fatalf("reset handoff pins/releases = %d/%d, identities %#v", pins, releases, identities)
	}
	if oldCalls.Load() != 1 || runtime.reads.Load() != 2 {
		t.Fatalf("reset handoff leaders/reads = %d/%d", oldCalls.Load(), runtime.reads.Load())
	}
	if requests, bytes := fixture.admission.Usage("cell-a"); requests != 0 || bytes != 0 {
		t.Fatalf("new full requests leaked admission: %d requests, %d bytes", requests, bytes)
	}
	if stats := fixture.coalescer.Stats(); stats.Flights != 0 || stats.Waiters != 0 {
		t.Fatalf("reset handoff leaked flights: %#v", stats)
	}
}
