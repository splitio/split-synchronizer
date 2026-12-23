package storage

import (
	"bytes"
	"encoding/gob"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/service"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/observability"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/optimized"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent/mocks"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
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

func (m *mockMySegmentsCache) SegmentsForUser(key string) []string {
	return []string{}
}

func (m *mockMySegmentsCache) KeyCount() int {
	return 0
}

func (m *mockMySegmentsCache) KeysForSegment(segment string) []string {
	return nil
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
	assert.Equal(t, 0, w.calls, "an unreadable record never enqueues a partial delta")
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

type recordedSegmentFetch struct {
	name         string
	since        int64
	params       *service.SegmentRequestParams
	cacheControl string
}

type fakeUpstreamSegmentFetcher struct {
	mu    sync.Mutex
	calls []recordedSegmentFetch
	err   error
}

func (f *fakeUpstreamSegmentFetcher) Fetch(name string, params *service.SegmentRequestParams) (*dtos.SegmentChangesDTO, error) {
	req, err := http.NewRequest(http.MethodGet, "http://localhost/segmentChanges/"+name, nil)
	if err != nil {
		return nil, err
	}
	if err := params.Apply(req); err != nil {
		return nil, err
	}
	since := params.ChangeNumber()
	f.mu.Lock()
	f.calls = append(f.calls, recordedSegmentFetch{name: name, since: since, params: params, cacheControl: req.Header.Get("Cache-Control")})
	fetchErr := f.err
	f.mu.Unlock()
	if fetchErr != nil {
		return nil, fetchErr
	}
	return &dtos.SegmentChangesDTO{Name: name, Since: since, Till: 1000, Added: []string{"upstream-added"}, Removed: []string{"stale"}}, nil
}

func corruptStoredSegment(t *testing.T, db persistent.DBWrapper, name string) {
	t.Helper()
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte("SEGMENT_CHANGES_COLLECTION"))
		if err != nil {
			return err
		}
		var encoded bytes.Buffer
		if err := gob.NewEncoder(&encoded).Encode("corrupt"); err != nil {
			return err
		}
		return bucket.Put([]byte(name), encoded.Bytes())
	}))
}

func assertUpstreamFallback(t *testing.T, s *ProxySegmentStorageImpl, fetcher *fakeUpstreamSegmentFetcher, name string, since int64) *dtos.SegmentChangesDTO {
	t.Helper()
	before := len(fetcher.calls)
	changes, err := s.ChangesSince(name, since)
	require.NoError(t, err)
	require.Len(t, fetcher.calls, before+1)
	call := fetcher.calls[len(fetcher.calls)-1]
	assert.Equal(t, name, call.name)
	assert.Equal(t, since, call.since)
	assert.Empty(t, call.cacheControl)
	assert.Equal(t, since, changes.Since)
	assert.Equal(t, int64(1000), changes.Till)
	assert.Equal(t, []string{"upstream-added"}, changes.Added)
	assert.Equal(t, []string{"stale"}, changes.Removed)
	return changes
}

