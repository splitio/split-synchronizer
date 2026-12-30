package persistent

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/splitio/go-split-commons/v10/dtos"
	bolt "go.etcd.io/bbolt"
)

type postCommitLargeSegmentDB struct {
	DBWrapper
	err     error
	readErr error
	wrote   bool
}

func (d *postCommitLargeSegmentDB) Update(fn func(*bolt.Tx) error) error {
	if err := d.DBWrapper.Update(fn); err != nil {
		return err
	}
	d.wrote = true
	return d.err
}

func (d *postCommitLargeSegmentDB) View(fn func(*bolt.Tx) error) error {
	if d.readErr != nil && d.wrote {
		return d.readErr
	}
	return d.DBWrapper.View(fn)
}

type commitFailureLargeSegmentDB struct {
	*BoltDBWrapper
	callbackRan bool
}

func (d *commitFailureLargeSegmentDB) Update(fn func(*bolt.Tx) error) error {
	tx, err := d.wrapped.Begin(true)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		if rollbackErr := tx.Rollback(); rollbackErr != nil {
			return errors.Join(err, rollbackErr)
		}
		return err
	}
	d.callbackRan = true
	if err := tx.Rollback(); err != nil {
		return err
	}
	return tx.Commit()
}

type unknownOutcomeLargeSegmentDB struct {
	DBWrapper
	err error
}

func (d *unknownOutcomeLargeSegmentDB) Update(fn func(*bolt.Tx) error) error {
	if err := d.DBWrapper.Update(fn); err != nil {
		return err
	}
	if err := d.DBWrapper.Update(func(tx *bolt.Tx) error { return tx.DeleteBucket(largeSegmentsBucket) }); err != nil {
		return err
	}
	return d.err
}

func largeSegmentEntityForTest(t *testing.T, name string, cn int64, keys ...string) LargeSegmentEntity {
	t.Helper()
	definition := dtos.LargeSegmentRFDResponseDTO{
		Name:             name,
		NotificationType: "LS_NEW_DEFINITION",
		SpecVersion:      "1.0",
		ChangeNumber:     cn,
		RFD: &dtos.RFD{
			Data: dtos.Data{Format: 1, TotalKeys: int64(len(keys)), FileSize: 128, ExpiresAt: 9999999999999},
			Params: dtos.Params{
				Method:  http.MethodGet,
				URL:     "https://download.test/large.csv",
				Headers: http.Header{"X-Test": []string{"definition"}},
			},
		},
	}
	entity, err := NewLargeSegmentEntity(definition, dtos.LargeSegment{Name: name, Keys: keys, ChangeNumber: cn})
	if err != nil {
		t.Fatalf("constructing large segment entity: %v", err)
	}
	return entity
}

func openLargeSegmentStoreForTest(t *testing.T, path string) (*BoltDBWrapper, *LargeSegmentsStorage) {
	t.Helper()
	db, err := NewBoltWrapper(path, &bolt.Options{})
	if err != nil {
		t.Fatalf("opening bolt: %v", err)
	}
	store, err := NewLargeSegmentsStorage(db)
	if err != nil {
		_ = db.Discard()
		t.Fatalf("opening large segment store: %v", err)
	}
	return db, store
}

func reopenLargeSegmentStoreForTest(t *testing.T, db *BoltDBWrapper, path string) (*BoltDBWrapper, *LargeSegmentsStorage) {
	t.Helper()
	if err := db.Discard(); err != nil {
		t.Fatalf("closing bolt: %v", err)
	}
	return openLargeSegmentStoreForTest(t, path)
}

