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

type scriptedLargeSegmentReadResult struct {
	data []byte
	err  error
}

type scriptedLargeSegmentReader struct {
	results  []scriptedLargeSegmentReadResult
	requests []int
}

func (r *scriptedLargeSegmentReader) Read(buffer []byte) (int, error) {
	r.requests = append(r.requests, len(buffer))
	if len(r.results) == 0 {
		return 0, io.EOF
	}
	result := &r.results[0]
	if len(result.data) == 0 {
		err := result.err
		r.results = r.results[1:]
		return 0, err
	}
	read := copy(buffer, result.data)
	result.data = result.data[read:]
	if len(result.data) > 0 {
		return read, nil
	}
	err := result.err
	r.results = r.results[1:]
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
	if online || len(keys) > 0 {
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
	err := RestoreCellLargeSegments(ctx, source, sourceBytes, durable, maxBytes, publish)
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

func TestLargeSegmentRestoreAdmissionRead(t *testing.T) {
	t.Run("batched requests are bounded and exact", func(t *testing.T) {
		payload := bytes.Repeat([]byte("a"), 1024+17)
		source := &scriptedLargeSegmentReader{results: []scriptedLargeSegmentReadResult{{data: payload}}}
		reader := newLargeSegmentRestoreAdmission(source, int64(len(payload)+64))
		restored, err := io.ReadAll(reader)
		if err != nil {
			t.Fatalf("batched read failed: %v", err)
		}
		if !bytes.Equal(restored, payload) {
			t.Fatalf("batched read changed payload: got %d bytes, want %d", len(restored), len(payload))
		}
		batched := false
		for _, size := range source.requests {
			if size > 512 {
				t.Fatalf("underlying request exceeded 512 bytes: %d", size)
			}
			batched = batched || size > 1
		}
		if !batched {
			t.Fatalf("no underlying request exceeded one byte across %d calls", len(source.requests))
		}
	})

	t.Run("sticky admission failure withholds failing byte", func(t *testing.T) {
		source := &scriptedLargeSegmentReader{results: []scriptedLargeSegmentReadResult{{data: []byte("[{")}}}
		reader := newLargeSegmentRestoreAdmission(source, 64)
		buffer := make([]byte, 16)
		read, err := reader.Read(buffer)
		if read != 1 || string(buffer[:read]) != "[" || !errors.Is(err, ErrLargeSegmentEnvelopeExceeded) {
			t.Fatalf("admission failure = (%d, %v), prefix %q", read, err, buffer[:read])
		}
		readsBeforeStickyCall := len(source.requests)
		stickyRead, stickyErr := reader.Read(buffer)
		if stickyRead != 0 || !errors.Is(stickyErr, ErrLargeSegmentEnvelopeExceeded) {
			t.Fatalf("sticky admission failure = (%d, %v)", stickyRead, stickyErr)
		}
		if len(source.requests) != readsBeforeStickyCall {
			t.Fatalf("sticky call performed another source read: %v", source.requests)
		}
	})

	for _, tt := range []struct {
		name string
		data []byte
		err  error
	}{
		{name: "bytes and sentinel", data: []byte("abc"), err: errors.New("sentinel read failure")},
		{name: "sentinel without bytes", err: errors.New("sentinel read failure")},
		{name: "bytes and EOF", data: []byte("abc"), err: io.EOF},
		{name: "terminal EOF", err: io.EOF},
	} {
		t.Run(tt.name, func(t *testing.T) {
			source := &scriptedLargeSegmentReader{results: []scriptedLargeSegmentReadResult{{data: tt.data, err: tt.err}}}
			reader := newLargeSegmentRestoreAdmission(source, 1024)
			buffer := make([]byte, 16)
			read, err := reader.Read(buffer)
			if read != len(tt.data) || !bytes.Equal(buffer[:read], tt.data) || !errors.Is(err, tt.err) {
				t.Fatalf("underlying result = (%d, %v), bytes %q; want (%d, %v), bytes %q", read, err, buffer[:read], len(tt.data), tt.err, tt.data)
			}
		})
	}

	t.Run("transient empty read passes through", func(t *testing.T) {
		source := &scriptedLargeSegmentReader{results: []scriptedLargeSegmentReadResult{
			{},
			{data: []byte("next")},
		}}
		reader := newLargeSegmentRestoreAdmission(source, 1024)
		buffer := make([]byte, 4)
		read, err := reader.Read(buffer)
		if read != 0 || err != nil {
			t.Fatalf("transient empty read = (%d, %v), want (0, nil)", read, err)
		}
		read, err = reader.Read(buffer)
		if read != 4 || err != nil || string(buffer[:read]) != "next" {
			t.Fatalf("subsequent read = (%d, %v), bytes %q", read, err, buffer[:read])
		}
	})

	t.Run("zero length destination does not read source", func(t *testing.T) {
		source := &scriptedLargeSegmentReader{results: []scriptedLargeSegmentReadResult{{data: []byte("unused")}}}
		reader := newLargeSegmentRestoreAdmission(source, 1024)
		read, err := reader.Read([]byte{})
		if read != 0 || err != nil || len(source.requests) != 0 {
			t.Fatalf("zero-length read = (%d, %v), source requests %v", read, err, source.requests)
		}
	})
}

func TestLargeSegmentRestoreAdmissionStringBoundaries(t *testing.T) {
	for _, tt := range []struct {
		name        string
		content     []byte
		stringBytes int64
		wantErr     string
	}{
		{name: "valid UTF-8/two", content: []byte{0xC2, 0xA2}, stringBytes: 2},
		{name: "valid UTF-8/three", content: []byte{0xE2, 0x82, 0xAC}, stringBytes: 3},
		{name: "valid UTF-8/four", content: []byte{0xF0, 0x90, 0x80, 0x80}, stringBytes: 4},
		{name: "invalid UTF-8/continuation", content: []byte{0xC2, 0x41}, wantErr: "invalid UTF-8 continuation"},
		{name: "invalid UTF-8/overlong", content: []byte{0xE0, 0x80, 0x80}, wantErr: "invalid UTF-8 sequence"},
		{name: "invalid UTF-8/leading byte", content: []byte{0x80}, wantErr: "invalid UTF-8"},
		{name: "raw control byte", content: []byte{0x01}, wantErr: "control byte in string"},
		{name: "high surrogate before raw ASCII", content: []byte(`\uD800A`), stringBytes: 4},
		{name: "high surrogate before simple escape", content: []byte(`\uD800\n`), stringBytes: 4},
		{name: "simple escapes/quote", content: []byte(`\"`), stringBytes: 1},
		{name: "simple escapes/backspace", content: []byte(`\b`), stringBytes: 1},
		{name: "simple escapes/form feed", content: []byte(`\f`), stringBytes: 1},
		{name: "simple escapes/tab", content: []byte(`\t`), stringBytes: 1},
		{name: "lowercase hex", content: []byte(`\u00af`), stringBytes: 2},
		{name: "lone low surrogate", content: []byte(`\uDC00`), stringBytes: 3},
		{name: "invalid Unicode hex", content: []byte(`\u00x0`), wantErr: "invalid Unicode escape"},
		{name: "invalid simple escape", content: []byte(`\q`), wantErr: "invalid string escape"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			raw := make([]byte, 0, len(tt.content)+4)
			raw = append(raw, '[', '"')
			raw = append(raw, tt.content...)
			raw = append(raw, '"', ']')
			admission := newLargeSegmentRestoreAdmission(strings.NewReader(string(raw)), int64(len(raw)+64))
			restored, err := io.ReadAll(admission)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("read error = %v, want error containing %q", err, tt.wantErr)
				}
				if admission.err == nil {
					t.Fatal("admission error is not sticky")
				}
				return
			}
			if err != nil {
				t.Fatalf("read failed: %v", err)
			}
			if !bytes.Equal(restored, raw) {
				t.Fatalf("restored bytes = %v, want exact raw fixture %v", restored, raw)
			}
			if admission.inString {
				t.Fatal("admission remained in a string")
			}
			if admission.utf8Expected != 0 {
				t.Fatalf("pending UTF-8 continuations = %d, want 0", admission.utf8Expected)
			}
			if admission.pendingHigh {
				t.Fatal("pending high surrogate was not cleared")
			}
			if admission.stringBytes != tt.stringBytes {
				t.Fatalf("decoded string bytes = %d, want %d", admission.stringBytes, tt.stringBytes)
			}
		})
	}
}

