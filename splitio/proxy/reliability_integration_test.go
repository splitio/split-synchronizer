package proxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/common/snapshot"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestNextGenerationIsManifestPlusOneForBootRefreshImport(t *testing.T) {
	testCases := []struct {
		name      string
		seed      bool
		manifest  uint64
		want      int64
		wantError bool
	}{
		{name: "fresh durable state", want: 1},
		{name: "manifest one", seed: true, manifest: 1, want: 2},
		{name: "manifest N", seed: true, manifest: 41, want: 42},
		{name: "largest signed generation", seed: true, manifest: math.MaxInt64 - 1, want: math.MaxInt64},
		{name: "signed overflow", seed: true, manifest: math.MaxInt64, wantError: true},
		{name: "above signed range", seed: true, manifest: math.MaxInt64 + 1, wantError: true},
		{name: "unsigned overflow", seed: true, manifest: math.MaxUint64, wantError: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			db, err := newBoltWrapper(persistent.BoltInMemoryMode, nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Discard()) })
			if tc.seed {
				require.NoError(t, db.Update(func(tx *bolt.Tx) error {
					return storage.WriteGenerationManifest(tx, storage.GenerationManifest{
						Schema: 1, CellID: "cell-a", EnvironmentID: "environment-a", SpecVersion: "1.3",
						Generation: tc.manifest, HistoryFloor: -1, Complete: true,
					})
				}))
			}
			got, err := nextCellGeneration(db)
			if tc.wantError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}

	t.Run("import stale retains the candidate for a synced retry", func(t *testing.T) {
		runtime, _ := newRefreshRuntime(t)
		ctx := context.Background()
		require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
		cell, err := runtime.resolve("cell-a")
		require.NoError(t, err)
		path := cellSnapshotFile(t, runtime, "cell-a", nil)
		cell.commit = func(ctx context.Context, persistence *storage.CandidatePersistence, path string, manifest storage.GenerationManifest) error {
			if err := persistence.CommitIncremental(ctx, path, manifest); err != nil {
				return err
			}
			return fmt.Errorf("%w: injected post-commit outcome", storage.ErrCandidatePersistenceStale)
		}
		require.ErrorIs(t, cell.restoreSnapshot(ctx, path), storage.ErrCandidatePersistenceStale)
		require.NotNil(t, cell.pending, "an ambiguous import retains its complete candidate")
		require.Equal(t, int64(1), servingGeneration(t, runtime, "cell-a").Identity.Number)
		manifest, err := durableManifest(t, runtime, "cell-a")
		require.NoError(t, err)
		require.Equal(t, uint64(2), manifest.Generation)
		require.NotEmpty(t, cellHealth(t, runtime, "cell-a").LastError)

		cell.commit = commitCellCandidate
		require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
		require.Equal(t, int64(2), servingGeneration(t, runtime, "cell-a").Identity.Number)
		require.Nil(t, cell.pending)
	})

	t.Run("stale import then import reconciles before a new candidate", func(t *testing.T) {
		runtime, _ := newRefreshRuntime(t)
		ctx := context.Background()
		require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
		cell, err := runtime.resolve("cell-a")
		require.NoError(t, err)
		path := cellSnapshotFile(t, runtime, "cell-a", nil)
		cell.commit = func(ctx context.Context, persistence *storage.CandidatePersistence, path string, manifest storage.GenerationManifest) error {
			if err := persistence.CommitIncremental(ctx, path, manifest); err != nil {
				return err
			}
			return fmt.Errorf("%w: injected post-commit import outcome", storage.ErrCandidatePersistenceStale)
		}
		require.ErrorIs(t, cell.restoreSnapshot(ctx, path), storage.ErrCandidatePersistenceStale)
		pending := cell.pending
		require.NotNil(t, pending)
		require.Equal(t, uint64(2), pending.manifest.Generation)

		cell.commit = commitCellCandidate
		require.NoError(t, cell.restoreSnapshot(ctx, path))
		require.Nil(t, cell.pending, "the second import cannot overwrite or leak the first pending candidate")
		require.Equal(t, int64(2), servingGeneration(t, runtime, "cell-a").Identity.Number)
		manifest, err := durableManifest(t, runtime, "cell-a")
		require.NoError(t, err)
		require.Equal(t, uint64(2), manifest.Generation, "reconciliation does not construct a second generation")
	})

	t.Run("import and refresh share one serial flight", func(t *testing.T) {
		runtime, upstreams := newRefreshRuntime(t)
		ctx := context.Background()
		require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
		cell, err := runtime.resolve("cell-a")
		require.NoError(t, err)
		path := cellSnapshotFile(t, runtime, "cell-a", nil)
		importCommitStarted := make(chan struct{})
		releaseImport := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseImport) }) }
		defer release()
		var firstCommit atomic.Bool
		cell.commit = func(ctx context.Context, persistence *storage.CandidatePersistence, path string, manifest storage.GenerationManifest) error {
			if firstCommit.CompareAndSwap(false, true) {
				close(importCommitStarted)
				select {
				case <-releaseImport:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return persistence.CommitIncremental(ctx, path, manifest)
		}
		importDone := make(chan error, 1)
		go func() { importDone <- cell.restoreSnapshot(ctx, path) }()
		select {
		case <-importCommitStarted:
		case <-time.After(time.Second):
			t.Fatal("import did not reach commit")
		}
		upstreams["cell-a"].update(func() { upstreams["cell-a"].addNewFlag = true })
		triggerDone := make(chan error, 1)
		go func() { triggerDone <- runtime.Trigger(ctx, "cell-a") }()
		select {
		case err := <-triggerDone:
			require.NoError(t, err)
		case <-time.After(time.Second):
			release()
			t.Fatal("refresh did not join the import flight")
		}
		release()
		require.NoError(t, <-importDone)
		require.Nil(t, cell.pending)
		require.Equal(t, int64(3), servingGeneration(t, runtime, "cell-a").Identity.Number, "the follow-up refresh runs after the import")
		manifest, err := durableManifest(t, runtime, "cell-a")
		require.NoError(t, err)
		require.Equal(t, uint64(3), manifest.Generation)
	})

	t.Run("close cancels and joins an import flight", func(t *testing.T) {
		runtime, _ := newRefreshRuntime(t)
		ctx := context.Background()
		require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
		cell, err := runtime.resolve("cell-a")
		require.NoError(t, err)
		path := cellSnapshotFile(t, runtime, "cell-a", nil)
		importCommitStarted := make(chan struct{})
		releaseImport := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseImport) }) }
		defer release()
		var importCommitOnce sync.Once
		var importCommits atomic.Int32
		cell.commit = func(ctx context.Context, persistence *storage.CandidatePersistence, path string, manifest storage.GenerationManifest) error {
			importCommits.Add(1)
			importCommitOnce.Do(func() { close(importCommitStarted) })
			select {
			case <-releaseImport:
				return persistence.CommitIncremental(ctx, path, manifest)
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		importDone := make(chan error, 1)
		go func() { importDone <- cell.restoreSnapshot(ctx, path) }()
		select {
		case <-importCommitStarted:
		case <-time.After(time.Second):
			t.Fatal("import did not reach commit")
		}
		closeDone := make(chan error, 1)
		go func() { closeDone <- runtime.Close() }()
		select {
		case err := <-closeDone:
			require.NoError(t, err)
			t.Fatal("Close returned before the registered import finished")
		case err := <-importDone:
			require.ErrorIs(t, err, context.Canceled)
		}
		require.NoError(t, <-closeDone)
		require.Equal(t, int32(1), importCommits.Load(), "Close must not trigger a second import commit")
		require.Nil(t, cell.pending)
		manifest, err := durableManifest(t, runtime, "cell-a")
		require.NoError(t, err)
		require.Equal(t, uint64(1), manifest.Generation, "a cancelled import publishes and commits nothing")
	})

	t.Run("serving behind durable requires synced restore", func(t *testing.T) {
		cfg, advancedByCell, upstreams := newRefreshConfig(t)
		first := newRefreshRuntimeFrom(t, cfg, advancedByCell)
		ctx := context.Background()
		require.NoError(t, first.refreshCell(ctx, "cell-a"))
		second := newRefreshRuntimeFrom(t, cfg, advancedByCell)
		require.NoError(t, second.refreshCell(ctx, "cell-a"))
		upstreams["cell-a"].update(func() { upstreams["cell-a"].addNewFlag = true })
		require.NoError(t, second.refreshCell(ctx, "cell-a"))
		require.Equal(t, int64(2), servingGeneration(t, second, "cell-a").Identity.Number)
		require.Equal(t, int64(1), servingGeneration(t, first, "cell-a").Identity.Number)

		cell, err := first.resolve("cell-a")
		require.NoError(t, err)
		cell.commit = func(context.Context, *storage.CandidatePersistence, string, storage.GenerationManifest) error {
			return fmt.Errorf("%w: injected restore sync failure", storage.ErrCandidatePersistenceStale)
		}
		require.ErrorIs(t, first.refreshCell(ctx, "cell-a"), storage.ErrCandidatePersistenceStale)
		require.Equal(t, int64(1), servingGeneration(t, first, "cell-a").Identity.Number, "a sync failure publishes nothing")
		require.NotEmpty(t, cellHealth(t, first, "cell-a").LastError)
		require.NotNil(t, cell.pending)

		cell.commit = commitCellCandidate
		require.NoError(t, first.refreshCell(ctx, "cell-a"))
		require.Equal(t, int64(2), servingGeneration(t, first, "cell-a").Identity.Number)
		require.Empty(t, cellHealth(t, first, "cell-a").LastError)
	})

	t.Run("import synced unchanged publishes the verified candidate", func(t *testing.T) {
		runtime, _ := newRefreshRuntime(t)
		ctx := context.Background()
		require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
		cell, err := runtime.resolve("cell-a")
		require.NoError(t, err)
		path := cellSnapshotFile(t, runtime, "cell-a", nil)
		cell.commit = func(ctx context.Context, persistence *storage.CandidatePersistence, path string, manifest storage.GenerationManifest) error {
			if err := persistence.CommitIncremental(ctx, path, manifest); err != nil {
				return err
			}
			return storage.ErrCandidatePersistenceUnchanged
		}
		require.NoError(t, cell.restoreSnapshot(ctx, path))
		require.Equal(t, int64(2), servingGeneration(t, runtime, "cell-a").Identity.Number)
		manifest, err := durableManifest(t, runtime, "cell-a")
		require.NoError(t, err)
		require.Equal(t, uint64(2), manifest.Generation)
	})
}