func TestLargeSegmentEntityAndCursorCommitOrRollbackAtomically(t *testing.T) {
	for _, step := range []largeSegmentWriteStep{largeSegmentEntityWrite, largeSegmentCursorWrite, largeSegmentCommit} {
		t.Run(string(step)+" rollback", func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "large.db")
			db, store := openLargeSegmentStoreForTest(t, path)
			previous := largeSegmentEntityForTest(t, "large", 10, "key-a", "key-b")
			if err := store.Commit(previous); err != nil {
				t.Fatalf("committing previous entity: %v", err)
			}

			injected := errors.New("injected " + string(step) + " failure")
			store.beforeWrite = func(actual largeSegmentWriteStep) error {
				if actual == step {
					return injected
				}
				return nil
			}
			candidate := largeSegmentEntityForTest(t, "large", 11, "key-new")
			if err := store.Commit(candidate); !errors.Is(err, injected) {
				t.Fatalf("commit error = %v, want injected failure", err)
			}
			assertLargeSegmentPair(t, store, previous)

			db, store = reopenLargeSegmentStoreForTest(t, db, path)
			defer func() { _ = db.Discard() }()
			assertLargeSegmentPair(t, store, previous)
		})
	}

	t.Run("real bolt commit failure rollback", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "large.db")
		db, store := openLargeSegmentStoreForTest(t, path)
		previous := largeSegmentEntityForTest(t, "large", 10, "key-a", "key-b")
		if err := store.Commit(previous); err != nil {
			t.Fatalf("committing previous entity: %v", err)
		}

		commitDB := &commitFailureLargeSegmentDB{BoltDBWrapper: db}
		store.db = commitDB
		candidate := largeSegmentEntityForTest(t, "large", 11, "key-new")
		err := store.Commit(candidate)
		if !errors.Is(err, bolt.ErrTxClosed) {
			t.Fatalf("commit error = %v, want real Bolt commit failure", err)
		}
		if !commitDB.callbackRan {
			t.Fatal("commit failure occurred before the write callback completed")
		}
		if errors.Is(err, ErrLargeSegmentCommitCommitted) || errors.Is(err, ErrLargeSegmentCommitUnknown) {
			t.Fatalf("rolled back commit was misclassified: %v", err)
		}
		if store.uncertain {
			t.Fatal("unchanged durable read-back left the store uncertain")
		}
		assertLargeSegmentPair(t, store, previous)

		db, store = reopenLargeSegmentStoreForTest(t, db, path)
		defer func() { _ = db.Discard() }()
		assertLargeSegmentPair(t, store, previous)
	})

	t.Run("commit", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "large.db")
		db, store := openLargeSegmentStoreForTest(t, path)
		previous := largeSegmentEntityForTest(t, "large", 10, "key-a")
		if err := store.Commit(previous); err != nil {
			t.Fatal(err)
		}
		candidate := largeSegmentEntityForTest(t, "large", 11, "key-b", "key-a")
		if err := store.Commit(candidate); err != nil {
			t.Fatalf("committing candidate: %v", err)
		}
		assertLargeSegmentPair(t, store, candidate)
		db, store = reopenLargeSegmentStoreForTest(t, db, path)
		defer func() { _ = db.Discard() }()
		assertLargeSegmentPair(t, store, candidate)
	})

	t.Run("empty page advances only its cursor", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "large.db")
		db, store := openLargeSegmentStoreForTest(t, path)
		large := largeSegmentEntityForTest(t, "large", 10, "key-a")
		other := largeSegmentEntityForTest(t, "other", 20, "key-other")
		if err := store.Commit(large); err != nil {
			t.Fatal(err)
		}
		if err := store.Commit(other); err != nil {
			t.Fatal(err)
		}
		if err := store.AdvanceCursor("large", 12); err != nil {
			t.Fatalf("advancing empty-page cursor: %v", err)
		}
		if got := store.ChangeNumber("large"); got != 12 {
			t.Fatalf("large cursor = %d, want 12", got)
		}
		if got := store.ChangeNumber("other"); got != 20 {
			t.Fatalf("other cursor = %d, want 20", got)
		}
		db, store = reopenLargeSegmentStoreForTest(t, db, path)
		defer func() { _ = db.Discard() }()
		got, err := store.Fetch("large")
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Keys(), []string{"key-a"}) {
			t.Fatalf("empty page changed membership: %v", got.Keys())
		}
		if got := store.ChangeNumber("large"); got != 12 {
			t.Fatalf("reopened large cursor = %d, want 12", got)
		}
		if got := store.ChangeNumber("other"); got != 20 {
			t.Fatalf("reopened other cursor = %d, want 20", got)
		}
	})

	for _, tc := range []struct {
		name       string
		cursorOnly bool
	}{
		{name: "unknown entity"},
		{name: "cursor-only pair", cursorOnly: true},
	} {
		t.Run("rejected cursor advance leaves "+tc.name+" unchanged", func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "large.db")
			db, store := openLargeSegmentStoreForTest(t, path)
			if tc.cursorOnly {
				if err := db.Update(func(tx *bolt.Tx) error {
					bucket, err := tx.CreateBucketIfNotExists(largeSegmentsBucket)
					if err != nil {
						return err
					}
					encodedCursor, err := encodeLargeSegmentCursor(5)
					if err != nil {
						return err
					}
					return bucket.Put(largeSegmentCursorKey("large"), encodedCursor)
				}); err != nil {
					t.Fatal(err)
				}
			}
			before, err := readLargeSegmentDurableState(db)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.AdvanceCursor("large", 12); !errors.Is(err, ErrorKeyNotFound) {
				t.Fatalf("advancing %s error = %v, want ErrorKeyNotFound", tc.name, err)
			}
			after, err := readLargeSegmentDurableState(db)
			if err != nil {
				t.Fatal(err)
			}
			if !before.equal(after) {
				t.Fatalf("rejected cursor advance changed durable state: before %#v, after %#v", before, after)
			}
			db, _ = reopenLargeSegmentStoreForTest(t, db, path)
			defer func() { _ = db.Discard() }()
			reopened, err := readLargeSegmentDurableState(db)
			if err != nil {
				t.Fatal(err)
			}
			if !before.equal(reopened) {
				t.Fatalf("reopen changed rejected cursor state: before %#v, reopened %#v", before, reopened)
			}
		})
	}

	t.Run("post-commit error reconciles committed pair", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "large.db")
		db, store := openLargeSegmentStoreForTest(t, path)
		previous := largeSegmentEntityForTest(t, "large", 10, "key-a")
		if err := store.Commit(previous); err != nil {
			t.Fatal(err)
		}
		candidate := largeSegmentEntityForTest(t, "large", 11, "key-b")
		injected := errors.New("post-commit transport failure")
		store.db = &postCommitLargeSegmentDB{DBWrapper: db, err: injected}
		if err := store.Commit(candidate); !errors.Is(err, ErrLargeSegmentCommitCommitted) || !errors.Is(err, injected) {
			t.Fatalf("post-commit error = %v, want explicit committed outcome", err)
		}
		assertLargeSegmentPair(t, store, candidate)
		db, store = reopenLargeSegmentStoreForTest(t, db, path)
		defer func() { _ = db.Discard() }()
		assertLargeSegmentPair(t, store, candidate)
	})

	t.Run("unmatched post-error state is unknown", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "large.db")
		db, store := openLargeSegmentStoreForTest(t, path)
		previous := largeSegmentEntityForTest(t, "large", 10, "key-a")
		if err := store.Commit(previous); err != nil {
			t.Fatal(err)
		}
		candidate := largeSegmentEntityForTest(t, "large", 11, "key-b")
		store.db = &unknownOutcomeLargeSegmentDB{DBWrapper: db, err: errors.New("ambiguous outcome")}
		if err := store.Commit(candidate); !errors.Is(err, ErrLargeSegmentCommitUnknown) {
			t.Fatalf("post-error state error = %v, want ErrLargeSegmentCommitUnknown", err)
		}
		if got := store.ChangeNumber("large"); got != 10 {
			t.Fatalf("unknown outcome advanced cached cursor to %d", got)
		}
		defer func() { _ = db.Discard() }()
	})

	t.Run("incremental writes read only the target pair", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "large.db")
		db, store := openLargeSegmentStoreForTest(t, path)
		defer func() { _ = db.Discard() }()
		large := largeSegmentEntityForTest(t, "large", 10, "key-a")
		other := largeSegmentEntityForTest(t, "other", 20, "key-other")
		if err := store.Commit(large); err != nil {
			t.Fatal(err)
		}
		if err := store.Commit(other); err != nil {
			t.Fatal(err)
		}
		var reads []string
		store.beforeRead = func(name string) { reads = append(reads, name) }
		candidate := largeSegmentEntityForTest(t, "large", 11, "key-new")
		if err := store.Commit(candidate); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(reads, []string{"large"}) {
			t.Fatalf("incremental commit read unrelated entity payloads: %v", reads)
		}
		reads = nil
		if err := store.AdvanceCursor("large", 12); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(reads, []string{"large"}) {
			t.Fatalf("cursor commit read unrelated entity payloads: %v", reads)
		}
		if got := store.ChangeNumber("other"); got != 20 {
			t.Fatalf("incremental writes changed unrelated cursor to %d", got)
		}
	})

	t.Run("missing bucket and key preserve error identities", func(t *testing.T) {
		db, store := openLargeSegmentStoreForTest(t, filepath.Join(t.TempDir(), "large.db"))
		defer func() { _ = db.Discard() }()
		if _, err := store.Fetch("missing"); !errors.Is(err, ErrorBucketNotFound) {
			t.Fatalf("missing bucket error = %v, want ErrorBucketNotFound", err)
		}
		if err := store.Commit(largeSegmentEntityForTest(t, "large", 10, "key-a")); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Fetch("missing"); !errors.Is(err, ErrorKeyNotFound) {
			t.Fatalf("missing key error = %v, want ErrorKeyNotFound", err)
		}
	})

	t.Run("stale entity and cursor writes preserve the current pair", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "large.db")
		db, store := openLargeSegmentStoreForTest(t, path)
		previous := largeSegmentEntityForTest(t, "large", 10, "key-a")
		if err := store.Commit(previous); err != nil {
			t.Fatal(err)
		}
		if err := store.Commit(largeSegmentEntityForTest(t, "large", 9, "key-stale")); !errors.Is(err, ErrLargeSegmentStaleCursor) {
			t.Fatalf("stale entity error = %v, want ErrLargeSegmentStaleCursor", err)
		}
		if err := store.AdvanceCursor("large", 9); !errors.Is(err, ErrLargeSegmentStaleCursor) {
			t.Fatalf("stale cursor error = %v, want ErrLargeSegmentStaleCursor", err)
		}
		assertLargeSegmentPair(t, store, previous)
		db, store = reopenLargeSegmentStoreForTest(t, db, path)
		defer func() { _ = db.Discard() }()
		assertLargeSegmentPair(t, store, previous)
	})

	t.Run("pair joins caller transaction", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "large.db")
		db, store := openLargeSegmentStoreForTest(t, path)
		previous := largeSegmentEntityForTest(t, "large", 10, "key-a")
		if err := store.Commit(previous); err != nil {
			t.Fatal(err)
		}
		candidate := largeSegmentEntityForTest(t, "large", 11, "key-b")
		injected := errors.New("rollback enclosing M3")
		if err := db.Update(func(tx *bolt.Tx) error {
			if err := WriteLargeSegmentEntityAndCursorTx(tx, candidate); err != nil {
				return err
			}
			bucket, err := tx.CreateBucketIfNotExists([]byte("OTHER_M3_STORE"))
			if err != nil {
				return err
			}
			if err := bucket.Put([]byte("candidate"), []byte("written")); err != nil {
				return err
			}
			return injected
		}); !errors.Is(err, injected) {
			t.Fatalf("enclosing rollback error = %v", err)
		}
		assertLargeSegmentPair(t, store, previous)
		if err := db.View(func(tx *bolt.Tx) error {
			if tx.Bucket([]byte("OTHER_M3_STORE")) != nil {
				t.Fatal("enclosing rollback retained the other store")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.Update(func(tx *bolt.Tx) error { return WriteLargeSegmentEntityAndCursorTx(tx, candidate) }); err != nil {
			t.Fatalf("writing pair in caller transaction: %v", err)
		}
		db, store = reopenLargeSegmentStoreForTest(t, db, path)
		defer func() { _ = db.Discard() }()
		assertLargeSegmentPair(t, store, candidate)
	})
}

