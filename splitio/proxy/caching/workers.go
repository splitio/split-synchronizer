package caching

import (
	"fmt"
	"sync"
	"time"

	"github.com/splitio/gincache"
	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/engine/grammar"
	"github.com/splitio/go-split-commons/v10/flagsets"
	"github.com/splitio/go-split-commons/v10/healthcheck/application"
	"github.com/splitio/go-split-commons/v10/service"
	"github.com/splitio/go-split-commons/v10/storage"
	"github.com/splitio/go-split-commons/v10/synchronizer/worker/largesegment"
	"github.com/splitio/go-split-commons/v10/synchronizer/worker/segment"
	"github.com/splitio/go-split-commons/v10/synchronizer/worker/split"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
)

type splitUpdateErrorTracker struct {
	err error
}

func (t *splitUpdateErrorTracker) record(err error) {
	if t.err == nil {
		t.err = err
	}
}

type splitTelemetryWithUpdateErrorTracking struct {
	storage.TelemetryRuntimeProducer
	updateErrors *splitUpdateErrorTracker
}

func (t splitTelemetryWithUpdateErrorTracking) RecordSuccessfulSync(resource int, when time.Time) {
	if t.updateErrors.err != nil {
		return
	}
	t.TelemetryRuntimeProducer.RecordSuccessfulSync(resource, when)
}

type splitStorageWithUpdateErrorTracking struct {
	storage.SplitStorage
	updateErrors *splitUpdateErrorTracker
}

func (s splitStorageWithUpdateErrorTracking) Update(toAdd []dtos.SplitDTO, toRemove []dtos.SplitDTO, changeNumber int64) {
	if updater, ok := s.SplitStorage.(interface {
		UpdateWithError([]dtos.SplitDTO, []dtos.SplitDTO, int64) error
	}); ok {
		err := updater.UpdateWithError(toAdd, toRemove, changeNumber)
		if err != nil {
			err = fmt.Errorf("updating feature flags at change number %d: %w", changeNumber, err)
		}
		s.updateErrors.record(err)
		return
	}
	s.SplitStorage.Update(toAdd, toRemove, changeNumber)
}

type ruleBasedStorageWithUpdateErrorTracking struct {
	storage.RuleBasedSegmentsStorage
	updateErrors *splitUpdateErrorTracker
}

func (s ruleBasedStorageWithUpdateErrorTracking) Update(toAdd []dtos.RuleBasedSegmentDTO, toRemove []dtos.RuleBasedSegmentDTO, changeNumber int64) error {
	var err error
	if updater, ok := s.RuleBasedSegmentsStorage.(interface {
		UpdateWithoutLogging([]dtos.RuleBasedSegmentDTO, []dtos.RuleBasedSegmentDTO, int64) error
	}); ok {
		err = updater.UpdateWithoutLogging(toAdd, toRemove, changeNumber)
	} else {
		err = s.RuleBasedSegmentsStorage.Update(toAdd, toRemove, changeNumber)
	}
	if err != nil {
		err = fmt.Errorf("updating rule-based segments at change number %d: %w", changeNumber, err)
	}
	s.updateErrors.record(err)
	return err
}

type splitFetcherWithUpdateErrorTracking struct {
	service.SplitFetcher
	updateErrors *splitUpdateErrorTracker
}

func (f splitFetcherWithUpdateErrorTracking) Fetch(options *service.FlagRequestParams) (dtos.FFResponse, error) {
	if f.updateErrors.err != nil {
		return nil, f.updateErrors.err
	}
	response, err := f.SplitFetcher.Fetch(options)
	if err != nil {
		return response, err
	}
	return ffResponseWithUpdateErrorTracking{FFResponse: response, updateErrors: f.updateErrors}, nil
}

type ffResponseWithUpdateErrorTracking struct {
	dtos.FFResponse
	updateErrors *splitUpdateErrorTracker
}

func (r ffResponseWithUpdateErrorTracking) NeedsAnotherFetch() bool {
	// Pinned commons v10.2.1 breaks fetchUntil when this is true, after both storage updates.
	return r.updateErrors.err != nil || r.FFResponse.NeedsAnotherFetch()
}

