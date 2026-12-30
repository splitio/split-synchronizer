package proxy

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/splitio/split-synchronizer/v5/splitio/common/snapshot"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func cellSnapshotFile(t *testing.T, runtime *MultiEnvironmentRuntime, reference string, mutate func(*snapshot.CellSnapshotMetadata)) string {
	t.Helper()
	cell, err := runtime.resolve(reference)
	require.NoError(t, err)
	manifest, err := durableManifest(t, runtime, reference)
	require.NoError(t, err)
	payload, err := os.ReadFile(cell.entry.BoltPath())
	require.NoError(t, err)
	meta := &snapshot.CellSnapshotMetadata{
		Schema:          snapshot.CellSnapshotMetadataSchema,
		CellID:          manifest.CellID,
		EnvironmentID:   manifest.EnvironmentID,
		EnvironmentHash: manifest.EnvironmentHash,
		SpecVersion:     manifest.SpecVersion,
		FlagSets:        manifest.FlagSets,
		Generation:      manifest.Generation,
		HistoryFloor:    manifest.HistoryFloor,
		Cursors: snapshot.CellSnapshotCursors{
			Splits: manifest.Cursors.Splits, RuleBasedSegments: manifest.Cursors.RuleBasedSegments, Segments: manifest.Cursors.Segments,
		},
		Complete: true,
	}
	if mutate != nil {
		mutate(meta)
	}
	snap, err := snapshot.New(snapshot.Metadata{
		FlagSpecVersion: meta.SpecVersion,
		Checksum:        snapshot.PayloadChecksum(payload),
		Cell:            meta,
	}, payload)
	require.NoError(t, err)
	encoded, err := snap.Encode()
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "cell.snapshot")
	require.NoError(t, os.WriteFile(path, encoded, 0o600))
	return path
}

func TestRestoreCallsValidateCellIdentityBeforeServing(t *testing.T) {
	runtime, upstreams := newRefreshRuntime(t)
	ctx := context.Background()
	require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
	upstreams["cell-a"].update(func() { upstreams["cell-a"].addNewFlag = true })
	require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
	cell, err := runtime.resolve("cell-a")
	require.NoError(t, err)

	var privateOpens atomic.Int32
	previous := newBoltWrapper
	newBoltWrapper = func(path string, options *bolt.Options) (*persistent.BoltDBWrapper, error) {
		privateOpens.Add(1)
		return previous(path, options)
	}
	t.Cleanup(func() { newBoltWrapper = previous })
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	servingBefore := servingGeneration(t, runtime, "cell-a")
	durableBefore, err := durableManifest(t, runtime, "cell-a")
	require.NoError(t, err)
	opensBefore := privateOpens.Load()

	for name, mutate := range map[string]func(*snapshot.CellSnapshotMetadata){
		"wrong cell":        func(m *snapshot.CellSnapshotMetadata) { m.CellID = "cell-b" },
		"wrong environment": func(m *snapshot.CellSnapshotMetadata) { m.EnvironmentID = "other-environment" },
		"wrong hash": func(m *snapshot.CellSnapshotMetadata) {
			m.EnvironmentHash = storage.EnvironmentHash("other-environment")
		},
		"wrong spec":      func(m *snapshot.CellSnapshotMetadata) { m.SpecVersion = "1.2" },
		"wrong flag sets": func(m *snapshot.CellSnapshotMetadata) { m.FlagSets = []string{"unexpected"} },
	} {
		t.Run(name, func(t *testing.T) {
			path := cellSnapshotFile(t, runtime, "cell-a", mutate)
			err := cell.restoreSnapshot(ctx, path)
			require.ErrorIs(t, err, snapshot.ErrCellSnapshotMetadata)
			require.NotContains(t, err.Error(), path, "diagnostics never include local paths")
			require.Equal(t, opensBefore, privateOpens.Load(), "no payload or durable file is opened after a rejected identity")
			require.Equal(t, servingBefore.Identity, servingGeneration(t, runtime, "cell-a").Identity)
			durableAfter, err := durableManifest(t, runtime, "cell-a")
			require.NoError(t, err)
			require.Equal(t, durableBefore, durableAfter, "durable state is untouched")
			payloads, err := filepath.Glob(filepath.Join(tmp, "split.proxy.*.data"))
			require.NoError(t, err)
			require.Empty(t, payloads, "no payload temp file was written")
		})
	}

	t.Run("unreferenced segment rejected before durable commit", func(t *testing.T) {
		source := servingBefore.Stores[cellDatabaseStore].(*persistent.BoltDBWrapper)
		db, err := cloneCellDatabase(source)
		require.NoError(t, err)
		segments := persistent.NewSegmentChangesCollection(db, cell.logger)
		require.NoError(t, segments.Restore(persistent.SegmentChangesItem{
			Name: "orphan", ChangeNumber: 99,
			Keys: map[string]persistent.SegmentKey{"unexpected": {Name: "unexpected", ChangeNumber: 99}},
		}))
		cursors := snapshot.CellSnapshotCursors{
			Splits: durableBefore.Cursors.Splits, RuleBasedSegments: durableBefore.Cursors.RuleBasedSegments,
			Segments: map[string]int64{"startSeg": 10, "orphan": 99},
		}
		commitCalls := 0
		cell.commit = func(ctx context.Context, persistence *storage.CandidatePersistence, path string, manifest storage.GenerationManifest) error {
			commitCalls++
			return persistence.CommitIncremental(ctx, path, manifest)
		}
		err = cell.publishImport(ctx, db, &snapshot.CellSnapshotMetadata{HistoryFloor: durableBefore.HistoryFloor, Cursors: cursors})
		require.Error(t, err)
		require.Zero(t, commitCalls, "scope rejection precedes durable mutation")
		require.Equal(t, servingBefore.Identity, servingGeneration(t, runtime, "cell-a").Identity)
		durableAfter, err := durableManifest(t, runtime, "cell-a")
		require.NoError(t, err)
		require.Equal(t, durableBefore, durableAfter)
		require.NotEmpty(t, cellHealth(t, runtime, "cell-a").LastError)
	})
}