func TestLargeSegmentCursorOnlyStartup(t *testing.T) {
	t.Run("real constructor loads exact detached cursors", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "large.db")
		db, store := openLargeSegmentStoreForTest(t, path)
		large := largeSegmentEntityForTest(t, "large", 10, "key-a")
		other := largeSegmentEntityForTest(t, "other", 20, "key-other")
		if err := store.ReplaceAll([]LargeSegmentEntity{other, large}); err != nil {
			t.Fatal(err)
		}
		db, store = reopenLargeSegmentStoreForTest(t, db, path)
		defer func() { _ = db.Discard() }()
		want := map[string]int64{"large": 10, "other": 20}
		for name, cursor := range want {
			if got := store.ChangeNumber(name); got != cursor {
				t.Fatalf("reopened cursor %q = %d, want %d", name, got, cursor)
			}
		}
		var cursors map[string]int64
		cursors, err := readLargeSegmentDurableCursors(db)
		if err != nil {
			t.Fatalf("reading cursor-only state: %v", err)
		}
		if !reflect.DeepEqual(cursors, want) {
			t.Fatalf("cursor-only state = %v, want %v", cursors, want)
		}
		cursors["large"] = 999
		delete(cursors, "other")
		if got := store.ChangeNumber("large"); got != 10 {
			t.Fatalf("mutating reader result changed constructor cursor to %d", got)
		}
		again, err := readLargeSegmentDurableCursors(db)
		if err != nil || !reflect.DeepEqual(again, want) {
			t.Fatalf("cursor-only result was not detached: %v, %v", again, err)
		}
	})

	t.Run("corrupt cursor length still fails startup", func(t *testing.T) {
		db, _ := openLargeSegmentStoreForTest(t, filepath.Join(t.TempDir(), "large.db"))
		defer func() { _ = db.Discard() }()
		if err := db.Update(func(tx *bolt.Tx) error {
			bucket, err := tx.CreateBucketIfNotExists(largeSegmentsBucket)
			if err != nil {
				return err
			}
			return bucket.Put(largeSegmentCursorKey("large"), []byte{1})
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := NewLargeSegmentsStorage(db); err == nil || !strings.Contains(err.Error(), "large segment cursor record is corrupt") {
			t.Fatalf("startup error = %v, want corrupt cursor length", err)
		}
	})

	t.Run("cursor decode keeps its cause", func(t *testing.T) {
		if _, err := decodeLargeSegmentCursor([]byte{1}); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("cursor decode error = %v, want io.ErrUnexpectedEOF", err)
		}
	})

	t.Run("unknown record still fails startup", func(t *testing.T) {
		db, _ := openLargeSegmentStoreForTest(t, filepath.Join(t.TempDir(), "large.db"))
		defer func() { _ = db.Discard() }()
		if err := db.Update(func(tx *bolt.Tx) error {
			bucket, err := tx.CreateBucketIfNotExists(largeSegmentsBucket)
			if err != nil {
				return err
			}
			return bucket.Put([]byte("UNKNOWN_RECORD"), []byte("value"))
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := NewLargeSegmentsStorage(db); err == nil || !strings.Contains(err.Error(), "unknown record") {
			t.Fatalf("startup error = %v, want unknown record rejection", err)
		}
	})
}

func TestLargeSegmentReplaceAllBoundedOutcomeComparison(t *testing.T) {
	assertDigests := func(t *testing.T, state largeSegmentDurableState, want []LargeSegmentEntity) {
		t.Helper()
		digests := state.entities
		if len(digests) != len(want) {
			t.Fatalf("digest count = %d, want %d", len(digests), len(want))
		}
		for _, entity := range want {
			_, encoded, err := prepareLargeSegmentEntity(entity)
			if err != nil {
				t.Fatal(err)
			}
			digest, ok := digests[entity.Name()]
			if !ok {
				t.Fatalf("missing digest for %q", entity.Name())
			}
			if len(digest) != sha256.Size {
				t.Fatalf("digest size = %d, want %d", len(digest), sha256.Size)
			}
			if wantDigest := largeSegmentEntityDigest(sha256.Sum256(encoded)); digest != wantDigest {
				t.Fatalf("digest for %q does not match its entity encoding", entity.Name())
			}
		}
	}
	previous := func(t *testing.T) []LargeSegmentEntity {
		return []LargeSegmentEntity{
			largeSegmentEntityForTest(t, "large", 10, "key-a", "key-b"),
			largeSegmentEntityForTest(t, "other", 20, "key-other"),
		}
	}
	candidate := func(t *testing.T) []LargeSegmentEntity {
		return []LargeSegmentEntity{
			largeSegmentEntityForTest(t, "large", 11, "key-new"),
			largeSegmentEntityForTest(t, "other", 21, "key-other-new"),
		}
	}
	assertGeneration := func(t *testing.T, store *LargeSegmentsStorage, want []LargeSegmentEntity) {
		t.Helper()
		for _, entity := range want {
			assertLargeSegmentPair(t, store, entity)
		}
	}

	for _, step := range []largeSegmentWriteStep{largeSegmentEntityWrite, largeSegmentCursorWrite, largeSegmentCommit} {
		t.Run("after equals before at "+string(step), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "large.db")
			db, store := openLargeSegmentStoreForTest(t, path)
			before := previous(t)
			if err := store.ReplaceAll(before); err != nil {
				t.Fatal(err)
			}
			injected := errors.New("injected replacement failure")
			store.beforeWrite = func(actual largeSegmentWriteStep) error {
				if actual == step {
					return injected
				}
				return nil
			}
			err := store.ReplaceAll(candidate(t))
			if !errors.Is(err, injected) || errors.Is(err, ErrLargeSegmentCommitCommitted) || errors.Is(err, ErrLargeSegmentCommitUnknown) {
				t.Fatalf("replacement error = %v, want original write error only", err)
			}
			assertGeneration(t, store, before)
			state, err := readLargeSegmentDurableState(db)
			if err != nil {
				t.Fatal(err)
			}
			assertDigests(t, state, before)
			db, store = reopenLargeSegmentStoreForTest(t, db, path)
			defer func() { _ = db.Discard() }()
			assertGeneration(t, store, before)
		})
	}

	t.Run("after equals desired", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "large.db")
		db, store := openLargeSegmentStoreForTest(t, path)
		if err := store.ReplaceAll(previous(t)); err != nil {
			t.Fatal(err)
		}
		desired := candidate(t)
		injected := errors.New("post-commit replacement failure")
		store.db = &postCommitLargeSegmentDB{DBWrapper: db, err: injected}
		err := store.ReplaceAll(desired)
		if !errors.Is(err, ErrLargeSegmentCommitCommitted) || !errors.Is(err, injected) || errors.Is(err, ErrLargeSegmentCommitUnknown) {
			t.Fatalf("replacement error = %v, want committed outcome", err)
		}
		assertGeneration(t, store, desired)
		state, err := readLargeSegmentDurableState(db)
		if err != nil {
			t.Fatal(err)
		}
		assertDigests(t, state, desired)
		db, store = reopenLargeSegmentStoreForTest(t, db, path)
		defer func() { _ = db.Discard() }()
		assertGeneration(t, store, desired)
	})

	t.Run("after matches neither", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "large.db")
		db, store := openLargeSegmentStoreForTest(t, path)
		before := previous(t)
		if err := store.ReplaceAll(before); err != nil {
			t.Fatal(err)
		}
		injected := errors.New("unmatched replacement failure")
		store.db = &unknownOutcomeLargeSegmentDB{DBWrapper: db, err: injected}
		err := store.ReplaceAll(candidate(t))
		if !errors.Is(err, ErrLargeSegmentCommitUnknown) || !errors.Is(err, injected) || errors.Is(err, ErrLargeSegmentCommitCommitted) {
			t.Fatalf("replacement error = %v, want unknown outcome", err)
		}
		for _, entity := range before {
			if got := store.ChangeNumber(entity.Name()); got != entity.ChangeNumber() {
				t.Fatalf("unknown outcome changed cached cursor %q to %d", entity.Name(), got)
			}
		}
		state, err := readLargeSegmentDurableState(db)
		if err != nil {
			t.Fatal(err)
		}
		assertDigests(t, state, nil)
		db, store = reopenLargeSegmentStoreForTest(t, db, path)
		defer func() { _ = db.Discard() }()
		entities, err := store.FetchAll()
		if err != nil || len(entities) != 0 || len(store.cursors) != 0 {
			t.Fatalf("reopen did not preserve empty durable state: entities %v, cursors %v, error %v", entities, store.cursors, err)
		}
	})

	t.Run("single pair uses the same digest representation", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "large.db")
		db, store := openLargeSegmentStoreForTest(t, path)
		previous := largeSegmentEntityForTest(t, "large", 10, "key-a")
		if err := store.Commit(previous); err != nil {
			t.Fatal(err)
		}
		desired := largeSegmentEntityForTest(t, "large", 11, "key-new")
		injected := errors.New("post-commit pair failure")
		store.db = &postCommitLargeSegmentDB{DBWrapper: db, err: injected}
		if err := store.Commit(desired); !errors.Is(err, ErrLargeSegmentCommitCommitted) || !errors.Is(err, injected) {
			t.Fatalf("pair commit error = %v, want committed outcome", err)
		}
		state, err := readLargeSegmentPairState(db, nil, "large")
		if err != nil {
			t.Fatal(err)
		}
		assertDigests(t, state, []LargeSegmentEntity{desired})
		assertLargeSegmentPair(t, store, desired)
		db, store = reopenLargeSegmentStoreForTest(t, db, path)
		defer func() { _ = db.Discard() }()
		assertLargeSegmentPair(t, store, desired)
	})
}

