package proxy

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	adminCommon "github.com/splitio/split-synchronizer/v5/splitio/admin/common"
)

func TestImportFailureSurvivesSuccessfulFollowUpRefresh(t *testing.T) {
	coordinator := &cellRefreshCoordinator{}
	importErr := errors.New("import failed")
	refreshCalls := 0

	err := coordinator.doImport(
		context.Background(),
		func(ctx context.Context) error {
			if err := coordinator.do(ctx, func(context.Context) error { return nil }); !errors.Is(err, errCellRefreshCoalesced) {
				t.Errorf("follow-up refresh request error = %v, want coalesced", err)
			}
			return importErr
		},
		func(context.Context) error {
			refreshCalls++
			return nil
		},
	)
	if !errors.Is(err, importErr) {
		t.Fatalf("import result = %v, want original import error", err)
	}
	if refreshCalls != 1 {
		t.Fatalf("follow-up refresh calls = %d, want 1", refreshCalls)
	}

	coordinator.mutex.Lock()
	defer coordinator.mutex.Unlock()
	if coordinator.running || coordinator.runAgain || coordinator.done != nil {
		t.Fatalf("terminal coordinator state is dirty: running=%t runAgain=%t done=%v", coordinator.running, coordinator.runAgain, coordinator.done)
	}
}

func TestCellAdminAdapterReportsHealthAndScopedSnapshot(t *testing.T) {
	ctx := context.Background()
	runtime, _ := newRefreshRuntime(t)
	require.NoError(t, runtime.refreshCell(ctx, "cell-a"))

	health := runtime.CellHealth()
	require.Len(t, health, len(runtime.order))
	require.Equal(t, "cell-a", health[0].Cell)
	require.True(t, health[0].Ready)
	require.True(t, health[0].Serving)
	require.Contains(t, health[0].LastSuccess, cellClassFlags)

	serving := servingGeneration(t, runtime, "cell-a")
	source, err := runtime.CellSnapshot(ctx, "cell-a")
	require.NoError(t, err)
	require.NotNil(t, source.Snapshotter)
	require.Equal(t, "cell-a", source.Cell.CellID)
	require.Equal(t, serving.Identity.EnvironmentID, source.Cell.EnvironmentID)
	require.Equal(t, uint64(serving.Identity.Number), source.Cell.Generation)
	require.Equal(t, serving.FlagSets, source.Cell.FlagSets)
	require.Equal(t, serving.Cursors[cellFlagsStore], source.Cell.Cursors.Splits)
	require.Equal(t, serving.Cursors[cellSegmentCursorPrefix+"startSeg"], source.Cell.Cursors.Segments["startSeg"])
	require.NoError(t, source.Release())

	_, err = runtime.CellSnapshot(ctx, "CELL-A")
	require.ErrorIs(t, err, ErrUnknownCellReference)
	require.ErrorIs(t, err, adminCommon.ErrUnknownCell)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = runtime.CellSnapshot(cancelled, "cell-a")
	require.ErrorIs(t, err, context.Canceled)
}
