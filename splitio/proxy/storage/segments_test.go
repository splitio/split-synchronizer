package storage

import (
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/observability"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/optimized"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	bolt "go.etcd.io/bbolt"
)

func TestSegmentStorage(t *testing.T) {

	psm := &mocks.SegmentChangesCollectionMock{}
	psm.On("Fetch", "some").Return(&persistent.SegmentChangesItem{
		Name: "some",
		Keys: map[string]persistent.SegmentKey{
			"k1": {Name: "k1", ChangeNumber: 1, Removed: false},
			"k2": {Name: "k2", ChangeNumber: 1, Removed: true},
			"k3": {Name: "k3", ChangeNumber: 2, Removed: false},
			"k4": {Name: "k4", ChangeNumber: 2, Removed: true},
			"k5": {Name: "k5", ChangeNumber: 3, Removed: false},
			"k6": {Name: "k6", ChangeNumber: 3, Removed: true},
			"k7": {Name: "k7", ChangeNumber: 4, Removed: false},
		},
	}, nil)

	ss := ProxySegmentStorageImpl{
		logger:     logging.NewLogger(nil),
		db:         psm,
		mysegments: optimized.NewMySegmentsCache(),
	}

	changes, err := ss.ChangesSince("some", -1)
	assert.Nil(t, err)
	assert.Equal(t, "some", changes.Name)
	assert.ElementsMatch(t, []string{"k1", "k3", "k5", "k7"}, changes.Added)
	assert.ElementsMatch(t, []string{}, changes.Removed)
	assert.Equal(t, int64(-1), changes.Since)
	assert.Equal(t, int64(4), changes.Till)

	changes, err = ss.ChangesSince("some", 1)
	assert.Nil(t, err)
	assert.Equal(t, "some", changes.Name)
	assert.ElementsMatch(t, []string{"k3", "k5", "k7"}, changes.Added)
	assert.ElementsMatch(t, []string{"k4", "k6"}, changes.Removed)
	assert.Equal(t, int64(1), changes.Since)
	assert.Equal(t, int64(4), changes.Till)

	changes, err = ss.ChangesSince("some", 2)
	assert.Nil(t, err)
	assert.Equal(t, "some", changes.Name)
	assert.ElementsMatch(t, []string{"k5", "k7"}, changes.Added)
	assert.ElementsMatch(t, []string{"k6"}, changes.Removed)
	assert.Equal(t, int64(2), changes.Since)
	assert.Equal(t, int64(4), changes.Till)

	changes, err = ss.ChangesSince("some", 3)
	assert.Nil(t, err)
	assert.Equal(t, "some", changes.Name)
	assert.ElementsMatch(t, []string{"k7"}, changes.Added)
	assert.ElementsMatch(t, []string{}, changes.Removed)
	assert.Equal(t, int64(3), changes.Since)
	assert.Equal(t, int64(4), changes.Till)

	changes, err = ss.ChangesSince("some", 4)
	assert.Nil(t, err)
	assert.Equal(t, "some", changes.Name)
	assert.ElementsMatch(t, []string{}, changes.Added)
	assert.ElementsMatch(t, []string{}, changes.Removed)
	assert.Equal(t, int64(4), changes.Since)
	assert.Equal(t, int64(4), changes.Till)

}

type mockMySegmentsCache struct {
	updateErr error
}

func (m *mockMySegmentsCache) Update(name string, toAdd *set.ThreadUnsafeSet, toRemove *set.ThreadUnsafeSet) error {
	return m.updateErr
}

func (m *mockMySegmentsCache) Replace(name string, keys *set.ThreadUnsafeSet) error {
	return m.updateErr
}

func (m *mockMySegmentsCache) SegmentsForUser(key string) []string {
	return []string{}
}

func (m *mockMySegmentsCache) KeyCount() int {
	return 0
}