func TestSegmentChangesOldSinceUsesFullFallbackAcrossRebuild(t *testing.T) {
	newStorage := func(t *testing.T) (*ProxySegmentStorageImpl, *persistent.SegmentChangesCollectionImpl, *fakeUpstreamSegmentFetcher, persistent.DBWrapper) {
		t.Helper()
		dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, dbw.Discard()) })
		fetcher := &fakeUpstreamSegmentFetcher{}
		s := NewProxySegmentStorage(dbw, logging.NewLogger(nil), false, WithSegmentUpstreamFallback(fetcher))
		return s, s.db.(*persistent.SegmentChangesCollectionImpl), fetcher, dbw
	}

	t.Run("pending below floor and reopen use unchanged upstream DTO", func(t *testing.T) {
		s, collection, fetcher, dbw := newStorage(t)
		require.NoError(t, collection.Update("seg", set.NewSet("old"), set.NewSet(), 150))
		local, err := s.ChangesSince("seg", 50)
		require.NoError(t, err)
		assert.Equal(t, int64(150), local.Till)
		assert.Empty(t, fetcher.calls)
		corruptStoredSegment(t, dbw, "seg")
		require.ErrorIs(t, collection.Update("seg", set.NewSet("ignored"), set.NewSet(), 200), persistent.ErrSegmentUnreadable)
		for _, since := range []int64{-1, 50, 150, 199} {
			changes := assertUpstreamFallback(t, s, fetcher, "seg", since)
			if since == 50 {
				membership := map[string]bool{"stale": true, "keep": true}
				for _, key := range changes.Removed {
					delete(membership, key)
				}
				for _, key := range changes.Added {
					membership[key] = true
				}
				assert.False(t, membership["stale"])
				assert.True(t, membership["keep"])
				assert.True(t, membership["upstream-added"])
			}
		}
		require.NoError(t, collection.Update("seg", set.NewSet("new"), set.NewSet("old"), 200))
		for _, since := range []int64{-1, 50, 150, 199} {
			assertUpstreamFallback(t, s, fetcher, "seg", since)
		}
		local, err = s.ChangesSince("seg", 200)
		require.NoError(t, err)
		assert.Equal(t, int64(200), local.Till)
		for i := 1; i < len(fetcher.calls); i++ {
			assert.NotSame(t, fetcher.calls[i-1].params, fetcher.calls[i].params)
		}

		reopened := NewProxySegmentStorage(dbw, logging.NewLogger(nil), true, WithSegmentUpstreamFallback(fetcher))
		assertUpstreamFallback(t, reopened, fetcher, "seg", 199)
		fetcher.err = errors.New("cloud unavailable")
		changes, err := reopened.ChangesSince("seg", 199)
		assert.Nil(t, changes)
		assert.ErrorContains(t, err, "cloud unavailable")
	})

	t.Run("corrupt at boot uses fallback without guessed high water", func(t *testing.T) {
		s, _, fetcher, dbw := newStorage(t)
		corruptStoredSegment(t, dbw, "seg")
		collection := persistent.NewSegmentChangesCollection(dbw, logging.NewLogger(nil))
		s.db = collection
		require.ErrorIs(t, collection.Update("seg", set.NewSet("ignored"), set.NewSet(), 200), persistent.ErrSegmentUnreadable)
		assert.False(t, collection.SegmentRebuildState("seg").Marker.HighWaterPresent)
		assertUpstreamFallback(t, s, fetcher, "seg", 199)
		require.NoError(t, collection.Update("seg", set.NewSet("new"), set.NewSet(), 200))
		assertUpstreamFallback(t, s, fetcher, "seg", 199)
	})

	t.Run("restore updates the live floor and normal updates bypass rebuild identity", func(t *testing.T) {
		s, collection, fetcher, _ := newStorage(t)
		item := persistent.SegmentChangesItem{
			Name: "restored", Keys: map[string]persistent.SegmentKey{"key": {Name: "key", ChangeNumber: 50}},
			ExactCursorPresent: true, ExactCursor: 50,
			FloorPresent: true, Floor: 50, FloorOrigin: persistent.SegmentFloorOriginRestoredCursor,
		}
		require.NoError(t, collection.Restore(item))
		assertUpstreamFallback(t, s, fetcher, "restored", 49)
		local, err := s.ChangesSince("restored", 50)
		require.NoError(t, err)
		assert.Equal(t, int64(50), local.Till)
		require.NoError(t, s.Update("restored", set.NewSet("equal"), set.NewSet(), 50))
		require.NoError(t, s.Update("restored", set.NewSet("newer"), set.NewSet(), 51))
		assertUpstreamFallback(t, s, fetcher, "restored", 49)
	})

	t.Run("missing upstream option fails closed", func(t *testing.T) {
		s, collection, _, _ := newStorage(t)
		s.upstream = nil
		item := persistent.SegmentChangesItem{
			Name: "restored", Keys: map[string]persistent.SegmentKey{"key": {Name: "key", ChangeNumber: 50}},
			ExactCursorPresent: true, ExactCursor: 50,
			FloorPresent: true, Floor: 50, FloorOrigin: persistent.SegmentFloorOriginRestoredCursor,
		}
		require.NoError(t, collection.Restore(item))
		changes, err := s.ChangesSince("restored", 49)
		assert.Nil(t, changes)
		assert.Error(t, err)
	})
}

