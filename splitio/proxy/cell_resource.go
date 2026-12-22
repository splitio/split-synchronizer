package proxy

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
)

var (
	// ErrResourceExhausted reports that a nonblocking try-reservation does not
	// currently fit the cell or process byte ceiling. No bytes are retained.
	ErrResourceExhausted = errors.New("resource governor: byte budget exceeded")
	// ErrCandidateInFlight reports that a cell already holds its single serial
	// candidate permit.
	ErrCandidateInFlight = errors.New("resource governor: candidate already in flight for cell")
	// ErrInvalidMeasuredBytes reports a measured byte count outside [0, reserved].
	ErrInvalidMeasuredBytes = errors.New("resource governor: measured bytes must satisfy 0 <= actual <= reserved")
)

// ResourceEnvelope describes the required sizing a cell refresh must fund while
// an eligible serving base stays live. All values are explicit bytes on the same
// basis; shared stores are counted once by the caller before construction.
type ResourceEnvelope struct {
	// LiveStateBytes is the live current+retired required-state base, including
	// history and membership indexes, with shared stores counted once.
	LiveStateBytes int64
	// MaxDeltaBytes is the maximum governed fetched delta plus decode/clone.
	MaxDeltaBytes int64
	// CandidateBytes is the full candidate plus construction overhead and temp
	// Bolt mmap/RSS.
	CandidateBytes int64
	// NonRefreshBytes covers cached/uncached responses, snapshot/restore overlap,
	// POST/connection state and other non-reclaimable reserves.
	NonRefreshBytes int64
}

// sharedStoreBytes identifies one immutable shared store and its retained bytes.
type sharedStoreBytes struct {
	identity string
	bytes    int64
}

// resourceComponents describes every proxy-accounted owner before enclosing
// validation. Repeated shared-store identities are counted once.
type resourceComponents struct {
	liveExclusiveStores int64
	liveSharedStores    []sharedStoreBytes
	history             int64
	membership          int64
	fetchedDelta        int64
	decodeClone         int64
	fullCandidate       int64
	construction        int64
	tempBolt            int64
	responses           int64
	snapshotRestore     int64
	postConnections     int64
	nonRefreshReserve   int64
}

func (c resourceComponents) envelope() (ResourceEnvelope, error) {
	var envelope ResourceEnvelope
	if err := addComponentBytes(&envelope.LiveStateBytes, "exclusive live stores", c.liveExclusiveStores); err != nil {
		return ResourceEnvelope{}, err
	}
	seenShared := make(map[string]int64, len(c.liveSharedStores))
	for _, store := range c.liveSharedStores {
		if store.identity == "" {
			return ResourceEnvelope{}, errors.New("resource governor: shared store identity must not be empty")
		}
		if previous, ok := seenShared[store.identity]; ok {
			if previous != store.bytes {
				return ResourceEnvelope{}, fmt.Errorf("resource governor: shared store %q has conflicting byte counts", store.identity)
			}
			continue
		}
		seenShared[store.identity] = store.bytes
		if err := addComponentBytes(&envelope.LiveStateBytes, "shared live stores", store.bytes); err != nil {
			return ResourceEnvelope{}, err
		}
	}
	for _, part := range []struct {
		name   string
		total  *int64
		values []int64
	}{
		{name: "live state", total: &envelope.LiveStateBytes, values: []int64{c.history, c.membership}},
		{name: "delta", total: &envelope.MaxDeltaBytes, values: []int64{c.fetchedDelta, c.decodeClone}},
		{name: "candidate", total: &envelope.CandidateBytes, values: []int64{c.fullCandidate, c.construction, c.tempBolt}},
		{name: "non-refresh", total: &envelope.NonRefreshBytes, values: []int64{c.responses, c.snapshotRestore, c.postConnections, c.nonRefreshReserve}},
	} {
		for _, value := range part.values {
			if err := addComponentBytes(part.total, part.name, value); err != nil {
				return ResourceEnvelope{}, err
			}
		}
	}
	return envelope, nil
}

