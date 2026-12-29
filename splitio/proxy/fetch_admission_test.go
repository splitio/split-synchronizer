package proxy

import (
	"context"
	"errors"
	"math"
	"math/bits"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
)

type admissionCtxKey struct{}

// Frames that park a goroutine waiting for admission or serial flight tokens.
const (
	acquireFrame       = "proxy.(*FetchAdmission).Acquire("
	serialAcquireFrame = "proxy.(*SerialFetchFlight).acquire("
)

func newTestAdmission(t *testing.T, resources conf.ResourceConfig) *FetchAdmission {
	t.Helper()
	admission, err := NewFetchAdmission(resources)
	if err != nil {
		t.Fatalf("NewFetchAdmission returned an error: %v", err)
	}
	return admission
}

func captureTestGoroutineID() uint64 {
	var buffer [64]byte
	n := runtime.Stack(buffer[:], false)
	fields := strings.Fields(string(buffer[:n]))
	if len(fields) < 2 || fields[0] != "goroutine" {
		return 0
	}
	id, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return 0
	}
	return id
}

// testGoroutineSelectBlocked reports whether target is parked in a select
// inside the function named by frame, for example "proxy.(*FetchAdmission).Acquire(".
func testGoroutineSelectBlocked(target uint64, frame string) bool {
	buffer := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buffer, true)
		if n == len(buffer) {
			buffer = make([]byte, 2*len(buffer))
			continue
		}
		headerPrefix := "goroutine " + strconv.FormatUint(target, 10) + " [select]"
		for _, stack := range strings.Split(string(buffer[:n]), "\n\n") {
			header, body, _ := strings.Cut(stack, "\n")
			if strings.HasPrefix(header, headerPrefix) && strings.Contains(body, frame) {
				return true
			}
		}
		return false
	}
}

func requireSelectBlockedGoroutine(t *testing.T, started <-chan uint64, wait, frame string) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	var target uint64
	select {
	case target = <-started:
		if target == 0 {
			t.Fatalf("%s goroutine ID could not be captured", wait)
		}
	case <-deadline.C:
		t.Fatalf("%s goroutine did not start", wait)
	}

	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		if testGoroutineSelectBlocked(target, frame) {
			return
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatalf("%s goroutine %d did not reach select in %s within 5 seconds", wait, target, frame)
		}
	}
}

func waitForAdmissionError(t *testing.T, result <-chan error, operation string) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not return within 5 seconds", operation)
		return nil
	}
}

