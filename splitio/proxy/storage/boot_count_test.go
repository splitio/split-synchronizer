package storage

import (
	"errors"
	"net/http"
	"strconv"
	"testing"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/flagsets"
	"github.com/splitio/go-split-commons/v10/healthcheck/application"
	"github.com/splitio/go-split-commons/v10/service"
	"github.com/splitio/go-split-commons/v10/synchronizer/worker/segment"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestSnapshotRestoreCountsEmptyAndTombstoneRecords(t *testing.T) {
	logger := logging.NewLogger(nil)
	emptyDB, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = emptyDB.Discard() })
	splits := NewProxySplitStorage(emptyDB, logger, flagsets.NewFlagSetFilter(nil), true)
	rbs := NewProxyRuleBasedSegmentsStorage(emptyDB, logger, true)
	segments := NewProxySegmentStorage(emptyDB, logger, true)
	assert.Zero(t, splits.RestoreCount(), "an absent flag bucket is known empty")
	assert.Zero(t, rbs.RestoreCount(), "an absent rule-based segment bucket is known empty")
	count, skipped := segments.RestoreStats()
	assert.Zero(t, count)
	assert.Zero(t, skipped)

	db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	persistent.NewSplitChangesCollection(db, logger).Update(
		[]dtos.SplitDTO{{Name: "active", Status: "ACTIVE", ChangeNumber: 1}},
		[]dtos.SplitDTO{{Name: "archived", Status: "ARCHIVED", ChangeNumber: 1}}, 1)
	persistent.NewRBChangesCollection(db, logger).Update(
		[]dtos.RuleBasedSegmentDTO{{Name: "active-rbs", Status: "ACTIVE", ChangeNumber: 1}}, nil, 1)
	collection := persistent.NewSegmentChangesCollection(db, logger)
	require.NoError(t, collection.Restore(persistent.SegmentChangesItem{
		Name: "members", Keys: map[string]persistent.SegmentKey{"key": {Name: "key", ChangeNumber: 1}},
	}))
	require.NoError(t, collection.Restore(persistent.SegmentChangesItem{Name: "empty", Keys: map[string]persistent.SegmentKey{}}))
	require.NoError(t, collection.Restore(persistent.SegmentChangesItem{
		Name: "tombstones", Keys: map[string]persistent.SegmentKey{"old": {Name: "old", Removed: true, ChangeNumber: 1}},
	}))
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("SEGMENT_CHANGES_COLLECTION")).Put([]byte("corrupt"), []byte("not gob"))
	}))

	splits = NewProxySplitStorage(db, logger, flagsets.NewFlagSetFilter(nil), true)
	rbs = NewProxyRuleBasedSegmentsStorage(db, logger, true)
	segments = NewProxySegmentStorage(db, logger, true)
	assert.Equal(t, 1, splits.RestoreCount(), "only active loaded flags count")
	assert.Equal(t, 1, rbs.RestoreCount())
	count, skipped = segments.RestoreStats()
	assert.Equal(t, 3, count, "empty and tombstone-only records are successful restores")
	assert.Equal(t, 1, skipped, "an undecodable record is a skip, not a failed collection read")
}

func TestSnapshotRestoreReadFailuresAreUnknown(t *testing.T) {
	logger := logging.NewLogger(nil)
	db := failingReadDB{}
	splits := NewProxySplitStorage(db, logger, flagsets.NewFlagSetFilter(nil), true)
	rbs := NewProxyRuleBasedSegmentsStorage(db, logger, true)
	segments := NewProxySegmentStorage(db, logger, true)
	assert.Equal(t, -1, splits.RestoreCount())
	assert.Equal(t, -1, rbs.RestoreCount())
	count, skipped := segments.RestoreStats()
	assert.Equal(t, -1, count)
	assert.Equal(t, -1, skipped)
}

type failingReadDB struct{}

func (failingReadDB) Update(func(*bolt.Tx) error) error { return nil }
func (failingReadDB) View(func(*bolt.Tx) error) error   { return errors.New("injected read failure") }
func (failingReadDB) Lock()                             {}
func (failingReadDB) Unlock()                           {}
func (failingReadDB) GetRawSnapshot() ([]byte, error)   { return nil, nil }

var _ persistent.DBWrapper = failingReadDB{}

// A keyless record has no persisted change number. The commons updater drops an empty delta unless since is -1, so
// resuming a preloaded empty segment from 0 would request the same page forever.
func TestSnapshotRestoredEmptySegmentSyncAdvances(t *testing.T) {
	logger := logging.NewLogger(nil)
	db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	seeded := NewProxySegmentStorage(db, logger, false)
	require.NoError(t, seeded.Update("empty", set.NewSet(), set.NewSet(), 500))
	require.NoError(t, seeded.Update("members", set.NewSet("key"), set.NewSet(), 500))
	require.NoError(t, seeded.Update("tombstones", set.NewSet(), set.NewSet("old"), 500))

	segments := NewProxySegmentStorage(db, logger, true)
	synced := segments.SyncStorage()
	for name, want := range map[string][2]int64{"empty": {0, -1}, "members": {500, 500}, "tombstones": {500, 500}, "unknown": {-1, -1}} {
		stored, err := segments.ChangeNumber(name)
		require.NoError(t, err)
		assert.Equal(t, want[0], stored, name)
		cn, err := synced.ChangeNumber(name)
		require.NoError(t, err)
		assert.Equal(t, want[1], cn, name)
	}
	count, skipped := segments.RestoreStats()
	assert.Equal(t, 3, count)
	assert.Zero(t, skipped)

	fetcher := &emptySegmentFetcher{till: 1000}
	updater := segment.NewSegmentUpdater(nil, synced, nil, fetcher, logger,
		NewProxyTelemetryFacade(), &application.Dummy{})
	result, err := updater.SynchronizeSegment("empty", nil)
	require.NoError(t, err)
	assert.Equal(t, []int64{-1, 1000}, fetcher.sinces)
	assert.Equal(t, int64(1000), result.NewChangeNumber)
	for _, store := range []interface{ ChangeNumber(string) (int64, error) }{synced, segments} {
		cn, err := store.ChangeNumber("empty")
		require.NoError(t, err)
		assert.Equal(t, int64(1000), cn)
	}
	changes, err := segments.ChangesSince("empty", -1)
	require.NoError(t, err)
	assert.Empty(t, changes.Added)
	assert.Empty(t, changes.Removed)
}

// emptySegmentFetcher answers like the backend for a segment with no members. It fails after a few requests so that a
// cursor that never advances ends the test instead of looping.
type emptySegmentFetcher struct {
	till   int64
	sinces []int64
}

func (f *emptySegmentFetcher) Fetch(name string, options *service.SegmentRequestParams) (*dtos.SegmentChangesDTO, error) {
	request, err := http.NewRequest(http.MethodGet, "http://localhost", nil)
	if err != nil {
		return nil, err
	}
	if err := options.Apply(request); err != nil {
		return nil, err
	}
	since, err := strconv.ParseInt(request.URL.Query().Get("since"), 10, 64)
	if err != nil {
		return nil, err
	}
	f.sinces = append(f.sinces, since)
	if len(f.sinces) > 5 {
		return nil, errors.New("segment cursor does not advance")
	}
	return &dtos.SegmentChangesDTO{Name: name, Since: since, Till: max(since, f.till), Added: []string{}, Removed: []string{}}, nil
}
