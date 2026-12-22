package storage

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	bolt "go.etcd.io/bbolt"
)

func newManifestTestDB(t *testing.T) *persistent.BoltDBWrapper {
	t.Helper()
	db, err := persistent.NewBoltWrapper(filepath.Join(t.TempDir(), "manifest.db"), nil)
	if err != nil {
		t.Fatalf("opening bolt: %v", err)
	}
	t.Cleanup(func() { _ = db.Discard() })
	return db
}

func testGenerationManifest() GenerationManifest {
	return GenerationManifest{
		Schema:          generationManifestSchema,
		CellID:          "cell-1",
		EnvironmentID:   "env-id-1",
		EnvironmentHash: EnvironmentHash("env-1"),
		SpecVersion:     "1.2",
		FlagSets:        []string{"set-a", "set-b"},
		Generation:      7,
		Incarnation:     3,
		HistoryFloor:    11,
		Cursors:         GenerationCursors{Splits: 21, RuleBasedSegments: 22, Segments: map[string]int64{"seg": 23}, LargeSegments: map[string]int64{}},
		Complete:        true,
	}
}

func writeManifestForTest(t *testing.T, db *persistent.BoltDBWrapper, m GenerationManifest) {
	t.Helper()
	if err := db.Update(func(tx *bolt.Tx) error { return WriteGenerationManifest(tx, m) }); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}
}

// writeRawManifestForTest stores m as JSON without validation, so malformed manifests can reach the reader.
func writeRawManifestForTest(t *testing.T, db *persistent.BoltDBWrapper, m GenerationManifest) {
	t.Helper()
	encoded, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("encoding manifest: %v", err)
	}
	if err := db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists(generationManifestBucket)
		if err != nil {
			return err
		}
		return bucket.Put(generationManifestKey, encoded)
	}); err != nil {
		t.Fatalf("writing raw manifest: %v", err)
	}
}

