package caching

import (
	"bytes"
	"encoding/gob"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/healthcheck/application"
	"github.com/splitio/go-split-commons/v10/service"
	"github.com/splitio/go-split-commons/v10/storage/inmemory"
	"github.com/splitio/go-split-commons/v10/synchronizer/worker/segment"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/caching/mocks"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

type scriptedSegmentFetcher struct {
	mu    sync.Mutex
	since []int64
	fn    func(name string, since int64, call int) (*dtos.SegmentChangesDTO, error)
}

func (f *scriptedSegmentFetcher) Fetch(name string, params *service.SegmentRequestParams) (*dtos.SegmentChangesDTO, error) {
	f.mu.Lock()
	f.since = append(f.since, params.ChangeNumber())
	call := len(f.since)
	f.mu.Unlock()
	return f.fn(name, params.ChangeNumber(), call)
}

func (f *scriptedSegmentFetcher) sinces() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64(nil), f.since...)
}

type recordedRegistration struct {
	name       string
	generation int64
	till       int64
	added      []string
	removed    []string
}

type rebuildFakeStorage struct {
	mu            sync.Mutex
	pending       bool
	generation    int64
	cursor        int64
	failPublish   bool
	registrations []recordedRegistration
	updates       int
}

func (s *rebuildFakeStorage) SegmentRebuildPending(string) (int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.generation, s.pending
}

func (s *rebuildFakeStorage) RegisterSegmentRebuild(name string, generation, till int64, added, removed []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.registrations = append(s.registrations, recordedRegistration{name, generation, till, added, removed})
	return nil
}

func (s *rebuildFakeStorage) SegmentRebuildStaleKeys(string, int64) []string { return nil }

func (s *rebuildFakeStorage) ChangeNumber(string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cursor, nil
}

func (s *rebuildFakeStorage) SetChangeNumber(string, int64) error { return nil }

func (s *rebuildFakeStorage) Update(_ string, _ *set.ThreadUnsafeSet, _ *set.ThreadUnsafeSet, till int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updates++
	if s.failPublish {
		return errors.New("publication failed")
	}
	s.cursor = till
	s.pending = false
	return nil
}

func (*rebuildFakeStorage) Keys(string) *set.ThreadUnsafeSet { return set.NewSet() }
func (*rebuildFakeStorage) SegmentContainsKey(string, string) (bool, error) {
	return false, nil
}
func (*rebuildFakeStorage) SegmentKeysCount() int64 { return 0 }

func newTestUpdater(t *testing.T, fetcher service.SegmentFetcher, store *rebuildFakeStorage) segment.Updater {
	t.Helper()
	telemetry, err := inmemory.NewTelemetryStorage()
	require.NoError(t, err)
	return segment.NewSegmentUpdater(&mocks.SplitStorageMock{}, store, nil, fetcher, logging.NewLogger(nil), telemetry, &application.Dummy{})
}

type sleepRecorder struct {
	mu     sync.Mutex
	sleeps []time.Duration
}

func (r *sleepRecorder) sleep(d time.Duration) {
	r.mu.Lock()
	r.sleeps = append(r.sleeps, d)
	r.mu.Unlock()
}

func (r *sleepRecorder) recorded() []time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]time.Duration(nil), r.sleeps...)
}

