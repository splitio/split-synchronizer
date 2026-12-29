package storage_test

import (
	"path/filepath"
	"testing"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
)

func TestCellPersistenceIsolationAndAcknowledgment(t *testing.T) {
	dir := t.TempDir()
	pathA := filepath.Join(dir, "a.db")
	pathB := filepath.Join(dir, "b.db")
	dbA, err := persistent.NewBoltWrapper(pathA, nil)
	if err != nil {
		t.Fatalf("open cell A: %v", err)
	}
	defer dbA.Discard()
	dbB, err := persistent.NewBoltWrapper(pathB, nil)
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
	dbA, err = persistent.NewBoltWrapper(pathA, nil)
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
}
