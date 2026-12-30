package proxy

import (
	"bytes"
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/common"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/tasks"
	"github.com/stretchr/testify/require"
)

func TestTerminalFenceAndExactShutdownLedger(t *testing.T) {
	var logs bytes.Buffer
	logger := logging.NewLogger(&logging.LoggerOptions{LogLevel: logging.LevelInfo, InfoWriter: &logs})
	cells, _ := newRefreshRuntime(t)
	for _, reference := range cells.order {
		require.NoError(t, cells.refreshCell(context.Background(), reference))
	}
	queue, err := tasks.NewAttributedQueue(context.Background(), tasks.AttributedQueueConfig{
		Limits: tasks.AttributedQueueLimits{Items: 4, Bytes: 1024},
		Recorders: map[string]tasks.AttributedRecorder{
			"cell-a": tasks.AttributedRecorderFunc(func(context.Context, tasks.AttributedPayload) error { return nil }),
			"cell-b": tasks.AttributedRecorderFunc(func(context.Context, tasks.AttributedPayload) error { return nil }),
		},
		Logger: logger,
	})
	require.NoError(t, err)
	intakeStarted := make(chan struct{})
	releaseIntake := make(chan struct{})
	var redisStops atomic.Int32
	coordinator := &shutdownCoordinator{
		intake: []func(context.Context) error{func(ctx context.Context) error {
			close(intakeStarted)
			select {
			case <-releaseIntake:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}},
		queue: queue,
		cells: cells,
		redisStop: newRedisStateStopper(shutdownStopFunc(func() {
			redisStops.Add(1)
		}), logger, time.Minute),
		logger: logger,
	}
	processRuntime := common.NewRuntime(true, nil, logger, "test", nil, nil, nil, nil)
	processRuntime.RegisterShutdownHooks(coordinator.stopIntake, coordinator.drain)

	shutdownDone := make(chan struct{})
	go func() {
		processRuntime.Shutdown()
		close(shutdownDone)
	}()
	select {
	case <-intakeStarted:
	case <-time.After(time.Second):
		t.Fatal("HTTP intake shutdown did not start")
	}
	payload, err := tasks.NewAttributedPayload("cell-a", tasks.AttributedEvents, "/api/events/bulk", dtos.Metadata{}, []byte("one"), nil)
	require.NoError(t, err)
	require.NoError(t, queue.Stage(context.Background(), payload), "queue admission remains open until request intake has drained")
	close(releaseIntake)
	select {
	case <-shutdownDone:
	case <-time.After(2 * time.Second):
		t.Fatal("composed process shutdown did not finish")
	}
	processRuntime.Block()
	require.Equal(t, int64(1), queue.Accounting("cell-a").Undrained)
	require.Zero(t, queue.Accounting("cell-b").Undrained)
	require.Equal(t, int32(1), redisStops.Load())
	for _, health := range cells.CellHealth() {
		require.False(t, health.Ready)
		require.False(t, health.Serving)
	}

	ledger := logs.String()
	require.Equal(t, 1, strings.Count(ledger, `cell="cell-a" undelivered=1`), ledger)
	require.Equal(t, 1, strings.Count(ledger, `cell="cell-b" undelivered=0`), ledger)
	require.NotContains(t, ledger, "accepted=")

	late, err := tasks.NewAttributedPayload("cell-b", tasks.AttributedEvents, "/api/events/bulk", dtos.Metadata{}, []byte("late"), nil)
	require.NoError(t, err)
	require.ErrorIs(t, queue.Stage(context.Background(), late), tasks.ErrAttributedQueueClosed)
	require.Equal(t, int64(1), queue.Accounting("cell-b").DroppedBeforeAcceptance)
	require.Zero(t, queue.Accounting("cell-b").Undrained)
	processRuntime.Shutdown()
	processRuntime.Block()
	require.Equal(t, int32(1), redisStops.Load())
	require.Equal(t, ledger, logs.String(), "repeated shutdown must not duplicate or rewrite terminal accounting")
}