func TestCursorAdvancingSegmentFetcherForcesFullRebuild(t *testing.T) {
	fullResponse := func(_ string, since int64, _ int) (*dtos.SegmentChangesDTO, error) {
		return &dtos.SegmentChangesDTO{Name: "seg", Since: since, Till: 1000, Added: []string{"b", "a"}, Removed: []string{"r"}}, nil
	}

	t.Run("pending marker forces -1 and registers the actual response", func(t *testing.T) {
		store := &rebuildFakeStorage{pending: true, generation: 7, cursor: 500}
		fetcher := &scriptedSegmentFetcher{fn: func(name string, since int64, call int) (*dtos.SegmentChangesDTO, error) {
			if call == 1 {
				return fullResponse(name, since, call)
			}
			return &dtos.SegmentChangesDTO{Name: name, Since: since, Till: since}, nil
		}}
		sleeps := &sleepRecorder{}
		updater := newTestUpdater(t, newCursorAdvancingSegmentFetcher(fetcher, store, sleeps.sleep), store)

		_, err := updater.SynchronizeSegment("seg", nil)
		require.NoError(t, err)
		assert.Equal(t, []int64{-1, 1000}, fetcher.sinces(), "the real fetcher gets -1 while pending and the committed cursor afterwards")
		require.Len(t, store.registrations, 1)
		assert.Equal(t, recordedRegistration{name: "seg", generation: 7, till: 1000, added: []string{"b", "a"}, removed: []string{"r"}}, store.registrations[0])
		assert.Empty(t, sleeps.recorded(), "no sleep on success")
	})

	t.Run("non pending requests retain their cursor", func(t *testing.T) {
		store := &rebuildFakeStorage{cursor: 42}
		fetcher := &scriptedSegmentFetcher{fn: func(name string, since int64, _ int) (*dtos.SegmentChangesDTO, error) {
			return &dtos.SegmentChangesDTO{Name: name, Since: since, Till: since}, nil
		}}
		updater := newTestUpdater(t, newCursorAdvancingSegmentFetcher(fetcher, store, (&sleepRecorder{}).sleep), store)

		_, err := updater.SynchronizeSegment("seg", nil)
		require.NoError(t, err)
		assert.Equal(t, []int64{42}, fetcher.sinces())
		assert.Empty(t, store.registrations)
	})

	t.Run("terminal fetch error propagates with marker and cursor retained and no sleep", func(t *testing.T) {
		store := &rebuildFakeStorage{pending: true, generation: 3, cursor: 500}
		upstreamErr := errors.New("upstream down")
		fetcher := &scriptedSegmentFetcher{fn: func(string, int64, int) (*dtos.SegmentChangesDTO, error) { return nil, upstreamErr }}
		sleeps := &sleepRecorder{}
		updater := newTestUpdater(t, newCursorAdvancingSegmentFetcher(fetcher, store, sleeps.sleep), store)

		_, err := updater.SynchronizeSegment("seg", nil)
		require.ErrorIs(t, err, upstreamErr)
		assert.Equal(t, []int64{-1}, fetcher.sinces(), "no tight refetch loop")
		assert.Empty(t, sleeps.recorded())
		assert.Empty(t, store.registrations)
		generation, pending := store.SegmentRebuildPending("seg")
		assert.True(t, pending)
		assert.Equal(t, int64(3), generation)
		assert.Equal(t, int64(500), store.cursor)
	})

	t.Run("persistent publication failure makes exactly three attempts with 100ms then 200ms", func(t *testing.T) {
		store := &rebuildFakeStorage{pending: true, generation: 9, cursor: 500, failPublish: true}
		fetcher := &scriptedSegmentFetcher{fn: fullResponse}
		sleeps := &sleepRecorder{}
		updater := newTestUpdater(t, newCursorAdvancingSegmentFetcher(fetcher, store, sleeps.sleep), store)

		_, err := updater.SynchronizeSegment("seg", nil)
		var exhausted *SegmentRebuildExhaustedError
		require.ErrorAs(t, err, &exhausted)
		assert.Equal(t, "seg", exhausted.Segment)
		assert.Equal(t, 3, exhausted.Attempts)
		assert.Equal(t, []int64{-1, -1, -1}, fetcher.sinces())
		assert.Equal(t, []time.Duration{100 * time.Millisecond, 200 * time.Millisecond}, sleeps.recorded())
		assert.Len(t, store.registrations, 3)
		_, pending := store.SegmentRebuildPending("seg")
		assert.True(t, pending, "marker retained")
		assert.Equal(t, int64(500), store.cursor, "floor retained")

		_, err = updater.SynchronizeSegment("seg", nil)
		require.ErrorAs(t, err, &exhausted)
		assert.Equal(t, []int64{-1, -1, -1, -1, -1, -1}, fetcher.sinces(), "the budget resets for the next invocation")
		assert.Equal(t, []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond}, sleeps.recorded())
	})

	t.Run("a different payload rebuild opened after reopen is bounded too", func(t *testing.T) {
		store := &rebuildFakeStorage{cursor: 1000}
		fetcher := &scriptedSegmentFetcher{fn: fullResponse}
		sleeps := &sleepRecorder{}
		updater := newTestUpdater(t, newCursorAdvancingSegmentFetcher(fetcher, store, sleeps.sleep), store)

		store.mu.Lock()
		store.pending, store.generation, store.failPublish = true, 11, true
		store.mu.Unlock()
		_, err := updater.SynchronizeSegment("seg", nil)
		var exhausted *SegmentRebuildExhaustedError
		require.ErrorAs(t, err, &exhausted)
		assert.Equal(t, []int64{-1, -1, -1}, fetcher.sinces())
		assert.Equal(t, []time.Duration{100 * time.Millisecond, 200 * time.Millisecond}, sleeps.recorded())
	})
}

