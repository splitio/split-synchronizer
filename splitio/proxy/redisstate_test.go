package proxy

import (
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	commonconf "github.com/splitio/go-split-commons/v10/conf"
	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/flagsets"
	commonredis "github.com/splitio/go-split-commons/v10/storage/redis"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/go-toolkit/v5/redis"
	"github.com/stretchr/testify/assert"

	"github.com/splitio/split-synchronizer/v5/splitio/common"
	"github.com/splitio/split-synchronizer/v5/splitio/common/conf"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"
)

func redisStateTestConfig(t *testing.T) *pconf.Main {
	t.Helper()
	cfg := &pconf.Main{}
	cfg.Apikey = "redis-state-test-apikey"
	cfg.FlagSpecVersion = "1.2"
	cfg.Storage.Redis.Enabled = true
	cfg.Storage.Redis.RetentionHours = 168
	cfg.Storage.Redis.LeaseTtlMs = 6000
	cfg.Storage.Redis.WriteMaxAttempts = 3
	cfg.Storage.Redis.WriteBackoffMaxMs = 1000
	cfg.Storage.Redis.MaxPendingChanges = 1000
	cfg.Storage.Redis.ChunkSize = 1000
	cfg.Storage.Redis.PurgeBatch = 500
	cfg.Storage.Redis.StopTimeoutMs = 10000
	cfg.Storage.Redis.Connection.Host = "localhost"
	cfg.Storage.Redis.Connection.Port = 6379
	cfg.Storage.Redis.Connection.Prefix = "t-" + t.Name()
	cfg.Storage.Redis.Connection.DialTimeout = 5
	cfg.Storage.Redis.Connection.ReadTimeout = 5
	cfg.Storage.Redis.Connection.WriteTimeout = 5
	cfg.Storage.Redis.Connection.PoolSize = 10
	return cfg
}

func assertInitError(t *testing.T, err error, exitCode int) {
	t.Helper()
	var initErr *common.InitializationError
	if !assert.ErrorAs(t, err, &initErr) {
		return
	}
	assert.Equal(t, exitCode, initErr.ExitCode())
}

func unprefixedKeys(prefix string, keys []string) []string {
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, strings.TrimPrefix(k, prefix+"."))
	}
	return out
}

func waitForRedisStateFlush(t *testing.T, writer *redisstate.Writer) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for writer.Status().PendingChanges > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("redis state queue not flushed: %+v", writer.Status())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSetupRedisStateDisabled(t *testing.T) {
	cfg := redisStateTestConfig(t)
	cfg.Storage.Redis.Enabled = false

	writer, err := setupRedisState(cfg, logging.NewLogger(nil), nil, nil, nil, nil)
	assert.NoError(t, err)
	assert.True(t, writer == nil)
}

func TestSetupRedisStateInvalidConfig(t *testing.T) {
	tests := []struct {
		name  string
		setup func(cfg *pconf.Main)
	}{
		{
			name: "tls ca file does not exist",
			setup: func(cfg *pconf.Main) {
				cfg.Storage.Redis.Connection.TLS = true
				cfg.Storage.Redis.Connection.TLSCACertificates = []string{filepath.Join(t.TempDir(), "missing-ca.pem")}
			},
		},
		{
			name: "tls client key without certificate",
			setup: func(cfg *pconf.Main) {
				cfg.Storage.Redis.Connection.TLS = true
				cfg.Storage.Redis.Connection.TLSClientKey = "client-key.pem"
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := redisStateTestConfig(t)
			tc.setup(cfg)

			writer, err := setupRedisState(cfg, logging.NewLogger(nil), nil, nil, nil, nil)
			assert.True(t, writer == nil)
			assertInitError(t, err, common.ExitInvalidConfiguration)
		})
	}
}

func TestSetupRedisStateRejectsNonPositiveSettings(t *testing.T) {
	tests := []struct {
		name  string
		setup func(cfg *pconf.Main)
	}{
		{name: "chunkSize zero", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.ChunkSize = 0 }},
		{name: "chunkSize negative", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.ChunkSize = -1 }},
		{name: "chunkSize above upper bound", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.ChunkSize = 10001 }},
		{name: "purgeBatch zero", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.PurgeBatch = 0 }},
		{name: "purgeBatch negative", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.PurgeBatch = -1 }},
		{name: "purgeBatch above upper bound", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.PurgeBatch = 5001 }},
		{name: "stopTimeoutMs zero", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.StopTimeoutMs = 0 }},
		{name: "stopTimeoutMs negative", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.StopTimeoutMs = -1 }},
		{name: "stopTimeoutMs above upper bound", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.StopTimeoutMs = 60001 }},
		{name: "maxPendingChanges zero", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.MaxPendingChanges = 0 }},
		{name: "maxPendingChanges negative", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.MaxPendingChanges = -1 }},
		{name: "retentionHours zero", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.RetentionHours = 0 }},
		{name: "retentionHours negative", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.RetentionHours = -1 }},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := redisStateTestConfig(t)
			tc.setup(cfg)

			writer, err := setupRedisState(cfg, logging.NewLogger(nil), nil, nil, nil, nil)
			assert.True(t, writer == nil)
			assertInitError(t, err, common.ExitInvalidConfiguration)
		})
	}
}

func TestSetupRedisStateRetentionHoursOverflow(t *testing.T) {
	tests := []struct {
		name  string
		hours int64
	}{
		{name: "hour to ms conversion overflows int64", hours: math.MaxInt64/3600000 + 1},
		{name: "hours to nanosecond duration overflows", hours: math.MaxInt64/int64(time.Hour) + 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := redisStateTestConfig(t)
			cfg.Storage.Redis.RetentionHours = tc.hours

			writer, err := setupRedisState(cfg, logging.NewLogger(nil), nil, nil, nil, nil)
			assert.True(t, writer == nil)
			assertInitError(t, err, common.ExitInvalidConfiguration)
		})
	}
}

