package tasks

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/go-toolkit/v5/workerpool"
)

type deferredWarningLogger struct {
	logging.LoggerInterface
	mutex    sync.Mutex
	warnings []string
}

func newDeferredWarningLogger() *deferredWarningLogger {
	return &deferredWarningLogger{
		LoggerInterface: logging.NewLogger(&logging.LoggerOptions{LogLevel: logging.LevelNone}),
	}
}

func (l *deferredWarningLogger) Warning(msg ...interface{}) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	l.warnings = append(l.warnings, fmt.Sprint(msg...))
}

func (l *deferredWarningLogger) snapshot() []string {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	return append([]string(nil), l.warnings...)
}

type deferredChannelWorker struct {
	name      string
	started   chan string
	release   chan struct{}
	cleanedUp chan struct{}
}

func (w *deferredChannelWorker) Name() string { return w.name }

func (w *deferredChannelWorker) DoWork(message interface{}) error {
	w.started <- message.(string)
	if w.release != nil {
		<-w.release
	}
	return nil
}

func (w *deferredChannelWorker) OnError(error) {}

func (w *deferredChannelWorker) Cleanup() error {
	close(w.cleanedUp)
	return nil
}

func (w *deferredChannelWorker) FailureTime() int64 { return 0 }

func stopDeferredPoolWithin(t *testing.T, task *DeferredRecordingTaskImpl) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		_ = task.pool.StopAll(true)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Error("timed out waiting for deferred workers to stop")
	}
}

func TestDeferredFlushRestoresRejectedBatchStopsAndLogs(t *testing.T) {
	logger := newDeferredWarningLogger()
	task := newDeferredFlushTask(logger, nil, 60, 3, 0)
	for _, queued := range []string{"already-queued-1", "already-queued-2"} {
		if !task.pool.QueueMessage(queued) {
			t.Fatalf("failed to fill worker pool with %q", queued)
		}
	}

	transferred := "transferred-payload"
	rejected := "rejected-user-private-data"
	later := "later-payload"
	for _, batch := range []string{transferred, rejected, later} {
		if err := task.Stage(batch); err != nil {
			t.Fatalf("Stage(%q) returned error: %v", batch, err)
		}
	}

	task.flush()

	if got := task.pool.QueueSize(); got != 3 {
		t.Fatalf("worker pool size = %d, want 3 after one successful transfer", got)
	}
	if got := len(task.queue); got != 2 {
		t.Fatalf("incoming queue length = %d, want rejected and later batches to remain", got)
	}
	if got := (<-task.queue).(string); got != rejected {
		t.Errorf("first restored batch = %q, want rejected batch %q", got, rejected)
	}
	if got := (<-task.queue).(string); got != later {
		t.Errorf("second restored batch = %q, want later batch %q", got, later)
	}

	warnings := logger.snapshot()
	if len(warnings) != 1 {
		t.Fatalf("warning count = %d, want exactly one full-queue warning: %v", len(warnings), warnings)
	}
	warning := strings.ToLower(warnings[0])
	if !strings.Contains(warning, "full") || !strings.Contains(warning, "1") {
		t.Errorf("full-queue warning does not contain the event and count 1: %q", warnings[0])
	}
	for _, privateData := range []string{transferred, rejected, later, "user-private-data"} {
		if strings.Contains(warnings[0], privateData) {
			t.Errorf("full-queue warning exposes payload or user data %q: %q", privateData, warnings[0])
		}
	}
}

func TestDeferredFlushOnShutdownDeliversAcceptedBatch(t *testing.T) {
	logger := newDeferredWarningLogger()
	worker := &deferredChannelWorker{
		name:      "deferred-success-worker",
		started:   make(chan string, 1),
		cleanedUp: make(chan struct{}),
	}
	task := newDeferredFlushTask(logger, func() workerpool.Worker { return worker }, 60, 2, 1)
	t.Cleanup(func() { stopDeferredPoolWithin(t, task) })

	const batch = "accepted-user-private-data"
	if err := task.Stage(batch); err != nil {
		t.Fatalf("Stage returned error: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	task.Flush(ctx)

	accepted := atomic.LoadUint64(&task.accepted)
	succeeded := atomic.LoadUint64(&task.succeeded)
	if accepted != 1 || succeeded != 1 {
		t.Errorf("accepted = %d, succeeded = %d, want accepted == succeeded == 1", accepted, succeeded)
	}
	select {
	case got := <-worker.started:
		if got != batch {
			t.Errorf("delivered batch = %q, want %q", got, batch)
		}
	default:
		t.Fatal("Flush returned without delivering the accepted batch")
	}
	if ctx.Err() != nil {
		t.Errorf("successful Flush waited for the context deadline: %v", ctx.Err())
	}
	select {
	case <-worker.cleanedUp:
	default:
		t.Error("Flush returned before joining the successful worker")
	}
	for _, warning := range logger.snapshot() {
		if strings.Contains(strings.ToLower(warning), "unconfirmed") {
			t.Errorf("successful Flush logged residue despite accepted == succeeded: %q", warning)
		}
	}
}

func TestDeferredFlushOnDeadlineLeavesAndLogsUndeliveredCount(t *testing.T) {
	logger := newDeferredWarningLogger()
	worker := &deferredChannelWorker{
		name:      "deferred-blocked-worker",
		started:   make(chan string, 2),
		release:   make(chan struct{}),
		cleanedUp: make(chan struct{}),
	}
	task := newDeferredFlushTask(logger, func() workerpool.Worker { return worker }, 60, 2, 1)
	var releaseOnce sync.Once
	releaseWorker := func() { releaseOnce.Do(func() { close(worker.release) }) }
	t.Cleanup(func() {
		releaseWorker()
		stopDeferredPoolWithin(t, task)
	})

	const first = "first-user-private-data"
	const second = "second-user-private-data"
	for _, batch := range []string{first, second} {
		if err := task.Stage(batch); err != nil {
			t.Fatalf("Stage(%q) returned error: %v", batch, err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	flushDone := make(chan struct{})
	go func() {
		task.Flush(ctx)
		close(flushDone)
	}()

	select {
	case got := <-worker.started:
		if got != first {
			t.Errorf("blocked batch = %q, want first accepted batch %q", got, first)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the first accepted batch to block in DoWork")
	}
	select {
	case <-flushDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Flush to observe its context deadline")
	}

	if got := task.pool.QueueSize(); got != 1 {
		t.Errorf("worker pool queue length at deadline = %d, want second batch still queued", got)
	}
	var residueWarnings []string
	for _, warning := range logger.snapshot() {
		if strings.Contains(strings.ToLower(warning), "unconfirmed") {
			residueWarnings = append(residueWarnings, warning)
		}
	}
	if len(residueWarnings) != 1 {
		t.Fatalf("residue warning count = %d, want exactly one: %v", len(residueWarnings), residueWarnings)
	}
	if !strings.Contains(residueWarnings[0], "2") {
		t.Errorf("residue warning = %q, want exactly 2 accepted but unconfirmed batches", residueWarnings[0])
	}
	for _, privateData := range []string{first, second, "user-private-data"} {
		if strings.Contains(residueWarnings[0], privateData) {
			t.Errorf("residue warning exposes payload or user data %q: %q", privateData, residueWarnings[0])
		}
	}

	releaseWorker()
	select {
	case <-worker.cleanedUp:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the released worker to clean up")
	}
}
