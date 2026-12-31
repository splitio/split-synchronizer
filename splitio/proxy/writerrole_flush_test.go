package proxy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/redis"
	"github.com/stretchr/testify/require"

	"github.com/splitio/split-synchronizer/v5/splitio/common"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/internal/testenv"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"
	"github.com/splitio/split-synchronizer/v5/splitio/util"
	"github.com/stretchr/testify/assert"
)

type fullFlushRedisServer struct {
	port     int
	password string
	admin    *goredis.Client
	attempts int
}

func startFullFlushRedis(t *testing.T) *fullFlushRedisServer {
	t.Helper()
	return startFullFlushRedisWithFirstBind(t, nil)
}

// startFullFlushRedisWithFirstBind retries a fresh port when a child cannot bind or finish startup. firstBind can hold
// the first reserved port to inject a real bind collision; it runs only for the first attempt.
func startFullFlushRedisWithFirstBind(t *testing.T, firstBind func(int) func() error) *fullFlushRedisServer {
	t.Helper()
	bin, err := exec.LookPath("redis-server")
	if err != nil {
		if os.Getenv("PURGE_OOM_TEST") == "1" || testenv.CIEnabled(os.Getenv("CI")) {
			require.NoError(t, err, "redis-server is required in CI and by the isolated test runner")
		}
		t.Skip("redis-server is not on PATH; skipping the full-flush recovery test")
	}
	passwordBytes := make([]byte, 32)
	_, err = rand.Read(passwordBytes)
	require.NoError(t, err, "generate private Redis password")
	password := hex.EncodeToString(passwordBytes)

	const maxAttempts = 3
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		port := listener.Addr().(*net.TCPAddr).Port
		require.NoError(t, listener.Close())
		require.NotEqual(t, 6379, port)
		require.NotEqual(t, 6390, port)
		var releaseCollision func() error
		if attempt == 1 && firstBind != nil {
			releaseCollision = firstBind(port)
		}

		cmd := exec.Command(bin, "--port", strconv.Itoa(port), "--bind", "127.0.0.1", "--save", "", "--appendonly", "no", "--dir", t.TempDir(), "--requirepass", password)
		if err := cmd.Start(); err != nil {
			if releaseCollision != nil {
				require.NoError(t, releaseCollision())
			}
			if attempt == maxAttempts {
				require.NoError(t, err, "start private redis-server")
			}
			continue
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		reaped := false
		// Every child has exactly one Wait. A failed attempt is reaped before retry; the live child is reaped at cleanup.
		t.Cleanup(func() {
			if reaped {
				return
			}
			// G-1: process cleanup is best-effort because teardown cannot recover from kill or wait failures.
			_ = cmd.Process.Kill()
			<-done
		})
		admin := goredis.NewClient(&goredis.Options{
			Addr:         fmt.Sprintf("127.0.0.1:%d", port),
			Password:     password,
			MaxRetries:   -1,
			DialTimeout:  100 * time.Millisecond,
			ReadTimeout:  100 * time.Millisecond,
			WriteTimeout: 100 * time.Millisecond,
		})
		ready := false
		var pingErr error
		deadline := time.Now().Add(time.Second)
		for !ready && !reaped && time.Now().Before(deadline) {
			select {
			case <-done:
				reaped = true
				continue
			default:
			}
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			pingErr = admin.Ping(ctx).Err()
			cancel()
			ready = pingErr == nil
			if !ready {
				time.Sleep(20 * time.Millisecond)
			}
		}
		if releaseCollision != nil {
			require.NoError(t, releaseCollision())
		}
		if ready {
			// G-1: admin cleanup is best-effort because teardown cannot recover from a close failure.
			t.Cleanup(func() { _ = admin.Close() })
			return &fullFlushRedisServer{port: port, password: password, admin: admin, attempts: attempt}
		}
		// G-1: closing a failed startup client is best-effort; the startup failure remains the actionable error.
		_ = admin.Close()
		if !reaped {
			// G-1: failed-attempt cleanup is best-effort because teardown cannot recover from a kill failure.
			_ = cmd.Process.Kill()
			<-done
			reaped = true
		}
		if attempt == maxAttempts {
			require.FailNow(t, "private redis-server did not start", "last ping error: %v", pingErr)
		}
	}
	return nil
}

