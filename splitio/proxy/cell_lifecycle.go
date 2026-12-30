package proxy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"sync"
	"time"

	adminCommon "github.com/splitio/split-synchronizer/v5/splitio/admin/common"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/caching"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/engine/grammar"
	"github.com/splitio/go-split-commons/v10/flagsets"
	"github.com/splitio/go-split-commons/v10/service"
	cmnStorage "github.com/splitio/go-split-commons/v10/storage"
	commonsinmemory "github.com/splitio/go-split-commons/v10/storage/inmemory"
	inmemory "github.com/splitio/go-split-commons/v10/storage/inmemory/mutexmap"
)

type cellRefreshCoordinator struct {
	mutex    sync.Mutex
	running  bool
	runAgain bool
	done     chan struct{}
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
		if err := ctx.Err(); err != nil {
			return err
		}
		return errCellRefreshCoalesced
	}
	c.running = true
	c.done = make(chan struct{})
	c.mutex.Unlock()

	for {
		err := refresh(ctx)
		runAgain, contextErr := c.finishFlight(ctx)
		if !runAgain {
			if err != nil {
				return err
			}
			return contextErr
		}
	}
}

// cellManifestSchema is the generation manifest schema written by this runtime.
const cellManifestSchema = 1

// errCellRefreshCoalesced reports a worker tick folded into an active flight without observing its result.
var errCellRefreshCoalesced = errors.New("cell refresh coalesced")

// doImport runs one non-coalescible import and preserves one requested follow-up refresh.
func (c *cellRefreshCoordinator) doImport(ctx context.Context, importFlight, refreshFlight func(context.Context) error) error {
	if ctx == nil {
		return errors.New("cell import requires a context")
	}
	if importFlight == nil || refreshFlight == nil {
		return errors.New("cell import requires delegates")
	}
	for {
		c.mutex.Lock()
		if !c.running {
			c.running = true
			c.done = make(chan struct{})
			c.mutex.Unlock()
			break
		}
		done := c.done
		c.mutex.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	result := importFlight(ctx)
	for {
		runAgain, contextErr := c.finishFlight(ctx)
		if !runAgain {
			if result != nil {
				return result
			}
			return contextErr
		}
		if err := refreshFlight(ctx); result == nil {
			result = err
		}
	}
}

// finishFlight ends the running flight unless a rerun was requested and the context is still live.
func (c *cellRefreshCoordinator) finishFlight(ctx context.Context) (runAgain bool, contextErr error) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	contextErr = ctx.Err()
	if contextErr != nil || !c.runAgain {
		c.running = false
		c.runAgain = false
		close(c.done)
		c.done = nil
		return false, contextErr
	}
	c.runAgain = false
	return true, nil
}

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
	err := c.refreshFlight(ctx)
	var cleanupErr *postPublicationCleanupError
	if errors.As(err, &cleanupErr) {
		c.logger.Warning(fmt.Sprintf("cell %q retired-store cleanup failed after publication", c.entry.Reference()))
		err = nil
	}
	c.health.record(err, c.now())
	c.owner.metrics.RecordRefreshTransition(c.entry.Reference(), err)
	return err
}

func (c *cellRuntime) refreshFlight(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.health.restartRequired() {
		return c.refreshFailure("restart required", errCellRestartRequired)
	}
	if c.pending != nil {
		if done, err := c.reconcilePending(ctx); done {
			return err
		}
	}
	state, err := c.readDurable()
	if err != nil {
		return c.refreshFailure("durable state", err)
	}
	servingNumber, serving := c.servingGenerationNumber()
	if state.present {
		servingBehind := !serving
		if serving {
			if servingNumber < 0 {
				return c.refreshFailure("serving generation", errors.New("generation must not be negative"))
			}
			servingBehind = uint64(servingNumber) < state.manifest.Generation //nolint:gosec // checked non-negative above
		}
		if servingBehind {
			if err := c.restoreDurable(ctx, state.manifest); err != nil {
				return err
			}
		}
	}
	candidate, err := c.generations.TryStartCandidate()
	if err != nil {
		return c.refreshFailure("candidate", err)
	}
	observation, err := c.observe(ctx, state)
	if err != nil {
		candidate.Abort()
		return c.refreshFailure("fetch", err)
	}
	if !observation.changed {
		candidate.Abort()
		return nil
	}
	spec, err := c.buildAndCommit(ctx, state, observation)
	if err != nil {
		candidate.Abort()
		return err
	}
	if err := candidate.Publish(spec); err != nil {
		return c.refreshFailure("publish", err)
	}
	return nil
}

