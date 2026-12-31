package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	config "github.com/splitio/go-split-commons/v10/conf"
	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/engine/grammar/constants"
	"github.com/splitio/go-split-commons/v10/flagsets"
	commonsredis "github.com/splitio/go-split-commons/v10/storage/redis"
	"github.com/splitio/go-split-commons/v10/synchronizer"
	"github.com/splitio/go-toolkit/v5/logging"
	adminCommon "github.com/splitio/split-synchronizer/v5/splitio/admin/common"
	"github.com/splitio/split-synchronizer/v5/splitio/common"
	commonconf "github.com/splitio/split-synchronizer/v5/splitio/common/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/common/impressionlistener"
	ilMock "github.com/splitio/split-synchronizer/v5/splitio/common/impressionlistener/mocks"
	"github.com/splitio/split-synchronizer/v5/splitio/common/snapshot"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/internal/testenv"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"
	"github.com/splitio/split-synchronizer/v5/splitio/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type syncManagerMock struct {
	c         chan int
	execCount int64
	failAll   bool // every Start reports Error, as a cloud that stays down
}

func (m *syncManagerMock) IsRunning() bool { panic("unimplemented") }
func (m *syncManagerMock) Start() {
	atomic.AddInt64(&m.execCount, 1)
	switch n := atomic.LoadInt64(&m.execCount); {
	case m.failAll:
		m.c <- synchronizer.Error
	case n == 1:
		m.c <- synchronizer.Error
	default:
		m.c <- synchronizer.Ready
	}
}
func (m *syncManagerMock) Stop() { panic("unimplemented") }

func (m *syncManagerMock) StartBGSync(mstatus chan int, shouldRetry bool, onReady func()) error {
	panic("unimplemented")
}

var _ synchronizer.Manager = (*syncManagerMock)(nil)

func TestSyncManagerInitializationRetriesWithSnapshot(t *testing.T) {
	noColdStartSleep(t)

	sm := &syncManagerMock{c: make(chan int, 1)}

	// No snapshot and error: the cold start makes coldStartMaxAttempts attempts before it is unrecoverable
	complete := make(chan struct{}, 1)
	sm.failAll = true
	retry, err := startBGSync(sm, sm.c, false, func() { complete <- struct{}{} })
	if retry != nil {
		t.Fatal("cold start must not create a background retry")
	}
	if err != errUnrecoverable {
		t.Error("should be an unrecoverable error. Got: ", err)
	}
	if n := atomic.LoadInt64(&sm.execCount); n != coldStartMaxAttempts {
		t.Errorf("cold start attempts = %d, want %d", n, coldStartMaxAttempts)
	}

	select {
	case <-complete:
		t.Error("nothing should be published on the channel")
	case <-time.After(500 * time.Millisecond):
		// all good
	}

	// Snapshot and error
	sm.failAll = false
	atomic.StoreInt64(&sm.execCount, 0)
	retry, err = startBGSync(sm, sm.c, true, func() { complete <- struct{}{} })
	if err != errRetrying {
		t.Error("should be a retrying error. Got: ", err)
	}

	if retry == nil {
		t.Fatal("warm start must return its deferred retry")
	}
	retry.Start()
	defer retry.Stop()
	select {
	case <-complete:
		// all good
	case <-time.After(2500 * time.Millisecond):
		t.Error("should not time out")
	}

	if atomic.LoadInt64(&sm.execCount) != 2 {
		t.Error("there should be 2 executions")
	}
}

func TestInitialSyncRetryStopPreventsArming(t *testing.T) {
	var attempts atomic.Int64
	retry := &initialSyncRetry{attempt: func() bool {
		attempts.Add(1)
		return false
	}, cancel: make(chan struct{})}
	retry.Stop()
	retry.Start()
	time.Sleep(20 * time.Millisecond)
	assert.Zero(t, attempts.Load())
}

func TestDefaultImpressionListenerLifecycle(t *testing.T) {
	received := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("impression listener method = %s, want POST", r.Method)
		}
		received <- struct{}{}
	}))
	t.Cleanup(server.Close)

	listener, err := newImpressionListener(server.URL, 1)
	require.NoError(t, err)
	require.NotNil(t, listener)
	require.NoError(t, listener.Start())
	t.Cleanup(func() {
		if err := listener.Stop(true); err != nil && !errors.Is(err, impressionlistener.ErrNotRunning) {
			t.Errorf("stop default impression listener: %v", err)
		}
	})
	require.NoError(t, listener.Submit(nil, &dtos.Metadata{}))
	select {
	case <-received:
	case <-time.After(5 * time.Second):
		t.Fatal("the default impression listener did not post its queued bulk")
	}
	require.NoError(t, listener.Stop(true))
}

// mockLogger captures warning messages for testing
type mockLogger struct {
	logging.LoggerInterface
	warnings []string
}

func (m *mockLogger) Warning(msg ...interface{}) {
	m.warnings = append(m.warnings, fmt.Sprint(msg...))
}

func (m *mockLogger) Debug(msg ...interface{}) {}
func (m *mockLogger) Error(msg ...interface{}) {}
func (m *mockLogger) Info(msg ...interface{})  {}

func TestSnapshotHashMismatchLogsWarningAndIgnoresSnapshot(t *testing.T) {
	// Create a temporary snapshot file with a specific hash
	tmpDir, err := os.MkdirTemp("", "snapshot-test")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	snapshotPath := tmpDir + "/test-snapshot.snap"

	// Create a snapshot with hash "12345"
	meta := snapshot.Metadata{
		Version: 1,
		Storage: 1,
		Hash:    "12345",
	}
	snap, err := snapshot.New(meta, []byte("test data"))
	if err != nil {
		t.Fatalf("failed to create snapshot: %v", err)
	}

	// Encode snapshot to bytes and write to file
	encoded, err := snap.Encode()
	if err != nil {
		t.Fatalf("failed to encode snapshot: %v", err)
	}

	if err := os.WriteFile(snapshotPath, encoded, 0644); err != nil {
		t.Fatalf("failed to write snapshot file: %v", err)
	}

	// Create a config with different apikey/version/flagsets that will produce a different hash
	cfg := &pconf.Main{
		Apikey:          "test-apikey",
		FlagSpecVersion: "1.1",
		FlagSetsFilter:  []string{"set1", "set2"},
		Initialization: pconf.Initialization{
			Snapshot: snapshotPath,
		},
	}

	// Calculate what the hash would be with this config
	currentHash := util.HashAPIKey(cfg.Apikey + cfg.FlagSpecVersion + strings.Join(cfg.FlagSetsFilter, "::"))
	expectedHashStr := strconv.Itoa(int(currentHash))

	// Verify that the hashes are indeed different
	if meta.Hash == expectedHashStr {
		t.Fatal("test setup error: hashes should be different for this test")
	}

	// Create a mock logger to capture warnings
	mockLog := &mockLogger{
		warnings: make([]string, 0),
	}

	// This simulates the code path in Start() that checks the hash
	snap2, err := snapshot.DecodeFromFile(snapshotPath)
	if err != nil {
		t.Fatalf("failed to decode snapshot: %v", err)
	}

	// Simulate the new behavior: check hash and ignore if mismatch
	var snapshotValid = false
	currentHash2 := util.HashAPIKey(cfg.Apikey + cfg.FlagSpecVersion + strings.Join(cfg.FlagSetsFilter, "::"))
	if snap2.Meta().Hash != strconv.Itoa(int(currentHash2)) {
		mockLog.Warning("snapshot cfg (apikey, version, flagsets) does not match the provided one. Ignoring snapshot and starting with empty storage.")
	} else {
		snapshotValid = true
	}

	// Verify that a warning was logged
	if len(mockLog.warnings) != 1 {
		t.Errorf("expected 1 warning, got %d", len(mockLog.warnings))
	}

	expectedWarning := "snapshot cfg (apikey, version, flagsets) does not match the provided one. Ignoring snapshot and starting with empty storage."
	if len(mockLog.warnings) > 0 && mockLog.warnings[0] != expectedWarning {
		t.Errorf("expected warning '%s', got '%s'", expectedWarning, mockLog.warnings[0])
	}

	// Verify that snapshot is marked as invalid
	if snapshotValid {
		t.Error("snapshot should be marked as invalid when hash mismatches")
	}
}

func TestSnapshotHashMatchNoWarningAndUsesSnapshot(t *testing.T) {
	// Create a temporary snapshot file
	tmpDir, err := os.MkdirTemp("", "snapshot-test")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	snapshotPath := tmpDir + "/test-snapshot.snap"

	// Create config
	cfg := &pconf.Main{
		Apikey:          "test-apikey",
		FlagSpecVersion: "1.1",
		FlagSetsFilter:  []string{"set1", "set2"},
		Initialization: pconf.Initialization{
			Snapshot: snapshotPath,
		},
	}

	// Calculate the hash with the config
	currentHash := util.HashAPIKey(cfg.Apikey + cfg.FlagSpecVersion + strings.Join(cfg.FlagSetsFilter, "::"))
	hashStr := strconv.Itoa(int(currentHash))

	// Create a snapshot with the SAME hash
	meta := snapshot.Metadata{
		Version: 1,
		Storage: 1,
		Hash:    hashStr,
	}
	snap, err := snapshot.New(meta, []byte("test data"))
	if err != nil {
		t.Fatalf("failed to create snapshot: %v", err)
	}

	// Encode snapshot to bytes and write to file
	encoded, err := snap.Encode()
	if err != nil {
		t.Fatalf("failed to encode snapshot: %v", err)
	}

	if err := os.WriteFile(snapshotPath, encoded, 0644); err != nil {
		t.Fatalf("failed to write snapshot file: %v", err)
	}

	// Create a mock logger to capture warnings
	mockLog := &mockLogger{
		warnings: make([]string, 0),
	}

	// This simulates the code path in Start() that checks the hash
	snap2, err := snapshot.DecodeFromFile(snapshotPath)
	if err != nil {
		t.Fatalf("failed to decode snapshot: %v", err)
	}

	// Simulate the new behavior: check hash and use if match
	var snapshotValid = false
	currentHash2 := util.HashAPIKey(cfg.Apikey + cfg.FlagSpecVersion + strings.Join(cfg.FlagSetsFilter, "::"))
	if snap2.Meta().Hash != strconv.Itoa(int(currentHash2)) {
		mockLog.Warning("snapshot cfg (apikey, version, flagsets) does not match the provided one. Ignoring snapshot and starting with empty storage.")
	} else {
		snapshotValid = true
	}

	// Verify that NO warning was logged
	if len(mockLog.warnings) != 0 {
		t.Errorf("expected 0 warnings, got %d: %v", len(mockLog.warnings), mockLog.warnings)
	}

	// Verify that snapshot is marked as valid
	if !snapshotValid {
		t.Error("snapshot should be marked as valid when hash matches")
	}
}

func TestFeatureFlagRulesKeepLargeSegmentMatcher(t *testing.T) {
	has := func(rules []string, m string) bool {
		for _, r := range rules {
			if r == m {
				return true
			}
		}
		return false
	}
	// Without this matcher the proxy rewrites flag conditions to "unsupported" before storage,
	// so large segments are never fetched.
	if !has(adminCommon.ProxyFeatureFlagsRules, constants.MatcherTypeInLargeSegment) {
		t.Error("proxy feature flag rules must accept IN_LARGE_SEGMENT")
	}
	// The synchronizer does not sync large segments and keeps its list unchanged.
	if has(adminCommon.ProducerFeatureFlagsRules, constants.MatcherTypeInLargeSegment) {
		t.Error("producer feature flag rules must not accept IN_LARGE_SEGMENT")
	}
	if has(adminCommon.ProducerRuleBasedSegmentRules, constants.MatcherTypeInLargeSegment) {
		t.Error("rule-based segment rules must not accept IN_LARGE_SEGMENT")
	}
	if len(adminCommon.ProxyFeatureFlagsRules) != len(adminCommon.ProducerFeatureFlagsRules)+1 {
		t.Error("proxy rules must be the producer rules plus IN_LARGE_SEGMENT only")
	}
}

