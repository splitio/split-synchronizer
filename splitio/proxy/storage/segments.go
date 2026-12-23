package storage

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/splitio/go-split-commons/v10/service"

	"github.com/splitio/split-synchronizer/v5/splitio/provisional/observability"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/optimized"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/storage"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
)

// ErrSegmentNotFound is returned when the segment whose changes we're querying isn't cached
var ErrSegmentNotFound = errors.New("segment not found")

// ProxySegmentStorage defines the set of methods that are required for the proxy server
// to respond to resquests from sdk clients
type ProxySegmentStorage interface {
	ChangesSince(name string, since int64) (*dtos.SegmentChangesDTO, error)
	SegmentsFor(key string) ([]string, error)
	CountRemovedKeys(segmentName string) int
}

// ProxySegmentStorageImpl implements the ProxySegmentStorage interface
type ProxySegmentStorageImpl struct {
	logger               logging.LoggerInterface
	nameCountCache       *observability.ActiveSegmentTracker
	db                   persistent.SegmentChangesCollection
	mysegments           optimized.MySegmentsCache
	redis                atomic.Pointer[redisstate.SegmentWriter] // nil when the Redis state is disabled or not attached yet
	tillCap              tillCaps
	upstream             service.SegmentFetcher
	pendingObserver      SegmentPendingStatusObserver
	terminalErrorHandler func(error)
	redisMirrorOrder     sync.Mutex
	publication          sync.RWMutex
	rebuildMu            sync.RWMutex
	rebuilds             map[string]segmentRebuildRegistration
	staleKeys            map[string]segmentRebuildStaleKeys
}

// CapServedTill holds the till served by ChangesSince for the segment at its committed cursor cn until lifted.
func (s *ProxySegmentStorageImpl) CapServedTill(name string, cn int64) {
	s.tillCap.set(name, cn)
}

// LiftServedTillCaps lifts every till cap set by CapServedTill.
func (s *ProxySegmentStorageImpl) LiftServedTillCaps() {
	s.tillCap.lift()
}

// WithRedisWriter sets the writer that mirrors segment key changes to Redis (nil disables it) and returns the receiver. It is safe to call while updates are running, the writer may be attached after startup
func (s *ProxySegmentStorageImpl) WithRedisWriter(w redisstate.SegmentWriter) *ProxySegmentStorageImpl {
	if w == nil {
		s.redis.Store(nil)
	} else {
		s.redis.Store(&w)
	}
	return s
}

// ProxySegmentStorageOption configures construction-time segment storage behavior.
type ProxySegmentStorageOption func(*ProxySegmentStorageImpl)

// WithSegmentUpstreamFallback attaches the upstream fetcher used for pending and below-floor requests.
func WithSegmentUpstreamFallback(fetcher service.SegmentFetcher) ProxySegmentStorageOption {
	return func(s *ProxySegmentStorageImpl) { s.upstream = fetcher }
}

// SegmentPendingStatusObserver receives the complete set of pending rebuild names.
type SegmentPendingStatusObserver interface {
	SetPendingSegmentRebuilds(names []string)
}

// WithSegmentPendingStatusObserver attaches the online pending-rebuild status observer.
func WithSegmentPendingStatusObserver(observer SegmentPendingStatusObserver) ProxySegmentStorageOption {
	return func(s *ProxySegmentStorageImpl) { s.pendingObserver = observer }
}

// WithSegmentTerminalErrorHandler attaches the offline synchronous terminal-error callback.
func WithSegmentTerminalErrorHandler(handler func(error)) ProxySegmentStorageOption {
	return func(s *ProxySegmentStorageImpl) { s.terminalErrorHandler = handler }
}

type segmentRebuildRegistration struct {
	generation    int64
	till          int64
	digest        string
	stale         []string
	staleComputed bool
}

type segmentRebuildStaleKeys struct {
	generation int64
	keys       []string
}

type segmentRebuildPublicationCollection interface {
	UpdateSegmentRebuild(name string, toAdd, toRemove *set.ThreadUnsafeSet, cn int64) error
	Restore(item persistent.SegmentChangesItem) error
	ClearSegmentRebuild(segment string, generation int64) error
}

