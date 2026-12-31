package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	bolt "go.etcd.io/bbolt"

	"github.com/splitio/go-split-commons/v10/dtos"
	commonsflagsets "github.com/splitio/go-split-commons/v10/flagsets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/common"
	"github.com/splitio/split-synchronizer/v5/splitio/common/conf"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"
	"github.com/splitio/split-synchronizer/v5/splitio/util"
)

const bootTestPrefix = "bootprefix:"

type bootLogEntry struct {
	level string
	msg   string
}

type bootTestLogger struct {
	entries []bootLogEntry
}

func (l *bootTestLogger) add(level string, msg ...interface{}) {
	l.entries = append(l.entries, bootLogEntry{level: level, msg: fmt.Sprint(msg...)})
}

func (l *bootTestLogger) Error(msg ...interface{})   { l.add("error", msg...) }
func (l *bootTestLogger) Warning(msg ...interface{}) { l.add("warning", msg...) }
func (l *bootTestLogger) Info(msg ...interface{})    { l.add("info", msg...) }
func (l *bootTestLogger) Debug(msg ...interface{})   { l.add("debug", msg...) }
func (l *bootTestLogger) Verbose(msg ...interface{}) { l.add("verbose", msg...) }

func (l *bootTestLogger) has(level, substr string) bool {
	for _, e := range l.entries {
		if e.level == level && strings.Contains(e.msg, substr) {
			return true
		}
	}
	return false
}

// countContaining returns how many entries carry level and contain substr.
func (l *bootTestLogger) countContaining(level, substr string) int {
	n := 0
	for _, e := range l.entries {
		if e.level == level && strings.Contains(e.msg, substr) {
			n++
		}
	}
	return n
}

// count returns how many entries carry level.
func (l *bootTestLogger) count(level string) int {
	n := 0
	for _, e := range l.entries {
		if e.level == level {
			n++
		}
	}
	return n
}

// bootFakeClient answers the reader from an in-memory meta hash. Every other key is empty.
type bootFakeClient struct {
	keys   redisstate.Keys
	meta   map[string]string
	err    error
	closes int
}

func (f *bootFakeClient) Prefix() string { return bootTestPrefix }

func (f *bootFakeClient) ConfigGet(context.Context, string) (string, error) {
	return "noeviction", nil
}

func (f *bootFakeClient) HGetAll(_ context.Context, key string) (map[string]string, error) {
	if f.err != nil {
		return nil, f.err
	}
	if key == f.keys.Meta() {
		return f.meta, nil
	}
	return map[string]string{}, nil
}

func (f *bootFakeClient) ZScan(_ context.Context, _ string, _ uint64, _ int64) ([]string, uint64, error) {
	if f.err != nil {
		return nil, 0, f.err
	}
	return nil, 0, nil
}

func (f *bootFakeClient) ZCard(_ context.Context, _ string) (int64, error) {
	if f.err != nil {
		return 0, f.err
	}
	return 0, nil
}

func (f *bootFakeClient) HGet(_ context.Context, key, field string) (string, bool, error) {
	if f.err != nil {
		return "", false, f.err
	}
	if key != f.keys.Meta() {
		return "", false, nil
	}
	v, ok := f.meta[field]
	return v, ok, nil
}

func (f *bootFakeClient) Close() error {
	f.closes++
	return nil
}

func bootTestConfig(snapshot string) *pconf.Main {
	cfg := &pconf.Main{
		Apikey:          "apikey-boot-test",
		FlagSpecVersion: "1.2",
		Storage: pconf.Storage{Redis: pconf.RedisState{
			Enabled:           true,
			Namespace:         "boot",
			ChunkSize:         1000,
			PurgeBatch:        500,
			StopTimeoutMs:     10000,
			LeaseTtlMs:        15000,
			MaxPendingChanges: 3000000,
			WriteMaxAttempts:  3,
			WriteBackoffMaxMs: 60000,
			RetentionHours:    24,
			Connection:        conf.Redis{Host: "localhost", Port: 6379, PoolSize: 10},
		}},
	}
	cfg.Initialization.Snapshot = snapshot
	return cfg
}

func bootTestKeys(t *testing.T, cfg *pconf.Main) redisstate.Keys {
	t.Helper()
	keys, err := redisstate.NewKeys(bootTestPrefix, cfg.Apikey, cfg.Storage.Redis.Namespace)
	require.NoError(t, err)
	return keys
}

func bootTestFingerprint(cfg *pconf.Main) string {
	return util.ConfigFingerprint(cfg.Apikey, cfg.FlagSpecVersion, cfg.FlagSetsFilter)
}

// bootValidMeta has matching cursors and fingerprint but no entities, so the reader reports Valid.
func bootValidMeta(cfg *pconf.Main, keys redisstate.Keys) map[string]string {
	return map[string]string{
		redisstate.FingerprintField:        bootTestFingerprint(cfg),
		keys.FlagCursorField():             "10",
		keys.RuleBasedSegmentCursorField(): "10",
	}
}

func bootForeignMeta(_ *pconf.Main, keys redisstate.Keys) map[string]string {
	return map[string]string{
		redisstate.FingerprintField: "other-environment",
		keys.FlagCursorField():      "10",
	}
}

func bootCorruptMeta(_ *pconf.Main, keys redisstate.Keys) map[string]string {
	return map[string]string{
		keys.FlagCursorField(): "1",
	}
}

// bootOpener returns an opener that hands out the fake and counts its calls.
func bootOpener(client *bootFakeClient, calls *int) bootClientOpener {
	return func(*pconf.Main) (bootReadClient, error) {
		*calls++
		return client, nil
	}
}

// bootNoOpener fails the test if the read client is built.
func bootNoOpener(t *testing.T) bootClientOpener {
	return func(*pconf.Main) (bootReadClient, error) {
		t.Fatal("the read client must not be built")
		return nil, nil
	}
}

func requireBootExitCode(t *testing.T, err error, code int) {
	t.Helper()
	require.Error(t, err)
	var initErr *common.InitializationError
	require.True(t, errors.As(err, &initErr), "error is not an InitializationError: %v", err)
	assert.Equal(t, code, initErr.ExitCode())
}

// Boot decision for each state without entities (absent, corrupt, foreign, unreachable, valid-but-empty).
// Populated states are in TestPopulatedValidAndStale; cloud up/down is covered at Start level.
func TestBootMatrix(t *testing.T) {
	type matrixCase struct {
		name       string
		snapshot   string
		meta       func(*pconf.Main, redisstate.Keys) map[string]string
		readErr    error
		wantStatus redisstate.BootStatus
		wantSource BootSource
		wantLevel  string
	}
	cases := []matrixCase{
		{name: "absent", wantStatus: redisstate.BootAbsent, wantSource: BootSourceCold, wantLevel: "warning"},
		{name: "absent with snapshot file", snapshot: "/tmp/snapshot.json", wantStatus: redisstate.BootAbsent, wantSource: BootSourceSnapshotFile, wantLevel: "warning"},
		{name: "valid but empty", meta: bootValidMeta, wantStatus: redisstate.BootValid, wantSource: BootSourceCold, wantLevel: "warning"},
		{name: "corrupt", meta: bootCorruptMeta, wantStatus: redisstate.BootCorrupt, wantSource: BootSourceCold, wantLevel: "warning"},
		{name: "foreign", meta: bootForeignMeta, wantStatus: redisstate.BootForeign, wantSource: BootSourceCold, wantLevel: "warning"},
		{name: "unreachable", readErr: errors.New("dial tcp 127.0.0.1:6379: connect: connection refused"), wantStatus: redisstate.BootUnreachable, wantSource: BootSourceCold, wantLevel: "error"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := bootTestConfig(c.snapshot)
			keys := bootTestKeys(t, cfg)
			var meta map[string]string
			if c.meta != nil {
				meta = c.meta(cfg, keys)
			}
			client := &bootFakeClient{keys: keys, meta: meta, err: c.readErr}
			calls := 0
			logger := &bootTestLogger{}

			decision, err := resolveRedisBoot(cfg, logger, bootOpener(client, &calls))

			assert.Equal(t, 1, client.closes, "read client must be closed once (T33)")
			assert.Equal(t, 1, calls)
			require.NoError(t, err)
			assert.NotEqual(t, BootSourceRedis, decision.Source, "a non-usable redis state is never served")
			assert.Equal(t, c.wantSource, decision.Source)
			require.NotNil(t, decision.State)
			assert.Equal(t, c.wantStatus, decision.State.Status)
			assert.True(t, logger.has(c.wantLevel, ""), "expected a %s log", c.wantLevel)
		})
	}
}

// Populated valid state: see TestPopulatedValidAndStale.

// Force-fresh-startup skips the Redis read.
func TestForceFreshStartupSkipsRead(t *testing.T) {
	cfg := bootTestConfig("")
	cfg.Initialization.ForceFreshStartup = true
	logger := &bootTestLogger{}

	decision, err := resolveRedisBoot(cfg, logger, bootNoOpener(t))

	require.NoError(t, err)
	assert.Equal(t, BootSourceCold, decision.Source)
	assert.Nil(t, decision.State)
	assert.True(t, logger.has("info", "force-fresh-startup"))
}

// Redis state disabled means no Redis read at all.
func TestRedisDisabledSkipsRead(t *testing.T) {
	cfg := bootTestConfig("/tmp/snapshot.json")
	cfg.Storage.Redis.Enabled = false

	decision, err := resolveRedisBoot(cfg, &bootTestLogger{}, bootNoOpener(t))

	require.NoError(t, err)
	assert.Equal(t, BootSourceSnapshotFile, decision.Source)
	assert.Nil(t, decision.State)
}

// Unreachable redis falls back (no exit); bad settings exit ExitInvalidConfiguration.
func TestBuildAndReadErrorCodes(t *testing.T) {
	t.Run("unreachable", func(t *testing.T) {
		cfg := bootTestConfig("")
		client := &bootFakeClient{keys: bootTestKeys(t, cfg), err: errors.New("connection refused")}
		calls := 0
		boot, err := resolveRedisBoot(cfg, &bootTestLogger{}, bootOpener(client, &calls))
		assert.NoError(t, err)
		assert.Equal(t, BootSourceCold, boot.Source)
		assert.Equal(t, 1, client.closes)
	})

	t.Run("opener reports bad config", func(t *testing.T) {
		cfg := bootTestConfig("")
		opener := func(*pconf.Main) (bootReadClient, error) {
			return nil, common.NewInitError(errors.New("bad connection options"), common.ExitInvalidConfiguration)
		}
		_, err := resolveRedisBoot(cfg, &bootTestLogger{}, opener)
		requireBootExitCode(t, err, common.ExitInvalidConfiguration)
	})

	t.Run("invalid settings never build the client", func(t *testing.T) {
		cfg := bootTestConfig("")
		cfg.Storage.Redis.ChunkSize = 0
		_, err := resolveRedisBoot(cfg, &bootTestLogger{}, bootNoOpener(t))
		requireBootExitCode(t, err, common.ExitInvalidConfiguration)
	})
}

// Config errors map to ExitInvalidConfiguration. Connection failures surface on the first read, not at build time.
func TestOpenRedisBootReadClient(t *testing.T) {
	t.Run("missing TLS CA file is invalid configuration", func(t *testing.T) {
		cfg := bootTestConfig("")
		cfg.Storage.Redis.Connection.TLS = true
		cfg.Storage.Redis.Connection.TLSCACertificates = []string{filepath.Join(t.TempDir(), "missing-ca.pem")}

		client, err := openRedisBootReadClient(cfg)

		requireBootExitCode(t, err, common.ExitInvalidConfiguration)
		assert.Nil(t, client)
	})

	t.Run("sentinel without master name is invalid configuration in the read client builder", func(t *testing.T) {
		cfg := bootTestConfig("")
		cfg.Storage.Redis.Connection.SentinelReplication = true
		cfg.Storage.Redis.Connection.SentinelAddresses = "127.0.0.1:26379"

		client, err := openRedisBootReadClient(cfg)

		requireBootExitCode(t, err, common.ExitInvalidConfiguration)
		assert.Nil(t, client)
	})

	t.Run("port out of range is invalid configuration through the state options", func(t *testing.T) {
		cfg := bootTestConfig("")
		cfg.Storage.Redis.Connection.Port = 70000

		client, err := openRedisBootReadClient(cfg)

		requireBootExitCode(t, err, common.ExitInvalidConfiguration)
		assert.Nil(t, client)
	})

	t.Run("unreachable address builds a client without connecting", func(t *testing.T) {
		cfg := bootTestConfig("")
		cfg.Storage.Redis.Connection.Host = "127.0.0.1"
		cfg.Storage.Redis.Connection.Port = 1
		cfg.Storage.Redis.Connection.Prefix = bootTestPrefix

		client, err := openRedisBootReadClient(cfg)

		require.NoError(t, err)
		require.NotNil(t, client)
		assert.Equal(t, bootTestPrefix, client.Prefix())
		assert.NoError(t, client.Close())
	})

	t.Run("unreachable redis falls back at the first read", func(t *testing.T) {
		cfg := bootTestConfig("")
		cfg.Storage.Redis.Connection.Host = "127.0.0.1"
		cfg.Storage.Redis.Connection.Port = 1
		cfg.Storage.Redis.Connection.Prefix = bootTestPrefix
		cfg.Storage.Redis.Connection.DialTimeout = 1
		cfg.Storage.Redis.Connection.ReadTimeout = 1

		boot, err := resolveRedisBoot(cfg, &bootTestLogger{}, openRedisBootReadClient)

		assert.NoError(t, err)
		assert.Equal(t, BootSourceCold, boot.Source)
	})
}

