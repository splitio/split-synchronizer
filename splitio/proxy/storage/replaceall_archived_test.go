package storage

import (
	"testing"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/engine/grammar/constants"
	"github.com/splitio/go-split-commons/v10/flagsets"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReplaceAllArchivedFlagsSnapshotHistoryAndBoltReconstruction(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dbw.Discard() })
	logger := logging.NewLogger(nil)
	splits := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), false)

	require.NoError(t, splits.ReplaceAll([]dtos.SplitDTO{
		{Name: "replacement", ChangeNumber: 10, Status: constants.SplitStatusActive, TrafficTypeName: "user"},
		{Name: "stale", ChangeNumber: 10, Status: constants.SplitStatusActive, TrafficTypeName: "user"},
	}, 10))
	replacement := []dtos.SplitDTO{
		{Name: "live", ChangeNumber: 20, Status: constants.SplitStatusActive, TrafficTypeName: "user", Sets: []string{"live-set"}, Conditions: flagSegmentConditions("live-segment")},
		{Name: "replacement", ChangeNumber: 20, Status: constants.SplitStatusArchived, TrafficTypeName: "user", Sets: []string{"replacement-set"}, Conditions: flagSegmentConditions("replacement-segment")},
		{Name: "archived-new", ChangeNumber: 20, Status: constants.SplitStatusArchived, TrafficTypeName: "user", Sets: []string{"archived-new-set"}, Conditions: flagSegmentConditions("archived-new-segment")},
	}
	require.NoError(t, splits.ReplaceAll(replacement, 20))

	assertReplaceAllArchivedFlags := func(t *testing.T, current *ProxySplitStorageImpl) {
		t.Helper()
		assert.Equal(t, []string{"live"}, splitNames(current.All()))
		assert.Equal(t, []string{"live"}, current.SplitNames())
		assert.Nil(t, current.Split("replacement"))
		assert.Nil(t, current.Split("archived-new"))
		assert.Equal(t, []string{"live-set"}, current.GetAllFlagSetNames())
		namesBySet := current.GetNamesByFlagSets([]string{"live-set", "replacement-set", "archived-new-set"})
		assert.Equal(t, []string{"live"}, namesBySet["live-set"])
		assert.Empty(t, namesBySet["replacement-set"])
		assert.Empty(t, namesBySet["archived-new-set"])
		assert.True(t, current.SegmentNames().Has("live-segment"))
		assert.False(t, current.SegmentNames().Has("replacement-segment"))
		assert.False(t, current.SegmentNames().Has("archived-new-segment"))

		snapshot, err := current.ChangesSince(-1, nil)
		require.NoError(t, err)
		assert.Equal(t, int64(20), snapshot.Till)
		assert.Equal(t, []string{"live"}, splitNames(snapshot.Splits))

		views := current.historic.GetUpdatedSince(19, nil)
		history := make(map[string]bool, len(views))
		for _, view := range views {
			history[view.Name] = view.Active
		}
		assert.Equal(t, map[string]bool{"live": true, "replacement": false, "archived-new": false}, history)

		stored, err := current.db.FetchAll()
		require.NoError(t, err)
		statuses := make(map[string]string, len(stored))
		for _, item := range stored {
			statuses[item.Name] = item.Status
		}
		assert.Equal(t, map[string]string{
			"live": constants.SplitStatusActive, "replacement": constants.SplitStatusArchived, "archived-new": constants.SplitStatusArchived,
		}, statuses)
	}

	t.Run("in memory", func(t *testing.T) { assertReplaceAllArchivedFlags(t, splits) })
	t.Run("Bolt reconstruction", func(t *testing.T) {
		assertReplaceAllArchivedFlags(t, NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), true))
	})
}

