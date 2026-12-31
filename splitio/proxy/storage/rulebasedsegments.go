package storage

import (
	"fmt"
	"math"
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
	mtx           sync.Mutex
	historic      optimized.HistoricChangesRB
	redis         redisstate.RuleBasedSegmentWriter // nil when the Redis state is disabled
	tillCap       tillCaps
	restoreCount  int
	restoreSkips  int
}

// CapServedTill caps the till served by incremental ChangesSince at cn, keeping the cap until LiftServedTillCap is called.
func (p *ProxyRuleBasedSegmentsStorageImpl) CapServedTill(cn int64) {
	p.tillCap.set("", cn)
}

// LiftServedTillCap removes the till cap set by CapServedTill, so incremental ChangesSince serves the real till again.
func (p *ProxyRuleBasedSegmentsStorageImpl) LiftServedTillCap() {
	p.tillCap.lift()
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
	restoreCount, restoreSkips := 0, 0
	if restoreBackup {
		initialCN, restoreCount, restoreSkips = snapshotFromDiskRB(snapshot, historic, disk, logger)
	}
	return &ProxyRuleBasedSegmentsStorageImpl{
		snapshot:      *snapshot,
		db:            disk,
		historic:      historic,
		logger:        logger,
		oldestKnownCN: initialCN,
		restoreCount:  restoreCount,
		restoreSkips:  restoreSkips,
	}
}

// RestoreCount returns active rule-based segments accepted during preload, or RestoreUnreadable when unreadable.
func (p *ProxyRuleBasedSegmentsStorageImpl) RestoreCount() int { return p.restoreCount }

// RestoreStats returns the active rule-based segments accepted during preload and the undecodable records skipped by
// that pass. Both are RestoreUnreadable when the collection could not be read at all.
func (p *ProxyRuleBasedSegmentsStorageImpl) RestoreStats() (count, skipped int) {
	return p.restoreCount, p.restoreSkips
}

func (p *ProxyRuleBasedSegmentsStorageImpl) sinceIsTooOld(since int64) bool {
	if since == -1 {
		return false
	}

	p.mtx.Lock()
	defer p.mtx.Unlock()
	return since < p.oldestKnownCN
}

