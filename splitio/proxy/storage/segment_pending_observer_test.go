package storage

import (
	"sync"
	"testing"

	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordingPendingObserver struct {
	mu    sync.Mutex
	calls [][]string
}

func (r *recordingPendingObserver) SetPendingSegmentRebuilds(names []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, append([]string(nil), names...))
}

func (r *recordingPendingObserver) snapshot() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([][]string, len(r.calls))
	for i, call := range r.calls {
		out[i] = append([]string(nil), call...)
	}
	return out
}

func newPendingObserverDB(t *testing.T) persistent.DBWrapper {
	t.Helper()
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dbw.Discard()) })
	return dbw
}

func TestSegmentStorageReportsPendingRebuildsToObserver(t *testing.T) {
	logger := logging.NewLogger(nil)

	t.Run("construction over an existing marker reports it", func(t *testing.T) {
		dbw := newPendingObserverDB(t)
		_, err := persistent.NewSegmentChangesCollection(dbw, logger).EnsureSegmentRebuild("segP")
		require.NoError(t, err)

		rec := &recordingPendingObserver{}
		NewProxySegmentStorage(dbw, logger, false, WithSegmentPendingStatusObserver(rec))

		assert.Equal(t, [][]string{{"segP"}}, rec.snapshot())
	})

	t.Run("construction over a clean db reports an empty set", func(t *testing.T) {
		dbw := newPendingObserverDB(t)

		rec := &recordingPendingObserver{}
		NewProxySegmentStorage(dbw, logger, false, WithSegmentPendingStatusObserver(rec))

		calls := rec.snapshot()
		require.Len(t, calls, 1)
		assert.Empty(t, calls[0])
	})

	t.Run("rebuild markers opened later update and clear the observer", func(t *testing.T) {
		dbw := newPendingObserverDB(t)
		_, err := persistent.NewSegmentChangesCollection(dbw, logger).EnsureSegmentRebuild("segP")
		require.NoError(t, err)

		rec := &recordingPendingObserver{}
		s := NewProxySegmentStorage(dbw, logger, false, WithSegmentPendingStatusObserver(rec))
		require.NoError(t, s.Update("segQ", set.NewSet("old"), set.NewSet(), 100))
		corruptStoredSegment(t, dbw, "segQ")
		err = s.Update("segQ", set.NewSet("ignored"), set.NewSet(), 200)
		require.Error(t, err)
		assert.ErrorIs(t, err, persistent.ErrSegmentUnreadable)

		assert.Equal(t, []string{"segP", "segQ"}, rec.snapshot()[len(rec.snapshot())-1])
		marker := persistent.NewSegmentChangesCollection(dbw, logger).SegmentRebuildState("segQ").Marker

		added := []string{"new", "keep"}
		require.NoError(t, s.RegisterSegmentRebuild("segQ", marker.Generation, 200, added, nil))
		require.NoError(t, s.Update("segQ", set.NewSet("new", "keep"), set.NewSet(), 200))

		assert.Equal(t, []string{"segP"}, rec.snapshot()[len(rec.snapshot())-1])
	})

	t.Run("storage without an observer does not panic on the same flow", func(t *testing.T) {
		dbw := newPendingObserverDB(t)
		_, err := persistent.NewSegmentChangesCollection(dbw, logger).EnsureSegmentRebuild("segP")
		require.NoError(t, err)

		s := NewProxySegmentStorage(dbw, logger, false)
		require.NoError(t, s.Update("segQ", set.NewSet("old"), set.NewSet(), 100))
		corruptStoredSegment(t, dbw, "segQ")
		assert.ErrorIs(t, s.Update("segQ", set.NewSet("ignored"), set.NewSet(), 200), persistent.ErrSegmentUnreadable)

		marker := persistent.NewSegmentChangesCollection(dbw, logger).SegmentRebuildState("segQ").Marker
		require.NoError(t, s.RegisterSegmentRebuild("segQ", marker.Generation, 200, []string{"new", "keep"}, nil))
		require.NoError(t, s.Update("segQ", set.NewSet("new", "keep"), set.NewSet(), 200))
	})
}