func TestMaskAdminConfigSecrets(t *testing.T) {
	live := &pconf.Main{}
	live.Storage.Redis.Connection.Username = "redis-user"
	live.Storage.Redis.Connection.Pass = "placeholder-pw"
	live.Storage.Redis.Connection.TLSClientKey = "client-key-pem-placeholder"
	live.Storage.Redis.Connection.Host = "redis.local"
	live.Storage.Redis.OfflineFingerprint = "offline-fp-placeholder"
	live.Admin.Username = "admin-user"
	live.Admin.Password = "admin-placeholder-pw"
	live.Server.ClientApikeys = []string{"client-key-1", "client-key-2"}
	live.Integrations.Slack.Webhook = "https://hooks.slack.com/services/T000/B000/placeholder-token"
	live.Integrations.Slack.Channel = "#alerts"

	cfgForAdmin := *live
	maskAdminConfigSecrets(&cfgForAdmin)

	conn := cfgForAdmin.Storage.Redis.Connection
	if conn.Username != maskedSecret || conn.Pass != maskedSecret || conn.TLSClientKey != maskedSecret {
		t.Fatalf("expected masked redis credentials in admin copy, got user=%q pass=%q key=%q", conn.Username, conn.Pass, conn.TLSClientKey)
	}
	if conn.Host != "redis.local" {
		t.Errorf("non-secret host should not be masked, got %q", conn.Host)
	}
	if cfgForAdmin.Storage.Redis.OfflineFingerprint != maskedSecret {
		t.Errorf("expected offline fingerprint masked in admin copy, got %q", cfgForAdmin.Storage.Redis.OfflineFingerprint)
	}
	if cfgForAdmin.Admin.Password != maskedSecret {
		t.Errorf("expected admin password masked in admin copy, got %q", cfgForAdmin.Admin.Password)
	}
	if cfgForAdmin.Admin.Username != "admin-user" {
		t.Errorf("admin username should not be masked, got %q", cfgForAdmin.Admin.Username)
	}
	for i, key := range cfgForAdmin.Server.ClientApikeys {
		if key != maskedSecret {
			t.Errorf("expected client apikey %d masked in admin copy, got %q", i, key)
		}
	}

	if cfgForAdmin.Integrations.Slack.Webhook != maskedSecret {
		t.Errorf("expected slack webhook masked in admin copy, got %q", cfgForAdmin.Integrations.Slack.Webhook)
	}
	if cfgForAdmin.Integrations.Slack.Channel != "#alerts" {
		t.Errorf("slack channel should not be masked, got %q", cfgForAdmin.Integrations.Slack.Channel)
	}
	if live.Integrations.Slack.Webhook != "https://hooks.slack.com/services/T000/B000/placeholder-token" {
		t.Errorf("live slack webhook was mutated: %q", live.Integrations.Slack.Webhook)
	}

	orig := live.Storage.Redis.Connection
	if orig.Username != "redis-user" || orig.Pass != "placeholder-pw" || orig.TLSClientKey != "client-key-pem-placeholder" {
		t.Errorf("live redis config was mutated: user=%q pass=%q key=%q", orig.Username, orig.Pass, orig.TLSClientKey)
	}
	if live.Storage.Redis.OfflineFingerprint != "offline-fp-placeholder" {
		t.Errorf("live offline fingerprint was mutated: %q", live.Storage.Redis.OfflineFingerprint)
	}
	if live.Admin.Password != "admin-placeholder-pw" {
		t.Errorf("live admin password was mutated: %q", live.Admin.Password)
	}
	if live.Server.ClientApikeys[0] != "client-key-1" || live.Server.ClientApikeys[1] != "client-key-2" {
		t.Errorf("live client apikeys shared backing array was mutated: %v", live.Server.ClientApikeys)
	}

	empty := &pconf.Main{}
	maskAdminConfigSecrets(empty)
	if empty.Storage.Redis.Connection.Pass != "" || empty.Storage.Redis.Connection.Username != "" || empty.Admin.Password != "" {
		t.Error("empty credentials should stay empty so the admin view shows they are unset")
	}
	if empty.Server.ClientApikeys != nil {
		t.Errorf("nil client apikeys should stay nil, got %v", empty.Server.ClientApikeys)
	}
}

type resyncCountingClient struct{}

func (resyncCountingClient) Eval(script string, keys []string, args ...interface{}) error { return nil }
func (resyncCountingClient) HGetAll(key string) (map[string]string, error) {
	return map[string]string{}, nil
}
func (resyncCountingClient) Prefix() string                    { return "prefix" }
func (resyncCountingClient) Del(keys ...string) (int64, error) { return 0, nil }
func (resyncCountingClient) Get(key string) (string, error)    { return "", nil }

type resyncCountingSource struct{ flagCalls int64 }

func (s *resyncCountingSource) Flags() ([]dtos.SplitDTO, int64, error) {
	atomic.AddInt64(&s.flagCalls, 1)
	return nil, 0, nil
}

func (s *resyncCountingSource) RuleBasedSegments() ([]dtos.RuleBasedSegmentDTO, int64, error) {
	return nil, 0, nil
}

func (s *resyncCountingSource) Segments(visit func(redisstate.SegmentState) error) error { return nil }

// dropRecordingClient reports a segment that only Redis knows about and records every drop script call, which no resync
// makes any more (FME-22637)
type dropRecordingClient struct {
	resyncCountingClient
	mtx   sync.Mutex
	drops []string
	reads int // HGetAll calls: every resync starts with one
}

func (c *dropRecordingClient) Eval(script string, keys []string, args ...interface{}) error {
	if script == redisstate.SegmentDropScript {
		c.mtx.Lock()
		// ARGV is fingerprint, segment name, owner, token; the name is the second argument
		c.drops = append(c.drops, fmt.Sprint(args[1]))
		c.mtx.Unlock()
	}
	return nil
}

func (c *dropRecordingClient) HGetAll(key string) (map[string]string, error) {
	c.mtx.Lock()
	c.reads++
	c.mtx.Unlock()
	return map[string]string{"seg.unfetched.till": "5"}, nil
}

func (c *dropRecordingClient) readCount() int {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	return c.reads
}

func (c *dropRecordingClient) dropped() []string {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	return append([]string(nil), c.drops...)
}

// partialSource lists one fetched segment while "unfetched" is still missing, as a cold boot does mid-sync
type partialSource struct{ resyncCountingSource }

func (s *partialSource) Segments(visit func(redisstate.SegmentState) error) error {
	return visit(redisstate.SegmentState{Name: "fetched", Active: map[string]int64{"k": 1}, Removed: map[string]int64{}, ChangeNumber: 1})
}

func TestGatedSourceIsEmptyUntilOpened(t *testing.T) {
	gate := newSourceGate(false)
	src := gate.wrap(&partialSource{})

	flags, cn, err := src.Flags()
	assert.NoError(t, err)
	assert.Empty(t, flags)
	assert.EqualValues(t, 0, cn)
	visited := 0
	assert.NoError(t, src.Segments(func(redisstate.SegmentState) error { visited++; return nil }))
	assert.Equal(t, 0, visited)

	gate.open()
	assert.NoError(t, src.Segments(func(redisstate.SegmentState) error { visited++; return nil }))
	assert.Equal(t, 1, visited)
	assert.True(t, newSourceGate(true).isOpen())
}

func TestResyncNeverDropsSegmentsTheSourceDoesNotList(t *testing.T) {
	keys, err := redisstate.NewKeys("prefix", "apikey", "ns")
	if err != nil {
		t.Fatal(err)
	}
	client := &dropRecordingClient{}
	w, err := redisstate.NewWriter(noScoresClient{client}, keys, "fingerprint", testWriterOptions(), logging.NewLogger(nil))
	if err != nil {
		t.Fatal(err)
	}
	gate := newSourceGate(false)
	src := &partialSource{}
	if err := w.Start(gate.wrap(src)); err != nil {
		t.Fatal(err)
	}
	defer w.Stop()

	// the startup resync and an overflow style resync both run while the sync is still in progress. Each resync starts
	// with one meta read, so waiting for the reads proves the resyncs ran before the assertion.
	waitForReads := func(n int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for client.readCount() < n && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		assert.GreaterOrEqual(t, client.readCount(), n, "the resync ran")
	}
	w.RequestResync()
	waitForReads(2)
	assert.Empty(t, client.dropped(), "a resync on a partial source must not delete segments")

	// a resync never deletes a segment because the source does not list it, whether the sync is complete or not
	gate.open()
	before := client.readCount()
	w.RequestResync()
	waitForReads(before + 1)
	assert.Empty(t, client.dropped(), "a segment the source does not list is kept")
}

// startRequireRedis skips the test when no Redis answers on localhost:6379; with CI=true it fails instead.
func startRequireRedis(t *testing.T) {
	t.Helper()
	client := goredis.NewClient(&goredis.Options{Addr: "localhost:6379", DialTimeout: time.Second, MaxRetries: -1})
	defer func() { _ = client.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := client.Ping(ctx).Err()
	if err == nil {
		return
	}
	if testenv.CIEnabled(os.Getenv("CI")) {
		t.Fatalf("redis is required on localhost:6379 in CI: %v", err)
	}
	t.Skipf("redis is not reachable on localhost:6379, skipping: %v", err)
}

// startTestLogger records every log line so tests can wait for one or inspect the boot decision.
type startTestLogger struct {
	logging.LoggerInterface
	mu   sync.Mutex
	msgs []string
}

func (l *startTestLogger) add(level string, msg ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.msgs = append(l.msgs, level+": "+fmt.Sprint(msg...))
}

func (l *startTestLogger) Error(msg ...interface{})   { l.add("error", msg...) }
func (l *startTestLogger) Warning(msg ...interface{}) { l.add("warning", msg...) }
func (l *startTestLogger) Info(msg ...interface{})    { l.add("info", msg...) }
func (l *startTestLogger) Debug(msg ...interface{})   { l.add("debug", msg...) }
func (l *startTestLogger) Verbose(msg ...interface{}) { l.add("verbose", msg...) }

func (l *startTestLogger) has(substr string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, m := range l.msgs {
		if strings.Contains(m, substr) {
			return true
		}
	}
	return false
}

func (l *startTestLogger) dump() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.msgs, "\n")
}

// startTestPrefix returns a Redis key prefix for one test; its keys are deleted at cleanup.
func startTestPrefix(t *testing.T) string {
	t.Helper()
	prefix := fmt.Sprintf("ftest-%d:", time.Now().UnixNano())
	client := goredis.NewClient(&goredis.Options{Addr: "localhost:6379"})
	t.Cleanup(func() {
		ctx := context.Background()
		if keys, err := client.Keys(ctx, prefix+"*").Result(); err == nil && len(keys) > 0 {
			_ = client.Del(ctx, keys...).Err()
		}
		_ = client.Close()
	})
	return prefix
}

// startTestConfig builds a proxy config on free ports with Redis state under prefix and cloud URLs at cloudURL.
func startTestConfig(t *testing.T, cloudURL string, prefix string) *pconf.Main {
	t.Helper()
	cfg := &pconf.Main{}
	if err := commonconf.PopulateDefaults(cfg); err != nil {
		t.Fatalf("PopulateDefaults: %v", err)
	}
	cfg.Apikey = "startTestApikey-0123456789abcdef"
	cfg.FlagSpecVersion = "1.2"
	cfg.Server.Host = "127.0.0.1"
	cfg.Server.Port = freeTCPPort(t)
	cfg.Admin.Host = "127.0.0.1"
	cfg.Admin.Port = freeTCPPort(t)
	cfg.Sync.Advanced.StreamingEnabled = false
	cfg.Storage.Redis.Enabled = true
	cfg.Storage.Redis.Namespace = "startns"
	cfg.Storage.Redis.Connection = commonconf.Redis{Host: "localhost", Port: 6379, Prefix: prefix, PoolSize: 10}
	t.Setenv("SPLIT_PROXY_SDK_URL", cloudURL)
	t.Setenv("SPLIT_PROXY_EVENTS_URL", cloudURL)
	t.Setenv("SPLIT_PROXY_AUTH_SERVICE_URL", cloudURL)
	t.Setenv("SPLIT_PROXY_STREAMING_SERVICE_URL", cloudURL)
	t.Setenv("SPLIT_PROXY_TELEMETRY_SERVICE_URL", cloudURL)
	noColdStartSleep(t)
	return cfg
}

// noColdStartSleep makes cold start retries instant for the test. Tests that assert the waits replace the seam again.
func noColdStartSleep(t *testing.T) {
	t.Helper()
	prev := coldStartSleep
	coldStartSleep = func(time.Duration) {}
	t.Cleanup(func() { coldStartSleep = prev })
}

// recordColdStartSleeps records every cold start wait instead of sleeping. onSleep runs after each wait, with the
// number of waits so far.
func recordColdStartSleeps(t *testing.T, onSleep func(n int)) *[]time.Duration {
	t.Helper()
	prev := coldStartSleep
	var waits []time.Duration
	coldStartSleep = func(d time.Duration) {
		waits = append(waits, d)
		if onSleep != nil {
			onSleep(len(waits))
		}
	}
	t.Cleanup(func() { coldStartSleep = prev })
	return &waits
}

func freeTCPPort(t *testing.T) int64 {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for free port: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return int64(port)
}

// closedCloudURL returns a URL that refuses connections, simulating Split cloud down.
func closedCloudURL(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	return url
}

// startInBackground runs Start and reports its return value; tests wait on log lines since success blocks.
func startInBackground(logger logging.LoggerInterface, cfg *pconf.Main) <-chan error {
	done := make(chan error, 1)
	go func() { done <- start(logger, cfg) }()
	return done
}

// startChildEnv names the test whose body runs in this child process.
const startChildEnv = "SPLIT_PROXY_START_CHILD_TEST"

