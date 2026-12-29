package proxy

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"
)

var (
	// ErrGenerationUnavailable reports that no complete generation has been published.
	ErrGenerationUnavailable = errors.New("generation: no complete generation is available")
	// ErrGenerationRetired reports an attempt to add a pin or insertion to a retired generation.
	ErrGenerationRetired = errors.New("generation: generation is retired")
	// ErrGenerationDeferred reports that two retired generations still have readers or insertions.
	ErrGenerationDeferred = errors.New("generation: candidate deferred by live retired generations")
	// ErrCandidateInFlight reports that a cell already has one serial generation candidate.
	ErrCandidateInFlight = errors.New("generation: candidate already in flight")
	// ErrGenerationClosed reports that the owning cell generation set is closed.
	ErrGenerationClosed = errors.New("generation: generation set is closed")
	// ErrGenerationPinReleased reports use of a pin after its exactly-once release.
	ErrGenerationPinReleased = errors.New("generation: pin is released")
	// ErrGenerationCandidateComplete reports repeated publication or abort of one candidate.
	ErrGenerationCandidateComplete = errors.New("generation: candidate is already complete")
	// ErrGenerationInvalidPublication reports a candidate that does not strictly extend the current cell generation.
	ErrGenerationInvalidPublication = errors.New("generation: candidate does not extend the current cell generation")
)

// noRetainedHistoryFloor indicates that no history is retained.
const noRetainedHistoryFloor int64 = -1

// GenerationIdentity is the complete cell, environment and generation identity.
type GenerationIdentity struct {
	// CellReference is the exact opaque registry reference for the cell.
	CellReference string
	// EnvironmentID identifies the environment within the cell.
	EnvironmentID string
	// Number is the monotonically increasing generation number.
	Number int64
}

// GenerationSpec describes one complete immutable candidate. Stores and cursors
// must cover the full configured scope, including unaffected shared stores.
type GenerationSpec struct {
	// Identity is the complete candidate identity.
	Identity GenerationIdentity
	// Stores contains every configured immutable store by exact store key.
	Stores map[string]*GenerationStore
	// ExpectedStores is the independent configured store-key scope for this candidate.
	ExpectedStores []string
	// Cursors contains the complete upper cursor for every configured scope.
	Cursors map[string]int64
	// ExpectedCursors is the independent configured cursor-key scope for this candidate.
	ExpectedCursors []string
	// HistoryFloor is the oldest cursor retained by the candidate history.
	// -1 means no history is retained.
	HistoryFloor int64
	// FlagSpecVersion is the flag representation specification.
	FlagSpecVersion string
	// FlagSets is the exact effective flag-set selection.
	FlagSets []string
}

// GenerationSnapshot is one complete serving value. Its maps and slice are
// detached from candidate inputs; store values remain immutable references.
type GenerationSnapshot struct {
	// Identity is the complete published generation identity.
	Identity GenerationIdentity
	// Stores contains every immutable serving store by exact store key.
	Stores map[string]any
	// Cursors contains the complete published upper cursor bounds.
	Cursors map[string]int64
	// HistoryFloor is the oldest cursor retained by the published history.
	// -1 means no history is retained.
	HistoryFloor int64
	// FlagSpecVersion is the published flag representation specification.
	FlagSpecVersion string
	// FlagSets is the published effective flag-set selection.
	FlagSets []string
}

// GenerationStore owns one immutable store reference. Its close function runs
// exactly once, after the last generation holding it closes.
type GenerationStore struct {
	value   any
	closeFn func() error

	mu        sync.Mutex
	holders   int
	closed    bool
	closeDone chan struct{}
	closeErr  error
}

// NewGenerationStore wraps an immutable store value and its last-holder close.
func NewGenerationStore(value any, closeFn func() error) *GenerationStore {
	return &GenerationStore{value: value, closeFn: closeFn}
}

func (s *GenerationStore) retain() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrGenerationRetired
	}
	s.holders++
	return nil
}