func snapshotFromDiskRB(
	dst *mutexmap.RuleBasedSegmentsStorageImpl,
	historic optimized.HistoricChangesRB,
	src *persistent.RBChangesCollection,
	logger logging.LoggerInterface,
) (int64, int, int) {
	all, skipped, err := src.FetchAllWithStats()
	if err != nil {
		if err.Error() == "Bucket not found" {
			logger.Warning("Rule-based segments snapshot could not be loaded; proceeding with an empty cache: ", err)
			return -1, 0, 0
		}
		logger.Error("error parsing rule-based segments from snapshot. No data will be available!: ", err)
		return -1, RestoreUnreadable, RestoreUnreadable
	}

	var filtered []dtos.RuleBasedSegmentDTO
	var cn = src.ChangeNumber()
	for idx := range all {

		// Make sure the CN matches is at least large as the payloads' max.
		if thisCN := all[idx].ChangeNumber; thisCN > cn {
			cn = thisCN
		}
		if all[idx].Status == constants.SplitStatusActive {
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
		cn, err := p.snapshot.ChangeNumber()
		if err != nil {
			return nil, fmt.Errorf("error fetching changeNumber from snapshot: %w", err)
		}
		all := p.snapshot.All()
		return &dtos.RuleBasedSegmentsDTO{Since: since, Till: p.tillCap.apply("", cn, since), RuleBasedSegments: all}, nil
	}

	if p.sinceIsTooOld(since) {
		return nil, ErrSinceParamTooOld
	}

	views := p.historic.GetUpdatedSince(since)
	namesToFetch := make([]string, 0, len(views))
	all := make([]dtos.RuleBasedSegmentDTO, 0, len(views))
	var till int64 = since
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

	for name, rbSegments := range p.snapshot.FetchMany(namesToFetch) {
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

// ReplaceAll replaces all rule-based segments in storage
func (p *ProxyRuleBasedSegmentsStorageImpl) ReplaceAll(rbs []dtos.RuleBasedSegmentDTO, cn int64) error {
	return p.snapshot.ReplaceAll(rbs, cn)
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
	// A change number below the stored one is ignored, see ProxySplitStorageImpl.Update
	if current, err := p.snapshot.ChangeNumber(); err == nil && changeNumber < current {
		p.logger.Debug(fmt.Sprintf("ignoring rule-based segment update with change number %d, the stored change number is %d", changeNumber, current))
		return nil
	}
	p.setStartingPoint(changeNumber) // will be executed only the first time this method is called

	// The streaming path may hand ACTIVE segments in toRemove, so the lists are rebuilt by status
	toAdd, toRemove = splitByStatus(toAdd, toRemove)
	if len(toAdd) == 0 && len(toRemove) == 0 {
		return nil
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
		// the commons updater discards the returned error, so the failure is logged here
		p.logger.Error(fmt.Sprintf("error persisting rule-based segments at change number %d%s: %v", changeNumber, queuedNote(redis != nil), errDB))
	}
	// enqueue to the Redis writer outside the lock so the sink never blocks storage readers.
	// The enqueue runs after the lock is released and assumes a single writer: the sync manager calls Update
	// from one goroutine, so enqueues keep the snapshot order. A second concurrent caller would need the
	// enqueue moved under an ordered lock.
	if redis != nil {
		redis.PutRuleBasedSegments(toAdd, toRemove, changeNumber)
	}
	if errDB != nil {
		return fmt.Errorf("error persisting rule-based segments: %w", errDB)
	}
	return nil
}

// splitByStatus returns the ACTIVE segments of both lists as toAdd and every other status as toRemove
func splitByStatus(toAdd, toRemove []dtos.RuleBasedSegmentDTO) ([]dtos.RuleBasedSegmentDTO, []dtos.RuleBasedSegmentDTO) {
	var active, others []dtos.RuleBasedSegmentDTO
	for _, list := range [][]dtos.RuleBasedSegmentDTO{toAdd, toRemove} {
		for idx := range list {
			if list[idx].Status == constants.SplitStatusActive {
				active = append(active, list[idx])
			} else {
				others = append(others, list[idx])
			}
		}
	}
	return active, others
}

// completeSnapshot returns every rule-based segment the proxy knows, archived included, with a cursor that is never ahead
// of the data, see ProxySplitStorageImpl.completeSnapshot.
// An empty store reports the -1 none cursor. No Bolt I/O happens here.
func (p *ProxyRuleBasedSegmentsStorageImpl) completeSnapshot() ([]dtos.RuleBasedSegmentDTO, int64) {
	p.mtx.Lock()
	defer p.mtx.Unlock()

	cn, err := p.snapshot.ChangeNumber()
	if err != nil {
		cn = -1
	}
	active := p.snapshot.All()
	known := make(map[string]struct{}, len(active))
	for idx := range active {
		known[active[idx].Name] = struct{}{}
	}
	all := make([]dtos.RuleBasedSegmentDTO, 0, len(active))
	all = append(all, active...)
	views := p.historic.GetUpdatedSince(math.MinInt64)
	for idx := range views {
		if _, ok := known[views[idx].Name]; ok {
			continue
		}
		all = append(all, archivedRBDTOForView(&views[idx]))
	}
	if len(all) == 0 {
		cn = noRuleBasedSegmentsCursor(cn)
	}
	return all, cn
}

func (p *ProxyRuleBasedSegmentsStorageImpl) setStartingPoint(cn int64) {
	p.mtx.Lock()
	// will be executed only the first time this method is called or when
	// an older change is registered
	if p.oldestKnownCN == -1 || cn < p.oldestKnownCN {
		p.oldestKnownCN = cn
	}
	p.mtx.Unlock()
}

// FetchMany fetches rule-based segments in the storage and returns an array of rule-based segments dtos
func (p *ProxyRuleBasedSegmentsStorageImpl) FetchMany(rbsNames []string) map[string]*dtos.RuleBasedSegmentDTO {
	return p.snapshot.FetchMany(rbsNames)
}

var _ ProxyRuleBasedSegmentsStorage = (*ProxyRuleBasedSegmentsStorageImpl)(nil)
var _ storage.RuleBasedSegmentsStorage = (*ProxyRuleBasedSegmentsStorageImpl)(nil)