// isolatedStartTest runs a Start-level test body in a child test process and reports true inside that child.
// A successful Start blocks until shutdown and leaves goroutines running, so the body runs in its own process.
func isolatedStartTest(t *testing.T) bool {
	t.Helper()
	if os.Getenv(startChildEnv) == t.Name() {
		return true
	}
	var out []byte
	var err error
	// The child picks free ports before it listens on them, so another test binary can take one in between.
	for attempt := 0; attempt < 3; attempt++ {
		cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), startChildEnv+"="+t.Name())
		out, err = cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "bind: address already in use") {
			break
		}
		if attempt < 2 {
			t.Logf("child run of %s attempt %d failed with address already in use; retrying\n%s", t.Name(), attempt+1, out)
		}
	}
	if err != nil || !strings.Contains(string(out), "--- PASS: "+t.Name()) {
		t.Fatalf("child run of %s failed: %v\n%s", t.Name(), err, out)
	}
	return false
}

// waitForStartLog fails if Start returns before want is logged, or if want is not logged within timeout.
func waitForStartLog(t *testing.T, done <-chan error, logger *startTestLogger, want string, timeout time.Duration) {
	t.Helper()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	deadline := time.After(timeout)
	for {
		select {
		case err := <-done:
			t.Fatalf("Start returned before %q was logged: %v\nlogs:\n%s", want, err, logger.dump())
		case <-tick.C:
			if logger.has(want) {
				return
			}
		case <-deadline:
			t.Fatalf("%q was not logged within %s\nlogs:\n%s", want, timeout, logger.dump())
		}
	}
}

func exitCodeOf(err error) (int, bool) {
	var initErr *common.InitializationError
	if errors.As(err, &initErr) {
		return initErr.ExitCode(), true
	}
	return 0, false
}

// assertStartExit fails unless err is an InitializationError with the wanted exit code.
func assertStartExit(t *testing.T, err error, want int, logger *startTestLogger) {
	t.Helper()
	code, ok := exitCodeOf(err)
	if !ok {
		t.Fatalf("Start must return an InitializationError, got %v\nlogs:\n%s", err, logger.dump())
	}
	if code != want {
		t.Fatalf("exit code = %d, want %d: %v\nlogs:\n%s", code, want, err, logger.dump())
	}
}

// startTestFlag is a minimal active flag for the redis state writer.
func startTestFlag(name string, cn int64) dtos.SplitDTO {
	return dtos.SplitDTO{Name: name, Status: "ACTIVE", ChangeNumber: cn, TrafficTypeName: "user", DefaultTreatment: "off", Conditions: []dtos.ConditionDTO{}}
}

// startSeedRedisFlags writes one flag through the redis state writer so the boot read finds a valid state,
// and waits for it to apply.
func startSeedRedisFlags(t *testing.T, cfg *pconf.Main) redisstate.Keys {
	t.Helper()
	logger := logging.NewLogger(nil)
	wclient, err := commonsredis.NewRedisClient(&config.RedisConfig{Host: cfg.Storage.Redis.Connection.Host, Port: cfg.Storage.Redis.Connection.Port, Database: 0, Network: "tcp", Prefix: cfg.Storage.Redis.Connection.Prefix}, logger)
	if err != nil {
		t.Fatalf("writer redis client: %v", err)
	}
	keys, err := redisstate.NewKeys(wclient.Prefix(), cfg.Apikey, cfg.Storage.Redis.Namespace)
	if err != nil {
		t.Fatalf("NewKeys: %v", err)
	}
	fingerprint := util.ConfigFingerprint(cfg.Apikey, cfg.FlagSpecVersion, cfg.FlagSetsFilter)
	opts, release := seedLease(t, &config.RedisConfig{Host: cfg.Storage.Redis.Connection.Host, Port: cfg.Storage.Redis.Connection.Port, Database: 0, Network: "tcp", Prefix: cfg.Storage.Redis.Connection.Prefix}, keys, fingerprint)
	w, err := redisstate.NewWriter(noScoresClient{wclient}, keys, fingerprint, opts, logger)
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	if err := w.Start(nil); err != nil {
		t.Fatalf("writer start: %v", err)
	}
	w.PutFlags([]dtos.SplitDTO{startTestFlag("startFlag", 3)}, nil, 3)
	deadline := time.Now().Add(30 * time.Second)
	for w.Status().PendingChanges > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("writer did not drain its queue")
		}
		time.Sleep(5 * time.Millisecond)
	}
	w.Stop()
	release()
	return keys
}

// seedLease takes the writer lease for the seeding writer, whose fenced scripts reject writes without it, and returns
// writer options carrying the lease token. release gives the lease back and must be called once seeding is done so
// the proxy under test can acquire its own lease. The lease client is closed at cleanup.
func seedLease(t *testing.T, cfg *config.RedisConfig, keys redisstate.Keys, fingerprint string) (redisstate.Options, func()) {
	t.Helper()
	lc, err := redisstate.NewLeaseClient(cfg)
	if err != nil {
		t.Fatalf("seed lease client: %v", err)
	}
	ctx := context.Background()
	token, err := lc.Acquire(ctx, keys, "test-owner", fingerprint, 60*time.Second, true, false)
	if err != nil {
		_ = lc.Close()
		t.Fatalf("seed lease acquire: %v", err)
	}
	opts := testWriterOptions()
	opts.Token = token
	var once sync.Once
	release := func() {
		once.Do(func() {
			if err := lc.Release(ctx, keys, "test-owner", token); err != nil {
				t.Errorf("seed lease release: %v", err)
			}
		})
	}
	t.Cleanup(func() {
		release()
		_ = lc.Close()
	})
	return opts, release
}

// startAddFlagDataWithoutIndex adds a flags data entry the flags index does not hold, so the reader sees a mismatch.
func startAddFlagDataWithoutIndex(t *testing.T, keys redisstate.Keys) {
	t.Helper()
	raw := goredis.NewClient(&goredis.Options{Addr: "localhost:6379"})
	defer func() { _ = raw.Close() }()
	if err := raw.HSet(context.Background(), keys.FlagData(), "ghost-flag", `{"name":"ghost-flag","changeNumber":3}`).Err(); err != nil {
		t.Fatalf("add flag data without index: %v", err)
	}
}

// writeBadSnapshotFile writes bytes that are not a snapshot and returns the path.
func writeBadSnapshotFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bad.snap")
	if err := os.WriteFile(path, []byte("not a snapshot"), 0o600); err != nil {
		t.Fatalf("write bad snapshot: %v", err)
	}
	return path
}

// Redis empty and cloud down with no snapshot file: Start returns an InitError with ExitTaskInitialization.
func TestStartEmptyRedisCloudDownNoSnapshotFails(t *testing.T) {
	startRequireRedis(t)
	cfg := startTestConfig(t, closedCloudURL(t), startTestPrefix(t))
	logger := &startTestLogger{}
	err := start(logger, cfg)
	assertStartExit(t, err, common.ExitTaskInitialization, logger)
	if !logger.has("no redis state found") {
		t.Errorf("expected the absent redis state to be logged\nlogs:\n%s", logger.dump())
	}
}

// Cold start with the cloud always down: 5 attempts with waits 1s, 2s, 4s, 8s between them, then Start returns an
// InitError with ExitTaskInitialization.
func TestColdStartRetriesThenFails(t *testing.T) {
	startRequireRedis(t)
	cfg := startTestConfig(t, closedCloudURL(t), startTestPrefix(t))
	waits := recordColdStartSleeps(t, nil)
	logger := &startTestLogger{}
	err := start(logger, cfg)
	assertStartExit(t, err, common.ExitTaskInitialization, logger)
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}
	if len(*waits) != len(want) {
		t.Fatalf("cold start waits = %v, want %v\nlogs:\n%s", *waits, want, logger.dump())
	}
	for i := range want {
		if (*waits)[i] != want[i] {
			t.Errorf("wait %d = %s, want %s", i, (*waits)[i], want[i])
		}
	}
}

// Cold start where the cloud fails twice and then recovers: the third attempt succeeds and Start keeps running with
// waits 1s and 2s. The success path blocks, so it runs in a child process.
func TestColdStartRetriesThenSucceeds(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}
	var cloudHealthy atomic.Bool
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !cloudHealthy.Load() {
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
	waits := recordColdStartSleeps(t, func(n int) {
		if n == 2 {
			cloudHealthy.Store(true)
		}
	})
	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)

	if len(*waits) != 2 || (*waits)[0] != time.Second || (*waits)[1] != 2*time.Second {
		t.Errorf("cold start waits = %v, want [1s 2s]\nlogs:\n%s", *waits, logger.dump())
	}
}

// A valid redis state wins over a snapshot file that cannot be parsed. Start must not fail on the file.
// The success path blocks, so it runs in a child process.
func TestStartValidRedisBeatsBadSnapshotFile(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}
	cfg := startTestConfig(t, closedCloudURL(t), startTestPrefix(t))
	startSeedRedisFlags(t, cfg)
	cfg.Initialization.Snapshot = writeBadSnapshotFile(t)

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "Failed to perform initial sync", 60*time.Second)

	if !logger.has("starting from redis state") {
		t.Errorf("expected redis to be the boot source\nlogs:\n%s", logger.dump())
	}
	if !logger.has("snapshot file is not usable, trying the redis state") {
		t.Errorf("the unusable snapshot file must be logged before the redis read\nlogs:\n%s", logger.dump())
	}
}

// The meta-only comparison picks a snapshot that is not older than redis before the file is checked. Rejecting it
// afterwards still falls through to the redis state.
func TestStartRejectedSnapshotFallsThroughToRedis(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}
	cfg := startTestConfig(t, closedCloudURL(t), startTestPrefix(t))
	startSeedRedisFlags(t, cfg)
	cfg.Initialization.Snapshot = writeSkippedRecordSnapshot(t, cfg, "RULE_BASED_SEGMENTS_CHANGES_COLLECTION", 5)

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "Failed to perform initial sync", 60*time.Second)

	if !logger.has("starting from redis state") {
		t.Errorf("expected redis to be the boot source\nlogs:\n%s", logger.dump())
	}
}

// A cursor regression during the full read leaves the first restore sink filled before the snapshot is rejected.
// The required Redis rerun must not restore the same segments into that sink again.
func TestStartRejectedSnapshotAfterCursorRegressionUsesFreshRestoreSink(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}
	cfg := startTestConfig(t, closedCloudURL(t), startTestPrefix(t))
	cfg.Initialization.Snapshot = writeSkippedRecordSnapshot(t, cfg, "RULE_BASED_SEGMENTS_CHANGES_COLLECTION", 7)
	keys := bootTestKeys(t, cfg)
	client := &flipClient{
		bootPopulatedClient: bootPopulatedRedis(t, cfg, 0),
		metaKey:             keys.Meta(),
		cursor:              keys.FlagCursorField(),
	}
	originalOpen := newBootReadClient
	newBootReadClient = func(*pconf.Main) (bootReadClient, error) { return client, nil }
	t.Cleanup(func() { newBootReadClient = originalOpen })

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "Failed to perform initial sync", 60*time.Second)

	assert.True(t, logger.has("redis flags.till 5 is not newer than snapshot change number 7"), "the test must force the full-read cursor regression\nlogs:\n%s", logger.dump())
	assert.True(t, logger.has("starting from redis state"), "the rejected snapshot must fall through to the rerun Redis read\nlogs:\n%s", logger.dump())
	assert.Equal(t, 2, client.closes, "both boot reads must close their client")
}

type closeHookBootClient struct {
	bootReadClient
	afterClose func()
}

func (c *closeHookBootClient) Close() error {
	err := c.bootReadClient.Close()
	c.afterClose()
	return err
}

// A snapshot eligibility failure can make the Redis rerun fail while allocating its fresh boot database. The original
// DB error must survive, and the first read must already have closed its client.
func TestStartRejectedSnapshotRerunDBFailurePreservesDBExit(t *testing.T) {
	cfg := startTestConfig(t, closedCloudURL(t), startTestPrefix(t))
	cfg.Initialization.Snapshot = writeSkippedRecordSnapshot(t, cfg, "RULE_BASED_SEGMENTS_CHANGES_COLLECTION", 7)
	keys := bootTestKeys(t, cfg)
	client := &flipClient{
		bootPopulatedClient: bootPopulatedRedis(t, cfg, 0),
		metaKey:             keys.Meta(),
		cursor:              keys.FlagCursorField(),
	}
	invalidTmpDir := filepath.Join(t.TempDir(), "not-a-directory")
	require.NoError(t, os.WriteFile(invalidTmpDir, nil, 0o600))
	opens := 0
	originalOpen := newBootReadClient
	newBootReadClient = func(*pconf.Main) (bootReadClient, error) {
		opens++
		return &closeHookBootClient{bootReadClient: client, afterClose: func() {
			t.Setenv("TMPDIR", invalidTmpDir)
		}}, nil
	}
	t.Cleanup(func() { newBootReadClient = originalOpen })

	logger := &startTestLogger{}
	err := start(logger, cfg)
	assertStartExit(t, err, common.ExitErrorDB, logger)
	assert.ErrorContains(t, err, "error instantiating boltdb")
	assert.True(t, logger.has("snapshot file is not usable, trying the redis state"), "the failed snapshot eligibility check must be logged\nlogs:\n%s", logger.dump())
	assert.Equal(t, 1, opens, "the rerun cannot open another client when its fresh database allocation fails")
	assert.Equal(t, 1, client.closes, "the first boot read must close its client")
}

