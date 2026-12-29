package storage

import (
	"errors"
	"fmt"
	"runtime/debug"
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

const splitHistoryCapacity = 1000

// ProxySplitStorage defines the interface of a storage that can be used for serving splitChanges payloads
// for different requested `since` parameters
type ProxySplitStorage interface {
	ChangesSince(since int64, flagSets []string) (*dtos.SplitChangesDTO, error)
}

// ProxySplitStorageImpl implements the ProxySplitStorage interface and the SplitProducer interface
type ProxySplitStorageImpl struct {
	snapshot      *mutexmap.MMSplitStorage
	db            *persistent.SplitChangesCollection
	flagSets      flagsets.FlagSetFilter
	historic      optimized.HistoricChanges
	newHistory    func() optimized.HistoricChanges
	buildSnapshot func([]dtos.SplitDTO, []dtos.SplitDTO, int64) *mutexmap.MMSplitStorage
	logger        logging.LoggerInterface
	oldestKnownCN int64
	mtx           sync.RWMutex
	writeMtx      sync.Mutex            // serializes the publish-plus-Bolt sequence of candidate writers
	redis         redisstate.FlagWriter // nil when the Redis state is disabled
	tillCap       tillCaps
}

// CapServedTill caps the till served by incremental ChangesSince at cn, keeping the cap until LiftServedTillCap is called.
func (p *ProxySplitStorageImpl) CapServedTill(cn int64) {
	p.tillCap.set("", cn)
}

// LiftServedTillCap removes the till cap set by CapServedTill, so incremental ChangesSince serves the real till again.
func (p *ProxySplitStorageImpl) LiftServedTillCap() {
	if err := p.db.ClearServedTillCap(); err != nil {
		p.logger.Error("error clearing persisted feature flag restore cap: ", err)
	}
	p.tillCap.lift()
}

// NewProxySplitStorage instantiates a new proxy storage that wraps an in-memory snapshot of the last known,
// flag configuration, a changes summaries containing recipes to update SDKs with different CNs, and a persistent storage
// for snapshot purposes
func NewProxySplitStorage(db persistent.DBWrapper, logger logging.LoggerInterface, flagSets flagsets.FlagSetFilter, restoreBackup bool) *ProxySplitStorageImpl {
	disk := persistent.NewSplitChangesCollection(db, logger)
	snapshot := mutexmap.NewMMSplitStorage(flagSets)
	historic := optimized.NewHistoricSplitChanges(splitHistoryCapacity)

	var initialCN int64 = -1
	if restoreBackup {
		initialCN = snapshotFromDisk(snapshot, historic, disk, logger)
	}
	result := &ProxySplitStorageImpl{
		snapshot:      snapshot,
		db:            disk,
		flagSets:      flagSets,
		historic:      historic,
		logger:        logger,
		oldestKnownCN: initialCN,
	}
	if restoreBackup {
		if cn, ok := disk.ServedTillCap(); ok {
			result.tillCap.set("", cn)
		}
	}
	return result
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
		p.mtx.RLock()
		cn, err := p.snapshot.ChangeNumber()
		if err != nil {
			p.mtx.RUnlock()
			return nil, fmt.Errorf("error fetching changeNumber from snapshot: %w", err)
		}
		all := p.snapshot.All()
		p.mtx.RUnlock()
		return &dtos.SplitChangesDTO{Since: since, Till: cn, Splits: all}, nil
	}

	// The cutoff, history selection and snapshot fetch share one p.mtx acquisition so a concurrent ReplaceAll
	// cannot mix old history with new snapshot content in the same response. Readers use RLock so independent
	// cache-missing requests stay concurrent.
	p.mtx.RLock()
	if since != -1 && since < p.oldestKnownCN {
		p.mtx.RUnlock()
		return nil, ErrSinceParamTooOld
	}

	cn, err := p.snapshot.ChangeNumber()
	if err != nil {
		p.mtx.RUnlock()
		return nil, fmt.Errorf("error fetching changeNumber from snapshot: %w", err)
	}
	views := p.historic.GetUpdatedSince(since, flagSets)
	namesToFetch := make([]string, 0, len(views))
	all := make([]dtos.SplitDTO, 0, len(views))
	till := max(since, cn)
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
	p.mtx.RUnlock()

	till = p.tillCap.apply("", till, since)
	return &dtos.SplitChangesDTO{Since: since, Till: till, Splits: all}, nil
}

// KillLocally marks a feature flag as killed in the current storage
func (p *ProxySplitStorageImpl) KillLocally(splitName string, defaultTreatment string, changeNumber int64) {
	p.mtx.Lock()
	defer p.mtx.Unlock()
	p.snapshot.KillLocally(splitName, defaultTreatment, changeNumber)
}

