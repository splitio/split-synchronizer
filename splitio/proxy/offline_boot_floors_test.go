package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/splitio/split-synchronizer/v5/splitio/util"
	"github.com/stretchr/testify/assert"
)

const offlineRebuildExportOutEnv = "SPLIT_PROXY_OFFLINE_REBUILD_EXPORT_OUT"

// offlineRecoveredRebuildExportFixture exports a real online proxy after its initial segment rebuild failed and then
// recovered. The online start runs in a child because it blocks and owns process-wide runtime state.
func offlineRecoveredRebuildExportFixture(t *testing.T) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "recovered-rebuild-export.bin")
	const child = "TestOfflineBootRecoveredRebuildExportChild"
	cmd := exec.Command(os.Args[0], "-test.run=^"+child+"$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), startChildEnv+"="+child, offlineRebuildExportOutEnv+"="+out)
	raw, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(raw), "--- PASS: "+child) {
		t.Fatalf("recovered rebuild export child failed: %v\n%s", err, raw)
	}
	return out
}

func TestOfflineBootRecoveredRebuildExportChild(t *testing.T) {
	out := os.Getenv(offlineRebuildExportOutEnv)
	if out == "" {
		t.Skip("runs only as a child of offlineRecoveredRebuildExportFixture")
	}
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}

	var segmentCalls atomic.Int32
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseCloud := func() { releaseOnce.Do(func() { close(release) }) }
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		since := r.URL.Query().Get("since")
		if since == "" {
			since = "-1"
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/splitChanges"):
			_, _ = fmt.Fprintf(w, `{"splits":[],"since":%s,"till":%s}`, since, since)
		case strings.Contains(r.URL.Path, "/segmentChanges/segA"):
			if segmentCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			<-release
			_, _ = fmt.Fprintf(w, `{"name":"segA","added":["k1","k2"],"removed":[],"since":%s,"till":5}`, since)
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer cloud.Close()
	defer releaseCloud()

	cfg := startTestConfig(t, cloud.URL, startTestPrefix(t))
	cfg.Sync.SegmentRefreshRateMs = 3600000
	cfg.Initialization.Snapshot = writeStartSnapshotWith(t, cfg, func(db persistent.DBWrapper, logger logging.LoggerInterface) {
		persistent.NewSplitChangesCollection(db, logger).Update([]dtos.SplitDTO{startSegmentFlag()}, nil, 5)
		segments := persistent.NewSegmentChangesCollection(db, logger)
		if err := segments.Restore(persistent.SegmentChangesItem{
			Name: "segA", ExactCursorPresent: true, ExactCursor: 5,
			Keys: map[string]persistent.SegmentKey{
				"k1": {Name: "k1", ChangeNumber: 5},
				"k2": {Name: "k2", ChangeNumber: 5},
			},
		}); err != nil {
			t.Fatalf("restore segment: %v", err)
		}
		if _, err := segments.EnsureSegmentRebuild("segA"); err != nil {
			t.Fatalf("create rebuild marker: %v", err)
		}
	})

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "Failed to perform initial sync", 60*time.Second)
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", cfg.Admin.Port)
	onlineRowsWaitHealth(t, baseURL+"/health/dependencies", 1, false)
	waitForAdminSnapshot(t, baseURL+"/admin/snapshot", http.StatusServiceUnavailable, startExportGuardRefusedText, 30*time.Second)

	releaseCloud()
	onlineRowsWaitHealth(t, baseURL+"/health/dependencies", 0, true)
	body := waitForAdminSnapshot(t, baseURL+"/admin/snapshot", http.StatusOK, "", 30*time.Second)
	if err := os.WriteFile(out, body, 0o600); err != nil {
		t.Fatalf("write recovered rebuild export: %v", err)
	}
}

// TestOfflineBootRealRecoveredRebuildFloorRefused proves that a rebuild floor durable in a real Admin export remains
// an offline refusal. The refused temporary payload must not be left behind.
func TestOfflineBootRealRecoveredRebuildFloorRefused(t *testing.T) {
	startRequireRedis(t)
	exportPath := offlineRecoveredRebuildExportFixture(t)
	logger := logging.NewLogger(nil)
	cfg := offlineRedisCfg(t, "realrebuildexport", "1")
	cfg.Storage.Redis.Enabled = false
	cfg.Initialization.Snapshot = exportPath

	_, payload, err := loadOfflineSnapshot(cfg)
	if err != nil {
		t.Fatalf("load real export: %v", err)
	}
	payloadPath := filepath.Join(t.TempDir(), "export.db")
	if err := os.WriteFile(payloadPath, payload, 0o600); err != nil {
		t.Fatalf("write export payload for inspection: %v", err)
	}
	db, err := persistent.NewBoltWrapper(payloadPath, nil)
	if err != nil {
		t.Fatalf("open export payload: %v", err)
	}
	item, err := persistent.NewSegmentChangesCollection(db, logger).Fetch("segA")
	if err != nil {
		t.Fatalf("fetch exported segA: %v", err)
	}
	assert.True(t, item.FloorPresent, "real recovery export has no segment floor")
	assert.Equal(t, persistent.SegmentFloorOriginRebuild, item.FloorOrigin)
	if err := db.Discard(); err != nil {
		t.Fatalf("close export payload: %v", err)
	}

	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	boot, err := bootOffline(logger, cfg)
	assertInvalidConfiguration(t, err)
	assert.Nil(t, boot)
	assert.Contains(t, err.Error(), "inherited segment rebuild state")
	assert.Empty(t, regularFilesIn(t, dir), "refused real export left a temporary payload")
}