func TestLargeSegmentPrepareKeepsEntityEncodingPairs(t *testing.T) {
	entities := []LargeSegmentEntity{
		largeSegmentEntityForTest(t, "other", 20, "key-other-b", "key-other-a"),
		largeSegmentEntityForTest(t, "large", 10, "key-b", "key-a"),
		largeSegmentEntityForTest(t, "middle", 15, "key-middle"),
	}
	prepared, encoded, err := prepareLargeSegmentEntities(entities)
	if err != nil {
		t.Fatal(err)
	}
	wantNames := []string{"large", "middle", "other"}
	if len(prepared) != len(encoded) || len(prepared) != len(wantNames) {
		t.Fatalf("prepared lengths = %d and %d, want %d", len(prepared), len(encoded), len(wantNames))
	}
	for idx := range prepared {
		if prepared[idx].Name() != wantNames[idx] {
			t.Fatalf("prepared name %d = %q, want %q", idx, prepared[idx].Name(), wantNames[idx])
		}
		var decoded LargeSegmentEntity
		if err := json.Unmarshal(encoded[idx], &decoded); err != nil {
			t.Fatalf("decoding retained encoding %d: %v", idx, err)
		}
		if !reflect.DeepEqual(decoded, prepared[idx]) {
			t.Fatalf("encoding/entity pair %d differs: decoded %#v, prepared %#v", idx, decoded, prepared[idx])
		}
	}

	path := filepath.Join(t.TempDir(), "large.db")
	db, store := openLargeSegmentStoreForTest(t, path)
	if err := store.ReplaceAll(entities); err != nil {
		t.Fatal(err)
	}
	fetched, err := store.FetchAll()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fetched, prepared) {
		t.Fatalf("FetchAll did not retain deterministic entity/encoding pairs: got %#v, want %#v", fetched, prepared)
	}
	fetched[0].Membership[0] = "mutated"
	fetched[0].RFDResponse.Name = "mutated"
	fetchedAgain, err := store.FetchAll()
	if err != nil || !reflect.DeepEqual(fetchedAgain, prepared) {
		t.Fatalf("FetchAll result was not detached: got %#v, error %v", fetchedAgain, err)
	}

	before, err := readLargeSegmentDurableState(db)
	if err != nil {
		t.Fatal(err)
	}
	beforeCursors := cloneLargeSegmentCursors(store.cursors)
	duplicate := []LargeSegmentEntity{
		largeSegmentEntityForTest(t, "large", 30, "key-new"),
		largeSegmentEntityForTest(t, "large", 31, "key-duplicate"),
	}
	if err := store.ReplaceAll(duplicate); err == nil || !strings.Contains(err.Error(), "duplicate large segment") {
		t.Fatalf("duplicate replacement error = %v", err)
	}
	after, err := readLargeSegmentDurableState(db)
	if err != nil {
		t.Fatal(err)
	}
	if !before.equal(after) || !reflect.DeepEqual(beforeCursors, store.cursors) {
		t.Fatal("duplicate replacement mutated durable or cached state")
	}
	db, store = reopenLargeSegmentStoreForTest(t, db, path)
	defer func() { _ = db.Discard() }()
	for _, entity := range prepared {
		assertLargeSegmentPair(t, store, entity)
	}
}