type segmentPublicationCollection struct {
	*persistent.SegmentChangesCollectionImpl
	updateErr      error
	rebuildErr     error
	restoreErr     error
	clearErr       error
	fetchErr       error
	pendingQueries atomic.Int64
}

func (c *segmentPublicationCollection) Update(name string, toAdd, toRemove *set.ThreadUnsafeSet, cn int64) error {
	if c.updateErr != nil {
		return c.updateErr
	}
	return c.SegmentChangesCollectionImpl.Update(name, toAdd, toRemove, cn)
}

func (c *segmentPublicationCollection) UpdateSegmentRebuild(name string, toAdd, toRemove *set.ThreadUnsafeSet, cn int64) error {
	if c.rebuildErr != nil {
		return c.rebuildErr
	}
	return c.SegmentChangesCollectionImpl.UpdateSegmentRebuild(name, toAdd, toRemove, cn)
}

func (c *segmentPublicationCollection) Restore(item persistent.SegmentChangesItem) error {
	if c.restoreErr != nil {
		return c.restoreErr
	}
	return c.SegmentChangesCollectionImpl.Restore(item)
}

func (c *segmentPublicationCollection) ClearSegmentRebuild(name string, generation int64) error {
	if c.clearErr != nil {
		return c.clearErr
	}
	return c.SegmentChangesCollectionImpl.ClearSegmentRebuild(name, generation)
}

func (c *segmentPublicationCollection) Fetch(name string) (*persistent.SegmentChangesItem, error) {
	if c.fetchErr != nil {
		return nil, c.fetchErr
	}
	return c.SegmentChangesCollectionImpl.Fetch(name)
}

func (c *segmentPublicationCollection) PendingSegmentRebuilds() []string {
	c.pendingQueries.Add(1)
	return c.SegmentChangesCollectionImpl.PendingSegmentRebuilds()
}

type segmentPublicationCache struct {
	optimized.MySegmentsCache
	updateErr error
	keysCalls atomic.Int64
}

func (c *segmentPublicationCache) Update(name string, toAdd, toRemove *set.ThreadUnsafeSet) error {
	if c.updateErr != nil {
		return c.updateErr
	}
	return c.MySegmentsCache.Update(name, toAdd, toRemove)
}

func (c *segmentPublicationCache) KeysForSegment(name string) []string {
	c.keysCalls.Add(1)
	return c.MySegmentsCache.KeysForSegment(name)
}

type segmentPublicationFixture struct {
	storage    *ProxySegmentStorageImpl
	fetcher    *fakeUpstreamSegmentFetcher
	collection *segmentPublicationCollection
	cache      *segmentPublicationCache
	writer     *recordingSegmentWriter
	status     *redisstate.BootReportHolder
	dbw        persistent.DBWrapper
}

func newSegmentPublicationFixture(t *testing.T) *segmentPublicationFixture {
	t.Helper()
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dbw.Discard()) })
	status := &redisstate.BootReportHolder{}
	fetcher := &fakeUpstreamSegmentFetcher{}
	s := NewProxySegmentStorage(dbw, logging.NewLogger(nil), false, WithSegmentPendingStatusObserver(status), WithSegmentUpstreamFallback(fetcher))
	collection := &segmentPublicationCollection{SegmentChangesCollectionImpl: s.db.(*persistent.SegmentChangesCollectionImpl)}
	cache := &segmentPublicationCache{MySegmentsCache: optimized.NewMySegmentsCache()}
	writer := &recordingSegmentWriter{}
	s.db = collection
	s.mysegments = cache
	s.WithRedisWriter(writer)
	return &segmentPublicationFixture{storage: s, fetcher: fetcher, collection: collection, cache: cache, writer: writer, status: status, dbw: dbw}
}