func (c *cellRuntime) hasServingGeneration() bool {
	_, serving := c.servingGenerationNumber()
	return serving
}

func (c *cellRuntime) servingGenerationNumber() (int64, bool) {
	pin, err := c.generations.Pin()
	if err != nil {
		return 0, false
	}
	defer func() { _ = pin.Release() }()
	snapshot, err := pin.Snapshot()
	if err != nil {
		return 0, false
	}
	return snapshot.Identity.Number, true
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
		segmentErrors:  make(map[string]error),
		changed:        !state.present,
	}
	flagOptions := service.MakeFlagRequestParams().
		WithChangeNumber(cursors.Splits).
		WithChangeNumberRB(cursors.RuleBasedSegments).
		WithSpecVersion(new(c.specVersion))
	flags, err := callWithContext(ctx, func() (dtos.FFResponse, error) {
		return c.source.fetcher.Fetch(flagOptions)
	})
	if err != nil {
		return nil, err
	}
	if err := validateFlagObservation(flags, flagOptions); err != nil {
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
		segmentOptions := service.MakeSegmentRequestParams().WithChangeNumber(since)
		changes, err := callWithContext(ctx, func() (*dtos.SegmentChangesDTO, error) {
			return c.upstream.SegmentFetcher.Fetch(name, segmentOptions)
		})
		if err != nil {
			observation.segmentErrors[name] = err
			observation.segmentSince[name] = since
			observation.changed = true
			continue
		}
		if err := validateSegmentObservation(name, since, changes); err != nil {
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
	largeSegments cmnStorage.LargeSegmentsStorage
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
	segments := persistent.NewSegmentChangesCollection(db, c.logger)
	if err := segments.PruneUnreferenced(referencedSegmentNames(stores)); err != nil {
		return GenerationSpec{}, errors.Join(c.refreshFailure("segment prune", err), db.Discard())
	}
	stores = c.newCandidateStores(db)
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
	spec := c.generationSpec(state.next, manifest, stores, db, cursors)
	if err := validateGenerationScope(spec); err != nil {
		return GenerationSpec{}, errors.Join(c.refreshFailure("generation scope", err), persistence.Discard())
	}
	if err := c.commit(ctx, persistence, c.entry.BoltPath(), manifest); err != nil {
		if errors.Is(err, storage.ErrCandidatePersistenceStale) {
			c.pending = &cellPendingCommit{spec: spec, manifest: manifest, persistence: persistence}
			return GenerationSpec{}, c.refreshFailure("durable commit", err)
		}
		return GenerationSpec{}, errors.Join(c.refreshFailure("durable commit", err), persistence.Discard())
	}
	return spec, nil
}

const cellSegmentCursorPrefix = "segment:"

func (c *cellRuntime) newCandidateStores(db *persistent.BoltDBWrapper) cellCandidateStores {
	flags, ruleBased, segments := newProxyStorages(db, c.logger, &pconf.Main{FlagSetsFilter: c.flagSets}, true)
	return cellCandidateStores{db: db, flags: flags, ruleBased: ruleBased, segments: segments, largeSegments: newOrderedLargeSegmentsStorage(inmemory.NewLargeSegmentsStorage())}
}

type orderedLargeSegmentsStorage struct {
	cmnStorage.LargeSegmentsStorage
}

func newOrderedLargeSegmentsStorage(delegate cmnStorage.LargeSegmentsStorage) cmnStorage.LargeSegmentsStorage {
	return &orderedLargeSegmentsStorage{LargeSegmentsStorage: delegate}
}

func (s *orderedLargeSegmentsStorage) LargeSegmentsForUser(user string) []string {
	names := slices.Clone(s.LargeSegmentsStorage.LargeSegmentsForUser(user))
	slices.Sort(names)
	return names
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
		&replayFlagFetcher{ctx: ctx, SplitFetcher: c.source.fetcher, observation: observation}, c.logger, telemetry,
		discardCacheFlusher{}, monitor, flagsets.NewFlagSetFilter(c.flagSets), c.specVersion, ruleBuilder)
	if _, err := splitSync.SynchronizeSplits(nil); err != nil {
		return storage.GenerationCursors{}, c.refreshFailure("flags", err)
	}
	segmentSync := caching.NewCacheAwareSegmentSync(stores.flags, stores.segments, stores.ruleBased,
		&replaySegmentFetcher{ctx: ctx, SegmentFetcher: c.upstream.SegmentFetcher, observation: observation}, c.logger, telemetry,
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

const (
	cellClassFlags     = "flags"
	cellClassRuleBased = "ruleBasedSegments"
	cellClassSegments  = "segments"
)

// CellHealth is the detached health of one cell. LastError is a bounded stage message, never an upstream payload.
type CellHealth struct {
	CellReference   string
	Ready           bool
	Degraded        bool
	RestartRequired bool
	LastError       string
	LastSuccess     map[string]time.Time
}

type cellHealthState struct {
	mutex               sync.Mutex
	lastError           string
	lastSuccess         map[string]time.Time
	degraded            bool
	restartRequiredFlag bool
}

// record stores the outcome of one refresh. Only a fully successful refresh advances the per-class success times.
func (h *cellHealthState) record(err error, now time.Time) {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	if err != nil {
		h.lastError = err.Error()
		return
	}
	h.lastError = ""
	h.lastSuccess = map[string]time.Time{cellClassFlags: now, cellClassRuleBased: now, cellClassSegments: now}
}

func (h *cellHealthState) restartRequired() bool {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	return h.restartRequiredFlag
}

func (h *cellHealthState) markRestartRequired() {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	h.degraded, h.restartRequiredFlag = true, true
}

// Health returns the detached health of every cell in configuration order. A cell is ready exactly when it holds a
// complete generation, so a stale generation stays ready after a later failure.
func (r *MultiEnvironmentRuntime) Health() []CellHealth {
	if r == nil {
		return nil
	}
	healths := make([]CellHealth, 0, len(r.order))
	for _, reference := range r.order {
		cell := r.cells[reference]
		cell.health.mutex.Lock()
		health := CellHealth{
			CellReference:   reference,
			Degraded:        cell.health.degraded,
			RestartRequired: cell.health.restartRequiredFlag,
			LastError:       cell.health.lastError,
			LastSuccess:     make(map[string]time.Time, len(cell.health.lastSuccess)),
		}
		for class, at := range cell.health.lastSuccess {
			health.LastSuccess[class] = at
		}
		cell.health.mutex.Unlock()
		health.Ready = cell.hasServingGeneration() && !health.RestartRequired
		healths = append(healths, health)
	}
	return healths
}

func (c *cellRuntime) generationSpec(number int64, manifest storage.GenerationManifest, stores cellCandidateStores, db *persistent.BoltDBWrapper, cursors storage.GenerationCursors) GenerationSpec {
	serving := map[string]int64{cellFlagsStore: cursors.Splits, cellRuleBasedStore: cursors.RuleBasedSegments}
	for name, cursor := range cursors.Segments {
		serving[cellSegmentCursorPrefix+name] = cursor
	}
	expectedCursors := []string{cellFlagsStore, cellRuleBasedStore}
	for _, name := range referencedSegmentNames(stores) {
		expectedCursors = append(expectedCursors, cellSegmentCursorPrefix+name)
	}
	return GenerationSpec{
		Identity: GenerationIdentity{CellReference: c.entry.Reference(), EnvironmentID: c.entry.EnvironmentID(), Number: number},
		Stores: map[string]*GenerationStore{
			cellFlagsStore:         NewGenerationStore(stores.flags, nil),
			cellRuleBasedStore:     NewGenerationStore(stores.ruleBased, nil),
			cellSegmentsStore:      NewGenerationStore(stores.segments, nil),
			cellLargeSegmentsStore: NewGenerationStore(stores.largeSegments, nil),
			cellDatabaseStore:      NewGenerationStore(db, db.Discard),
		},
		ExpectedStores: []string{
			cellFlagsStore,
			cellRuleBasedStore,
			cellSegmentsStore,
			cellLargeSegmentsStore,
			cellDatabaseStore,
		},
		Cursors:         serving,
		ExpectedCursors: expectedCursors,
		HistoryFloor:    manifest.HistoryFloor,
		FlagSpecVersion: c.specVersion,
		FlagSets:        append([]string(nil), c.flagSets...),
	}
}

// defaultCellFlightDeadline bounds one whole refresh flight: observation, fetch, build, commit and publish.
const defaultCellFlightDeadline = 5 * time.Minute

var errCellRestartRequired = errors.New("cell requires a restart")

type cellCommitFunc func(ctx context.Context, persistence *storage.CandidatePersistence, path string, manifest storage.GenerationManifest) error

func commitCellCandidate(ctx context.Context, persistence *storage.CandidatePersistence, path string, manifest storage.GenerationManifest) error {
	return persistence.CommitIncremental(ctx, path, manifest)
}

// cellPendingCommit is a complete candidate whose durable commit ended with an unknown outcome.
type cellPendingCommit struct {
	spec        GenerationSpec
	manifest    storage.GenerationManifest
	persistence *storage.CandidatePersistence
}

// runFlight runs one refresh under the process admission and the single whole-flight deadline of the cell.
func (c *cellRuntime) runFlight(ctx context.Context) error {
	return c.fetchAdmission.RunSerial(ctx, &c.flight, 1, c.maxFlight, c.refresh)
}

func (c *cellRuntime) dropPending() error {
	if c.pending == nil {
		return nil
	}
	persistence := c.pending.persistence
	c.pending = nil
	return persistence.Discard()
}

// reconcilePending re-reads the durable manifest after an unknown commit outcome and runs before any later write.
// It reports whether the flight is complete; false means the old outcome was verified as not applied.
func (c *cellRuntime) reconcilePending(ctx context.Context) (bool, error) {
	pending := c.pending
	state, err := c.readDurable()
	if err != nil {
		c.health.markRestartRequired()
		return true, c.refreshFailure("reconcile", err)
	}
	switch {
	case state.present && sameCommittedState(state.manifest, pending.manifest):
		err := c.commit(ctx, pending.persistence, c.entry.BoltPath(), pending.manifest)
		if err != nil && !errors.Is(err, storage.ErrCandidatePersistenceUnchanged) {
			var pathError *os.PathError
			retryable := errors.Is(err, storage.ErrCandidatePersistenceStale) ||
				errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &pathError)
			if !retryable {
				c.health.markRestartRequired()
			}
			return true, c.refreshFailure("durable reconcile", err)
		}
		candidate, err := c.generations.TryStartCandidate()
		if err != nil {
			return true, c.refreshFailure("candidate", err)
		}
		if err := candidate.Publish(pending.spec); err != nil {
			return true, c.handleImportPublishFailure(pending.persistence, err)
		}
		c.pending = nil
		return true, nil
	case !state.present || state.manifest.Generation < pending.manifest.Generation:
		if err := c.dropPending(); err != nil {
			return true, c.refreshFailure("pending discard", err)
		}
		return false, nil
	default:
		c.health.markRestartRequired()
		return true, c.refreshFailure("reconcile", errors.New("durable generation diverges from the candidate"))
	}
}

func sameCommittedState(left, right storage.GenerationManifest) bool {
	return left.Generation == right.Generation && left.CellID == right.CellID &&
		left.Cursors.Splits == right.Cursors.Splits && left.Cursors.RuleBasedSegments == right.Cursors.RuleBasedSegments &&
		maps.Equal(left.Cursors.Segments, right.Cursors.Segments)
}

// restoreDurable publishes the committed durable generation as the serving generation without any upstream call.
// The manifest identity must match the configured cell exactly, otherwise nothing is published.
func (c *cellRuntime) restoreDurable(ctx context.Context, manifest storage.GenerationManifest) error {
	environment := c.entry.EnvironmentID()
	if err := storage.ValidateGenerationManifestIdentity(manifest, c.entry.Reference(), environment, environment, c.specVersion, c.flagSets); err != nil {
		return c.refreshFailure("restore identity", err)
	}
	durable, err := newBoltWrapper(c.entry.BoltPath(), nil)
	if err != nil {
		return c.refreshFailure("restore open", err)
	}
	db, cloneErr := cloneCellDatabase(durable)
	if err := errors.Join(cloneErr, durable.Discard()); err != nil {
		if db != nil {
			err = errors.Join(err, db.Discard())
		}
		return c.refreshFailure("restore read", err)
	}
	candidate, err := c.generations.TryStartCandidate()
	if err != nil {
		return errors.Join(c.refreshFailure("restore candidate", err), db.Discard())
	}
	if manifest.Generation > math.MaxInt64 {
		candidate.Abort()
		return errors.Join(c.refreshFailure("restore generation", errors.New("generation exceeds int64")), db.Discard())
	}
	stores := c.newCandidateStores(db)
	spec := c.generationSpec(int64(manifest.Generation), manifest, stores, db, manifest.Cursors)
	if err := validateGenerationScope(spec); err != nil {
		candidate.Abort()
		return errors.Join(c.refreshFailure("restore scope", err), db.Discard())
	}
	persistence, err := storage.NewCandidatePersistence(db)
	if err != nil {
		candidate.Abort()
		return errors.Join(c.refreshFailure("restore ownership", err), db.Discard())
	}
	if err := c.commit(ctx, persistence, c.entry.BoltPath(), manifest); err != nil && !errors.Is(err, storage.ErrCandidatePersistenceUnchanged) {
		candidate.Abort()
		if errors.Is(err, storage.ErrCandidatePersistenceStale) {
			c.pending = &cellPendingCommit{spec: spec, manifest: manifest, persistence: persistence}
			return c.refreshFailure("restore sync", err)
		}
		return errors.Join(c.refreshFailure("restore sync", err), persistence.Discard())
	}
	if err := candidate.Publish(spec); err != nil {
		return c.refreshFailure("restore publish", err)
	}
	return nil
}

// CellSchedule drives the per-cell refresh workers. Timers and jitter are injectable so tests never sleep.
type CellSchedule struct {
	Interval   time.Duration
	MaxBackoff time.Duration
	NewTimer   func(time.Duration) roleTimer
	Jitter     func(max time.Duration) time.Duration
}

type stdRoleTimer struct{ timer *time.Timer }

func (t stdRoleTimer) C() <-chan time.Time { return t.timer.C }
func (t stdRoleTimer) Stop() bool          { return t.timer.Stop() }

func (s CellSchedule) withDefaults() CellSchedule {
	if s.NewTimer == nil {
		s.NewTimer = func(d time.Duration) roleTimer { return stdRoleTimer{timer: time.NewTimer(d)} }
	}
	if s.Jitter == nil {
		s.Jitter = func(max time.Duration) time.Duration {
			if max <= 0 {
				return 0
			}
			return rand.N(max + 1) //nolint:gosec // scheduling jitter, not security sensitive
		}
	}
	return s
}

func (s CellSchedule) validate() error {
	if s.Interval <= 0 {
		return errors.New("cell schedule: interval must be positive")
	}
	if s.MaxBackoff < s.Interval {
		return errors.New("cell schedule: maxBackoff must not be below the interval")
	}
	return nil
}

// delay is the wait before the next flight: the interval doubled per consecutive failure, plus jitter of at most half
// of it, and never more than MaxBackoff.
func (s CellSchedule) delay(failures int) time.Duration {
	base := s.Interval
	for i := 0; i < failures && base < s.MaxBackoff; i++ {
		base *= 2
	}
	base = min(base, s.MaxBackoff)
	jitter := min(max(s.Jitter(base/2), 0), base/2)
	return min(base+jitter, s.MaxBackoff)
}

// Start validates and admits every cell before launching one worker per cell. Initial flights run independently:
// a failed initial flight is recorded in that cell's health and never stops siblings or fails Start.
func (r *MultiEnvironmentRuntime) Start(ctx context.Context, schedule CellSchedule) error {
	if r == nil {
		return errors.New("multi-environment runtime is not configured")
	}
	if ctx == nil {
		return errors.New("cell start requires a context")
	}
	schedule = schedule.withDefaults()
	if err := schedule.validate(); err != nil {
		return err
	}
	workerCtx, workerCancel := mergeCellContexts(r.ctx, ctx)
	r.lifecycleMu.Lock()
	if r.closed || r.started {
		r.lifecycleMu.Unlock()
		workerCancel()
		return errors.New("multi-environment runtime cannot be started")
	}
	if err := workerCtx.Err(); err != nil {
		r.lifecycleMu.Unlock()
		workerCancel()
		return err
	}
	r.lifecycleMu.Unlock()

	for range r.order {
		release, err := r.fetchAdmission.Acquire(workerCtx, 1)
		if err != nil {
			workerCancel()
			return err
		}
		release()
	}

	r.lifecycleMu.Lock()
	defer r.lifecycleMu.Unlock()
	if r.closed || r.started {
		workerCancel()
		return errors.New("multi-environment runtime cannot be started")
	}
	if err := workerCtx.Err(); err != nil {
		workerCancel()
		return err
	}
	r.started = true
	r.workerCancel = workerCancel
	for _, reference := range r.order {
		r.workerCount++
		r.workers.Add(1)
		go r.cellWorker(workerCtx, r.cells[reference], schedule)
	}
	return nil
}

func (r *MultiEnvironmentRuntime) cellWorker(ctx context.Context, cell *cellRuntime, schedule CellSchedule) {
	defer func() {
		r.lifecycleMu.Lock()
		r.workerCount--
		r.lifecycleMu.Unlock()
		r.workers.Done()
	}()
	failures := 0
	failed := false
	for {
		err := r.runCellFlight(ctx, cell)
		if ctx.Err() == nil && !errors.Is(err, errCellRefreshCoalesced) {
			if err != nil {
				failures++
				if !failed {
					cell.logger.Error(err.Error())
				}
				failed = true
			} else {
				if failed {
					cell.logger.Info(fmt.Sprintf("cell %q refresh recovered", cell.entry.Reference()))
				}
				failed = false
				failures = 0
			}
		}
		timer := schedule.NewTimer(schedule.delay(failures))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C():
		}
	}
}

