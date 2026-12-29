package persistent

import (
	"bytes"
	"encoding/binary"
	"encoding/gob"
	"errors"
	"testing"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func newCursorTestDB(t *testing.T) *BoltDBWrapper {
	t.Helper()
	db, err := NewBoltWrapper(BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	return db
}

func validateCursors(t *testing.T, db *BoltDBWrapper, splits, ruleBased int64, segments map[string]int64) error {
	t.Helper()
	return db.View(func(tx *bolt.Tx) error {
		return ValidateStoredCursors(tx, splits, ruleBased, segments)
	})
}

func TestEffectiveCursor(t *testing.T) {
	assert.Equal(t, int64(3), EffectiveCursor(3, true, 9), "a restore cap makes the stored cursor authoritative")
	assert.Equal(t, int64(9), EffectiveCursor(3, false, 9), "legacy snapshots advance to the newest entity")
	assert.Equal(t, int64(5), EffectiveCursor(5, false, 2), "a newer stored cursor is never lowered")
	assert.Equal(t, int64(0), EffectiveCursor(0, false, 0))
}

func TestValidateStoredCursorsEmptyDatabase(t *testing.T) {
	db := newCursorTestDB(t)
	require.NoError(t, validateCursors(t, db, 0, 0, map[string]int64{}))
	require.Error(t, validateCursors(t, db, 1, 0, map[string]int64{}))
	require.Error(t, validateCursors(t, db, 0, 1, map[string]int64{}))
	require.Error(t, validateCursors(t, db, 0, 0, map[string]int64{"missing": 0}))
}

func TestValidateStoredCursorsUsesEffectiveFlagCursor(t *testing.T) {
	db := newCursorTestDB(t)
	flags := NewSplitChangesCollection(db, logging.NewLogger(nil))
	require.NoError(t, flags.UpdateWithError([]dtos.SplitDTO{{Name: "f", ChangeNumber: 9, Status: "ACTIVE"}}, nil, 3))

	require.Error(t, validateCursors(t, db, 3, 0, map[string]int64{}), "raw cursor would be reopened as the newest entity")
	require.NoError(t, validateCursors(t, db, 9, 0, map[string]int64{}))
}

func TestValidateStoredCursorsTrustsRestoreCapOverEntities(t *testing.T) {
	db := newCursorTestDB(t)
	flags := NewSplitChangesCollection(db, logging.NewLogger(nil))
	require.NoError(t, flags.UpdateWithError([]dtos.SplitDTO{{Name: "f", ChangeNumber: 9, Status: "ACTIVE"}}, nil, 9))
	require.NoError(t, flags.SetRestoreCursor(4))

	require.NoError(t, validateCursors(t, db, 4, 0, map[string]int64{}))
	require.Error(t, validateCursors(t, db, 9, 0, map[string]int64{}))
}

func TestValidateStoredCursorsUsesEffectiveRuleBasedCursor(t *testing.T) {
	db := newCursorTestDB(t)
	rules := NewRBChangesCollection(db, logging.NewLogger(nil))
	require.NoError(t, rules.UpdateWithError([]dtos.RuleBasedSegmentDTO{{Name: "r", ChangeNumber: 7, Status: "ACTIVE"}}, nil, 2))

	require.Error(t, validateCursors(t, db, 0, 2, map[string]int64{}))
	require.NoError(t, validateCursors(t, db, 0, 7, map[string]int64{}))
}

func TestValidateStoredCursorsRejectsUndecodableEntities(t *testing.T) {
	db := newCursorTestDB(t)
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte(splitChangesCollectionName))
		if err != nil {
			return err
		}
		return bucket.Put([]byte("garbage"), []byte("not gob"))
	}))
	err := validateCursors(t, db, 0, 0, map[string]int64{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `"garbage"`)
	assert.NotContains(t, err.Error(), "not gob", "record contents must not be reported")
}

func TestValidateStoredCursorsRejectsEntitiesWithUnreadableJSON(t *testing.T) {
	db := newCursorTestDB(t)
	flags := NewSplitChangesCollection(db, logging.NewLogger(nil))
	require.NoError(t, flags.UpdateWithError([]dtos.SplitDTO{{Name: "f", ChangeNumber: 5, Status: "ACTIVE"}}, nil, 5))
	var encoded bytes.Buffer
	require.NoError(t, gob.NewEncoder(&encoded).Encode(ChangesItem{Name: "bad", JSON: "{not json"}))
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte(splitChangesCollectionName)).Put([]byte("bad-json"), encoded.Bytes())
	}))
	err := validateCursors(t, db, 5, 0, map[string]int64{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `"bad-json"`)
}