func addComponentBytes(total *int64, name string, value int64) error {
	if value < 0 {
		return fmt.Errorf("resource governor: %s bytes must not be negative", name)
	}
	next, err := addBytes(*total, value)
	if err != nil {
		return fmt.Errorf("resource governor: %s bytes: %w", name, err)
	}
	*total = next
	return nil
}

// ResourceGovernor enforces explicit-byte cell and process ceilings and separate
// nonblocking delta/candidate reservations. It adds no aggregate process
// concurrency permit: process fetch concurrency stays with FetchAdmission and
// per-cell admission (D23).
type ResourceGovernor struct {
	process      *byteBudget
	cellCapacity int64
	cells        map[string]*cellBudget
	mu           sync.Mutex
}

// cellBudget pairs a per-cell byte ceiling with its single candidate permit.
type cellBudget struct {
	bytes     *byteBudget
	candidate chan struct{}
}

// NewResourceGovernor validates the enclosing relations and overflow before any
// allocation or durable mutation. It rejects malformed, negative and
// arithmetic-overflow inputs and any configuration whose MaxCellBytes or
// MaxProcessBytes cannot fund one envelope-sized delta-plus-candidate refresh
// while the required base stays live.
func NewResourceGovernor(resources conf.ResourceConfig, env ResourceEnvelope) (*ResourceGovernor, error) {
	if resources.MaxCellBytes <= 0 {
		return nil, fmt.Errorf("resource governor: maxCellBytes must be positive, got %d", resources.MaxCellBytes)
	}
	if resources.MaxProcessBytes <= 0 {
		return nil, fmt.Errorf("resource governor: maxProcessBytes must be positive, got %d", resources.MaxProcessBytes)
	}
	if resources.MaxCellBytes > resources.MaxProcessBytes {
		return nil, fmt.Errorf("resource governor: maxCellBytes %d exceeds maxProcessBytes %d", resources.MaxCellBytes, resources.MaxProcessBytes)
	}
	for _, f := range []struct {
		name  string
		value int64
	}{
		{"liveStateBytes", env.LiveStateBytes},
		{"maxDeltaBytes", env.MaxDeltaBytes},
		{"candidateBytes", env.CandidateBytes},
		{"nonRefreshBytes", env.NonRefreshBytes},
	} {
		if f.value < 0 {
			return nil, fmt.Errorf("resource governor: %s must not be negative, got %d", f.name, f.value)
		}
	}
	// maximum delta >= required envelope.
	if env.MaxDeltaBytes < env.LiveStateBytes {
		return nil, fmt.Errorf("resource governor: maxDeltaBytes %d is below the required envelope %d", env.MaxDeltaBytes, env.LiveStateBytes)
	}
	// candidate budget >= full candidate at the required envelope.
	if env.CandidateBytes < env.LiveStateBytes {
		return nil, fmt.Errorf("resource governor: candidateBytes %d is below the full candidate %d", env.CandidateBytes, env.LiveStateBytes)
	}
	// temporary ceiling >= delta + candidate, with overflow-checked sums.
	refresh, err := addBytes(env.MaxDeltaBytes, env.CandidateBytes)
	if err != nil {
		return nil, fmt.Errorf("resource governor: delta plus candidate: %w", err)
	}
	required, err := addBytes(env.LiveStateBytes, refresh)
	if err != nil {
		return nil, fmt.Errorf("resource governor: live state plus refresh: %w", err)
	}
	required, err = addBytes(required, env.NonRefreshBytes)
	if err != nil {
		return nil, fmt.Errorf("resource governor: enclosing ceiling: %w", err)
	}
	if required > resources.MaxCellBytes {
		return nil, fmt.Errorf("resource governor: maxCellBytes %d cannot fund required %d while the base is live", resources.MaxCellBytes, required)
	}
	if required > resources.MaxProcessBytes {
		return nil, fmt.Errorf("resource governor: maxProcessBytes %d cannot fund required %d while the base is live", resources.MaxProcessBytes, required)
	}
	return &ResourceGovernor{
		process:      newByteBudget(resources.MaxProcessBytes),
		cellCapacity: resources.MaxCellBytes,
		cells:        make(map[string]*cellBudget),
	}, nil
}