func TestSegmentStorageUpdateErrorHandling(t *testing.T) {
	t.Run("db error only", func(t *testing.T) {
		psm := &mocks.SegmentChangesCollectionMock{}
		dbErr := assert.AnError
		psm.On("Update", "segment1", (*set.ThreadUnsafeSet)(nil), (*set.ThreadUnsafeSet)(nil), int64(1)).Return(dbErr)
		psm.On("ChangeNumber", "segment1").Return(int64(-1))

		mySegments := &mockMySegmentsCache{updateErr: nil}

		ss := ProxySegmentStorageImpl{
			logger:         logging.NewLogger(nil),
			db:             psm,
			mysegments:     mySegments,
			nameCountCache: observability.NewActiveSegmentTracker(10),
		}

		err := ss.Update("segment1", nil, nil, 1)
		assert.NotNil(t, err)
		assert.Contains(t, err.Error(), "errors updating db")
		assert.Contains(t, err.Error(), "errors updating cache: nil")
		psm.AssertExpectations(t)
	})
}

func TestSegmentSnapshotFromDiskWithBucketNotFoundError(t *testing.T) {
	logger := logging.NewLogger(nil)

	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)

	segmentStorage := NewProxySegmentStorage(dbw, logger, true)

	namesAndCount := segmentStorage.NamesAndCount()
	assert.Empty(t, namesAndCount)
}

func TestSegmentSnapshotFromDiskWithSuccess(t *testing.T) {
	logger := logging.NewLogger(nil)

	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)

	disk := persistent.NewSegmentChangesCollection(dbw, logger)
	disk.Update("segment1", set.NewSet("key1", "key2"), set.NewSet(), 10)

	segmentStorage := NewProxySegmentStorage(dbw, logger, true)

	namesAndCount := segmentStorage.NamesAndCount()
	assert.Contains(t, namesAndCount, "segment1")
	assert.Equal(t, 2, namesAndCount["segment1"])
}

type recordingSegmentWriter struct {
	calls    int
	resyncs  int
	name     string
	toAdd    []string
	toRemove []string
	cn       int64
}

func (r *recordingSegmentWriter) RequestResync() { r.resyncs++ }

func (r *recordingSegmentWriter) PutSegment(name string, toAdd, toRemove []string, cn int64) {
	r.calls++
	r.name = name
	r.toAdd = toAdd
	r.toRemove = toRemove
	r.cn = cn
}

// A failed local store update is still forwarded, because the writer does not depend on the local store.
func TestSegmentUpdateForwardsArgsAndOnLocalStoreFailure(t *testing.T) {
	newStorage := func(updateErr error) (*ProxySegmentStorageImpl, *recordingSegmentWriter, *mocks.SegmentChangesCollectionMock) {
		psm := &mocks.SegmentChangesCollectionMock{}
		psm.On("Update", "seg", mock.Anything, mock.Anything, int64(3)).Return(updateErr)
		psm.On("ChangeNumber", "seg").Return(int64(-1))
		ss := &ProxySegmentStorageImpl{
			logger:         logging.NewLogger(nil),
			db:             psm,
			mysegments:     optimized.NewMySegmentsCache(),
			nameCountCache: observability.NewActiveSegmentTracker(10),
		}
		w := &recordingSegmentWriter{}
		ss.WithRedisWriter(w)
		return ss, w, psm
	}

	ss, w, _ := newStorage(nil)
	assert.Nil(t, ss.Update("seg", set.NewSet("k1"), set.NewSet("k3"), 3))
	assert.Equal(t, 1, w.calls)
	assert.Equal(t, "seg", w.name)
	assert.ElementsMatch(t, []string{"k1"}, w.toAdd)
	assert.ElementsMatch(t, []string{"k3"}, w.toRemove)
	assert.Equal(t, int64(3), w.cn)

	ss, w, _ = newStorage(errors.New("local store write fails"))
	assert.NotNil(t, ss.Update("seg", set.NewSet("k1"), set.NewSet(), 3))
	assert.Equal(t, 1, w.calls, "a failed local store update is still forwarded")
	assert.Equal(t, 0, w.resyncs, "an ordinary Bolt failure requests no resync")

	ss, w, _ = newStorage(fmt.Errorf("read failed: %w", persistent.ErrSegmentUnreadable))
	assert.NotNil(t, ss.Update("seg", set.NewSet("k1"), set.NewSet(), 3))
	assert.Equal(t, 1, w.calls)
	assert.Equal(t, 1, w.resyncs, "an unreadable record requests a resync so the segment check can repair it")
}

