package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/splitio/split-synchronizer/v5/splitio/proxy/internal/testenv"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"

	goredis "github.com/redis/go-redis/v9"
	config "github.com/splitio/go-split-commons/v10/conf"
	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/flagsets"
	commonsredis "github.com/splitio/go-split-commons/v10/storage/redis"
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
	assert.Equal(t, map[string]string{"f1": "ACTIVE", "f2": "ARCHIVED"}, flagStatuses(flags))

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

	// No rule-based segments were ever stored: the cursor must stay "none" (-1), not 0. A 0 written to redis would be
	// restored as the starting point and sent upstream as rbSince=0, which the backend rejects with a 503.
	rbDTOs, rbCN, err := source.RuleBasedSegments()
	require.Nil(t, err)
	assert.Empty(t, rbDTOs)
	assert.Equal(t, int64(-1), rbCN)
}

func TestRedisStateSourceServesMemoryWhenBoltBucketsLost(t *testing.T) {
	logger := logging.NewLogger(nil)
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.Nil(t, err)

	splits := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), false)
	rbs := NewProxyRuleBasedSegmentsStorage(dbw, logger, false)
	segments := NewProxySegmentStorage(dbw, logger, false)

	splits.Update([]dtos.SplitDTO{{Name: "f1", ChangeNumber: 3, Status: "ACTIVE", TrafficTypeName: "ttt"}}, nil, 4)
	assert.Nil(t, rbs.Update([]dtos.RuleBasedSegmentDTO{{Name: "rb1", ChangeNumber: 5, Status: "ACTIVE"}}, nil, 5))

	require.Nil(t, dbw.Update(func(tx *bolt.Tx) error {
		if err := tx.DeleteBucket([]byte("SPLIT_CHANGES_COLLECTION")); err != nil {
			return err
		}
		return tx.DeleteBucket([]byte("RULE_BASED_SEGMENTS_CHANGES_COLLECTION"))
	}))

	source := NewRedisStateSource(splits, rbs, segments)

	flags, cn, err := source.Flags()
	require.Nil(t, err)
	require.Len(t, flags, 1)
	assert.Equal(t, "f1", flags[0].Name)
	assert.Equal(t, int64(4), cn)

	rbDTOs, rbCN, err := source.RuleBasedSegments()
	require.Nil(t, err)
	require.Len(t, rbDTOs, 1)
	assert.Equal(t, "rb1", rbDTOs[0].Name)
	assert.Equal(t, int64(5), rbCN)
}

func flagStatuses(flags []dtos.SplitDTO) map[string]string {
	m := make(map[string]string, len(flags))
	for _, f := range flags {
		m[f.Name] = f.Status
	}
	return m
}

func rbStatuses(rbs []dtos.RuleBasedSegmentDTO) map[string]string {
	m := make(map[string]string, len(rbs))
	for _, r := range rbs {
		m[r.Name] = r.Status
	}
	return m
}

func TestRedisStateSourceFailedBoltFlagSurvivesLaterCursor(t *testing.T) {
	logger := logging.NewLogger(nil)
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.Nil(t, err)
	splits := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), false)
	rbs := NewProxyRuleBasedSegmentsStorage(dbw, logger, false)

	realDB := splits.db
	splits.db = persistent.NewSplitChangesCollection(boltDownDBWrapper{dbw}, logger)
	splits.Update([]dtos.SplitDTO{{Name: "failed", ChangeNumber: 200, Status: "ACTIVE", TrafficTypeName: "ttt"}}, nil, 200)
	splits.db = realDB
	splits.Update([]dtos.SplitDTO{{Name: "later", ChangeNumber: 300, Status: "ACTIVE", TrafficTypeName: "ttt"}}, nil, 300)

	flags, cn, err := NewRedisStateSource(splits, rbs, nil).Flags()
	require.Nil(t, err)
	assert.Equal(t, int64(300), cn)
	assert.Equal(t, map[string]string{"failed": "ACTIVE", "later": "ACTIVE"}, flagStatuses(flags))
	cns := map[string]int64{}
	for _, f := range flags {
		cns[f.Name] = f.ChangeNumber
	}
	assert.Equal(t, map[string]int64{"failed": 200, "later": 300}, cns, "the failed row keeps its own change number")
}

