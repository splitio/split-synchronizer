package proxy

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
)

// Covers permit lifetimes, FIFO fair turns and eventual eligible progress
// through the production admission path.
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
		// A is already queued. Observe B's own goroutine before releasing capacity.
		cellBStarted := make(chan uint64, 1)
		go func() {
			cellBStarted <- captureTestGoroutineID()
			runCell("B", 1)
		}()
		requireSelectBlockedGoroutine(t, cellBStarted, "cell B weighted acquisition", acquireFrame)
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
		waiterStarted := make(chan uint64, 1)
		go func() {
			waiterStarted <- captureTestGoroutineID()
			release, waitErr := admission.Acquire(ctx, 2)
			if waitErr == nil {
				release()
			}
			waiterResult <- waitErr
		}()
		releaseFirst()
		requireSelectBlockedGoroutine(t, waiterStarted, "weight-two acquisition", acquireFrame)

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