func TestSetupRedisStateRejectsNonPositiveRetrySettings(t *testing.T) {
	tests := []struct {
		name  string
		setup func(cfg *pconf.Main)
	}{
		{name: "writeMaxAttempts zero", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.WriteMaxAttempts = 0 }},
		{name: "writeMaxAttempts negative", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.WriteMaxAttempts = -1 }},
		{name: "writeBackoffMaxMs zero", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.WriteBackoffMaxMs = 0 }},
		{name: "writeBackoffMaxMs negative", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.WriteBackoffMaxMs = -1 }},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := redisStateTestConfig(t)
			tc.setup(cfg)

			writer, err := setupRedisState(cfg, logging.NewLogger(nil), nil, nil, nil, nil)
			assert.True(t, writer == nil)
			assertInitError(t, err, common.ExitInvalidConfiguration)
		})
	}
}

func TestSetupRedisStateRejectsOutOfRangeRetryAndConnectionSettings(t *testing.T) {
	tests := []struct {
		name  string
		setup func(cfg *pconf.Main)
	}{
		{name: "writeMaxAttempts above upper bound", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.WriteMaxAttempts = 101 }},
		{name: "writeBackoffMaxMs above upper bound", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.WriteBackoffMaxMs = 3600001 }},
		{name: "maxPendingChanges above upper bound", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.MaxPendingChanges = 10000001 }},
		{name: "dialTimeout negative", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.Connection.DialTimeout = -1 }},
		{name: "readTimeout negative", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.Connection.ReadTimeout = -1 }},
		{name: "writeTimeout negative", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.Connection.WriteTimeout = -1 }},
		{name: "dialTimeout above upper bound", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.Connection.DialTimeout = 301 }},
		{name: "readTimeout above upper bound", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.Connection.ReadTimeout = 301 }},
		{name: "writeTimeout above upper bound", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.Connection.WriteTimeout = 301 }},
		{name: "maxRetries negative", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.Connection.MaxRetries = -1 }},
		{name: "maxRetries above upper bound", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.Connection.MaxRetries = 11 }},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := redisStateTestConfig(t)
			tc.setup(cfg)

			writer, err := setupRedisState(cfg, logging.NewLogger(nil), nil, nil, nil, nil)
			assert.True(t, writer == nil)
			assertInitError(t, err, common.ExitInvalidConfiguration)
		})
	}
}

func TestValidateRedisStateSettingsPoolSizeAndDb(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(cfg *pconf.Main)
		wantErr bool
	}{
		{name: "poolSize zero", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.Connection.PoolSize = 0 }, wantErr: true},
		{name: "poolSize negative", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.Connection.PoolSize = -1 }, wantErr: true},
		{name: "poolSize above upper bound", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.Connection.PoolSize = 10001 }, wantErr: true},
		{name: "poolSize lower bound", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.Connection.PoolSize = 1 }},
		{name: "poolSize upper bound", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.Connection.PoolSize = 10000 }},
		{name: "db negative", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.Connection.Db = -1 }, wantErr: true},
		{name: "db zero", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.Connection.Db = 0 }},
		{name: "db positive", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.Connection.Db = 15 }},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := redisStateTestConfig(t)
			tc.setup(cfg)

			err := validateRedisStateSettings(&cfg.Storage.Redis)
			if tc.wantErr {
				assertInitError(t, err, common.ExitInvalidConfiguration)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestLeaseTtlValidation(t *testing.T) {
	tests := []struct {
		name    string
		ttl     int64
		wantErr bool
		msg     string
	}{
		{name: "default", ttl: 15000},
		{name: "lower bound", ttl: 6000},
		{name: "upper bound", ttl: 3600000},
		{name: "below lower bound", ttl: 5999, wantErr: true, msg: "6000"},
		{name: "zero", ttl: 0, wantErr: true},
		{name: "negative", ttl: -1, wantErr: true},
		{name: "above upper bound", ttl: 3600001, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := redisStateTestConfig(t)
			cfg.Storage.Redis.LeaseTtlMs = tc.ttl

			err := validateRedisStateSettings(&cfg.Storage.Redis)
			if !tc.wantErr {
				assert.NoError(t, err)
				return
			}
			assertInitError(t, err, common.ExitInvalidConfiguration)
			if tc.msg != "" {
				assert.ErrorContains(t, err, tc.msg)
			}
		})
	}
}

