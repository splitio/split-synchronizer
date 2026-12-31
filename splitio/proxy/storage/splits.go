package storage

import (
	"errors"
	"fmt"
	"math"
	"sync"

	"github.com/splitio/split-synchronizer/v5/splitio/provisional/observability"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/optimized"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/engine/grammar/constants"
	"github.com/splitio/go-split-commons/v10/flagsets"
	"github.com/splitio/go-split-commons/v10/storage"
	"github.com/splitio/go-split-commons/v10/storage/inmemory/mutexmap"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
)

// ErrSinceParamTooOld is returned when a summary is not cached for a requested change number
var ErrSinceParamTooOld = errors.New("summary for requested change number not cached")

// ProxySplitStorage defines the interface of a storage that can be used for serving splitChanges payloads
// for different requested `since` parameters
type ProxySplitStorage interface {
	ChangesSince(since int64, flagSets []string) (*dtos.SplitChangesDTO, error)
}

// ProxySplitStorageImpl implements the ProxySplitStorage interface and the SplitProducer interface
type ProxySplitStorageImpl struct {
	snapshot      mutexmap.MMSplitStorage
	db            *persistent.SplitChangesCollection
	flagSets      flagsets.FlagSetFilter
	historic      optimized.HistoricChanges
	logger        logging.LoggerInterface
	oldestKnownCN int64
	mtx           sync.Mutex
	redis         redisstate.FlagWriter // nil when the Redis state is disabled
	tillCap       tillCaps
	restoreCount  int
	restoreSkips  int
}

// CapServedTill caps the till served by incremental ChangesSince at cn, keeping the cap until LiftServedTillCap is called.
func (p *ProxySplitStorageImpl) CapServedTill(cn int64) {
	p.tillCap.set("", cn)
}

// LiftServedTillCap removes the till cap set by CapServedTill, so incremental ChangesSince serves the real till again.
func (p *ProxySplitStorageImpl) LiftServedTillCap() {
	p.tillCap.lift()
}

// NewProxySplitStorage instantiates a new proxy storage that wraps an in-memory snapshot of the last known,
// flag configuration, a changes summaries containing recipes to update SDKs with different CNs, and a persistent storage
// for snapshot purposes
func NewProxySplitStorage(db persistent.DBWrapper, logger logging.LoggerInterface, flagSets flagsets.FlagSetFilter, restoreBackup bool) *ProxySplitStorageImpl {
	disk := persistent.NewSplitChangesCollection(db, logger)
	snapshot := mutexmap.NewMMSplitStorage(flagSets)
	historic := optimized.NewHistoricSplitChanges(1000)

	var initialCN int64 = -1
	restoreCount, restoreSkips := 0, 0
	if restoreBackup {
		initialCN, restoreCount, restoreSkips = snapshotFromDisk(snapshot, historic, disk, logger)
	}
	return &ProxySplitStorageImpl{
		snapshot:      *snapshot,
		db:            disk,
		flagSets:      flagSets,
		historic:      historic,
		logger:        logger,
		oldestKnownCN: initialCN,
		restoreCount:  restoreCount,
		restoreSkips:  restoreSkips,
	}
}

// RestoreUnreadable is the restore count reported when a collection could not be read at all. It is not a count: a
// consumer that sums restore counts or tests for zero must handle it first. Zero means readable and empty.
const RestoreUnreadable = -1

// RestoreCount returns active flags accepted during preload, or RestoreUnreadable when their collection was unreadable.
func (p *ProxySplitStorageImpl) RestoreCount() int { return p.restoreCount }

// RestoreStats returns the active flags accepted during preload and the undecodable records skipped by that pass.
// Both are RestoreUnreadable when the collection could not be read at all.
func (p *ProxySplitStorageImpl) RestoreStats() (count, skipped int) {
	return p.restoreCount, p.restoreSkips
}

// WithRedisWriter sets the writer that mirrors flag changes to Redis (nil disables it) and returns the receiver. It is safe to call while updates are running, the writer may be attached after startup
func (p *ProxySplitStorageImpl) WithRedisWriter(w redisstate.FlagWriter) *ProxySplitStorageImpl {
	p.mtx.Lock()
	p.redis = w
	p.mtx.Unlock()
	return p
}

// ChangesSince builds a SplitChanges payload to from `since` to the latest known CN
func (p *ProxySplitStorageImpl) ChangesSince(since int64, flagSets []string) (*dtos.SplitChangesDTO, error) {

	// No flagsets and fetching from -1, return the current snapshot
	if since == -1 && len(flagSets) == 0 {
		cn, err := p.snapshot.ChangeNumber()
		if err != nil {
			return nil, fmt.Errorf("error fetching changeNumber from snapshot: %w", err)
		}
		all := p.snapshot.All()
		return &dtos.SplitChangesDTO{Since: since, Till: p.tillCap.apply("", cn, since), Splits: all}, nil
	}

	if p.sinceIsTooOld(since) {
		return nil, ErrSinceParamTooOld
	}

	views := p.historic.GetUpdatedSince(since, flagSets)
	namesToFetch := make([]string, 0, len(views))
	all := make([]dtos.SplitDTO, 0, len(views))
	var till int64 = since
	for idx := range views {
		if t := views[idx].LastUpdated; t > till {
			till = t
		}
		if views[idx].Active {
			namesToFetch = append(namesToFetch, views[idx].Name)
		} else {
			all = append(all, archivedDTOForView(&views[idx]))
		}
	}

	for name, split := range p.snapshot.FetchMany(namesToFetch) {
		if split == nil {
			p.logger.Warning(fmt.Sprintf(
				"possible inconsistency between historic & snapshot storages. Feature `%s` is missing in the latter",
				name,
			))
			continue
		}
		all = append(all, *split)
	}

	till = p.tillCap.apply("", till, since)
	return &dtos.SplitChangesDTO{Since: since, Till: till, Splits: all}, nil
}