func TestCellRestoreSnapshotRejectsMissingChecksum(t *testing.T) {
	runtime, _ := newRefreshRuntime(t)
	ctx := context.Background()
	require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
	cell, err := runtime.resolve("cell-a")
	require.NoError(t, err)
	validPath := cellSnapshotFile(t, runtime, "cell-a", nil)
	validSnapshot, err := snapshot.DecodeFromFile(validPath)
	require.NoError(t, err)
	meta := validSnapshot.Meta()
	require.NotEmpty(t, meta.Checksum, "the valid cell fixture must carry a payload checksum")
	payload, err := validSnapshot.Data()
	require.NoError(t, err)
	meta.Checksum = ""
	missingChecksum, err := snapshot.New(meta, payload)
	require.NoError(t, err)
	encoded, err := missingChecksum.Encode()
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "missing-checksum.snapshot")
	require.NoError(t, os.WriteFile(path, encoded, 0o600))

	var privateOpens atomic.Int32
	previous := newBoltWrapper
	newBoltWrapper = func(path string, options *bolt.Options) (*persistent.BoltDBWrapper, error) {
		privateOpens.Add(1)
		return previous(path, options)
	}
	t.Cleanup(func() { newBoltWrapper = previous })
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	servingBefore := servingGeneration(t, runtime, "cell-a")
	durableBefore, err := durableManifest(t, runtime, "cell-a")
	require.NoError(t, err)

	err = cell.restoreSnapshot(ctx, path)
	require.Error(t, err)
	var refreshErr *cellRefreshError
	require.ErrorAs(t, err, &refreshErr)
	require.Equal(t, "snapshot payload", refreshErr.stage)
	require.EqualError(t, refreshErr.Unwrap(), "snapshot checksum is required")
	require.Zero(t, privateOpens.Load(), "missing checksum is rejected before payload use")
	require.Equal(t, servingBefore.Identity, servingGeneration(t, runtime, "cell-a").Identity)
	durableAfter, err := durableManifest(t, runtime, "cell-a")
	require.NoError(t, err)
	require.Equal(t, durableBefore, durableAfter)
	require.Nil(t, cell.pending, "a rejected snapshot publishes no candidate")
	payloads, err := filepath.Glob(filepath.Join(tmp, "split.proxy.*.data"))
	require.NoError(t, err)
	require.Empty(t, payloads, "no payload temp file was written")
}