// addBytes sums two non-negative byte counts, rejecting overflow.
func addBytes(a, b int64) (int64, error) {
	if a > math.MaxInt64-b {
		return 0, errors.New("byte total overflows int64")
	}
	return a + b, nil
}

// ProcessPermitCapacity returns 0: the governor introduces no aggregate process
// concurrency permit (D23). It exists to make that invariant assertable.
func (g *ResourceGovernor) ProcessPermitCapacity() int64 { return 0 }

// cellLocked returns the cell and whether this call created it. g.mu must be held.
func (g *ResourceGovernor) cellLocked(reference string) (*cellBudget, bool) {
	c, ok := g.cells[reference]
	if !ok {
		c = &cellBudget{
			bytes:     newByteBudget(g.cellCapacity),
			candidate: make(chan struct{}, 1),
		}
		g.cells[reference] = c
	}
	return c, !ok
}

// CellUsed reports the currently charged bytes for a cell (reserved + retained).
func (g *ResourceGovernor) CellUsed(reference string) int64 {
	g.mu.Lock()
	c, ok := g.cells[reference]
	g.mu.Unlock()
	if !ok {
		return 0
	}
	return c.bytes.used()
}

// TryReserveDelta makes a nonblocking explicit-byte delta reservation against
// the cell and process ceilings. It never waits for capacity and returns
// immediately with ErrResourceExhausted when the request does not fit, retaining
// nothing. ctx cancellation denies the reservation before any charge.
func (g *ResourceGovernor) TryReserveDelta(ctx context.Context, reference string, bytes int64) (*Reservation, error) {
	return g.tryReserve(ctx, reference, bytes, false)
}

// TryReserveCandidate is TryReserveDelta plus the cell's single serial candidate
// permit, acquired nonblocking. It returns ErrCandidateInFlight when a candidate
// is already active for the cell.
func (g *ResourceGovernor) TryReserveCandidate(ctx context.Context, reference string, bytes int64) (*Reservation, error) {
	return g.tryReserve(ctx, reference, bytes, true)
}

