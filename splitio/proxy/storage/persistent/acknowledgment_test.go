package persistent

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

// failingBoltWrapper injects Update failures while delegating reads and successful writes to the real Bolt wrapper
type failingBoltWrapper struct {
	*BoltDBWrapper
	failUpdates     bool
	updateErr       error
	failAfterUpdate bool
}

func (w *failingBoltWrapper) Update(f func(tx *bolt.Tx) error) error {
	if w.failUpdates {
		failure := w.updateErr
		if failure == nil {
			failure = errors.New("injected bolt update failure")
		}
		if !w.failAfterUpdate {
			return failure
		}
		return w.BoltDBWrapper.Update(func(tx *bolt.Tx) error {
			if err := f(tx); err != nil {
				return err
			}
			return failure
		})
	}
	return w.BoltDBWrapper.Update(f)
}

// blockingBoltWrapper pauses the next Update after it starts, so a test can interleave another writer deterministically
type blockingBoltWrapper struct {
	*BoltDBWrapper
	holdNextUpdate bool
	onBlocked      func()
	entered        chan struct{}
	release        chan struct{}
}

func (w *blockingBoltWrapper) Update(f func(tx *bolt.Tx) error) error {
	if w.holdNextUpdate {
		w.holdNextUpdate = false
		if w.onBlocked != nil {
			w.onBlocked()
		}
		close(w.entered)
		<-w.release
	}
	return w.BoltDBWrapper.Update(f)
}