type segmentRebuildEnsureCollection interface {
	EnsureSegmentRebuild(segment string) (persistent.SegmentRebuildMarker, error)
}

type pendingSegmentRebuildLister interface {
	PendingSegmentRebuilds() []string
}

// RegisterSegmentRebuild registers the authenticated full response for a pending rebuild.
func (s *ProxySegmentStorageImpl) RegisterSegmentRebuild(name string, generation, till int64, added, removed []string) error {
	reader, ok := s.db.(segmentRebuildStateReader)
	if !ok {
		return fmt.Errorf("segment %s storage does not expose rebuild state", name)
	}
	state := reader.SegmentRebuildState(name)
	if !state.Pending || state.Marker.Generation != generation {
		return fmt.Errorf("segment %s rebuild generation %d is not pending", name, generation)
	}
	registration := segmentRebuildRegistration{
		generation: generation,
		till:       till,
		digest:     persistent.SegmentRebuildDigest(name, added, removed),
	}
	s.rebuildMu.Lock()
	if previous, ok := s.rebuilds[name]; ok && previous.generation == generation && previous.till == till && previous.digest == registration.digest {
		registration.stale = append([]string(nil), previous.stale...)
		registration.staleComputed = previous.staleComputed
	}
	if s.rebuilds == nil {
		s.rebuilds = make(map[string]segmentRebuildRegistration)
	}
	s.rebuilds[name] = registration
	s.rebuildMu.Unlock()
	s.notifyPendingRebuilds()
	return nil
}

// SegmentRebuildStaleKeys returns a copy of the stale keys removed by an authenticated publication.
func (s *ProxySegmentStorageImpl) SegmentRebuildStaleKeys(name string, generation int64) []string {
	s.rebuildMu.RLock()
	defer s.rebuildMu.RUnlock()
	publication, ok := s.staleKeys[name]
	if !ok || publication.generation != generation {
		return nil
	}
	return append([]string(nil), publication.keys...)
}

func (s *ProxySegmentStorageImpl) notifyPendingRebuilds() {
	if s.pendingObserver == nil {
		return
	}
	if lister, ok := s.db.(pendingSegmentRebuildLister); ok {
		s.pendingObserver.SetPendingSegmentRebuilds(lister.PendingSegmentRebuilds())
	}
}

func (s *ProxySegmentStorageImpl) ensureRebuild(name string) error {
	collection, ok := s.db.(segmentRebuildEnsureCollection)
	if !ok {
		return fmt.Errorf("segment %s storage does not support rebuild markers", name)
	}
	_, err := collection.EnsureSegmentRebuild(name)
	s.notifyPendingRebuilds()
	return err
}

// NewProxySegmentStorage for proxy
func NewProxySegmentStorage(db persistent.DBWrapper, logger logging.LoggerInterface, restoreFromBackup bool, options ...ProxySegmentStorageOption) *ProxySegmentStorageImpl {
	cache := optimized.NewMySegmentsCache()
	disk := persistent.NewSegmentChangesCollection(db, logger)
	nameCountCache := observability.NewActiveSegmentTracker(100) // just a guess, we don't know the size yet
	if restoreFromBackup {
		populateCachesFromDisk(cache, nameCountCache, disk, logger)
	}
	s := &ProxySegmentStorageImpl{
		db:             disk,
		mysegments:     cache,
		logger:         logger,
		nameCountCache: nameCountCache,
	}
	for _, option := range options {
		option(s)
	}
	s.notifyPendingRebuilds()
	return s
}

// ChangesSince returns the `segmentChanges` like payload to from a certain CN to the last snapshot
// This method has one drawback. ALL the historically removed keys are always returned as part of the `removed` array,
// regardless whether the `since` parameter is old enough to require such removal or not.
// We should eventually see if it's worth taking an approach similar to the one in feature flags or not

