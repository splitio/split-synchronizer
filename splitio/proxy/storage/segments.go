package storage

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"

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

// ErrSegmentUnavailable marks pending or otherwise unsafe segment/membership data. Controllers map it to 503.
var ErrSegmentUnavailable = errors.New("segment data is unavailable pending recovery")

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
	writeMtx             sync.Mutex                               // serializes each complete segment update across local state and Redis enqueue
	tillCap              tillCaps
	integrityMtx         sync.RWMutex
	pending              map[string]bool
	floors               map[string]int64
	initializationFailed bool
	generation           uint64
}

// CapServedTill holds the till served by ChangesSince for the segment at its committed cursor cn until lifted.
func (s *ProxySegmentStorageImpl) CapServedTill(name string, cn int64) {
	s.tillCap.set(name, cn)
	s.integrityMtx.Lock()
	s.advanceGenerationLocked()
	s.integrityMtx.Unlock()
}

// LiftServedTillCaps lifts every till cap only after all persisted caps are cleared. A failure retains both the
// durable and in-memory guards so a later certified sync can retry without exporting or serving above-cursor data.
func (s *ProxySegmentStorageImpl) LiftServedTillCaps() error {
	if disk, ok := s.db.(*persistent.SegmentChangesCollectionImpl); ok {
		if err := disk.ClearServedTillCaps(); err != nil {
			s.logger.Error("error clearing persisted segment restore caps: ", err)
			return err
		}
	}
	hadCaps := s.tillCap.any()
	s.tillCap.lift()
	if hadCaps {
		s.integrityMtx.Lock()
		s.advanceGenerationLocked()
		s.integrityMtx.Unlock()
	}
	return nil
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

// NewProxySegmentStorage for proxy
func NewProxySegmentStorage(db persistent.DBWrapper, logger logging.LoggerInterface, restoreFromBackup bool) *ProxySegmentStorageImpl {
	cache := optimized.NewMySegmentsCache()
	disk := persistent.NewSegmentChangesCollection(db, logger)
	nameCountCache := observability.NewActiveSegmentTracker(100) // just a guess, we don't know the size yet
	if restoreFromBackup {
		populateCachesFromDisk(cache, nameCountCache, disk, logger)
	}
	result := &ProxySegmentStorageImpl{
		db:                   disk,
		mysegments:           cache,
		logger:               logger,
		nameCountCache:       nameCountCache,
		pending:              map[string]bool{},
		floors:               map[string]int64{},
		initializationFailed: disk.InitializationError() != nil,
		generation:           1,
	}
	for name, state := range disk.RecoveryStates() {
		if state.Pending {
			result.pending[name] = true
		}
		if state.HasFloor {
			result.floors[name] = state.Floor
		}
	}
	if restoreFromBackup {
		for name, cn := range disk.ServedTillCaps() {
			result.tillCap.set(name, cn)
		}
	}
	return result
}

// IntegritySnapshot returns the cache generation and whether any segment is pending, read as one coherent value.
func (s *ProxySegmentStorageImpl) IntegritySnapshot() (uint64, bool) {
	s.integrityMtx.RLock()
	defer s.integrityMtx.RUnlock()
	return s.generation, s.initializationFailed || len(s.pending) != 0
}

// SegmentIntegrity returns one request's checked generation, pending state and retained rebuild floor.
func (s *ProxySegmentStorageImpl) SegmentIntegrity(name string) (uint64, bool, int64, bool) {
	s.integrityMtx.RLock()
	defer s.integrityMtx.RUnlock()
	floor, hasFloor := s.floors[name]
	return s.generation, s.initializationFailed || s.pending[name], floor, hasFloor
}

func (s *ProxySegmentStorageImpl) IntegrityGeneration() uint64 {
	s.integrityMtx.RLock()
	defer s.integrityMtx.RUnlock()
	return s.generation
}

func (s *ProxySegmentStorageImpl) HasPending() bool {
	_, pending := s.IntegritySnapshot()
	return pending
}

func (s *ProxySegmentStorageImpl) PendingSegments() []string {
	s.integrityMtx.RLock()
	defer s.integrityMtx.RUnlock()
	out := make([]string, 0, len(s.pending))
	for name := range s.pending {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// UnsafeSnapshot reports in-memory guards independently of Bolt, including failed durable clears.
func (s *ProxySegmentStorageImpl) UnsafeSnapshot() bool {
	s.integrityMtx.RLock()
	unsafe := s.initializationFailed || len(s.pending) != 0 || len(s.floors) != 0
	s.integrityMtx.RUnlock()
	return unsafe || s.tillCap.any()
}

func (s *ProxySegmentStorageImpl) HasServedTillCaps() bool { return s.tillCap.any() }

func (s *ProxySegmentStorageImpl) advanceGenerationLocked() {
	s.generation++
}

func (s *ProxySegmentStorageImpl) markPending(name string) {
	s.integrityMtx.Lock()
	if s.pending == nil {
		s.pending = map[string]bool{}
	}
	if !s.pending[name] {
		s.pending[name] = true
		s.advanceGenerationLocked()
	}
	s.integrityMtx.Unlock()
}

// MarkPending durably records a skipped segment and closes its serving/cache generation before returning.
func (s *ProxySegmentStorageImpl) MarkPending(name string) error {
	if disk, ok := s.db.(*persistent.SegmentChangesCollectionImpl); ok {
		if err := disk.MarkPending(name); err != nil {
			s.markPending(name)
			return err
		}
	}
	s.markPending(name)
	return nil
}

// ReplaceRecovered publishes a validated full image before opening its readiness and cache gates. No Redis write is
// performed: a full-only local rebuild must not become incremental Redis truth.
func (s *ProxySegmentStorageImpl) ReplaceRecovered(name string, active map[string]int64, floor int64, expectedGeneration ...uint64) error {
	s.writeMtx.Lock()
	defer s.writeMtx.Unlock()

	if len(expectedGeneration) != 0 {
		generation, pending, _, _ := s.SegmentIntegrity(name)
		if !pending || generation != expectedGeneration[0] {
			return ErrSegmentUnavailable
		}
	}
	disk, ok := s.db.(*persistent.SegmentChangesCollectionImpl)
	if !ok {
		return errors.New("segment recovery requires Bolt storage")
	}
	item := persistent.SegmentChangesItem{Name: name, Keys: make(map[string]persistent.SegmentKey, len(active))}
	activeSet := set.NewSet()
	for key, cn := range active {
		item.Keys[key] = persistent.SegmentKey{Name: key, ChangeNumber: cn}
		activeSet.Add(key)
	}
	if err := disk.ReplaceRecovered(item, floor); err != nil {
		s.markPending(name)
		return err
	}
	replacer, ok := s.mysegments.(interface {
		Replace(string, *set.ThreadUnsafeSet) error
	})
	if !ok {
		s.markPending(name)
		return errors.New("segment membership cache does not support full replacement")
	}
	if err := replacer.Replace(name, activeSet); err != nil {
		s.markPending(name)
		return fmt.Errorf("replacing recovered segment membership: %w", err)
	}
	s.nameCountCache.Update(name, len(active), 0)
	s.tillCap.liftKey(name)
	s.integrityMtx.Lock()
	s.floors[name] = floor
	s.advanceGenerationLocked()
	delete(s.pending, name)
	s.integrityMtx.Unlock()
	return nil
}

// ChangesSince returns the `segmentChanges` like payload to from a certain CN to the last snapshot
// This method has one drawback. ALL the historically removed keys are always returned as part of the `removed` array,
// regardless whether the `since` parameter is old enough to require such removal or not.
// We should eventually see if it's worth taking an approach similar to the one in feature flags or not
func (s *ProxySegmentStorageImpl) ChangesSince(name string, since int64) (*dtos.SegmentChangesDTO, error) {
	_, pending, floor, hasFloor := s.SegmentIntegrity(name)
	if pending {
		return nil, ErrSegmentUnavailable
	}
	if since >= 0 && hasFloor && since < floor {
		return nil, ErrSinceParamTooOld
	}
	item, err := s.db.Fetch(name)
	if err != nil {
		if errors.Is(err, persistent.ErrorBucketNotFound) || errors.Is(err, persistent.ErrorKeyNotFound) {
			return nil, ErrSegmentNotFound
		}
		if errors.Is(err, persistent.ErrSegmentUnreadable) || errors.Is(err, persistent.ErrSegmentPending) {
			s.markPending(name)
			return nil, ErrSegmentUnavailable
		}
		return nil, fmt.Errorf("unexpected error when fetching segment '%s': %w", name, err)
	}

	added := make([]string, 0)
	removed := make([]string, 0)
	till := max(since, item.ChangeNumber)
	capCN, capped := s.tillCap.get(name)

	// Horrible loop borrowed from sdk-api
	for _, skey := range item.Keys {

		if skey.ChangeNumber <= since { // if the key was updated in a previous/current CN, we don't need to return it
			continue
		}
		if capped && skey.ChangeNumber > capCN {
			continue
		}

		if skey.Removed && since < 0 {
			// removed keys should not be returned on initialization payloads
			continue
		}

		// Add the key to the corresponding list
		if skey.Removed {
			removed = append(removed, skey.Name)
		} else {
			added = append(added, skey.Name)
		}

		// Update the till to be returned if necessary
		if skey.ChangeNumber > till {
			till = skey.ChangeNumber
		}
	}

	till = s.tillCap.apply(name, till, since)
	if _, pending, _, _ := s.SegmentIntegrity(name); pending {
		return nil, ErrSegmentUnavailable
	}

	return &dtos.SegmentChangesDTO{Name: name, Since: since, Till: till, Added: added, Removed: removed}, nil
}

// SegmentsFor returns the list of segments a key belongs to
func (s *ProxySegmentStorageImpl) SegmentsFor(key string) ([]string, error) {
	if s.HasPending() {
		return nil, ErrSegmentUnavailable
	}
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
			if errors.Is(err, persistent.ErrSegmentUnreadable) || errors.Is(err, persistent.ErrSegmentPending) {
				s.markPending(segmentName)
			}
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

// Update applies a segment change and logs persistence failures for commons callers that discard the returned error.
func (s *ProxySegmentStorageImpl) Update(name string, toAdd *set.ThreadUnsafeSet, toRemove *set.ThreadUnsafeSet, changeNumber int64) error {
	return s.update(name, toAdd, toRemove, changeNumber, true)
}

// UpdateWithoutLogging applies a segment change for a caller that propagates and logs the returned error itself.
func (s *ProxySegmentStorageImpl) UpdateWithoutLogging(name string, toAdd *set.ThreadUnsafeSet, toRemove *set.ThreadUnsafeSet, changeNumber int64) error {
	return s.update(name, toAdd, toRemove, changeNumber, false)
}

func (s *ProxySegmentStorageImpl) update(name string, toAdd *set.ThreadUnsafeSet, toRemove *set.ThreadUnsafeSet, changeNumber int64, logFailure bool) error {
	s.writeMtx.Lock()
	defer s.writeMtx.Unlock()

	if _, pending, _, _ := s.SegmentIntegrity(name); pending {
		// Ordinary full/delta updater responses are not validated recovery streams. Ignore them without publishing.
		return nil
	}

	// A change number below the stored one for this segment is ignored: an older fetch that finishes last must not
	// replace newer state. An equal change number is applied.
	if current := s.db.ChangeNumber(name); changeNumber < current {
		s.logger.Debug(fmt.Sprintf("ignoring segment %s update with change number %d, the stored change number is %d", name, changeNumber, current))
		return nil
	}
	errCache := s.mysegments.Update(name, toAdd, toRemove)
	errDB := s.db.Update(name, toAdd, toRemove, changeNumber)
	// Equal change numbers: if two separate calls carry the same cn for one segment (not reachable in practice,
	// the fetcher advances cn on every change), Bolt and mySegments keep the last arrival while Redis keeps the
	// state it already holds.
	// A Bolt failure does not block the Redis enqueue: Bolt is planned for removal, after which Redis is the durable
	// copy. Until then Redis can hold data Bolt lacks, and a resync from Bolt would tombstone it; the takeover rule
	// that skips stored entities whose change number is above the source cursor (FME-22637) covers that. Planned
	// follow-up: resync from the in-memory snapshot instead of Bolt. A cache failure alone does not stop the mirror.
	redis := s.redis.Load()
	if errDB != nil && errors.Is(errDB, persistent.ErrSegmentUnreadable) {
		if s.pending == nil {
			// A manually assembled zero-value storage predates integrity tracking and has no pending gate. Preserve
			// its legacy writer fallback; constructor-built production storage always takes the fail-closed path below.
			if redis != nil {
				(*redis).PutSegment(name, stringsFrom(toAdd), stringsFrom(toRemove), changeNumber)
				requestResync(*redis)
			}
			return errDB
		}
		s.markPending(name)
		if logFailure {
			s.logger.Error(fmt.Sprintf("error persisting segment %s at change number %d; recovery is pending and no Redis delta was queued: %v", name, changeNumber, errDB))
		}
		return errDB
	}
	_, _, _, hasFloor := s.SegmentIntegrity(name)
	if redis != nil && !hasFloor {
		(*redis).PutSegment(name, stringsFrom(toAdd), stringsFrom(toRemove), changeNumber)
	}
	if errDB != nil && logFailure {
		s.logger.Error(fmt.Sprintf("error persisting segment %s at change number %d%s: %v", name, changeNumber, queuedNote(redis != nil && !hasFloor), errDB))
	}
	if errCache == nil && errDB == nil {
		s.nameCountCache.Update(name, toAdd.Size(), toRemove.Size())
		return nil
	}

	var cacheErrMsg, dbErrMsg string
	if errCache != nil {
		cacheErrMsg = errCache.Error()
	} else {
		cacheErrMsg = "nil"
	}
	if errDB != nil {
		dbErrMsg = errDB.Error()
	} else {
		dbErrMsg = "nil"
	}
	return fmt.Errorf("errors updating cache: %s || errors updating db: %s", cacheErrMsg, dbErrMsg)
}

// CountRemovedKeys method
// It has no production caller since the admin dashboard ActiveKeys count excludes tombstones (removed keys).
// It is kept for the storage interface and tests; remove it with the Bolt replacement.
func (s *ProxySegmentStorageImpl) CountRemovedKeys(segmentName string) int {
	segment, err := s.db.Fetch(segmentName)
	if err != nil {
		if errors.Is(err, persistent.ErrSegmentUnreadable) || errors.Is(err, persistent.ErrSegmentPending) {
			s.markPending(segmentName)
		}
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
