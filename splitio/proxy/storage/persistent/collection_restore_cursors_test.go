package persistent

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

type failingViewBoltWrapper struct {
	*BoltDBWrapper
}

func (w *failingViewBoltWrapper) View(func(*bolt.Tx) error) error {
	return errors.New("injected metadata read failure")
}

func TestCollectionConstructorsReportMetadataReadFailures(t *testing.T) {
	db, err := NewBoltWrapper(BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	wrapper := &failingViewBoltWrapper{BoltDBWrapper: db}

	splitLogger := &errorRecorder{}
	splits := NewSplitChangesCollection(wrapper, splitLogger)
	assert.Zero(t, splits.ChangeNumber())
	assert.True(t, splitLogger.logged("feature flag cursor"))
	assert.True(t, splitLogger.logged("feature flag restore cap"))

	ruleLogger := &errorRecorder{}
	rules := NewRBChangesCollection(wrapper, ruleLogger)
	assert.Zero(t, rules.ChangeNumber())
	assert.True(t, ruleLogger.logged("rule-based segment cursor"))
	assert.True(t, ruleLogger.logged("rule-based segment restore cap"))
}

func TestSplitRestoreCursorLifecycleAndValidation(t *testing.T) {
	t.Run("non Bolt collections reject replacement and cursor restoration", func(t *testing.T) {
		collection := &SplitChangesCollection{collection: &nonBoltCollection{}}
		require.Error(t, collection.ReplaceAllWithError(nil, 1))
		require.Error(t, collection.SetRestoreCursor(1))
		require.Error(t, collection.ClearServedTillCap())
	})

	t.Run("cursor and cap survive reload and clear together", func(t *testing.T) {
		db, err := NewBoltWrapper(BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		collection := NewSplitChangesCollection(db, logging.NewLogger(nil))
		require.NoError(t, collection.SetRestoreCursor(12))
		assert.Equal(t, int64(12), collection.ChangeNumber())
		capCN, ok := collection.ServedTillCap()
		assert.True(t, ok)
		assert.Equal(t, int64(12), capCN)

		reloaded := NewSplitChangesCollection(db, logging.NewLogger(nil))
		assert.Equal(t, int64(12), reloaded.ChangeNumber())
		capCN, ok = reloaded.ServedTillCap()
		assert.True(t, ok)
		assert.Equal(t, int64(12), capCN)
		require.NoError(t, reloaded.ClearServedTillCap())
		_, ok = reloaded.ServedTillCap()
		assert.False(t, ok)
		_, ok = NewSplitChangesCollection(db, logging.NewLogger(nil)).ServedTillCap()
		assert.False(t, ok)
	})

	t.Run("failed metadata writes leave the in-memory state unchanged", func(t *testing.T) {
		db, err := NewBoltWrapper(BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		wrapper := &failingBoltWrapper{BoltDBWrapper: db, failUpdates: true}
		collection := NewSplitChangesCollection(wrapper, logging.NewLogger(nil))
		require.Error(t, collection.SetRestoreCursor(12))
		assert.Zero(t, collection.ChangeNumber())
		_, ok := collection.ServedTillCap()
		assert.False(t, ok)
		require.Error(t, collection.ClearServedTillCap())
	})
}

func TestRBRestoreCursorLifecycleAndValidation(t *testing.T) {
	t.Run("non Bolt collections reject replacement and cursor restoration", func(t *testing.T) {
		collection := &RBChangesCollection{collection: &nonBoltCollection{}}
		require.Error(t, collection.ReplaceAllWithError(nil, 1))
		require.Error(t, collection.SetRestoreCursor(1))
		require.Error(t, collection.ClearServedTillCap())
	})

	t.Run("cursor and cap survive reload and clear together", func(t *testing.T) {
		db, err := NewBoltWrapper(BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		collection := NewRBChangesCollection(db, logging.NewLogger(nil))
		require.NoError(t, collection.SetRestoreCursor(12))
		assert.Equal(t, int64(12), collection.ChangeNumber())
		capCN, ok := collection.ServedTillCap()
		assert.True(t, ok)
		assert.Equal(t, int64(12), capCN)

		reloaded := NewRBChangesCollection(db, logging.NewLogger(nil))
		assert.Equal(t, int64(12), reloaded.ChangeNumber())
		capCN, ok = reloaded.ServedTillCap()
		assert.True(t, ok)
		assert.Equal(t, int64(12), capCN)
		require.NoError(t, reloaded.ClearServedTillCap())
		_, ok = reloaded.ServedTillCap()
		assert.False(t, ok)
		_, ok = NewRBChangesCollection(db, logging.NewLogger(nil)).ServedTillCap()
		assert.False(t, ok)
	})

	t.Run("failed metadata writes leave the in-memory state unchanged", func(t *testing.T) {
		db, err := NewBoltWrapper(BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		wrapper := &failingBoltWrapper{BoltDBWrapper: db, failUpdates: true}
		collection := NewRBChangesCollection(wrapper, logging.NewLogger(nil))
		require.Error(t, collection.SetRestoreCursor(12))
		assert.Zero(t, collection.ChangeNumber())
		_, ok := collection.ServedTillCap()
		assert.False(t, ok)
		require.Error(t, collection.ClearServedTillCap())
	})
}

func TestRBNonAtomicUpdateReportsPartialFailure(t *testing.T) {
	failing := &RBChangesCollection{collection: &saveFailCollection{fail: true, logger: logging.NewLogger(nil)}}
	require.Error(t, failing.UpdateWithError([]dtos.RuleBasedSegmentDTO{{Name: "rb", ChangeNumber: 5, Status: "ACTIVE"}}, nil, 5))
	assert.Zero(t, failing.ChangeNumber())

	healthy := &RBChangesCollection{collection: &saveFailCollection{logger: logging.NewLogger(nil)}}
	require.NoError(t, healthy.UpdateWithError([]dtos.RuleBasedSegmentDTO{{Name: "rb", ChangeNumber: 5, Status: "ACTIVE"}}, nil, 5))
	assert.Equal(t, int64(5), healthy.ChangeNumber())
}

func TestBoltPrivateCandidateOwnership(t *testing.T) {
	durable, err := NewBoltWrapper(filepath.Join(t.TempDir(), "durable.db"), nil)
	require.NoError(t, err)
	require.Error(t, durable.ClaimPrivateCandidate())
	require.NoError(t, durable.Discard())

	temporary, err := NewBoltWrapper(BoltInMemoryMode, nil)
	require.NoError(t, err)
	require.NoError(t, temporary.ClaimPrivateCandidate())
	require.Error(t, temporary.ClaimPrivateCandidate())
	require.NoError(t, temporary.Discard())
	require.Error(t, temporary.ClaimPrivateCandidate())
}

func TestBoltMetadataValidationAndOpenFailures(t *testing.T) {
	t.Run("malformed and unreadable metadata return errors", func(t *testing.T) {
		db, err := NewBoltWrapper(BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		collection := &BoltDBCollectionWrapper{db: db, name: "metadata", logger: logging.NewLogger(nil)}
		require.NoError(t, db.Update(func(tx *bolt.Tx) error {
			bucket, err := tx.CreateBucketIfNotExists([]byte("metadata_CURSOR"))
			if err != nil {
				return err
			}
			return bucket.Put([]byte(changeNumberField), []byte{1, 2, 3})
		}))
		_, found, err := collection.loadChangeNumber()
		assert.False(t, found)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid changeNumber length")

		closed := closedDB(t)
		unreadable := &BoltDBCollectionWrapper{db: closed, name: "metadata", logger: logging.NewLogger(nil)}
		_, _, err = unreadable.loadServedTillCap()
		require.Error(t, err)
	})

	t.Run("read only transactions reject metadata writes", func(t *testing.T) {
		db, err := NewBoltWrapper(BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		collection := &BoltDBCollectionWrapper{db: db, name: "metadata", logger: logging.NewLogger(nil)}
		require.Error(t, db.View(func(tx *bolt.Tx) error {
			return collection.saveRestoreCursorTx(tx, 7)
		}))
	})

	t.Run("invalid open options and paths return their causes", func(t *testing.T) {
		db, err := NewBoltWrapper(BoltInMemoryMode, &bolt.Options{Timeout: -time.Second})
		assert.Nil(t, db)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "negative open timeout")

		t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
		db, err = NewBoltWrapper(BoltInMemoryMode, nil)
		assert.Nil(t, db)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "creating temporary database")
		t.Setenv("TMPDIR", "")

		db, err = NewBoltWrapper("\x00", nil)
		assert.Nil(t, db)
		require.Error(t, err)

		db, err = NewBoltWrapper(t.TempDir(), nil)
		assert.Nil(t, db)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "error opening db")

		_, err = canonicalBoltPath(filepath.Join(t.TempDir(), "missing", "state.db"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "resolving database parent")
	})

	t.Run("an unlinked open path is still reserved", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "unlinked.db")
		db, err := NewBoltWrapper(path, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		require.NoError(t, os.Remove(path))
		second, err := NewBoltWrapper(path, nil)
		assert.Nil(t, second)
		require.ErrorIs(t, err, ErrBoltPathInUse)
	})
}

func TestBoltCollectionTransactionFailures(t *testing.T) {
	t.Run("batch bucket creation", func(t *testing.T) {
		db, err := NewBoltWrapper(BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		collection := &BoltDBCollectionWrapper{db: &readOnlyUpdateWrapper{BoltDBWrapper: db}, name: "batch", logger: logging.NewLogger(nil)}
		require.Error(t, collection.saveChangesBatch(nil, 1))
	})

	t.Run("clear without metadata is a no-op", func(t *testing.T) {
		db, err := NewBoltWrapper(BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		collection := &BoltDBCollectionWrapper{db: db, name: "empty", logger: logging.NewLogger(nil)}
		require.NoError(t, collection.clearServedTillCap())
	})

	t.Run("replacement rejects read-only and empty-key writes", func(t *testing.T) {
		db, err := NewBoltWrapper(BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })

		readOnlySplits := NewSplitChangesCollection(&readOnlyUpdateWrapper{BoltDBWrapper: db}, logging.NewLogger(nil))
		require.Error(t, readOnlySplits.ReplaceAllWithError(nil, 1))
		readOnlyRules := NewRBChangesCollection(&readOnlyUpdateWrapper{BoltDBWrapper: db}, logging.NewLogger(nil))
		require.Error(t, readOnlyRules.ReplaceAllWithError(nil, 1))

		splits := NewSplitChangesCollection(db, logging.NewLogger(nil))
		require.NoError(t, splits.UpdateWithError([]dtos.SplitDTO{{Name: "flag", ChangeNumber: 1, Status: "ACTIVE"}}, nil, 1))
		readOnlySplits = NewSplitChangesCollection(&readOnlyUpdateWrapper{BoltDBWrapper: db}, logging.NewLogger(nil))
		require.Error(t, readOnlySplits.ReplaceAllWithError([]dtos.SplitDTO{{Name: "new", ChangeNumber: 2, Status: "ACTIVE"}}, 2))
		require.Error(t, splits.ReplaceAllWithError([]dtos.SplitDTO{{Name: "", ChangeNumber: 2, Status: "ACTIVE"}}, 2))

		rules := NewRBChangesCollection(db, logging.NewLogger(nil))
		require.NoError(t, rules.UpdateWithError([]dtos.RuleBasedSegmentDTO{{Name: "rule", ChangeNumber: 1, Status: "ACTIVE"}}, nil, 1))
		readOnlyRules = NewRBChangesCollection(&readOnlyUpdateWrapper{BoltDBWrapper: db}, logging.NewLogger(nil))
		require.Error(t, readOnlyRules.ReplaceAllWithError([]dtos.RuleBasedSegmentDTO{{Name: "new", ChangeNumber: 2, Status: "ACTIVE"}}, 2))
		require.Error(t, rules.ReplaceAllWithError([]dtos.RuleBasedSegmentDTO{{Name: "", ChangeNumber: 2, Status: "ACTIVE"}}, 2))
	})
}