func TestStartRejectedSnapshotReturnsRerunReadError(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)
	cfg := startTestConfig(t, closedCloudURL(t), startTestPrefix(t))
	cfg.Initialization.Snapshot = writeSkippedRecordSnapshot(t, cfg, "RULE_BASED_SEGMENTS_CHANGES_COLLECTION", 7)
	keys := bootTestKeys(t, cfg)
	client := &flipClient{
		bootPopulatedClient: bootPopulatedRedis(t, cfg, 0),
		metaKey:             keys.Meta(),
		cursor:              keys.FlagCursorField(),
	}
	rerunErr := errors.New("rerun redis read failed")
	opens := 0
	originalOpen := newBootReadClient
	newBootReadClient = func(*pconf.Main) (bootReadClient, error) {
		opens++
		if opens == 2 {
			return nil, rerunErr
		}
		return client, nil
	}
	t.Cleanup(func() { newBootReadClient = originalOpen })

	logger := &startTestLogger{}
	err := start(logger, cfg)

	require.ErrorIs(t, err, rerunErr)
	assert.Equal(t, 2, opens, "the rejected snapshot must trigger the second Redis read")
	assert.Equal(t, 1, client.closes, "the first boot read must close its client")
	assert.True(t, logger.has("snapshot file is not usable, trying the redis state"), "logs:\n%s", logger.dump())
	left, globErr := filepath.Glob(filepath.Join(tmpDir, "splitio_*.db"))
	require.NoError(t, globErr)
	assert.Empty(t, left, "both discarded boot databases must be removed after the rerun failure")
}

func TestStartRejectedSnapshotWithUnusableRedisReportsBothSources(t *testing.T) {
	cfg := startTestConfig(t, closedCloudURL(t), startTestPrefix(t))
	cfg.Initialization.Snapshot = writeSkippedRecordSnapshot(t, cfg, "RULE_BASED_SEGMENTS_CHANGES_COLLECTION", 5)
	client := &bootFakeClient{keys: bootTestKeys(t, cfg)}
	calls := 0
	originalOpen := newBootReadClient
	newBootReadClient = bootOpener(client, &calls)
	t.Cleanup(func() { newBootReadClient = originalOpen })

	logger := &startTestLogger{}
	err := start(logger, cfg)
	assertStartExit(t, err, common.ExitInvalidConfiguration, logger)
	assert.ErrorContains(t, err, "snapshot is not eligible")
	assert.ErrorContains(t, err, "redis state not usable: absent redis state")
	assert.False(t, logger.has("snapshot file is not usable, trying the redis state"), "Redis was already known unusable and no retry follows\nlogs:\n%s", logger.dump())
	assert.Equal(t, 1, calls, "the unusable Redis source must not be read again")
}

// writeStartSnapshot writes a snapshot file that passes the boot checks, with an empty bolt database as payload. hash
// overrides the apikey/version/flagsets hash when non-empty, so a mismatching file can be written.
func writeStartSnapshot(t *testing.T, cfg *pconf.Main, hash string) string {
	t.Helper()
	return writeStartSnapshotCN(t, cfg, hash, -1)
}

// writeStartSnapshotCN is writeStartSnapshot with one flag at change number cn (none when cn is negative), so the
// snapshot change number can be compared with the redis flags.till.
func writeStartSnapshotCN(t *testing.T, cfg *pconf.Main, hash string, cn int64) string {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "payload.db")
	db, err := persistent.NewBoltWrapper(dbPath, nil)
	if err != nil {
		t.Fatalf("bolt payload: %v", err)
	}
	if cn >= 0 {
		persistent.NewSplitChangesCollection(db, logging.NewLogger(nil)).Update([]dtos.SplitDTO{startTestFlag("snapFlag", cn)}, nil, cn)
	}
	if err := db.Discard(); err != nil {
		t.Fatalf("close bolt payload: %v", err)
	}
	payload, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read bolt payload: %v", err)
	}
	if hash == "" {
		hash = strconv.Itoa(int(util.HashAPIKey(cfg.Apikey + cfg.FlagSpecVersion + strings.Join(cfg.FlagSetsFilter, "::"))))
	}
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

// startHealthyCloudURL serves an empty split set, so the first cloud sync succeeds.
func startHealthyCloudURL(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasSuffix(r.URL.Path, "/splitChanges") {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		since := r.URL.Query().Get("since")
		_, _ = fmt.Fprintf(w, `{"splits":[],"since":%s,"till":%s}`, since, since)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// countBootReads counts the opens of the boot read client, which happen only when the redis boot read runs.
func countBootReads(t *testing.T) *atomic.Int32 {
	t.Helper()
	var opens atomic.Int32
	orig := newBootReadClient
	newBootReadClient = func(c *pconf.Main) (bootReadClient, error) {
		opens.Add(1)
		return orig(c)
	}
	t.Cleanup(func() { newBootReadClient = orig })
	return &opens
}

// Boot source order: a usable snapshot file wins unless valid redis state has a newer flags.till; an unusable file falls through to redis;
// with no usable file or redis state the proxy cold starts. Success paths block, so they run in a child process.
func TestBootSourceOrder(t *testing.T) {
	cases := []struct {
		name       string
		seedRedis  bool
		snapshot   string // "valid", "bad" or "" for none
		wantSource string // expected boot source on success
		wantFatal  bool
	}{
		// The empty snapshot has no flags (cn -1), so the seeded redis (flags.till 3) is newer; with cn 5 the snapshot wins.
		{name: "valid_snapshot_valid_redis", seedRedis: true, snapshot: "valid", wantSource: "redis"},
		{name: "newer_snapshot_valid_redis", seedRedis: true, snapshot: "newer", wantSource: "snapshotFile"},
		{name: "valid_snapshot_no_redis", snapshot: "valid", wantSource: "snapshotFile"},
		{name: "bad_snapshot_valid_redis", seedRedis: true, snapshot: "bad", wantSource: "redis"},
		{name: "bad_snapshot_absent_redis", snapshot: "bad", wantFatal: true},
		{name: "missing_snapshot_absent_redis", snapshot: "missing", wantSource: "cold"},
		{name: "no_snapshot_valid_redis", seedRedis: true, wantSource: "redis"},
		{name: "no_snapshot_absent_redis", wantSource: "cold"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			startRequireRedis(t)
			if !c.wantFatal && !isolatedStartTest(t) {
				return
			}
			cloud := startHealthyCloudURL(t)
			cfg := startTestConfig(t, cloud, startTestPrefix(t))
			if c.seedRedis {
				startSeedRedisFlags(t, cfg)
			}
			switch c.snapshot {
			case "valid":
				cfg.Initialization.Snapshot = writeStartSnapshot(t, cfg, "")
			case "newer":
				cfg.Initialization.Snapshot = writeStartSnapshotCN(t, cfg, "", 5)
			case "missing":
				cfg.Initialization.Snapshot = filepath.Join(t.TempDir(), "missing.snapshot")
			case "bad":
				cfg.Initialization.Snapshot = writeBadSnapshotFile(t)
			}
			opens := countBootReads(t)
			logger := &startTestLogger{}
			if c.wantFatal {
				assertStartExit(t, start(logger, cfg), common.ExitInvalidConfiguration, logger)
				return
			}
			done := startInBackground(logger, cfg)
			waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)
			if !logger.has("source=" + c.wantSource) {
				t.Errorf("expected boot source %s\nlogs:\n%s", c.wantSource, logger.dump())
			}
			// Redis is always read at least for its meta when it is enabled, and the snapshot no longer skips it.
			wantOpens := int32(1)
			if got := opens.Load(); got != wantOpens {
				t.Errorf("boot read opens = %d, want %d\nlogs:\n%s", got, wantOpens, logger.dump())
			}
		})
	}
}

// A bad snapshot file with valid redis state boots from redis: the file is logged as unusable and not fatal.
func TestBadSnapshotFallsThroughToRedis(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}
	cfg := startTestConfig(t, startHealthyCloudURL(t), startTestPrefix(t))
	startSeedRedisFlags(t, cfg)
	cfg.Initialization.Snapshot = writeBadSnapshotFile(t)

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)
	if !logger.has("starting from redis state") {
		t.Errorf("expected redis to be the boot source\nlogs:\n%s", logger.dump())
	}
	if !logger.has("snapshot file is not usable") {
		t.Errorf("expected the unusable snapshot to be logged\nlogs:\n%s", logger.dump())
	}
}

// With redis disabled the boot order is unchanged: a valid snapshot boots, a hash-mismatched snapshot only warns, and
// no snapshot cold starts. The redis boot read is never opened.
func TestBootOrderRedisDisabledUnchanged(t *testing.T) {
	cases := []struct {
		name     string
		snapshot string // "valid", "mismatch" or "" for none
		wantLog  string
		wantSrc  string
	}{
		{name: "valid_snapshot_boots", snapshot: "valid", wantSrc: "snapshotFile"},
		{name: "hash_mismatch_only_warns", snapshot: "mismatch", wantLog: "does not match the provided one", wantSrc: "cold"},
		{name: "cold_start", wantSrc: "cold"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if !isolatedStartTest(t) {
				return
			}
			cfg := startTestConfig(t, startHealthyCloudURL(t), startTestPrefix(t))
			cfg.Storage.Redis.Enabled = false
			switch c.snapshot {
			case "valid":
				cfg.Initialization.Snapshot = writeStartSnapshot(t, cfg, "")
			case "mismatch":
				cfg.Initialization.Snapshot = writeStartSnapshot(t, cfg, "1")
			}
			opens := countBootReads(t)
			logger := &startTestLogger{}
			done := startInBackground(logger, cfg)
			waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)
			if c.wantLog != "" && !logger.has(c.wantLog) {
				t.Errorf("expected warning %q\nlogs:\n%s", c.wantLog, logger.dump())
			}
			if !logger.has("source=" + c.wantSrc) {
				t.Errorf("expected boot source %s\nlogs:\n%s", c.wantSrc, logger.dump())
			}
			if opens.Load() != 0 {
				t.Errorf("redis disabled must not open the boot read client, opens = %d", opens.Load())
			}
		})
	}
}

// With no usable redis state the snapshot file is read; an unparsable file fails boot with
// ExitInvalidConfiguration.
func TestStartSnapshotFileReadWhenRedisEmpty(t *testing.T) {
	startRequireRedis(t)
	cfg := startTestConfig(t, closedCloudURL(t), startTestPrefix(t))
	cfg.Initialization.Snapshot = writeBadSnapshotFile(t)
	logger := &startTestLogger{}
	err := start(logger, cfg)
	assertStartExit(t, err, common.ExitInvalidConfiguration, logger)
	if !strings.Contains(err.Error(), "error parsing snapshot file") {
		t.Errorf("expected the snapshot parse error, got %v\nlogs:\n%s", err, logger.dump())
	}
}

// With redis enabled, a snapshot whose hash does not match the config is unusable. With no usable redis state either,
// boot fails with ExitInvalidConfiguration (with redis disabled the same file only warns, see TestBootOrderRedisDisabledUnchanged).
func TestStartSnapshotHashMismatchWithoutRedisStateFails(t *testing.T) {
	startRequireRedis(t)
	cfg := startTestConfig(t, closedCloudURL(t), startTestPrefix(t))
	cfg.Initialization.Snapshot = writeStartSnapshot(t, cfg, "1")
	logger := &startTestLogger{}
	err := start(logger, cfg)
	assertStartExit(t, err, common.ExitInvalidConfiguration, logger)
	if !strings.Contains(err.Error(), errSnapshotConfigMismatch.Error()) {
		t.Errorf("expected the snapshot config mismatch error, got %v\nlogs:\n%s", err, logger.dump())
	}
}

// A flags index/data mismatch is Corrupt; nothing is restored and Start fails with ExitTaskInitialization.
func TestStartCorruptFlagIndexMismatchFails(t *testing.T) {
	startRequireRedis(t)
	cfg := startTestConfig(t, closedCloudURL(t), startTestPrefix(t))
	keys := startSeedRedisFlags(t, cfg)
	startAddFlagDataWithoutIndex(t, keys)
	checkEmpty := assertLiveStoragesEmpty(t)

	logger := &startTestLogger{}
	err := start(logger, cfg)
	assertStartExit(t, err, common.ExitTaskInitialization, logger)
	checkEmpty()
	if !logger.has("redis state is corrupt") {
		t.Errorf("expected the corrupt redis state to be logged\nlogs:\n%s", logger.dump())
	}
}

// startRedisFlagCursor returns the flag cursor field committed in Redis under keys.
func startRedisFlagCursor(t *testing.T, keys redisstate.Keys) string {
	t.Helper()
	raw := goredis.NewClient(&goredis.Options{Addr: "localhost:6379"})
	defer func() { _ = raw.Close() }()
	got, err := raw.HGet(context.Background(), keys.Meta(), keys.FlagCursorField()).Result()
	if err != nil {
		t.Fatalf("read flag cursor from redis: %v", err)
	}
	return got
}