// The foreign warning names the namespace, points to force-fresh-startup and never serves the state.
func TestForeignWarningContent(t *testing.T) {
	for _, tc := range []struct {
		name   string
		schema string
	}{
		{name: "foreign fingerprint"},
		{name: "foreign fingerprint and unsupported schema", schema: "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := bootTestConfig("")
			keys := bootTestKeys(t, cfg)
			client := &bootFakeClient{keys: keys, meta: bootForeignMeta(cfg, keys)}
			if tc.schema != "" {
				client.meta[redisstate.SchemaField] = tc.schema
			}
			calls := 0
			logger := &bootTestLogger{}

			decision, err := resolveRedisBoot(cfg, logger, bootOpener(client, &calls))

			require.NoError(t, err)
			assert.Equal(t, 1, calls)
			assert.NotEqual(t, BootSourceRedis, decision.Source)
			assert.Equal(t, "foreign redis state", decision.Reason, "fingerprint-first classification is intentional")
			assert.True(t, logger.has("warning", "namespace boot"))
			assert.True(t, logger.has("warning", "set a different redis-state-namespace"))
			assert.True(t, logger.has("warning", "(2) delete the keys of that namespace"))
			if tc.schema == "" {
				assert.True(t, logger.has("warning", "(3) set force-fresh-startup, which replaces the foreign state"))
			} else {
				assert.False(t, logger.has("warning", "force-fresh-startup"))
			}
			assert.False(t, logger.has("warning", "stored schema is supported"))
			assert.False(t, logger.has("info", "starting from redis state"))
		})
	}
}

// A valid state with no flags, rule-based segments or segments is treated as absent and never served.
func TestValidEmptyTreatedAsAbsent(t *testing.T) {
	cfg := bootTestConfig("")
	keys := bootTestKeys(t, cfg)
	client := &bootFakeClient{keys: keys, meta: bootValidMeta(cfg, keys)}
	calls := 0
	logger := &bootTestLogger{}

	decision, err := resolveRedisBoot(cfg, logger, bootOpener(client, &calls))

	require.NoError(t, err)
	assert.Equal(t, 1, calls)
	require.NotNil(t, decision.State)
	assert.Equal(t, redisstate.BootValid, decision.State.Status)
	assert.Equal(t, BootSourceCold, decision.Source)
	assert.True(t, logger.has("warning", "treated as absent"))
}

// A cursor without a fingerprint is corrupt and restores nothing.
func TestCorruptMissingFingerprintRestoresNothing(t *testing.T) {
	cfg := bootTestConfig("")
	keys := bootTestKeys(t, cfg)
	client := &bootFakeClient{keys: keys, meta: bootCorruptMeta(cfg, keys)}
	calls := 0

	decision, err := resolveRedisBoot(cfg, &bootTestLogger{}, bootOpener(client, &calls))
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
	assert.Equal(t, BootSourceCold, decision.Source)

	cursorCalls := 0
	apply := applyCommittedCursors
	applyCommittedCursors = func(redisstate.BootState, *storage.ProxySplitStorageImpl, *storage.ProxyRuleBasedSegmentsStorageImpl, *storage.ProxySegmentStorageImpl) error {
		cursorCalls++
		return nil
	}
	t.Cleanup(func() { applyCommittedCursors = apply })

	require.NoError(t, applyRedisCursors(decision, nil, nil, nil))
	assert.Equal(t, 0, cursorCalls)
}

// A cursor failure returns ExitRedisInitializationFailed; other sources are a no-op.
func TestCursorFailuresAreInitErrors(t *testing.T) {
	apply := applyCommittedCursors
	t.Cleanup(func() { applyCommittedCursors = apply })

	state := redisstate.BootState{Status: redisstate.BootValid}
	boot := BootDecision{Source: BootSourceRedis, State: &state}
	boom := errors.New("bolt write failed")

	t.Run("cursors fail", func(t *testing.T) {
		applyCommittedCursors = func(redisstate.BootState, *storage.ProxySplitStorageImpl, *storage.ProxyRuleBasedSegmentsStorageImpl, *storage.ProxySegmentStorageImpl) error {
			return boom
		}
		err := applyRedisCursors(boot, nil, nil, nil)
		requireBootExitCode(t, err, common.ExitRedisInitializationFailed)
		assert.Contains(t, err.Error(), boom.Error())
	})

	t.Run("success applies once", func(t *testing.T) {
		calls := 0
		applyCommittedCursors = func(redisstate.BootState, *storage.ProxySplitStorageImpl, *storage.ProxyRuleBasedSegmentsStorageImpl, *storage.ProxySegmentStorageImpl) error {
			calls++
			return nil
		}
		require.NoError(t, applyRedisCursors(boot, nil, nil, nil))
		assert.Equal(t, 1, calls)
	})

	t.Run("non redis source is a no-op", func(t *testing.T) {
		applyCommittedCursors = func(redisstate.BootState, *storage.ProxySplitStorageImpl, *storage.ProxyRuleBasedSegmentsStorageImpl, *storage.ProxySegmentStorageImpl) error {
			return boom
		}
		require.NoError(t, applyRedisCursors(BootDecision{Source: BootSourceCold}, nil, nil, nil))
	})
}

func TestLiftSettledRestoreCapsNoopAndReadFailure(t *testing.T) {
	t.Run("non redis boot does not touch storages", func(t *testing.T) {
		require.NoError(t, liftSettledRestoreCaps(BootDecision{Source: BootSourceCold}, nil, nil, nil))
		require.NoError(t, liftSettledRestoreCaps(BootDecision{Source: BootSourceRedis}, nil, nil, nil))
	})

	t.Run("segment read failure is an initialization error", func(t *testing.T) {
		dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
		require.NoError(t, err)
		segments := storage.NewProxySegmentStorage(dbw, logging.NewLogger(nil), true)
		require.NoError(t, dbw.Discard())
		state := redisstate.BootState{Status: redisstate.BootValid, FlagCursor: -1, SegmentCursors: map[string]int64{"s1": 3}}

		err = liftSettledRestoreCaps(BootDecision{Source: BootSourceRedis, State: &state}, nil, nil, segments)

		requireBootExitCode(t, err, common.ExitRedisInitializationFailed)
		assert.ErrorContains(t, err, "error releasing settled redis state caps")
		assert.ErrorContains(t, err, "error reading segment s1 above its cursor")
	})
}

// bootPopulatedClient serves a full Redis state from memory. Sorted sets are flat member, score pairs.
type bootPopulatedClient struct {
	hashes       map[string]map[string]string
	zsets        map[string][]string
	metaKey      string
	metaReads    int
	configPolicy *string
	configErr    error
	configBlock  bool
	configCalls  int
	closes       int
}

func (f *bootPopulatedClient) Prefix() string { return bootTestPrefix }

func (f *bootPopulatedClient) ConfigGet(ctx context.Context, parameter string) (string, error) {
	f.configCalls++
	if parameter != "maxmemory-policy" {
		return "", fmt.Errorf("unexpected CONFIG parameter %q", parameter)
	}
	if f.configBlock {
		<-ctx.Done()
		return "", ctx.Err()
	}
	if f.configErr != nil {
		return "", f.configErr
	}
	if f.configPolicy == nil {
		return "noeviction", nil
	}
	return *f.configPolicy, nil
}

func (f *bootPopulatedClient) HGetAll(_ context.Context, key string) (map[string]string, error) {
	if key == f.metaKey {
		f.metaReads++
	}
	out := map[string]string{}
	for field, value := range f.hashes[key] {
		out[field] = value
	}
	return out, nil
}

// ZCard reports the member count of a sorted set, which the reader checks against what it scanned (torn-read check).
func (f *bootPopulatedClient) ZCard(_ context.Context, key string) (int64, error) {
	return int64(len(f.zsets[key]) / 2), nil
}

func (f *bootPopulatedClient) ZScan(_ context.Context, key string, _ uint64, _ int64) ([]string, uint64, error) {
	return f.zsets[key], 0, nil
}

func (f *bootPopulatedClient) HGet(_ context.Context, key, field string) (string, bool, error) {
	v, ok := f.hashes[key][field]
	return v, ok, nil
}

func (f *bootPopulatedClient) Close() error {
	f.closes++
	return nil
}

func (f *bootPopulatedClient) setScores(key string, members map[string]int64) {
	for member, score := range members {
		f.zsets[key] = append(f.zsets[key], member, fmt.Sprint(score))
	}
}

// bootClosesOf returns how many times the fake read client was closed.
func bootClosesOf(c bootReadClient) int {
	switch v := c.(type) {
	case *bootFakeClient:
		return v.closes
	case *bootPopulatedClient:
		return v.closes
	}
	return -1
}

func bootSegmentMatchers(segments []string) []dtos.MatcherDTO {
	out := make([]dtos.MatcherDTO, 0, len(segments))
	for _, name := range segments {
		out = append(out, dtos.MatcherDTO{UserDefinedSegment: &dtos.UserDefinedSegmentMatcherDataDTO{SegmentName: name}})
	}
	return out
}

func bootFlagJSON(t *testing.T, name string, changeNumber int64, segments ...string) string {
	t.Helper()
	d := dtos.SplitDTO{Name: name, Status: "ACTIVE", ChangeNumber: changeNumber}
	if len(segments) > 0 {
		d.Conditions = []dtos.ConditionDTO{{MatcherGroup: dtos.MatcherGroupDTO{Matchers: bootSegmentMatchers(segments)}}}
	}
	b, err := json.Marshal(d)
	require.NoError(t, err)
	return string(b)
}

func bootRbsJSON(t *testing.T, name string, changeNumber int64, segments ...string) string {
	t.Helper()
	d := dtos.RuleBasedSegmentDTO{Name: name, Status: "ACTIVE", ChangeNumber: changeNumber}
	if len(segments) > 0 {
		d.Conditions = []dtos.RuleBasedConditionDTO{{MatcherGroup: dtos.MatcherGroupDTO{Matchers: bootSegmentMatchers(segments)}}}
	}
	b, err := json.Marshal(d)
	require.NoError(t, err)
	return string(b)
}

// bootPopulatedRedis builds a valid state: flags f1 (uses s1) and f2, rule-based r1 (uses s2), segments s1 and s2.
// Each cursor trails its change number by lag.
func bootPopulatedRedis(t *testing.T, cfg *pconf.Main, lag int64) *bootPopulatedClient {
	t.Helper()
	keys := bootTestKeys(t, cfg)
	f := &bootPopulatedClient{hashes: map[string]map[string]string{}, zsets: map[string][]string{}, metaKey: keys.Meta()}
	f.hashes[keys.Meta()] = map[string]string{
		redisstate.FingerprintField:        bootTestFingerprint(cfg),
		keys.FlagCursorField():             fmt.Sprint(10 - lag),
		keys.RuleBasedSegmentCursorField(): fmt.Sprint(20 - lag),
		keys.SegmentCursorField("s1"):      fmt.Sprint(30 - lag),
		keys.SegmentCursorField("s2"):      fmt.Sprint(31 - lag),
	}
	f.hashes[keys.FlagData()] = map[string]string{
		"f1": bootFlagJSON(t, "f1", 10, "s1"),
		"f2": bootFlagJSON(t, "f2", 9),
	}
	f.setScores(keys.FlagIndex(), map[string]int64{"f1": 10, "f2": 9})
	f.hashes[keys.RuleBasedSegmentData()] = map[string]string{"r1": bootRbsJSON(t, "r1", 20, "s2")}
	f.setScores(keys.RuleBasedSegmentIndex(), map[string]int64{"r1": 20})
	f.setScores(keys.SegmentActive("s1"), map[string]int64{"k1": 30 - lag, "k2": 25 - lag})
	f.setScores(keys.SegmentTombstones("s1"), map[string]int64{"k3": 28 - lag})
	f.setScores(keys.SegmentActive("s2"), map[string]int64{"k9": 31 - lag})
	return f
}

// A populated Redis state is served when in sync and when cursors lag (stale). The snapshot is never read.
func TestPopulatedValidAndStale(t *testing.T) {
	cases := []struct {
		name       string
		lag        int64
		wantCursor int64
	}{
		{name: "valid", lag: 0, wantCursor: 10},
		{name: "stale cursor behind", lag: 5, wantCursor: 5},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := bootTestConfig("/tmp/snapshot.json")
			client := bootPopulatedRedis(t, cfg, c.lag)

			decision, err := resolveRedisBoot(cfg, &bootTestLogger{}, func(*pconf.Main) (bootReadClient, error) { return client, nil })

			require.NoError(t, err)
			assert.Equal(t, 1, client.closes, "read client must be closed once")
			assert.Equal(t, BootSourceRedis, decision.Source)
			require.NotNil(t, decision.State)
			assert.Equal(t, redisstate.BootValid, decision.State.Status)
			assert.Equal(t, c.wantCursor, decision.State.FlagCursor)
			assert.Len(t, decision.State.Flags, 2)
			assert.Len(t, decision.State.RuleBasedSegments, 1)
			assert.Len(t, decision.State.Segments, 2)
		})
	}
}