func TestWeightedAdmission(t *testing.T) {
	t.Run("invalid weights", func(t *testing.T) {
		admission := newTestAdmission(t, conf.ResourceConfig{FetchPermits: 3})
		for _, weight := range []int64{-1, 0, 4, math.MaxInt64} {
			if _, err := admission.Acquire(context.Background(), weight); !errors.Is(err, ErrInvalidFetchWeight) {
				t.Fatalf("weight %d error = %v, want ErrInvalidFetchWeight", weight, err)
			}
		}
	})

	t.Run("saturation and idempotent release", func(t *testing.T) {
		admission := newTestAdmission(t, conf.ResourceConfig{FetchPermits: 3})
		ctx := context.Background()
		firstRelease, err := admission.Acquire(ctx, 2)
		if err != nil {
			t.Fatalf("first acquire failed: %v", err)
		}
		secondRelease, err := admission.Acquire(ctx, 1)
		if err != nil {
			t.Fatalf("second acquire failed: %v", err)
		}

		blockedCtx, cancelBlocked := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancelBlocked()
		if _, err := admission.Acquire(blockedCtx, 1); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("acquire at capacity error = %v, want deadline exceeded", err)
		}

		secondRelease()
		secondRelease()
		secondRelease()
		firstRelease()

		// Repeated releases must return the permits only once: if they leaked
		// extra capacity, the second weight-3 acquire below would succeed.
		fullRelease, err := admission.Acquire(ctx, 3)
		if err != nil {
			t.Fatalf("all releases must restore full capacity: %v", err)
		}
		extraCtx, cancelExtra := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancelExtra()
		if _, err := admission.Acquire(extraCtx, 1); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("repeated release must not create extra capacity, error = %v", err)
		}
		fullRelease()
	})

	t.Run("cancellation takes no permits", func(t *testing.T) {
		admission := newTestAdmission(t, conf.ResourceConfig{FetchPermits: 3})
		cancelledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		// Capacity is free, so only an explicit context check can reject this.
		if _, err := admission.Acquire(cancelledCtx, 1); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled acquire error = %v, want context canceled", err)
		}
		release, err := admission.Acquire(context.Background(), 3)
		if err != nil {
			t.Fatalf("cancelled acquire must not hold permits: %v", err)
		}
		release()
	})

	t.Run("waiting acquire is released by cancellation", func(t *testing.T) {
		admission := newTestAdmission(t, conf.ResourceConfig{FetchPermits: 1})
		release, err := admission.Acquire(context.Background(), 1)
		if err != nil {
			t.Fatalf("acquire failed: %v", err)
		}
		defer release()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		result := make(chan error, 1)
		started := make(chan uint64, 1)
		go func() {
			started <- captureTestGoroutineID()
			_, err := admission.Acquire(ctx, 1)
			result <- err
		}()
		requireSelectBlockedGoroutine(t, started, "weighted Acquire", acquireFrame)
		cancel()
		if err := waitForAdmissionError(t, result, "waiting acquire"); !errors.Is(err, context.Canceled) {
			t.Fatalf("waiting acquire error = %v, want context canceled", err)
		}
	})

	t.Run("shared admission never exceeds permits", func(t *testing.T) {
		const permits = 3
		admission := newTestAdmission(t, conf.ResourceConfig{FetchPermits: permits})

		var inFlight, peak int64
		var wg sync.WaitGroup
		for i := 0; i < 50; i++ {
			wg.Add(1)
			weight := int64(1 + i%permits)
			go func() {
				defer wg.Done()
				release, err := admission.Acquire(context.Background(), weight)
				if err != nil {
					t.Errorf("shared acquire failed: %v", err)
					return
				}
				defer release()

				now := atomic.AddInt64(&inFlight, weight)
				for {
					old := atomic.LoadInt64(&peak)
					if now <= old || atomic.CompareAndSwapInt64(&peak, old, now) {
						break
					}
				}
				time.Sleep(time.Millisecond)
				atomic.AddInt64(&inFlight, -weight)
			}()
		}
		wg.Wait()

		if got := atomic.LoadInt64(&peak); got > permits {
			t.Fatalf("in-flight weight peaked at %d, want at most %d", got, permits)
		}
		if got := atomic.LoadInt64(&peak); got == 0 {
			t.Fatal("no acquisition was ever granted")
		}
	})
}