// CacheAwareSplitSynchronizer wraps a SplitSynchronizer and flushes cache when an update happens
type CacheAwareSplitSynchronizer struct {
	splitStorage storage.SplitStorage
	rbStorage    storage.RuleBasedSegmentsStorage
	wrapped      split.Updater
	cacheFlusher gincache.CacheFlusher
	// syncMutex must remain held for the whole synchronization: the persistent updater's tracking wrappers
	// share updateErrors, which is reset per call and must not be observed by another synchronization.
	syncMutex    sync.Mutex
	updateErrors splitUpdateErrorTracker
}

// NewCacheAwareSplitSync constructs a split-sync wrapper that evicts cache on updates
func NewCacheAwareSplitSync(
	splitStorage storage.SplitStorage,
	ruleBasedStorage storage.RuleBasedSegmentsStorage,
	splitFetcher service.SplitFetcher,
	logger logging.LoggerInterface,
	runtimeTelemetry storage.TelemetryRuntimeProducer,
	cacheFlusher gincache.CacheFlusher,
	appMonitor application.MonitorProducerInterface,
	flagSetsFilter flagsets.FlagSetFilter,
	specVersion string,
	ruleBuilder grammar.RuleBuilder,
) *CacheAwareSplitSynchronizer {
	synchronizer := &CacheAwareSplitSynchronizer{
		splitStorage: splitStorage,
		rbStorage:    ruleBasedStorage,
		cacheFlusher: cacheFlusher,
	}
	trackedSplitStorage := splitStorageWithUpdateErrorTracking{SplitStorage: splitStorage, updateErrors: &synchronizer.updateErrors}
	trackedRuleBasedStorage := ruleBasedStorageWithUpdateErrorTracking{RuleBasedSegmentsStorage: ruleBasedStorage, updateErrors: &synchronizer.updateErrors}
	trackedFetcher := splitFetcherWithUpdateErrorTracking{SplitFetcher: splitFetcher, updateErrors: &synchronizer.updateErrors}
	trackedTelemetry := splitTelemetryWithUpdateErrorTracking{TelemetryRuntimeProducer: runtimeTelemetry, updateErrors: &synchronizer.updateErrors}
	synchronizer.wrapped = split.NewSplitUpdater(trackedSplitStorage, trackedRuleBasedStorage, trackedFetcher, logger, trackedTelemetry, appMonitor, flagSetsFilter, ruleBuilder, false, specVersion)
	return synchronizer
}

// SynchronizeSplits synchronizes feature flags and if something changes, purges the cache appropriately
func (c *CacheAwareSplitSynchronizer) SynchronizeSplits(till *int64) (*split.UpdateResult, error) {
	c.syncMutex.Lock()
	defer c.syncMutex.Unlock()
	c.updateErrors.err = nil

	previous, _ := c.splitStorage.ChangeNumber()
	previousRB, _ := c.rbStorage.ChangeNumber()

	result, err := c.wrapped.SynchronizeSplits(till)
	if err != nil {
		return nil, err
	}
	err = c.updateErrors.err
	current, _ := c.splitStorage.ChangeNumber()
	currentRB, _ := c.rbStorage.ChangeNumber()
	if current > previous || (previous != -1 && current == -1) || currentRB > previousRB || (previousRB != -1 && currentRB == -1) {
		// if the changenumber was updated, evict splitChanges responses from cache
		c.cacheFlusher.EvictBySurrogate(SplitSurrogate)
	}
	if err != nil {
		return nil, err
	}
	return result, nil
}

// LocalKill kills a feature flag locally and purges splitChanges entries from the http cache
func (c *CacheAwareSplitSynchronizer) LocalKill(splitName string, defaultTreatment string, changeNumber int64) {
	c.wrapped.LocalKill(splitName, defaultTreatment, changeNumber)
	// Since a feature flag was killed, unconditionally flush all feature flag changes
	c.cacheFlusher.EvictBySurrogate(SplitSurrogate)
}