func TestOfflineRedisConfigValidation(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(cfg *pconf.Main)
		wantErr bool
	}{
		{name: "offline with namespace and fingerprint", setup: func(cfg *pconf.Main) {
			cfg.Offline = true
			cfg.Storage.Redis.Namespace = "env-a"
			cfg.Storage.Redis.OfflineFingerprint = "fp"
		}},
		{name: "offline without namespace", setup: func(cfg *pconf.Main) {
			cfg.Offline = true
			cfg.Storage.Redis.OfflineFingerprint = "fp"
		}, wantErr: true},
		{name: "offline without fingerprint", setup: func(cfg *pconf.Main) {
			cfg.Offline = true
			cfg.Storage.Redis.Namespace = "env-a"
		}, wantErr: true},
		{name: "offline with redis disabled", setup: func(cfg *pconf.Main) {
			cfg.Offline = true
			cfg.Storage.Redis.Enabled = false
		}},
		{name: "online without fingerprint", setup: func(cfg *pconf.Main) {
			cfg.Offline = false
		}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := redisStateTestConfig(t)
			tc.setup(cfg)

			err := validateOfflineRedisSettings(cfg)
			if tc.wantErr {
				assertInitError(t, err, common.ExitInvalidConfiguration)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestStopRedisStateLogsDrainWait(t *testing.T) {
	keys, err := redisstate.NewKeys("prefix", "apikey", "ns")
	if err != nil {
		t.Fatal(err)
	}
	w, err := redisstate.NewWriter(noScoresClient{resyncCountingClient{}}, keys, "fingerprint", testWriterOptions(), logging.NewLogger(nil))
	if err != nil {
		t.Fatal(err)
	}

	var buf strings.Builder
	logger := logging.NewLogger(&logging.LoggerOptions{LogLevel: logging.LevelInfo, InfoWriter: &buf})
	stopRedisState(w, logger, 100*time.Millisecond)
	assert.Contains(t, buf.String(), "stopping redis writer, waiting for the queue to drain")
}

func TestRedisStateLimitsFollowWriterLimits(t *testing.T) {
	tests := []struct {
		name  string
		setup func(cfg *pconf.Main)
	}{
		{name: "chunkSize above writer limit", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.ChunkSize = redisstate.MaxChunkSize + 1 }},
		{name: "purgeBatch above writer limit", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.PurgeBatch = redisstate.MaxPurgeBatch + 1 }},
		{name: "stopTimeoutMs above writer limit", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.StopTimeoutMs = redisstate.MaxStopTimeoutMs + 1 }},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := redisStateTestConfig(t)
			tc.setup(cfg)

			writer, err := setupRedisState(cfg, logging.NewLogger(nil), nil, nil, nil, nil)
			assert.True(t, writer == nil)
			assertInitError(t, err, common.ExitInvalidConfiguration)
		})
	}
}

// fakeRedisProbeFailureServer answers PING so NewRedisClient succeeds and answers every other command with a Redis
// error reply, which is what the Writer.Start probe receives from a server that can not run the scripts.
var redisArrayHeader = regexp.MustCompile(`(?m)^\*\d+\r?\n`)

func fakeRedisProbeFailureServer(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 4096)
				for {
					n, err := c.Read(buf)
					if err != nil {
						return
					}
					data := buf[:n]
					// One reply per command, so pipelined commands stay in step with the client.
					locs := redisArrayHeader.FindAllIndex(data, -1)
					if len(locs) == 0 {
						locs = [][]int{{0, 0}}
					}
					var replies strings.Builder
					for i, loc := range locs {
						end := len(data)
						if i+1 < len(locs) {
							end = locs[i+1][0]
						}
						if strings.Contains(strings.ToUpper(string(data[loc[0]:end])), "PING") {
							replies.WriteString("+PONG\r\n")
						} else {
							replies.WriteString("-ERR unknown command\r\n")
						}
					}
					if _, err := c.Write([]byte(replies.String())); err != nil {
						return
					}
				}
			}(conn)
		}
	}()
	return listener.Addr().(*net.TCPAddr).Port
}