func TestRedisStateSourceFailedBoltRBSSurvivesLaterCursor(t *testing.T) {
	logger := logging.NewLogger(nil)
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.Nil(t, err)
	splits := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), false)
	rbs := NewProxyRuleBasedSegmentsStorage(dbw, logger, false)

	realDB := rbs.db
	rbs.db = persistent.NewRBChangesCollection(boltDownDBWrapper{dbw}, logger)
	assert.NotNil(t, rbs.Update(
		[]dtos.RuleBasedSegmentDTO{{Name: "failed", ChangeNumber: 200, Status: "ACTIVE"}},
		[]dtos.RuleBasedSegmentDTO{{Name: "gone", ChangeNumber: 200, Status: "ARCHIVED"}}, 200))
	rbs.db = realDB
	assert.Nil(t, rbs.Update([]dtos.RuleBasedSegmentDTO{{Name: "later", ChangeNumber: 300, Status: "ACTIVE"}}, nil, 300))

	all, cn, err := NewRedisStateSource(splits, rbs, nil).RuleBasedSegments()
	require.Nil(t, err)
	assert.Equal(t, int64(300), cn)
	assert.Equal(t, map[string]string{"failed": "ACTIVE", "gone": "ARCHIVED", "later": "ACTIVE"}, rbStatuses(all))
	cns := map[string]int64{}
	for _, r := range all {
		cns[r.Name] = r.ChangeNumber
	}
	assert.Equal(t, map[string]int64{"failed": 200, "gone": 200, "later": 300}, cns, "the failed rows keep their own change numbers")
}