// Update the storage atomically
// A change number below the stored one is ignored: an older fetch that finishes last must not replace newer state
// (Redis refuses it too). An equal change number is applied. The interface has no error return, so a failed
// local store write is logged and the change is still queued for Redis (see below).
func (p *ProxySplitStorageImpl) Update(toAdd []dtos.SplitDTO, toRemove []dtos.SplitDTO, changeNumber int64) {
	_ = p.update(toAdd, toRemove, changeNumber, true)
}

// UpdateWithError applies an update without logging failures, leaving error reporting to the caller.
func (p *ProxySplitStorageImpl) UpdateWithError(toAdd []dtos.SplitDTO, toRemove []dtos.SplitDTO, changeNumber int64) error {
	return p.update(toAdd, toRemove, changeNumber, false)
}

func (p *ProxySplitStorageImpl) logStalePublication(changeNumber int64) {
	p.logger.Debug(fmt.Sprintf("skipping stale feature flag publication at change number %d", changeNumber))
}

func (p *ProxySplitStorageImpl) update(toAdd []dtos.SplitDTO, toRemove []dtos.SplitDTO, changeNumber int64, logFailure bool) error {
	p.writeMtx.Lock()
	defer p.writeMtx.Unlock()

	if current, err := p.snapshot.ChangeNumber(); err == nil && changeNumber < current {
		p.logger.Debug(fmt.Sprintf("ignoring feature flag update with change number %d, the stored change number is %d", changeNumber, current))
		return nil
	}

	if len(toAdd) == 0 && len(toRemove) == 0 {
		// A valid empty page only advances the cursor. Persist it before publishing: the sync loop reads the
		// in-memory cursor, so a failed write must leave it behind and let the same page be retried.
		if err := p.db.UpdateWithError(nil, nil, changeNumber); err != nil {
			if logFailure {
				p.logger.Error(fmt.Sprintf("error persisting feature flags at change number %d: %v", changeNumber, err))
			}
			return err
		}
		p.mtx.Lock()
		var err error
		published := p.db.PublishIfCurrent(changeNumber, func() {
			p.setStartingPointLocked(changeNumber)
			err = p.snapshot.SetChangeNumber(changeNumber)
		})
		p.mtx.Unlock()
		if !published {
			p.logStalePublication(changeNumber)
			return nil
		}
		if err != nil {
			if logFailure {
				p.logger.Error(fmt.Sprintf("error updating feature flag snapshot change number: %v", err))
			}
			return err
		}
		return nil
	}

	// Persist before publishing the cursor. The fetch loop chooses its next `since` from the in-memory cursor, so
	// publishing a cursor that Bolt did not commit would let the next fetch skip the page that failed to persist.
	// Bolt I/O still runs outside p.mtx, so incremental readers continue while the transaction is stalled.
	errDB := p.db.UpdateWithError(toAdd, toRemove, changeNumber)

	p.mtx.Lock()
	if errDB == nil {
		published := p.db.PublishIfCurrent(changeNumber, func() {
			p.setStartingPointLocked(changeNumber)
			p.snapshot.Update(toAdd, toRemove, changeNumber)
			p.historic.Update(toAdd, toRemove, changeNumber)
		})
		if !published {
			p.mtx.Unlock()
			p.logStalePublication(changeNumber)
			return nil
		}
	}
	redis := p.redis
	p.mtx.Unlock()

	// A Bolt failure does not block the Redis enqueue: Bolt is planned for removal, after which Redis is the durable copy.
	// Until then Redis can hold an entity Bolt lacks, and a resync from Bolt would tombstone it; the takeover rule that
	// skips stored entities whose change number is above the source cursor (FME-22637) covers that. Planned follow-up:
	// resync from the in-memory snapshot instead of Bolt.
	if errDB != nil && logFailure {
		p.logger.Error(fmt.Sprintf("error persisting feature flags at change number %d%s: %v", changeNumber, queuedNote(redis != nil), errDB))
	}

	// enqueue to the Redis writer outside the lock so the sink never blocks storage readers.
	if redis != nil {
		redis.PutFlags(toAdd, toRemove, changeNumber)
	}
	return errDB
}

// UpdateCandidate applies a change to the private candidate storage and returns the first in-memory or Bolt failure.
// Unlike Update it never enqueues to Redis and never logs a failure in place of returning it. Valid empty pages are
// applied too, so the flag cursor advances on them.
func (p *ProxySplitStorageImpl) UpdateCandidate(toAdd []dtos.SplitDTO, toRemove []dtos.SplitDTO, changeNumber int64) error {
	p.writeMtx.Lock()
	defer p.writeMtx.Unlock()

	current, err := p.snapshot.ChangeNumber()
	if err != nil {
		return fmt.Errorf("reading feature flag change number: %w", err)
	}
	if changeNumber < current {
		return nil
	}

	if err := p.db.UpdateWithError(toAdd, toRemove, changeNumber); err != nil {
		return err
	}

	p.mtx.Lock()
	published := p.db.PublishIfCurrent(changeNumber, func() {
		p.setStartingPointLocked(changeNumber)
		p.snapshot.Update(toAdd, toRemove, changeNumber)
		p.historic.Update(toAdd, toRemove, changeNumber)
	})
	p.mtx.Unlock()
	if !published {
		p.logStalePublication(changeNumber)
	}
	return nil
}