// The read client is closed exactly once on every decision path.
func TestClientClosedOnEveryDecisionPath(t *testing.T) {
	cases := []struct {
		name       string
		client     func(t *testing.T, cfg *pconf.Main, keys redisstate.Keys) bootReadClient
		wantSource BootSource
	}{
		{name: "valid", client: func(t *testing.T, cfg *pconf.Main, _ redisstate.Keys) bootReadClient {
			return bootPopulatedRedis(t, cfg, 0)
		}, wantSource: BootSourceRedis},
		{name: "corrupt", client: func(_ *testing.T, cfg *pconf.Main, keys redisstate.Keys) bootReadClient {
			return &bootFakeClient{keys: keys, meta: bootCorruptMeta(cfg, keys)}
		}, wantSource: BootSourceCold},
		{name: "foreign", client: func(_ *testing.T, cfg *pconf.Main, keys redisstate.Keys) bootReadClient {
			return &bootFakeClient{keys: keys, meta: bootForeignMeta(cfg, keys)}
		}, wantSource: BootSourceCold},
		{name: "absent", client: func(_ *testing.T, _ *pconf.Main, keys redisstate.Keys) bootReadClient {
			return &bootFakeClient{keys: keys}
		}, wantSource: BootSourceCold},
		{name: "unreachable", client: func(_ *testing.T, _ *pconf.Main, keys redisstate.Keys) bootReadClient {
			return &bootFakeClient{keys: keys, err: errors.New("connection refused")}
		}, wantSource: BootSourceCold},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := bootTestConfig("")
			client := c.client(t, cfg, bootTestKeys(t, cfg))

			decision, err := resolveRedisBoot(cfg, &bootTestLogger{}, func(*pconf.Main) (bootReadClient, error) { return client, nil })

			assert.Equal(t, 1, bootClosesOf(client), "read client must be closed exactly once (T33)")
			require.NoError(t, err)
			assert.Equal(t, c.wantSource, decision.Source)
		})
	}
}

// bootRecordingSink records what the reader hands over; failOn makes the named step return an error.
type bootRecordingSink struct {
	flags, rbs int
	segments   []string
	failOn     string
	err        error
}

func (k *bootRecordingSink) Entities(flags []dtos.SplitDTO, rbs []dtos.RuleBasedSegmentDTO) error {
	if k.failOn == "entities" {
		return k.err
	}
	k.flags, k.rbs = len(flags), len(rbs)
	return nil
}

func (k *bootRecordingSink) Segment(st redisstate.SegmentState) error {
	if k.failOn == "segment" {
		return k.err
	}
	k.segments = append(k.segments, st.Name)
	return nil
}

// With a sink the boot state holds no segment payloads, only the count, and the sink got every segment.
func TestBootStateHoldsNoSegmentPayloadsWithSink(t *testing.T) {
	cfg := bootTestConfig("")
	client := bootPopulatedRedis(t, cfg, 0)
	sink := &bootRecordingSink{}

	decision, err := resolveRedisBootInto(cfg, &bootTestLogger{}, func(*pconf.Main) (bootReadClient, error) { return client, nil }, sink)

	require.NoError(t, err)
	require.Equal(t, BootSourceRedis, decision.Source)
	assert.Empty(t, decision.State.Segments)
	assert.Equal(t, 2, decision.State.SegmentCount)
	assert.ElementsMatch(t, []string{"s1", "s2"}, sink.segments)
	assert.Equal(t, 2, sink.flags)
	assert.Equal(t, 1, sink.rbs)
}

// A sink failure is ExitRedisInitializationFailed and the read client stays closed.
func TestSinkFailureIsInitErrorAndClientClosed(t *testing.T) {
	boom := errors.New("bolt write failed")
	for _, failOn := range []string{"entities", "segment"} {
		t.Run(failOn, func(t *testing.T) {
			cfg := bootTestConfig("")
			client := bootPopulatedRedis(t, cfg, 0)

			_, err := resolveRedisBootInto(cfg, &bootTestLogger{}, func(*pconf.Main) (bootReadClient, error) { return client, nil },
				&bootRecordingSink{failOn: failOn, err: boom})

			requireBootExitCode(t, err, common.ExitRedisInitializationFailed)
			assert.Contains(t, err.Error(), boom.Error())
			assert.Equal(t, 1, client.closes)
		})
	}
}

// Bad redis settings exit with ExitInvalidConfiguration and never build a client.
func TestBadSettingsNeverBuildClient(t *testing.T) {
	cases := map[string]func(cfg *pconf.Main){
		"chunk size zero": func(cfg *pconf.Main) { cfg.Storage.Redis.ChunkSize = 0 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := bootTestConfig("")
			mutate(cfg)
			_, err := resolveRedisBoot(cfg, &bootTestLogger{}, bootNoOpener(t))
			requireBootExitCode(t, err, common.ExitInvalidConfiguration)
		})
	}
}

// A flags index/data mismatch is corrupt; nothing is restored and the source falls back.
func TestFlagsIndexDataMismatchIsCorrupt(t *testing.T) {
	cases := []struct {
		name     string
		snapshot string
		mutate   func(t *testing.T, client *bootPopulatedClient, keys redisstate.Keys)
		wantSrc  BootSource
	}{
		{
			name: "index lacks a flag held in data",
			mutate: func(_ *testing.T, client *bootPopulatedClient, keys redisstate.Keys) {
				client.zsets[keys.FlagIndex()] = []string{"f1", "10"}
			},
			wantSrc: BootSourceCold,
		},
		{
			name:     "data entry missing from index",
			snapshot: "/tmp/snapshot.json",
			mutate: func(t *testing.T, client *bootPopulatedClient, keys redisstate.Keys) {
				data := client.hashes[keys.FlagData()]
				delete(data, "f2")
				data["f3"] = bootFlagJSON(t, "f3", 9)
			},
			wantSrc: BootSourceSnapshotFile,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := bootTestConfig(c.snapshot)
			keys := bootTestKeys(t, cfg)
			client := bootPopulatedRedis(t, cfg, 0)
			c.mutate(t, client, keys)
			logger := &bootTestLogger{}

			decision, err := resolveRedisBoot(cfg, logger, func(*pconf.Main) (bootReadClient, error) { return client, nil })

			require.NoError(t, err)
			assert.Equal(t, 1, client.closes)
			assert.Equal(t, c.wantSrc, decision.Source)
			require.NotNil(t, decision.State)
			assert.Equal(t, redisstate.BootCorrupt, decision.State.Status)
			assert.Empty(t, decision.State.Flags)
			assert.Empty(t, decision.State.RuleBasedSegments)
			assert.True(t, logger.has("warning", "corrupt"))
		})
	}
}

// Skipped segments are named with their reasons in one Warning, and the state is still used.
func TestSkippedSegmentsLogged(t *testing.T) {
	cfg := bootTestConfig("")
	client := bootPopulatedRedis(t, cfg, 0)
	delete(client.hashes[bootTestKeys(t, cfg).Meta()], bootTestKeys(t, cfg).SegmentCursorField("s2"))
	logger := &bootTestLogger{}

	decision, err := resolveRedisBoot(cfg, logger, func(*pconf.Main) (bootReadClient, error) { return client, nil })

	require.NoError(t, err)
	assert.Equal(t, BootSourceRedis, decision.Source)
	assert.Equal(t, []string{"s2"}, decision.State.SkippedSegments)
	assert.True(t, logger.has("warning", "s2 (referenced by a flag or rule-based segment but has no cursor in meta)"))
}

func bootPolicyString(value string) *string {
	return &value
}

func TestBootRestorePolicyGate(t *testing.T) {
	originalTimeout := bootMetaTimeout
	bootMetaTimeout = 80 * time.Millisecond
	t.Cleanup(func() { bootMetaTimeout = originalTimeout })

	type policyCase struct {
		name         string
		policy       *string
		probeErr     error
		block        bool
		proceed      bool
		wantCategory string
		wantReason   string
		raw          string
	}
	cases := []policyCase{
		{name: "exact noeviction", policy: bootPolicyString("noeviction"), proceed: true},
		{name: "unrecognized non-allkeys policy", policy: bootPolicyString("custom-secret-policy"), proceed: true, raw: "custom-secret-policy"},
		{name: "empty", policy: bootPolicyString(""), proceed: true, wantCategory: "empty-response"},
		{name: "probe error", probeErr: errors.New("redis secret error"), proceed: true, wantCategory: "error", raw: "redis secret error"},
		{name: "NOPERM", probeErr: errors.New("NOPERM secret permission detail"), proceed: true, wantCategory: "permission-denied", raw: "NOPERM secret permission detail"},
		{name: "unknown command", probeErr: errors.New("ERR unknown command secret"), proceed: true, wantCategory: "command-unavailable", raw: "ERR unknown command secret"},
		{name: "unavailable transport", probeErr: errors.New("dial tcp: connection refused secret"), proceed: true, wantCategory: "unavailable", raw: "dial tcp: connection refused secret"},
		{name: "blocked probe", block: true, proceed: true, wantCategory: "timeout"},
	}
	for _, policy := range []string{"volatile-lru", "volatile-random", "volatile-ttl", "volatile-lfu"} {
		cases = append(cases, policyCase{name: policy, policy: bootPolicyString(policy), proceed: true})
	}
	for _, policy := range []string{"allkeys-lru", "allkeys-random", "allkeys-lfu"} {
		cases = append(cases, policyCase{
			name: policy, policy: bootPolicyString(policy), wantReason: "redis maxmemory-policy can evict state keys", raw: policy,
		})
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, withSnapshot := range []bool{false, true} {
				t.Run(fmt.Sprintf("snapshot=%t", withSnapshot), func(t *testing.T) {
					snapshot := ""
					if withSnapshot {
						snapshot = "/tmp/snapshot.json"
					}
					cfg := bootTestConfig(snapshot)
					populated := bootPopulatedRedis(t, cfg, 0)
					populated.configPolicy = tc.policy
					populated.configErr = tc.probeErr
					populated.configBlock = tc.block
					sink := &bootRecordingSink{}
					logger := &bootTestLogger{}
					options := []bootOption{}
					var snapshotCalls *int
					if withSnapshot {
						var peek func() (int64, error)
						peek, snapshotCalls = snapCN(-1, nil)
						options = append(options, withSnapshotCN(peek))
					}
					type result struct {
						decision BootDecision
						err      error
					}
					done := make(chan result, 1)
					start := time.Now()
					go func() {
						decision, err := resolveRedisBootInto(cfg, logger, func(*pconf.Main) (bootReadClient, error) { return populated, nil }, sink, options...)
						done <- result{decision: decision, err: err}
					}()
					var got result
					select {
					case got = <-done:
					case <-time.After(2 * time.Second):
						t.Fatal("CONFIG probe was not bounded by bootMetaTimeout")
					}
					require.NoError(t, got.err)
					assert.Equal(t, 1, populated.closes)
					assert.Equal(t, 1, populated.configCalls)
					if tc.wantCategory != "" || tc.wantReason != "" {
						assert.Equal(t, 1, logger.count("warning"))
					} else {
						assert.Zero(t, logger.count("warning"))
					}
					for _, entry := range logger.entries {
						if entry.level == "warning" && tc.wantReason != "" {
							assert.Equal(t, fmt.Sprintf("redis state is not read at boot because maxmemory-policy %s can evict state keys; use noeviction or a volatile-* policy to boot from redis state", tc.raw), entry.msg)
						} else if entry.level == "warning" {
							assert.Equal(t, fmt.Sprintf("redis maxmemory-policy check inconclusive: policy unknown; attempting to read redis state without eviction-policy confirmation; category=%s", tc.wantCategory), entry.msg)
						}
						if tc.raw != "" && tc.wantReason == "" {
							assert.NotContains(t, entry.msg, tc.raw)
						}
					}
					sinkWrites := sink.flags + sink.rbs + len(sink.segments)
					if tc.proceed {
						assert.Equal(t, BootSourceRedis, got.decision.Source)
						assert.Positive(t, sinkWrites)
						assert.Positive(t, populated.metaReads)
						if tc.block {
							assert.Less(t, time.Since(start), 2*time.Second)
						}
						return
					}
					wantSource := BootSourceCold
					if withSnapshot {
						wantSource = BootSourceSnapshotFile
						assert.Zero(t, *snapshotCalls, "policy refusal must precede the snapshot comparison")
					}
					assert.Equal(t, wantSource, got.decision.Source)
					assert.Equal(t, tc.wantReason, got.decision.Reason)
					assert.NotContains(t, got.decision.Reason, tc.raw)
					assert.Nil(t, got.decision.State)
					logBootSummary(logger, cfg, got.decision.Summary())
					assert.Equal(t, 1, logger.count("warning"), "normal startup must surface the allkeys refusal exactly once")
					assert.True(t, logger.has("warning", "can evict state keys"))
					assert.Zero(t, sinkWrites)
					assert.Zero(t, populated.metaReads)
				})
			}
		})
	}
}

