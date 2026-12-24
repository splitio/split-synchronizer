package tasks

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAttributedQueueDeliveryAndBounds(t *testing.T) {
	t.Run("per-cell item and byte bounds include pre-acceptance drops", func(t *testing.T) {
		queue, err := NewAttributedQueue(context.Background(), AttributedQueueConfig{
			Limits:    AttributedQueueLimits{Items: 1, Bytes: 5},
			Recorders: map[string]AttributedRecorder{"cell-a": AttributedRecorderFunc(func(context.Context, AttributedPayload) error { return nil })},
			Logger:    logging.NewLogger(nil),
		})
		require.NoError(t, err)
		first := attributedTestPayload(t, "cell-a", AttributedEvents, []byte("1234"), nil)
		second := attributedTestPayload(t, "cell-a", AttributedEvents, []byte("1234"), nil)
		tooLarge := attributedTestPayload(t, "cell-a", AttributedEvents, []byte("123456"), nil)
		require.NoError(t, queue.Stage(context.Background(), first))
		require.ErrorIs(t, queue.Stage(context.Background(), second), ErrQueueFull)
		require.ErrorIs(t, queue.Stage(context.Background(), tooLarge), ErrQueueFull)
		cancelledCtx, cancelOffer := context.WithCancel(context.Background())
		cancelOffer()
		cancelled := attributedTestPayload(t, "cell-a", AttributedEvents, []byte("x"), nil)
		require.ErrorIs(t, queue.Stage(cancelledCtx, cancelled), context.Canceled)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		require.NoError(t, queue.Drain(ctx))
		assert.Equal(t, AttributedAccounting{
			Accepted:                AttributedCount{Items: 1, Bytes: 4},
			DroppedBeforeAcceptance: AttributedCount{Items: 3, Bytes: 11},
			Undrained:               AttributedCount{Items: 1, Bytes: 4},
		}, queue.Accounting("cell-a"))
	})

	t.Run("one blocked cell does not share head-of-line blocking", func(t *testing.T) {
		startedA := make(chan struct{}, 1)
		releaseA := make(chan struct{})
		deliveredB := make(chan AttributedPayload, 1)
		recorderA := AttributedRecorderFunc(func(ctx context.Context, payload AttributedPayload) error {
			startedA <- struct{}{}
			select {
			case <-releaseA:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		recorderB := AttributedRecorderFunc(func(_ context.Context, payload AttributedPayload) error {
			deliveredB <- payload
			return nil
		})
		queue, err := NewAttributedQueue(context.Background(), AttributedQueueConfig{
			Limits: AttributedQueueLimits{Items: 2, Bytes: 1024},
			Recorders: map[string]AttributedRecorder{
				"cell-a": recorderA,
				"cell-b": recorderB,
			},
			Logger: logging.NewLogger(nil),
		})
		require.NoError(t, err)
		queue.Start()
		require.NoError(t, queue.Stage(context.Background(), attributedTestPayload(t, "cell-a", AttributedEvents, []byte("a"), nil)))
		require.NoError(t, queue.Stage(context.Background(), attributedTestPayload(t, "cell-b", AttributedEvents, []byte("b"), nil)))

		select {
		case <-startedA:
		case <-time.After(2 * time.Second):
			t.Fatal("cell A recorder did not start")
		}
		select {
		case payload := <-deliveredB:
			assert.Equal(t, "cell-b", payload.Cell())
			assert.Equal(t, []byte("b"), payload.Body())
		case <-time.After(2 * time.Second):
			t.Fatal("blocked cell A delayed cell B")
		}
		close(releaseA)
		drainAttributedQueue(t, queue)
		assert.Equal(t, AttributedCount{Items: 1, Bytes: 1}, queue.Accounting("cell-a").Forwarded)
		assert.Equal(t, AttributedCount{Items: 1, Bytes: 1}, queue.Accounting("cell-b").Forwarded)
	})

	t.Run("payload is immutable and pin is released before recording", func(t *testing.T) {
		source := []byte("original")
		pin := &attributedTestPin{}
		payload := attributedTestPayload(t, "cell-a", AttributedImpressions, source, pin)
		source[0] = 'X'
		recorderCalled := make(chan error, 1)
		queue, err := NewAttributedQueue(context.Background(), AttributedQueueConfig{
			Limits: AttributedQueueLimits{Items: 1, Bytes: 1024},
			Recorders: map[string]AttributedRecorder{"cell-a": AttributedRecorderFunc(func(_ context.Context, got AttributedPayload) error {
				if !pin.released.Load() {
					recorderCalled <- errors.New("generation pin was not released")
					return nil
				}
				if string(got.Body()) != "original" {
					recorderCalled <- fmt.Errorf("payload changed to %q", got.Body())
					return nil
				}
				recorderCalled <- nil
				return nil
			})},
			Logger: logging.NewLogger(nil),
		})
		require.NoError(t, err)
		queue.Start()
		require.NoError(t, queue.Stage(context.Background(), payload))
		select {
		case err := <-recorderCalled:
			require.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("recorder was not called")
		}
		assert.Equal(t, int32(1), pin.releases.Load())
		drainAttributedQueue(t, queue)
	})

	t.Run("materialization and constructor failures are explicit", func(t *testing.T) {
		releaseErr := errors.New("pin release failed")
		failingPin := &attributedTestPin{err: releaseErr}
		_, err := NewAttributedPayload("cell-a", AttributedEvents, "/events/bulk", dtos.Metadata{}, []byte("x"), failingPin)
		require.ErrorIs(t, err, releaseErr)
		assert.Equal(t, int32(1), failingPin.releases.Load())

		invalidPin := &attributedTestPin{}
		_, err = NewAttributedPayload("", AttributedEvents, "/events/bulk", dtos.Metadata{}, []byte("x"), invalidPin)
		require.ErrorIs(t, err, ErrInvalidAttributedPayload)
		assert.Equal(t, int32(1), invalidPin.releases.Load(), "invalid materialization still releases its held pin")

		_, err = NewAttributedQueue(context.Background(), AttributedQueueConfig{})
		require.ErrorIs(t, err, ErrInvalidAttributedQueueConfig)
		_, err = NewProcessSubmissionAdmission(ProcessSubmissionLimits{})
		require.ErrorIs(t, err, ErrInvalidProcessSubmissionLimits)
	})

	t.Run("terminal accounting keeps unknown receiver outcomes undrained", func(t *testing.T) {
		terminalErr := errors.New("definitive receiver rejection")
		queue, err := NewAttributedQueue(context.Background(), AttributedQueueConfig{
			Limits: AttributedQueueLimits{Items: 1, Bytes: 1024},
			Recorders: map[string]AttributedRecorder{
				"forwarded": AttributedRecorderFunc(func(context.Context, AttributedPayload) error { return nil }),
				"rejected":  AttributedRecorderFunc(func(context.Context, AttributedPayload) error { return terminalErr }),
				"unknown": AttributedRecorderFunc(func(context.Context, AttributedPayload) error {
					return fmt.Errorf("receiver acknowledgement: %w", ErrReceiverOutcomeUnknown)
				}),
			},
			Logger: logging.NewLogger(nil),
		})
		require.NoError(t, err)
		queue.Start()
		for _, cell := range []string{"forwarded", "rejected", "unknown"} {
			require.NoError(t, queue.Stage(context.Background(), attributedTestPayload(t, cell, AttributedEvents, []byte("xy"), nil)))
		}
		require.ErrorIs(t, queue.Stage(context.Background(), attributedTestPayload(t, "unregistered", AttributedEvents, []byte("xy"), nil)), ErrUnknownAttributedCell)
		assert.Zero(t, queue.Accounting("unregistered"), "an unregistered cell has no fallback ledger or recorder")
		drainAttributedQueue(t, queue)
		assert.Equal(t, AttributedCount{Items: 1, Bytes: 2}, queue.Accounting("forwarded").Forwarded)
		assert.Equal(t, AttributedCount{Items: 1, Bytes: 2}, queue.Accounting("rejected").Rejected)
		unknown := queue.Accounting("unknown")
		assert.Equal(t, AttributedCount{Items: 1, Bytes: 2}, unknown.Undrained)
		assert.Zero(t, unknown.Forwarded)
		assert.Zero(t, unknown.Rejected)
		for _, cell := range []string{"forwarded", "rejected", "unknown"} {
			accounting := queue.Accounting(cell)
			assert.Equal(t, accounting.Accepted, AttributedCount{
				Items: accounting.Forwarded.Items + accounting.Rejected.Items + accounting.Undrained.Items,
				Bytes: accounting.Forwarded.Bytes + accounting.Rejected.Bytes + accounting.Undrained.Bytes,
			})
		}
	})

	t.Run("unknown outcomes release process capacity without releasing cell bounds", func(t *testing.T) {
		process, err := NewProcessSubmissionAdmission(ProcessSubmissionLimits{Decode: 1, Staging: 1, QueueItems: 1, QueueBytes: 1})
		require.NoError(t, err)
		var recordsA atomic.Int32
		deliveredB := make(chan AttributedPayload, 1)
		queue, err := NewAttributedQueue(context.Background(), AttributedQueueConfig{
			Limits:  AttributedQueueLimits{Items: 1, Bytes: 1},
			Process: process,
			Recorders: map[string]AttributedRecorder{
				"cell-a": AttributedRecorderFunc(func(context.Context, AttributedPayload) error {
					recordsA.Add(1)
					return fmt.Errorf("receiver acknowledgement: %w", ErrReceiverOutcomeUnknown)
				}),
				"cell-b": AttributedRecorderFunc(func(_ context.Context, payload AttributedPayload) error {
					deliveredB <- payload
					return nil
				}),
			},
			Logger: logging.NewLogger(nil),
		})
		require.NoError(t, err)
		queue.Start()
		require.NoError(t, queue.Stage(context.Background(), attributedTestPayload(t, "cell-a", AttributedEvents, []byte("a"), nil)))
		require.Eventually(t, func() bool {
			items, bytes := process.QueueUsage()
			return items == 0 && bytes == 0
		}, 2*time.Second, time.Millisecond, "unknown outcome must release the process reservation")
		require.ErrorIs(t, queue.Stage(context.Background(), attributedTestPayload(t, "cell-a", AttributedEvents, []byte("b"), nil)), ErrQueueFull)
		require.NoError(t, queue.Stage(context.Background(), attributedTestPayload(t, "cell-b", AttributedEvents, []byte("b"), nil)))
		select {
		case payload := <-deliveredB:
			assert.Equal(t, "cell-b", payload.Cell())
			assert.Equal(t, []byte("b"), payload.Body())
		case <-time.After(2 * time.Second):
			t.Fatal("cell B was blocked by cell A's unknown outcome")
		}
		drainAttributedQueue(t, queue)
		assert.Equal(t, int32(1), recordsA.Load(), "unknown outcomes must not be retried")
		assert.Equal(t, AttributedAccounting{
			Accepted:                AttributedCount{Items: 1, Bytes: 1},
			DroppedBeforeAcceptance: AttributedCount{Items: 1, Bytes: 1},
			Undrained:               AttributedCount{Items: 1, Bytes: 1},
		}, queue.Accounting("cell-a"))
		assert.Equal(t, AttributedAccounting{
			Accepted:  AttributedCount{Items: 1, Bytes: 1},
			Forwarded: AttributedCount{Items: 1, Bytes: 1},
		}, queue.Accounting("cell-b"))
		items, bytes := process.QueueUsage()
		assert.Zero(t, items)
		assert.Zero(t, bytes)
	})

	t.Run("diagnostic truncation preserves UTF-8 within byte caps", func(t *testing.T) {
		tests := []struct {
			name     string
			value    string
			maxBytes int
			want     string
		}{
			{name: "split rune", value: "abc界def", maxBytes: 4, want: "abc"},
			{name: "exact rune boundary", value: "abc界def", maxBytes: 6, want: "abc界"},
			{name: "invalid input", value: string([]byte{'a', 0xff, 'b'}), maxBytes: 16, want: "a\uFFFDb"},
			{name: "invalid input at cap", value: string([]byte{'a', 0xff, 'b'}), maxBytes: 2, want: "a"},
		}
		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				got := boundedAttributedDiagnostic(test.value, test.maxBytes)
				require.True(t, utf8.ValidString(got))
				assert.Equal(t, test.want, got)
				assert.LessOrEqual(t, len(got), test.maxBytes)
			})
		}
	})

	t.Run("definitive rejection logs bounded type-only diagnostics", func(t *testing.T) {
		logs := &attributedTestLogger{LoggerInterface: logging.NewLogger(nil)}
		rejectionCell := "cell-rejection-\nforged-cell=true-" + strings.Repeat("c", 256)
		path := "/events/bulk/\nforged-path=true-" + strings.Repeat("p", 512)
		rejectionErr := &attributedTestRejectionError{message: "rejection-secret-marker payload-body-marker " + strings.Repeat("x", 4096)}
		queue, err := NewAttributedQueue(context.Background(), AttributedQueueConfig{
			Limits: AttributedQueueLimits{Items: 1, Bytes: 1024},
			Recorders: map[string]AttributedRecorder{
				rejectionCell: AttributedRecorderFunc(func(context.Context, AttributedPayload) error {
					return rejectionErr
				}),
				"unknown": AttributedRecorderFunc(func(context.Context, AttributedPayload) error {
					return fmt.Errorf("unknown-secret-marker: %w", ErrReceiverOutcomeUnknown)
				}),
			},
			Logger: logs,
		})
		require.NoError(t, err)
		queue.Start()
		body := []byte("payload-body-marker")
		payload, err := NewAttributedPayload(rejectionCell, AttributedEvents, path, dtos.Metadata{}, body, nil)
		require.NoError(t, err)
		require.NoError(t, queue.Stage(context.Background(), payload))
		require.NoError(t, queue.Stage(context.Background(), attributedTestPayload(t, "unknown", AttributedEvents, []byte("u"), nil)))
		drainAttributedQueue(t, queue)

		warnings := logs.WarningEntries()
		require.Len(t, warnings, 1, "only the definitive rejection may emit a warning")
		warning := warnings[0]
		assert.LessOrEqual(t, len(warning), 1024)
		assert.Contains(t, warning, fmt.Sprintf("cell=%q", rejectionCell[:128]))
		assert.Contains(t, warning, "kind=events")
		assert.Contains(t, warning, fmt.Sprintf("path=%q", path[:128]))
		assert.Contains(t, warning, "error_type=*tasks.attributedTestRejectionError")
		assert.NotContains(t, warning, "\nforged-", "quoted identifiers cannot forge log lines")
		output := logs.String()
		for _, marker := range []string{"rejection-secret-marker", "payload-body-marker", "unknown-secret-marker"} {
			assert.NotContains(t, output, marker)
		}
		rejectedBytes := int64(len(body))
		assert.Equal(t, AttributedAccounting{
			Accepted: AttributedCount{Items: 1, Bytes: rejectedBytes},
			Rejected: AttributedCount{Items: 1, Bytes: rejectedBytes},
		}, queue.Accounting(rejectionCell))
		assert.Equal(t, AttributedAccounting{
			Accepted:  AttributedCount{Items: 1, Bytes: 1},
			Undrained: AttributedCount{Items: 1, Bytes: 1},
		}, queue.Accounting("unknown"))
	})

	t.Run("recorder panic fences admission and stops the worker", func(t *testing.T) {
		var records atomic.Int32
		logs := &attributedTestLogger{LoggerInterface: logging.NewLogger(nil)}
		queue, err := NewAttributedQueue(context.Background(), AttributedQueueConfig{
			Limits: AttributedQueueLimits{Items: 2, Bytes: 16},
			Recorders: map[string]AttributedRecorder{"cell-a": AttributedRecorderFunc(func(context.Context, AttributedPayload) error {
				records.Add(1)
				panic("panic-secret-marker" + strings.Repeat("x", 8192))
			})},
			Logger: logs,
		})
		require.NoError(t, err)
		queue.Start()
		payload, err := NewAttributedPayload("cell-a", AttributedEvents, "/events/bulk", dtos.Metadata{SDKVersion: "payload-sdk-marker"}, []byte("one"), nil)
		require.NoError(t, err)
		require.NoError(t, queue.Stage(context.Background(), payload))
		select {
		case <-queue.cells["cell-a"].done:
		case <-time.After(2 * time.Second):
			t.Fatal("panicking cell worker did not exit")
		}
		output := logs.String()
		assert.Contains(t, output, `cell="cell-a"`)
		header, stack, found := strings.Cut(output, "\n")
		require.True(t, found, "panic diagnostic must contain a separate stack")
		assert.LessOrEqual(t, len(header), 1024)
		assert.LessOrEqual(t, len(stack), 4096)
		assert.LessOrEqual(t, len(output), 5121)
		assert.Contains(t, stack, "runtime/debug.Stack()")
		assert.Contains(t, stack, "AttributedRecorderFunc.Record", "the panicking recorder frame must survive")
		assert.Contains(t, stack, "(*AttributedQueue).run(", "the recorder caller frame must survive")
		assert.NotContains(t, output, "panic-secret-marker")
		assert.NotContains(t, output, "payload-sdk-marker")
		assert.Equal(t, int32(1), records.Load())
		require.ErrorIs(t, queue.Stage(context.Background(), attributedTestPayload(t, "cell-a", AttributedEvents, []byte("late"), nil)), ErrAttributedQueueClosed)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		require.ErrorIs(t, queue.Drain(ctx), ErrAttributedWorkerPanic)
		assert.Equal(t, int32(1), records.Load(), "a dead worker must not record later offers")
		assert.Equal(t, AttributedAccounting{
			Accepted:                AttributedCount{Items: 1, Bytes: 3},
			DroppedBeforeAcceptance: AttributedCount{Items: 1, Bytes: 4},
			Undrained:               AttributedCount{Items: 1, Bytes: 3},
		}, queue.Accounting("cell-a"))
	})

	t.Run("recorder panic freezes peer cancellation as undrained before drain", func(t *testing.T) {
		cellBStarted := make(chan struct{})
		logs := &attributedTestLogger{LoggerInterface: logging.NewLogger(nil)}
		queue, err := NewAttributedQueue(context.Background(), AttributedQueueConfig{
			Limits: AttributedQueueLimits{Items: 2, Bytes: 16},
			Recorders: map[string]AttributedRecorder{
				"cell-a": AttributedRecorderFunc(func(context.Context, AttributedPayload) error {
					panic("panic-secret-marker")
				}),
				"cell-b": AttributedRecorderFunc(func(ctx context.Context, _ AttributedPayload) error {
					close(cellBStarted)
					<-ctx.Done()
					return ctx.Err()
				}),
			},
			Logger: logs,
		})
		require.NoError(t, err)
		queue.Start()
		require.NoError(t, queue.Stage(context.Background(), attributedTestPayload(t, "cell-b", AttributedEvents, []byte("bb"), nil)))
		select {
		case <-cellBStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("peer recorder did not start")
		}
		require.NoError(t, queue.Stage(context.Background(), attributedTestPayload(t, "cell-a", AttributedEvents, []byte("a"), nil)))
		for _, cell := range []string{"cell-a", "cell-b"} {
			select {
			case <-queue.cells[cell].done:
			case <-time.After(2 * time.Second):
				t.Fatalf("%s worker did not exit after panic cancellation", cell)
			}
		}

		output := logs.String()
		assert.Contains(t, output, `cell="cell-a"`)
		assert.LessOrEqual(t, len(output), 5121)
		assert.NotContains(t, output, "panic-secret-marker")
		beforeDrain := queue.Accounting("cell-b")
		assert.Equal(t, AttributedCount{Items: 1, Bytes: 2}, beforeDrain.Accepted)
		assert.Equal(t, AttributedCount{Items: 1, Bytes: 2}, beforeDrain.Undrained, "peer cancellation must be frozen before the recorder can return")
		assert.Zero(t, beforeDrain.Rejected, "panic-induced peer cancellation is not a definitive rejection")

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		require.ErrorIs(t, queue.Drain(ctx), ErrAttributedWorkerPanic)
		assert.Equal(t, AttributedAccounting{
			Accepted:  AttributedCount{Items: 1, Bytes: 2},
			Undrained: AttributedCount{Items: 1, Bytes: 2},
		}, queue.Accounting("cell-b"))
		assert.Equal(t, AttributedAccounting{
			Accepted:  AttributedCount{Items: 1, Bytes: 1},
			Undrained: AttributedCount{Items: 1, Bytes: 1},
		}, queue.Accounting("cell-a"))
	})

	t.Run("concurrent drain has one fence and late work drops once", func(t *testing.T) {
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		queue, err := NewAttributedQueue(context.Background(), AttributedQueueConfig{
			Limits: AttributedQueueLimits{Items: 1, Bytes: 16},
			Recorders: map[string]AttributedRecorder{"cell-a": AttributedRecorderFunc(func(ctx context.Context, _ AttributedPayload) error {
				started <- struct{}{}
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})},
			Logger: logging.NewLogger(nil),
		})
		require.NoError(t, err)
		queue.Start()
		require.NoError(t, queue.Stage(context.Background(), attributedTestPayload(t, "cell-a", AttributedEvents, []byte("one"), nil)))
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("recorder did not start")
		}

		firstCtx, firstCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer firstCancel()
		firstDrain := make(chan error, 1)
		go func() { firstDrain <- queue.Drain(firstCtx) }()
		require.Eventually(t, func() bool {
			queue.mu.Lock()
			defer queue.mu.Unlock()
			return !queue.accepting
		}, 2*time.Second, time.Millisecond)

		secondCtx, secondCancel := context.WithCancel(context.Background())
		secondCancel()
		require.ErrorIs(t, queue.Drain(secondCtx), context.Canceled)
		close(release)
		select {
		case err := <-firstDrain:
			require.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("first drain did not finish")
		}
		require.ErrorIs(t, queue.Stage(context.Background(), attributedTestPayload(t, "cell-a", AttributedEvents, []byte("late"), nil)), ErrAttributedQueueClosed)
		assert.Equal(t, AttributedAccounting{
			Accepted:                AttributedCount{Items: 1, Bytes: 3},
			Forwarded:               AttributedCount{Items: 1, Bytes: 3},
			DroppedBeforeAcceptance: AttributedCount{Items: 1, Bytes: 4},
		}, queue.Accounting("cell-a"))
	})

	t.Run("parent cancellation rejects live offers after workers exit", func(t *testing.T) {
		process, err := NewProcessSubmissionAdmission(ProcessSubmissionLimits{Decode: 1, Staging: 1, QueueItems: 2, QueueBytes: 4})
		require.NoError(t, err)
		parent, cancel := context.WithCancel(context.Background())
		var records atomic.Int32
		queue, err := NewAttributedQueue(parent, AttributedQueueConfig{
			Limits:  AttributedQueueLimits{Items: 2, Bytes: 4},
			Process: process,
			Recorders: map[string]AttributedRecorder{"cell-a": AttributedRecorderFunc(func(context.Context, AttributedPayload) error {
				records.Add(1)
				return nil
			})},
			Logger: logging.NewLogger(nil),
		})
		require.NoError(t, err)
		queue.Start()
		cancel()
		select {
		case <-queue.cells["cell-a"].done:
		case <-time.After(2 * time.Second):
			t.Fatal("cell worker did not exit after parent cancellation")
		}

		stageErr := queue.Stage(context.Background(), attributedTestPayload(t, "cell-a", AttributedEvents, []byte("late"), nil))
		require.ErrorIs(t, stageErr, context.Canceled)
		assert.Zero(t, queue.Accounting("cell-a").Accepted)
		items, bytes := process.QueueUsage()
		assert.Zero(t, items)
		assert.Zero(t, bytes)
		drainAttributedQueue(t, queue)
		assert.Equal(t, AttributedAccounting{
			DroppedBeforeAcceptance: AttributedCount{Items: 1, Bytes: 4},
		}, queue.Accounting("cell-a"))
		items, bytes = process.QueueUsage()
		assert.Zero(t, items)
		assert.Zero(t, bytes)
		assert.Zero(t, records.Load())
	})

	t.Run("parent cancellation between entry check and enqueue drops the offer", func(t *testing.T) {
		process, err := NewProcessSubmissionAdmission(ProcessSubmissionLimits{Decode: 1, Staging: 1, QueueItems: 2, QueueBytes: 8})
		require.NoError(t, err)
		parent, cancel := context.WithCancel(context.Background())
		queue, err := NewAttributedQueue(parent, AttributedQueueConfig{
			Limits:  AttributedQueueLimits{Items: 2, Bytes: 8},
			Process: process,
			Recorders: map[string]AttributedRecorder{"cell-a": AttributedRecorderFunc(func(context.Context, AttributedPayload) error {
				return nil
			})},
			Logger: logging.NewLogger(nil),
		})
		require.NoError(t, err)
		queue.Start()
		gate := &attributedStageGateContext{
			Context: context.Background(),
			entered: make(chan struct{}),
			release: make(chan struct{}),
		}
		stageResult := make(chan error, 1)
		go func() {
			stageResult <- queue.Stage(gate, attributedTestPayload(t, "cell-a", AttributedEvents, []byte("late"), nil))
		}()
		select {
		case <-gate.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("Stage did not reach the offer context check")
		}
		cancel()
		select {
		case <-queue.cells["cell-a"].done:
		case <-time.After(2 * time.Second):
			t.Fatal("cell worker did not exit before Stage resumed")
		}
		close(gate.release)
		select {
		case stageErr := <-stageResult:
			require.ErrorIs(t, stageErr, context.Canceled)
		case <-time.After(2 * time.Second):
			t.Fatal("Stage did not finish after cancellation")
		}
		items, bytes := process.QueueUsage()
		assert.Zero(t, items)
		assert.Zero(t, bytes)
		assert.Equal(t, AttributedAccounting{
			DroppedBeforeAcceptance: AttributedCount{Items: 1, Bytes: 4},
		}, queue.Accounting("cell-a"))
		drainAttributedQueue(t, queue)
		items, bytes = process.QueueUsage()
		assert.Zero(t, items)
		assert.Zero(t, bytes)
		assert.Equal(t, AttributedAccounting{
			DroppedBeforeAcceptance: AttributedCount{Items: 1, Bytes: 4},
		}, queue.Accounting("cell-a"))
	})

	t.Run("offers accepted before parent cancellation remain exactly undrained", func(t *testing.T) {
		process, err := NewProcessSubmissionAdmission(ProcessSubmissionLimits{Decode: 1, Staging: 1, QueueItems: 3, QueueBytes: 8})
		require.NoError(t, err)
		parent, cancel := context.WithCancel(context.Background())
		started := make(chan struct{})
		queue, err := NewAttributedQueue(parent, AttributedQueueConfig{
			Limits:  AttributedQueueLimits{Items: 3, Bytes: 8},
			Process: process,
			Recorders: map[string]AttributedRecorder{"cell-a": AttributedRecorderFunc(func(ctx context.Context, _ AttributedPayload) error {
				close(started)
				<-ctx.Done()
				return ErrReceiverOutcomeUnknown
			})},
			Logger: logging.NewLogger(nil),
		})
		require.NoError(t, err)
		queue.Start()
		require.NoError(t, queue.Stage(context.Background(), attributedTestPayload(t, "cell-a", AttributedEvents, []byte("one"), nil)))
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("first recorder did not start")
		}
		require.NoError(t, queue.Stage(context.Background(), attributedTestPayload(t, "cell-a", AttributedEvents, []byte("four"), nil)))
		items, bytes := process.QueueUsage()
		assert.Equal(t, int64(2), items)
		assert.Equal(t, int64(7), bytes)
		cancel()
		select {
		case <-queue.cells["cell-a"].done:
		case <-time.After(2 * time.Second):
			t.Fatal("cell worker did not exit after cancellation")
		}
		drainAttributedQueue(t, queue)
		assert.Equal(t, AttributedAccounting{
			Accepted:  AttributedCount{Items: 2, Bytes: 7},
			Undrained: AttributedCount{Items: 2, Bytes: 7},
		}, queue.Accounting("cell-a"))
		items, bytes = process.QueueUsage()
		assert.Zero(t, items)
		assert.Zero(t, bytes)
	})

	t.Run("recorder parent cancellation remains undrained", func(t *testing.T) {
		process, err := NewProcessSubmissionAdmission(ProcessSubmissionLimits{Decode: 1, Staging: 1, QueueItems: 1, QueueBytes: 3})
		require.NoError(t, err)
		parent, cancel := context.WithCancel(context.Background())
		started := make(chan struct{})
		queue, err := NewAttributedQueue(parent, AttributedQueueConfig{
			Limits:  AttributedQueueLimits{Items: 1, Bytes: 3},
			Process: process,
			Recorders: map[string]AttributedRecorder{"cell-a": AttributedRecorderFunc(func(ctx context.Context, _ AttributedPayload) error {
				close(started)
				<-ctx.Done()
				return ctx.Err()
			})},
			Logger: logging.NewLogger(nil),
		})
		require.NoError(t, err)
		queue.Start()
		require.NoError(t, queue.Stage(context.Background(), attributedTestPayload(t, "cell-a", AttributedEvents, []byte("one"), nil)))
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("recorder did not start")
		}
		cancel()
		select {
		case <-queue.cells["cell-a"].done:
		case <-time.After(2 * time.Second):
			t.Fatal("cell worker did not exit after cancellation")
		}
		items, bytes := process.QueueUsage()
		assert.Zero(t, items, "cancelled recorder must release its process reservation before drain")
		assert.Zero(t, bytes, "cancelled recorder must release its process reservation before drain")
		drainAttributedQueue(t, queue)
		assert.Equal(t, AttributedAccounting{
			Accepted:  AttributedCount{Items: 1, Bytes: 3},
			Undrained: AttributedCount{Items: 1, Bytes: 3},
		}, queue.Accounting("cell-a"))
		items, bytes = process.QueueUsage()
		assert.Zero(t, items)
		assert.Zero(t, bytes)
	})

	t.Run("expired drain does not record queued undrained work later", func(t *testing.T) {
		started := make(chan struct{})
		cancelled := make(chan struct{})
		allowReturn := make(chan struct{})
		var records atomic.Int32
		queue, err := NewAttributedQueue(context.Background(), AttributedQueueConfig{
			Limits: AttributedQueueLimits{Items: 2, Bytes: 16},
			Recorders: map[string]AttributedRecorder{"cell-a": AttributedRecorderFunc(func(ctx context.Context, _ AttributedPayload) error {
				if records.Add(1) == 1 {
					close(started)
					<-ctx.Done()
					close(cancelled)
					<-allowReturn
					return ctx.Err()
				}
				return nil
			})},
			Logger: logging.NewLogger(nil),
		})
		require.NoError(t, err)
		queue.Start()
		require.NoError(t, queue.Stage(context.Background(), attributedTestPayload(t, "cell-a", AttributedEvents, []byte("a"), nil)))
		require.NoError(t, queue.Stage(context.Background(), attributedTestPayload(t, "cell-a", AttributedEvents, []byte("b"), nil)))
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("first recorder did not start")
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		require.ErrorIs(t, queue.Drain(ctx), context.Canceled)
		select {
		case <-cancelled:
		case <-time.After(2 * time.Second):
			t.Fatal("recorder did not observe queue cancellation")
		}
		joinCtx, joinCancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		joinErr := queue.Drain(joinCtx)
		joinCancel()
		close(allowReturn)
		require.ErrorIs(t, joinErr, context.DeadlineExceeded, "a later drain must wait for the non-cooperative recorder")
		joinedCtx, joinedCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer joinedCancel()
		require.ErrorIs(t, queue.Drain(joinedCtx), context.Canceled)
		select {
		case <-queue.cells["cell-a"].done:
		case <-time.After(2 * time.Second):
			t.Fatal("cell worker did not exit after drain expiry")
		}
		assert.Equal(t, int32(1), records.Load(), "no queued item may be recorded after the terminal snapshot")
		assert.Equal(t, AttributedAccounting{
			Accepted:  AttributedCount{Items: 2, Bytes: 2},
			Undrained: AttributedCount{Items: 2, Bytes: 2},
		}, queue.Accounting("cell-a"))
	})

	t.Run("offline telemetry drops without recorder or background reattempt", func(t *testing.T) {
		var records atomic.Int32
		queue, err := NewAttributedQueue(context.Background(), AttributedQueueConfig{
			Limits: AttributedQueueLimits{Items: 1, Bytes: 1024},
			Recorders: map[string]AttributedRecorder{"cell-a": AttributedRecorderFunc(func(context.Context, AttributedPayload) error {
				records.Add(1)
				return nil
			})},
			Offline: true,
			Logger:  logging.NewLogger(nil),
		})
		require.NoError(t, err)
		queue.Start()
		require.NoError(t, queue.Stage(context.Background(), attributedTestPayload(t, "cell-a", AttributedTelemetry, []byte("telemetry"), nil)))
		drainAttributedQueue(t, queue)
		assert.Zero(t, records.Load())
		assert.Equal(t, AttributedAccounting{
			DroppedBeforeAcceptance: AttributedCount{Items: 1, Bytes: 9},
		}, queue.Accounting("cell-a"))
	})
}

