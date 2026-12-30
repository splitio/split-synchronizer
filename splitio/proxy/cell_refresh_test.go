package proxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"

	"github.com/splitio/go-split-commons/v10/conf"
	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/service"
	cmnStorage "github.com/splitio/go-split-commons/v10/storage"
	inmemory "github.com/splitio/go-split-commons/v10/storage/inmemory/mutexmap"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestRefreshCoalescesConcurrentTicksPerCell(t *testing.T) {
	coordinator := &cellRefreshCoordinator{}
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	var active atomic.Int32
	var maximum atomic.Int32
	refresh := func(ctx context.Context) error {
		current := active.Add(1)
		defer active.Add(-1)
		for observed := maximum.Load(); current > observed && !maximum.CompareAndSwap(observed, current); observed = maximum.Load() {
		}
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	firstDone := make(chan error, 1)
	go func() { firstDone <- coordinator.do(context.Background(), refresh) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first refresh did not start")
	}
	for i := 0; i < 6; i++ {
		require.ErrorIs(t, coordinator.do(context.Background(), refresh), errCellRefreshCoalesced)
	}
	require.Eventually(t, func() bool {
		coordinator.mutex.Lock()
		defer coordinator.mutex.Unlock()
		return coordinator.runAgain
	}, time.Second, time.Millisecond)
	close(release)
	select {
	case err := <-firstDone:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("coalesced refresh did not finish")
	}
	require.Equal(t, int32(2), calls.Load(), "repeated signals produce exactly one follow-up")
	require.Equal(t, int32(1), maximum.Load(), "cell flights never overlap")
	coordinator.mutex.Lock()
	require.False(t, coordinator.running)
	require.False(t, coordinator.runAgain)
	coordinator.mutex.Unlock()

	t.Run("failing flight preserves exactly one run again", func(t *testing.T) {
		coordinator := &cellRefreshCoordinator{}
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		var active atomic.Int32
		var maximum atomic.Int32
		refresh := func(ctx context.Context) error {
			current := active.Add(1)
			defer active.Add(-1)
			for observed := maximum.Load(); current > observed && !maximum.CompareAndSwap(observed, current); observed = maximum.Load() {
			}
			if calls.Add(1) == 1 {
				close(started)
				<-release
				return errors.New("injected flight failure")
			}
			return nil
		}
		done := make(chan error, 1)
		go func() { done <- coordinator.do(context.Background(), refresh) }()
		<-started
		require.ErrorIs(t, coordinator.do(context.Background(), refresh), errCellRefreshCoalesced)
		require.ErrorIs(t, coordinator.do(context.Background(), refresh), errCellRefreshCoalesced)
		close(release)
		require.NoError(t, <-done)
		require.Equal(t, int32(2), calls.Load(), "a signal during a failing flight causes one later flight")
		require.Equal(t, int32(1), maximum.Load(), "the later flight never overlaps")
	})

	t.Run("independent background trigger is canceled and joined by close", func(t *testing.T) {
		assertCloseCancelsAndJoinsFlight(t, false)
	})
	t.Run("initial flight is canceled and joined by close", func(t *testing.T) {
		assertCloseCancelsAndJoinsFlight(t, true)
	})
}

func assertCloseCancelsAndJoinsFlight(t *testing.T, initial bool) {
	t.Helper()
	runtime, _ := newRefreshRuntime(t)
	cell, err := runtime.resolve("cell-a")
	require.NoError(t, err)
	started := make(chan context.Context, 1)
	canceled := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseCommit := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseCommit)
	cell.commit = func(ctx context.Context, _ *storage.CandidatePersistence, _ string, _ storage.GenerationManifest) error {
		started <- ctx
		select {
		case <-ctx.Done():
			close(canceled)
		case <-release:
			return errors.New("commit exited without runtime cancellation")
		}
		<-release
		return ctx.Err()
	}
	flightResult := make(chan error, 1)
	startResult := make(chan error, 1)
	if initial {
		go func() { startResult <- runtime.Start(context.Background(), fastSchedule(make(chan time.Duration, 8))) }()
	} else {
		go func() { flightResult <- runtime.Trigger(context.Background(), "cell-a") }()
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("flight did not reach commit")
	}
	closeResult := make(chan error, 1)
	go func() { closeResult <- runtime.Close() }()
	select {
	case <-canceled:
	case <-time.After(time.Second):
		releaseCommit()
		t.Fatal("Close did not cancel the independent flight")
	}
	select {
	case err := <-closeResult:
		releaseCommit()
		t.Fatalf("Close returned before the flight exited: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	releaseCommit()
	require.NoError(t, <-closeResult)
	if initial {
		require.NoError(t, <-startResult)
	} else {
		require.ErrorIs(t, <-flightResult, context.Canceled)
	}
	_, err = durableManifest(t, runtime, "cell-a")
	require.ErrorIs(t, err, storage.ErrGenerationManifestMissing, "no post-Close commit publishes durable state")
	runtime.lifecycleMu.Lock()
	workers := runtime.workerCount
	runtime.lifecycleMu.Unlock()
	require.Zero(t, workers)
}

const refreshNewFlagJSON = `{"name":"newFlag","status":"ACTIVE","changeNumber":6,"trafficTypeName":"user","defaultTreatment":"off","conditions":[` +
	`{"conditionType":"ROLLOUT","label":"in new segment","matcherGroup":{"combiner":"AND","matchers":[{"matcherType":"IN_SEGMENT","negate":false,"userDefinedSegmentMatcherData":{"segmentName":"newSeg"}}]},"partitions":[{"treatment":"on","size":100}]}]}`

const refreshDroppedFlagJSON = `{"name":"startFlag","status":"ACTIVE","changeNumber":7,"trafficTypeName":"user","defaultTreatment":"off","sets":["set_a"],"conditions":[]}`

const refreshRuleSegmentConditionJSON = `{"conditionType":"ROLLOUT","label":"segment rule","matcherGroup":{"combiner":"AND","matchers":[{"matcherType":"IN_SEGMENT","negate":false,"userDefinedSegmentMatcherData":{"segmentName":"startSeg"}}]},"partitions":[{"treatment":"on","size":100}]}`

// refreshUpstream is a per-cell upstream that records every request and rejects any credential but its own.
type refreshUpstream struct {
	key string

	attempts              atomic.Int32
	mu                    sync.Mutex
	requests              []string
	foreignKey            bool
	addNewFlag            bool
	failNewSeg            bool
	repeatKeys            bool
	multiKey              bool
	ruleBasedSegmentDelta bool
	dropSegmentReferences bool
	dropSegment404        bool
	dropSegment500        bool
	block                 chan struct{}
	blockStarted          chan struct{}
	failAll               bool
	legacySpec            bool
}

func (u *refreshUpstream) handler(w http.ResponseWriter, r *http.Request) {
	u.attempts.Add(1)
	u.mu.Lock()
	block := u.block
	u.mu.Unlock()
	if block != nil {
		u.mu.Lock()
		started := u.blockStarted
		u.mu.Unlock()
		if started != nil {
			select {
			case started <- struct{}{}:
			default:
			}
		}
		select {
		case <-block:
		case <-r.Context().Done():
			return
		}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.failAll {
		http.Error(w, "outage", http.StatusInternalServerError)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+u.key {
		u.foreignKey = true
		http.Error(w, "wrong credential", http.StatusUnauthorized)
		return
	}
	u.requests = append(u.requests, r.URL.Path+"?"+r.URL.Query().Get("since")+"|"+r.URL.Query().Get("rbSince"))
	w.Header().Set("Content-Type", "application/json")
	q := r.URL.Query()
	switch {
	case strings.HasSuffix(r.URL.Path, "/splitChanges"):
		since, rbSince := q.Get("since"), q.Get("rbSince")
		ffD, ffT, rbD, rbT := "", since, "", rbSince
		if since == "-1" {
			ffD, ffT = parityFlagJSON, "3"
		} else if since == "3" && u.dropSegmentReferences {
			ffD, ffT = refreshDroppedFlagJSON, "7"
		} else if (since == "3" || since == "7") && u.addNewFlag {
			ffD = refreshNewFlagJSON
			if since == "3" {
				ffT = "6"
			} else {
				ffT = "8"
			}
		}
		if rbSince == "-1" {
			rbD, rbT = parityRbsJSON, "4"
		} else if (rbSince == "4" || rbSince == "5") && u.dropSegmentReferences {
			rbD = strings.Replace(parityRbsJSON, `"changeNumber":4`, `"changeNumber":7`, 1)
			rbT = "7"
		} else if rbSince == "4" && u.ruleBasedSegmentDelta {
			rbD = strings.Replace(parityRbsJSON, `"conditions":[`, `"conditions":[`+refreshRuleSegmentConditionJSON+`,`, 1)
			rbD = strings.Replace(rbD, `"changeNumber":4`, `"changeNumber":5`, 1)
			rbT = "5"
		}
		if u.legacySpec {
			_, _ = fmt.Fprintf(w, `{"splits":[%s],"since":%s,"till":%s}`, ffD, since, ffT)
			return
		}
		_, _ = fmt.Fprintf(w, `{"ff":{"s":%s,"t":%s,"d":[%s]},"rbs":{"s":%s,"t":%s,"d":[%s]}}`, since, ffT, ffD, rbSince, rbT, rbD)
	case strings.Contains(r.URL.Path, "/segmentChanges/startSeg"):
		since := q.Get("since")
		if u.dropSegment404 {
			http.Error(w, "dropped segment", http.StatusNotFound)
			return
		}
		if u.dropSegment500 {
			http.Error(w, "segment outage", http.StatusInternalServerError)
			return
		}
		if since == "-1" {
			if u.multiKey {
				_, _ = fmt.Fprint(w, `{"name":"startSeg","added":["alice","bob"],"removed":[],"since":-1,"till":10}`)
				return
			}
			_, _ = fmt.Fprint(w, `{"name":"startSeg","added":["alice"],"removed":[],"since":-1,"till":10}`)
			return
		}
		if u.repeatKeys {
			if u.multiKey {
				_, _ = fmt.Fprintf(w, `{"name":"startSeg","added":["alice","bob"],"removed":[],"since":%s,"till":%s}`, since, since)
				return
			}
			_, _ = fmt.Fprintf(w, `{"name":"startSeg","added":["alice"],"removed":[],"since":%s,"till":%s}`, since, since)
			return
		}
		_, _ = fmt.Fprintf(w, `{"name":"startSeg","added":[],"removed":[],"since":%s,"till":%s}`, since, since)
	case strings.Contains(r.URL.Path, "/segmentChanges/newSeg"):
		if u.failNewSeg {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		if since := q.Get("since"); since != "-1" {
			_, _ = fmt.Fprintf(w, `{"name":"newSeg","added":[],"removed":[],"since":%s,"till":%s}`, since, since)
			return
		}
		_, _ = fmt.Fprint(w, `{"name":"newSeg","added":["zoe"],"removed":[],"since":-1,"till":20}`)
	default:
		_, _ = w.Write([]byte(`{}`))
	}
}

func (u *refreshUpstream) take() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	taken := u.requests
	u.requests = nil
	return taken
}

func (u *refreshUpstream) update(f func()) {
	u.mu.Lock()
	defer u.mu.Unlock()
	f()
}

func newRefreshRuntime(t *testing.T) (*MultiEnvironmentRuntime, map[string]*refreshUpstream) {
	t.Helper()
	cfg, advancedByCell, upstreams := newRefreshConfig(t)
	return newRefreshRuntimeFrom(t, cfg, advancedByCell), upstreams
}

func newRefreshConfig(t *testing.T) (*pconf.Main, map[string]conf.AdvancedConfig, map[string]*refreshUpstream) {
	t.Helper()
	cfg, _ := startMultiEnvironmentRejectionConfig(t, "refresh-secret")
	advancedByCell := advancedConfigByCell(cfg)
	upstreams := map[string]*refreshUpstream{}
	for i := range cfg.MultiEnvironment.Cells {
		cell := &cfg.MultiEnvironment.Cells[i]
		upstream := &refreshUpstream{key: cell.UpstreamAPIKey}
		server := httptest.NewServer(http.HandlerFunc(upstream.handler))
		t.Cleanup(server.Close)
		advanced := advancedByCell[cell.Reference]
		advanced.SdkURL = server.URL
		advanced.EventsURL = server.URL
		advanced.TelemetryServiceURL = server.URL
		advancedByCell[cell.Reference] = advanced
		upstreams[cell.Reference] = upstream
	}
	return cfg, advancedByCell, upstreams
}

func newRefreshRuntimeFrom(t *testing.T, cfg *pconf.Main, advancedByCell map[string]conf.AdvancedConfig) *MultiEnvironmentRuntime {
	t.Helper()
	runtime, statuses := NewMultiEnvironmentRuntime(context.Background(), cfg, advancedByCell, nil)
	require.NotNil(t, runtime, "%+v", statuses)
	t.Cleanup(func() { require.NoError(t, runtime.Close()) })
	return runtime
}

func servingGeneration(t *testing.T, runtime *MultiEnvironmentRuntime, reference string) GenerationSnapshot {
	t.Helper()
	cell, err := runtime.resolve(reference)
	require.NoError(t, err)
	pin, err := cell.generations.Pin()
	require.NoError(t, err)
	defer func() { require.NoError(t, pin.Release()) }()
	snapshot, err := pin.Snapshot()
	require.NoError(t, err)
	return snapshot
}

func durableManifest(t *testing.T, runtime *MultiEnvironmentRuntime, reference string) (storage.GenerationManifest, error) {
	t.Helper()
	cell, err := runtime.resolve(reference)
	require.NoError(t, err)
	db, err := persistent.NewBoltWrapper(cell.entry.BoltPath(), nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Discard()) }()
	return storage.ReadGenerationManifest(db)
}

func TestOnlineFetcherFetchesDueClassesFromCommittedCursors(t *testing.T) {
	runtime, upstreams := newRefreshRuntime(t)
	ctx := context.Background()

	require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
	require.Equal(t, []string{"/splitChanges?-1|-1", "/splitChanges?3|4", "/segmentChanges/startSeg?-1|", "/segmentChanges/startSeg?10|"}, upstreams["cell-a"].take(), "boot fetches every class from the empty cursor")
	manifest, err := durableManifest(t, runtime, "cell-a")
	require.NoError(t, err)
	require.Equal(t, uint64(1), manifest.Generation)
	require.Equal(t, int64(3), manifest.Cursors.Splits)
	require.Equal(t, int64(4), manifest.Cursors.RuleBasedSegments)
	require.Equal(t, map[string]int64{"startSeg": 10}, manifest.Cursors.Segments)

	require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
	require.Equal(t, []string{"/splitChanges?3|4", "/segmentChanges/startSeg?10|"}, upstreams["cell-a"].take(), "every due class resumes from its committed cursor")
	require.Equal(t, int64(1), servingGeneration(t, runtime, "cell-a").Identity.Number, "unchanged input creates no generation")

	require.Empty(t, upstreams["cell-b"].take(), "no request may reach a peer cell upstream")
	for reference, upstream := range upstreams {
		require.False(t, upstream.foreignKey, "%s upstream saw a credential that is not its own", reference)
	}
}

type recordingSegmentFetcher struct {
	response *dtos.SegmentChangesDTO
	calls    int
}

func (f *recordingSegmentFetcher) Fetch(_ string, _ *service.SegmentRequestParams) (*dtos.SegmentChangesDTO, error) {
	f.calls++
	return f.response, nil
}

func TestReplaySegmentFetcherNilObservationUsesLiveFetcher(t *testing.T) {
	want := &dtos.SegmentChangesDTO{Name: "segment-a", Added: []string{"user-a"}, Since: 10, Till: 11}
	live := &recordingSegmentFetcher{response: want}
	fetcher := &replaySegmentFetcher{ctx: context.Background(), SegmentFetcher: live}
	options := service.MakeSegmentRequestParams().WithChangeNumber(10)

	var got *dtos.SegmentChangesDTO
	var err error
	require.NotPanics(t, func() {
		got, err = fetcher.Fetch("segment-a", options)
	})
	require.NoError(t, err)
	require.Equal(t, 1, live.calls)
	require.Equal(t, want, got)
}

func TestFailedNewSegmentBlocksDependentFlagPublish(t *testing.T) {
	runtime, upstreams := newRefreshRuntime(t)
	ctx := context.Background()
	require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
	before := servingGeneration(t, runtime, "cell-a")
	durableBefore, err := durableManifest(t, runtime, "cell-a")
	require.NoError(t, err)
	upstreams["cell-a"].update(func() { upstreams["cell-a"].addNewFlag, upstreams["cell-a"].failNewSeg = true, true })

	err = runtime.refreshCell(ctx, "cell-a")
	require.Error(t, err)
	require.NotContains(t, err.Error(), "refresh-secret", "diagnostics must not disclose credentials")

	after := servingGeneration(t, runtime, "cell-a")
	require.Equal(t, before.Identity, after.Identity, "no generation publishes while a referenced segment is missing")
	require.Equal(t, before.Cursors, after.Cursors)
	durableAfter, err := durableManifest(t, runtime, "cell-a")
	require.NoError(t, err)
	require.Equal(t, durableBefore, durableAfter, "no flag, segment cursor or generation is committed")

	upstreams["cell-a"].update(func() { upstreams["cell-a"].failNewSeg = false })
	require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
	require.Equal(t, int64(2), servingGeneration(t, runtime, "cell-a").Identity.Number, "recovery publishes the flag and its segment together")
}

func TestUnchangedRefreshCreatesNoGeneration(t *testing.T) {
	var privateOpens atomic.Int32
	previous := newBoltWrapper
	newBoltWrapper = func(path string, options *bolt.Options) (*persistent.BoltDBWrapper, error) {
		if path == persistent.BoltInMemoryMode {
			privateOpens.Add(1)
		}
		return previous(path, options)
	}
	t.Cleanup(func() { newBoltWrapper = previous })
	runtime, upstreams := newRefreshRuntime(t)
	ctx := context.Background()
	require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
	cell, err := runtime.resolve("cell-a")
	require.NoError(t, err)
	before, err := os.ReadFile(cell.entry.BoltPath())
	require.NoError(t, err)
	opensAfterBoot := privateOpens.Load()
	upstreams["cell-a"].take()

	for range 2 {
		require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
	}
	after, err := os.ReadFile(cell.entry.BoltPath())
	require.NoError(t, err)
	require.Equal(t, before, after, "an unchanged observation writes nothing durable")
	require.Equal(t, opensAfterBoot, privateOpens.Load(), "an unchanged observation allocates no candidate database")
	require.Equal(t, int64(1), servingGeneration(t, runtime, "cell-a").Identity.Number)
	require.True(t, cellHealth(t, runtime, "cell-a").Ready, "unchanged observation preserves serving and Ready")
	require.Len(t, upstreams["cell-a"].take(), 4, "each unchanged refresh only observes both classes once")
}

func TestRedundantPayloadPublishesOneDurableGeneration(t *testing.T) {
	cfg, advancedByCell, upstreams := newRefreshConfig(t)
	upstreams["cell-a"].update(func() { upstreams["cell-a"].multiKey = true })
	runtime := newRefreshRuntimeFrom(t, cfg, advancedByCell)
	ctx := context.Background()
	require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
	before := servingGeneration(t, runtime, "cell-a")
	beforeSegments := before.Stores[cellSegmentsStore].(*storage.ProxySegmentStorageImpl)
	beforeChanges, err := beforeSegments.ChangesSince("startSeg", -1)
	require.NoError(t, err)
	upstreams["cell-a"].update(func() { upstreams["cell-a"].repeatKeys = true })

	require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
	after := servingGeneration(t, runtime, "cell-a")
	require.Equal(t, int64(2), after.Identity.Number)
	require.Equal(t, before.Cursors, after.Cursors, "redundant content and cursors remain equal")
	manifest, err := durableManifest(t, runtime, "cell-a")
	require.NoError(t, err)
	require.Equal(t, uint64(2), manifest.Generation)
	afterSegments := after.Stores[cellSegmentsStore].(*storage.ProxySegmentStorageImpl)
	afterChanges, err := afterSegments.ChangesSince("startSeg", -1)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"alice", "bob"}, beforeChanges.Added)
	require.ElementsMatch(t, beforeChanges.Added, afterChanges.Added)
	candidate, err := runtime.cells["cell-a"].generations.TryStartCandidate()
	require.NoError(t, err, "the candidate slot is released")
	candidate.Abort()

	upstreams["cell-a"].update(func() { upstreams["cell-a"].repeatKeys = false })
	restarted := newRefreshRuntimeFromAfterClose(t, runtime, cfg, advancedByCell)
	require.NoError(t, restarted.refreshCell(ctx, "cell-a"))
	require.Equal(t, int64(2), servingGeneration(t, restarted, "cell-a").Identity.Number, "restart restores the redundant generation")
	require.True(t, cellHealth(t, restarted, "cell-a").Ready)
}

func (r *MultiEnvironmentRuntime) refreshCell(ctx context.Context, reference string) error {
	cell, err := r.resolve(reference)
	if err != nil {
		return err
	}
	return cell.refresh(ctx)
}

func cellHealth(t *testing.T, runtime *MultiEnvironmentRuntime, reference string) CellHealth {
	t.Helper()
	for _, health := range runtime.Health() {
		if health.CellReference == reference {
			return health
		}
	}
	t.Fatalf("no health for %q", reference)
	return CellHealth{}
}

func TestCellHealthReadinessLastErrorAndLastSuccessPerClass(t *testing.T) {
	runtime, upstreams := newRefreshRuntime(t)
	clock := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
	for _, cell := range runtime.cells {
		cell.now = func() time.Time { return clock }
	}
	ctx := context.Background()

	initial := cellHealth(t, runtime, "cell-a")
	require.False(t, initial.Ready, "a cell with no complete generation is not ready")
	require.Empty(t, initial.LastSuccess)

	require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
	booted := cellHealth(t, runtime, "cell-a")
	require.True(t, booted.Ready)
	require.Empty(t, booted.LastError)
	for _, class := range []string{cellClassFlags, cellClassRuleBased, cellClassSegments} {
		require.Equal(t, clock, booted.LastSuccess[class], class)
	}

	clock = clock.Add(time.Minute)
	upstreams["cell-a"].update(func() { upstreams["cell-a"].addNewFlag, upstreams["cell-a"].failNewSeg = true, true })
	require.Error(t, runtime.refreshCell(ctx, "cell-a"))
	failed := cellHealth(t, runtime, "cell-a")
	require.NotEmpty(t, failed.LastError)
	require.NotContains(t, failed.LastError, "refresh-secret")
	require.Equal(t, booted.LastSuccess, failed.LastSuccess, "a failed refresh updates the error but not success")

	clock = clock.Add(time.Minute)
	upstreams["cell-a"].update(func() { upstreams["cell-a"].failNewSeg = false })
	require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
	recovered := cellHealth(t, runtime, "cell-a")
	require.Empty(t, recovered.LastError)
	require.Equal(t, clock, recovered.LastSuccess[cellClassFlags])
}

func TestCellHealthStaleReadyAndGlobalTelemetryTransitions(t *testing.T) {
	runtime, upstreams := newRefreshRuntime(t)
	ctx := context.Background()
	require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
	require.NoError(t, runtime.refreshCell(ctx, "cell-b"))
	siblingBefore := cellHealth(t, runtime, "cell-b")

	upstreams["cell-a"].update(func() { upstreams["cell-a"].addNewFlag, upstreams["cell-a"].failNewSeg = true, true })
	require.Error(t, runtime.refreshCell(ctx, "cell-a"))
	stale := cellHealth(t, runtime, "cell-a")
	require.True(t, stale.Ready, "a complete stale generation stays ready after a later failure")
	require.NotEmpty(t, stale.LastError)
	require.Equal(t, siblingBefore, cellHealth(t, runtime, "cell-b"), "sibling cells stay isolated")
	require.Equal(t, []string{"cell-a", "cell-b"}, []string{runtime.Health()[0].CellReference, runtime.Health()[1].CellReference}, "health follows configuration order")

	t.Run("bounded labels and one global telemetry destination", func(t *testing.T) {
		metrics := runtime.metrics
		require.NotNil(t, metrics, "the runtime constructs its bounded cell telemetry registry")
		require.True(t, metrics.RecordRefreshTransition("cell-a", nil))
		require.True(t, metrics.RecordRefreshTransition("cell-b", nil))
		require.False(t, metrics.RecordRefreshTransition("raw-credential", nil), "metric labels stay bounded")
		require.Equal(t, []string{"cell-a", "cell-b"}, metrics.CellReferences())
		metrics.IncrEndpointStatus(0, http.StatusOK)
		require.Equal(t, map[int]int64{http.StatusOK: 1}, metrics.PeekEndpointStatus(0), "self telemetry uses only the explicit global destination")
	})

	t.Run("coalesced worker tick preserves failure state and backoff", func(t *testing.T) {
		var logs synchronizedLogBuffer
		cfg, advancedByCell, upstreams := newRefreshConfig(t)
		cfg.MultiEnvironment.Cells = cfg.MultiEnvironment.Cells[:1]
		cfg.MultiEnvironment.Credentials = cfg.MultiEnvironment.Credentials[:1]
		delete(advancedByCell, "cell-b")
		options := &logging.LoggerOptions{
			LogLevel: logging.LevelInfo, ErrorWriter: &logs, WarningWriter: &logs,
			InfoWriter: &logs, DebugWriter: &logs, VerboseWriter: &logs,
		}
		runtime, statuses := NewMultiEnvironmentRuntime(context.Background(), cfg, advancedByCell, options)
		require.NotNil(t, runtime, "%+v", statuses)
		t.Cleanup(func() { require.NoError(t, runtime.Close()) })
		require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
		cell, err := runtime.resolve("cell-a")
		require.NoError(t, err)
		upstreams["cell-a"].update(func() { upstreams["cell-a"].failAll = true })

		ticks := make(chan time.Time)
		delays := make(chan time.Duration, 4)
		schedule := CellSchedule{
			Interval: 20 * time.Millisecond, MaxBackoff: 200 * time.Millisecond,
			NewTimer: func(delay time.Duration) roleTimer {
				delays <- delay
				return channelRoleTimer{ticks: ticks}
			},
			Jitter: func(max time.Duration) time.Duration { return max },
		}
		require.NoError(t, runtime.Start(context.Background(), schedule))
		receiveDelay := func() time.Duration {
			t.Helper()
			select {
			case delay := <-delays:
				return delay
			case <-time.After(time.Second):
				t.Fatal("worker did not schedule its next tick")
				return 0
			}
		}
		require.Equal(t, 60*time.Millisecond, receiveDelay(), "the first failure increases backoff")
		require.Eventually(t, func() bool {
			return strings.Contains(logs.String(), `cell "cell-a" refresh failed`)
		}, time.Second, 5*time.Millisecond)

		block := make(chan struct{})
		blockStarted := make(chan struct{}, 1)
		upstreams["cell-a"].update(func() {
			upstreams["cell-a"].block = block
			upstreams["cell-a"].blockStarted = blockStarted
		})
		triggerDone := make(chan error, 1)
		go func() { triggerDone <- runtime.Trigger(context.Background(), "cell-a") }()
		select {
		case <-blockStarted:
		case <-time.After(time.Second):
			t.Fatal("triggered flight did not start")
		}
		ticks <- time.Now()
		require.Eventually(t, func() bool {
			cell.coordinator.mutex.Lock()
			defer cell.coordinator.mutex.Unlock()
			return cell.coordinator.runAgain
		}, time.Second, 5*time.Millisecond)
		require.Equal(t, 60*time.Millisecond, receiveDelay(), "a coalesced tick does not reset backoff")
		require.NotContains(t, logs.String(), `cell "cell-a" refresh recovered`)

		upstreams["cell-a"].update(func() { upstreams["cell-a"].block = nil })
		close(block)
		require.Error(t, <-triggerDone)
	})

	t.Run("masked failure and recovery transitions use configured logging", func(t *testing.T) {
		var logs synchronizedLogBuffer
		cfg, advancedByCell, upstreams := newRefreshConfig(t)
		options := &logging.LoggerOptions{
			LogLevel: logging.LevelInfo, ErrorWriter: &logs, WarningWriter: &logs,
			InfoWriter: &logs, DebugWriter: &logs, VerboseWriter: &logs,
		}
		runtime, err := startMultiEnvironmentRuntime(context.Background(), cfg, advancedByCell, nil, options)
		require.NoError(t, err)
		require.NotNil(t, runtime)
		t.Cleanup(func() { require.NoError(t, runtime.Close()) })
		upstreams["cell-a"].update(func() { upstreams["cell-a"].failAll = true })
		require.NoError(t, runtime.Start(context.Background(), fastSchedule(make(chan time.Duration, 32))))
		require.Eventually(t, func() bool {
			return strings.Contains(logs.String(), `cell "cell-a" refresh failed`)
		}, 5*time.Second, 5*time.Millisecond)
		require.Eventually(t, func() bool { return upstreams["cell-a"].attempts.Load() >= 3 }, 5*time.Second, 5*time.Millisecond)
		require.Equal(t, 1, strings.Count(logs.String(), `cell "cell-a" refresh failed`), "repeated polls log one failure transition")

		upstreams["cell-a"].update(func() { upstreams["cell-a"].failAll = false })
		require.Eventually(t, func() bool { return cellHealth(t, runtime, "cell-a").LastError == "" }, 5*time.Second, 5*time.Millisecond)
		require.Eventually(t, func() bool {
			return strings.Contains(logs.String(), `cell "cell-a" refresh recovered`)
		}, 5*time.Second, 5*time.Millisecond)
		require.Equal(t, 1, strings.Count(logs.String(), `cell "cell-a" refresh recovered`))
		require.NotContains(t, logs.String(), "refresh-secret")
		require.NotContains(t, logs.String(), "outage", "response payloads never enter logs")
	})
}

type synchronizedLogBuffer struct {
	mutex sync.Mutex
	bytes.Buffer
}

func (b *synchronizedLogBuffer) Write(p []byte) (int, error) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	return b.Buffer.Write(p)
}