func TestGenerationManifestRoundTripAndIdentityValidation(t *testing.T) {
	db := newManifestTestDB(t)

	want := testGenerationManifest()
	writeManifestForTest(t, db, want)
	got, err := ReadGenerationManifest(db)
	if err != nil {
		t.Fatalf("reading manifest: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip mismatch:\n got %+v\nwant %+v", got, want)
	}

	flagSets := []string{"set-a", "set-b"}
	if err := ValidateGenerationManifestIdentity(got, "cell-1", "env-id-1", "env-1", "1.2", flagSets); err != nil {
		t.Fatalf("matching identity rejected: %v", err)
	}
	wrong := map[string]func() error{
		"cell": func() error {
			return ValidateGenerationManifestIdentity(got, "cell-2", "env-id-1", "env-1", "1.2", flagSets)
		},
		"environment": func() error {
			return ValidateGenerationManifestIdentity(got, "cell-1", "env-id-1", "env-2", "1.2", flagSets)
		},
		"environment ID": func() error {
			return ValidateGenerationManifestIdentity(got, "cell-1", "env-id-2", "env-1", "1.2", flagSets)
		},
		"spec": func() error {
			return ValidateGenerationManifestIdentity(got, "cell-1", "env-id-1", "env-1", "1.3", flagSets)
		},
		"flag-set": func() error {
			return ValidateGenerationManifestIdentity(got, "cell-1", "env-id-1", "env-1", "1.2", []string{"set-a"})
		},
	}
	for name, check := range wrong {
		if err := check(); err == nil {
			t.Errorf("%s mismatch was accepted", name)
		}
	}

	if err := ValidateGenerationManifestState(got, want); err != nil {
		t.Fatalf("matching complete generation state rejected: %v", err)
	}
	divergent := map[string]func(*GenerationManifest){
		"schema":               func(m *GenerationManifest) { m.Schema++ },
		"cell ID":              func(m *GenerationManifest) { m.CellID = "other-cell" },
		"environment ID":       func(m *GenerationManifest) { m.EnvironmentID = "other-environment-id" },
		"environment hash":     func(m *GenerationManifest) { m.EnvironmentHash += "-other" },
		"spec version":         func(m *GenerationManifest) { m.SpecVersion = "9.9" },
		"flag sets":            func(m *GenerationManifest) { m.FlagSets = []string{"set-a"} },
		"large segment cursor": func(m *GenerationManifest) { m.Cursors.LargeSegments = map[string]int64{"large": 12} },
		"generation":           func(m *GenerationManifest) { m.Generation++ },
		"incarnation":          func(m *GenerationManifest) { m.Incarnation++ },
		"history floor":        func(m *GenerationManifest) { m.HistoryFloor-- },
		"split cursor":         func(m *GenerationManifest) { m.Cursors.Splits++ },
		"rule cursor":          func(m *GenerationManifest) { m.Cursors.RuleBasedSegments++ },
		"segment cursor":       func(m *GenerationManifest) { m.Cursors.Segments["seg"]++ },
		"completion":           func(m *GenerationManifest) { m.Complete = false },
	}
	for name, mutate := range divergent {
		t.Run("divergent "+name, func(t *testing.T) {
			candidate := testGenerationManifest()
			mutate(&candidate)
			if err := ValidateGenerationManifestState(candidate, want); !errors.Is(err, ErrGenerationManifestDivergence) {
				t.Fatalf("divergence error = %v, want ErrGenerationManifestDivergence", err)
			}
		})
	}

	leftIncomplete := testGenerationManifest()
	leftIncomplete.Complete = false
	rightIncomplete := testGenerationManifest()
	rightIncomplete.Complete = false
	if err := ValidateGenerationManifestState(leftIncomplete, rightIncomplete); !errors.Is(err, ErrGenerationManifestDivergence) {
		t.Fatalf("two incomplete manifests error = %v, want controlled ErrGenerationManifestDivergence", err)
	}

	incomplete := testGenerationManifest()
	incomplete.Complete = false
	writeRawManifestForTest(t, db, incomplete)
	if _, err := ReadGenerationManifest(db); err == nil {
		t.Error("incomplete manifest was accepted")
	}

	wrongSchema := testGenerationManifest()
	wrongSchema.Schema = generationManifestSchema + 1
	writeRawManifestForTest(t, db, wrongSchema)
	if _, err := ReadGenerationManifest(db); err == nil {
		t.Error("unsupported schema was accepted")
	}

	if err := db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists(generationManifestBucket)
		if err != nil {
			return err
		}
		return bucket.Put(generationManifestKey, oversizedManifestJSON(maxGenerationManifestBytes+1))
	}); err != nil {
		t.Fatalf("writing oversized manifest: %v", err)
	}
	if _, err := ReadGenerationManifest(db); err == nil {
		t.Error("oversized manifest was accepted")
	}

	if err := db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists(generationManifestBucket)
		if err != nil {
			return err
		}
		return bucket.Put(generationManifestKey, oversizedManifestJSON(maxGenerationManifestBytes))
	}); err != nil {
		t.Fatalf("writing max-size manifest: %v", err)
	}
	if _, err := ReadGenerationManifest(db); err != nil {
		t.Errorf("manifest at the size limit was rejected: %v", err)
	}

	if err := db.Update(func(tx *bolt.Tx) error {
		return tx.DeleteBucket(generationManifestBucket)
	}); err != nil {
		t.Fatalf("deleting manifest bucket: %v", err)
	}
	if _, err := ReadGenerationManifest(db); err == nil {
		t.Error("manifest without completion marker was accepted")
	}
}

func TestValidateGenerationManifestIdentityFlagSetOrder(t *testing.T) {
	m := testGenerationManifest()
	validate := func(flagSets []string) error {
		return ValidateGenerationManifestIdentity(m, m.CellID, m.EnvironmentID, "env-1", m.SpecVersion, flagSets)
	}

	reordered := []string{"set-b", "set-a"}
	if err := validate(reordered); err != nil {
		t.Fatalf("reordered but equal flag sets rejected: %v", err)
	}
	if reordered[0] != "set-b" || reordered[1] != "set-a" {
		t.Fatalf("input flag sets were mutated: %v", reordered)
	}
	if err := validate([]string{"set-a", "set-c"}); err == nil {
		t.Fatal("different flag sets accepted")
	}
	if err := validate([]string{"set-a"}); err == nil {
		t.Fatal("subset of flag sets accepted")
	}
	if m.FlagSets[0] != "set-a" || m.FlagSets[1] != "set-b" {
		t.Fatalf("manifest flag sets were mutated: %v", m.FlagSets)
	}
}

func TestReadGenerationManifestRejectsInvalidIdentityAndHistory(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*GenerationManifest)
		wantErr string
	}{
		{name: "zero generation", mutate: func(m *GenerationManifest) { m.Generation = 0 }},
		{name: "zero incarnation", mutate: func(m *GenerationManifest) { m.Incarnation = 0 }},
		{name: "history below empty marker", mutate: func(m *GenerationManifest) { m.HistoryFloor = -2 }},
		{name: "history above split cursor", mutate: func(m *GenerationManifest) { m.HistoryFloor = m.Cursors.Splits + 1 }},
		{name: "history above segment cursor", mutate: func(m *GenerationManifest) {
			// Only the segment cursor falls below the floor; splits (21) and rule-based segments (22) stay above it.
			m.Cursors.Segments["seg"] = m.HistoryFloor - 1
		}, wantErr: "exceeds cursor 10"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newManifestTestDB(t)
			manifest := testGenerationManifest()
			tt.mutate(&manifest)
			writeRawManifestForTest(t, db, manifest)
			_, err := ReadGenerationManifest(db)
			if err == nil {
				t.Fatal("invalid generation manifest was accepted")
			}
			if tt.wantErr != "" && !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error %q does not contain %q", err.Error(), tt.wantErr)
			}
		})
	}
}