func TestRedisStateSourceRestoredSnapshotIncludesArchived(t *testing.T) {
	logger := logging.NewLogger(nil)
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.Nil(t, err)

	flagsDisk := persistent.NewSplitChangesCollection(dbw, logger)
	flagsDisk.Update(
		[]dtos.SplitDTO{{Name: "a", ChangeNumber: 3, Status: "ACTIVE", TrafficTypeName: "ttt", Sets: []string{"set"}}},
		[]dtos.SplitDTO{{Name: "r", ChangeNumber: 4, Status: "ARCHIVED", TrafficTypeName: "ttt", Sets: []string{"set"}}}, 4)
	rbDisk := persistent.NewRBChangesCollection(dbw, logger)
	rbDisk.Update(
		[]dtos.RuleBasedSegmentDTO{{Name: "ra", ChangeNumber: 5, Status: "ACTIVE"}},
		[]dtos.RuleBasedSegmentDTO{{Name: "rr", ChangeNumber: 6, Status: "ARCHIVED"}}, 6)

	splits := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), true)
	rbs := NewProxyRuleBasedSegmentsStorage(dbw, logger, true)
	source := NewRedisStateSource(splits, rbs, nil)

	flags, cn, err := source.Flags()
	require.Nil(t, err)
	assert.Equal(t, int64(4), cn)
	assert.Equal(t, map[string]string{"a": "ACTIVE", "r": "ARCHIVED"}, flagStatuses(flags))
	rbAll, rbCN, err := source.RuleBasedSegments()
	require.Nil(t, err)
	assert.Equal(t, int64(6), rbCN)
	assert.Equal(t, map[string]string{"ra": "ACTIVE", "rr": "ARCHIVED"}, rbStatuses(rbAll))

	assert.Len(t, splits.All(), 1)
	assert.Len(t, rbs.All(), 1)
	changes, err := splits.ChangesSince(-1, nil)
	require.Nil(t, err)
	require.Len(t, changes.Splits, 1)
	assert.Equal(t, "a", changes.Splits[0].Name)
	filtered, err := splits.ChangesSince(-1, []string{"set"})
	require.Nil(t, err)
	require.Len(t, filtered.Splits, 1)
	assert.Equal(t, "a", filtered.Splits[0].Name, "the in-set active flag remains and the archived flag is absent")
	for _, since := range []int64{cn, cn + 1} {
		after, err := splits.ChangesSince(since, nil)
		require.Nil(t, err)
		assert.Empty(t, after.Splits, "no active or archived flag is newer than the restored cursor")
	}
	rbChanges, err := rbs.ChangesSince(-1)
	require.Nil(t, err)
	require.Len(t, rbChanges.RuleBasedSegments, 1)
	assert.Equal(t, "ra", rbChanges.RuleBasedSegments[0].Name)
	for _, since := range []int64{rbCN, rbCN + 1} {
		after, err := rbs.ChangesSince(since)
		require.Nil(t, err)
		assert.Empty(t, after.RuleBasedSegments, "no active or archived rule-based segment is newer than the restored cursor")
	}

	// an archived-only group is non-empty and keeps its cursor
	dbw2, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.Nil(t, err)
	persistent.NewRBChangesCollection(dbw2, logger).Update(nil, []dtos.RuleBasedSegmentDTO{{Name: "rr", ChangeNumber: 6, Status: "ARCHIVED"}}, 6)
	rbs2 := NewProxyRuleBasedSegmentsStorage(dbw2, logger, true)
	rbOnly, rbOnlyCN, err := NewRedisStateSource(splits, rbs2, nil).RuleBasedSegments()
	require.Nil(t, err)
	assert.Equal(t, map[string]string{"rr": "ARCHIVED"}, rbStatuses(rbOnly))
	assert.Equal(t, int64(6), rbOnlyCN)

	dbw3, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.Nil(t, err)
	persistent.NewSplitChangesCollection(dbw3, logger).Update(nil, []dtos.SplitDTO{{Name: "r", ChangeNumber: 4, Status: "ARCHIVED", TrafficTypeName: "ttt"}}, 4)
	splits3 := NewProxySplitStorage(dbw3, logger, flagsets.NewFlagSetFilter(nil), true)
	flagOnly, flagOnlyCN, err := NewRedisStateSource(splits3, rbs2, nil).Flags()
	require.Nil(t, err)
	assert.Equal(t, map[string]string{"r": "ARCHIVED"}, flagStatuses(flagOnly))
	assert.Equal(t, int64(4), flagOnlyCN)
}