func (s *GenerationStore) release() error {
	s.mu.Lock()
	if s.holders == 0 {
		done := s.closeDone
		s.mu.Unlock()
		if done != nil {
			<-done
		}
		s.mu.Lock()
		err := s.closeErr
		s.mu.Unlock()
		return err
	}
	s.holders--
	if s.holders != 0 {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	done := make(chan struct{})
	s.closeDone = done
	closeFn := s.closeFn
	s.mu.Unlock()

	err := error(nil)
	defer func() {
		s.mu.Lock()
		s.closeErr = err
		close(done)
		s.mu.Unlock()
	}()
	if closeFn != nil {
		err = closeFn()
	}
	return err
}

// closeIfUnheld closes the store when cleanup is its last holder and preserves
// stores held by a live generation. Terminal-close synchronization stays in release.
func (s *GenerationStore) closeIfUnheld() error {
	if err := s.retain(); err != nil {
		if errors.Is(err, ErrGenerationRetired) {
			return nil
		}
		return err
	}
	return s.release()
}

type generation struct {
	identity        GenerationIdentity
	stores          map[string]*GenerationStore
	cursors         map[string]int64
	historyFloor    int64
	flagSpecVersion string
	flagSets        []string

	mu         sync.Mutex
	pins       int
	insertions int
	retired    bool
	closed     bool
}

func nilGenerationStoreValue(value any) bool {
	reflected := reflect.ValueOf(value)
	if !reflected.IsValid() {
		return true
	}
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.UnsafePointer, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}

func validateGenerationScope(spec GenerationSpec) error {
	if len(spec.Stores) == 0 || len(spec.Cursors) == 0 {
		return errors.New("generation: at least one store and cursor is required")
	}
	if len(spec.ExpectedStores) == 0 || len(spec.ExpectedCursors) == 0 {
		return errors.New("generation: expected store and cursor scopes are required")
	}
	actualStores := slices.Sorted(maps.Keys(spec.Stores))
	expectedStores := slices.Clone(spec.ExpectedStores)
	slices.Sort(expectedStores)
	if !slices.Equal(actualStores, expectedStores) {
		return errors.New("generation: stores do not match the expected scope")
	}
	actualCursors := slices.Sorted(maps.Keys(spec.Cursors))
	expectedCursors := slices.Clone(spec.ExpectedCursors)
	slices.Sort(expectedCursors)
	if !slices.Equal(actualCursors, expectedCursors) {
		return errors.New("generation: cursors do not match the expected scope")
	}
	return nil
}

func newGeneration(spec GenerationSpec) (_ *generation, err error) {
	retained := make([]*GenerationStore, 0, len(spec.Stores))
	defer func() {
		if err == nil {
			return
		}
		cleanupErrs := make([]error, 0, len(retained)+len(spec.Stores))
		for _, held := range retained {
			if releaseErr := held.release(); releaseErr != nil {
				cleanupErrs = append(cleanupErrs, releaseErr)
			}
		}
		visited := make(map[*GenerationStore]struct{}, len(spec.Stores))
		for _, store := range spec.Stores {
			if store == nil {
				continue
			}
			if _, ok := visited[store]; ok {
				continue
			}
			visited[store] = struct{}{}
			// Failed publication consumes otherwise-unheld candidate stores while
			// preserving stores shared with a live generation.
			if closeErr := store.closeIfUnheld(); closeErr != nil {
				cleanupErrs = append(cleanupErrs, closeErr)
			}
		}
		if cleanupErr := errors.Join(cleanupErrs...); cleanupErr != nil {
			err = errors.Join(err, cleanupErr)
		}
	}()
	if spec.Identity.CellReference == "" || spec.Identity.EnvironmentID == "" {
		return nil, errors.New("generation: complete cell and environment identity is required")
	}
	if spec.Identity.Number < 0 || spec.HistoryFloor < noRetainedHistoryFloor {
		return nil, errors.New("generation: generation must not be negative and history floor must not be less than -1")
	}
	if spec.FlagSpecVersion == "" {
		return nil, errors.New("generation: flag spec version is required")
	}
	for name, store := range spec.Stores {
		if name == "" || store == nil || nilGenerationStoreValue(store.value) {
			return nil, fmt.Errorf("generation: store %q is incomplete", name)
		}
	}
	if err := validateGenerationScope(spec); err != nil {
		return nil, err
	}
	g := &generation{
		identity:        spec.Identity,
		stores:          make(map[string]*GenerationStore, len(spec.Stores)),
		cursors:         cloneCursors(spec.Cursors),
		historyFloor:    spec.HistoryFloor,
		flagSpecVersion: spec.FlagSpecVersion,
		flagSets:        append([]string(nil), spec.FlagSets...),
	}
	for name, store := range spec.Stores {
		if err := store.retain(); err != nil {
			return nil, fmt.Errorf("generation: retain store %q: %w", name, err)
		}
		retained = append(retained, store)
		g.stores[name] = store
	}
	return g, nil
}

func (g *generation) addPin() (*GenerationPin, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.retired || g.closed {
		return nil, ErrGenerationRetired
	}
	g.pins++
	return &GenerationPin{generation: g, snapshot: g.snapshotLocked()}, nil
}

func (g *generation) snapshotLocked() GenerationSnapshot {
	stores := make(map[string]any, len(g.stores))
	for name, store := range g.stores {
		stores[name] = store.value
	}
	return GenerationSnapshot{
		Identity:        g.identity,
		Stores:          stores,
		Cursors:         cloneCursors(g.cursors),
		HistoryFloor:    g.historyFloor,
		FlagSpecVersion: g.flagSpecVersion,
		FlagSets:        append([]string(nil), g.flagSets...),
	}
}

func (g *generation) beginInsertion() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.retired || g.closed {
		return ErrGenerationRetired
	}
	g.insertions++
	return nil
}