func TestBootRefusesUnsupportedSchema(t *testing.T) {
	for _, schema := range []string{"2", "x"} {
		t.Run("schema="+schema, func(t *testing.T) {
			for _, withSnapshot := range []bool{false, true} {
				t.Run(fmt.Sprintf("snapshot=%t", withSnapshot), func(t *testing.T) {
					snapshot := ""
					if withSnapshot {
						snapshot = "/tmp/snapshot.json"
					}
					cfg := bootTestConfig(snapshot)
					client := bootPopulatedRedis(t, cfg, 0)
					keys := bootTestKeys(t, cfg)
					client.hashes[keys.Meta()][redisstate.SchemaField] = schema
					sink := &bootRecordingSink{}
					options := []bootOption{}
					var snapshotCalls *int
					if withSnapshot {
						var peek func() (int64, error)
						peek, snapshotCalls = snapCN(-1, nil)
						options = append(options, withSnapshotCN(peek))
					}

					logger := &bootTestLogger{}
					decision, err := resolveRedisBootInto(cfg, logger, func(*pconf.Main) (bootReadClient, error) { return client, nil }, sink, options...)

					require.NoError(t, err)
					wantSource := BootSourceCold
					if withSnapshot {
						wantSource = BootSourceSnapshotFile
						assert.Zero(t, *snapshotCalls, "schema refusal must precede the snapshot comparison")
					}
					assert.Equal(t, wantSource, decision.Source)
					assert.Equal(t, redisstate.ReasonUnsupportedSchema, decision.Reason)
					require.NotNil(t, decision.State)
					assert.Equal(t, redisstate.BootForeign, decision.State.Status)
					assert.Equal(t, redisstate.ReasonUnsupportedSchema, decision.State.Reason)
					warning := fmt.Sprintf("redis state in namespace %s has %s, nothing restored from redis; use a different redis-state-namespace or delete the keys of that namespace", cfg.Storage.Redis.Namespace, redisstate.ReasonUnsupportedSchema)
					assert.True(t, logger.has("warning", warning))
					assert.False(t, logger.has("warning", "force-fresh-startup"), "force-fresh cannot override an unsupported schema")
					assert.Equal(t, int64(-1), decision.State.FlagCursor)
					assert.Equal(t, int64(-1), decision.State.RuleBasedSegmentCursor)
					assert.Zero(t, sink.flags+sink.rbs+len(sink.segments))
					assert.Equal(t, 1, client.closes)
					logBootSummary(logger, cfg, decision.Summary())
					assert.Equal(t, 1, logger.count("warning"), "schema refusal must not be warned again by the boot summary")
				})
			}
		})
	}
}

func TestBootKeepsUsableSourceAfterSegmentReferenceDrop(t *testing.T) {
	cfg := bootTestConfig("/tmp/snapshot.json")
	client := bootPopulatedRedis(t, cfg, 0)
	keys := bootTestKeys(t, cfg)
	client.hashes[keys.FlagData()]["f1"] = bootFlagJSON(t, "f1", 10)
	peek, snapshotCalls := snapCN(5, nil)

	decision, err := bootFreshest(t, client, peek, &bootTestLogger{})

	require.NoError(t, err)
	assert.Equal(t, BootSourceRedis, decision.Source)
	assert.Equal(t, 1, *snapshotCalls)
	require.NotNil(t, decision.State)
	assert.Len(t, decision.State.Flags, 2)
	require.Len(t, decision.State.Segments, 1)
	assert.Equal(t, "s2", decision.State.Segments[0].Name)
}

func TestBootSkippedSegmentStillBeatsOlderSnapshot(t *testing.T) {
	cfg := bootTestConfig("/tmp/snapshot.json")
	client := bootPopulatedRedis(t, cfg, 0)
	keys := bootTestKeys(t, cfg)
	delete(client.hashes[keys.Meta()], keys.SegmentCursorField("s2"))
	peek, snapshotCalls := snapCN(5, nil)

	decision, err := bootFreshest(t, client, peek, &bootTestLogger{})

	require.NoError(t, err)
	assert.Equal(t, BootSourceRedis, decision.Source)
	assert.Equal(t, 1, *snapshotCalls)
	require.NotNil(t, decision.State)
	assert.Equal(t, []string{"s2"}, decision.State.SkippedSegments)
	assert.NotContains(t, decision.State.SegmentCursors, "s2")
}

// bootAdminGet retries a GET until the admin listener answers or 2s pass, and returns the status and decoded JSON body.
func bootAdminGet(t *testing.T, url string) (int, map[string]interface{}) {
	t.Helper()
	client := &http.Client{Timeout: 500 * time.Millisecond}
	deadline := time.Now().Add(2 * time.Second)
	for {
		resp, err := client.Get(url)
		if err != nil {
			if time.Now().After(deadline) {
				t.Fatalf("GET %s: %v", url, err)
			}
			continue
		}
		defer func() { _ = resp.Body.Close() }()
		var body map[string]interface{}
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return resp.StatusCode, body
	}
}

// TestBootDecisionSummary covers every boot source, including a nil state and skipped segments.
func TestBootDecisionSummary(t *testing.T) {
	skipped := &redisstate.BootState{Status: redisstate.BootValid, SkippedSegments: []string{"s1", "s2"}}
	cases := []struct {
		name string
		boot BootDecision
		want BootSummary
	}{
		{"redis with skipped segments", BootDecision{Source: BootSourceRedis, State: skipped, Reason: "valid redis state"},
			BootSummary{Source: BootSourceRedis, Reason: "valid redis state", SkippedSegments: 2}},
		{"redis with nil state", BootDecision{Source: BootSourceRedis, Reason: "valid redis state"},
			BootSummary{Source: BootSourceRedis, Reason: "valid redis state"}},
		{"snapshot file", BootDecision{Source: BootSourceSnapshotFile, State: &redisstate.BootState{Status: redisstate.BootAbsent}, Reason: "absent redis state"},
			BootSummary{Source: BootSourceSnapshotFile, Reason: "absent redis state"}},
		{"cold", BootDecision{Source: BootSourceCold, Reason: "redis unreachable at boot"},
			BootSummary{Source: BootSourceCold, Reason: "redis unreachable at boot"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.boot.Summary())
		})
	}
}

// The boot health route carries the boot summary under "redis".
func TestBootAdminHealthCarriesSummary(t *testing.T) {
	cfg := bootTestConfig("")
	cfg.Admin.Host = "127.0.0.1"
	cfg.Admin.Port = freeTCPPort(t)
	b, err := startBootAdmin(cfg, &bootTestLogger{})
	require.NoError(t, err)
	t.Cleanup(b.stop)
	b.setSummary(BootSummary{Source: BootSourceRedis, Reason: "valid redis state", SkippedSegments: 3})

	_, body := bootAdminGet(t, fmt.Sprintf("http://127.0.0.1:%d/health/application", cfg.Admin.Port))
	redis, ok := body["redis"].(map[string]interface{})
	require.True(t, ok, "redis section missing in %v", body)
	assert.Equal(t, "redis", redis["source"])
	assert.Equal(t, "valid redis state", redis["reason"])
	assert.Equal(t, float64(3), redis["skippedSegments"])
}

func TestBootAdminPhaseIsServed(t *testing.T) {
	cfg := bootTestConfig("")
	cfg.Admin.Host = "127.0.0.1"
	cfg.Admin.Port = freeTCPPort(t)
	b, err := startBootAdmin(cfg, &bootTestLogger{})
	require.NoError(t, err)
	t.Cleanup(b.stop)
	base := fmt.Sprintf("http://127.0.0.1:%d", cfg.Admin.Port)

	status, body := bootAdminGet(t, base+"/health/application")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, false, body["healthy"])
	redis, ok := body["redis"].(map[string]interface{})
	require.True(t, ok, "redis section missing in %v", body)
	assert.Equal(t, bootPhaseReading, redis["bootPhase"])
	status, body = bootAdminGet(t, base+"/health/liveness")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, true, body["live"])
	status, body = bootAdminGet(t, base+"/health/readiness")
	assert.Equal(t, http.StatusServiceUnavailable, status)
	assert.Equal(t, false, body["ready"])

	b.setPhase(bootPhaseInitialSync)
	status, body = bootAdminGet(t, base+"/health/application")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, false, body["healthy"])
	redis, ok = body["redis"].(map[string]interface{})
	require.True(t, ok, "redis section missing in %v", body)
	assert.Equal(t, bootPhaseInitialSync, redis["bootPhase"])

	status, _ = bootAdminGet(t, base+"/other")
	assert.Equal(t, http.StatusServiceUnavailable, status)
}

func TestStartBootAdminInvalidTLSIsExitTLSError(t *testing.T) {
	cfg := bootTestConfig("")
	cfg.Admin.Host = "127.0.0.1"
	cfg.Admin.Port = freeTCPPort(t)
	dir := t.TempDir()
	cfg.Admin.TLS = conf.TLS{
		Enabled:       true,
		MinTLSVersion: "1.3",
		CertChainFN:   filepath.Join(dir, "missing-cert.pem"),
		PrivateKeyFN:  filepath.Join(dir, "missing-key.pem"),
	}

	b, err := startBootAdmin(cfg, &bootTestLogger{})
	requireBootExitCode(t, err, common.ExitTLSError)
	assert.Nil(t, b)

	l, listenErr := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", cfg.Admin.Port))
	require.NoError(t, listenErr, "admin port must not stay bound after a TLS failure")
	require.NoError(t, l.Close())
}

func TestBootAdminStopIsIdempotentAndNilSafe(t *testing.T) {
	var nilAdmin *bootAdmin
	assert.NotPanics(t, nilAdmin.stop)

	cfg := bootTestConfig("")
	cfg.Admin.Host = "127.0.0.1"
	cfg.Admin.Port = freeTCPPort(t)
	b, err := startBootAdmin(cfg, &bootTestLogger{})
	require.NoError(t, err)
	b.stop()
	select {
	case <-b.done:
	default:
		t.Fatal("serve goroutine still running after stop")
	}
	assert.NotPanics(t, b.stop)

	l, listenErr := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", cfg.Admin.Port))
	require.NoError(t, listenErr, "admin port must be released by stop")
	require.NoError(t, l.Close())
}

func TestStartBootAdminPortInUseIsExitAdminError(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }() // best-effort test cleanup

	cfg := bootTestConfig("")
	cfg.Admin.Host = "127.0.0.1"
	cfg.Admin.Port = int64(l.Addr().(*net.TCPAddr).Port)
	b, startErr := startBootAdmin(cfg, &bootTestLogger{})
	requireBootExitCode(t, startErr, common.ExitAdminError)
	assert.Nil(t, b)
}

// skippedSummary names at most maxLoggedSkipped segments with their reasons and reports the rest as a count.
func TestSkippedSummaryCapsAtTwenty(t *testing.T) {
	state := redisstate.BootState{SkipReasons: map[string]string{}}
	for i := 1; i <= 21; i++ {
		name := fmt.Sprintf("seg-%02d", i)
		state.SkippedSegments = append(state.SkippedSegments, name)
		state.SkipReasons[name] = "torn"
	}

	summary := skippedSummary(state)

	parts := strings.Split(summary, "; ")
	require.Len(t, parts, maxLoggedSkipped+1)
	assert.Equal(t, "seg-01 (torn)", parts[0])
	assert.Equal(t, "seg-20 (torn)", parts[maxLoggedSkipped-1])
	assert.Equal(t, "and 1 more", parts[maxLoggedSkipped])
	assert.NotContains(t, summary, "seg-21")
	assert.True(t, strings.HasSuffix(summary, "; and 1 more"))
}

// resolveRedisBoot is a test helper for the nil-sink path of resolveRedisBootInto.
func resolveRedisBoot(cfg *pconf.Main, logger logging.LoggerInterface, open bootClientOpener) (BootDecision, error) {
	return resolveRedisBootInto(cfg, logger, open, nil)
}

// decideFromState: a budget-exhausted corrupt state logs an error and falls back.
func TestDecideFromStateBudgetExhaustedLogsError(t *testing.T) {
	cfg := bootTestConfig("")
	logger := &bootTestLogger{}
	state := redisstate.BootState{Status: redisstate.BootCorrupt, BudgetExhausted: true, Reason: "budget"}

	decision, err := decideFromState(cfg, logger, state)

	require.NoError(t, err)
	assert.NotEqual(t, BootSourceRedis, decision.Source)
	assert.Equal(t, BootSourceCold, decision.Source)
	assert.Equal(t, "redis restore time limit reached", decision.Reason)
	assert.True(t, logger.has("error", "restore time limit reached"), "expected an error log")
}