// The cursor of a complete read is taken before the data, so no returned cursor is ahead of every returned row:
// the highest row change number is at least the cursor.
func TestRedisStateSourceCompleteReadCursorMatchesData(t *testing.T) {
	const rounds = 2000
	newStores := func(t *testing.T) (*ProxySplitStorageImpl, *ProxyRuleBasedSegmentsStorageImpl, *RedisStateSource) {
		logger := logging.NewLogger(nil)
		dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
		require.Nil(t, err)
		splits := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), false)
		rbs := NewProxyRuleBasedSegmentsStorage(dbw, logger, false)
		return splits, rbs, NewRedisStateSource(splits, rbs, nil)
	}
	run := func(t *testing.T, write func(i int64), read func()) {
		done := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(done)
			for i := int64(1); i <= rounds; i++ {
				write(i)
			}
		}()
		for finished := false; !finished; {
			select {
			case <-done:
				finished = true
			default:
			}
			read()
		}
		wg.Wait()
	}

	t.Run("flags", func(t *testing.T) {
		splits, _, source := newStores(t)
		run(t, func(i int64) {
			name := fmt.Sprintf("f%d", i)
			splits.Update([]dtos.SplitDTO{{Name: name, ChangeNumber: i, Status: "ACTIVE", TrafficTypeName: "ttt"}}, nil, i)
			if i%3 == 0 {
				splits.Update(nil, []dtos.SplitDTO{{Name: name, ChangeNumber: i, Status: "ARCHIVED", TrafficTypeName: "ttt"}}, i)
			}
		}, func() {
			flags, cn, err := source.Flags()
			require.Nil(t, err)
			var maxCN int64
			for _, f := range flags {
				maxCN = max(maxCN, f.ChangeNumber)
			}
			assert.GreaterOrEqual(t, maxCN, cn, "the cursor is ahead of every returned flag")
		})
	})

	t.Run("flags with a local kill", func(t *testing.T) {
		splits, _, source := newStores(t)
		run(t, func(i int64) {
			name := fmt.Sprintf("f%d", i)
			splits.Update([]dtos.SplitDTO{{Name: name, ChangeNumber: i, Status: "ACTIVE", TrafficTypeName: "ttt"}}, nil, i)
			splits.KillLocally(name, "off", i+1)
		}, func() {
			flags, cn, err := source.Flags()
			require.Nil(t, err)
			var maxCN int64
			for _, f := range flags {
				maxCN = max(maxCN, f.ChangeNumber)
			}
			assert.GreaterOrEqual(t, maxCN, cn, "the cursor is ahead of every returned flag")
		})
	})

	t.Run("rule-based segments", func(t *testing.T) {
		_, rbs, source := newStores(t)
		run(t, func(i int64) {
			name := fmt.Sprintf("rb%d", i)
			assert.Nil(t, rbs.Update([]dtos.RuleBasedSegmentDTO{{Name: name, ChangeNumber: i, Status: "ACTIVE"}}, nil, i))
			if i%3 == 0 {
				assert.Nil(t, rbs.Update([]dtos.RuleBasedSegmentDTO{{Name: name, ChangeNumber: i, Status: "ARCHIVED"}}, nil, i))
			}
		}, func() {
			all, cn, err := source.RuleBasedSegments()
			require.Nil(t, err)
			maxCN := int64(-1)
			for _, r := range all {
				maxCN = max(maxCN, r.ChangeNumber)
			}
			assert.GreaterOrEqual(t, maxCN, cn, "the cursor is ahead of every returned rule-based segment")
		})
	})

	t.Run("local kill ahead of the cursor", func(t *testing.T) {
		splits, _, source := newStores(t)
		splits.Update([]dtos.SplitDTO{{Name: "f1", ChangeNumber: 5, Status: "ACTIVE", TrafficTypeName: "ttt"}}, nil, 5)
		splits.KillLocally("f1", "off", 6)
		flags, cn, err := source.Flags()
		require.Nil(t, err)
		require.Len(t, flags, 1)
		assert.Equal(t, int64(5), cn)
		assert.Equal(t, int64(6), flags[0].ChangeNumber, "the killed flag is returned at its kill change number")
		assert.GreaterOrEqual(t, flags[0].ChangeNumber, cn)
	})
}

func TestRedisStateSourceServesPushedActiveRBSFromRemoveList(t *testing.T) {
	logger := logging.NewLogger(nil)
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.Nil(t, err)
	splits := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), false)
	rbs := NewProxyRuleBasedSegmentsStorage(dbw, logger, false)
	source := NewRedisStateSource(splits, rbs, nil)

	// the streaming path of go-split-commons hands an ACTIVE segment over in the remove list
	assert.Nil(t, rbs.Update(nil, []dtos.RuleBasedSegmentDTO{{Name: "rb", ChangeNumber: 6, Status: "ACTIVE"}}, 6))
	assert.Len(t, rbs.All(), 1)

	all, cn, err := source.RuleBasedSegments()
	require.Nil(t, err)
	assert.Equal(t, int64(6), cn)
	assert.Equal(t, map[string]string{"rb": "ACTIVE"}, rbStatuses(all))

	assert.Nil(t, rbs.Update([]dtos.RuleBasedSegmentDTO{{Name: "rb", ChangeNumber: 7, Status: "ARCHIVED"}}, nil, 7))
	all, _, err = source.RuleBasedSegments()
	require.Nil(t, err)
	assert.Equal(t, map[string]string{"rb": "ARCHIVED"}, rbStatuses(all))
	assert.Empty(t, rbs.All())
}