func TestFullFlushMissingBinaryPolicy(t *testing.T) {
	if os.Getenv("SPLIT_TEST_FULL_FLUSH_MISSING_BINARY") == "1" {
		startFullFlushRedis(t)
		return
	}
	for _, tc := range []struct {
		name     string
		ci       string
		isolated string
		wantSkip bool
	}{
		{name: "local skip", wantSkip: true},
		{name: "CI requires binary", ci: "1"},
		{name: "isolated runner requires binary", isolated: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SPLIT_TEST_FULL_FLUSH_MISSING_BINARY", "1")
			t.Setenv("PATH", "")
			t.Setenv("CI", tc.ci)
			t.Setenv("PURGE_OOM_TEST", tc.isolated)
			cmd := exec.Command(os.Args[0], "-test.v", "-test.run=^TestFullFlushMissingBinaryPolicy$")
			output, err := cmd.CombinedOutput()
			if tc.wantSkip {
				require.NoError(t, err, string(output))
				assert.Contains(t, string(output), "--- SKIP: TestFullFlushMissingBinaryPolicy")
				return
			}
			require.Error(t, err, string(output))
			assert.Contains(t, string(output), "redis-server is required")
		})
	}
}

func TestFullFlushRedisRetriesFirstBindCollision(t *testing.T) {
	firstPort := 0
	srv := startFullFlushRedisWithFirstBind(t, func(port int) func() error {
		firstPort = port
		listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		require.NoError(t, err)
		return listener.Close
	})
	assert.Equal(t, 2, srv.attempts, "the first occupied port is reaped and retried once on a fresh port")
	assert.NotEqual(t, firstPort, srv.port)
	require.NoError(t, srv.admin.Ping(context.Background()).Err(), "the retry responds to this test's random password")
}

func fullFlushTermCount(logger *startTestLogger) int {
	return strings.Count(logger.dump(), "redis state: lease acquired, fence ")
}

func stopFullFlushSupervisor(t *testing.T, sup *redisStateSupervisor, timeout time.Duration) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		sup.Stop()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		t.Fatalf("supervisor Stop did not finish within %s", timeout)
	}
}

func waitForFullFlushCondition(t *testing.T, n *twoSupervisorNode, logger *startTestLogger, what string, cond func() bool, diagnostic func() string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			detail := ""
			if diagnostic != nil {
				detail = "\n" + diagnostic()
			}
			t.Fatalf("timed out waiting for %s%s\nsupervisor: %+v\nlogs:\n%s", what, detail, n.sup.Snapshot(), logger.dump())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func checkFullFlushState(ctx context.Context, admin *goredis.Client, keys redisstate.Keys, fingerprint string) error {
	meta, err := admin.HGetAll(ctx, keys.Meta()).Result()
	if err != nil {
		return fmt.Errorf("read meta hash %q: %w", keys.Meta(), err)
	}
	for field, want := range map[string]string{
		keys.FlagCursorField():                   "10",
		keys.RuleBasedSegmentCursorField():       "20",
		keys.SegmentCursorField("flush_segment"): "30",
		redisstate.FingerprintField:              fingerprint,
		redisstate.SchemaField:                   redisstate.SchemaVersion,
	} {
		if got := meta[field]; got != want {
			return fmt.Errorf("meta field %q: got %q, want %q", field, got, want)
		}
	}

	flagJSON, err := admin.HGet(ctx, keys.FlagData(), "flush_flag").Result()
	if err != nil {
		return fmt.Errorf("read flag %q payload: %w", "flush_flag", err)
	}
	var flag dtos.SplitDTO
	if err := json.Unmarshal([]byte(flagJSON), &flag); err != nil {
		return fmt.Errorf("decode flag %q payload: %w", "flush_flag", err)
	}
	if flag.Name != "flush_flag" || flag.ChangeNumber != 10 {
		return fmt.Errorf("restored flag: got name %q and change number %d", flag.Name, flag.ChangeNumber)
	}

	rbsJSON, err := admin.HGet(ctx, keys.RuleBasedSegmentData(), "flush_rbs").Result()
	if err != nil {
		return fmt.Errorf("read rule-based segment %q payload: %w", "flush_rbs", err)
	}
	var rbs dtos.RuleBasedSegmentDTO
	if err := json.Unmarshal([]byte(rbsJSON), &rbs); err != nil {
		return fmt.Errorf("decode rule-based segment %q payload: %w", "flush_rbs", err)
	}
	if rbs.Name != "flush_rbs" || rbs.ChangeNumber != 20 {
		return fmt.Errorf("restored rule-based segment: got name %q and change number %d", rbs.Name, rbs.ChangeNumber)
	}

	score, err := admin.ZScore(ctx, keys.SegmentActive("flush_segment"), "key1").Result()
	if err != nil {
		return fmt.Errorf("read segment %q member %q score: %w", "flush_segment", "key1", err)
	}
	if score != 30 {
		return fmt.Errorf("restored segment score: got %v, want 30", score)
	}
	return nil
}

func fullFlushStateReady(admin *goredis.Client, keys redisstate.Keys, fingerprint string, lastErr *error) func() bool {
	return func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer cancel()
		err := checkFullFlushState(ctx, admin, keys, fingerprint)
		*lastErr = err
		return err == nil
	}
}

