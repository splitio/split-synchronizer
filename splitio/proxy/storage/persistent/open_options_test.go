package persistent

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestBoltOpenOptionsAndDurability(t *testing.T) {
	t.Run("temporary databases alone use NoSync", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		db, err := NewBoltWrapper(BoltInMemoryMode, &bolt.Options{NoSync: false})
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })
		assert.True(t, db.wrapped.NoSync)
	})

	t.Run("durable databases preserve NoSync and have a write open timeout", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "durable.db")
		db, err := NewBoltWrapper(path, &bolt.Options{NoSync: true})
		require.NoError(t, err)
		assert.True(t, db.wrapped.NoSync)
		require.NoError(t, db.Discard())
		_, err = os.Stat(path)
		assert.NoError(t, err, "closing a durable database must retain its file")

		db, err = NewBoltWrapper(path, &bolt.Options{NoSync: false})
		require.NoError(t, err)
		assert.False(t, db.wrapped.NoSync)
		require.NoError(t, db.Discard())
	})

	t.Run("an external write lock times out", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "locked.db")
		held, err := bolt.Open(path, 0644, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = held.Close() })

		const timeout = 25 * time.Millisecond
		db, err := NewBoltWrapper(path, &bolt.Options{Timeout: timeout})
		assert.Nil(t, db)
		require.Error(t, err)
		assert.ErrorContains(t, err, "timeout")
	})

	t.Run("the default write open timeout is applied", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "default-timeout.db")
		held, err := bolt.Open(path, 0644, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = held.Close() })

		type openResult struct {
			db  *BoltDBWrapper
			err error
		}
		result := make(chan openResult, 1)
		go func() {
			db, openErr := NewBoltWrapper(path, nil)
			result <- openResult{db: db, err: openErr}
		}()

		select {
		case opened := <-result:
			if opened.db != nil {
				require.NoError(t, opened.db.Discard())
			}
			assert.Nil(t, opened.db)
			require.Error(t, opened.err)
			assert.ErrorContains(t, opened.err, "timeout")
		case <-time.After(3 * defaultBoltOpenTimeout):
			require.NoError(t, held.Close())
			opened := <-result
			if opened.db != nil {
				require.NoError(t, opened.db.Discard())
			}
			t.Fatal("NewBoltWrapper did not apply its default open timeout")
		}
	})

	t.Run("canonical and aliased duplicate paths are rejected", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "state.db")
		db, err := NewBoltWrapper(path, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Discard() })

		second, err := NewBoltWrapper(path, &bolt.Options{Timeout: 30 * time.Millisecond})
		assert.Nil(t, second)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "already open")

		hardlink := filepath.Join(dir, "hardlink.db")
		require.NoError(t, os.Link(path, hardlink))
		second, err = NewBoltWrapper(hardlink, &bolt.Options{Timeout: 30 * time.Millisecond})
		assert.Nil(t, second)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "already open")

		symlink := filepath.Join(dir, "symlink.db")
		require.NoError(t, os.Symlink(path, symlink))
		second, err = NewBoltWrapper(symlink, &bolt.Options{Timeout: 30 * time.Millisecond})
		assert.Nil(t, second)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "already open")
	})

	t.Run("close releases the path for reopening", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "reopen.db")
		db, err := NewBoltWrapper(path, nil)
		require.NoError(t, err)
		require.NoError(t, db.Discard())

		reopened, err := NewBoltWrapper(path, nil)
		require.NoError(t, err)
		require.NoError(t, reopened.Discard())
	})
}