func newRedisStateTestStorages(t *testing.T) (logging.LoggerInterface, *storage.ProxySplitStorageImpl, *storage.ProxyRuleBasedSegmentsStorageImpl, *storage.ProxySegmentStorageImpl) {
	t.Helper()
	logger := logging.NewLogger(nil)
	db, err := persistent.NewBoltWrapper(filepath.Join(t.TempDir(), "state.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	return logger, storage.NewProxySplitStorage(db, logger, flagsets.NewFlagSetFilter(nil), false),
		storage.NewProxyRuleBasedSegmentsStorage(db, logger, false), storage.NewProxySegmentStorage(db, logger, false)
}

func TestSetupRedisStateStartFailureIsInitError(t *testing.T) {
	t.Run("client factory failure", func(t *testing.T) {
		original := newRedisStateClient
		t.Cleanup(func() { newRedisStateClient = original })
		newRedisStateClient = func(*commonconf.RedisConfig, logging.LoggerInterface) (*redis.PrefixedRedisClient, error) {
			return nil, errors.New("injected client factory failure")
		}

		logger, splits, rbs, segments := newRedisStateTestStorages(t)
		cfg := redisStateTestConfig(t)
		writer, err := setupRedisState(cfg, logger, splits, rbs, segments, nil)
		assert.True(t, writer == nil)
		assertInitError(t, err, common.ExitRedisInitializationFailed)
		if err != nil {
			assert.Contains(t, err.Error(), "injected client factory failure")
		}
	})

	t.Run("lease failure from a server that refuses the scripts does not fail setup", func(t *testing.T) {
		logger, splits, rbs, segments := newRedisStateTestStorages(t)
		cfg := redisStateTestConfig(t)
		cfg.Storage.Redis.Connection.Host = "127.0.0.1"
		cfg.Storage.Redis.Connection.Port = fakeRedisProbeFailureServer(t)

		// The role loop runs asynchronously, so the lease error is reported through Status, not as a setup error.
		sup, err := setupRedisState(cfg, logger, splits, rbs, segments, nil)
		if err != nil {
			t.Fatalf("a lease failure must not be returned from setup, got %v", err)
		}
		t.Cleanup(sup.Stop)
		waitForCondition(t, "the lease error to be reported", func() bool {
			return strings.HasPrefix(sup.Status().LastError, "not writer: ")
		})
		assert.Nil(t, sup.Writer())
		assert.False(t, sup.Status().Healthy)
	})
}

func TestSetupRedisStateUnreachable(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}

	cfg := redisStateTestConfig(t)
	cfg.Storage.Redis.Connection.Host = "127.0.0.1"
	cfg.Storage.Redis.Connection.Port = port

	sup, err := setupRedisState(cfg, logging.NewLogger(nil), nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("an unreachable Redis must not fail startup, got %v", err)
	}
	if sup == nil {
		t.Fatal("expected a supervisor that retries in the background")
	}
	assert.False(t, sup.Status().Healthy)
	assert.Nil(t, sup.Writer())

	done := make(chan struct{})
	go func() {
		sup.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not return while Redis is unreachable")
	}
}

func TestSetupRedisStateWiresStorages(t *testing.T) {
	logger := logging.NewLogger(nil)
	db, err := persistent.NewBoltWrapper(filepath.Join(t.TempDir(), "state.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	splits := storage.NewProxySplitStorage(db, logger, flagsets.NewFlagSetFilter(nil), false)
	rbs := storage.NewProxyRuleBasedSegmentsStorage(db, logger, false)
	segments := storage.NewProxySegmentStorage(db, logger, false)

	cfg := redisStateTestConfig(t)
	sup, err := setupRedisState(cfg, logger, splits, rbs, segments, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitForRedisWriter(t, sup)
	writer := sup.Writer()
	t.Cleanup(func() {
		if err := writer.Reset(); err != nil {
			t.Errorf("error cleaning up redis state: %v", err)
		}
		sup.Stop()
	})

	splits.Update([]dtos.SplitDTO{{Name: "wired_flag"}}, nil, 10)
	if err := rbs.Update([]dtos.RuleBasedSegmentDTO{{Name: "wired_rbs"}}, nil, 10); err != nil {
		t.Fatal(err)
	}
	if err := segments.Update("wired_segment", set.NewSet("k1"), set.NewSet(), 10); err != nil {
		t.Fatal(err)
	}
	waitForRedisStateFlush(t, writer)
	assert.True(t, writer.Status().Healthy)

	opts, err := common.ParseRedisOptions(&cfg.Storage.Redis.Connection)
	if err != nil {
		t.Fatal(err)
	}
	client, err := commonredis.NewRedisClient(opts, logger)
	if err != nil {
		t.Fatal(err)
	}
	prefix := client.Prefix()
	keys, err := redisstate.NewKeys(prefix, cfg.Apikey, "")
	if err != nil {
		t.Fatal(err)
	}

	for name, group := range map[string][]string{
		"flags":               keys.FlagKeys(),
		"rule based segments": keys.RuleBasedSegmentKeys(),
		"segment":             keys.SegmentKeys("wired_segment"),
	} {
		n, err := client.Exists(unprefixedKeys(prefix, group)...)
		assert.NoError(t, err, name)
		assert.Greater(t, n, int64(0), name)
	}
}

func TestStartOfflineRedisStateNeedsNamespaceAndFingerprint(t *testing.T) {
	// Offline redis state is allowed now (D5). Without the namespace and offline fingerprint the start is rejected
	// before any redis call.
	cfg := redisStateTestConfig(t)
	cfg.Apikey = ""
	cfg.Offline = true

	err := Start(logging.NewLogger(nil), cfg)
	assertInitError(t, err, common.ExitInvalidConfiguration)
}

func TestSetupRedisStateStopOnShutdown(t *testing.T) {
	logger := logging.NewLogger(nil)
	db, err := persistent.NewBoltWrapper(filepath.Join(t.TempDir(), "state.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	splits := storage.NewProxySplitStorage(db, logger, flagsets.NewFlagSetFilter(nil), false)
	rbs := storage.NewProxyRuleBasedSegmentsStorage(db, logger, false)
	segments := storage.NewProxySegmentStorage(db, logger, false)

	cfg := redisStateTestConfig(t)
	sup, err := setupRedisState(cfg, logger, splits, rbs, segments, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitForRedisWriter(t, sup)
	assert.True(t, stopRedisState(sup, logger, 10*time.Second))

	// A second stop must return immediately and not hang on the already-closed worker.
	assert.True(t, stopRedisState(sup, logger, 10*time.Second))
	assert.True(t, stopRedisState(nil, logger, time.Second))
}

// testWriterOptions returns writer options for a writer that holds the lease with token 1.
func testWriterOptions() redisstate.Options {
	opts := redisstate.DefaultOptions()
	opts.Owner = "test-owner"
	opts.Token = 1
	return opts
}

// stuckClient blocks HGetAll, so the writer worker never gets past the startup resync
type stuckClient struct {
	entered chan struct{}
	release chan struct{}
}

func (c *stuckClient) HGetAll(string) (map[string]string, error) {
	select {
	case c.entered <- struct{}{}:
	default:
	}
	<-c.release
	return map[string]string{}, nil
}

func (c *stuckClient) Eval(string, []string, ...interface{}) error { return nil }
func (c *stuckClient) Prefix() string                              { return "" }
func (c *stuckClient) Scan(uint64, string, int64) ([]string, uint64, error) {
	return nil, 0, nil
}
func (c *stuckClient) Del(...string) (int64, error) { return 0, nil }
func (c *stuckClient) Get(string) (string, error)   { return "", nil }

type emptyRedisStateSource struct{}

func (emptyRedisStateSource) Flags() ([]dtos.SplitDTO, int64, error) { return nil, 0, nil }
func (emptyRedisStateSource) RuleBasedSegments() ([]dtos.RuleBasedSegmentDTO, int64, error) {
	return nil, 0, nil
}
func (emptyRedisStateSource) Segments(func(redisstate.SegmentState) error) error { return nil }

type warnLogger struct {
	logging.LoggerInterface
	mtx      sync.Mutex
	warnings []string
}

func (l *warnLogger) Warning(msg ...interface{}) {
	l.mtx.Lock()
	defer l.mtx.Unlock()
	l.warnings = append(l.warnings, fmt.Sprint(msg...))
}

func (l *warnLogger) warned() []string {
	l.mtx.Lock()
	defer l.mtx.Unlock()
	return append([]string(nil), l.warnings...)
}

func TestStopRedisStateTimeout(t *testing.T) {
	client := &stuckClient{entered: make(chan struct{}, 1), release: make(chan struct{})}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(client.release) }) }
	t.Cleanup(release)

	logger := &warnLogger{LoggerInterface: logging.NewLogger(nil)}
	keys, err := redisstate.NewKeys("", "apikey-test", "")
	assert.NoError(t, err)
	writer, err := redisstate.NewWriter(noScoresClient{client}, keys, "fp-test", testWriterOptions(), logger)
	assert.NoError(t, err)
	writer.Start(emptyRedisStateSource{})
	select {
	case <-client.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the writer never reached Redis")
	}

	stopped := make(chan bool, 1)
	go func() { stopped <- stopRedisState(writer, logger, 50*time.Millisecond) }()
	select {
	case ok := <-stopped:
		assert.False(t, ok, "the stuck writer does not stop in time")
	case <-time.After(5 * time.Second):
		t.Fatal("stopRedisState blocked on the stuck writer instead of timing out")
	}
	warnings := logger.warned()
	if assert.Len(t, warnings, 1) {
		assert.Contains(t, warnings[0], "did not stop within")
	}

	release()
	assert.True(t, stopRedisState(writer, logger, 5*time.Second), "once Redis answers, the writer stops")
}

// FME-22637: with MaxRetries 0 the bound covers at least four attempts of every per-call timeout
func TestStopWaitBoundCoversGoRedisDefaultRetries(t *testing.T) {
	conn := conf.Redis{DialTimeout: 1, ReadTimeout: 2, WriteTimeout: 3, MaxRetries: 0}
	perCall := time.Duration(conn.DialTimeout+conn.ReadTimeout+conn.WriteTimeout) * time.Second
	assert.GreaterOrEqual(t, stopWaitBound(pconf.RedisState{}, conn), 4*perCall)
}

func TestGoRedisAttempts(t *testing.T) {
	for retries, want := range map[int]int{-1: 1, 0: 4, 1: 2, 3: 4, 10: 11} {
		assert.Equal(t, want, goRedisAttempts(retries), "MaxRetries %d", retries)
	}
}

func TestStopWaitBound(t *testing.T) {
	cases := []struct {
		name  string
		state pconf.RedisState
		conn  conf.Redis
		want  time.Duration
	}{
		{
			// go-redis treats MaxRetries 0 as its default of 3 retries, so 4 attempts hit the socket timeouts
			name:  "zero retries means the go-redis default of four attempts",
			state: pconf.RedisState{StopTimeoutMs: 10000},
			conn:  conf.Redis{DialTimeout: 5, ReadTimeout: 10, WriteTimeout: 5, MaxRetries: 0},
			want:  10*time.Second + 4*20*time.Second + 5*time.Second,
		},
		{
			name:  "two retries mean three attempts",
			state: pconf.RedisState{StopTimeoutMs: 1000},
			conn:  conf.Redis{DialTimeout: 1, ReadTimeout: 2, WriteTimeout: 3, MaxRetries: 2},
			want:  24 * time.Second,
		},
		{
			name:  "zero connection timeouts leave the stop timeout plus the margin",
			state: pconf.RedisState{StopTimeoutMs: 60000},
			conn:  conf.Redis{MaxRetries: 0},
			want:  65 * time.Second,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, stopWaitBound(tc.state, tc.conn))
		})
	}
}

// evalBlockClient lets the startup probe pass, then blocks every Eval until release once armed, so the writer
// worker is stuck inside a Redis call.
type evalBlockClient struct {
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (c *evalBlockClient) Eval(string, []string, ...interface{}) error {
	if !c.armed.Load() {
		return nil
	}
	select {
	case c.entered <- struct{}{}:
	default:
	}
	<-c.release
	return nil
}
func (c *evalBlockClient) HGetAll(string) (map[string]string, error) {
	return map[string]string{}, nil
}
func (c *evalBlockClient) Prefix() string { return "" }
func (c *evalBlockClient) Scan(uint64, string, int64) ([]string, uint64, error) {
	return nil, 0, nil
}
func (c *evalBlockClient) Del(...string) (int64, error) { return 0, nil }
func (c *evalBlockClient) Get(string) (string, error)   { return "", nil }

func TestStopNotBlockedByHungEval(t *testing.T) {
	client := &evalBlockClient{entered: make(chan struct{}, 1), release: make(chan struct{})}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(client.release) }) }
	t.Cleanup(release)

	logger := &warnLogger{LoggerInterface: logging.NewLogger(nil)}
	keys, err := redisstate.NewKeys("", "apikey-test", "")
	assert.NoError(t, err)
	writer, err := redisstate.NewWriter(noScoresClient{client}, keys, "fp-test", testWriterOptions(), logger)
	assert.NoError(t, err)
	assert.NoError(t, writer.Start(emptyRedisStateSource{}))
	client.armed.Store(true)
	writer.PutFlags([]dtos.SplitDTO{{Name: "hung-eval-flag", ChangeNumber: 1}}, nil, 1)
	select {
	case <-client.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the writer never reached Redis")
	}

	// A short bound keeps the test fast. The production bound is covered by TestStopWaitBound.
	stopped := make(chan bool, 1)
	go func() { stopped <- stopRedisState(writer, logger, 50*time.Millisecond) }()
	select {
	case ok := <-stopped:
		assert.False(t, ok, "a hung Eval does not stop within the bound")
	case <-time.After(5 * time.Second):
		t.Fatal("stopRedisState blocked on the hung Eval instead of returning at the bound")
	}
	warnings := logger.warned()
	if assert.Len(t, warnings, 1) {
		assert.Contains(t, warnings[0], "did not stop within")
	}

	release()
	done := make(chan struct{})
	go func() {
		writer.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the writer worker did not exit after the Eval was released")
	}
}

