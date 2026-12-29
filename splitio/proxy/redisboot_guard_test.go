package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/splitio/split-synchronizer/v5/splitio/common"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"
	"github.com/splitio/split-synchronizer/v5/splitio/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func removalProbeCloudHandler(w http.ResponseWriter, r *http.Request) {
	if strings.Contains(r.URL.Path, "/segmentChanges/startSeg") && r.URL.Query().Get("since") == "-1" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"name":"startSeg","added":["alice","erin","frank"],"removed":["bob"],"since":-1,"till":10}`)
		return
	}
	parityCloudHandler(w, r)
}

func TestWarmBootServesBelowCursorWithCloudDown(t *testing.T) {
	startRequireRedis(t)
	if os.Getenv(parityRoleEnv) == "" {
		prefix := startTestPrefix(t)
		for _, role := range []string{"cold", "warm"} {
			cmd := exec.Command(os.Args[0], "-test.run=^TestWarmBootServesBelowCursorWithCloudDown$", "-test.count=1", "-test.v")
			cmd.Env = append(os.Environ(), parityRoleEnv+"="+role, parityPrefixEnv+"="+prefix)
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), "--- PASS: "+t.Name()) {
				t.Fatalf("%s child failed: %v\n%s", role, err, out)
			}
		}
		return
	}

	role := os.Getenv(parityRoleEnv)
	cloudURL := closedCloudURL(t)
	var cloud *httptest.Server
	if role == "cold" {
		cloud = httptest.NewServer(http.HandlerFunc(removalProbeCloudHandler))
		defer cloud.Close()
		cloudURL = cloud.URL
	}
	cfg := startTestConfig(t, cloudURL, os.Getenv(parityPrefixEnv))
	cfg.FlagSpecVersion = "1.3"
	cfg.Server.ClientApikeys = []string{paritySDKKey}
	cfg.Storage.Redis.WriteBackoffMaxMs = 200

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	if role == "cold" {
		waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)
		parityWaitMirrored(t, os.Getenv(parityPrefixEnv), done, logger)
		keys, err := redisstate.NewKeys(os.Getenv(parityPrefixEnv), cfg.Apikey, cfg.Storage.Redis.Namespace)
		require.NoError(t, err)
		raw := goredis.NewClient(&goredis.Options{Addr: "localhost:6379"})
		t.Cleanup(func() { require.NoError(t, raw.Close()) })
		score, err := raw.ZScore(context.Background(), keys.SegmentTombstones("startSeg"), "bob").Result()
		require.NoError(t, err, "cold sync did not mirror the seeded removal")
		assert.Equal(t, float64(10), score)
		_, err = raw.ZScore(context.Background(), keys.SegmentActive("startSeg"), "bob").Result()
		assert.ErrorIs(t, err, goredis.Nil)
		return
	}
	waitForStartLog(t, done, logger, "Failed to perform initial sync", 60*time.Second)
	if !logger.has("starting from redis state") {
		t.Fatalf("warm child did not boot from Redis\nlogs:\n%s", logger.dump())
	}

	var status int
	var body []byte
	client := &http.Client{Timeout: 2 * time.Second}
	ready := assert.Eventually(t, func() bool {
		req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/api/segmentChanges/startSeg?since=1", cfg.Server.Port), nil)
		if err != nil {
			return false
		}
		req.Header.Set("Authorization", "Bearer "+paritySDKKey)
		resp, err := client.Do(req)
		if err != nil {
			return false
		}
		body, err = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		status = resp.StatusCode
		return err == nil && status == http.StatusOK
	}, 30*time.Second, 50*time.Millisecond)
	require.True(t, ready, "warm boot did not serve the restored segment\nlogs:\n%s", logger.dump())

	var changes struct {
		Added   []string `json:"added"`
		Removed []string `json:"removed"`
		Since   int64    `json:"since"`
		Till    int64    `json:"till"`
	}
	require.NoError(t, json.Unmarshal(body, &changes))
	assert.Equal(t, int64(1), changes.Since)
	assert.Equal(t, int64(10), changes.Till)
	assert.ElementsMatch(t, []string{"alice", "erin", "frank"}, changes.Added)
	assert.ElementsMatch(t, []string{"bob"}, changes.Removed)
}

func TestOfflineAllKeysPolicyFailsStartup(t *testing.T) {
	const namespace = "offlineallkeys"
	port := freeTCPPort(t)
	bin, err := exec.LookPath("redis-server")
	if err != nil {
		t.Skipf("redis-server is not on PATH: %v", err)
	}
	cmd := exec.Command(bin, "--port", fmt.Sprint(port), "--bind", "127.0.0.1",
		"--save", "", "--appendonly", "no", "--maxmemory-policy", "allkeys-lru", "--dir", t.TempDir())
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	raw := goredis.NewClient(&goredis.Options{Addr: fmt.Sprintf("127.0.0.1:%d", port)})
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	require.Eventually(t, func() bool {
		return raw.Ping(context.Background()).Err() == nil
	}, 10*time.Second, 20*time.Millisecond, "throwaway Redis did not become ready")

	seed := redisStateTestConfig(t)
	seed.Storage.Redis.Namespace = namespace
	seed.Storage.Redis.Connection.Host = "127.0.0.1"
	seed.Storage.Redis.Connection.Port = int(port)
	startSeedRedisFlags(t, seed)
	fingerprint := util.ConfigFingerprint(seed.Apikey, seed.FlagSpecVersion, seed.FlagSetsFilter)
	cfg := offlineRedisCfg(t, namespace, fingerprint)
	cfg.Initialization.Snapshot = ""
	cfg.Storage.Redis.Connection.Host = "127.0.0.1"
	cfg.Storage.Redis.Connection.Port = int(port)
	cfg.Admin.Host = "127.0.0.1"
	cfg.Admin.Port = 0

	keys, err := redisstate.NewKeys(cfg.Storage.Redis.Connection.Prefix, cfg.Apikey, namespace)
	require.NoError(t, err)
	ctx := context.Background()
	policy, err := raw.ConfigGet(ctx, "maxmemory-policy").Result()
	require.NoError(t, err)
	require.Equal(t, "allkeys-lru", policy["maxmemory-policy"], "policy must be set only on the throwaway server")
	before, err := raw.Keys(ctx, cfg.Storage.Redis.Connection.Prefix+"*").Result()
	require.NoError(t, err)
	require.NotEmpty(t, before, "seed must write to the throwaway server")
	require.Contains(t, before, keys.Meta(), "seed metadata must be on the throwaway server")

	err = startOffline(&startTestLogger{}, cfg)
	var initErr *common.InitializationError
	require.True(t, errors.As(err, &initErr), "expected an initialization error, got %v", err)
	assert.Equal(t, common.ExitInvalidConfiguration, initErr.ExitCode())
	assert.Contains(t, err.Error(), "redis state is not usable offline")
	assert.Contains(t, err.Error(), "redis maxmemory-policy can evict state keys")

	after, err := raw.Keys(ctx, cfg.Storage.Redis.Connection.Prefix+"*").Result()
	require.NoError(t, err)
	assert.ElementsMatch(t, before, after, "offline policy refusal must not change the Redis key set")
	leases, err := raw.Exists(ctx, keys.Lease()).Result()
	require.NoError(t, err)
	assert.Zero(t, leases, "offline policy refusal must not acquire a writer lease")
}
