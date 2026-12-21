package storage

import (
	"testing"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/flagsets"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/optimized"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSplitCandidateHistoryAndReplacement(t *testing.T) {
	db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	wrapper := &toggledBoltWrapper{BoltDBWrapper: db}
	splits := NewProxySplitStorage(wrapper, logging.NewLogger(nil), flagsets.NewFlagSetFilter(nil), false)

	require.NoError(t, splits.UpdateCandidate([]dtos.SplitDTO{
		{Name: "keep", ChangeNumber: 5, Status: "ACTIVE"},
		{Name: "stale", ChangeNumber: 5, Status: "ACTIVE"},
	}, nil, 5))
	require.NoError(t, splits.UpdateCandidate([]dtos.SplitDTO{{Name: "older", ChangeNumber: 4, Status: "ACTIVE"}}, nil, 4))
	assert.Equal(t, int64(5), splits.OldestKnownCN())
	assert.NotContains(t, splitNames(splits.All()), "older")

	wrapper.down = true
	require.Error(t, splits.UpdateCandidate([]dtos.SplitDTO{{Name: "failed", ChangeNumber: 6, Status: "ACTIVE"}}, nil, 6))
	require.Error(t, splits.ReplaceAll([]dtos.SplitDTO{{Name: "failed", ChangeNumber: 6, Status: "ACTIVE"}}, 6))
	wrapper.down = false

	history := splits.ExportHistory()
	require.Len(t, history, 2)
	splits.ReplaceHistory([]optimized.FeatureView{history[1], history[0]})
	assert.Positive(t, splits.HistoryBytes())

	require.NoError(t, splits.ReplaceAll([]dtos.SplitDTO{
		{Name: "active", ChangeNumber: 7, Status: "ACTIVE"},
		{Name: "archived", ChangeNumber: 7, Status: "ARCHIVED"},
	}, 7))
	assert.Equal(t, []string{"active"}, splitNames(splits.All()))
	assert.Equal(t, int64(7), splits.OldestKnownCN())
	assert.NotNil(t, splits.RuleBasedSegmentNames())

	changes, err := splits.ChangesSince(-1, nil)
	require.NoError(t, err)
	assert.Equal(t, int64(7), changes.Till)
	assert.Equal(t, []string{"active"}, splitNames(changes.Splits))
}

func TestSplitRestoreCapAndLegacyCursorBehavior(t *testing.T) {
	t.Run("persisted cap is restored and lifted", func(t *testing.T) {
		db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		disk := persistent.NewSplitChangesCollection(db, logging.NewLogger(nil))
		require.NoError(t, disk.UpdateWithError([]dtos.SplitDTO{{Name: "stored", ChangeNumber: 1, Status: "ACTIVE"}}, nil, 1))
		require.NoError(t, disk.SetRestoreCursor(4))
		splits := NewProxySplitStorage(db, logging.NewLogger(nil), flagsets.NewFlagSetFilter(nil), true)
		assert.Equal(t, int64(4), mustCN(t, splits))
		splits.LiftServedTillCap()
		assert.Equal(t, int64(4), mustCN(t, splits), "lifting the cap must retain the restored in-memory cursor")
		assert.Equal(t, int64(10), splits.tillCap.apply("", 10, 0), "lifting must remove the in-memory cap")
		reloaded := persistent.NewSplitChangesCollection(db, logging.NewLogger(nil))
		assert.Equal(t, int64(4), reloaded.ChangeNumber(), "lifting the cap must retain the persisted committed cursor")
		_, capped := reloaded.ServedTillCap()
		assert.False(t, capped, "lifting the cap must clear the persisted cap")
	})

	t.Run("clear failure is logged and the in-memory cap still lifts", func(t *testing.T) {
		db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		wrapper := &toggledBoltWrapper{BoltDBWrapper: db, down: true}
		logger := &storageReviewLogger{}
		splits := NewProxySplitStorage(wrapper, logger, flagsets.NewFlagSetFilter(nil), false)
		splits.CapServedTill(2)
		splits.LiftServedTillCap()
		require.Len(t, logger.errors, 1)
		assert.Contains(t, logger.errors[0], "clearing persisted feature flag restore cap")
	})

	t.Run("effective cursor prefers a restore cap and otherwise uses the newest entity", func(t *testing.T) {
		entities := []dtos.SplitDTO{{ChangeNumber: 9}, {ChangeNumber: 6}}
		assert.Equal(t, int64(3), EffectiveFlagCursor(3, true, entities))
		assert.Equal(t, int64(9), EffectiveFlagCursor(3, false, entities))
	})
}

func TestRBUpdatesRestoreCapsAndReplacement(t *testing.T) {
	t.Run("updates and replacement keep one consistent cursor", func(t *testing.T) {
		db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		wrapper := &toggledBoltWrapper{BoltDBWrapper: db}
		rules := NewProxyRuleBasedSegmentsStorage(wrapper, logging.NewLogger(nil), false)
		require.NoError(t, rules.Update([]dtos.RuleBasedSegmentDTO{
			{Name: "keep", ChangeNumber: 5, Status: "ACTIVE"},
			{Name: "stale", ChangeNumber: 5, Status: "ACTIVE"},
		}, nil, 5))
		require.NoError(t, rules.Update([]dtos.RuleBasedSegmentDTO{{Name: "older", ChangeNumber: 4, Status: "ACTIVE"}}, nil, 4))
		require.NoError(t, rules.Update(nil, nil, 6))
		assert.Equal(t, int64(5), rules.OldestKnownCN())

		wrapper.down = true
		require.Error(t, rules.ReplaceAll([]dtos.RuleBasedSegmentDTO{{Name: "failed", ChangeNumber: 7, Status: "ACTIVE"}}, 7))
		wrapper.down = false
		require.NoError(t, rules.ReplaceAll([]dtos.RuleBasedSegmentDTO{
			{Name: "active", ChangeNumber: 7, Status: "ACTIVE"},
			{Name: "archived", ChangeNumber: 7, Status: "ARCHIVED"},
		}, 7))
		assert.Equal(t, []string{"active"}, rbsNames(rules.All()))
		assert.Equal(t, int64(7), rules.OldestKnownCN())
		changes, err := rules.ChangesSince(-1)
		require.NoError(t, err)
		assert.Equal(t, []string{"active"}, rbsNames(changes.RuleBasedSegments))
	})

	t.Run("persisted cap is restored and lifted", func(t *testing.T) {
		db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		disk := persistent.NewRBChangesCollection(db, logging.NewLogger(nil))
		require.NoError(t, disk.UpdateWithError([]dtos.RuleBasedSegmentDTO{{Name: "stored", ChangeNumber: 1, Status: "ACTIVE"}}, nil, 1))
		require.NoError(t, disk.SetRestoreCursor(4))
		rules := NewProxyRuleBasedSegmentsStorage(db, logging.NewLogger(nil), true)
		assert.Equal(t, int64(4), mustRBCN(t, rules))
		rules.LiftServedTillCap()
		assert.Equal(t, int64(4), mustRBCN(t, rules), "lifting the cap must retain the restored in-memory cursor")
		assert.Equal(t, int64(10), rules.tillCap.apply("", 10, 0), "lifting must remove the in-memory cap")
		reloaded := persistent.NewRBChangesCollection(db, logging.NewLogger(nil))
		assert.Equal(t, int64(4), reloaded.ChangeNumber(), "lifting the cap must retain the persisted committed cursor")
		_, capped := reloaded.ServedTillCap()
		assert.False(t, capped, "lifting the cap must clear the persisted cap")
	})

	t.Run("legacy restore advances to the newest entity", func(t *testing.T) {
		db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		disk := persistent.NewRBChangesCollection(db, logging.NewLogger(nil))
		require.NoError(t, disk.UpdateWithError([]dtos.RuleBasedSegmentDTO{{Name: "newer", ChangeNumber: 9, Status: "ACTIVE"}}, nil, 3))
		rules := NewProxyRuleBasedSegmentsStorage(db, logging.NewLogger(nil), true)
		assert.Equal(t, int64(9), mustRBCN(t, rules))
	})

	t.Run("clear failure is logged and the in-memory cap still lifts", func(t *testing.T) {
		db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		wrapper := &toggledBoltWrapper{BoltDBWrapper: db, down: true}
		logger := &storageReviewLogger{}
		rules := NewProxyRuleBasedSegmentsStorage(wrapper, logger, false)
		rules.CapServedTill(2)
		rules.LiftServedTillCap()
		require.Len(t, logger.errors, 1)
		assert.Contains(t, logger.errors[0], "clearing persisted rule-based segment restore cap")
	})
}

func TestMetadataOnlyRestorePreloadsFlagAndRBSCursors(t *testing.T) {
	db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	splits := persistent.NewSplitChangesCollection(db, logging.NewLogger(nil))
	rules := persistent.NewRBChangesCollection(db, logging.NewLogger(nil))
	require.NoError(t, persistent.ApplyRestoreCursors(splits, rules, nil, 10, 11, nil))

	reloadedSplits := persistent.NewSplitChangesCollection(db, logging.NewLogger(nil))
	reloadedRules := persistent.NewRBChangesCollection(db, logging.NewLogger(nil))
	flags, err := reloadedSplits.FetchAll()
	assert.NoError(t, err)
	assert.Empty(t, flags)
	ruleBasedSegments, err := reloadedRules.FetchAll()
	assert.NoError(t, err)
	assert.Empty(t, ruleBasedSegments)

	flagStorage := NewProxySplitStorage(db, logging.NewLogger(nil), flagsets.NewFlagSetFilter(nil), true)
	ruleStorage := NewProxyRuleBasedSegmentsStorage(db, logging.NewLogger(nil), true)
	assert.Empty(t, flagStorage.All())
	assert.Empty(t, ruleStorage.All())
	assert.Equal(t, int64(10), mustCN(t, flagStorage))
	assert.Equal(t, int64(11), mustRBCN(t, ruleStorage))
}