func (g *ResourceGovernor) tryReserve(ctx context.Context, reference string, bytes int64, candidate bool) (*Reservation, error) {
	if bytes <= 0 {
		return nil, fmt.Errorf("resource governor: reservation bytes must be positive, got %d", bytes)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if g.reservationExceedsCeiling(bytes) {
		return nil, ErrResourceExhausted
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	cell, created := g.cellLocked(reference)
	discardNewCell := func() {
		if created {
			delete(g.cells, reference)
		}
	}
	if candidate {
		select {
		case cell.candidate <- struct{}{}:
		default:
			discardNewCell()
			return nil, ErrCandidateInFlight
		}
	}
	// Charge cell then process; on any denial release exactly the partial charge.
	if !cell.bytes.tryReserve(bytes) {
		if candidate {
			<-cell.candidate
		}
		discardNewCell()
		return nil, ErrResourceExhausted
	}
	if !g.process.tryReserve(bytes) {
		cell.bytes.release(bytes)
		if candidate {
			<-cell.candidate
		}
		discardNewCell()
		return nil, ErrResourceExhausted
	}
	res := &Reservation{
		governor:  g,
		cell:      cell,
		reserved:  bytes,
		candidate: candidate,
	}
	return res, nil
}

// Reservation is a held explicit-byte delta or candidate charge. Exactly one
// completion takes effect; later completions are no-ops.
type Reservation struct {
	governor  *ResourceGovernor
	cell      *cellBudget
	reserved  int64
	candidate bool

	once     sync.Once
	retained *RetainedCharge
}

// Reserved returns the reserved byte count.
func (r *Reservation) Reserved() int64 { return r.reserved }

// CompleteMeasured completes the reservation, enforcing 0 <= actual <= reserved.
// On success (actual > 0) it retains actual bytes and releases the unused bytes
// and the candidate permit exactly once, returning the retained charge. With
// actual == 0 it releases every byte and the permit. Repeated completion returns
// the same retained charge with no further accounting change.
func (r *Reservation) CompleteMeasured(actual int64) (*RetainedCharge, error) {
	if actual < 0 || actual > r.reserved {
		return nil, ErrInvalidMeasuredBytes
	}
	r.once.Do(func() {
		unused := r.reserved - actual
		r.cell.bytes.release(unused)
		r.governor.process.release(unused)
		if r.candidate {
			<-r.cell.candidate
		}
		r.retained = &RetainedCharge{
			cell:    r.cell,
			process: r.governor.process,
			bytes:   actual,
		}
	})
	return r.retained, nil
}

// Complete is the success/failure wrapper: success maps to
// CompleteMeasured(reserved), failure to CompleteMeasured(0).
func (r *Reservation) Complete(success bool) (*RetainedCharge, error) {
	if success {
		return r.CompleteMeasured(r.reserved)
	}
	return r.CompleteMeasured(0)
}

// RetainedCharge is measured byte ownership held by a published generation. Its
// Release returns the measured bytes exactly once on retirement.
type RetainedCharge struct {
	cell    *cellBudget
	process *byteBudget
	bytes   int64
	once    sync.Once
}

// Bytes returns the retained measured bytes.
func (c *RetainedCharge) Bytes() int64 { return c.bytes }

// Release returns the measured bytes to the cell and process ceilings once.
func (c *RetainedCharge) Release() {
	c.once.Do(func() {
		c.cell.bytes.release(c.bytes)
		c.process.release(c.bytes)
	})
}

// refreshIdentity is a completely observed canonical refresh identity. An
// unknown or empty identity never enters deterministic-overflow suppression.
type refreshIdentity struct {
	value string
	known bool
}

// refreshRetryState suppresses only the exact observed identity rejected for
// deterministic overflow. Transient contention does not mutate this state.
type refreshRetryState struct {
	mu       sync.Mutex
	rejected map[string]string
}

func (r *refreshRetryState) allow(reference string, identity refreshIdentity) bool {
	if !identity.known || identity.value == "" {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	rejected, ok := r.rejected[reference]
	if !ok {
		return true
	}
	if rejected == identity.value {
		return false
	}
	delete(r.rejected, reference)
	return true
}

func (r *refreshRetryState) rejectOverflow(reference string, identity refreshIdentity) {
	if !identity.known || identity.value == "" {
		return
	}
	r.mu.Lock()
	if r.rejected == nil {
		r.rejected = make(map[string]string)
	}
	r.rejected[reference] = identity.value
	r.mu.Unlock()
}

func (g *ResourceGovernor) reservationExceedsCeiling(bytes int64) bool {
	return bytes > g.cellCapacity || bytes > g.process.capacity
}

// waitRefreshBackoff waits for one bounded deferral without holding admission
// or governor locks. The caller releases its fetch permit before calling it.
func waitRefreshBackoff(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return errors.New("resource governor: retry backoff must be positive")
	}
	if err := ctx.Err(); err != nil {
		return err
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

// byteBudget is an explicit-byte ceiling supporting nonblocking reservation and
// partial release. It never blocks.
type byteBudget struct {
	mu       sync.Mutex
	capacity int64
	inUse    int64
}

func newByteBudget(capacity int64) *byteBudget {
	return &byteBudget{capacity: capacity}
}

func (b *byteBudget) tryReserve(bytes int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if bytes > b.capacity-b.inUse {
		return false
	}
	b.inUse += bytes
	return true
}

func (b *byteBudget) release(bytes int64) {
	b.mu.Lock()
	b.inUse -= bytes
	b.mu.Unlock()
}

func (b *byteBudget) used() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.inUse
}