func (b *synchronizedLogBuffer) String() string {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	return b.Buffer.String()
}

func TestWholeFlightDeadlineAndUnknownOutcomeReconciliation(t *testing.T) {
	ctx := context.Background()
	staleAfterCommit := func(ctx context.Context, persistence *storage.CandidatePersistence, path string, manifest storage.GenerationManifest) error {
		if err := persistence.CommitIncremental(ctx, path, manifest); err != nil {
			return err
		}
		return fmt.Errorf("%w: %w", storage.ErrCandidatePersistenceStale, context.DeadlineExceeded)
	}

	t.Run("slow active phase expires once and releases admission", func(t *testing.T) {
		runtime, upstreams := newRefreshRuntime(t)
		cell, err := runtime.resolve("cell-a")
		require.NoError(t, err)
		cell.maxFlight = 50 * time.Millisecond
		block := make(chan struct{})
		upstreams["cell-a"].update(func() { upstreams["cell-a"].block = block })
		t.Cleanup(func() { close(block) })

		started := time.Now()
		err = cell.runFlight(ctx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Less(t, time.Since(started), 5*time.Second)
		_, pinErr := cell.generations.Pin()
		require.ErrorIs(t, pinErr, ErrGenerationUnavailable, "nothing publishes after the deadline")

		acquireCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		release, err := runtime.fetchAdmission.Acquire(acquireCtx, 1)
		require.NoError(t, err, "the admission permit is released when the flight expires")
		release()
	})

	t.Run("deadline during commit cancels work and releases admission", func(t *testing.T) {
		runtime, _ := newRefreshRuntime(t)
		cell, err := runtime.resolve("cell-a")
		require.NoError(t, err)
		cell.maxFlight = 50 * time.Millisecond
		commitStarted := make(chan struct{})
		cell.commit = func(ctx context.Context, _ *storage.CandidatePersistence, _ string, _ storage.GenerationManifest) error {
			close(commitStarted)
			<-ctx.Done()
			return ctx.Err()
		}
		require.ErrorIs(t, cell.runFlight(ctx), context.DeadlineExceeded)
		<-commitStarted
		require.Nil(t, cell.pending)
		_, pinErr := cell.generations.Pin()
		require.ErrorIs(t, pinErr, ErrGenerationUnavailable)
		_, err = durableManifest(t, runtime, "cell-a")
		require.ErrorIs(t, err, storage.ErrGenerationManifestMissing)
		assertFullCapacity(t, runtime.fetchAdmission, 1)
	})

	t.Run("same candidate retries through the synced storage commit", func(t *testing.T) {
		runtime, upstreams := newRefreshRuntime(t)
		cell, err := runtime.resolve("cell-a")
		require.NoError(t, err)
		cell.commit = staleAfterCommit
		require.Error(t, cell.runFlight(ctx))
		pending := cell.pending
		require.NotNil(t, pending)
		_, pinErr := cell.generations.Pin()
		require.ErrorIs(t, pinErr, ErrGenerationUnavailable)
		requestsBefore := len(upstreams["cell-a"].take())

		retryCalls := 0
		cell.commit = func(_ context.Context, persistence *storage.CandidatePersistence, _ string, manifest storage.GenerationManifest) error {
			retryCalls++
			require.Same(t, pending.persistence, persistence, "only the retained candidate retries")
			require.Equal(t, pending.manifest.Generation, manifest.Generation, "only the retained generation retries")
			return fmt.Errorf("%w: injected retry sync failure", storage.ErrCandidatePersistenceStale)
		}
		require.ErrorIs(t, cell.runFlight(ctx), storage.ErrCandidatePersistenceStale)
		require.Equal(t, 1, retryCalls)
		require.Same(t, pending, cell.pending, "a failed synced retry retains the candidate")
		_, pinErr = cell.generations.Pin()
		require.ErrorIs(t, pinErr, ErrGenerationUnavailable, "a manifest match never publishes without synced verification")
		require.Empty(t, upstreams["cell-a"].take(), "reconciliation builds and fetches nothing")

		cell.commit = func(ctx context.Context, persistence *storage.CandidatePersistence, path string, manifest storage.GenerationManifest) error {
			retryCalls++
			require.Same(t, pending.persistence, persistence)
			require.Equal(t, pending.manifest.Generation, manifest.Generation)
			return persistence.CommitIncremental(ctx, path, manifest)
		}
		require.NoError(t, cell.runFlight(ctx))
		require.Equal(t, 2, retryCalls)
		require.Equal(t, int64(1), servingGeneration(t, runtime, "cell-a").Identity.Number, "the synced candidate publishes once")
		require.Nil(t, cell.pending)
		require.Empty(t, upstreams["cell-a"].take(), "reconciliation builds and fetches nothing")
		require.Positive(t, requestsBefore)
		require.True(t, cellHealth(t, runtime, "cell-a").Ready)
	})

	t.Run("cancelled retry retains a recoverable pending candidate", func(t *testing.T) {
		runtime, _ := newRefreshRuntime(t)
		cell, err := runtime.resolve("cell-a")
		require.NoError(t, err)
		cell.commit = staleAfterCommit
		require.Error(t, cell.runFlight(ctx))
		pending := cell.pending
		require.NotNil(t, pending)

		cell.commit = func(context.Context, *storage.CandidatePersistence, string, storage.GenerationManifest) error {
			return context.Canceled
		}
		require.ErrorIs(t, cell.runFlight(ctx), context.Canceled)
		require.Same(t, pending, cell.pending)
		require.False(t, cellHealth(t, runtime, "cell-a").RestartRequired, "a pre-mutation cancellation is retryable")

		cell.commit = commitCellCandidate
		require.NoError(t, cell.runFlight(ctx))
		require.Nil(t, cell.pending)
		require.Equal(t, int64(1), servingGeneration(t, runtime, "cell-a").Identity.Number)
		require.True(t, cellHealth(t, runtime, "cell-a").Ready)
	})

	t.Run("destination open failure retains a recoverable pending candidate", func(t *testing.T) {
		runtime, _ := newRefreshRuntime(t)
		cell, err := runtime.resolve("cell-a")
		require.NoError(t, err)
		cell.commit = staleAfterCommit
		require.Error(t, cell.runFlight(ctx))
		pending := cell.pending
		require.NotNil(t, pending)

		cell.commit = func(context.Context, *storage.CandidatePersistence, string, storage.GenerationManifest) error {
			return &os.PathError{Op: "open", Path: "destination", Err: errors.New("injected open failure")}
		}
		require.Error(t, cell.runFlight(ctx))
		require.Same(t, pending, cell.pending)
		require.False(t, cellHealth(t, runtime, "cell-a").RestartRequired, "a pre-mutation destination open failure is retryable")

		cell.commit = commitCellCandidate
		require.NoError(t, cell.runFlight(ctx))
		require.Nil(t, cell.pending)
		require.Equal(t, int64(1), servingGeneration(t, runtime, "cell-a").Identity.Number)
	})

	t.Run("unverified outcome marks the cell degraded and restart-required", func(t *testing.T) {
		runtime, upstreams := newRefreshRuntime(t)
		cell, err := runtime.resolve("cell-a")
		require.NoError(t, err)
		cell.commit = staleAfterCommit
		require.Error(t, cell.runFlight(ctx))
		upstreams["cell-a"].take()

		previous := newBoltWrapper
		newBoltWrapper = func(path string, options *bolt.Options) (*persistent.BoltDBWrapper, error) {
			if path == cell.entry.BoltPath() {
				return nil, errors.New("injected unreadable durable state")
			}
			return previous(path, options)
		}
		t.Cleanup(func() { newBoltWrapper = previous })
		require.Error(t, cell.runFlight(ctx))
		newBoltWrapper = previous

		health := cellHealth(t, runtime, "cell-a")
		require.True(t, health.Degraded)
		require.True(t, health.RestartRequired)
		require.False(t, health.Ready)
		require.Error(t, cell.runFlight(ctx), "a restart-required cell refuses later writes")
		require.Empty(t, upstreams["cell-a"].take(), "a restart-required cell fetches nothing")
	})
}

func TestRestartRecoversOneCompleteGenerationAndRemovesTempCandidates(t *testing.T) {
	ctx := context.Background()
	cfg, advancedByCell, upstreams := newRefreshConfig(t)
	first, statuses := NewMultiEnvironmentRuntime(ctx, cfg, advancedByCell, nil)
	require.NotNil(t, first, "%+v", statuses)
	require.NoError(t, first.refreshCell(ctx, "cell-a"))
	require.NoError(t, first.Close())
	upstreams["cell-a"].take()

	restarted := newRefreshRuntimeFrom(t, cfg, advancedByCell)
	require.False(t, cellHealth(t, restarted, "cell-a").Ready, "nothing serves before restore")
	require.NoError(t, restarted.refreshCell(ctx, "cell-a"))
	require.Equal(t, []string{"/splitChanges?3|4", "/segmentChanges/startSeg?10|"}, upstreams["cell-a"].take(),
		"the restored generation resumes from its committed cursors and never refetches from the empty cursor")
	snapshot := servingGeneration(t, restarted, "cell-a")
	require.Equal(t, int64(1), snapshot.Identity.Number)
	require.Equal(t, int64(3), snapshot.Cursors[cellFlagsStore])
	flags, ok := snapshot.Stores[cellFlagsStore].(*storage.ProxySplitStorageImpl)
	require.True(t, ok)
	require.NotNil(t, flags.Split("startFlag"), "the restored generation serves the committed flag")
	require.True(t, cellHealth(t, restarted, "cell-a").Ready)

	t.Run("unknown commit outcome restart recovers the complete durable generation", func(t *testing.T) {
		cfg, advancedByCell, _ := newRefreshConfig(t)
		first, statuses := NewMultiEnvironmentRuntime(ctx, cfg, advancedByCell, nil)
		require.NotNil(t, first, "%+v", statuses)
		t.Cleanup(func() { require.NoError(t, first.Close()) })
		cell, err := first.resolve("cell-a")
		require.NoError(t, err)
		cell.commit = func(ctx context.Context, persistence *storage.CandidatePersistence, path string, manifest storage.GenerationManifest) error {
			if err := persistence.CommitIncremental(ctx, path, manifest); err != nil {
				return err
			}
			return fmt.Errorf("%w: injected crash-like outcome", storage.ErrCandidatePersistenceStale)
		}
		require.ErrorIs(t, first.refreshCell(ctx, "cell-a"), storage.ErrCandidatePersistenceStale)
		_, pinErr := cell.generations.Pin()
		require.ErrorIs(t, pinErr, ErrGenerationUnavailable)
		manifest, err := durableManifest(t, first, "cell-a")
		require.NoError(t, err)
		require.Equal(t, uint64(1), manifest.Generation)

		restarted := newRefreshRuntimeFrom(t, cfg, advancedByCell)
		require.NoError(t, restarted.refreshCell(ctx, "cell-a"))
		require.Equal(t, int64(1), servingGeneration(t, restarted, "cell-a").Identity.Number)
		require.True(t, cellHealth(t, restarted, "cell-a").Ready)
		flags := servingGeneration(t, restarted, "cell-a").Stores[cellFlagsStore].(*storage.ProxySplitStorageImpl)
		require.NotNil(t, flags.Split("startFlag"))
		require.NoError(t, first.Close(), "abandoned pending state is discarded after the replacement restores")
		require.True(t, cellHealth(t, restarted, "cell-a").Ready)
	})

	t.Run("a manifest of another environment is refused", func(t *testing.T) {
		other, otherAdvanced, _ := newRefreshConfig(t)
		cell, err := restarted.resolve("cell-a")
		require.NoError(t, err)
		other.MultiEnvironment.Cells[0].BoltPath = cell.entry.BoltPath()
		other.MultiEnvironment.Cells[0].EnvironmentID = "another-environment"
		foreign := newRefreshRuntimeFromAfterClose(t, restarted, other, otherAdvanced)
		err = foreign.refreshCell(ctx, "cell-a")
		require.Error(t, err)
		_, pinErr := foreign.cells["cell-a"].generations.Pin()
		require.ErrorIs(t, pinErr, ErrGenerationUnavailable, "a foreign durable generation never serves")
	})
}

func newRefreshRuntimeFromAfterClose(t *testing.T, previous *MultiEnvironmentRuntime, cfg *pconf.Main, advancedByCell map[string]conf.AdvancedConfig) *MultiEnvironmentRuntime {
	t.Helper()
	require.NoError(t, previous.Close())
	return newRefreshRuntimeFrom(t, cfg, advancedByCell)
}

func TestPrivateCandidateFilesAreRemovedAfterSuccessFailureAndClose(t *testing.T) {
	scratch := t.TempDir()
	t.Setenv("TMPDIR", scratch)
	ctx := context.Background()
	cfg, advancedByCell, upstreams := newRefreshConfig(t)
	runtime, statuses := NewMultiEnvironmentRuntime(ctx, cfg, advancedByCell, nil)
	require.NotNil(t, runtime, "%+v", statuses)
	require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
	upstreams["cell-a"].update(func() { upstreams["cell-a"].addNewFlag, upstreams["cell-a"].failNewSeg = true, true })
	require.Error(t, runtime.refreshCell(ctx, "cell-a"))

	files, err := filepath.Glob(filepath.Join(scratch, "*.db"))
	require.NoError(t, err)
	require.Len(t, files, 1, "only the serving generation keeps a private file; the failed candidate is removed")
	require.NoError(t, runtime.Close())
	files, err = filepath.Glob(filepath.Join(scratch, "*.db"))
	require.NoError(t, err)
	require.Empty(t, files, "closing the runtime removes every private generation file")
}

type testTimer struct{ timer *time.Timer }

func (t testTimer) C() <-chan time.Time { return t.timer.C }
func (t testTimer) Stop() bool          { return t.timer.Stop() }

type channelRoleTimer struct{ ticks <-chan time.Time }

func (t channelRoleTimer) C() <-chan time.Time { return t.ticks }
func (t channelRoleTimer) Stop() bool          { return true }

func fastSchedule(delays chan<- time.Duration) CellSchedule {
	return CellSchedule{
		Interval:   4 * time.Millisecond,
		MaxBackoff: 16 * time.Millisecond,
		NewTimer: func(d time.Duration) roleTimer {
			select {
			case delays <- d:
			default:
			}
			return testTimer{timer: time.NewTimer(d)}
		},
		Jitter: func(max time.Duration) time.Duration { return max },
	}
}

func TestCellInitializationAndOutageIsolation(t *testing.T) {
	runtime, upstreams := newRefreshRuntime(t)
	upstreams["cell-b"].update(func() { upstreams["cell-b"].failAll = true })
	delays := make(chan time.Duration, 64)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, runtime.Start(ctx, fastSchedule(delays)), "a cell-local initial failure does not stop siblings")

	require.Eventually(t, func() bool { return cellHealth(t, runtime, "cell-a").Ready }, 5*time.Second, 5*time.Millisecond)
	require.Eventually(t, func() bool { return cellHealth(t, runtime, "cell-b").LastError != "" }, 5*time.Second, 5*time.Millisecond)
	failed := cellHealth(t, runtime, "cell-b")
	require.False(t, failed.Ready, "a cell is unready until its own first flight completes")
	_, err := runtime.cells["cell-b"].generations.Pin()
	require.ErrorIs(t, err, ErrGenerationUnavailable)

	var maxDelay time.Duration
	deadline := time.After(5 * time.Second)
	for maxDelay < 16*time.Millisecond {
		select {
		case d := <-delays:
			maxDelay = max(maxDelay, d)
			require.LessOrEqual(t, d, 16*time.Millisecond, "backoff is capped")
		case <-deadline:
			t.Fatalf("backoff never reached its cap, max %s", maxDelay)
		}
	}

	upstreams["cell-b"].update(func() { upstreams["cell-b"].failAll = false })
	require.Eventually(t, func() bool { return cellHealth(t, runtime, "cell-b").Ready }, 5*time.Second, 5*time.Millisecond, "recovery restores serving")
	require.Empty(t, cellHealth(t, runtime, "cell-b").LastError)
	require.True(t, cellHealth(t, runtime, "cell-a").Ready, "the sibling stayed ready throughout")

	upstreams["cell-b"].update(func() { upstreams["cell-b"].failAll = true })
	require.Eventually(t, func() bool { return cellHealth(t, runtime, "cell-b").LastError != "" }, 5*time.Second, 5*time.Millisecond, "a later outage is visible")
	require.True(t, cellHealth(t, runtime, "cell-b").Ready, "complete stale state stays ready")
	require.True(t, cellHealth(t, runtime, "cell-a").Ready, "a later outage does not affect the sibling")

	t.Run("stalled first cell does not delay sibling readiness", func(t *testing.T) {
		cfg, advancedByCell, upstreams := newRefreshConfig(t)
		cfg.MultiEnvironment.Resources.FetchPermits = 2
		runtime := newRefreshRuntimeFrom(t, cfg, advancedByCell)
		block := make(chan struct{})
		blockStarted := make(chan struct{}, 1)
		upstreams["cell-a"].update(func() {
			upstreams["cell-a"].block = block
			upstreams["cell-a"].blockStarted = blockStarted
		})
		startResult := make(chan error, 1)
		go func() { startResult <- runtime.Start(context.Background(), fastSchedule(make(chan time.Duration, 16))) }()
		select {
		case err := <-startResult:
			require.NoError(t, err)
		case <-time.After(100 * time.Millisecond):
			close(block)
			<-startResult
			t.Fatal("Start serialized the initial flights")
		}
		select {
		case <-blockStarted:
		case <-time.After(time.Second):
			t.Fatal("cell-a did not start its first flight")
		}
		require.False(t, cellHealth(t, runtime, "cell-a").Ready, "the stalled cell is unready")
		require.Eventually(t, func() bool { return cellHealth(t, runtime, "cell-b").Ready }, 5*time.Second, 5*time.Millisecond, "cell-b becomes ready independently")
		upstreams["cell-b"].take()
		require.Eventually(t, func() bool { return len(upstreams["cell-b"].take()) > 0 }, 5*time.Second, 5*time.Millisecond, "cell-b keeps refreshing while cell-a is stalled")
		close(block)
		require.Eventually(t, func() bool { return cellHealth(t, runtime, "cell-a").Ready }, 5*time.Second, 5*time.Millisecond)
	})
}

