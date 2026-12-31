package proxy

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

func TestCellRefreshCoordinatorRejectsNilArguments(t *testing.T) {
	coordinator := &cellRefreshCoordinator{}
	var nilCtx context.Context
	called := false
	delegate := func(context.Context) error {
		called = true
		return nil
	}

	require.EqualError(t, coordinator.do(nilCtx, delegate), "cell refresh requires a context")
	require.False(t, called)
	require.EqualError(t, coordinator.do(context.Background(), nil), "cell refresh requires a delegate")
	require.EqualError(t, coordinator.doImport(nilCtx, delegate, delegate), "cell import requires a context")
	require.EqualError(t, coordinator.doImport(context.Background(), nil, delegate), "cell import requires delegates")
	require.EqualError(t, coordinator.doImport(context.Background(), delegate, nil), "cell import requires delegates")
	require.False(t, called)
}

func TestCellRefreshCoordinatorCancelledCoalescedCaller(t *testing.T) {
	coordinator := &cellRefreshCoordinator{}
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	firstResult := make(chan error, 1)
	var releaseOnce sync.Once
	releaseFirst := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		releaseFirst()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("blocked refresh did not join")
		}
	})

	var calls atomic.Int32
	var active atomic.Int32
	var secondCalled atomic.Bool
	overlap := make(chan struct{}, 1)
	go func() {
		defer close(done)
		firstResult <- coordinator.do(context.Background(), func(context.Context) error {
			if active.Add(1) != 1 {
				overlap <- struct{}{}
			}
			defer active.Add(-1)
			if calls.Add(1) == 1 {
				close(started)
				<-release
			}
			return nil
		})
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first refresh did not start")
	}
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	err := coordinator.do(cancelledCtx, func(context.Context) error {
		secondCalled.Store(true)
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, secondCalled.Load())

	releaseFirst()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("first refresh did not finish")
	}
	require.NoError(t, <-firstResult)
	require.Equal(t, int32(2), calls.Load(), "the coalesced caller must leave one follow-up")
	select {
	case <-overlap:
		t.Fatal("refresh delegates overlapped")
	default:
	}
	coordinator.mutex.Lock()
	defer coordinator.mutex.Unlock()
	require.False(t, coordinator.running)
	require.False(t, coordinator.runAgain)
	require.Nil(t, coordinator.done)
}

func TestCellImportCoordinatorCancelledWaiter(t *testing.T) {
	coordinator := &cellRefreshCoordinator{}
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	activeResult := make(chan error, 1)
	var releaseOnce sync.Once
	releaseActive := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		releaseActive()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("active import did not join")
		}
	})

	var importCalls atomic.Int32
	var refreshCalls atomic.Int32
	var waiterCalls atomic.Int32
	go func() {
		defer close(done)
		activeResult <- coordinator.doImport(context.Background(), func(context.Context) error {
			importCalls.Add(1)
			close(started)
			<-release
			return nil
		}, func(context.Context) error {
			refreshCalls.Add(1)
			return nil
		})
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("active import did not start")
	}
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	err := coordinator.doImport(cancelledCtx, func(context.Context) error {
		waiterCalls.Add(1)
		return nil
	}, func(context.Context) error {
		waiterCalls.Add(1)
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)

	releaseActive()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("active import did not finish")
	}
	require.NoError(t, <-activeResult)
	require.Equal(t, int32(1), importCalls.Load())
	require.Zero(t, refreshCalls.Load())
	require.Zero(t, waiterCalls.Load())
	coordinator.mutex.Lock()
	defer coordinator.mutex.Unlock()
	require.False(t, coordinator.running)
	require.False(t, coordinator.runAgain)
	require.Nil(t, coordinator.done)
}

func TestCellScheduleDefaultsAndValidation(t *testing.T) {
	schedule := CellSchedule{}.withDefaults()
	require.NotNil(t, schedule.NewTimer)
	require.NotNil(t, schedule.Jitter)

	timer := schedule.NewTimer(time.Millisecond)
	select {
	case <-timer.C():
	case <-time.After(time.Second):
		t.Fatal("default timer did not fire")
	}
	require.False(t, timer.Stop())
	longTimer := schedule.NewTimer(time.Hour)
	require.True(t, longTimer.Stop())

	require.Zero(t, schedule.Jitter(0))
	for _, maximum := range []time.Duration{1, time.Second} {
		jitter := schedule.Jitter(maximum)
		require.GreaterOrEqual(t, jitter, time.Duration(0))
		require.LessOrEqual(t, jitter, maximum)
	}
	invalid := CellSchedule{Interval: time.Second, MaxBackoff: time.Millisecond}
	require.EqualError(t, invalid.validate(), "cell schedule: maxBackoff must not be below the interval")
}

func TestMultiEnvironmentRuntimeStartValidation(t *testing.T) {
	var nilRuntime *MultiEnvironmentRuntime
	var nilCtx context.Context
	require.EqualError(t, nilRuntime.Start(context.Background(), CellSchedule{}), "multi-environment runtime is not configured")

	runtime := &MultiEnvironmentRuntime{ctx: context.Background()}
	require.EqualError(t, runtime.Start(nilCtx, CellSchedule{}), "cell start requires a context")
	require.NoError(t, runtime.Close())

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	runtime = &MultiEnvironmentRuntime{ctx: context.Background()}
	schedule := CellSchedule{Interval: time.Millisecond, MaxBackoff: time.Millisecond}
	require.ErrorIs(t, runtime.Start(cancelledCtx, schedule), context.Canceled)
	require.NoError(t, runtime.Close())

	runtime = &MultiEnvironmentRuntime{ctx: context.Background()}
	require.NoError(t, runtime.Start(context.Background(), schedule))
	require.EqualError(t, runtime.Start(context.Background(), schedule), "multi-environment runtime cannot be started")
	require.NoError(t, runtime.Close())
	require.Zero(t, runtime.workerCount)
}

func TestMultiEnvironmentRuntimeOperationValidation(t *testing.T) {
	var nilRuntime *MultiEnvironmentRuntime
	var nilCtx context.Context
	called := false
	err := nilRuntime.runCellOperation(nilCtx, nil, func(context.Context) error {
		called = true
		return nil
	})
	require.EqualError(t, err, "cell operation requires a context")
	require.False(t, called)

	runtime, _ := newRefreshRuntime(t)
	cell, err := runtime.resolve("cell-a")
	require.NoError(t, err)
	require.NoError(t, runtime.Close())
	err = runtime.runCellOperation(context.Background(), cell, func(context.Context) error {
		called = true
		return nil
	})
	require.EqualError(t, err, `cell "cell-a": runtime is closed`)
	require.False(t, called)
	require.Zero(t, runtime.workerCount)
}

func TestMultiEnvironmentRuntimeNilHealth(t *testing.T) {
	var runtime *MultiEnvironmentRuntime
	require.Nil(t, runtime.Health())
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

func TestReleaseAfterFailureReportsReleaseError(t *testing.T) {
	releaseErr := errors.New("store cleanup broke")

	err := releaseAfterFailure(context.Canceled, func() error { return releaseErr })
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, err, adminCommon.ErrSnapshotRelease)
	require.ErrorIs(t, err, releaseErr)

	err = releaseAfterFailure(context.Canceled, func() error { return nil })
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, adminCommon.ErrSnapshotRelease)
}
