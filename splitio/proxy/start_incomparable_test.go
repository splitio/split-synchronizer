package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	config "github.com/splitio/go-split-commons/v10/conf"
	"github.com/splitio/go-split-commons/v10/dtos"
	commonsredis "github.com/splitio/go-split-commons/v10/storage/redis"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/common"
	"github.com/splitio/split-synchronizer/v5/splitio/common/snapshot"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"
	"github.com/splitio/split-synchronizer/v5/splitio/util"
)

const startOpposingClientKey = "startTestClientKey-0123456789abcdef"

// writeStartSnapshotOpposing writes one snapshot payload holding flag snapFlag at flagCN and
// rule-based segment snapRBS at rbsCN. A negative CN omits that entity. Redis is seeded
// separately with flag startFlag at CN 3 and no rule-based segments, so the flag axis favors
// Redis (3 > 2) and the rule-based segment axis favors the snapshot (5 > -1), which makes the
// two boot sources incomparable.
func writeStartSnapshotOpposing(t *testing.T, cfg *pconf.Main, flagCN, rbsCN int64) string {
	t.Helper()
	return writeStartSnapshotWith(t, cfg, func(db persistent.DBWrapper, logger logging.LoggerInterface) {
		if flagCN >= 0 {
			persistent.NewSplitChangesCollection(db, logger).Update([]dtos.SplitDTO{startTestFlag("snapFlag", flagCN)}, nil, flagCN)
		}
		if rbsCN >= 0 {
			rb := dtos.RuleBasedSegmentDTO{Name: "snapRBS", Status: "ACTIVE", ChangeNumber: rbsCN, TrafficTypeName: "user"}
			persistent.NewRBChangesCollection(db, logger).Update([]dtos.RuleBasedSegmentDTO{rb}, nil, rbsCN)
		}
	})
}

// writeStartSnapshotWith runs populate against a fresh bolt payload and wraps it in a snapshot
// file. It returns the snapshot path.
func writeStartSnapshotWith(t *testing.T, cfg *pconf.Main, populate func(db persistent.DBWrapper, logger logging.LoggerInterface)) string {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "payload.db")
	db, err := persistent.NewBoltWrapper(dbPath, nil)
	if err != nil {
		t.Fatalf("bolt payload: %v", err)
	}
	populate(db, logging.NewLogger(nil))
	if err := db.Discard(); err != nil {
		t.Fatalf("close bolt payload: %v", err)
	}
	payload, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read bolt payload: %v", err)
	}
	hash := strconv.Itoa(int(util.HashAPIKey(cfg.Apikey + cfg.FlagSpecVersion + strings.Join(cfg.FlagSetsFilter, "::"))))
	snap, err := snapshot.New(snapshot.Metadata{Version: 1, Storage: 1, Hash: hash, FlagSpecVersion: cfg.FlagSpecVersion}, payload)
	if err != nil {
		t.Fatalf("snapshot.New: %v", err)
	}
	raw, err := snap.Encode()
	if err != nil {
		t.Fatalf("snapshot encode: %v", err)
	}
	path := filepath.Join(dir, "proxy.snapshot")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write snapshot: %v", err)
	}
	return path
}

// startSeedRedisRBS writes one rule-based segment at cn into the Redis state of cfg, mirroring
// startSeedFlagAndSegment: it takes the writer lease, drains the queue, then stops.
func startSeedRedisRBS(t *testing.T, cfg *pconf.Main, rb dtos.RuleBasedSegmentDTO, cn int64) {
	t.Helper()

	logger := logging.NewLogger(nil)
	redisCfg := &config.RedisConfig{
		Host:     "localhost",
		Port:     6379,
		Database: 0,
		Network:  "tcp",
		Prefix:   cfg.Storage.Redis.Connection.Prefix,
	}
	wclient, err := commonsredis.NewRedisClient(redisCfg, logger)
	if err != nil {
		t.Fatalf("redis client: %v", err)
	}
	keys, err := redisstate.NewKeys(wclient.Prefix(), cfg.Apikey, cfg.Storage.Redis.Namespace)
	if err != nil {
		t.Fatalf("redis keys: %v", err)
	}
	fingerprint := util.ConfigFingerprint(cfg.Apikey, cfg.FlagSpecVersion, cfg.FlagSetsFilter)
	opts, release := seedLease(t, redisCfg, keys, fingerprint)
	defer release()

	w, err := redisstate.NewWriter(wclient, keys, fingerprint, opts, logger)
	if err != nil {
		t.Fatalf("writer: %v", err)
	}
	if err := w.Start(nil); err != nil {
		t.Fatalf("writer start: %v", err)
	}
	w.PutRuleBasedSegments([]dtos.RuleBasedSegmentDTO{rb}, nil, cn)

	deadline := time.Now().Add(30 * time.Second)
	for w.Status().PendingChanges > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("writer did not drain pending changes within 30s")
		}
		time.Sleep(20 * time.Millisecond)
	}
	w.Stop()
}

