package persistent

import (
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

var moveTestBucket = []byte("move-test")

type errorReadCloser struct {
	io.Reader
	err error
}

func (e *errorReadCloser) Close() error { return e.err }

func newMoveTestWrapper(t *testing.T) *BoltDBWrapper {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
	db, err := NewBoltWrapper(BoltInMemoryMode, nil)
	if err != nil {
		t.Fatalf("NewBoltWrapper: %v", err)
	}
	t.Cleanup(func() {
		// Cleanup is best-effort after the test's explicit lifecycle assertions.
		_ = db.Discard()
	})
	return db
}

func putMoveTestValue(t *testing.T, db *BoltDBWrapper, value string) {
	t.Helper()
	if err := db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists(moveTestBucket)
		if err != nil {
			return err
		}
		return bucket.Put([]byte("key"), []byte(value))
	}); err != nil {
		t.Fatalf("write test value: %v", err)
	}
}

func requireMoveTestValue(t *testing.T, db *BoltDBWrapper, want string) {
	t.Helper()
	if err := db.View(func(tx *bolt.Tx) error {
		value := tx.Bucket(moveTestBucket).Get([]byte("key"))
		if string(value) != want {
			t.Errorf("stored value = %q, want %q", value, want)
		}
		return nil
	}); err != nil {
		t.Fatalf("read test value: %v", err)
	}
}

func requireNoMoveTempFiles(t *testing.T, destination string) {
	t.Helper()
	pattern := filepath.Join(filepath.Dir(destination), "."+filepath.Base(destination)+".tmp-*")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatalf("glob move temporary files: %v", err)
	}
	if len(matches) != 0 {
		t.Errorf("temporary files left behind: %v", matches)
	}
}

func TestMoveToAcceptsEmptyPlaceholder(t *testing.T) {
	db := newMoveTestWrapper(t)
	putMoveTestValue(t, db, "finished")
	source := db.path
	destination := filepath.Join(t.TempDir(), "proxy.db")
	if err := os.WriteFile(destination, nil, 0o600); err != nil {
		t.Fatalf("write empty placeholder: %v", err)
	}

	if err := db.MoveTo(destination); err != nil {
		t.Fatalf("MoveTo: %v", err)
	}
	if _, err := os.Stat(source); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("old throwaway still exists: %v", err)
	}
	requireMoveTestValue(t, db, "finished")
	requireNoMoveTempFiles(t, destination)
	if err := db.Discard(); err != nil {
		t.Fatalf("Discard: %v", err)
	}
	if _, err := os.Stat(destination); err != nil {
		t.Errorf("moved file was discarded: %v", err)
	}
}

func TestMoveToRefusesForeignNonEmptyFileBytesUnchanged(t *testing.T) {
	db := newMoveTestWrapper(t)
	putMoveTestValue(t, db, "candidate")
	destination := filepath.Join(t.TempDir(), "proxy.db")
	foreign := []byte("not a bolt database")
	if err := os.WriteFile(destination, foreign, 0o600); err != nil {
		t.Fatalf("write foreign file: %v", err)
	}
	before := sha256.Sum256(foreign)

	if err := db.MoveTo(destination); err == nil {
		t.Fatal("MoveTo accepted a foreign non-empty file")
	}
	after, err := os.ReadFile(destination)
	if err != nil {
		t.Fatalf("read foreign file: %v", err)
	}
	if sha256.Sum256(after) != before {
		t.Errorf("foreign file bytes changed: before %x, after %x", before, sha256.Sum256(after))
	}
	requireMoveTestValue(t, db, "candidate")
	requireNoMoveTempFiles(t, destination)
}

func TestMoveToDamagedFileNamesRemedy(t *testing.T) {
	db := newMoveTestWrapper(t)
	putMoveTestValue(t, db, "candidate")
	destination := filepath.Join(t.TempDir(), "proxy.db")
	damaged := []byte(strings.Repeat("x", 200))
	if err := os.WriteFile(destination, damaged, 0o600); err != nil {
		t.Fatalf("write damaged file: %v", err)
	}
	before := sha256.Sum256(damaged)

	err := db.MoveTo(destination)
	if err == nil {
		t.Fatal("MoveTo accepted a damaged non-empty file")
	}
	if !strings.Contains(err.Error(), "delete") {
		t.Errorf("MoveTo error = %q, want deletion remedy", err)
	}
	after, err := os.ReadFile(destination)
	if err != nil {
		t.Fatalf("read damaged file: %v", err)
	}
	if sha256.Sum256(after) != before {
		t.Errorf("damaged file bytes changed: before %x, after %x", before, sha256.Sum256(after))
	}
	requireMoveTestValue(t, db, "candidate")
	requireNoMoveTempFiles(t, destination)
}