func capturePostPublicationCandidate(t *testing.T, candidate **persistent.BoltDBWrapper) {
	t.Helper()
	previous := newBoltWrapper
	newBoltWrapper = func(path string, options *bolt.Options) (*persistent.BoltDBWrapper, error) {
		db, err := previous(path, options)
		if path == persistent.BoltInMemoryMode && err == nil {
			*candidate = db
		}
		return db, err
	}
	t.Cleanup(func() { newBoltWrapper = previous })
}

func injectPostPublicationCleanupFailure(t *testing.T, cell *cellRuntime) error {
	t.Helper()
	closeErr := errors.New("injected retired store close failure")
	cell.generations.mu.Lock()
	previousStore := cell.generations.current.stores[cellDatabaseStore]
	cell.generations.mu.Unlock()
	require.NotNil(t, previousStore)
	previousStore.mu.Lock()
	originalClose := previousStore.closeFn
	previousStore.closeFn = func() error { return errors.Join(originalClose(), closeErr) }
	previousStore.mu.Unlock()
	return closeErr
}

func requirePostPublicationCleanupSuccess(t *testing.T, runtime *MultiEnvironmentRuntime, cell *cellRuntime, logs *synchronizedLogBuffer, closeErr error, credential string, candidateDB *persistent.BoltDBWrapper) {
	t.Helper()
	health := cellHealth(t, runtime, "cell-a")
	require.Empty(t, health.LastError)
	require.False(t, health.RestartRequired)
	require.False(t, cell.health.restartRequired())
	require.Nil(t, cell.pending)
	logOutput := logs.String()
	require.Equal(t, 1, strings.Count(logOutput, `cell "cell-a" retired-store cleanup failed after publication`))
	require.NotContains(t, logOutput, closeErr.Error())
	require.NotContains(t, logOutput, cell.entry.BoltPath())
	require.NotContains(t, logOutput, credential)
	require.NotNil(t, candidateDB)
	require.NoError(t, candidateDB.View(func(*bolt.Tx) error { return nil }), "the live candidate database remains readable")
	serving := servingGeneration(t, runtime, "cell-a")
	require.Same(t, candidateDB, serving.Stores[cellDatabaseStore])
	manifest, err := durableManifest(t, runtime, "cell-a")
	require.NoError(t, err)
	require.Equal(t, manifest.Generation, uint64(serving.Identity.Number))
}