func TestReplaceAllArchivedRuleBasedSegmentsSnapshotHistoryAndBoltReconstruction(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dbw.Discard() })
	logger := logging.NewLogger(nil)
	rbs := NewProxyRuleBasedSegmentsStorage(dbw, logger, false)

	require.NoError(t, rbs.ReplaceAll([]dtos.RuleBasedSegmentDTO{
		{Name: "replacement", ChangeNumber: 10, Status: constants.SplitStatusActive, TrafficTypeName: "user"},
		{Name: "stale", ChangeNumber: 10, Status: constants.SplitStatusActive, TrafficTypeName: "user"},
	}, 10))
	replacement := []dtos.RuleBasedSegmentDTO{
		{Name: "live", ChangeNumber: 20, Status: constants.SplitStatusActive, TrafficTypeName: "user", Conditions: rbsSegmentConditions("live-segment")},
		{Name: "replacement", ChangeNumber: 20, Status: constants.SplitStatusArchived, TrafficTypeName: "user", Conditions: rbsSegmentConditions("replacement-segment")},
		{Name: "archived-new", ChangeNumber: 20, Status: constants.SplitStatusArchived, TrafficTypeName: "user", Conditions: rbsSegmentConditions("archived-new-segment")},
	}
	require.NoError(t, rbs.ReplaceAll(replacement, 20))

	assertReplaceAllArchivedRBS := func(t *testing.T, current *ProxyRuleBasedSegmentsStorageImpl) {
		t.Helper()
		all := current.All()
		require.Len(t, all, 1)
		assert.Equal(t, "live", all[0].Name)
		names, err := current.RuleBasedSegmentNames()
		require.NoError(t, err)
		assert.Equal(t, []string{"live"}, names)
		assert.True(t, current.Contains([]string{"live"}))
		assert.False(t, current.Contains([]string{"replacement"}))
		assert.False(t, current.Contains([]string{"archived-new"}))
		assert.True(t, current.Segments().Has("live-segment"))
		assert.False(t, current.Segments().Has("replacement-segment"))
		assert.False(t, current.Segments().Has("archived-new-segment"))

		snapshot, err := current.ChangesSince(-1)
		require.NoError(t, err)
		assert.Equal(t, int64(20), snapshot.Till)
		require.Len(t, snapshot.RuleBasedSegments, 1)
		assert.Equal(t, "live", snapshot.RuleBasedSegments[0].Name)

		views := current.historic.GetUpdatedSince(19)
		history := make(map[string]bool, len(views))
		for _, view := range views {
			history[view.Name] = view.Active
		}
		assert.Equal(t, map[string]bool{"live": true, "replacement": false, "archived-new": false}, history)

		stored, err := current.db.FetchAll()
		require.NoError(t, err)
		statuses := make(map[string]string, len(stored))
		for _, item := range stored {
			statuses[item.Name] = item.Status
		}
		assert.Equal(t, map[string]string{
			"live": constants.SplitStatusActive, "replacement": constants.SplitStatusArchived, "archived-new": constants.SplitStatusArchived,
		}, statuses)
	}

	t.Run("in memory", func(t *testing.T) { assertReplaceAllArchivedRBS(t, rbs) })
	t.Run("Bolt reconstruction", func(t *testing.T) {
		assertReplaceAllArchivedRBS(t, NewProxyRuleBasedSegmentsStorage(dbw, logger, true))
	})
}

func flagSegmentConditions(segment string) []dtos.ConditionDTO {
	return []dtos.ConditionDTO{{MatcherGroup: dtos.MatcherGroupDTO{Matchers: []dtos.MatcherDTO{{
		MatcherType: constants.MatcherTypeInSegment,
		UserDefinedSegment: &dtos.UserDefinedSegmentMatcherDataDTO{
			SegmentName: segment,
		},
	}}}}}
}

func rbsSegmentConditions(segment string) []dtos.RuleBasedConditionDTO {
	return []dtos.RuleBasedConditionDTO{{MatcherGroup: dtos.MatcherGroupDTO{Matchers: []dtos.MatcherDTO{{
		MatcherType: constants.MatcherTypeInSegment,
		UserDefinedSegment: &dtos.UserDefinedSegmentMatcherDataDTO{
			SegmentName: segment,
		},
	}}}}}
}