// The Bolt failure log claims a Redis enqueue only when a writer is attached.
func TestQueuedNote(t *testing.T) {
	assert.Contains(t, queuedNote(true), "queued for Redis")
	assert.Empty(t, queuedNote(false))
}

// An update with no adds and no removes still reaches the writer, so the segment is cached as empty
func TestSegmentUpdateEmptySetsReachWriter(t *testing.T) {
	psm := &mocks.SegmentChangesCollectionMock{}
	psm.On("Update", "seg", mock.Anything, mock.Anything, int64(5)).Return(nil)
	psm.On("ChangeNumber", "seg").Return(int64(-1))
	ss := &ProxySegmentStorageImpl{
		logger:         logging.NewLogger(nil),
		db:             psm,
		mysegments:     optimized.NewMySegmentsCache(),
		nameCountCache: observability.NewActiveSegmentTracker(10),
	}
	w := &recordingSegmentWriter{}
	ss.WithRedisWriter(w)

	assert.Nil(t, ss.Update("seg", set.NewSet(), set.NewSet(), 5))
	assert.Equal(t, 1, w.calls)
	assert.Equal(t, "seg", w.name)
	assert.Empty(t, w.toAdd)
	assert.Empty(t, w.toRemove)
	assert.Equal(t, int64(5), w.cn)
}

func TestProxySegmentStorageForwardsToRedisWriter(t *testing.T) {
	toAdd := set.NewSet("k1", "k2")
	toRemove := set.NewSet("k3")

	t.Run("local store succeeds", func(t *testing.T) {
		psm := &mocks.SegmentChangesCollectionMock{}
		psm.On("ChangeNumber", "seg").Return(int64(1))
		psm.On("Update", "seg", mock.Anything, mock.Anything, int64(3)).Return(nil)
		ss := &ProxySegmentStorageImpl{
			logger:         logging.NewLogger(nil),
			db:             psm,
			mysegments:     optimized.NewMySegmentsCache(),
			nameCountCache: observability.NewActiveSegmentTracker(10),
		}
		w := &recordingSegmentWriter{}
		ss.WithRedisWriter(w)

		assert.Nil(t, ss.Update("seg", toAdd, toRemove, 3))
		assert.Equal(t, 1, w.calls)
		assert.Equal(t, "seg", w.name)
		assert.ElementsMatch(t, []string{"k1", "k2"}, w.toAdd)
		assert.ElementsMatch(t, []string{"k3"}, w.toRemove)
		assert.Equal(t, int64(3), w.cn)
	})

	t.Run("local store fails", func(t *testing.T) {
		psm := &mocks.SegmentChangesCollectionMock{}
		psm.On("ChangeNumber", "seg").Return(int64(1))
		psm.On("Update", "seg", mock.Anything, mock.Anything, int64(4)).Return(errors.New("local store write fails"))
		ss := &ProxySegmentStorageImpl{
			logger:         logging.NewLogger(nil),
			db:             psm,
			mysegments:     optimized.NewMySegmentsCache(),
			nameCountCache: observability.NewActiveSegmentTracker(10),
		}
		w := &recordingSegmentWriter{}
		ss.WithRedisWriter(w)

		assert.NotNil(t, ss.Update("seg", toAdd, toRemove, 4))
		assert.Equal(t, 1, w.calls, "a failed local store update is still forwarded")
	})
}

func TestSegmentUpdateFromZeroFailureAndNoWriter(t *testing.T) {
	newStorage := func(updateErr error) (*ProxySegmentStorageImpl, *mocks.SegmentChangesCollectionMock) {
		psm := &mocks.SegmentChangesCollectionMock{}
		psm.On("Update", "seg", mock.Anything, mock.Anything, int64(3)).Return(updateErr)
		psm.On("ChangeNumber", "seg").Return(int64(-1))
		return &ProxySegmentStorageImpl{
			logger:         logging.NewLogger(nil),
			db:             psm,
			mysegments:     optimized.NewMySegmentsCache(),
			nameCountCache: observability.NewActiveSegmentTracker(10),
		}, psm
	}

	t.Run("no redis writer", func(t *testing.T) {
		ss, _ := newStorage(nil)
		assert.Nil(t, ss.Update("seg", set.NewSet("k1"), set.NewSet(), 3))
	})
}