// decideFromState: an unknown status falls back with a warning.
func TestDecideFromStateUnknownStatusFallsBack(t *testing.T) {
	cfg := bootTestConfig("/tmp/snapshot.json")
	logger := &bootTestLogger{}
	state := redisstate.BootState{Status: redisstate.BootStatus(99)}

	decision, err := decideFromState(cfg, logger, state)

	require.NoError(t, err)
	assert.NotEqual(t, BootSourceRedis, decision.Source)
	assert.Equal(t, BootSourceSnapshotFile, decision.Source)
	assert.Equal(t, "unexpected redis state status", decision.Reason)
	assert.True(t, logger.has("warning", "unexpected redis state status"), "expected a warning log")
}

// decideFromState: a corrupt state without budget exhaustion logs a warning, not an error.
func TestDecideFromStateCorruptWithoutBudgetLogsWarning(t *testing.T) {
	cfg := bootTestConfig("")
	logger := &bootTestLogger{}
	state := redisstate.BootState{Status: redisstate.BootCorrupt, Reason: "bad crc"}

	decision, err := decideFromState(cfg, logger, state)

	require.NoError(t, err)
	assert.NotEqual(t, BootSourceRedis, decision.Source)
	assert.Equal(t, "corrupt redis state", decision.Reason)
	assert.True(t, logger.has("warning", "redis state is corrupt"), "expected a warning log")
	assert.False(t, logger.has("error", ""), "no error log expected")
}

var appearsRedisPassword = "s3cr3t" + "-pw-" + "verify"

// startPasswordRedisServer starts a throwaway redis-server on port with a password and kills it at cleanup.
func startPasswordRedisServer(t *testing.T, port int64, password string) {
	t.Helper()
	bin, err := exec.LookPath("redis-server")
	if err != nil {
		t.Skipf("redis-server is not on PATH: %v", err)
	}
	cmd := exec.Command(bin, "--port", fmt.Sprint(port), "--bind", "127.0.0.1", "--requirepass", password,
		"--save", "", "--appendonly", "no", "--maxmemory-policy", "noeviction", "--dir", t.TempDir())
	if err := cmd.Start(); err != nil {
		t.Fatalf("start redis-server: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
}

// Redis is down at proxy start, the proxy keeps running, then Redis appears and the writer mirrors the state.
func TestStartRedisAppearsAfterStartMirrorsState(t *testing.T) {
	startRequireRedis(t)
	if _, err := exec.LookPath("redis-server"); err != nil {
		t.Skipf("redis-server is not on PATH: %v", err)
	}
	if !isolatedStartTest(t) {
		return
	}

	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasSuffix(r.URL.Path, "/splitChanges") {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		since := r.URL.Query().Get("since")
		if since == "-1" {
			_, _ = fmt.Fprint(w, `{"splits":[{"name":"startFlag","status":"ACTIVE","changeNumber":3,"trafficTypeName":"user","defaultTreatment":"off","conditions":[]}],"since":-1,"till":3}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"splits":[],"since":%s,"till":%s}`, since, since)
	}))
	defer cloud.Close()

	port := freeTCPPort(t)
	prefix := startTestPrefix(t)
	cfg := startTestConfig(t, cloud.URL, prefix)
	cfg.Storage.Redis.Connection.Host = "127.0.0.1"
	cfg.Storage.Redis.Connection.Port = int(port)
	cfg.Storage.Redis.Connection.Pass = appearsRedisPassword
	cfg.Storage.Redis.WriteBackoffMaxMs = 200

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)

	// Phase 1: Redis is absent.
	waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)
	waitForStartLog(t, done, logger, "keeps running and retries", 30*time.Second)
	select {
	case err := <-done:
		t.Fatalf("Start returned while Redis was absent: %v\nlogs:\n%s", err, logger.dump())
	case <-time.After(500 * time.Millisecond):
	}
	adminURL := fmt.Sprintf("http://127.0.0.1:%d/admin/observability", cfg.Admin.Port)
	waiting := readRedisStateStatus(t, adminURL)
	t.Logf("status while waiting: %+v", waiting)
	if waiting.Healthy || waiting.LastError != "Redis is unavailable" {
		t.Errorf("status while Redis is absent = %+v, want unhealthy with the safe availability error", waiting)
	}

	// Phase 2: Redis appears.
	startPasswordRedisServer(t, port, appearsRedisPassword)
	waitForStartLog(t, done, logger, "redis state: this proxy is the writer", 30*time.Second)

	raw := goredis.NewClient(&goredis.Options{Addr: fmt.Sprintf("127.0.0.1:%d", port), Password: appearsRedisPassword})
	defer func() { _ = raw.Close() }()
	keys, err := redisstate.NewKeys(prefix, cfg.Apikey, cfg.Storage.Redis.Namespace)
	if err != nil {
		t.Fatalf("NewKeys: %v", err)
	}
	ctx := context.Background()
	deadline := time.Now().Add(30 * time.Second)
	var cursor, flagJSON string
	for {
		cursor, _ = raw.HGet(ctx, keys.Meta(), keys.FlagCursorField()).Result()
		flagJSON, _ = raw.HGet(ctx, keys.FlagData(), "startFlag").Result()
		if cursor == "3" && flagJSON != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("redis never mirrored the state: cursor=%q flag=%q\nlogs:\n%s", cursor, flagJSON, logger.dump())
		}
		time.Sleep(50 * time.Millisecond)
	}
	var stored struct {
		Name         string `json:"name"`
		ChangeNumber int64  `json:"changeNumber"`
	}
	if err := json.Unmarshal([]byte(flagJSON), &stored); err != nil || stored.Name != "startFlag" || stored.ChangeNumber != 3 {
		t.Errorf("stored flag = %q (err %v), want startFlag at changeNumber 3", flagJSON, err)
	}
	score, err := raw.ZScore(ctx, keys.FlagIndex(), "startFlag").Result()
	if err != nil {
		t.Errorf("flag index %q has no startFlag entry: %v", keys.FlagIndex(), err)
	} else if score != 3 {
		t.Errorf("flag index score for startFlag = %v, want 3", score)
	}

	// The status turns healthy.
	deadline = time.Now().Add(30 * time.Second)
	for {
		st := readRedisStateStatus(t, adminURL)
		if st.Healthy && st.LastError == "" {
			t.Logf("status after attach: %+v", st)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("status never became healthy: %+v\nlogs:\n%s", st, logger.dump())
		}
		time.Sleep(50 * time.Millisecond)
	}

	dump := logger.dump()
	if strings.Contains(dump, appearsRedisPassword) {
		t.Errorf("logs contain the Redis password")
	}
	if strings.Contains(dump, cfg.Apikey) {
		t.Errorf("logs contain the Apikey")
	}
	select {
	case err := <-done:
		t.Fatalf("Start returned: %v", err)
	default:
	}
}

