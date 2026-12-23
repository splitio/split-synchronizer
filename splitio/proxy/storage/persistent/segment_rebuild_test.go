package persistent

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type rebuildFaultCollection struct {
	CollectionWrapper
	saveErr     error
	deleteErr   error
	fetchErr    error
	deleteCalls int
	events      *[]string
	label       string
}

func (f *rebuildFaultCollection) SaveAs(key []byte, item interface{}) error {
	f.record("save")
	if f.saveErr != nil {
		return f.saveErr
	}
	return f.CollectionWrapper.SaveAs(key, item)
}

func (f *rebuildFaultCollection) Delete(key []byte) error {
	f.deleteCalls++
	f.record("delete")
	if f.deleteErr != nil {
		return f.deleteErr
	}
	return f.CollectionWrapper.Delete(key)
}

func (f *rebuildFaultCollection) FetchBy(key []byte) ([]byte, error) {
	if f.fetchErr != nil {
		return nil, f.fetchErr
	}
	return f.CollectionWrapper.FetchBy(key)
}

func (f *rebuildFaultCollection) record(operation string) {
	if f.events != nil {
		*f.events = append(*f.events, f.label+":"+operation)
	}
}

func newRebuildTestCollection(t *testing.T) *SegmentChangesCollectionImpl {
	t.Helper()
	dbw, err := NewBoltWrapper(BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dbw.Discard()) })
	return NewSegmentChangesCollection(dbw, logging.NewLogger(nil))
}

func seedRemovalHighWater(t *testing.T, c *SegmentChangesCollectionImpl) {
	t.Helper()
	require.NoError(t, c.Update("seg", set.NewSet("active"), set.NewSet(), 100))
	require.NoError(t, c.Update("seg", set.NewSet(), set.NewSet("active"), 150))
	require.NoError(t, c.collection.SaveAs([]byte("seg"), "corrupt"))
}