func TestMoveToRefusesLockedFile(t *testing.T) {
	db := newMoveTestWrapper(t)
	putMoveTestValue(t, db, "candidate")
	destination := filepath.Join(t.TempDir(), "proxy.db")
	locked, err := bolt.Open(destination, 0o600, nil)
	if err != nil {
		t.Fatalf("open locked destination: %v", err)
	}
	t.Cleanup(func() {
		// Cleanup is best-effort after the explicit lock release.
		_ = locked.Close()
	})

	if err := db.MoveTo(destination); err == nil {
		t.Fatal("MoveTo accepted a locked database")
	}
	if err := locked.Close(); err != nil {
		t.Fatalf("unlock destination: %v", err)
	}
	requireMoveTestValue(t, db, "candidate")
	requireNoMoveTempFiles(t, destination)
}

func TestCopyBoltFileSourceCloseFailureRemovesTemporaryFile(t *testing.T) {
	closeErr := errors.New("injected source close failure")
	originalOpen := openBoltSource
	openBoltSource = func(string) (io.ReadCloser, error) {
		return &errorReadCloser{Reader: strings.NewReader("candidate"), err: closeErr}, nil
	}
	t.Cleanup(func() { openBoltSource = originalOpen })
	destination := filepath.Join(t.TempDir(), "proxy.db")

	tmpPath, err := copyBoltFile("unused", destination)
	if !errors.Is(err, closeErr) {
		t.Fatalf("copyBoltFile error = %v, want source close failure", err)
	}
	if tmpPath == "" {
		t.Fatal("copyBoltFile did not return the failed temporary path")
	}
	if _, statErr := os.Stat(tmpPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("temporary file remains after source close failure: %v", statErr)
	}
	requireNoMoveTempFiles(t, destination)
}

func TestCopyBoltFileSyncFailureRemovesTemporaryFile(t *testing.T) {
	source := filepath.Join(t.TempDir(), "source.db")
	if err := os.WriteFile(source, []byte("candidate"), 0o600); err != nil {
		t.Fatalf("write source file: %v", err)
	}
	destination := filepath.Join(t.TempDir(), "proxy.db")
	syncErr := errors.New("injected sync failure")
	originalSync := syncBoltFile
	syncBoltFile = func(*os.File) error { return syncErr }
	t.Cleanup(func() { syncBoltFile = originalSync })

	tmpPath, err := copyBoltFile(source, destination)
	if !errors.Is(err, syncErr) {
		t.Fatalf("copyBoltFile error = %v, want injected sync failure", err)
	}
	if tmpPath == "" {
		t.Fatal("copyBoltFile did not return the failed temporary path")
	}
	if _, statErr := os.Stat(tmpPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("temporary file remains after sync failure: %v", statErr)
	}
	requireNoMoveTempFiles(t, destination)
}

func TestMoveToMissingDirectory(t *testing.T) {
	db := newMoveTestWrapper(t)
	putMoveTestValue(t, db, "candidate")
	destination := filepath.Join(t.TempDir(), "missing", "proxy.db")

	if err := db.MoveTo(destination); err == nil {
		t.Fatal("MoveTo succeeded with a missing destination directory")
	}
	requireNoMoveTempFiles(t, destination)
}