func TestCellStartAdmissionPrecedesGoroutines(t *testing.T) {
	runtime, upstreams := newRefreshRuntime(t)
	require.Error(t, runtime.Start(context.Background(), CellSchedule{Interval: -1, MaxBackoff: -1}))
	runtime.lifecycleMu.Lock()
	workers := runtime.workerCount
	runtime.lifecycleMu.Unlock()
	require.Zero(t, workers, "static validation precedes workers")
	require.Empty(t, upstreams["cell-a"].take())

	block := make(chan struct{})
	blockStarted := make(chan struct{}, 1)
	upstreams["cell-a"].update(func() {
		upstreams["cell-a"].block = block
		upstreams["cell-a"].blockStarted = blockStarted
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan error, 1)
	go func() { started <- runtime.Start(ctx, fastSchedule(make(chan time.Duration, 8))) }()
	select {
	case err := <-started:
		require.NoError(t, err)
	case <-time.After(100 * time.Millisecond):
		close(block)
		<-started
		t.Fatal("Start waited for the initial flight instead of returning after validation")
	}
	<-blockStarted
	runtime.lifecycleMu.Lock()
	workers = runtime.workerCount
	runtime.lifecycleMu.Unlock()
	require.Positive(t, workers, "each cell worker starts before its first flight completes")
	require.False(t, cellHealth(t, runtime, "cell-a").Ready)
	close(block)
	require.Eventually(t, func() bool { return cellHealth(t, runtime, "cell-a").Ready }, 5*time.Second, 5*time.Millisecond)
	require.NoError(t, runtime.Close(), "Close cancels and joins every worker")

	t.Run("denied admission creates no goroutine or partial runtime", func(t *testing.T) {
		runtime, upstreams := newRefreshRuntime(t)
		queued := make(chan struct{}, 1)
		admission, err := newFetchAdmissionWithWaiterQueued(pconf.ResourceConfig{FetchPermits: 1}, func() {
			select {
			case queued <- struct{}{}:
			default:
			}
		})
		require.NoError(t, err)
		runtime.fetchAdmission = admission
		for _, cell := range runtime.cells {
			cell.fetchAdmission = admission
		}
		release, err := admission.Acquire(context.Background(), 1)
		require.NoError(t, err)
		released := false
		defer func() {
			if !released {
				release()
			}
		}()
		startCtx, stopStart := context.WithCancel(context.Background())
		startResult := make(chan error, 1)
		go func() { startResult <- runtime.Start(startCtx, fastSchedule(make(chan time.Duration, 8))) }()
		select {
		case <-queued:
		case <-time.After(time.Second):
			t.Fatal("initial flight was not queued at admission")
		}
		require.Empty(t, upstreams["cell-a"].take(), "denied admission starts no upstream fetch")
		require.Empty(t, upstreams["cell-b"].take(), "denied admission starts no sibling fetch")
		require.False(t, cellHealth(t, runtime, "cell-a").Ready)
		runtime.lifecycleMu.Lock()
		workers = runtime.workerCount
		runtime.lifecycleMu.Unlock()
		require.Zero(t, workers, "denied admission creates no worker while Start is blocked")
		stopStart()
		require.ErrorIs(t, <-startResult, context.Canceled)
		require.NoError(t, runtime.Close())
		runtime.lifecycleMu.Lock()
		workers = runtime.workerCount
		runtime.lifecycleMu.Unlock()
		require.Zero(t, workers, "denied startup leaves no partial worker runtime")
		release()
		released = true
		assertFullCapacity(t, admission, 1)
	})
}

func TestPushTriggerSharesTheRunAgainFlag(t *testing.T) {
	runtime, upstreams := newRefreshRuntime(t)
	ctx := context.Background()
	require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
	upstreams["cell-a"].take()
	cell, err := runtime.resolve("cell-a")
	require.NoError(t, err)
	block := make(chan struct{})
	upstreams["cell-a"].update(func() { upstreams["cell-a"].block = block })

	done := make(chan error, 3)
	go func() { done <- runtime.Trigger(ctx, "cell-a") }()
	require.Eventually(t, func() bool {
		cell.coordinator.mutex.Lock()
		defer cell.coordinator.mutex.Unlock()
		return cell.coordinator.running
	}, 2*time.Second, time.Millisecond)
	go func() { done <- runtime.Trigger(ctx, "cell-a") }()
	go func() { done <- runtime.Trigger(ctx, "cell-a") }()
	require.Eventually(t, func() bool {
		cell.coordinator.mutex.Lock()
		defer cell.coordinator.mutex.Unlock()
		return cell.coordinator.runAgain
	}, 2*time.Second, time.Millisecond)
	upstreams["cell-a"].update(func() { upstreams["cell-a"].block = nil })
	close(block)
	for range 3 {
		require.NoError(t, <-done)
	}
	require.Len(t, upstreams["cell-a"].take(), 4, "three signals during one flight produce exactly two flights")
}

func TestRetiredGenerationCapAndDrain(t *testing.T) {
	runtime, upstreams := newRefreshRuntime(t)
	ctx := context.Background()
	require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
	cell, err := runtime.resolve("cell-a")
	require.NoError(t, err)
	pin1, err := cell.generations.Pin()
	require.NoError(t, err)
	publishTestGeneration(t, cell.generations, testGenerationSpec(100, map[string]*GenerationStore{}))
	pin2, err := cell.generations.Pin()
	require.NoError(t, err)
	publishTestGeneration(t, cell.generations, testGenerationSpec(101, map[string]*GenerationStore{}))
	upstreams["cell-a"].take()
	manifestBefore, err := cell.readDurable()
	require.NoError(t, err)

	err = runtime.refreshCell(ctx, "cell-a")
	require.ErrorIs(t, err, ErrGenerationDeferred)
	require.Empty(t, upstreams["cell-a"].take(), "a deferred refresh fetches nothing")
	manifestAfter, err := cell.readDurable()
	require.NoError(t, err)
	require.Equal(t, manifestBefore, manifestAfter, "a deferred refresh commits nothing")
	require.Nil(t, cell.pending)

	require.NoError(t, pin1.Release(), "draining the oldest reader frees a slot")
	require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
	require.NotEmpty(t, upstreams["cell-a"].take(), "the next refresh runs normally")
	require.NoError(t, pin2.Release())

	t.Run("close after stale discards pending and removes temporary databases", func(t *testing.T) {
		scratch := t.TempDir()
		t.Setenv("TMPDIR", scratch)
		runtime, upstreams := newRefreshRuntime(t)
		require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
		cell, err := runtime.resolve("cell-a")
		require.NoError(t, err)
		upstreams["cell-a"].update(func() { upstreams["cell-a"].addNewFlag = true })
		cell.commit = func(ctx context.Context, persistence *storage.CandidatePersistence, path string, manifest storage.GenerationManifest) error {
			if err := persistence.CommitIncremental(ctx, path, manifest); err != nil {
				return err
			}
			return fmt.Errorf("%w: injected unknown outcome", storage.ErrCandidatePersistenceStale)
		}
		require.ErrorIs(t, runtime.refreshCell(ctx, "cell-a"), storage.ErrCandidatePersistenceStale)
		require.NotNil(t, cell.pending)
		require.NoError(t, runtime.Close())
		require.Nil(t, cell.pending)
		files, err := filepath.Glob(filepath.Join(scratch, "*.db"))
		require.NoError(t, err)
		require.Empty(t, files, "Close joins flights and removes serving and pending private databases")
	})
}

func TestChangedRefreshConstructsAffectedClassesAndReusesDelta(t *testing.T) {
	runtime, upstreams := newRefreshRuntime(t)
	ctx := context.Background()
	require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
	cell, err := runtime.resolve("cell-a")
	require.NoError(t, err)
	oldPin, err := cell.generations.Pin()
	require.NoError(t, err)
	defer func() { require.NoError(t, oldPin.Release()) }()
	upstreams["cell-a"].take()
	upstreams["cell-a"].update(func() { upstreams["cell-a"].addNewFlag = true })

	require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
	requests := upstreams["cell-a"].take()
	require.Contains(t, requests, "/splitChanges?3|4", "the flag delta resumes from the committed cursor")
	require.Contains(t, requests, "/segmentChanges/newSeg?-1|", "a newly referenced segment is fetched in full")
	require.Contains(t, requests, "/segmentChanges/startSeg?10|", "an existing segment resumes from its committed cursor")
	require.NotContains(t, requests, "/segmentChanges/startSeg?-1|", "unchanged segment state is reused, never refetched from scratch")

	current := servingGeneration(t, runtime, "cell-a")
	require.Equal(t, int64(2), current.Identity.Number)
	require.Equal(t, int64(6), current.Cursors[cellFlagsStore])
	require.Equal(t, int64(10), current.Cursors[cellSegmentCursorPrefix+"startSeg"])
	require.Contains(t, current.Cursors, cellSegmentCursorPrefix+"newSeg")
	manifest, err := durableManifest(t, runtime, "cell-a")
	require.NoError(t, err)
	require.Equal(t, uint64(2), manifest.Generation)
	require.Equal(t, manifest.Cursors.Splits, current.Cursors[cellFlagsStore], "the published generation equals the durable manifest")
	require.Len(t, manifest.Cursors.Segments, 2)

	old, err := oldPin.Snapshot()
	require.NoError(t, err)
	require.Equal(t, int64(1), old.Identity.Number, "a reader pinned before the refresh keeps its complete generation")
	require.Equal(t, int64(3), old.Cursors[cellFlagsStore])
	require.NotContains(t, old.Cursors, cellSegmentCursorPrefix+"newSeg")

	t.Run("last_segment_reference_removed", func(t *testing.T) {
		cfg, advancedByCell, upstreams := newRefreshConfig(t)
		runtime := newRefreshRuntimeFrom(t, cfg, advancedByCell)
		require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
		upstreams["cell-a"].update(func() { upstreams["cell-a"].ruleBasedSegmentDelta = true })
		require.NoError(t, runtime.refreshCell(ctx, "cell-a"), "a rule-based segment delta is applied")
		manifest, err := durableManifest(t, runtime, "cell-a")
		require.NoError(t, err)
		require.Equal(t, int64(5), manifest.Cursors.RuleBasedSegments)
		require.Contains(t, manifest.Cursors.Segments, "startSeg")

		upstreams["cell-a"].update(func() {
			upstreams["cell-a"].dropSegmentReferences = true
			upstreams["cell-a"].dropSegment404 = true
		})
		upstreams["cell-a"].take()
		require.NoError(t, runtime.refreshCell(ctx, "cell-a"), "a dropped segment 404 cannot block the delta that removes its last reference")
		require.Equal(t, int64(3), servingGeneration(t, runtime, "cell-a").Identity.Number)
		manifest, err = durableManifest(t, runtime, "cell-a")
		require.NoError(t, err)
		require.NotContains(t, manifest.Cursors.Segments, "startSeg")
		segments := servingGeneration(t, runtime, "cell-a").Stores[cellSegmentsStore].(*storage.ProxySegmentStorageImpl)
		require.NotContains(t, segments.NamesAndCount(), "startSeg", "the unreferenced segment record is pruned")
		require.Contains(t, upstreams["cell-a"].take(), "/segmentChanges/startSeg?10|")

		upstreams["cell-a"].update(func() { upstreams["cell-a"].addNewFlag = true })
		require.NoError(t, runtime.refreshCell(ctx, "cell-a"), "a later flag update still commits")
		manifest, err = durableManifest(t, runtime, "cell-a")
		require.NoError(t, err)
		require.Equal(t, uint64(4), manifest.Generation)
		require.NotContains(t, manifest.Cursors.Segments, "startSeg")
		require.Contains(t, manifest.Cursors.Segments, "newSeg")

		restarted := newRefreshRuntimeFromAfterClose(t, runtime, cfg, advancedByCell)
		require.NoError(t, restarted.refreshCell(ctx, "cell-a"))
		require.Equal(t, int64(4), servingGeneration(t, restarted, "cell-a").Identity.Number)
		require.True(t, cellHealth(t, restarted, "cell-a").Ready)
		manifest, err = durableManifest(t, restarted, "cell-a")
		require.NoError(t, err)
		require.NotContains(t, manifest.Cursors.Segments, "startSeg")
	})

	t.Run("non_404_for_dropped_segment_does_not_block_reference_removal", func(t *testing.T) {
		runtime, upstreams := newRefreshRuntime(t)
		require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
		upstreams["cell-a"].update(func() {
			upstreams["cell-a"].dropSegmentReferences = true
			upstreams["cell-a"].dropSegment500 = true
		})
		require.NoError(t, runtime.refreshCell(ctx, "cell-a"), "an error for an unreferenced segment cannot block the flag delta")
		require.Equal(t, int64(2), servingGeneration(t, runtime, "cell-a").Identity.Number)
		manifest, err := durableManifest(t, runtime, "cell-a")
		require.NoError(t, err)
		require.NotContains(t, manifest.Cursors.Segments, "startSeg")
	})

	t.Run("404_for_referenced_segment_publishes_nothing", func(t *testing.T) {
		runtime, upstreams := newRefreshRuntime(t)
		require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
		upstreams["cell-a"].update(func() {
			upstreams["cell-a"].addNewFlag = true
			upstreams["cell-a"].dropSegment404 = true
		})
		require.Error(t, runtime.refreshCell(ctx, "cell-a"), "a referenced segment failure blocks the flag delta")
		require.Equal(t, int64(1), servingGeneration(t, runtime, "cell-a").Identity.Number)
		manifest, err := durableManifest(t, runtime, "cell-a")
		require.NoError(t, err)
		require.Equal(t, uint64(1), manifest.Generation)
		require.Contains(t, manifest.Cursors.Segments, "startSeg")
		require.NotContains(t, manifest.Cursors.Segments, "newSeg")
	})
}

type cellLargeSegmentsServingStore struct {
	cmnStorage.LargeSegmentsStorage
	cells *CellLargeSegments
}

func newCellLargeSegmentsServingStore(cells *CellLargeSegments) *cellLargeSegmentsServingStore {
	return &cellLargeSegmentsServingStore{LargeSegmentsStorage: inmemory.NewLargeSegmentsStorage(), cells: cells}
}

func (s *cellLargeSegmentsServingStore) LargeSegmentsForUser(user string) []string {
	names := make([]string, 0, len(s.cells.entities))
	for name, entity := range s.cells.entities {
		if slices.Contains(entity.Keys(), user) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

type countingLargeSegmentStore struct {
	cmnStorage.LargeSegmentsStorage
	reads      atomic.Int32
	beforeRead func()
}

func (s *countingLargeSegmentStore) LargeSegmentsForUser(user string) []string {
	s.reads.Add(1)
	if s.beforeRead != nil {
		s.beforeRead()
	}
	return s.LargeSegmentsStorage.LargeSegmentsForUser(user)
}

type unsortedLargeSegmentsStore struct {
	cmnStorage.LargeSegmentsStorage
	names []string
}

func (s *unsortedLargeSegmentsStore) LargeSegmentsForUser(string) []string {
	return s.names
}

func publishMembershipGeneration(t *testing.T, generations *GenerationSet, base GenerationSnapshot, number int64, large cmnStorage.LargeSegmentsStorage) {
	t.Helper()
	candidate, err := generations.TryStartCandidate()
	require.NoError(t, err)
	err = candidate.Publish(GenerationSpec{
		Identity: GenerationIdentity{CellReference: base.Identity.CellReference, EnvironmentID: base.Identity.EnvironmentID, Number: number},
		Stores: map[string]*GenerationStore{
			cellFlagsStore:         NewGenerationStore(base.Stores[cellFlagsStore], nil),
			cellRuleBasedStore:     NewGenerationStore(base.Stores[cellRuleBasedStore], nil),
			cellSegmentsStore:      NewGenerationStore(base.Stores[cellSegmentsStore], nil),
			cellLargeSegmentsStore: NewGenerationStore(large, nil),
		},
		ExpectedStores:  []string{cellFlagsStore, cellRuleBasedStore, cellSegmentsStore, cellLargeSegmentsStore},
		Cursors:         maps.Clone(base.Cursors),
		ExpectedCursors: slices.Sorted(maps.Keys(base.Cursors)),
		HistoryFloor:    base.HistoryFloor,
		FlagSpecVersion: base.FlagSpecVersion,
		FlagSets:        base.FlagSets,
	})
	require.NoError(t, err)
}

func TestLargeSegmentMembershipDeterministicWithinGeneration(t *testing.T) {
	runtime, _ := newRefreshRuntime(t)
	require.NoError(t, runtime.refreshCell(context.Background(), "cell-a"))
	base := servingGeneration(t, runtime, "cell-a")
	large := &unsortedLargeSegmentsStore{
		LargeSegmentsStorage: inmemory.NewLargeSegmentsStorage(),
		names:                []string{"z-shared", "a-shared"},
	}
	db, err := newBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Discard()) })
	stores := runtime.cells["cell-a"].newCandidateStores(db)
	ordered, ok := stores.largeSegments.(*orderedLargeSegmentsStorage)
	require.True(t, ok, "production candidate stores must install the deterministic ordering wrapper")
	ordered.LargeSegmentsStorage = large
	counted := &countingLargeSegmentStore{LargeSegmentsStorage: stores.largeSegments}
	generations := NewGenerationSet()
	publishMembershipGeneration(t, generations, base, 1, counted)
	source := &cellGenerationSource{generations: generations, fetcher: runtime.cells["cell-a"].upstream.SplitFetcher}
	cellRuntime := &MultiEnvironmentRuntime{
		credentials: runtime.credentials,
		cells:       map[string]*cellRuntime{"cell-a": {generations: generations, source: source}},
		order:       []string{"cell-a"},
	}
	t.Cleanup(func() { require.NoError(t, cellRuntime.Close()) })
	options := makeOpts()
	options.ImpressionListener = nil
	mount := mountCellProxy(t, options, cellRuntime)

	request := func() *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/api/memberships/alice", nil)
		r.Header.Set("Authorization", "Bearer refresh-secret-sdk-credential")
		return r
	}
	direct := httptest.NewRecorder()
	mount.handler.ServeHTTP(direct, request())
	require.Equal(t, http.StatusOK, direct.Code, direct.Body.String())
	require.Contains(t, direct.Body.String(), "a-shared")
	require.Contains(t, direct.Body.String(), "z-shared")
	require.Less(t, strings.Index(direct.Body.String(), "a-shared"), strings.Index(direct.Body.String(), "z-shared"), "production sorts both membership names")
	require.Equal(t, []string{"z-shared", "a-shared"}, large.names, "ordering never mutates the store-owned slice")
	want := direct.Body.String()
	require.Equal(t, int32(1), counted.reads.Load())

	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	counted.beforeRead = func() {
		once.Do(func() { close(started) })
		<-release
	}
	const readers = 8
	responses := make(chan *httptest.ResponseRecorder, readers)
	var requests sync.WaitGroup
	requests.Add(1)
	go func() {
		defer requests.Done()
		response := httptest.NewRecorder()
		r := request()
		r.Header.Set("Accept-Encoding", "gzip")
		mount.handler.ServeHTTP(response, r)
		responses <- response
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("coalesced membership read did not start")
	}
	for i := 1; i < readers; i++ {
		requests.Add(1)
		go func() {
			defer requests.Done()
			response := httptest.NewRecorder()
			r := request()
			r.Header.Set("Accept-Encoding", "gzip")
			mount.handler.ServeHTTP(response, r)
			responses <- response
		}()
	}
	require.Eventually(t, func() bool { return mount.coalescer.Stats().Waiters > 0 }, time.Second, time.Millisecond)
	close(release)
	requests.Wait()
	close(responses)
	for response := range responses {
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		reader, err := gzip.NewReader(response.Body)
		require.NoError(t, err)
		decoded, err := io.ReadAll(reader)
		require.NoError(t, err)
		require.NoError(t, reader.Close())
		require.Equal(t, want, string(decoded))
	}
	require.Equal(t, int32(2), counted.reads.Load(), "equivalent concurrent misses must coalesce to one store read")
	counted.beforeRead = nil

	cached := httptest.NewRecorder()
	mount.handler.ServeHTTP(cached, request())
	require.Equal(t, want, cached.Body.String())
	require.Equal(t, int32(2), counted.reads.Load(), "retained cache hits must not read the store")

	nextLarge, err := NewCellLargeSegments([]persistent.LargeSegmentEntity{cellLargeSegmentEntityForTest(t, "next-large", 2, true, "alice")})
	require.NoError(t, err)
	nextCounted := &countingLargeSegmentStore{LargeSegmentsStorage: newCellLargeSegmentsServingStore(nextLarge)}
	publishMembershipGeneration(t, generations, base, 2, nextCounted)
	next := httptest.NewRecorder()
	mount.handler.ServeHTTP(next, request())
	require.Equal(t, http.StatusOK, next.Code, next.Body.String())
	require.Contains(t, next.Body.String(), "next-large")
	require.NotContains(t, next.Body.String(), "a-shared")
	require.NotContains(t, next.Body.String(), "z-shared")
	require.Equal(t, want, direct.Body.String(), "publishing G2 must not mutate retained G1 bytes")
	require.Equal(t, int32(1), nextCounted.reads.Load())
	nextCached := httptest.NewRecorder()
	mount.handler.ServeHTTP(nextCached, request())
	require.Equal(t, next.Body.String(), nextCached.Body.String())
	require.Equal(t, int32(1), nextCounted.reads.Load())
}

