package storage

import (
	"sync"
	"testing"
	"time"

	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/observability"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/optimized"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type blockingMembershipCache struct {
	optimized.MySegmentsCache
	started sync.Once
	paused  chan struct{}
	release chan struct{}
}

func (c *blockingMembershipCache) Update(name string, toAdd, toRemove *set.ThreadUnsafeSet) error {
	if toAdd.Has("older") {
		c.started.Do(func() { close(c.paused) })
		<-c.release
	}
	return c.MySegmentsCache.Update(name, toAdd, toRemove)
}

type orderedSegmentWriter struct {
	mutex sync.Mutex
	cns   []int64
}

func (w *orderedSegmentWriter) PutSegment(_ string, _, _ []string, cn int64) {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	w.cns = append(w.cns, cn)
}

func (w *orderedSegmentWriter) changeNumbers() []int64 {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	return append([]int64(nil), w.cns...)
}

func TestSegmentUpdateSerializesOlderOverlapAcrossAllState(t *testing.T) {
	logger := logging.NewLogger(nil)
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dbw.Discard() })
	ss := &ProxySegmentStorageImpl{
		logger:         logger,
		db:             persistent.NewSegmentChangesCollection(dbw, logger),
		mysegments:     optimized.NewMySegmentsCache(),
		nameCountCache: observability.NewActiveSegmentTracker(10),
	}
	require.NoError(t, ss.Update("seg", set.NewSet("initial"), set.NewSet(), 1))

	cache := &blockingMembershipCache{
		MySegmentsCache: ss.mysegments,
		paused:          make(chan struct{}),
		release:         make(chan struct{}),
	}
	ss.mysegments = cache
	writer := &orderedSegmentWriter{}
	ss.WithRedisWriter(writer)

	olderErr := make(chan error, 1)
	go func() {
		olderErr <- ss.Update("seg", set.NewSet("older"), set.NewSet(), 10)
	}()
	select {
	case <-cache.paused:
	case <-time.After(5 * time.Second):
		t.Fatal("older update did not reach the blocking membership cache")
	}

	newerErr := make(chan error, 1)
	newerStarted := make(chan struct{})
	go func() {
		close(newerStarted)
		newerErr <- ss.Update("seg", set.NewSet("newer"), set.NewSet("initial", "older"), 20)
	}()
	select {
	case <-newerStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("newer update did not start")
	}
	if ss.writeMtx.TryLock() {
		ss.writeMtx.Unlock()
		t.Fatal("older update released the write lock while blocked in the membership cache")
	}
	select {
	case err := <-newerErr:
		t.Fatalf("newer update finished before the older update was released: %v", err)
	default:
	}
	close(cache.release)
	require.NoError(t, <-olderErr)
	require.NoError(t, <-newerErr)

	cn, err := ss.ChangeNumber("seg")
	require.NoError(t, err)
	assert.Equal(t, int64(20), cn)
	changes, err := ss.ChangesSince("seg", -1)
	require.NoError(t, err)
	assert.Equal(t, []string{"newer"}, changes.Added, "Bolt must retain the newer active membership")
	assert.Equal(t, int64(20), changes.Till)

	olderSegments, err := ss.SegmentsFor("older")
	require.NoError(t, err)
	assert.Empty(t, olderSegments, "the paused older update must not restore stale membership")
	newerSegments, err := ss.SegmentsFor("newer")
	require.NoError(t, err)
	assert.Equal(t, []string{"seg"}, newerSegments)
	initialSegments, err := ss.SegmentsFor("initial")
	require.NoError(t, err)
	assert.Empty(t, initialSegments)
	assert.Equal(t, 1, ss.NamesAndCount()["seg"], "the active count must match the newer state")
	assert.Equal(t, []int64{10, 20}, writer.changeNumbers(), "Redis enqueue order must finish with the newer update")
}
