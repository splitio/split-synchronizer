package persistent

import (
	"testing"

	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nonBoltCollection satisfies CollectionWrapper without being a Bolt collection.
type nonBoltCollection struct{ CollectionWrapper }

// A flag-only restore must not require a Bolt rule-based segment collection when no rule cursor is written.
func TestApplyRestoreCursorsFlagOnlyIgnoresRuleBasedCollection(t *testing.T) {
	db, err := NewBoltWrapper(BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	splits := NewSplitChangesCollection(db, logging.NewLogger(nil))

	cases := []struct {
		name string
		rbs  *RBChangesCollection
	}{
		{name: "nil rule-based collection", rbs: nil},
		{name: "non-bolt rule-based collection", rbs: &RBChangesCollection{collection: nonBoltCollection{}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, ApplyRestoreCursors(splits, tc.rbs, nil, 5, -1, nil))
		})
	}
}

// Gob omits zero values, so a non-nil pointer to a zero cap decodes as nil. The presence marker must keep the cap.
func TestSegmentRestoreCursorZeroCapSurvivesReload(t *testing.T) {
	db, err := NewBoltWrapper(BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	collection := NewSegmentChangesCollection(db, logging.NewLogger(nil))
	require.NoError(t, collection.Update("seg", set.NewSet("k"), set.NewSet(), 7))
	require.NoError(t, collection.SetRestoreCursor("seg", 0))

	reloaded := NewSegmentChangesCollection(db, logging.NewLogger(nil))
	cn, ok := reloaded.ServedTillCaps()["seg"]
	require.True(t, ok, "a zero cap must survive the reload")
	assert.Equal(t, int64(0), cn)
	assert.Equal(t, int64(0), reloaded.ChangeNumber("seg"), "the cap must beat the max-key fallback")
}

func TestSegmentRestoreZeroCapPointerSurvivesRestore(t *testing.T) {
	db, err := NewBoltWrapper(BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	collection := NewSegmentChangesCollection(db, logging.NewLogger(nil))

	zero := int64(0)
	require.NoError(t, collection.Restore(SegmentChangesItem{
		Name:          "seg",
		ChangeNumber:  7,
		ServedTillCap: &zero,
		Keys:          map[string]SegmentKey{"k": {Name: "k", ChangeNumber: 7}},
	}))

	reloaded := NewSegmentChangesCollection(db, logging.NewLogger(nil))
	cn, ok := reloaded.ServedTillCaps()["seg"]
	require.True(t, ok)
	assert.Equal(t, int64(0), cn)
}

func TestApplyRestoreCursorsRequiresRuleBasedCollection(t *testing.T) {
	db, err := NewBoltWrapper(BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	splits := NewSplitChangesCollection(db, logging.NewLogger(nil))

	cases := []struct {
		name string
		rbs  *RBChangesCollection
	}{
		{name: "nil rule-based collection", rbs: nil},
		{name: "non-bolt rule-based collection", rbs: &RBChangesCollection{collection: nonBoltCollection{}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Error(t, ApplyRestoreCursors(splits, tc.rbs, nil, 5, 6, nil))
		})
	}
}