func TestAttributedQueueRejectionWarningSuppression(t *testing.T) {
	logs := &attributedTestLogger{LoggerInterface: logging.NewLogger(nil)}
	rejectionCell := "cell-rejection-" + string([]byte{0xff}) + "\nforged-cell=true-" + strings.Repeat("c", 256)
	path := "/events/bulk/" + string([]byte{0xff}) + "\nforged-path=true-" + strings.Repeat("p", 512)
	rejectionErr := &attributedTestRejectionError{message: "rejection-secret-marker " + string([]byte{0xff}) + strings.Repeat("x", 4096)}
	queue, err := NewAttributedQueue(context.Background(), AttributedQueueConfig{
		Limits: AttributedQueueLimits{Items: 256, Bytes: 8192},
		Recorders: map[string]AttributedRecorder{
			rejectionCell: AttributedRecorderFunc(func(context.Context, AttributedPayload) error {
				return rejectionErr
			}),
		},
		Logger: logs,
	})
	require.NoError(t, err)
	queue.Start()
	body := []byte("payload-body-marker")
	for i := 0; i < 201; i++ {
		payload, err := NewAttributedPayload(rejectionCell, AttributedEvents, path, dtos.Metadata{}, body, nil)
		require.NoError(t, err)
		require.NoError(t, queue.Stage(context.Background(), payload))
	}
	drainAttributedQueue(t, queue)

	warnings := logs.WarningEntries()
	require.Len(t, warnings, 3)
	assert.NotContains(t, warnings[0], "suppressed=")
	assert.Contains(t, warnings[1], "suppressed=100")
	assert.Contains(t, warnings[2], "suppressed=200")
	for _, warning := range warnings {
		assert.LessOrEqual(t, len(warning), attributedDiagnosticBytes)
		assert.True(t, utf8.ValidString(warning))
		assert.Contains(t, warning, "kind=events")
		assert.Contains(t, warning, "error_type=*tasks.attributedTestRejectionError")
		assert.NotContains(t, warning, "\nforged-", "quoted identifiers cannot forge log lines")
	}
	for _, marker := range []string{"rejection-secret-marker", "payload-body-marker", string([]byte{0xff})} {
		assert.NotContains(t, logs.String(), marker)
	}
	rejectedBytes := int64(201 * len(body))
	assert.Equal(t, AttributedAccounting{
		Accepted: AttributedCount{Items: 201, Bytes: rejectedBytes},
		Rejected: AttributedCount{Items: 201, Bytes: rejectedBytes},
	}, queue.Accounting(rejectionCell))
}