func TestCellRefreshRejectsInvalidStateBeforePublishing(t *testing.T) {
	t.Run("pre-canceled context", func(t *testing.T) {
		runtime, upstreams := newRefreshRuntime(t)
		cell, err := runtime.resolve("cell-a")
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err = cell.refresh(ctx)
		require.ErrorIs(t, err, context.Canceled)
		require.Empty(t, upstreams["cell-a"].take(), "a canceled refresh fetches nothing")
	})

	t.Run("durable open failure", func(t *testing.T) {
		runtime, upstreams := newRefreshRuntime(t)
		cell, err := runtime.resolve("cell-a")
		require.NoError(t, err)
		openErr := errors.New("injected durable open failure")
		previousOpen := newBoltWrapper
		newBoltWrapper = func(path string, options *bolt.Options) (*persistent.BoltDBWrapper, error) {
			if path == cell.entry.BoltPath() {
				return nil, openErr
			}
			return previousOpen(path, options)
		}
		t.Cleanup(func() { newBoltWrapper = previousOpen })

		err = cell.refresh(context.Background())
		newBoltWrapper = previousOpen
		require.ErrorIs(t, err, openErr)
		var refreshErr *cellRefreshError
		require.ErrorAs(t, err, &refreshErr)
		require.Equal(t, "durable state", refreshErr.stage)
		require.Empty(t, upstreams["cell-a"].take(), "an unreadable durable state prevents fetches")
	})

	t.Run("negative serving generation", func(t *testing.T) {
		runtime, upstreams := newRefreshRuntime(t)
		require.NoError(t, runtime.refreshCell(context.Background(), "cell-a"))
		upstreams["cell-a"].take()
		cell, err := runtime.resolve("cell-a")
		require.NoError(t, err)

		cell.generations.mu.Lock()
		current := cell.generations.current
		previousNumber := current.identity.Number
		current.identity.Number = -1
		cell.generations.mu.Unlock()
		t.Cleanup(func() {
			cell.generations.mu.Lock()
			defer cell.generations.mu.Unlock()
			cell.generations.current.identity.Number = previousNumber
		})

		err = cell.refresh(context.Background())
		var refreshErr *cellRefreshError
		require.ErrorAs(t, err, &refreshErr)
		require.Equal(t, "serving generation", refreshErr.stage)
		require.Empty(t, upstreams["cell-a"].take(), "an invalid serving generation prevents fetches")
		cell.generations.mu.Lock()
		after := cell.generations.current
		cell.generations.mu.Unlock()
		require.Same(t, current, after, "the serving generation does not advance")
		manifest, err := durableManifest(t, runtime, "cell-a")
		require.NoError(t, err)
		require.Equal(t, uint64(1), manifest.Generation)
	})
}