type segmentRebuildStateReader interface {
	SegmentRebuildState(segment string) persistent.SegmentRebuildState
}

func (s *ProxySegmentStorageImpl) rebuildState(name string) persistent.SegmentRebuildState {
	if reader, ok := s.db.(segmentRebuildStateReader); ok {
		return reader.SegmentRebuildState(name)
	}
	return persistent.SegmentRebuildState{}
}

func (s *ProxySegmentStorageImpl) fetchUpstream(name string, since int64) (*dtos.SegmentChangesDTO, error) {
	if s.upstream == nil {
		return nil, fmt.Errorf("segment %s requires an upstream fallback that is not configured", name)
	}
	params := service.MakeSegmentRequestParams().WithChangeNumber(since).WithCacheControl(false)
	changes, err := s.upstream.Fetch(name, params)
	if err != nil {
		return nil, fmt.Errorf("fetching segment %s from upstream: %w", name, err)
	}
	return changes, nil
}

func (s *ProxySegmentStorageImpl) ChangesSince(name string, since int64) (*dtos.SegmentChangesDTO, error) {
	for {
		s.publication.RLock()
		state := s.rebuildState(name)
		if state.Pending || (state.Floor.Present && since < state.Floor.Value) {
			s.publication.RUnlock()
			return s.fetchUpstream(name, since)
		}
		item, err := s.db.Fetch(name)
		if err == nil {
			added := make([]string, 0)
			removed := make([]string, 0)
			till := since
			for _, skey := range item.Keys {
				if skey.ChangeNumber <= since {
					continue
				}
				if skey.Removed && since < 0 {
					continue
				}
				if skey.Removed {
					removed = append(removed, skey.Name)
				} else {
					added = append(added, skey.Name)
				}
				if skey.ChangeNumber > till {
					till = skey.ChangeNumber
				}
			}
			till = s.tillCap.apply(name, till, since)
			s.publication.RUnlock()
			return &dtos.SegmentChangesDTO{Name: name, Since: since, Till: till, Added: added, Removed: removed}, nil
		}
		if errors.Is(err, persistent.ErrorBucketNotFound) || errors.Is(err, persistent.ErrorKeyNotFound) {
			s.publication.RUnlock()
			return nil, ErrSegmentNotFound
		}
		if !errors.Is(err, persistent.ErrSegmentUnreadable) {
			s.publication.RUnlock()
			return nil, fmt.Errorf("unexpected error when fetching segment '%s': %w", name, err)
		}
		s.publication.RUnlock()
		wrapped := fmt.Errorf("unexpected error when fetching segment '%s': %w", name, err)
		if s.terminalErrorHandler != nil {
			s.terminalErrorHandler(wrapped)
			return nil, wrapped
		}

		s.redisMirrorOrder.Lock()
		s.publication.Lock()
		state = s.rebuildState(name)
		if state.Pending || (state.Floor.Present && since < state.Floor.Value) {
			s.publication.Unlock()
			s.redisMirrorOrder.Unlock()
			return s.fetchUpstream(name, since)
		}
		_, err = s.db.Fetch(name)
		if err == nil {
			s.publication.Unlock()
			s.redisMirrorOrder.Unlock()
			continue
		}
		if !errors.Is(err, persistent.ErrSegmentUnreadable) {
			s.publication.Unlock()
			s.redisMirrorOrder.Unlock()
			if errors.Is(err, persistent.ErrorBucketNotFound) || errors.Is(err, persistent.ErrorKeyNotFound) {
				return nil, ErrSegmentNotFound
			}
			return nil, fmt.Errorf("unexpected error when revalidating segment '%s': %w", name, err)
		}
		ensureErr := s.ensureRebuild(name)
		s.publication.Unlock()
		s.redisMirrorOrder.Unlock()
		if ensureErr != nil {
			return nil, fmt.Errorf("preparing online rebuild for segment %s after marker error %v: %w", name, ensureErr, wrapped)
		}
		return s.fetchUpstream(name, since)
	}
}

