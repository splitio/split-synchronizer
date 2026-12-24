package storage_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/common/snapshot"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
)

func TestCellPersistenceIsolationAndAcknowledgment(t *testing.T) {
	dir := t.TempDir()
	pathA := filepath.Join(dir, "a.db")
	pathB := filepath.Join(dir, "b.db")
	snapshotPathA := filepath.Join(dir, "a.snapshot")
	snapshotPathB := filepath.Join(dir, "b.snapshot")
	registry, err := proxy.NewCellRegistry([]conf.CellConfig{
		{Reference: "cell-a", EnvironmentID: "environment-a", BoltPath: pathA, SnapshotPath: snapshotPathA},
		{Reference: "cell-b", EnvironmentID: "environment-b", BoltPath: pathB, SnapshotPath: snapshotPathB},
	})
	if err != nil {
		t.Fatalf("construct cell registry: %v", err)
	}
	entryA, err := registry.Resolve("cell-a")
	if err != nil {
		t.Fatalf("resolve cell A: %v", err)
	}
	entryB, err := registry.Resolve("cell-b")
	if err != nil {
		t.Fatalf("resolve cell B: %v", err)
	}
	if entryA.BoltPath() != pathA || entryB.BoltPath() != pathB || entryA.BoltPath() == entryB.BoltPath() {
		t.Fatalf("cell BoltPaths are not exact and isolated: A=%q B=%q", entryA.BoltPath(), entryB.BoltPath())
	}
	if entryA.SnapshotPath() != snapshotPathA || entryB.SnapshotPath() != snapshotPathB || entryA.SnapshotPath() == entryB.SnapshotPath() {
		t.Fatalf("cell SnapshotPaths are not exact and isolated: A=%q B=%q", entryA.SnapshotPath(), entryB.SnapshotPath())
	}

	dbA, err := persistent.NewBoltWrapper(entryA.BoltPath(), nil)
	if err != nil {
		t.Fatalf("open cell A: %v", err)
	}
	defer dbA.Discard()
	dbB, err := persistent.NewBoltWrapper(entryB.BoltPath(), nil)
	if err != nil {
		t.Fatalf("open cell B: %v", err)
	}
	defer dbB.Discard()
	logger := logging.NewLogger(nil)
	collectionA := persistent.NewSplitChangesCollection(dbA, logger)
	collectionB := persistent.NewSplitChangesCollection(dbB, logger)

	if err = collectionA.UpdateWithError([]dtos.SplitDTO{{Name: "flag-a", ChangeNumber: 11}}, nil, 11); err != nil {
		t.Fatalf("write cell A: %v", err)
	}
	if err = collectionB.UpdateWithError([]dtos.SplitDTO{{Name: "flag-b", ChangeNumber: 22}}, nil, 22); err != nil {
		t.Fatalf("write cell B: %v", err)
	}
	flagsA, err := collectionA.FetchAll()
	if err != nil || len(flagsA) != 1 || flagsA[0].Name != "flag-a" {
		t.Fatalf("cell A restored foreign state: %v %v", flagsA, err)
	}
	flagsB, err := collectionB.FetchAll()
	if err != nil || len(flagsB) != 1 || flagsB[0].Name != "flag-b" {
		t.Fatalf("cell B restored foreign state: %v %v", flagsB, err)
	}
	rawA, err := dbA.GetRawSnapshot()
	if err != nil || len(rawA) == 0 {
		t.Fatalf("cell A raw snapshot: bytes=%d err=%v", len(rawA), err)
	}
	rawB, err := dbB.GetRawSnapshot()
	if err != nil || len(rawB) == 0 || string(rawA) == string(rawB) {
		t.Fatalf("cell raw snapshots were not independent: err=%v", err)
	}

	if err = dbA.Discard(); err != nil {
		t.Fatalf("close cell A for restore: %v", err)
	}
	dbA, err = persistent.NewBoltWrapper(entryA.BoltPath(), nil)
	if err != nil {
		t.Fatalf("restore cell A: %v", err)
	}
	collectionA = persistent.NewSplitChangesCollection(dbA, logger)
	if collectionA.ChangeNumber() != 11 || collectionB.ChangeNumber() != 22 {
		t.Fatalf("cell cursors crossed: A=%d B=%d", collectionA.ChangeNumber(), collectionB.ChangeNumber())
	}

	if err = dbA.Discard(); err != nil {
		t.Fatalf("close cell A before failure: %v", err)
	}
	persistenceHealthyA := collectionA.UpdateWithError([]dtos.SplitDTO{{Name: "not-acknowledged", ChangeNumber: 33}}, nil, 33) == nil
	persistenceHealthyB := collectionB.UpdateWithError([]dtos.SplitDTO{{Name: "flag-b-2", ChangeNumber: 44}}, nil, 44) == nil
	if persistenceHealthyA || !persistenceHealthyB {
		t.Fatalf("persistence health crossed cells: A=%v B=%v", persistenceHealthyA, persistenceHealthyB)
	}
	if collectionA.ChangeNumber() != 11 || collectionB.ChangeNumber() != 44 {
		t.Fatalf("failed write changed acknowledgment: A=%d B=%d", collectionA.ChangeNumber(), collectionB.ChangeNumber())
	}

	reopenedA, err := persistent.NewBoltWrapper(entryA.BoltPath(), nil)
	if err != nil {
		t.Fatalf("reopen exact cell A BoltPath %q: %v", entryA.BoltPath(), err)
	}
	defer reopenedA.Discard()
	acknowledgedA := persistent.NewSplitChangesCollection(reopenedA, logger)
	flagsA, err = acknowledgedA.FetchAll()
	if err != nil || len(flagsA) != 1 || flagsA[0].Name != "flag-a" || acknowledgedA.ChangeNumber() != 11 {
		t.Fatalf("cell A durable acknowledgment is not isolated and stale-safe: flags=%v cursor=%d err=%v", flagsA, acknowledgedA.ChangeNumber(), err)
	}
	flagsB, err = collectionB.FetchAll()
	if err != nil || len(flagsB) != 2 || collectionB.ChangeNumber() != 44 {
		t.Fatalf("cell B advanced independently: flags=%v cursor=%d err=%v", flagsB, collectionB.ChangeNumber(), err)
	}
	seenB := make(map[string]bool, len(flagsB))
	for _, flag := range flagsB {
		seenB[flag.Name] = true
	}
	if !seenB["flag-b"] || !seenB["flag-b-2"] || seenB["flag-a"] || seenB["not-acknowledged"] {
		t.Fatalf("cell B contains foreign or unacknowledged state: %v", flagsB)
	}

	rawA, err = reopenedA.GetRawSnapshot()
	if err != nil {
		t.Fatalf("snapshot exact cell A BoltPath: %v", err)
	}
	rawB, err = dbB.GetRawSnapshot()
	if err != nil {
		t.Fatalf("snapshot exact cell B BoltPath: %v", err)
	}
	snapshotA, err := snapshot.New(snapshot.Metadata{Version: 1, Storage: snapshot.StorageBoltDB}, rawA)
	if err != nil {
		t.Fatalf("construct cell A snapshot: %v", err)
	}
	encodedSnapshotA, err := snapshotA.Encode()
	if err != nil {
		t.Fatalf("encode cell A snapshot: %v", err)
	}
	if err = os.WriteFile(entryA.SnapshotPath(), encodedSnapshotA, 0o600); err != nil {
		t.Fatalf("write exact cell A SnapshotPath: %v", err)
	}
	persistedSnapshotA, err := snapshot.DecodeFromFile(entryA.SnapshotPath())
	if err != nil {
		t.Fatalf("decode exact cell A SnapshotPath: %v", err)
	}
	persistedDataA, err := persistedSnapshotA.Data()
	if err != nil {
		t.Fatalf("restore cell A snapshot data: %v", err)
	}
	if !bytes.Equal(persistedDataA, rawA) || bytes.Equal(persistedDataA, rawB) {
		t.Fatal("cell A SnapshotPath did not restore its own acknowledged data")
	}

	snapshotB, err := snapshot.New(snapshot.Metadata{Version: 1, Storage: snapshot.StorageBoltDB}, rawB)
	if err != nil {
		t.Fatalf("construct cell B snapshot: %v", err)
	}
	encodedSnapshotB, err := snapshotB.Encode()
	if err != nil {
		t.Fatalf("encode cell B snapshot: %v", err)
	}
	if err = os.WriteFile(entryB.SnapshotPath(), encodedSnapshotB, 0o600); err != nil {
		t.Fatalf("write exact cell B SnapshotPath: %v", err)
	}
	persistedSnapshotB, err := snapshot.DecodeFromFile(entryB.SnapshotPath())
	if err != nil {
		t.Fatalf("decode exact cell B SnapshotPath: %v", err)
	}
	persistedDataB, err := persistedSnapshotB.Data()
	if err != nil {
		t.Fatalf("restore cell B snapshot data: %v", err)
	}
	if !bytes.Equal(persistedDataB, rawB) || bytes.Equal(persistedDataB, rawA) {
		t.Fatal("cell B SnapshotPath did not restore its own acknowledged data")
	}
}
