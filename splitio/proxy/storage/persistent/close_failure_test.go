package persistent

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestCloseFailureReconcilesOrQuarantines(t *testing.T) {
	writeIdentity := func(t *testing.T, db *BoltDBWrapper) {
		t.Helper()
		require.NoError(t, db.Update(func(tx *bolt.Tx) error {
			bucket, err := tx.CreateBucketIfNotExists([]byte("durable_identity"))
			if err != nil {
				return err
			}
			return bucket.Put([]byte("generation"), []byte("complete-7"))
		}))
	}
	assertIdentity := func(t *testing.T, db interface {
		View(func(*bolt.Tx) error) error
	}) {
		t.Helper()
		require.NoError(t, db.View(func(tx *bolt.Tx) error {
			value := tx.Bucket([]byte("durable_identity")).Get([]byte("generation"))
			assert.Equal(t, "complete-7", string(value))
			return nil
		}))
	}

	for _, closeActuallyReleasesHandle := range []bool{false, true} {
		name := "open handle remains owned"
		if closeActuallyReleasesHandle {
			name = "closed handle has ambiguous outcome"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "close.db")
			db, err := NewBoltWrapper(path, nil)
			require.NoError(t, err)
			writeIdentity(t, db)

			injected := errors.New("injected ambiguous close outcome")
			db.close = func() error {
				if closeActuallyReleasesHandle {
					return errors.Join(db.wrapped.Close(), injected)
				}
				return injected
			}
			err = db.Discard()
			require.ErrorIs(t, err, injected)

			quarantined, openErr := NewBoltWrapper(path, nil)
			assert.Nil(t, quarantined)
			require.ErrorIs(t, openErr, ErrBoltPathInUse, "an ambiguous close must not blindly release ownership")

			if closeActuallyReleasesHandle {
				raw, rawErr := bolt.Open(path, 0644, &bolt.Options{ReadOnly: true})
				require.NoError(t, rawErr)
				assertIdentity(t, raw)
				require.NoError(t, raw.Close())
			} else {
				assertIdentity(t, db)
			}

			db.close = db.wrapped.Close
			require.NoError(t, db.Discard(), "an explicit reconciliation must be able to release the retained ownership")
			reopened, err := NewBoltWrapper(path, nil)
			require.NoError(t, err)
			assertIdentity(t, reopened)
			require.NoError(t, reopened.Discard())
		})
	}
}