func TestFetchAdmissionAndJitter(t *testing.T) {
	t.Run("construction validation", func(t *testing.T) {
		if _, err := NewFetchAdmission(conf.ResourceConfig{}); err == nil {
			t.Fatal("zero fetch permits must fail")
		}
		if _, err := NewFetchAdmission(conf.ResourceConfig{FetchPermits: -1}); err == nil {
			t.Fatal("negative fetch permits must fail")
		}
		if _, err := NewFetchAdmission(conf.ResourceConfig{FetchPermits: maxPlatformInt()}); err != nil {
			t.Fatalf("largest platform int fetch permits must be accepted: %v", err)
		}
		if bits.UintSize == 32 {
			// Parity with conf/cells.go: permits above the platform int range fail.
			if _, err := NewFetchAdmission(conf.ResourceConfig{FetchPermits: int64(math.MaxInt32) + 1}); err == nil {
				t.Fatal("fetch permits above the platform int range must fail")
			}
		}
		if _, err := NewFetchAdmission(conf.ResourceConfig{FetchPermits: 1, MaxJitterMs: -1}); err == nil {
			t.Fatal("negative jitter must fail")
		}
		maxJitterMs := int64(math.MaxInt64) / int64(time.Millisecond)
		if _, err := NewFetchAdmission(conf.ResourceConfig{FetchPermits: 1, MaxJitterMs: maxJitterMs}); err != nil {
			t.Fatalf("largest safe jitter must be accepted: %v", err)
		}
		if _, err := NewFetchAdmission(conf.ResourceConfig{FetchPermits: 1, MaxJitterMs: maxJitterMs + 1}); err == nil {
			t.Fatal("overflowing jitter must fail")
		}
	})

	t.Run("default jitter is bounded and inclusive", func(t *testing.T) {
		if got, err := randomJitter(0); err != nil || got != 0 {
			t.Fatalf("zero bound = %v, %v, want 0, nil", got, err)
		}
		sawZero, sawOne := false, false
		for i := 0; i < 256; i++ {
			got, err := randomJitter(1)
			if err != nil {
				t.Fatalf("randomJitter returned an error: %v", err)
			}
			switch got {
			case 0:
				sawZero = true
			case 1:
				sawOne = true
			default:
				t.Fatalf("jitter %v outside [0, 1ns]", got)
			}
		}
		if !sawZero || !sawOne {
			t.Fatalf("both inclusive bounds must be reachable, sawZero=%v sawOne=%v", sawZero, sawOne)
		}
		for _, bound := range []time.Duration{time.Millisecond, time.Hour, time.Duration(math.MaxInt64)} {
			for i := 0; i < 64; i++ {
				got, err := randomJitter(bound)
				if err != nil {
					t.Fatalf("randomJitter(%v) returned an error: %v", bound, err)
				}
				if got < 0 || got > bound {
					t.Fatalf("jitter %v outside [0, %v]", got, bound)
				}
			}
		}
	})

	t.Run("injected jitter is bounded by configuration", func(t *testing.T) {
		admission := newTestAdmission(t, conf.ResourceConfig{FetchPermits: 1, MaxJitterMs: 40})
		var bound atomic.Int64
		admission.jitter = func(max time.Duration) (time.Duration, error) {
			bound.Store(int64(max))
			return 0, nil
		}
		if err := admission.WaitForJitter(context.Background()); err != nil {
			t.Fatalf("jitter failed: %v", err)
		}
		if got := time.Duration(bound.Load()); got != 40*time.Millisecond {
			t.Fatalf("jitter bound = %v, want 40ms", got)
		}
	})

	t.Run("jitter source failure is reported", func(t *testing.T) {
		admission := newTestAdmission(t, conf.ResourceConfig{FetchPermits: 1, MaxJitterMs: 1})
		sentinel := errors.New("entropy unavailable")
		admission.jitter = func(time.Duration) (time.Duration, error) { return 0, sentinel }
		if err := admission.WaitForJitter(context.Background()); !errors.Is(err, sentinel) {
			t.Fatalf("jitter error = %v, want sentinel", err)
		}
	})

	t.Run("cancelled context skips jitter", func(t *testing.T) {
		cancelledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		for _, resources := range []conf.ResourceConfig{
			{FetchPermits: 1, MaxJitterMs: 40},
			{FetchPermits: 1},
		} {
			admission := newTestAdmission(t, resources)
			if err := admission.WaitForJitter(cancelledCtx); !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled jitter error = %v, want context canceled", err)
			}
		}
		zeroJitter := newTestAdmission(t, conf.ResourceConfig{FetchPermits: 1})
		if err := zeroJitter.WaitForJitter(context.Background()); err != nil {
			t.Fatalf("zero jitter must not fail: %v", err)
		}
	})

	t.Run("mid-wait cancellation", func(t *testing.T) {
		admission := newTestAdmission(t, conf.ResourceConfig{FetchPermits: 1, MaxJitterMs: 1})
		started := make(chan struct{})
		admission.jitter = func(time.Duration) (time.Duration, error) {
			close(started)
			return time.Hour, nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		result := make(chan error, 1)
		go func() { result <- admission.WaitForJitter(ctx) }()
		<-started
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatalf("mid-wait cancellation error = %v, want context canceled", err)
		}
	})

	t.Run("concurrent jitter", func(t *testing.T) {
		admission := newTestAdmission(t, conf.ResourceConfig{FetchPermits: 2, MaxJitterMs: 2})
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := admission.WaitForJitter(context.Background()); err != nil {
					t.Errorf("concurrent jitter failed: %v", err)
				}
			}()
		}
		wg.Wait()
	})

	t.Run("canceled jitter never starts delegate", func(t *testing.T) {
		admission := newTestAdmission(t, conf.ResourceConfig{FetchPermits: 1, MaxJitterMs: 1})
		jitterStarted := make(chan struct{})
		admission.jitter = func(time.Duration) (time.Duration, error) {
			close(jitterStarted)
			return time.Hour, nil
		}
		var calls atomic.Int32
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		result := make(chan error, 1)
		go func() {
			result <- admission.Go(ctx, 1, func(context.Context) { calls.Add(1) })
		}()
		<-jitterStarted
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled jitter error = %v, want context canceled", err)
		}
		if got := calls.Load(); got != 0 {
			t.Fatalf("delegate ran %d times after canceled jitter", got)
		}
		assertFullCapacity(t, admission, 1)
	})

	t.Run("canceled acquisition never starts delegate", func(t *testing.T) {
		admission := newTestAdmission(t, conf.ResourceConfig{FetchPermits: 1, MaxJitterMs: 1})
		admission.jitter = func(time.Duration) (time.Duration, error) { return 0, nil }
		held, err := admission.Acquire(context.Background(), 1)
		if err != nil {
			t.Fatalf("acquire failed: %v", err)
		}
		defer held()

		var calls atomic.Int32
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		result := make(chan error, 1)
		started := make(chan uint64, 1)
		go func() {
			started <- captureTestGoroutineID()
			result <- admission.Go(ctx, 1, func(context.Context) { calls.Add(1) })
		}()
		requireSelectBlockedGoroutine(t, started, "weighted Go acquisition", acquireFrame)
		cancel()
		if err := waitForAdmissionError(t, result, "canceled acquisition"); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled acquisition error = %v, want context canceled", err)
		}
		if got := calls.Load(); got != 0 {
			t.Fatalf("delegate ran %d times after canceled acquisition", got)
		}

		// A context canceled before the call must not start work even with
		// free capacity.
		held()
		canceledCtx, cancelNow := context.WithCancel(context.Background())
		cancelNow()
		if err := admission.Go(canceledCtx, 1, func(context.Context) { calls.Add(1) }); !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-canceled error = %v, want context canceled", err)
		}
		if got := calls.Load(); got != 0 {
			t.Fatalf("delegate ran %d times for a pre-canceled context", got)
		}
		assertFullCapacity(t, admission, 1)
	})

	t.Run("saturation until deadline never starts delegate", func(t *testing.T) {
		admission := newTestAdmission(t, conf.ResourceConfig{FetchPermits: 2, MaxJitterMs: 1})
		admission.jitter = func(time.Duration) (time.Duration, error) { return 0, nil }
		held, err := admission.Acquire(context.Background(), 2)
		if err != nil {
			t.Fatalf("acquire failed: %v", err)
		}
		defer held()

		var calls atomic.Int32
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		if err := admission.Go(ctx, 1, func(context.Context) { calls.Add(1) }); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("saturated admission error = %v, want deadline exceeded", err)
		}
		if got := calls.Load(); got != 0 {
			t.Fatalf("delegate ran %d times while saturated", got)
		}
	})

	t.Run("invalid weight and jitter failure never start delegate", func(t *testing.T) {
		admission := newTestAdmission(t, conf.ResourceConfig{FetchPermits: 2, MaxJitterMs: 1})
		var jitterCalls, calls atomic.Int32
		sentinel := errors.New("entropy unavailable")
		admission.jitter = func(time.Duration) (time.Duration, error) {
			jitterCalls.Add(1)
			return 0, sentinel
		}
		delegate := func(context.Context) { calls.Add(1) }
		if err := admission.Go(context.Background(), 3, delegate); !errors.Is(err, ErrInvalidFetchWeight) {
			t.Fatalf("invalid weight error = %v, want ErrInvalidFetchWeight", err)
		}
		if got := jitterCalls.Load(); got != 0 {
			t.Fatalf("invalid weight must be rejected before jitter, jitter ran %d times", got)
		}
		if err := admission.Go(context.Background(), 1, delegate); !errors.Is(err, sentinel) {
			t.Fatalf("jitter failure error = %v, want sentinel", err)
		}
		if err := admission.Go(context.Background(), 1, nil); err == nil {
			t.Fatal("nil delegate must be rejected")
		}
		if got := calls.Load(); got != 0 {
			t.Fatalf("delegate ran %d times on error paths", got)
		}
		assertFullCapacity(t, admission, 2)
	})

	t.Run("successful admission runs delegate and releases capacity", func(t *testing.T) {
		admission := newTestAdmission(t, conf.ResourceConfig{FetchPermits: 2, MaxJitterMs: 1})
		admission.jitter = func(time.Duration) (time.Duration, error) { return 0, nil }

		started := make(chan context.Context, 1)
		proceed := make(chan struct{})
		done := make(chan struct{})
		ctx := context.WithValue(context.Background(), admissionCtxKey{}, "marker")
		err := admission.Go(ctx, 2, func(delegateCtx context.Context) {
			defer close(done)
			started <- delegateCtx
			<-proceed
		})
		if err != nil {
			t.Fatalf("admission failed: %v", err)
		}
		delegateCtx := <-started
		if got := delegateCtx.Value(admissionCtxKey{}); got != "marker" {
			t.Fatalf("delegate context value = %v, want the caller context", got)
		}

		// While the delegate runs it still holds both permits.
		busyCtx, cancelBusy := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancelBusy()
		if _, err := admission.Acquire(busyCtx, 1); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("capacity must be held during delegate work, error = %v", err)
		}

		close(proceed)
		<-done
		assertFullCapacity(t, admission, 2)
	})
}