func TestRefreshPostPublicationCleanupSucceeds(t *testing.T) {
	t.Run("changed refresh", func(t *testing.T) {
		var logs synchronizedLogBuffer
		cfg, advancedByCell, upstreams := newRefreshConfig(t)
		credential := cfg.MultiEnvironment.Cells[0].UpstreamAPIKey
		options := &logging.LoggerOptions{LogLevel: logging.LevelInfo, ErrorWriter: &logs, WarningWriter: &logs, InfoWriter: &logs, DebugWriter: &logs, VerboseWriter: &logs}
		runtime, statuses := NewMultiEnvironmentRuntime(context.Background(), cfg, advancedByCell, options)
		require.NotNil(t, runtime, "%+v", statuses)
		t.Cleanup(func() { require.NoError(t, runtime.Close()) })
		ctx := context.Background()
		require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
		cell, err := runtime.resolve("cell-a")
		require.NoError(t, err)
		var candidateDB *persistent.BoltDBWrapper
		capturePostPublicationCandidate(t, &candidateDB)
		upstreams["cell-a"].update(func() { upstreams["cell-a"].addNewFlag = true })
		closeErr := injectPostPublicationCleanupFailure(t, cell)
		before, ok := runtime.metrics.Snapshot("cell-a")
		require.True(t, ok)

		require.NoError(t, runtime.runCellFlight(ctx, cell))

		after, ok := runtime.metrics.Snapshot("cell-a")
		require.True(t, ok)
		require.Equal(t, before.Refresh.Succeeded+1, after.Refresh.Succeeded)
		require.Equal(t, before.Refresh.Rejected, after.Refresh.Rejected)
		requirePostPublicationCleanupSuccess(t, runtime, cell, &logs, closeErr, credential, candidateDB)
	})

	t.Run("durable restore", func(t *testing.T) {
		var logs synchronizedLogBuffer
		cfg, advancedByCell, upstreams := newRefreshConfig(t)
		credential := cfg.MultiEnvironment.Cells[0].UpstreamAPIKey
		options := &logging.LoggerOptions{LogLevel: logging.LevelInfo, ErrorWriter: &logs, WarningWriter: &logs, InfoWriter: &logs, DebugWriter: &logs, VerboseWriter: &logs}
		first, statuses := NewMultiEnvironmentRuntime(context.Background(), cfg, advancedByCell, options)
		require.NotNil(t, first, "%+v", statuses)
		t.Cleanup(func() { require.NoError(t, first.Close()) })
		ctx := context.Background()
		require.NoError(t, first.refreshCell(ctx, "cell-a"))
		second := newRefreshRuntimeFrom(t, cfg, advancedByCell)
		require.NoError(t, second.refreshCell(ctx, "cell-a"))
		upstreams["cell-a"].update(func() { upstreams["cell-a"].addNewFlag = true })
		require.NoError(t, second.refreshCell(ctx, "cell-a"))
		require.Equal(t, int64(2), servingGeneration(t, second, "cell-a").Identity.Number)
		require.Equal(t, int64(1), servingGeneration(t, first, "cell-a").Identity.Number)
		cell, err := first.resolve("cell-a")
		require.NoError(t, err)
		var candidateDB *persistent.BoltDBWrapper
		capturePostPublicationCandidate(t, &candidateDB)
		closeErr := injectPostPublicationCleanupFailure(t, cell)
		before, ok := first.metrics.Snapshot("cell-a")
		require.True(t, ok)

		require.NoError(t, first.runCellFlight(ctx, cell))

		after, ok := first.metrics.Snapshot("cell-a")
		require.True(t, ok)
		require.Equal(t, before.Refresh.Succeeded+1, after.Refresh.Succeeded)
		require.Equal(t, before.Refresh.Rejected, after.Refresh.Rejected)
		requirePostPublicationCleanupSuccess(t, first, cell, &logs, closeErr, credential, candidateDB)
	})

	t.Run("pending reconciliation", func(t *testing.T) {
		var logs synchronizedLogBuffer
		cfg, advancedByCell, _ := newRefreshConfig(t)
		credential := cfg.MultiEnvironment.Cells[0].UpstreamAPIKey
		options := &logging.LoggerOptions{LogLevel: logging.LevelInfo, ErrorWriter: &logs, WarningWriter: &logs, InfoWriter: &logs, DebugWriter: &logs, VerboseWriter: &logs}
		runtime, statuses := NewMultiEnvironmentRuntime(context.Background(), cfg, advancedByCell, options)
		require.NotNil(t, runtime, "%+v", statuses)
		t.Cleanup(func() { require.NoError(t, runtime.Close()) })
		ctx := context.Background()
		require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
		cell, err := runtime.resolve("cell-a")
		require.NoError(t, err)
		path := cellSnapshotFile(t, runtime, "cell-a", nil)
		var candidateDB *persistent.BoltDBWrapper
		capturePostPublicationCandidate(t, &candidateDB)
		cell.commit = func(ctx context.Context, persistence *storage.CandidatePersistence, path string, manifest storage.GenerationManifest) error {
			if err := persistence.CommitIncremental(ctx, path, manifest); err != nil {
				return err
			}
			return fmt.Errorf("%w: injected pending refresh", storage.ErrCandidatePersistenceStale)
		}
		require.ErrorIs(t, cell.restoreSnapshot(ctx, path), storage.ErrCandidatePersistenceStale)
		require.NotNil(t, cell.pending)
		require.NotNil(t, candidateDB)
		cell.commit = commitCellCandidate
		closeErr := injectPostPublicationCleanupFailure(t, cell)
		before, ok := runtime.metrics.Snapshot("cell-a")
		require.True(t, ok)

		require.NoError(t, runtime.runCellFlight(ctx, cell))

		after, ok := runtime.metrics.Snapshot("cell-a")
		require.True(t, ok)
		require.Equal(t, before.Refresh.Succeeded+1, after.Refresh.Succeeded)
		require.Equal(t, before.Refresh.Rejected, after.Refresh.Rejected)
		requirePostPublicationCleanupSuccess(t, runtime, cell, &logs, closeErr, credential, candidateDB)
	})

	t.Run("worker uses zero failure delay", func(t *testing.T) {
		var logs synchronizedLogBuffer
		cfg, advancedByCell, upstreams := newRefreshConfig(t)
		credential := cfg.MultiEnvironment.Cells[0].UpstreamAPIKey
		cfg.MultiEnvironment.Cells = cfg.MultiEnvironment.Cells[:1]
		cfg.MultiEnvironment.Credentials = cfg.MultiEnvironment.Credentials[:1]
		delete(advancedByCell, "cell-b")
		options := &logging.LoggerOptions{LogLevel: logging.LevelInfo, ErrorWriter: &logs, WarningWriter: &logs, InfoWriter: &logs, DebugWriter: &logs, VerboseWriter: &logs}
		runtime, statuses := NewMultiEnvironmentRuntime(context.Background(), cfg, advancedByCell, options)
		require.NotNil(t, runtime, "%+v", statuses)
		t.Cleanup(func() { require.NoError(t, runtime.Close()) })
		require.NoError(t, runtime.refreshCell(context.Background(), "cell-a"))
		cell, err := runtime.resolve("cell-a")
		require.NoError(t, err)
		var candidateDB *persistent.BoltDBWrapper
		capturePostPublicationCandidate(t, &candidateDB)
		upstreams["cell-a"].update(func() { upstreams["cell-a"].addNewFlag = true })
		closeErr := injectPostPublicationCleanupFailure(t, cell)
		before, ok := runtime.metrics.Snapshot("cell-a")
		require.True(t, ok)
		delays := make(chan time.Duration, 1)
		ticks := make(chan time.Time)
		schedule := CellSchedule{
			Interval: 20 * time.Millisecond, MaxBackoff: 200 * time.Millisecond,
			NewTimer: func(delay time.Duration) roleTimer {
				delays <- delay
				return channelRoleTimer{ticks: ticks}
			},
			Jitter: func(time.Duration) time.Duration { return 0 },
		}
		workerCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		require.NoError(t, runtime.Start(workerCtx, schedule))
		var firstDelay time.Duration
		select {
		case firstDelay = <-delays:
		case <-time.After(time.Second):
			t.Fatal("worker did not schedule its first post-outcome delay")
		}
		require.Equal(t, schedule.delay(0), firstDelay)
		require.NotEqual(t, schedule.delay(1), firstDelay)
		after, ok := runtime.metrics.Snapshot("cell-a")
		require.True(t, ok)
		require.Equal(t, before.Refresh.Succeeded+1, after.Refresh.Succeeded)
		require.Equal(t, before.Refresh.Rejected, after.Refresh.Rejected)
		requirePostPublicationCleanupSuccess(t, runtime, cell, &logs, closeErr, credential, candidateDB)
		cancel()
		joined := make(chan struct{})
		go func() {
			runtime.workers.Wait()
			close(joined)
		}()
		select {
		case <-joined:
		case <-time.After(time.Second):
			t.Fatal("worker did not exit after cancellation")
		}
	})
}