// SynchronizeFeatureFlags synchronizes feature flags and if something changes, purges the cache appropriately
func (c *CacheAwareSplitSynchronizer) SynchronizeFeatureFlags(ffChange *dtos.SplitChangeUpdate) (*split.UpdateResult, error) {
	c.syncMutex.Lock()
	defer c.syncMutex.Unlock()
	c.updateErrors.err = nil

	previous, _ := c.splitStorage.ChangeNumber()
	previousRB, _ := c.rbStorage.ChangeNumber()

	result, err := c.wrapped.SynchronizeFeatureFlags(ffChange)
	if err != nil {
		if result == nil {
			// SynchronizerImpl reads result references before returning the error.
			result = &split.UpdateResult{}
		}
		return result, err
	}
	err = c.updateErrors.err
	current, _ := c.splitStorage.ChangeNumber()
	currentRB, _ := c.rbStorage.ChangeNumber()
	if current > previous || (previous != -1 && current == -1) || currentRB > previousRB || (previousRB != -1 && currentRB == -1) {
		// if the changenumber was updated, evict splitChanges responses from cache
		c.cacheFlusher.EvictBySurrogate(SplitSurrogate)
	}
	if err != nil {
		if result == nil {
			// SynchronizerImpl reads result references before returning the error.
			result = &split.UpdateResult{}
		}
		return result, err
	}
	return result, nil
}

type cursorAdvancingSegmentFetcher struct {
	wrapped          service.SegmentFetcher
	storage          storage.SegmentStorage
	suppressErrorLog bool
}

func (f cursorAdvancingSegmentFetcher) Fetch(name string, options *service.SegmentRequestParams) (*dtos.SegmentChangesDTO, error) {
	changes, err := f.wrapped.Fetch(name, options)
	if err != nil || (changes.Since != -1 && changes.Till <= changes.Since && len(changes.Added) == 0 && len(changes.Removed) == 0) {
		return changes, err
	}

	// The commons updater discards storage errors. Commit every page here so a failure is returned from Fetch
	// instead of leaving the cursor unchanged and repeatedly requesting the same page. Incremental empty pages
	// also need this write because commons skips them while reading the storage cursor before its next request.
	toAdd := set.NewSet()
	for _, key := range changes.Added {
		toAdd.Add(key)
	}
	toRemove := set.NewSet()
	for _, key := range changes.Removed {
		toRemove.Add(key)
	}
	update := f.storage.Update
	if f.suppressErrorLog {
		if unlogged, ok := f.storage.(interface {
			UpdateWithoutLogging(string, *set.ThreadUnsafeSet, *set.ThreadUnsafeSet, int64) error
		}); ok {
			// The synchronizer caller logs the returned error; do not emit a second storage error on this path.
			update = unlogged.UpdateWithoutLogging
		}
	}
	if err := update(name, toAdd, toRemove, changes.Till); err != nil {
		return nil, fmt.Errorf("persisting segment page %q at change number %d: %w", name, changes.Till, err)
	}
	return changes, nil
}

// precommittedSegmentStorage prevents commons from repeating a write already committed by its paired fetcher.
// Commons discards Update errors, so this adapter is valid only with cursorAdvancingSegmentFetcher as the sole writer.
type precommittedSegmentStorage struct {
	storage.SegmentStorage
}

func (precommittedSegmentStorage) Update(string, *set.ThreadUnsafeSet, *set.ThreadUnsafeSet, int64) error {
	return nil
}

// CacheAwareSegmentSynchronizer wraps a segment-sync with cache-friendly logic
type CacheAwareSegmentSynchronizer struct {
	wrapped              segment.Updater
	fireAndForgetWrapped segment.Updater
	splitStorage         storage.SplitStorage
	segmentStorage       storage.SegmentStorage
	cacheFlusher         gincache.CacheFlusher
}

// NewCacheAwareSegmentSync constructs a segment sync with one logging owner per production caller.
func NewCacheAwareSegmentSync(
	splitStorage storage.SplitStorage,
	segmentStorage storage.SegmentStorage,
	ruleBasedStorage storage.RuleBasedSegmentsStorage,
	segmentFetcher service.SegmentFetcher,
	logger logging.LoggerInterface,
	runtimeTelemetry storage.TelemetryRuntimeProducer,
	cacheFlusher gincache.CacheFlusher,
	appMonitor application.MonitorProducerInterface,
) *CacheAwareSegmentSynchronizer {
	return newCacheAwareSegmentSync(splitStorage, segmentStorage, ruleBasedStorage, segmentFetcher, logger, runtimeTelemetry, cacheFlusher, appMonitor, false)
}

