package proxy

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/admin"
	adminCommon "github.com/splitio/split-synchronizer/v5/splitio/admin/common"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type exportGuardSnapshotter struct {
	calls int
}

func (s *exportGuardSnapshotter) GetRawSnapshot() ([]byte, error) {
	s.calls++
	return []byte("payload"), nil
}

func TestSnapshotExportGuardWiredThroughAdminOptions(t *testing.T) {
	splits := &storage.ProxySplitStorageImpl{}
	rbs := &storage.ProxyRuleBasedSegmentsStorageImpl{}
	segments := &storage.ProxySegmentStorageImpl{}
	snapshotter := &exportGuardSnapshotter{}
	splits.CapServedTill(10)

	server, err := admin.NewServer(&admin.Options{
		Logger:      logging.NewLogger(nil),
		Snapshotter: snapshotter,
		Storages: adminCommon.Storages{
			SplitStorage:   splits,
			SegmentStorage: segments,
		},
		SnapshotExportGuard: snapshotExportGuard(logging.NewLogger(nil), splits, rbs, segments, &exportDebtState{}),
	})
	require.NoError(t, err)

	request := httptest.NewRequest(http.MethodGet, "/admin/snapshot", nil)
	refused := httptest.NewRecorder()
	server.Handler().ServeHTTP(refused, request)
	assert.Equal(t, http.StatusServiceUnavailable, refused.Code)
	assert.JSONEq(t, `{"error":"snapshot export is temporarily unavailable"}`, refused.Body.String())
	assert.Zero(t, snapshotter.calls)

	splits.LiftServedTillCap()
	allowed := httptest.NewRecorder()
	server.Handler().ServeHTTP(allowed, request)
	assert.Equal(t, http.StatusOK, allowed.Code)
	assert.Equal(t, 1, snapshotter.calls)
}

func TestSnapshotExportGuardChecksEveryStorage(t *testing.T) {
	tests := []struct {
		name     string
		activate func(*storage.ProxySplitStorageImpl, *storage.ProxyRuleBasedSegmentsStorageImpl, *storage.ProxySegmentStorageImpl)
		lift     func(*storage.ProxySplitStorageImpl, *storage.ProxyRuleBasedSegmentsStorageImpl, *storage.ProxySegmentStorageImpl)
	}{
		{
			name: "flag",
			activate: func(splits *storage.ProxySplitStorageImpl, _ *storage.ProxyRuleBasedSegmentsStorageImpl, _ *storage.ProxySegmentStorageImpl) {
				splits.CapServedTill(10)
			},
			lift: func(splits *storage.ProxySplitStorageImpl, _ *storage.ProxyRuleBasedSegmentsStorageImpl, _ *storage.ProxySegmentStorageImpl) {
				splits.LiftServedTillCap()
			},
		},
		{
			name: "rbs",
			activate: func(_ *storage.ProxySplitStorageImpl, rbs *storage.ProxyRuleBasedSegmentsStorageImpl, _ *storage.ProxySegmentStorageImpl) {
				rbs.CapServedTill(20)
			},
			lift: func(_ *storage.ProxySplitStorageImpl, rbs *storage.ProxyRuleBasedSegmentsStorageImpl, _ *storage.ProxySegmentStorageImpl) {
				rbs.LiftServedTillCap()
			},
		},
		{
			name: "segment",
			activate: func(_ *storage.ProxySplitStorageImpl, _ *storage.ProxyRuleBasedSegmentsStorageImpl, segments *storage.ProxySegmentStorageImpl) {
				segments.CapServedTill("segment-a", 30)
			},
			lift: func(_ *storage.ProxySplitStorageImpl, _ *storage.ProxyRuleBasedSegmentsStorageImpl, segments *storage.ProxySegmentStorageImpl) {
				segments.LiftServedTillCaps()
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			splits := &storage.ProxySplitStorageImpl{}
			rbs := &storage.ProxyRuleBasedSegmentsStorageImpl{}
			segments := &storage.ProxySegmentStorageImpl{}
			guard := snapshotExportGuard(logging.NewLogger(nil), splits, rbs, segments, &exportDebtState{})
			test.activate(splits, rbs, segments)
			require.True(t, guard(), "an independently active cap must refuse export")
			test.lift(splits, rbs, segments)
			assert.False(t, guard(), "lifting the only active cap must allow export")
		})
	}
}