func TestAttributedQueueChangedRejectionTypeLogsImmediately(t *testing.T) {
	logs := &attributedTestLogger{LoggerInterface: logging.NewLogger(nil)}
	queue, err := NewAttributedQueue(context.Background(), AttributedQueueConfig{
		Limits: AttributedQueueLimits{Items: 2, Bytes: 16},
		Recorders: map[string]AttributedRecorder{
			"cell-a": AttributedRecorderFunc(func(_ context.Context, payload AttributedPayload) error {
				if string(payload.Body()) == "a" {
					return &attributedTestRejectionError{message: "initial-secret-marker"}
				}
				return errors.New("changed-type-secret-marker")
			}),
		},
		Logger: logs,
	})
	require.NoError(t, err)
	queue.Start()
	require.NoError(t, queue.Stage(context.Background(), attributedTestPayload(t, "cell-a", AttributedEvents, []byte("a"), nil)))
	require.NoError(t, queue.Stage(context.Background(), attributedTestPayload(t, "cell-a", AttributedEvents, []byte("b"), nil)))
	drainAttributedQueue(t, queue)

	warnings := logs.WarningEntries()
	require.Len(t, warnings, 2)
	assert.Contains(t, warnings[0], "error_type=*tasks.attributedTestRejectionError")
	assert.Contains(t, warnings[1], "error_type=*errors.errorString")
	assert.NotContains(t, warnings[1], "suppressed=")
	assert.NotContains(t, logs.String(), "initial-secret-marker")
	assert.NotContains(t, logs.String(), "changed-type-secret-marker")
	assert.Equal(t, AttributedCount{Items: 2, Bytes: 2}, queue.Accounting("cell-a").Rejected)
}

