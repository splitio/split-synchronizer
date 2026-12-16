package storage

import (
	"fmt"
	"sync"

	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/optimized"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/engine/grammar/constants"
	"github.com/splitio/go-split-commons/v10/storage"
	"github.com/splitio/go-split-commons/v10/storage/inmemory/mutexmap"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
)

// ProxyRuleBasedSegmentsStorage defines the interface of a storage that can be used for serving payloads
// for different requested `since` parameters
type ProxyRuleBasedSegmentsStorage interface {
	ChangesSince(since int64) (*dtos.RuleBasedSegmentsDTO, error)
}

// ProxyRuleBasedSegmentsStorageImpl implements the ProxyRuleBasedSegmentsStorage interface and the RuleBasedSegmentProducer interface
type ProxyRuleBasedSegmentsStorageImpl struct {
	snapshot      mutexmap.RuleBasedSegmentsStorageImpl
	db            *persistent.RBChangesCollection
	logger        logging.LoggerInterface
	oldestKnownCN int64
	mtx           sync.RWMutex
	writeMtx      sync.Mutex // serializes each complete publish-plus-Bolt sequence of Update and ReplaceAll
	historic      optimized.HistoricChangesRB
	redis         redisstate.RuleBasedSegmentWriter // nil when the Redis state is disabled
	tillCap       tillCaps
}

// CapServedTill caps the till served by incremental ChangesSince at cn, keeping the cap until LiftServedTillCap is called.
func (p *ProxyRuleBasedSegmentsStorageImpl) CapServedTill(cn int64) {
	p.tillCap.set("", cn)
}

func (p *ProxyRuleBasedSegmentsStorageImpl) capRestoredTill(cn int64) {
	p.tillCap.setWithFilter("", cn, true)
}

func (p *ProxyRuleBasedSegmentsStorageImpl) HasServedTillCap() bool { return p.tillCap.any() }

// LiftServedTillCap removes the till cap set by CapServedTill, so incremental ChangesSince serves the real till again.
func (p *ProxyRuleBasedSegmentsStorageImpl) LiftServedTillCap() error {
	if err := p.db.ClearServedTillCap(); err != nil {
		p.logger.Error("error clearing persisted rule-based segment restore cap: ", err)
		return err
	}
	p.tillCap.lift()
	return nil
}

// WithRedisWriter sets the writer that mirrors rule-based segment changes to Redis (nil disables it) and returns the receiver. It is safe to call while updates are running, the writer may be attached after startup
func (p *ProxyRuleBasedSegmentsStorageImpl) WithRedisWriter(w redisstate.RuleBasedSegmentWriter) *ProxyRuleBasedSegmentsStorageImpl {
	p.mtx.Lock()
	p.redis = w
	p.mtx.Unlock()
	return p
}

// NewProxyRuleBasedSegmentsStorage instantiates a new proxy storage that wraps an in-memory snapshot of the last known
// flag configuration
func NewProxyRuleBasedSegmentsStorage(db persistent.DBWrapper, logger logging.LoggerInterface, restoreBackup bool) *ProxyRuleBasedSegmentsStorageImpl {
	disk := persistent.NewRBChangesCollection(db, logger)
	snapshot := mutexmap.NewRuleBasedSegmentsStorage()
	historic := optimized.NewHistoricRBChanges(1000)

	var initialCN int64 = -1
	if restoreBackup {
		initialCN = snapshotFromDiskRB(snapshot, historic, disk, logger)
	}
	result := &ProxyRuleBasedSegmentsStorageImpl{
		snapshot:      *snapshot,
		db:            disk,
		historic:      historic,
		logger:        logger,
		oldestKnownCN: initialCN,
	}
	if restoreBackup {
		if cn, ok := disk.ServedTillCap(); ok {
			result.tillCap.setWithFilter("", cn, true)
		}
	}
	return result
}

