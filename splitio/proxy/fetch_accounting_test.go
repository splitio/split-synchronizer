package proxy

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
)

func queuedFetchAdmissionWaiters() int {
	buffer := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buffer, true)
		if n == len(buffer) {
			buffer = make([]byte, 2*len(buffer))
			continue
		}
		waiters := 0
		for _, stack := range strings.Split(string(buffer[:n]), "\n\n") {
			header, _, _ := strings.Cut(stack, "\n")
			if strings.Contains(header, "[select]") &&
				strings.Contains(stack, "semaphore.(*Weighted).Acquire") &&
				strings.Contains(stack, "(*FetchAdmission).Acquire") {
				waiters++
			}
		}
		return waiters
	}
}

// Covers explicit-byte reservations, permit lifetimes, and production-path fair turns.
// This base has no obligation/dependency, governor, union/coarsening, or fallback
// production type, so those T98 clauses have no executable production seam.
// Scope (owner decision 2026-12-21): obligation, dependency, governor, union/coarsening and
// bounded-fallback clauses are deferred to FME-22954 because their production types do not
// exist yet. This test proves explicit-byte bounds, FIFO fair turns and eventual progress only.
func TestFetchAccountingFairTurnAndObligationBounds(t *testing.T) {
	t.Run("production FIFO admission grants bounded fair turns", func(t *testing.T) {
		const (
			capacity       = int64(2)
			maxQueueProbes = 100
			probeBudget    = 5 * time.Millisecond
			turnBudget     = 5 * time.Second
		)

		admission, err := NewFetchAdmission(conf.ResourceConfig{FetchPermits: capacity, MaxJitterMs: 0})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		acquireOne := func() func() {
			release, err := admission.Acquire(ctx, 1)
			if err != nil {
				t.Fatalf("capacity setup failed: %v", err)
			}
			return release
		}
		releaseFirst := acquireOne()
		defer releaseFirst()
		releaseSecond := acquireOne()
		defer releaseSecond()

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
				err := admission.RunSerial(ctx, flight, capacity, turnBudget, func(context.Context) error {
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

		proveQueued := func(cell string) {
			t.Helper()
			for attempt := 1; attempt <= maxQueueProbes; attempt++ {
				probeCtx, cancelProbe := context.WithTimeout(ctx, probeBudget)
				releaseProbe, err := admission.Acquire(probeCtx, 1)
				cancelProbe()
				if err == nil {
					releaseProbe()
					runtime.Gosched()
					continue
				}
				if errors.Is(err, context.DeadlineExceeded) {
					return
				}
				t.Fatalf("queue probe for cell %s failed: %v", cell, err)
			}
			t.Fatalf("cell %s waiter was not queued after %d probes", cell, maxQueueProbes)
		}

		go runCell("A", 2)
		releaseFirst()
		proveQueued("A")
		// A is already queued. Unlike another Acquire probe, an additional
		// select-blocked production Acquire is specific to B and cannot be
		// mistaken for A's head-of-line blocking.
		queuedBeforeB := queuedFetchAdmissionWaiters()
		if queuedBeforeB == 0 {
			t.Fatal("cell A was not visible in a production semaphore wait")
		}
		go runCell("B", 1)
		for attempt := 1; attempt <= maxQueueProbes && queuedFetchAdmissionWaiters() < queuedBeforeB+1; attempt++ {
			runtime.Gosched()
		}
		if got := queuedFetchAdmissionWaiters(); got < queuedBeforeB+1 {
			t.Fatalf("cell B did not enter a production semaphore wait; queued waiters = %d, want at least %d", got, queuedBeforeB+1)
		}
		releaseSecond()

		deadline := time.NewTimer(turnBudget)
		defer deadline.Stop()
		for _, want := range []cellGrant{{cell: "A", turn: 0}, {cell: "B", turn: 0}, {cell: "A", turn: 1}} {
			select {
			case got := <-grants:
				if got != want {
					t.Fatalf("grant order = %+v, want FIFO bounded turn %+v", got, want)
				}
			case <-deadline.C:
				t.Fatalf("cells did not make progress within %s waiting for %+v", turnBudget, want)
			}
		}
		for range 2 {
			select {
			case result := <-results:
				if result.err != nil {
					t.Fatalf("cell %s RunSerial failed: %v", result.cell, result.err)
				}
			case <-deadline.C:
				t.Fatalf("cell results did not arrive within %s", turnBudget)
			}
		}
	})

	t.Run("fair head-of-line wait grants no later fetch permit", func(t *testing.T) {
		const maxQueueProbes = 100
		admission, err := NewFetchAdmission(conf.ResourceConfig{FetchPermits: 2})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		releaseFirst, err := admission.Acquire(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		releaseSecond, err := admission.Acquire(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		defer releaseSecond()

		waiterResult := make(chan error, 1)
		go func() {
			release, waitErr := admission.Acquire(ctx, 2)
			if waitErr == nil {
				release()
			}
			waiterResult <- waitErr
		}()
		releaseFirst()
		for attempt := 1; attempt <= maxQueueProbes && queuedFetchAdmissionWaiters() == 0; attempt++ {
			runtime.Gosched()
		}
		if queuedFetchAdmissionWaiters() == 0 {
			t.Fatal("weight-two waiter did not enter the production semaphore")
		}

		probeCtx, cancelProbe := context.WithTimeout(context.Background(), 5*time.Millisecond)
		releaseProbe, probeErr := admission.Acquire(probeCtx, 1)
		cancelProbe()
		if probeErr == nil {
			releaseProbe()
			t.Fatal("later weight-one fetch bypassed the fair waiter and received a permit")
		}
		if !errors.Is(probeErr, context.DeadlineExceeded) {
			t.Fatalf("fair-wait probe error = %v, want deadline exceeded", probeErr)
		}
		cancel()
		select {
		case waitErr := <-waiterResult:
			if !errors.Is(waitErr, context.Canceled) {
				t.Fatalf("weight-two waiter cancellation = %v, want context canceled", waitErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("weight-two waiter did not cancel")
		}
	})

	t.Run("explicit bytes are nonblocking and bounded", func(t *testing.T) {
		budget, err := NewFetchByteBudget(10)
		if err != nil {
			t.Fatalf("NewFetchByteBudget failed: %v", err)
		}
		releaseDelta, err := budget.TryReserve(6)
		if err != nil {
			t.Fatalf("delta reservation failed: %v", err)
		}
		releaseCandidate, err := budget.TryReserve(4)
		if err != nil {
			t.Fatalf("candidate reservation failed: %v", err)
		}

		result := make(chan error, 1)
		go func() {
			_, reserveErr := budget.TryReserve(1)
			result <- reserveErr
		}()
		select {
		case reserveErr := <-result:
			if !errors.Is(reserveErr, ErrFetchByteBudgetExceeded) {
				t.Fatalf("full-budget reservation error = %v, want budget exceeded", reserveErr)
			}
		case <-time.After(250 * time.Millisecond):
			t.Fatal("full-budget reservation blocked instead of failing immediately")
		}

		releaseDelta()
		releaseDelta()
		releaseReplacement, err := budget.TryReserve(6)
		if err != nil {
			t.Fatalf("replacement reservation after release failed: %v", err)
		}
		if _, err := budget.TryReserve(1); !errors.Is(err, ErrFetchByteBudgetExceeded) {
			t.Fatalf("double release created capacity, error = %v", err)
		}
		releaseCandidate()
		releaseReplacement()
		releaseAll, err := budget.TryReserve(10)
		if err != nil {
			t.Fatalf("all bytes were not released: %v", err)
		}
		releaseAll()
	})

	t.Run("invalid limits and reservations are rejected", func(t *testing.T) {
		for _, capacity := range []int64{-1, 0} {
			if _, err := NewFetchByteBudget(capacity); err == nil {
				t.Fatalf("capacity %d must be rejected", capacity)
			}
		}
		budget, err := NewFetchByteBudget(2)
		if err != nil {
			t.Fatal(err)
		}
		for _, bytes := range []int64{-1, 0} {
			if _, err := budget.TryReserve(bytes); !errors.Is(err, ErrInvalidFetchByteReservation) {
				t.Fatalf("reservation %d error = %v, want invalid reservation", bytes, err)
			}
		}
		if _, err := budget.TryReserve(3); !errors.Is(err, ErrFetchByteBudgetExceeded) {
			t.Fatalf("oversized reservation error = %v, want budget exceeded", err)
		}
	})

	t.Run("jitter waits hold no fetch permit", func(t *testing.T) {
		admission, err := NewFetchAdmission(conf.ResourceConfig{FetchPermits: 1, MaxJitterMs: 1})
		if err != nil {
			t.Fatal(err)
		}
		started := make(chan struct{})
		admission.jitter = func(time.Duration) (time.Duration, error) {
			close(started)
			return time.Hour, nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		waitResult := make(chan error, 1)
		go func() { waitResult <- admission.WaitForJitter(ctx) }()
		<-started
		acquireCtx, cancelAcquire := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer cancelAcquire()
		release, err := admission.Acquire(acquireCtx, 1)
		if err != nil {
			t.Fatalf("jitter wait retained a fetch permit: %v", err)
		}
		release()
		cancel()
		if err := <-waitResult; !errors.Is(err, context.Canceled) {
			t.Fatalf("jitter wait cancellation = %v, want context canceled", err)
		}
	})
}