func TestSetupRedisStateRejectsInvalidNamespaceBeforeConnecting(t *testing.T) {
	original := newRedisStateClient
	t.Cleanup(func() { newRedisStateClient = original })
	connected := false
	newRedisStateClient = func(*commonconf.RedisConfig, logging.LoggerInterface) (*redis.PrefixedRedisClient, error) {
		connected = true
		return nil, errors.New("client must not be created for an invalid namespace")
	}

	logger, splits, rbs, segments := newRedisStateTestStorages(t)
	cfg := redisStateTestConfig(t)
	cfg.Storage.Redis.Namespace = "bad namespace!"
	writer, err := setupRedisState(cfg, logger, splits, rbs, segments, nil)
	assert.True(t, writer == nil)
	assertInitError(t, err, common.ExitInvalidConfiguration)
	assert.False(t, connected, "invalid namespace must be rejected before the Redis client is created")
}

// TestSetupRedisStateRejectsInvalidPrefixBeforeConnecting covers PR review comment 3: a prefix with glob characters or
// the reserved SPLITIO. prefix fails startup with ExitInvalidConfiguration and never reaches the role loop.
func TestSetupRedisStateRejectsInvalidPrefixBeforeConnecting(t *testing.T) {
	for _, prefix := range []string{"pre*fix", "pre?fix", "pre[fix", "SPLITIO", "SPLITIO.x"} {
		t.Run(prefix, func(t *testing.T) {
			original := newRedisStateClient
			t.Cleanup(func() { newRedisStateClient = original })
			connected := false
			newRedisStateClient = func(*commonconf.RedisConfig, logging.LoggerInterface) (*redis.PrefixedRedisClient, error) {
				connected = true
				return nil, errors.New("client must not be created for an invalid prefix")
			}

			logger, splits, rbs, segments := newRedisStateTestStorages(t)
			cfg := redisStateTestConfig(t)
			cfg.Storage.Redis.Connection.Prefix = prefix
			writer, err := setupRedisState(cfg, logger, splits, rbs, segments, nil)
			assert.True(t, writer == nil)
			assertInitError(t, err, common.ExitInvalidConfiguration)
			assert.False(t, connected, "invalid prefix must be rejected before the Redis client is created")
		})
	}
}