// TestFullFlushStartsNewTermAndRestoresState uses a real, password-authenticated private Redis server.
// A full flush resets fence numbering, so the test counts acquisition terms without comparing fence values.
func TestFullFlushStartsNewTermAndRestoresState(t *testing.T) {
	srv := startFullFlushRedis(t)
	cfg := redisStateTestConfig(t)
	cfg.Storage.Redis.Connection.Host = "127.0.0.1"
	cfg.Storage.Redis.Connection.Port = srv.port
	cfg.Storage.Redis.Connection.Pass = srv.password
	cfg.Storage.Redis.Connection.Prefix = "t-full-flush-" + strconv.Itoa(srv.port)
	cfg.Storage.Redis.Connection.MaxRetries = -1
	cfg.Storage.Redis.LeaseTtlMs = 1000
	cfg.Storage.Redis.WriteBackoffMaxMs = 200

	_, splits, rbs, segments := newRedisStateTestStorages(t)
	splits.Update([]dtos.SplitDTO{{Name: "flush_flag", ChangeNumber: 10, Status: "ACTIVE"}}, nil, 10)
	require.NoError(t, rbs.Update([]dtos.RuleBasedSegmentDTO{{Name: "flush_rbs", ChangeNumber: 20, Status: "ACTIVE"}}, nil, 20))
	require.NoError(t, segments.Update("flush_segment", set.NewSet("key1"), set.NewSet(), 30))
	logger := &startTestLogger{}

	opts, err := common.ParseRedisOptions(&cfg.Storage.Redis.Connection)
	require.NoError(t, err)
	client, err := newRedisStateClient(opts, logger)
	require.NoError(t, err)
	keys, err := redisstate.NewKeys(client.Prefix(), cfg.Apikey, cfg.Storage.Redis.Namespace)
	require.NoError(t, err)
	fingerprint := util.ConfigFingerprint(cfg.Apikey, cfg.FlagSpecVersion, cfg.FlagSetsFilter)
	lease, err := redisstate.NewLeaseClient(opts)
	require.NoError(t, err)

	n := &twoSupervisorNode{}
	factory := productionWriterFactory(logger, lease)
	n.sup = newRedisStateSupervisor(cfg, logger, splits, rbs, segments, newSourceGate(true), roleDeps{
		clock: realClock{},
		lease: lease,
		newClient: func() (*redis.PrefixedRedisClient, error) {
			return newRedisStateClient(opts, logger)
		},
		newWriter: func(c *redis.PrefixedRedisClient, k redisstate.Keys, fp string, o redisstate.Options) (roleWriter, error) {
			w, err := factory(c, k, fp, o)
			if err != nil {
				return nil, err
			}
			cw := &countingWriter{roleWriter: w, owner: o.Owner, token: o.Token, reads: &n.reads}
			n.mu.Lock()
			n.writers = append(n.writers, cw)
			n.mu.Unlock()
			return cw, nil
		},
	})
	go n.sup.run()
	stopTimeout := time.Duration(cfg.Storage.Redis.StopTimeoutMs)*time.Millisecond + 2*time.Second
	t.Cleanup(func() { stopFullFlushSupervisor(t, n.sup, stopTimeout) })

	var lastStateErr error
	stateReady := fullFlushStateReady(srv.admin, keys, fingerprint, &lastStateErr)
	stateDiagnostic := func() string {
		if lastStateErr == nil {
			return "last state check: no result"
		}
		return fmt.Sprintf("last state check: %v", lastStateErr)
	}
	var first *countingWriter
	waitForFullFlushCondition(t, n, logger, "complete initial state", func() bool {
		first = n.lastWriter()
		if first == nil || first.starts.Load() != 1 || !n.isWriter() || fullFlushTermCount(logger) != 1 || !stateReady() {
			return false
		}
		status := first.Status()
		healthy, _ := n.sup.DependencyHealth()
		return status.Healthy && status.PendingChanges == 0 && status.LastSuccessUnixMs > 0 && n.sup.Status().Healthy && healthy
	}, stateDiagnostic)
	require.NotNil(t, first)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	require.NoError(t, checkFullFlushState(ctx, srv.admin, keys, fingerprint))
	cancel()

	ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
	var empty *goredis.StringSliceCmd
	_, err = srv.admin.TxPipelined(ctx, func(p goredis.Pipeliner) error {
		p.FlushAll(ctx)
		empty = p.Keys(ctx, "*")
		return nil
	})
	cancel()
	require.NoError(t, err)
	require.NotNil(t, empty)
	require.Empty(t, empty.Val(), "the private Redis keyspace must be empty immediately after FLUSHALL")

	var second *countingWriter
	var leaseOwner string
	var lastLeaseErr error
	leaseDiagnostic := func() string {
		if lastLeaseErr == nil {
			return "last lease observation: no result"
		}
		return fmt.Sprintf("last lease observation: %v", lastLeaseErr)
	}
	waitForFullFlushCondition(t, n, logger, "a second term with the same lease owner", func() bool {
		if fullFlushTermCount(logger) != 2 {
			return false
		}
		second = n.lastWriter()
		if second == nil || second == first {
			return false
		}
		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer cancel()
		leaseOwner, err = srv.admin.Get(ctx, keys.Lease()).Result()
		if err != nil {
			lastLeaseErr = fmt.Errorf("read lease %q owner: %w", keys.Lease(), err)
			return false
		}
		if leaseOwner != n.sup.owner {
			lastLeaseErr = fmt.Errorf("lease %q owner: got %q, want %q", keys.Lease(), leaseOwner, n.sup.owner)
			return false
		}
		lastLeaseErr = nil
		return true
	}, leaseDiagnostic)
	require.NotNil(t, second)
	require.NotSame(t, first, second)
	require.Equal(t, n.sup.owner, leaseOwner, "the same supervisor owner must reacquire the lease")

	waitForFullFlushCondition(t, n, logger, "complete restored state and health", func() bool {
		if n.lastWriter() != second || !n.isWriter() || fullFlushTermCount(logger) != 2 || !stateReady() {
			return false
		}
		status := second.Status()
		healthy, _ := n.sup.DependencyHealth()
		return second.starts.Load() == 1 && status.Healthy && status.PendingChanges == 0 && status.LastSuccessUnixMs > 0 && n.sup.Status().Healthy && healthy
	}, stateDiagnostic)
	ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
	require.NoError(t, checkFullFlushState(ctx, srv.admin, keys, fingerprint))
	cancel()
	require.Equal(t, 2, fullFlushTermCount(logger))
	require.True(t, n.isWriter())
	require.True(t, n.sup.Status().Healthy)
	healthy, message := n.sup.DependencyHealth()
	require.True(t, healthy, message)
	status := second.Status()
	require.True(t, status.Healthy)
	require.Zero(t, status.PendingChanges)
	require.Positive(t, status.LastSuccessUnixMs)
}