// KillLocally marks a feature flag as killed in the current storage
func (p *ProxySplitStorageImpl) KillLocally(splitName string, defaultTreatment string, changeNumber int64) {
	p.snapshot.KillLocally(splitName, defaultTreatment, changeNumber)
}

// Update the storage atomically
// A change number below the stored one is ignored: an older fetch that finishes last must not replace newer state
// (Redis refuses it too). An equal change number is applied. The interface has no error return, so a failed
// local store write is logged and the change is still queued for Redis (see below).
func (p *ProxySplitStorageImpl) Update(toAdd []dtos.SplitDTO, toRemove []dtos.SplitDTO, changeNumber int64) {
	if current, err := p.snapshot.ChangeNumber(); err == nil && changeNumber < current {
		p.logger.Debug(fmt.Sprintf("ignoring feature flag update with change number %d, the stored change number is %d", changeNumber, current))
		return
	}

	p.setStartingPoint(changeNumber) // will be executed only the first time this method is called

	if len(toAdd) == 0 && len(toRemove) == 0 {
		return
	}

	p.mtx.Lock()
	p.snapshot.Update(toAdd, toRemove, changeNumber)
	p.historic.Update(toAdd, toRemove, changeNumber)
	errDB := p.db.UpdateWithError(toAdd, toRemove, changeNumber)
	redis := p.redis
	p.mtx.Unlock()

	// A Bolt failure does not block the Redis enqueue: Redis can hold an entity Bolt lacks. The Redis state source reads
	// the in-memory view (completeSnapshot), not Bolt, so a resync still lists that entity.
	if errDB != nil {
		p.logger.Error(fmt.Sprintf("error persisting feature flags at change number %d%s: %v", changeNumber, queuedNote(redis != nil), errDB))
	}

	// enqueue to the Redis writer outside the lock so the sink never blocks storage readers.
	// The enqueue runs after the lock is released and assumes a single writer: the sync manager calls Update
	// from one goroutine, so enqueues keep the snapshot order. A second concurrent caller would need the
	// enqueue moved under an ordered lock.
	if redis != nil {
		redis.PutFlags(toAdd, toRemove, changeNumber)
	}
}

// completeSnapshot returns every flag the proxy knows, archived included, with a cursor that is never ahead of the data.
// The cursor is read first and the copy is taken under p.mtx, the lock Update holds while it changes the snapshot and the
// historic view, so a concurrent Update can only leave the cursor behind the data. The snapshot wins for names it holds;
// every other historic view (removed, or active but kept out of the snapshot by the flag sets) is listed as archived.
// A fresh store reports cursor 0, as the Bolt source did. No Bolt I/O happens here.
func (p *ProxySplitStorageImpl) completeSnapshot() ([]dtos.SplitDTO, int64) {
	p.mtx.Lock()
	defer p.mtx.Unlock()

	cn, err := p.snapshot.ChangeNumber()
	if err != nil || cn < 0 {
		cn = 0
	}
	active := p.snapshot.All()
	inSnapshot := make(map[string]struct{}, len(active))
	for idx := range active {
		inSnapshot[active[idx].Name] = struct{}{}
	}
	views := p.historic.GetUpdatedSince(math.MinInt64, nil)
	all := make([]dtos.SplitDTO, 0, len(active)+len(views))
	all = append(all, active...)
	for idx := range views {
		if _, ok := inSnapshot[views[idx].Name]; ok {
			continue
		}
		all = append(all, archivedDTOForView(&views[idx]))
	}
	return all, cn
}

// ChangeNumber returns the current change number
func (p *ProxySplitStorageImpl) ChangeNumber() (int64, error) {
	return p.snapshot.ChangeNumber()
}

// SetChangeNumber updates the change number
func (p *ProxySplitStorageImpl) SetChangeNumber(cn int64) error {
	return p.snapshot.SetChangeNumber(cn)
}

// Remove deletes a split by name
func (p *ProxySplitStorageImpl) Remove(name string) {
	p.snapshot.Remove(name)
}

// All call is forwarded to the snapshot
func (p *ProxySplitStorageImpl) All() []dtos.SplitDTO { return p.snapshot.All() }

// FetchMany call is forwarded to the snapshot
func (p *ProxySplitStorageImpl) FetchMany(names []string) map[string]*dtos.SplitDTO {
	return p.snapshot.FetchMany(names)
}

