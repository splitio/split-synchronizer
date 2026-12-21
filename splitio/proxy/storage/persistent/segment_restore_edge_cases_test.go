package persistent

import (
	"testing"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

type readOnlyUpdateWrapper struct {
	*BoltDBWrapper
}

func (w *readOnlyUpdateWrapper) Update(f func(*bolt.Tx) error) error {
	return w.BoltDBWrapper.View(f)
}

func TestSegmentRestoreCursorFailuresAndStaleUpdates(t *testing.T) {
	db, err := NewBoltWrapper(BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	wrapper := &failingBoltWrapper{BoltDBWrapper: db}
	segments := NewSegmentChangesCollection(wrapper, logging.NewLogger(nil))

	require.Error(t, segments.SetRestoreCursor("missing", 7))
	require.NoError(t, segments.Update("seg", set.NewSet("key"), set.NewSet(), 5))
	require.NoError(t, segments.Update("seg", set.NewSet("older"), set.NewSet(), 4))
	item, err := segments.Fetch("seg")
	require.NoError(t, err)
	assert.NotContains(t, item.Keys, "older")
	assert.Equal(t, int64(5), item.ChangeNumber)

	wrapper.failUpdates = true
	require.Error(t, segments.SetRestoreCursor("seg", 7))
	assert.Equal(t, int64(5), segments.ChangeNumber("seg"))
}

func TestApplyRestoreCursorsValidationAndRollback(t *testing.T) {
	require.NoError(t, ApplyRestoreCursors(nil, nil, nil, -1, -1, nil))
	require.Error(t, ApplyRestoreCursors(nil, nil, nil, 1, -1, nil))
	require.Error(t, ApplyRestoreCursors(&SplitChangesCollection{collection: &nonBoltCollection{}}, nil, nil, 1, -1, nil))

	db, err := NewBoltWrapper(BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	splits := NewSplitChangesCollection(db, logging.NewLogger(nil))
	rules := NewRBChangesCollection(db, logging.NewLogger(nil))
	segments := NewSegmentChangesCollection(db, logging.NewLogger(nil))
	require.NoError(t, splits.UpdateWithError(nil, nil, 1))
	require.NoError(t, rules.UpdateWithError(nil, nil, 1))
	require.NoError(t, segments.Update("seg", set.NewSet("key"), set.NewSet(), 1))
	assertUnchanged := func(t *testing.T) {
		t.Helper()
		assert.Equal(t, int64(1), splits.ChangeNumber())
		assert.Equal(t, int64(1), rules.ChangeNumber())
		assert.Equal(t, int64(1), segments.ChangeNumber("seg"))

		reloadedSplits := NewSplitChangesCollection(db, logging.NewLogger(nil))
		reloadedRules := NewRBChangesCollection(db, logging.NewLogger(nil))
		reloadedSegments := NewSegmentChangesCollection(db, logging.NewLogger(nil))
		assert.Equal(t, int64(1), reloadedSplits.ChangeNumber())
		assert.Equal(t, int64(1), reloadedRules.ChangeNumber())
		assert.Equal(t, int64(1), reloadedSegments.ChangeNumber("seg"))
	}

	require.Error(t, ApplyRestoreCursors(splits, nil, segments, -1, 2, nil))
	assertUnchanged(t)
	require.Error(t, ApplyRestoreCursors(splits, &RBChangesCollection{collection: &nonBoltCollection{}}, segments, -1, 2, nil))
	assertUnchanged(t)
	require.Error(t, ApplyRestoreCursors(splits, rules, nil, -1, -1, map[string]int64{"seg": 3}))
	assertUnchanged(t)
	require.ErrorIs(t, ApplyRestoreCursors(splits, rules, segments, 2, 3, map[string]int64{"missing": 4}), ErrorKeyNotFound)
	assertUnchanged(t)
}

func TestApplyRestoreCursorsDoesNotRequireUnusedSplitCollection(t *testing.T) {
	tests := []struct {
		name        string
		ruleCursor  int64
		segmentCN   map[string]int64
		nonBoltFlag bool
	}{
		{name: "rule only with nil splits", ruleCursor: 11},
		{name: "segment only with nil splits", segmentCN: map[string]int64{"seg": 12}},
		{name: "rule only with unused non Bolt splits", ruleCursor: 11, nonBoltFlag: true},
		{name: "segment only with unused non Bolt splits", segmentCN: map[string]int64{"seg": 12}, nonBoltFlag: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			db, err := NewBoltWrapper(BoltInMemoryMode, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Discard() })
			rules := NewRBChangesCollection(db, logging.NewLogger(nil))
			segments := NewSegmentChangesCollection(db, logging.NewLogger(nil))
			require.NoError(t, segments.Update("seg", set.NewSet("key"), set.NewSet(), 1))
			var splits *SplitChangesCollection
			if test.nonBoltFlag {
				splits = &SplitChangesCollection{collection: &nonBoltCollection{}}
			}

			require.NotPanics(t, func() {
				err = ApplyRestoreCursors(splits, rules, segments, -1, test.ruleCursor, test.segmentCN)
			})
			require.NoError(t, err)
			if test.ruleCursor >= 0 {
				assert.Equal(t, test.ruleCursor, rules.ChangeNumber())
			}
			for name, cn := range test.segmentCN {
				assert.Equal(t, cn, segments.ChangeNumber(name))
			}
		})
	}
}

func TestApplyRestoreCursorsCommitsEveryCollection(t *testing.T) {
	db, err := NewBoltWrapper(BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	splits := NewSplitChangesCollection(db, logging.NewLogger(nil))
	rules := NewRBChangesCollection(db, logging.NewLogger(nil))
	segments := NewSegmentChangesCollection(db, logging.NewLogger(nil))
	require.NoError(t, splits.UpdateWithError([]dtos.SplitDTO{{Name: "flag", ChangeNumber: 1, Status: "ACTIVE"}}, nil, 1))
	require.NoError(t, rules.UpdateWithError([]dtos.RuleBasedSegmentDTO{{Name: "rule", ChangeNumber: 1, Status: "ACTIVE"}}, nil, 1))
	require.NoError(t, segments.Update("seg", set.NewSet("key"), set.NewSet(), 1))

	require.NoError(t, ApplyRestoreCursors(splits, rules, segments, 10, 11, map[string]int64{"seg": 12}))
	assert.Equal(t, int64(10), splits.ChangeNumber())
	assert.Equal(t, int64(11), rules.ChangeNumber())
	assert.Equal(t, int64(12), segments.ChangeNumber("seg"))
	assert.Equal(t, map[string]int64{"seg": 12}, segments.ServedTillCaps())

	reloadedSplits := NewSplitChangesCollection(db, logging.NewLogger(nil))
	reloadedRules := NewRBChangesCollection(db, logging.NewLogger(nil))
	reloadedSegments := NewSegmentChangesCollection(db, logging.NewLogger(nil))
	assert.Equal(t, int64(10), reloadedSplits.ChangeNumber())
	assert.Equal(t, int64(11), reloadedRules.ChangeNumber())
	assert.Equal(t, int64(12), reloadedSegments.ChangeNumber("seg"))
	assert.Equal(t, map[string]int64{"seg": 12}, reloadedSegments.ServedTillCaps())
}

func TestApplyRestoreCursorsFreshDBCreatesEntityBuckets(t *testing.T) {
	db, err := NewBoltWrapper(BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	splits := NewSplitChangesCollection(db, logging.NewLogger(nil))
	rules := NewRBChangesCollection(db, logging.NewLogger(nil))

	require.NoError(t, ApplyRestoreCursors(splits, rules, nil, 10, 11, nil))

	reloadedSplits := NewSplitChangesCollection(db, logging.NewLogger(nil))
	reloadedRules := NewRBChangesCollection(db, logging.NewLogger(nil))
	flags, err := reloadedSplits.FetchAll()
	assert.NoError(t, err)
	assert.Empty(t, flags)
	ruleBasedSegments, err := reloadedRules.FetchAll()
	assert.NoError(t, err)
	assert.Empty(t, ruleBasedSegments)
	assert.Equal(t, int64(10), reloadedSplits.ChangeNumber())
	assert.Equal(t, int64(11), reloadedRules.ChangeNumber())
	flagCap, ok := reloadedSplits.ServedTillCap()
	assert.True(t, ok)
	assert.Equal(t, int64(10), flagCap)
	ruleCap, ok := reloadedRules.ServedTillCap()
	assert.True(t, ok)
	assert.Equal(t, int64(11), ruleCap)
}

func TestApplyRestoreCursorsRejectsReadOnlyAndCorruptRecords(t *testing.T) {
	t.Run("flag metadata write", func(t *testing.T) {
		db, err := NewBoltWrapper(BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		wrapper := &readOnlyUpdateWrapper{BoltDBWrapper: db}
		splits := NewSplitChangesCollection(wrapper, logging.NewLogger(nil))
		require.Error(t, ApplyRestoreCursors(splits, nil, nil, 1, -1, nil))
	})

	t.Run("rule metadata write", func(t *testing.T) {
		db, err := NewBoltWrapper(BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		wrapper := &readOnlyUpdateWrapper{BoltDBWrapper: db}
		splits := NewSplitChangesCollection(wrapper, logging.NewLogger(nil))
		rules := NewRBChangesCollection(wrapper, logging.NewLogger(nil))
		require.Error(t, ApplyRestoreCursors(splits, rules, nil, -1, 1, nil))
	})

	t.Run("segment bucket creation", func(t *testing.T) {
		db, err := NewBoltWrapper(BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		wrapper := &readOnlyUpdateWrapper{BoltDBWrapper: db}
		splits := NewSplitChangesCollection(wrapper, logging.NewLogger(nil))
		segments := NewSegmentChangesCollection(wrapper, logging.NewLogger(nil))
		require.Error(t, ApplyRestoreCursors(splits, nil, segments, -1, -1, map[string]int64{"seg": 1}))
	})

	t.Run("corrupt segment record", func(t *testing.T) {
		db, err := NewBoltWrapper(BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		require.NoError(t, db.Update(func(tx *bolt.Tx) error {
			bucket, err := tx.CreateBucketIfNotExists([]byte(segmentChangesCollectionName))
			if err != nil {
				return err
			}
			return bucket.Put([]byte("bad"), []byte("not-gob"))
		}))
		splits := NewSplitChangesCollection(db, logging.NewLogger(nil))
		segments := NewSegmentChangesCollection(db, logging.NewLogger(nil))
		require.Error(t, ApplyRestoreCursors(splits, nil, segments, -1, -1, map[string]int64{"bad": 1}))
	})
}

func TestClearServedTillCapsLifecycleAndFailures(t *testing.T) {
	t.Run("clear persists and updates the cache", func(t *testing.T) {
		db, err := NewBoltWrapper(BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		segments := NewSegmentChangesCollection(db, logging.NewLogger(nil))
		require.NoError(t, segments.Update("seg", set.NewSet("key"), set.NewSet(), 1))
		require.NoError(t, segments.SetRestoreCursor("seg", 4))
		require.NoError(t, segments.ClearServedTillCaps())
		assert.Empty(t, segments.ServedTillCaps())
		item, err := segments.Fetch("seg")
		require.NoError(t, err)
		assert.False(t, item.hasServedTillCap())
	})

	t.Run("missing record", func(t *testing.T) {
		db, err := NewBoltWrapper(BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		segments := NewSegmentChangesCollection(db, logging.NewLogger(nil))
		segments.servedTillCaps["missing"] = 1
		require.Error(t, segments.ClearServedTillCaps())
	})

	t.Run("write failure", func(t *testing.T) {
		db, err := NewBoltWrapper(BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		wrapper := &failingBoltWrapper{BoltDBWrapper: db}
		segments := NewSegmentChangesCollection(wrapper, logging.NewLogger(nil))
		require.NoError(t, segments.Update("seg", set.NewSet("key"), set.NewSet(), 1))
		require.NoError(t, segments.SetRestoreCursor("seg", 4))
		wrapper.failUpdates = true
		require.Error(t, segments.ClearServedTillCaps())
		assert.Equal(t, map[string]int64{"seg": 4}, segments.ServedTillCaps())
	})
}

func TestSegmentRecordTransactionsRejectReadOnlyWrites(t *testing.T) {
	db, err := NewBoltWrapper(BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	wrapper := &readOnlyUpdateWrapper{BoltDBWrapper: db}
	segments := NewSegmentChangesCollection(wrapper, logging.NewLogger(nil))
	require.Error(t, segments.saveRecord("seg", &SegmentChangesItem{Name: "seg", Keys: map[string]SegmentKey{}}))
	require.Error(t, segments.deleteRecord("seg"))
}

func TestApplyRestoreCursorsRejectsCollectionsOnDifferentDatabases(t *testing.T) {
	flagDB, err := NewBoltWrapper(BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = flagDB.Discard() })
	ruleDB, err := NewBoltWrapper(BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ruleDB.Discard() })
	splits := NewSplitChangesCollection(flagDB, logging.NewLogger(nil))
	rules := NewRBChangesCollection(ruleDB, logging.NewLogger(nil))
	segments := NewSegmentChangesCollection(ruleDB, logging.NewLogger(nil))

	require.Error(t, ApplyRestoreCursors(splits, rules, nil, 5, 6, nil))
	require.NoError(t, segments.Update("seg", set.NewSet("key"), set.NewSet(), 1))
	err = ApplyRestoreCursors(splits, nil, segments, 5, -1, map[string]int64{"seg": 3})
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrorKeyNotFound)
	assert.Equal(t, int64(0), splits.ChangeNumber(), "a rejected restore must not advance the split cursor")
	assert.Equal(t, int64(0), rules.ChangeNumber(), "a rejected restore must not advance the rule cursor")
	assert.Equal(t, int64(1), segments.ChangeNumber("seg"), "a rejected restore must not advance the segment cursor")
	assert.Equal(t, int64(0), NewSplitChangesCollection(flagDB, logging.NewLogger(nil)).ChangeNumber())
	assert.Equal(t, int64(0), NewRBChangesCollection(ruleDB, logging.NewLogger(nil)).ChangeNumber())
	assert.Equal(t, int64(1), NewSegmentChangesCollection(ruleDB, logging.NewLogger(nil)).ChangeNumber("seg"))
}
