package proxy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	adminCommon "github.com/splitio/split-synchronizer/v5/splitio/admin/common"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/caching"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/engine/grammar"
	"github.com/splitio/go-split-commons/v10/flagsets"
	"github.com/splitio/go-split-commons/v10/service"
	commonsinmemory "github.com/splitio/go-split-commons/v10/storage/inmemory"
	inmemory "github.com/splitio/go-split-commons/v10/storage/inmemory/mutexmap"
	"github.com/splitio/go-toolkit/v5/common"
)

type cellRefreshCoordinator struct {
	mutex    sync.Mutex
	running  bool
	runAgain bool
}

func (c *cellRefreshCoordinator) do(ctx context.Context, refresh func(context.Context) error) error {
	if ctx == nil {
		return errors.New("cell refresh requires a context")
	}
	if refresh == nil {
		return errors.New("cell refresh requires a delegate")
	}
	c.mutex.Lock()
	if c.running {
		c.runAgain = true
		c.mutex.Unlock()
		return ctx.Err()
	}
	c.running = true
	c.mutex.Unlock()

	for {
		err := refresh(ctx)
		c.mutex.Lock()
		if err != nil || ctx.Err() != nil || !c.runAgain {
			c.running = false
			c.runAgain = false
			c.mutex.Unlock()
			if err != nil {
				return err
			}
			return ctx.Err()
		}
		c.runAgain = false
		c.mutex.Unlock()
	}
}

// cellManifestSchema is the generation manifest schema written by this runtime.
const cellManifestSchema = 1

// errCellRefreshUnchanged reports a candidate identical to the durable generation, which is success without publishing.
var errCellRefreshUnchanged = errors.New("cell refresh produced no change")

// cellRefreshError names the failed stage and keeps the cause for classification only, so a diagnostic never carries
// URLs, paths, credentials or payloads from the underlying error.
type cellRefreshError struct {
	reference string
	stage     string
	cause     error
}

func (e *cellRefreshError) Error() string {
	return fmt.Sprintf("cell %q refresh failed at %s", e.reference, e.stage)
}

func (e *cellRefreshError) Unwrap() error { return e.cause }

func (c *cellRuntime) refreshFailure(stage string, cause error) error {
	return &cellRefreshError{reference: c.entry.Reference(), stage: stage, cause: cause}
}

type cellDurableState struct {
	manifest storage.GenerationManifest
	present  bool
	next     int64
}

// readDurable opens the durable path only for the read and closes it again, because commits need it closed.
func (c *cellRuntime) readDurable() (state cellDurableState, err error) {
	db, err := newBoltWrapper(c.entry.BoltPath(), nil)
	if err != nil {
		return state, err
	}
	defer func() { err = errors.Join(err, db.Discard()) }()
	manifest, err := storage.ReadGenerationManifest(db)
	switch {
	case err == nil:
		state.manifest, state.present = manifest, true
	case errors.Is(err, storage.ErrGenerationManifestMissing):
	default:
		return state, err
	}
	state.next, err = nextCellGeneration(db)
	return state, err
}

// refresh observes the committed cursors, and only for a changed observation builds, commits and publishes one
// complete generation. An unchanged observation creates no candidate and writes nothing.
func (c *cellRuntime) refresh(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	state, err := c.readDurable()
	if err != nil {
		return c.refreshFailure("durable state", err)
	}
	if state.present && !c.hasServingGeneration() {
		return c.refreshFailure("restore", errors.New("durable generation has not been restored"))
	}
	observation, err := c.observe(ctx, state)
	if err != nil {
		return c.refreshFailure("fetch", err)
	}
	if !observation.changed {
		return nil
	}
	candidate, err := c.generations.TryStartCandidate()
	if err != nil {
		return c.refreshFailure("candidate", err)
	}
	spec, err := c.buildAndCommit(ctx, state, observation)
	if err != nil {
		candidate.Abort()
		if errors.Is(err, errCellRefreshUnchanged) {
			return nil
		}
		return err
	}
	if err := candidate.Publish(spec); err != nil {
		return c.refreshFailure("publish", err)
	}
	return nil
}

func (c *cellRuntime) hasServingGeneration() bool {
	pin, err := c.generations.Pin()
	if err != nil {
		return false
	}
	_ = pin.Release()
	return true
}

