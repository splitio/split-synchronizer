package snapshot

import (
	"bytes"
	"encoding/binary"
	"encoding/gob"
	"errors"
	"math"
	"reflect"
	"testing"
)

func TestSnapshot(t *testing.T) {
	data4Test := []byte("Some Snapshot Data")
	storage4Test := uint64(4321)
	version4Test := uint64(123456)
	meta4Test := Metadata{Storage: storage4Test, Version: version4Test}

	snapshot, err := New(meta4Test, data4Test)
	if err != nil {
		t.Error(err)
	}

	encoded, err := snapshot.Encode()
	if err != nil {
		t.Error(err)
	}

	decodedSnapshot, err := Decode(encoded)
	if err != nil {
		t.Error(err)
	}

	if decodedSnapshot.Meta().Storage != storage4Test {
		t.Error("Metadata Storage invalid value")
	}

	if decodedSnapshot.Meta().Version != version4Test {
		t.Error("Metadata Version invalid value")
	}

	decodedData, err := decodedSnapshot.Data()
	if err != nil {
		t.Error(err)
	}

	if string(decodedData) != string(data4Test) {
		t.Error("invalid decoded data")
	}

	if decodedSnapshot.Meta().Checksum != "" || decodedSnapshot.Meta().FlagSpecVersion != "" {
		t.Error("new metadata fields should be empty when they were not set")
	}

	withChecksum := Metadata{
		Storage:         storage4Test,
		Version:         version4Test,
		Checksum:        PayloadChecksum(data4Test),
		FlagSpecVersion: "1.3",
	}
	encodedNew, err := New(withChecksum, data4Test)
	if err != nil {
		t.Error(err)
	}
	raw, err := encodedNew.Encode()
	if err != nil {
		t.Error(err)
	}
	decodedNew, err := Decode(raw)
	if err != nil {
		t.Error(err)
	}
	if decodedNew.Meta().Checksum != withChecksum.Checksum || decodedNew.Meta().FlagSpecVersion != "1.3" {
		t.Error("checksum and flag spec version were not preserved")
	}
}

type legacySnapshotMetadata struct {
	Version         uint64
	Storage         uint64
	Hash            string
	Checksum        string
	FlagSpecVersion string
}

type generationOnlyCellSnapshotMetadata struct {
	Schema               int
	CellID               string
	EnvironmentID        string
	EnvironmentHash      string
	SpecVersion          string
	FlagSets             []string
	Generation           uint64
	HistoryFloor         int64
	Cursors              CellSnapshotCursors
	Complete             bool
	LargeSegmentsRebuild map[string]int64
}

func completeCellSnapshotMetadata() CellSnapshotMetadata {
	return CellSnapshotMetadata{
		Schema:          CellSnapshotMetadataSchema,
		CellID:          "cell-a",
		EnvironmentID:   "environment-id",
		EnvironmentHash: "environment-hash",
		SpecVersion:     "1.3",
		FlagSets:        []string{"alpha", "beta"},
		Generation:      17,
		HistoryFloor:    100,
		Cursors: CellSnapshotCursors{
			Splits:            130,
			RuleBasedSegments: 120,
			Segments:          map[string]int64{"segment-a": 110},
		},
		Complete:             true,
		LargeSegmentsRebuild: map[string]int64{"large-segment-a": 115},
	}
}

func encodeSnapshotForTest(t *testing.T, meta Metadata, payload []byte) []byte {
	t.Helper()
	snap, err := New(meta, payload)
	if err != nil {
		t.Fatalf("creating snapshot: %v", err)
	}
	encoded, err := snap.Encode()
	if err != nil {
		t.Fatalf("encoding snapshot: %v", err)
	}
	return encoded
}

func encodeRawSnapshotForTest(t *testing.T, meta any, data []byte) []byte {
	t.Helper()
	var metadata bytes.Buffer
	if err := gob.NewEncoder(&metadata).Encode(meta); err != nil {
		t.Fatalf("encoding raw metadata: %v", err)
	}
	encoded := make([]byte, 8+metadata.Len()+len(data))
	binary.LittleEndian.PutUint64(encoded[:8], uint64(metadata.Len()))
	copy(encoded[8:], metadata.Bytes())
	copy(encoded[8+metadata.Len():], data)
	return encoded
}

func encodeRawCellSnapshotForTest(t *testing.T, meta Metadata, payload []byte) []byte {
	t.Helper()
	compressed, err := New(Metadata{}, payload)
	if err != nil {
		t.Fatalf("creating compressed payload: %v", err)
	}
	return encodeRawSnapshotForTest(t, meta, compressed.data)
}

