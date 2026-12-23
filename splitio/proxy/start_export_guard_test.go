package proxy

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	config "github.com/splitio/go-split-commons/v10/conf"
	"github.com/splitio/go-split-commons/v10/dtos"
	commonsredis "github.com/splitio/go-split-commons/v10/storage/redis"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/common"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"
	"github.com/splitio/split-synchronizer/v5/splitio/util"
)

const (
	startExportGuardSDKKey      = "startTestSdkKey-0123456789abcdef"
	startExportGuardRefusedText = "snapshot export is temporarily unavailable"
)

// startSegmentFlag is a flag whose rollout matcher references segA, so the
// reader restores segA from Redis together with the flag.
func startSegmentFlag() dtos.SplitDTO {
	return dtos.SplitDTO{
		Name:             "startSegFlag",
		Status:           "ACTIVE",
		ChangeNumber:     5,
		TrafficTypeName:  "user",
		DefaultTreatment: "off",
		Conditions: []dtos.ConditionDTO{{
			ConditionType: "ROLLOUT",
			MatcherGroup: dtos.MatcherGroupDTO{
				Combiner: "AND",
				Matchers: []dtos.MatcherDTO{{
					MatcherType:        "IN_SEGMENT",
					UserDefinedSegment: &dtos.UserDefinedSegmentMatcherDataDTO{SegmentName: "segA"},
				}},
			},
			Partitions: []dtos.PartitionDTO{{Treatment: "on", Size: 100}},
		}},
	}
}

// startSeedFlagAndSegment writes flag startSegFlag (cn 5) and segment segA (keys k1, k2, cn 5) to Redis.
func startSeedFlagAndSegment(t *testing.T, cfg *pconf.Main) {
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
	w.PutFlags([]dtos.SplitDTO{startSegmentFlag()}, nil, 5)
	w.PutSegment("segA", []string{"k1", "k2"}, nil, 5)

	deadline := time.Now().Add(30 * time.Second)
	for w.Status().PendingChanges > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("writer did not drain pending changes within 30s")
		}
		time.Sleep(20 * time.Millisecond)
	}
	w.Stop()
}