func TestCellLargeSegmentsRestoreTransientEmptyRead(t *testing.T) {
	candidate, err := NewCellLargeSegments([]persistent.LargeSegmentEntity{
		cellLargeSegmentEntityForTest(t, "large", 20, false, "key-b", "key-a"),
	})
	if err != nil {
		t.Fatal(err)
	}
	encoded := marshalCellLargeSegmentsForTest(t, candidate)
	source := &scriptedLargeSegmentReader{results: []scriptedLargeSegmentReadResult{
		{},
		{data: encoded},
	}}
	_, durable := openCellLargeSegmentStoreForTest(t, filepath.Join(t.TempDir(), "restore.db"))
	published := false
	err = restoreCellLargeSegmentsForTest(t, context.Background(), source, int64(len(encoded)), durable, max(int64(len(encoded)), candidate.ConservativeBytes()), func(restored *CellLargeSegments) error {
		stored, fetchErr := durable.Fetch("large")
		if fetchErr != nil {
			t.Fatalf("publication preceded durable commit: %v", fetchErr)
		}
		expected := candidate.Export()[0]
		if !reflect.DeepEqual(stored, expected) {
			t.Fatalf("durable entity or cursor differs: stored=%+v expected=%+v", stored, expected)
		}
		if !reflect.DeepEqual(restored.Export(), candidate.Export()) {
			t.Fatal("published candidate differs from the restored entity and cursor")
		}
		published = true
		return nil
	})
	if err != nil {
		t.Fatalf("restore after transient empty read failed: %v", err)
	}
	if !published {
		t.Fatal("restore after transient empty read was not published")
	}
	if len(source.requests) < 2 {
		t.Fatalf("valid stream was not read after transient empty read: %v", source.requests)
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

	t.Run("cursor ownership arithmetic is independent", func(t *testing.T) {
		entities := []persistent.LargeSegmentEntity{
			cellLargeSegmentEntityForTest(t, "large-a", 11, false, "key-a"),
			cellLargeSegmentEntityForTest(t, "large-b", 12, false, "key-b"),
		}
		for _, count := range []int{0, 1, 2} {
			t.Run(fmt.Sprintf("entities=%d", count), func(t *testing.T) {
				cell, err := NewCellLargeSegments(entities[:count])
				if err != nil {
					t.Fatal(err)
				}
				want := int64(64)
				for _, entity := range entities[:count] {
					want += entity.EstimateBytes() + largeSegmentEntityOwnershipBytes + largeSegmentCursorOwnershipBytes
				}
				if got := cell.ConservativeBytes(); got != want {
					t.Fatalf("conservative ownership = %d, want %d", got, want)
				}
			})
		}
	})

	t.Run("early entity admission includes cursor allowance", func(t *testing.T) {
		const rootOwnership = int64(64)
		entityCharge := int64(256) + largeSegmentEntityOwnershipBytes + largeSegmentCursorOwnershipBytes
		for _, tt := range []struct {
			name    string
			limit   int64
			wantErr bool
		}{
			{name: "below 384 byte entity charge", limit: rootOwnership + entityCharge - 1, wantErr: true},
			{name: "at 384 byte entity charge", limit: rootOwnership + entityCharge},
		} {
			t.Run(tt.name, func(t *testing.T) {
				admission := newLargeSegmentRestoreAdmission(strings.NewReader(""), tt.limit)
				if err := admission.consume('['); err != nil {
					t.Fatal(err)
				}
				err := admission.consume('{')
				if (err != nil) != tt.wantErr {
					t.Fatalf("early admission error = %v, wantErr %t", err, tt.wantErr)
				}
				if tt.wantErr && !errors.Is(err, ErrLargeSegmentEnvelopeExceeded) {
					t.Fatalf("early admission error = %v, want envelope identity", err)
				}
			})
		}
	})
}

func TestCellLargeSegmentsExportRestoreEffectiveCursor(t *testing.T) {
	assertState := func(t *testing.T, durable *persistent.LargeSegmentsStorage, candidate *CellLargeSegments) {
		t.Helper()
		entities, err := durable.FetchAll()
		if err != nil || !reflect.DeepEqual(entities, candidate.Export()) {
			t.Fatalf("durable entities differ: got=%+v want=%+v err=%v", entities, candidate.Export(), err)
		}
		for _, snapshot := range candidate.ExportSnapshot() {
			stored, err := durable.Fetch(snapshot.Name())
			if err != nil || !reflect.DeepEqual(stored, snapshot.LargeSegmentEntity) {
				t.Fatalf("durable entity %q differs: got=%+v want=%+v err=%v", snapshot.Name(), stored, snapshot.LargeSegmentEntity, err)
			}
			if snapshot.EffectiveCursor == nil {
				t.Fatalf("snapshot omitted effective cursor for %q", snapshot.Name())
			}
			if got := durable.ChangeNumber(snapshot.Name()); got != *snapshot.EffectiveCursor {
				t.Fatalf("durable cursor %q = %d, want %d", snapshot.Name(), got, *snapshot.EffectiveCursor)
			}
		}
	}
	restore := func(t *testing.T, encoded []byte, candidate *CellLargeSegments, nonEmpty bool) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "restore.db")
		db, durable := openCellLargeSegmentStoreForTest(t, path)
		if nonEmpty {
			stale := cellLargeSegmentEntityForTest(t, "stale", 4, false, "stale-key")
			if err := durable.Commit(stale); err != nil {
				t.Fatal(err)
			}
			if err := durable.AdvanceCursor("stale", 5); err != nil {
				t.Fatal(err)
			}
		}
		published := false
		err := restoreCellLargeSegmentsForTest(t, context.Background(), bytes.NewReader(encoded), int64(len(encoded)), durable, max(int64(len(encoded)), candidate.ConservativeBytes()), func(restored *CellLargeSegments) error {
			assertState(t, durable, candidate)
			if !reflect.DeepEqual(restored.Export(), candidate.Export()) || !reflect.DeepEqual(restored.ExportSnapshot(), candidate.ExportSnapshot()) {
				t.Fatal("published candidate differs from the complete restored snapshot")
			}
			published = true
			return nil
		})
		if err != nil || !published {
			t.Fatalf("restore failed or did not publish: published=%v err=%v", published, err)
		}
		assertState(t, durable, candidate)
		if err := db.DBWrapper.(*persistent.BoltDBWrapper).Discard(); err != nil {
			t.Fatal(err)
		}
		_, durable = openCellLargeSegmentStoreForTest(t, path)
		assertState(t, durable, candidate)
	}
	producer := func(t *testing.T, advance bool, cursor int64) *CellLargeSegments {
		t.Helper()
		_, durable := openCellLargeSegmentStoreForTest(t, filepath.Join(t.TempDir(), "producer.db"))
		entity := cellLargeSegmentEntityForTest(t, "large", 11, true, "key-b", "key-a")
		if err := durable.Commit(entity); err != nil {
			t.Fatal(err)
		}
		if advance {
			if err := durable.AdvanceCursor("large", cursor); err != nil {
				t.Fatal(err)
			}
		}
		entities, err := durable.FetchAll()
		if err != nil {
			t.Fatal(err)
		}
		candidate, err := newCellLargeSegmentsWithCursors(entities, map[string]int64{"large": durable.ChangeNumber("large")})
		if err != nil {
			t.Fatal(err)
		}
		return candidate
	}

	ahead := producer(t, true, 12)
	encoded, err := json.Marshal(ahead.ExportSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	var fields []map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil || len(fields) != 1 {
		t.Fatalf("snapshot is not one flat array entity: %s, %v", encoded, err)
	}
	if got := string(fields[0]["effectiveCursor"]); got != "12" {
		t.Fatalf("encoded effective cursor = %s, want 12", got)
	}
	delete(fields[0], "effectiveCursor")
	withoutCursor, err := json.Marshal(fields[0])
	if err != nil {
		t.Fatal(err)
	}
	legacyEntity, err := json.Marshal(ahead.Export()[0])
	if err != nil || !bytes.Equal(withoutCursor, legacyEntity) {
		t.Fatalf("snapshot changed entity JSON: got=%s want=%s err=%v", withoutCursor, legacyEntity, err)
	}
	legacyEncoded, err := json.Marshal(ahead.Export())
	if err != nil || bytes.Contains(legacyEncoded, []byte("effectiveCursor")) {
		t.Fatalf("legacy Export changed shape: %s, %v", legacyEncoded, err)
	}
	var oldDecoded []persistent.LargeSegmentEntity
	if err := json.Unmarshal(encoded, &oldDecoded); err != nil || !reflect.DeepEqual(oldDecoded, ahead.Export()) {
		t.Fatalf("old entity decoder rejected additive snapshot: %+v, %v", oldDecoded, err)
	}
	for _, nonEmpty := range []bool{false, true} {
		t.Run(fmt.Sprintf("ahead restore non-empty=%t", nonEmpty), func(t *testing.T) {
			restore(t, encoded, ahead, nonEmpty)
		})
	}

	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprintf("equal explicit=%t", explicit), func(t *testing.T) {
			candidate := producer(t, explicit, 11)
			encoded, err := json.Marshal(candidate.ExportSnapshot())
			if err != nil {
				t.Fatal(err)
			}
			restore(t, encoded, candidate, false)
		})
	}

	t.Run("legacy absent field falls back and reopens", func(t *testing.T) {
		candidate, err := NewCellLargeSegments([]persistent.LargeSegmentEntity{
			cellLargeSegmentEntityForTest(t, "large", 11, true, "key-b", "key-a"),
		})
		if err != nil {
			t.Fatal(err)
		}
		restore(t, marshalCellLargeSegmentsForTest(t, candidate), candidate, false)
	})

	t.Run("empty input replaces non-empty generation", func(t *testing.T) {
		candidate, err := newCellLargeSegmentsWithCursors(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(candidate.ExportSnapshot())
		if err != nil || !bytes.Equal(encoded, []byte("[]")) {
			t.Fatalf("empty snapshot = %s, %v", encoded, err)
		}
		restore(t, encoded, candidate, true)
	})

	t.Run("deterministic and detached export", func(t *testing.T) {
		first := ahead.ExportSnapshot()
		second := ahead.ExportSnapshot()
		if !reflect.DeepEqual(first, second) {
			t.Fatal("snapshot export is not deterministic")
		}
		*first[0].EffectiveCursor = 99
		first[0].Membership[0] = "mutated"
		first[0].RFDResponse.Name = "mutated"
		third := ahead.ExportSnapshot()
		if *third[0].EffectiveCursor != 12 || third[0].Name() != "large" || !reflect.DeepEqual(third[0].Keys(), []string{"key-a", "key-b"}) {
			t.Fatalf("snapshot export escaped mutable state: %+v", third[0])
		}
	})

	t.Run("clone retains ahead effective cursor and detachment", func(t *testing.T) {
		cloned, err := ahead.Clone(ahead.ConservativeBytes(), 0)
		if err != nil {
			t.Fatal(err)
		}
		exported := cloned.ExportSnapshot()
		if len(exported) != 1 || exported[0].EffectiveCursor == nil || *exported[0].EffectiveCursor != 12 {
			t.Fatalf("clone lost effective cursor: %+v", exported)
		}
		*exported[0].EffectiveCursor = 99
		exported[0].Membership[0] = "mutated-clone"
		after := cloned.ExportSnapshot()
		if *after[0].EffectiveCursor != 12 || !reflect.DeepEqual(after[0].Keys(), []string{"key-a", "key-b"}) {
			t.Fatalf("clone snapshot is not detached: %+v", after[0])
		}
		if got := *ahead.ExportSnapshot()[0].EffectiveCursor; got != 12 {
			t.Fatalf("clone mutation reached source cursor: %d", got)
		}
	})

	t.Run("constructor rejects missing cursor entry", func(t *testing.T) {
		entity := cellLargeSegmentEntityForTest(t, "large", -1, false)
		_, err := newCellLargeSegmentsWithCursors([]persistent.LargeSegmentEntity{entity}, map[string]int64{})
		if err == nil || !strings.Contains(err.Error(), "large") || !strings.Contains(err.Error(), "required") {
			t.Fatalf("missing cursor error = %v, want named required entry", err)
		}
	})

	t.Run("constructor rejects unknown cursor name", func(t *testing.T) {
		entity := cellLargeSegmentEntityForTest(t, "large", 11, false)
		_, err := newCellLargeSegmentsWithCursors([]persistent.LargeSegmentEntity{entity}, map[string]int64{"large": 12, "unknown": 13})
		if err == nil || !strings.Contains(err.Error(), "unknown") {
			t.Fatalf("unknown cursor error = %v, want unknown name", err)
		}
	})
}