// NewCacheAwareSegmentSyncForPolling constructs a segment sync for the periodic worker that logs returned errors itself.
func NewCacheAwareSegmentSyncForPolling(
	splitStorage storage.SplitStorage,
	segmentStorage storage.SegmentStorage,
	ruleBasedStorage storage.RuleBasedSegmentsStorage,
	segmentFetcher service.SegmentFetcher,
	logger logging.LoggerInterface,
	runtimeTelemetry storage.TelemetryRuntimeProducer,
	cacheFlusher gincache.CacheFlusher,
	appMonitor application.MonitorProducerInterface,
) *CacheAwareSegmentSynchronizer {
	return newCacheAwareSegmentSync(splitStorage, segmentStorage, ruleBasedStorage, segmentFetcher, logger, runtimeTelemetry, cacheFlusher, appMonitor, true)
}

func newCacheAwareSegmentSync(
	splitStorage storage.SplitStorage,
	segmentStorage storage.SegmentStorage,
	ruleBasedStorage storage.RuleBasedSegmentsStorage,
	segmentFetcher service.SegmentFetcher,
	logger logging.LoggerInterface,
	runtimeTelemetry storage.TelemetryRuntimeProducer,
	cacheFlusher gincache.CacheFlusher,
	appMonitor application.MonitorProducerInterface,
	forPolling bool,
) *CacheAwareSegmentSynchronizer {
	newUpdater := func(suppressErrorLog bool) segment.Updater {
		return segment.NewSegmentUpdater(
			splitStorage,
			precommittedSegmentStorage{SegmentStorage: segmentStorage},
			ruleBasedStorage,
			cursorAdvancingSegmentFetcher{wrapped: segmentFetcher, storage: segmentStorage, suppressErrorLog: suppressErrorLog},
			logger,
			runtimeTelemetry,
			appMonitor,
		)
	}
	synchronizer := &CacheAwareSegmentSynchronizer{
		wrapped:        newUpdater(true),
		cacheFlusher:   cacheFlusher,
		splitStorage:   splitStorage,
		segmentStorage: segmentStorage,
	}
	if !forPolling {
		synchronizer.fireAndForgetWrapped = newUpdater(false)
	}
	return synchronizer
}

// SynchronizeSegment synchronizes a segment and if it was updated, flushes all entries associated with it from the http cache
func (c *CacheAwareSegmentSynchronizer) SynchronizeSegment(name string, till *int64) (*segment.UpdateResult, error) {
	previous, _ := c.segmentStorage.ChangeNumber(name)
	updater := c.wrapped
	if till == nil && c.fireAndForgetWrapped != nil {
		// Streaming supplies till and logs errors. The general synchronizer's nil-till path is fire-and-forget
		// after split or rule-based-segment updates, so storage retains logging for its error-discarding caller.
		updater = c.fireAndForgetWrapped
	}
	result, err := updater.SynchronizeSegment(name, till)
	if err != nil {
		return nil, err
	}
	if current := result.NewChangeNumber; current > previous || (previous != -1 && current == -1) {
		c.cacheFlusher.EvictBySurrogate(MakeSurrogateForSegmentChanges(name))
		c.cacheFlusher.EvictBySurrogate(MembershipsSurrogate)
	}

	// remove individual entries for each affected key
	for idx := range result.UpdatedKeys {
		for _, key := range MakeMySegmentsEntries(result.UpdatedKeys[idx]) {
			c.cacheFlusher.Evict(key)
		}
	}

	return result, err
}

// SynchronizeSegments syncs all the segments cached and purges cache appropriately if needed
func (c *CacheAwareSegmentSynchronizer) SynchronizeSegments() (map[string]segment.UpdateResult, error) {
	// we need to keep track of all change numbers here to see if anything changed
	previousSegmentNames := c.splitStorage.SegmentNames()
	previousCNs := make(map[string]int64, previousSegmentNames.Size())
	for _, name := range previousSegmentNames.List() {
		if strName, ok := name.(string); ok {
			cn, _ := c.segmentStorage.ChangeNumber(strName)
			previousCNs[strName] = cn
		}
	}

	updater := c.wrapped
	if c.fireAndForgetWrapped != nil {
		// Non-polling sync-all callers rely on storage-level failure logging.
		updater = c.fireAndForgetWrapped
	}
	results, err := updater.SynchronizeSegments()
	if err != nil {
		return nil, err
	}
	for segmentName := range results {
		result := results[segmentName]
		ccn := result.NewChangeNumber
		if pcn, _ := previousCNs[segmentName]; ccn > pcn || (pcn > 0 && ccn == -1) {
			// if the segment was updated or the segment was removed, evict it
			c.cacheFlusher.EvictBySurrogate(MakeSurrogateForSegmentChanges(segmentName))
			c.cacheFlusher.EvictBySurrogate(MembershipsSurrogate)
		}

		for idx := range result.UpdatedKeys {
			for _, key := range MakeMySegmentsEntries(result.UpdatedKeys[idx]) {
				c.cacheFlusher.Evict(key)
			}
		}

	}

	return results, err // return original segment sync error
}

