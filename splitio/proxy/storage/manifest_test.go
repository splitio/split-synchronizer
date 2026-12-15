package storage

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"reflect"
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
		Cursors:         GenerationCursors{Splits: 21, RuleBasedSegments: 22, Segments: map[string]int64{"seg": 23}, LargeSegments: map[string]int64{"ls": 24}},
		Complete:        true,
	}
}

func writeManifestForTest(t *testing.T, db *persistent.BoltDBWrapper, m GenerationManifest) {
	t.Helper()
	if err := db.Update(func(tx *bolt.Tx) error { return WriteGenerationManifest(tx, m) }); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}
}

func TestGenerationManifestRoundTripAndIdentityValidation(t *testing.T) {
	db := newManifestTestDB(t)

	if _, err := ReadGenerationManifest(db); err == nil {
		t.Fatal("expected error reading a missing manifest")
	}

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

	incomplete := testGenerationManifest()
	incomplete.Complete = false
	writeManifestForTest(t, db, incomplete)
	if _, err := ReadGenerationManifest(db); err == nil {
		t.Error("incomplete manifest was accepted")
	}

	wrongSchema := testGenerationManifest()
	wrongSchema.Schema = generationManifestSchema + 1
	writeManifestForTest(t, db, wrongSchema)
	if _, err := ReadGenerationManifest(db); err == nil {
		t.Error("unsupported schema was accepted")
	}

	if err := db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists(generationManifestBucket)
		if err != nil {
			return err
		}
		return bucket.Put(generationManifestKey, []byte("{not json"))
	}); err != nil {
		t.Fatalf("writing corrupt manifest: %v", err)
	}
	if _, err := ReadGenerationManifest(db); err == nil {
		t.Error("corrupt manifest was accepted")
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

func TestReadGenerationManifestRejectsInvalidIdentityAndHistory(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*GenerationManifest)
	}{
		{name: "zero generation", mutate: func(m *GenerationManifest) { m.Generation = 0 }},
		{name: "zero incarnation", mutate: func(m *GenerationManifest) { m.Incarnation = 0 }},
		{name: "history below empty marker", mutate: func(m *GenerationManifest) { m.HistoryFloor = -2 }},
		{name: "history above split cursor", mutate: func(m *GenerationManifest) { m.HistoryFloor = m.Cursors.Splits + 1 }},
		{name: "history above segment cursor", mutate: func(m *GenerationManifest) {
			m.HistoryFloor = m.Cursors.Segments["seg"] + 1
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newManifestTestDB(t)
			manifest := testGenerationManifest()
			tt.mutate(&manifest)
			writeManifestForTest(t, db, manifest)
			if _, err := ReadGenerationManifest(db); err == nil {
				t.Fatal("invalid generation manifest was accepted")
			}
		})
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
	manifest := testGenerationManifest()
	manifest.Cursors.Segments = map[string]int64{string(bytes.Repeat([]byte("s"), maxGenerationManifestBytes)): 1}
	err := db.Update(func(tx *bolt.Tx) error { return WriteGenerationManifest(tx, manifest) })
	if err == nil {
		t.Fatal("oversized manifest was written; it would fail every later restore")
	}
	if _, err = ReadGenerationManifest(db); err == nil {
		t.Fatal("rejected write left a readable manifest")
	}
}

func TestSameManifestStateComparesEnvironmentID(t *testing.T) {
	left, right := testGenerationManifest(), testGenerationManifest()
	right.EnvironmentID = "other"
	if sameManifestState(left, right) {
		t.Fatal("manifests with different environment IDs compare equal")
	}
}
