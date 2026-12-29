package tasks

import (
	"context"
	"errors"
	"sync"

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

var (
	// ErrProcessSubmissionOverloaded reports that all decode or staging slots are occupied.
	ErrProcessSubmissionOverloaded = errors.New("process submission capacity is full")
	// ErrInvalidProcessSubmissionLimits reports a non-positive process submission bound.
	ErrInvalidProcessSubmissionLimits = errors.New("process submission limits must be positive")
)

// ProcessSubmissionLimits bounds decode, staging, and accepted queued overlap across cells.
type ProcessSubmissionLimits struct {
	// Decode bounds concurrent request decode slots.
	Decode int
	// Staging bounds concurrent immutable payload staging slots.
	Staging int
	// QueueItems bounds accepted queued batches across all cells.
	QueueItems int64
	// QueueBytes bounds accepted queued payload bytes across all cells.
	QueueBytes int64
}

// ProcessSubmissionAdmission owns process-wide submission reservations. It starts no goroutines.
type ProcessSubmissionAdmission struct {
	limits  ProcessSubmissionLimits
	decode  chan struct{}
	staging chan struct{}

	mu         sync.Mutex
	queueItems int64
	queueBytes int64
}

// NewProcessSubmissionAdmission validates and constructs independent process bounds.
func NewProcessSubmissionAdmission(limits ProcessSubmissionLimits) (*ProcessSubmissionAdmission, error) {
	if limits.Decode <= 0 || limits.Staging <= 0 || limits.QueueItems <= 0 || limits.QueueBytes <= 0 {
		return nil, ErrInvalidProcessSubmissionLimits
	}
	return &ProcessSubmissionAdmission{
		limits:  limits,
		decode:  make(chan struct{}, limits.Decode),
		staging: make(chan struct{}, limits.Staging),
	}, nil
}

// AcquireDecode reserves one process decode slot without waiting for another request.
func (a *ProcessSubmissionAdmission) AcquireDecode(ctx context.Context) (func(), error) {
	return acquireProcessSlot(ctx, a.decode)
}

// AcquireStaging reserves one process staging slot without waiting for another request.
func (a *ProcessSubmissionAdmission) AcquireStaging(ctx context.Context) (func(), error) {
	return acquireProcessSlot(ctx, a.staging)
}

func acquireProcessSlot(ctx context.Context, slots chan struct{}) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case slots <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-slots }) }, nil
	default:
		return nil, ErrProcessSubmissionOverloaded
	}
}

// QueueUsage returns the exact process-wide accepted item and staged-byte reservations.
func (a *ProcessSubmissionAdmission) QueueUsage() (int64, int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.queueItems, a.queueBytes
}

func (a *ProcessSubmissionAdmission) reserveQueue(items, bytes int64) (*processQueueReservation, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if items > a.limits.QueueItems-a.queueItems || bytes > a.limits.QueueBytes-a.queueBytes {
		return nil, ErrQueueFull
	}
	a.queueItems += items
	a.queueBytes += bytes
	return &processQueueReservation{owner: a, items: items, bytes: bytes}, nil
}

type processQueueReservation struct {
	owner *ProcessSubmissionAdmission
	items int64
	bytes int64
	once  sync.Once
}

func (r *processQueueReservation) release() {
	if r == nil {
		return
	}
	r.once.Do(func() {
		r.owner.mu.Lock()
		r.owner.queueItems -= r.items
		r.owner.queueBytes -= r.bytes
		r.owner.mu.Unlock()
	})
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
}

func newDeferredFlushTask(logger logging.LoggerInterface, wfactory WorkerFactory, period int, queueSize int, threads int) *DeferredRecordingTaskImpl {
	drainFlag := gtSync.NewAtomicBool(false)
	queue := make(genericQueue, queueSize)
	pool := workerpool.NewWorkerAdmin(queueSize, logger)
	trigger := func(loger logging.LoggerInterface) error {
		if !drainFlag.TestAndSet() {
			logger.Warning("Impressions flush requested while another one is in progress. Ignoring.")
			return nil
		}
		defer drainFlag.Unset() // clear the flag after we're done
		for len(queue) > 0 {
			pool.QueueMessage(<-queue)
		}
		return nil
	}

	for i := 0; i < threads; i++ {
		pool.AddWorker(wfactory())
	}

	return &DeferredRecordingTaskImpl{
		logger:          logger,
		task:            asynctask.NewAsyncTask("impressions-recorder", trigger, period, nil, nil, logger),
		drainInProgress: drainFlag,
		pool:            pool,
		queue:           queue,
	}
}

// Stage queues impressions to be sent when the timer expires or the queue is filled.
func (t *DeferredRecordingTaskImpl) Stage(data interface{}) error {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	select {
	case t.queue <- data:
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