func TestAttributedQueueSuccessfulDeliveryRearmsRejectionWarning(t *testing.T) {
	logs := &attributedTestLogger{LoggerInterface: logging.NewLogger(nil)}
	rejectionErr := &attributedTestRejectionError{message: "rejection-secret-marker"}
	queue, err := NewAttributedQueue(context.Background(), AttributedQueueConfig{
		Limits: AttributedQueueLimits{Items: 4, Bytes: 16},
		Recorders: map[string]AttributedRecorder{
			"cell-a": AttributedRecorderFunc(func(_ context.Context, payload AttributedPayload) error {
				if string(payload.Body()) == "ok" {
					return nil
				}
				return rejectionErr
			}),
		},
		Logger: logs,
	})
	require.NoError(t, err)
	queue.Start()
	for _, body := range []string{"a", "b", "ok", "c"} {
		require.NoError(t, queue.Stage(context.Background(), attributedTestPayload(t, "cell-a", AttributedEvents, []byte(body), nil)))
	}
	drainAttributedQueue(t, queue)

	warnings := logs.WarningEntries()
	require.Len(t, warnings, 3)
	assert.Contains(t, warnings[0], "error_type=*tasks.attributedTestRejectionError")
	assert.Contains(t, warnings[1], "final suppressed_total=1", "the success flushes the one suppressed repeat")
	assert.Contains(t, warnings[2], "error_type=*tasks.attributedTestRejectionError")
	assert.NotContains(t, warnings[2], "suppressed=")
	assert.NotContains(t, logs.String(), "rejection-secret-marker")
	assert.Equal(t, AttributedAccounting{
		Accepted:  AttributedCount{Items: 4, Bytes: 5},
		Forwarded: AttributedCount{Items: 1, Bytes: 2},
		Rejected:  AttributedCount{Items: 3, Bytes: 3},
	}, queue.Accounting("cell-a"))
}