// A failing local store does not stop the first update from reaching the writer; with a failing local store and no writer the name is in neither store
// A failed Bolt write is returned to the caller and still reaches Redis (Bolt is planned for removal).
func TestSegmentUpdateQueuesRedisOnBoltFailure(t *testing.T) {
	logger := logging.NewLogger(nil)
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)
	newStorage := func() *ProxySegmentStorageImpl {
		return &ProxySegmentStorageImpl{
			logger:         logger,
			db:             persistent.NewSegmentChangesCollection(boltDownDBWrapper{dbw}, logger),
			mysegments:     optimized.NewMySegmentsCache(),
			nameCountCache: observability.NewActiveSegmentTracker(10),
		}
	}

	t.Run("the change is still enqueued when the local store fails", func(t *testing.T) {
		ss := newStorage()
		w := &recordingSegmentWriter{}
		ss.WithRedisWriter(w)

		assert.NotNil(t, ss.Update("seg", set.NewSet("k1"), set.NewSet(), 3))
		assert.Equal(t, 1, w.calls)
		assert.Equal(t, 0, w.resyncs, "no Bolt-based resync is requested")
	})

	t.Run("name in neither store when local store fails and no writer", func(t *testing.T) {
		ss := newStorage()
		assert.NotNil(t, ss.Update("seg", set.NewSet("k1"), set.NewSet(), 3))
		_, err := ss.ChangesSince("seg", -1)
		assert.ErrorIs(t, err, ErrSegmentNotFound)
	})
}

// An older result for one segment that arrives last must not replace the newer state, and other segments are unaffected.
func TestSegmentUpdateIgnoresOlderChangeNumber(t *testing.T) {
	logger := logging.NewLogger(nil)
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)
	ss := &ProxySegmentStorageImpl{
		logger:         logger,
		db:             persistent.NewSegmentChangesCollection(dbw, logger),
		mysegments:     optimized.NewMySegmentsCache(),
		nameCountCache: observability.NewActiveSegmentTracker(10),
	}
	w := &recordingSegmentWriter{}
	ss.WithRedisWriter(w)

	assert.Nil(t, ss.Update("seg", set.NewSet("k1"), set.NewSet(), 25))
	assert.Nil(t, ss.Update("seg", set.NewSet("k2"), set.NewSet("k1"), 20))

	cn, err := ss.ChangeNumber("seg")
	assert.Nil(t, err)
	assert.Equal(t, int64(25), cn)
	assert.Equal(t, 1, w.calls, "the older change is not queued for Redis")
	changes, err := ss.ChangesSince("seg", -1)
	assert.Nil(t, err)
	assert.ElementsMatch(t, []string{"k1"}, changes.Added, "the older change was not applied")

	assert.Nil(t, ss.Update("other", set.NewSet("k9"), set.NewSet(), 5))
	assert.Equal(t, 2, w.calls, "another segment with a lower change number is applied")
}

type countingSegmentWriter struct{ calls atomic.Int64 }

func (c *countingSegmentWriter) PutSegment(string, []string, []string, int64) { c.calls.Add(1) }

// The writer can be attached while the sync is already calling Update (Redis came back after startup): no race, no panic.
func TestSegmentWriterAttachedAfterStartupIsRaceFree(t *testing.T) {
	psm := &mocks.SegmentChangesCollectionMock{}
	psm.On("Update", "seg", mock.Anything, mock.Anything, mock.Anything).Return(nil)
	psm.On("ChangeNumber", "seg").Return(int64(-1))
	ss := &ProxySegmentStorageImpl{
		logger:         logging.NewLogger(nil),
		db:             psm,
		mysegments:     optimized.NewMySegmentsCache(),
		nameCountCache: observability.NewActiveSegmentTracker(10),
	}
	w := &countingSegmentWriter{}

	started := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		close(started)
		for cn := int64(1); cn <= 500; cn++ {
			assert.Nil(t, ss.Update("seg", set.NewSet("k1"), set.NewSet(), cn))
		}
	}()
	<-started
	ss.WithRedisWriter(w)
	<-done

	assert.Nil(t, ss.Update("seg", set.NewSet("k1"), set.NewSet(), 501))
	assert.Greater(t, w.calls.Load(), int64(0), "updates after the attach reach the writer")
}

