package tasks

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/splitio/go-split-commons/v10/tasks"
	"github.com/splitio/go-toolkit/v5/asynctask"
	"github.com/splitio/go-toolkit/v5/logging"
	gtSync "github.com/splitio/go-toolkit/v5/sync"
	"github.com/splitio/go-toolkit/v5/workerpool"
)

// Right now, proxy mode has impressions, events & telemetry refresh rate properties. It's not really clear whether they add value or not
// to have such behaviour, but in order to not break everything now, we'll try to maintain that behavior.
// In order to do so, we're replacing the prevoius struct with multiple nested maps for 2 channels.
// An explicit one, which will capture incoming data from POST requests and an implicit one managed by a worker pool which will have N goroutines
// blocked there waiting for data to be pushed into so that they can post it to our BE.
// An async task will periodically flush the queue, by moving those elements into the worker pool's one. (we're using pointers
// the cost of copying those structs everywhere).
// The worker pool now defines the level of concurrency when posting data
// The size of the incoming  & worker pool channels, define the amount of impression posts that can be kept in memory

// ErrQueueFull is returned when attempting to add data to a full queue
var ErrQueueFull = errors.New("queue is full, data not pushed")

// DeferredRecordingTask defines the interface for a task that accepts POSTs and submits them asyncrhonously
type DeferredRecordingTask interface {
	Stage(rawData interface{}) error
	tasks.Task
}

// WorkerFactory defines the signature of a function for instantiating workers
type WorkerFactory = func() workerpool.Worker

type genericQueue = chan interface{}

// DeferredRecordingTaskImpl is in charge of fetching impressions from the queue and posting them to the Split server BE
type DeferredRecordingTaskImpl struct {
	logger          logging.LoggerInterface
	task            *asynctask.AsyncTask
	drainInProgress *gtSync.AtomicBool
	pool            *workerpool.WorkerAdmin
	queue           genericQueue
	mutex           sync.Mutex
	accepted        uint64
	succeeded       uint64
	rejected        uint64
}

type deferredWorker struct {
	workerpool.Worker
	succeeded *uint64
}

func (w *deferredWorker) DoWork(message interface{}) error {
	err := w.Worker.DoWork(message)
	if err == nil {
		atomic.AddUint64(w.succeeded, 1)
	}
	return err
}

func newDeferredFlushTask(logger logging.LoggerInterface, wfactory WorkerFactory, period int, queueSize int, threads int) *DeferredRecordingTaskImpl {
	t := &DeferredRecordingTaskImpl{
		logger:          logger,
		drainInProgress: gtSync.NewAtomicBool(false),
		pool:            workerpool.NewWorkerAdmin(queueSize, logger),
		queue:           make(genericQueue, queueSize),
	}
	t.task = asynctask.NewAsyncTask("impressions-recorder", func(logging.LoggerInterface) error {
		t.flush()
		return nil
	}, period, nil, nil, logger)

	for i := 0; i < threads; i++ {
		worker := wfactory()
		if worker == nil {
			t.pool.AddWorker(nil)
			continue
		}
		t.pool.AddWorker(&deferredWorker{Worker: worker, succeeded: &t.succeeded})
	}

	return t
}

func (t *DeferredRecordingTaskImpl) flush() {
	if !t.drainInProgress.TestAndSet() {
		t.logger.Warning("Impressions flush requested while another one is in progress. Ignoring.")
		return
	}
	defer t.drainInProgress.Unset()

	t.mutex.Lock()
	defer t.mutex.Unlock()
	for len(t.queue) > 0 {
		message := <-t.queue
		if t.pool.QueueMessage(message) {
			continue
		}
		if message == nil {
			return
		}

		pending := len(t.queue)
		t.queue <- message
		for i := 0; i < pending; i++ {
			t.queue <- <-t.queue
		}
		rejected := atomic.AddUint64(&t.rejected, 1)
		t.logger.Warning(fmt.Sprintf("Deferred recording worker queue is full; cumulative rejected batches: %d", rejected))
		return
	}
}

// Flush drains accepted work until it is confirmed or ctx expires.
func (t *DeferredRecordingTaskImpl) Flush(ctx context.Context) {
	_ = t.task.Stop(true)
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()

	for atomic.LoadUint64(&t.accepted) != atomic.LoadUint64(&t.succeeded) {
		select {
		case <-ctx.Done():
			t.logUnconfirmed()
			t.stopWorkers(ctx)
			return
		default:
		}

		t.flush()
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	t.stopWorkers(ctx)
}

func (t *DeferredRecordingTaskImpl) logUnconfirmed() {
	unconfirmed := atomic.LoadUint64(&t.accepted) - atomic.LoadUint64(&t.succeeded)
	if unconfirmed > 0 {
		t.logger.Warning(fmt.Sprintf("Deferred recording flush deadline reached; accepted but unconfirmed batches: %d", unconfirmed))
	}
}

func (t *DeferredRecordingTaskImpl) stopWorkers(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		_ = t.pool.StopAll(true)
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// Stage queues impressions to be sent when the timer expires or the queue is filled.
func (t *DeferredRecordingTaskImpl) Stage(data interface{}) error {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	select {
	case t.queue <- data:
		atomic.AddUint64(&t.accepted, 1)
	default:
		return ErrQueueFull
	}

	if len(t.queue) == cap(t.queue) { // The queue has become full with this new element we added
		t.task.WakeUp()
	}
	return nil
}

// Start starts the flushing task
func (t *DeferredRecordingTaskImpl) Start() {
	t.task.Start()
}

// Stop stops the flushing task
func (t *DeferredRecordingTaskImpl) Stop(blocking bool) error {
	return t.task.Stop(blocking)
}

// IsRunning returns whether the task is running
func (t *DeferredRecordingTaskImpl) IsRunning() bool {
	return t.task.IsRunning()
}

var _ DeferredRecordingTask = (*DeferredRecordingTaskImpl)(nil)