// seedOfflineRedisAboveCursorRBS writes a committed RBS at change number 4, then adds one at change number 5 directly
// to its data and index without advancing the committed cursor.
func seedOfflineRedisAboveCursorRBS(t *testing.T, namespace string) string {
	t.Helper()
	seed := redisStateTestConfig(t)
	seed.Storage.Redis.Namespace = namespace
	keys := startSeedRedisFlags(t, seed)
	startSeedRedisRBS(t, seed, dtos.RuleBasedSegmentDTO{
		Name: "rbsOffline", Status: "ACTIVE", ChangeNumber: 4, TrafficTypeName: "user",
	}, 4)
	fp := util.ConfigFingerprint(seed.Apikey, seed.FlagSpecVersion, seed.FlagSetsFilter)
	above, err := json.Marshal(dtos.RuleBasedSegmentDTO{
		Name: "aboveCursorRBS", Status: "ACTIVE", ChangeNumber: 5, TrafficTypeName: "user",
	})
	if err != nil {
		t.Fatalf("marshal above-cursor RBS: %v", err)
	}
	raw := goredis.NewClient(&goredis.Options{Addr: "localhost:6379"})
	defer func() { _ = raw.Close() }()
	if err := raw.HSet(context.Background(), keys.RuleBasedSegmentData(), "aboveCursorRBS", string(above)).Err(); err != nil {
		t.Fatalf("seed above-cursor RBS data: %v", err)
	}
	if err := raw.ZAdd(context.Background(), keys.RuleBasedSegmentIndex(), goredis.Z{Score: 5, Member: "aboveCursorRBS"}).Err(); err != nil {
		t.Fatalf("seed above-cursor RBS index: %v", err)
	}
	return fp
}

// TestOfflineBootAboveCursorRBSUsesSnapshotOrInitError covers offline-only RBS ineligibility. An RBS above its
// committed Redis cursor is never restored or uncapped; a complete snapshot is selected, otherwise initialization fails.
func TestOfflineBootAboveCursorRBSUsesSnapshotOrInitError(t *testing.T) {
	startRequireRedis(t)
	logger := logging.NewLogger(nil)

	t.Run("complete snapshot is selected", func(t *testing.T) {
		fp := seedOfflineRedisAboveCursorRBS(t, "aboverbssnapshot")
		cfg := offlineRedisCfg(t, "aboverbssnapshot", fp)
		cfg.Initialization.Snapshot = writeOfflineBoltSnapshot(t, cfg.FlagSpecVersion)
		boot, err := bootOffline(logger, cfg)
		if err != nil {
			t.Fatalf("expected the complete snapshot to boot, got %v", err)
		}
		t.Cleanup(func() { _ = boot.dbInstance.Discard() })
		assert.Equal(t, BootSourceSnapshotFile, boot.source)
	})

	t.Run("no complete alternate is rejected", func(t *testing.T) {
		fp := seedOfflineRedisAboveCursorRBS(t, "aboverbsrefused")
		boot, err := bootOffline(logger, offlineRedisCfg(t, "aboverbsrefused", fp))
		assertInvalidConfiguration(t, err)
		assert.Nil(t, boot)
	})
}

// TestOfflineBootRebootReloadsInputWithoutRuntimeState boots the same input twice. State added to the first boot's
// private Bolt copy, including a rebuild marker, must not leak into the second boot.
func TestOfflineBootRebootReloadsInputWithoutRuntimeState(t *testing.T) {
	logger := logging.NewLogger(nil)
	cfg := offlineRedisCfg(t, "offlinereboot", "1")
	cfg.Storage.Redis.Enabled = false
	cfg.Initialization.Snapshot = writeOfflineBoltSnapshotWith(t, cfg.FlagSpecVersion, func(t *testing.T, db persistent.DBWrapper) {
		persistent.NewSplitChangesCollection(db, logger).Update([]dtos.SplitDTO{startTestFlag("stableFlag", 5)}, nil, 5)
		persistent.NewRBChangesCollection(db, logger).Update([]dtos.RuleBasedSegmentDTO{{
			Name: "stableRBS", Status: "ACTIVE", ChangeNumber: 4, TrafficTypeName: "user",
		}}, nil, 4)
	})
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	closeAndRemoveTempFiles := func(boot *offlineBoot) {
		t.Helper()
		if err := boot.dbInstance.Discard(); err != nil {
			t.Fatalf("discard offline boot: %v", err)
		}
		for _, name := range regularFilesIn(t, dir) {
			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				t.Fatalf("remove temporary boot file %s: %v", name, err)
			}
		}
	}

	first, err := bootOffline(logger, cfg)
	if err != nil {
		t.Fatalf("first offline boot: %v", err)
	}
	assert.Equal(t, BootSourceSnapshotFile, first.source)
	assert.NotNil(t, first.splitStorage.Split("stableFlag"))
	persistent.NewSplitChangesCollection(first.dbInstance, logger).Update(
		[]dtos.SplitDTO{startTestFlag("firstBootOnly", 6)}, nil, 6,
	)
	if _, err := persistent.NewSegmentChangesCollection(first.dbInstance, logger).EnsureSegmentRebuild("firstBootOnlySegment"); err != nil {
		t.Fatalf("add first-boot-only rebuild marker: %v", err)
	}
	closeAndRemoveTempFiles(first)

	second, err := bootOffline(logger, cfg)
	if err != nil {
		t.Fatalf("second offline boot from unchanged input: %v", err)
	}
	defer closeAndRemoveTempFiles(second)
	assert.Equal(t, first.source, second.source)
	assert.NotNil(t, second.splitStorage.Split("stableFlag"))
	assert.Nil(t, second.splitStorage.Split("firstBootOnly"), "runtime state leaked into the reboot")
}