func TestLargeSegmentDecodeErrorsNameSegment(t *testing.T) {
	const (
		durableKey       = "durable-key-unique"
		membershipMarker = "member-secret"
		rfdMarker        = "https://rfd-secret.test/large.csv"
	)
	malformed := []byte(`{"definition":{"name":"embedded-name","rfd":{"params":{"url":"` + rfdMarker + `"}}},"keys":["` + membershipMarker + `"],`)
	validInvalidEntity := largeSegmentEntityForTest(t, "embedded-name", 10, membershipMarker)
	validInvalidEntity.RFDResponse.SpecVersion = "2.0"
	validInvalidEntity.RFDResponse.RFD.Params.URL = rfdMarker
	invalid, err := json.Marshal(validInvalidEntity)
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := json.Marshal(largeSegmentEntityForTest(t, "embedded-name", 10, membershipMarker))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		encoded []byte
	}{
		{name: "malformed JSON", encoded: malformed},
		{name: "validation failure", encoded: invalid},
		{name: "foreign key", encoded: foreign},
	} {
		for _, reopen := range []bool{false, true} {
			for _, operation := range []string{"Fetch", "FetchAll", "ReconcileDurableState"} {
				name := tc.name + "/" + operation
				if reopen {
					name += "/after reopen"
				}
				t.Run(name, func(t *testing.T) {
					path := filepath.Join(t.TempDir(), "large.db")
					db, store := openLargeSegmentStoreForTest(t, path)
					if err := db.Update(func(tx *bolt.Tx) error {
						bucket, err := tx.CreateBucketIfNotExists(largeSegmentsBucket)
						if err != nil {
							return err
						}
						return bucket.Put(largeSegmentEntityKey(durableKey), tc.encoded)
					}); err != nil {
						t.Fatal(err)
					}
					if reopen {
						db, store = reopenLargeSegmentStoreForTest(t, db, path)
					}
					defer func() { _ = db.Discard() }()
					var err error
					switch operation {
					case "Fetch":
						_, err = store.Fetch(durableKey)
					case "FetchAll":
						_, err = store.FetchAll()
					case "ReconcileDurableState":
						err = store.ReconcileDurableState()
					}
					if err == nil || !strings.Contains(err.Error(), durableKey) {
						t.Fatalf("%s error = %v, want durable key %q", operation, err, durableKey)
					}
					if tc.name == "malformed JSON" {
						var syntaxErr *json.SyntaxError
						if !errors.As(err, &syntaxErr) {
							t.Fatalf("%s error = %v, want wrapped *json.SyntaxError", operation, err)
						}
					} else if tc.name == "foreign key" {
						if !strings.Contains(err.Error(), "another segment's key") {
							t.Fatalf("%s error = %v, want key mismatch cause", operation, err)
						}
					} else if !strings.Contains(err.Error(), "unsupported large segment spec") {
						t.Fatalf("%s error = %v, want validation cause", operation, err)
					}
					for _, forbidden := range []string{string(tc.encoded), membershipMarker, rfdMarker} {
						if strings.Contains(err.Error(), forbidden) {
							t.Fatalf("%s error exposed stored content %q: %v", operation, forbidden, err)
						}
					}
				})
			}
		}
	}
}

func TestLargeSegmentUnknownOutcomeRequiresReconcile(t *testing.T) {
	for _, outcome := range []string{"unmatched", "read-back unknown"} {
		t.Run(outcome, func(t *testing.T) {
			const durableKey = "durable-key-unique"
			path := filepath.Join(t.TempDir(), "large.db")
			db, store := openLargeSegmentStoreForTest(t, path)
			previous := []LargeSegmentEntity{
				largeSegmentEntityForTest(t, durableKey, 10, "key-a"),
				largeSegmentEntityForTest(t, "other", 20, "key-other"),
			}
			if err := store.ReplaceAll(previous); err != nil {
				t.Fatal(err)
			}
			desired := []LargeSegmentEntity{
				largeSegmentEntityForTest(t, durableKey, 11, "key-new"),
				largeSegmentEntityForTest(t, "other", 21, "key-other-new"),
			}
			writeErr := errors.New("injected write failure")
			readErr := errors.New("injected read-back failure")
			if outcome == "unmatched" {
				store.db = &unknownOutcomeLargeSegmentDB{DBWrapper: db, err: writeErr}
			} else {
				store.db = &postCommitLargeSegmentDB{DBWrapper: db, err: writeErr, readErr: readErr}
			}
			err := store.ReplaceAll(desired)
			if !errors.Is(err, ErrLargeSegmentCommitUnknown) || !errors.Is(err, writeErr) {
				t.Fatalf("replacement error = %v, want joined unknown and write causes", err)
			}
			if outcome == "read-back unknown" && !errors.Is(err, readErr) {
				t.Fatalf("replacement error = %v, want joined read-back cause", err)
			}
			for _, entity := range previous {
				if got := store.ChangeNumber(entity.Name()); got != entity.ChangeNumber() {
					t.Fatalf("unknown outcome changed cached cursor %q to %d", entity.Name(), got)
				}
			}
			beforeBlocked, err := readLargeSegmentDurableState(db)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Commit(desired[0]); !errors.Is(err, ErrLargeSegmentCommitUnknown) {
				t.Fatalf("Commit after unknown outcome = %v", err)
			}
			if err := store.AdvanceCursor(durableKey, 12); !errors.Is(err, ErrLargeSegmentCommitUnknown) {
				t.Fatalf("AdvanceCursor after unknown outcome = %v", err)
			}
			if err := store.ReplaceAll(desired); !errors.Is(err, ErrLargeSegmentCommitUnknown) {
				t.Fatalf("ReplaceAll after unknown outcome = %v", err)
			}
			afterBlocked, err := readLargeSegmentDurableState(db)
			if err != nil || !beforeBlocked.equal(afterBlocked) {
				t.Fatalf("blocked writers changed durable state: %v", err)
			}

			store.db = db
			corrupt := []byte(`{"definition":{"name":"embedded-name","rfd":{"params":{"url":"https://rfd-secret.test/large.csv"}}},"keys":["member-secret"],`)
			if err := db.Update(func(tx *bolt.Tx) error {
				bucket, err := tx.CreateBucketIfNotExists(largeSegmentsBucket)
				if err != nil {
					return err
				}
				return bucket.Put(largeSegmentEntityKey(durableKey), corrupt)
			}); err != nil {
				t.Fatal(err)
			}
			if err := store.ReconcileDurableState(); err == nil || !strings.Contains(err.Error(), durableKey) {
				t.Fatalf("failed reconciliation error = %v, want durable key", err)
			} else if strings.Contains(err.Error(), string(corrupt)) || strings.Contains(err.Error(), "member-secret") || strings.Contains(err.Error(), "https://rfd-secret.test/large.csv") {
				t.Fatalf("failed reconciliation exposed stored contents: %v", err)
			}
			for _, entity := range previous {
				if got := store.ChangeNumber(entity.Name()); got != entity.ChangeNumber() {
					t.Fatalf("failed reconciliation changed cached cursor %q to %d", entity.Name(), got)
				}
			}
			if err := store.Commit(desired[0]); !errors.Is(err, ErrLargeSegmentCommitUnknown) {
				t.Fatalf("failed reconciliation cleared writer block: %v", err)
			}

			prepared, encoded, err := prepareLargeSegmentEntities(desired)
			if err != nil {
				t.Fatal(err)
			}
			reconciledCursors := make(map[string]int64, len(prepared))
			for _, entity := range prepared {
				reconciledCursors[entity.Name()] = entity.ChangeNumber()
			}
			if err := db.Update(func(tx *bolt.Tx) error {
				return writeLargeSegmentGenerationTx(tx, prepared, encoded, reconciledCursors, nil)
			}); err != nil {
				t.Fatal(err)
			}
			if err := store.ReconcileDurableState(); err != nil {
				t.Fatalf("successful reconciliation: %v", err)
			}
			for _, entity := range desired {
				assertLargeSegmentPair(t, store, entity)
			}
			if err := store.AdvanceCursor(durableKey, desired[0].ChangeNumber()+1); err != nil {
				t.Fatalf("write after successful reconciliation: %v", err)
			}
			if got := store.ChangeNumber(durableKey); got != desired[0].ChangeNumber()+1 {
				t.Fatalf("cursor after reconciliation and write = %d", got)
			}
			db, store = reopenLargeSegmentStoreForTest(t, db, path)
			defer func() { _ = db.Discard() }()
			if got := store.ChangeNumber(durableKey); got != desired[0].ChangeNumber()+1 {
				t.Fatalf("reopened cursor after reconciliation and write = %d", got)
			}
		})
	}
}

