package proxy

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
)

// FetchAdmission bounds concurrent upstream fetches with a weighted semaphore
// sized by ResourceConfig.FetchPermits and spreads cell start-up with a bounded
// random jitter derived from ResourceConfig.MaxJitterMs.
//
// A FetchAdmission is safe for concurrent use by multiple goroutines. Exactly
// one instance must be shared process-wide across all cells: separate
// instances each grant their own permits and so defeat the configured limit.
// Weighted waiters are served in FIFO order, so a large request at the head of
// the queue blocks smaller requests behind it until it is granted or its
// context ends.
type FetchAdmission struct {
	sem       *semaphore.Weighted
	capacity  int64
	maxJitter time.Duration

	// jitter returns a duration in [0, max]. It is a seam so tests can inject
	// deterministic delays; production uses randomJitter.
	jitter func(max time.Duration) (time.Duration, error)

	// waiterQueued is an unexported, construction-time observation seam. When
	// non-nil it is called once per blocking acquire, after the nonblocking fast
	// path fails and immediately before the blocking semaphore acquire, with no
	// lock held. It is never called for an immediately admitted acquire and is
	// never set by production wiring. It reports enqueue intent only and makes no
	// claim about queue placement.
	waiterQueued func()
}

// ErrInvalidFetchWeight is returned by Acquire when the requested weight is
// zero, negative, or larger than the admission capacity.
var ErrInvalidFetchWeight = errors.New("fetch admission: weight must be between 1 and the configured fetch permits")

// NewFetchAdmission builds a FetchAdmission from the resource configuration.
// FetchPermits must be positive and MaxJitterMs must not be negative.
func NewFetchAdmission(resources conf.ResourceConfig) (*FetchAdmission, error) {
	return newFetchAdmissionWithWaiterQueued(resources, nil)
}

// newFetchAdmissionWithWaiterQueued is NewFetchAdmission plus the immutable
// waiterQueued observation hook. Only tests pass a non-nil hook.
func newFetchAdmissionWithWaiterQueued(resources conf.ResourceConfig, waiterQueued func()) (*FetchAdmission, error) {
	if resources.FetchPermits <= 0 {
		return nil, fmt.Errorf("fetch admission: fetchPermits must be positive, got %d", resources.FetchPermits)
	}
	// Parity with the multi-environment config validation in conf/cells.go,
	// which rejects FetchPermits above the platform int range.
	if resources.FetchPermits > maxPlatformInt() {
		return nil, fmt.Errorf("fetch admission: fetchPermits %d exceeds the platform int range", resources.FetchPermits)
	}
	if resources.MaxJitterMs < 0 {
		return nil, fmt.Errorf("fetch admission: maxJitterMs must not be negative, got %d", resources.MaxJitterMs)
	}
	if resources.MaxJitterMs > int64(maxDurationMs()) {
		return nil, fmt.Errorf("fetch admission: maxJitterMs %d overflows the duration range", resources.MaxJitterMs)
	}

	return &FetchAdmission{
		sem:       semaphore.NewWeighted(resources.FetchPermits),
		capacity:  resources.FetchPermits,
		maxJitter: time.Duration(resources.MaxJitterMs) * time.Millisecond,
		jitter:    randomJitter,

		waiterQueued: waiterQueued,
	}, nil
}

// Acquire blocks until weight permits are available or ctx is done. It returns
// a release function that gives the permits back. The release function is
// idempotent: calling it more than once returns the permits only once.
//
// Acquire fails with ErrInvalidFetchWeight when weight is not in
// [1, FetchPermits], and with the context error when ctx ends before the
// permits are granted.
func (a *FetchAdmission) Acquire(ctx context.Context, weight int64) (func(), error) {
	if !a.validWeight(weight) {
		return nil, ErrInvalidFetchWeight
	}
	// Checked explicitly: some semaphore versions grant free permits even when
	// the context is already done, and a canceled caller must never hold any.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if a.waiterQueued != nil {
		// Observation path only: try the fast path so that an immediately
		// admitted acquire never reports an enqueue. The nil path skips this.
		if !a.sem.TryAcquire(weight) {
			a.waiterQueued()
			if err := a.sem.Acquire(ctx, weight); err != nil {
				return nil, err
			}
		}
	} else if err := a.sem.Acquire(ctx, weight); err != nil {
		return nil, err
	}
	return a.releaser(weight), nil
}

func (a *FetchAdmission) releaser(weight int64) func() {
	var once sync.Once
	return func() {
		once.Do(func() { a.sem.Release(weight) })
	}
}

// Go admits one unit of delegate work and only then starts it. It validates
// weight, waits for jitter, acquires weight permits, and finally runs fn in a
// new goroutine with ctx. The permits are released automatically when fn
// returns. No goroutine exists, and fn is never invoked, on any error path:
// invalid weight, a nil fn, a jitter failure, or ctx ending before the permits
// are granted. Go returns as soon as fn has been started and does not wait for
// it; callers that need completion must signal it themselves.
func (a *FetchAdmission) Go(ctx context.Context, weight int64, fn func(context.Context)) error {
	if fn == nil {
		return errors.New("fetch admission: delegate must not be nil")
	}
	if !a.validWeight(weight) {
		return ErrInvalidFetchWeight
	}
	if err := a.WaitForJitter(ctx); err != nil {
		return err
	}
	release, err := a.Acquire(ctx, weight)
	if err != nil {
		return err
	}
	go func() {
		defer release()
		fn(ctx)
	}()
	return nil
}