func TestCellLargeSegmentsRestoreEffectiveCursorValidation(t *testing.T) {
	entity := cellLargeSegmentEntityForTest(t, "large", 11, true, "member-secret")
	legacy, err := json.Marshal([]persistent.LargeSegmentEntity{entity})
	if err != nil {
		t.Fatal(err)
	}
	withCursor := func(raw string) []byte {
		return []byte(fmt.Sprintf("%s,\"effectiveCursor\":%s}]", legacy[:len(legacy)-2], raw))
	}
	valid := withCursor("12")
	duplicate := append(bytes.Clone(valid[:len(valid)-1]), ',')
	duplicate = append(duplicate, valid[1:]...)
	for _, tt := range []struct {
		name              string
		payload           []byte
		wantSegment       bool
		sourceEnvelope    bool
		candidateEnvelope bool
	}{
		{name: "behind definition", payload: withCursor("10"), wantSegment: true},
		{name: "below valid floor", payload: withCursor("-2"), wantSegment: true},
		{name: "wrong JSON type", payload: withCursor("\"12\""), wantSegment: true},
		{name: "numeric overflow", payload: withCursor("9223372036854775808"), wantSegment: true},
		{name: "truncated input", payload: bytes.Clone(valid[:len(valid)-1])},
		{name: "duplicate names", payload: duplicate, wantSegment: true},
		{name: "trailing data", payload: append(bytes.Clone(valid), []byte(" {}")...)},
		{name: "source envelope", payload: valid, sourceEnvelope: true},
		{name: "candidate envelope", payload: valid, candidateEnvelope: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "restore.db")
			db, durable := openCellLargeSegmentStoreForTest(t, path)
			previous := cellLargeSegmentEntityForTest(t, "previous", 10, false, "retained")
			if err := durable.Commit(previous); err != nil {
				t.Fatal(err)
			}
			if err := durable.AdvanceCursor("previous", 12); err != nil {
				t.Fatal(err)
			}
			published := false
			source := &countingLargeSegmentReader{reader: bytes.NewReader(tt.payload)}
			limit := int64(len(tt.payload)) + 4096
			if tt.sourceEnvelope {
				limit = int64(len(tt.payload)) - 1
			} else if tt.candidateEnvelope {
				limit = int64(len(tt.payload))
			}
			err := restoreCellLargeSegmentsForTest(t, context.Background(), source, int64(len(tt.payload)), durable, limit, func(*CellLargeSegments) error {
				published = true
				return nil
			})
			if err == nil || published {
				t.Fatalf("invalid restore was accepted: published=%v err=%v", published, err)
			}
			if tt.wantSegment && !strings.Contains(err.Error(), "large") {
				t.Fatalf("error lacks segment name: %v", err)
			}
			if strings.Contains(err.Error(), string(tt.payload)) || strings.Contains(err.Error(), "member-secret") || strings.Contains(err.Error(), "https://download.test/large.csv") {
				t.Fatalf("error exposed stored content: %v", err)
			}
			if tt.sourceEnvelope && (!errors.Is(err, ErrLargeSegmentEnvelopeExceeded) || source.reads != 0) {
				t.Fatalf("source envelope behavior changed: reads=%d err=%v", source.reads, err)
			}
			if tt.candidateEnvelope && !errors.Is(err, ErrLargeSegmentEnvelopeExceeded) {
				t.Fatalf("candidate envelope error = %v", err)
			}
			assertPrevious := func(store *persistent.LargeSegmentsStorage) {
				t.Helper()
				stored, fetchErr := store.Fetch("previous")
				if fetchErr != nil || !reflect.DeepEqual(stored, previous) || store.ChangeNumber("previous") != 12 {
					t.Fatalf("previous pair changed: stored=%+v cursor=%d err=%v", stored, store.ChangeNumber("previous"), fetchErr)
				}
				entities, fetchErr := store.FetchAll()
				if fetchErr != nil || !reflect.DeepEqual(entities, []persistent.LargeSegmentEntity{previous}) {
					t.Fatalf("invalid restore changed generation: entities=%+v err=%v", entities, fetchErr)
				}
			}
			assertPrevious(durable)
			if err := db.DBWrapper.(*persistent.BoltDBWrapper).Discard(); err != nil {
				t.Fatal(err)
			}
			_, durable = openCellLargeSegmentStoreForTest(t, path)
			assertPrevious(durable)
		})
	}
}