func TestRedisStateSourceServesOutOfSetFlagFromRemoveListAsArchived(t *testing.T) {
	logger := logging.NewLogger(nil)
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.Nil(t, err)
	splits := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter([]string{"set1"}), false)
	rbs := NewProxyRuleBasedSegmentsStorage(dbw, logger, false)

	splits.Update(nil, []dtos.SplitDTO{{Name: "out", ChangeNumber: 2, Status: "ACTIVE", Sets: []string{"set2"}, TrafficTypeName: "ttt"}}, 2)

	flags, cn, err := NewRedisStateSource(splits, rbs, nil).Flags()
	require.Nil(t, err)
	assert.Equal(t, int64(2), cn)
	assert.Equal(t, map[string]string{"out": "ARCHIVED"}, flagStatuses(flags))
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

// F2 end to end: the Redis writer resyncs from the real source after a failed Bolt write and a later cursor advance.
// It skips when no Redis answers on localhost:6379.
func TestResyncDoesNotTombstoneFailedBoltRowsAfterCursorAdvance(t *testing.T) {
	raw := goredis.NewClient(&goredis.Options{Addr: "localhost:6379", DialTimeout: time.Second, MaxRetries: -1})
	t.Cleanup(func() { assert.NoError(t, raw.Close()) })
	pctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	pingErr := raw.Ping(pctx).Err()
	cancel()
	if pingErr != nil {
		if testenv.CIEnabled(os.Getenv("CI")) {
			t.Fatalf("redis is required on localhost:6379 in CI: %v", pingErr)
		}
		t.Skipf("redis is not reachable on localhost:6379: %v", pingErr)
	}

	prefix := "t-" + t.Name()
	logger := logging.NewLogger(nil)
	wclient, err := commonsredis.NewRedisClient(&config.RedisConfig{Host: "localhost", Port: 6379, Database: 0, Network: "tcp", Prefix: prefix}, logger)
	require.NoError(t, err)
	ctx, cancelCtx := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancelCtx)
	wipe := func() {
		wctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer wcancel()
		keys, kerr := raw.Keys(wctx, prefix+".*").Result()
		require.NoError(t, kerr)
		if len(keys) > 0 {
			require.NoError(t, raw.Del(wctx, keys...).Err())
		}
	}
	wipe()
	t.Cleanup(wipe)

	keys, err := redisstate.NewKeys(wclient.Prefix(), "f2-e2e-key", "")
	require.NoError(t, err)
	opts := redisstate.DefaultOptions()
	opts.Owner = "f2-owner"
	opts.Token = 1
	require.NoError(t, raw.Set(ctx, prefix+"."+strings.TrimPrefix(keys.Lease(), wclient.Prefix()+"."), opts.Owner, 0).Err())
	require.NoError(t, raw.HSet(ctx, prefix+"."+strings.TrimPrefix(keys.Meta(), wclient.Prefix()+"."), "fence", opts.Token).Err())

	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	splits := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), false)
	rbs := NewProxyRuleBasedSegmentsStorage(dbw, logger, false)
	segments := NewProxySegmentStorage(dbw, logger, false)

	w, err := redisstate.NewWriter(noScoresClient{wclient}, keys, "f2-fingerprint", opts, logger)
	require.NoError(t, err)
	source := &resyncCountingSource{RedisStateSource: NewRedisStateSource(splits, rbs, segments)}
	require.NoError(t, w.Start(source))
	t.Cleanup(w.Stop)
	splits.WithRedisWriter(w)
	rbs.WithRedisWriter(w)

	realFlags, realRBS := splits.db, rbs.db
	splits.db = persistent.NewSplitChangesCollection(boltDownDBWrapper{dbw}, logger)
	rbs.db = persistent.NewRBChangesCollection(boltDownDBWrapper{dbw}, logger)
	splits.Update([]dtos.SplitDTO{{Name: "failed-flag", ChangeNumber: 200, Status: "ACTIVE", TrafficTypeName: "ttt"}}, nil, 200)
	assert.NotNil(t, rbs.Update([]dtos.RuleBasedSegmentDTO{{Name: "failed-rbs", ChangeNumber: 200, Status: "ACTIVE"}}, nil, 200))
	splits.db, rbs.db = realFlags, realRBS
	splits.Update([]dtos.SplitDTO{{Name: "later-flag", ChangeNumber: 300, Status: "ACTIVE", TrafficTypeName: "ttt"}}, nil, 300)
	assert.NoError(t, rbs.Update([]dtos.RuleBasedSegmentDTO{{Name: "later-rbs", ChangeNumber: 300, Status: "ACTIVE"}}, nil, 300))

	// present reports whether the member is in the sorted set; only redis.Nil means absent, any other error is returned
	present := func(index, name string) (bool, error) {
		rctx, rcancel := context.WithTimeout(ctx, 2*time.Second)
		defer rcancel()
		_, zerr := raw.ZScore(rctx, index, name).Result()
		if errors.Is(zerr, goredis.Nil) {
			return false, nil
		}
		return zerr == nil, zerr
	}
	mustBePresent := func(index, name string) bool {
		ok, perr := present(index, name)
		require.NoError(t, perr)
		return ok
	}
	inData := func(hash, name string) bool {
		rctx, rcancel := context.WithTimeout(ctx, 2*time.Second)
		defer rcancel()
		ok, herr := raw.HExists(rctx, hash, name).Result()
		require.NoError(t, herr)
		return ok
	}
	abs := func(key string) string { return prefix + "." + strings.TrimPrefix(key, wclient.Prefix()+".") }
	flagIndex, rbsIndex := abs(keys.FlagIndex()), abs(keys.RuleBasedSegmentIndex())
	flagData, rbsData := abs(keys.FlagData()), abs(keys.RuleBasedSegmentData())
	require.Eventually(t, func() bool {
		for _, c := range [][2]string{{flagIndex, "later-flag"}, {rbsIndex, "later-rbs"}, {flagIndex, "failed-flag"}, {rbsIndex, "failed-rbs"}} {
			if ok, perr := present(c[0], c[1]); perr != nil || !ok {
				return false
			}
		}
		return true
	}, 5*time.Second, 20*time.Millisecond, "the live writes reach Redis")

	// Segments is the last source read of a pass, after the flag and rule-based segment writes, so a count that passes
	// the baseline proves a whole pass ran. The baseline waits for the startup pass, so the requested pass is a new one.
	require.Eventually(t, func() bool { return source.segmentReads.Load() >= 1 }, 5*time.Second, 5*time.Millisecond, "the startup resync pass finished")
	baseline := source.segmentReads.Load()
	w.RequestResync()
	require.Eventually(t, func() bool { return source.segmentReads.Load() > baseline }, 5*time.Second, 5*time.Millisecond, "the requested resync pass finished")

	removedFlags, removedRBS := abs(keys.FlagRemoved()), abs(keys.RuleBasedSegmentRemoved())
	assert.False(t, mustBePresent(removedFlags, "failed-flag"), "the flag whose Bolt write failed must not be tombstoned")
	assert.False(t, mustBePresent(removedRBS, "failed-rbs"), "the rule-based segment whose Bolt write failed must not be tombstoned")
	assert.True(t, mustBePresent(flagIndex, "failed-flag"))
	assert.True(t, mustBePresent(rbsIndex, "failed-rbs"))
	assert.True(t, inData(flagData, "failed-flag"), "the failed flag keeps its data entry")
	assert.True(t, inData(rbsData, "failed-rbs"), "the failed rule-based segment keeps its data entry")
}

// resyncCountingSource is the real RedisStateSource that counts Segments reads, the last read of every resync pass
type resyncCountingSource struct {
	*RedisStateSource
	segmentReads atomic.Int64
}

func (s *resyncCountingSource) Segments(visit func(redisstate.SegmentState) error) error {
	defer s.segmentReads.Add(1)
	return s.RedisStateSource.Segments(visit)
}
