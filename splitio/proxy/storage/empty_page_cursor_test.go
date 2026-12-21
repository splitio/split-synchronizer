package storage

import (
	"testing"

	"github.com/splitio/go-split-commons/v10/flagsets"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEmptyPagesAdvancePublicFlagResponses(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dbw.Discard() })
	splits := NewProxySplitStorage(dbw, logging.NewLogger(nil), flagsets.NewFlagSetFilter(nil), false)

	splits.Update(nil, nil, 10)
	first, err := splits.ChangesSince(-1, nil)
	require.NoError(t, err)
	assert.Equal(t, int64(10), first.Till)
	assert.Empty(t, first.Splits)

	splits.Update(nil, nil, 11)
	next, err := splits.ChangesSince(10, nil)
	require.NoError(t, err)
	assert.Equal(t, int64(11), next.Till)
	assert.Empty(t, next.Splits)
	cn, err := splits.ChangeNumber()
	require.NoError(t, err)
	assert.Equal(t, int64(11), cn)
}

func TestEmptyPagesAdvancePublicRuleBasedSegmentResponses(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dbw.Discard() })
	rbs := NewProxyRuleBasedSegmentsStorage(dbw, logging.NewLogger(nil), false)

	require.NoError(t, rbs.Update(nil, nil, 10))
	first, err := rbs.ChangesSince(-1)
	require.NoError(t, err)
	assert.Equal(t, int64(10), first.Till)
	assert.Empty(t, first.RuleBasedSegments)

	require.NoError(t, rbs.Update(nil, nil, 11))
	next, err := rbs.ChangesSince(10)
	require.NoError(t, err)
	assert.Equal(t, int64(11), next.Till)
	assert.Empty(t, next.RuleBasedSegments)
	cn, err := rbs.ChangeNumber()
	require.NoError(t, err)
	assert.Equal(t, int64(11), cn)
}

func TestEmptyPagesAdvancePublicSegmentResponses(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dbw.Discard() })
	segments := NewProxySegmentStorage(dbw, logging.NewLogger(nil), false)

	require.NoError(t, segments.Update("seg", set.NewSet(), set.NewSet(), 10))
	first, err := segments.ChangesSince("seg", -1)
	require.NoError(t, err)
	assert.Equal(t, int64(10), first.Till)
	assert.Empty(t, first.Added)
	assert.Empty(t, first.Removed)

	require.NoError(t, segments.Update("seg", set.NewSet(), set.NewSet(), 11))
	next, err := segments.ChangesSince("seg", 10)
	require.NoError(t, err)
	assert.Equal(t, int64(11), next.Till)
	assert.Empty(t, next.Added)
	assert.Empty(t, next.Removed)
	cn, err := segments.ChangeNumber("seg")
	require.NoError(t, err)
	assert.Equal(t, int64(11), cn)
}
