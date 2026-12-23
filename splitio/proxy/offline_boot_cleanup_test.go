package proxy

import (
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/splitio/go-toolkit/v5/logging"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/stretchr/testify/assert"
)

// regularFilesIn lists the regular files directly inside dir. Fixture directories created by t.TempDir are skipped.
func regularFilesIn(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read temp dir: %v", err)
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() {
			files = append(files, e.Name())
		}
	}
	return files
}

// TestOfflineBootRefusalRemovesTempSnapshotFile: a snapshot refused offline with redis disabled must not leave its
// temp payload file behind. A valid complete snapshot keeps exactly one temp file, owned by the boot.
func TestOfflineBootRefusalRemovesTempSnapshotFile(t *testing.T) {
	logger := logging.NewLogger(nil)

	refusals := []struct {
		name  string
		write func(t *testing.T, flagSpec string) string
	}{
		{
			name:  "inherited pending rebuild marker",
			write: writeOfflineMarkerSnapshot,
		},
		{
			name: "rebuild-origin floor",
			write: func(t *testing.T, flagSpec string) string {
				return writeOfflineBoltSnapshotWith(t, flagSpec, func(t *testing.T, db persistent.DBWrapper) {
					bootSourceRestoreS1(t, db, persistent.SegmentChangesItem{
						Name: "s1", ExactCursorPresent: true, ExactCursor: 30,
						FloorPresent: true, Floor: 5, FloorOrigin: persistent.SegmentFloorOriginRebuild,
					})
				})
			},
		},
		{
			name: "restored-cursor floor",
			write: func(t *testing.T, flagSpec string) string {
				return writeOfflineBoltSnapshotWith(t, flagSpec, func(t *testing.T, db persistent.DBWrapper) {
					bootSourceRestoreS1(t, db, persistent.SegmentChangesItem{
						Name: "s1", ExactCursorPresent: true, ExactCursor: 30,
						FloorPresent: true, Floor: 30, FloorOrigin: persistent.SegmentFloorOriginRestoredCursor,
					})
				})
			},
		},
	}

	for _, tc := range refusals {
		t.Run(tc.name+" is refused and leaves no temp file", func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("TMPDIR", dir)

			cfg := offlineRedisCfg(t, "tmprefusal", "1")
			cfg.Storage.Redis.Enabled = false
			cfg.Initialization.Snapshot = tc.write(t, cfg.FlagSpecVersion)

			boot, err := bootOffline(logger, cfg)
			assertInvalidConfiguration(t, err)
			assert.Nil(t, boot)
			assert.Empty(t, regularFilesIn(t, dir), "refused snapshot left a temp file behind")
		})
	}

	t.Run("valid complete snapshot keeps one temp file owned by the boot", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("TMPDIR", dir)

		cfg := offlineRedisCfg(t, "tmpcontrol", "1")
		cfg.Storage.Redis.Enabled = false
		cfg.Initialization.Snapshot = writeOfflineBoltSnapshot(t, cfg.FlagSpecVersion)

		boot, err := bootOffline(logger, cfg)
		if err != nil {
			t.Fatalf("expected the snapshot to boot, got %v", err)
		}
		assert.Equal(t, BootSourceSnapshotFile, boot.source)

		files := regularFilesIn(t, dir)
		if assert.Len(t, files, 1) {
			assert.True(t, strings.HasPrefix(files[0], "split.proxy."), "unexpected temp file %q", files[0])
		}

		if err := boot.dbInstance.Discard(); err != nil {
			t.Fatalf("discard boot db: %v", err)
		}
		// Discard only removes the file when the wrapper is a temp (in-memory) database. Recorded here as observed behavior.
		t.Logf("regular files in temp dir after boot.dbInstance.Discard(): %v", regularFilesIn(t, dir))
	})
}

// bootCloseCounter forwards to a boot read client and counts Close calls.
type bootCloseCounter struct {
	bootReadClient
	closes *atomic.Int32
}

func (c bootCloseCounter) Close() error {
	c.closes.Add(1)
	return c.bootReadClient.Close()
}

// countBootClientLifecycle wraps the newBootReadClient seam, counting opens and Close calls on the returned clients.
func countBootClientLifecycle(t *testing.T) (opens, closes *atomic.Int32) {
	t.Helper()
	var o, c atomic.Int32
	orig := newBootReadClient
	newBootReadClient = func(cfg *pconf.Main) (bootReadClient, error) {
		client, err := orig(cfg)
		if err != nil {
			return nil, err
		}
		o.Add(1)
		return bootCloseCounter{bootReadClient: client, closes: &c}, nil
	}
	t.Cleanup(func() { newBootReadClient = orig })
	return &o, &c
}