func TestCellSnapshotMetadataCopyBoundary(t *testing.T) {
	payload := []byte("cell snapshot payload")
	want := completeCellSnapshotMetadata()
	mutate := func(cell *CellSnapshotMetadata) {
		cell.CellID = "mutated-cell"
		cell.FlagSets[0] = "mutated-flag-set"
		cell.Cursors.Segments["segment-a"] = 999
		cell.LargeSegmentsRebuild["large-segment-a"] = 999
	}

	t.Run("constructor input", func(t *testing.T) {
		cell := completeCellSnapshotMetadata()
		snap, err := New(Metadata{FlagSpecVersion: cell.SpecVersion, Cell: &cell}, payload)
		if err != nil {
			t.Fatalf("creating snapshot: %v", err)
		}
		mutate(&cell)
		got := snap.Meta().Cell
		if got == nil || !reflect.DeepEqual(*got, want) {
			t.Fatalf("constructor input mutated snapshot metadata:\n got: %#v\nwant: %#v", got, want)
		}
	})

	t.Run("metadata result", func(t *testing.T) {
		cell := completeCellSnapshotMetadata()
		snap, err := New(Metadata{FlagSpecVersion: cell.SpecVersion, Cell: &cell}, payload)
		if err != nil {
			t.Fatalf("creating snapshot: %v", err)
		}
		mutate(snap.Meta().Cell)
		got := snap.Meta().Cell
		if got == nil || !reflect.DeepEqual(*got, want) {
			t.Fatalf("metadata result mutated snapshot metadata:\n got: %#v\nwant: %#v", got, want)
		}
	})
}

