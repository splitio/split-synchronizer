package proxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/splitio/gincache"
	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/flagsets"
	"github.com/splitio/go-split-commons/v10/service"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/admin/controllers"
	cstorage "github.com/splitio/split-synchronizer/v5/splitio/common/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/caching"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

type snapshotGuardFixture struct {
	db     persistent.DBWrapper
	logger logging.LoggerInterface
	splits *storage.ProxySplitStorageImpl
	rbs    *storage.ProxyRuleBasedSegmentsStorageImpl
	segs   *storage.ProxySegmentStorageImpl
	holder *redisstate.BootReportHolder
}

func newSnapshotGuardFixture(t *testing.T) *snapshotGuardFixture {
	t.Helper()
	logger := logging.NewLogger(nil)
	db, err := persistent.NewBoltWrapper(filepath.Join(t.TempDir(), "state.db"), nil)
	if err != nil {
		t.Fatalf("open bolt: %v", err)
	}
	t.Cleanup(func() { _ = db.Discard() })
	return &snapshotGuardFixture{
		db:     db,
		logger: logger,
		splits: storage.NewProxySplitStorage(db, logger, flagsets.NewFlagSetFilter(nil), false),
		rbs:    storage.NewProxyRuleBasedSegmentsStorage(db, logger, false),
		segs:   storage.NewProxySegmentStorage(db, logger, false),
		holder: &redisstate.BootReportHolder{},
	}
}

func (fx *snapshotGuardFixture) guard() func() bool {
	return onlineSnapshotExportGuard(fx.splits, fx.rbs, fx.segs, fx.holder)
}

func (fx *snapshotGuardFixture) capFlags()     { fx.splits.CapServedTill(10) }
func (fx *snapshotGuardFixture) capRuleBased() { fx.rbs.CapServedTill(10) }
func (fx *snapshotGuardFixture) capSegment()   { fx.segs.CapServedTill("seg-a", 10) }

func (fx *snapshotGuardFixture) liftCaps() {
	fx.splits.LiftServedTillCap()
	fx.rbs.LiftServedTillCap()
	fx.segs.LiftServedTillCaps()
}

// markRebuild persists a pending rebuild marker and mirrors the pending set into the
// boot report holder, as the segment storage observer does in production.
func (fx *snapshotGuardFixture) markRebuild(t *testing.T, name string) int64 {
	t.Helper()
	col := persistent.NewSegmentChangesCollection(fx.db, fx.logger)
	marker, err := col.EnsureSegmentRebuild(name)
	if err != nil {
		t.Fatalf("ensure rebuild %s: %v", name, err)
	}
	fx.holder.SetPendingSegmentRebuilds(col.PendingSegmentRebuilds())
	return marker.Generation
}

func (fx *snapshotGuardFixture) clearRebuild(t *testing.T, name string, generation int64) {
	t.Helper()
	col := persistent.NewSegmentChangesCollection(fx.db, fx.logger)
	if err := col.ClearSegmentRebuild(name, generation); err != nil {
		t.Fatalf("clear rebuild %s: %v", name, err)
	}
	fx.holder.SetPendingSegmentRebuilds(col.PendingSegmentRebuilds())
}

type countingSnapshotter struct {
	calls   atomic.Int32
	payload []byte
}

func (s *countingSnapshotter) GetRawSnapshot() ([]byte, error) {
	s.calls.Add(1)
	return s.payload, nil
}

func (s *countingSnapshotter) GetRawSnapshotWithContentID(_ string, _ []string) ([]byte, string, error) {
	s.calls.Add(1)
	return s.payload, "cid-fme23309", nil
}

var _ cstorage.ContentIdentifiedSnapshotter = (*countingSnapshotter)(nil)

func serveSnapshotGET(router http.Handler) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/snapshot", nil)
	router.ServeHTTP(rec, req)
	return rec
}