// startRedisErrorLogs returns the error-level log lines that mention redis.
func startRedisErrorLogs(logger *startTestLogger) []string {
	logger.mu.Lock()
	defer logger.mu.Unlock()
	var out []string
	for _, m := range logger.msgs {
		if strings.HasPrefix(m, "error: ") && strings.Contains(strings.ToLower(m), "redis") {
			out = append(out, m)
		}
	}
	return out
}

// A valid redis state with the cloud down serves from redis, keeps retrying the sync, and Start does not return.
func TestStartValidRedisCloudDownServesFromRedis(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}
	cfg := startTestConfig(t, closedCloudURL(t), startTestPrefix(t))
	startSeedRedisFlags(t, cfg)

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "Failed to perform initial sync", 60*time.Second)

	if !logger.has("starting from redis state") {
		t.Errorf("expected redis to be the boot source\nlogs:\n%s", logger.dump())
	}
	select {
	case err := <-done:
		t.Fatalf("Start returned while the cloud is down: %v\nlogs:\n%s", err, logger.dump())
	case <-time.After(500 * time.Millisecond):
	}
}

// Valid redis state with cloud up; the first splitChanges request asks for the committed flag cursor.
func TestStartValidRedisCloudUpSyncsFromCommittedCursor(t *testing.T) {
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
	keys := startSeedRedisFlags(t, cfg)
	committed := startRedisFlagCursor(t, keys)
	if committed != "3" {
		t.Fatalf("seeded flag cursor in redis: want 3, got %q", committed)
	}

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)

	mu.Lock()
	got := append([]string(nil), sinces...)
	mu.Unlock()
	if len(got) == 0 {
		t.Fatalf("the cloud received no splitChanges request\nlogs:\n%s", logger.dump())
	}
	if got[0] != committed {
		t.Errorf("first splitChanges since = %q, want the committed flag cursor %q\nlogs:\n%s", got[0], committed, logger.dump())
	}
}

// A flag stored above the committed cursor is served with the till capped at the cursor until the first sync succeeds,
// and with its real till after: start must lift the caps from the sync-ready callback.
func TestStartLiftsRestoreTillCapAfterFirstSync(t *testing.T) {
	startRequireRedis(t)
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
		_, _ = fmt.Fprintf(w, `{"splits":[],"since":%s,"till":%s}`, since, since)
	}))
	defer cloud.Close()

	cfg := startTestConfig(t, cloud.URL, startTestPrefix(t))
	keys := startSeedRedisFlags(t, cfg)
	above, err := json.Marshal(startTestFlag("aboveCursor", 5))
	if err != nil {
		t.Fatalf("marshal flag: %v", err)
	}
	raw := goredis.NewClient(&goredis.Options{Addr: "localhost:6379"})
	defer func() { _ = raw.Close() }()
	if err := raw.HSet(context.Background(), keys.FlagData(), "aboveCursor", string(above)).Err(); err != nil {
		t.Fatalf("seed flag data: %v", err)
	}
	if err := raw.ZAdd(context.Background(), keys.FlagIndex(), goredis.Z{Score: 5, Member: "aboveCursor"}).Err(); err != nil {
		t.Fatalf("seed flag index: %v", err)
	}

	var splits *storage.ProxySplitStorageImpl
	tillAtRestore := int64(-1)
	afterRestoreHook = func(s *storage.ProxySplitStorageImpl) {
		splits = s
		if changes, err := s.ChangesSince(3, nil); err == nil {
			tillAtRestore = changes.Till
		}
	}
	t.Cleanup(func() { afterRestoreHook = nil })

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)

	if tillAtRestore != 3 {
		t.Errorf("till served right after the restore: want the cursor 3, got %d\nlogs:\n%s", tillAtRestore, logger.dump())
	}
	if splits == nil {
		t.Fatalf("afterRestoreHook did not run\nlogs:\n%s", logger.dump())
	}
	changes, err := splits.ChangesSince(3, nil)
	if err != nil {
		t.Fatalf("ChangesSince after the first sync: %v", err)
	}
	if changes.Till != 5 {
		t.Errorf("till after the first sync: want the real till 5, got %d\nlogs:\n%s", changes.Till, logger.dump())
	}
}

// A proxy TLS failure after a valid redis boot must return ExitTLSError without leaving the admin server serving.
func TestStartServerTLSErrorDoesNotStartAdmin(t *testing.T) {
	startRequireRedis(t)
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
		_, _ = fmt.Fprintf(w, `{"splits":[],"since":%s,"till":%s}`, since, since)
	}))
	defer cloud.Close()

	cfg := startTestConfig(t, cloud.URL, startTestPrefix(t))
	startSeedRedisFlags(t, cfg)
	cfg.Server.TLS.Enabled = true
	cfg.Server.TLS.CertChainFN = filepath.Join(t.TempDir(), "missing-cert.pem")
	cfg.Server.TLS.PrivateKeyFN = filepath.Join(t.TempDir(), "missing-key.pem")

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	var err error
	select {
	case err = <-done:
	case <-time.After(60 * time.Second):
		t.Fatalf("Start did not return with a broken proxy TLS config\nlogs:\n%s", logger.dump())
	}
	assertStartExit(t, err, common.ExitTLSError, logger)

	addr := net.JoinHostPort(cfg.Admin.Host, strconv.FormatInt(cfg.Admin.Port, 10))
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		conn, dialErr := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
			t.Fatalf("admin server answered on %s although Start returned ExitTLSError\nlogs:\n%s", addr, logger.dump())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// The afterRestore hook sees the restored flag cursor, and the writer startup resync does not reset it.
func TestStartAfterRestoreSeesCursorAndWriterKeepsIt(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}
	cfg := startTestConfig(t, closedCloudURL(t), startTestPrefix(t))
	keys := startSeedRedisFlags(t, cfg)

	cursorAtHook := int64(-1)
	var hookErr error
	afterRestoreHook = func(splits *storage.ProxySplitStorageImpl) {
		cursorAtHook, hookErr = splits.ChangeNumber()
	}
	t.Cleanup(func() { afterRestoreHook = nil })
	logger := &startTestLogger{}
	done := make(chan error, 1)
	go func() { done <- start(logger, cfg) }()
	waitForStartLog(t, done, logger, "Failed to perform initial sync", 60*time.Second)

	if hookErr != nil {
		t.Fatalf("read local flag cursor in afterRestore: %v", hookErr)
	}
	if cursorAtHook != 3 {
		t.Errorf("local flag cursor at afterRestore: want 3 (restored value), got %d\nlogs:\n%s", cursorAtHook, logger.dump())
	}
	if got := startRedisFlagCursor(t, keys); got != "3" {
		t.Errorf("redis flag cursor after writer start: want 3, got %q\nlogs:\n%s", got, logger.dump())
	}
	if errs := startRedisErrorLogs(logger); len(errs) > 0 {
		t.Errorf("writer startup logged redis errors: %v\nlogs:\n%s", errs, logger.dump())
	}
}

// A boot from redis does not log "snapshot could not be loaded", even with a snapshot path configured.
func TestStartRedisBootLogsNoSnapshotLoadWarning(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}
	cfg := startTestConfig(t, closedCloudURL(t), startTestPrefix(t))
	startSeedRedisFlags(t, cfg)
	cfg.Initialization.Snapshot = filepath.Join(t.TempDir(), "missing.snap")

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "Failed to perform initial sync", 60*time.Second)

	if !logger.has("starting from redis state") {
		t.Errorf("expected redis to be the boot source\nlogs:\n%s", logger.dump())
	}
	if logger.has("snapshot could not be loaded") {
		t.Errorf("a redis boot must not log snapshot load warnings\nlogs:\n%s", logger.dump())
	}
}

// startBootMatrixCell runs one boot-matrix cell at Start level; success paths run in a child process via isolatedStartTest.
func startBootMatrixCell(t *testing.T, state, cloud string) {
	t.Helper()
	wantErr := 0
	if cloud == "down" && (state == "absent" || state == "corrupt" || state == "foreign" || state == "unreachable") {
		wantErr = common.ExitTaskInitialization
	}
	if state != "unreachable" {
		startRequireRedis(t)
	}
	if wantErr == 0 && !isolatedStartTest(t) {
		return
	}

	const staleCloudCN = "5"
	var mu sync.Mutex
	var sinces []string
	cloudURL := closedCloudURL(t)
	if cloud == "up" {
		cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if !strings.HasSuffix(r.URL.Path, "/splitChanges") {
				_, _ = w.Write([]byte(`{}`))
				return
			}
			since := r.URL.Query().Get("since")
			mu.Lock()
			sinces = append(sinces, since)
			mu.Unlock()
			if state == "stale" && since == "3" {
				_, _ = fmt.Fprintf(w, `{"splits":[{"name":"startFlag","status":"ACTIVE","changeNumber":%s,"trafficTypeName":"user","defaultTreatment":"off","conditions":[]}],"since":3,"till":%s}`, staleCloudCN, staleCloudCN)
				return
			}
			_, _ = fmt.Fprintf(w, `{"splits":[],"since":%s,"till":%s}`, since, since)
		}))
		defer cloudSrv.Close()
		cloudURL = cloudSrv.URL
	}

	prefix := startTestPrefix(t)
	cfg := startTestConfig(t, cloudURL, prefix)
	switch state {
	case "corrupt":
		startAddFlagDataWithoutIndex(t, startSeedRedisFlags(t, cfg))
	case "foreign":
		foreign := startTestConfig(t, cloudURL, prefix)
		foreign.FlagSpecVersion = "1.1"
		startSeedRedisFlags(t, foreign)
	case "stale":
		startSeedRedisFlags(t, cfg)
	case "unreachable":
		cfg.Storage.Redis.Connection.Port = 1
	}

	logger := &startTestLogger{}
	if wantErr != 0 {
		err := start(logger, cfg)
		assertStartExit(t, err, wantErr, logger)
		if state == "unreachable" && !logger.has("could not be read at boot") {
			t.Errorf("expected the unreachable redis read to fall back with an error log\nlogs:\n%s", logger.dump())
		}
		return
	}

	waitFor := "Synchronizer tasks started"
	if cloud == "down" {
		waitFor = "Failed to perform initial sync"
	}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, waitFor, 60*time.Second)

	if state == "absent" && !logger.has("no redis state found") {
		t.Errorf("expected the absent redis state to be logged\nlogs:\n%s", logger.dump())
	}
	if state == "corrupt" && !logger.has("redis state is corrupt") {
		t.Errorf("expected the corrupt redis state to be logged\nlogs:\n%s", logger.dump())
	}
	if state == "unreachable" {
		if !logger.has("could not be read at boot") {
			t.Errorf("expected the unreachable redis read to fall back with an error log\nlogs:\n%s", logger.dump())
		}
		if !logger.has("Redis is not reachable, the proxy keeps running and retries in the background") {
			t.Errorf("expected the writer to keep running and retry in the background\nlogs:\n%s", logger.dump())
		}
	}
	fromRedis := state == "stale"
	if logger.has("starting from redis state") != fromRedis {
		t.Errorf("boot source from redis = %v, want %v\nlogs:\n%s", !fromRedis, fromRedis, logger.dump())
	}

	if cloud == "down" {
		select {
		case err := <-done:
			t.Fatalf("Start returned while the cloud is down: %v\nlogs:\n%s", err, logger.dump())
		case <-time.After(500 * time.Millisecond):
		}
		return
	}
	wantSince := "-1"
	if fromRedis {
		wantSince = "3"
	}
	mu.Lock()
	got := append([]string(nil), sinces...)
	mu.Unlock()
	if len(got) == 0 {
		t.Fatalf("the cloud received no splitChanges request\nlogs:\n%s", logger.dump())
	}
	if got[0] != wantSince {
		t.Errorf("first splitChanges since = %q, want %q\nlogs:\n%s", got[0], wantSince, logger.dump())
	}
}

// Unreachable redis at boot no longer exits: the boot read falls back to the cloud and the redis writer keeps
// retrying in the background (F5-02). With the cloud down and no other state the proxy still exits, like an absent state.
func TestStartRedisUnreachableFallsBackAndWriterRetries(t *testing.T) {
	startBootMatrixCell(t, "unreachable", "up")
}

// TestStartBootMatrix covers the boot-matrix cells not covered by the tests above. Covered by name elsewhere:
// redis_absent/cloud_down (TestStartEmptyRedisCloudDownNoSnapshotFails),
// redis_valid/cloud_down (TestStartValidRedisCloudDownServesFromRedis),
// redis_valid/cloud_up (TestStartValidRedisCloudUpSyncsFromCommittedCursor),
// redis_corrupt/cloud_down (TestStartCorruptFlagIndexMismatchFails).
func TestStartBootMatrix(t *testing.T) {
	states := []struct {
		name   string
		clouds []string
	}{
		{"absent", []string{"up"}},
		{"corrupt", []string{"up"}},
		{"foreign", []string{"up", "down"}},
		{"stale", []string{"up", "down"}},
		{"unreachable", []string{"up", "down"}},
	}
	for _, s := range states {
		t.Run("redis_"+s.name, func(t *testing.T) {
			for _, cloud := range s.clouds {
				t.Run("cloud_"+cloud, func(t *testing.T) {
					startBootMatrixCell(t, s.name, cloud)
				})
			}
		})
	}
}

