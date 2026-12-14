package persistent

import (
	"testing"

	"github.com/splitio/go-toolkit/v5/logging"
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