func TestAdminSnapshotExportGuardOnlineOffline(t *testing.T) {
	t.Run("unit truth table", func(t *testing.T) {
		cases := []struct {
			name  string
			setup func(fx *snapshotGuardFixture, t *testing.T)
			want  bool
		}{
			{"all clear", func(*snapshotGuardFixture, *testing.T) {}, false},
			{"flag cap alone", func(fx *snapshotGuardFixture, _ *testing.T) { fx.capFlags() }, true},
			{"rule-based cap alone", func(fx *snapshotGuardFixture, _ *testing.T) { fx.capRuleBased() }, true},
			{"segment cap alone", func(fx *snapshotGuardFixture, _ *testing.T) { fx.capSegment() }, true},
			{"pending rebuild alone", func(fx *snapshotGuardFixture, t *testing.T) { fx.markRebuild(t, "seg-a") }, true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fx := newSnapshotGuardFixture(t)
				tc.setup(fx, t)
				if got := fx.guard()(); got != tc.want {
					t.Fatalf("guard() = %v, want %v", got, tc.want)
				}
			})
		}

		t.Run("lifting caps clears the guard", func(t *testing.T) {
			fx := newSnapshotGuardFixture(t)
			fx.capFlags()
			fx.capRuleBased()
			fx.capSegment()
			if !fx.guard()() {
				t.Fatal("guard() = false with all caps active, want true")
			}
			fx.liftCaps()
			if fx.guard()() {
				t.Fatal("guard() = true after lifting caps, want false")
			}
		})

		t.Run("clearing the marker clears the guard", func(t *testing.T) {
			fx := newSnapshotGuardFixture(t)
			gen := fx.markRebuild(t, "seg-a")
			if !fx.guard()() {
				t.Fatal("guard() = false with pending marker, want true")
			}
			fx.clearRebuild(t, "seg-a", gen)
			if fx.guard()() {
				t.Fatal("guard() = true after clearing marker, want false")
			}
		})
	})

	t.Run("http controller", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		fx := newSnapshotGuardFixture(t)
		snap := &countingSnapshotter{payload: []byte("snapshot-bytes-fme23309")}
		router := gin.New()
		controllers.NewSnapshotController(fx.logger, snap, "hash-fme23309", "1.2", nil, fx.guard()).Register(router)

		assertBlocked := func(t *testing.T, label string) {
			t.Helper()
			before := snap.calls.Load()
			rec := serveSnapshotGET(router)
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("%s: status = %d, want 503", label, rec.Code)
			}
			if !strings.Contains(rec.Body.String(), "temporarily unavailable") {
				t.Fatalf("%s: body = %q, want sanitized unavailable message", label, rec.Body.String())
			}
			if got := snap.calls.Load(); got != before {
				t.Fatalf("%s: snapshotter called %d times while guarded", label, got-before)
			}
		}

		fx.capFlags()
		assertBlocked(t, "flag cap")
		fx.liftCaps()

		fx.capRuleBased()
		assertBlocked(t, "rule-based cap")
		fx.liftCaps()

		fx.capSegment()
		assertBlocked(t, "segment cap")
		fx.liftCaps()

		gen := fx.markRebuild(t, "seg-a")
		assertBlocked(t, "pending rebuild")
		fx.clearRebuild(t, "seg-a", gen)

		before := snap.calls.Load()
		rec := serveSnapshotGET(router)
		if rec.Code != http.StatusOK {
			t.Fatalf("all clear: status = %d, want 200", rec.Code)
		}
		if got := snap.calls.Load() - before; got != 1 {
			t.Fatalf("all clear: snapshotter calls = %d, want 1", got)
		}
		if !strings.HasPrefix(rec.Header().Get("Content-Disposition"), "attachment; filename=\"split.proxy.") {
			t.Fatalf("Content-Disposition = %q", rec.Header().Get("Content-Disposition"))
		}
		if got := rec.Header().Get("X-Snapshot-Content-Id"); got != "cid-fme23309" {
			t.Fatalf("X-Snapshot-Content-Id = %q, want cid-fme23309", got)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/octet-stream" {
			t.Fatalf("Content-Type = %q", ct)
		}
		if rec.Body.Len() == 0 {
			t.Fatal("all clear: empty snapshot body")
		}
	})

	t.Run("offline lifecycle", func(t *testing.T) {
		snapPath := writeOfflineBoltSnapshot(t, "1.2")

		cfg := &pconf.Main{}
		cfg.Apikey = ""
		cfg.Offline = true
		cfg.FlagSpecVersion = "1.2"
		cfg.Initialization.Snapshot = snapPath
		cfg.Admin.Host = "127.0.0.1"
		cfg.Admin.Port = freeTCPPort(t)
		cfg.Server.Host = "127.0.0.1"
		cfg.Server.Port = freeTCPPort(t)

		hookedSplits := make(chan *storage.ProxySplitStorageImpl, 1)
		afterOfflineRestoreHook = func(s *storage.ProxySplitStorageImpl, _ *storage.ProxyRuleBasedSegmentsStorageImpl, _ *storage.ProxySegmentStorageImpl) {
			s.CapServedTill(10)
			hookedSplits <- s
		}
		t.Cleanup(func() { afterOfflineRestoreHook = nil })

		startErr := make(chan error, 1)
		go func() { startErr <- startOffline(logging.NewLogger(nil), cfg) }()

		var splits *storage.ProxySplitStorageImpl
		select {
		case splits = <-hookedSplits:
		case err := <-startErr:
			t.Fatalf("startOffline returned before hook: %v", err)
		case <-time.After(30 * time.Second):
			t.Fatal("offline restore hook not reached")
		}

		url := "http://127.0.0.1:" + strconv.FormatInt(cfg.Admin.Port, 10) + "/admin/snapshot"
		status, body := getWhenReady(t, url, 30*time.Second)
		if status != http.StatusServiceUnavailable {
			t.Fatalf("capped offline export: status = %d, want 503 (body %q)", status, body)
		}

		splits.LiftServedTillCap()

		status, first := getWhenReady(t, url, 10*time.Second)
		if status != http.StatusOK {
			t.Fatalf("lifted offline export: status = %d, want 200", status)
		}
		if len(first) == 0 {
			t.Fatal("lifted offline export: empty body")
		}
		_, second := getWhenReady(t, url, 10*time.Second)
		if string(first) != string(second) {
			t.Fatal("lifted offline export: bytes differ between consecutive GETs")
		}
	})
}