// readRedisStateStatus reads redisState from the admin observability endpoint.
func readRedisStateStatus(t *testing.T, url string) redisstate.Status {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var out struct {
		RedisState redisstate.Status `json:"redisState"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode observability (%d): %v: %.200s", resp.StatusCode, err, body)
	}
	return out.RedisState
}

const (
	parityRoleEnv   = "SPLIT_PROXY_PARITY_ROLE"
	parityPrefixEnv = "SPLIT_PROXY_PARITY_PREFIX"
	parityOutEnv    = "SPLIT_PROXY_PARITY_OUT"
	paritySDKKey    = "sdk-client-key-verify"
)

type parityEndpoint struct {
	Name string
	Path string
}

// parityEndpoints are the SDK-facing endpoints compared between cold and warm boot.
var parityEndpoints = []parityEndpoint{
	{"splitChanges-1.3-since-1", "/api/splitChanges?since=-1&rbSince=-1&s=1.3"},
	{"splitChanges-1.3-delta", "/api/splitChanges?since=3&rbSince=4&s=1.3"},
	{"splitChanges-1.2-since-1", "/api/splitChanges?since=-1&s=1.2"},
	{"segmentChanges-startSeg-since-1", "/api/segmentChanges/startSeg?since=-1"},
	{"segmentChanges-startSeg-delta", "/api/segmentChanges/startSeg?since=10"},
	{"segmentChanges-missing", "/api/segmentChanges/doesNotExist?since=-1"},
	{"memberships-alice", "/api/memberships/alice"},
	{"memberships-bob", "/api/memberships/bob"},
	{"mySegments-alice", "/api/mySegments/alice"},
	{"splitChanges-1.1-since-1", "/api/splitChanges?since=-1&s=1.1"},
	{"splitChanges-1.3-flagset-filter", "/api/splitChanges?since=-1&rbSince=-1&s=1.3&sets=set_a"},
	{"splitChanges-1.3-flagset-miss", "/api/splitChanges?since=-1&rbSince=-1&s=1.3&sets=nope"},
}

type parityResult struct {
	Name   string `json:"name"`
	Status int    `json:"status"`
	Body   string `json:"body"`
}

const parityFlagJSON = `{"name":"startFlag","status":"ACTIVE","changeNumber":3,"trafficTypeName":"user","defaultTreatment":"off","sets":["set_a"],"conditions":[` +
	`{"conditionType":"ROLLOUT","label":"in segment","matcherGroup":{"combiner":"AND","matchers":[{"matcherType":"IN_SEGMENT","negate":false,"userDefinedSegmentMatcherData":{"segmentName":"startSeg"}}]},"partitions":[{"treatment":"on","size":100}]},` +
	`{"conditionType":"ROLLOUT","label":"in rbs","matcherGroup":{"combiner":"AND","matchers":[{"matcherType":"IN_RULE_BASED_SEGMENT","negate":false,"userDefinedSegmentMatcherData":{"segmentName":"startRbs"}}]},"partitions":[{"treatment":"on","size":100}]}]}`

const parityRbsJSON = `{"name":"startRbs","status":"ACTIVE","changeNumber":4,"trafficTypeName":"user","excluded":{"keys":["mallory"],"segments":[]},` +
	`"conditions":[{"conditionType":"WHITELIST","matcherGroup":{"combiner":"AND","matchers":[{"matcherType":"WHITELIST","negate":false,"whitelistMatcherData":{"whitelist":["carol","dave"]}}]}}]}`

func parityCloudHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	q := r.URL.Query()
	switch {
	case strings.HasSuffix(r.URL.Path, "/splitChanges"):
		since, rbSince := q.Get("since"), q.Get("rbSince")
		ffD, ffT, rbD, rbT := "", since, "", rbSince
		if since == "-1" {
			ffD, ffT = parityFlagJSON, "3"
		}
		if rbSince == "-1" {
			rbD, rbT = parityRbsJSON, "4"
		}
		_, _ = fmt.Fprintf(w, `{"ff":{"s":%s,"t":%s,"d":[%s]},"rbs":{"s":%s,"t":%s,"d":[%s]}}`, since, ffT, ffD, rbSince, rbT, rbD)
	case strings.Contains(r.URL.Path, "/segmentChanges/startSeg"):
		since := q.Get("since")
		if since == "-1" {
			_, _ = fmt.Fprint(w, `{"name":"startSeg","added":["alice","erin","frank"],"removed":[],"since":-1,"till":10}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"name":"startSeg","added":[],"removed":[],"since":%s,"till":%s}`, since, since)
	default:
		_, _ = w.Write([]byte(`{}`))
	}
}

// TestStartWarmBootResponseParity runs a cold boot child and then a warm (from Redis, cloud down) child and compares
// what the proxy serves to SDKs.
func TestStartWarmBootResponseParity(t *testing.T) {
	startRequireRedis(t)
	if os.Getenv(parityRoleEnv) != "" {
		t.Skip("child process")
	}
	prefix := startTestPrefix(t)
	out := t.TempDir()
	run := func(role string) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestStartWarmBootResponseParityChild$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), parityRoleEnv+"="+role, parityPrefixEnv+"="+prefix, parityOutEnv+"="+out)
		o, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(o), "--- PASS: TestStartWarmBootResponseParityChild") {
			t.Fatalf("%s child failed: %v\n%s", role, err, o)
		}
	}
	run("cold")
	run("warm")

	load := func(role string) map[string]parityResult {
		raw, err := os.ReadFile(filepath.Join(out, role+".json"))
		if err != nil {
			t.Fatalf("read %s results: %v", role, err)
		}
		var rs []parityResult
		if err := json.Unmarshal(raw, &rs); err != nil {
			t.Fatalf("decode %s results: %v", role, err)
		}
		m := map[string]parityResult{}
		for _, r := range rs {
			m[r.Name] = r
		}
		return m
	}
	cold, warm := load("cold"), load("warm")
	for _, ep := range parityEndpoints {
		c, w := cold[ep.Name], warm[ep.Name]
		if ep.Name == "splitChanges-1.3-since-1" && !(strings.Contains(c.Body, `"startRbs"`) && strings.Contains(c.Body, "carol")) {
			t.Errorf("the cold body does not carry the rule-based segment, the comparison would be vacuous: %s", c.Body)
		}
		t.Logf("%s: cold=%d warm=%d\n  cold body: %s\n  warm body: %s", ep.Name, c.Status, w.Status, c.Body, w.Body)
		if c.Status != w.Status {
			t.Errorf("DEFECT candidate %s: status cold=%d warm=%d", ep.Name, c.Status, w.Status)
			continue
		}
		if c.Body == w.Body {
			continue
		}
		// Normalization 1 (documented): string arrays are compared as sets, since segment members and segment
		// lists are served from maps/sorted sets and JSON array order is not part of the contract.
		if parityCanonical(t, c.Body) == parityCanonical(t, w.Body) {
			t.Logf("NOTE %s: bodies differ only in array element order", ep.Name)
			continue
		}
		t.Errorf("DEFECT candidate %s: bodies differ\n cold: %s\n warm: %s", ep.Name, c.Body, w.Body)
	}
}

// parityCanonical decodes JSON and sorts every string-only array so order differences vanish.
func parityCanonical(t *testing.T, body string) string {
	t.Helper()
	var v interface{}
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		return body
	}
	var walk func(x interface{}) interface{}
	walk = func(x interface{}) interface{} {
		switch y := x.(type) {
		case map[string]interface{}:
			for k, e := range y {
				y[k] = walk(e)
			}
		case []interface{}:
			allStr := true
			for i, e := range y {
				y[i] = walk(e)
				if _, ok := y[i].(string); !ok {
					allStr = false
				}
			}
			if allStr {
				sort.Slice(y, func(i, j int) bool { return y[i].(string) < y[j].(string) })
			}
		}
		return x
	}
	b, _ := json.Marshal(walk(v))
	return string(b)
}

// TestStartWarmBootResponseParityChild is the body run by the parent in a separate process; it does nothing on its own.
func TestStartWarmBootResponseParityChild(t *testing.T) {
	role := os.Getenv(parityRoleEnv)
	if role == "" {
		t.Skip("only runs as a child of TestStartWarmBootResponseParity")
	}
	prefix, out := os.Getenv(parityPrefixEnv), os.Getenv(parityOutEnv)

	cloudURL := closedCloudURL(t)
	if role == "cold" {
		srv := httptest.NewServer(http.HandlerFunc(parityCloudHandler))
		defer srv.Close()
		cloudURL = srv.URL
	}
	cfg := startTestConfig(t, cloudURL, prefix)
	cfg.FlagSpecVersion = "1.3"
	cfg.Server.ClientApikeys = []string{paritySDKKey}
	cfg.Storage.Redis.WriteBackoffMaxMs = 200

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	if role == "cold" {
		waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)
		if logger.has("starting from redis state") {
			t.Fatalf("cold child booted from redis; the prefix was not empty\nlogs:\n%s", logger.dump())
		}
		parityWaitMirrored(t, prefix, done, logger)
	} else {
		waitForStartLog(t, done, logger, "starting from redis state", 60*time.Second)
	}

	base := fmt.Sprintf("http://127.0.0.1:%d", cfg.Server.Port)
	var results []parityResult
	for _, ep := range parityEndpoints {
		var res parityResult
		deadline := time.Now().Add(30 * time.Second)
		for {
			req, _ := http.NewRequest(http.MethodGet, base+ep.Path, nil)
			req.Header.Set("Authorization", "Bearer "+paritySDKKey)
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				b, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				res = parityResult{Name: ep.Name, Status: resp.StatusCode, Body: string(bytes.TrimSpace(b))}
				if resp.StatusCode != http.StatusUnauthorized {
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: no usable response (%v)\nlogs:\n%s", ep.Name, err, logger.dump())
			}
			time.Sleep(50 * time.Millisecond)
		}
		results = append(results, res)
	}
	if role == "warm" && !logger.has("Failed to perform initial sync") {
		t.Logf("note: warm child did not log a failed initial sync before fetching")
	}
	raw, _ := json.Marshal(results)
	if err := os.WriteFile(filepath.Join(out, role+".json"), raw, 0o600); err != nil {
		t.Fatalf("write results: %v", err)
	}
}

// parityWaitMirrored waits until Redis holds the flag cursor, the rule-based segment cursor and the three segment members.
func parityWaitMirrored(t *testing.T, prefix string, done <-chan error, logger *startTestLogger) {
	t.Helper()
	keys, err := redisstate.NewKeys(prefix, "startTestApikey-0123456789abcdef", "startns")
	if err != nil {
		t.Fatalf("NewKeys: %v", err)
	}
	raw := goredis.NewClient(&goredis.Options{Addr: "localhost:6379"})
	defer func() { _ = raw.Close() }()
	ctx := context.Background()
	deadline := time.Now().Add(30 * time.Second)
	for {
		flags, _ := raw.HGet(ctx, keys.Meta(), keys.FlagCursorField()).Result()
		rbs, _ := raw.HGet(ctx, keys.Meta(), keys.RuleBasedSegmentCursorField()).Result()
		seg, _ := raw.HGet(ctx, keys.Meta(), keys.SegmentCursorField("startSeg")).Result()
		card := raw.ZCard(ctx, keys.SegmentActive("startSeg")).Val()
		if flags == "3" && rbs == "4" && seg == "10" && card == 3 {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("Start returned: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("redis not mirrored: flags=%q rbs=%q seg=%q card=%d\nlogs:\n%s", flags, rbs, seg, card, logger.dump())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// ---- freshest source (FME-22638) ----

// snapCN returns a lazy snapshot change number callback and a pointer to its call count.
func snapCN(cn int64, err error) (func() (int64, error), *int) {
	calls := 0
	return func() (int64, error) { calls++; return cn, err }, &calls
}

func bootFreshest(t *testing.T, client bootReadClient, f func() (int64, error), logger logging.LoggerInterface) (BootDecision, error) {
	t.Helper()
	cfg := bootTestConfig("/tmp/snapshot.json")
	return resolveRedisBootInto(cfg, logger, func(*pconf.Main) (bootReadClient, error) { return client, nil }, nil, withSnapshotCN(f))
}

func TestBootFreshestSourceRedisNewer(t *testing.T) {
	cfg := bootTestConfig("/tmp/snapshot.json")
	client := bootPopulatedRedis(t, cfg, 0) // flags.till 10
	f, calls := snapCN(5, nil)

	d, err := bootFreshest(t, client, f, &bootTestLogger{})

	require.NoError(t, err)
	assert.Equal(t, BootSourceRedis, d.Source)
	assert.Equal(t, "redis flags.till 10 is newer than snapshot change number 5", d.Reason)
	assert.Equal(t, 1, *calls)
	assert.Len(t, d.State.Flags, 2)
	assert.Equal(t, 1, client.closes)
}

func TestBootFreshestSourceSnapshotNewerOrEqual(t *testing.T) {
	for _, cn := range []int64{10, 50} {
		cfg := bootTestConfig("/tmp/snapshot.json")
		client := bootPopulatedRedis(t, cfg, 0)
		f, _ := snapCN(cn, nil)
		logger := &bootTestLogger{}

		d, err := bootFreshest(t, client, f, logger)

		require.NoError(t, err)
		assert.Equal(t, BootSourceSnapshotFile, d.Source, "cn %d", cn)
		assert.Equal(t, reasonRedisNotNewer, d.Reason)
		assert.False(t, logger.has("warning", ""), "a healthy snapshot boot must not warn")
		logBootSummary(logger, cfg, d.Summary())
		assert.False(t, logger.has("warning", "redis boot summary"))
	}
}

func TestBootFreshestSourceBoundaries(t *testing.T) {
	cases := []struct {
		cn   int64
		want BootSource
	}{{9, BootSourceRedis}, {10, BootSourceSnapshotFile}, {11, BootSourceSnapshotFile}, {-1, BootSourceRedis}, {0, BootSourceRedis}}
	for _, c := range cases {
		cfg := bootTestConfig("/tmp/snapshot.json")
		f, _ := snapCN(c.cn, nil)
		d, err := bootFreshest(t, bootPopulatedRedis(t, cfg, 0), f, &bootTestLogger{})
		require.NoError(t, err)
		assert.Equal(t, c.want, d.Source, "snapshot cn %d", c.cn)
	}
}

func TestBootSnapshotWinsWhenRedisUnusable(t *testing.T) {
	cfg := bootTestConfig("/tmp/snapshot.json")
	keys := bootTestKeys(t, cfg)
	cases := map[string]*bootFakeClient{
		"corrupt":     {keys: keys, meta: bootCorruptMeta(cfg, keys)},
		"foreign":     {keys: keys, meta: bootForeignMeta(cfg, keys)},
		"absent":      {keys: keys},
		"unreachable": {keys: keys, err: errors.New("connection refused")},
	}
	reasons := map[string]string{
		"corrupt":     "corrupt redis state",
		"foreign":     "foreign redis state",
		"absent":      "absent redis state",
		"unreachable": "redis unreachable at boot",
	}
	for name, client := range cases {
		t.Run(name, func(t *testing.T) {
			f, calls := snapCN(1, nil)
			logger := &bootTestLogger{}
			d, err := bootFreshest(t, client, f, logger)
			require.NoError(t, err)
			assert.Equal(t, BootSourceSnapshotFile, d.Source)
			assert.Equal(t, reasons[name], d.Reason)
			assert.Equal(t, 0, *calls, "the snapshot peek is lazy")
			logBootSummary(logger, cfg, d.Summary())
			switch name {
			case "absent":
				assert.Equal(t, 0, logger.count("warning"), "absent redis with a snapshot logs at Info only")
			case "unreachable":
				assert.Equal(t, 1, logger.count("warning"), "unreachable redis is one warning, the summary is Info")
			default:
				assert.Equal(t, 1, logger.count("warning"), "corrupt or foreign redis with a snapshot logs one warning in total")
			}
		})
	}
}

// slowMetaClient blocks the meta read until the caller's context ends.
type slowMetaClient struct{ bootFakeClient }

func (s *slowMetaClient) HGetAll(ctx context.Context, _ string) (map[string]string, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestBootMetaReadIsBounded(t *testing.T) {
	orig := bootMetaTimeout
	bootMetaTimeout = 100 * time.Millisecond
	t.Cleanup(func() { bootMetaTimeout = orig })
	cfg := bootTestConfig("/tmp/snapshot.json")
	client := &slowMetaClient{bootFakeClient{keys: bootTestKeys(t, cfg)}}
	f, calls := snapCN(1, nil)
	logger := &bootTestLogger{}

	type result struct {
		d   BootDecision
		err error
	}
	done := make(chan result, 1)
	go func() {
		d, err := bootFreshest(t, client, f, logger)
		done <- result{d, err}
	}()
	var r result
	select {
	case r = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the meta read has no deadline: bootFreshest did not return within 5s")
	}

	require.NoError(t, r.err)
	assert.Equal(t, BootSourceSnapshotFile, r.d.Source)
	assert.Equal(t, 0, *calls)
	assert.True(t, logger.has("warning", "redis meta not read within"))
}

func TestBootPeekFailureTriesRedis(t *testing.T) {
	cfg := bootTestConfig("/tmp/snapshot.json")
	f, _ := snapCN(0, errors.New("cannot open"))
	d, err := bootFreshest(t, bootPopulatedRedis(t, cfg, 0), f, &bootTestLogger{})
	require.NoError(t, err)
	assert.Equal(t, BootSourceRedis, d.Source)
}

func TestBootPeekWriteFailureIsInitError(t *testing.T) {
	cfg := bootTestConfig("/tmp/snapshot.json")
	f, _ := snapCN(0, common.NewInitError(errors.New("disk full"), common.ExitErrorDB))
	_, err := bootFreshest(t, bootPopulatedRedis(t, cfg, 0), f, &bootTestLogger{})
	requireBootExitCode(t, err, common.ExitErrorDB)
}

// flipClient reports flags.till 10 on the first meta read and secondTill afterwards (5 when unset).
type flipClient struct {
	*bootPopulatedClient
	metaKey    string
	cursor     string
	secondTill string
	reads      int
}

func (f *flipClient) HGetAll(ctx context.Context, key string) (map[string]string, error) {
	out, err := f.bootPopulatedClient.HGetAll(ctx, key)
	if key == f.metaKey {
		f.reads++
		if f.reads > 1 {
			till := f.secondTill
			if till == "" {
				till = "5"
			}
			out[f.cursor] = till
		}
	}
	return out, err
}

// dropFingerprintClient keeps the first meta read valid and removes the fingerprint before the later reads, so the
// full read finds the state corrupt after the meta said it was newer.
type dropFingerprintClient struct {
	*bootPopulatedClient
	metaKey string
	reads   int
}

func (f *dropFingerprintClient) HGetAll(ctx context.Context, key string) (map[string]string, error) {
	if key == f.metaKey {
		f.reads++
		if f.reads > 1 {
			delete(f.hashes[key], redisstate.FingerprintField)
		}
	}
	return f.bootPopulatedClient.HGetAll(ctx, key)
}

func TestBootSecondMetaNotNewerFallsBackToSnapshot(t *testing.T) {
	cfg := bootTestConfig("/tmp/snapshot.json")
	keys := bootTestKeys(t, cfg)
	client := &flipClient{bootPopulatedClient: bootPopulatedRedis(t, cfg, 0), metaKey: keys.Meta(), cursor: keys.FlagCursorField()}
	f, _ := snapCN(7, nil)
	d, err := bootFreshest(t, client, f, &bootTestLogger{})
	require.NoError(t, err)
	assert.Equal(t, BootSourceSnapshotFile, d.Source)
	assert.Nil(t, d.State)
}

// TestBootSecondMetaBoundary: the second meta read decides the recheck. Equal to the snapshot cn means the snapshot
// wins; one above it means redis wins. The first meta (10) is above the snapshot cn (9) so the recheck runs.
func TestBootSecondMetaBoundary(t *testing.T) {
	cases := []struct {
		second int64
		want   BootSource
	}{{9, BootSourceSnapshotFile}, {10, BootSourceRedis}}
	for _, c := range cases {
		cfg := bootTestConfig("/tmp/snapshot.json")
		keys := bootTestKeys(t, cfg)
		client := &flipClient{
			bootPopulatedClient: bootPopulatedRedis(t, cfg, 0),
			metaKey:             keys.Meta(),
			cursor:              keys.FlagCursorField(),
			secondTill:          fmt.Sprint(c.second),
		}
		f, _ := snapCN(9, nil)
		d, err := bootFreshest(t, client, f, &bootTestLogger{})
		require.NoError(t, err)
		assert.Equal(t, c.want, d.Source, "second meta flags.till %d against snapshot cn 9", c.second)
	}
}

// The meta says redis is newer, but the full read finds the state corrupt: the snapshot wins and nothing from redis
// is served.
func TestBootRedisNewerButFullReadFailsFallsBackToSnapshot(t *testing.T) {
	cfg := bootTestConfig("/tmp/snapshot.json")
	client := &dropFingerprintClient{bootPopulatedClient: bootPopulatedRedis(t, cfg, 0), metaKey: bootTestKeys(t, cfg).Meta()}
	f, _ := snapCN(5, nil)
	d, err := bootFreshest(t, client, f, &bootTestLogger{})
	require.NoError(t, err)
	assert.Equal(t, BootSourceSnapshotFile, d.Source)
	assert.Equal(t, "corrupt redis state", d.Reason)
	require.NotNil(t, d.State)
	assert.NotEqual(t, redisstate.BootValid, d.State.Status)
	assert.Empty(t, d.State.Flags)
}

func TestBootRestoreFailureWithSnapshotKeepsExit3(t *testing.T) {
	cases := map[string]struct {
		snapshot   string
		withSnapCN bool
	}{
		"snapshot present": {snapshot: "/tmp/snapshot.json", withSnapCN: true},
		"snapshot absent":  {snapshot: ""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := bootTestConfig(c.snapshot)
			sink := failingSink{err: errors.New("disk")}
			open := func(*pconf.Main) (bootReadClient, error) { return bootPopulatedRedis(t, cfg, 0), nil }
			var opts []bootOption
			if c.withSnapCN {
				f, _ := snapCN(1, nil)
				opts = append(opts, withSnapshotCN(f))
			}
			_, err := resolveRedisBootInto(cfg, &bootTestLogger{}, open, sink, opts...)
			requireBootExitCode(t, err, common.ExitRedisInitializationFailed)
		})
	}
}

type failingSink struct{ err error }

func (s failingSink) Entities([]dtos.SplitDTO, []dtos.RuleBasedSegmentDTO) error { return s.err }
func (s failingSink) Segment(redisstate.SegmentState) error                      { return s.err }

func TestLogBootSummaryNotNewerIsInfo(t *testing.T) {
	cfg := bootTestConfig("/tmp/snapshot.json")
	logger := &bootTestLogger{}
	logBootSummary(logger, cfg, BootSummary{Source: BootSourceSnapshotFile, Reason: reasonRedisNotNewer})
	assert.False(t, logger.has("warning", ""))
	logBootSummary(logger, bootTestConfig(""), BootSummary{Source: BootSourceCold, Reason: "absent redis state"})
	assert.True(t, logger.has("warning", "redis boot summary"))
}

func TestSnapshotFlagChangeNumber(t *testing.T) {
	logger := &bootTestLogger{}
	mk := func(flags ...dtos.SplitDTO) string {
		path := filepath.Join(t.TempDir(), "p.db")
		db, err := persistent.NewBoltWrapper(path, nil)
		require.NoError(t, err)
		if len(flags) > 0 {
			persistent.NewSplitChangesCollection(db, logger).Update(flags, nil, 99)
		}
		require.NoError(t, db.Discard())
		return path
	}
	cn, err := peekSnapshotFlagCN(mk(dtos.SplitDTO{Name: "a", Status: "ACTIVE", ChangeNumber: 4}, dtos.SplitDTO{Name: "b", Status: "ARCHIVED", ChangeNumber: 8}), logger)
	require.NoError(t, err)
	assert.EqualValues(t, 8, cn, "archived flags count")

	cn, err = peekSnapshotFlagCN(mk(), logger)
	require.NoError(t, err)
	assert.EqualValues(t, -1, cn, "no bucket is unreadable")
	assert.False(t, logger.has("warning", ""), "a missing bucket is an empty snapshot, not a warning")

	_, err = peekSnapshotFlagCN(filepath.Join(t.TempDir(), "missing.db"), logger)
	require.Error(t, err)
}

func TestNewBootReportCountsAndSkipped(t *testing.T) {
	cfg := bootTestConfig("")
	db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	splits, rbs, segs := newProxyStorages(db, logging.NewLogger(nil), cfg, false)
	splits.Update([]dtos.SplitDTO{{Name: "a", Status: "ACTIVE", ChangeNumber: 1}}, nil, 1)
	add := set.NewSet()
	add.Add("k")
	require.NoError(t, segs.Update("s1", add, set.NewSet(), 1))
	state := redisstate.BootState{SkippedSegments: []string{"s2"}}

	r := newBootReport(BootDecision{Source: BootSourceRedis, Reason: "x", State: &state}, true, time.Now().Add(-time.Second), splits, rbs, segs)
	assert.GreaterOrEqual(t, r.BootDurationMs, int64(1000), "the duration is measured from the start time")
	assert.Equal(t, redisstate.BootReport{Source: "redis", BootMode: "online", Reason: "x", SkippedSegments: 1, Flags: 1, Segments: 1, BootDurationMs: r.BootDurationMs}, r)
	raw, err := json.Marshal(r)
	require.NoError(t, err)
	var wire map[string]interface{}
	require.NoError(t, json.Unmarshal(raw, &wire))
	assert.Equal(t, "online", wire["bootMode"])

	// Redis delivery counts successful records, including valid records with no active members.
	require.NoError(t, segs.Update("empty", set.NewSet(), set.NewSet(), 1))
	r = newBootReport(BootDecision{Source: BootSourceRedis, Reason: "x", State: &state, Restore: BootRestoreStats{Known: true, Flags: 1, Segments: 2}}, true, time.Now(), splits, rbs, segs)
	assert.Equal(t, 2, r.Segments, "an accepted empty segment is a restored record")

	r = newBootReport(BootDecision{Source: BootSourceSnapshotFile, Reason: "y", State: &state}, true, time.Now(), splits, rbs, segs)
	assert.Equal(t, 0, r.SkippedSegments, "skipped segments are reported for the redis source only")
}

// bootReportGetJSON GETs url on the admin port and decodes the JSON body. It returns the HTTP status too, so the
// health route can be read even when it answers 500 (the body is the same shape either way).
func bootReportGetJSON(t *testing.T, url string) (int, map[string]any) {
	t.Helper()
	resp, err := http.Get(url) //nolint:gosec // local admin port of the test process
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", url, err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode %s: %v\nbody: %s", url, err, raw)
	}
	return resp.StatusCode, body
}

// bootReportWaitAdmin polls the admin observability route until it returns JSON with a bootReport. Until the boot
// finishes the admin port answers plain text ("proxy is starting"), so a bare connection is not enough.
func bootReportWaitAdmin(t *testing.T, base string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if resp, err := http.Get(base + "/admin/observability"); err == nil { //nolint:gosec // local admin port of the test process
			raw, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			var body map[string]any
			if resp.StatusCode == http.StatusOK && json.Unmarshal(raw, &body) == nil && body["bootReport"] != nil {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("admin observability at %s never returned a boot report", base)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// bootReportField returns the bootReport object from a decoded admin body, failing when it is missing.
func bootReportField(t *testing.T, body map[string]any, key string) map[string]any {
	t.Helper()
	obj, ok := body[key].(map[string]any)
	if !ok {
		t.Fatalf("%s: want object with bootReport, got %v", key, body)
	}
	return obj
}

// TestBootReportExposedForEachSource boots through start() and reads the boot report from the admin observability
// and health routes. The success path blocks, so each case runs in a child process.
func TestBootReportExposedForEachSource(t *testing.T) {
	cases := []struct {
		name       string
		seedRedis  bool
		snapshotCN int64 // -1 for no snapshot file
		wantSource string
		wantFlags  float64
	}{
		{name: "redis", seedRedis: true, snapshotCN: -1, wantSource: "redis", wantFlags: 1},
		{name: "snapshotFile", seedRedis: true, snapshotCN: 5, wantSource: "snapshotFile", wantFlags: 1},
		{name: "cold", snapshotCN: -1, wantSource: "cold", wantFlags: 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			startRequireRedis(t)
			if !isolatedStartTest(t) {
				return
			}
			cfg := startTestConfig(t, startHealthyCloudURL(t), startTestPrefix(t))
			if c.seedRedis {
				startSeedRedisFlags(t, cfg)
			}
			if c.snapshotCN >= 0 {
				cfg.Initialization.Snapshot = writeStartSnapshotCN(t, cfg, "", c.snapshotCN)
			}
			logger := &startTestLogger{}
			done := startInBackground(logger, cfg)
			waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)

			base := fmt.Sprintf("http://127.0.0.1:%d", cfg.Admin.Port)
			bootReportWaitAdmin(t, base)

			_, obs := bootReportGetJSON(t, base+"/admin/observability")
			report := bootReportField(t, obs, "bootReport")
			assert.Equal(t, c.wantSource, report["source"], "observability bootReport.source")
			assert.Equal(t, "online", report["bootMode"])
			assert.EqualValues(t, c.wantFlags, report["flags"], "observability bootReport.flags")
			assert.Equal(t, true, report["initialSyncComplete"], "observability bootReport.initialSyncComplete")
			for _, key := range []string{"activeSplits", "activeSegments", "activeFlagSets", "proxyEndpointStats"} {
				assert.Contains(t, obs, key, "existing observability key must stay")
			}
			if c.seedRedis || c.name == "cold" {
				assert.Contains(t, obs, "redisState", "redisState is present when redis is enabled")
			}

			// Every case here runs with Redis state enabled, so both health routes carry the report.
			status, health := bootReportGetJSON(t, base+"/health/application")
			hr := bootReportField(t, health, "redis")
			assert.Equal(t, c.wantSource, hr["source"], "health bootReport.source")
			assert.EqualValues(t, c.wantFlags, hr["flags"], "health bootReport.flags")
			assert.Equal(t, true, hr["initialSyncComplete"], "health bootReport.initialSyncComplete")
			assert.NotEqual(t, 0, status, "health route answered")
			_, depsHealth := bootReportGetJSON(t, base+"/health/dependencies")
			assert.Contains(t, bootReportField(t, depsHealth, "redis"), "source", "dependencies health carries the report")
		})
	}
}

// TestBootReportExposedWithRedisDisabled boots cold with redis disabled. Health shows the report only with Redis state
// enabled, so the health bodies must have no "redis" key. Observability always carries the report.
func TestBootReportExposedWithRedisDisabled(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}
	cfg := startTestConfig(t, startHealthyCloudURL(t), startTestPrefix(t))
	cfg.Storage.Redis.Enabled = false
	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)

	base := fmt.Sprintf("http://127.0.0.1:%d", cfg.Admin.Port)
	bootReportWaitAdmin(t, base)
	_, obs := bootReportGetJSON(t, base+"/admin/observability")
	report := bootReportField(t, obs, "bootReport")
	assert.Equal(t, "cold", report["source"], "boot report source with redis disabled")
	assert.Equal(t, "online", report["bootMode"])
	assert.Equal(t, true, report["initialSyncComplete"])

	for _, path := range []string{"/health/application", "/health/dependencies"} {
		_, health := bootReportGetJSON(t, base+path)
		assert.NotContains(t, health, "redis", "%s must not carry the boot report with redis disabled", path)
	}
}

// TestBootReportInitialSyncCompleteAfterRetry boots from a snapshot while the cloud fails, then succeeds. The boot
// report must say the initial sync is not complete while the first sync keeps failing, and complete after it passes.
func TestBootReportInitialSyncCompleteAfterRetry(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}
	var cloudHealthy atomic.Bool
	var failures atomic.Int32
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !cloudHealthy.Load() {
			failures.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/splitChanges") {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		since := r.URL.Query().Get("since")
		_, _ = fmt.Fprintf(w, `{"splits":[],"since":%s,"till":%s}`, since, since)
	}))
	defer cloud.Close()

	cfg := startTestConfig(t, cloud.URL, startTestPrefix(t))
	cfg.Initialization.Snapshot = writeStartSnapshotCN(t, cfg, "", 5)
	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)

	base := fmt.Sprintf("http://127.0.0.1:%d", cfg.Admin.Port)
	bootReportWaitAdmin(t, base)
	deadline := time.Now().Add(30 * time.Second)
	for failures.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("cloud sync did not fail twice\nlogs:\n%s", logger.dump())
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, obs := bootReportGetJSON(t, base+"/admin/observability")
	report := bootReportField(t, obs, "bootReport")
	assert.Equal(t, false, report["initialSyncComplete"], "initialSyncComplete while the first sync fails")

	cloudHealthy.Store(true)
	waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)
	_, obs = bootReportGetJSON(t, base+"/admin/observability")
	report = bootReportField(t, obs, "bootReport")
	assert.Equal(t, true, report["initialSyncComplete"], "initialSyncComplete after the retry succeeds")
}

// bootPeekBoltFile builds a bolt snapshot file holding flags and returns its bytes.
func bootPeekBoltFile(t *testing.T, flags ...dtos.SplitDTO) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "peek.db")
	db, err := persistent.NewBoltWrapper(path, nil)
	require.NoError(t, err)
	persistent.NewSplitChangesCollection(db, &bootTestLogger{}).Update(flags, nil, 99)
	require.NoError(t, db.Discard())
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	return raw
}

func TestSnapshotPeekChangeNumber(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	payload := bootPeekBoltFile(t, dtos.SplitDTO{Name: "a", Status: "ACTIVE", ChangeNumber: 12})
	logger := &bootTestLogger{}

	p := &snapshotPeek{payload: payload, logger: logger}
	cn, err := p.changeNumber()
	require.NoError(t, err)
	assert.EqualValues(t, 12, cn)
	path := p.path
	require.NotEmpty(t, path)
	_, err = os.Stat(path)
	require.NoError(t, err)
	p.remove()
	_, err = os.Stat(path)
	assert.True(t, os.IsNotExist(err), "remove deletes the temporary copy")
	p.remove()
	assert.Equal(t, 0, logger.count("warning"))

	kept := &snapshotPeek{payload: payload, logger: logger, keep: true}
	_, err = kept.changeNumber()
	require.NoError(t, err)
	keptPath := kept.path
	t.Cleanup(func() { _ = os.Remove(keptPath) })
	kept.remove()
	_, err = os.Stat(keptPath)
	require.NoError(t, err, "a kept copy survives remove")
}

func TestSnapshotPeekWriteFailureIsInitErrorExit4(t *testing.T) {
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	p := &snapshotPeek{payload: []byte("x"), logger: &bootTestLogger{}}

	_, err := p.changeNumber()

	requireBootExitCode(t, err, common.ExitErrorDB)
	p.remove()
}

func TestSnapshotPeekGarbagePayloadIsUnusable(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	logger := &bootTestLogger{}
	p := &snapshotPeek{payload: []byte("not a bolt db"), logger: logger}

	_, err := p.changeNumber()

	require.Error(t, err)
	require.Error(t, p.err)
	assert.True(t, logger.has("warning", "snapshot file is not usable"))
	path := p.path
	p.remove()
	_, statErr := os.Stat(path)
	assert.True(t, os.IsNotExist(statErr), "remove deletes the unusable temporary copy")
}

func TestPeekSnapshotFlagCNUndecodableFlag(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.db")
	db, err := persistent.NewBoltWrapper(path, nil)
	require.NoError(t, err)
	persistent.NewSplitChangesCollection(db, &bootTestLogger{}).Update([]dtos.SplitDTO{{Name: "a", Status: "ACTIVE", ChangeNumber: 5}}, nil, 99)
	require.NoError(t, db.Discard())

	raw, err := bolt.Open(path, 0600, nil)
	require.NoError(t, err)
	require.NoError(t, raw.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("SPLIT_CHANGES_COLLECTION")).Put([]byte("bad"), []byte("garbage"))
	}))
	require.NoError(t, raw.Close())

	logger := &bootTestLogger{}
	cn, err := peekSnapshotFlagCN(path, logger)
	require.NoError(t, err)
	assert.EqualValues(t, -1, cn, "one undecodable flag compares as -1")
	assert.True(t, logger.has("warning", "could not be decoded"))
}

func TestNewBootReportMissingSnapshotIsCold(t *testing.T) {
	cfg := bootTestConfig("")
	db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	splits, rbs, segs := newProxyStorages(db, logging.NewLogger(nil), cfg, false)
	start := time.Now()

	missing := newBootReport(BootDecision{Source: BootSourceSnapshotFile, Reason: "x"}, false, start, splits, rbs, segs)
	assert.Equal(t, "cold", missing.Source, "a snapshot that restored nothing is a cold boot")

	restored := newBootReport(BootDecision{Source: BootSourceSnapshotFile, Reason: "x"}, true, start, splits, rbs, segs)
	assert.Equal(t, "snapshotFile", restored.Source)

	redis := newBootReport(BootDecision{Source: BootSourceRedis, Reason: "x"}, false, start, splits, rbs, segs)
	assert.Equal(t, "redis", redis.Source, "the flag does not affect the redis source")
}

func TestBootSummaryCorruptOrForeignWithSnapshotLogsOneWarning(t *testing.T) {
	cfg := bootTestConfig("/tmp/snapshot.json")
	keys := bootTestKeys(t, cfg)
	cases := map[string]*bootFakeClient{
		"corrupt": {keys: keys, meta: bootCorruptMeta(cfg, keys)},
		"foreign": {keys: keys, meta: bootForeignMeta(cfg, keys)},
	}
	for name, client := range cases {
		t.Run(name, func(t *testing.T) {
			f, _ := snapCN(1, nil)
			logger := &bootTestLogger{}

			d, err := bootFreshest(t, client, f, logger)
			require.NoError(t, err)
			logBootSummary(logger, cfg, d.Summary())

			assert.Equal(t, 1, logger.count("warning"), "only the decision warning, the summary is Info for a snapshot boot")
		})
	}
}

// A configured snapshot file that restored nothing is reported as cold; the summary must still not warn a second time
// for a redis problem the decision already warned about, but a cold boot with no snapshot configured still warns.
func TestLogBootSummaryColdWithConfiguredSnapshotStaysInfo(t *testing.T) {
	for _, reason := range []string{"corrupt redis state", "foreign redis state", "absent redis state", "redis unreachable at boot", redisstate.ReasonUnsupportedSchema} {
		logger := &bootTestLogger{}
		logBootSummary(logger, bootTestConfig("/tmp/snapshot.json"), BootSummary{Source: BootSourceCold, Reason: reason})
		assert.Equal(t, 0, logger.count("warning"), reason)

		logger = &bootTestLogger{}
		logBootSummary(logger, bootTestConfig(""), BootSummary{Source: BootSourceCold, Reason: reason})
		wantWarnings := 1
		if reason == redisstate.ReasonUnsupportedSchema {
			wantWarnings = 0
		}
		assert.Equal(t, wantWarnings, logger.count("warning"), "no snapshot configured: "+reason)
	}
}

type bootFinalMetaClient struct {
	*bootPopulatedClient
	meta         string
	reads        int
	secondSchema string
	secondErr    error
}

func (c *bootFinalMetaClient) HGetAll(ctx context.Context, key string) (map[string]string, error) {
	out, err := c.bootPopulatedClient.HGetAll(ctx, key)
	if key == c.meta && err == nil {
		c.reads++
		if c.reads > 1 {
			if c.secondErr != nil {
				return nil, c.secondErr
			}
			if c.secondSchema != "" {
				out[redisstate.SchemaField] = c.secondSchema
			}
		}
	}
	return out, err
}

func TestBootRefusesSchemaChangedDuringRestore(t *testing.T) {
	cfg := bootTestConfig("")
	keys := bootTestKeys(t, cfg)
	client := &bootFinalMetaClient{
		bootPopulatedClient: bootPopulatedRedis(t, cfg, 0),
		meta:                keys.Meta(),
		secondSchema:        "2",
	}
	client.hashes[keys.Meta()][redisstate.SchemaField] = redisstate.SchemaVersion
	sink := &bootRecordingSink{}

	decision, err := resolveRedisBootInto(cfg, &bootTestLogger{}, func(*pconf.Main) (bootReadClient, error) {
		return client, nil
	}, sink)
	require.NoError(t, err)
	assert.Equal(t, 2, client.reads)
	assert.Equal(t, BootSourceCold, decision.Source)
	assert.Equal(t, redisstate.ReasonUnsupportedSchema, decision.Reason)
	require.NotNil(t, decision.State)
	assert.Equal(t, redisstate.BootForeign, decision.State.Status)
	assert.Equal(t, int64(-1), decision.State.FlagCursor)
	assert.Equal(t, int64(-1), decision.State.RuleBasedSegmentCursor)
	assert.False(t, decision.Restore.Known)
	assert.Zero(t, decision.Restore.Flags+decision.Restore.RuleBasedSegments+decision.Restore.Segments)
	assert.Equal(t, 1, client.closes)
}

func TestBootDiscardsCandidateWhenFinalMetaReadFails(t *testing.T) {
	cfg := bootTestConfig("")
	keys := bootTestKeys(t, cfg)
	client := &bootFinalMetaClient{
		bootPopulatedClient: bootPopulatedRedis(t, cfg, 0),
		meta:                keys.Meta(),
		secondErr:           errors.New("final metadata sentinel"),
	}
	sink := &bootRecordingSink{}

	decision, err := resolveRedisBootInto(cfg, &bootTestLogger{}, func(*pconf.Main) (bootReadClient, error) {
		return client, nil
	}, sink)
	require.NoError(t, err)
	assert.Equal(t, 2, client.reads)
	assert.Equal(t, BootSourceCold, decision.Source)
	assert.Equal(t, "redis unreachable at boot", decision.Reason)
	require.NotNil(t, decision.State)
	assert.Equal(t, redisstate.BootUnreachable, decision.State.Status)
	assert.Equal(t, int64(-1), decision.State.FlagCursor)
	assert.Equal(t, int64(-1), decision.State.RuleBasedSegmentCursor)
	assert.False(t, decision.Restore.Known)
	assert.Zero(t, decision.Restore.Flags+decision.Restore.RuleBasedSegments+decision.Restore.Segments)
	assert.Equal(t, 1, client.closes)
}

// A warm restore from redis warns about the large segments its flags reference, without the offline wording.
func TestOnlineWarmRestoreWarnsAboutLargeSegments(t *testing.T) {
	db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	splits := storage.NewProxySplitStorage(db, logging.NewLogger(nil), commonsflagsets.NewFlagSetFilter(nil), false)
	flag := startTestFlag("largeFlag", 3)
	flag.Conditions = []dtos.ConditionDTO{{MatcherGroup: dtos.MatcherGroupDTO{Combiner: "AND", Matchers: []dtos.MatcherDTO{{
		MatcherType:             "IN_LARGE_SEGMENT",
		UserDefinedLargeSegment: &dtos.UserDefinedLargeSegmentMatcherDataDTO{LargeSegmentName: "ls_a"},
	}}}}}
	splits.Update([]dtos.SplitDTO{flag}, nil, 3)

	rbs := storage.NewProxyRuleBasedSegmentsStorage(db, logging.NewLogger(nil), false)

	logger := &mockLogger{}
	warnWarmRestoreLargeSegments(logger, BootDecision{Source: BootSourceRedis}, splits, rbs)
	require.Len(t, logger.warnings, 1)
	msg := logger.warnings[0]
	assert.Contains(t, msg, "ls_a")
	assert.Contains(t, msg, "the redis state")
	assert.Contains(t, msg, "default treatment until the large-segment sync fetches them")
	assert.NotContains(t, msg, "snapshot")
	assert.NotContains(t, msg, "offline")

	cold := &mockLogger{}
	warnWarmRestoreLargeSegments(cold, BootDecision{Source: BootSourceCold}, splits, rbs)
	assert.Empty(t, cold.warnings, "no warning when the boot did not restore from redis")

	require.NoError(t, rbs.Update([]dtos.RuleBasedSegmentDTO{{Name: "rb", Status: "ACTIVE", ChangeNumber: 3, Conditions: []dtos.RuleBasedConditionDTO{
		{MatcherGroup: dtos.MatcherGroupDTO{Combiner: "AND", Matchers: []dtos.MatcherDTO{
			{MatcherType: "IN_LARGE_SEGMENT", UserDefinedLargeSegment: &dtos.UserDefinedLargeSegmentMatcherDataDTO{LargeSegmentName: "ls_a"}},
			{MatcherType: "IN_LARGE_SEGMENT", UserDefinedLargeSegment: &dtos.UserDefinedLargeSegmentMatcherDataDTO{LargeSegmentName: "ls_rb"}},
		}}},
	}}}, nil, 3))
	both := &mockLogger{}
	warnWarmRestoreLargeSegments(both, BootDecision{Source: BootSourceRedis}, splits, rbs)
	require.Len(t, both.warnings, 2)
	assert.Contains(t, both.warnings[1], "[ls_rb]", "only the names no feature flag references")
}