// Trigger requests one refresh of the cell, for example after a push notification. Concurrent requests during a
// flight set the single run-again flag instead of starting a second flight.
func (r *MultiEnvironmentRuntime) Trigger(ctx context.Context, reference string) error {
	cell, err := r.resolve(reference)
	if err != nil {
		return err
	}
	err = r.runCellFlight(ctx, cell)
	if errors.Is(err, errCellRefreshCoalesced) {
		return nil
	}
	return err
}

func mergeCellContexts(runtimeCtx, callerCtx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(callerCtx)
	stop := context.AfterFunc(runtimeCtx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

func (r *MultiEnvironmentRuntime) runCellFlight(ctx context.Context, cell *cellRuntime) error {
	return r.runCellOperation(ctx, cell, func(flightCtx context.Context) error {
		return cell.coordinator.do(flightCtx, cell.runFlight)
	})
}

func (r *MultiEnvironmentRuntime) runCellOperation(ctx context.Context, cell *cellRuntime, operation func(context.Context) error) error {
	if ctx == nil {
		return errors.New("cell operation requires a context")
	}
	flightCtx, cancel := mergeCellContexts(r.ctx, ctx)
	r.lifecycleMu.Lock()
	if r.closed {
		r.lifecycleMu.Unlock()
		cancel()
		return fmt.Errorf("cell %q: runtime is closed", cell.entry.Reference())
	}
	r.workers.Add(1)
	r.workerCount++
	r.lifecycleMu.Unlock()
	defer func() {
		cancel()
		r.lifecycleMu.Lock()
		r.workerCount--
		r.lifecycleMu.Unlock()
		r.workers.Done()
	}()
	return operation(flightCtx)
}