func TestUnreadableSegmentPreservesHighWaterBeforeDelete(t *testing.T) {
	t.Run("marker with removal high water precedes delete", func(t *testing.T) {
		c := newRebuildTestCollection(t)
		seedRemovalHighWater(t, c)
		_, err := c.Fetch("seg")
		assert.ErrorIs(t, err, ErrSegmentUnreadable)

		events := []string{}
		c.rebuilds = &rebuildFaultCollection{CollectionWrapper: c.rebuilds, events: &events, label: "marker"}
		c.collection = &rebuildFaultCollection{CollectionWrapper: c.collection, events: &events, label: "record"}
		err = c.Update("seg", set.NewSet("ignored"), set.NewSet(), 200)
		require.ErrorIs(t, err, ErrSegmentUnreadable)
		assert.Equal(t, []string{"marker:save", "record:delete"}, events)
		state := c.SegmentRebuildState("seg")
		assert.True(t, state.Pending)
		assert.Equal(t, int64(1), state.Marker.Generation)
		assert.True(t, state.Marker.HighWaterPresent)
		assert.Equal(t, int64(150), state.Marker.HighWater)
		assert.Equal(t, int64(-1), c.ChangeNumber("seg"))
		_, err = c.Fetch("seg")
		assert.ErrorIs(t, err, ErrorKeyNotFound)
	})

	t.Run("marker save failure preserves record and cursor", func(t *testing.T) {
		c := newRebuildTestCollection(t)
		seedRemovalHighWater(t, c)
		events := []string{}
		c.rebuilds = &rebuildFaultCollection{CollectionWrapper: c.rebuilds, saveErr: errors.New("marker save"), events: &events, label: "marker"}
		c.collection = &rebuildFaultCollection{CollectionWrapper: c.collection, events: &events, label: "record"}
		err := c.Update("seg", set.NewSet("ignored"), set.NewSet(), 200)
		require.ErrorIs(t, err, ErrSegmentUnreadable)
		assert.Equal(t, []string{"marker:save"}, events)
		assert.False(t, c.SegmentRebuildState("seg").Pending)
		assert.Equal(t, int64(150), c.ChangeNumber("seg"))
		_, err = c.Fetch("seg")
		assert.ErrorIs(t, err, ErrSegmentUnreadable)
	})

	t.Run("delete failure leaves pending marker and unreadable record", func(t *testing.T) {
		c := newRebuildTestCollection(t)
		seedRemovalHighWater(t, c)
		c.collection = &rebuildFaultCollection{CollectionWrapper: c.collection, deleteErr: errors.New("delete")}
		err := c.Update("seg", set.NewSet("ignored"), set.NewSet(), 200)
		require.ErrorIs(t, err, ErrSegmentUnreadable)
		state := c.SegmentRebuildState("seg")
		assert.True(t, state.Pending)
		assert.Equal(t, int64(150), state.Marker.HighWater)
		assert.Equal(t, int64(-1), c.ChangeNumber("seg"))
		_, err = c.Fetch("seg")
		assert.ErrorIs(t, err, ErrSegmentUnreadable)
	})

	t.Run("corrupt at boot has unknown high water and rebuilt till floor", func(t *testing.T) {
		c := newRebuildTestCollection(t)
		require.NoError(t, c.collection.SaveAs([]byte("seg"), "corrupt"))
		c = NewSegmentChangesCollection(c.collection.(*BoltDBCollectionWrapper).db, logging.NewLogger(nil))
		err := c.Update("seg", set.NewSet("ignored"), set.NewSet(), 200)
		require.ErrorIs(t, err, ErrSegmentUnreadable)
		state := c.SegmentRebuildState("seg")
		assert.True(t, state.Pending)
		assert.False(t, state.Marker.HighWaterPresent)
		require.NoError(t, c.Update("seg", set.NewSet("new"), set.NewSet(), 200))
		state = c.SegmentRebuildState("seg")
		assert.False(t, state.Pending)
		assert.True(t, state.Floor.Present)
		assert.Equal(t, int64(200), state.Floor.Value)
	})

	t.Run("transient fetch error is not unreadable and creates no marker", func(t *testing.T) {
		c := newRebuildTestCollection(t)
		require.NoError(t, c.Update("seg", set.NewSet("key"), set.NewSet(), 150))
		transient := errors.New("transient bolt read")
		c.collection = &rebuildFaultCollection{CollectionWrapper: c.collection, fetchErr: transient}
		err := c.Update("seg", set.NewSet("new"), set.NewSet(), 200)
		require.ErrorIs(t, err, transient)
		assert.NotErrorIs(t, err, ErrSegmentUnreadable)
		assert.False(t, c.SegmentRebuildState("seg").Pending)
		assert.Equal(t, int64(150), c.ChangeNumber("seg"))
		_, err = c.Fetch("seg")
		assert.ErrorIs(t, err, transient)
		assert.NotErrorIs(t, err, ErrSegmentUnreadable)
	})
}

type durableRebuildFixture struct {
	path       string
	db         *BoltDBWrapper
	collection *SegmentChangesCollectionImpl
}

func newDurableRebuildFixture(t *testing.T) *durableRebuildFixture {
	t.Helper()
	f := &durableRebuildFixture{path: filepath.Join(t.TempDir(), "state.db")}
	var err error
	f.db, err = NewBoltWrapper(f.path, nil)
	require.NoError(t, err)
	f.collection = NewSegmentChangesCollection(f.db, logging.NewLogger(nil))
	t.Cleanup(func() { require.NoError(t, f.db.Discard()) })
	return f
}

func (f *durableRebuildFixture) reopen(t *testing.T) {
	t.Helper()
	require.NoError(t, f.db.Discard())
	var err error
	f.db, err = NewBoltWrapper(f.path, nil)
	require.NoError(t, err)
	f.collection = NewSegmentChangesCollection(f.db, logging.NewLogger(nil))
}