// replaceRedisStateClient swaps the client factory for the duration of the test.
func replaceRedisStateClient(t *testing.T, factory func(*commonconf.RedisConfig, logging.LoggerInterface) (*redis.PrefixedRedisClient, error)) {
	t.Helper()
	original := newRedisStateClient
	t.Cleanup(func() { newRedisStateClient = original })
	newRedisStateClient = factory
}

// fakeRedisReachability answers like an unreachable server while reachable is false and delegates to the real
// client once it is true. calls counts every factory invocation.
type fakeRedisReachability struct {
	reachable atomic.Bool
	calls     atomic.Int32
}

func fakeRedisReachabilityFactory(t *testing.T, initiallyReachable bool) *fakeRedisReachability {
	t.Helper()
	f := &fakeRedisReachability{}
	f.reachable.Store(initiallyReachable)
	original := newRedisStateClient
	replaceRedisStateClient(t, func(opts *commonconf.RedisConfig, logger logging.LoggerInterface) (*redis.PrefixedRedisClient, error) {
		f.calls.Add(1)
		if !f.reachable.Load() {
			return nil, &net.OpError{Op: "dial", Err: errors.New("connection refused")}
		}
		return original(opts, logger)
	})
	return f
}

func waitForCondition(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// waitForRedisWriter polls until the role loop holds the lease and publishes the writer.
func waitForRedisWriter(t *testing.T, sup *redisStateSupervisor) *redisstate.Writer {
	t.Helper()
	waitForCondition(t, "the redis state writer", func() bool { return sup.Writer() != nil })
	return sup.Writer()
}

func redisFlagDataExists(t *testing.T, cfg *pconf.Main, logger logging.LoggerInterface) int64 {
	t.Helper()
	opts, err := common.ParseRedisOptions(&cfg.Storage.Redis.Connection)
	if err != nil {
		t.Fatal(err)
	}
	client, err := commonredis.NewRedisClient(opts, logger)
	if err != nil {
		t.Fatal(err)
	}
	prefix := client.Prefix()
	keys, err := redisstate.NewKeys(prefix, cfg.Apikey, "")
	if err != nil {
		t.Fatal(err)
	}
	n, err := client.Exists(unprefixedKeys(prefix, []string{keys.FlagData()})...)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRedisStateConnectionFailureThenSuccessAttachesAndStartsWriter(t *testing.T) {
	fake := fakeRedisReachabilityFactory(t, false)
	logger, splits, rbs, segments := newRedisStateTestStorages(t)
	cfg := redisStateTestConfig(t)

	sup, err := setupRedisState(cfg, logger, splits, rbs, segments, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		sup.Stop()
		if w := sup.Writer(); w != nil {
			if err := w.Reset(); err != nil {
				t.Errorf("error cleaning up redis state: %v", err)
			}
		}
	})

	waitForCondition(t, "retries while Redis is down", func() bool { return fake.calls.Load() >= 3 })
	st := sup.Status()
	assert.False(t, st.Healthy)
	assert.Contains(t, st.LastError, "not writer")
	assert.Nil(t, sup.Writer())

	fake.reachable.Store(true)
	waitForCondition(t, "the writer to attach", func() bool { return sup.Writer() != nil })

	splits.Update([]dtos.SplitDTO{{Name: "late_flag"}}, nil, 10)
	waitForRedisStateFlush(t, sup.Writer())
	assert.True(t, sup.Status().Healthy)
	assert.Greater(t, redisFlagDataExists(t, cfg, logger), int64(0))
}

func TestRedisStateConfigErrorStaysFatal(t *testing.T) {
	calls := 0
	replaceRedisStateClient(t, func(*commonconf.RedisConfig, logging.LoggerInterface) (*redis.PrefixedRedisClient, error) {
		calls++
		return nil, errors.New("x")
	})
	logger, splits, rbs, segments := newRedisStateTestStorages(t)
	cfg := redisStateTestConfig(t)

	sup, err := setupRedisState(cfg, logger, splits, rbs, segments, nil)
	assert.Nil(t, sup)
	assertInitError(t, err, common.ExitRedisInitializationFailed)
	assert.Equal(t, 1, calls, "a non-connection client error must not be retried")
}

func TestRedisStateStopWhileRetrying(t *testing.T) {
	fake := fakeRedisReachabilityFactory(t, false)
	logger, splits, rbs, segments := newRedisStateTestStorages(t)
	cfg := redisStateTestConfig(t)

	sup, err := setupRedisState(cfg, logger, splits, rbs, segments, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, "retries while Redis is down", func() bool { return fake.calls.Load() >= 2 })

	stopped := make(chan struct{})
	go func() {
		sup.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not return within 2s while retrying")
	}

	calls := fake.calls.Load()
	time.Sleep(20 * time.Millisecond)
	assert.Equal(t, calls, fake.calls.Load(), "no retry may run after Stop")
	assert.Nil(t, sup.Writer())
}

func TestRedisStateForceFreshResetOnlyAfterConnect(t *testing.T) {
	fake := fakeRedisReachabilityFactory(t, true)
	logger, splits, rbs, segments := newRedisStateTestStorages(t)
	cfg := redisStateTestConfig(t)

	// A previous run leaves a flag in Redis.
	previous, err := setupRedisState(cfg, logger, splits, rbs, segments, nil)
	if err != nil {
		t.Fatal(err)
	}
	previousWriter := waitForRedisWriter(t, previous)
	splits.Update([]dtos.SplitDTO{{Name: "previous_run_flag"}}, nil, 10)
	waitForRedisStateFlush(t, previousWriter)
	previous.Stop()
	assert.Greater(t, redisFlagDataExists(t, cfg, logger), int64(0))

	// The next run starts fresh while Redis is down: the reset must wait for a connection.
	fake.reachable.Store(false)
	fake.calls.Store(0)
	cfg.Initialization.ForceFreshStartup = true
	logger, splits, rbs, segments = newRedisStateTestStorages(t)
	sup, err := setupRedisState(cfg, logger, splits, rbs, segments, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		sup.Stop()
		if w := sup.Writer(); w != nil {
			if err := w.Reset(); err != nil {
				t.Errorf("error cleaning up redis state: %v", err)
			}
		}
	})
	waitForCondition(t, "retries while Redis is down", func() bool { return fake.calls.Load() >= 2 })
	assert.Nil(t, sup.Writer(), "no writer exists, so the reset cannot have run")
	assert.Greater(t, redisFlagDataExists(t, cfg, logger), int64(0), "the previous state must be untouched while Redis is down")

	fake.reachable.Store(true)
	waitForCondition(t, "the writer to attach", func() bool { return sup.Writer() != nil })
	assert.Equal(t, int64(0), redisFlagDataExists(t, cfg, logger), "the reset runs once the connection is up")
}