func TestLargeSegmentReconcileRejectsInvalidPairs(t *testing.T) {
	putCursor := func(tx *bolt.Tx, name string, cursor int64) error {
		encoded, err := encodeLargeSegmentCursor(cursor)
		if err != nil {
			return err
		}
		return tx.Bucket(largeSegmentsBucket).Put(largeSegmentCursorKey(name), encoded)
	}
	for _, tc := range []struct {
		name        string
		mutate      func(*bolt.Tx) error
		wantSegment string
	}{
		{name: "missing cursor", mutate: func(tx *bolt.Tx) error {
			return tx.Bucket(largeSegmentsBucket).Delete(largeSegmentCursorKey("large"))
		}, wantSegment: "large"},
		{name: "extra cursor", mutate: func(tx *bolt.Tx) error {
			return putCursor(tx, "orphan", 11)
		}, wantSegment: "orphan"},
		{name: "negative cursor", mutate: func(tx *bolt.Tx) error {
			return putCursor(tx, "large", -2)
		}, wantSegment: "large"},
		{name: "cursor behind definition", mutate: func(tx *bolt.Tx) error {
			return putCursor(tx, "large", 10)
		}, wantSegment: "large"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, store := openLargeSegmentStoreForTest(t, filepath.Join(t.TempDir(), "large.db"))
			defer func() { _ = db.Discard() }()
			entity := largeSegmentEntityForTest(t, "large", 11, "key-new")
			if err := store.ReplaceAll([]LargeSegmentEntity{entity}); err != nil {
				t.Fatal(err)
			}
			if err := db.Update(tc.mutate); err != nil {
				t.Fatal(err)
			}
			store.uncertain = true
			err := store.ReconcileDurableState()
			if err == nil || !strings.Contains(err.Error(), tc.wantSegment) {
				t.Fatalf("reconciliation error = %v, want segment %q", err, tc.wantSegment)
			}
			if !store.uncertain {
				t.Fatal("failed reconciliation cleared the writer block")
			}
			if got := store.ChangeNumber("large"); got != 11 {
				t.Fatalf("failed reconciliation changed cached cursor to %d", got)
			}
			if err := store.AdvanceCursor("large", 12); !errors.Is(err, ErrLargeSegmentCommitUnknown) {
				t.Fatalf("write after failed reconciliation = %v, want unknown-outcome block", err)
			}
		})
	}
}

func assertLargeSegmentPair(t *testing.T, store *LargeSegmentsStorage, want LargeSegmentEntity) {
	t.Helper()
	got, err := store.Fetch(want.Name())
	if err != nil {
		t.Fatalf("fetching large segment: %v", err)
	}
	if cursor := store.ChangeNumber(want.Name()); cursor != want.ChangeNumber() {
		t.Fatalf("cursor = %d, want %d", cursor, want.ChangeNumber())
	}
	if !reflect.DeepEqual(got.Keys(), want.Keys()) {
		t.Fatalf("membership = %v, want %v", got.Keys(), want.Keys())
	}
	if got.Definition().RFD == nil || got.Definition().RFD.Params.URL != "https://download.test/large.csv" {
		t.Fatalf("RFD was not persisted with membership: %+v", got.Definition())
	}
}