func TestCellRestoreSnapshotRejectsChecksumMismatch(t *testing.T) {
	runtime, _ := newRefreshRuntime(t)
	ctx := context.Background()
	require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
	cell, err := runtime.resolve("cell-a")
	require.NoError(t, err)
	validPath := cellSnapshotFile(t, runtime, "cell-a", nil)
	validSnapshot, err := snapshot.DecodeFromFile(validPath)
	require.NoError(t, err)
	meta := validSnapshot.Meta()
	payload, err := validSnapshot.Data()
	require.NoError(t, err)
	meta.Checksum = snapshot.PayloadChecksum([]byte("different cell snapshot payload"))
	require.NotEmpty(t, meta.Checksum)
	require.NotEqual(t, snapshot.PayloadChecksum(payload), meta.Checksum)
	mismatchedChecksum, err := snapshot.New(meta, payload)
	require.NoError(t, err)
	encoded, err := mismatchedChecksum.Encode()
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "mismatched-checksum.snapshot")
	require.NoError(t, os.WriteFile(path, encoded, 0o600))

	var privateOpens atomic.Int32
	previous := newBoltWrapper
	newBoltWrapper = func(path string, options *bolt.Options) (*persistent.BoltDBWrapper, error) {
		privateOpens.Add(1)
		return previous(path, options)
	}
	t.Cleanup(func() { newBoltWrapper = previous })
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	servingBefore := servingGeneration(t, runtime, "cell-a")
	durableBefore, err := durableManifest(t, runtime, "cell-a")
	require.NoError(t, err)

	err = cell.restoreSnapshot(ctx, path)
	require.Error(t, err)
	var refreshErr *cellRefreshError
	require.ErrorAs(t, err, &refreshErr)
	require.Equal(t, "snapshot payload", refreshErr.stage)
	require.EqualError(t, refreshErr.Unwrap(), "snapshot checksum does not match")
	require.Zero(t, privateOpens.Load(), "checksum mismatch is rejected before payload use")
	require.Equal(t, servingBefore.Identity, servingGeneration(t, runtime, "cell-a").Identity)
	durableAfter, err := durableManifest(t, runtime, "cell-a")
	require.NoError(t, err)
	require.Equal(t, durableBefore, durableAfter)
	require.Nil(t, cell.pending, "a rejected snapshot publishes no candidate")
	payloads, err := filepath.Glob(filepath.Join(tmp, "split.proxy.*.data"))
	require.NoError(t, err)
	require.Empty(t, payloads, "no payload temp file was written")
}

func TestRestoreImportPublishesNextGenerationAndCleansTempFiles(t *testing.T) {
	cfg, advancedByCell, upstreams := newRefreshConfig(t)
	runtime := newRefreshRuntimeFrom(t, cfg, advancedByCell)
	ctx := context.Background()
	require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
	path := cellSnapshotFile(t, runtime, "cell-a", nil)
	upstreams["cell-a"].update(func() { upstreams["cell-a"].addNewFlag = true })
	require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
	cell, err := runtime.resolve("cell-a")
	require.NoError(t, err)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	require.NoError(t, cell.restoreSnapshot(ctx, path))
	restored := servingGeneration(t, runtime, "cell-a")
	require.Equal(t, int64(3), restored.Identity.Number, "an import is manifest plus one")
	require.Equal(t, int64(3), restored.Cursors[cellFlagsStore], "the imported cursors are the snapshot cursors")
	manifest, err := durableManifest(t, runtime, "cell-a")
	require.NoError(t, err)
	require.Equal(t, uint64(3), manifest.Generation)
	require.Equal(t, int64(3), manifest.Cursors.Splits)
	payloads, err := filepath.Glob(filepath.Join(tmp, "split.proxy.*.data"))
	require.NoError(t, err)
	require.Empty(t, payloads, "the decoded payload temp file is removed")

	upstreams["cell-a"].update(func() { upstreams["cell-a"].addNewFlag = false })
	restarted := newRefreshRuntimeFromAfterClose(t, runtime, cfg, advancedByCell)
	require.NoError(t, restarted.refreshCell(ctx, "cell-a"))
	require.Equal(t, int64(3), servingGeneration(t, restarted, "cell-a").Identity.Number, "a valid import survives restart")
	require.True(t, cellHealth(t, restarted, "cell-a").Ready)
}