// TestOfflineBootCloseCountsOnRefusalAndSuccess: every boot read client opened on the offline path is closed.
func TestOfflineBootCloseCountsOnRefusalAndSuccess(t *testing.T) {
	logger := logging.NewLogger(nil)

	t.Run("redis selected", func(t *testing.T) {
		opens, closes := countBootClientLifecycle(t)
		fp := seedOfflineRedis(t, "closeredis")
		cfg := offlineRedisCfg(t, "closeredis", fp)

		boot, err := bootOffline(logger, cfg)
		if err != nil {
			t.Fatalf("expected a boot from redis, got %v", err)
		}
		t.Cleanup(func() { _ = boot.dbInstance.Discard() })
		assert.Equal(t, BootSourceRedis, boot.source)
		assert.GreaterOrEqual(t, opens.Load(), int32(1))
		assert.Equal(t, opens.Load(), closes.Load(), "opens and closes differ")
	})

	t.Run("snapshot selected over redis", func(t *testing.T) {
		opens, closes := countBootClientLifecycle(t)
		fp := seedOfflineRedisAboveCursor(t, "closesnap")
		cfg := offlineRedisCfg(t, "closesnap", fp)
		cfg.Initialization.Snapshot = writeOfflineBoltSnapshot(t, cfg.FlagSpecVersion)

		boot, err := bootOffline(logger, cfg)
		if err != nil {
			t.Fatalf("expected the snapshot to boot, got %v", err)
		}
		t.Cleanup(func() { _ = boot.dbInstance.Discard() })
		assert.Equal(t, BootSourceSnapshotFile, boot.source)
		t.Logf("redis clients opened on snapshot boot: %d", opens.Load())
		assert.Equal(t, opens.Load(), closes.Load(), "opens and closes differ")
	})

	t.Run("refused snapshot with complete redis fallback", func(t *testing.T) {
		opens, closes := countBootClientLifecycle(t)
		fp := seedOfflineRedis(t, "closemarker")
		cfg := offlineRedisCfg(t, "closemarker", fp)
		cfg.Initialization.Snapshot = writeOfflineMarkerSnapshot(t, cfg.FlagSpecVersion)

		boot, err := bootOffline(logger, cfg)
		if err != nil {
			t.Fatalf("expected a boot from redis, got %v", err)
		}
		t.Cleanup(func() { _ = boot.dbInstance.Discard() })
		assert.Equal(t, BootSourceRedis, boot.source)
		assert.GreaterOrEqual(t, opens.Load(), int32(1))
		assert.Equal(t, opens.Load(), closes.Load(), "opens and closes differ")
	})

	t.Run("init error with corrupt snapshot and foreign fingerprint", func(t *testing.T) {
		opens, closes := countBootClientLifecycle(t)
		fp := seedOfflineRedis(t, "closeforeign")
		cfg := offlineRedisCfg(t, "closeforeign", fp+"1")
		cfg.Initialization.Snapshot = writeCorruptOfflineSnapshot(t, cfg.FlagSpecVersion)

		_, err := bootOffline(logger, cfg)
		assertInvalidConfiguration(t, err)
		t.Logf("redis clients opened on init error: %d", opens.Load())
		assert.Equal(t, opens.Load(), closes.Load(), "opens and closes differ")
	})
}

// TestStartOfflineRemovesTempSnapshotOnSetupError proves that a failure after a successful snapshot boot removes the
// private payload copy before startOffline returns.
func TestStartOfflineRemovesTempSnapshotOnSetupError(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)

	cfg := offlineRedisCfg(t, "tmpstartofflineerror", "1")
	cfg.Storage.Redis.Enabled = false
	cfg.Initialization.Snapshot = writeOfflineBoltSnapshot(t, cfg.FlagSpecVersion)
	cfg.Initialization.OverridesFile = filepath.Join(t.TempDir(), "missing-overrides.json")

	err := startOffline(logging.NewLogger(nil), cfg)
	assert.Error(t, err, "startOffline accepted a missing overrides file")
	assert.Empty(t, regularFilesIn(t, dir), "startOffline left a temporary snapshot payload after its setup error")
}

// TestStartOfflineRemovesTempSnapshotAfterServing proves that graceful shutdown removes the private payload copy while
// leaving bootOffline's direct-call ownership contract unchanged. The child process isolates signal and server state.
func TestStartOfflineRemovesTempSnapshotAfterServing(t *testing.T) {
	if !isolatedStartTest(t) {
		return
	}
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)

	cfg := offlineRedisCfg(t, "tmpstartofflineserving", "1")
	cfg.Storage.Redis.Enabled = false
	cfg.Initialization.Snapshot = writeOfflineBoltSnapshot(t, cfg.FlagSpecVersion)
	cfg.Admin.Host = "127.0.0.1"
	cfg.Admin.Port = freeTCPPort(t)
	cfg.Server.Host = "127.0.0.1"
	cfg.Server.Port = freeTCPPort(t)

	safetySignals := make(chan os.Signal, 1)
	signal.Notify(safetySignals, syscall.SIGTERM)
	defer signal.Stop(safetySignals)

	hooked := make(chan struct{}, 1)
	afterOfflineRestoreHook = func(_ *storage.ProxySplitStorageImpl, _ *storage.ProxyRuleBasedSegmentsStorageImpl, _ *storage.ProxySegmentStorageImpl) {
		hooked <- struct{}{}
	}
	t.Cleanup(func() { afterOfflineRestoreHook = nil })

	startErr := make(chan error, 1)
	go func() { startErr <- startOffline(logging.NewLogger(nil), cfg) }()

	select {
	case <-hooked:
	case err := <-startErr:
		t.Fatalf("startOffline returned before serving: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("offline restore hook not reached")
	}

	url := fmt.Sprintf("http://127.0.0.1:%d/admin/snapshot", cfg.Admin.Port)
	status, body := getWhenReady(t, url, 30*time.Second)
	if status != http.StatusOK {
		t.Fatalf("offline admin snapshot: status = %d, want 200 (body %q)", status, body)
	}

	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	timeout := time.After(30 * time.Second)
	for {
		select {
		case err := <-startErr:
			assert.NoError(t, err, "startOffline returned an error after graceful shutdown")
			assert.Empty(t, regularFilesIn(t, dir), "startOffline left a temporary snapshot payload after shutdown")
			return
		case <-ticker.C:
			if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
				t.Fatalf("send SIGTERM to isolated offline proxy: %v", err)
			}
		case <-timeout:
			t.Fatal("startOffline did not return after SIGTERM")
		}
	}
}