func TestRedisStateStatusWhileWaiting(t *testing.T) {
	fakeRedisReachabilityFactory(t, false)
	logger, splits, rbs, segments := newRedisStateTestStorages(t)
	cfg := redisStateTestConfig(t)

	// A closed gate keeps the role loop before the lease, so the status is deterministic.
	sup, err := setupRedisState(cfg, logger, splits, rbs, segments, newSourceGate(false))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sup.Stop)
	waitForCondition(t, "the role loop to report its state", func() bool { return sup.Status().LastError != "" })
	assert.Equal(t, redisstate.Status{LastError: "not writer: waiting for first cloud sync"}, sup.Status())
	snapshot := sup.Snapshot()
	assert.Equal(t, redisRoleFault, snapshot.Role, "the startup availability fault survives the gate wait")
	assert.Equal(t, redisErrUnavailable, snapshot.ErrorCode)
	assert.Equal(t, "not-probed", snapshot.Status.MaxmemoryPolicyState)
	assert.False(t, snapshot.Lease.Holder)
	assert.Nil(t, sup.Writer())
}

func TestRedisStateAttachVersusPut(t *testing.T) {
	fake := fakeRedisReachabilityFactory(t, false)
	logger, splits, rbs, segments := newRedisStateTestStorages(t)
	cfg := redisStateTestConfig(t)

	sup, err := setupRedisState(cfg, logger, splits, rbs, segments, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		sup.Stop()
		if w := sup.Writer(); w != nil {
			if err := w.Reset(); err != nil {
				t.Errorf("error cleaning up redis state: %v", err)
			}
		}
	})

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := int64(0); ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			splits.Update([]dtos.SplitDTO{{Name: fmt.Sprintf("race_flag_%d", i%50)}}, nil, i+1)
		}
	}()

	waitForCondition(t, "retries while Redis is down", func() bool { return fake.calls.Load() >= 2 })
	fake.reachable.Store(true)
	waitForCondition(t, "the writer to attach", func() bool { return sup.Writer() != nil })
	close(stop)
	wg.Wait()

	waitForRedisStateFlush(t, sup.Writer())
	assert.True(t, sup.Status().Healthy)
}