// getWhenReady polls url until the server answers, then returns status and body.
func getWhenReady(t *testing.T, url string, timeout time.Duration) (int, []byte) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		resp, err := http.Get(url)
		if err == nil {
			body, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if readErr != nil && resp.StatusCode == http.StatusOK {
				t.Fatalf("read body: status=%d header=%v err=%v", resp.StatusCode, resp.Header, readErr)
			}
			return resp.StatusCode, body
		}
		if time.Now().After(deadline) {
			t.Fatalf("GET %s never answered: %v", url, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

const (
	fme23309Segment = "rebuildseg"
	fme23309Bucket  = "SEGMENT_CHANGES_COLLECTION"
)

type fme23309Monitor struct{}

func (fme23309Monitor) NotifyEvent(int) {}
func (fme23309Monitor) Reset(int, int)  {}

type fme23309Logger struct {
	mu    sync.Mutex
	lines []string
}

func (l *fme23309Logger) record(level string, msg ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, level+fmt.Sprint(msg...))
}

func (l *fme23309Logger) Error(msg ...interface{})   { l.record("ERROR ", msg...) }
func (l *fme23309Logger) Warning(msg ...interface{}) { l.record("WARNING ", msg...) }
func (l *fme23309Logger) Info(msg ...interface{})    { l.record("INFO ", msg...) }
func (l *fme23309Logger) Debug(msg ...interface{})   { l.record("DEBUG ", msg...) }
func (l *fme23309Logger) Verbose(msg ...interface{}) { l.record("VERBOSE ", msg...) }

func (l *fme23309Logger) joined() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

type fme23309Upstream struct {
	mu     sync.Mutex
	sinces []int64
	fail   atomic.Bool
}

func (u *fme23309Upstream) Fetch(name string, p *service.SegmentRequestParams) (*dtos.SegmentChangesDTO, error) {
	u.mu.Lock()
	u.sinces = append(u.sinces, p.ChangeNumber())
	u.mu.Unlock()
	if u.fail.Load() {
		return nil, errors.New("upstream unavailable")
	}
	return &dtos.SegmentChangesDTO{Name: name, Since: 50, Till: 999, Added: []string{"upstream-add"}}, nil
}

func (u *fme23309Upstream) calls() []int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]int64(nil), u.sinces...)
}

