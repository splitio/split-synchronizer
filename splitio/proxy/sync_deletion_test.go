package proxy

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/flagsets"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	proxystorage "github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	bolt "go.etcd.io/bbolt"
)

type syncDeletionFixture struct {
	path      string
	base      *persistent.BoltDBWrapper
	currentDB *persistent.BoltDBWrapper
	db        *failingLargeSegmentDB
	logger    logging.LoggerInterface
	splits    *proxystorage.ProxySplitStorageImpl
	segments  *persistent.SegmentChangesCollectionImpl
	large     *persistent.LargeSegmentsStorage
}

func openSyncDeletionFixture(t *testing.T) *syncDeletionFixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "generation.db")
	base, err := persistent.NewBoltWrapper(path, &bolt.Options{})
	if err != nil {
		t.Fatal(err)
	}
	fixture := &syncDeletionFixture{path: path, base: base, currentDB: base}
	t.Cleanup(func() { _ = fixture.currentDB.Discard() })
	fixture.db = &failingLargeSegmentDB{DBWrapper: base, err: errors.New("injected sync failure")}
	fixture.logger = logging.NewLogger(nil)
	fixture.splits = proxystorage.NewProxySplitStorage(fixture.db, fixture.logger, flagsets.NewFlagSetFilter(nil), true)
	fixture.segments = persistent.NewSegmentChangesCollection(fixture.db, fixture.logger)
	fixture.large, err = persistent.NewLargeSegmentsStorage(fixture.db)
	if err != nil {
		t.Fatal(err)
	}
	return fixture
}

func seedSyncDeletionFlagHistory(splits *proxystorage.ProxySplitStorageImpl) dtos.SplitDTO {
	flag := dtos.SplitDTO{Name: "flag", Status: "ACTIVE", ChangeNumber: 10, TrafficTypeName: "user", Sets: []string{"set-a"}}
	splits.Update([]dtos.SplitDTO{flag}, nil, 10)
	flag.ChangeNumber = 11
	flag.Sets = nil
	splits.Update([]dtos.SplitDTO{flag}, nil, 11)
	return flag
}

func seedSyncDeletionRegularHistory(t *testing.T, segments *persistent.SegmentChangesCollectionImpl) {
	t.Helper()
	if err := segments.Update("regular", set.NewSet("key-a", "key-b"), set.NewSet(), 10); err != nil {
		t.Fatal(err)
	}
	if err := segments.Update("regular", set.NewSet(), set.NewSet("key-a"), 11); err != nil {
		t.Fatal(err)
	}
	if err := segments.Update("regular", set.NewSet(), set.NewSet(), 12); err != nil {
		t.Fatal(err)
	}
}

func seedSyncDeletionLargeHistory(t *testing.T, large *persistent.LargeSegmentsStorage) {
	t.Helper()
	largeEntity := cellLargeSegmentEntityForTest(t, "large", 10, true, "key-a", "key-b")
	if err := large.Commit(largeEntity); err != nil {
		t.Fatal(err)
	}
	largeEntity = cellLargeSegmentEntityForTest(t, "large", 11, true, "key-b")
	if err := large.Commit(largeEntity); err != nil {
		t.Fatal(err)
	}
	if err := large.AdvanceCursor("large", 12); err != nil {
		t.Fatal(err)
	}
}