func TestCellLargeSegmentsRestoreTransientEmptyReadEffectiveCursor(t *testing.T) {
	entity := cellLargeSegmentEntityForTest(t, "large", 11, true, "key-b", "key-a")
	candidate, err := newCellLargeSegmentsWithCursors([]persistent.LargeSegmentEntity{entity}, map[string]int64{"large": 12})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(candidate.ExportSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	source := &scriptedLargeSegmentReader{results: []scriptedLargeSegmentReadResult{{}, {data: encoded}}}
	path := filepath.Join(t.TempDir(), "restore.db")
	db, durable := openCellLargeSegmentStoreForTest(t, path)
	published := false
	err = restoreCellLargeSegmentsForTest(t, context.Background(), source, int64(len(encoded)), durable, max(int64(len(encoded)), candidate.ConservativeBytes()), func(restored *CellLargeSegments) error {
		stored, fetchErr := durable.Fetch("large")
		if fetchErr != nil || !reflect.DeepEqual(stored, entity) || durable.ChangeNumber("large") != 12 {
			t.Fatalf("publication preceded durable pair: stored=%+v cursor=%d err=%v", stored, durable.ChangeNumber("large"), fetchErr)
		}
		published = true
		return nil
	})
	if err != nil || !published {
		t.Fatalf("transient-empty restore failed: published=%v err=%v", published, err)
	}
	if len(source.requests) < 2 {
		t.Fatalf("valid stream was not read after transient empty read: %v", source.requests)
	}
	for _, request := range source.requests {
		if request > largeSegmentRestoreReadBatchSize {
			t.Fatalf("source request exceeded 512-byte bound: %v", source.requests)
		}
	}
	if err := db.DBWrapper.(*persistent.BoltDBWrapper).Discard(); err != nil {
		t.Fatal(err)
	}
	_, durable = openCellLargeSegmentStoreForTest(t, path)
	stored, err := durable.Fetch("large")
	if err != nil || !reflect.DeepEqual(stored, entity) || durable.ChangeNumber("large") != 12 {
		t.Fatalf("reopened pair differs: stored=%+v cursor=%d err=%v", stored, durable.ChangeNumber("large"), err)
	}
}
