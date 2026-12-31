package persistent

import (
	"bytes"
	"crypto/sha256"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/splitio/go-toolkit/v5/logging"
)

var moveTestBucket = []byte("move-test")

type recordingMoveLogger struct {
	logging.LoggerInterface
	warnings []string
}

func (l *recordingMoveLogger) Warning(msg ...interface{}) {
	l.warnings = append(l.warnings, fmt.Sprint(msg...))
}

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

func TestMoveToReopensDestinationWithCommitSync(t *testing.T) {
	db := newMoveTestWrapper(t)
	t.Cleanup(func() {
		if err := db.Discard(); err != nil {
			t.Errorf("Discard: %v", err)
		}
	})
	if !db.wrapped.NoSync {
		t.Fatal("throwaway boot database should skip fsync")
	}

	if err := db.MoveTo(filepath.Join(t.TempDir(), "proxy.db")); err != nil {
		t.Fatalf("MoveTo: %v", err)
	}
	if db.wrapped.NoSync {
		t.Error("configured persistent database must fsync on commit")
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

func TestMoveToRefusesValidForeignBoltDB(t *testing.T) {
	db := newMoveTestWrapper(t)
	putMoveTestValue(t, db, "candidate")
	source := db.path
	destination := filepath.Join(t.TempDir(), "proxy.db")
	foreign, err := NewBoltWrapper(destination, nil)
	if err != nil {
		t.Fatalf("create valid foreign destination: %v", err)
	}
	putMoveTestValue(t, foreign, "foreign")
	if err := foreign.Discard(); err != nil {
		t.Fatalf("close foreign destination: %v", err)
	}
	before, err := os.ReadFile(destination)
	if err != nil {
		t.Fatalf("read foreign destination before move: %v", err)
	}
	beforeHash := sha256.Sum256(before)

	err = db.MoveTo(destination)
	if err == nil {
		t.Fatal("MoveTo accepted a valid Bolt database without proxy ownership evidence")
	}
	if !strings.Contains(err.Error(), "proxy ownership evidence") {
		t.Errorf("MoveTo error = %q, want ownership refusal", err)
	}
	after, err := os.ReadFile(destination)
	if err != nil {
		t.Fatalf("read foreign destination after move: %v", err)
	}
	if sha256.Sum256(after) != beforeHash {
		t.Errorf("foreign destination bytes changed: before %x, after %x", beforeHash, sha256.Sum256(after))
	}
	requireMoveTestValue(t, db, "candidate")
	if db.path != source || !db.temp {
		t.Errorf("source ownership changed after refusal: path=%q temp=%t", db.path, db.temp)
	}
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
	source := db.path
	destination := filepath.Join(t.TempDir(), "proxy.db")
	existing, err := NewBoltWrapper(destination, nil)
	if err != nil {
		t.Fatalf("create existing destination: %v", err)
	}
	putMoveTestValue(t, existing, "stale")
	if err := existing.Update(func(tx *bolt.Tx) error {
		_, err := tx.CreateBucketIfNotExists([]byte(splitChangesCollectionName))
		return err
	}); err != nil {
		t.Fatalf("add proxy ownership evidence: %v", err)
	}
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
	requireMoveTestValue(t, db, "candidate")
	if db.path != source || !db.temp {
		t.Errorf("source ownership changed after rename failure: path=%q temp=%t", db.path, db.temp)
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

type moveToReopenLockControl struct {
	timeout         <-chan time.Time
	blockRename     chan struct{}
	timeoutObserved chan struct{}
	moveDone        chan struct{}
}

func moveToWithReopenLock(t *testing.T) (db *BoltDBWrapper, source, destination string, moveErr error) {
	t.Helper()
	db, source, destination, moveErr, helperErr := moveToWithReopenLockControlled(t, nil)
	if helperErr != nil {
		t.Error(helperErr)
	}
	return db, source, destination, moveErr
}

func moveToWithReopenLockControlled(t *testing.T, control *moveToReopenLockControl) (db *BoltDBWrapper, source, destination string, moveErr, helperErr error) {
	t.Helper()
	db = newMoveTestWrapper(t)
	putMoveTestValue(t, db, "candidate")
	source = db.path
	destination = filepath.Join(t.TempDir(), "proxy.db")
	timeout := func() <-chan time.Time { return time.After(4 * time.Second) }
	if control != nil {
		timeout = func() <-chan time.Time { return control.timeout }
	}

	var locked *bolt.DB
	lockReady := make(chan *bolt.DB, 1)
	originalRename := renameBoltFile
	renameBoltFile = func(oldPath, newPath string) error {
		if err := os.Rename(oldPath, newPath); err != nil {
			return err
		}
		if control != nil && control.blockRename != nil {
			<-control.blockRename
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
	done := make(chan struct{})
	if control != nil {
		control.moveDone = done
	}
	defer func() {
		if locked != nil {
			if err := locked.Close(); err != nil {
				t.Errorf("release replacement lock: %v", err)
			}
			locked = nil
		}
		<-done
		select {
		case competitor := <-lockReady:
			if err := competitor.Close(); err != nil {
				t.Errorf("release late replacement lock: %v", err)
			}
		default:
		}
		select {
		case moveErr = <-result:
		default:
		}
	}()
	go func() {
		defer close(done)
		result <- db.MoveTo(destination)
	}()
	select {
	case locked = <-lockReady:
	case moveErr = <-result:
		helperErr = fmt.Errorf("MoveTo returned before the replacement lock was ready: %v", moveErr)
		return db, source, destination, moveErr, helperErr
	case <-timeout():
		helperErr = errors.New("MoveTo did not acquire the replacement lock")
		if control != nil {
			close(control.timeoutObserved)
		}
		return db, source, destination, moveErr, helperErr
	}

	select {
	case moveErr = <-result:
	case <-timeout():
		helperErr = errors.New("MoveTo did not return while the replacement was locked")
		if err := locked.Close(); err != nil {
			t.Errorf("release replacement lock after timeout: %v", err)
		}
		locked = nil
		select {
		case moveErr = <-result:
		case <-timeout():
			helperErr = errors.Join(helperErr, errors.New("MoveTo did not return after releasing the replacement lock"))
		}
	}
	return db, source, destination, moveErr, helperErr
}

func TestMoveToReopenLockHelperDoesNotReturnBeforeMoveToCompletion(t *testing.T) {
	type helperOutcome struct {
		destination string
		helperErr   error
	}
	timeout := make(chan time.Time, 1)
	control := &moveToReopenLockControl{
		timeout:         timeout,
		blockRename:     make(chan struct{}),
		timeoutObserved: make(chan struct{}),
	}
	returned := make(chan helperOutcome, 1)
	release := sync.OnceFunc(func() { close(control.blockRename) })
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, _, destination, _, helperErr := moveToWithReopenLockControlled(t, control)
		returned <- helperOutcome{destination: destination, helperErr: helperErr}
	}()
	// Unblocks the helper when the test aborts early, so it cannot outlive the test.
	defer func() {
		release()
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			t.Error("helper did not finish after the rename hook was released")
		}
	}()
	timeout <- time.Now()
	select {
	case <-control.timeoutObserved:
	case <-time.After(10 * time.Second):
		t.Fatal("helper did not observe the controlled timeout")
	}

	var outcome helperOutcome
	returnedEarly := false
	select {
	case outcome = <-returned:
		returnedEarly = true
	case <-time.After(100 * time.Millisecond):
	}
	release()
	if !returnedEarly {
		outcome = <-returned
	}
	select {
	case <-control.moveDone:
	case <-time.After(time.Second):
		t.Fatal("MoveTo did not finish after the injected rename was released")
	}
	if returnedEarly {
		t.Error("helper returned while MoveTo was still running")
	}
	if outcome.helperErr == nil || !strings.Contains(outcome.helperErr.Error(), "did not acquire the replacement lock") {
		t.Errorf("helper error = %v, want controlled lock-acquisition timeout", outcome.helperErr)
	}
	reopened, err := bolt.Open(outcome.destination, 0o600, &bolt.Options{Timeout: 100 * time.Millisecond})
	if err != nil {
		t.Errorf("late competitor still holds the destination lock: %v", err)
	} else if err := reopened.Close(); err != nil {
		t.Errorf("close destination verification handle: %v", err)
	}
}

func TestSetLoggerIgnoresNil(t *testing.T) {
	db := newMoveTestWrapper(t)
	logger := &recordingMoveLogger{}
	db.SetLogger(logger)

	db.SetLogger(nil)

	if db.logger != logger {
		t.Errorf("logger = %v, want the previously set logger", db.logger)
	}
}

func TestMoveToSourceRemovalFailurePublishesDestination(t *testing.T) {
	db := newMoveTestWrapper(t)
	logger := &recordingMoveLogger{}
	db.SetLogger(logger)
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

	if err := db.MoveTo(destination); err != nil {
		t.Fatalf("MoveTo returned an error after publishing the destination: %v", err)
	}
	if len(logger.warnings) != 1 {
		t.Errorf("source removal warnings = %d, want 1: %v", len(logger.warnings), logger.warnings)
	} else if !strings.Contains(logger.warnings[0], "removing temporary boot database") {
		t.Errorf("source removal warning = %q, want cleanup context", logger.warnings[0])
	}
	requireMoveTestValue(t, db, "candidate")
	if db.path != destination || db.temp {
		t.Errorf("destination ownership was not published: path=%q temp=%t", db.path, db.temp)
	}
	if _, err := os.Stat(source); err != nil {
		t.Errorf("source removal obstruction no longer exists: %v", err)
	}
	if err := db.Discard(); err != nil {
		t.Errorf("Discard published destination: %v", err)
	}
	if _, err := os.Stat(source); err != nil {
		t.Errorf("Discard reclaimed the old source after destination publication: %v", err)
	}
	requireMoveDestinationCandidate(t, destination)
	if err := os.Remove(filepath.Join(source, "blocker")); err != nil {
		t.Fatalf("clear source removal obstruction: %v", err)
	}
	if err := os.Remove(source); err != nil {
		t.Fatalf("remove obsolete source directory: %v", err)
	}
}

func TestMoveToReopenFailureCleansBootSourceWithoutDestinationRollback(t *testing.T) {
	db, source, destination, moveErr := moveToWithReopenLock(t)
	if moveErr == nil {
		t.Error("MoveTo succeeded despite the reopen lock")
	}
	requireMoveTestValue(t, db, "candidate")
	if db.path != source || !db.temp {
		t.Errorf("source ownership changed after reopen failure: path=%q temp=%t", db.path, db.temp)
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

func TestProxyOwnershipEvidenceReadError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "closed.db")
	db, err := bolt.Open(path, 0o600, nil)
	if err != nil {
		t.Fatalf("open ownership fixture: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close ownership fixture: %v", err)
	}
	owned, err := proxyOwnershipEvidence(db)
	if !errors.Is(err, bolt.ErrDatabaseNotOpen) {
		t.Errorf("ownership read error = %v, want bolt.ErrDatabaseNotOpen", err)
	}
	if owned {
		t.Error("closed database reported proxy ownership")
	}
}

func TestMoveToSourceRecoveryFailureJoinsCause(t *testing.T) {
	db := newMoveTestWrapper(t)
	putMoveTestValue(t, db, "candidate")
	source := db.path
	destination := filepath.Join(t.TempDir(), "proxy.db")
	var competitor *bolt.DB
	originalRename := renameBoltFile
	renameBoltFile = func(oldPath, newPath string) error {
		if err := os.Rename(oldPath, newPath); err != nil {
			return err
		}
		var err error
		competitor, err = bolt.Open(newPath, 0o600, nil)
		if err != nil {
			return err
		}
		if err := os.Remove(source); err != nil {
			return err
		}
		return os.Mkdir(source, 0o700)
	}
	t.Cleanup(func() {
		renameBoltFile = originalRename
		if competitor != nil {
			_ = competitor.Close()
		}
	})

	err := db.MoveTo(destination)
	if !errors.Is(err, bolt.ErrTimeout) {
		t.Fatalf("MoveTo error = %v, want destination lock timeout", err)
	}
	if !strings.Contains(err.Error(), "reopening boot source database") {
		t.Errorf("MoveTo error = %q, want source recovery failure", err)
	}
	if competitor == nil {
		t.Fatal("rename hook did not lock the destination")
	}
	if err := competitor.Close(); err != nil {
		t.Errorf("release destination competitor: %v", err)
	}
	competitor = nil
	requireMoveDestinationCandidate(t, destination)
	if err := os.Remove(source); err != nil {
		t.Errorf("remove unusable source directory: %v", err)
	}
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

func TestMoveToLockTimeoutSaysInUse(t *testing.T) {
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

	err = db.MoveTo(destination)
	if err == nil {
		t.Fatal("MoveTo accepted a locked database")
	}
	if !strings.Contains(err.Error(), "in use") {
		t.Errorf("MoveTo error = %q, want in-use remedy", err)
	}
	if strings.Contains(err.Error(), "delete") {
		t.Errorf("MoveTo error = %q, must not suggest deleting a locked file", err)
	}
	if err := locked.Close(); err != nil {
		t.Fatalf("unlock destination: %v", err)
	}
	requireMoveTestValue(t, db, "candidate")
	requireNoMoveTempFiles(t, destination)
}

func TestDiscardNeverDeletesUserSuppliedSnapshot(t *testing.T) {
	seed := newMoveTestWrapper(t)
	putMoveTestValue(t, seed, "user")
	userPath := filepath.Join(t.TempDir(), "user.snapshot")
	if err := seed.MoveTo(userPath); err != nil {
		t.Fatalf("MoveTo user file: %v", err)
	}
	if err := seed.Discard(); err != nil {
		t.Fatalf("Discard seed: %v", err)
	}
	if _, err := os.Stat(userPath); err != nil {
		t.Fatalf("published snapshot removed by Discard: %v", err)
	}

	db, err := NewBoltWrapper(userPath, nil)
	if err != nil {
		t.Fatalf("open user snapshot: %v", err)
	}
	requireMoveTestValue(t, db, "user")
	if err := db.Discard(); err != nil {
		t.Fatalf("Discard user snapshot: %v", err)
	}
	if _, err := os.Stat(userPath); err != nil {
		t.Fatalf("user snapshot removed by Discard: %v", err)
	}
}

type recordingErrorLogger struct {
	logging.LoggerInterface
	errors []string
}

func (l *recordingErrorLogger) Error(msg ...interface{}) {
	l.errors = append(l.errors, fmt.Sprint(msg...))
}

func TestDecodeErrorsNameTheRecord(t *testing.T) {
	db := newMoveTestWrapper(t)
	logger := &recordingErrorLogger{LoggerInterface: logging.NewLogger(nil)}
	var record bytes.Buffer
	if err := gob.NewEncoder(&record).Encode(ChangesItem{Name: "damaged", JSON: "{secret"}); err != nil {
		t.Fatalf("encode: %v", err)
	}
	flags := NewSplitChangesCollection(db, logger)
	rbs := NewRBChangesCollection(db, logger)
	for _, bucket := range []string{splitChangesCollectionName, ruleBasedSegmentsChangesCollectionName} {
		if err := db.Update(func(tx *bolt.Tx) error {
			b, err := tx.CreateBucketIfNotExists([]byte(bucket))
			if err != nil {
				return err
			}
			if err := b.Put([]byte("garbage"), []byte("not a gob record")); err != nil {
				return err
			}
			return b.Put([]byte("damaged"), record.Bytes())
		}); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	if _, skipped, err := flags.FetchAllWithStats(); err != nil || skipped != 2 {
		t.Fatalf("flags: skipped=%d err=%v", skipped, err)
	}
	if _, skipped, err := rbs.FetchAllWithStats(); err != nil || skipped != 2 {
		t.Fatalf("rule-based segments: skipped=%d err=%v", skipped, err)
	}
	var named []string
	gobErrors := 0
	for _, msg := range logger.errors {
		if strings.HasPrefix(msg, "decode error: ") {
			gobErrors++
			continue
		}
		named = append(named, msg)
	}
	if gobErrors != 2 || len(named) != 2 {
		t.Fatalf("errors = %q", logger.errors)
	}
	for _, msg := range named {
		if !strings.Contains(msg, `"damaged"`) || strings.Contains(msg, "secret") {
			t.Errorf("log %q must name the record and omit its payload", msg)
		}
	}
}

func TestNewGeneratedBoltWrapperRemovesTheFileItCannotOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "generated.db")
	if err := os.WriteFile(path, []byte(strings.Repeat("not bolt", 2048)), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := NewGeneratedBoltWrapper(path); err == nil {
		t.Fatal("expected an open error")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("generated file must be removed, stat error = %v", err)
	}
}

func TestNewGeneratedBoltWrapperReportsCleanupFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "generated.db")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatalf("create invalid generated path: %v", err)
	}
	blocker := filepath.Join(path, "blocker")
	if err := os.WriteFile(blocker, []byte("keep"), 0o600); err != nil {
		t.Fatalf("prevent directory removal: %v", err)
	}

	_, err := NewGeneratedBoltWrapper(path)

	if err == nil || !strings.Contains(err.Error(), "also failed to remove") {
		t.Fatalf("NewGeneratedBoltWrapper error = %v, want cleanup failure context", err)
	}
	if _, statErr := os.Stat(blocker); statErr != nil {
		t.Errorf("cleanup failure fixture was removed: %v", statErr)
	}
}

func TestNewGeneratedBoltWrapperDiscardRemovesGeneratedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "generated.db")
	db, err := NewGeneratedBoltWrapper(path)
	if err != nil {
		t.Fatalf("NewGeneratedBoltWrapper: %v", err)
	}
	if !db.temp {
		t.Fatal("generated database must be owned by Discard")
	}
	if err := db.Discard(); err != nil {
		t.Fatalf("Discard: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("generated file remains after Discard: %v", err)
	}
}

func TestSaveAllAsReturnsBucketCreationError(t *testing.T) {
	db := newMoveTestWrapper(t)
	coll := &BoltDBCollectionWrapper{db: db, name: "", logger: logging.NewLogger(nil)}

	err := coll.SaveAllAs(nil)

	if !errors.Is(err, bolt.ErrBucketNameRequired) {
		t.Fatalf("SaveAllAs error = %v, want bolt.ErrBucketNameRequired", err)
	}
}