func (a *FetchAdmission) validWeight(weight int64) bool {
	return weight > 0 && weight <= a.capacity
}

// WaitForJitter sleeps for a random duration in [0, MaxJitterMs] so that cells
// starting together do not fetch at the same instant. It returns the context
// error as soon as ctx ends, and releases its timer before returning.
func (a *FetchAdmission) WaitForJitter(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if a.maxJitter <= 0 {
		return nil
	}

	delay, err := a.jitter(a.maxJitter)
	if err != nil {
		return fmt.Errorf("fetch admission: jitter source: %w", err)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// randomJitter returns a uniformly distributed duration in [0, max] using the
// operating system CSPRNG. Both bounds are reachable. crypto/rand is safe for
// concurrent use, so no locking is needed.
func randomJitter(max time.Duration) (time.Duration, error) {
	if max <= 0 {
		return 0, nil
	}
	// max+1 can exceed int64, so build the exclusive bound with big.Int.
	bound := new(big.Int).Add(big.NewInt(int64(max)), big.NewInt(1))
	n, err := rand.Int(rand.Reader, bound)
	if err != nil {
		return 0, err
	}
	return time.Duration(n.Int64()), nil
}

// SerialFetchFlight serializes attempts owned by one cell or legacy runtime.
// Its zero value is ready to use. Waiters do not hold fetch admission permits.
type SerialFetchFlight struct {
	once  sync.Once
	token chan struct{}
}

func (f *SerialFetchFlight) acquire(ctx context.Context) error {
	f.once.Do(func() {
		f.token = make(chan struct{}, 1)
		f.token <- struct{}{}
	})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-f.token:
		return nil
	}
}

func (f *SerialFetchFlight) release() {
	f.token <- struct{}{}
}

// RunSerial runs one serial flight under a single whole-flight deadline. The
// deadline starts after pre-flight serial and admission waits, immediately
// before the delegate can reserve resources or fetch upstream. A delegate that
// returns nil after cancellation is still reported as a failed flight.
func (a *FetchAdmission) RunSerial(ctx context.Context, flight *SerialFetchFlight, weight int64, maxDuration time.Duration, fn func(context.Context) error) error {
	if flight == nil {
		return errors.New("fetch admission: serial flight must not be nil")
	}
	if fn == nil {
		return errors.New("fetch admission: serial delegate must not be nil")
	}
	if maxDuration <= 0 {
		return fmt.Errorf("fetch admission: whole-flight duration must be positive, got %s", maxDuration)
	}
	if err := flight.acquire(ctx); err != nil {
		return err
	}
	defer flight.release()

	release, err := a.Acquire(ctx, weight)
	if err != nil {
		return err
	}
	defer release()

	flightCtx, cancel := context.WithTimeout(ctx, maxDuration)
	defer cancel()
	err = fn(flightCtx)
	if flightErr := flightCtx.Err(); flightErr != nil {
		return flightErr
	}
	return err
}

var (
	// ErrFetchByteBudgetExceeded reports that an explicit-byte reservation does
	// not currently fit. TryReserve never waits for capacity to become available.
	ErrFetchByteBudgetExceeded = errors.New("fetch accounting: byte budget exceeded")
	// ErrInvalidFetchByteReservation reports a zero or negative byte reservation.
	ErrInvalidFetchByteReservation = errors.New("fetch accounting: reservation bytes must be positive")
)

// FetchByteBudget bounds explicitly accounted bytes. Reservations are
// nonblocking and their release functions are idempotent.
type FetchByteBudget struct {
	mu       sync.Mutex
	capacity int64
	used     int64
}

// NewFetchByteBudget constructs a byte budget with a positive capacity.
func NewFetchByteBudget(capacity int64) (*FetchByteBudget, error) {
	if capacity <= 0 {
		return nil, fmt.Errorf("fetch accounting: capacity must be positive, got %d", capacity)
	}
	return &FetchByteBudget{capacity: capacity}, nil
}

// TryReserve reserves exactly bytes without blocking. The returned function
// releases the same bytes once, even if called repeatedly.
func (b *FetchByteBudget) TryReserve(bytes int64) (func(), error) {
	if bytes <= 0 {
		return nil, ErrInvalidFetchByteReservation
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if bytes > b.capacity-b.used {
		return nil, ErrFetchByteBudgetExceeded
	}
	b.used += bytes
	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			b.used -= bytes
			b.mu.Unlock()
		})
	}, nil
}

// maxPlatformInt is the largest value of the platform int type, matching the
// maxInt bound that conf/cells.go applies to FetchPermits.
func maxPlatformInt() int64 {
	return int64(^uint(0) >> 1)
}

// maxDurationMs is the largest millisecond count that still fits in a
// time.Duration without overflow.
func maxDurationMs() int64 {
	return int64(1<<63-1) / int64(time.Millisecond)
}