func (c *cellRuntime) observe(ctx context.Context, state cellDurableState) (*cellObservation, error) {
	cursors := storage.GenerationCursors{Splits: -1, RuleBasedSegments: -1}
	if state.present {
		cursors = state.manifest.Cursors
	}
	observation := &cellObservation{
		flagSince:      cursors.Splits,
		ruleBasedSince: cursors.RuleBasedSegments,
		segments:       make(map[string]*dtos.SegmentChangesDTO, len(cursors.Segments)),
		segmentSince:   make(map[string]int64, len(cursors.Segments)),
		changed:        !state.present,
	}
	flags, err := c.source.fetcher.Fetch(service.MakeFlagRequestParams().
		WithChangeNumber(cursors.Splits).
		WithChangeNumberRB(cursors.RuleBasedSegments).
		WithSpecVersion(common.StringRef(c.specVersion)))
	if err != nil {
		return nil, err
	}
	observation.flags = flags
	if len(flags.FeatureFlags()) > 0 || len(flags.RuleBasedSegments()) > 0 ||
		flags.FFTill() != cursors.Splits || flags.RBTill() != cursors.RuleBasedSegments {
		observation.changed = true
	}
	for name, since := range cursors.Segments {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		changes, err := c.upstream.SegmentFetcher.Fetch(name, service.MakeSegmentRequestParams().WithChangeNumber(since))
		if err != nil {
			return nil, err
		}
		observation.segments[name], observation.segmentSince[name] = changes, since
		if changes.Till != since || len(changes.Added) > 0 || len(changes.Removed) > 0 {
			observation.changed = true
		}
	}
	return observation, nil
}

// cellCandidateStores are the private storages of one candidate generation, all backed by its own database.
type cellCandidateStores struct {
	db            *persistent.BoltDBWrapper
	flags         *storage.ProxySplitStorageImpl
	ruleBased     *storage.ProxyRuleBasedSegmentsStorageImpl
	segments      *storage.ProxySegmentStorageImpl
	largeSegments *inmemory.LargeSegmentsStorageImpl
}

// cloneServing starts a candidate as a complete private copy of the serving generation, or empty before the first.
func (c *cellRuntime) cloneServing() (*persistent.BoltDBWrapper, error) {
	pin, err := c.generations.Pin()
	if errors.Is(err, ErrGenerationUnavailable) {
		return newBoltWrapper(persistent.BoltInMemoryMode, nil)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = pin.Release() }()
	snapshot, err := pin.Snapshot()
	if err != nil {
		return nil, err
	}
	source, ok := snapshot.Stores[cellDatabaseStore].(*persistent.BoltDBWrapper)
	if !ok {
		return nil, errors.New("serving generation has no database")
	}
	return cloneCellDatabase(source)
}

// buildAndCommit makes the complete private candidate, commits it durably as manifest N+1 and returns the spec to
// publish. Every failure before the commit discards the private database; the serving generation is never touched.
func (c *cellRuntime) buildAndCommit(ctx context.Context, state cellDurableState, observation *cellObservation) (GenerationSpec, error) {
	db, err := c.cloneServing()
	if err != nil {
		return GenerationSpec{}, c.refreshFailure("candidate database", err)
	}
	stores := c.newCandidateStores(db)
	cursors, err := c.populateCandidate(ctx, stores, observation)
	if err != nil {
		return GenerationSpec{}, errors.Join(err, db.Discard())
	}
	persistence, err := storage.NewCandidatePersistence(db)
	if err != nil {
		return GenerationSpec{}, errors.Join(c.refreshFailure("candidate ownership", err), db.Discard())
	}
	if state.next < 1 {
		return GenerationSpec{}, errors.Join(c.refreshFailure("generation number", errors.New("generation must be positive")), persistence.Discard())
	}
	manifest := storage.GenerationManifest{
		Schema:          cellManifestSchema,
		CellID:          c.entry.Reference(),
		EnvironmentID:   c.entry.EnvironmentID(),
		EnvironmentHash: storage.EnvironmentHash(c.entry.EnvironmentID()),
		SpecVersion:     c.specVersion,
		FlagSets:        append([]string(nil), c.flagSets...),
		Generation:      uint64(state.next), //nolint:gosec // checked positive above
		HistoryFloor:    -1,
		Cursors:         cursors,
		Complete:        true,
	}
	if err := persistence.CommitIncremental(ctx, c.entry.BoltPath(), manifest); err != nil {
		if errors.Is(err, storage.ErrCandidatePersistenceUnchanged) {
			return GenerationSpec{}, errors.Join(errCellRefreshUnchanged, persistence.Discard())
		}
		return GenerationSpec{}, errors.Join(c.refreshFailure("durable commit", err), persistence.Discard())
	}
	serving := map[string]int64{cellFlagsStore: cursors.Splits, cellRuleBasedStore: cursors.RuleBasedSegments}
	for name, cursor := range cursors.Segments {
		serving[cellSegmentCursorPrefix+name] = cursor
	}
	return GenerationSpec{
		Identity: GenerationIdentity{CellReference: c.entry.Reference(), EnvironmentID: c.entry.EnvironmentID(), Number: state.next},
		Stores: map[string]*GenerationStore{
			cellFlagsStore:         NewGenerationStore(stores.flags, nil),
			cellRuleBasedStore:     NewGenerationStore(stores.ruleBased, nil),
			cellSegmentsStore:      NewGenerationStore(stores.segments, nil),
			cellLargeSegmentsStore: NewGenerationStore(stores.largeSegments, nil),
			cellDatabaseStore:      NewGenerationStore(db, db.Discard),
		},
		Cursors:         serving,
		HistoryFloor:    manifest.HistoryFloor,
		FlagSpecVersion: c.specVersion,
		FlagSets:        append([]string(nil), c.flagSets...),
	}, nil
}