func TestPublishImportFlightPublishOutcomeCleanup(t *testing.T) {
	t.Run("pre-publication failure cleans up and requires restart", func(t *testing.T) {
		runtime, _ := newRefreshRuntime(t)
		ctx := context.Background()
		require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
		cell, err := runtime.resolve("cell-a")
		require.NoError(t, err)
		path := cellSnapshotFile(t, runtime, "cell-a", nil)
		previousOpen := newBoltWrapper
		var candidateDB *persistent.BoltDBWrapper
		newBoltWrapper = func(path string, options *bolt.Options) (*persistent.BoltDBWrapper, error) {
			db, err := previousOpen(path, options)
			if path == persistent.BoltInMemoryMode && err == nil {
				candidateDB = db
			}
			return db, err
		}
		t.Cleanup(func() { newBoltWrapper = previousOpen })
		var servingAtPublish *generation
		cell.commit = func(ctx context.Context, persistence *storage.CandidatePersistence, path string, manifest storage.GenerationManifest) error {
			if err := persistence.CommitIncremental(ctx, path, manifest); err != nil {
				return err
			}
			require.NoError(t, cell.generations.Close())
			cell.generations.mu.Lock()
			servingAtPublish = cell.generations.current
			cell.generations.mu.Unlock()
			return nil
		}

		err = cell.restoreSnapshot(ctx, path)
		require.ErrorIs(t, err, ErrGenerationClosed)
		require.Nil(t, cell.pending)
		require.True(t, cell.health.restartRequired())
		require.True(t, cellHealth(t, runtime, "cell-a").RestartRequired)
		cell.generations.mu.Lock()
		currentAfterFailure := cell.generations.current
		cell.generations.mu.Unlock()
		require.Equal(t, servingAtPublish, currentAfterFailure, "failed publication does not advance the explicitly closed serving state")
		require.NotNil(t, candidateDB)
		require.ErrorIs(t, candidateDB.View(func(*bolt.Tx) error { return nil }), bolt.ErrDatabaseNotOpen, "temporary candidate stores are closed")
		manifest, err := durableManifest(t, runtime, "cell-a")
		require.NoError(t, err)
		require.Equal(t, uint64(2), manifest.Generation, "the durable commit remains ahead and requires restart")
	})

	t.Run("post-publication failure completes pending and retains live stores", func(t *testing.T) {
		runtime, _ := newRefreshRuntime(t)
		ctx := context.Background()
		require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
		cell, err := runtime.resolve("cell-a")
		require.NoError(t, err)
		path := cellSnapshotFile(t, runtime, "cell-a", nil)
		previousOpen := newBoltWrapper
		var candidateDBs []*persistent.BoltDBWrapper
		newBoltWrapper = func(path string, options *bolt.Options) (*persistent.BoltDBWrapper, error) {
			db, err := previousOpen(path, options)
			if path == persistent.BoltInMemoryMode && err == nil {
				candidateDBs = append(candidateDBs, db)
			}
			return db, err
		}
		t.Cleanup(func() { newBoltWrapper = previousOpen })
		cell.commit = func(ctx context.Context, persistence *storage.CandidatePersistence, path string, manifest storage.GenerationManifest) error {
			if err := persistence.CommitIncremental(ctx, path, manifest); err != nil {
				return err
			}
			return fmt.Errorf("%w: injected pending import", storage.ErrCandidatePersistenceStale)
		}
		require.ErrorIs(t, cell.restoreSnapshot(ctx, path), storage.ErrCandidatePersistenceStale)
		require.NotNil(t, cell.pending)
		require.Len(t, candidateDBs, 1)
		publishedCandidateDB := candidateDBs[0]

		cell.commit = commitCellCandidate
		closeErr := errors.New("injected previous store close failure")
		cell.generations.mu.Lock()
		previousStore := cell.generations.current.stores[cellDatabaseStore]
		cell.generations.mu.Unlock()
		require.NotNil(t, previousStore)
		previousStore.mu.Lock()
		originalClose := previousStore.closeFn
		previousStore.closeFn = func() error { return errors.Join(originalClose(), closeErr) }
		previousStore.mu.Unlock()

		err = cell.restoreSnapshot(ctx, path)
		require.ErrorIs(t, err, closeErr)
		require.False(t, cell.health.restartRequired())
		require.False(t, cellHealth(t, runtime, "cell-a").RestartRequired)
		require.Nil(t, cell.pending, "published pending ownership is complete")
		require.Len(t, candidateDBs, 2)
		serving := servingGeneration(t, runtime, "cell-a")
		require.Equal(t, int64(2), serving.Identity.Number)
		require.Same(t, publishedCandidateDB, serving.Stores[cellDatabaseStore])
		require.NoError(t, publishedCandidateDB.View(func(*bolt.Tx) error { return nil }), "the published candidate was not aborted or discarded")
		manifest, err := durableManifest(t, runtime, "cell-a")
		require.NoError(t, err)
		require.Equal(t, uint64(2), manifest.Generation)
		require.Equal(t, manifest.Generation, uint64(serving.Identity.Number), "durable and serving generations remain aligned")
	})
}

