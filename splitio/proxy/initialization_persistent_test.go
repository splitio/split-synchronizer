package proxy

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/common"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	bolt "go.etcd.io/bbolt"
)

const (
	persistentStartPathEnv = "SPLIT_PROXY_TEST_PERSISTENT_PATH"
	persistentStartTempEnv = "SPLIT_PROXY_TEST_TMPDIR"
	persistentStartSnapEnv = "SPLIT_PROXY_TEST_SNAPSHOT"
)

func persistentStartDestination(t *testing.T) string {
	t.Helper()
	if destination := os.Getenv(persistentStartPathEnv); destination != "" {
		return destination
	}
	destination := filepath.Join(t.TempDir(), "proxy.db")
	t.Setenv(persistentStartPathEnv, destination)
	t.Setenv(persistentStartTempEnv, t.TempDir())
	return destination
}

func startPersistentCloudURL(t *testing.T, flagName string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasSuffix(r.URL.Path, "/splitChanges") {
			if _, err := w.Write([]byte(`{}`)); err != nil {
				t.Errorf("write non-split response: %v", err)
			}
			return
		}
		if r.URL.Query().Get("since") == "-1" {
			if _, err := fmt.Fprintf(w, `{"splits":[{"name":%q,"status":"ACTIVE","changeNumber":3,"trafficTypeName":"user","defaultTreatment":"off","conditions":[]}],"since":-1,"till":3}`, flagName); err != nil {
				t.Errorf("write initial splitChanges response: %v", err)
			}
			return
		}
		if _, err := w.Write([]byte(`{"splits":[],"since":3,"till":3}`)); err != nil {
			t.Errorf("write subsequent splitChanges response: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func runPersistentStartChild(t *testing.T, cfg *pconf.Main) {
	t.Helper()
	t.Setenv("TMPDIR", os.Getenv(persistentStartTempEnv))
	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)
}

func requirePersistentStartFlags(t *testing.T, path string, want ...string) {
	t.Helper()
	db, err := persistent.NewBoltWrapper(path, nil)
	if err != nil {
		t.Fatalf("open configured persistent file: %v", err)
	}
	flags, err := persistent.NewSplitChangesCollection(db, logging.NewLogger(nil)).FetchAll()
	if err != nil {
		t.Fatalf("read configured persistent file: %v", err)
	}
	if err := db.Discard(); err != nil {
		t.Fatalf("close configured persistent file: %v", err)
	}
	got := make(map[string]bool, len(flags))
	for _, flag := range flags {
		got[flag.Name] = true
	}
	if len(got) != len(want) {
		t.Errorf("persistent flag count = %d, want %d: %v", len(got), len(want), got)
	}
	for _, name := range want {
		if !got[name] {
			t.Errorf("persistent file does not contain %q: %v", name, got)
		}
	}
}

func requirePersistentStartTempGone(t *testing.T) {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(os.Getenv(persistentStartTempEnv), "splitio_*.db"))
	if err != nil {
		t.Fatalf("glob throwaway databases: %v", err)
	}
	if len(left) != 0 {
		t.Errorf("throwaway databases left behind: %v", left)
	}
}

func TestStartColdUsesConfiguredFile(t *testing.T) {
	destination := persistentStartDestination(t)
	if !isolatedStartTest(t) {
		requirePersistentStartFlags(t, destination, "coldFlag")
		requirePersistentStartTempGone(t)
		return
	}
	cfg := startTestConfig(t, startPersistentCloudURL(t, "coldFlag"), "")
	cfg.Storage.Redis.Enabled = false
	cfg.Storage.Persistent.Filename = destination
	runPersistentStartChild(t, cfg)
}

func TestStartRedisBootMovesToConfiguredFile(t *testing.T) {
	startRequireRedis(t)
	destination := persistentStartDestination(t)
	if !isolatedStartTest(t) {
		requirePersistentStartFlags(t, destination, "startFlag")
		requirePersistentStartTempGone(t)
		return
	}
	cfg := startTestConfig(t, startHealthyCloudURL(t), startTestPrefix(t))
	cfg.Storage.Persistent.Filename = destination
	startSeedRedisFlags(t, cfg)
	runPersistentStartChild(t, cfg)
}