func (f *segmentPublicationFixture) startRebuild(t *testing.T) persistent.SegmentRebuildMarker {
	t.Helper()
	require.NoError(t, f.collection.Update("seg", set.NewSet("old", "keep"), set.NewSet(), 100))
	require.NoError(t, f.cache.Update("seg", set.NewSet("old", "keep"), set.NewSet()))
	corruptStoredSegment(t, f.dbw, "seg")
	err := f.storage.Update("seg", set.NewSet("ignored"), set.NewSet(), 200)
	require.Error(t, err)
	assert.ErrorIs(t, err, persistent.ErrSegmentUnreadable)
	state := f.collection.SegmentRebuildState("seg")
	require.True(t, state.Pending)
	return state.Marker
}

func TestSegmentRebuildPublicationClearsMarkerAfterCache(t *testing.T) {
	t.Run("authenticated publication removes stale keys and retains identity", func(t *testing.T) {
		f := newSegmentPublicationFixture(t)
		marker := f.startRebuild(t)
		assert.Zero(t, f.writer.calls)
		oldSegments, err := f.storage.SegmentsFor("old")
		require.NoError(t, err)
		assert.Contains(t, oldSegments, "seg")
		assert.Equal(t, []string{"seg"}, f.status.BootReport().PendingSegmentRebuilds)

		added := []string{"new", "keep"}
		require.NoError(t, f.storage.RegisterSegmentRebuild("seg", marker.Generation, 200, added, nil))
		require.NoError(t, f.storage.Update("seg", set.NewSet("new", "keep"), set.NewSet(), 200))

		state := f.collection.SegmentRebuildState("seg")
		assert.False(t, state.Pending)
		assert.True(t, state.Floor.Present)
		assert.Equal(t, int64(200), state.Floor.Value)
		assert.Equal(t, persistent.SegmentRebuildDigest("seg", added, nil), state.Floor.RebuildDigest)
		item, err := f.collection.Fetch("seg")
		require.NoError(t, err)
		assert.True(t, item.Keys["old"].Removed)
		assert.False(t, item.Keys["new"].Removed)
		oldSegments, err = f.storage.SegmentsFor("old")
		require.NoError(t, err)
		assert.NotContains(t, oldSegments, "seg")
		newSegments, err := f.storage.SegmentsFor("new")
		require.NoError(t, err)
		assert.Contains(t, newSegments, "seg")
		ignoredSegments, err := f.storage.SegmentsFor("ignored")
		require.NoError(t, err)
		assert.NotContains(t, ignoredSegments, "seg")
		assert.Equal(t, 1, f.writer.calls)
		assert.ElementsMatch(t, []string{"new", "keep"}, f.writer.toAdd)
		assert.ElementsMatch(t, []string{"old"}, f.writer.toRemove)
		assert.Equal(t, []string{"old"}, f.storage.SegmentRebuildStaleKeys("seg", marker.Generation))
		assert.Equal(t, int64(1), f.cache.keysCalls.Load())
		assert.Empty(t, f.status.BootReport().PendingSegmentRebuilds)
		assert.Zero(t, f.status.BootReport().PendingSegmentRebuildCount)

		pendingQueries := f.collection.pendingQueries.Load()
		_, err = f.storage.ChangesSince("seg", 200)
		require.NoError(t, err)
		_, err = f.storage.ChangesSince("seg", 200)
		require.NoError(t, err)
		_, err = f.storage.SegmentsFor("new")
		require.NoError(t, err)
		assert.Equal(t, pendingQueries, f.collection.pendingQueries.Load(), "SDK reads must not query pending markers in Bolt")
		assert.Equal(t, int64(1), f.cache.keysCalls.Load(), "SDK reads must not rescan membership")
	})

	t.Run("failed publication retains pending state and retries the same stale set", func(t *testing.T) {
		f := newSegmentPublicationFixture(t)
		marker := f.startRebuild(t)
		require.NoError(t, f.storage.RegisterSegmentRebuild("seg", marker.Generation, 200, []string{"new", "keep"}, nil))
		boltFailure := errors.New("rebuild Bolt write failed")
		f.collection.rebuildErr = boltFailure
		assert.ErrorIs(t, f.storage.Update("seg", set.NewSet("new", "keep"), set.NewSet(), 200), boltFailure)
		assert.Zero(t, f.writer.calls)
		oldSegments, _ := f.storage.SegmentsFor("old")
		assert.Contains(t, oldSegments, "seg")
		newSegments, _ := f.storage.SegmentsFor("new")
		assert.NotContains(t, newSegments, "seg")
		assert.True(t, f.collection.SegmentRebuildState("seg").Pending)
		assert.Equal(t, int64(-1), f.collection.ChangeNumber("seg"))

		f.collection.rebuildErr = nil
		cacheFailure := errors.New("membership cache write failed")
		f.cache.updateErr = cacheFailure
		assert.ErrorIs(t, f.storage.Update("seg", set.NewSet("new", "keep"), set.NewSet(), 200), cacheFailure)
		assert.Equal(t, 1, f.writer.calls)
		assert.ElementsMatch(t, []string{"old"}, f.writer.toRemove)
		assert.True(t, f.collection.SegmentRebuildState("seg").Pending)

		f.cache.updateErr = nil
		clearFailure := errors.New("marker clear failed")
		f.collection.clearErr = clearFailure
		assert.ErrorIs(t, f.storage.Update("seg", set.NewSet("new", "keep"), set.NewSet(), 200), clearFailure)
		assert.Equal(t, 2, f.writer.calls)
		assert.True(t, f.collection.SegmentRebuildState("seg").Pending)

		f.collection.clearErr = nil
		require.NoError(t, f.storage.Update("seg", set.NewSet("new", "keep"), set.NewSet(), 200))
		assert.Equal(t, 3, f.writer.calls)
		assert.ElementsMatch(t, []string{"old"}, f.writer.toRemove)
		assert.False(t, f.collection.SegmentRebuildState("seg").Pending)
		assert.Equal(t, []string{"old"}, f.storage.SegmentRebuildStaleKeys("seg", marker.Generation))
		assert.Equal(t, int64(1), f.cache.keysCalls.Load(), "old active membership is computed once across retries")
	})

	t.Run("normal publication preserves divergence and repair behavior", func(t *testing.T) {
		f := newSegmentPublicationFixture(t)
		require.NoError(t, f.storage.Update("seg", set.NewSet("base"), set.NewSet(), 100))
		boltFailure := errors.New("ordinary Bolt failure")
		f.collection.updateErr = boltFailure
		assert.ErrorIs(t, f.storage.Update("seg", set.NewSet("cached"), set.NewSet(), 101), boltFailure)
		cachedSegments, _ := f.storage.SegmentsFor("cached")
		assert.Contains(t, cachedSegments, "seg")
		assert.Equal(t, 2, f.writer.calls)
		assert.Zero(t, f.writer.resyncs)

		f.collection.updateErr = nil
		require.NoError(t, f.storage.Update("seg", set.NewSet("cached", "repaired"), set.NewSet(), 102))
		item, err := f.collection.Fetch("seg")
		require.NoError(t, err)
		assert.Contains(t, item.Keys, "cached")
		assert.Contains(t, item.Keys, "repaired")

		cacheFailure := errors.New("ordinary cache failure")
		f.cache.updateErr = cacheFailure
		assert.ErrorIs(t, f.storage.Update("seg", set.NewSet("queued"), set.NewSet(), 103), cacheFailure)
		assert.Equal(t, 4, f.writer.calls)
		assert.ElementsMatch(t, []string{"queued"}, f.writer.toAdd)
	})

	t.Run("pending status is bounded sorted valid and deeply copied", func(t *testing.T) {
		holder := &redisstate.BootReportHolder{}
		names := []string{strings.Repeat("a", 300), "a" + strings.Repeat("界", 100), string([]byte{0xff, 'x'})}
		for i := 0; i < 105; i++ {
			names = append(names, fmt.Sprintf("segment-%03d", i))
		}
		originalCount := len(names)
		holder.SetPendingSegmentRebuilds(names)
		report := holder.BootReport()
		assert.Equal(t, originalCount, report.PendingSegmentRebuildCount)
		require.Len(t, report.PendingSegmentRebuilds, 100)
		assert.True(t, sort.StringsAreSorted(report.PendingSegmentRebuilds))
		truncated := 0
		for _, name := range report.PendingSegmentRebuilds {
			assert.True(t, utf8.ValidString(name))
			assert.LessOrEqual(t, len(name), 256)
			if strings.HasSuffix(name, "...") {
				truncated++
			}
		}
		assert.Positive(t, truncated)
		names[0] = "mutated-input"
		report.PendingSegmentRebuilds[0] = "mutated-copy"
		next := holder.BootReport()
		assert.NotEqual(t, "mutated-input", next.PendingSegmentRebuilds[0])
		assert.NotEqual(t, "mutated-copy", next.PendingSegmentRebuilds[0])
		holder.Set(redisstate.BootReport{Source: "redis"})
		assert.Equal(t, next.PendingSegmentRebuilds, holder.BootReport().PendingSegmentRebuilds)
		assert.Equal(t, originalCount, holder.BootReport().PendingSegmentRebuildCount)
	})
}