func snapshotFromDiskRB(
	dst *mutexmap.RuleBasedSegmentsStorageImpl,
	historic optimized.HistoricChangesRB,
	src *persistent.RBChangesCollection,
	logger logging.LoggerInterface,
) int64 {
	all, err := src.FetchAll()
	if err != nil {
		if err.Error() == "Bucket not found" {
			logger.Warning("Rule-based segments snapshot could not be loaded; proceeding with an empty cache: ", err)
		} else {
			logger.Error("error parsing rule-based segments from snapshot. No data will be available!: ", err)
		}
		return -1
	}

	var filtered []dtos.RuleBasedSegmentDTO
	_, hasRestoreCap := src.ServedTillCap()
	maxEntity := int64(0)
	for idx := range all {
		if all[idx].ChangeNumber > maxEntity {
			maxEntity = all[idx].ChangeNumber
		}
		if all[idx].Status == constants.SplitStatusActive {
			filtered = append(filtered, all[idx])
		}
	}

	cn := persistent.EffectiveCursor(src.ChangeNumber(), hasRestoreCap, maxEntity)
	dst.Update(filtered, nil, cn)
	historic.Update(all, nil, cn)
	if !hasRestoreCap {
		src.SetChangeNumber(cn)
	}
	return cn
}

func archivedRBDTOForView(view *optimized.RBView) dtos.RuleBasedSegmentDTO {
	return dtos.RuleBasedSegmentDTO{
		ChangeNumber: view.LastUpdated,
		Name:         view.Name,
		Status:       constants.SplitStatusArchived,
	}
}

// ChangesSince retrieves the rule-based segments changes since the given change number
func (p *ProxyRuleBasedSegmentsStorageImpl) ChangesSince(since int64) (*dtos.RuleBasedSegmentsDTO, error) {
	// No flagsets and fetching from -1, return the current snapshot
	if since == -1 {
		p.mtx.RLock()
		cn, err := p.snapshot.ChangeNumber()
		if err != nil {
			p.mtx.RUnlock()
			return nil, fmt.Errorf("error fetching changeNumber from snapshot: %w", err)
		}
		all := p.snapshot.All()
		p.mtx.RUnlock()
		capCN, capped := p.tillCap.get("")
		capped = capped && p.tillCap.filtering("")
		if capped {
			filtered := all[:0]
			for _, rb := range all {
				if rb.ChangeNumber <= capCN {
					filtered = append(filtered, rb)
				}
			}
			all = filtered
		}
		cn = p.tillCap.apply("", cn, since)
		return &dtos.RuleBasedSegmentsDTO{Since: since, Till: cn, RuleBasedSegments: all}, nil
	}

	// history and snapshot are read under one lock so a concurrent ReplaceAll cannot mix old history with new content
	p.mtx.RLock()
	if since < p.oldestKnownCN {
		p.mtx.RUnlock()
		return nil, ErrSinceParamTooOld
	}

	cn, err := p.snapshot.ChangeNumber()
	if err != nil {
		p.mtx.RUnlock()
		return nil, fmt.Errorf("error fetching changeNumber from snapshot: %w", err)
	}
	views := p.historic.GetUpdatedSince(since)
	capCN, capped := p.tillCap.get("")
	capped = capped && p.tillCap.filtering("")
	if capped {
		filtered := views[:0]
		for idx := range views {
			if views[idx].LastUpdated <= capCN {
				filtered = append(filtered, views[idx])
			}
		}
		views = filtered
	}
	namesToFetch := make([]string, 0, len(views))
	all := make([]dtos.RuleBasedSegmentDTO, 0, len(views))
	till := max(since, cn)
	for idx := range views {
		if t := views[idx].LastUpdated; t > till {
			till = t
		}
		if views[idx].Active {
			namesToFetch = append(namesToFetch, views[idx].Name)
		} else {
			all = append(all, archivedRBDTOForView(&views[idx]))
		}
	}
	fetched := p.snapshot.FetchMany(namesToFetch)
	p.mtx.RUnlock()

	for name, rbSegments := range fetched {
		if rbSegments != nil && capped && rbSegments.ChangeNumber > capCN {
			continue
		}
		if rbSegments == nil {
			p.logger.Warning(fmt.Sprintf(
				"possible inconsistency between historic & snapshot storages. Rule-based segment `%s` is missing in the latter",
				name,
			))
			continue
		}
		all = append(all, *rbSegments)
	}
	till = p.tillCap.apply("", till, since)
	return &dtos.RuleBasedSegmentsDTO{Since: since, Till: till, RuleBasedSegments: all}, nil
}