func TestValidateStoredCursorsKeepsUnreadableRecordCause(t *testing.T) {
	var badJSON bytes.Buffer
	require.NoError(t, gob.NewEncoder(&badJSON).Encode(ChangesItem{Name: "bad", JSON: "{not json"}))
	cases := []struct {
		name, key string
		value     []byte
		raw       string
	}{
		{name: "corrupt gob", key: "garbage", value: []byte("not gob"), raw: "not gob"},
		{name: "bad json", key: "bad-json", value: badJSON.Bytes(), raw: "{not json"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := newCursorTestDB(t)
			require.NoError(t, db.Update(func(tx *bolt.Tx) error {
				bucket, err := tx.CreateBucketIfNotExists([]byte(splitChangesCollectionName))
				if err != nil {
					return err
				}
				return bucket.Put([]byte(tc.key), tc.value)
			}))
			err := validateCursors(t, db, 0, 0, map[string]int64{})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.key)
			assert.NotContains(t, err.Error(), tc.raw, "record contents must not be reported")
			assert.NotNil(t, errors.Unwrap(err), "the decode cause must be retained")
		})
	}
}

func TestEffectiveCursorKeepsNegativeStoredCursorWithoutEntities(t *testing.T) {
	assert.Equal(t, int64(-1), EffectiveCursor(-1, false, NoEntityCursor))
	assert.Equal(t, int64(0), EffectiveCursor(-1, false, 0), "an entity at zero is newer than -1")

	db := newCursorTestDB(t)
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		for _, collection := range []string{splitChangesCollectionName, ruleBasedSegmentsChangesCollectionName} {
			metadata, err := tx.CreateBucketIfNotExists([]byte(collection + cursorMetadataSuffix))
			if err != nil {
				return err
			}
			encoded, err := binary.Append(nil, binary.BigEndian, int64(-1))
			if err != nil {
				return err
			}
			if err := metadata.Put([]byte(changeNumberField), encoded); err != nil {
				return err
			}
			if _, err := tx.CreateBucketIfNotExists([]byte(collection)); err != nil {
				return err
			}
		}
		return nil
	}))
	require.NoError(t, validateCursors(t, db, -1, -1, map[string]int64{}))
	require.Error(t, validateCursors(t, db, 0, 0, map[string]int64{}))
}

func TestValidateStoredCursorsRejectsCorruptMetadata(t *testing.T) {
	for _, field := range []string{changeNumberField, servedTillCapField} {
		t.Run(field, func(t *testing.T) {
			db := newCursorTestDB(t)
			require.NoError(t, db.Update(func(tx *bolt.Tx) error {
				metadata, err := tx.CreateBucketIfNotExists([]byte(splitChangesCollectionName + cursorMetadataSuffix))
				if err != nil {
					return err
				}
				return metadata.Put([]byte(field), []byte{1, 2, 3})
			}))
			require.Error(t, validateCursors(t, db, 0, 0, map[string]int64{}))
		})
	}
}

func TestValidateStoredCursorsSegments(t *testing.T) {
	db := newCursorTestDB(t)
	segments := NewSegmentChangesCollection(db, logging.NewLogger(nil))
	require.NoError(t, segments.Update("seg", set.NewSet("k"), set.NewSet(), 12))

	require.NoError(t, validateCursors(t, db, 0, 0, map[string]int64{"seg": 12}))
	require.Error(t, validateCursors(t, db, 0, 0, map[string]int64{"seg": 11}), "wrong cursor")
	require.Error(t, validateCursors(t, db, 0, 0, map[string]int64{"other": 12}), "wrong name")
	require.Error(t, validateCursors(t, db, 0, 0, map[string]int64{}), "missing from manifest")
	require.Error(t, validateCursors(t, db, 0, 0, map[string]int64{"seg": 12, "extra": 1}), "extra in manifest")
}

func TestValidateStoredCursorsUsesEffectiveSegmentCursor(t *testing.T) {
	db := newCursorTestDB(t)
	segments := NewSegmentChangesCollection(db, logging.NewLogger(nil))
	require.NoError(t, segments.Restore(SegmentChangesItem{
		Name:             "seg",
		ChangeNumber:     3,
		ServedTillCap:    nil,
		HasServedTillCap: false,
		Keys: map[string]SegmentKey{
			"k": {Name: "k", ChangeNumber: 9, Removed: false},
		},
	}))

	require.Error(t, validateCursors(t, db, 0, 0, map[string]int64{"seg": 3}), "raw cursor")
	require.NoError(t, validateCursors(t, db, 0, 0, map[string]int64{"seg": 9}), "effective cursor")
}