func (u *fme23309Upstream) reset() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.sinces = nil
}

type fme23309CommonsFetcher struct {
	mu      sync.Mutex
	sinces  []int64
	onFetch func()
}

func (f *fme23309CommonsFetcher) Fetch(name string, p *service.SegmentRequestParams) (*dtos.SegmentChangesDTO, error) {
	if f.onFetch != nil {
		f.onFetch()
	}
	f.mu.Lock()
	f.sinces = append(f.sinces, p.ChangeNumber())
	f.mu.Unlock()
	if p.ChangeNumber() == -1 {
		return &dtos.SegmentChangesDTO{Name: name, Since: -1, Till: 200, Added: []string{"fme23309-keep", "fme23309-new"}}, nil
	}
	return &dtos.SegmentChangesDTO{Name: name, Since: 200, Till: 200}, nil
}

func (f *fme23309CommonsFetcher) calls() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64(nil), f.sinces...)
}

type fme23309Flusher struct {
	mu      sync.Mutex
	evicted []string
}

func (f *fme23309Flusher) EvictAll()               {}
func (f *fme23309Flusher) EvictBySurrogate(string) {}

func (f *fme23309Flusher) Evict(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.evicted = append(f.evicted, key)
}

func (f *fme23309Flusher) keys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.evicted...)
}

func (f *fme23309Flusher) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.evicted)
}

type fme23309Env struct {
	db     persistent.DBWrapper
	segs   *storage.ProxySegmentStorageImpl
	splits *storage.ProxySplitStorageImpl
	rbs    *storage.ProxyRuleBasedSegmentsStorageImpl
}

func newFme23309Env(t *testing.T, logger logging.LoggerInterface, upstream service.SegmentFetcher) *fme23309Env {
	t.Helper()
	db, err := persistent.NewBoltWrapper(filepath.Join(t.TempDir(), "state.db"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	return &fme23309Env{
		db:     db,
		segs:   storage.NewProxySegmentStorage(db, logger, false, storage.WithSegmentUpstreamFallback(upstream)),
		splits: storage.NewProxySplitStorage(db, logger, flagsets.NewFlagSetFilter(nil), false),
		rbs:    storage.NewProxyRuleBasedSegmentsStorage(db, logger, false),
	}
}

func seedFme23309(t *testing.T, segs *storage.ProxySegmentStorageImpl) {
	t.Helper()
	require.NoError(t, segs.Update(fme23309Segment, set.NewSet("fme23309-keep", "fme23309-stale", "fme23309-gone"), set.NewSet(), 100))
	require.NoError(t, segs.Update(fme23309Segment, set.NewSet(), set.NewSet("fme23309-gone"), 150))
	require.NoError(t, segs.Update(fme23309Segment, set.NewSet("fme23309-new"), set.NewSet(), 200))
}

func corruptFme23309(t *testing.T, db persistent.DBWrapper) {
	t.Helper()
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte(fme23309Bucket)).Put([]byte(fme23309Segment), []byte("not-a-gob-record"))
	}))
}