func TestFetchWholeFlightDeadlineAndSerialCancellation(t *testing.T) {
	t.Run("one deadline suppresses stale success and cleans up", func(t *testing.T) {
		admission := newTestAdmission(t, conf.ResourceConfig{FetchPermits: 1})
		var flight SerialFetchFlight
		started := time.Now()
		err := admission.RunSerial(context.Background(), &flight, 1, 500*time.Millisecond, func(ctx context.Context) error {
			if _, ok := ctx.Deadline(); !ok {
				t.Error("whole-flight context has no deadline")
			}

			// The first page completes normally. A later dependency must use the
			// same deadline instead of receiving a fresh per-page timeout.
			timer := time.NewTimer(50 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-ctx.Done():
				return ctx.Err()
			}
			<-ctx.Done()
			return nil // a late nil must not become stale success
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("whole-flight error = %v, want deadline exceeded", err)
		}
		if elapsed := time.Since(started); elapsed > time.Second {
			t.Fatalf("whole-flight deadline took %v, want one bounded deadline", elapsed)
		}
		assertFullCapacity(t, admission, 1)

		var healthyCalls atomic.Int32
		err = admission.RunSerial(context.Background(), &flight, 1, time.Second, func(context.Context) error {
			healthyCalls.Add(1)
			return nil
		})
		if err != nil || healthyCalls.Load() != 1 {
			t.Fatalf("healthy attempt after cleanup = %v, calls %d", err, healthyCalls.Load())
		}
		assertFullCapacity(t, admission, 1)
	})

	t.Run("delegate error survives concurrent cancellation", func(t *testing.T) {
		admission := newTestAdmission(t, conf.ResourceConfig{FetchPermits: 1})
		var flight SerialFetchFlight
		sentinel := errors.New("delegate failed after cancellation")
		err := admission.RunSerial(context.Background(), &flight, 1, 20*time.Millisecond, func(flightCtx context.Context) error {
			<-flightCtx.Done()
			return sentinel
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("whole-flight delegate error = %v, want sentinel %v", err, sentinel)
		}
	})

	t.Run("serial wait cancellation does not start later work", func(t *testing.T) {
		admission := newTestAdmission(t, conf.ResourceConfig{FetchPermits: 1})
		var flight SerialFetchFlight
		firstStarted := make(chan struct{})
		finishFirst := make(chan struct{})
		firstDone := make(chan error, 1)
		go func() {
			firstDone <- admission.RunSerial(context.Background(), &flight, 1, time.Second, func(flightCtx context.Context) error {
				close(firstStarted)
				select {
				case <-finishFirst:
					return nil
				case <-flightCtx.Done():
					return flightCtx.Err()
				}
			})
		}()
		select {
		case <-firstStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("first serial flight did not start within 5 seconds")
		}

		ctx, cancel := context.WithCancel(context.Background())
		firstReleased := false
		defer func() {
			cancel()
			if !firstReleased {
				close(finishFirst)
			}
		}()
		var laterCalls atomic.Int32
		laterDone := make(chan error, 1)
		laterStarted := make(chan uint64, 1)
		go func() {
			laterStarted <- captureTestGoroutineID()
			laterDone <- admission.RunSerial(ctx, &flight, 1, time.Second, func(context.Context) error {
				laterCalls.Add(1)
				return nil
			})
		}()
		requireSelectBlockedGoroutine(t, laterStarted, "serial flight acquisition", serialAcquireFrame)
		cancel()
		if err := waitForAdmissionError(t, laterDone, "cancelled serial wait"); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled serial wait error = %v, want context canceled", err)
		}
		close(finishFirst)
		firstReleased = true
		if err := waitForAdmissionError(t, firstDone, "first serial flight"); err != nil {
			t.Fatalf("first flight failed: %v", err)
		}
		if got := laterCalls.Load(); got != 0 {
			t.Fatalf("cancelled serial waiter ran %d times", got)
		}
		assertFullCapacity(t, admission, 1)
	})
}

// assertFullCapacity proves no permits are held by acquiring the whole
// capacity. It blocks until released permits are returned, bounded by a
// generous safety deadline that only a leak can reach.
func assertFullCapacity(t *testing.T, admission *FetchAdmission, capacity int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	release, err := admission.Acquire(ctx, capacity)
	if err != nil {
		t.Fatalf("full capacity %d not restored: %v", capacity, err)
	}
	release()
}

func TestFetchAdmissionWaiterQueuedHookReportsEnqueue(t *testing.T) {
	resources := conf.ResourceConfig{FetchPermits: 1}

	t.Run("hook fires once per blocked acquire and never for admitted acquires", func(t *testing.T) {
		var queued atomic.Int64
		admission, err := newFetchAdmissionWithWaiterQueued(resources, func() { queued.Add(1) })
		if err != nil {
			t.Fatalf("newFetchAdmissionWithWaiterQueued returned an error: %v", err)
		}

		releaseHolder, err := admission.Acquire(context.Background(), 1)
		if err != nil {
			t.Fatalf("immediate acquire failed: %v", err)
		}
		if got := queued.Load(); got != 0 {
			t.Fatalf("admitted acquire invoked the hook %d times", got)
		}

		type grant struct{ release func() }
		granted := make(chan grant, 2)
		var started sync.WaitGroup
		for cell := 0; cell < 2; cell++ {
			started.Add(1)
			go func() {
				started.Done()
				release, acquireErr := admission.Acquire(context.Background(), 1)
				if acquireErr != nil {
					t.Errorf("blocked acquire failed: %v", acquireErr)
					granted <- grant{}
					return
				}
				granted <- grant{release: release}
			}()
		}
		started.Wait()
		waitForCount(t, &queued, 2)

		releaseHolder()
		for i := 0; i < 2; i++ {
			select {
			case g := <-granted:
				if g.release == nil {
					t.Fatal("blocked acquire never progressed")
				}
				g.release()
			case <-time.After(5 * time.Second):
				t.Fatal("blocked acquires did not make eventual progress with the hook set")
			}
		}
		if got := queued.Load(); got != 2 {
			t.Fatalf("hook count = %d, want exactly 2 (one per blocked acquire)", got)
		}

		releaseAdmitted, err := admission.Acquire(context.Background(), 1)
		if err != nil {
			t.Fatalf("later admitted acquire failed: %v", err)
		}
		releaseAdmitted()
		if got := queued.Load(); got != 2 {
			t.Fatalf("admitted acquire changed the hook count to %d", got)
		}
		assertFullCapacity(t, admission, 1)
	})

	t.Run("hook preserves serial-cell order and bounded cross-cell progress", func(t *testing.T) {
		const capacity = int64(2)
		queued := make(chan struct{}, 4)
		admission, err := newFetchAdmissionWithWaiterQueued(conf.ResourceConfig{FetchPermits: capacity}, func() { queued <- struct{}{} })
		if err != nil {
			t.Fatalf("newFetchAdmissionWithWaiterQueued: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		releaseHolder, err := admission.Acquire(ctx, capacity)
		if err != nil {
			t.Fatalf("acquire holder: %v", err)
		}
		type cellGrant struct {
			cell string
			turn int
		}
		type cellResult struct {
			cell string
			err  error
		}
		grants := make(chan cellGrant, 3)
		results := make(chan cellResult, 2)
		runCell := func(cell string, turns int) {
			flight := &SerialFetchFlight{}
			for turn := 0; turn < turns; turn++ {
				err := admission.RunSerial(ctx, flight, capacity, 5*time.Second, func(context.Context) error {
					grants <- cellGrant{cell: cell, turn: turn}
					return nil
				})
				if err != nil {
					results <- cellResult{cell: cell, err: err}
					return
				}
			}
			results <- cellResult{cell: cell}
		}
		go runCell("A", 2)
		select {
		case <-queued:
		case <-time.After(5 * time.Second):
			t.Fatal("cell A did not report enqueue")
		}
		go runCell("B", 1)
		select {
		case <-queued:
		case <-time.After(5 * time.Second):
			t.Fatal("cell B did not report enqueue")
		}
		releaseHolder()
		deadline := time.NewTimer(5 * time.Second)
		defer deadline.Stop()
		seen := make(map[cellGrant]int, 3)
		for index := 0; index < 3; index++ {
			select {
			case got := <-grants:
				if _, duplicate := seen[got]; duplicate {
					t.Fatalf("duplicate hooked grant = %+v", got)
				}
				seen[got] = index
			case <-deadline.C:
				t.Fatal("hooked cells did not make bounded progress")
			}
		}
		for _, want := range []cellGrant{{cell: "A", turn: 0}, {cell: "B", turn: 0}, {cell: "A", turn: 1}} {
			if _, ok := seen[want]; !ok {
				t.Fatalf("hooked grants = %+v, missing %+v", seen, want)
			}
		}
		if seen[cellGrant{cell: "A", turn: 0}] > seen[cellGrant{cell: "A", turn: 1}] {
			t.Fatalf("cell A grants arrived out of order: %+v", seen)
		}
		if seen[cellGrant{cell: "B", turn: 0}] > seen[cellGrant{cell: "A", turn: 1}] {
			t.Fatalf("cell B progressed after cell A second turn: %+v", seen)
		}
		for range 2 {
			select {
			case result := <-results:
				if result.err != nil {
					t.Fatalf("cell %s RunSerial: %v", result.cell, result.err)
				}
			case <-deadline.C:
				t.Fatal("hooked cell results did not arrive")
			}
		}
		assertFullCapacity(t, admission, capacity)
	})

	t.Run("hook runs without admission state held", func(t *testing.T) {
		var admission *FetchAdmission
		reentered := make(chan error, 1)
		var once sync.Once
		admission, err := newFetchAdmissionWithWaiterQueued(conf.ResourceConfig{FetchPermits: 2}, func() {
			once.Do(func() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				release, acquireErr := admission.Acquire(ctx, 1)
				if acquireErr == nil {
					release()
				}
				reentered <- acquireErr
			})
		})
		if err != nil {
			t.Fatalf("newFetchAdmissionWithWaiterQueued returned an error: %v", err)
		}
		releaseBig, err := admission.Acquire(context.Background(), 1)
		if err != nil {
			t.Fatalf("hold one permit: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		_, blockedErr := admission.Acquire(ctx, 2)
		if !errors.Is(blockedErr, context.DeadlineExceeded) {
			t.Fatalf("blocked acquire error = %v, want deadline exceeded", blockedErr)
		}
		releaseBig()
		select {
		case reenterErr := <-reentered:
			if reenterErr != nil {
				t.Fatalf("re-entrant acquire from the hook failed unexpectedly: %v", reenterErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("hook did not run")
		}
	})

	t.Run("nil hook keeps the blocking path unchanged", func(t *testing.T) {
		admission := newTestAdmission(t, resources)
		if admission.waiterQueued != nil {
			t.Fatal("production construction must leave the hook nil")
		}
		releaseHolder, err := admission.Acquire(context.Background(), 1)
		if err != nil {
			t.Fatalf("acquire: %v", err)
		}
		started := make(chan uint64, 1)
		done := make(chan struct{})
		go func() {
			defer close(done)
			started <- captureTestGoroutineID()
			release, acquireErr := admission.Acquire(context.Background(), 1)
			if acquireErr == nil {
				release()
			}
		}()
		requireSelectBlockedGoroutine(t, started, "nil-hook waiter", acquireFrame)
		releaseHolder()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("blocked acquire never progressed with a nil hook")
		}
	})

	t.Run("canceled and invalid acquires never invoke the hook", func(t *testing.T) {
		var queued atomic.Int64
		admission, err := newFetchAdmissionWithWaiterQueued(resources, func() { queued.Add(1) })
		if err != nil {
			t.Fatalf("newFetchAdmissionWithWaiterQueued returned an error: %v", err)
		}
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err = admission.Acquire(canceled, 1); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled acquire error = %v", err)
		}
		if _, err = admission.Acquire(context.Background(), 2); !errors.Is(err, ErrInvalidFetchWeight) {
			t.Fatalf("invalid weight error = %v", err)
		}
		if got := queued.Load(); got != 0 {
			t.Fatalf("rejected acquires invoked the hook %d times", got)
		}
		assertFullCapacity(t, admission, 1)
	})
}

func waitForCount(t *testing.T, counter *atomic.Int64, want int64) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(time.Millisecond)
	defer poll.Stop()
	for counter.Load() < want {
		select {
		case <-deadline.C:
			t.Fatalf("count = %d, want %d", counter.Load(), want)
		case <-poll.C:
		}
	}
}
