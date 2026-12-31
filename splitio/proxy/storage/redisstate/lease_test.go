package redisstate

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	goredis "github.com/redis/go-redis/v9"
	config "github.com/splitio/go-split-commons/v10/conf"
)

// leaseTestTTL is short so the expiry tests stay fast; only the tests that need expiry sleep.
const leaseTestTTL = 300 * time.Millisecond

// newLeaseTestEnv returns a lease client and the keys of a private prefix on the Redis at localhost:6379. Keys of the
// prefix are wiped before the test and at cleanup. Skips (or fails in CI) when Redis is not reachable.
func newLeaseTestEnv(t *testing.T) (*LeaseClient, Keys) {
	t.Helper()
	requireRedis(t)
	prefix := "lease-" + t.Name()
	cfg := &config.RedisConfig{Host: "localhost", Port: 6379, Database: 0, Network: "tcp", Prefix: prefix}
	lc, err := NewLeaseClient(cfg)
	require.NoError(t, err)
	wipe := func() { _ = lc.client.Eval(context.Background(), realRedisWipeScript, nil, prefix+".*").Err() }
	wipe()
	t.Cleanup(func() {
		wipe()
		_ = lc.Close()
	})
	keys, err := NewKeys(prefix, "lease-key", "")
	require.NoError(t, err)
	return lc, keys
}

// TestLeaseAcquireOnlyOneWins covers T1: one owner holds the lease, a second owner is refused, renew and release work for
// the holder, and the lease is free again after release.
func TestLeaseAcquireOnlyOneWins(t *testing.T) {
	lc, keys := newLeaseTestEnv(t)
	ctx := context.Background()

	tokenA, err := lc.Acquire(ctx, keys, "owner-a", "fp", time.Minute, false, false)
	require.NoError(t, err)
	assert.Equal(t, int64(1), tokenA)

	contended, err := lc.AcquireDetailed(ctx, keys, "owner-b", "fp", time.Minute, false, false)
	assert.ErrorIs(t, err, ErrLeaseHeld)
	assert.Equal(t, "owner-a", contended.Owner)
	assert.Zero(t, contended.Token)

	fence, err := lc.Renew(ctx, keys, "owner-a", time.Minute)
	require.NoError(t, err)
	assert.Equal(t, tokenA, fence)

	require.NoError(t, lc.Release(ctx, keys, "owner-a", tokenA))
	assert.Equal(t, int64(0), lc.client.Exists(ctx, keys.Lease()).Val())

	tokenB, err := lc.Acquire(ctx, keys, "owner-b", "fp", time.Minute, false, false)
	require.NoError(t, err)
	assert.Equal(t, tokenA+1, tokenB)
}

func TestSchemaMissingIsVersionOne(t *testing.T) {
	for _, tc := range []struct {
		name   string
		legacy bool
	}{
		{name: "fresh"},
		{name: "legacy", legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lc, keys := newLeaseTestEnv(t)
			ctx := context.Background()
			if tc.legacy {
				require.NoError(t, lc.client.HSet(ctx, keys.Meta(), FingerprintField, "fp").Err())
			}

			token, err := lc.Acquire(ctx, keys, "owner-a", "fp", time.Minute, true, false)
			require.NoError(t, err)
			assert.Positive(t, token)
			schema, err := lc.client.HGet(ctx, keys.Meta(), SchemaField).Result()
			require.NoError(t, err)
			assert.Equal(t, SchemaVersion, schema)
		})
	}
}

