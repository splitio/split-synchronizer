package proxy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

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
		lastSuccess := make(map[string]time.Time, len(current.LastSuccess))
		for class, at := range current.LastSuccess {
			lastSuccess[class] = at
		}
		result = append(result, adminCommon.CellHealth{
			Cell:            current.CellReference,
			Ready:           current.Ready,
			Serving:         current.Ready && !closed,
			Degraded:        current.Degraded,
			RestartRequired: current.RestartRequired,
			LastError:       current.LastError,
			LastSuccess:     lastSuccess,
		})
	}
	return result
}

// CellSnapshot pins exactly the authenticated cell's complete serving generation. The caller owns Release.
func (r *MultiEnvironmentRuntime) CellSnapshot(ctx context.Context, reference string) (adminCommon.CellSnapshotSource, error) {
	if ctx == nil {
		return adminCommon.CellSnapshotSource{}, errors.New("cell snapshot requires a context")
	}
	if err := ctx.Err(); err != nil {
		return adminCommon.CellSnapshotSource{}, err
	}
	cell, err := r.resolve(reference)
	if err != nil {
		return adminCommon.CellSnapshotSource{}, err
	}
	if r.fenced.Load() {
		return adminCommon.CellSnapshotSource{}, fmt.Errorf("cell %q snapshot is unavailable: %w", reference, ErrGenerationClosed)
	}
	pin, err := cell.generations.Pin()
	if err != nil {
		return adminCommon.CellSnapshotSource{}, fmt.Errorf("cell %q snapshot is unavailable: %w", reference, err)
	}
	if r.fenced.Load() { // shutdown may have started between the check above and the pin
		return adminCommon.CellSnapshotSource{}, errors.Join(fmt.Errorf("cell %q snapshot is unavailable: %w", reference, ErrGenerationClosed), pin.Release())
	}
	serving, err := pin.Snapshot()
	if err != nil {
		return adminCommon.CellSnapshotSource{}, errors.Join(err, pin.Release())
	}
	snapshotter, ok := serving.Stores[cellDatabaseStore].(commonStorage.Snapshotter)
	if !ok {
		_ = pin.Release()
		return adminCommon.CellSnapshotSource{}, fmt.Errorf("cell %q snapshot source is incomplete", reference)
	}
	if err := ctx.Err(); err != nil {
		return adminCommon.CellSnapshotSource{}, errors.Join(err, pin.Release())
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
		Snapshotter:     snapshotter,
		FlagSpecVersion: serving.FlagSpecVersion,
		FlagSets:        append([]string(nil), serving.FlagSets...),
		Cell:            metadata,
		Release:         pin.Release,
	}, nil
}