func TestStartSnapshotBootMovesToConfiguredFile(t *testing.T) {
	destination := persistentStartDestination(t)
	snapshotPath := os.Getenv(persistentStartSnapEnv)
	var beforeHash [32]byte
	if snapshotPath == "" {
		seedCfg := startTestConfig(t, "http://127.0.0.1:1", "")
		snapshotPath = writeStartSnapshotCN(t, seedCfg, "", 5)
		t.Setenv(persistentStartSnapEnv, snapshotPath)
		before, err := os.ReadFile(snapshotPath)
		if err != nil {
			t.Fatalf("read snapshot before start: %v", err)
		}
		beforeHash = sha256.Sum256(before)
	}
	if !isolatedStartTest(t) {
		requirePersistentStartFlags(t, destination, "snapFlag")
		requirePersistentStartTempGone(t)
		after, readErr := os.ReadFile(snapshotPath)
		if readErr != nil {
			t.Fatalf("read snapshot after start: %v", readErr)
		}
		if sha256.Sum256(after) != beforeHash {
			t.Error("snapshot input bytes changed")
		}
		return
	}
	cfg := startTestConfig(t, startHealthyCloudURL(t), "")
	cfg.Storage.Redis.Enabled = false
	cfg.Initialization.Snapshot = snapshotPath
	cfg.Storage.Persistent.Filename = destination
	runPersistentStartChild(t, cfg)
}

func TestStartPersistentMoveFailureUsesDBExit(t *testing.T) {
	destination := filepath.Join(t.TempDir(), "proxy.db")
	foreign := []byte("foreign non-empty database")
	if err := os.WriteFile(destination, foreign, 0o600); err != nil {
		t.Fatalf("write foreign destination: %v", err)
	}
	before := sha256.Sum256(foreign)
	cfg := startTestConfig(t, closedCloudURL(t), "")
	cfg.Storage.Redis.Enabled = false
	cfg.Storage.Persistent.Filename = destination
	logger := &startTestLogger{}

	assertStartExit(t, start(logger, cfg), common.ExitErrorDB, logger)
	after, err := os.ReadFile(destination)
	if err != nil {
		t.Fatalf("read foreign destination: %v", err)
	}
	if sha256.Sum256(after) != before {
		t.Error("foreign destination bytes changed")
	}
}

func TestStartSnapshotMoveFailureRemovesTemporaryPayload(t *testing.T) {
	cfg := startTestConfig(t, closedCloudURL(t), "")
	snapshotPath := writeStartSnapshotCN(t, cfg, "", 5)
	before, err := os.ReadFile(snapshotPath)
	if err != nil {
		t.Fatalf("read snapshot before start: %v", err)
	}
	beforeHash := sha256.Sum256(before)

	destination := filepath.Join(t.TempDir(), "proxy.db")
	if err := os.WriteFile(destination, []byte("foreign non-empty database"), 0o600); err != nil {
		t.Fatalf("write foreign destination: %v", err)
	}
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)
	cfg.Storage.Redis.Enabled = false
	cfg.Initialization.Snapshot = snapshotPath
	cfg.Storage.Persistent.Filename = destination
	logger := &startTestLogger{}
	removalChecks := 0
	var removalOpenErr error
	originalRemoveSnapshotFile := removeSnapshotFile
	removeSnapshotFile = func(path string) error {
		removalChecks++
		var db *bolt.DB
		db, removalOpenErr = bolt.Open(path, 0o600, &bolt.Options{ReadOnly: true, Timeout: time.Second})
		if removalOpenErr == nil {
			removalOpenErr = db.Close()
		}
		return originalRemoveSnapshotFile(path)
	}
	t.Cleanup(func() { removeSnapshotFile = originalRemoveSnapshotFile })

	assertStartExit(t, start(logger, cfg), common.ExitErrorDB, logger)
	// the eligibility copy is removed first, then the boot payload, whose result the open check below keeps
	if removalChecks != 2 {
		t.Fatalf("temporary file removal checks = %d, want 2", removalChecks)
	}
	if removalOpenErr != nil {
		t.Errorf("boot DB was not closed before temporary payload removal: %v", removalOpenErr)
	}
	left, err := filepath.Glob(filepath.Join(tmpDir, "split.proxy.*.data"))
	if err != nil {
		t.Fatalf("glob temporary snapshot payloads: %v", err)
	}
	if len(left) != 0 {
		t.Errorf("temporary snapshot payloads left behind: %v", left)
	}
	after, err := os.ReadFile(snapshotPath)
	if err != nil {
		t.Fatalf("read snapshot after start: %v", err)
	}
	if sha256.Sum256(after) != beforeHash {
		t.Error("snapshot input bytes changed")
	}
}