func TestAcquireRefusesUnsupportedSchema(t *testing.T) {
	for _, schema := range []string{"2", "x"} {
		for _, forceFresh := range []bool{false, true} {
			t.Run(fmt.Sprintf("schema=%s/force-fresh=%t", schema, forceFresh), func(t *testing.T) {
				lc, keys := newLeaseTestEnv(t)
				ctx := context.Background()
				require.NoError(t, lc.client.HSet(ctx, keys.Meta(), FingerprintField, "fp", SchemaField, schema).Err())
				beforeSize := lc.client.DBSize(ctx).Val()
				beforeMeta := lc.client.HGetAll(ctx, keys.Meta()).Val()

				_, err := lc.Acquire(ctx, keys, "owner-a", "fp", time.Minute, true, forceFresh)

				assert.ErrorIs(t, err, ErrSchemaUnsupported)
				assert.Equal(t, beforeSize, lc.client.DBSize(ctx).Val())
				assert.Equal(t, beforeMeta, lc.client.HGetAll(ctx, keys.Meta()).Val())
				assert.Zero(t, lc.client.Exists(ctx, keys.Lease()).Val())
			})
		}
	}
}

func TestAcquireRefusesCombinedForeignStateWithForceFresh(t *testing.T) {
	lc, keys := newLeaseTestEnv(t)
	ctx := context.Background()
	require.NoError(t, lc.client.HSet(ctx, keys.Meta(), FingerprintField, "foreign", SchemaField, "2").Err())
	beforeKeys, beforeErr := lc.client.Keys(ctx, keys.prefix+".*").Result()
	require.NoError(t, beforeErr)
	beforeMeta := lc.client.HGetAll(ctx, keys.Meta()).Val()
	unrelatedKey := "unrelated-" + t.Name()
	require.NoError(t, lc.client.Set(ctx, unrelatedKey, "value", 0).Err())
	t.Cleanup(func() { require.NoError(t, lc.client.Del(context.Background(), unrelatedKey).Err()) })

	_, err := lc.Acquire(ctx, keys, "owner-a", "fp", time.Minute, true, true)

	assert.ErrorIs(t, err, ErrSchemaUnsupported)
	afterKeys, afterErr := lc.client.Keys(ctx, keys.prefix+".*").Result()
	require.NoError(t, afterErr)
	assert.ElementsMatch(t, beforeKeys, afterKeys, "acquisition must not change this test's keys")
	assert.Equal(t, beforeMeta, lc.client.HGetAll(ctx, keys.Meta()).Val())
	assert.Zero(t, lc.client.Exists(ctx, keys.Lease()).Val())
}

// TestLeaseCallBoundHungCall covers T3: a lease call against a server that accepts and never replies returns an error
// within about LeaseCallBound, not within the connection timeouts. No Redis is needed.
func TestLeaseCallBoundHungCall(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var mu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
		}
	}()

	port := ln.Addr().(*net.TCPAddr).Port
	cfg := &config.RedisConfig{Host: "127.0.0.1", Port: port, Database: 0, Network: "tcp", Prefix: "lease-hung"}
	lc, err := NewLeaseClient(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = lc.Close() })
	keys, err := NewKeys("lease-hung", "lease-key", "")
	require.NoError(t, err)

	start := time.Now()
	_, err = lc.Acquire(context.Background(), keys, "owner-a", "fp", time.Minute, false, false)
	elapsed := time.Since(start)
	require.Error(t, err)
	assert.Less(t, elapsed, LeaseCallBound+time.Second)
}

// TestLeaseExpiryAllowsTakeover covers T3: after the lease expires another owner takes it with a higher token, and while
// that owner holds the lease the expired holder is refused with ErrLeaseHeld.
func TestLeaseExpiryAllowsTakeover(t *testing.T) {
	lc, keys := newLeaseTestEnv(t)
	ctx := context.Background()

	tokenA, err := lc.Acquire(ctx, keys, "owner-a", "fp", leaseTestTTL, false, false)
	require.NoError(t, err)
	time.Sleep(leaseTestTTL + 100*time.Millisecond)

	tokenB, err := lc.Acquire(ctx, keys, "owner-b", "fp", time.Minute, false, false)
	require.NoError(t, err)
	assert.Greater(t, tokenB, tokenA)

	_, err = lc.Acquire(ctx, keys, "owner-a", "fp", time.Minute, false, false)
	assert.ErrorIs(t, err, ErrLeaseHeld)
}