func TestCellSnapshotMetadataRoundTrip(t *testing.T) {
	payload := []byte("cell snapshot payload")
	cell := completeCellSnapshotMetadata()
	encoded := encodeSnapshotForTest(t, Metadata{
		Version:         7,
		Storage:         StorageBoltDB,
		Checksum:        PayloadChecksum(payload),
		FlagSpecVersion: cell.SpecVersion,
		Cell:            &cell,
	}, payload)

	decoded, err := Decode(encoded)
	if err != nil {
		t.Fatalf("decoding complete cell snapshot: %v", err)
	}
	got := decoded.Meta()
	if got.Cell == nil {
		t.Fatal("cell metadata was not preserved")
	}
	if !reflect.DeepEqual(*got.Cell, cell) {
		t.Fatalf("cell metadata mismatch:\n got: %#v\nwant: %#v", *got.Cell, cell)
	}
	if err := got.ValidateCellIdentity(cell.CellID, cell.EnvironmentID, cell.EnvironmentHash, cell.SpecVersion, []string{"beta", "alpha"}); err != nil {
		t.Fatalf("validating cell identity: %v", err)
	}
	decodedPayload, err := decoded.Data()
	if err != nil {
		t.Fatalf("decompressing payload: %v", err)
	}
	if !bytes.Equal(decodedPayload, payload) {
		t.Fatalf("payload mismatch: got %q want %q", decodedPayload, payload)
	}

	t.Run("identity mismatches", func(t *testing.T) {
		tests := []struct {
			name            string
			cellID          string
			environmentID   string
			environmentHash string
			specVersion     string
			flagSets        []string
		}{
			{"cell", "other-cell", cell.EnvironmentID, cell.EnvironmentHash, cell.SpecVersion, cell.FlagSets},
			{"environment ID", cell.CellID, "other-environment", cell.EnvironmentHash, cell.SpecVersion, cell.FlagSets},
			{"environment hash", cell.CellID, cell.EnvironmentID, "other-hash", cell.SpecVersion, cell.FlagSets},
			{"spec", cell.CellID, cell.EnvironmentID, cell.EnvironmentHash, "other-spec", cell.FlagSets},
			{"flag sets", cell.CellID, cell.EnvironmentID, cell.EnvironmentHash, cell.SpecVersion, []string{"alpha", "other"}},
		}
		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				err := got.ValidateCellIdentity(test.cellID, test.environmentID, test.environmentHash, test.specVersion, test.flagSets)
				if !errors.Is(err, ErrCellSnapshotMetadata) {
					t.Fatalf("expected stable cell metadata error, got %v", err)
				}
			})
		}
	})

	t.Run("outer and nested spec versions must agree", func(t *testing.T) {
		mismatched := completeCellSnapshotMetadata()
		metadata := Metadata{FlagSpecVersion: "1.2", Cell: &mismatched}
		t.Run("validation", func(t *testing.T) {
			err := metadata.ValidateCellIdentity(mismatched.CellID, mismatched.EnvironmentID, mismatched.EnvironmentHash, mismatched.SpecVersion, mismatched.FlagSets)
			if !errors.Is(err, ErrCellSnapshotMetadata) {
				t.Fatalf("validating conflicting spec identity: %v", err)
			}
		})
		t.Run("construction", func(t *testing.T) {
			snap, err := New(metadata, payload)
			if !errors.Is(err, ErrCellSnapshotMetadata) {
				t.Fatalf("creating conflicting spec identity: %v", err)
			}
			if snap != nil {
				t.Fatal("conflicting spec identity returned a snapshot")
			}
		})
		t.Run("decode", func(t *testing.T) {
			decoded, err := Decode(encodeRawCellSnapshotForTest(t, metadata, payload))
			if !errors.Is(err, ErrCellSnapshotMetadata) {
				t.Fatalf("decoding conflicting spec identity: %v", err)
			}
			if decoded != nil {
				t.Fatal("conflicting spec identity returned servable data")
			}
		})
	})

	t.Run("partial states", func(t *testing.T) {
		tests := []struct {
			name   string
			mutate func(*CellSnapshotMetadata)
		}{
			{"cell ID", func(cell *CellSnapshotMetadata) { cell.CellID = "" }},
			{"environment ID", func(cell *CellSnapshotMetadata) { cell.EnvironmentID = "" }},
			{"environment hash", func(cell *CellSnapshotMetadata) { cell.EnvironmentHash = "" }},
			{"spec", func(cell *CellSnapshotMetadata) { cell.SpecVersion = "" }},
			{"generation", func(cell *CellSnapshotMetadata) { cell.Generation = 0 }},
			{"completion", func(cell *CellSnapshotMetadata) { cell.Complete = false }},
			{"history floor", func(cell *CellSnapshotMetadata) { cell.HistoryFloor = -2 }},
			{"split cursor", func(cell *CellSnapshotMetadata) { cell.Cursors.Splits = cell.HistoryFloor - 1 }},
			{"rule based cursor", func(cell *CellSnapshotMetadata) { cell.Cursors.RuleBasedSegments = cell.HistoryFloor - 1 }},
			{"segment cursor", func(cell *CellSnapshotMetadata) { cell.Cursors.Segments["segment-a"] = cell.HistoryFloor - 1 }},
			{"large segment rebuild cursor", func(cell *CellSnapshotMetadata) { cell.LargeSegmentsRebuild["large-segment-a"] = cell.HistoryFloor - 1 }},
		}
		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				partial := completeCellSnapshotMetadata()
				test.mutate(&partial)
				metadata := Metadata{Cell: &partial, FlagSpecVersion: partial.SpecVersion}
				snap, err := New(metadata, payload)
				if !errors.Is(err, ErrCellSnapshotMetadata) {
					t.Fatalf("creating partial snapshot: expected stable cell metadata error, got %v", err)
				}
				if snap != nil {
					t.Fatal("partial snapshot construction returned a snapshot")
				}
				decoded, err := Decode(encodeRawCellSnapshotForTest(t, metadata, payload))
				if !errors.Is(err, ErrCellSnapshotMetadata) {
					t.Fatalf("decoding partial snapshot: expected stable cell metadata error, got %v", err)
				}
				if decoded != nil {
					t.Fatal("partial snapshot returned servable data")
				}
			})
		}
	})

	t.Run("unsupported state", func(t *testing.T) {
		unsupported := completeCellSnapshotMetadata()
		unsupported.Schema++
		metadata := Metadata{Cell: &unsupported, FlagSpecVersion: unsupported.SpecVersion}
		snap, err := New(metadata, payload)
		if !errors.Is(err, ErrCellSnapshotMetadata) {
			t.Fatalf("creating unsupported snapshot: expected stable cell metadata error, got %v", err)
		}
		if snap != nil {
			t.Fatal("unsupported snapshot construction returned a snapshot")
		}
		decoded, err := Decode(encodeRawCellSnapshotForTest(t, metadata, payload))
		if !errors.Is(err, ErrCellSnapshotMetadata) {
			t.Fatalf("decoding unsupported snapshot: expected stable cell metadata error, got %v", err)
		}
		if decoded != nil {
			t.Fatal("unsupported snapshot returned servable data")
		}
	})

	t.Run("corrupt gob", func(t *testing.T) {
		encoded := make([]byte, 11)
		binary.LittleEndian.PutUint64(encoded[:8], 3)
		copy(encoded[8:], []byte{1, 2, 3})
		decoded, err := Decode(encoded)
		if !errors.Is(err, ErrMetadataRead) {
			t.Fatalf("expected metadata read error, got %v", err)
		}
		if decoded != nil {
			t.Fatal("corrupt snapshot returned servable data")
		}
	})

	t.Run("corrupt metadata lengths", func(t *testing.T) {
		tests := []struct {
			name         string
			metadataSize uint64
			snapshotSize int
		}{
			{"metadata exceeds empty snapshot", 1, 8},
			{"metadata exceeds snapshot", 9, 8},
			{"size overflows int", math.MaxUint64, 8},
		}
		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				encoded := make([]byte, test.snapshotSize)
				binary.LittleEndian.PutUint64(encoded[:8], test.metadataSize)
				decoded, err := Decode(encoded)
				if !errors.Is(err, ErrSnapshotSize) {
					t.Fatalf("expected snapshot size error, got %v", err)
				}
				if decoded != nil {
					t.Fatal("truncated snapshot returned servable data")
				}
			})
		}
	})
}