type cachedEntriesFlusher struct {
	mu      sync.Mutex
	entries map[string]bool
	onEvict func(key string)
}

func (c *cachedEntriesFlusher) Evict(key string) {
	c.mu.Lock()
	delete(c.entries, key)
	hook := c.onEvict
	c.mu.Unlock()
	if hook != nil {
		hook(key)
	}
}
func (c *cachedEntriesFlusher) EvictAll()               {}
func (c *cachedEntriesFlusher) EvictBySurrogate(string) {}
func (c *cachedEntriesFlusher) has(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.entries[key]
}
func (c *cachedEntriesFlusher) setHook(h func(key string)) { c.mu.Lock(); c.onEvict = h; c.mu.Unlock() }

func newRealRebuildStorage(t *testing.T, upstream service.SegmentFetcher) (*storage.ProxySegmentStorageImpl, persistent.DBWrapper) {
	t.Helper()
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dbw.Discard()) })
	return storage.NewProxySegmentStorage(dbw, logging.NewLogger(nil), false, storage.WithSegmentUpstreamFallback(upstream)), dbw
}

func corruptSegmentRecord(t *testing.T, db persistent.DBWrapper, name string) {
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

type capabilityFake struct {
	mocks.SegmentStorageMock
}

type pendingOnlyFake struct{ capabilityFake }

func (*pendingOnlyFake) SegmentRebuildPending(string) (int64, bool) { return 0, false }

type registrarOnlyFake struct{ capabilityFake }

func (*registrarOnlyFake) RegisterSegmentRebuild(string, int64, int64, []string, []string) error {
	return nil
}

type noStaleFake struct{ capabilityFake }

func (*noStaleFake) SegmentRebuildPending(string) (int64, bool) { return 0, false }
func (*noStaleFake) RegisterSegmentRebuild(string, int64, int64, []string, []string) error {
	return nil
}

func TestCacheAwareSegmentSyncRebuildLifecycle(t *testing.T) {
	t.Run("constructor rejects storage without the rebuild capabilities", func(t *testing.T) {
		telemetry, err := inmemory.NewTelemetryStorage()
		require.NoError(t, err)
		fetcher := &scriptedSegmentFetcher{fn: func(string, int64, int) (*dtos.SegmentChangesDTO, error) { return nil, nil }}
		for name, build := range map[string]func() (*CacheAwareSegmentSynchronizer, error){
			"neither": func() (*CacheAwareSegmentSynchronizer, error) {
				return NewCacheAwareSegmentSync(&mocks.SplitStorageMock{}, &capabilityFake{}, nil, fetcher, logging.NewLogger(nil), telemetry, &cachedEntriesFlusher{}, &application.Dummy{})
			},
			"pending only": func() (*CacheAwareSegmentSynchronizer, error) {
				return NewCacheAwareSegmentSync(&mocks.SplitStorageMock{}, &pendingOnlyFake{}, nil, fetcher, logging.NewLogger(nil), telemetry, &cachedEntriesFlusher{}, &application.Dummy{})
			},
			"register only": func() (*CacheAwareSegmentSynchronizer, error) {
				return NewCacheAwareSegmentSync(&mocks.SplitStorageMock{}, &registrarOnlyFake{}, nil, fetcher, logging.NewLogger(nil), telemetry, &cachedEntriesFlusher{}, &application.Dummy{})
			},
			"no stale view": func() (*CacheAwareSegmentSynchronizer, error) {
				return NewCacheAwareSegmentSync(&mocks.SplitStorageMock{}, &noStaleFake{}, nil, fetcher, logging.NewLogger(nil), telemetry, &cachedEntriesFlusher{}, &application.Dummy{})
			},
		} {
			t.Run(name, func(t *testing.T) {
				synchronizer, err := build()
				require.Error(t, err)
				assert.Nil(t, synchronizer)
			})
		}
	})

	t.Run("real storage rebuild from -1 publishes then evicts stale keys", func(t *testing.T) {
		upstream := &scriptedSegmentFetcher{fn: func(name string, since int64, _ int) (*dtos.SegmentChangesDTO, error) {
			return &dtos.SegmentChangesDTO{Name: name, Since: since, Till: 5000, Added: []string{"fallback"}}, nil
		}}
		real, dbw := newRealRebuildStorage(t, upstream)
		require.NoError(t, real.Update("seg", set.NewSet("old", "keep"), set.NewSet(), 100))
		corruptSegmentRecord(t, dbw, "seg")
		_, err := real.ChangesSince("seg", 100)
		require.NoError(t, err, "discovery routes the unreadable record through the marker lifecycle and upstream fallback")
		generation, pending := real.SegmentRebuildPending("seg")
		require.True(t, pending)
		assert.Greater(t, generation, int64(0), "the query returns the marker's actual generation")

		flusher := &cachedEntriesFlusher{entries: map[string]bool{}}
		for _, key := range []string{"old", "bystander"} {
			for _, entry := range MakeMySegmentsEntries(key) {
				flusher.entries[entry] = true
			}
		}
		var evictedWhilePending bool
		flusher.setHook(func(string) {
			if _, stillPending := real.SegmentRebuildPending("seg"); stillPending {
				evictedWhilePending = true
			}
		})
		commons := &scriptedSegmentFetcher{fn: func(name string, since int64, call int) (*dtos.SegmentChangesDTO, error) {
			if call == 1 {
				_, stillPending := real.SegmentRebuildPending("seg")
				assert.True(t, stillPending, "marker stays pending during the fetch")
				assert.True(t, flusher.has(MakeMySegmentsEntries("old")[0]), "nothing is evicted before publication")
				return &dtos.SegmentChangesDTO{Name: name, Since: since, Till: 200, Added: []string{"keep", "new"}}, nil
			}
			return &dtos.SegmentChangesDTO{Name: name, Since: since, Till: since}, nil
		}}
		telemetry, err := inmemory.NewTelemetryStorage()
		require.NoError(t, err)
		synchronizer, err := NewCacheAwareSegmentSync(&mocks.SplitStorageMock{}, real, nil, commons, logging.NewLogger(nil), telemetry, flusher, &application.Dummy{})
		require.NoError(t, err)

		_, err = synchronizer.SynchronizeSegment("seg", nil)
		require.NoError(t, err)
		assert.Equal(t, []int64{-1, 200}, commons.sinces(), "the real constructor issues the from -1 rebuild fetch")
		_, pending = real.SegmentRebuildPending("seg")
		assert.False(t, pending, "marker cleared after publication")
		assert.False(t, evictedWhilePending)
		cn, _ := real.ChangeNumber("seg")
		assert.Equal(t, int64(200), cn)
		for _, entry := range MakeMySegmentsEntries("old") {
			assert.False(t, flusher.has(entry), "stale key entry %s is evicted after publication", entry)
		}
		for _, entry := range MakeMySegmentsEntries("bystander") {
			assert.True(t, flusher.has(entry), "unrelated entry %s is untouched", entry)
		}
		memberships, _ := real.SegmentsFor("old")
		assert.Empty(t, memberships)
		before := len(upstream.sinces())
		_, err = real.ChangesSince("seg", 150)
		require.NoError(t, err)
		assert.Len(t, upstream.sinces(), before+1, "the rebuilt floor is retained")
	})
}

func TestSegmentRebuildFetcherConcurrentRequests(t *testing.T) {
	const readers = 6
	baseline := runtime.NumGoroutine()

	entered := make(chan struct{}, readers)
	release := make(chan struct{})
	upstream := &scriptedSegmentFetcher{fn: func(name string, since int64, _ int) (*dtos.SegmentChangesDTO, error) {
		entered <- struct{}{}
		select {
		case <-release:
		case <-time.After(10 * time.Second):
			return nil, errors.New("deadline waiting for concurrent readers")
		}
		return &dtos.SegmentChangesDTO{Name: name, Since: since, Till: 5000}, nil
	}}
	real, dbw := newRealRebuildStorage(t, upstream)
	require.NoError(t, real.Update("seg", set.NewSet("old"), set.NewSet(), 100))
	corruptSegmentRecord(t, dbw, "seg")

	var wg sync.WaitGroup
	errs := make(chan error, readers)
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := real.ChangesSince("seg", int64(i))
			errs <- err
		}()
	}
	for i := 0; i < readers; i++ {
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("readers did not reach the upstream fetch concurrently, a lock is held across the fetch")
		}
	}
	generation, pending := real.SegmentRebuildPending("seg")
	require.True(t, pending)
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	afterGeneration, pending := real.SegmentRebuildPending("seg")
	require.True(t, pending)
	assert.Equal(t, generation, afterGeneration, "concurrent discovery converges on one marker generation")

	commons := &scriptedSegmentFetcher{fn: func(name string, since int64, _ int) (*dtos.SegmentChangesDTO, error) {
		if since == -1 {
			return &dtos.SegmentChangesDTO{Name: name, Since: since, Till: 300, Added: []string{"a"}}, nil
		}
		return &dtos.SegmentChangesDTO{Name: name, Since: since, Till: since}, nil
	}}
	telemetry, err := inmemory.NewTelemetryStorage()
	require.NoError(t, err)
	synchronizer, err := NewCacheAwareSegmentSync(&mocks.SplitStorageMock{}, real, nil, commons, logging.NewLogger(nil), telemetry, &cachedEntriesFlusher{entries: map[string]bool{}}, &application.Dummy{})
	require.NoError(t, err)

	done := make(chan error, 2*readers)
	for i := 0; i < readers; i++ {
		go func() { _, err := synchronizer.SynchronizeSegment("seg", nil); done <- err }()
		go func() { _, err := real.ChangesSince("seg", 10); done <- err }()
	}
	for i := 0; i < 2*readers; i++ {
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(20 * time.Second):
			t.Fatalf("deadline: %d of %d concurrent calls finished", i, 2*readers)
		}
	}
	_, pending = real.SegmentRebuildPending("seg")
	assert.False(t, pending, "the marker clears after one authenticated publication")
	cn, _ := real.ChangeNumber("seg")
	assert.Equal(t, int64(300), cn)

	assert.Eventually(t, func() bool { return runtime.NumGoroutine() <= baseline+2 }, 5*time.Second, 20*time.Millisecond, "no leaked goroutine")
}