// TestLeaseRenewOwnerMismatch covers T4: renew by a non-owner returns ErrLeaseLost and does not extend the lease.
func TestLeaseRenewOwnerMismatch(t *testing.T) {
	lc, keys := newLeaseTestEnv(t)
	ctx := context.Background()

	_, err := lc.Acquire(ctx, keys, "owner-a", "fp", time.Minute, false, false)
	require.NoError(t, err)

	_, err = lc.Renew(ctx, keys, "owner-b", time.Minute)
	assert.ErrorIs(t, err, ErrLeaseLost)
	_, err = lc.Renew(ctx, keys, "owner-a", time.Minute)
	assert.NoError(t, err)
}

// TestFailoverLostLeaseAndFenceStaleReleaseIsNoop covers T8 (lease side): after the lease and the fence are lost, a new
// acquire gets a token of at least 1, and the stale owner's release does not delete the new owner's lease.
func TestFailoverLostLeaseAndFenceStaleReleaseIsNoop(t *testing.T) {
	lc, keys := newLeaseTestEnv(t)
	ctx := context.Background()

	staleToken, err := lc.Acquire(ctx, keys, "owner-a", "fp", time.Minute, false, false)
	require.NoError(t, err)
	require.NoError(t, lc.client.Del(ctx, keys.Lease()).Err())
	require.NoError(t, lc.client.HDel(ctx, keys.Meta(), FenceField).Err())

	tokenB, err := lc.Acquire(ctx, keys, "owner-b", "fp", time.Minute, false, false)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, tokenB, int64(1))

	require.NoError(t, lc.Release(ctx, keys, "owner-a", staleToken))
	assert.Equal(t, "owner-b", lc.client.Get(ctx, keys.Lease()).Val())
}

// TestLeaseAcquireWritesFingerprint covers T15 (lease side): an acquire on an empty namespace writes the fingerprint, so
// readers never see a meta hash without it.
func TestLeaseAcquireWritesFingerprint(t *testing.T) {
	lc, keys := newLeaseTestEnv(t)
	ctx := context.Background()

	_, err := lc.Acquire(ctx, keys, "owner-a", "fp-mine", time.Minute, false, false)
	require.NoError(t, err)
	assert.Equal(t, "fp-mine", lc.client.HGet(ctx, keys.Meta(), FingerprintField).Val())
}

// TestLeaseAcquireHeldLeaseWritesNothingWhenFingerprintAbsent covers PR review comment 1: a non-holder that loses the
// lease race against a meta hash without a fingerprint leaves the meta unchanged and does not stamp its fingerprint.
func TestLeaseAcquireHeldLeaseWritesNothingWhenFingerprintAbsent(t *testing.T) {
	lc, keys := newLeaseTestEnv(t)
	ctx := context.Background()
	require.NoError(t, lc.client.HSet(ctx, keys.Meta(), FenceField, 5).Err())
	require.NoError(t, lc.client.Set(ctx, keys.Lease(), "owner-a", time.Minute).Err())

	result, err := lc.AcquireDetailed(ctx, keys, "owner-b", "fp-other", time.Minute, true, false)
	assert.ErrorIs(t, err, ErrLeaseHeld)
	assert.Equal(t, "owner-a", result.Owner)
	assert.Equal(t, map[string]string{FenceField: "5"}, lc.client.HGetAll(ctx, keys.Meta()).Val())
	assert.Equal(t, "owner-a", lc.client.Get(ctx, keys.Lease()).Val())
}

// TestLeaseAcquireRefusesForeignFingerprint covers T16: a foreign fingerprint is refused with ErrEnvironmentMismatch when
// forceFresh is 0, and the lease key is not created.
func TestLeaseAcquireRefusesForeignFingerprint(t *testing.T) {
	lc, keys := newLeaseTestEnv(t)
	ctx := context.Background()
	require.NoError(t, lc.client.HSet(ctx, keys.Meta(), FingerprintField, "fp-other", FenceField, 5).Err())

	_, err := lc.Acquire(ctx, keys, "owner-a", "fp-mine", time.Minute, false, false)
	assert.ErrorIs(t, err, ErrEnvironmentMismatch)
	assert.Equal(t, int64(0), lc.client.Exists(ctx, keys.Lease()).Val())
	assert.Equal(t, "fp-other", lc.client.HGet(ctx, keys.Meta(), FingerprintField).Val())
}

