package storage

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	config "github.com/splitio/go-split-commons/v10/conf"
	commonsredis "github.com/splitio/go-split-commons/v10/storage/redis"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/flagsets"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	bolt "go.etcd.io/bbolt"
)

func TestRedisStateSource(t *testing.T) {
	logger := logging.NewLogger(nil)
	dbw, err := persistent.NewBoltWrapper(filepath.Join(t.TempDir(), "state.db"), nil)
	require.Nil(t, err)

	splits := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), false)
	rbs := NewProxyRuleBasedSegmentsStorage(dbw, logger, false)
	segments := NewProxySegmentStorage(dbw, logger, false)

	splits.Update([]dtos.SplitDTO{{Name: "f1", ChangeNumber: 3, Status: "ACTIVE", TrafficTypeName: "ttt"}},
		[]dtos.SplitDTO{{Name: "f2", ChangeNumber: 4, Status: "ARCHIVED", TrafficTypeName: "ttt"}}, 4)
	assert.Nil(t, rbs.Update([]dtos.RuleBasedSegmentDTO{{Name: "rb1", ChangeNumber: 5, Status: "ACTIVE"}}, nil, 5))
	assert.Nil(t, segments.Update("seg", set.NewSet("a", "b"), set.NewSet("c"), 7))

	source := NewRedisStateSource(splits, rbs, segments)
	var _ redisstate.Source = source

	flags, cn, err := source.Flags()
	require.Nil(t, err)
	assert.Equal(t, int64(4), cn)
	names := make([]string, 0, len(flags))
	for _, f := range flags {
		names = append(names, f.Name)
	}
	assert.ElementsMatch(t, []string{"f1", "f2"}, names)

	rbDTOs, rbCN, err := source.RuleBasedSegments()
	require.Nil(t, err)
	assert.Equal(t, int64(5), rbCN)
	require.Len(t, rbDTOs, 1)
	assert.Equal(t, "rb1", rbDTOs[0].Name)

	var states []redisstate.SegmentState
	err = source.Segments(func(s redisstate.SegmentState) error {
		states = append(states, s)
		return nil
	})
	require.Nil(t, err)
	require.Len(t, states, 1)
	assert.Equal(t, "seg", states[0].Name)
	assert.Equal(t, int64(7), states[0].ChangeNumber)
	assert.Equal(t, map[string]int64{"a": 7, "b": 7}, states[0].Active)
	assert.Equal(t, map[string]int64{"c": 7}, states[0].Removed)
}

func TestRedisStateSourceOmitsPendingAndRebuiltSegments(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dbw.Discard() })
	logger := logging.NewLogger(nil)
	splits := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), false)
	rbs := NewProxyRuleBasedSegmentsStorage(dbw, logger, false)
	segments := NewProxySegmentStorage(dbw, logger, false)
	require.NoError(t, segments.Update("healthy", set.NewSet("k"), set.NewSet(), 10))
	require.NoError(t, segments.MarkPending("pending"))
	require.NoError(t, segments.MarkPending("rebuilt"))
	require.NoError(t, segments.ReplaceRecovered("rebuilt", map[string]int64{"new": 200}, 200))

	source := NewRedisStateSource(splits, rbs, segments)
	var names []string
	require.NoError(t, source.Segments(func(state redisstate.SegmentState) error {
		names = append(names, state.Name)
		return nil
	}))
	assert.Equal(t, []string{"healthy"}, names)

	writer := &recordingSegmentWriter{}
	segments.WithRedisWriter(writer)
	require.NoError(t, segments.Update("rebuilt", set.NewSet("later"), set.NewSet(), 201))
	assert.Zero(t, writer.calls, "post-rebuild deltas must not overwrite retained Redis history")
}

type rebuildGateDB struct {
	persistent.DBWrapper
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *rebuildGateDB) View(f func(*bolt.Tx) error) error {
	if w.armed.CompareAndSwap(true, false) {
		w.once.Do(func() { close(w.entered) })
		<-w.release
	}
	return w.DBWrapper.View(f)
}