// SegmentsFor returns the list of segments a key belongs to
func (s *ProxySegmentStorageImpl) SegmentsFor(key string) ([]string, error) {
	return s.mysegments.SegmentsForUser(key), nil
}

// SegmentKeysCount returns 0
func (s *ProxySegmentStorageImpl) SegmentKeysCount() int64 {
	return int64(s.mysegments.KeyCount())
}

// ChangeNumber storage
func (s *ProxySegmentStorageImpl) ChangeNumber(segment string) (int64, error) {
	return s.db.ChangeNumber(segment), nil
}

// SetChangeNumber method
func (s *ProxySegmentStorageImpl) SetChangeNumber(segment string, changeNumber int64) error {
	s.db.SetChangeNumber(segment, changeNumber)
	return nil
}

// Keys method
func (s *ProxySegmentStorageImpl) Keys(segmentName string) *set.ThreadUnsafeSet {
	toReturn := set.NewSet()
	changes, err := s.db.Fetch(segmentName)
	if err != nil {
		if errors.Is(err, persistent.ErrorBucketNotFound) || errors.Is(err, persistent.ErrorKeyNotFound) {
			s.logger.Error(fmt.Sprintf("segment %s not found. failed to fetch keys.", segmentName))
		} else {
			s.logger.Error(fmt.Sprintf("unexpected error when fetching segment keys for '%s': %s", segmentName, err.Error()))
		}
		return toReturn
	}

	for _, key := range changes.Keys {
		toReturn.Add(key)
	}
	return toReturn
}

// SegmentContainsKey method
func (s *ProxySegmentStorageImpl) SegmentContainsKey(segmentName string, key string) (bool, error) {
	return false, nil
}

// Update method
func (s *ProxySegmentStorageImpl) Update(name string, toAdd *set.ThreadUnsafeSet, toRemove *set.ThreadUnsafeSet, changeNumber int64) error {
	if err := validateSegmentUpdateKeys(name, toAdd, toRemove); err != nil {
		return err
	}
	if s.terminalErrorHandler != nil {
		if _, err := s.db.Fetch(name); errors.Is(err, persistent.ErrSegmentUnreadable) {
			wrapped := fmt.Errorf("errors updating db: %w", err)
			s.terminalErrorHandler(wrapped)
			return wrapped
		}
	}
	s.redisMirrorOrder.Lock()
	s.publication.Lock()
	outcome := s.updateLocked(name, toAdd, toRemove, changeNumber)
	s.publication.Unlock()
	if outcome.enqueue && outcome.redis != nil {
		(*outcome.redis).PutSegment(name, outcome.added, outcome.removed, changeNumber)
	}
	s.redisMirrorOrder.Unlock()
	if outcome.resync && outcome.redis != nil {
		requestResync(*outcome.redis)
	}
	return outcome.err
}

type segmentUpdateOutcome struct {
	err     error
	redis   *redisstate.SegmentWriter
	enqueue bool
	resync  bool
	added   []string
	removed []string
}