// SegmentNames forwards the call to the wrapped sync
func (c *CacheAwareSegmentSynchronizer) SegmentNames() []interface{} {
	return c.wrapped.SegmentNames()
}

// IsSegmentCached forwards the call to the wrapped sync
func (c *CacheAwareSegmentSynchronizer) IsSegmentCached(segmentName string) bool {
	return c.wrapped.IsSegmentCached(segmentName)
}

// CacheAwareLargeSegmentSynchronizer
type CacheAwareLargeSegmentSynchronizer struct {
	wrapped             largesegment.Updater
	largeSegmentStorage storage.LargeSegmentsStorage
	cacheFlusher        gincache.CacheFlusher
	splitStorage        storage.SplitStorage
}

func NewCacheAwareLargeSegmentSync(
	splitStorage storage.SplitStorage,
	largeSegmentStorage storage.LargeSegmentsStorage,
	largeSegmentFetcher service.LargeSegmentFetcher,
	logger logging.LoggerInterface,
	runtimeTelemetry storage.TelemetryRuntimeProducer,
	cacheFlusher gincache.CacheFlusher,
	appMonitor application.MonitorProducerInterface,
) *CacheAwareLargeSegmentSynchronizer {
	return &CacheAwareLargeSegmentSynchronizer{
		wrapped:             largesegment.NewLargeSegmentUpdater(splitStorage, largeSegmentStorage, largeSegmentFetcher, logger, runtimeTelemetry, appMonitor),
		cacheFlusher:        cacheFlusher,
		largeSegmentStorage: largeSegmentStorage,
		splitStorage:        splitStorage,
	}
}

func (c *CacheAwareLargeSegmentSynchronizer) SynchronizeLargeSegment(name string, till *int64) (*int64, error) {
	previous := c.largeSegmentStorage.ChangeNumber(name)
	newCN, err := c.wrapped.SynchronizeLargeSegment(name, till)
	if err != nil {
		return nil, err
	}

	c.evictByLargeSegmentSurrogate(previous, *newCN)

	return newCN, err
}

func (c *CacheAwareLargeSegmentSynchronizer) SynchronizeLargeSegments() (map[string]*int64, error) {
	previousLargeSegmentNames := c.splitStorage.LargeSegmentNames()
	previousCNs := make(map[string]int64, previousLargeSegmentNames.Size())
	for _, name := range previousLargeSegmentNames.List() {
		if strName, ok := name.(string); ok {
			cn := c.largeSegmentStorage.ChangeNumber(strName)
			previousCNs[strName] = cn
		}
	}

	results, err := c.wrapped.SynchronizeLargeSegments()
	if err != nil {
		return nil, err
	}
	for name, currentCN := range results {
		c.evictByLargeSegmentSurrogate(previousCNs[name], *currentCN)
	}

	return results, err
}

func (c *CacheAwareLargeSegmentSynchronizer) IsCached(name string) bool {
	return c.wrapped.IsCached(name)
}

func (c *CacheAwareLargeSegmentSynchronizer) SynchronizeLargeSegmentUpdate(lsRFDResponseDTO *dtos.LargeSegmentRFDResponseDTO) (*int64, error) {
	previous := c.largeSegmentStorage.ChangeNumber(lsRFDResponseDTO.Name)
	newCN, err := c.wrapped.SynchronizeLargeSegmentUpdate(lsRFDResponseDTO)
	if err != nil {
		return nil, err
	}

	c.evictByLargeSegmentSurrogate(previous, *newCN)

	return newCN, err
}

func (c *CacheAwareLargeSegmentSynchronizer) evictByLargeSegmentSurrogate(previousCN int64, currentCN int64) {
	if currentCN > previousCN || currentCN == -1 {
		c.cacheFlusher.EvictBySurrogate(MembershipsSurrogate)
	}
}