func TestRedisStateSourceRebuildBetweenEnumerationAndFetchIsOmitted(t *testing.T) {
	base, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = base.Discard() })
	db := &rebuildGateDB{DBWrapper: base, entered: make(chan struct{}), release: make(chan struct{})}
	logger := logging.NewLogger(nil)
	splits := NewProxySplitStorage(db, logger, flagsets.NewFlagSetFilter(nil), false)
	rbs := NewProxyRuleBasedSegmentsStorage(db, logger, false)
	segments := NewProxySegmentStorage(db, logger, false)
	require.NoError(t, segments.Update("rebuilt", set.NewSet("old"), set.NewSet("removed"), 150))
	source := NewRedisStateSource(splits, rbs, segments)

	db.armed.Store(true)
	visited := make(chan []string, 1)
	errCh := make(chan error, 1)
	go func() {
		var names []string
		err := source.Segments(func(state redisstate.SegmentState) error {
			names = append(names, state.Name)
			return nil
		})
		visited <- names
		errCh <- err
	}()
	<-db.entered
	require.NoError(t, segments.MarkPending("rebuilt"))
	require.NoError(t, segments.ReplaceRecovered("rebuilt", map[string]int64{"new": 200}, 200))
	close(db.release)
	require.NoError(t, <-errCh)
	assert.Empty(t, <-visited, "a full-only rebuild must not reach the Redis visitor after enumeration")

	require.NoError(t, segments.Update("healthy", set.NewSet("k"), set.NewSet(), 10))
	var healthy []string
	require.NoError(t, source.Segments(func(state redisstate.SegmentState) error {
		healthy = append(healthy, state.Name)
		return nil
	}))
	assert.Equal(t, []string{"healthy"}, healthy, "an unrelated healthy segment still reaches Redis")
}

type automaticResyncGateSource struct {
	*RedisStateSource
	db     *rebuildGateDB
	arm    atomic.Bool
	passes atomic.Int64
}

func (s *automaticResyncGateSource) Segments(visit func(redisstate.SegmentState) error) error {
	if s.arm.CompareAndSwap(true, false) {
		s.db.armed.Store(true)
	}
	err := s.RedisStateSource.Segments(visit)
	s.passes.Add(1)
	return err
}

func TestRedisResyncDuringRebuildRetainsHistoryAndMirrorsHealthySegment(t *testing.T) {
	ctx := context.Background()
	prefix := fmt.Sprintf("t-redissource-%d", time.Now().UnixNano())
	admin := goredis.NewClient(&goredis.Options{Addr: "localhost:6379"})
	t.Cleanup(func() { _ = admin.Close() })
	require.NoError(t, admin.Ping(ctx).Err())
	t.Cleanup(func() {
		keys, err := admin.Keys(ctx, prefix+".*").Result()
		if err == nil && len(keys) > 0 {
			_ = admin.Del(ctx, keys...).Err()
		}
	})

	base, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = base.Discard() })
	db := &rebuildGateDB{DBWrapper: base, entered: make(chan struct{}), release: make(chan struct{})}
	logger := logging.NewLogger(nil)
	splits := NewProxySplitStorage(db, logger, flagsets.NewFlagSetFilter(nil), false)
	rbs := NewProxyRuleBasedSegmentsStorage(db, logger, false)
	segments := NewProxySegmentStorage(db, logger, false)
	require.NoError(t, segments.Update("rebuilt", set.NewSet("old"), set.NewSet("removed"), 150))
	splits.Update([]dtos.SplitDTO{{
		Name: "uses-segments", ChangeNumber: 1, Status: "ACTIVE", TrafficTypeName: "user",
		Conditions: []dtos.ConditionDTO{{MatcherGroup: dtos.MatcherGroupDTO{Matchers: []dtos.MatcherDTO{
			{UserDefinedSegment: &dtos.UserDefinedSegmentMatcherDataDTO{SegmentName: "rebuilt"}},
			{UserDefinedSegment: &dtos.UserDefinedSegmentMatcherDataDTO{SegmentName: "healthy"}},
		}}}},
	}}, nil, 1)
	source := &automaticResyncGateSource{RedisStateSource: NewRedisStateSource(splits, rbs, segments), db: db}

	cfg := &config.RedisConfig{Host: "localhost", Port: 6379, Database: 0, Network: "tcp", Prefix: prefix}
	client, err := commonsredis.NewRedisClient(cfg, logger)
	require.NoError(t, err)
	keys, err := redisstate.NewKeys(client.Prefix(), "redis-source-key", "")
	require.NoError(t, err)
	require.NoError(t, admin.Set(ctx, keys.Lease(), "owner", 0).Err())
	require.NoError(t, admin.HSet(ctx, keys.Meta(), "fence", 1).Err())
	opts := redisstate.DefaultOptions()
	opts.Owner, opts.Token = "owner", 1
	writer, err := redisstate.NewWriter(client, keys, "redis-source-fp", opts, logger)
	require.NoError(t, err)
	require.NoError(t, writer.Start(source))
	t.Cleanup(writer.Stop)
	require.Eventually(t, func() bool { return source.passes.Load() == 1 && writer.Status().PendingChanges == 0 }, 10*time.Second, 20*time.Millisecond)
	cursor, err := admin.HGet(ctx, keys.Meta(), keys.SegmentCursorField("rebuilt")).Int64()
	require.NoError(t, err)
	require.Equal(t, int64(150), cursor)

	source.arm.Store(true)
	writer.RequestResync()
	select {
	case <-db.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("resync did not reach the gated segment record read")
	}
	require.NoError(t, segments.MarkPending("rebuilt"))
	require.NoError(t, segments.ReplaceRecovered("rebuilt", map[string]int64{"new": 200}, 200))
	close(db.release)
	require.Eventually(t, func() bool { return source.passes.Load() == 2 && writer.Status().PendingChanges == 0 }, 10*time.Second, 20*time.Millisecond)

	cursor, err = admin.HGet(ctx, keys.Meta(), keys.SegmentCursorField("rebuilt")).Int64()
	require.NoError(t, err)
	assert.Equal(t, int64(150), cursor, "a full-only rebuild must not advance Redis")
	removed, err := admin.ZScore(ctx, keys.SegmentTombstones("rebuilt"), "removed").Result()
	require.NoError(t, err)
	assert.Equal(t, float64(150), removed, "the retained Redis removal survives the rebuild")
	active, err := admin.ZScore(ctx, keys.SegmentActive("rebuilt"), "old").Result()
	require.NoError(t, err)
	assert.Equal(t, float64(150), active)
	assert.ErrorIs(t, admin.ZScore(ctx, keys.SegmentActive("rebuilt"), "new").Err(), goredis.Nil)

	require.NoError(t, segments.Update("healthy", set.NewSet("mirrored"), set.NewSet(), 11))
	writer.RequestResync()
	require.Eventually(t, func() bool { return source.passes.Load() == 3 && writer.Status().PendingChanges == 0 }, 10*time.Second, 20*time.Millisecond)
	healthyCursor, err := admin.HGet(ctx, keys.Meta(), keys.SegmentCursorField("healthy")).Int64()
	require.NoError(t, err)
	assert.Equal(t, int64(11), healthyCursor)

	readClient, err := redisstate.NewReadClient(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = readClient.Close() })
	reader, err := redisstate.NewReader(readClient, keys, "redis-source-fp")
	require.NoError(t, err)
	restored := make(map[string]redisstate.SegmentState)
	state, err := reader.Read(ctx, func(segment redisstate.SegmentState) error {
		restored[segment.Name] = segment
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, redisstate.BootValid, state.Status, state.Reason)
	assert.Empty(t, state.SkippedSegments)
	assert.Equal(t, int64(150), state.SegmentCursors["rebuilt"])
	assert.Equal(t, map[string]int64{"old": 150}, restored["rebuilt"].Active)
	assert.Equal(t, map[string]int64{"removed": 150}, restored["rebuilt"].Removed)
	assert.Equal(t, map[string]int64{"mirrored": 11}, restored["healthy"].Active)
}

