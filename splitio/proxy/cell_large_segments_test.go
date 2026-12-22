package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	bolt "go.etcd.io/bbolt"
)

type countingLargeSegmentReader struct {
	reader io.Reader
	reads  int
	bytes  int64
}

func (r *countingLargeSegmentReader) Read(p []byte) (int, error) {
	r.reads++
	read, err := r.reader.Read(p)
	r.bytes += int64(read)
	return read, err
}

type failingLargeSegmentDB struct {
	persistent.DBWrapper
	fail       atomic.Bool
	postCommit atomic.Bool
	err        error
}

func (d *failingLargeSegmentDB) Update(fn func(*bolt.Tx) error) error {
	if d.fail.Load() {
		return d.err
	}
	err := d.DBWrapper.Update(fn)
	if err == nil && d.postCommit.Load() {
		return d.err
	}
	return err
}

func cellLargeSegmentEntityForTest(t *testing.T, name string, cn int64, online bool, keys ...string) persistent.LargeSegmentEntity {
	t.Helper()
	definition := dtos.LargeSegmentRFDResponseDTO{
		Name: name, NotificationType: "LS_EMPTY", SpecVersion: "1.0", ChangeNumber: cn,
	}
	if online {
		definition.NotificationType = "LS_NEW_DEFINITION"
		definition.RFD = &dtos.RFD{
			Data:   dtos.Data{Format: 1, TotalKeys: int64(len(keys)), FileSize: 64},
			Params: dtos.Params{Method: http.MethodGet, URL: "https://download.test/large.csv", Headers: http.Header{"X-Test": []string{"online"}}},
		}
	}
	entity, err := persistent.NewLargeSegmentEntity(definition, dtos.LargeSegment{Name: name, Keys: keys, ChangeNumber: cn})
	if err != nil {
		t.Fatal(err)
	}
	return entity
}

func marshalCellLargeSegmentsForTest(t *testing.T, cell *CellLargeSegments) []byte {
	t.Helper()
	encoded, err := json.Marshal(cell.Export())
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func openCellLargeSegmentStoreForTest(t *testing.T, path string) (*failingLargeSegmentDB, *persistent.LargeSegmentsStorage) {
	t.Helper()
	base, err := persistent.NewBoltWrapper(path, &bolt.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = base.Discard() })
	db := &failingLargeSegmentDB{DBWrapper: base, err: errors.New("injected durable failure")}
	store, err := persistent.NewLargeSegmentsStorage(db)
	if err != nil {
		t.Fatal(err)
	}
	return db, store
}

func restoreCellLargeSegmentsForTest(
	t *testing.T,
	ctx context.Context,
	source io.Reader,
	sourceBytes int64,
	durable *persistent.LargeSegmentsStorage,
	maxBytes int64,
	publish func(*CellLargeSegments) error,
) error {
	t.Helper()
	governor, reservation := newLargeSegmentReservationForTest(t, 2*sourceBytes+maxBytes)
	err := RestoreCellLargeSegments(ctx, source, sourceBytes, durable, maxBytes, reservation, publish)
	assertLargeSegmentReservationReleased(t, governor, reservation)
	return err
}

func assertEscapedCellLargeSegmentRestoreForTest(t *testing.T, candidate *CellLargeSegments, encoded []byte) {
	t.Helper()
	limit := candidate.ConservativeBytes()
	if int64(len(encoded)) > limit {
		t.Fatalf("escaped fixture exceeds its encoded-fit envelope: encoded=%d limit=%d", len(encoded), limit)
	}
	_, durable := openCellLargeSegmentStoreForTest(t, filepath.Join(t.TempDir(), "restore.db"))
	published := false
	err := restoreCellLargeSegmentsForTest(t, context.Background(), bytes.NewReader(encoded), int64(len(encoded)), durable, limit, func(candidate *CellLargeSegments) error {
		stored, err := durable.Fetch("large")
		if err != nil {
			t.Fatalf("publication preceded durable commit: %v", err)
		}
		if expected := candidate.Export()[0]; !reflect.DeepEqual(stored, expected) {
			t.Fatalf("durable entity differs from decoded candidate: stored=%+v expected=%+v", stored, expected)
		}
		published = true
		return nil
	})
	if err != nil {
		t.Fatalf("valid escaped at-envelope restore failed: %v", err)
	}
	if !published {
		t.Fatal("valid escaped at-envelope restore was not published")
	}
}