// TestLeaseAcquireForceFreshTakesForeignFingerprint covers the forceFresh exception of T14 and D2: with forceFresh 1 a
// foreign fingerprint is taken over, the fence is bumped, and the fingerprint is NOT written by the acquire.
func TestLeaseAcquireForceFreshTakesForeignFingerprint(t *testing.T) {
	lc, keys := newLeaseTestEnv(t)
	ctx := context.Background()
	require.NoError(t, lc.client.HSet(ctx, keys.Meta(), FingerprintField, "fp-other", FenceField, 5).Err())

	token, err := lc.Acquire(ctx, keys, "owner-a", "fp-mine", time.Minute, false, true)
	require.NoError(t, err)
	assert.Equal(t, int64(6), token)
	assert.Equal(t, "fp-other", lc.client.HGet(ctx, keys.Meta(), FingerprintField).Val())
}

// TestAcquireRetryAfterLostReplySameToken covers T18 and T25: a same-term retry returns the same token while the lease
// key exists for the owner, newTerm bumps it, an expired lease bumps it, and a wrong-type meta key takes no lease.
func TestAcquireRetryAfterLostReplySameToken(t *testing.T) {
	lc, keys := newLeaseTestEnv(t)
	ctx := context.Background()

	token, err := lc.Acquire(ctx, keys, "owner-a", "fp", time.Minute, false, false)
	require.NoError(t, err)
	assert.Equal(t, int64(1), token)

	retry, err := lc.Acquire(ctx, keys, "owner-a", "fp", time.Minute, false, false)
	require.NoError(t, err)
	assert.Equal(t, token, retry)

	newTerm, err := lc.Acquire(ctx, keys, "owner-a", "fp", time.Minute, true, false)
	require.NoError(t, err)
	assert.Equal(t, token+1, newTerm)

	require.NoError(t, lc.client.Del(ctx, keys.Lease()).Err())
	afterRelease, err := lc.Acquire(ctx, keys, "owner-a", "fp", time.Minute, false, false)
	require.NoError(t, err)
	assert.Equal(t, newTerm+1, afterRelease)

	// A wrong-type meta key is refused before any lease is written.
	require.NoError(t, lc.client.Del(ctx, keys.Lease(), keys.Meta()).Err())
	require.NoError(t, lc.client.Set(ctx, keys.Meta(), "not-a-hash", 0).Err())
	_, err = lc.Acquire(ctx, keys, "owner-c", "fp", time.Minute, false, false)
	assert.ErrorContains(t, err, MetaWrongTypeMarker)
	assert.Equal(t, int64(0), lc.client.Exists(ctx, keys.Lease()).Val())
}

// TestLeaseAcquireBadArgs covers T19 and FL-16: a non-integer ttl is refused with PROXY_BAD_ARGS. The Go API takes a
// Duration, so the script is called directly with the raw argument.
func TestLeaseAcquireBadArgs(t *testing.T) {
	lc, keys := newLeaseTestEnv(t)
	ctx := context.Background()

	err := lc.client.Eval(ctx, AcquireScript, []string{keys.Lease(), keys.Meta()}, "owner-a", "fp", "1.5", "0", "0").Err()
	assert.ErrorContains(t, err, BadArgsMarker)
	assert.Equal(t, int64(0), lc.client.Exists(ctx, keys.Lease()).Val())
}

