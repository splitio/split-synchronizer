package proxy

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/stretchr/testify/require"
)

func TestOfflineCancellationReleasesAdmittedWaitsExactlyOnce(t *testing.T) {
	for _, test := range []struct {
		name     string
		shutdown bool
	}{
		{name: "caller cancellation"},
		{name: "runtime close", shutdown: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime, upstreams := newRefreshRuntime(t)
			queued := make(chan struct{}, 1)
			admission, err := newFetchAdmissionWithWaiterQueued(pconf.ResourceConfig{FetchPermits: 1}, func() {
				select {
				case queued <- struct{}{}:
				default:
				}
			})
			require.NoError(t, err)
			runtime.fetchAdmission = admission
			for _, cell := range runtime.cells {
				cell.fetchAdmission = admission
			}

			holderStarted := make(chan struct{}, 1)
			runtime.cells["cell-a"].commit = func(ctx context.Context, _ *storage.CandidatePersistence, _ string, _ storage.GenerationManifest) error {
				holderStarted <- struct{}{}
				<-ctx.Done()
				return ctx.Err()
			}
			var queuedCommits atomic.Int32
			runtime.cells["cell-b"].commit = func(context.Context, *storage.CandidatePersistence, string, storage.GenerationManifest) error {
				queuedCommits.Add(1)
				return nil
			}

			startCtx, stopStart := context.WithCancel(context.Background())
			defer stopStart()
			startResult := make(chan error, 1)
			go func() { startResult <- runtime.runCellFlight(startCtx, runtime.cells["cell-a"]) }()
			select {
			case <-holderStarted:
			case <-time.After(time.Second):
				t.Fatal("admitted initial flight did not start")
			}

			upstreams["cell-b"].take()
			triggerCtx := context.Background()
			cancelTrigger := func() {}
			if !test.shutdown {
				triggerCtx, cancelTrigger = context.WithCancel(context.Background())
			}
			defer cancelTrigger()
			triggerResult := make(chan error, 1)
			go func() { triggerResult <- runtime.Trigger(triggerCtx, "cell-b") }()
			select {
			case <-queued:
			case <-time.After(time.Second):
				t.Fatal("second flight was not queued behind the admitted holder")
			}

			if test.shutdown {
				require.NoError(t, runtime.Close(), "Close itself cancels and joins admitted work")
			} else {
				cancelTrigger()
			}
			select {
			case err := <-triggerResult:
				require.True(t, errors.Is(err, context.Canceled), "queued waiter error = %v", err)
			case <-time.After(time.Second):
				t.Fatal("queued waiter did not leave admission after cancellation")
			}
			stopStart()
			require.NoError(t, runtime.Close())
			require.ErrorIs(t, <-startResult, context.Canceled, "the admitted initial flight is canceled and joined")
			require.Zero(t, queuedCommits.Load(), "a canceled queued waiter reached candidate commit")
			require.Empty(t, upstreams["cell-b"].take(), "a canceled queued waiter fetched upstream data")
			runtime.lifecycleMu.Lock()
			workers := runtime.workerCount
			runtime.lifecycleMu.Unlock()
			require.Zero(t, workers, "canceled startup left a cell worker")

			assertFullCapacity(t, admission, 1)
			var reused atomic.Int32
			require.NoError(t, admission.RunSerial(context.Background(), &SerialFetchFlight{}, 1, time.Second, func(context.Context) error {
				reused.Add(1)
				return nil
			}))
			require.Equal(t, int32(1), reused.Load())
			assertFullCapacity(t, admission, 1)
		})
	}
}