func TestSegmentRebuildMarkerCrashRecovery(t *testing.T) {
	t.Run("blind replacement survives save and marker clear failures", func(t *testing.T) {
		f := newDurableRebuildFixture(t)
		c := f.collection
		require.NoError(t, c.Update("seg", set.NewSet("old"), set.NewSet(), 150))
		require.NoError(t, c.collection.SaveAs([]byte("seg"), "corrupt"))
		record := &rebuildFaultCollection{CollectionWrapper: c.collection, deleteErr: errors.New("delete")}
		marker := &rebuildFaultCollection{CollectionWrapper: c.rebuilds}
		c.collection = record
		c.rebuilds = marker
		require.ErrorIs(t, c.Update("seg", set.NewSet("ignored"), set.NewSet(), 200), ErrSegmentUnreadable)
		assert.True(t, c.SegmentRebuildState("seg").Pending)

		record.deleteErr = nil
		record.fetchErr = errors.New("the old record must not be read")
		saveFailure := errors.New("rebuilt record save")
		record.saveErr = saveFailure
		err := c.Update("seg", set.NewSet("new"), set.NewSet("stale"), 200)
		require.ErrorIs(t, err, saveFailure)
		assert.Zero(t, marker.deleteCalls)
		assert.True(t, c.SegmentRebuildState("seg").Pending)
		assert.False(t, c.SegmentRebuildState("seg").Floor.Present)

		clearFailure := errors.New("marker clear")
		record.saveErr = nil
		marker.deleteErr = clearFailure
		err = c.Update("seg", set.NewSet("new"), set.NewSet("stale"), 200)
		require.ErrorIs(t, err, clearFailure)
		assert.True(t, c.SegmentRebuildState("seg").Pending)
		assert.True(t, c.SegmentRebuildState("seg").Floor.Present)
		assert.Equal(t, int64(-1), c.ChangeNumber("seg"))

		marker.deleteErr = nil
		require.NoError(t, c.Update("seg", set.NewSet("new"), set.NewSet("stale"), 200))
		record.fetchErr = nil
		item, err := c.Fetch("seg")
		require.NoError(t, err)
		assert.False(t, item.Keys["new"].Removed)
		assert.True(t, item.Keys["stale"].Removed)
		assert.True(t, item.ExactCursorPresent)
		assert.Equal(t, int64(200), item.ExactCursor)
		before := c.SegmentRebuildState("seg")
		assert.False(t, before.Pending)
		assert.True(t, before.Floor.Present)
		assert.Equal(t, int64(200), before.Floor.Value)
		assert.Equal(t, SegmentFloorOriginRebuild, before.Floor.Origin)
		assert.Equal(t, int64(1), before.Floor.RebuildGeneration)
		assert.Equal(t, int64(200), before.Floor.RebuildTill)
		assert.NotEmpty(t, before.Floor.RebuildDigest)
		assert.Equal(t, 2, marker.deleteCalls)

		f.reopen(t)
		after := f.collection.SegmentRebuildState("seg")
		assert.Equal(t, before, after)
		assert.Equal(t, int64(200), f.collection.ChangeNumber("seg"))
	})

	t.Run("exact cursor and restored floor survive reopen", func(t *testing.T) {
		f := newDurableRebuildFixture(t)
		legacy := SegmentChangesItem{Name: "seg", Keys: map[string]SegmentKey{
			"key": {Name: "key", ChangeNumber: 9},
		}}
		require.NoError(t, f.collection.Restore(legacy))
		assert.Equal(t, int64(9), f.collection.ChangeNumber("seg"))
		f.reopen(t)
		assert.Equal(t, int64(9), f.collection.ChangeNumber("seg"))

		restored := legacy
		restored.ExactCursorPresent = true
		restored.ExactCursor = 0
		restored.FloorPresent = true
		restored.Floor = 7
		restored.FloorOrigin = SegmentFloorOriginRestoredCursor
		require.NoError(t, f.collection.Restore(restored))
		assert.Equal(t, int64(0), f.collection.ChangeNumber("seg"))
		state := f.collection.SegmentRebuildState("seg")
		assert.True(t, state.Floor.Present)
		assert.Equal(t, int64(7), state.Floor.Value)
		assert.Equal(t, SegmentFloorOriginRestoredCursor, state.Floor.Origin)
		assert.Zero(t, state.Floor.RebuildGeneration)
		assert.Zero(t, state.Floor.RebuildTill)
		assert.Empty(t, state.Floor.RebuildDigest)
		f.reopen(t)
		assert.Equal(t, int64(0), f.collection.ChangeNumber("seg"))
		assert.Equal(t, state, f.collection.SegmentRebuildState("seg"))
	})

	t.Run("restore save failure preserves the previous complete item and view", func(t *testing.T) {
		f := newDurableRebuildFixture(t)
		previous := SegmentChangesItem{
			Name: "seg", Keys: map[string]SegmentKey{"old": {Name: "old", ChangeNumber: 5}},
			ExactCursorPresent: true, ExactCursor: 5,
			FloorPresent: true, Floor: 4, FloorOrigin: SegmentFloorOriginRestoredCursor,
		}
		require.NoError(t, f.collection.Restore(previous))
		before := f.collection.SegmentRebuildState("seg")
		saveFailure := errors.New("restore save")
		fault := &rebuildFaultCollection{CollectionWrapper: f.collection.collection, saveErr: saveFailure}
		f.collection.collection = fault
		replacement := SegmentChangesItem{
			Name: "seg", Keys: map[string]SegmentKey{"new": {Name: "new", ChangeNumber: 9}},
			ExactCursorPresent: true, ExactCursor: 0,
			FloorPresent: true, Floor: 7, FloorOrigin: SegmentFloorOriginRestoredCursor,
		}
		require.ErrorIs(t, f.collection.Restore(replacement), saveFailure)
		assert.Equal(t, before, f.collection.SegmentRebuildState("seg"))
		assert.Equal(t, int64(5), f.collection.ChangeNumber("seg"))
		item, err := f.collection.Fetch("seg")
		require.NoError(t, err)
		assert.Contains(t, item.Keys, "old")
		assert.NotContains(t, item.Keys, "new")

		fault.saveErr = nil
		require.NoError(t, f.collection.Restore(replacement))
		assert.Equal(t, int64(0), f.collection.ChangeNumber("seg"))
		assert.Equal(t, int64(7), f.collection.SegmentRebuildState("seg").Floor.Value)
		item, err = f.collection.Fetch("seg")
		require.NoError(t, err)
		assert.True(t, item.ExactCursorPresent)
		assert.Equal(t, int64(0), item.ExactCursor)
		assert.True(t, item.FloorPresent)
		assert.Equal(t, int64(7), item.Floor)
	})

	t.Run("normal update persists present exact cursor zero", func(t *testing.T) {
		f := newDurableRebuildFixture(t)
		require.NoError(t, f.collection.Update("seg", set.NewSet("key"), set.NewSet(), 0))
		item, err := f.collection.Fetch("seg")
		require.NoError(t, err)
		assert.True(t, item.ExactCursorPresent)
		assert.Equal(t, int64(0), item.ExactCursor)
		f.reopen(t)
		assert.Equal(t, int64(0), f.collection.ChangeNumber("seg"))
	})
	t.Run("deferred clear waits for explicit publication completion", func(t *testing.T) {
		c := newRebuildTestCollection(t)
		seedRemovalHighWater(t, c)
		require.ErrorIs(t, c.Update("seg", set.NewSet("ignored"), set.NewSet(), 200), ErrSegmentUnreadable)
		require.NoError(t, c.UpdateSegmentRebuild("seg", set.NewSet("new"), set.NewSet(), 200))
		state := c.SegmentRebuildState("seg")
		assert.True(t, state.Pending, "cache publication has not completed")
		assert.True(t, state.Floor.Present)
		assert.Error(t, c.ClearSegmentRebuild("seg", state.Marker.Generation+1))
		assert.True(t, c.SegmentRebuildState("seg").Pending)
		require.NoError(t, c.ClearSegmentRebuild("seg", state.Marker.Generation))
		assert.False(t, c.SegmentRebuildState("seg").Pending)
		assert.Equal(t, int64(200), c.ChangeNumber("seg"))
	})

	t.Run("explicit marker survives reopen without deleting a readable record", func(t *testing.T) {
		f := newDurableRebuildFixture(t)
		require.NoError(t, f.collection.Update("seg", set.NewSet("key"), set.NewSet(), 200))
		marker, err := f.collection.EnsureSegmentRebuild("seg")
		require.NoError(t, err)
		assert.Equal(t, int64(1), marker.Generation)
		assert.True(t, marker.HighWaterPresent)
		assert.Equal(t, int64(200), marker.HighWater)
		assert.True(t, f.collection.SegmentRebuildState("seg").Pending)
		assert.Equal(t, int64(-1), f.collection.ChangeNumber("seg"))
		_, err = f.collection.Fetch("seg")
		assert.NoError(t, err, "opening a marker does not delete a readable record")
		f.reopen(t)
		assert.True(t, f.collection.SegmentRebuildState("seg").Pending)
		assert.Equal(t, marker, f.collection.SegmentRebuildState("seg").Marker)
	})
}