func newOfflineImportFailureFixture(t *testing.T) (*MultiEnvironmentRuntime, *cellRuntime, string, *snapshot.CellSnapshotMetadata) {
	t.Helper()
	runtime, _ := newRefreshRuntime(t)
	require.NoError(t, runtime.refreshCell(context.Background(), "cell-a"))
	cell, err := runtime.resolve("cell-a")
	require.NoError(t, err)
	path := cellSnapshotFile(t, runtime, "cell-a", nil)
	snap, err := snapshot.DecodeFromFile(path)
	require.NoError(t, err)
	return runtime, cell, path, snap.Meta().Cell
}

func requireCellGenerationOneState(t *testing.T, runtime *MultiEnvironmentRuntime, cell *cellRuntime) {
	t.Helper()
	require.Equal(t, int64(1), servingGeneration(t, runtime, "cell-a").Identity.Number)
	manifest, err := durableManifest(t, runtime, "cell-a")
	require.NoError(t, err)
	require.Equal(t, uint64(1), manifest.Generation)
	require.Nil(t, cell.pending)
}

func newOfflineImportCandidate(t *testing.T) *persistent.BoltDBWrapper {
	t.Helper()
	db, err := newBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := db.Discard(); err != nil && !errors.Is(err, bolt.ErrDatabaseNotOpen) {
			t.Errorf("discard import candidate cleanup: %v", err)
		}
	})
	return db
}

func requireOfflineImportCandidateDiscarded(t *testing.T, db *persistent.BoltDBWrapper) {
	t.Helper()
	require.ErrorIs(t, db.View(func(*bolt.Tx) error { return nil }), bolt.ErrDatabaseNotOpen)
}

func TestOfflineImportFailureCleanup(t *testing.T) {
	t.Run("malformed snapshot leaves state unchanged", func(t *testing.T) {
		runtime, cell, _, _ := newOfflineImportFailureFixture(t)
		path := filepath.Join(t.TempDir(), "malformed.snapshot")
		require.NoError(t, os.WriteFile(path, []byte("not a snapshot"), 0o600))
		err := cell.restoreSnapshot(context.Background(), path)
		require.ErrorContains(t, err, "refresh failed at snapshot decode")
		requireCellGenerationOneState(t, runtime, cell)
	})

	t.Run("payload open failure leaves state unchanged", func(t *testing.T) {
		runtime, cell, path, _ := newOfflineImportFailureFixture(t)
		openErr := errors.New("injected snapshot payload open failure")
		previousOpen := newBoltWrapper
		newBoltWrapper = func(string, *bolt.Options) (*persistent.BoltDBWrapper, error) { return nil, openErr }
		t.Cleanup(func() { newBoltWrapper = previousOpen })
		err := cell.restoreSnapshot(context.Background(), path)
		require.ErrorContains(t, err, "refresh failed at snapshot payload")
		requireCellGenerationOneState(t, runtime, cell)
	})

	t.Run("missing owner discards the candidate", func(t *testing.T) {
		runtime, cell, _, metadata := newOfflineImportFailureFixture(t)
		db := newOfflineImportCandidate(t)
		owner := cell.owner
		cell.owner = nil
		t.Cleanup(func() { cell.owner = owner })
		err := cell.publishImport(context.Background(), db, metadata)
		cell.owner = owner
		require.ErrorContains(t, err, "refresh failed at import registration")
		requireOfflineImportCandidateDiscarded(t, db)
		requireCellGenerationOneState(t, runtime, cell)
	})

	t.Run("canceled publish import discards the candidate", func(t *testing.T) {
		runtime, cell, _, metadata := newOfflineImportFailureFixture(t)
		db := newOfflineImportCandidate(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := cell.publishImport(ctx, db, metadata)
		require.ErrorIs(t, err, context.Canceled)
		requireOfflineImportCandidateDiscarded(t, db)
		requireCellGenerationOneState(t, runtime, cell)
	})

	t.Run("canceled flight discards the candidate", func(t *testing.T) {
		runtime, cell, _, metadata := newOfflineImportFailureFixture(t)
		db := newOfflineImportCandidate(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := cell.publishImportFlight(ctx, db, metadata)
		require.ErrorIs(t, err, context.Canceled)
		requireOfflineImportCandidateDiscarded(t, db)
		requireCellGenerationOneState(t, runtime, cell)
	})

	t.Run("restart required refuses the candidate", func(t *testing.T) {
		runtime, cell, _, metadata := newOfflineImportFailureFixture(t)
		db := newOfflineImportCandidate(t)
		cell.health.markRestartRequired()
		err := cell.publishImportFlight(context.Background(), db, metadata)
		require.ErrorIs(t, err, errCellRestartRequired)
		requireOfflineImportCandidateDiscarded(t, db)
		requireCellGenerationOneState(t, runtime, cell)
	})

	t.Run("durable read failure discards the candidate", func(t *testing.T) {
		runtime, cell, _, metadata := newOfflineImportFailureFixture(t)
		db := newOfflineImportCandidate(t)
		durableErr := errors.New("injected durable read failure")
		previousOpen := newBoltWrapper
		newBoltWrapper = func(path string, options *bolt.Options) (*persistent.BoltDBWrapper, error) {
			if path == cell.entry.BoltPath() {
				return nil, durableErr
			}
			return previousOpen(path, options)
		}
		t.Cleanup(func() { newBoltWrapper = previousOpen })
		err := cell.publishImportFlight(context.Background(), db, metadata)
		require.ErrorIs(t, err, durableErr)
		require.ErrorContains(t, err, "refresh failed at durable state")
		requireOfflineImportCandidateDiscarded(t, db)
		requireCellGenerationOneState(t, runtime, cell)
	})

	t.Run("active candidate conflict discards the import", func(t *testing.T) {
		runtime, cell, _, metadata := newOfflineImportFailureFixture(t)
		candidate, err := cell.generations.TryStartCandidate()
		require.NoError(t, err)
		t.Cleanup(candidate.Abort)
		db := newOfflineImportCandidate(t)
		err = cell.publishImportFlight(context.Background(), db, metadata)
		require.ErrorContains(t, err, "refresh failed at candidate")
		requireOfflineImportCandidateDiscarded(t, db)
		requireCellGenerationOneState(t, runtime, cell)
	})
}

func TestDirectImportPostPublicationCleanupRetainsLiveStores(t *testing.T) {
	runtime, cell, path, _ := newOfflineImportFailureFixture(t)
	var candidateDB *persistent.BoltDBWrapper
	capturePostPublicationCandidate(t, &candidateDB)
	closeErr := injectPostPublicationCleanupFailure(t, cell)

	err := cell.restoreSnapshot(context.Background(), path)
	require.ErrorIs(t, err, closeErr)
	var cleanupErr *postPublicationCleanupError
	require.ErrorAs(t, err, &cleanupErr)
	require.Nil(t, cell.pending)
	require.False(t, cell.health.restartRequired())
	health := cellHealth(t, runtime, "cell-a")
	require.NotEmpty(t, health.LastError)
	require.False(t, health.RestartRequired)
	require.NotNil(t, candidateDB)
	require.NoError(t, candidateDB.View(func(*bolt.Tx) error { return nil }))
	serving := servingGeneration(t, runtime, "cell-a")
	require.Equal(t, int64(2), serving.Identity.Number)
	require.Same(t, candidateDB, serving.Stores[cellDatabaseStore])
	manifest, err := durableManifest(t, runtime, "cell-a")
	require.NoError(t, err)
	require.Equal(t, uint64(2), manifest.Generation)
}

type malformedCorpusBody struct {
	io.Reader
	closes atomic.Int32
}

func (b *malformedCorpusBody) Close() error {
	b.closes.Add(1)
	return nil
}

type malformedCorpusGateReader struct {
	reader  io.Reader
	started chan struct{}
	release chan struct{}
	once    *sync.Once
}

func (r *malformedCorpusGateReader) Read(p []byte) (int, error) {
	r.once.Do(func() {
		close(r.started)
		<-r.release
	})
	return r.reader.Read(p)
}

type malformedCorpusCancelReader struct {
	ctx     context.Context
	started chan struct{}
	once    sync.Once
}

func (r *malformedCorpusCancelReader) Read([]byte) (int, error) {
	r.once.Do(func() { close(r.started) })
	<-r.ctx.Done()
	return 0, r.ctx.Err()
}

type malformedCorpusReadError struct {
	data []byte
}

func (r *malformedCorpusReadError) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.ErrUnexpectedEOF
	}
	next := len(r.data) / 2
	if next == 0 {
		next = 1
	}
	n := copy(p, r.data[:next])
	r.data = r.data[n:]
	return n, nil
}