// heldFlagClient holds the first flag write made after armed. The hold is inside the Redis Eval call, after the write
// is queued and accepted by the live writer and before FLUSHALL can run.
type heldFlagClient struct {
	*redis.PrefixedRedisClient
	armed   *atomic.Bool
	held    *atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (c *heldFlagClient) Eval(script string, keys []string, args ...interface{}) error {
	if script == redisstate.FlagScript && c.armed.Load() && c.held.CompareAndSwap(false, true) {
		c.entered <- struct{}{}
		<-c.release
	}
	return c.PrefixedRedisClient.Eval(script, keys, args...)
}

// TestFullFlushWithInFlightWrite holds a flag write across a full flush. The write is queued on the live writer and
// its Redis Eval is held. FLUSHALL runs while it is held, then the Eval is released. The next term must restore the
// write from the storage.
func TestFullFlushWithInFlightWrite(t *testing.T) {
	srv := startFullFlushRedis(t)
	cfg := redisStateTestConfig(t)
	cfg.Storage.Redis.Connection.Host = "127.0.0.1"
	cfg.Storage.Redis.Connection.Port = srv.port
	cfg.Storage.Redis.Connection.Pass = srv.password
	cfg.Storage.Redis.Connection.Prefix = "t-held-write-" + strconv.Itoa(srv.port)
	cfg.Storage.Redis.Connection.MaxRetries = -1
	cfg.Storage.Redis.LeaseTtlMs = 1000
	cfg.Storage.Redis.WriteBackoffMaxMs = 200

	_, splits, rbs, segments := newRedisStateTestStorages(t)
	splits.Update([]dtos.SplitDTO{{Name: "flush_flag", ChangeNumber: 10, Status: "ACTIVE"}}, nil, 10)
	require.NoError(t, rbs.Update([]dtos.RuleBasedSegmentDTO{{Name: "flush_rbs", ChangeNumber: 20, Status: "ACTIVE"}}, nil, 20))
	require.NoError(t, segments.Update("flush_segment", set.NewSet("key1"), set.NewSet(), 30))
	logger := &startTestLogger{}

	opts, err := common.ParseRedisOptions(&cfg.Storage.Redis.Connection)
	require.NoError(t, err)
	client, err := newRedisStateClient(opts, logger)
	require.NoError(t, err)
	keys, err := redisstate.NewKeys(client.Prefix(), cfg.Apikey, cfg.Storage.Redis.Namespace)
	require.NoError(t, err)
	fingerprint := util.ConfigFingerprint(cfg.Apikey, cfg.FlagSpecVersion, cfg.FlagSetsFilter)
	lease, err := redisstate.NewLeaseClient(opts)
	require.NoError(t, err)

	var armed, held atomic.Bool
	gateEntered := make(chan struct{}, 1)
	gateRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseGate := func() { releaseOnce.Do(func() { close(gateRelease) }) }

	n := &twoSupervisorNode{}
	n.sup = newRedisStateSupervisor(cfg, logger, splits, rbs, segments, newSourceGate(true), roleDeps{
		clock: realClock{},
		lease: lease,
		newClient: func() (*redis.PrefixedRedisClient, error) {
			return newRedisStateClient(opts, logger)
		},
		newWriter: func(c *redis.PrefixedRedisClient, k redisstate.Keys, fp string, o redisstate.Options) (roleWriter, error) {
			wc := scoreClient{configClient: configClient{Client: &heldFlagClient{PrefixedRedisClient: c, armed: &armed, held: &held, entered: gateEntered, release: gateRelease}, ConfigReader: lease}, ScoreReader: lease}
			w, err := redisstate.NewWriter(wc, k, fp, o, logger)
			if err != nil {
				return nil, err
			}
			cw := &countingWriter{roleWriter: w, owner: o.Owner, token: o.Token, reads: &n.reads}
			n.mu.Lock()
			n.writers = append(n.writers, cw)
			n.mu.Unlock()
			return cw, nil
		},
	})
	go n.sup.run()
	stopTimeout := time.Duration(cfg.Storage.Redis.StopTimeoutMs)*time.Millisecond + 2*time.Second
	t.Cleanup(func() { stopFullFlushSupervisor(t, n.sup, stopTimeout) })
	t.Cleanup(releaseGate)

	var lastStateErr error
	stateReady := fullFlushStateReady(srv.admin, keys, fingerprint, &lastStateErr)
	stateDiagnostic := func() string {
		if lastStateErr == nil {
			return "last state check: no result"
		}
		return fmt.Sprintf("last state check: %v", lastStateErr)
	}
	var first *countingWriter
	waitForFullFlushCondition(t, n, logger, "complete initial state", func() bool {
		first = n.lastWriter()
		if first == nil || first.starts.Load() != 1 || !n.isWriter() || fullFlushTermCount(logger) != 1 || !stateReady() {
			return false
		}
		status := first.Status()
		healthy, _ := n.sup.DependencyHealth()
		return status.Healthy && status.PendingChanges == 0 && status.LastSuccessUnixMs > 0 && n.sup.Status().Healthy && healthy
	}, stateDiagnostic)
	require.NotNil(t, first)

	heldFlag := dtos.SplitDTO{Name: "held_flag", ChangeNumber: 10, Status: "ACTIVE"}
	before := first.Status()
	armed.Store(true)
	splits.Update([]dtos.SplitDTO{heldFlag}, nil, 10)
	first.PutFlags([]dtos.SplitDTO{heldFlag}, nil, 10)
	after := first.Status()
	require.Equal(t, before.RefusedChanges, after.RefusedChanges, "the held write is accepted by the live writer")
	require.Equal(t, before.RejectedChanges, after.RejectedChanges, "the held write is not rejected")
	require.Equal(t, before.DroppedChanges, after.DroppedChanges, "the held write is not dropped")

	select {
	case <-gateEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("the held flag write did not reach its Redis call")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_, err = srv.admin.TxPipelined(ctx, func(p goredis.Pipeliner) error {
		p.FlushAll(ctx)
		return nil
	})
	cancel()
	require.NoError(t, err)
	releaseGate()
	waitForFullFlushCondition(t, n, logger, "the held write to finish after release", func() bool {
		return first.Status().DroppedChanges == before.DroppedChanges+1
	}, nil)
	released := first.Status()
	require.Equal(t, before.RefusedChanges, released.RefusedChanges, "the held write is not refused")
	require.Equal(t, before.RejectedChanges, released.RejectedChanges, "the held write is not rejected")
	require.Contains(t, released.LastError, "PROXY_FENCED", "the held write runs after its lease is lost and is fenced")

	var second *countingWriter
	waitForFullFlushCondition(t, n, logger, "a second term with the held write restored", func() bool {
		if fullFlushTermCount(logger) != 2 {
			return false
		}
		second = n.lastWriter()
		if second == nil || second == first || !n.isWriter() || !stateReady() {
			return false
		}
		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer cancel()
		flagJSON, err := srv.admin.HGet(ctx, keys.FlagData(), heldFlag.Name).Result()
		if err != nil {
			return false
		}
		var restored dtos.SplitDTO
		if err := json.Unmarshal([]byte(flagJSON), &restored); err != nil {
			return false
		}
		status := second.Status()
		healthy, _ := n.sup.DependencyHealth()
		return restored.ChangeNumber == heldFlag.ChangeNumber && second.starts.Load() == 1 && status.Healthy && status.PendingChanges == 0 && status.LastSuccessUnixMs > 0 && n.sup.Status().Healthy && healthy
	}, stateDiagnostic)

	ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
	require.NoError(t, checkFullFlushState(ctx, srv.admin, keys, fingerprint))
	cancel()
	require.Equal(t, 2, fullFlushTermCount(logger))
	require.True(t, n.isWriter())
	healthy, message := n.sup.DependencyHealth()
	require.True(t, healthy, message)
	status := second.Status()
	require.True(t, status.Healthy)
	require.Zero(t, status.PendingChanges)
	require.Positive(t, status.LastSuccessUnixMs)
}