// SegmentNames call is forwarded to the snapshot
func (p *ProxySplitStorageImpl) SegmentNames() *set.ThreadUnsafeSet { return p.snapshot.SegmentNames() }

// LargeSegmentNames call is forwarded to the snapshot
func (p *ProxySplitStorageImpl) LargeSegmentNames() *set.ThreadUnsafeSet {
	return p.snapshot.LargeSegmentNames()
}

// Split call is forwarded to the snapshot
func (p *ProxySplitStorageImpl) Split(name string) *dtos.SplitDTO { return p.snapshot.Split(name) }

// SplitNames call is forwarded to the snapshot
func (p *ProxySplitStorageImpl) SplitNames() []string { return p.snapshot.SplitNames() }

// TrafficTypeExists call is forwarded to the snapshot
func (p *ProxySplitStorageImpl) TrafficTypeExists(tt string) bool {
	return p.snapshot.TrafficTypeExists(tt)
}

// Count returns the number of cached feature flags
func (p *ProxySplitStorageImpl) Count() int {
	return len(p.SplitNames())
}

// GetNamesByFlagSets implements storage.SplitStorage
func (p *ProxySplitStorageImpl) GetNamesByFlagSets(sets []string) map[string][]string {
	return p.snapshot.GetNamesByFlagSets(sets)
}

// GetAllFlagSetNames implements storage.SplitStorage
func (p *ProxySplitStorageImpl) GetAllFlagSetNames() []string {
	return p.snapshot.GetAllFlagSetNames()
}

func (p *ProxySplitStorageImpl) setStartingPoint(cn int64) {
	p.mtx.Lock()
	// will be executed only the first time this method is called or when
	// an older change is registered
	if p.oldestKnownCN == -1 || cn < p.oldestKnownCN {
		p.oldestKnownCN = cn
	}
	p.mtx.Unlock()
}

func (p *ProxySplitStorageImpl) ReplaceAll(splits []dtos.SplitDTO, changeNumber int64) error {
	panic("not implemented")
}

func (p *ProxySplitStorageImpl) RuleBasedSegmentNames() *set.ThreadUnsafeSet {
	return p.snapshot.RuleBasedSegmentNames()
}

func (p *ProxySplitStorageImpl) sinceIsTooOld(since int64) bool {
	if since == -1 {
		return false
	}

	p.mtx.Lock()
	defer p.mtx.Unlock()
	return since < p.oldestKnownCN
}

func snapshotFromDisk(
	dst *mutexmap.MMSplitStorage,
	historic optimized.HistoricChanges,
	src *persistent.SplitChangesCollection,
	logger logging.LoggerInterface,
) (int64, int, int) {
	all, skipped, err := src.FetchAllWithStats()
	if err != nil {
		if err.Error() == persistent.ErrorBucketNotFound.Error() {
			logger.Warning("Feature flags snapshot could not be loaded; proceeding without preloaded feature flags: ", err)
			return -1, 0, 0
		}
		logger.Error("error parsing feature flags from snapshot. No data will be available!: ", err)
		return -1, RestoreUnreadable, RestoreUnreadable
	}

	var filtered []dtos.SplitDTO
	var cn = src.ChangeNumber()
	for idx := range all {

		// Make sure the CN matches is at least large as the payloads' max.
		if thisCN := all[idx].ChangeNumber; thisCN > cn {
			cn = thisCN
		}
		if all[idx].Status == "ACTIVE" {
			filtered = append(filtered, all[idx])
		}
	}

	dst.Update(filtered, nil, cn)
	// Historic keeps every persisted entity, archived included, so the Redis state source can list removals;
	// the snapshot served to SDKs holds only the active ones.
	historic.Update(all, nil, cn)
	src.SetChangeNumber(cn)
	return cn, len(filtered), skipped
}

func archivedDTOForView(view *optimized.FeatureView) dtos.SplitDTO {
	return dtos.SplitDTO{
		ChangeNumber:          view.LastUpdated,
		TrafficTypeName:       view.TrafficTypeName,
		Name:                  view.Name,
		TrafficAllocation:     100,
		TrafficAllocationSeed: 0,
		Seed:                  0,
		Status:                constants.SplitStatusArchived,
		Killed:                false,
		DefaultTreatment:      "off",
		Algo:                  1,
		Conditions:            make([]dtos.ConditionDTO, 0),
		Sets:                  view.FlagSetNames(),
	}
}

var _ ProxySplitStorage = (*ProxySplitStorageImpl)(nil)
var _ storage.SplitStorage = (*ProxySplitStorageImpl)(nil)
var _ observability.ObservableSplitStorage = (*ProxySplitStorageImpl)(nil)

// requestResync asks the Redis writer for a resync when it can run one. It is used only after an unreadable segment
// record, which the sync updater ignores and never fetches again.
func requestResync(w any) {
	if r, ok := w.(redisstate.ResyncRequester); ok {
		r.RequestResync()
	}
}

// queuedNote words the Bolt failure log: it claims the Redis enqueue only when a writer is attached
func queuedNote(attached bool) string {
	if attached {
		return ", still queued for Redis"
	}
	return ""
}