func syncFme23309(t *testing.T, env *fme23309Env, fetcher service.SegmentFetcher, flusher gincache.CacheFlusher, logger logging.LoggerInterface) {
	t.Helper()
	syncer, err := caching.NewCacheAwareSegmentSync(env.splits, env.segs, env.rbs, fetcher, logger, storage.NewProxyTelemetryFacade(), flusher, fme23309Monitor{})
	require.NoError(t, err)
	_, err = syncer.SynchronizeSegment(fme23309Segment, nil)
	require.NoError(t, err)
}

// segmentChangesWhenReady mirrors getWhenReady but sends the SDK Authorization
// header that the proxy requires on /segmentChanges routes. The key value is a
// placeholder and is never logged.
func segmentChangesWhenReady(t *testing.T, url string, timeout time.Duration) (int, []byte) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		req, err := http.NewRequest(http.MethodGet, url, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer someApiKey")
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			body, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if readErr != nil && resp.StatusCode == http.StatusOK {
				t.Fatalf("read body: status=%d header=%v err=%v", resp.StatusCode, resp.Header, readErr)
			}
			return resp.StatusCode, body
		}
		if time.Now().After(deadline) {
			t.Fatalf("GET %s never answered: %v", url, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func assertFme23309Membership(t *testing.T, segs *storage.ProxySegmentStorageImpl) {
	t.Helper()
	member := func(key string) bool {
		names, err := segs.SegmentsFor(key)
		require.NoError(t, err)
		for _, name := range names {
			if name == fme23309Segment {
				return true
			}
		}
		return false
	}
	assert.True(t, member("fme23309-keep"), "keep must be present")
	assert.True(t, member("fme23309-new"), "new must be present")
	assert.False(t, member("fme23309-stale"), "stale must be absent")
	assert.False(t, member("fme23309-gone"), "gone must be absent")
}

func TestSDKSegmentRebuildFullFallbackHTTP(t *testing.T) {
	logger := &fme23309Logger{}
	upstream := &fme23309Upstream{}
	env := newFme23309Env(t, logger, upstream)
	seedFme23309(t, env.segs)
	corruptFme23309(t, env.db)

	if _, err := env.segs.ChangesSince(fme23309Segment, 100); err != nil {
		t.Logf("discovery ChangesSince returned error: %v", err)
	}
	upstream.reset()

	commons := &fme23309CommonsFetcher{}
	flusher := &fme23309Flusher{}
	syncFme23309(t, env, commons, flusher, logger)
	t.Logf("commons since sequence: %v", commons.calls())
	require.NotEmpty(t, commons.calls())
	assert.Equal(t, int64(-1), commons.calls()[0], "first commons fetch must be -1")
	assertFme23309Membership(t, env.segs)

	opts := makeOpts()
	opts.Logger = logger
	opts.ProxySegmentStorage = env.segs
	api := New(opts)
	go api.Start()
	time.Sleep(time.Second)

	base := fmt.Sprintf("http://localhost:%d/api/segmentChanges/%s?since=", opts.Port, fme23309Segment)

	// Tier 1: forwarded and local serving.
	status, body := segmentChangesWhenReady(t, base+"50", 10*time.Second)
	require.Equal(t, http.StatusOK, status)
	var dto dtos.SegmentChangesDTO
	require.NoError(t, json.Unmarshal(body, &dto))
	assert.Equal(t, int64(50), dto.Since)
	assert.Equal(t, int64(999), dto.Till)
	assert.Equal(t, []string{"upstream-add"}, dto.Added)
	assert.Equal(t, []int64{50}, upstream.calls())

	status, _ = segmentChangesWhenReady(t, base+"-1", 10*time.Second)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, []int64{50, -1}, upstream.calls())

	status, _ = segmentChangesWhenReady(t, base+"300", 10*time.Second)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, []int64{50, -1}, upstream.calls(), "since=300 must be served locally")

	// Tier 2: upstream failure, then recovery.
	// A since value not requested before, so the real HTTP cache cannot answer it.
	upstream.fail.Store(true)
	status, body = segmentChangesWhenReady(t, base+"70", 10*time.Second)
	assert.Equal(t, http.StatusInternalServerError, status)
	assert.NotContains(t, string(body), "added", "a cloud failure must never carry a local delta")
	assert.Equal(t, []int64{50, -1, 70}, upstream.calls(), "the failing request must have reached upstream")

	upstream.fail.Store(false)
	status, _ = segmentChangesWhenReady(t, base+"70", 10*time.Second)
	assert.Equal(t, http.StatusOK, status)
	assertFme23309Membership(t, env.segs)

	// Tier 3: eviction happens only after the authenticated publish.
	env3 := newFme23309Env(t, logger, &fme23309Upstream{})
	seedFme23309(t, env3.segs)
	corruptFme23309(t, env3.db)
	if _, err := env3.segs.ChangesSince(fme23309Segment, 100); err != nil {
		t.Logf("tier 3 discovery ChangesSince returned error: %v", err)
	}

	flusher3 := &fme23309Flusher{}
	evictedAtFetch := -1
	commons3 := &fme23309CommonsFetcher{onFetch: func() {
		if evictedAtFetch == -1 {
			evictedAtFetch = flusher3.count()
		}
	}}
	syncFme23309(t, env3, commons3, flusher3, logger)
	assert.Equal(t, 0, evictedAtFetch, "no eviction may happen before the fetch completes")

	evicted := flusher3.keys()
	for _, k := range caching.MakeMySegmentsEntries("fme23309-stale") {
		assert.Contains(t, evicted, k, "stale entries must be evicted")
	}
	// Keys present in the upstream DTO are evicted as well (existing per-key eviction), so no claim is made about keep.

	// Log scan over the shared logger.
	// Only non-debug lines are scanned: DEBUG output of the pinned commons updater and the SDK controllers names member
	// keys and request headers by design and is outside this ticket.
	var visible []string
	for _, line := range strings.Split(logger.joined(), "\n") {
		if !strings.HasPrefix(line, "DEBUG ") && !strings.HasPrefix(line, "VERBOSE ") {
			visible = append(visible, line)
		}
	}
	all := strings.Join(visible, "\n")
	for _, forbidden := range []string{"fme23309-", "upstream-add", "someApiKey"} {
		assert.NotContains(t, all, forbidden, "log output must not contain %q", forbidden)
	}

	t.Run("Tier4 warm unreadable boot serves upstream before recovery", func(t *testing.T) {
		logger4 := &fme23309Logger{}
		upstream4 := &fme23309Upstream{}
		env4 := newFme23309Env(t, logger4, upstream4)
		seedFme23309(t, env4.segs)
		corruptFme23309(t, env4.db)
		env4.segs = storage.NewProxySegmentStorage(env4.db, logger4, true, storage.WithSegmentUpstreamFallback(upstream4))

		opts4 := makeOpts()
		opts4.Logger = logger4
		opts4.Port = int(freeTCPPort(t))
		opts4.ProxySegmentStorage = env4.segs
		api4 := New(opts4)
		go api4.Start()

		base4 := fmt.Sprintf("http://localhost:%d/api/segmentChanges/%s?since=", opts4.Port, fme23309Segment)
		status, body := segmentChangesWhenReady(t, base4+"50", 10*time.Second)
		require.Equal(t, http.StatusOK, status)
		var got dtos.SegmentChangesDTO
		require.NoError(t, json.Unmarshal(body, &got))
		want := dtos.SegmentChangesDTO{Name: fme23309Segment, Since: 50, Till: 999, Added: []string{"upstream-add"}}
		require.Equal(t, want, got, "warm unreadable boot must return the exact upstream DTO")
		require.Equal(t, []int64{50}, upstream4.calls())

		pending := func() bool {
			collection := persistent.NewSegmentChangesCollection(env4.db, logger4)
			return collection.SegmentRebuildState(fme23309Segment).Pending
		}
		require.True(t, pending(), "the unreadable segment must have a pending rebuild marker before the first sync")

		commons4 := &fme23309CommonsFetcher{}
		syncFme23309(t, env4, commons4, &fme23309Flusher{}, logger4)
		require.False(t, pending(), "the first successful sync must clear the pending rebuild marker")
		assertFme23309Membership(t, env4.segs)
	})
}

