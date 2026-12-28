package storage

import (
	"path/filepath"
	"testing"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/flagsets"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestHistoryTombstoneAndRollbackReplay(t *testing.T) {
	logger := logging.NewLogger(nil)

	t.Run("flag floors, flag-set exit and re-entry, tombstone and rollback", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "flags.db")
		db, err := persistent.NewBoltWrapper(path, nil)
		require.NoError(t, err)
		flags := NewProxySplitStorage(db, logger, flagsets.NewFlagSetFilter(nil), false)
		flag := func(name string, cn int64, status string, sets []string) dtos.SplitDTO {
			return dtos.SplitDTO{Name: name, ChangeNumber: cn, Status: status, TrafficTypeName: "user", Sets: sets}
		}
		moving := flag("moving", 10, "ACTIVE", []string{"set-a"})
		stable := flag("stable", 10, "ACTIVE", []string{"set-a"})
		require.NoError(t, flags.UpdateCandidate([]dtos.SplitDTO{moving, stable}, nil, 10))
		floor := flags.OldestKnownCN()
		require.Equal(t, int64(10), floor)

		_, err = flags.ChangesSince(floor-1, []string{"set-a"})
		require.ErrorIs(t, err, ErrSinceParamTooOld, "an unsupported floor must request a reset")
		atFloor, err := flags.ChangesSince(floor, []string{"set-a"})
		require.NoError(t, err)
		assert.Empty(t, atFloor.Splits)
		assert.Equal(t, floor, atFloor.Till)

		moving = flag("moving", 11, "ACTIVE", nil)
		require.NoError(t, flags.UpdateCandidate([]dtos.SplitDTO{moving}, nil, 11))
		exit, err := flags.ChangesSince(10, []string{"set-a"})
		require.NoError(t, err)
		require.Len(t, exit.Splits, 1)
		assert.Equal(t, "moving", exit.Splits[0].Name)
		assert.Empty(t, exit.Splits[0].Sets, "the filtered consumer must observe the flag-set exit")

		moving = flag("moving", 12, "ACTIVE", []string{"set-a"})
		require.NoError(t, flags.UpdateCandidate([]dtos.SplitDTO{moving}, nil, 12))
		reentry, err := flags.ChangesSince(11, []string{"set-a"})
		require.NoError(t, err)
		require.Len(t, reentry.Splits, 1)
		assert.Equal(t, []string{"set-a"}, reentry.Splits[0].Sets)

		moving = flag("moving", 13, "ARCHIVED", []string{"set-a"})
		require.NoError(t, flags.UpdateCandidate(nil, []dtos.SplitDTO{moving}, 13))
		tombstone, err := flags.ChangesSince(12, []string{"set-a"})
		require.NoError(t, err)
		require.Len(t, tombstone.Splits, 1)
		assert.Equal(t, "ARCHIVED", tombstone.Splits[0].Status)
		assert.Equal(t, int64(13), tombstone.Splits[0].ChangeNumber)

		stale := flag("moving", 12, "ACTIVE", []string{"set-a"})
		require.NoError(t, flags.UpdateCandidate([]dtos.SplitDTO{stale}, nil, 12))
		afterFloor, err := flags.ChangesSince(floor+1, []string{"set-a"})
		require.NoError(t, err)
		require.Len(t, afterFloor.Splits, 1)
		assert.Equal(t, "ARCHIVED", afterFloor.Splits[0].Status, "a rollback must not resurrect the flag")
		assert.Equal(t, int64(13), afterFloor.Splits[0].ChangeNumber)
		require.NoError(t, db.Discard())

		db, err = persistent.NewBoltWrapper(path, nil)
		require.NoError(t, err)
		flags = NewProxySplitStorage(db, logger, flagsets.NewFlagSetFilter(nil), true)
		snapshot, err := flags.ChangesSince(-1, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"stable"}, splitNames(snapshot.Splits))
		assert.Equal(t, int64(13), snapshot.Till)
		filteredSnapshot, err := flags.ChangesSince(-1, []string{"set-a"})
		require.NoError(t, err)
		assert.Equal(t, []string{"stable"}, splitNames(filteredSnapshot.Splits), "a reset must converge to durable state, not indefinite empty success")
		_, err = flags.ChangesSince(12, []string{"set-a"})
		require.ErrorIs(t, err, ErrSinceParamTooOld, "truncated post-reopen history must request a reset")
		atRestoredFloor, err := flags.ChangesSince(13, []string{"set-a"})
		require.NoError(t, err)
		assert.Empty(t, atRestoredFloor.Splits)

		stored, err := persistent.NewSplitChangesCollection(db, logger).FetchAll()
		require.NoError(t, err)
		statuses := make(map[string]string, len(stored))
		for _, item := range stored {
			statuses[item.Name] = item.Status
		}
		assert.Equal(t, map[string]string{"moving": "ARCHIVED", "stable": "ACTIVE"}, statuses)
		require.NoError(t, db.Discard())
	})

	t.Run("regular member removal, tombstone and rollback survive reopen", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "segments.db")
		db, err := persistent.NewBoltWrapper(path, nil)
		require.NoError(t, err)
		segments := NewProxySegmentStorage(db, logger, false)
		require.NoError(t, segments.Update("regular", set.NewSet("key-a", "key-b"), set.NewSet(), 20))
		require.NoError(t, segments.Update("regular", set.NewSet(), set.NewSet("key-a"), 21))
		replay, err := segments.ChangesSince("regular", 20)
		require.NoError(t, err)
		assert.Equal(t, []string{"key-a"}, replay.Removed)
		assert.Empty(t, replay.Added)
		assert.Equal(t, int64(21), replay.Till)

		require.NoError(t, segments.Update("regular", set.NewSet("stale"), set.NewSet(), 20))
		require.NoError(t, db.Discard())
		db, err = persistent.NewBoltWrapper(path, nil)
		require.NoError(t, err)
		segments = NewProxySegmentStorage(db, logger, true)
		snapshot, err := segments.ChangesSince("regular", -1)
		require.NoError(t, err)
		assert.Equal(t, []string{"key-b"}, snapshot.Added)
		assert.Empty(t, snapshot.Removed)
		assert.Equal(t, int64(21), snapshot.Till)
		replay, err = segments.ChangesSince("regular", 20)
		require.NoError(t, err)
		assert.Equal(t, []string{"key-a"}, replay.Removed, "the durable tombstone must remain replayable")
		assert.NotContains(t, replay.Added, "stale", "a rollback must not add a member")
		memberships, err := segments.SegmentsFor("key-a")
		require.NoError(t, err)
		assert.NotContains(t, memberships, "regular")
		memberships, err = segments.SegmentsFor("key-b")
		require.NoError(t, err)
		assert.Contains(t, memberships, "regular")
		require.NoError(t, db.Discard())
	})

	t.Run("large member removal and cursor survive durable reopen", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "large.db")
		db, err := persistent.NewBoltWrapper(path, nil)
		require.NoError(t, err)
		large, err := persistent.NewLargeSegmentsStorage(db)
		require.NoError(t, err)
		entity := func(changeNumber int64, keys ...string) persistent.LargeSegmentEntity {
			definition := dtos.LargeSegmentRFDResponseDTO{
				Name:             "large",
				NotificationType: "LS_NEW_DEFINITION",
				SpecVersion:      "1.0",
				ChangeNumber:     changeNumber,
				RFD: &dtos.RFD{
					Data:   dtos.Data{Format: 1, TotalKeys: int64(len(keys)), FileSize: 128, ExpiresAt: 9999999999999},
					Params: dtos.Params{Method: "GET", URL: "https://download.test/large.csv"},
				},
			}
			result, err := persistent.NewLargeSegmentEntity(definition, dtos.LargeSegment{Name: "large", Keys: keys, ChangeNumber: changeNumber})
			require.NoError(t, err)
			return result
		}
		require.NoError(t, large.ReplaceAllWithCursors([]persistent.LargeSegmentEntity{entity(30, "key-a", "key-b")}, map[string]int64{"large": 30}))
		require.NoError(t, large.ReplaceAllWithCursors([]persistent.LargeSegmentEntity{entity(31, "key-b")}, map[string]int64{"large": 31}))

		previous := testGenerationManifest()
		require.NoError(t, db.Update(func(tx *bolt.Tx) error { return WriteGenerationManifest(tx, previous) }))
		withLargeCursor := previous
		withLargeCursor.Cursors.LargeSegments = map[string]int64{"large": 31}
		require.NoError(t, db.Update(func(tx *bolt.Tx) error { return WriteGenerationManifest(tx, withLargeCursor) }))
		require.NoError(t, db.Discard())

		db, err = persistent.NewBoltWrapper(path, nil)
		require.NoError(t, err)
		large, err = persistent.NewLargeSegmentsStorage(db)
		require.NoError(t, err)
		durableEntity, err := large.Fetch("large")
		require.NoError(t, err)
		assert.Equal(t, []string{"key-b"}, durableEntity.Keys())
		assert.Equal(t, int64(31), large.ChangeNumber("large"))
		durableManifest, err := ReadGenerationManifest(db)
		require.NoError(t, err)
		assert.Equal(t, withLargeCursor, durableManifest)
		require.NoError(t, db.Discard())
	})

}
