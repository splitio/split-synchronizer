package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"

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
		require.NoError(t, coordinator.do(context.Background(), refresh))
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
	defer coordinator.mutex.Unlock()
	require.False(t, coordinator.running)
	require.False(t, coordinator.runAgain)
}

const refreshNewFlagJSON = `{"name":"newFlag","status":"ACTIVE","changeNumber":6,"trafficTypeName":"user","defaultTreatment":"off","conditions":[` +
	`{"conditionType":"ROLLOUT","label":"in new segment","matcherGroup":{"combiner":"AND","matchers":[{"matcherType":"IN_SEGMENT","negate":false,"userDefinedSegmentMatcherData":{"segmentName":"newSeg"}}]},"partitions":[{"treatment":"on","size":100}]}]}`

// refreshUpstream is a per-cell upstream that records every request and rejects any credential but its own.
type refreshUpstream struct {
	key string

	mu         sync.Mutex
	requests   []string
	foreignKey bool
	addNewFlag bool
	failNewSeg bool
	repeatKeys bool
	block      chan struct{}
}

func (u *refreshUpstream) handler(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	block := u.block
	u.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-r.Context().Done():
			return
		}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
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
		} else if since == "3" && u.addNewFlag {
			ffD, ffT = refreshNewFlagJSON, "6"
		}
		if rbSince == "-1" {
			rbD, rbT = parityRbsJSON, "4"
		}
		_, _ = fmt.Fprintf(w, `{"ff":{"s":%s,"t":%s,"d":[%s]},"rbs":{"s":%s,"t":%s,"d":[%s]}}`, since, ffT, ffD, rbSince, rbT, rbD)
	case strings.Contains(r.URL.Path, "/segmentChanges/startSeg"):
		since := q.Get("since")
		if since == "-1" {
			_, _ = fmt.Fprint(w, `{"name":"startSeg","added":["alice","erin"],"removed":[],"since":-1,"till":10}`)
			return
		}
		if u.repeatKeys {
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
	runtime, statuses := NewMultiEnvironmentRuntime(context.Background(), cfg, advancedByCell)
	require.NotNil(t, runtime, "%+v", statuses)
	t.Cleanup(func() { require.NoError(t, runtime.Close()) })
	return runtime, upstreams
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
	require.Len(t, upstreams["cell-a"].take(), 4, "each unchanged refresh only observes both classes once")
}

func TestRefreshIdenticalToDurableStatePublishesNothing(t *testing.T) {
	runtime, upstreams := newRefreshRuntime(t)
	ctx := context.Background()
	require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
	upstreams["cell-a"].update(func() { upstreams["cell-a"].repeatKeys = true })

	require.NoError(t, runtime.refreshCell(ctx, "cell-a"), "a candidate equal to the durable generation is success")
	require.Equal(t, int64(1), servingGeneration(t, runtime, "cell-a").Identity.Number)
	manifest, err := durableManifest(t, runtime, "cell-a")
	require.NoError(t, err)
	require.Equal(t, uint64(1), manifest.Generation)
	pin, err := runtime.cells["cell-a"].generations.TryStartCandidate()
	require.NoError(t, err, "the candidate slot is released")
	pin.Abort()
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

	t.Run("successful durable mutation is reconciled before a later write", func(t *testing.T) {
		runtime, upstreams := newRefreshRuntime(t)
		cell, err := runtime.resolve("cell-a")
		require.NoError(t, err)
		cell.commit = staleAfterCommit
		require.Error(t, cell.runFlight(ctx))
		_, pinErr := cell.generations.Pin()
		require.ErrorIs(t, pinErr, ErrGenerationUnavailable)
		requestsBefore := len(upstreams["cell-a"].take())

		cell.commit = func(context.Context, *storage.CandidatePersistence, string, storage.GenerationManifest) error {
			t.Fatal("no later write may run before the unknown outcome is reconciled")
			return nil
		}
		require.NoError(t, cell.runFlight(ctx))
		require.Equal(t, int64(1), servingGeneration(t, runtime, "cell-a").Identity.Number, "the verified candidate publishes")
		require.Empty(t, upstreams["cell-a"].take(), "reconciliation builds and fetches nothing")
		require.Positive(t, requestsBefore)
		require.True(t, cellHealth(t, runtime, "cell-a").Ready)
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