func TestCellSyncDeletionAndHistoryRemainGenerationComplete(t *testing.T) {
	t.Run("flag_replay", func(t *testing.T) {
		fixture := openSyncDeletionFixture(t)
		splits := fixture.splits
		flag := seedSyncDeletionFlagHistory(splits)
		exit, err := splits.ChangesSince(10, []string{"set-a"})
		if err != nil || len(exit.Splits) != 1 || exit.Splits[0].ChangeNumber != 11 {
			t.Fatalf("flag-set exit was not replayable: %+v, %v", exit, err)
		}
		flag.ChangeNumber = 12
		flag.Status = "ARCHIVED"
		splits.Update(nil, []dtos.SplitDTO{flag}, 12)
		deleted, err := splits.ChangesSince(11, []string{"set-a"})
		if err != nil || len(deleted.Splits) != 1 || deleted.Splits[0].Status != "ARCHIVED" {
			t.Fatalf("flag deletion was not retained: %+v, %v", deleted, err)
		}
		flag.ChangeNumber = 13
		flag.Status = "ACTIVE"
		flag.Sets = []string{"set-a"}
		splits.Update([]dtos.SplitDTO{flag}, nil, 13)
		reentered, err := splits.ChangesSince(12, []string{"set-a"})
		if err != nil || len(reentered.Splits) != 1 || reentered.Splits[0].Status != "ACTIVE" || reentered.Till != 13 {
			t.Fatalf("flag-set re-entry was not complete: %+v, %v", reentered, err)
		}
	})

	t.Run("regular_and_capped_segments", func(t *testing.T) {
		fixture := openSyncDeletionFixture(t)
		db := fixture.db
		logger := fixture.logger
		segments := fixture.segments
		seedSyncDeletionRegularHistory(t, segments)
		regular, err := segments.Fetch("regular")
		if err != nil || regular.ChangeNumber != 12 || !regular.Keys["key-a"].Removed || regular.Keys["key-a"].ChangeNumber != 11 {
			t.Fatalf("regular deletion tombstone or cursor is incomplete: %+v, %v", regular, err)
		}
		restoreCap := int64(15)
		if err := segments.Restore(persistent.SegmentChangesItem{
			Name: "capped", ChangeNumber: 15, ServedTillCap: &restoreCap, HasServedTillCap: true,
			Keys: map[string]persistent.SegmentKey{"key-newer": {Name: "key-newer", ChangeNumber: 20}},
		}); err != nil {
			t.Fatal(err)
		}
		if _, ok := segments.NoChange("capped", 15, 10); ok {
			t.Fatal("no-change suppressed a newer key under cursor-equals-cap restore metadata")
		}
		legacySegments := proxystorage.NewProxySegmentStorage(db, logger, true)
		legacy, err := legacySegments.ChangesSince("capped", 15)
		if err != nil || legacy.Till != 15 || !reflect.DeepEqual(legacy.Added, []string{"key-newer"}) || len(legacy.Removed) != 0 {
			t.Fatalf("legacy capped response did not preserve the required newer key: %+v, %v", legacy, err)
		}

		db.fail.Store(true)
		if err := segments.Update("regular", set.NewSet("key-c"), set.NewSet(), 13); err == nil {
			t.Fatal("regular persistence failure was acknowledged")
		}
		db.fail.Store(false)
		if got := segments.ChangeNumber("regular"); got != 12 {
			t.Fatalf("failed regular update advanced cursor to %d", got)
		}
	})

	t.Run("large_segment_rollback", func(t *testing.T) {
		fixture := openSyncDeletionFixture(t)
		db := fixture.db
		large := fixture.large
		seedSyncDeletionLargeHistory(t, large)
		stale := cellLargeSegmentEntityForTest(t, "large", 10, true, "key-a")
		if err := large.Commit(stale); !errors.Is(err, persistent.ErrLargeSegmentStaleCursor) {
			t.Fatalf("stale large update error = %v", err)
		}

		db.fail.Store(true)
		candidate := cellLargeSegmentEntityForTest(t, "large", 13, true, "key-c")
		if err := large.Commit(candidate); err == nil {
			t.Fatal("large persistence failure was acknowledged")
		}
		db.fail.Store(false)
		if got := large.ChangeNumber("large"); got != 12 {
			t.Fatalf("failed large update advanced cursor to %d", got)
		}
		largeAfterRollback, err := large.Fetch("large")
		if err != nil || !reflect.DeepEqual(largeAfterRollback.Keys(), []string{"key-b"}) {
			t.Fatalf("large rollback changed membership: %+v, %v", largeAfterRollback, err)
		}
	})

	t.Run("restart_recovers_complete_generation", func(t *testing.T) {
		fixture := openSyncDeletionFixture(t)
		flag := seedSyncDeletionFlagHistory(fixture.splits)
		flag.ChangeNumber = 12
		flag.Status = "ARCHIVED"
		fixture.splits.Update(nil, []dtos.SplitDTO{flag}, 12)
		flag.ChangeNumber = 13
		flag.Status = "ACTIVE"
		flag.Sets = []string{"set-a"}
		fixture.splits.Update([]dtos.SplitDTO{flag}, nil, 13)
		seedSyncDeletionRegularHistory(t, fixture.segments)
		seedSyncDeletionLargeHistory(t, fixture.large)

		// Complete manifest/cursor recovery remains an integration handoff. This test derives each available
		// floor/cursor from the real read paths below.
		if err := fixture.base.Discard(); err != nil {
			t.Fatal(err)
		}
		reopenedBase, err := persistent.NewBoltWrapper(fixture.path, &bolt.Options{})
		if err != nil {
			t.Fatal(err)
		}
		fixture.currentDB = reopenedBase
		reopenedDB := &failingLargeSegmentDB{DBWrapper: reopenedBase}
		reopenedSplits := proxystorage.NewProxySplitStorage(reopenedDB, fixture.logger, flagsets.NewFlagSetFilter(nil), true)
		reopenedSegments := persistent.NewSegmentChangesCollection(reopenedDB, fixture.logger)
		reopenedLarge, err := persistent.NewLargeSegmentsStorage(reopenedDB)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := reopenedSplits.ChangesSince(12, []string{"set-a"}); !errors.Is(err, proxystorage.ErrSinceParamTooOld) {
			t.Fatalf("restart accepted cursor immediately below exact history floor 13: %v", err)
		}
		unchanged, err := reopenedSplits.ChangesSince(13, []string{"set-a"})
		if err != nil || unchanged.Till != 13 || len(unchanged.Splits) != 0 {
			t.Fatalf("restart cursor is incomplete: %+v, %v", unchanged, err)
		}
		replayed, err := reopenedSplits.ChangesSince(-1, []string{"set-a"})
		if err != nil || len(replayed.Splits) != 1 || replayed.Splits[0].ChangeNumber != 13 || replayed.Till != 13 {
			t.Fatalf("restart did not restore the complete current generation: %+v, %v", replayed, err)
		}
		regularAfterRestart, err := reopenedSegments.Fetch("regular")
		if err != nil || regularAfterRestart.ChangeNumber != 12 || !regularAfterRestart.Keys["key-a"].Removed {
			t.Fatalf("restart lost regular tombstone: %+v, %v", regularAfterRestart, err)
		}
		largeAfterRestart, err := reopenedLarge.Fetch("large")
		if err != nil || reopenedLarge.ChangeNumber("large") != 12 || !reflect.DeepEqual(largeAfterRestart.Keys(), []string{"key-b"}) {
			t.Fatalf("restart lost large entity/cursor pair: %+v, cursor %d, %v", largeAfterRestart, reopenedLarge.ChangeNumber("large"), err)
		}
	})
}