func TestSnapshotExportGuardRejectsSkippedRecordsUntilRecovery(t *testing.T) {
	logger := &bootTestLogger{}
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	require.NoError(t, dbw.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists([]byte("SEGMENT_CHANGES_COLLECTION"))
		if err != nil {
			return err
		}
		return b.Put([]byte("garbage"), []byte("not a gob record"))
	}))
	splits := &storage.ProxySplitStorageImpl{}
	rbs := &storage.ProxyRuleBasedSegmentsStorageImpl{}
	segments := storage.NewProxySegmentStorage(dbw, logger, true)
	_, skipped := segments.RestoreStats()
	require.Equal(t, 1, skipped, "the preload must count the undecodable segment")

	debt := &exportDebtState{}
	debt.owed.Store(true)
	guard := snapshotExportGuard(logging.NewLogger(nil), splits, rbs, segments, debt)
	report := newBootReport(BootDecision{Source: BootSourceSnapshotFile}, true, time.Now(), splits, rbs, segments)
	require.Equal(t, 1, report.SkippedSegments)

	assert.True(t, guard(), "a skipped record must refuse export before the first sync")
	liftRestoreState(logger, splits, rbs, segments, debt)
	decodeErrorsAfterLift := logger.countContaining("error", "decode error:")
	assert.True(t, guard(), "a record that is still undecodable after the first sync must keep export refused")
	assert.True(t, guard(), "the next export request must still refuse")
	assert.Equal(t, decodeErrorsAfterLift, logger.countContaining("error", "decode error:"), "refused requests must reuse the settled scan instead of decoding and logging every bad record again")

	require.Error(t, segments.Update("garbage", set.NewSet("k1"), set.NewSet(), 5), "the first update drops the unreadable record")
	require.NoError(t, segments.Update("garbage", set.NewSet("k1"), set.NewSet(), 5))
	assert.False(t, guard(), "export must open on the next request once the segment records decode again, without another lift")
	assert.False(t, guard(), "export stays open after the debt is cleared")
	_, skippedAfter := segments.RestoreStats()
	assert.Equal(t, 1, skippedAfter, "lifting must not erase the preload skip count")
	assert.Equal(t, 1, report.SkippedSegments, "the latched boot report keeps its skip count")
}

func TestSnapshotExportGuardRefusesDebtBeforeFirstSyncEvenWhenClean(t *testing.T) {
	logger := logging.NewLogger(nil)
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	splits := &storage.ProxySplitStorageImpl{}
	rbs := &storage.ProxyRuleBasedSegmentsStorageImpl{}
	segments := storage.NewProxySegmentStorage(dbw, logger, true)
	_, cleanSkipped := segments.RestoreStats()
	require.Zero(t, cleanSkipped)

	debt := &exportDebtState{}
	debt.owed.Store(true)
	guard := snapshotExportGuard(logging.NewLogger(nil), splits, rbs, segments, debt)
	assert.True(t, guard(), "owed debt must refuse export before the first sync even when Bolt holds no undecodable record")
	assert.True(t, guard(), "owed debt must keep refusing export before the first sync")
	liftRestoreState(logger, splits, rbs, segments, debt)
	assert.False(t, guard(), "the first sync with clean Bolt must clear the debt")
}