func TestMoveToRenameFailure(t *testing.T) {
	db := newMoveTestWrapper(t)
	putMoveTestValue(t, db, "candidate")
	destination := filepath.Join(t.TempDir(), "proxy.db")
	existing, err := NewBoltWrapper(destination, nil)
	if err != nil {
		t.Fatalf("create existing destination: %v", err)
	}
	putMoveTestValue(t, existing, "stale")
	if err := existing.Discard(); err != nil {
		t.Fatalf("close existing destination: %v", err)
	}
	before, err := os.ReadFile(destination)
	if err != nil {
		t.Fatalf("read destination before move: %v", err)
	}
	beforeHash := sha256.Sum256(before)

	renameErr := errors.New("injected rename failure")
	originalRename := renameBoltFile
	renameBoltFile = func(string, string) error { return renameErr }
	t.Cleanup(func() { renameBoltFile = originalRename })
	if err := db.MoveTo(destination); !errors.Is(err, renameErr) {
		t.Fatalf("MoveTo error = %v, want injected rename failure", err)
	}
	requireNoMoveTempFiles(t, destination)
	after, err := os.ReadFile(destination)
	if err != nil {
		t.Fatalf("read destination after failed move: %v", err)
	}
	if sha256.Sum256(after) != beforeHash {
		t.Errorf("destination changed after rename failure: before %x, after %x", beforeHash, sha256.Sum256(after))
	}
	reopened, err := NewBoltWrapper(destination, nil)
	if err != nil {
		t.Fatalf("reopen unchanged destination: %v", err)
	}
	requireMoveTestValue(t, reopened, "stale")
	if err := reopened.Discard(); err != nil {
		t.Fatalf("close reopened destination: %v", err)
	}
}

func TestDiscardKeepsMovedFile(t *testing.T) {
	db := newMoveTestWrapper(t)
	putMoveTestValue(t, db, "persisted")
	source := db.path
	destination := filepath.Join(t.TempDir(), "proxy.db")
	if err := db.MoveTo(destination); err != nil {
		t.Fatalf("MoveTo: %v", err)
	}
	requireMoveTestValue(t, db, "persisted")
	if err := db.Discard(); err != nil {
		t.Fatalf("Discard: %v", err)
	}
	if _, err := os.Stat(source); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("old throwaway still exists: %v", err)
	}

	reopened, err := NewBoltWrapper(destination, nil)
	if err != nil {
		t.Fatalf("reopen moved file: %v", err)
	}
	requireMoveTestValue(t, reopened, "persisted")
	if err := reopened.Discard(); err != nil {
		t.Fatalf("close reopened file: %v", err)
	}
	if _, err := os.Stat(destination); err != nil {
		t.Errorf("moved file was discarded: %v", err)
	}
}

func requireMoveDestinationCandidate(t *testing.T, destination string) {
	t.Helper()
	if _, err := os.Stat(destination); err != nil {
		t.Errorf("destination is missing after MoveTo failure: %v", err)
		return
	}
	reopened, err := bolt.Open(destination, 0o600, &bolt.Options{ReadOnly: true, Timeout: time.Second})
	if err != nil {
		t.Errorf("reopen destination after cleanup: %v", err)
		return
	}
	if err := reopened.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(moveTestBucket)
		if bucket == nil {
			t.Error("destination candidate bucket is missing")
			return nil
		}
		if value := bucket.Get([]byte("key")); string(value) != "candidate" {
			t.Errorf("destination value = %q, want candidate", value)
		}
		return nil
	}); err != nil {
		t.Errorf("read destination candidate: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Errorf("close destination verification handle: %v", err)
	}
}

func moveToWithReopenLock(t *testing.T) (db *BoltDBWrapper, source, destination string, moveErr error) {
	t.Helper()
	db = newMoveTestWrapper(t)
	putMoveTestValue(t, db, "candidate")
	source = db.path
	destination = filepath.Join(t.TempDir(), "proxy.db")

	var locked *bolt.DB
	lockReady := make(chan *bolt.DB, 1)
	originalRename := renameBoltFile
	renameBoltFile = func(oldPath, newPath string) error {
		if err := os.Rename(oldPath, newPath); err != nil {
			return err
		}
		competitor, err := bolt.Open(newPath, 0o600, nil)
		if err == nil {
			lockReady <- competitor
		}
		return err
	}
	t.Cleanup(func() {
		renameBoltFile = originalRename
		if locked != nil {
			_ = locked.Close()
		}
	})

	result := make(chan error, 1)
	go func() { result <- db.MoveTo(destination) }()
	select {
	case locked = <-lockReady:
	case moveErr = <-result:
		t.Errorf("MoveTo returned before the replacement lock was ready: %v", moveErr)
		return db, source, destination, moveErr
	case <-time.After(4 * time.Second):
		t.Error("MoveTo did not acquire the replacement lock")
		return db, source, destination, moveErr
	}

	select {
	case moveErr = <-result:
	case <-time.After(4 * time.Second):
		t.Error("MoveTo did not return while the replacement was locked")
		if err := locked.Close(); err != nil {
			t.Errorf("release replacement lock after timeout: %v", err)
		}
		locked = nil
		select {
		case moveErr = <-result:
		case <-time.After(4 * time.Second):
			t.Error("MoveTo did not return after releasing the replacement lock")
		}
	}
	if locked != nil {
		if err := locked.Close(); err != nil {
			t.Errorf("release replacement lock: %v", err)
		}
		locked = nil
	}
	return db, source, destination, moveErr
}