// startGet performs a GET with an optional bearer key and returns status and body. A refused connection is retried for
// a short bounded time: the boot log line a test waits for can precede the listener accepting connections.
func startGet(url, key string) (int, []byte, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return 0, nil, err
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	var resp *http.Response
	deadline := time.Now().Add(15 * time.Second)
	for {
		resp, err = http.DefaultClient.Do(req)
		if err == nil || !errors.Is(err, syscall.ECONNREFUSED) || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, body, err
}

// waitForAdminSnapshot polls url until it returns want and, when wantBody is non-empty, a body containing it.
func waitForAdminSnapshot(t *testing.T, url string, want int, wantBody string, timeout time.Duration) []byte {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		status, body, err := startGet(url, "")
		if err == nil && status == want && strings.Contains(string(body), wantBody) {
			return body
		}
		if time.Now().After(deadline) {
			t.Fatalf("/admin/snapshot did not return %d with %q within %s; last status=%d err=%v body=%.200s",
				want, wantBody, timeout, status, err, body)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestStartRedisSelectedBelowFloorUpstreamAndExportGuard(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}

	var segmentHits atomic.Int32
	splitsHit := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseCloud := func() { releaseOnce.Do(func() { close(release) }) }

	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/splitChanges"):
			select {
			case splitsHit <- struct{}{}:
			default:
			}
			<-release
			since := r.URL.Query().Get("since")
			if since == "" {
				since = "-1"
			}
			_, _ = fmt.Fprintf(w, `{"splits":[],"since":%s,"till":%s}`, since, since)
		case strings.Contains(r.URL.Path, "/segmentChanges/segA"):
			segmentHits.Add(1)
			since := r.URL.Query().Get("since")
			if since == "" {
				since = "-1"
			}
			_, _ = fmt.Fprintf(w, `{"name":"segA","added":["k1","k2"],"removed":[],"since":%s,"till":5}`, since)
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer cloud.Close()
	defer releaseCloud()

	cfg := startTestConfig(t, cloud.URL, startTestPrefix(t))
	cfg.Server.ClientApikeys = []string{startExportGuardSDKKey}
	startSeedFlagAndSegment(t, cfg)

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "starting from redis state", 60*time.Second)

	select {
	case <-splitsHit:
	case <-time.After(60 * time.Second):
		t.Fatalf("synchronizer never called /splitChanges\nlogs:\n%s", logger.dump())
	}

	snapshotURL := fmt.Sprintf("http://127.0.0.1:%d/admin/snapshot", cfg.Admin.Port)
	segmentURL := fmt.Sprintf("http://127.0.0.1:%d/api/segmentChanges/segA", cfg.Server.Port)

	// While the cloud split fetch is blocked, the export guard must refuse snapshots.
	waitForAdminSnapshot(t, snapshotURL, http.StatusServiceUnavailable, startExportGuardRefusedText, 60*time.Second)

	// since=2 is below the restored floor (cn 5), so the SDK request must fall back upstream.
	beforeBelow := segmentHits.Load()
	status, body, err := startGet(segmentURL+"?since=2", startExportGuardSDKKey)
	if err != nil {
		t.Fatalf("since=2 request failed: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("since=2 status=%d want 200 body=%.200s", status, body)
	}
	if afterBelow := segmentHits.Load(); afterBelow <= beforeBelow {
		t.Fatalf("since=2 did not reach cloud /segmentChanges/segA (hits before=%d after=%d)", beforeBelow, afterBelow)
	}

	// since=5 is at the restored floor, so the request must be served locally.
	beforeAt := segmentHits.Load()
	status, body, err = startGet(segmentURL+"?since=5", startExportGuardSDKKey)
	if err != nil {
		t.Fatalf("since=5 request failed: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("since=5 status=%d want 200 body=%.200s", status, body)
	}
	if afterAt := segmentHits.Load(); afterAt != beforeAt {
		t.Fatalf("since=5 reached cloud /segmentChanges/segA (hits before=%d after=%d)", beforeAt, afterAt)
	}

	// Still blocked: the guard must keep refusing.
	waitForAdminSnapshot(t, snapshotURL, http.StatusServiceUnavailable, startExportGuardRefusedText, 10*time.Second)

	releaseCloud()

	outDir := t.TempDir()
	body = waitForAdminSnapshot(t, snapshotURL, http.StatusOK, "", 30*time.Second)
	if len(body) == 0 {
		t.Fatalf("/admin/snapshot returned 200 with an empty body")
	}
	outPath := filepath.Join(outDir, "snapshot.bin")
	if err := os.WriteFile(outPath, body, 0o600); err != nil {
		t.Fatalf("write snapshot: %v", err)
	}
	t.Logf("snapshot saved to %s (%d bytes)", outPath, len(body))
}

// startExportOutEnv carries the output path into the export child process.
const startExportOutEnv = "SPLIT_PROXY_START_EXPORT_OUT"

// startExportCloud serves empty split deltas and a segA delta that matches the Redis seed, so the seeded state is the only data source.
func startExportCloud(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		since := r.URL.Query().Get("since")
		if since == "" {
			since = "-1"
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/splitChanges"):
			_, _ = fmt.Fprintf(w, `{"splits":[],"since":%s,"till":%s}`, since, since)
		case strings.Contains(r.URL.Path, "/segmentChanges/segA"):
			// Mirror the Redis seed (segA k1,k2 at change number 5) so a cloud sync cannot wipe it.
			if since == "-1" || since == "0" || since == "2" || since == "4" {
				_, _ = fmt.Fprintf(w, `{"name":"segA","added":["k1","k2"],"removed":[],"since":%s,"till":5}`, since)
			} else {
				_, _ = fmt.Fprintf(w, `{"name":"segA","added":[],"removed":[],"since":%s,"till":%s}`, since, since)
			}
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// startExportFixture returns the path of a snapshot exported from a Redis-selected online proxy. The export
// runs in its own child process, because a successful start blocks and owns process-wide shutdown state.
func startExportFixture(t *testing.T) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "export.bin")
	cmd := exec.Command(os.Args[0], "-test.run=^TestStartExportFixtureChild$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), startChildEnv+"=TestStartExportFixtureChild", startExportOutEnv+"="+out)
	raw, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(raw), "--- PASS: TestStartExportFixtureChild") {
		t.Fatalf("export child failed: %v\n%s", err, raw)
	}
	return out
}

// TestStartExportFixtureChild is the export child used by startExportFixture. It only runs with startExportOutEnv set.
func TestStartExportFixtureChild(t *testing.T) {
	out := os.Getenv(startExportOutEnv)
	if out == "" {
		t.Skip("runs only as a child of startExportFixture")
	}
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}

	cloud := startExportCloud(t)
	cfg := startTestConfig(t, cloud.URL, startTestPrefix(t))
	cfg.Server.ClientApikeys = []string{startExportGuardSDKKey}
	startSeedFlagAndSegment(t, cfg)

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "starting from redis state", 60*time.Second)

	snapshotURL := fmt.Sprintf("http://127.0.0.1:%d/admin/snapshot", cfg.Admin.Port)
	body := waitForAdminSnapshot(t, snapshotURL, http.StatusOK, "", 60*time.Second)
	if err := os.WriteFile(out, body, 0o600); err != nil {
		t.Fatalf("write export: %v", err)
	}
}

// TestStartExportedSnapshotBootsOnlineIntoEmptyRedis boots an online proxy on a new empty Redis prefix from
// an exported snapshot and checks that the snapshot is the source of segA.
func TestStartExportedSnapshotBootsOnlineIntoEmptyRedis(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}
	exportPath := startExportFixture(t)

	cloud := startExportCloud(t)
	cfg := startTestConfig(t, cloud.URL, startTestPrefix(t))
	cfg.Server.ClientApikeys = []string{startExportGuardSDKKey}
	cfg.Initialization.Snapshot = exportPath

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "redis boot summary: source=snapshotFile", 60*time.Second)

	segmentURL := fmt.Sprintf("http://127.0.0.1:%d/api/segmentChanges/segA?since=-1", cfg.Server.Port)
	deadline := time.Now().Add(30 * time.Second)
	for {
		status, body, err := startGet(segmentURL, startExportGuardSDKKey)
		if err == nil && status == http.StatusOK && strings.Contains(string(body), `"k1"`) && strings.Contains(string(body), `"k2"`) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("segA did not serve k1,k2 from the snapshot: status=%d err=%v body=%.300s\nlogs:\n%s",
				status, err, body, logger.dump())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestStartExportedSnapshotRefusedOffline boots offline from the same export and checks the refusal.
func TestStartExportedSnapshotRefusedOffline(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}
	exportPath := startExportFixture(t)

	cfg := startTestConfig(t, closedCloudURL(t), startTestPrefix(t))
	cfg.Apikey = ""
	cfg.Offline = true
	cfg.Storage.Redis.Enabled = false
	cfg.Initialization.Snapshot = exportPath

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	select {
	case err := <-done:
		assertStartExit(t, err, common.ExitInvalidConfiguration, logger)
		if err == nil || !strings.Contains(err.Error(), "inherited segment rebuild state") {
			t.Fatalf("offline refusal reason = %v, want the inherited segment rebuild state refusal\nlogs:\n%s", err, logger.dump())
		}
	case <-time.After(60 * time.Second):
		t.Fatalf("offline start did not return within 60s, so the export was not refused\nlogs:\n%s", logger.dump())
	}
}