func TestCellSnapshotMetadataCompatibility(t *testing.T) {
	payload := []byte("cell snapshot payload")
	cell := completeCellSnapshotMetadata()
	compressed, err := New(Metadata{}, payload)
	if err != nil {
		t.Fatalf("creating compressed legacy payload: %v", err)
	}

	t.Run("pre-cell snapshot", func(t *testing.T) {
		legacy := legacySnapshotMetadata{
			Version:         7,
			Storage:         StorageBoltDB,
			Hash:            "legacy-hash",
			Checksum:        PayloadChecksum(payload),
			FlagSpecVersion: "1.3",
		}
		legacyDecoded, err := Decode(encodeRawSnapshotForTest(t, legacy, compressed.data))
		if err != nil {
			t.Fatalf("decoding legacy metadata: %v", err)
		}
		if legacyDecoded.Meta().Cell != nil || legacyDecoded.Meta().Hash != legacy.Hash {
			t.Fatalf("legacy metadata was not preserved: %#v", legacyDecoded.Meta())
		}
		legacyPayload, err := legacyDecoded.Data()
		if err != nil || !bytes.Equal(legacyPayload, payload) {
			t.Fatalf("legacy payload mismatch: payload %q, error %v", legacyPayload, err)
		}
		if err := legacyDecoded.Meta().ValidateCellIdentity(cell.CellID, cell.EnvironmentID, cell.EnvironmentHash, cell.SpecVersion, cell.FlagSets); !errors.Is(err, ErrCellSnapshotMetadata) {
			t.Fatalf("multi-cell validation accepted missing identity: %v", err)
		}
	})

	t.Run("legacy reader", func(t *testing.T) {
		expanded, err := metaToBytes(Metadata{Version: 9, Storage: StorageBoltDB, Cell: &cell})
		if err != nil {
			t.Fatalf("encoding expanded metadata: %v", err)
		}
		var contracted legacySnapshotMetadata
		if err := gob.NewDecoder(bytes.NewReader(expanded)).Decode(&contracted); err != nil {
			t.Fatalf("decoding expanded metadata as legacy: %v", err)
		}
		if contracted.Version != 9 || contracted.Storage != StorageBoltDB {
			t.Fatalf("legacy fields were not preserved during contraction: %#v", contracted)
		}
	})

	t.Run("generation-only cell metadata", func(t *testing.T) {
		generationOnly := generationOnlyCellSnapshotMetadata{
			Schema:          CellSnapshotMetadataSchema,
			CellID:          "cell-a",
			EnvironmentID:   "environment-id",
			EnvironmentHash: "environment-hash",
			SpecVersion:     "1.3",
			FlagSets:        []string{"alpha", "beta"},
			Generation:      17,
			HistoryFloor:    100,
			Cursors: CellSnapshotCursors{
				Splits:            130,
				RuleBasedSegments: 120,
				Segments:          map[string]int64{"segment-a": 110},
			},
			Complete:             true,
			LargeSegmentsRebuild: map[string]int64{"large-segment-a": 115},
		}
		metadata := struct {
			Checksum        string
			FlagSpecVersion string
			Cell            *generationOnlyCellSnapshotMetadata
		}{
			Checksum:        PayloadChecksum(payload),
			FlagSpecVersion: cell.SpecVersion,
			Cell:            &generationOnly,
		}
		decoded, err := Decode(encodeRawSnapshotForTest(t, metadata, compressed.data))
		if err != nil {
			t.Fatalf("decoding generation-only cell metadata: %v", err)
		}
		got := decoded.Meta().Cell
		if got == nil || got.CellID != cell.CellID || got.Generation != cell.Generation {
			t.Fatalf("cell metadata was not preserved: %#v", got)
		}
		decodedPayload, err := decoded.Data()
		if err != nil || !bytes.Equal(decodedPayload, payload) {
			t.Fatalf("payload mismatch: payload %q, error %v", decodedPayload, err)
		}
	})
}