// ChangeNumber returns the current change number
func (p *ProxySplitStorageImpl) ChangeNumber() (int64, error) {
	p.mtx.RLock()
	defer p.mtx.RUnlock()
	return p.snapshot.ChangeNumber()
}

// OldestKnownCN returns the oldest cursor covered by retained feature flag history.
func (p *ProxySplitStorageImpl) OldestKnownCN() int64 {
	p.mtx.RLock()
	defer p.mtx.RUnlock()
	return p.oldestKnownCN
}

// ExportHistory returns an independent copy of all retained feature history.
func (p *ProxySplitStorageImpl) ExportHistory() []optimized.FeatureView {
	p.mtx.RLock()
	defer p.mtx.RUnlock()
	return p.historic.Export()
}

// ReplaceHistory replaces candidate history with an independent copy of the supplied views.
func (p *ProxySplitStorageImpl) ReplaceHistory(views []optimized.FeatureView) {
	p.mtx.Lock()
	p.historic.ReplaceHistory(views)
	p.mtx.Unlock()
}

// HistoryBytes returns a conservative in-memory size estimate without copying history.
func (p *ProxySplitStorageImpl) HistoryBytes() int64 {
	p.mtx.RLock()
	defer p.mtx.RUnlock()
	return p.historic.SizeBytes()
}

// SetChangeNumber updates the change number
func (p *ProxySplitStorageImpl) SetChangeNumber(cn int64) error {
	p.mtx.Lock()
	defer p.mtx.Unlock()
	return p.snapshot.SetChangeNumber(cn)
}

// Remove deletes a split by name
func (p *ProxySplitStorageImpl) Remove(name string) {
	p.mtx.Lock()
	defer p.mtx.Unlock()
	p.snapshot.Remove(name)
}

// All call is forwarded to the snapshot
func (p *ProxySplitStorageImpl) All() []dtos.SplitDTO {
	p.mtx.RLock()
	defer p.mtx.RUnlock()
	return p.snapshot.All()
}

// FetchMany call is forwarded to the snapshot
func (p *ProxySplitStorageImpl) FetchMany(names []string) map[string]*dtos.SplitDTO {
	p.mtx.RLock()
	defer p.mtx.RUnlock()
	return p.snapshot.FetchMany(names)
}

// SegmentNames call is forwarded to the snapshot
func (p *ProxySplitStorageImpl) SegmentNames() *set.ThreadUnsafeSet {
	p.mtx.RLock()
	defer p.mtx.RUnlock()
	return p.snapshot.SegmentNames()
}

// LargeSegmentNames call is forwarded to the snapshot
func (p *ProxySplitStorageImpl) LargeSegmentNames() *set.ThreadUnsafeSet {
	p.mtx.RLock()
	defer p.mtx.RUnlock()
	return p.snapshot.LargeSegmentNames()
}

// Split call is forwarded to the snapshot
func (p *ProxySplitStorageImpl) Split(name string) *dtos.SplitDTO {
	p.mtx.RLock()
	defer p.mtx.RUnlock()
	return p.snapshot.Split(name)
}

// SplitNames call is forwarded to the snapshot
func (p *ProxySplitStorageImpl) SplitNames() []string {
	p.mtx.RLock()
	defer p.mtx.RUnlock()
	return p.snapshot.SplitNames()
}

// TrafficTypeExists call is forwarded to the snapshot
func (p *ProxySplitStorageImpl) TrafficTypeExists(tt string) bool {
	p.mtx.RLock()
	defer p.mtx.RUnlock()
	return p.snapshot.TrafficTypeExists(tt)
}

// Count returns the number of cached feature flags
func (p *ProxySplitStorageImpl) Count() int {
	return len(p.SplitNames())
}

// GetNamesByFlagSets implements storage.SplitStorage
func (p *ProxySplitStorageImpl) GetNamesByFlagSets(sets []string) map[string][]string {
	p.mtx.RLock()
	defer p.mtx.RUnlock()
	return p.snapshot.GetNamesByFlagSets(sets)
}

// GetAllFlagSetNames implements storage.SplitStorage
func (p *ProxySplitStorageImpl) GetAllFlagSetNames() []string {
	p.mtx.RLock()
	defer p.mtx.RUnlock()
	return p.snapshot.GetAllFlagSetNames()
}