func TestPersistenceAcknowledgmentAndCursorAtomicity(t *testing.T) {
	t.Run("feature flags commit entities and cursor together", func(t *testing.T) {
		db, err := NewBoltWrapper(BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		collection := NewSplitChangesCollection(db, logging.NewLogger(nil))
		require.NoError(t, collection.UpdateWithError([]dtos.SplitDTO{{Name: "first", ChangeNumber: 7, Status: "ACTIVE"}}, nil, 7))

		reloaded := NewSplitChangesCollection(db, logging.NewLogger(nil))
		assert.Equal(t, int64(7), reloaded.ChangeNumber(), "the durable cursor must survive collection reconstruction")

		err = collection.UpdateWithError([]dtos.SplitDTO{
			{Name: "must-roll-back", ChangeNumber: 9, Status: "ACTIVE"},
			{Name: "", ChangeNumber: 9, Status: "ACTIVE"},
		}, nil, 9)
		require.Error(t, err)
		assert.Equal(t, int64(7), collection.ChangeNumber(), "a failed transaction is not a persistence acknowledgment")

		all, fetchErr := collection.FetchAll()
		require.NoError(t, fetchErr)
		for _, item := range all {
			assert.NotEqual(t, "must-roll-back", item.Name)
		}
		assert.Equal(t, int64(7), NewSplitChangesCollection(db, logging.NewLogger(nil)).ChangeNumber())
	})

	t.Run("rule based segments commit entities and cursor together", func(t *testing.T) {
		db, err := NewBoltWrapper(BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		collection := NewRBChangesCollection(db, logging.NewLogger(nil))
		require.NoError(t, collection.UpdateWithError([]dtos.RuleBasedSegmentDTO{{Name: "first", ChangeNumber: 7, Status: "ACTIVE"}}, nil, 7))

		reloaded := NewRBChangesCollection(db, logging.NewLogger(nil))
		assert.Equal(t, int64(7), reloaded.ChangeNumber(), "the durable cursor must survive collection reconstruction")

		err = collection.UpdateWithError([]dtos.RuleBasedSegmentDTO{
			{Name: "must-roll-back", ChangeNumber: 9, Status: "ACTIVE"},
			{Name: "", ChangeNumber: 9, Status: "ACTIVE"},
		}, nil, 9)
		require.Error(t, err)
		assert.Equal(t, int64(7), collection.ChangeNumber(), "a failed transaction is not a persistence acknowledgment")

		all, fetchErr := collection.FetchAll()
		require.NoError(t, fetchErr)
		for _, item := range all {
			assert.NotEqual(t, "must-roll-back", item.Name)
		}
		assert.Equal(t, int64(7), NewRBChangesCollection(db, logging.NewLogger(nil)).ChangeNumber())
	})

	t.Run("empty feature flag and rule based segment pages advance cursors and survive reload", func(t *testing.T) {
		db, err := NewBoltWrapper(BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })

		splits := NewSplitChangesCollection(db, logging.NewLogger(nil))
		require.NoError(t, splits.UpdateWithError(nil, nil, 11))
		assert.Equal(t, int64(11), splits.ChangeNumber(), "a valid empty first-fetch page is an acknowledged cursor")
		assert.Equal(t, int64(11), NewSplitChangesCollection(db, logging.NewLogger(nil)).ChangeNumber())
		emptySplits, err := splits.FetchAll()
		require.NoError(t, err, "a valid empty page must leave a readable empty collection")
		assert.Empty(t, emptySplits)

		require.NoError(t, splits.UpdateWithError([]dtos.SplitDTO{{Name: "kept", ChangeNumber: 12, Status: "ACTIVE"}}, nil, 12))
		require.NoError(t, splits.UpdateWithError(nil, nil, 13))
		assert.Equal(t, int64(13), NewSplitChangesCollection(db, logging.NewLogger(nil)).ChangeNumber())
		all, err := NewSplitChangesCollection(db, logging.NewLogger(nil)).FetchAll()
		require.NoError(t, err)
		require.Len(t, all, 1)
		assert.Equal(t, "kept", all[0].Name)

		rbs := NewRBChangesCollection(db, logging.NewLogger(nil))
		require.NoError(t, rbs.UpdateWithError(nil, nil, 21))
		assert.Equal(t, int64(21), rbs.ChangeNumber())
		assert.Equal(t, int64(21), NewRBChangesCollection(db, logging.NewLogger(nil)).ChangeNumber())
		emptyRBS, err := rbs.FetchAll()
		require.NoError(t, err, "a valid empty page must leave a readable empty collection")
		assert.Empty(t, emptyRBS)
	})

	t.Run("injected feature flag and rule based segment update failures leave entities and cursors unchanged", func(t *testing.T) {
		db, err := NewBoltWrapper(BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		wrapper := &failingBoltWrapper{BoltDBWrapper: db}

		splits := NewSplitChangesCollection(wrapper, logging.NewLogger(nil))
		require.NoError(t, splits.UpdateWithError([]dtos.SplitDTO{{Name: "first", ChangeNumber: 7, Status: "ACTIVE"}}, nil, 7))

		wrapper.failUpdates = true
		require.Error(t, splits.UpdateWithError([]dtos.SplitDTO{{Name: "injected", ChangeNumber: 9, Status: "ACTIVE"}}, nil, 9))
		require.Error(t, splits.UpdateWithError(nil, nil, 10), "an empty page must not acknowledge when the write fails")
		assert.Equal(t, int64(7), splits.ChangeNumber())
		wrapper.failUpdates = false

		reloadedSplits := NewSplitChangesCollection(wrapper, logging.NewLogger(nil))
		assert.Equal(t, int64(7), reloadedSplits.ChangeNumber())
		splitsAll, err := reloadedSplits.FetchAll()
		require.NoError(t, err)
		require.Len(t, splitsAll, 1)
		assert.Equal(t, "first", splitsAll[0].Name)

		rbs := NewRBChangesCollection(wrapper, logging.NewLogger(nil))
		require.NoError(t, rbs.UpdateWithError([]dtos.RuleBasedSegmentDTO{{Name: "first", ChangeNumber: 7, Status: "ACTIVE"}}, nil, 7))

		wrapper.failUpdates = true
		require.Error(t, rbs.UpdateWithError([]dtos.RuleBasedSegmentDTO{{Name: "injected", ChangeNumber: 9, Status: "ACTIVE"}}, nil, 9))
		require.Error(t, rbs.UpdateWithError(nil, nil, 10), "an empty page must not acknowledge when the write fails")
		assert.Equal(t, int64(7), rbs.ChangeNumber())
		wrapper.failUpdates = false

		reloadedRBs := NewRBChangesCollection(wrapper, logging.NewLogger(nil))
		assert.Equal(t, int64(7), reloadedRBs.ChangeNumber())
		rbAll, err := reloadedRBs.FetchAll()
		require.NoError(t, err)
		require.Len(t, rbAll, 1)
		assert.Equal(t, "first", rbAll[0].Name)
	})

	t.Run("cursor write failures roll back feature flag and rule based entities", func(t *testing.T) {
		t.Run("feature flags", func(t *testing.T) {
			db, err := NewBoltWrapper(BoltInMemoryMode, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Discard() })
			collection := NewSplitChangesCollection(db, logging.NewLogger(nil))
			require.NoError(t, collection.UpdateWithError([]dtos.SplitDTO{{Name: "first", ChangeNumber: 7, Status: "ACTIVE"}}, nil, 7))
			injected := errors.New("injected feature flag cursor write failure")
			collection.collection.(*BoltDBCollectionWrapper).beforeCursorWrite = func(string) error { return injected }

			err = collection.UpdateWithError([]dtos.SplitDTO{{Name: "rolled-back", ChangeNumber: 9, Status: "ACTIVE"}}, nil, 9)
			require.ErrorIs(t, err, injected, "the cursor write failure must reach the candidate caller")
			assert.Equal(t, int64(7), collection.ChangeNumber())
			reloaded := NewSplitChangesCollection(db, logging.NewLogger(nil))
			assert.Equal(t, int64(7), reloaded.ChangeNumber())
			all, fetchErr := reloaded.FetchAll()
			require.NoError(t, fetchErr)
			assert.Equal(t, []string{"first"}, splitNames(all))
		})

		t.Run("rule based segments", func(t *testing.T) {
			db, err := NewBoltWrapper(BoltInMemoryMode, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Discard() })
			collection := NewRBChangesCollection(db, logging.NewLogger(nil))
			require.NoError(t, collection.UpdateWithError([]dtos.RuleBasedSegmentDTO{{Name: "first", ChangeNumber: 7, Status: "ACTIVE"}}, nil, 7))
			injected := errors.New("injected rule based cursor write failure")
			collection.collection.(*BoltDBCollectionWrapper).beforeCursorWrite = func(string) error { return injected }

			err = collection.UpdateWithError([]dtos.RuleBasedSegmentDTO{{Name: "rolled-back", ChangeNumber: 9, Status: "ACTIVE"}}, nil, 9)
			require.ErrorIs(t, err, injected, "the cursor write failure must reach the candidate caller")
			assert.Equal(t, int64(7), collection.ChangeNumber())
			reloaded := NewRBChangesCollection(db, logging.NewLogger(nil))
			assert.Equal(t, int64(7), reloaded.ChangeNumber())
			all, fetchErr := reloaded.FetchAll()
			require.NoError(t, fetchErr)
			assert.Equal(t, []string{"first"}, rbNames(all))
		})
	})

	t.Run("injected feature flag and rule based segment replace failures keep prior snapshot and cursor", func(t *testing.T) {
		db, err := NewBoltWrapper(BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		wrapper := &failingBoltWrapper{BoltDBWrapper: db}

		splits := NewSplitChangesCollection(wrapper, logging.NewLogger(nil))
		require.NoError(t, splits.UpdateWithError([]dtos.SplitDTO{
			{Name: "a", ChangeNumber: 7, Status: "ACTIVE"},
			{Name: "b", ChangeNumber: 7, Status: "ACTIVE"},
		}, nil, 7))

		wrapper.failUpdates = true
		require.Error(t, splits.ReplaceAllWithError([]dtos.SplitDTO{{Name: "c", ChangeNumber: 9, Status: "ACTIVE"}}, 9))
		assert.Equal(t, int64(7), splits.ChangeNumber())
		wrapper.failUpdates = false
		priorSplits, err := NewSplitChangesCollection(wrapper, logging.NewLogger(nil)).FetchAll()
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"a", "b"}, splitNames(priorSplits))
		assert.Equal(t, int64(7), NewSplitChangesCollection(wrapper, logging.NewLogger(nil)).ChangeNumber())

		require.NoError(t, splits.ReplaceAllWithError([]dtos.SplitDTO{{Name: "c", ChangeNumber: 9, Status: "ACTIVE"}}, 9))
		assert.Equal(t, int64(9), splits.ChangeNumber())
		replacedSplits, err := NewSplitChangesCollection(wrapper, logging.NewLogger(nil)).FetchAll()
		require.NoError(t, err)
		assert.Equal(t, []string{"c"}, splitNames(replacedSplits))
		assert.Equal(t, int64(9), NewSplitChangesCollection(wrapper, logging.NewLogger(nil)).ChangeNumber())

		rbs := NewRBChangesCollection(wrapper, logging.NewLogger(nil))
		require.NoError(t, rbs.UpdateWithError([]dtos.RuleBasedSegmentDTO{
			{Name: "a", ChangeNumber: 7, Status: "ACTIVE"},
			{Name: "b", ChangeNumber: 7, Status: "ACTIVE"},
		}, nil, 7))

		wrapper.failUpdates = true
		require.Error(t, rbs.ReplaceAllWithError([]dtos.RuleBasedSegmentDTO{{Name: "c", ChangeNumber: 9, Status: "ACTIVE"}}, 9))
		assert.Equal(t, int64(7), rbs.ChangeNumber())
		wrapper.failUpdates = false
		priorRBs, err := NewRBChangesCollection(wrapper, logging.NewLogger(nil)).FetchAll()
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"a", "b"}, rbNames(priorRBs))
		assert.Equal(t, int64(7), NewRBChangesCollection(wrapper, logging.NewLogger(nil)).ChangeNumber())

		require.NoError(t, rbs.ReplaceAllWithError([]dtos.RuleBasedSegmentDTO{{Name: "c", ChangeNumber: 9, Status: "ACTIVE"}}, 9))
		assert.Equal(t, int64(9), rbs.ChangeNumber())
		replacedRBs, err := NewRBChangesCollection(wrapper, logging.NewLogger(nil)).FetchAll()
		require.NoError(t, err)
		assert.Equal(t, []string{"c"}, rbNames(replacedRBs))
		assert.Equal(t, int64(9), NewRBChangesCollection(wrapper, logging.NewLogger(nil)).ChangeNumber())
	})

	t.Run("regular segment update commits entity and change number together", func(t *testing.T) {
		db, err := NewBoltWrapper(BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		wrapper := &failingBoltWrapper{BoltDBWrapper: db}

		segments := NewSegmentChangesCollection(wrapper, logging.NewLogger(nil))
		require.NoError(t, segments.Update("s1", set.NewSet("k1", "k2"), set.NewSet(), 7))
		assert.Equal(t, int64(7), segments.ChangeNumber("s1"))

		reloaded := NewSegmentChangesCollection(wrapper, logging.NewLogger(nil))
		assert.Equal(t, int64(7), reloaded.ChangeNumber("s1"), "the segment change number must survive reconstruction")
		item, err := reloaded.Fetch("s1")
		require.NoError(t, err)
		require.Len(t, item.Keys, 2)
		for _, key := range []string{"k1", "k2"} {
			assert.Equal(t, int64(7), item.Keys[key].ChangeNumber)
			assert.False(t, item.Keys[key].Removed)
		}

		wrapper.failUpdates = true
		require.Error(t, segments.Update("s1", set.NewSet("k3"), set.NewSet("k1"), 9))
		assert.Equal(t, int64(7), segments.ChangeNumber("s1"), "a failed segment write is not a persistence acknowledgment")
		wrapper.failUpdates = false

		afterFailure, err := NewSegmentChangesCollection(wrapper, logging.NewLogger(nil)).Fetch("s1")
		require.NoError(t, err)
		require.Len(t, afterFailure.Keys, 2, "the failed update must not partially store entities")
		assert.Contains(t, afterFailure.Keys, "k1")
		assert.Contains(t, afterFailure.Keys, "k2")
		assert.NotContains(t, afterFailure.Keys, "k3")
		assert.False(t, afterFailure.Keys["k1"].Removed)
		assert.Equal(t, int64(7), NewSegmentChangesCollection(wrapper, logging.NewLogger(nil)).ChangeNumber("s1"))
	})

	t.Run("regular segment pre-write and late combined-record failures preserve durable state", func(t *testing.T) {
		tests := []struct {
			name            string
			failAfterUpdate bool
		}{
			{name: "pre-write fault"},
			{name: "late durable-write fault", failAfterUpdate: true},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "segments.db")
				db, err := NewBoltWrapper(path, nil)
				require.NoError(t, err)
				t.Cleanup(func() { _ = db.Discard() })
				wrapper := &failingBoltWrapper{BoltDBWrapper: db}
				segments := NewSegmentChangesCollection(wrapper, logging.NewLogger(nil))
				require.NoError(t, segments.Update("s1", set.NewSet("k1", "k2"), set.NewSet(), 7))

				injected := errors.New("injected regular segment durable write failure")
				wrapper.failUpdates = true
				wrapper.updateErr = injected
				wrapper.failAfterUpdate = tc.failAfterUpdate
				err = segments.Update("s1", set.NewSet("k3"), set.NewSet("k1"), 9)
				require.ErrorIs(t, err, injected, "the candidate must return the durable write cause even when its fetch logging would look successful")
				assert.Equal(t, int64(7), segments.ChangeNumber("s1"))

				require.NoError(t, db.Discard())
				reopened, err := NewBoltWrapper(path, nil)
				require.NoError(t, err)
				t.Cleanup(func() { _ = reopened.Discard() })
				reloaded := NewSegmentChangesCollection(reopened, logging.NewLogger(nil))
				assert.Equal(t, int64(7), reloaded.ChangeNumber("s1"), "the reopened durable cursor must remain entirely old")
				item, err := reloaded.Fetch("s1")
				require.NoError(t, err)
				require.NotNil(t, item)
				assert.Equal(t, int64(7), item.ChangeNumber)
				require.Len(t, item.Keys, 2, "the reopened record must contain the complete old key set")
				assert.ElementsMatch(t, []string{"k1", "k2"}, segmentKeyNames(item.Keys))
				for _, key := range []string{"k1", "k2"} {
					assert.Equal(t, int64(7), item.Keys[key].ChangeNumber)
					assert.False(t, item.Keys[key].Removed)
				}
			})
		}
	})

	t.Run("regular segment empty pages advance cursors, survive reload, and keep prior cursor on failure", func(t *testing.T) {
		db, err := NewBoltWrapper(BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		wrapper := &failingBoltWrapper{BoltDBWrapper: db}

		segments := NewSegmentChangesCollection(wrapper, logging.NewLogger(nil))
		require.NoError(t, segments.Update("seg", set.NewSet(), set.NewSet(), 11))
		assert.Equal(t, int64(11), segments.ChangeNumber("seg"))
		assert.Equal(t, int64(11), NewSegmentChangesCollection(wrapper, logging.NewLogger(nil)).ChangeNumber("seg"), "a valid empty first-fetch page must survive reload")
		emptyItem, err := NewSegmentChangesCollection(wrapper, logging.NewLogger(nil)).Fetch("seg")
		require.NoError(t, err, "a valid empty page must be readable, not not-found")
		require.NotNil(t, emptyItem)
		assert.Equal(t, "seg", emptyItem.Name)
		assert.Equal(t, int64(11), emptyItem.ChangeNumber)
		assert.Empty(t, emptyItem.Keys)

		require.NoError(t, segments.Update("seg", set.NewSet(), set.NewSet(), 12))
		assert.Equal(t, int64(12), segments.ChangeNumber("seg"))
		assert.Equal(t, int64(12), NewSegmentChangesCollection(wrapper, logging.NewLogger(nil)).ChangeNumber("seg"))

		wrapper.failUpdates = true
		require.Error(t, segments.Update("seg", set.NewSet(), set.NewSet(), 13), "an empty page must not acknowledge when the write fails")
		assert.Equal(t, int64(12), segments.ChangeNumber("seg"))
		wrapper.failUpdates = false

		afterFailure, err := NewSegmentChangesCollection(wrapper, logging.NewLogger(nil)).Fetch("seg")
		require.NoError(t, err)
		require.NotNil(t, afterFailure)
		assert.Equal(t, int64(12), afterFailure.ChangeNumber)
		assert.Empty(t, afterFailure.Keys)
		assert.Equal(t, int64(12), NewSegmentChangesCollection(wrapper, logging.NewLogger(nil)).ChangeNumber("seg"))
	})

	t.Run("regular segment SetChangeNumber cannot be regressed by an update already past its stale check", func(t *testing.T) {
		db, err := NewBoltWrapper(BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		wrapper := &blockingBoltWrapper{BoltDBWrapper: db, entered: make(chan struct{}), release: make(chan struct{})}

		segments := NewSegmentChangesCollection(wrapper, logging.NewLogger(nil))
		require.NoError(t, segments.Update("seg", set.NewSet("k1"), set.NewSet(), 5))

		setStarted := make(chan struct{})
		setDone := make(chan struct{})
		wrapper.onBlocked = func() {
			go func() {
				close(setStarted)
				segments.SetChangeNumber("seg", 9)
				close(setDone)
			}()
			<-setStarted
		}
		wrapper.holdNextUpdate = true
		updateDone := make(chan error, 1)
		go func() {
			updateDone <- segments.Update("seg", set.NewSet("k2"), set.NewSet(), 7)
		}()
		<-wrapper.entered

		select {
		case <-setDone:
			close(wrapper.release)
			require.NoError(t, <-updateDone)
			t.Fatal("SetChangeNumber completed while the in-flight update still held the writer lock")
		case <-time.After(100 * time.Millisecond):
			// The started setter must remain blocked until the in-flight update releases the writer lock.
		}
		close(wrapper.release)

		require.NoError(t, <-updateDone)
		<-setDone
		assert.Equal(t, int64(9), segments.ChangeNumber("seg"), "a higher SetChangeNumber must not be overwritten by a lower in-flight update")
	})

	t.Run("restore cursors serialize with an in-flight segment update", func(t *testing.T) {
		db, err := NewBoltWrapper(BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		wrapper := &blockingBoltWrapper{BoltDBWrapper: db, entered: make(chan struct{}), release: make(chan struct{})}
		splits := NewSplitChangesCollection(wrapper, logging.NewLogger(nil))
		rbs := NewRBChangesCollection(wrapper, logging.NewLogger(nil))
		segments := NewSegmentChangesCollection(wrapper, logging.NewLogger(nil))
		require.NoError(t, segments.Update("seg", set.NewSet("k1"), set.NewSet(), 5))

		wrapper.holdNextUpdate = true
		updateDone := make(chan error, 1)
		go func() {
			updateDone <- segments.Update("seg", set.NewSet("k2"), set.NewSet(), 7)
		}()
		<-wrapper.entered

		applyStarted := make(chan struct{})
		applyDone := make(chan error, 1)
		go func() {
			close(applyStarted)
			applyDone <- ApplyRestoreCursors(splits, rbs, segments, -1, -1, map[string]int64{"seg": 20})
		}()
		<-applyStarted
		select {
		case applyErr := <-applyDone:
			close(wrapper.release)
			require.NoError(t, <-updateDone)
			t.Fatalf("ApplyRestoreCursors completed before the in-flight update was released: %v", applyErr)
		case <-time.After(100 * time.Millisecond):
		}
		close(wrapper.release)

		require.NoError(t, <-updateDone)
		require.NoError(t, <-applyDone)
		assert.Equal(t, int64(20), segments.ChangeNumber("seg"), "the later restore must not be overwritten by an older in-flight update")
		item, err := segments.Fetch("seg")
		require.NoError(t, err)
		assert.Equal(t, int64(20), item.ChangeNumber)
		assert.Equal(t, int64(20), item.servedTillCap())
		assert.ElementsMatch(t, []string{"k1", "k2"}, segmentKeyNames(item.Keys))
	})
}

func segmentKeyNames(keys map[string]SegmentKey) []string {
	names := make([]string, 0, len(keys))
	for _, key := range keys {
		names = append(names, key.Name)
	}
	return names
}

func splitNames(splits []dtos.SplitDTO) []string {
	names := make([]string, 0, len(splits))
	for _, split := range splits {
		names = append(names, split.Name)
	}
	return names
}

func rbNames(rbs []dtos.RuleBasedSegmentDTO) []string {
	names := make([]string, 0, len(rbs))
	for _, rb := range rbs {
		names = append(names, rb.Name)
	}
	return names
}