func TestWarmBootRefusesExportUntilFirstSync(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}

	retryInFlight := make(chan struct{})
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	var splitRequests atomic.Int32
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasSuffix(r.URL.Path, "/splitChanges") {
			if _, err := w.Write([]byte(`{}`)); err != nil {
				t.Errorf("write non-split response: %v", err)
			}
			return
		}
		switch splitRequests.Add(1) {
		case 1:
			w.WriteHeader(http.StatusInternalServerError)
			return
		case 2:
			close(retryInFlight)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		since := r.URL.Query().Get("since")
		if _, err := fmt.Fprintf(w, `{"splits":[],"since":%s,"till":%s}`, since, since); err != nil {
			t.Errorf("write splitChanges response: %v", err)
		}
	}))
	defer cloud.Close()
	defer releaseOnce()

	cfg := startTestConfig(t, cloud.URL, startTestPrefix(t))
	startSeedRedisFlags(t, cfg)

	logger := &startTestLogger{}
	done := make(chan error, 1)
	go func() { done <- Start(logger, cfg) }()

	select {
	case <-retryInFlight:
	case err := <-done:
		t.Fatalf("Start returned before the retry splitChanges request: %v\nlogs:\n%s", err, logger.dump())
	case <-time.After(60 * time.Second):
		t.Fatalf("the retry splitChanges request never reached the cloud\nlogs:\n%s", logger.dump())
	}

	base := fmt.Sprintf("http://127.0.0.1:%d", cfg.Admin.Port)
	bootReportWaitAdmin(t, base)
	status, observability := bootReportGetJSON(t, base+"/admin/observability")
	require.Equal(t, http.StatusOK, status)
	report := bootReportField(t, observability, "bootReport")
	require.Equal(t, "redis", report["source"], "observability bootReport.source")
	require.Equal(t, false, report["initialSyncComplete"], "observability bootReport.initialSyncComplete")

	client := &http.Client{Timeout: time.Second}
	snapshotURL := base + "/admin/snapshot"
	getSnapshot := func() (int, string, error) {
		resp, err := client.Get(snapshotURL)
		if err != nil {
			return 0, "", err
		}
		body, readErr := io.ReadAll(resp.Body)
		closeErr := resp.Body.Close()
		if err := errors.Join(readErr, closeErr); err != nil {
			return 0, "", err
		}
		return resp.StatusCode, string(body), nil
	}

	const guardBody = `{"error":"snapshot export is temporarily unavailable"}`
	require.Eventually(t, func() bool {
		status, body, err := getSnapshot()
		return err == nil &&
			status == http.StatusServiceUnavailable &&
			strings.TrimSpace(body) == guardBody
	}, 20*time.Second, 50*time.Millisecond, "the real admin route did not return the exact snapshot guard response during the first sync")

	releaseOnce()
	waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)

	require.Eventually(t, func() bool {
		status, body, err := getSnapshot()
		return err == nil && status == http.StatusOK && body != ""
	}, 20*time.Second, 50*time.Millisecond, "the real admin route did not return a non-empty snapshot after the first sync")
}

func TestLiftRestoreStateKeepsExportDebtOnSegmentReadFailure(t *testing.T) {
	logger := &bootTestLogger{}
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	splits := &storage.ProxySplitStorageImpl{}
	rbs := &storage.ProxyRuleBasedSegmentsStorageImpl{}
	segments := storage.NewProxySegmentStorage(dbw, logger, true)
	require.NoError(t, dbw.Discard())
	debt := &exportDebtState{}
	debt.owed.Store(true)

	liftRestoreState(logger, splits, rbs, segments, debt)

	assert.True(t, debt.synced.Load(), "the first sync completed even though the export-debt scan failed")
	assert.True(t, debt.owed.Load(), "a failed scan must not clear export debt")
	assert.True(t, logger.has("warning", "snapshot export stays unavailable, the stored segments could not be read"), "the failed scan must explain why export is unavailable")
	assert.True(t, snapshotExportGuard(logger, splits, rbs, segments, debt)(), "export must remain refused after the failed first-sync settle")
}

func TestSnapshotExportGuardLogsSegmentReadFailure(t *testing.T) {
	logger := &bootTestLogger{}
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	segments := storage.NewProxySegmentStorage(dbw, logger, true)
	require.NoError(t, dbw.Discard())

	debt := &exportDebtState{}
	debt.owed.Store(true)
	debt.synced.Store(true)
	guard := snapshotExportGuard(logger, &storage.ProxySplitStorageImpl{}, &storage.ProxyRuleBasedSegmentsStorageImpl{}, segments, debt)

	assert.True(t, guard(), "a read failure must keep export refused")
	assert.True(t, logger.has("warning", "the stored segments could not be read"), "the read failure must be logged")
}