// TestLeaseReleaseOnlyOwnerAndToken covers T20 and FL-22: release deletes the lease only for the owner at the stored
// token. A wrong token or another owner leaves the lease in place.
func TestLeaseReleaseOnlyOwnerAndToken(t *testing.T) {
	lc, keys := newLeaseTestEnv(t)
	ctx := context.Background()

	token, err := lc.Acquire(ctx, keys, "owner-a", "fp", time.Minute, false, false)
	require.NoError(t, err)

	require.NoError(t, lc.Release(ctx, keys, "owner-a", token+1))
	require.NoError(t, lc.Release(ctx, keys, "owner-b", token))
	assert.Equal(t, int64(1), lc.client.Exists(ctx, keys.Lease()).Val())

	require.NoError(t, lc.Release(ctx, keys, "owner-a", token))
	assert.Equal(t, int64(0), lc.client.Exists(ctx, keys.Lease()).Val())
}

// TestNewLeaseClientOptions covers T28 and T30: the lease client overrides the timeouts to LeaseCallBound and disables
// retries whatever the connection config says, keeps the same addresses as the reader, and rejects cluster mode.
func TestNewLeaseClientOptions(t *testing.T) {
	cfg := &config.RedisConfig{Host: "redis.local", Port: 6380, Database: 0, Network: "tcp", Prefix: "p",
		DialTimeout: 30, ReadTimeout: 30, WriteTimeout: 30, MaxRetries: 5}

	opts, err := leaseOptions(cfg)
	require.NoError(t, err)
	assert.Equal(t, LeaseCallBound, opts.DialTimeout)
	assert.Equal(t, LeaseCallBound, opts.ReadTimeout)
	assert.Equal(t, LeaseCallBound, opts.WriteTimeout)
	assert.Equal(t, -1, opts.MaxRetries)
	assert.True(t, opts.ContextTimeoutEnabled)

	readOpts, _, err := universalOptions(cfg)
	require.NoError(t, err)
	assert.Equal(t, readOpts.Addrs, opts.Addrs)

	_, err = leaseOptions(&config.RedisConfig{ClusterNodes: []string{"a:1"}})
	assert.ErrorIs(t, err, ErrInvalidReadConfig)
	_, err = leaseOptions(nil)
	assert.ErrorIs(t, err, ErrInvalidReadConfig)
}

func TestDecodeAcquireReplyRejectsMalformedValues(t *testing.T) {
	for name, reply := range map[string][]interface{}{
		"wrong length":         {int64(1), int64(1)},
		"token type":           {"1", int64(1), "owner-a"},
		"acquired type":        {int64(1), true, "owner-a"},
		"owner type":           {int64(1), int64(1), 123},
		"empty owner":          {int64(1), int64(1), ""},
		"bad acquired flag":    {int64(1), int64(2), "owner-a"},
		"nonpositive token":    {int64(0), int64(1), "owner-a"},
		"wrong acquired owner": {int64(1), int64(1), "owner-b"},
		"held with token":      {int64(1), int64(0), "owner-b"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := decodeAcquireReply(reply, "owner-a")
			assert.Error(t, err)
			assert.NotErrorIs(t, err, ErrLeaseHeld)
		})
	}
}

func TestAcquireErrorClassesReadOnly(t *testing.T) {
	readOnly := wtRedisReply("READONLY You can't write against a read only replica")
	err := acquireError(readOnly)
	assert.ErrorIs(t, err, ErrLeaseReadOnly)
	assert.ErrorIs(t, err, readOnly, "the Redis reply stays in the chain")

	wrapped := acquireError(wtRedisReply("ERR user_script:1: READONLY You can't write against a read only replica. script: abc, on @user_script:1."))
	assert.ErrorIs(t, wrapped, ErrLeaseReadOnly, "a READONLY inside the Lua wrapper counts too")

	other := acquireError(errors.New("connection refused"))
	assert.NotErrorIs(t, other, ErrLeaseReadOnly)
	assert.Contains(t, other.Error(), "lease acquire")

	assert.ErrorIs(t, acquireError(errors.New(EnvMismatchMarker)), ErrEnvironmentMismatch)
	assert.ErrorIs(t, acquireError(errors.New(SchemaUnsupportedMarker)), ErrSchemaUnsupported)
}