func TestValidateStoredCursorsTrustsSegmentRestoreCap(t *testing.T) {
	db := newCursorTestDB(t)
	segments := NewSegmentChangesCollection(db, logging.NewLogger(nil))
	restoreCap := int64(4)
	require.NoError(t, segments.Restore(SegmentChangesItem{
		Name:             "seg",
		ChangeNumber:     4,
		ServedTillCap:    &restoreCap,
		HasServedTillCap: true,
		Keys: map[string]SegmentKey{
			"k": {Name: "k", ChangeNumber: 9, Removed: false},
		},
	}))

	require.NoError(t, validateCursors(t, db, 0, 0, map[string]int64{"seg": 4}), "capped effective cursor")
	require.Error(t, validateCursors(t, db, 0, 0, map[string]int64{"seg": 9}), "uncapped entity cursor")
}

func TestValidateStoredCursorsRejectsUnreadableSegmentRecords(t *testing.T) {
	t.Run("undecodable", func(t *testing.T) {
		db := newCursorTestDB(t)
		require.NoError(t, db.Update(func(tx *bolt.Tx) error {
			bucket, err := tx.CreateBucketIfNotExists([]byte(segmentChangesCollectionName))
			if err != nil {
				return err
			}
			return bucket.Put([]byte("seg"), []byte("not gob"))
		}))
		require.Error(t, validateCursors(t, db, 0, 0, map[string]int64{"seg": 0}))
	})
	t.Run("nested bucket", func(t *testing.T) {
		db := newCursorTestDB(t)
		require.NoError(t, db.Update(func(tx *bolt.Tx) error {
			bucket, err := tx.CreateBucketIfNotExists([]byte(segmentChangesCollectionName))
			if err != nil {
				return err
			}
			_, err = bucket.CreateBucket([]byte("nested"))
			return err
		}))
		require.Error(t, validateCursors(t, db, 0, 0, map[string]int64{"nested": 0}))
	})
}

func TestValidateStoredCursorsRejectsUndecodableEntitiesUnderRestoreCap(t *testing.T) {
	db := newCursorTestDB(t)
	flags := NewSplitChangesCollection(db, logging.NewLogger(nil))
	require.NoError(t, flags.UpdateWithError([]dtos.SplitDTO{{Name: "f", ChangeNumber: 5, Status: "ACTIVE"}}, nil, 5))
	require.NoError(t, flags.SetRestoreCursor(5))
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte(splitChangesCollectionName)).Put([]byte("garbage"), []byte("not gob"))
	}))
	err := validateCursors(t, db, 5, 0, map[string]int64{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `"garbage"`)
}

func TestValidateStoredCursorsRejectsRecordsRestoreWouldDrop(t *testing.T) {
	for name, collection := range map[string]string{"flags": splitChangesCollectionName, "rules": ruleBasedSegmentsChangesCollectionName} {
		t.Run(name, func(t *testing.T) {
			db := newCursorTestDB(t)
			var encoded bytes.Buffer
			require.NoError(t, gob.NewEncoder(&encoded).Encode(ChangesItem{Name: "bad", JSON: `{"name":"bad","changeNumber":5,"status":7}`}))
			require.NoError(t, db.Update(func(tx *bolt.Tx) error {
				bucket, err := tx.CreateBucketIfNotExists([]byte(collection))
				if err != nil {
					return err
				}
				return bucket.Put([]byte("bad"), encoded.Bytes())
			}))
			err := validateCursors(t, db, 0, 0, map[string]int64{})
			require.Error(t, err)
			assert.Contains(t, err.Error(), `"bad"`)
		})
	}
}

func TestValidateStoredCursorsRequiresSegmentKeyToMatchName(t *testing.T) {
	db := newCursorTestDB(t)
	segments := NewSegmentChangesCollection(db, logging.NewLogger(nil))
	require.NoError(t, segments.Update("seg-b", set.NewSet("k"), set.NewSet(), 23))
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(segmentChangesCollectionName))
		value := bucket.Get([]byte("seg-b"))
		return bucket.Put([]byte("seg-a"), append([]byte(nil), value...))
	}))
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte(segmentChangesCollectionName)).Delete([]byte("seg-b"))
	}))
	require.Error(t, validateCursors(t, db, 0, 0, map[string]int64{"seg-a": 23}))
}