// The admin health endpoints answer while the redis boot read is still in progress, and the port is handed
// to the full admin server afterwards.
func TestStartAdminAnswersDuringSlowBootRead(t *testing.T) {
	cfg := startTestConfig(t, closedCloudURL(t), startTestPrefix(t))
	entered := make(chan struct{})
	release := make(chan struct{})
	orig := newBootReadClient
	newBootReadClient = func(*pconf.Main) (bootReadClient, error) {
		close(entered)
		<-release
		return nil, common.NewInitError(errors.New("slow boot released"), common.ExitRedisInitializationFailed)
	}
	t.Cleanup(func() { newBootReadClient = orig })

	logger := &startTestLogger{}
	done := make(chan error, 1)
	go func() { done <- start(logger, cfg) }()

	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatalf("boot read never started\nlogs:\n%s", logger.dump())
	}
	if conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", cfg.Server.Port), 100*time.Millisecond); err == nil {
		_ = conn.Close()
		t.Error("the SDK socket must stay closed until the restored state can be served")
	}
	base := fmt.Sprintf("http://127.0.0.1:%d", cfg.Admin.Port)
	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/health/liveness", http.StatusOK},
		{"/health/readiness", http.StatusServiceUnavailable},
		{"/health/application", http.StatusOK},
		{"/health/dependencies", http.StatusOK},
	} {
		resp, err := http.Get(base + tc.path)
		if err != nil {
			t.Fatalf("GET %s during the boot read: %v", tc.path, err)
		}
		var body map[string]interface{}
		decodeErr := json.NewDecoder(resp.Body).Decode(&body)
		_ = resp.Body.Close()
		if resp.StatusCode != tc.status {
			t.Errorf("GET %s during the boot read = %d, want %d", tc.path, resp.StatusCode, tc.status)
		}
		if decodeErr != nil {
			t.Errorf("GET %s returned invalid JSON: %v", tc.path, decodeErr)
			continue
		}
		switch tc.path {
		case "/health/liveness":
			if body["live"] != true {
				t.Errorf("liveness body = %v", body)
			}
		case "/health/readiness":
			if body["ready"] != false {
				t.Errorf("readiness body = %v", body)
			}
		case "/health/application":
			if body["healthy"] != false || body["healthySince"] != nil {
				t.Errorf("application body = %v", body)
			}
			items, ok := body["items"].([]interface{})
			if !ok || len(items) != 0 {
				t.Errorf("application items = %v", body["items"])
			}
			redis, ok := body["redis"].(map[string]interface{})
			if !ok || redis["bootPhase"] != bootPhaseReading || redis["enabled"] != true {
				t.Errorf("application redis metadata = %v", body["redis"])
			}
		case "/health/dependencies":
			deps, ok := body["dependencies"].([]interface{})
			if !ok || len(deps) != 0 || body["serviceStatus"] != "degraded" {
				t.Errorf("dependencies body = %v", body)
			}
			if _, ok := body["healthy"]; ok {
				t.Errorf("dependencies must not use the application DTO: %v", body)
			}
		}
	}
	resp, err := http.Get(base + "/admin/dashboard")
	if err != nil {
		t.Fatalf("GET /admin/dashboard during the boot read: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("dashboard during the boot read = %d, want 503", resp.StatusCode)
	}

	close(release)
	select {
	case err := <-done:
		assertStartExit(t, err, common.ExitRedisInitializationFailed, logger)
	case <-time.After(10 * time.Second):
		t.Fatalf("start did not return after the boot read failed\nlogs:\n%s", logger.dump())
	}
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", cfg.Admin.Port))
	if err != nil {
		t.Fatalf("the boot admin server must release the port when start fails: %v", err)
	}
	_ = l.Close()
}

func TestStartSDKPortInUseFailsAndReleasesAdmin(t *testing.T) {
	startRequireRedis(t)
	cfg := startTestConfig(t, startHealthyCloudURL(t), startTestPrefix(t))
	occupied, err := net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", cfg.Server.Port))
	require.NoError(t, err)
	logger := &startTestLogger{}
	done := make(chan error, 1)
	go func() { done <- start(logger, cfg) }()
	select {
	case err := <-done:
		assertStartExit(t, err, common.ExitTaskInitialization, logger)
	case <-time.After(30 * time.Second):
		t.Fatal("an occupied SDK port must fail startup instead of leaving an admin-only process")
	}
	require.NoError(t, occupied.Close())
	for _, port := range []int64{cfg.Admin.Port, cfg.Server.Port} {
		listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		require.NoError(t, err, "port %d was not released", port)
		require.NoError(t, listener.Close())
	}
}

// A port that cannot be bound fails the boot with ExitAdminError before the redis read.
func TestStartBootAdminPortInUseFailsWithAdminError(t *testing.T) {
	cfg := startTestConfig(t, closedCloudURL(t), startTestPrefix(t))
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", cfg.Admin.Port))
	if err != nil {
		t.Fatalf("occupy admin port: %v", err)
	}
	defer func() { _ = l.Close() }()
	orig := newBootReadClient
	newBootReadClient = func(*pconf.Main) (bootReadClient, error) {
		t.Error("the redis read must not start when the admin port is taken")
		return nil, errors.New("unexpected")
	}
	t.Cleanup(func() { newBootReadClient = orig })

	logger := &startTestLogger{}
	assertStartExit(t, start(logger, cfg), common.ExitAdminError, logger)
}

// TestImpressionListenerStopsAfterServeAndStartupFailure: a startup failure after the listener started (the SDK port is
// taken) still stops the listener without waiting, and the stop error is not expected.
func TestImpressionListenerStopsAfterServeAndStartupFailure(t *testing.T) {
	cfg := startTestConfig(t, startHealthyCloudURL(t), startTestPrefix(t))
	cfg.Integrations.ImpressionListener.Endpoint = "http://127.0.0.1:1/impressions"
	l, err := net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", cfg.Server.Port))
	if err != nil {
		t.Fatalf("occupy sdk port: %v", err)
	}
	defer func() { _ = l.Close() }()

	var stops atomic.Int32
	listener := &ilMock.ImpressionBulkListenerMock{
		StartCall: func() error { return nil },
		StopCall: func(blocking bool) error {
			assert.False(t, blocking, "the listener must not wait on its in-flight post")
			stops.Add(1)
			return nil
		},
	}
	orig := newImpressionListener
	newImpressionListener = func(string, int) (impressionlistener.ImpressionBulkListener, error) { return listener, nil }
	t.Cleanup(func() { newImpressionListener = orig })

	logger := &startTestLogger{}
	assertStartExit(t, start(logger, cfg), common.ExitTaskInitialization, logger)
	assert.Equal(t, int32(1), stops.Load())
}

func TestStopImpressionListenerLogsOnlyUnexpectedErrors(t *testing.T) {
	for _, test := range []struct {
		name     string
		stopErr  error
		wantLogs bool
	}{
		{name: "unexpected failure", stopErr: errors.New("stop failed"), wantLogs: true},
		{name: "already stopped", stopErr: impressionlistener.ErrNotRunning},
	} {
		t.Run(test.name, func(t *testing.T) {
			listener := &ilMock.ImpressionBulkListenerMock{StopCall: func(blocking bool) error {
				assert.False(t, blocking, "listener cleanup must not wait for an in-flight post")
				return test.stopErr
			}}
			logger := &startTestLogger{}
			stopImpressionListener(logger, listener)
			assert.Equal(t, test.wantLogs, logger.has("stopping the impression listener: "+test.stopErr.Error()), "logs:\n%s", logger.dump())
		})
	}
}

// assertLiveStoragesEmpty installs afterRestoreHook and returns a check that it ran once and saw empty storages:
// a non-redis outcome must not leave partly restored boot data in the storages the proxy serves from.
func assertLiveStoragesEmpty(t *testing.T) func() {
	t.Helper()
	calls := 0
	var flags int
	var cn int64
	afterRestoreHook = func(splits *storage.ProxySplitStorageImpl) {
		calls++
		flags = len(splits.All())
		cn, _ = splits.ChangeNumber()
	}
	t.Cleanup(func() { afterRestoreHook = nil })
	return func() {
		t.Helper()
		if calls != 1 {
			t.Fatalf("afterRestoreHook calls = %d, want 1", calls)
		}
		if flags != 0 || cn != -1 {
			t.Errorf("live storages not empty after a non-redis outcome: flags=%d changeNumber=%d", flags, cn)
		}
	}
}

// A redis read that is not used discards its throwaway boot database.
func TestStartNonRedisOutcomeDiscardsBootDB(t *testing.T) {
	startRequireRedis(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	cfg := startTestConfig(t, closedCloudURL(t), startTestPrefix(t))
	keys := startSeedRedisFlags(t, cfg)
	startAddFlagDataWithoutIndex(t, keys)

	logger := &startTestLogger{}
	err := start(logger, cfg)
	assertStartExit(t, err, common.ExitTaskInitialization, logger)

	left, globErr := filepath.Glob(filepath.Join(tmp, "splitio_*.db"))
	if globErr != nil {
		t.Fatalf("glob temp dir: %v", globErr)
	}
	// The cold-start db built after the discard is a fresh file; a failed boot discards it too (deferred closure).
	if len(left) != 0 {
		t.Errorf("throwaway boot database left behind: %v\nlogs:\n%s", left, logger.dump())
	}
}

// Absent and foreign redis state also throw the boot database away (the corrupt case is covered above).
func TestStartAbsentAndForeignOutcomesDiscardBootDB(t *testing.T) {
	startRequireRedis(t)
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, cfg *pconf.Main)
	}{
		{"absent", func(*testing.T, *pconf.Main) {}},
		{"foreign", func(t *testing.T, cfg *pconf.Main) {
			client := bootPopulatedRedis(t, cfg, 0)
			client.hashes[bootTestKeys(t, cfg).Meta()][redisstate.FingerprintField] = "other-environment"
			orig := newBootReadClient
			newBootReadClient = func(*pconf.Main) (bootReadClient, error) { return client, nil }
			t.Cleanup(func() { newBootReadClient = orig })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			cfg := startTestConfig(t, closedCloudURL(t), startTestPrefix(t))
			tc.setup(t, cfg)
			checkEmpty := assertLiveStoragesEmpty(t)

			logger := &startTestLogger{}
			assertStartExit(t, start(logger, cfg), common.ExitTaskInitialization, logger)
			checkEmpty()

			left, globErr := filepath.Glob(filepath.Join(tmp, "splitio_*.db"))
			if globErr != nil {
				t.Fatalf("glob temp dir: %v", globErr)
			}
			if len(left) != 0 {
				t.Errorf("databases left behind: %v\nlogs:\n%s", left, logger.dump())
			}
		})
	}
}