const cellSegmentCursorPrefix = "segment:"

func (c *cellRuntime) newCandidateStores(db *persistent.BoltDBWrapper) cellCandidateStores {
	flags, ruleBased, segments := newProxyStorages(db, c.logger, &pconf.Main{FlagSetsFilter: c.flagSets}, true)
	return cellCandidateStores{db: db, flags: flags, ruleBased: ruleBased, segments: segments, largeSegments: inmemory.NewLargeSegmentsStorage()}
}

// populateCandidate applies upstream changes to the private stores and returns the complete committed cursors. A
// segment that cannot be fetched fails the whole candidate, so a flag never publishes without its segments.
func (c *cellRuntime) populateCandidate(ctx context.Context, stores cellCandidateStores, observation *cellObservation) (storage.GenerationCursors, error) {
	telemetry, err := commonsinmemory.NewTelemetryStorage()
	if err != nil {
		return storage.GenerationCursors{}, c.refreshFailure("telemetry", err)
	}
	ruleBuilder := grammar.NewRuleBuilder(stores.segments, stores.ruleBased, stores.largeSegments,
		adminCommon.ProxyFeatureFlagsRules, adminCommon.ProducerRuleBasedSegmentRules, c.logger, nil)
	monitor := &staticAppMonitor{}
	splitSync := caching.NewCacheAwareSplitSync(stores.flags, stores.ruleBased,
		&replayFlagFetcher{SplitFetcher: c.source.fetcher, observation: observation}, c.logger, telemetry,
		discardCacheFlusher{}, monitor, flagsets.NewFlagSetFilter(c.flagSets), c.specVersion, ruleBuilder)
	if _, err := splitSync.SynchronizeSplits(nil); err != nil {
		return storage.GenerationCursors{}, c.refreshFailure("flags", err)
	}
	segmentSync := caching.NewCacheAwareSegmentSync(stores.flags, stores.segments, stores.ruleBased,
		&replaySegmentFetcher{SegmentFetcher: c.upstream.SegmentFetcher, observation: observation}, c.logger, telemetry,
		discardCacheFlusher{}, monitor)
	names := referencedSegmentNames(stores)
	cursors := storage.GenerationCursors{Segments: make(map[string]int64, len(names)), LargeSegments: map[string]int64{}}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return storage.GenerationCursors{}, err
		}
		if _, err := segmentSync.SynchronizeSegment(name, nil); err != nil {
			return storage.GenerationCursors{}, c.refreshFailure("segment", err)
		}
		if cursors.Segments[name], err = stores.segments.ChangeNumber(name); err != nil {
			return storage.GenerationCursors{}, c.refreshFailure("segment cursor", err)
		}
	}
	if cursors.Splits, err = stores.flags.ChangeNumber(); err != nil {
		return storage.GenerationCursors{}, c.refreshFailure("flag cursor", err)
	}
	if cursors.RuleBasedSegments, err = stores.ruleBased.ChangeNumber(); err != nil {
		return storage.GenerationCursors{}, c.refreshFailure("rule-based segment cursor", err)
	}
	return cursors, nil
}

func referencedSegmentNames(stores cellCandidateStores) []string {
	seen := map[string]struct{}{}
	for _, set := range []interface{ List() []interface{} }{stores.flags.SegmentNames(), stores.ruleBased.Segments()} {
		for _, name := range set.List() {
			if text, ok := name.(string); ok {
				seen[text] = struct{}{}
			}
		}
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}