func TestCellLargeSegmentsCloneExportRestore(t *testing.T) {
	t.Run("clone estimate includes membership and shared ownership", func(t *testing.T) {
		entities := []persistent.LargeSegmentEntity{
			cellLargeSegmentEntityForTest(t, "z-large", 10, true, "key-z", "key-a"),
			cellLargeSegmentEntityForTest(t, "a-large", 11, false, "key-b"),
		}
		cell, err := NewCellLargeSegments(entities)
		if err != nil {
			t.Fatal(err)
		}
		entities[0].Membership[0] = "mutated-source"
		const sharedStoreBytes = int64(513)
		requirement := cell.ConservativeBytes() + sharedStoreBytes
		if cell.ConservativeBytes() <= int64(len("key-z")+len("key-a")+len("key-b")) {
			t.Fatalf("conservative estimate %d omitted membership ownership", cell.ConservativeBytes())
		}
		if _, err := cell.Clone(requirement-1, sharedStoreBytes); !errors.Is(err, ErrLargeSegmentEnvelopeExceeded) {
			t.Fatalf("under-budget clone error = %v", err)
		}
		clone, err := cell.Clone(requirement, sharedStoreBytes)
		if err != nil {
			t.Fatalf("at-budget clone failed: %v", err)
		}
		first := marshalCellLargeSegmentsForTest(t, cell)
		second := marshalCellLargeSegmentsForTest(t, cell)
		if !bytes.Equal(first, second) {
			t.Fatal("export is not deterministic")
		}
		exported := clone.Export()
		exported[0].Membership[0] = "mutated-clone"
		if got := clone.Export()[0].Membership[0]; got == "mutated-clone" {
			t.Fatal("clone export returned mutable internal membership")
		}
		if got := cell.Export()[0].Membership[0]; got == "mutated-clone" || got == "mutated-source" {
			t.Fatalf("mutable escape reached original membership %q", got)
		}
	})

	for _, online := range []bool{false, true} {
		name := "offline"
		if online {
			name = "online"
		}
		t.Run(name+" restore envelope and durable order", func(t *testing.T) {
			candidate, err := NewCellLargeSegments([]persistent.LargeSegmentEntity{
				cellLargeSegmentEntityForTest(t, "large", 20, online, "key-b", "key-a"),
			})
			if err != nil {
				t.Fatal(err)
			}
			encoded := marshalCellLargeSegmentsForTest(t, candidate)
			limit := max(int64(len(encoded)), candidate.ConservativeBytes())
			for _, tt := range []struct {
				name    string
				limit   int64
				wantErr bool
			}{
				{name: "above envelope", limit: limit - 1, wantErr: true},
				{name: "at envelope", limit: limit},
				{name: "below envelope with headroom", limit: limit + 1},
			} {
				t.Run(tt.name, func(t *testing.T) {
					path := filepath.Join(t.TempDir(), "restore.db")
					_, durable := openCellLargeSegmentStoreForTest(t, path)
					previousEntity := cellLargeSegmentEntityForTest(t, "previous", 10, online, "retained")
					if err := durable.Commit(previousEntity); err != nil {
						t.Fatal(err)
					}
					previous, err := NewCellLargeSegments([]persistent.LargeSegmentEntity{previousEntity})
					if err != nil {
						t.Fatal(err)
					}
					published := previous
					source := bytes.NewReader(bytes.Clone(encoded))
					err = restoreCellLargeSegmentsForTest(t, context.Background(), source, int64(len(encoded)), durable, tt.limit, func(candidate *CellLargeSegments) error {
						stored, fetchErr := durable.Fetch("large")
						if fetchErr != nil || !reflect.DeepEqual(stored.Keys(), []string{"key-a", "key-b"}) {
							t.Fatalf("publication preceded durable commit: %+v, %v", stored, fetchErr)
						}
						published = candidate
						return nil
					})
					if (err != nil) != tt.wantErr {
						t.Fatalf("restore error = %v, wantErr %v", err, tt.wantErr)
					}
					if !bytes.Equal(encoded, marshalCellLargeSegmentsForTest(t, candidate)) {
						t.Fatal("restore mutated its recoverable source")
					}
					if tt.wantErr {
						if published != previous {
							t.Fatal("rejected restore published a candidate")
						}
						if _, fetchErr := durable.Fetch("previous"); fetchErr != nil {
							t.Fatalf("rejected restore overwrote previous durable state: %v", fetchErr)
						}
						return
					}
					if published == previous || published == nil {
						t.Fatal("valid restore was not published")
					}
				})
			}
		})
	}

	t.Run("over envelope rejects before source read", func(t *testing.T) {
		_, durable := openCellLargeSegmentStoreForTest(t, filepath.Join(t.TempDir(), "restore.db"))
		source := &countingLargeSegmentReader{reader: bytes.NewReader([]byte("over-envelope"))}
		err := restoreCellLargeSegmentsForTest(t, context.Background(), source, 100, durable, 99, nil)
		if !errors.Is(err, ErrLargeSegmentEnvelopeExceeded) || source.reads != 0 {
			t.Fatalf("pre-read rejection error = %v, reads = %d", err, source.reads)
		}
	})

	t.Run("durable failure retains source and previous state", func(t *testing.T) {
		db, durable := openCellLargeSegmentStoreForTest(t, filepath.Join(t.TempDir(), "restore.db"))
		previousEntity := cellLargeSegmentEntityForTest(t, "previous", 10, false, "retained")
		if err := durable.Commit(previousEntity); err != nil {
			t.Fatal(err)
		}
		previous, err := NewCellLargeSegments([]persistent.LargeSegmentEntity{previousEntity})
		if err != nil {
			t.Fatal(err)
		}
		published := previous
		candidate, err := NewCellLargeSegments([]persistent.LargeSegmentEntity{cellLargeSegmentEntityForTest(t, "large", 20, true, "key")})
		if err != nil {
			t.Fatal(err)
		}
		encoded := marshalCellLargeSegmentsForTest(t, candidate)
		restore := func() error {
			return restoreCellLargeSegmentsForTest(t, context.Background(), bytes.NewReader(encoded), int64(len(encoded)), durable, int64(len(encoded))+candidate.ConservativeBytes(), func(candidate *CellLargeSegments) error {
				published = candidate
				return nil
			})
		}
		db.fail.Store(true)
		if err := restore(); err == nil {
			t.Fatal("durable failure was acknowledged as success")
		}
		if published != previous {
			t.Fatal("failed durable commit changed publication")
		}
		if _, err := durable.Fetch("previous"); err != nil {
			t.Fatalf("failed durable commit erased previous state: %v", err)
		}
		db.fail.Store(false)
		if err := restore(); err != nil {
			t.Fatalf("retained source was not recoverable: %v", err)
		}
		if published == previous {
			t.Fatal("recoverable retry did not publish")
		}
	})

	t.Run("encoded fit does not admit full over-envelope materialization", func(t *testing.T) {
		entities := make([]persistent.LargeSegmentEntity, 0, 100)
		for i := range 100 {
			entities = append(entities, cellLargeSegmentEntityForTest(t, fmt.Sprintf("large-%03d", i), 20, false))
		}
		candidate, err := NewCellLargeSegments(entities)
		if err != nil {
			t.Fatal(err)
		}
		encoded := marshalCellLargeSegmentsForTest(t, candidate)
		limit := int64(len(encoded))
		if candidate.ConservativeBytes() <= limit {
			t.Fatal("fixture does not separate encoded and retained ownership")
		}
		_, durable := openCellLargeSegmentStoreForTest(t, filepath.Join(t.TempDir(), "restore.db"))
		previousEntity := cellLargeSegmentEntityForTest(t, "previous", 10, false, "retained")
		if err := durable.Commit(previousEntity); err != nil {
			t.Fatal(err)
		}
		source := &countingLargeSegmentReader{reader: bytes.NewReader(encoded)}
		published := false
		err = restoreCellLargeSegmentsForTest(t, context.Background(), source, limit, durable, limit, func(*CellLargeSegments) error {
			published = true
			return nil
		})
		if !errors.Is(err, ErrLargeSegmentEnvelopeExceeded) {
			t.Fatalf("over-envelope candidate error = %v", err)
		}
		if source.reads == 0 || source.bytes >= limit {
			t.Fatalf("candidate admission consumed the full source: reads=%d bytes=%d limit=%d", source.reads, source.bytes, limit)
		}
		if published {
			t.Fatal("over-envelope candidate was published")
		}
		if _, err := durable.Fetch("previous"); err != nil {
			t.Fatalf("rejected candidate replaced durable state: %v", err)
		}
	})

	t.Run("single entity rejects before full entity materialization", func(t *testing.T) {
		candidate, err := NewCellLargeSegments([]persistent.LargeSegmentEntity{
			cellLargeSegmentEntityForTest(t, "large", 20, false, strings.Repeat("k", 32*1024)),
		})
		if err != nil {
			t.Fatal(err)
		}
		encoded := marshalCellLargeSegmentsForTest(t, candidate)
		limit := int64(len(encoded))
		if candidate.ConservativeBytes() <= limit {
			t.Fatal("single-entity fixture does not exceed retained ownership")
		}
		_, durable := openCellLargeSegmentStoreForTest(t, filepath.Join(t.TempDir(), "restore.db"))
		previous := cellLargeSegmentEntityForTest(t, "previous", 10, false, "retained")
		if err := durable.Commit(previous); err != nil {
			t.Fatal(err)
		}
		source := &countingLargeSegmentReader{reader: bytes.NewReader(encoded)}
		published := false
		err = restoreCellLargeSegmentsForTest(t, context.Background(), source, limit, durable, limit, func(*CellLargeSegments) error {
			published = true
			return nil
		})
		if !errors.Is(err, ErrLargeSegmentEnvelopeExceeded) {
			t.Fatalf("single-entity admission error = %v", err)
		}
		if source.bytes >= limit {
			t.Fatalf("single over-envelope entity was fully materialized: bytes=%d limit=%d", source.bytes, limit)
		}
		if published {
			t.Fatal("single over-envelope entity was published")
		}
		if _, err := durable.Fetch("previous"); err != nil {
			t.Fatalf("single rejected entity replaced durable state: %v", err)
		}
	})

	t.Run("escaped UTF-16 surrogate semantics at exact envelope", func(t *testing.T) {
		for _, tt := range []struct {
			name    string
			key     string
			raw     string
			escaped string
		}{
			{name: "valid non-BMP pair", key: "key-" + string(rune(0x10000)), raw: string(rune(0x10000)), escaped: `\uD800\uDC00`},
			{name: "unmatched high surrogate", key: "key-" + string(rune(0xFFFD)), raw: string(rune(0xFFFD)), escaped: `\uD800`},
			{name: "unmatched high before BMP", key: "key-" + string(rune(0xFFFD)) + "A", raw: string(rune(0xFFFD)) + "A", escaped: `\uD800\u0041`},
		} {
			t.Run(tt.name, func(t *testing.T) {
				candidate, err := NewCellLargeSegments([]persistent.LargeSegmentEntity{
					cellLargeSegmentEntityForTest(t, "large", 20, false, tt.key),
				})
				if err != nil {
					t.Fatal(err)
				}
				encoded := marshalCellLargeSegmentsForTest(t, candidate)
				escaped := bytes.Replace(encoded, []byte(tt.raw), []byte(tt.escaped), 1)
				if bytes.Equal(encoded, escaped) {
					t.Fatal("surrogate fixture did not replace its raw UTF-8 field")
				}
				assertEscapedCellLargeSegmentRestoreForTest(t, candidate, escaped)
			})
		}
	})

	t.Run("base64 CRLF at exact envelope", func(t *testing.T) {
		entity := cellLargeSegmentEntityForTest(t, "large", 20, true, "key")
		entity.RFDResponse.RFD.Params.Body = []byte("a")
		candidate, err := NewCellLargeSegments([]persistent.LargeSegmentEntity{entity})
		if err != nil {
			t.Fatal(err)
		}
		encoded := marshalCellLargeSegmentsForTest(t, candidate)
		escaped := bytes.Replace(encoded, []byte(`"YQ=="`), []byte(`"YQ==\r\n"`), 1)
		if bytes.Equal(encoded, escaped) {
			t.Fatal("base64 fixture did not add escaped CRLF")
		}
		assertEscapedCellLargeSegmentRestoreForTest(t, candidate, escaped)
	})

	t.Run("publication failure reports committed durable outcome and reconciles retry", func(t *testing.T) {
		_, durable := openCellLargeSegmentStoreForTest(t, filepath.Join(t.TempDir(), "restore.db"))
		previousEntity := cellLargeSegmentEntityForTest(t, "previous", 10, false, "retained")
		if err := durable.Commit(previousEntity); err != nil {
			t.Fatal(err)
		}
		previous, err := NewCellLargeSegments([]persistent.LargeSegmentEntity{previousEntity})
		if err != nil {
			t.Fatal(err)
		}
		candidate, err := NewCellLargeSegments([]persistent.LargeSegmentEntity{cellLargeSegmentEntityForTest(t, "large", 20, true, "key")})
		if err != nil {
			t.Fatal(err)
		}
		encoded := marshalCellLargeSegmentsForTest(t, candidate)
		published := previous
		publishErr := errors.New("injected publication failure")
		err = restoreCellLargeSegmentsForTest(t, context.Background(), bytes.NewReader(encoded), int64(len(encoded)), durable, int64(len(encoded))+candidate.ConservativeBytes(), func(*CellLargeSegments) error {
			return publishErr
		})
		if !errors.Is(err, persistent.ErrLargeSegmentCommitCommitted) || !errors.Is(err, publishErr) {
			t.Fatalf("publication failure hid durable outcome: %v", err)
		}
		if published != previous {
			t.Fatal("failed publication replaced the published generation")
		}
		if _, err := durable.Fetch("large"); err != nil {
			t.Fatalf("committed candidate missing during reconciliation: %v", err)
		}
		if err := durable.ReconcileDurableState(); err != nil {
			t.Fatalf("reconcile committed candidate: %v", err)
		}
		err = restoreCellLargeSegmentsForTest(t, context.Background(), bytes.NewReader(encoded), int64(len(encoded)), durable, int64(len(encoded))+candidate.ConservativeBytes(), func(candidate *CellLargeSegments) error {
			published = candidate
			return nil
		})
		if err != nil || published == previous {
			t.Fatalf("reconciled retry did not publish: %v", err)
		}
	})

	t.Run("post commit error publishes only after durable readback", func(t *testing.T) {
		db, durable := openCellLargeSegmentStoreForTest(t, filepath.Join(t.TempDir(), "restore.db"))
		candidate, err := NewCellLargeSegments([]persistent.LargeSegmentEntity{cellLargeSegmentEntityForTest(t, "large", 20, true, "key")})
		if err != nil {
			t.Fatal(err)
		}
		encoded := marshalCellLargeSegmentsForTest(t, candidate)
		var published *CellLargeSegments
		db.postCommit.Store(true)
		err = restoreCellLargeSegmentsForTest(t, context.Background(), bytes.NewReader(encoded), int64(len(encoded)), durable, int64(len(encoded))+candidate.ConservativeBytes(), func(candidate *CellLargeSegments) error {
			stored, fetchErr := durable.Fetch("large")
			if fetchErr != nil || stored.ChangeNumber() != 20 {
				t.Fatalf("publication followed unverified durable state: %+v, %v", stored, fetchErr)
			}
			published = candidate
			return nil
		})
		if !errors.Is(err, persistent.ErrLargeSegmentCommitCommitted) || published == nil {
			t.Fatalf("post-commit outcome was not explicit and published: published=%v err=%v", published != nil, err)
		}
		if err := durable.ReconcileDurableState(); err != nil {
			t.Fatalf("reconcile post-commit candidate: %v", err)
		}
	})

	for _, unsupported := range []string{"spec", "rfd"} {
		t.Run("unsupported restore "+unsupported+" preserves durable state", func(t *testing.T) {
			entity := cellLargeSegmentEntityForTest(t, "large", 20, true, "key")
			if unsupported == "spec" {
				entity.RFDResponse.SpecVersion = "2.0"
			} else {
				entity.RFDResponse.RFD.Data.Format = 2
			}
			encoded, err := json.Marshal([]persistent.LargeSegmentEntity{entity})
			if err != nil {
				t.Fatal(err)
			}
			_, durable := openCellLargeSegmentStoreForTest(t, filepath.Join(t.TempDir(), "restore.db"))
			previous := cellLargeSegmentEntityForTest(t, "previous", 10, false, "retained")
			if err := durable.Commit(previous); err != nil {
				t.Fatal(err)
			}
			published := false
			err = restoreCellLargeSegmentsForTest(t, context.Background(), bytes.NewReader(encoded), int64(len(encoded)), durable, int64(len(encoded))+entity.EstimateBytes()+64, func(*CellLargeSegments) error {
				published = true
				return nil
			})
			if err == nil || published {
				t.Fatalf("unsupported definition was accepted: published=%v err=%v", published, err)
			}
			if _, err := durable.Fetch("previous"); err != nil {
				t.Fatalf("unsupported definition replaced durable state: %v", err)
			}
			if _, err := durable.Fetch("large"); err == nil {
				t.Fatal("unsupported definition was committed")
			}
		})
	}
}