func TestFailedBootDoesNotTouchConfiguredFile(t *testing.T) {
	destination := filepath.Join(t.TempDir(), "proxy.db")
	db, err := persistent.NewBoltWrapper(destination, nil)
	if err != nil {
		t.Fatalf("create destination: %v", err)
	}
	persistent.NewSplitChangesCollection(db, logging.NewLogger(nil)).Update([]dtos.SplitDTO{startTestFlag("staleFlag", 2)}, nil, 2)
	if err := db.Discard(); err != nil {
		t.Fatalf("close destination: %v", err)
	}
	before, err := os.ReadFile(destination)
	if err != nil {
		t.Fatalf("read destination: %v", err)
	}
	beforeHash := sha256.Sum256(before)
	cfg := startTestConfig(t, closedCloudURL(t), "failed-boot")
	cfg.Storage.Persistent.Filename = destination
	original := newBootReadClient
	newBootReadClient = func(*pconf.Main) (bootReadClient, error) {
		return nil, errors.New("injected boot read failure")
	}
	t.Cleanup(func() { newBootReadClient = original })

	if err := start(&startTestLogger{}, cfg); err == nil {
		t.Fatal("start succeeded despite the injected boot failure")
	}
	after, err := os.ReadFile(destination)
	if err != nil {
		t.Fatalf("read destination after failed boot: %v", err)
	}
	if sha256.Sum256(after) != beforeHash {
		t.Error("failed boot changed the configured file")
	}
}

func TestStartReusesPathWithoutStaleData(t *testing.T) {
	destination := persistentStartDestination(t)
	if os.Getenv(startChildEnv) != t.Name() {
		db, err := persistent.NewBoltWrapper(destination, nil)
		if err != nil {
			t.Fatalf("create stale destination: %v", err)
		}
		persistent.NewSplitChangesCollection(db, logging.NewLogger(nil)).Update([]dtos.SplitDTO{startTestFlag("staleFlag", 2)}, nil, 2)
		if err := db.Discard(); err != nil {
			t.Fatalf("close stale destination: %v", err)
		}
	}
	if !isolatedStartTest(t) {
		requirePersistentStartFlags(t, destination, "freshFlag")
		requirePersistentStartTempGone(t)
		return
	}
	cfg := startTestConfig(t, startPersistentCloudURL(t, "freshFlag"), "")
	cfg.Storage.Redis.Enabled = false
	cfg.Storage.Persistent.Filename = destination
	runPersistentStartChild(t, cfg)
}

func TestStartEmptyFilenameCreatesAndRemovesThrowaway(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	requestStarted := make(chan struct{})
	releaseRequest := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(releaseRequest) })
	var requestOnce sync.Once
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasSuffix(r.URL.Path, "/splitChanges") {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		requestOnce.Do(func() { close(requestStarted) })
		select {
		case <-releaseRequest:
		case <-r.Context().Done():
			return
		}
		http.Error(w, "injected first-sync failure", http.StatusInternalServerError)
	}))
	t.Cleanup(func() {
		releaseOnce()
		cloud.Close()
	})
	cfg := startTestConfig(t, cloud.URL, "")
	cfg.Storage.Redis.Enabled = false
	cfg.Storage.Persistent.Filename = ""
	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)

	select {
	case <-requestStarted:
	case err := <-done:
		t.Fatalf("start returned before the first sync request: %v\nlogs:\n%s", err, logger.dump())
	case <-time.After(10 * time.Second):
		t.Fatal("start did not reach the first sync request")
	}
	created, err := filepath.Glob(filepath.Join(tmp, "splitio_*.db"))
	releaseOnce()
	if err != nil {
		t.Fatalf("glob throwaway databases during start: %v", err)
	}
	select {
	case err := <-done:
		assertStartExit(t, err, common.ExitTaskInitialization, logger)
	case <-time.After(10 * time.Second):
		t.Fatal("start did not return after the first sync failure")
	}
	if len(created) != 1 {
		t.Errorf("throwaway databases observed during start = %d, want 1: %v", len(created), created)
	}
	left, err := filepath.Glob(filepath.Join(tmp, "splitio_*.db"))
	if err != nil {
		t.Fatalf("glob throwaway databases after start: %v", err)
	}
	if len(left) != 0 {
		t.Errorf("throwaway databases left behind: %v", left)
	}
}