func TestSegmentUpdateUnreadableDoesNotMutateMembershipOrEnqueuePartial(t *testing.T) {
	t.Run("unreadable update retains complete membership and pending responses use upstream DTO", func(t *testing.T) {
		f := newSegmentPublicationFixture(t)
		_ = f.startRebuild(t)
		assert.Zero(t, f.writer.calls)
		assert.Equal(t, 1, f.writer.resyncs)
		oldSegments, _ := f.storage.SegmentsFor("old")
		assert.Contains(t, oldSegments, "seg")
		ignoredSegments, _ := f.storage.SegmentsFor("ignored")
		assert.NotContains(t, ignoredSegments, "seg")
		changes, err := f.storage.ChangesSince("seg", 123)
		require.NoError(t, err)
		assert.Equal(t, int64(123), changes.Since)
		assert.Equal(t, int64(1000), changes.Till)
		assert.Equal(t, []string{"upstream-added"}, changes.Added)
		assert.Equal(t, []string{"stale"}, changes.Removed)
	})

	t.Run("warm boot read corruption enters marker lifecycle before first update", func(t *testing.T) {
		dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, dbw.Discard()) })
		corruptStoredSegment(t, dbw, "seg")
		fetcher := &fakeUpstreamSegmentFetcher{}
		status := &redisstate.BootReportHolder{}
		s := NewProxySegmentStorage(dbw, logging.NewLogger(nil), true, WithSegmentUpstreamFallback(fetcher), WithSegmentPendingStatusObserver(status))
		collection := s.db.(*persistent.SegmentChangesCollectionImpl)
		assert.False(t, collection.SegmentRebuildState("seg").Pending)
		changes, err := s.ChangesSince("seg", 50)
		require.NoError(t, err)
		assert.Equal(t, int64(50), changes.Since)
		assert.Equal(t, int64(1000), changes.Till)
		state := collection.SegmentRebuildState("seg")
		require.True(t, state.Pending)
		assert.False(t, state.Marker.HighWaterPresent)
		assert.Equal(t, []string{"seg"}, status.BootReport().PendingSegmentRebuilds)
		require.NoError(t, s.RegisterSegmentRebuild("seg", state.Marker.Generation, changes.Till, changes.Added, changes.Removed))
		require.NoError(t, s.Update("seg", set.NewSet("upstream-added"), set.NewSet("stale"), changes.Till))
		assert.False(t, collection.SegmentRebuildState("seg").Pending)
	})

	t.Run("offline decode failure invokes terminal handler synchronously without mutation", func(t *testing.T) {
		dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, dbw.Discard()) })
		corruptStoredSegment(t, dbw, "seg")
		var handlerCalls atomic.Int64
		handler := func(error) { handlerCalls.Add(1) }
		s := NewProxySegmentStorage(dbw, logging.NewLogger(nil), true, WithSegmentTerminalErrorHandler(handler))
		collection := s.db.(*persistent.SegmentChangesCollectionImpl)
		writer := &recordingSegmentWriter{}
		s.WithRedisWriter(writer)
		require.NoError(t, s.mysegments.Update("seg", set.NewSet("old"), set.NewSet()))
		changes, err := s.ChangesSince("seg", 50)
		assert.Nil(t, changes)
		assert.ErrorIs(t, err, persistent.ErrSegmentUnreadable)
		assert.Equal(t, int64(1), handlerCalls.Load())
		assert.False(t, collection.SegmentRebuildState("seg").Pending)
		_, fetchErr := collection.Fetch("seg")
		assert.ErrorIs(t, fetchErr, persistent.ErrSegmentUnreadable, "offline read must not delete the corrupt record")

		err = s.Update("seg", set.NewSet("ignored"), set.NewSet(), 200)
		assert.ErrorIs(t, err, persistent.ErrSegmentUnreadable)
		assert.Equal(t, int64(2), handlerCalls.Load())
		assert.False(t, collection.SegmentRebuildState("seg").Pending)
		assert.Zero(t, writer.calls)
		assert.Zero(t, writer.resyncs)
		oldSegments, _ := s.SegmentsFor("old")
		assert.Contains(t, oldSegments, "seg")
		ignoredSegments, _ := s.SegmentsFor("ignored")
		assert.NotContains(t, ignoredSegments, "seg")
		_, fetchErr = collection.Fetch("seg")
		assert.ErrorIs(t, fetchErr, persistent.ErrSegmentUnreadable, "offline update must not delete the corrupt record")

		transient := errors.New("temporary Bolt read failure")
		fault := &segmentPublicationCollection{SegmentChangesCollectionImpl: collection, fetchErr: transient}
		s.db = fault
		changes, err = s.ChangesSince("seg", 50)
		assert.Nil(t, changes)
		assert.ErrorIs(t, err, transient)
		assert.Equal(t, int64(2), handlerCalls.Load())
		assert.False(t, collection.SegmentRebuildState("seg").Pending)
	})

	t.Run("online transient read error does not mark delete or fetch upstream", func(t *testing.T) {
		f := newSegmentPublicationFixture(t)
		require.NoError(t, f.collection.Update("seg", set.NewSet("old"), set.NewSet(), 100))
		transient := errors.New("temporary Bolt read failure")
		f.collection.fetchErr = transient
		changes, err := f.storage.ChangesSince("seg", 50)
		assert.Nil(t, changes)
		assert.ErrorIs(t, err, transient)
		assert.Empty(t, f.fetcher.calls)
		assert.False(t, f.collection.SegmentRebuildState("seg").Pending)
		item, fetchErr := f.collection.SegmentChangesCollectionImpl.Fetch("seg")
		require.NoError(t, fetchErr)
		assert.Contains(t, item.Keys, "old")
	})

	t.Run("concurrent online readers converge on one marker generation", func(t *testing.T) {
		f := newSegmentPublicationFixture(t)
		require.NoError(t, f.collection.Update("seg", set.NewSet("old"), set.NewSet(), 100))
		require.NoError(t, f.cache.Update("seg", set.NewSet("old"), set.NewSet()))
		corruptStoredSegment(t, f.dbw, "seg")
		const readers = 16
		var wg sync.WaitGroup
		errs := make(chan error, readers)
		for i := 0; i < readers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				changes, err := f.storage.ChangesSince("seg", 50)
				if err == nil && changes == nil {
					err = errors.New("nil DTO without an error")
				}
				errs <- err
			}()
		}
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("concurrent read-time rebuild discovery deadlocked")
		}
		for i := 0; i < readers; i++ {
			require.NoError(t, <-errs)
		}
		state := f.collection.SegmentRebuildState("seg")
		assert.True(t, state.Pending)
		assert.Equal(t, int64(1), state.Marker.Generation)
		assert.Len(t, f.fetcher.calls, readers)
	})
}