func (g *generation) endInsertion() error {
	g.mu.Lock()
	if g.insertions > 0 {
		g.insertions--
	}
	closeNow := g.markClosedIfDrainedLocked()
	g.mu.Unlock()
	if closeNow {
		return g.closeStores()
	}
	return nil
}

func (g *generation) releasePin() error {
	g.mu.Lock()
	if g.pins > 0 {
		g.pins--
	}
	closeNow := g.markClosedIfDrainedLocked()
	g.mu.Unlock()
	if closeNow {
		return g.closeStores()
	}
	return nil
}

func (g *generation) markRetired() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.retired = true
	return g.markClosedIfDrainedLocked()
}

func (g *generation) retire() error {
	if g.markRetired() {
		return g.closeStores()
	}
	return nil
}

func (g *generation) markClosedIfDrainedLocked() bool {
	if !g.retired || g.closed || g.pins != 0 || g.insertions != 0 {
		return false
	}
	g.closed = true
	return true
}

func (g *generation) closeStores() error {
	errs := make([]error, 0, len(g.stores))
	for name, store := range g.stores {
		if err := store.release(); err != nil {
			errs = append(errs, fmt.Errorf("generation: close store %q: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

func (g *generation) isClosed() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.closed
}

// GenerationSet owns the current generation, at most two live retired
// generations and one serial candidate for one cell. Its zero value is usable.
type GenerationSet struct {
	mu        sync.Mutex
	current   *generation
	retired   []*generation
	candidate *GenerationCandidate
	closed    bool
	closeDone chan struct{}
	closeErr  error
}

// NewGenerationSet constructs an empty generation set for one cell.
func NewGenerationSet() *GenerationSet { return &GenerationSet{} }

// Pin atomically pins the current complete generation.
func (s *GenerationSet) Pin() (*GenerationPin, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrGenerationClosed
	}
	if s.current == nil {
		return nil, ErrGenerationUnavailable
	}
	return s.current.addPin()
}

// TryStartCandidate applies the exact pre-fetch structural predicate: defer
// unless live retired generations held by readers or insertions are <= N-1,
// where N=2. It also reserves the cell's only candidate slot.
func (s *GenerationSet) TryStartCandidate() (*GenerationCandidate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrGenerationClosed
	}
	if s.candidate != nil {
		return nil, ErrCandidateInFlight
	}
	s.pruneClosedRetiredLocked()
	if len(s.retired) > 1 {
		return nil, ErrGenerationDeferred
	}
	candidate := &GenerationCandidate{owner: s}
	s.candidate = candidate
	return candidate, nil
}

func (s *GenerationSet) pruneClosedRetiredLocked() {
	retained := s.retired[:0]
	for _, old := range s.retired {
		if !old.isClosed() {
			retained = append(retained, old)
		}
	}
	s.retired = retained
}

func (s *GenerationSet) liveRetiredGenerations() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneClosedRetiredLocked()
	return len(s.retired)
}

func (s *GenerationSet) finishCandidate(candidate *GenerationCandidate) {
	s.mu.Lock()
	if s.candidate == candidate {
		s.candidate = nil
	}
	s.mu.Unlock()
}

func (s *GenerationSet) publish(candidate *GenerationCandidate, next *generation) error {
	s.mu.Lock()
	if s.closed || s.candidate != candidate {
		s.mu.Unlock()
		if err := next.retire(); err != nil {
			return errors.Join(ErrGenerationClosed, err)
		}
		return ErrGenerationClosed
	}
	previous := s.current
	if previous != nil && (next.identity.Number <= previous.identity.Number ||
		next.identity.CellReference != previous.identity.CellReference ||
		next.identity.EnvironmentID != previous.identity.EnvironmentID) {
		s.candidate = nil
		s.mu.Unlock()
		if err := next.retire(); err != nil {
			return errors.Join(ErrGenerationInvalidPublication, err)
		}
		return ErrGenerationInvalidPublication
	}
	closePrevious := false
	if previous != nil {
		closePrevious = previous.markRetired()
		if !closePrevious {
			s.retired = append(s.retired, previous)
		}
	}
	s.current = next
	s.candidate = nil
	s.pruneClosedRetiredLocked()
	s.mu.Unlock()
	if closePrevious {
		return previous.closeStores()
	}
	return nil
}

// Close retires the current generation and refuses later pins and candidates.
// Existing pins and insertions drain before their stores close.
func (s *GenerationSet) Close() error {
	s.mu.Lock()
	if s.closed {
		done := s.closeDone
		s.mu.Unlock()
		<-done
		s.mu.Lock()
		err := s.closeErr
		s.mu.Unlock()
		return err
	}
	s.closed = true
	done := make(chan struct{})
	s.closeDone = done
	s.candidate = nil
	previous := s.current
	s.current = nil
	closePrevious := false
	if previous != nil {
		closePrevious = previous.markRetired()
		if !closePrevious {
			s.retired = append(s.retired, previous)
		}
	}
	s.mu.Unlock()
	err := error(nil)
	defer func() {
		s.mu.Lock()
		s.closeErr = err
		close(done)
		s.mu.Unlock()
	}()
	if closePrevious {
		err = previous.closeStores()
	}
	return err
}

// GenerationCandidate reserves one serial candidate and publish decision.
type GenerationCandidate struct {
	owner *GenerationSet
	mu    sync.Mutex
	done  bool
}

func (c *GenerationCandidate) complete() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done {
		return false
	}
	c.done = true
	return true
}