type malformedCorpusTransport struct {
	mutex       sync.Mutex
	mode        string
	bodies      []*malformedCorpusBody
	started     chan struct{}
	release     chan struct{}
	stalledOnce *sync.Once
}

func (t *malformedCorpusTransport) setMode(mode string) (chan struct{}, chan struct{}) {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	t.mode = mode
	t.bodies = nil
	t.stalledOnce = &sync.Once{}
	t.started, t.release = nil, nil
	if strings.HasPrefix(mode, "stalled") {
		t.started, t.release = make(chan struct{}), make(chan struct{})
	}
	return t.started, t.release
}

func (t *malformedCorpusTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	payload := malformedCorpusPayload(request, t.mode)
	header := http.Header{"Content-Type": []string{"application/json"}}
	if strings.HasSuffix(t.mode, "-gzip") {
		header.Set("Content-Encoding", "gzip")
		payload = malformedCorpusGzip(payload)
	}
	var reader io.Reader = bytes.NewReader(payload)
	if t.started != nil {
		reader = &malformedCorpusGateReader{reader: reader, started: t.started, release: t.release, once: t.stalledOnce}
	}
	if t.mode == "read-error" {
		reader = &malformedCorpusReadError{data: payload}
	}
	body := &malformedCorpusBody{Reader: reader}
	t.bodies = append(t.bodies, body)
	return &http.Response{
		StatusCode: http.StatusOK, Status: "200 OK", Header: header, Body: body,
		ContentLength: -1, Request: request,
	}, nil
}

func (c *malformedCorpusTransport) assertBodiesClosed(t *testing.T) {
	t.Helper()
	c.mutex.Lock()
	bodies := append([]*malformedCorpusBody(nil), c.bodies...)
	c.mutex.Unlock()
	require.NotEmpty(t, bodies)
	require.Eventually(t, func() bool {
		for _, body := range bodies {
			if body.closes.Load() != 1 {
				return false
			}
		}
		return true
	}, 2*time.Second, time.Millisecond)
	for _, body := range bodies {
		require.Equal(t, int32(1), body.closes.Load())
	}
}

func malformedCorpusGzip(payload []byte) []byte {
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	_, _ = writer.Write(payload)
	_ = writer.Close()
	return compressed.Bytes()
}

func reversedCorpusCursor(raw string) string {
	value, _ := strconv.ParseInt(raw, 10, 64)
	return strconv.FormatInt(value-1, 10)
}

const malformedCorpusChangedFlagJSON = `{"name":"corpusFlag","status":"ACTIVE","changeNumber":6,"trafficTypeName":"user","defaultTreatment":"off","conditions":[]}`

func malformedCorpusPayload(request *http.Request, mode string) []byte {
	query := request.URL.Query()
	since := query.Get("since")
	if strings.HasSuffix(request.URL.Path, "/splitChanges") {
		if mode == "truncated-json" || mode == "truncated-json-gzip" {
			return []byte(`{"ff":`)
		}
		rbSince := query.Get("rbSince")
		flagData, flagTill, ruleData, ruleTill := "", since, "", rbSince
		if since == "-1" {
			flagData, flagTill, ruleData, ruleTill = parityFlagJSON, "3", parityRbsJSON, "4"
		}
		switch {
		case mode == "reversed-flags":
			flagTill = reversedCorpusCursor(since)
		case mode == "reversed-rules":
			ruleTill = reversedCorpusCursor(rbSince)
		case mode == "empty-flag-name":
			flagData = strings.Replace(parityFlagJSON, `"name":"startFlag"`, `"name":""`, 1)
			flagTill = "6"
		case mode == "empty-rule-name":
			ruleData = strings.Replace(parityRbsJSON, `"name":"startRbs"`, `"name":""`, 1)
			ruleTill = "7"
		case (mode == "changed" || strings.HasPrefix(mode, "stalled") || mode == "read-error") && since == "3":
			flagData, flagTill = malformedCorpusChangedFlagJSON, "6"
		}
		return fmt.Appendf(nil, `{"ff":{"s":%s,"t":%s,"d":[%s]},"rbs":{"s":%s,"t":%s,"d":[%s]}}`,
			since, flagTill, flagData, rbSince, ruleTill, ruleData)
	}
	name := strings.TrimPrefix(request.URL.Path, "/segmentChanges/")
	responseName, till, added := name, since, ""
	if since == "-1" {
		till, added = "10", `"alice"`
		if name == "newSeg" {
			till, added = "20", `"zoe"`
		}
	}
	if mode == "wrong-segment" {
		responseName = "other-segment"
	}
	if mode == "reversed-segment" {
		till = reversedCorpusCursor(since)
	}
	return fmt.Appendf(nil, `{"name":%q,"added":[%s],"removed":[],"since":%s,"till":%s}`, responseName, added, since, till)
}