// TestStartOnlineOpposingCursorsColdRebuildCloudUp: Redis and snapshot hold opposing cursors, so
// boot selects Cold and the first cloud sync starts from -1 without reusing either source.
func TestStartOnlineOpposingCursorsColdRebuildCloudUp(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}
	var mu sync.Mutex
	var sinces []string
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasSuffix(r.URL.Path, "/splitChanges") {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		since := r.URL.Query().Get("since")
		mu.Lock()
		sinces = append(sinces, since)
		mu.Unlock()
		_, _ = fmt.Fprintf(w, `{"splits":[],"since":%s,"till":%s}`, since, since)
	}))
	defer cloud.Close()

	cfg := startTestConfig(t, cloud.URL, startTestPrefix(t))
	cfg.Server.ClientApikeys = []string{startOpposingClientKey}
	startSeedRedisFlags(t, cfg)
	cfg.Initialization.Snapshot = writeStartSnapshotOpposing(t, cfg, 2, 5)

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)

	mu.Lock()
	got := append([]string(nil), sinces...)
	mu.Unlock()
	if len(got) == 0 || got[0] != "-1" {
		t.Fatalf("first cloud since = %v, want -1 (cold rebuild)\nlogs:\n%s", got, logger.dump())
	}
	if !logger.has("source=cold") {
		t.Fatalf("boot did not select cold for opposing cursors\nlogs:\n%s", logger.dump())
	}

	code, body, err := startGet(fmt.Sprintf("http://127.0.0.1:%d/api/splitChanges?since=-1", cfg.Server.Port), startOpposingClientKey)
	if err != nil {
		t.Fatalf("GET splitChanges: %v", err)
	}
	if code != http.StatusOK {
		t.Fatalf("GET splitChanges status = %d, want 200\nbody: %s", code, body)
	}
	if strings.Contains(string(body), "snapFlag") || strings.Contains(string(body), "startFlag") {
		t.Fatalf("cold rebuild served flags from a discarded source: %s", body)
	}
}

// TestStartOnlineOpposingCursorsCloudDownInitError: opposing cursors force Cold, and with cloud
// unreachable the Cold path retries with backoff and fails with ExitTaskInitialization.
func TestStartOnlineOpposingCursorsCloudDownInitError(t *testing.T) {
	startRequireRedis(t)

	cfg := startTestConfig(t, closedCloudURL(t), startTestPrefix(t))
	cfg.Server.ClientApikeys = []string{startOpposingClientKey}
	startSeedRedisFlags(t, cfg)
	cfg.Initialization.Snapshot = writeStartSnapshotOpposing(t, cfg, 2, 5)

	waits := recordColdStartSleeps(t, nil)
	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	select {
	case err := <-done:
		assertStartExit(t, err, common.ExitTaskInitialization, logger)
	case <-time.After(60 * time.Second):
		t.Fatalf("start did not return within 60s\nlogs:\n%s", logger.dump())
	}

	if !logger.has("source=cold") {
		t.Fatalf("boot did not select cold for opposing cursors\nlogs:\n%s", logger.dump())
	}
	want := []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}
	if len(*waits) != len(want) {
		t.Fatalf("cold retry waits = %v, want %v", *waits, want)
	}
	for i := range want {
		if (*waits)[i] != want[i] {
			t.Fatalf("cold retry waits = %v, want %v", *waits, want)
		}
	}
}

// TestStartOnlineRBSOnlyNewerRedisWins: flags tie at CN 3 and Redis holds rule-based segment
// redisRBS at CN 7 while the snapshot holds snapRBS at CN 4. Only the rule-based segment axis
// differs, so boot must select Redis and discard the snapshot.
func TestStartOnlineRBSOnlyNewerRedisWins(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}

	cloud := startHealthyCloudURL(t)
	cfg := startTestConfig(t, cloud, startTestPrefix(t))
	cfg.Server.ClientApikeys = []string{startOpposingClientKey}
	startSeedRedisFlags(t, cfg)
	startSeedRedisRBS(t, cfg, dtos.RuleBasedSegmentDTO{Name: "redisRBS", Status: "ACTIVE", ChangeNumber: 7, TrafficTypeName: "user"}, 7)
	cfg.Initialization.Snapshot = writeStartSnapshotOpposing(t, cfg, 3, 4)

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)

	if !logger.has("source=redis") {
		t.Fatalf("boot did not select redis for the newer rule-based segment\nlogs:\n%s", logger.dump())
	}
	if logger.has("Database created from snapshot at") {
		t.Fatalf("boot built a database from the losing snapshot\nlogs:\n%s", logger.dump())
	}

	code, body, err := startGet(fmt.Sprintf("http://127.0.0.1:%d/api/splitChanges?since=-1&rbSince=-1&s=1.3", cfg.Server.Port), startOpposingClientKey)
	if err != nil {
		t.Fatalf("GET splitChanges: %v", err)
	}
	if code != http.StatusOK {
		t.Fatalf("GET splitChanges status = %d, want 200\nbody: %s", code, body)
	}
	if !strings.Contains(string(body), "redisRBS") {
		t.Fatalf("splitChanges lacks the Redis rule-based segment redisRBS: %s", body)
	}
	if strings.Contains(string(body), "snapRBS") {
		t.Fatalf("splitChanges served the losing snapshot rule-based segment snapRBS: %s", body)
	}
	if strings.Contains(string(body), "snapFlag") {
		t.Fatalf("splitChanges served the losing snapshot flag snapFlag: %s", body)
	}
}