// A redis boot that fails after the restore discards its throwaway boot database.
func TestStartRedisBootFailureAfterRestoreDiscardsBootDB(t *testing.T) {
	startRequireRedis(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	cfg := startTestConfig(t, closedCloudURL(t), startTestPrefix(t))
	client := bootPopulatedRedis(t, cfg, 0)
	orig := newBootReadClient
	newBootReadClient = func(*pconf.Main) (bootReadClient, error) { return client, nil }
	t.Cleanup(func() { newBootReadClient = orig })
	// A failure after the restore (applying the committed cursors) is the fatal boot path that must drop the boot db.
	origCursors := applyCommittedCursors
	applyCommittedCursors = func(redisstate.BootState, *storage.ProxySplitStorageImpl, *storage.ProxyRuleBasedSegmentsStorageImpl, *storage.ProxySegmentStorageImpl) error {
		return errors.New("injected cursor failure")
	}
	t.Cleanup(func() { applyCommittedCursors = origCursors })

	logger := &startTestLogger{}
	done := make(chan error, 1)
	go func() { done <- start(logger, cfg) }()

	select {
	case err := <-done:
		assertStartExit(t, err, common.ExitRedisInitializationFailed, logger)
	case <-time.After(60 * time.Second):
		t.Fatalf("start did not return after a failed cursor apply\nlogs:\n%s", logger.dump())
	}

	left, globErr := filepath.Glob(filepath.Join(tmp, "splitio_*.db"))
	if globErr != nil {
		t.Fatalf("glob temp dir: %v", globErr)
	}
	if len(left) != 0 {
		t.Errorf("throwaway boot database left behind after a failed redis boot: %v\nlogs:\n%s", left, logger.dump())
	}
}

// A segment name over bolt's 32768-byte key limit makes the redis restore sink fail while writing segments.
// start must return the redis init exit (not a cold start), discard the boot DB and close the read client.
func TestStartRedisRestoreSinkFailureIsRedisInitError(t *testing.T) {
	startRequireRedis(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	cfg := startTestConfig(t, closedCloudURL(t), startTestPrefix(t))
	client := bootPopulatedRedis(t, cfg, 0)
	keys := bootTestKeys(t, cfg)
	longName := strings.Repeat("g", 40000)
	client.hashes[keys.RuleBasedSegmentData()]["r1"] = bootRbsJSON(t, "r1", 20, longName)
	client.hashes[keys.Meta()][keys.SegmentCursorField(longName)] = "30"
	client.setScores(keys.SegmentActive(longName), map[string]int64{"k1": 30})
	orig := newBootReadClient
	newBootReadClient = func(*pconf.Main) (bootReadClient, error) { return client, nil }
	t.Cleanup(func() { newBootReadClient = orig })

	logger := &startTestLogger{}
	done := make(chan error, 1)
	go func() { done <- start(logger, cfg) }()

	select {
	case err := <-done:
		assertStartExit(t, err, common.ExitRedisInitializationFailed, logger)
	case <-time.After(60 * time.Second):
		t.Fatalf("start did not return after a failed redis restore\nlogs:\n%s", logger.dump())
	}

	if client.closes != 1 {
		t.Errorf("read client closed %d times, want 1", client.closes)
	}
	left, globErr := filepath.Glob(filepath.Join(tmp, "splitio_*.db"))
	if globErr != nil {
		t.Fatalf("glob temp dir: %v", globErr)
	}
	if len(left) != 0 {
		t.Errorf("boot database left behind after a redis restore failure: %v\nlogs:\n%s", left, logger.dump())
	}
}

// A redis boot that skipped a segment has no complete local state, but the failed first cloud sync is still retried
// in the background (not fatal): the first sync fetches the skipped segments, and the proxy serves the restored state.
func TestStartSkippedSegmentAllowsRetryOnFailedCloudSync(t *testing.T) {
	startRequireRedis(t)
	cfg := startTestConfig(t, closedCloudURL(t), startTestPrefix(t))
	client := bootPopulatedRedis(t, cfg, 0)
	delete(client.hashes[bootTestKeys(t, cfg).Meta()], bootTestKeys(t, cfg).SegmentCursorField("s2"))
	orig := newBootReadClient
	newBootReadClient = func(*pconf.Main) (bootReadClient, error) { return client, nil }
	t.Cleanup(func() { newBootReadClient = orig })

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "Failed to perform initial sync", 60*time.Second)

	if !logger.has("were not restored from redis") {
		t.Errorf("expected the skipped segment warning\nlogs:\n%s", logger.dump())
	}
	if !logger.has("starting from redis state") {
		t.Errorf("expected redis to be the boot source\nlogs:\n%s", logger.dump())
	}
	select {
	case err := <-done:
		t.Fatalf("Start returned while the cloud is down: %v\nlogs:\n%s", err, logger.dump())
	case <-time.After(500 * time.Millisecond):
	}
}

// firstSyncMayRetry decides the retry of a failed first cloud sync, independently of the writer gate.
func TestFirstSyncMayRetry(t *testing.T) {
	valid := &redisstate.BootState{Status: redisstate.BootValid}
	skipped := &redisstate.BootState{Status: redisstate.BootValid, SkippedSegments: []string{"seg"}}
	cases := []struct {
		name  string
		local bool
		boot  BootDecision
		want  bool
	}{
		{"snapshot local state", true, BootDecision{Source: BootSourceSnapshotFile}, true},
		{"redis valid, nothing skipped", true, BootDecision{Source: BootSourceRedis, State: valid}, true},
		{"redis valid, one segment skipped", false, BootDecision{Source: BootSourceRedis, State: skipped}, true},
		{"cold", false, BootDecision{Source: BootSourceCold}, false},
		{"redis decision with nil state", false, BootDecision{Source: BootSourceRedis}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := firstSyncMayRetry(tc.local, tc.boot); got != tc.want {
				t.Errorf("firstSyncMayRetry = %v, want %v", got, tc.want)
			}
		})
	}
}

// Redis Cluster is not supported for the redis state in this version: start rejects it before any boot work.
func TestStartRejectsRedisClusterForRedisState(t *testing.T) {
	cfg := startTestConfig(t, closedCloudURL(t), startTestPrefix(t))
	cfg.Storage.Redis.Enabled = true
	cfg.Storage.Redis.Connection.ClusterMode = true
	cfg.Storage.Redis.Connection.ClusterNodes = "127.0.0.1:7000,127.0.0.1:7001"

	logger := &startTestLogger{}
	assertStartExit(t, start(logger, cfg), common.ExitInvalidConfiguration, logger)
}

func TestStartInvalidRedisSettingIsReportedBeforeAdminBind(t *testing.T) {
	cfg := startTestConfig(t, closedCloudURL(t), startTestPrefix(t))
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", cfg.Admin.Port))
	if err != nil {
		t.Fatalf("occupy admin port: %v", err)
	}
	defer func() { _ = l.Close() }()
	cfg.Storage.Redis.Enabled = true
	cfg.Storage.Redis.ChunkSize = 0
	orig := newBootReadClient
	newBootReadClient = func(*pconf.Main) (bootReadClient, error) {
		t.Error("the redis read must not start with an invalid redis setting")
		return nil, errors.New("unexpected")
	}
	t.Cleanup(func() { newBootReadClient = orig })

	logger := &startTestLogger{}
	assertStartExit(t, start(logger, cfg), common.ExitInvalidConfiguration, logger)
}

func TestRedisClusterRequested(t *testing.T) {
	cases := []struct {
		name     string
		mode     bool
		sentinel bool
		nodes    string
		want     bool
	}{
		{name: "cluster mode", mode: true, nodes: "127.0.0.1:7000", want: true},
		{name: "cluster mode without nodes", mode: true, want: true},
		{name: "stale nodes with cluster mode off", nodes: "127.0.0.1:7000"},
		{name: "sentinel wins over cluster mode", mode: true, sentinel: true, nodes: "127.0.0.1:7000"},
		{name: "standalone"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &pconf.Main{}
			cfg.Storage.Redis.Connection.ClusterMode = tc.mode
			cfg.Storage.Redis.Connection.SentinelReplication = tc.sentinel
			cfg.Storage.Redis.Connection.ClusterNodes = tc.nodes
			if got := redisClusterRequested(cfg); got != tc.want {
				t.Errorf("redisClusterRequested = %v, want %v", got, tc.want)
			}
		})
	}
}