func runAttributedRejectionOutcomes(t *testing.T, outcomes []error) ([]string, AttributedAccounting) {
	t.Helper()
	logs := &attributedTestLogger{LoggerInterface: logging.NewLogger(nil)}
	var index atomic.Int32
	queue, err := NewAttributedQueue(context.Background(), AttributedQueueConfig{
		Limits: AttributedQueueLimits{Items: 512, Bytes: 65536},
		Recorders: map[string]AttributedRecorder{
			"cell-a": AttributedRecorderFunc(func(context.Context, AttributedPayload) error {
				return outcomes[int(index.Add(1))-1]
			}),
		},
		Logger: logs,
	})
	require.NoError(t, err)
	queue.Start()
	for range outcomes {
		require.NoError(t, queue.Stage(context.Background(), attributedTestPayload(t, "cell-a", AttributedEvents, []byte("body"), nil)))
	}
	drainAttributedQueue(t, queue)
	return logs.WarningEntries(), queue.Accounting("cell-a")
}

func TestAttributedQueueRejectionSuppressionFinalSummary(t *testing.T) {
	rejectionErr := &attributedTestRejectionError{message: "rejection-secret-marker"}
	repeat := func(count int, err error) []error {
		outcomes := make([]error, 0, count+1)
		for i := 0; i < count; i++ {
			outcomes = append(outcomes, err)
		}
		return outcomes
	}

	t.Run("success flushes the unreported tail", func(t *testing.T) {
		warnings, accounting := runAttributedRejectionOutcomes(t, append(repeat(150, rejectionErr), nil))
		require.Len(t, warnings, 3)
		assert.NotContains(t, warnings[0], "suppressed")
		assert.Contains(t, warnings[1], "suppressed=100")
		assert.Contains(t, warnings[2], "final suppressed_total=149")
		assert.Equal(t, int64(150), accounting.Rejected.Items)
		assert.Equal(t, int64(1), accounting.Forwarded.Items)
	})

	t.Run("identity change flushes the previous identity", func(t *testing.T) {
		outcomes := append(repeat(3, rejectionErr), errors.New("changed-type-secret-marker"))
		warnings, _ := runAttributedRejectionOutcomes(t, outcomes)
		require.Len(t, warnings, 3)
		assert.Contains(t, warnings[0], "error_type=*tasks.attributedTestRejectionError")
		assert.Contains(t, warnings[1], "final suppressed_total=2")
		assert.Contains(t, warnings[2], "error_type=*errors.errorString")
		assert.NotContains(t, warnings[2], "suppressed=")
	})

	t.Run("exact summary boundary does not duplicate", func(t *testing.T) {
		warnings, _ := runAttributedRejectionOutcomes(t, append(repeat(101, rejectionErr), nil))
		require.Len(t, warnings, 2)
		assert.Contains(t, warnings[1], "suppressed=100")
		assert.NotContains(t, warnings[1], "final")
	})
}