func (s *ProxySegmentStorageImpl) updateLocked(name string, toAdd, toRemove *set.ThreadUnsafeSet, changeNumber int64) segmentUpdateOutcome {
	state := s.rebuildState(name)
	if state.Pending {
		return s.updateRebuild(name, toAdd, toRemove, changeNumber, state.Marker.Generation)
	}
	if current := s.db.ChangeNumber(name); changeNumber < current {
		s.logger.Debug(fmt.Sprintf("ignoring segment %s update with change number %d, the stored change number is %d", name, changeNumber, current))
		return segmentUpdateOutcome{}
	}
	if state.Floor.Present && state.Floor.Origin == persistent.SegmentFloorOriginRebuild && changeNumber == state.Floor.Value {
		digest := persistent.SegmentRebuildDigest(name, stringsFrom(toAdd), stringsFrom(toRemove))
		if digest != state.Floor.RebuildDigest {
			if err := s.ensureRebuild(name); err != nil {
				return segmentUpdateOutcome{err: fmt.Errorf("opening rebuild for changed segment %s floor payload: %w", name, err)}
			}
			return segmentUpdateOutcome{err: fmt.Errorf("segment %s update at retained floor %d does not match the authenticated rebuild", name, changeNumber)}
		}
		return segmentUpdateOutcome{}
	}
	errDB := s.db.Update(name, toAdd, toRemove, changeNumber)
	redis := s.redis.Load()
	if errors.Is(errDB, persistent.ErrSegmentUnreadable) {
		s.notifyPendingRebuilds()
		return segmentUpdateOutcome{err: fmt.Errorf("errors updating db: %w", errDB), redis: redis, resync: true}
	}
	errCache := s.mysegments.Update(name, toAdd, toRemove)
	if errDB != nil {
		s.logger.Error(fmt.Sprintf("error persisting segment %s at change number %d%s: %v", name, changeNumber, queuedNote(redis != nil), errDB))
	}
	var err error
	if errCache == nil && errDB == nil {
		s.nameCountCache.Update(name, toAdd.Size(), toRemove.Size())
	} else {
		err = combineSegmentUpdateErrors(errCache, errDB)
	}
	return segmentUpdateOutcome{err: err, redis: redis, enqueue: true, added: stringsFrom(toAdd), removed: stringsFrom(toRemove)}
}

func validateSegmentUpdateKeys(name string, toAdd, toRemove *set.ThreadUnsafeSet) error {
	for _, keys := range []*set.ThreadUnsafeSet{toAdd, toRemove} {
		if keys == nil {
			continue
		}
		for _, key := range keys.List() {
			if _, ok := key.(string); !ok {
				return fmt.Errorf("segment %s update contains a non-string key", name)
			}
		}
	}
	return nil
}

func combineSegmentUpdateErrors(errCache, errDB error) error {
	switch {
	case errCache != nil && errDB != nil:
		return fmt.Errorf("errors updating cache: %w || errors updating db: %w", errCache, errDB)
	case errCache != nil:
		return fmt.Errorf("errors updating cache: %w || errors updating db: nil", errCache)
	case errDB != nil:
		return fmt.Errorf("errors updating cache: nil || errors updating db: %w", errDB)
	default:
		return nil
	}
}

func (s *ProxySegmentStorageImpl) updateRebuild(name string, toAdd, toRemove *set.ThreadUnsafeSet, changeNumber, generation int64) segmentUpdateOutcome {
	digest := persistent.SegmentRebuildDigest(name, stringsFrom(toAdd), stringsFrom(toRemove))
	s.rebuildMu.RLock()
	registration, ok := s.rebuilds[name]
	s.rebuildMu.RUnlock()
	if !ok || registration.generation != generation || registration.till != changeNumber || registration.digest != digest {
		return segmentUpdateOutcome{err: fmt.Errorf("segment %s update does not match the registered rebuild generation %d, till %d and payload", name, generation, changeNumber)}
	}
	effectiveRemove := set.NewSet()
	for _, key := range toRemove.List() {
		effectiveRemove.Add(key)
	}
	if !registration.staleComputed {
		rebuiltActive := make(map[string]struct{}, toAdd.Size())
		for _, key := range stringsFrom(toAdd) {
			rebuiltActive[key] = struct{}{}
		}
		for _, key := range stringsFrom(toRemove) {
			delete(rebuiltActive, key)
		}
		for _, key := range s.mysegments.KeysForSegment(name) {
			if _, ok := rebuiltActive[key]; !ok {
				registration.stale = append(registration.stale, key)
			}
		}
		sort.Strings(registration.stale)
		registration.staleComputed = true
		s.rebuildMu.Lock()
		s.rebuilds[name] = registration
		s.rebuildMu.Unlock()
	}
	for _, key := range registration.stale {
		effectiveRemove.Add(key)
	}
	collection, ok := s.db.(segmentRebuildPublicationCollection)
	if !ok {
		return segmentUpdateOutcome{err: fmt.Errorf("segment %s storage does not support rebuild publication", name)}
	}
	if err := collection.UpdateSegmentRebuild(name, toAdd, effectiveRemove, changeNumber); err != nil {
		return segmentUpdateOutcome{err: fmt.Errorf("publishing rebuilt segment %s to Bolt: %w", name, err)}
	}
	item, err := s.db.Fetch(name)
	if err != nil {
		return segmentUpdateOutcome{err: fmt.Errorf("reading rebuilt segment %s for stale-key publication: %w", name, err)}
	}
	item.RebuildDigest = registration.digest
	if err := collection.Restore(*item); err != nil {
		return segmentUpdateOutcome{err: fmt.Errorf("publishing rebuilt segment %s identity and stale keys to Bolt: %w", name, err)}
	}
	outcome := segmentUpdateOutcome{redis: s.redis.Load(), enqueue: true, added: stringsFrom(toAdd), removed: stringsFrom(effectiveRemove)}
	if err := s.mysegments.Update(name, toAdd, effectiveRemove); err != nil {
		outcome.err = fmt.Errorf("publishing rebuilt segment %s to membership cache: %w", name, err)
		return outcome
	}
	if err := collection.ClearSegmentRebuild(name, generation); err != nil {
		outcome.err = fmt.Errorf("clearing rebuilt segment %s marker after publication: %w", name, err)
		return outcome
	}
	s.nameCountCache.Update(name, toAdd.Size(), effectiveRemove.Size())
	s.rebuildMu.Lock()
	if s.staleKeys == nil {
		s.staleKeys = make(map[string]segmentRebuildStaleKeys)
	}
	s.staleKeys[name] = segmentRebuildStaleKeys{generation: generation, keys: append([]string(nil), registration.stale...)}
	delete(s.rebuilds, name)
	s.rebuildMu.Unlock()
	s.notifyPendingRebuilds()
	return outcome
}