type integrityViewFailDB struct {
	persistent.DBWrapper
	failAt int
	views  int
}

func (d *integrityViewFailDB) View(f func(*bolt.Tx) error) error {
	d.views++
	if d.views == d.failAt {
		return errors.New("injected storage read failure")
	}
	return d.DBWrapper.View(f)
}

func TestSegmentStorageInitializationFailureClosesIntegrityGates(t *testing.T) {
	for _, test := range []struct {
		name     string
		failAt   int
		populate bool
	}{
		{name: "recovery read", failAt: 1},
		{name: "entity read and cache preload", failAt: 2, populate: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			base, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = base.Discard() })
			db := &integrityViewFailDB{DBWrapper: base, failAt: test.failAt}
			segments := NewProxySegmentStorage(db, logging.NewLogger(nil), test.populate)
			_, pending := segments.IntegritySnapshot()
			assert.True(t, pending)
			_, pending, _, _ = segments.SegmentIntegrity("any")
			assert.True(t, pending)
			assert.True(t, segments.HasPending())
			assert.True(t, segments.UnsafeSnapshot())
			assert.Empty(t, segments.PendingSegments(), "a storage-wide read failure is not an empty healthy database")
		})
	}
}

func TestRedisStateSourceFlagsCursorMatchesData(t *testing.T) {
	logger := logging.NewLogger(nil)
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.Nil(t, err)

	splits := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), false)
	rbs := NewProxyRuleBasedSegmentsStorage(dbw, logger, false)
	segments := NewProxySegmentStorage(dbw, logger, false)
	source := NewRedisStateSource(splits, rbs, segments)

	const updates = 300
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := int64(1); i <= updates; i++ {
			splits.Update([]dtos.SplitDTO{{Name: "f", ChangeNumber: i, Status: "ACTIVE", TrafficTypeName: "ttt"}}, nil, i)
		}
	}()

	for i := 0; i < 200; i++ {
		flags, cn, err := source.Flags()
		require.Nil(t, err)
		var maxCN int64
		for _, f := range flags {
			if f.ChangeNumber > maxCN {
				maxCN = f.ChangeNumber
			}
		}
		if len(flags) > 0 {
			assert.LessOrEqual(t, cn, maxCN, "cursor must never be ahead of the returned flags")
		}
	}
	wg.Wait()

	flags, cn, err := source.Flags()
	require.Nil(t, err)
	require.Len(t, flags, 1)
	assert.Equal(t, int64(updates), cn)
	assert.Equal(t, int64(updates), flags[0].ChangeNumber)
}

