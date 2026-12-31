package storage

import (
	"errors"
	"fmt"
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

// ProxySegmentStorage defines the set of methods that are required for the proxy server
// to respond to resquests from sdk clients
type ProxySegmentStorage interface {
	ChangesSince(name string, since int64) (*dtos.SegmentChangesDTO, error)
	SegmentsFor(key string) ([]string, error)
	CountRemovedKeys(segmentName string) int
}

type undecodableRecordsCache struct {
	sync.Mutex
	revision uint64
	skipped  int
	valid    bool
}

// ProxySegmentStorageImpl implements the ProxySegmentStorage interface
type ProxySegmentStorageImpl struct {
	logger         logging.LoggerInterface
	nameCountCache *observability.ActiveSegmentTracker
	db             persistent.SegmentChangesCollection
	mysegments     optimized.MySegmentsCache
	redis          atomic.Pointer[redisstate.SegmentWriter] // nil when the Redis state is disabled or not attached yet
	tillCap        tillCaps
	restoreCount   int
	restoreSkips   int
	// undecodableRevision changes after every persistent update, invalidating undecodableCache.
	undecodableRevision atomic.Uint64
	undecodableCache    undecodableRecordsCache
	// unknownCN holds the preloaded segments without keys. Bolt keeps change numbers on keys only, so theirs is unknown
	// until one is stored again. Only the SyncStorage view reports it.
	unknownCN sync.Map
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

// NewProxySegmentStorage for proxy
func NewProxySegmentStorage(db persistent.DBWrapper, logger logging.LoggerInterface, restoreFromBackup bool) *ProxySegmentStorageImpl {
	cache := optimized.NewMySegmentsCache()
	disk := persistent.NewSegmentChangesCollection(db, logger)
	nameCountCache := observability.NewActiveSegmentTracker(100) // just a guess, we don't know the size yet
	toReturn := &ProxySegmentStorageImpl{
		db:             disk,
		mysegments:     cache,
		logger:         logger,
		nameCountCache: nameCountCache,
	}
	if restoreFromBackup {
		toReturn.restoreCount, toReturn.restoreSkips = populateCachesFromDisk(cache, nameCountCache, &toReturn.unknownCN, disk, logger)
	}
	return toReturn
}

// ChangesSince returns the `segmentChanges` like payload to from a certain CN to the last snapshot
// This method has one drawback. ALL the historically removed keys are always returned as part of the `removed` array,
// regardless whether the `since` parameter is old enough to require such removal or not.
// We should eventually see if it's worth taking an approach similar to the one in feature flags or not
func (s *ProxySegmentStorageImpl) ChangesSince(name string, since int64) (*dtos.SegmentChangesDTO, error) {
	item, err := s.db.Fetch(name)
	if err != nil {
		if errors.Is(err, persistent.ErrorBucketNotFound) || errors.Is(err, persistent.ErrorKeyNotFound) {
			return nil, ErrSegmentNotFound
		}
		return nil, fmt.Errorf("unexpected error when fetching segment '%s': %w", name, err)
	}

	added := make([]string, 0)
	removed := make([]string, 0)
	till := since

	// Horrible loop borrowed from sdk-api
	for _, skey := range item.Keys {

		if skey.ChangeNumber <= since { // if the key was updated in a previous/current CN, we don't need to return it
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

	return &dtos.SegmentChangesDTO{Name: name, Since: since, Till: till, Added: added, Removed: removed}, nil
}

// SegmentsFor returns the list of segments a key belongs to
func (s *ProxySegmentStorageImpl) SegmentsFor(key string) ([]string, error) {
	return s.mysegments.SegmentsForUser(key), nil
}

// SegmentKeysCount returns 0
func (s *ProxySegmentStorageImpl) SegmentKeysCount() int64 {
	return int64(s.mysegments.KeyCount())
}

// hasKeysAbove reports whether the segment stores a key, removed or not, with a change number above cn.
func (s *ProxySegmentStorageImpl) hasKeysAbove(name string, cn int64) (bool, error) {
	item, err := s.db.Fetch(name)
	if err != nil {
		if errors.Is(err, persistent.ErrorBucketNotFound) || errors.Is(err, persistent.ErrorKeyNotFound) {
			return false, nil
		}
		return false, err
	}
	for _, skey := range item.Keys {
		if skey.ChangeNumber > cn {
			return true, nil
		}
	}
	return false, nil
}

// ChangeNumber storage
func (s *ProxySegmentStorageImpl) ChangeNumber(segment string) (int64, error) {
	return s.db.ChangeNumber(segment), nil
}

// SetChangeNumber method
func (s *ProxySegmentStorageImpl) SetChangeNumber(segment string, changeNumber int64) error {
	s.db.SetChangeNumber(segment, changeNumber)
	s.unknownCN.Delete(segment)
	return nil
}

// SyncStorage returns the view of this storage that the segment sync must use. Its ChangeNumber returns -1 for a
// preloaded segment without keys, so the sync fetches it from the start: the updater drops an empty delta for any other
// since and would never advance.
func (s *ProxySegmentStorageImpl) SyncStorage() storage.SegmentStorage {
	return segmentSyncStorage{s}
}

type segmentSyncStorage struct{ *ProxySegmentStorageImpl }

func (s segmentSyncStorage) ChangeNumber(segment string) (int64, error) {
	if _, unknown := s.unknownCN.Load(segment); unknown {
		return -1, nil
	}
	return s.ProxySegmentStorageImpl.ChangeNumber(segment)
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
	// A change number below the stored one for this segment is ignored: an older fetch that finishes last must not
	// replace newer state. An equal change number is applied.
	current := s.db.ChangeNumber(name)
	if changeNumber < current {
		s.logger.Debug(fmt.Sprintf("ignoring segment %s update with change number %d, the stored change number is %d", name, changeNumber, current))
		return nil
	}
	// A stored change number of -1 means the segment was reset after an unreadable record, so this update is the full
	// snapshot and replaces the cached memberships instead of applying a delta on top of stale ones.
	replace := current == -1
	var errCache error
	if replace {
		errCache = s.mysegments.Replace(name, toAdd)
	} else {
		errCache = s.mysegments.Update(name, toAdd, toRemove)
	}
	errDB := s.db.Update(name, toAdd, toRemove, changeNumber)
	s.undecodableRevision.Add(1)
	if errDB == nil {
		s.unknownCN.Delete(name)
	}
	// Equal change numbers: if two separate calls carry the same cn for one segment (not reachable in practice,
	// the fetcher advances cn on every change), Bolt and mySegments keep the last arrival while Redis keeps the
	// state it already holds.
	// A Bolt failure does not block the Redis enqueue: Bolt is planned for removal, after which Redis is the durable
	// copy. Until then Redis can hold data Bolt lacks, and a resync from Bolt would tombstone it; the takeover rule
	// that skips stored entities whose change number is above the source cursor (FME-22637) covers that. Planned
	// follow-up: resync from the in-memory snapshot instead of Bolt. A cache failure alone does not stop the mirror.
	redis := s.redis.Load()
	if redis != nil {
		(*redis).PutSegment(name, stringsFrom(toAdd), stringsFrom(toRemove), changeNumber)
	}
	if errDB != nil {
		// The commons updater discards the returned error, so log it once.
		if !errors.Is(errDB, persistent.ErrSegmentUnreadable) {
			// the persistent layer already logged an unreadable record
			s.logger.Error(fmt.Sprintf("error persisting segment %s at change number %d%s: %v", name, changeNumber, queuedNote(redis != nil), errDB))
		} else if redis != nil {
			// Only the unreadable-record case asks for a resync: Bolt dropped the record with its cursor, so the
			// segment check must repair what the delta cannot. Other Bolt failures request none, because a
			// Bolt-based resync could rewrite the enqueued segment from older Bolt state until the in-memory resync lands.
			// Accepted residual risk until FME-22637: this resync is a full one, so it can tombstone a flag or
			// rule-based segment that reached Redis while its Bolt write failed.
			requestResync(*redis)
		}
	}
	if errCache == nil && errDB == nil {
		if replace {
			s.nameCountCache.Update(name, toAdd.Size(), s.nameCountCache.NamesAndCount()[name])
		} else {
			s.nameCountCache.Update(name, toAdd.Size(), toRemove.Size())
		}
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

// RestoreStats returns the successful and undecodable records seen by the one preload pass. Both are RestoreUnreadable
// when the segment collection could not be read at all.
func (s *ProxySegmentStorageImpl) RestoreStats() (count, skipped int) {
	return s.restoreCount, s.restoreSkips
}

// UndecodableRecords returns how many stored segments do not decode. Successful scans are reused until a segment
// update; read errors are not cached. The cache lock is never held while Bolt reads or writes.
func (s *ProxySegmentStorageImpl) UndecodableRecords() (int, error) {
	revision := s.undecodableRevision.Load()
	s.undecodableCache.Lock()
	if s.undecodableCache.valid && s.undecodableCache.revision == revision {
		skipped := s.undecodableCache.skipped
		s.undecodableCache.Unlock()
		return skipped, nil
	}
	s.undecodableCache.Unlock()

	_, skipped, err := s.db.FetchAllWithStats()
	if errors.Is(err, persistent.ErrorBucketNotFound) {
		skipped, err = 0, nil
	}
	if err == nil {
		s.undecodableCache.Lock()
		if s.undecodableRevision.Load() == revision {
			s.undecodableCache.revision = revision
			s.undecodableCache.skipped = skipped
			s.undecodableCache.valid = true
		}
		s.undecodableCache.Unlock()
	}
	return skipped, err
}

func populateCachesFromDisk(
	dst optimized.MySegmentsCache,
	names *observability.ActiveSegmentTracker,
	unknownCN *sync.Map,
	src *persistent.SegmentChangesCollectionImpl,
	logger logging.LoggerInterface,
) (int, int) {
	all, skipped, err := src.FetchAllWithStats()
	if err != nil {
		if err.Error() == persistent.ErrorBucketNotFound.Error() {
			logger.Warning("Segment cache could not be restored from disk; proceeding with an empty cache: ", err)
			return 0, 0
		}
		logger.Error("Segment cache could not be restored from disk; proceeding with an empty cache: ", err)
		return RestoreUnreadable, RestoreUnreadable
	}

	for idx := range all {
		if len(all[idx].Keys) == 0 {
			unknownCN.Store(all[idx].Name, struct{}{})
		}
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
	return len(all), skipped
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
