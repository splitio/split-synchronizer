package storage

import (
	"bytes"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/flagsets"
	inmemory "github.com/splitio/go-split-commons/v10/storage/inmemory/mutexmap"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/optimized"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

type blockingUpdateDB struct {
	persistent.DBWrapper
	block         atomic.Bool
	entered       chan struct{}
	updateEntered chan struct{}
	release       chan struct{}
	err           error
	releaseOnce   sync.Once
	enteredOnce   sync.Once
}

func (b *blockingUpdateDB) unblock() {
	b.releaseOnce.Do(func() { close(b.release) })
}

func (b *blockingUpdateDB) Update(fn func(*bolt.Tx) error) error {
	if b.block.Load() {
		b.enteredOnce.Do(func() { close(b.entered) })
		<-b.release
		if b.err != nil {
			return b.err
		}
	}
	if b.updateEntered != nil {
		select {
		case b.updateEntered <- struct{}{}:
		default:
		}
	}
	return b.DBWrapper.Update(fn)
}

func newBlockingUpdateDB(t *testing.T) *blockingUpdateDB {
	t.Helper()
	db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	return &blockingUpdateDB{DBWrapper: db, entered: make(chan struct{}), release: make(chan struct{})}
}

type panicReplaceHistory struct{ optimized.HistoricChanges }

func (panicReplaceHistory) Update([]dtos.SplitDTO, []dtos.SplitDTO, int64) {
	panic("injected history replacement panic")
}

type panicReplaceRBHistory struct{ optimized.HistoricChangesRB }

func (panicReplaceRBHistory) Update([]dtos.RuleBasedSegmentDTO, []dtos.RuleBasedSegmentDTO, int64) {
	panic("injected rule based history replacement panic")
}

func TestStorageUpdatesDoNotHoldServingLockDuringDisk(t *testing.T) {
	t.Run("feature flag readers proceed during a blocked disk write", func(t *testing.T) {
		db := newBlockingUpdateDB(t)
		storage := NewProxySplitStorage(db, logging.NewLogger(nil), flagsets.NewFlagSetFilter(nil), false)
		storage.Update([]dtos.SplitDTO{{Name: "flag", ChangeNumber: 10, Status: "ACTIVE"}}, nil, 10)
		db.block.Store(true)
		updateDone := make(chan struct{})
		go func() {
			storage.Update([]dtos.SplitDTO{{Name: "new-flag", ChangeNumber: 11, Status: "ACTIVE"}}, nil, 11)
			close(updateDone)
		}()
		<-db.entered
		defer func() {
			db.unblock()
			<-updateDone
		}()

		readDone := make(chan error, 1)
		go func() {
			changes, err := storage.ChangesSince(10, nil)
			if assert.NoError(t, err) {
				assert.Equal(t, int64(10), changes.Till)
				assert.Empty(t, changes.Splits)
			}
			readDone <- err
		}()
		select {
		case err := <-readDone:
			assert.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Error("serving read waited for the blocked disk write")
		}
	})

	t.Run("rule based readers proceed and disk failures propagate", func(t *testing.T) {
		db := newBlockingUpdateDB(t)
		storage := NewProxyRuleBasedSegmentsStorage(db, logging.NewLogger(nil), false)
		require.NoError(t, storage.Update([]dtos.RuleBasedSegmentDTO{{Name: "rb", ChangeNumber: 10, Status: "ACTIVE"}}, nil, 10))
		db.err = errors.New("injected disk failure")
		db.block.Store(true)
		updateDone := make(chan error, 1)
		go func() {
			updateDone <- storage.Update([]dtos.RuleBasedSegmentDTO{{Name: "new-rb", ChangeNumber: 11, Status: "ACTIVE"}}, nil, 11)
		}()
		defer db.unblock()
		select {
		case <-db.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("writer A did not enter the database")
		}

		readDone := make(chan error, 1)
		go func() {
			changes, err := storage.ChangesSince(10)
			if assert.NoError(t, err) {
				assert.Equal(t, int64(10), changes.Till)
				assert.Empty(t, changes.RuleBasedSegments)
			}
			readDone <- err
		}()
		select {
		case err := <-readDone:
			assert.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Error("serving read waited for the blocked disk write")
		}

		db.unblock()
		require.Error(t, <-updateDone)
	})

	t.Run("feature flag candidate updates keep serving reads and return disk failures", func(t *testing.T) {
		db := newBlockingUpdateDB(t)
		storage := NewProxySplitStorage(db, logging.NewLogger(nil), flagsets.NewFlagSetFilter(nil), false)
		require.NoError(t, storage.UpdateCandidate([]dtos.SplitDTO{{Name: "flag", ChangeNumber: 10, Status: "ACTIVE"}}, nil, 10))
		db.err = errors.New("injected disk failure")
		db.block.Store(true)
		updateDone := make(chan error, 1)
		go func() {
			updateDone <- storage.UpdateCandidate([]dtos.SplitDTO{{Name: "new-flag", ChangeNumber: 11, Status: "ACTIVE"}}, nil, 11)
		}()
		defer db.unblock()
		select {
		case <-db.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("writer A did not enter the database")
		}

		readDone := make(chan error, 1)
		go func() {
			changes, err := storage.ChangesSince(10, nil)
			if assert.NoError(t, err) {
				assert.Equal(t, int64(10), changes.Till)
				assert.Empty(t, changes.Splits)
			}
			readDone <- err
		}()
		select {
		case err := <-readDone:
			assert.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Error("serving read waited for the blocked disk write")
		}

		db.unblock()
		err := <-updateDone
		assert.ErrorContains(t, err, "injected disk failure")
	})

	t.Run("feature flag empty pages advance both cursors and keep the first-fetch marker", func(t *testing.T) {
		db := newBlockingUpdateDB(t)
		storage := NewProxySplitStorage(db, logging.NewLogger(nil), flagsets.NewFlagSetFilter(nil), false)
		require.NoError(t, storage.UpdateCandidate(nil, nil, 10))
		cn, err := storage.ChangeNumber()
		require.NoError(t, err)
		assert.Equal(t, int64(10), cn)
		assert.Equal(t, int64(10), storage.oldestKnownCN)
		assert.Equal(t, int64(10), persistent.NewSplitChangesCollection(db, logging.NewLogger(nil)).ChangeNumber())

		require.NoError(t, storage.UpdateCandidate(nil, nil, 11))
		cn, err = storage.ChangeNumber()
		require.NoError(t, err)
		assert.Equal(t, int64(11), cn)
		assert.Equal(t, int64(10), storage.oldestKnownCN)
		assert.Equal(t, int64(11), persistent.NewSplitChangesCollection(db, logging.NewLogger(nil)).ChangeNumber())
	})

	t.Run("feature flag candidate writers serialize so the last publisher is persisted", func(t *testing.T) {
		db := newBlockingUpdateDB(t)
		storage := NewProxySplitStorage(db, logging.NewLogger(nil), flagsets.NewFlagSetFilter(nil), false)
		db.block.Store(true)
		writerA := make(chan error, 1)
		go func() {
			writerA <- storage.UpdateCandidate([]dtos.SplitDTO{{Name: "a", ChangeNumber: 11, Status: "ACTIVE"}}, nil, 11)
		}()
		defer db.unblock()
		select {
		case <-db.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("writer A did not enter the database")
		}
		db.block.Store(false)
		db.updateEntered = make(chan struct{}, 1)

		writerB := make(chan error, 1)
		writerBStarted := make(chan struct{})
		go func() {
			close(writerBStarted)
			writerB <- storage.UpdateCandidate([]dtos.SplitDTO{{Name: "b", ChangeNumber: 12, Status: "ACTIVE"}}, nil, 12)
		}()
		select {
		case <-writerBStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("writer B did not start")
		}
		select {
		case <-db.updateEntered:
			t.Fatal("writer B entered DB while writer A held the write lock")
		case <-time.After(100 * time.Millisecond):
		}
		db.unblock()
		select {
		case err := <-writerA:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("writer A did not finish")
		}
		select {
		case err := <-writerB:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("writer B did not finish")
		}

		persisted := persistent.NewSplitChangesCollection(db, logging.NewLogger(nil))
		assert.Equal(t, int64(12), persisted.ChangeNumber())
		names := make(map[string]bool)
		all, err := persisted.FetchAll()
		require.NoError(t, err)
		for _, split := range all {
			names[split.Name] = true
		}
		assert.True(t, names["a"])
		assert.True(t, names["b"])
	})

	t.Run("rule based empty pages advance both cursors and keep the first-fetch marker", func(t *testing.T) {
		db := newBlockingUpdateDB(t)
		storage := NewProxyRuleBasedSegmentsStorage(db, logging.NewLogger(nil), false)
		require.NoError(t, storage.Update(nil, nil, 10))
		cn, err := storage.ChangeNumber()
		require.NoError(t, err)
		assert.Equal(t, int64(10), cn)
		assert.Equal(t, int64(10), storage.oldestKnownCN)
		assert.Equal(t, int64(10), persistent.NewRBChangesCollection(db, logging.NewLogger(nil)).ChangeNumber())

		require.NoError(t, storage.Update(nil, nil, 11))
		cn, err = storage.ChangeNumber()
		require.NoError(t, err)
		assert.Equal(t, int64(11), cn)
		assert.Equal(t, int64(10), storage.oldestKnownCN)
		assert.Equal(t, int64(11), persistent.NewRBChangesCollection(db, logging.NewLogger(nil)).ChangeNumber())
	})

	t.Run("rule based replace-all disk failure returns an error and serving reads proceed", func(t *testing.T) {
		db := newBlockingUpdateDB(t)
		storage := NewProxyRuleBasedSegmentsStorage(db, logging.NewLogger(nil), false)
		require.NoError(t, storage.Update([]dtos.RuleBasedSegmentDTO{{Name: "rb", ChangeNumber: 10, Status: "ACTIVE"}}, nil, 10))
		db.err = errors.New("injected disk failure")
		db.block.Store(true)
		replaceDone := make(chan error, 1)
		go func() {
			replaceDone <- storage.ReplaceAll([]dtos.RuleBasedSegmentDTO{{Name: "new-rb", ChangeNumber: 11, Status: "ACTIVE"}}, 11)
		}()
		defer db.unblock()
		select {
		case <-db.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("writer A did not enter the database")
		}

		readDone := make(chan error, 1)
		go func() {
			_, err := storage.ChangesSince(11)
			readDone <- err
		}()
		select {
		case err := <-readDone:
			assert.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Error("serving read waited for the blocked disk write")
		}

		db.unblock()
		err := <-replaceDone
		assert.ErrorContains(t, err, "injected disk failure")
	})

	t.Run("rule based writers serialize so the last publisher is persisted", func(t *testing.T) {
		db := newBlockingUpdateDB(t)
		storage := NewProxyRuleBasedSegmentsStorage(db, logging.NewLogger(nil), false)
		db.block.Store(true)
		writerA := make(chan error, 1)
		go func() {
			writerA <- storage.Update([]dtos.RuleBasedSegmentDTO{{Name: "a", ChangeNumber: 11, Status: "ACTIVE"}}, nil, 11)
		}()
		defer db.unblock()
		select {
		case <-db.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("writer A did not enter the database")
		}
		db.block.Store(false)
		db.updateEntered = make(chan struct{}, 1)

		writerB := make(chan error, 1)
		writerBStarted := make(chan struct{})
		go func() {
			close(writerBStarted)
			writerB <- storage.Update([]dtos.RuleBasedSegmentDTO{{Name: "b", ChangeNumber: 12, Status: "ACTIVE"}}, nil, 12)
		}()
		select {
		case <-writerBStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("writer B did not start")
		}
		select {
		case <-db.updateEntered:
			t.Fatal("writer B entered DB while writer A held the write lock")
		case <-time.After(100 * time.Millisecond):
		}
		db.unblock()
		select {
		case err := <-writerA:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("writer A did not finish")
		}
		select {
		case err := <-writerB:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("writer B did not finish")
		}

		persisted := persistent.NewRBChangesCollection(db, logging.NewLogger(nil))
		assert.Equal(t, int64(12), persisted.ChangeNumber())
		names := make(map[string]bool)
		all, err := persisted.FetchAll()
		require.NoError(t, err)
		for _, rb := range all {
			names[rb.Name] = true
		}
		assert.True(t, names["a"])
		assert.True(t, names["b"])
	})

	t.Run("feature flag replace-all disk failure retains serving and durable state", func(t *testing.T) {
		db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		wrapper := &toggledBoltWrapper{BoltDBWrapper: db}
		storage := NewProxySplitStorage(wrapper, logging.NewLogger(nil), flagsets.NewFlagSetFilter(nil), false)
		require.NoError(t, storage.ReplaceAll([]dtos.SplitDTO{{Name: "old", ChangeNumber: 10, Status: "ACTIVE"}}, 10))
		wrapper.down = true
		err = storage.ReplaceAll([]dtos.SplitDTO{{Name: "new", ChangeNumber: 20, Status: "ACTIVE"}}, 20)
		require.Error(t, err)
		wrapper.down = false

		snapshot, readErr := storage.ChangesSince(-1, nil)
		require.NoError(t, readErr)
		assert.Equal(t, int64(10), snapshot.Till)
		assert.Equal(t, []string{"old"}, splitNames(snapshot.Splits))
		persisted := persistent.NewSplitChangesCollection(db, logging.NewLogger(nil))
		assert.Equal(t, int64(10), persisted.ChangeNumber())
		stored, fetchErr := persisted.FetchAll()
		require.NoError(t, fetchErr)
		assert.Equal(t, []string{"old"}, splitNames(stored))
	})

	for _, target := range []string{"history", "snapshot and cursor"} {
		t.Run("feature flag replace-all "+target+" panic retains prior private state", func(t *testing.T) {
			db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Discard() })
			var logs bytes.Buffer
			logger := logging.NewLogger(&logging.LoggerOptions{ErrorWriter: &logs, LogLevel: logging.LevelError})
			storage := NewProxySplitStorage(db, logger, flagsets.NewFlagSetFilter(nil), false)
			require.NoError(t, storage.ReplaceAll([]dtos.SplitDTO{{Name: "old", ChangeNumber: 10, Status: "ACTIVE"}}, 10))
			logs.Reset()
			if target == "history" {
				storage.newHistory = func() optimized.HistoricChanges { return panicReplaceHistory{} }
			} else {
				storage.buildSnapshot = func([]dtos.SplitDTO, []dtos.SplitDTO, int64) *inmemory.MMSplitStorage {
					panic("injected snapshot and cursor replacement panic")
				}
			}

			err = storage.ReplaceAll([]dtos.SplitDTO{{Name: "new", ChangeNumber: 20, Status: "ACTIVE"}}, 20)
			require.ErrorContains(t, err, "panic")
			assert.Contains(t, logs.String(), "replacing feature flag snapshot, history and cursor panicked")
			assert.Contains(t, logs.String(), "goroutine ")
			assert.NotContains(t, logs.String(), "injected")
			snapshot, readErr := storage.ChangesSince(-1, nil)
			require.NoError(t, readErr)
			assert.Equal(t, int64(10), snapshot.Till)
			assert.Equal(t, []string{"old"}, splitNames(snapshot.Splits))
			persisted := persistent.NewSplitChangesCollection(db, logging.NewLogger(nil))
			assert.Equal(t, int64(10), persisted.ChangeNumber())
			stored, fetchErr := persisted.FetchAll()
			require.NoError(t, fetchErr)
			assert.Equal(t, []string{"old"}, splitNames(stored))
		})
	}

	for _, target := range []string{"history", "snapshot and cursor"} {
		t.Run("rule based replace-all "+target+" panic retains prior private state", func(t *testing.T) {
			db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Discard() })
			var logs bytes.Buffer
			logger := logging.NewLogger(&logging.LoggerOptions{ErrorWriter: &logs, LogLevel: logging.LevelError})
			storage := NewProxyRuleBasedSegmentsStorage(db, logger, false)
			require.NoError(t, storage.ReplaceAll([]dtos.RuleBasedSegmentDTO{{Name: "old", ChangeNumber: 10, Status: "ACTIVE"}}, 10))
			logs.Reset()
			if target == "history" {
				storage.newHistory = func() optimized.HistoricChangesRB { return panicReplaceRBHistory{} }
			} else {
				storage.buildSnapshot = func([]dtos.RuleBasedSegmentDTO, []dtos.RuleBasedSegmentDTO, int64) (*inmemory.RuleBasedSegmentsStorageImpl, error) {
					panic("injected rule based snapshot and cursor replacement panic")
				}
			}

			err = storage.ReplaceAll([]dtos.RuleBasedSegmentDTO{{Name: "new", ChangeNumber: 20, Status: "ACTIVE"}}, 20)
			require.ErrorContains(t, err, "panic")
			assert.Contains(t, logs.String(), "replacing rule-based segment snapshot, history and cursor panicked")
			assert.Contains(t, logs.String(), "goroutine ")
			assert.NotContains(t, logs.String(), "injected")
			snapshot, readErr := storage.ChangesSince(-1)
			require.NoError(t, readErr)
			assert.Equal(t, int64(10), snapshot.Till)
			assert.Equal(t, []string{"old"}, rbsNames(snapshot.RuleBasedSegments))
			persisted := persistent.NewRBChangesCollection(db, logging.NewLogger(nil))
			assert.Equal(t, int64(10), persisted.ChangeNumber())
			stored, fetchErr := persisted.FetchAll()
			require.NoError(t, fetchErr)
			assert.Equal(t, []string{"old"}, rbsNames(stored))
		})
	}

	t.Run("regular segment readers proceed and disk failures return", func(t *testing.T) {
		db := newBlockingUpdateDB(t)
		storage := NewProxySegmentStorage(db, logging.NewLogger(nil), false)
		require.NoError(t, storage.Update("seg", set.NewSet("k1"), set.NewSet(), 10))
		require.Equal(t, int64(10), storage.db.ChangeNumber("seg"))
		db.err = errors.New("injected disk failure")
		db.block.Store(true)
		updateDone := make(chan error, 1)
		go func() {
			updateDone <- storage.Update("seg", set.NewSet("k2"), set.NewSet(), 11)
		}()
		defer db.unblock()
		select {
		case <-db.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("writer A did not enter the database")
		}

		readDone := make(chan error, 1)
		go func() {
			_, err := storage.ChangesSince("seg", -1)
			readDone <- err
		}()
		select {
		case err := <-readDone:
			assert.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Error("serving read waited for the blocked disk write")
		}

		db.unblock()
		err := <-updateDone
		assert.ErrorContains(t, err, "injected disk failure")
		assert.Equal(t, int64(10), storage.db.ChangeNumber("seg"))
	})
}