type reverseCursorCollection struct {
	mutex              sync.Mutex
	cursor             int64
	item               persistent.SegmentChangesItem
	changeNumberCalls  int
	updateSixStarted   chan struct{}
	releaseSix         chan struct{}
	olderStalenessRead chan struct{}
	olderReadOnce      sync.Once
}

func newReverseCursorCollection() *reverseCursorCollection {
	return &reverseCursorCollection{
		cursor:             4,
		item:               persistent.SegmentChangesItem{Name: "seg", Keys: make(map[string]persistent.SegmentKey)},
		updateSixStarted:   make(chan struct{}),
		releaseSix:         make(chan struct{}),
		olderStalenessRead: make(chan struct{}),
	}
}

func (c *reverseCursorCollection) Update(name string, toAdd, toRemove *set.ThreadUnsafeSet, cn int64) error {
	if cn == 6 {
		close(c.updateSixStarted)
		<-c.releaseSix
	}
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.cursor = cn
	for _, key := range toAdd.List() {
		c.item.Keys[key.(string)] = persistent.SegmentKey{Name: key.(string), ChangeNumber: cn}
	}
	for _, key := range toRemove.List() {
		c.item.Keys[key.(string)] = persistent.SegmentKey{Name: key.(string), ChangeNumber: cn, Removed: true}
	}
	return nil
}

