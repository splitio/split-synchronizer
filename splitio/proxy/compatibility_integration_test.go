package proxy

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/splitio/split-synchronizer/v5/splitio/common/snapshot"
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
	snap, err := snapshot.New(snapshot.Metadata{FlagSpecVersion: meta.SpecVersion, Cell: meta}, payload)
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
			durableBefore.Generation = durableAfter.Generation
			require.Equal(t, durableBefore, durableAfter, "durable state is untouched")
			payloads, err := filepath.Glob(filepath.Join(tmp, "split.proxy.*.data"))
			require.NoError(t, err)
			require.Empty(t, payloads, "no payload temp file was written")
		})
	}
}

func TestRestoreImportPublishesNextGenerationAndCleansTempFiles(t *testing.T) {
	runtime, upstreams := newRefreshRuntime(t)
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
}