func TestAttributedTestLoggerCapturesEveryLevel(t *testing.T) {
	logs := &attributedTestLogger{LoggerInterface: logging.NewLogger(nil)}
	levels := []struct {
		name string
		log  func(...interface{})
	}{
		{name: "error", log: logs.Error},
		{name: "warning", log: logs.Warning},
		{name: "info", log: logs.Info},
		{name: "debug", log: logs.Debug},
		{name: "verbose", log: logs.Verbose},
	}
	for _, level := range levels {
		level.log("hostile-" + level.name + "-marker")
	}
	output := logs.String()
	for _, level := range levels {
		assert.Contains(t, output, "hostile-"+level.name+"-marker")
	}
	assert.Len(t, logs.WarningEntries(), 1, "warnings remain separately addressable")
}

func TestAttributedCoverageAccessorsAndConfiguration(t *testing.T) {
	require.Equal(t, "unknown", AttributedKind(99).String())
	require.Empty(t, boundedAttributedDiagnostic("diagnostic", 0))

	metadata := dtos.Metadata{SDKVersion: "go-1.2.3", MachineIP: "1.2.3.4", MachineName: "machine"}
	payload, err := NewAttributedPayload("cell-a", AttributedEvents, "/events/bulk", metadata, []byte("x"), nil)
	require.NoError(t, err)
	require.Equal(t, metadata, payload.Metadata())

	queue, err := NewAttributedQueue(context.Background(), AttributedQueueConfig{
		Limits:    AttributedQueueLimits{Items: 1, Bytes: 1},
		Recorders: map[string]AttributedRecorder{"cell-a": AttributedRecorderFunc(func(context.Context, AttributedPayload) error { return nil })},
	})
	require.NoError(t, err)
	require.NotNil(t, queue.logger, "a nil logger must use the default implementation")
	queue.Start()
	queue.Start()
	drainAttributedQueue(t, queue)
	queue.Start()
	require.NoError(t, queue.Drain(context.Background()), "a terminal queue drain must return its stored result")

	_, err = NewAttributedQueue(context.Background(), AttributedQueueConfig{
		Limits:    AttributedQueueLimits{Items: 1, Bytes: 1},
		Recorders: map[string]AttributedRecorder{"": AttributedRecorderFunc(func(context.Context, AttributedPayload) error { return nil })},
	})
	require.ErrorIs(t, err, ErrInvalidAttributedQueueConfig)
}

