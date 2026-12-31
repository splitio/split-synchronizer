package proxy

import (
	"context"
	"errors"
	"fmt"
	"strings"

	adminCommon "github.com/splitio/split-synchronizer/v5/splitio/admin/common"
	commonSnapshot "github.com/splitio/split-synchronizer/v5/splitio/common/snapshot"
	commonStorage "github.com/splitio/split-synchronizer/v5/splitio/common/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
)

// CellHealth adapts the runtime's detached health to the admin-owned wire contract.
func (r *MultiEnvironmentRuntime) CellHealth() []adminCommon.CellHealth {
	if r == nil {
		return nil
	}
	r.lifecycleMu.Lock()
	closed := r.closed
	r.lifecycleMu.Unlock()
	health := r.Health()
	result := make([]adminCommon.CellHealth, 0, len(health))
	for _, current := range health {
		result = append(result, adminCommon.CellHealth{
			Cell:            current.CellReference,
			Ready:           current.Ready,
			Serving:         current.Ready && !closed,
			Degraded:        current.Degraded,
			RestartRequired: current.RestartRequired,
			LastError:       current.LastError,
			LastSuccess:     current.LastSuccess,
		})
	}
	return result
}

// releaseAfterFailure releases a pin that will not reach the caller and marks a release failure in the returned error.
func releaseAfterFailure(cause error, release func() error) error {
	if err := release(); err != nil {
		return errors.Join(cause, fmt.Errorf("%w: %w", adminCommon.ErrSnapshotRelease, err))
	}
	return cause
}

// CellSnapshot pins exactly the requested cell's complete serving generation. The caller owns Release.
func (r *MultiEnvironmentRuntime) CellSnapshot(ctx context.Context, reference string) (adminCommon.CellSnapshotSource, error) {
	if ctx == nil {
		return adminCommon.CellSnapshotSource{}, errors.New("cell snapshot requires a context")
	}
	if err := ctx.Err(); err != nil {
		return adminCommon.CellSnapshotSource{}, err
	}
	cell, err := r.resolve(reference)
	if errors.Is(err, ErrUnknownCellReference) {
		return adminCommon.CellSnapshotSource{}, fmt.Errorf("%w: %w", adminCommon.ErrUnknownCell, err)
	}
	if err != nil {
		return adminCommon.CellSnapshotSource{}, err
	}
	pin, err := pinUnlessFenced(cell.generations, &r.fenced)
	if err != nil {
		return adminCommon.CellSnapshotSource{}, fmt.Errorf("cell %q snapshot is unavailable: %w", reference, err)
	}
	serving, err := pin.Snapshot()
	if err != nil {
		return adminCommon.CellSnapshotSource{}, releaseAfterFailure(err, pin.Release)
	}
	snapshotter, ok := serving.Stores[cellDatabaseStore].(commonStorage.Snapshotter)
	if !ok {
		return adminCommon.CellSnapshotSource{}, releaseAfterFailure(fmt.Errorf("cell %q snapshot source is incomplete", reference), pin.Release)
	}
	if err := ctx.Err(); err != nil {
		return adminCommon.CellSnapshotSource{}, releaseAfterFailure(err, pin.Release)
	}

	metadata := &commonSnapshot.CellSnapshotMetadata{
		Schema:               commonSnapshot.CellSnapshotMetadataSchema,
		CellID:               serving.Identity.CellReference,
		EnvironmentID:        serving.Identity.EnvironmentID,
		EnvironmentHash:      storage.EnvironmentHash(serving.Identity.EnvironmentID),
		SpecVersion:          serving.FlagSpecVersion,
		FlagSets:             append([]string(nil), serving.FlagSets...),
		Generation:           uint64(serving.Identity.Number), //nolint:gosec // publish rejects negative numbers
		HistoryFloor:         serving.HistoryFloor,
		Complete:             true,
		LargeSegmentsRebuild: make(map[string]int64),
		Cursors: commonSnapshot.CellSnapshotCursors{
			Splits:            serving.Cursors[cellFlagsStore],
			RuleBasedSegments: serving.Cursors[cellRuleBasedStore],
			Segments:          make(map[string]int64),
		},
	}
	for key, cursor := range serving.Cursors {
		if name, ok := strings.CutPrefix(key, cellSegmentCursorPrefix); ok {
			metadata.Cursors.Segments[name] = cursor
		}
	}
	return adminCommon.CellSnapshotSource{
		Snapshotter: snapshotter,
		Cell:        metadata,
		Release:     pin.Release,
	}, nil
}