// TestNormalBootSmokeAndSnapshotContentIdentity checks that a normal (non-Redis, non-rebuild)
// snapshot boot still selects the snapshot and serves its flags after the FME-23309 changes.
// Tier A uses the offline boot path (bootOffline with Redis disabled), the fallback the brief allows,
// because the online child-process path forces Redis on and its snapshot helpers build flags without matchers.
func TestNormalBootSmokeAndSnapshotContentIdentity(t *testing.T) {
	logger := logging.NewLogger(nil)

	t.Run("TierA_snapshot_boot_serves_flag_with_unfetched_segment", func(t *testing.T) {
		const segName = "seg-unfetched"
		const flagName = "fme23309-normal-boot"
		flag := dtos.SplitDTO{
			Name:             flagName,
			Status:           "ACTIVE",
			ChangeNumber:     7,
			TrafficTypeName:  "user",
			DefaultTreatment: "off",
			Conditions: []dtos.ConditionDTO{{
				ConditionType: "ROLLOUT",
				MatcherGroup: dtos.MatcherGroupDTO{
					Combiner: "AND",
					Matchers: []dtos.MatcherDTO{{
						MatcherType:        "IN_SEGMENT",
						UserDefinedSegment: &dtos.UserDefinedSegmentMatcherDataDTO{SegmentName: segName},
					}},
				},
				Partitions: []dtos.PartitionDTO{{Treatment: "on", Size: 100}},
			}},
		}
		// No segment record is written for segName: the flag references a segment the snapshot does not carry.
		path := writeOfflineBoltSnapshotWith(t, "1.2", func(t *testing.T, db persistent.DBWrapper) {
			persistent.NewSplitChangesCollection(db, logger).Update([]dtos.SplitDTO{flag}, nil, 7)
		})

		cfg := redisStateTestConfig(t)
		cfg.Apikey = ""
		cfg.Offline = true
		cfg.FlagSpecVersion = "1.2"
		cfg.Storage.Redis.Enabled = false
		cfg.Initialization.Snapshot = path

		boot, err := bootOffline(logger, cfg)
		require.NoError(t, err)
		t.Cleanup(func() { boot.dbInstance.Discard() })

		assert.Equal(t, BootSourceSnapshotFile, boot.source, "normal boot must select the snapshot")

		dto, err := boot.splitStorage.ChangesSince(-1, nil)
		require.NoError(t, err)
		require.Len(t, dto.Splits, 1, "snapshot flag must be served")
		assert.Equal(t, flagName, dto.Splits[0].Name)
		assert.Equal(t, int64(7), dto.Splits[0].ChangeNumber)
		require.Len(t, dto.Splits[0].Conditions, 1)
		require.Len(t, dto.Splits[0].Conditions[0].MatcherGroup.Matchers, 1)
		assert.Equal(t, segName, dto.Splits[0].Conditions[0].MatcherGroup.Matchers[0].UserDefinedSegment.SegmentName)
	})
}

// TestBaseCandidateUpgradeRollbackIntegration (T128) needs a base and a candidate binary built from recorded SHAs plus
// localhost Redis. The upgrade, normal rollback and pre-sync export/rollback matrices are not implemented in this
// package: without the prerequisites the test skips, and the result stays UNVERIFIED. It never reports a pass.
func TestBaseCandidateUpgradeRollbackIntegration(t *testing.T) {
	base := os.Getenv("FME23309_BASE_BINARY")
	candidate := os.Getenv("FME23309_CANDIDATE_BINARY")
	if base == "" || candidate == "" {
		t.Skip("UNVERIFIED: FME23309_BASE_BINARY and FME23309_CANDIDATE_BINARY (with recorded SHAs) are not set")
	}
	t.Skip("UNVERIFIED: the base-versus-candidate upgrade and rollback matrices are not implemented in this test")
}