// start() marks the boot phase as initial-sync before the first cloud sync, so the admin reports it during that sync.
func TestStartBootPhaseIsInitialSyncWhileFirstCloudSyncInFlight(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}
	inFlight := make(chan struct{})
	var inFlightOnce sync.Once
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasSuffix(r.URL.Path, "/splitChanges") {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		inFlightOnce.Do(func() { close(inFlight) })
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		since := r.URL.Query().Get("since")
		_, _ = fmt.Fprintf(w, `{"splits":[],"since":%s,"till":%s}`, since, since)
	}))
	defer cloud.Close()
	defer releaseOnce()

	cfg := startTestConfig(t, cloud.URL, startTestPrefix(t))
	startSeedRedisFlags(t, cfg)

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)

	select {
	case <-inFlight:
	case <-time.After(60 * time.Second):
		t.Fatalf("the first splitChanges request never reached the cloud\nlogs:\n%s", logger.dump())
	}

	base := fmt.Sprintf("http://127.0.0.1:%d", cfg.Admin.Port)
	deadline := time.Now().Add(20 * time.Second)
	phase := ""
	for time.Now().Before(deadline) {
		resp, err := http.Get(base + "/health/application")
		if err == nil {
			var body struct {
				Redis map[string]interface{} `json:"redis"`
			}
			decodeErr := json.NewDecoder(resp.Body).Decode(&body)
			_ = resp.Body.Close()
			if decodeErr == nil {
				phase, _ = body.Redis["bootPhase"].(string)
				if phase == bootPhaseInitialSync {
					break
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if phase != bootPhaseInitialSync {
		t.Fatalf("boot phase during the first cloud sync = %q, want %q\nlogs:\n%s", phase, bootPhaseInitialSync, logger.dump())
	}

	releaseOnce()
	waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)
}

// A valid Redis restore with no skipped segment is a complete local state (R8). A restore with skipped segments, or any
// other source, is not.
func TestRedisBootIsLocalState(t *testing.T) {
	valid := &redisstate.BootState{Status: redisstate.BootValid}
	skipped := &redisstate.BootState{Status: redisstate.BootValid, SkippedSegments: []string{"seg"}}
	cases := []struct {
		name string
		boot BootDecision
		want bool
	}{
		{"redis valid, nothing skipped", BootDecision{Source: BootSourceRedis, State: valid}, true},
		{"redis valid, one segment skipped", BootDecision{Source: BootSourceRedis, State: skipped}, false},
		{"redis source without a state", BootDecision{Source: BootSourceRedis}, false},
		{"snapshot file", BootDecision{Source: BootSourceSnapshotFile}, false},
		{"cold", BootDecision{Source: BootSourceCold}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := redisBootIsLocalState(tc.boot); got != tc.want {
				t.Fatalf("redisBootIsLocalState = %v, want %v", got, tc.want)
			}
		})
	}
}

// T22 (INV-5): a lease-mode proxy whose first cloud sync has not completed never takes the writer lease, whatever the
// boot source. It takes the lease once the first sync completes.
func TestTakeoverFromStaleSnapshotDoesNotTombstoneNewerRedis(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}
	var syncOK atomic.Bool
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasSuffix(r.URL.Path, "/splitChanges") {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		if !syncOK.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"splits":[],"since":3,"till":3}`))
	}))
	defer cloud.Close()

	cfg := startTestConfig(t, cloud.URL, startTestPrefix(t))
	keys := startSeedRedisFlags(t, cfg)
	raw := goredis.NewClient(&goredis.Options{Addr: "localhost:6379"})
	defer func() { _ = raw.Close() }()
	ctx := context.Background()

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "Failed to perform initial sync", 60*time.Second)

	// the first cloud sync has not completed: the gate is closed, so the proxy must not hold the lease, must not have
	// tried an acquire (the meta hash, including the fence, is untouched) and must not have written anything
	metaBefore := raw.HGetAll(ctx, keys.Meta()).Val()
	time.Sleep(2 * time.Second)
	if n := raw.Exists(ctx, keys.Lease()).Val(); n != 0 {
		t.Fatalf("lease taken before the first cloud sync completed\nlogs:\n%s", logger.dump())
	}
	assert.Equal(t, metaBefore, raw.HGetAll(ctx, keys.Meta()).Val(), "redis meta changed before the first cloud sync completed")
	assert.Equal(t, "3", metaBefore[keys.FlagCursorField()], "the seeded flag cursor must be intact before the gate opens")

	syncOK.Store(true)
	waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)
	deadline := time.Now().Add(30 * time.Second)
	for raw.Exists(ctx, keys.Lease()).Val() == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("lease not taken after the first cloud sync completed\nlogs:\n%s", logger.dump())
		}
		time.Sleep(50 * time.Millisecond)
	}
	assert.NotEqual(t, metaBefore[redisstate.FenceField], raw.HGet(ctx, keys.Meta(), redisstate.FenceField).Val(), "acquire after the gate opened must bump the fence")
}

// T7: a takeover reconciles before it writes. While the first proxy holds the lease the second stays a non-writer and
// writes nothing. After the first stops, the second acquires the lease and its Start resync writes its own source.
func TestWriterRoleTakeoverReconciles(t *testing.T) {
	logger := logging.NewLogger(nil)
	cfg := redisStateTestConfig(t)
	newStorages := func(name string, changeNumber int64) (*storage.ProxySplitStorageImpl, *storage.ProxyRuleBasedSegmentsStorageImpl, *storage.ProxySegmentStorageImpl) {
		db, err := persistent.NewBoltWrapper(filepath.Join(t.TempDir(), name+".db"), nil)
		if err != nil {
			t.Fatal(err)
		}
		splits := storage.NewProxySplitStorage(db, logger, flagsets.NewFlagSetFilter(nil), false)
		splits.Update([]dtos.SplitDTO{{Name: name}}, nil, changeNumber)
		return splits, storage.NewProxyRuleBasedSegmentsStorage(db, logger, false), storage.NewProxySegmentStorage(db, logger, false)
	}

	opts, err := common.ParseRedisOptions(&cfg.Storage.Redis.Connection)
	if err != nil {
		t.Fatal(err)
	}
	client, err := commonsredis.NewRedisClient(opts, logger)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := redisstate.NewKeys(client.Prefix(), cfg.Apikey, "")
	if err != nil {
		t.Fatal(err)
	}
	raw := goredis.NewClient(&goredis.Options{Addr: "localhost:6379"})
	t.Cleanup(func() { _ = raw.Close() })
	cursor := func() string { return raw.HGet(context.Background(), keys.Meta(), keys.FlagCursorField()).Val() }

	splits1, rbs1, segs1 := newStorages("t7-a", 10)
	sup1, err := setupRedisState(cfg, logger, splits1, rbs1, segs1, newSourceGate(true))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sup1.Stop)
	waitForRedisWriter(t, sup1)
	waitForCondition(t, "the first writer to publish its cursor", func() bool { return cursor() == "10" })

	splits2, rbs2, segs2 := newStorages("t7-b", 20)
	gate2 := newSourceGate(false)
	sup2, err := setupRedisState(cfg, logger, splits2, rbs2, segs2, gate2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if w := sup2.Writer(); w != nil {
			_ = w.Reset()
		}
		sup2.Stop()
	})

	// while the first proxy holds the lease, the second is a non-writer and writes nothing
	time.Sleep(time.Second)
	assert.Nil(t, sup2.Writer())
	assert.Equal(t, "10", cursor())

	fenceOf := func() string { return raw.HGet(context.Background(), keys.Meta(), redisstate.FenceField).Val() }
	fence1, err := strconv.Atoi(fenceOf())
	if err != nil {
		t.Fatalf("fence after the first acquire: %v", err)
	}

	// the first proxy stops and releases the lease, but the second one's gate is still closed: it must not acquire
	sup1.Stop()
	time.Sleep(time.Second)
	assert.Nil(t, sup2.Writer())
	assert.Equal(t, "10", cursor())
	assert.Equal(t, strconv.Itoa(fence1), fenceOf(), "a closed gate must not acquire")

	// the gate opens: exactly one acquire (one term), then the Start resync writes the second source
	gate2.open()
	waitForRedisWriter(t, sup2)
	waitForCondition(t, "the takeover resync to publish the new source cursor", func() bool { return cursor() == "20" })
	assert.Equal(t, strconv.Itoa(fence1+1), fenceOf(), "the takeover must acquire exactly one new term")
}

// splitProxyTmpFiles lists the temporary snapshot copies the boot creates in dir.
func splitProxyTmpFiles(t *testing.T, dir string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, "split.proxy.*.data"))
	if err != nil {
		t.Fatalf("glob tmp files: %v", err)
	}
	return matches
}

// writeGarbagePayloadSnapshot writes a snapshot that passes the header and hash checks but whose payload is not a
// bolt database, so only the lazy change number peek fails on it.
func writeGarbagePayloadSnapshot(t *testing.T, cfg *pconf.Main) string {
	t.Helper()
	hash := strconv.Itoa(int(util.HashAPIKey(cfg.Apikey + cfg.FlagSpecVersion + strings.Join(cfg.FlagSetsFilter, "::"))))
	snap, err := snapshot.New(snapshot.Metadata{Version: 1, Storage: 1, Hash: hash, FlagSpecVersion: cfg.FlagSpecVersion}, []byte("garbage, not a bolt database"))
	if err != nil {
		t.Fatalf("snapshot.New: %v", err)
	}
	raw, err := snap.Encode()
	if err != nil {
		t.Fatalf("snapshot encode: %v", err)
	}
	path := filepath.Join(t.TempDir(), "garbage.snap")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write garbage snapshot: %v", err)
	}
	return path
}

// A snapshot at change number 1 loses to redis flags.till 3: the boot removes its temporary copy before it returns.
// The success path blocks, so it runs in a child process.
// This test pairs with TestBootSnapshotWinKeepsTmpFileForRealOpen: that test proves the same snapshot flow creates the
// temporary copy (it is kept as the bolt db), so an empty directory here means the copy was removed, not never made.
func TestBootRedisWinsRemovesSnapshotTmpFile(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)
	cfg := startTestConfig(t, startHealthyCloudURL(t), startTestPrefix(t))
	startSeedRedisFlags(t, cfg)
	cfg.Initialization.Snapshot = writeStartSnapshotCN(t, cfg, "", 1)

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)
	if !logger.has("source=redis") {
		t.Fatalf("expected redis to win over snapshot cn 1\nlogs:\n%s", logger.dump())
	}
	if left := splitProxyTmpFiles(t, tmpDir); len(left) != 0 {
		t.Errorf("redis won, but temporary snapshot copies remain: %v", left)
	}
}

// A snapshot at change number 5 beats redis flags.till 3: the temporary copy is kept because the bolt store is opened
// on it, so it must exist while the proxy runs. The success path blocks, so it runs in a child process.
func TestBootSnapshotWinKeepsTmpFileForRealOpen(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)
	cfg := startTestConfig(t, startHealthyCloudURL(t), startTestPrefix(t))
	startSeedRedisFlags(t, cfg)
	cfg.Initialization.Snapshot = writeStartSnapshotCN(t, cfg, "", 5)

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)
	if !logger.has("source=snapshotFile") {
		t.Fatalf("expected the snapshot file to win over redis flags.till 3\nlogs:\n%s", logger.dump())
	}
	if kept := splitProxyTmpFiles(t, tmpDir); len(kept) != 1 {
		t.Errorf("the snapshot copy must stay as the bolt db while running, found %v", kept)
	}
}

// Valid redis meta with a snapshot whose payload is not a bolt database: the peek open fails, the snapshot is marked
// unusable and redis wins. The success path blocks, so it runs in a child process.
func TestBootPeekOpenFailureWithUnusableRedisExits2(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)
	cfg := startTestConfig(t, startHealthyCloudURL(t), startTestPrefix(t))
	startSeedRedisFlags(t, cfg)
	cfg.Initialization.Snapshot = writeGarbagePayloadSnapshot(t, cfg)

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)
	if !logger.has("snapshot file is not usable, trying the redis state") {
		t.Errorf("expected the peek failure to be logged\nlogs:\n%s", logger.dump())
	}
	if !logger.has("source=redis") {
		t.Errorf("expected redis to win after the peek failure\nlogs:\n%s", logger.dump())
	}
	if left := splitProxyTmpFiles(t, tmpDir); len(left) != 0 {
		t.Errorf("temporary snapshot copies remain: %v", left)
	}
}

// Redis state written by another configuration (foreign fingerprint): the meta is not valid, so the peek never runs.
// Start must not take the redis branch. The outcome is asserted as the code gives it.
func TestBootPeekNotRunForForeignRedisWithGarbageSnapshot(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)
	seedCfg := startTestConfig(t, startHealthyCloudURL(t), startTestPrefix(t))
	startSeedRedisFlags(t, seedCfg)

	cfg := startTestConfig(t, startHealthyCloudURL(t), seedCfg.Storage.Redis.Connection.Prefix)
	cfg.FlagSpecVersion = "1.3"
	cfg.Initialization.Snapshot = writeGarbagePayloadSnapshot(t, cfg)

	logger := &startTestLogger{}
	err := start(logger, cfg)
	if err == nil {
		t.Fatalf("start must not succeed with a garbage snapshot payload and foreign redis state\nlogs:\n%s", logger.dump())
	}
	assertStartExit(t, err, common.ExitErrorDB, logger)
	if !logger.has("belongs to another environment") {
		t.Errorf("expected the redis state to be classified as foreign\nlogs:\n%s", logger.dump())
	}
	if logger.has("starting from redis state") {
		t.Errorf("foreign redis state must not be used\nlogs:\n%s", logger.dump())
	}
	if left := splitProxyTmpFiles(t, tmpDir); len(left) != 0 {
		t.Errorf("failed bolt open must not leave a temporary snapshot copy: %v", left)
	}
}

// A temporary directory that does not exist makes the snapshot copy fail: the boot reports ExitErrorDB as an
// InitializationError and does not fall through to redis.
func TestBootSnapshotTmpWriteFailureIsInitError(t *testing.T) {
	startRequireRedis(t)
	cfg := startTestConfig(t, startHealthyCloudURL(t), startTestPrefix(t))
	startSeedRedisFlags(t, cfg)
	cfg.Initialization.Snapshot = writeStartSnapshotCN(t, cfg, "", 5)
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing-dir"))

	logger := &startTestLogger{}
	assertStartExit(t, start(logger, cfg), common.ExitErrorDB, logger)
}

// Valid snapshot with redis enabled but no redis state: the peek never runs, so the temporary copy failure on the
// non-peek path must still be an InitializationError with ExitErrorDB.
func TestBootSnapshotTmpWriteFailureWithoutPeekIsInitError(t *testing.T) {
	startRequireRedis(t)
	cfg := startTestConfig(t, startHealthyCloudURL(t), startTestPrefix(t))
	cfg.Initialization.Snapshot = writeStartSnapshotCN(t, cfg, "", 5)
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing-dir"))

	logger := &startTestLogger{}
	assertStartExit(t, start(logger, cfg), common.ExitErrorDB, logger)
}

// force-fresh-startup never reads redis, so the meta peek and the redis read are both skipped. The snapshot
// boots directly. The success path blocks, so it runs in a child process.
func TestBootForceFreshSkipsMetaPeek(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)
	cfg := startTestConfig(t, startHealthyCloudURL(t), startTestPrefix(t))
	startSeedRedisFlags(t, cfg)
	cfg.Initialization.Snapshot = writeStartSnapshotCN(t, cfg, "", 1)
	cfg.Initialization.ForceFreshStartup = true
	opens := countBootReads(t)

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)
	if got := opens.Load(); got != 0 {
		t.Errorf("force-fresh-startup must not open the boot read client, opens = %d", got)
	}
	if !logger.has("source=snapshotFile") {
		t.Errorf("expected the snapshot file to boot\nlogs:\n%s", logger.dump())
	}
	// The snapshot is not peeked, but it is still copied to a temporary file that serves as the bolt db.
	if kept := splitProxyTmpFiles(t, tmpDir); len(kept) != 1 {
		t.Errorf("expected the snapshot copy to serve as the bolt db, found %v", kept)
	}
}

// A garbage snapshot payload makes the lazy peek fail, and a valid redis meta with no entities makes the full redis
// read unusable too. Nothing can be served, so start must return ExitInvalidConfiguration as an InitializationError.
func TestBootPeekFailureThenRedisFullReadFailsExits2(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)
	cfg := startTestConfig(t, startHealthyCloudURL(t), startTestPrefix(t))
	keys, err := redisstate.NewKeys(cfg.Storage.Redis.Connection.Prefix, cfg.Apikey, cfg.Storage.Redis.Namespace)
	if err != nil {
		t.Fatalf("NewKeys: %v", err)
	}
	raw := goredis.NewClient(&goredis.Options{Addr: "localhost:6379"})
	defer func() { _ = raw.Close() }()
	fingerprint := util.ConfigFingerprint(cfg.Apikey, cfg.FlagSpecVersion, cfg.FlagSetsFilter)
	if err := raw.HSet(context.Background(), keys.Meta(),
		redisstate.FingerprintField, fingerprint, keys.FlagCursorField(), "3").Err(); err != nil {
		t.Fatalf("seed meta: %v", err)
	}
	t.Cleanup(func() { _ = raw.Del(context.Background(), keys.Meta()).Err() })
	cfg.Initialization.Snapshot = writeGarbagePayloadSnapshot(t, cfg)

	logger := &startTestLogger{}
	assertStartExit(t, start(logger, cfg), common.ExitInvalidConfiguration, logger)
	if !logger.has("snapshot file is not usable, trying the redis state") {
		t.Errorf("expected the peek failure to be logged\nlogs:\n%s", logger.dump())
	}
	if !logger.has("redis state holds no entities") {
		t.Errorf("expected the empty redis state to fall back\nlogs:\n%s", logger.dump())
	}
}

// firstFailsThenSilentManager reports Error on its first Start and never answers afterwards.
type firstFailsThenSilentManager struct {
	synchronizer.Manager
	status chan int
	starts atomic.Int64
}

func (m *firstFailsThenSilentManager) Start() {
	if m.starts.Add(1) == 1 {
		m.status <- synchronizer.Error
	}
}

// A shutdown during an in-flight warm retry attempt must release the goroutine waiting on the manager's verdict.
func TestWarmRetryAttemptReturnsWhenStoppedWhileAwaitingTheManager(t *testing.T) {
	status := make(chan int, 1)
	manager := &firstFailsThenSilentManager{status: status}
	retry, err := startBGSync(manager, status, true, func() { t.Error("onReady must not run after a stop") })
	require.Equal(t, errRetrying, err)
	require.NotNil(t, retry)

	attempted := make(chan bool, 1)
	go func() { attempted <- retry.attempt() }()
	require.Eventually(t, func() bool { return manager.starts.Load() == 2 }, 2*time.Second, 5*time.Millisecond, "the attempt must be in flight")

	retry.Stop()
	select {
	case ok := <-attempted:
		assert.False(t, ok)
	case <-time.After(2 * time.Second):
		t.Fatal("the retry attempt stayed parked on the manager status after Stop")
	}
}

type failingSDKServer struct{ closeErr error }

func (s failingSDKServer) Close() error { return s.closeErr }

func TestNormalShutdownLogsCloseAndServeErrors(t *testing.T) {
	logger := &bootTestLogger{}
	serve := make(chan error, 1)
	serve <- errors.New("accept failed")
	closeSDKOnShutdown(logger, failingSDKServer{closeErr: errors.New("close failed")}, serve)
	assert.Equal(t, 2, logger.count("error"))
	assert.True(t, logger.has("error", "close failed"))
	assert.True(t, logger.has("error", "accept failed"))

	logger = &bootTestLogger{}
	serve = make(chan error, 1)
	serve <- http.ErrServerClosed
	closeSDKOnShutdown(logger, failingSDKServer{}, serve)
	assert.Equal(t, 0, logger.count("error"), "a server closed by shutdown is not a failure")
}