func TestLargeSegmentsReplaceAllEffectiveCursorAtomicity(t *testing.T) {
	previous := func(t *testing.T) []LargeSegmentEntity {
		return []LargeSegmentEntity{
			largeSegmentEntityForTest(t, "large", 10, "key-a", "key-b"),
			largeSegmentEntityForTest(t, "other", 20, "key-other"),
		}
	}
	candidate := func(t *testing.T) []LargeSegmentEntity {
		return []LargeSegmentEntity{
			largeSegmentEntityForTest(t, "large", 11, "key-new"),
			largeSegmentEntityForTest(t, "other", 21, "key-other-new"),
		}
	}
	previousCursors := map[string]int64{"large": 12, "other": 22}
	desiredCursors := map[string]int64{"large": 12, "other": 23}
	seed := func(t *testing.T, store *LargeSegmentsStorage) {
		t.Helper()
		if err := store.ReplaceAll(previous(t)); err != nil {
			t.Fatal(err)
		}
		for name, cursor := range previousCursors {
			if err := store.AdvanceCursor(name, cursor); err != nil {
				t.Fatal(err)
			}
		}
	}
	assertPair := func(t *testing.T, store *LargeSegmentsStorage, want LargeSegmentEntity, cursor int64) {
		t.Helper()
		got, err := store.Fetch(want.Name())
		if err != nil || !reflect.DeepEqual(got, want) || store.ChangeNumber(want.Name()) != cursor {
			t.Fatalf("pair %q differs: entity=%+v cursor=%d wantCursor=%d err=%v", want.Name(), got, store.ChangeNumber(want.Name()), cursor, err)
		}
	}
	assertGeneration := func(t *testing.T, store *LargeSegmentsStorage, entities []LargeSegmentEntity, cursors map[string]int64) {
		t.Helper()
		all, err := store.FetchAll()
		if err != nil || len(all) != len(entities) {
			t.Fatalf("generation size = %d, want %d, err=%v", len(all), len(entities), err)
		}
		for _, entity := range entities {
			assertPair(t, store, entity, cursors[entity.Name()])
		}
	}

	for _, step := range []largeSegmentWriteStep{largeSegmentEntityWrite, largeSegmentCursorWrite, largeSegmentCommit} {
		t.Run("rollback at "+string(step), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "large.db")
			db, store := openLargeSegmentStoreForTest(t, path)
			seed(t, store)
			injected := errors.New("injected effective replacement failure")
			store.beforeWrite = func(actual largeSegmentWriteStep) error {
				if actual == step {
					return injected
				}
				return nil
			}
			err := store.ReplaceAllWithCursors(candidate(t), desiredCursors)
			if !errors.Is(err, injected) || errors.Is(err, ErrLargeSegmentCommitCommitted) || errors.Is(err, ErrLargeSegmentCommitUnknown) {
				t.Fatalf("rollback error = %v, want original identity only", err)
			}
			assertGeneration(t, store, previous(t), previousCursors)
			db, store = reopenLargeSegmentStoreForTest(t, db, path)
			defer func() { _ = db.Discard() }()
			assertGeneration(t, store, previous(t), previousCursors)
		})
	}

	t.Run("post-commit committed read-back", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "large.db")
		db, store := openLargeSegmentStoreForTest(t, path)
		seed(t, store)
		injected := errors.New("injected effective post-commit failure")
		store.db = &postCommitLargeSegmentDB{DBWrapper: db, err: injected}
		err := store.ReplaceAllWithCursors(candidate(t), desiredCursors)
		if !errors.Is(err, ErrLargeSegmentCommitCommitted) || !errors.Is(err, injected) || errors.Is(err, ErrLargeSegmentCommitUnknown) {
			t.Fatalf("committed error = %v, want committed and original identities", err)
		}
		assertGeneration(t, store, candidate(t), desiredCursors)
		db, store = reopenLargeSegmentStoreForTest(t, db, path)
		defer func() { _ = db.Discard() }()
		assertGeneration(t, store, candidate(t), desiredCursors)
	})

	for _, outcome := range []string{"mismatched", "read-back unknown"} {
		t.Run(outcome, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "large.db")
			db, store := openLargeSegmentStoreForTest(t, path)
			seed(t, store)
			writeErr := errors.New("injected effective write failure")
			readErr := errors.New("injected effective read-back failure")
			if outcome == "mismatched" {
				store.db = &unknownOutcomeLargeSegmentDB{DBWrapper: db, err: writeErr}
			} else {
				store.db = &postCommitLargeSegmentDB{DBWrapper: db, err: writeErr, readErr: readErr}
			}
			err := store.ReplaceAllWithCursors(candidate(t), desiredCursors)
			if !errors.Is(err, ErrLargeSegmentCommitUnknown) || !errors.Is(err, writeErr) || errors.Is(err, ErrLargeSegmentCommitCommitted) {
				t.Fatalf("unknown error = %v, want unknown and original identities", err)
			}
			if outcome == "read-back unknown" && !errors.Is(err, readErr) {
				t.Fatalf("unknown error = %v, want joined read-back identity", err)
			}
			for _, entity := range previous(t) {
				if got := store.ChangeNumber(entity.Name()); got != previousCursors[entity.Name()] {
					t.Fatalf("unknown outcome published cursor %q = %d, want cached %d", entity.Name(), got, previousCursors[entity.Name()])
				}
			}
			if err := store.ReplaceAllWithCursors(candidate(t), desiredCursors); !errors.Is(err, ErrLargeSegmentCommitUnknown) {
				t.Fatalf("cursor-aware writer was not blocked: %v", err)
			}
			if err := store.ReplaceAll(candidate(t)); !errors.Is(err, ErrLargeSegmentCommitUnknown) {
				t.Fatalf("legacy writer was not blocked: %v", err)
			}
			if err := store.AdvanceCursor("large", 13); !errors.Is(err, ErrLargeSegmentCommitUnknown) {
				t.Fatalf("cursor writer was not blocked: %v", err)
			}
			db, store = reopenLargeSegmentStoreForTest(t, db, path)
			defer func() { _ = db.Discard() }()
			if outcome == "mismatched" {
				assertGeneration(t, store, nil, nil)
			} else {
				assertGeneration(t, store, candidate(t), desiredCursors)
			}
		})
	}

	for _, tt := range []struct {
		name     string
		entities []LargeSegmentEntity
		cursors  map[string]int64
		wantName string
	}{
		{name: "missing cursor", entities: []LargeSegmentEntity{largeSegmentEntityForTest(t, "large", 11, "key-new")}, cursors: nil, wantName: "large"},
		{name: "unknown cursor name", entities: []LargeSegmentEntity{largeSegmentEntityForTest(t, "large", 11, "key-new")}, cursors: map[string]int64{"large": 12, "unknown": 13}, wantName: "unknown"},
		{name: "behind definition", entities: []LargeSegmentEntity{largeSegmentEntityForTest(t, "large", 11, "key-new")}, cursors: map[string]int64{"large": 10}, wantName: "large"},
		{name: "below valid floor", entities: []LargeSegmentEntity{largeSegmentEntityForTest(t, "large", 11, "key-new")}, cursors: map[string]int64{"large": -2}, wantName: "large"},
		{name: "duplicate names", entities: []LargeSegmentEntity{largeSegmentEntityForTest(t, "large", 11, "key-new"), largeSegmentEntityForTest(t, "large", 11, "key-new")}, cursors: map[string]int64{"large": 12}, wantName: "large"},
	} {
		t.Run("validation "+tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "large.db")
			db, store := openLargeSegmentStoreForTest(t, path)
			previous := largeSegmentEntityForTest(t, "previous", 10, "retained")
			if err := store.Commit(previous); err != nil {
				t.Fatal(err)
			}
			if err := store.AdvanceCursor("previous", 12); err != nil {
				t.Fatal(err)
			}
			err := store.ReplaceAllWithCursors(tt.entities, tt.cursors)
			if err == nil || !strings.Contains(err.Error(), tt.wantName) {
				t.Fatalf("validation error = %v, want segment %q", err, tt.wantName)
			}
			assertPair(t, store, previous, 12)
			db, store = reopenLargeSegmentStoreForTest(t, db, path)
			defer func() { _ = db.Discard() }()
			assertPair(t, store, previous, 12)
		})
	}

	t.Run("private writer rejects missing cursor", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "large.db")
		db, _ := openLargeSegmentStoreForTest(t, path)
		defer func() { _ = db.Discard() }()
		prepared, encoded, err := prepareLargeSegmentEntities(candidate(t))
		if err != nil {
			t.Fatal(err)
		}
		err = db.Update(func(tx *bolt.Tx) error {
			return writeLargeSegmentGenerationTx(tx, prepared, encoded, map[string]int64{}, nil)
		})
		if err == nil || !strings.Contains(err.Error(), "large") || !strings.Contains(err.Error(), "required") {
			t.Fatalf("private writer missing-cursor error = %v, want named required entry", err)
		}
		state, readErr := readLargeSegmentDurableState(db)
		if readErr != nil || len(state.entities) != 0 || len(state.cursors) != 0 {
			t.Fatalf("rejected private write mutated durable state: %+v, %v", state, readErr)
		}
	})

	t.Run("empty generation", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "large.db")
		db, store := openLargeSegmentStoreForTest(t, path)
		seed(t, store)
		if err := store.ReplaceAllWithCursors(nil, nil); err != nil {
			t.Fatal(err)
		}
		assertGeneration(t, store, nil, nil)
		db, store = reopenLargeSegmentStoreForTest(t, db, path)
		defer func() { _ = db.Discard() }()
		assertGeneration(t, store, nil, nil)
	})
}

