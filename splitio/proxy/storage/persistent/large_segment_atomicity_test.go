package persistent

import (
	"errors"
	"net/http"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/splitio/go-split-commons/v10/dtos"
	bolt "go.etcd.io/bbolt"
)

type postCommitLargeSegmentDB struct {
	DBWrapper
	err error
}

func (d *postCommitLargeSegmentDB) Update(fn func(*bolt.Tx) error) error {
	if err := d.DBWrapper.Update(fn); err != nil {
		return err
	}
	return d.err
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
	for _, step := range []largeSegmentWriteStep{largeSegmentEntityWrite, largeSegmentCursorWrite} {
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

	t.Run("commit rollback", func(t *testing.T) {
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
