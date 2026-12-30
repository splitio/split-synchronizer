package proxy

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"

	"github.com/splitio/go-split-commons/v10/conf"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

const (
	cellCrashConfigEnv  = "FME_CELL_CRASH_CONFIG"
	cellCrashExitStatus = 3
)

type cellCrashFixture struct {
	Config   *pconf.Main
	Advanced map[string]conf.AdvancedConfig
}

// waitSignalContext reports when its Done channel is first asked for, which is when a restore starts to wait.
type waitSignalContext struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (c *waitSignalContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestCellRestoreWithEndedContextDoesNotStart(t *testing.T) {
	runtime, _ := newRefreshRuntime(t)
	cell, err := runtime.resolve("cell-a")
	require.NoError(t, err)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for range 20 { // a free slot and an ended context must not be a coin toss
		require.ErrorIs(t, cell.restoreSnapshot(cancelled, "unused"), context.Canceled)
	}
	require.Empty(t, cell.restoreSlot)
}

func TestCellRestoreSerializesWholeOperation(t *testing.T) {
	runtime, upstreams := newRefreshRuntime(t)
	ctx := context.Background()
	require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
	cell, err := runtime.resolve("cell-a")
	require.NoError(t, err)
	firstPath := cellSnapshotFile(t, runtime, "cell-a", nil)
	upstreams["cell-a"].update(func() { upstreams["cell-a"].addNewFlag = true })
	require.NoError(t, runtime.refreshCell(ctx, "cell-a"))
	secondPath := cellSnapshotFile(t, runtime, "cell-a", nil)
	before := servingGeneration(t, runtime, "cell-a")

	var payloadOpens atomic.Int32
	previousWrapper := newBoltWrapper
	newBoltWrapper = func(path string, options *bolt.Options) (*persistent.BoltDBWrapper, error) {
		payloadOpens.Add(1)
		return previousWrapper(path, options)
	}
	t.Cleanup(func() { newBoltWrapper = previousWrapper })

	var commits atomic.Int32
	firstCommit := make(chan struct{})
	secondCommit := make(chan struct{})
	releaseFirst := make(chan struct{})
	realCommit := cell.commit
	cell.commit = func(ctx context.Context, persistence *storage.CandidatePersistence, destination string, manifest storage.GenerationManifest) error {
		switch commits.Add(1) {
		case 1:
			close(firstCommit)
			<-releaseFirst
		case 2:
			close(secondCommit)
		}
		return realCommit(ctx, persistence, destination, manifest)
	}
	t.Cleanup(func() {
		select {
		case <-releaseFirst:
		default:
			close(releaseFirst)
		}
	})

	await := func(done <-chan error) error {
		select {
		case err := <-done:
			return err
		case <-time.After(2 * time.Second):
			return errors.New("restore did not return before the test deadline")
		}
	}
	firstDone := make(chan error, 1)
	go func() { firstDone <- cell.restoreSnapshot(ctx, firstPath) }()
	select {
	case <-firstCommit:
	case <-time.After(2 * time.Second):
		t.Fatal("first restore did not reach commit")
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	cancelledDone := make(chan error, 1)
	go func() { cancelledDone <- cell.restoreSnapshot(cancelled, secondPath) }()
	cancelledErr := await(cancelledDone)

	opensBeforeSecond := payloadOpens.Load()
	secondDone := make(chan error, 1)
	queued := &waitSignalContext{Context: ctx, waiting: make(chan struct{})}
	go func() { secondDone <- cell.restoreSnapshot(queued, secondPath) }()
	var secondErr error
	earlyReason := ""
	secondFinished := false
	select {
	case secondErr = <-secondDone:
		secondFinished = true
		earlyReason = "second restore returned while the first was active"
	case <-secondCommit:
		earlyReason = "second restore entered commit while the first was active"
	case <-queued.waiting:
		// Give a restore that is not really blocked time to show it.
		select {
		case secondErr = <-secondDone:
			secondFinished = true
			earlyReason = "second restore returned while the first was active"
		case <-secondCommit:
			earlyReason = "second restore entered commit while the first was active"
		case <-time.After(100 * time.Millisecond):
		}
	case <-time.After(2 * time.Second):
		earlyReason = "second restore never queued behind the first"
	}
	slotFull := len(cell.restoreSlot) == cap(cell.restoreSlot)
	opensDuringSecond := payloadOpens.Load()
	close(releaseFirst)
	firstErr := await(firstDone)
	if !secondFinished {
		secondErr = await(secondDone)
	}

	require.ErrorIs(t, cancelledErr, context.Canceled, "a queued restore gives up when its context ends")
	require.True(t, slotFull, "the active restore holds the only slot")
	require.Empty(t, earlyReason)
	require.NoError(t, firstErr)
	require.NoError(t, secondErr)
	require.Equal(t, opensBeforeSecond, opensDuringSecond, "the second restore must not read or clone its payload while the first is active")
	require.Equal(t, int32(2), commits.Load())
	after := servingGeneration(t, runtime, "cell-a")
	require.Equal(t, before.Identity.Number+2, after.Identity.Number)
	manifest, err := durableManifest(t, runtime, "cell-a")
	require.NoError(t, err)
	require.Equal(t, uint64(after.Identity.Number), manifest.Generation)
}

func TestCellCrashAfterCommitHelper(t *testing.T) {
	path := os.Getenv(cellCrashConfigEnv)
	if path == "" {
		t.Skip("helper process only")
	}
	encoded, err := os.ReadFile(path)
	require.NoError(t, err)
	var fixture cellCrashFixture
	require.NoError(t, gob.NewDecoder(bytes.NewReader(encoded)).Decode(&fixture))
	runtime, reference, err := newMultiEnvironmentRuntime(context.Background(), fixture.Config, fixture.Advanced, nil)
	require.NoError(t, err, "cell %s initialization failed", reference)
	cell, err := runtime.resolve("cell-a")
	require.NoError(t, err)
	realCommit := cell.commit
	cell.commit = func(ctx context.Context, persistence *storage.CandidatePersistence, destination string, manifest storage.GenerationManifest) error {
		if err := realCommit(ctx, persistence, destination, manifest); err != nil {
			return err
		}
		os.Exit(cellCrashExitStatus)
		return nil
	}
	require.NoError(t, runtime.refreshCell(context.Background(), "cell-a"))
	t.Fatal("helper completed without reaching the crash point")
}

func TestCellCrashAfterCommitRestoresOneCommittedState(t *testing.T) {
	ctx := context.Background()
	cfg, advanced, upstreams := newRefreshConfig(t)
	first, statuses := NewMultiEnvironmentRuntime(ctx, cfg, advanced, nil)
	require.NotNil(t, first, "%+v", statuses)
	require.NoError(t, first.refreshCell(ctx, "cell-a"))
	require.NoError(t, first.Close())
	upstreams["cell-a"].take()
	upstreams["cell-a"].update(func() { upstreams["cell-a"].addNewFlag = true })

	var encoded bytes.Buffer
	require.NoError(t, gob.NewEncoder(&encoded).Encode(cellCrashFixture{Config: cfg, Advanced: advanced}))
	fixturePath := filepath.Join(t.TempDir(), "cell-crash-fixture.gob")
	require.NoError(t, os.WriteFile(fixturePath, encoded.Bytes(), 0o600))
	helperCtx, stopHelper := context.WithTimeout(ctx, time.Minute)
	defer stopHelper()
	cmd := exec.CommandContext(helperCtx, os.Args[0], "-test.run=^TestCellCrashAfterCommitHelper$", "-test.count=1")
	cmd.Env = append(os.Environ(), cellCrashConfigEnv+"="+fixturePath, "TMPDIR="+t.TempDir())
	output, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	require.True(t, errors.As(err, &exitErr), "helper must exit after commit: %v\n%s", err, output)
	require.Equal(t, cellCrashExitStatus, exitErr.ExitCode(), "%s", output)

	restarted := newRefreshRuntimeFrom(t, cfg, advanced)
	require.False(t, cellHealth(t, restarted, "cell-a").Ready, "the crashed in-memory publication is not retained")
	recoveredCell, err := restarted.resolve("cell-a")
	require.NoError(t, err)
	committedPayload, err := os.ReadFile(recoveredCell.entry.BoltPath())
	require.NoError(t, err)
	committedManifest, err := durableManifest(t, restarted, "cell-a")
	require.NoError(t, err)
	require.NoError(t, restarted.refreshCell(ctx, "cell-a"))
	restored := servingGeneration(t, restarted, "cell-a")
	require.Equal(t, int64(2), restored.Identity.Number)
	manifest, err := durableManifest(t, restarted, "cell-a")
	require.NoError(t, err)
	require.Equal(t, committedManifest, manifest)
	require.Equal(t, uint64(2), manifest.Generation)
	expectedCursors := map[string]int64{
		cellFlagsStore:     manifest.Cursors.Splits,
		cellRuleBasedStore: manifest.Cursors.RuleBasedSegments,
	}
	for name, cursor := range manifest.Cursors.Segments {
		expectedCursors[cellSegmentCursorPrefix+name] = cursor
	}
	require.Empty(t, manifest.Cursors.LargeSegments)
	require.Equal(t, expectedCursors, restored.Cursors)
	restoredPayload, err := os.ReadFile(recoveredCell.entry.BoltPath())
	require.NoError(t, err)
	require.Equal(t, committedPayload, restoredPayload, "recovery publishes exactly the durable committed bytes")
	flags, ok := restored.Stores[cellFlagsStore].(*storage.ProxySplitStorageImpl)
	require.True(t, ok)
	require.NotNil(t, flags.Split("newFlag"), "the committed generation is restored exactly once")
	require.True(t, cellHealth(t, restarted, "cell-a").Ready)
	require.NoError(t, restarted.refreshCell(ctx, "cell-a"), "recovery does not fabricate another generation")
	require.Equal(t, restored.Identity, servingGeneration(t, restarted, "cell-a").Identity)
	finalPayload, err := os.ReadFile(recoveredCell.entry.BoltPath())
	require.NoError(t, err)
	require.Equal(t, restoredPayload, finalPayload, "an unchanged refresh must not fabricate another committed payload")
}

func TestCellAdminProvidersUsePinnedExactGeneration(t *testing.T) {
	ctx := context.Background()
	runtime, _ := newRefreshRuntime(t)
	for _, reference := range runtime.order {
		require.NoError(t, runtime.refreshCell(ctx, reference))
	}

	health := runtime.CellHealth()
	require.Len(t, health, len(runtime.order))
	for index, reference := range runtime.order {
		require.Equal(t, reference, health[index].Cell)
		require.True(t, health[index].Ready)
		require.True(t, health[index].Serving)
		require.Contains(t, health[index].LastSuccess, cellClassFlags)
		require.Contains(t, health[index].LastSuccess, cellClassRuleBased)
		require.Contains(t, health[index].LastSuccess, cellClassSegments)
	}
	health[0].LastSuccess[cellClassFlags] = health[0].LastSuccess[cellClassFlags].AddDate(1, 0, 0)
	require.NotEqual(t, health[0].LastSuccess[cellClassFlags], runtime.CellHealth()[0].LastSuccess[cellClassFlags])

	serving := servingGeneration(t, runtime, "cell-a")
	source, err := runtime.CellSnapshot(ctx, "cell-a")
	require.NoError(t, err)
	require.NotNil(t, source.Snapshotter)
	require.NotNil(t, source.Cell)
	require.Equal(t, "cell-a", source.Cell.CellID)
	require.Equal(t, serving.Identity.EnvironmentID, source.Cell.EnvironmentID)
	require.Equal(t, storage.EnvironmentHash(serving.Identity.EnvironmentID), source.Cell.EnvironmentHash)
	require.Equal(t, uint64(serving.Identity.Number), source.Cell.Generation)
	require.Equal(t, serving.FlagSpecVersion, source.FlagSpecVersion)
	require.Equal(t, serving.FlagSpecVersion, source.Cell.SpecVersion)
	require.Equal(t, serving.FlagSets, source.FlagSets)
	require.Equal(t, serving.FlagSets, source.Cell.FlagSets)
	require.Equal(t, serving.Cursors[cellFlagsStore], source.Cell.Cursors.Splits)
	require.Equal(t, serving.Cursors[cellRuleBasedStore], source.Cell.Cursors.RuleBasedSegments)
	require.Equal(t, serving.Cursors[cellSegmentCursorPrefix+"startSeg"], source.Cell.Cursors.Segments["startSeg"])
	require.True(t, source.Cell.Complete)
	raw, err := source.Snapshotter.GetRawSnapshot()
	require.NoError(t, err)
	require.NotEmpty(t, raw)
	require.NoError(t, source.Release())
	require.NoError(t, source.Release(), "the source release is safe on every cleanup path")

	_, err = runtime.CellSnapshot(ctx, "CELL-A")
	require.ErrorIs(t, err, ErrUnknownCellReference)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = runtime.CellSnapshot(cancelled, "cell-a")
	require.ErrorIs(t, err, context.Canceled)
}