func TestLeaseConfigGet(t *testing.T) {
	lc, _ := newLeaseTestEnv(t)

	policy, err := lc.ConfigGet("maxmemory-policy")
	require.NoError(t, err)
	assert.NotEmpty(t, policy, "Redis reports a maxmemory-policy")

	unknown, err := lc.ConfigGet("no-such-parameter")
	require.NoError(t, err)
	assert.Empty(t, unknown)

	require.NoError(t, lc.Close())
	_, err = lc.ConfigGet("maxmemory-policy")
	assert.Error(t, err, "a failed call is reported so the writer treats the policy as unknown")
}

// TestLeaseAcquireRejectsCorruptFenceBeforeWrites refuses a stored fence that is not an integer before the acquire
// script writes the fingerprint, the schema or the lease, on both the reuse and the fence bump paths.
func TestLeaseAcquireRejectsCorruptFenceBeforeWrites(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fence   string
		lease   bool
		newTerm bool
	}{
		{name: "same owner reuse", fence: "not-a-number", lease: true, newTerm: false},
		{name: "fence bump", fence: "not-a-number", lease: false, newTerm: true},
		{name: "zero fence same owner reuse", fence: "0", lease: true, newTerm: false},
		{name: "negative fence same owner reuse", fence: "-1", lease: true, newTerm: false},
		{name: "negative fence bump", fence: "-1", lease: false, newTerm: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lc, keys := newLeaseTestEnv(t)
			ctx := context.Background()
			require.NoError(t, lc.client.HSet(ctx, keys.Meta(), "fence", tc.fence).Err())
			if tc.lease {
				require.NoError(t, lc.client.Set(ctx, keys.Lease(), "owner-a", time.Hour).Err())
			}
			beforeKeys, err := lc.client.Keys(ctx, keys.prefix+".*").Result()
			require.NoError(t, err)
			beforeMeta := lc.client.HGetAll(ctx, keys.Meta()).Val()
			beforeLease := lc.client.Get(ctx, keys.Lease()).Val()

			_, err = lc.Acquire(ctx, keys, "owner-a", "fp", time.Minute, tc.newTerm, false)

			assert.ErrorContains(t, err, FenceInvalidMarker)
			afterKeys, err := lc.client.Keys(ctx, keys.prefix+".*").Result()
			require.NoError(t, err)
			assert.ElementsMatch(t, beforeKeys, afterKeys, "a corrupt fence must not create or delete keys")
			assert.Equal(t, beforeMeta, lc.client.HGetAll(ctx, keys.Meta()).Val(), "a corrupt fence must not change meta")
			assert.Equal(t, beforeLease, lc.client.Get(ctx, keys.Lease()).Val(), "a corrupt fence must not change the lease")
			if tc.lease {
				assert.Greater(t, lc.client.PTTL(ctx, keys.Lease()).Val(), 30*time.Minute, "a corrupt fence must not change the lease ttl")
			}
		})
	}
}

func TestLeaseZScoresOmitsMissingMembersAndReportsWrongType(t *testing.T) {
	lc, keys := newLeaseTestEnv(t)
	ctx := context.Background()
	key := keys.FlagIndex()
	require.NoError(t, lc.client.ZAdd(ctx, key, goredis.Z{Member: "present", Score: 7}).Err())

	scores, err := lc.ZScores(key, []string{"present", "missing"})
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{"present": 7}, scores)

	wrongType := keys.RuleBasedSegmentIndex()
	require.NoError(t, lc.client.Set(ctx, wrongType, "not-a-sorted-set", 0).Err())
	scores, err = lc.ZScores(wrongType, []string{"member"})
	require.Error(t, err)
	assert.Nil(t, scores)
	assert.ErrorContains(t, err, "zscore "+wrongType)
	assert.ErrorContains(t, err, "WRONGTYPE")
}