func TestMoveToSourceRemovalFailureRetainsCleanupOwner(t *testing.T) {
	db := newMoveTestWrapper(t)
	putMoveTestValue(t, db, "candidate")
	source := db.path
	destination := filepath.Join(t.TempDir(), "proxy.db")

	originalRename := renameBoltFile
	renameBoltFile = func(oldPath, newPath string) error {
		if err := os.Rename(oldPath, newPath); err != nil {
			return err
		}
		if err := os.Remove(source); err != nil {
			return err
		}
		if err := os.Mkdir(source, 0o700); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(source, "blocker"), []byte("block removal"), 0o600)
	}
	t.Cleanup(func() { renameBoltFile = originalRename })

	err := db.MoveTo(destination)
	if err == nil {
		t.Fatal("MoveTo succeeded despite the source removal obstruction")
	}
	if !strings.Contains(err.Error(), "removing temporary boot database") {
		t.Fatalf("fault did not reach source cleanup: %v", err)
	}
	if err := os.Remove(filepath.Join(source, "blocker")); err != nil {
		t.Fatalf("clear source removal obstruction: %v", err)
	}
	if err := db.Discard(); err != nil {
		t.Errorf("Discard after clearing source removal obstruction: %v", err)
	}
	if _, err := os.Stat(source); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("wrapper no longer owns source cleanup; source remains: %v", err)
	}
	requireMoveDestinationCandidate(t, destination)
}

func TestMoveToReopenFailureCleansBootSourceWithoutDestinationRollback(t *testing.T) {
	db, source, destination, moveErr := moveToWithReopenLock(t)
	if moveErr == nil {
		t.Error("MoveTo succeeded despite the reopen lock")
	}
	if _, err := os.Stat(source); err != nil {
		t.Errorf("boot source cleanup owner was lost after reopen failure: %v", err)
	}
	if err := db.Discard(); err != nil {
		t.Errorf("Discard boot source after reopen failure: %v", err)
	}
	if _, err := os.Stat(source); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("boot source remains after cleanup: %v", err)
	}
	requireMoveDestinationCandidate(t, destination)
}

func TestMoveToReopenLockTimesOut(t *testing.T) {
	_, _, _, moveErr := moveToWithReopenLock(t)
	if !errors.Is(moveErr, bolt.ErrTimeout) {
		t.Errorf("MoveTo error = %v, want bolt.ErrTimeout", moveErr)
	}
}

func TestMoveToErrorEscapesNestedPathAndPreservesCause(t *testing.T) {
	db := newMoveTestWrapper(t)
	putMoveTestValue(t, db, "candidate")
	destination := filepath.Join(t.TempDir(), "proxy.db")
	cause := errors.New("injected rename failure")
	originalRename := renameBoltFile
	renameBoltFile = func(string, string) error {
		return &os.PathError{Op: "rename", Path: "bad\r\npath", Err: cause}
	}
	t.Cleanup(func() { renameBoltFile = originalRename })

	err := db.MoveTo(destination)
	if !errors.Is(err, cause) {
		t.Errorf("MoveTo error = %v, want original cause", err)
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) {
		t.Errorf("MoveTo error = %v, want nested os.PathError", err)
	}
	if strings.ContainsAny(err.Error(), "\r\n") {
		t.Errorf("MoveTo error contains raw control characters: %q", err)
	}
	if !strings.Contains(err.Error(), `bad\r\npath`) {
		t.Errorf("MoveTo error = %q, want literal escaped path %q", err, `bad\r\npath`)
	}
}

func TestMoveToErrorDoesNotBackslashQuoteDirectoryPath(t *testing.T) {
	db := newMoveTestWrapper(t)
	destination := filepath.Join(t.TempDir(), "proxy.db")
	if err := os.Mkdir(destination, 0o700); err != nil {
		t.Fatalf("create destination directory: %v", err)
	}

	err := db.MoveTo(destination)
	if err == nil {
		t.Fatal("MoveTo accepted a directory destination")
	}
	if strings.Contains(err.Error(), `\"`) {
		t.Errorf("MoveTo error backslash-quotes the directory path: %s", err)
	}
}