func TestLargeSegmentDefinitionAndEntityValidation(t *testing.T) {
	t.Run("definition valid control", func(t *testing.T) {
		entity := largeSegmentEntityForTest(t, "large", 10, "key-a", "key-b")
		if err := ValidateLargeSegmentDefinition(entity.RFDResponse); err != nil {
			t.Fatalf("valid definition rejected: %v", err)
		}
	})

	for _, tt := range []struct {
		name   string
		mutate func(*dtos.LargeSegmentRFDResponseDTO)
	}{
		{name: "missing name", mutate: func(definition *dtos.LargeSegmentRFDResponseDTO) { definition.Name = "" }},
		{name: "change number below floor", mutate: func(definition *dtos.LargeSegmentRFDResponseDTO) { definition.ChangeNumber = -2 }},
		{name: "empty with RFD", mutate: func(definition *dtos.LargeSegmentRFDResponseDTO) { definition.NotificationType = LargeSegmentEmpty }},
		{name: "new definition without RFD", mutate: func(definition *dtos.LargeSegmentRFDResponseDTO) { definition.RFD = nil }},
		{name: "unsupported format", mutate: func(definition *dtos.LargeSegmentRFDResponseDTO) { definition.RFD.Data.Format = 2 }},
		{name: "negative file size", mutate: func(definition *dtos.LargeSegmentRFDResponseDTO) { definition.RFD.Data.FileSize = -1 }},
		{name: "negative total keys", mutate: func(definition *dtos.LargeSegmentRFDResponseDTO) { definition.RFD.Data.TotalKeys = -1 }},
		{name: "empty URL", mutate: func(definition *dtos.LargeSegmentRFDResponseDTO) { definition.RFD.Params.URL = "" }},
		{name: "unknown notification type", mutate: func(definition *dtos.LargeSegmentRFDResponseDTO) { definition.NotificationType = "LS_UNKNOWN" }},
	} {
		t.Run("definition "+tt.name, func(t *testing.T) {
			entity := largeSegmentEntityForTest(t, "large", 10, "key-a", "key-b")
			definition := entity.RFDResponse
			tt.mutate(&definition)
			if err := ValidateLargeSegmentDefinition(definition); err == nil {
				t.Fatal("invalid definition was accepted")
			}
		})
	}

	t.Run("entity empty definition rejects members", func(t *testing.T) {
		definition := dtos.LargeSegmentRFDResponseDTO{Name: "large", NotificationType: LargeSegmentEmpty, SpecVersion: LargeSegmentSpecV10, ChangeNumber: 10}
		membership := dtos.LargeSegment{Name: "large", ChangeNumber: 10, Keys: []string{"key-a"}}
		if _, err := NewLargeSegmentEntity(definition, membership); err == nil {
			t.Fatal("empty definition with members was accepted")
		}
		membership.Keys = nil
		if _, err := NewLargeSegmentEntity(definition, membership); err != nil {
			t.Fatalf("empty definition without members rejected: %v", err)
		}
	})

	t.Run("entity valid control", func(t *testing.T) {
		want := largeSegmentEntityForTest(t, "large", 10, "key-a", "key-b")
		got, err := NewLargeSegmentEntity(want.RFDResponse, dtos.LargeSegment{
			Name:         want.Name(),
			ChangeNumber: want.ChangeNumber(),
			Keys:         want.Membership,
		})
		if err != nil {
			t.Fatalf("valid entity rejected: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("valid entity mismatch:\n got %+v\nwant %+v", got, want)
		}
	})

	for _, tt := range []struct {
		name   string
		mutate func(*dtos.LargeSegmentRFDResponseDTO, *dtos.LargeSegment)
	}{
		{name: "name mismatch", mutate: func(_ *dtos.LargeSegmentRFDResponseDTO, membership *dtos.LargeSegment) { membership.Name = "other" }},
		{name: "membership cursor below floor", mutate: func(_ *dtos.LargeSegmentRFDResponseDTO, membership *dtos.LargeSegment) { membership.ChangeNumber = -2 }},
		{name: "cursor mismatch", mutate: func(_ *dtos.LargeSegmentRFDResponseDTO, membership *dtos.LargeSegment) { membership.ChangeNumber++ }},
	} {
		t.Run("entity "+tt.name, func(t *testing.T) {
			entity := largeSegmentEntityForTest(t, "large", 10, "key-a", "key-b")
			definition := entity.RFDResponse
			membership := dtos.LargeSegment{Name: entity.Name(), ChangeNumber: entity.ChangeNumber(), Keys: entity.Membership}
			tt.mutate(&definition, &membership)
			got, err := NewLargeSegmentEntity(definition, membership)
			if err == nil {
				t.Fatal("invalid entity was accepted")
			}
			if !reflect.DeepEqual(got, LargeSegmentEntity{}) {
				t.Fatalf("rejected entity = %+v, want zero value", got)
			}
		})
	}
}

func TestLargeSegmentEntityEstimateBytesIncludesRetainedOwnership(t *testing.T) {
	entity := largeSegmentEntityForTest(t, "large", 10, "key-a", "long-key")
	entity.RFDResponse.RFD.Params.Body = []byte("request-body")
	entity.RFDResponse.RFD.Params.Headers["X-Long"] = []string{"a", "bbb"}

	if got, want := entity.EstimateBytes(), int64(654); got != want {
		t.Fatalf("EstimateBytes() = %d, want %d from base 281 + membership 61 + method/URL/body 174 + headers 138", got, want)
	}
}

func TestWriteLargeSegmentGenerationTxCommitAndRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "large.db")
	db, store := openLargeSegmentStoreForTest(t, path)
	// Best-effort test cleanup: Discard errors are deliberately ignored after assertions complete.
	defer func() { _ = db.Discard() }()
	retired := largeSegmentEntityForTest(t, "retired", 5, "key-retired")
	large := largeSegmentEntityForTest(t, "large", 10, "key-a")
	if err := store.ReplaceAll([]LargeSegmentEntity{retired, large}); err != nil {
		t.Fatalf("seeding durable generation: %v", err)
	}
	candidateLarge := largeSegmentEntityForTest(t, "large", 11, "key-new")
	other := largeSegmentEntityForTest(t, "other", 20, "key-other")
	candidates := []LargeSegmentEntity{candidateLarge, other}
	markerBucket := []byte("OTHER_M3_STORE")
	writeGenerationAndMarker := func(tx *bolt.Tx, terminal error) error {
		if err := WriteLargeSegmentGenerationTx(tx, candidates); err != nil {
			return err
		}
		bucket, err := tx.CreateBucketIfNotExists(markerBucket)
		if err != nil {
			return err
		}
		if err := bucket.Put([]byte("candidate"), []byte("written")); err != nil {
			return err
		}
		return terminal
	}

	injected := errors.New("injected generation rollback")
	if err := db.Update(func(tx *bolt.Tx) error {
		return writeGenerationAndMarker(tx, injected)
	}); !errors.Is(err, injected) {
		t.Fatalf("rollback error = %v, want injected sentinel", err)
	}
	assertLargeSegmentPair(t, store, retired)
	assertLargeSegmentPair(t, store, large)
	if _, err := store.Fetch("other"); !errors.Is(err, ErrorKeyNotFound) {
		t.Fatalf("rolled-back candidate fetch error = %v, want ErrorKeyNotFound", err)
	}
	if err := db.View(func(tx *bolt.Tx) error {
		if tx.Bucket(markerBucket) != nil {
			t.Fatal("rollback retained the sibling marker bucket")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := db.Update(func(tx *bolt.Tx) error {
		return writeGenerationAndMarker(tx, nil)
	}); err != nil {
		t.Fatalf("committing caller-owned generation: %v", err)
	}
	if err := db.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(markerBucket)
		if bucket == nil {
			t.Fatal("commit discarded the sibling marker bucket")
		}
		if got := bucket.Get([]byte("candidate")); string(got) != "written" {
			t.Fatalf("sibling marker = %q, want written", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	db, store = reopenLargeSegmentStoreForTest(t, db, path)
	assertLargeSegmentPair(t, store, candidateLarge)
	assertLargeSegmentPair(t, store, other)
	if _, err := store.Fetch("retired"); !errors.Is(err, ErrorKeyNotFound) {
		t.Fatalf("retired entity fetch error = %v, want ErrorKeyNotFound after complete replacement", err)
	}
}

func TestSegmentChangesCollectionNoChangeRequiresCompleteUncappedCursor(t *testing.T) {
	collection := &SegmentChangesCollectionImpl{
		segmentsTill:   map[string]int64{"segment": 10, "capped": 10},
		servedTillCaps: map[string]int64{"capped": 0},
	}
	for _, tt := range []struct {
		name         string
		segment      string
		since        int64
		historyFloor int64
		want         *dtos.SegmentChangesDTO
	}{
		{name: "negative since", segment: "segment", since: -1, historyFloor: -1},
		{name: "since below history floor", segment: "segment", since: 9, historyFloor: 10},
		{name: "unknown segment", segment: "unknown", since: 10, historyFloor: -1},
		{name: "exact cursor with served till cap", segment: "capped", since: 10, historyFloor: -1},
		{name: "uncapped cursor mismatch", segment: "segment", since: 9, historyFloor: -1},
		{name: "exact complete uncapped cursor", segment: "segment", since: 10, historyFloor: 10, want: &dtos.SegmentChangesDTO{
			Name: "segment", Since: 10, Till: 10, Added: []string{}, Removed: []string{},
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := collection.NoChange(tt.segment, tt.since, tt.historyFloor)
			if tt.want == nil {
				if got != nil || ok {
					t.Fatalf("NoChange() = %+v, %t; want nil, false", got, ok)
				}
				return
			}
			if !ok {
				t.Fatalf("NoChange() = %+v, false; want complete DTO, true", got)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("NoChange() DTO mismatch:\n got %+v\nwant %+v", got, tt.want)
			}
		})
	}
}