func TestWriteGenerationManifestRejectsInvalidManifests(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*GenerationManifest)
		wantErr string
	}{
		{name: "incomplete", mutate: func(m *GenerationManifest) { m.Complete = false }},
		{name: "unsupported schema", mutate: func(m *GenerationManifest) { m.Schema = generationManifestSchema + 1 }},
		{name: "zero generation", mutate: func(m *GenerationManifest) { m.Generation = 0 }},
		{name: "zero incarnation", mutate: func(m *GenerationManifest) { m.Incarnation = 0 }},
		{name: "history below empty marker", mutate: func(m *GenerationManifest) { m.HistoryFloor = -2 }},
		{name: "history above split cursor", mutate: func(m *GenerationManifest) { m.HistoryFloor = m.Cursors.Splits + 1 }},
		{name: "history above segment cursor", mutate: func(m *GenerationManifest) {
			m.Cursors.Segments["seg"] = m.HistoryFloor - 1
		}, wantErr: "exceeds cursor 10"},
		{name: "large segment cursor", mutate: func(m *GenerationManifest) { m.Cursors.LargeSegments = map[string]int64{"large": 1} }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newManifestTestDB(t)
			manifest := testGenerationManifest()
			tt.mutate(&manifest)
			err := db.Update(func(tx *bolt.Tx) error { return WriteGenerationManifest(tx, manifest) })
			if err == nil {
				t.Fatal("invalid generation manifest was written")
			}
			if tt.wantErr != "" && !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("WriteGenerationManifest() error = %v, want containing %q", err, tt.wantErr)
			}
			if _, err := ReadGenerationManifest(db); err == nil {
				t.Fatal("rejected write left a readable manifest")
			}
		})
	}
}

func TestGenerationManifestRequiresEmptyLargeSegmentCursors(t *testing.T) {
	db := newManifestTestDB(t)
	for name, cursors := range map[string]map[string]int64{"nil": nil, "empty": {}} {
		t.Run(name, func(t *testing.T) {
			manifest := testGenerationManifest()
			manifest.Cursors.LargeSegments = cursors
			writeManifestForTest(t, db, manifest)
			got, err := ReadGenerationManifest(db)
			if err != nil {
				t.Fatalf("manifest with empty large segment cursors rejected: %v", err)
			}
			if len(got.Cursors.LargeSegments) != 0 {
				t.Fatalf("large segment cursors = %v, want empty", got.Cursors.LargeSegments)
			}
		})
	}

	previous := testGenerationManifest()
	writeManifestForTest(t, db, previous)
	manifest := previous
	manifest.Cursors.LargeSegments = map[string]int64{"large": 24}
	err := db.Update(func(tx *bolt.Tx) error { return WriteGenerationManifest(tx, manifest) })
	if !errors.Is(err, ErrLargeSegmentsRebuildRequired) {
		t.Fatalf("writing large segment cursors: %v, want ErrLargeSegmentsRebuildRequired", err)
	}
	durable, err := ReadGenerationManifest(db)
	if err != nil {
		t.Fatalf("reading previous manifest after rejected write: %v", err)
	}
	if !reflect.DeepEqual(durable, previous) {
		t.Fatalf("rejected write replaced durable manifest:\n got %+v\nwant %+v", durable, previous)
	}
	writeRawManifestForTest(t, db, manifest)
	if _, err := ReadGenerationManifest(db); !errors.Is(err, ErrLargeSegmentsRebuildRequired) {
		t.Fatalf("reading large segment cursors: %v, want ErrLargeSegmentsRebuildRequired", err)
	}
}

// oversizedManifestJSON returns a valid complete manifest padded with trailing whitespace to size bytes.
func oversizedManifestJSON(size int) []byte {
	encoded, err := json.Marshal(testGenerationManifest())
	if err != nil {
		panic(err)
	}
	return append(encoded, bytes.Repeat([]byte(" "), size-len(encoded))...)
}