// All call is forwarded to the snapshot
func (p *ProxyRuleBasedSegmentsStorageImpl) All() []dtos.RuleBasedSegmentDTO {
	return p.snapshot.All()
}

// ChangeNumber returns the current change number
func (p *ProxyRuleBasedSegmentsStorageImpl) ChangeNumber() (int64, error) {
	return p.snapshot.ChangeNumber()
}

// OldestKnownCN returns the oldest cursor covered by retained rule-based segment history.
func (p *ProxyRuleBasedSegmentsStorageImpl) OldestKnownCN() int64 {
	p.mtx.RLock()
	defer p.mtx.RUnlock()
	return p.oldestKnownCN
}

// Contains checks if the given rule-based segments are present in storage
func (p *ProxyRuleBasedSegmentsStorageImpl) Contains(rbs []string) bool {
	return p.snapshot.Contains(rbs)
}

// GetRuleBasedSegmentByName retrieves a rule-based segment by name
func (p *ProxyRuleBasedSegmentsStorageImpl) GetRuleBasedSegmentByName(name string) (*dtos.RuleBasedSegmentDTO, error) {
	return p.snapshot.GetRuleBasedSegmentByName(name)
}

// LargeSegments call is forwarded to the snapshot
func (p *ProxyRuleBasedSegmentsStorageImpl) LargeSegments() *set.ThreadUnsafeSet {
	return p.snapshot.LargeSegments()
}

// ReplaceAll replaces the snapshot, the history and the rule-based segment cursor with rbs at changeNumber. Entities absent from
// rbs are removed. The Bolt replacement commits before local state is published, so a failed write leaves the
// previous serving snapshot intact.
func (p *ProxyRuleBasedSegmentsStorageImpl) ReplaceAll(rbs []dtos.RuleBasedSegmentDTO, cn int64) error {
	p.writeMtx.Lock()
	defer p.writeMtx.Unlock()

	incoming := make(map[string]struct{}, len(rbs))
	for idx := range rbs {
		incoming[rbs[idx].Name] = struct{}{}
	}

	historic := optimized.NewHistoricRBChanges(1000)
	historic.Update(rbs, nil, cn)
	active := make([]dtos.RuleBasedSegmentDTO, 0, len(rbs))
	archived := make([]dtos.RuleBasedSegmentDTO, 0, len(rbs))
	for _, rb := range rbs {
		if rb.Status == constants.SplitStatusActive {
			active = append(active, rb)
		} else {
			archived = append(archived, rb)
		}
	}

	if err := p.db.ReplaceAllWithError(rbs, cn); err != nil {
		return fmt.Errorf("error persisting replaced rule-based segments: %w", err)
	}

	p.mtx.Lock()
	var stale []dtos.RuleBasedSegmentDTO
	for _, rb := range p.snapshot.All() {
		if _, ok := incoming[rb.Name]; !ok {
			stale = append(stale, rb)
		}
	}
	if err := p.snapshot.Update(active, append(stale, archived...), cn); err != nil {
		p.mtx.Unlock()
		return fmt.Errorf("error replacing rule-based segments snapshot: %w", err)
	}
	p.historic = historic
	p.oldestKnownCN = cn
	p.mtx.Unlock()
	return nil
}

// RuleBasedSegmentNames retrieves the names of all rule-based segments
func (p *ProxyRuleBasedSegmentsStorageImpl) RuleBasedSegmentNames() ([]string, error) {
	return p.snapshot.RuleBasedSegmentNames()
}

// Segments retrieves the names of all segments used in rule-based segments
func (p *ProxyRuleBasedSegmentsStorageImpl) Segments() *set.ThreadUnsafeSet {
	return p.snapshot.Segments()
}

// SetChangeNumber sets the change number
func (p *ProxyRuleBasedSegmentsStorageImpl) SetChangeNumber(cn int64) error {
	return p.snapshot.SetChangeNumber(cn)
}