func (c *reverseCursorCollection) Fetch(string) (*persistent.SegmentChangesItem, error) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	item := persistent.SegmentChangesItem{Name: c.item.Name, Keys: make(map[string]persistent.SegmentKey, len(c.item.Keys)), ExactCursorPresent: true, ExactCursor: c.cursor}
	for key, value := range c.item.Keys {
		item.Keys[key] = value
	}
	return &item, nil
}

func (c *reverseCursorCollection) ChangeNumber(string) int64 {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.changeNumberCalls++
	if c.changeNumberCalls > 1 {
		c.olderReadOnce.Do(func() { close(c.olderStalenessRead) })
	}
	return c.cursor
}

func (c *reverseCursorCollection) SetChangeNumber(_ string, cn int64) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.cursor = cn
}

func (c *reverseCursorCollection) currentCursor() int64 {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.cursor
}

type cursorOrderWriter struct {
	mutex sync.Mutex
	calls []int64
}

func (w *cursorOrderWriter) PutSegment(_ string, _, _ []string, cn int64) {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	w.calls = append(w.calls, cn)
}

func (w *cursorOrderWriter) RequestResync() {}

func (w *cursorOrderWriter) changeNumbers() []int64 {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	return append([]int64(nil), w.calls...)
}

func TestSegmentUpdateReverseCursorChecksAfterLocks(t *testing.T) {
	collection := newReverseCursorCollection()
	writer := &cursorOrderWriter{}
	s := &ProxySegmentStorageImpl{
		logger:         logging.NewLogger(nil),
		db:             collection,
		mysegments:     optimized.NewMySegmentsCache(),
		nameCountCache: observability.NewActiveSegmentTracker(10),
	}
	s.WithRedisWriter(writer)
	errs := make(chan error, 2)
	go func() { errs <- s.Update("seg", set.NewSet("six"), set.NewSet(), 6) }()
	select {
	case <-collection.updateSixStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("change 6 did not reach the blocked Bolt update")
	}
	go func() { errs <- s.Update("seg", set.NewSet("five"), set.NewSet(), 5) }()
	earlyStalenessRead := false
	select {
	case <-collection.olderStalenessRead:
		earlyStalenessRead = true
	case <-time.After(50 * time.Millisecond):
	}
	close(collection.releaseSix)
	for i := 0; i < 2; i++ {
		select {
		case err := <-errs:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("updates did not finish after releasing change 6")
		}
	}
	assert.False(t, earlyStalenessRead, "change 5 checked staleness while change 6 held the publication locks")
	assert.Equal(t, int64(6), collection.currentCursor())
	assert.Equal(t, []int64{6}, writer.changeNumbers())
	item, err := collection.Fetch("seg")
	require.NoError(t, err)
	assert.Contains(t, item.Keys, "six")
	assert.NotContains(t, item.Keys, "five")
	sixSegments, _ := s.SegmentsFor("six")
	assert.Contains(t, sixSegments, "seg")
	fiveSegments, _ := s.SegmentsFor("five")
	assert.NotContains(t, fiveSegments, "seg")
}