// Publish atomically replaces the current complete generation. The previous
// generation becomes retired before any old-store close occurs.
func (c *GenerationCandidate) Publish(spec GenerationSpec) error {
	if !c.complete() {
		return ErrGenerationCandidateComplete
	}
	next, err := newGeneration(spec)
	if err != nil {
		c.owner.finishCandidate(c)
		return err
	}
	return c.owner.publish(c, next)
}

// Abort releases the serial candidate slot without publishing.
func (c *GenerationCandidate) Abort() {
	if c.complete() {
		c.owner.finishCandidate(c)
	}
}

// GenerationPin holds one generation until release. Retain and Insert fail as
// soon as that generation retires; an already-running insertion still drains.
type GenerationPin struct {
	generation *generation
	snapshot   GenerationSnapshot

	mu          sync.Mutex
	released    bool
	releaseDone chan struct{}
	releaseErr  error
}

// Snapshot returns the complete immutable generation value for this pin.
func (p *GenerationPin) Snapshot() (GenerationSnapshot, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.released {
		return GenerationSnapshot{}, ErrGenerationPinReleased
	}
	return cloneGenerationSnapshot(p.snapshot), nil
}

// Retain adds another pin to the same live generation.
func (p *GenerationPin) Retain() (*GenerationPin, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.released {
		return nil, ErrGenerationPinReleased
	}
	return p.generation.addPin()
}

// Insert runs one generation-equivalent insertion while holding a pending
// insertion reference. It never invokes fn after retirement or pin release.
func (p *GenerationPin) Insert(fn func() error) (err error) {
	if fn == nil {
		return errors.New("generation: insertion function must not be nil")
	}
	p.mu.Lock()
	if p.released {
		p.mu.Unlock()
		return ErrGenerationPinReleased
	}
	if err := p.generation.beginInsertion(); err != nil {
		p.mu.Unlock()
		return err
	}
	p.mu.Unlock()
	defer func() {
		err = errors.Join(err, p.generation.endInsertion())
	}()
	return fn()
}

// Release releases this pin exactly once and closes a retired generation after
// its last pin or pending insertion drains.
func (p *GenerationPin) Release() error {
	p.mu.Lock()
	if p.released {
		done := p.releaseDone
		p.mu.Unlock()
		<-done
		p.mu.Lock()
		err := p.releaseErr
		p.mu.Unlock()
		return err
	}
	p.released = true
	done := make(chan struct{})
	p.releaseDone = done
	p.mu.Unlock()
	err := error(nil)
	defer func() {
		p.mu.Lock()
		p.releaseErr = err
		close(done)
		p.mu.Unlock()
	}()
	err = p.generation.releasePin()
	return err
}

func cloneGenerationSnapshot(snapshot GenerationSnapshot) GenerationSnapshot {
	stores := make(map[string]any, len(snapshot.Stores))
	for name, value := range snapshot.Stores {
		stores[name] = value
	}
	snapshot.Stores = stores
	snapshot.Cursors = cloneCursors(snapshot.Cursors)
	snapshot.FlagSets = append([]string(nil), snapshot.FlagSets...)
	return snapshot
}

func cloneCursors(cursors map[string]int64) map[string]int64 {
	clone := make(map[string]int64, len(cursors))
	for name, cursor := range cursors {
		clone[name] = cursor
	}
	return clone
}