func TestRedisStateSourceSkipsMissingSegmentItem(t *testing.T) {
	logger := logging.NewLogger(nil)
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.Nil(t, err)

	splits := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), false)
	rbs := NewProxyRuleBasedSegmentsStorage(dbw, logger, false)
	segments := NewProxySegmentStorage(dbw, logger, false)

	assert.Nil(t, segments.Update("seg1", set.NewSet("a"), set.NewSet(), 7))
	assert.Nil(t, segments.Update("seg2", set.NewSet("b"), set.NewSet(), 8))
	segImpl := segments.db.(*persistent.SegmentChangesCollectionImpl)
	segImpl.SetChangeNumber("ghost", 9)

	source := NewRedisStateSource(splits, rbs, segments)

	var states []redisstate.SegmentState
	err = source.Segments(func(s redisstate.SegmentState) error {
		states = append(states, s)
		return nil
	})
	require.Nil(t, err)

	names := make([]string, 0, len(states))
	for _, st := range states {
		names = append(names, st.Name)
	}
	assert.ElementsMatch(t, []string{"seg1", "seg2"}, names)
	assert.NotContains(t, names, "ghost")
}

func TestRedisStateSourceEmptyBucketFreshInstall(t *testing.T) {
	logger := logging.NewLogger(nil)
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.Nil(t, err)

	splits := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), false)
	rbs := NewProxyRuleBasedSegmentsStorage(dbw, logger, false)
	segments := NewProxySegmentStorage(dbw, logger, false)
	source := NewRedisStateSource(splits, rbs, segments)

	flags, cn, err := source.Flags()
	require.Nil(t, err)
	assert.Empty(t, flags)
	assert.Equal(t, int64(0), cn)

	rbDTOs, rbCN, err := source.RuleBasedSegments()
	require.Nil(t, err)
	assert.Empty(t, rbDTOs)
	assert.Equal(t, int64(0), rbCN)
}

func TestRedisStateSourceMissingBucketWithCursorIsError(t *testing.T) {
	logger := logging.NewLogger(nil)
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.Nil(t, err)

	splits := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), false)
	rbs := NewProxyRuleBasedSegmentsStorage(dbw, logger, false)
	segments := NewProxySegmentStorage(dbw, logger, false)

	splits.Update([]dtos.SplitDTO{{Name: "f1", ChangeNumber: 3, Status: "ACTIVE", TrafficTypeName: "ttt"}}, nil, 4)
	assert.Nil(t, rbs.Update([]dtos.RuleBasedSegmentDTO{{Name: "rb1", ChangeNumber: 5, Status: "ACTIVE"}}, nil, 5))

	// Simulate lost buckets: the in-memory change numbers stay set but the stored buckets are gone
	require.Nil(t, dbw.Update(func(tx *bolt.Tx) error {
		if err := tx.DeleteBucket([]byte("SPLIT_CHANGES_COLLECTION")); err != nil {
			return err
		}
		return tx.DeleteBucket([]byte("RULE_BASED_SEGMENTS_CHANGES_COLLECTION"))
	}))

	source := NewRedisStateSource(splits, rbs, segments)

	_, _, err = source.Flags()
	require.NotNil(t, err)
	assert.ErrorIs(t, err, persistent.ErrorBucketNotFound)
	assert.Contains(t, err.Error(), "bucket is missing while change number is 4")

	_, _, err = source.RuleBasedSegments()
	require.NotNil(t, err)
	assert.ErrorIs(t, err, persistent.ErrorBucketNotFound)
	assert.Contains(t, err.Error(), "bucket is missing while change number is 5")
}