func TestIsRedisUnavailableSentinelsUnreachable(t *testing.T) {
	err := errors.New("redis: all sentinels specified in configuration are unreachable")
	assert.True(t, isRedisUnavailable(err))
	assert.True(t, isRedisUnavailable(fmt.Errorf("wrapped: %w", err)))
	assert.False(t, isRedisUnavailable(errors.New("redis: invalid password")))
}

func TestSetupRedisStateUsesStateOptionsValidation(t *testing.T) {
	tests := []struct {
		name  string
		setup func(cfg *pconf.Main)
	}{
		{name: "port above range", setup: func(cfg *pconf.Main) { cfg.Storage.Redis.Connection.Port = 70000 }},
		{name: "sentinel with blank master", setup: func(cfg *pconf.Main) {
			cfg.Storage.Redis.Connection.SentinelReplication = true
			cfg.Storage.Redis.Connection.SentinelAddresses = "s1:26379"
			cfg.Storage.Redis.Connection.SentinelMaster = "  "
		}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := redisStateTestConfig(t)
			tc.setup(cfg)

			writer, err := setupRedisState(cfg, logging.NewLogger(nil), nil, nil, nil, nil)
			assert.True(t, writer == nil)
			assertInitError(t, err, common.ExitInvalidConfiguration)
		})
	}
}

// silentListener accepts connections and never replies, like a Redis that is up at the TCP level but hung
func silentListener(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	assert.NoError(t, err)
	var mtx sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			mtx.Lock()
			conns = append(conns, c)
			mtx.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = l.Close() // the accept loop exits on the error
		mtx.Lock()
		defer mtx.Unlock()
		for _, c := range conns {
			_ = c.Close() // test teardown, nothing to report
		}
	})
	return l.Addr().String()
}

// switchClient answers like a healthy Redis until armed, then delegates to the real client
type switchClient struct {
	*redis.PrefixedRedisClient
	armed atomic.Bool
}

func (c *switchClient) Eval(script string, keys []string, args ...interface{}) error {
	if !c.armed.Load() {
		return nil
	}
	return c.PrefixedRedisClient.Eval(script, keys, args...)
}

func (c *switchClient) HGetAll(key string) (map[string]string, error) {
	if !c.armed.Load() {
		return map[string]string{}, nil
	}
	return c.PrefixedRedisClient.HGetAll(key)
}

// FME-22637: the production go-toolkit client against a Redis that accepts and never replies. Stop returns before
// the bound, after more than one attempt (go-redis retries MaxRetries 0 three times), and the timeout Warning says the
// lease stays.
func TestStopReturnsBeforeBoundOnSilentRedis(t *testing.T) {
	host, port, err := net.SplitHostPort(silentListener(t))
	assert.NoError(t, err)
	conn := conf.Redis{Host: host, DialTimeout: 1, ReadTimeout: 1, WriteTimeout: 1, MaxRetries: 0, PoolSize: 1}
	logger := &warnLogger{LoggerInterface: logging.NewLogger(nil)}
	// the same client type and options as commonredis.NewRedisClient, which would block on its startup PING here
	wrapped, err := redis.NewClient(&redis.UniversalOptions{
		Addrs:        []string{net.JoinHostPort(host, port)},
		MaxRetries:   conn.MaxRetries,
		PoolSize:     conn.PoolSize,
		DialTimeout:  time.Duration(conn.DialTimeout) * time.Second,
		ReadTimeout:  time.Duration(conn.ReadTimeout) * time.Second,
		WriteTimeout: time.Duration(conn.WriteTimeout) * time.Second,
	})
	assert.NoError(t, err)
	rc, err := redis.NewPrefixedRedisClient(wrapped, "")
	assert.NoError(t, err)
	client := &switchClient{PrefixedRedisClient: rc}

	keys, err := redisstate.NewKeys("", "apikey-test", "")
	assert.NoError(t, err)
	writer, err := redisstate.NewWriter(noScoresClient{client}, keys, "fp-test", testWriterOptions(), logger)
	assert.NoError(t, err)
	assert.NoError(t, writer.Start(emptyRedisStateSource{}))
	client.armed.Store(true)
	writer.PutFlags([]dtos.SplitDTO{{Name: "silent-flag", ChangeNumber: 1}}, nil, 1)

	bound := stopWaitBound(pconf.RedisState{StopTimeoutMs: 100}, conn)
	start := time.Now()
	stopped := stopRedisState(writer, logger, bound)
	elapsed := time.Since(start)

	assert.True(t, stopped, "Stop returns once the client gives up")
	assert.Less(t, elapsed, bound)
	assert.Greater(t, elapsed, 2*time.Second, "go-redis retried, so the bound has to count the retries")
}

// the timeout Warning names the unreleased lease, so an operator knows how long a takeover waits
func TestStopRedisStateTimeoutWarnsAboutLease(t *testing.T) {
	logger := &warnLogger{LoggerInterface: logging.NewLogger(nil)}
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })

	assert.False(t, stopRedisState(stopFunc(func() { <-block }), logger, 20*time.Millisecond))

	warnings := logger.warned()
	if assert.Len(t, warnings, 1) {
		assert.Contains(t, warnings[0], "lease release was not confirmed")
		assert.Contains(t, warnings[0], "lease TTL")
	}
}

type stopFunc func()

func (f stopFunc) Stop() { f() }

// Typed errors are matched structurally, without relying on the message text; plain-string errors still match by text.
func TestIsRedisUnavailableMatchesTypedErrors(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.EHOSTUNREACH, syscall.ENETUNREACH, syscall.ETIMEDOUT} {
		wrapped := fmt.Errorf("redis: %w", &os.SyscallError{Syscall: "connect", Err: errno})
		assert.True(t, isRedisUnavailable(wrapped), errno.Error())
	}
	assert.True(t, isRedisUnavailable(errors.New("dial: connection refused")), "a plain-string error is still matched by text")
}