func TestMalformedUpstreamPayloadCorpus(t *testing.T) {
	cfg, advancedByCell, _ := newRefreshConfig(t)
	transport := &malformedCorpusTransport{mode: "success"}
	previousTransport := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = previousTransport })
	runtime := newRefreshRuntimeFrom(t, cfg, advancedByCell)
	cell, err := runtime.resolve("cell-a")
	require.NoError(t, err)
	refresh := func(ctx context.Context) error { return cell.runFlight(ctx) }
	require.NotPanics(t, func() { err = refresh(context.Background()) })
	require.NoError(t, err)
	baseline := servingGeneration(t, runtime, "cell-a")
	assertBaseline := func() {
		t.Helper()
		current := servingGeneration(t, runtime, "cell-a")
		require.Equal(t, baseline.Identity, current.Identity)
		require.Equal(t, baseline.Cursors, current.Cursors)
		require.Equal(t, len(baseline.Stores), len(current.Stores))
		for name, store := range baseline.Stores {
			require.Same(t, store, current.Stores[name], "serving store %s changed after a rejected candidate", name)
		}
	}
	assertCapacityRestored := func() {
		t.Helper()
		release, err := runtime.fetchAdmission.Acquire(context.Background(), cfg.MultiEnvironment.Resources.FetchPermits)
		require.NoError(t, err, "capacity is restored exactly once")
		extraCtx, cancelExtra := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancelExtra()
		_, err = runtime.fetchAdmission.Acquire(extraCtx, 1)
		require.ErrorIs(t, err, context.DeadlineExceeded, "a duplicate release must not create extra capacity")
		release()
	}
	assertReleased := func() {
		t.Helper()
		assertCapacityRestored()
		transport.assertBodiesClosed(t)
	}
	assertReleased()

	for _, tc := range []struct {
		name    string
		mode    string
		wantErr bool
	}{
		{name: "success", mode: "success"},
		{name: "success gzip", mode: "success-gzip"},
		{name: "truncated JSON", mode: "truncated-json", wantErr: true},
		{name: "truncated JSON gzip", mode: "truncated-json-gzip", wantErr: true},
		{name: "read error", mode: "read-error", wantErr: true},
		{name: "reversed flag cursor", mode: "reversed-flags", wantErr: true},
		{name: "reversed rule cursor", mode: "reversed-rules", wantErr: true},
		{name: "empty flag name", mode: "empty-flag-name", wantErr: true},
		{name: "empty rule name", mode: "empty-rule-name", wantErr: true},
		{name: "wrong segment", mode: "wrong-segment", wantErr: true},
		{name: "reversed segment cursor", mode: "reversed-segment", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport.setMode(tc.mode)
			var err error
			require.NotPanics(t, func() { err = refresh(context.Background()) })
			if tc.wantErr {
				require.Error(t, err)
				require.NotContains(t, err.Error(), "refresh-secret")
				require.LessOrEqual(t, len(err.Error()), 160)
			} else {
				require.NoError(t, err)
			}
			assertReleased()
			assertBaseline()
		})
	}

	t.Run("sequential stalled responses signal once", func(t *testing.T) {
		started, release := transport.setMode("stalled")
		close(release)
		readResponse := func() {
			request, err := http.NewRequest(http.MethodGet, "http://cell.test/splitChanges?since=-1", nil)
			require.NoError(t, err)
			response, err := transport.RoundTrip(request)
			require.NoError(t, err)
			_, err = io.ReadAll(response.Body)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
		}
		require.NotPanics(t, func() {
			readResponse()
			readResponse()
		}, "two responses must share exactly one start-signal close")
		select {
		case <-started:
		default:
			t.Fatal("stalled responses did not signal the first read")
		}
		transport.assertBodiesClosed(t)
	})

	t.Run("old mode reader cannot consume new mode start gate", func(t *testing.T) {
		oldStarted, oldRelease := transport.setMode("stalled")
		request, err := http.NewRequest(http.MethodGet, "http://cell.test/splitChanges?since=-1", nil)
		require.NoError(t, err)
		oldResponse, err := transport.RoundTrip(request)
		require.NoError(t, err)
		oldReadDone := make(chan error, 1)
		go func() {
			_, err := io.ReadAll(oldResponse.Body)
			oldReadDone <- err
		}()
		select {
		case <-oldStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("old mode response body was not read")
		}

		newStarted, newRelease := transport.setMode("stalled")
		close(oldRelease)
		select {
		case err := <-oldReadDone:
			require.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("old mode reader did not finish")
		}
		require.NoError(t, oldResponse.Body.Close())
		close(newRelease)

		readResponse := func() {
			request, err := http.NewRequest(http.MethodGet, "http://cell.test/splitChanges?since=-1", nil)
			require.NoError(t, err)
			response, err := transport.RoundTrip(request)
			require.NoError(t, err)
			_, err = io.ReadAll(response.Body)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
		}
		require.NotPanics(t, func() {
			readResponse()
			readResponse()
		}, "two new-mode responses must share exactly one start-signal close")
		select {
		case <-newStarted:
		default:
			t.Fatal("old mode reader consumed the new mode start gate")
		}
		transport.assertBodiesClosed(t)
	})

	t.Run("cancellation closes the abandoned response and releases admission", func(t *testing.T) {
		started, release := transport.setMode("stalled-gzip")
		ctx, cancel := context.WithCancel(context.Background())
		returned := make(chan error, 1)
		go func() { returned <- refresh(ctx) }()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("stalled response body was not read")
		}
		cancel()
		select {
		case err := <-returned:
			require.ErrorIs(t, err, context.Canceled)
			require.NotContains(t, err.Error(), "refresh-secret")
		case <-time.After(2 * time.Second):
			t.Fatal("cancelled refresh did not return")
		}
		assertCapacityRestored()
		assertBaseline()
		close(release)
		transport.assertBodiesClosed(t)
		assertBaseline()

		transport.setMode("changed")
		require.NoError(t, refresh(context.Background()))
		assertReleased()
		current := servingGeneration(t, runtime, "cell-a")
		require.Equal(t, baseline.Identity.Number+1, current.Identity.Number)
		flags, ok := current.Stores[cellFlagsStore].(*storage.ProxySplitStorageImpl)
		require.True(t, ok)
		require.NotNil(t, flags.Split("corpusFlag"))
	})

	t.Run("RFD protocol rejects invalid input without HTTP", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(*dtos.LargeSegmentRFDResponseDTO)
		}{
			{name: "nil RFD", mutate: func(definition *dtos.LargeSegmentRFDResponseDTO) { definition.RFD = nil }},
			{name: "invalid RFD format", mutate: func(definition *dtos.LargeSegmentRFDResponseDTO) { definition.RFD.Data.Format = 0 }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				definition := largeSegmentDefinitionForTest("http://cell.test/large", 1, 1)
				tc.mutate(definition)
				var calls atomic.Int32
				client := &http.Client{Transport: largeSegmentRoundTripperFunc(func(*http.Request) (*http.Response, error) {
					calls.Add(1)
					return nil, errors.New("unexpected HTTP call")
				})}
				limits := LargeSegmentProtocolLimits{MaxCompressedBytes: 100, MaxDecodedBytes: 100, MaxKeys: 2}
				segment, err := DownloadCellLargeSegment(context.Background(), client, definition, limits)
				require.Error(t, err)
				require.Nil(t, segment)
				require.Zero(t, calls.Load())
			})
		}
	})

	t.Run("oversized download closes its response body", func(t *testing.T) {
		body := &malformedCorpusBody{Reader: strings.NewReader("key-a\n")}
		client := &http.Client{Transport: largeSegmentRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body, ContentLength: 101, Request: request}, nil
		})}
		limits := LargeSegmentProtocolLimits{MaxCompressedBytes: 100, MaxDecodedBytes: 100, MaxKeys: 1}
		segment, err := DownloadCellLargeSegment(context.Background(), client, largeSegmentDefinitionForTest("http://cell.test/large", 1, 1), limits)
		require.ErrorIs(t, err, ErrLargeSegmentEnvelopeExceeded)
		require.Nil(t, segment)
		require.Equal(t, int32(1), body.closes.Load())
	})

	t.Run("chunked plain and gzip downloads close their bodies", func(t *testing.T) {
		for _, compressed := range []bool{false, true} {
			t.Run(strconv.FormatBool(compressed), func(t *testing.T) {
				payload := []byte("key-a\n")
				header := make(http.Header)
				if compressed {
					payload = malformedCorpusGzip(payload)
					header.Set("Content-Encoding", "gzip")
				}
				body := &malformedCorpusBody{Reader: iotest.OneByteReader(bytes.NewReader(payload))}
				client := &http.Client{Transport: largeSegmentRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Header: header, Body: body, ContentLength: -1, Request: request}, nil
				})}
				limits := LargeSegmentProtocolLimits{MaxCompressedBytes: 100, MaxDecodedBytes: 100, MaxKeys: 1}
				segment, err := DownloadCellLargeSegment(context.Background(), client, largeSegmentDefinitionForTest("http://cell.test/large", int64(len(payload)), 1), limits)
				require.NoError(t, err)
				require.Equal(t, []string{"key-a"}, segment.Keys)
				require.Equal(t, int32(1), body.closes.Load())
			})
		}
	})

	t.Run("stalled download cancellation closes its response body", func(t *testing.T) {
		started := make(chan struct{})
		body := &malformedCorpusBody{}
		client := &http.Client{Transport: largeSegmentRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
			body.Reader = &malformedCorpusCancelReader{ctx: request.Context(), started: started}
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body, ContentLength: -1, Request: request}, nil
		})}
		limits := LargeSegmentProtocolLimits{MaxCompressedBytes: 100, MaxDecodedBytes: 100, MaxKeys: 1}
		ctx, cancel := context.WithCancel(context.Background())
		returned := make(chan error, 1)
		go func() {
			_, err := DownloadCellLargeSegment(ctx, client, largeSegmentDefinitionForTest("http://cell.test/large", 1, 1), limits)
			returned <- err
		}()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("stalled large-segment body was not read")
		}
		cancel()
		select {
		case err := <-returned:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(2 * time.Second):
			t.Fatal("cancelled large-segment download did not return")
		}
		require.Equal(t, int32(1), body.closes.Load())
	})
}