func TestFullSegmentRefetchReplacesOptimizedMembership(t *testing.T) {
	logger := logging.NewLogger(nil)
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)
	disk := persistent.NewSegmentChangesCollection(dbw, logger)
	ss := &ProxySegmentStorageImpl{
		logger:         logger,
		db:             disk,
		mysegments:     optimized.NewMySegmentsCache(),
		nameCountCache: observability.NewActiveSegmentTracker(10),
	}
	assert.Nil(t, ss.Update("seg", set.NewSet("old", "a"), set.NewSet(), 3))
	assert.Nil(t, ss.Update("other", set.NewSet("a"), set.NewSet(), 3))

	// the stored record cannot be decoded: the next update drops it and resets the change number
	assert.Nil(t, dbw.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("SEGMENT_CHANGES_COLLECTION")).Put([]byte("seg"), []byte("not a gob"))
	}))
	err = ss.Update("seg", set.NewSet("b"), set.NewSet(), 4)
	assert.NotNil(t, err)

	// the full snapshot after the reset replaces the stale membership
	assert.Nil(t, ss.Update("seg", set.NewSet("a", "b"), set.NewSet(), 4))

	assert.Equal(t, []string{}, ss.mysegments.SegmentsForUser("old"), "a key missing from the snapshot must leave the segment")
	assert.ElementsMatch(t, []string{"seg", "other"}, ss.mysegments.SegmentsForUser("a"), "other segments are kept")
	assert.Equal(t, []string{"seg"}, ss.mysegments.SegmentsForUser("b"))
	assert.Equal(t, 2, ss.NamesAndCount()["seg"])
}

func TestUndecodableRecordsCachesUntilSegmentUpdate(t *testing.T) {
	psm := &mocks.SegmentChangesCollectionMock{}
	psm.On("FetchAllWithStats").Return([]persistent.SegmentChangesItem{}, 3, nil).Once()
	psm.On("FetchAllWithStats").Return([]persistent.SegmentChangesItem{}, 1, nil).Once()
	psm.On("ChangeNumber", "seg").Return(int64(1))
	psm.On("Update", "seg", mock.Anything, mock.Anything, int64(2)).Return(nil)
	ss := &ProxySegmentStorageImpl{
		logger:         logging.NewLogger(nil),
		db:             psm,
		mysegments:     optimized.NewMySegmentsCache(),
		nameCountCache: observability.NewActiveSegmentTracker(10),
	}

	skipped, err := ss.UndecodableRecords()
	assert.NoError(t, err)
	assert.Equal(t, 3, skipped)
	skipped, err = ss.UndecodableRecords()
	assert.NoError(t, err)
	assert.Equal(t, 3, skipped)
	psm.AssertNumberOfCalls(t, "FetchAllWithStats", 1)

	assert.NoError(t, ss.Update("seg", set.NewSet("key"), set.NewSet(), 2))
	skipped, err = ss.UndecodableRecords()
	assert.NoError(t, err)
	assert.Equal(t, 1, skipped, "an update invalidates the previous scan")
	psm.AssertNumberOfCalls(t, "FetchAllWithStats", 2)
	psm.AssertExpectations(t)
}

func TestUndecodableRecordsTreatsMissingBucketAsEmpty(t *testing.T) {
	psm := &mocks.SegmentChangesCollectionMock{}
	psm.On("FetchAllWithStats").Return([]persistent.SegmentChangesItem{}, 0, persistent.ErrorBucketNotFound).Once()
	ss := &ProxySegmentStorageImpl{db: psm}

	skipped, err := ss.UndecodableRecords()
	assert.NoError(t, err)
	assert.Zero(t, skipped)
	skipped, err = ss.UndecodableRecords()
	assert.NoError(t, err)
	assert.Zero(t, skipped)
	psm.AssertNumberOfCalls(t, "FetchAllWithStats", 1)
}