func TestAttributedQueueStageRejectionCoverage(t *testing.T) {
	process, err := NewProcessSubmissionAdmission(ProcessSubmissionLimits{
		Decode: 1, Staging: 1, QueueItems: 1, QueueBytes: 1,
	})
	require.NoError(t, err)
	reservation, err := process.reserveQueue(1, 1)
	require.NoError(t, err)
	defer reservation.release()

	queue, err := NewAttributedQueue(context.Background(), AttributedQueueConfig{
		Limits:    AttributedQueueLimits{Items: 1, Bytes: 16},
		Process:   process,
		Recorders: map[string]AttributedRecorder{"cell-a": AttributedRecorderFunc(func(context.Context, AttributedPayload) error { return nil })},
		Logger:    logging.NewLogger(nil),
	})
	require.NoError(t, err)

	invalid := attributedTestPayload(t, "cell-a", AttributedEvents, []byte("bad"), nil)
	invalid.path = ""
	require.ErrorIs(t, queue.Stage(context.Background(), invalid), ErrInvalidAttributedPayload)
	require.ErrorIs(t, queue.Stage(context.Background(), attributedTestPayload(t, "cell-a", AttributedEvents, []byte("x"), nil)), ErrQueueFull)
	require.Equal(t, AttributedCount{Items: 2, Bytes: 4}, queue.Accounting("cell-a").DroppedBeforeAcceptance)

	parent, cancelParent := context.WithCancel(context.Background())
	cancelParent()
	cancelledQueue, err := NewAttributedQueue(parent, AttributedQueueConfig{
		Limits:    AttributedQueueLimits{Items: 1, Bytes: 16},
		Process:   process,
		Recorders: map[string]AttributedRecorder{"cell-a": AttributedRecorderFunc(func(context.Context, AttributedPayload) error { return nil })},
		Logger:    logging.NewLogger(nil),
	})
	require.NoError(t, err)
	require.ErrorIs(t, cancelledQueue.Stage(context.Background(), attributedTestPayload(t, "cell-a", AttributedEvents, []byte("x"), nil)), context.Canceled)
	items, bytes := process.QueueUsage()
	require.Equal(t, int64(1), items)
	require.Equal(t, int64(1), bytes, "a failed process reservation must not change usage")

	drainAttributedQueue(t, queue)
	require.ErrorIs(t, queue.Stage(context.Background(), attributedTestPayload(t, "cell-a", AttributedEvents, []byte("late"), nil)), ErrAttributedQueueClosed)
	drainAttributedQueue(t, cancelledQueue)
}