func TestRedisStateSourceFlagsOutsideFlagSetsServedAsRemoved(t *testing.T) {
	logger := logging.NewLogger(nil)
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.Nil(t, err)

	splits := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter([]string{"set1"}), false)
	rbs := NewProxyRuleBasedSegmentsStorage(dbw, logger, false)

	splits.Update([]dtos.SplitDTO{
		{Name: "in", ChangeNumber: 1, Status: "ACTIVE", Sets: []string{"set1"}, TrafficTypeName: "ttt"},
		{Name: "out", ChangeNumber: 2, Status: "ACTIVE", Sets: []string{"set2"}, TrafficTypeName: "ttt"},
	}, nil, 2)

	source := NewRedisStateSource(splits, rbs, nil)
	flags, cn, err := source.Flags()
	require.Nil(t, err)
	assert.Equal(t, int64(2), cn)

	statuses := make(map[string]string, len(flags))
	for _, f := range flags {
		statuses[f.Name] = string(f.Status)
	}
	assert.Equal(t, "ACTIVE", statuses["in"])
	assert.Equal(t, "ARCHIVED", statuses["out"])
}

func TestKeysFirstCorruptionClosesReadinessAndMembership(t *testing.T) {
	logger := logging.NewLogger(nil)
	dbw, err := persistent.NewBoltWrapper(filepath.Join(t.TempDir(), "state.db"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dbw.Discard() })
	segments := NewProxySegmentStorage(dbw, logger, false)
	require.NoError(t, segments.Update("seg", set.NewSet("key"), set.NewSet(), 7))
	require.NoError(t, dbw.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("SEGMENT_CHANGES_COLLECTION")).Put([]byte("seg"), []byte("not-gob"))
	}))

	assert.Empty(t, segments.Keys("seg").List())
	assert.True(t, segments.HasPending(), "Keys must close the same proxy integrity gate as ChangesSince")
	_, err = segments.SegmentsFor("key")
	assert.ErrorIs(t, err, ErrSegmentUnavailable, "stale membership must not remain available after Keys discovers corruption")
	assert.True(t, segments.db.(*persistent.SegmentChangesCollectionImpl).Recovery("seg").Pending)
}

func TestRedisStateSourceSegmentDecodeErrorFailsResync(t *testing.T) {
	logger := logging.NewLogger(nil)
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.Nil(t, err)

	splits := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), false)
	rbs := NewProxyRuleBasedSegmentsStorage(dbw, logger, false)
	segments := NewProxySegmentStorage(dbw, logger, false)

	assert.Nil(t, segments.Update("seg", set.NewSet("a"), set.NewSet(), 7))
	require.Nil(t, dbw.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("SEGMENT_CHANGES_COLLECTION")).Put([]byte("seg"), []byte("not gob"))
	}))

	source := NewRedisStateSource(splits, rbs, segments)
	visited := 0
	err = source.Segments(func(redisstate.SegmentState) error {
		visited++
		return nil
	})
	require.NotNil(t, err)
	assert.Equal(t, 0, visited)
	assert.True(t, segments.HasPending(), "resync corruption discovery must close proxy readiness")
	_, err = segments.SegmentsFor("a")
	assert.ErrorIs(t, err, ErrSegmentUnavailable, "resync corruption discovery must close stale membership")
}

func TestRedisStateSourceCursorAfterRestoredSnapshot(t *testing.T) {
	logger := logging.NewLogger(nil)
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.Nil(t, err)

	splits := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), false)
	rbs := NewProxyRuleBasedSegmentsStorage(dbw, logger, false)
	splits.Update([]dtos.SplitDTO{
		{Name: "f1", ChangeNumber: 5, Status: "ACTIVE", TrafficTypeName: "ttt"},
		{Name: "f2", ChangeNumber: 6, Status: "ACTIVE", TrafficTypeName: "ttt"},
		{Name: "f3", ChangeNumber: 7, Status: "ACTIVE", TrafficTypeName: "ttt"},
	}, nil, 7)
	assert.Nil(t, rbs.Update([]dtos.RuleBasedSegmentDTO{{Name: "rb1", ChangeNumber: 8, Status: "ACTIVE"}}, nil, 8))

	restoredSplits := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), true)
	restoredRBS := NewProxyRuleBasedSegmentsStorage(dbw, logger, true)
	source := NewRedisStateSource(restoredSplits, restoredRBS, nil)

	flags, cn, err := source.Flags()
	require.Nil(t, err)
	assert.Equal(t, int64(7), cn)
	assert.Len(t, flags, 3)

	rbDTOs, rbCN, err := source.RuleBasedSegments()
	require.Nil(t, err)
	assert.Equal(t, int64(8), rbCN)
	assert.Len(t, rbDTOs, 1)
}