func (p *ProxySplitStorageImpl) setStartingPoint(cn int64) {
	p.mtx.Lock()
	p.setStartingPointLocked(cn)
	p.mtx.Unlock()
}

// setStartingPointLocked is setStartingPoint for callers already holding p.mtx for writing.
func (p *ProxySplitStorageImpl) setStartingPointLocked(cn int64) {
	// will be executed only the first time this method is called or when
	// an older change is registered
	if p.oldestKnownCN == -1 || cn < p.oldestKnownCN {
		p.oldestKnownCN = cn
	}
}

// makeHistory returns the injected history builder, or the production one when no hook is set.
func (p *ProxySplitStorageImpl) makeHistory() optimized.HistoricChanges {
	if p.newHistory != nil {
		return p.newHistory()
	}
	return optimized.NewHistoricSplitChanges(splitHistoryCapacity)
}

// makeSnapshot builds the replacement snapshot through the injected hook, or the production constructor when no hook is set.
func (p *ProxySplitStorageImpl) makeSnapshot(active, archived []dtos.SplitDTO, cn int64) *mutexmap.MMSplitStorage {
	if p.buildSnapshot != nil {
		return p.buildSnapshot(active, archived, cn)
	}
	replacement := mutexmap.NewMMSplitStorage(p.flagSets)
	replacement.Update(active, archived, cn)
	return replacement
}

// ReplaceAll replaces the snapshot, the history and the flag cursor with splits at changeNumber. Entities absent from
// splits are removed. The Bolt replacement commits before local state is published, so a failed write leaves the
// previous serving snapshot intact.
func (p *ProxySplitStorageImpl) ReplaceAll(splits []dtos.SplitDTO, changeNumber int64) (err error) {
	p.writeMtx.Lock()
	defer p.writeMtx.Unlock()
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("replacing feature flag snapshot, history and cursor: %v", recovered)
			p.logger.Error(fmt.Sprintf("replacing feature flag snapshot, history and cursor panicked (%T)\n%s", recovered, debug.Stack()))
		}
	}()

	history := p.makeHistory()
	history.Update(splits, nil, changeNumber)
	active := make([]dtos.SplitDTO, 0, len(splits))
	archived := make([]dtos.SplitDTO, 0, len(splits))
	for _, split := range splits {
		if split.Status == constants.SplitStatusActive {
			active = append(active, split)
		} else {
			archived = append(archived, split)
		}
	}
	replacement := p.makeSnapshot(active, archived, changeNumber)

	if err := p.db.ReplaceAllWithError(splits, changeNumber); err != nil {
		return err
	}

	p.mtx.Lock()
	p.snapshot = replacement
	p.historic = history
	p.oldestKnownCN = changeNumber
	p.mtx.Unlock()
	return nil
}

func (p *ProxySplitStorageImpl) RuleBasedSegmentNames() *set.ThreadUnsafeSet {
	p.mtx.RLock()
	defer p.mtx.RUnlock()
	return p.snapshot.RuleBasedSegmentNames()
}

func snapshotFromDisk(
	dst *mutexmap.MMSplitStorage,
	historic optimized.HistoricChanges,
	src *persistent.SplitChangesCollection,
	logger logging.LoggerInterface,
) int64 {
	all, err := src.FetchAll()
	if err != nil {
		if err.Error() == persistent.ErrorBucketNotFound.Error() {
			logger.Warning("Feature flags snapshot could not be loaded; proceeding without preloaded feature flags: ", err)
		} else {
			logger.Error("error parsing feature flags from snapshot. No data will be available!: ", err)
		}
		return -1
	}

	var filtered []dtos.SplitDTO
	_, hasRestoreCap := src.ServedTillCap()
	cn := EffectiveFlagCursor(src.ChangeNumber(), hasRestoreCap, all)
	for idx := range all {
		if all[idx].Status == "ACTIVE" {
			filtered = append(filtered, all[idx])
		}
	}

	dst.Update(filtered, nil, cn)
	historic.Update(all, nil, cn)
	if !hasRestoreCap {
		src.SetChangeNumber(cn)
	}
	return cn
}

// EffectiveFlagCursor is the cursor a snapshot will resume from. A persisted restore cursor wins; legacy snapshots
// without one keep the max-entity fallback. The boot-source peek and preload both use it so they cannot disagree.
func EffectiveFlagCursor(stored int64, hasRestoreCap bool, all []dtos.SplitDTO) int64 {
	cn := stored
	if hasRestoreCap {
		return cn
	}
	for idx := range all {
		if all[idx].ChangeNumber > cn {
			cn = all[idx].ChangeNumber
		}
	}
	return cn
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