func TestAttributedQueueConcurrentDrainJoin(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	queue, err := NewAttributedQueue(context.Background(), AttributedQueueConfig{
		Limits: AttributedQueueLimits{Items: 1, Bytes: 1},
		Recorders: map[string]AttributedRecorder{"cell-a": AttributedRecorderFunc(func(context.Context, AttributedPayload) error {
			close(started)
			<-release
			return nil
		})},
		Logger: logging.NewLogger(nil),
	})
	require.NoError(t, err)
	queue.Start()
	require.NoError(t, queue.Stage(context.Background(), attributedTestPayload(t, "cell-a", AttributedEvents, []byte("x"), nil)))
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("recorder did not start")
	}

	firstDrain := make(chan error, 1)
	go func() { firstDrain <- queue.Drain(context.Background()) }()
	require.Eventually(t, func() bool {
		queue.mu.Lock()
		defer queue.mu.Unlock()
		return queue.draining
	}, 2*time.Second, time.Millisecond)
	secondDrain := make(chan error, 1)
	secondCtx := &attributedDrainReadyContext{Context: context.Background(), ready: make(chan struct{})}
	go func() { secondDrain <- queue.Drain(secondCtx) }()
	select {
	case <-secondCtx.ready:
	case <-time.After(2 * time.Second):
		t.Fatal("second drain did not reach its join wait")
	}
	close(release)
	require.NoError(t, <-firstDrain)
	require.NoError(t, <-secondDrain, "a concurrent drain must return the terminal result after joining")
}

func TestAttributedQueueWorkerAndChannelFences(t *testing.T) {
	t.Run("worker admission fence closes staging", func(t *testing.T) {
		queue, err := NewAttributedQueue(context.Background(), AttributedQueueConfig{
			Limits:    AttributedQueueLimits{Items: 1, Bytes: 1},
			Recorders: map[string]AttributedRecorder{"cell-a": AttributedRecorderFunc(func(context.Context, AttributedPayload) error { return nil })},
			Logger:    logging.NewLogger(nil),
		})
		require.NoError(t, err)
		queue.admission.Lock()
		queue.workersAccepting = false
		queue.admission.Unlock()
		require.ErrorIs(t, queue.Stage(context.Background(), attributedTestPayload(t, "cell-a", AttributedEvents, []byte("x"), nil)), ErrAttributedQueueClosed)
		require.Equal(t, AttributedCount{Items: 1, Bytes: 1}, queue.Accounting("cell-a").DroppedBeforeAcceptance)
		drainAttributedQueue(t, queue)
	})

	t.Run("unavailable channel releases process reservation", func(t *testing.T) {
		process, err := NewProcessSubmissionAdmission(ProcessSubmissionLimits{
			Decode: 1, Staging: 1, QueueItems: 1, QueueBytes: 1,
		})
		require.NoError(t, err)
		queue, err := NewAttributedQueue(context.Background(), AttributedQueueConfig{
			Limits:    AttributedQueueLimits{Items: 1, Bytes: 1},
			Process:   process,
			Recorders: map[string]AttributedRecorder{"cell-a": AttributedRecorderFunc(func(context.Context, AttributedPayload) error { return nil })},
			Logger:    logging.NewLogger(nil),
		})
		require.NoError(t, err)
		queue.cells["cell-a"].queue = nil
		require.ErrorIs(t, queue.Stage(context.Background(), attributedTestPayload(t, "cell-a", AttributedEvents, []byte("x"), nil)), ErrQueueFull)
		items, bytes := process.QueueUsage()
		require.Zero(t, items)
		require.Zero(t, bytes)
		require.Equal(t, AttributedCount{Items: 1, Bytes: 1}, queue.Accounting("cell-a").DroppedBeforeAcceptance)
		drainAttributedQueue(t, queue)
	})
}

func TestAttributedQueueFinalizeIsIdempotent(t *testing.T) {
	queue, err := NewAttributedQueue(context.Background(), AttributedQueueConfig{
		Limits:    AttributedQueueLimits{Items: 1, Bytes: 1},
		Recorders: map[string]AttributedRecorder{"cell-a": AttributedRecorderFunc(func(context.Context, AttributedPayload) error { return nil })},
		Logger:    logging.NewLogger(nil),
	})
	require.NoError(t, err)
	drainAttributedQueue(t, queue)
	queue.finalize(errors.New("late terminal error"))
	require.NoError(t, queue.Drain(context.Background()), "a repeated finalize must preserve the original terminal result")
}

func attributedTestPayload(t *testing.T, cell string, kind AttributedKind, body []byte, pin AttributedPin) AttributedPayload {
	t.Helper()
	payload, err := NewAttributedPayload(cell, kind, "/events/bulk", dtos.Metadata{}, body, pin)
	require.NoError(t, err)
	return payload
}

func drainAttributedQueue(t *testing.T, queue *AttributedQueue) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	require.NoError(t, queue.Drain(ctx))
}

type attributedDrainReadyContext struct {
	context.Context
	ready chan struct{}
	once  sync.Once
}

func (c *attributedDrainReadyContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.ready) })
	return c.Context.Done()
}

type attributedStageGateContext struct {
	context.Context
	entered  chan struct{}
	release  chan struct{}
	signaled atomic.Bool
}

func (c *attributedStageGateContext) Err() error {
	if c.signaled.CompareAndSwap(false, true) {
		close(c.entered)
		<-c.release
	}
	return c.Context.Err()
}

type attributedTestPin struct {
	released atomic.Bool
	releases atomic.Int32
	err      error
}

func (p *attributedTestPin) Release() error {
	p.released.Store(true)
	p.releases.Add(1)
	return p.err
}

type attributedTestRejectionError struct {
	message string
}

func (e *attributedTestRejectionError) Error() string { return e.message }

type attributedTestLogger struct {
	logging.LoggerInterface
	mu           sync.Mutex
	entries      []string
	errorEntries []string
	warnings     []string
}

func (l *attributedTestLogger) Error(msg ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry := fmt.Sprint(msg...)
	l.entries = append(l.entries, entry)
	l.errorEntries = append(l.errorEntries, entry)
}

func (l *attributedTestLogger) Warning(msg ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry := fmt.Sprint(msg...)
	l.entries = append(l.entries, entry)
	l.warnings = append(l.warnings, entry)
}

func (l *attributedTestLogger) Info(msg ...interface{}) {
	l.record(msg...)
}

func (l *attributedTestLogger) Debug(msg ...interface{}) {
	l.record(msg...)
}

func (l *attributedTestLogger) Verbose(msg ...interface{}) {
	l.record(msg...)
}

func (l *attributedTestLogger) record(msg ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, fmt.Sprint(msg...))
}

func (l *attributedTestLogger) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.entries, "\n")
}

func (l *attributedTestLogger) WarningEntries() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.warnings...)
}