func TestLegacyAndCellCompatibilityReplay(t *testing.T) {
	for _, offline := range []bool{false, true} {
		cfg, cellsDir := startMultiEnvironmentRejectionConfig(t, "compat-reject")
		cfg.Offline = offline
		if offline {
			for i := range cfg.MultiEnvironment.Cells {
				cfg.MultiEnvironment.Cells[i].SnapshotPath = filepath.Join(cellsDir, cfg.MultiEnvironment.Cells[i].Reference+".snapshot")
			}
		}
		runStartupRejection(t, cfg, cellsDir, "multi-environment startup is not wired in this version")
	}

	t.Run("legacy nil-cell snapshot remains readable", func(t *testing.T) {
		payload := []byte("legacy-bolt-bytes")
		cfg := &pconf.Main{FlagSpecVersion: "1.3"}
		cfg.Initialization.Snapshot = writeTestSnapshot(t, snapshot.Metadata{
			Version: 1, Storage: snapshot.StorageBoltDB, Checksum: snapshot.PayloadChecksum(payload), FlagSpecVersion: "1.3",
		}, payload)
		snap, decoded, err := loadOfflineSnapshot(cfg)
		require.NoError(t, err)
		require.Nil(t, snap.Meta().Cell)
		require.Equal(t, payload, decoded)
	})

	t.Run("cell replay refuses peers and stays air-gapped", func(t *testing.T) {
		runtime, upstreams := newRefreshRuntime(t)
		ctx := context.Background()
		for _, reference := range runtime.order {
			require.NoError(t, runtime.refreshCell(ctx, reference))
			upstreams[reference].take()
		}
		beforeA := servingGeneration(t, runtime, "cell-a")
		beforeB := servingGeneration(t, runtime, "cell-b")
		require.Error(t, runtime.Trigger(ctx, "missing-cell"))
		require.Empty(t, upstreams["cell-a"].take())
		require.Empty(t, upstreams["cell-b"].take())

		cellA := runtime.cells["cell-a"]
		wrongCell := cellSnapshotFile(t, runtime, "cell-b", nil)
		require.ErrorIs(t, cellA.restoreSnapshot(ctx, wrongCell), snapshot.ErrCellSnapshotMetadata)
		require.Equal(t, beforeA.Identity, servingGeneration(t, runtime, "cell-a").Identity)
		require.Equal(t, beforeB.Identity, servingGeneration(t, runtime, "cell-b").Identity)

		validSnapshot := cellSnapshotFile(t, runtime, "cell-a", nil)
		upstreams["cell-a"].update(func() { upstreams["cell-a"].addNewFlag = true })
		require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
		upstreams["cell-a"].take()
		upstreams["cell-b"].take()
		require.NoError(t, cellA.restoreSnapshot(ctx, validSnapshot))
		restoredA := servingGeneration(t, runtime, "cell-a")
		require.Equal(t, beforeA.Identity.Number+2, restoredA.Identity.Number)
		require.Equal(t, beforeA.Cursors, restoredA.Cursors)
		require.Equal(t, beforeB.Identity, servingGeneration(t, runtime, "cell-b").Identity)
		require.Empty(t, upstreams["cell-a"].take(), "snapshot restore must not fetch upstream")
		require.Empty(t, upstreams["cell-b"].take(), "cell-a restore must not touch cell-b upstream")
		flags, ok := restoredA.Stores[cellFlagsStore].(*storage.ProxySplitStorageImpl)
		require.True(t, ok)
		require.NotNil(t, flags.Split("startFlag"))
	})
}