func TestMixedVersionRollbackPreservesIndependentVolumes(t *testing.T) {
	t.Skip("OD-05/RG3/RG9: compatibility window, retained artifacts, mixed binaries/environment and RPO/RTO are not approved")
}

func TestRestartRolloutAndCredentialOverlap(t *testing.T) {
	cfg, advancedByCell, upstreams := newRefreshConfig(t)
	cellBCredential := cfg.MultiEnvironment.Credentials[1]
	cfg.MultiEnvironment.Credentials[0].Credential = "old-secret"
	ctx := context.Background()

	first := newRefreshRuntimeFrom(t, cfg, advancedByCell)
	require.NoError(t, first.refreshCell(ctx, "cell-a"))
	require.Equal(t, int64(1), servingGeneration(t, first, "cell-a").Identity.Number)
	require.NoError(t, first.Close())
	upstreams["cell-a"].take()

	assertRestart := func(runtime *MultiEnvironmentRuntime, accepted []string, rejected []string) {
		t.Helper()
		require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
		snapshot := servingGeneration(t, runtime, "cell-a")
		require.Equal(t, "cell-a", snapshot.Identity.CellReference)
		require.Equal(t, int64(1), snapshot.Identity.Number)
		require.Equal(t, int64(3), snapshot.Cursors[cellFlagsStore])
		require.Equal(t, int64(4), snapshot.Cursors[cellRuleBasedStore])
		require.Equal(t, int64(10), snapshot.Cursors[cellSegmentCursorPrefix+"startSeg"])
		flags, ok := snapshot.Stores[cellFlagsStore].(*storage.ProxySplitStorageImpl)
		require.True(t, ok)
		require.NotNil(t, flags.Split("startFlag"), "an ahead-empty response is not positive restart coverage")
		segments, ok := snapshot.Stores[cellSegmentsStore].(*storage.ProxySegmentStorageImpl)
		require.True(t, ok)
		memberships, err := segments.SegmentsFor("alice")
		require.NoError(t, err)
		require.Equal(t, []string{"startSeg"}, memberships)
		for _, credential := range accepted {
			resolution, err := runtime.credentials.Authorize(credential, pconf.ScopeSDK)
			require.NoError(t, err)
			require.Equal(t, "cell-a", resolution.CellReference)
		}
		for _, credential := range rejected {
			_, err := runtime.credentials.Authorize(credential, pconf.ScopeSDK)
			require.Error(t, err)
		}
		require.Equal(t, []string{"/splitChanges?3|4", "/segmentChanges/startSeg?10|"}, upstreams["cell-a"].take(),
			"restart must resume from exact committed cursors")
	}

	cfg.MultiEnvironment.Credentials = []pconf.CredentialBinding{
		{Credential: "old-secret", CellReference: "cell-a", Scopes: []string{pconf.ScopeSDK}},
		{Credential: "new-secret", CellReference: "cell-a", Scopes: []string{pconf.ScopeSDK}},
		cellBCredential,
	}
	overlap := newRefreshRuntimeFrom(t, cfg, advancedByCell)
	assertRestart(overlap, []string{"old-secret", "new-secret"}, nil)
	require.NoError(t, overlap.Close())

	cfg.MultiEnvironment.Credentials = []pconf.CredentialBinding{
		{Credential: "new-secret", CellReference: "cell-a", Scopes: []string{pconf.ScopeSDK}},
		cellBCredential,
	}
	newOnly := newRefreshRuntimeFrom(t, cfg, advancedByCell)
	assertRestart(newOnly, []string{"new-secret"}, []string{"old-secret"})
}