// TestStartOnlineSegmentOnlyNewerSnapshotWins: flags tie at CN 5 and rule-based segments are
// both absent. Redis holds segA at CN 5 with keys k1,k2, the snapshot holds segA at CN 6 with
// keys k1,k2,k3, and the shared flag references segA. Only the segment axis differs, so boot
// must select the snapshot and discard Redis.
func TestStartOnlineSegmentOnlyNewerSnapshotWins(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}

	cloud := startHealthyCloudURL(t)
	cfg := startTestConfig(t, cloud, startTestPrefix(t))
	cfg.Server.ClientApikeys = []string{startOpposingClientKey}
	startSeedFlagAndSegment(t, cfg)
	cfg.Initialization.Snapshot = writeStartSnapshotWith(t, cfg, func(db persistent.DBWrapper, logger logging.LoggerInterface) {
		persistent.NewSplitChangesCollection(db, logger).Update([]dtos.SplitDTO{startSegmentFlag()}, nil, 5)
		if err := persistent.NewSegmentChangesCollection(db, logger).Update("segA", set.NewSet("k1", "k2", "k3"), set.NewSet(), 6); err != nil {
			t.Fatalf("snapshot segA: %v", err)
		}
	})

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)

	if !logger.has("source=snapshotFile") {
		t.Fatalf("boot did not select the snapshot for the newer segment\nlogs:\n%s", logger.dump())
	}
	if !logger.has("Database created from snapshot at") {
		t.Fatalf("boot did not build a database from the winning snapshot\nlogs:\n%s", logger.dump())
	}

	code, body, err := startGet(fmt.Sprintf("http://127.0.0.1:%d/api/segmentChanges/segA?since=-1", cfg.Server.Port), startOpposingClientKey)
	if err != nil {
		t.Fatalf("GET segmentChanges: %v", err)
	}
	if code != http.StatusOK {
		t.Fatalf("GET segmentChanges status = %d, want 200\nbody: %s", code, body)
	}
	if !strings.Contains(string(body), "k3") {
		t.Fatalf("segmentChanges lacks snapshot-only key k3, so Redis segA was served: %s", body)
	}
}

// TestStartOnlineSegmentOnlyNewerRedisWins: flags tie at CN 5 and rule-based segments are
// both absent. Redis holds segA at CN 5 with keys k1,k2, the snapshot holds segA at CN 4 with
// key k1, and the shared flag references segA. Only the segment axis differs, so boot must
// select Redis and discard the snapshot.
func TestStartOnlineSegmentOnlyNewerRedisWins(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}

	cloud := startHealthyCloudURL(t)
	cfg := startTestConfig(t, cloud, startTestPrefix(t))
	cfg.Server.ClientApikeys = []string{startOpposingClientKey}
	startSeedFlagAndSegment(t, cfg)
	cfg.Initialization.Snapshot = writeStartSnapshotWith(t, cfg, func(db persistent.DBWrapper, logger logging.LoggerInterface) {
		persistent.NewSplitChangesCollection(db, logger).Update([]dtos.SplitDTO{startSegmentFlag()}, nil, 5)
		if err := persistent.NewSegmentChangesCollection(db, logger).Update("segA", set.NewSet("k1"), set.NewSet(), 4); err != nil {
			t.Fatalf("snapshot segA: %v", err)
		}
	})

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)

	if !logger.has("redis boot summary: source=redis") {
		t.Fatalf("boot did not select redis for the newer segment\nlogs:\n%s", logger.dump())
	}
	if logger.has("Database created from snapshot at") {
		t.Fatalf("boot built a database from the losing snapshot\nlogs:\n%s", logger.dump())
	}
}