func TestWriteGenerationManifestRejectsOversizedManifest(t *testing.T) {
	db := newManifestTestDB(t)
	previous := testGenerationManifest()
	writeManifestForTest(t, db, previous)
	manifest := testGenerationManifest()
	manifest.Generation++
	manifest.Cursors.Segments = map[string]int64{string(bytes.Repeat([]byte("s"), maxGenerationManifestBytes)): 1}
	err := db.Update(func(tx *bolt.Tx) error { return WriteGenerationManifest(tx, manifest) })
	if err == nil {
		t.Fatal("oversized manifest was written; it would fail every later restore")
	}
	durable, readErr := ReadGenerationManifest(db)
	if readErr != nil {
		t.Fatalf("rejected write destroyed the previous durable identity: %v", readErr)
	}
	if !reflect.DeepEqual(previous, durable) {
		t.Fatalf("rejected write replaced durable identity:\n got %+v\nwant %+v", durable, previous)
	}
}

func TestGenerationManifestEnclosingFeasibility(t *testing.T) {
	manifest := testGenerationManifest()
	manifest.Generation++
	manifest.Cursors.Segments = map[string]int64{"segment-a": 23, "segment-b": 24}
	const otherEnclosingBytes = int64(97)
	required, err := GenerationManifestRequiredBytes(manifest, otherEnclosingBytes)
	if err != nil {
		t.Fatalf("calculating enclosing requirement: %v", err)
	}
	encoded, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	independentRequired := int64(len(encoded)) + otherEnclosingBytes + 64
	for name := range manifest.Cursors.Segments {
		independentRequired += int64(40 + len(name))
	}
	for name := range manifest.Cursors.LargeSegments {
		independentRequired += int64(40 + len(name))
	}
	if required != independentRequired {
		t.Fatalf("requirement = %d, independent encoded/other/64/cursor formula = %d", required, independentRequired)
	}
	if required <= int64(len(encoded))+otherEnclosingBytes {
		t.Fatalf("requirement %d does not include cursor-map ownership beyond serialized %d", required, len(encoded))
	}

	for _, tt := range []struct {
		name    string
		limit   int64
		wantErr bool
	}{
		{name: "above envelope", limit: required - 1, wantErr: true},
		{name: "at envelope", limit: required},
		{name: "below envelope with headroom", limit: required + 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db := newManifestTestDB(t)
			previous := testGenerationManifest()
			writeManifestForTest(t, db, previous)
			err := db.Update(func(tx *bolt.Tx) error {
				return WriteGenerationManifestWithinEnvelope(tx, manifest, GenerationManifestEnvelope{
					MaxBytes:   tt.limit,
					OtherBytes: otherEnclosingBytes,
				})
			})
			if (err != nil) != tt.wantErr {
				t.Fatalf("write error = %v, wantErr %v", err, tt.wantErr)
			}
			got, readErr := ReadGenerationManifest(db)
			if readErr != nil {
				t.Fatalf("reading durable identity: %v", readErr)
			}
			want := manifest
			if tt.wantErr {
				want = previous
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("durable identity mismatch:\n got %+v\nwant %+v", got, want)
			}
		})
	}
}

func TestSameManifestStateComparesEnvironmentID(t *testing.T) {
	left, right := testGenerationManifest(), testGenerationManifest()
	right.EnvironmentID = "other"
	if sameManifestState(left, right) {
		t.Fatal("manifests with different environment IDs compare equal")
	}
}

func TestReadGenerationManifestReportsMissingDistinctly(t *testing.T) {
	db := newManifestTestDB(t)
	if _, err := ReadGenerationManifest(db); !errors.Is(err, ErrGenerationManifestMissing) {
		t.Fatalf("expected ErrGenerationManifestMissing, got %v", err)
	}

	writeManifestForTest(t, db, testGenerationManifest())
	if err := db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(generationManifestBucket).Put(generationManifestKey, []byte("not json"))
	}); err != nil {
		t.Fatalf("corrupting manifest: %v", err)
	}
	_, err := ReadGenerationManifest(db)
	if err == nil || errors.Is(err, ErrGenerationManifestMissing) {
		t.Fatalf("corrupt manifest must not read as missing, got %v", err)
	}
}

func TestGenerationManifestJSONNamingIsSnakeCase(t *testing.T) {
	encoded, err := json.Marshal(testGenerationManifest())
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Cursors map[string]json.RawMessage `json:"cursors"`
	}
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"splits", "rule_based_segments", "segments", "large_segments"} {
		if _, ok := decoded.Cursors[key]; !ok {
			t.Errorf("cursor key %q missing from %s", key, encoded)
		}
	}
	if len(decoded.Cursors) != 4 {
		t.Errorf("unexpected cursor keys in %s", encoded)
	}
}