func TestRestoreDurableFailuresRetainServingState(t *testing.T) {
	assertStage := func(t *testing.T, err error, stage string) {
		t.Helper()
		var refreshErr *cellRefreshError
		require.ErrorAs(t, err, &refreshErr)
		require.Equal(t, stage, refreshErr.stage)
	}

	t.Run("restore open failure", func(t *testing.T) {
		runtime, cell, _, _ := newOfflineImportFailureFixture(t)
		manifest, err := durableManifest(t, runtime, "cell-a")
		require.NoError(t, err)
		openErr := errors.New("injected restore open failure")
		previousOpen := newBoltWrapper
		newBoltWrapper = func(path string, options *bolt.Options) (*persistent.BoltDBWrapper, error) {
			if path == cell.entry.BoltPath() {
				return nil, openErr
			}
			return previousOpen(path, options)
		}
		t.Cleanup(func() { newBoltWrapper = previousOpen })

		err = cell.restoreDurable(context.Background(), manifest)
		newBoltWrapper = previousOpen
		require.ErrorIs(t, err, openErr)
		assertStage(t, err, "restore open")
		requireCellGenerationOneState(t, runtime, cell)
	})

	t.Run("candidate conflict", func(t *testing.T) {
		runtime, cell, _, _ := newOfflineImportFailureFixture(t)
		manifest, err := durableManifest(t, runtime, "cell-a")
		require.NoError(t, err)
		candidate, err := cell.generations.TryStartCandidate()
		require.NoError(t, err)
		t.Cleanup(candidate.Abort)

		err = cell.restoreDurable(context.Background(), manifest)
		assertStage(t, err, "restore candidate")
		requireCellGenerationOneState(t, runtime, cell)
	})

	t.Run("generation overflow", func(t *testing.T) {
		runtime, cell, _, _ := newOfflineImportFailureFixture(t)
		manifest, err := durableManifest(t, runtime, "cell-a")
		require.NoError(t, err)
		manifest.Generation = math.MaxUint64
		previousOpen := newBoltWrapper
		var clone *persistent.BoltDBWrapper
		newBoltWrapper = func(path string, options *bolt.Options) (*persistent.BoltDBWrapper, error) {
			db, openErr := previousOpen(path, options)
			if path == persistent.BoltInMemoryMode && openErr == nil {
				clone = db
			}
			return db, openErr
		}
		t.Cleanup(func() { newBoltWrapper = previousOpen })

		err = cell.restoreDurable(context.Background(), manifest)
		newBoltWrapper = previousOpen
		assertStage(t, err, "restore generation")
		require.NotNil(t, clone)
		require.ErrorIs(t, clone.View(func(*bolt.Tx) error { return nil }), bolt.ErrDatabaseNotOpen)
		probe, err := cell.generations.TryStartCandidate()
		require.NoError(t, err, "the failed restore releases the candidate slot")
		probe.Abort()
		requireCellGenerationOneState(t, runtime, cell)
	})

	t.Run("scope mismatch", func(t *testing.T) {
		runtime, cell, _, _ := newOfflineImportFailureFixture(t)
		manifest, err := durableManifest(t, runtime, "cell-a")
		require.NoError(t, err)
		manifest.Cursors.Segments = map[string]int64{"missing-segment": 1}
		previousOpen := newBoltWrapper
		var clone *persistent.BoltDBWrapper
		newBoltWrapper = func(path string, options *bolt.Options) (*persistent.BoltDBWrapper, error) {
			db, openErr := previousOpen(path, options)
			if path == persistent.BoltInMemoryMode && openErr == nil {
				clone = db
			}
			return db, openErr
		}
		t.Cleanup(func() { newBoltWrapper = previousOpen })

		err = cell.restoreDurable(context.Background(), manifest)
		newBoltWrapper = previousOpen
		assertStage(t, err, "restore scope")
		require.NotNil(t, clone)
		require.ErrorIs(t, clone.View(func(*bolt.Tx) error { return nil }), bolt.ErrDatabaseNotOpen)
		probe, err := cell.generations.TryStartCandidate()
		require.NoError(t, err, "the failed restore releases the candidate slot")
		probe.Abort()
		requireCellGenerationOneState(t, runtime, cell)
	})

	t.Run("plain sync failure", func(t *testing.T) {
		runtime, cell, _, _ := newOfflineImportFailureFixture(t)
		manifest, err := durableManifest(t, runtime, "cell-a")
		require.NoError(t, err)
		syncErr := errors.New("injected restore sync failure")
		previousCommit := cell.commit
		cell.commit = func(context.Context, *storage.CandidatePersistence, string, storage.GenerationManifest) error {
			return syncErr
		}
		t.Cleanup(func() { cell.commit = previousCommit })

		err = cell.restoreDurable(context.Background(), manifest)
		require.ErrorIs(t, err, syncErr)
		assertStage(t, err, "restore sync")
		require.Nil(t, cell.pending)
		require.False(t, cell.health.restartRequired())
		requireCellGenerationOneState(t, runtime, cell)
	})
}