// CountRemovedKeys method
// It has no production caller since the admin dashboard ActiveKeys count excludes tombstones (removed keys).
// It is kept for the storage interface and tests; remove it with the Bolt replacement.
func (s *ProxySegmentStorageImpl) CountRemovedKeys(segmentName string) int {
	segment, err := s.db.Fetch(segmentName)
	if err != nil {
		return 0
	}

	changeNumber := int64(0)
	removedKeys := 0
	for _, k := range segment.Keys {
		if k.ChangeNumber > changeNumber {
			changeNumber = k.ChangeNumber
		}

		if k.Removed {
			removedKeys++
		}
	}

	return removedKeys
}

// NamesAndCount returns a map of segment names to key count
func (s *ProxySegmentStorageImpl) NamesAndCount() map[string]int {
	return s.nameCountCache.NamesAndCount()
}

func populateCachesFromDisk(
	dst optimized.MySegmentsCache,
	names *observability.ActiveSegmentTracker,
	src *persistent.SegmentChangesCollectionImpl,
	logger logging.LoggerInterface,
) {
	all, err := src.FetchAll()
	if err != nil {
		if err.Error() == persistent.ErrorBucketNotFound.Error() {
			logger.Warning("Segment cache could not be restored from disk; proceeding with an empty cache: ", err)
		} else {
			logger.Error("Segment cache could not be restored from disk; proceeding with an empty cache: ", err)
		}

		return
	}

	for idx := range all {
		s := set.NewSet()
		count := 0
		for _, k := range all[idx].Keys {
			if !k.Removed {
				s.Add(k.Name)
				count++
			}
		}
		dst.Update(all[idx].Name, s, set.NewSet())
		names.Update(all[idx].Name, count, 0)
	}
}

// stringsFrom returns the string members of the set, skipping any non-string member
func stringsFrom(s *set.ThreadUnsafeSet) []string {
	if s == nil {
		return nil
	}
	out := make([]string, 0, s.Size())
	s.Each(func(item interface{}) bool {
		if str, ok := item.(string); ok {
			out = append(out, str)
		}
		return true
	})
	return out
}

var _ storage.SegmentStorage = (*ProxySegmentStorageImpl)(nil)
var _ observability.ObservableSegmentStorage = (*ProxySegmentStorageImpl)(nil)