// Update
func (p *ProxyRuleBasedSegmentsStorageImpl) Update(toAdd []dtos.RuleBasedSegmentDTO, toRemove []dtos.RuleBasedSegmentDTO, changeNumber int64) error {
	p.writeMtx.Lock()
	defer p.writeMtx.Unlock()

	// TODO Add the other logic
	// A change number below the stored one is ignored, see ProxySplitStorageImpl.Update
	if current, err := p.snapshot.ChangeNumber(); err == nil && changeNumber < current {
		p.logger.Debug(fmt.Sprintf("ignoring rule-based segment update with change number %d, the stored change number is %d", changeNumber, current))
		return nil
	}
	if len(toAdd) == 0 && len(toRemove) == 0 {
		// A valid empty page only advances the cursor. Persist it before publishing so a failed write leaves
		// the in-memory cursor behind and lets the same page be retried.
		if err := p.db.UpdateWithError(nil, nil, changeNumber); err != nil {
			// The commons updater discards the returned error, so this path must log the failure too.
			p.logger.Error(fmt.Sprintf("error persisting rule-based segments at change number %d: %v", changeNumber, err))
			return fmt.Errorf("error persisting rule-based segments: %w", err)
		}
		p.mtx.Lock()
		p.setStartingPointLocked(changeNumber)
		err := p.snapshot.SetChangeNumber(changeNumber)
		p.mtx.Unlock()
		if err != nil {
			return fmt.Errorf("error updating rule-based segments snapshot change number: %w", err)
		}
		return nil
	}

	// Persist before publishing the cursor. The fetch loop chooses its next `since` from the in-memory cursor, so
	// publishing a cursor that Bolt did not commit would let the next fetch skip the page that failed to persist.
	// Bolt I/O still runs outside p.mtx, so incremental readers continue while the transaction is stalled.
	errDB := p.db.UpdateWithError(toAdd, toRemove, changeNumber)

	p.mtx.Lock()
	if errDB == nil {
		p.setStartingPointLocked(changeNumber)
		if err := p.snapshot.Update(toAdd, toRemove, changeNumber); err != nil {
			p.mtx.Unlock()
			return fmt.Errorf("error updating rule-based segments snapshot: %w", err)
		}
		p.historic.Update(toAdd, toRemove, changeNumber)
	}
	redis := p.redis
	p.mtx.Unlock()

	// A Bolt failure does not block the Redis enqueue: Bolt is planned for removal, after which Redis is the durable copy.
	// Until then Redis can hold an entity Bolt lacks, and a resync from Bolt would tombstone it; the takeover rule that
	// skips stored entities whose change number is above the source cursor (FME-22637) covers that. Planned follow-up:
	// resync from the in-memory snapshot instead of Bolt.
	if errDB != nil {
		// the commons updater discards the returned error, so the failure is logged here
		p.logger.Error(fmt.Sprintf("error persisting rule-based segments at change number %d%s: %v", changeNumber, queuedNote(redis != nil), errDB))
	}
	// enqueue to the Redis writer outside the lock so the sink never blocks storage readers.
	if redis != nil {
		redis.PutRuleBasedSegments(toAdd, toRemove, changeNumber)
	}
	if errDB != nil {
		return fmt.Errorf("error persisting rule-based segments: %w", errDB)
	}
	return nil
}

func (p *ProxyRuleBasedSegmentsStorageImpl) setStartingPoint(cn int64) {
	p.mtx.Lock()
	p.setStartingPointLocked(cn)
	p.mtx.Unlock()
}

// setStartingPointLocked is setStartingPoint for callers already holding p.mtx for writing.
func (p *ProxyRuleBasedSegmentsStorageImpl) setStartingPointLocked(cn int64) {
	// will be executed only the first time this method is called or when
	// an older change is registered
	if p.oldestKnownCN == -1 || cn < p.oldestKnownCN {
		p.oldestKnownCN = cn
	}
}

// FetchMany fetches rule-based segments in the storage and returns an array of rule-based segments dtos
func (p *ProxyRuleBasedSegmentsStorageImpl) FetchMany(rbsNames []string) map[string]*dtos.RuleBasedSegmentDTO {
	return p.snapshot.FetchMany(rbsNames)
}

var _ ProxyRuleBasedSegmentsStorage = (*ProxyRuleBasedSegmentsStorageImpl)(nil)
var _ storage.RuleBasedSegmentsStorage = (*ProxyRuleBasedSegmentsStorageImpl)(nil)
