package tasks

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-toolkit/v5/logging"
)

var (
	// ErrReceiverOutcomeUnknown marks a receiver call whose acknowledgement cannot be known.
	ErrReceiverOutcomeUnknown = errors.New("receiver outcome is unknown")
	// ErrAttributedQueueClosed rejects production after the terminal admission fence.
	ErrAttributedQueueClosed = errors.New("attributed queue is closed")
	// ErrAttributedWorkerPanic reports a terminal recorder panic owned by the queue.
	ErrAttributedWorkerPanic = errors.New("attributed recorder worker panicked")
	// ErrUnknownAttributedCell rejects a cell without an exact registered recorder.
	ErrUnknownAttributedCell = errors.New("attributed cell has no exact recorder")
	// ErrInvalidAttributedPayload reports an incomplete or unsupported attributed payload.
	ErrInvalidAttributedPayload = errors.New("invalid attributed payload")
	// ErrInvalidAttributedQueueConfig reports invalid queue limits or recorder registration.
	ErrInvalidAttributedQueueConfig = errors.New("invalid attributed queue configuration")
	// ErrAttributedPinRelease classifies a generation pin release failure without its cause text.
	ErrAttributedPinRelease = errors.New("attributed generation pin release failed")
)

const (
	attributedDiagnosticIdentifierBytes = 128
	attributedDiagnosticBytes           = 1024
	attributedRejectionSummaryInterval  = 100
	attributedPanicStackBytes           = 4096
	attributedPanicDiagnosticBytes      = attributedDiagnosticBytes + 1 + attributedPanicStackBytes
)

// AttributedKind identifies the submission class used for offline policy.
type AttributedKind int

const (
	// AttributedImpressions carries impressions or impression counts for one cell.
	AttributedImpressions AttributedKind = iota + 1
	// AttributedEvents carries events for one cell.
	AttributedEvents
	// AttributedTelemetry carries operational telemetry for one cell.
	AttributedTelemetry
)

// String returns the stable submission class name.
func (k AttributedKind) String() string {
	switch k {
	case AttributedImpressions:
		return "impressions"
	case AttributedEvents:
		return "events"
	case AttributedTelemetry:
		return "telemetry"
	default:
		return "unknown"
	}
}

// AttributedPin is the release-only generation ownership needed by submission materialization.
type AttributedPin interface {
	// Release releases the materialized payload's generation pin exactly once.
	Release() error
}

// AttributedPayload is one immutable, one-cell recorder batch.
type AttributedPayload struct {
	cellReference string
	kind          AttributedKind
	path          string
	metadata      dtos.Metadata
	body          []byte
}

// NewAttributedPayload copies staged bytes and releases the generation pin before queueing or recorder I/O.
func NewAttributedPayload(
	cell string,
	kind AttributedKind,
	path string,
	metadata dtos.Metadata,
	body []byte,
	pin AttributedPin,
) (AttributedPayload, error) {
	cloned := append([]byte(nil), body...)
	if pin != nil {
		if err := pin.Release(); err != nil {
			return AttributedPayload{}, fmt.Errorf("%w: %w", ErrAttributedPinRelease, err)
		}
	}
	if cell == "" || path == "" || kind.String() == "unknown" {
		return AttributedPayload{}, ErrInvalidAttributedPayload
	}
	return AttributedPayload{
		cellReference: cell,
		kind:          kind,
		path:          path,
		metadata:      metadata,
		body:          cloned,
	}, nil
}

// Cell returns the exact credential-resolved cell captured during materialization.
func (p AttributedPayload) Cell() string { return p.cellReference }

// Kind returns the submission class captured during materialization.
func (p AttributedPayload) Kind() AttributedKind { return p.kind }

// Path returns the single upstream recorder path captured during materialization.
func (p AttributedPayload) Path() string { return p.path }

// Metadata returns the SDK metadata captured during materialization.
func (p AttributedPayload) Metadata() dtos.Metadata { return p.metadata }

// Body returns a copy so a recorder cannot mutate the queued batch.
func (p AttributedPayload) Body() []byte {
	return append([]byte(nil), p.body...)
}

// Bytes returns the exact staged payload bytes used by all queue accounting.
func (p AttributedPayload) Bytes() int64 {
	return int64(len(p.body))
}

// AttributedRecorder records one immutable batch for its registered cell.
type AttributedRecorder interface {
	// Record delivers one immutable batch to its exact registered cell.
	Record(context.Context, AttributedPayload) error
}

// AttributedRecorderFunc adapts a function to an AttributedRecorder.
type AttributedRecorderFunc func(context.Context, AttributedPayload) error

// Record calls the adapted recorder function.
func (f AttributedRecorderFunc) Record(ctx context.Context, payload AttributedPayload) error {
	return f(ctx, payload)
}

// AttributedQueueLimits bounds accepted-active items and staged bytes independently for each cell.
type AttributedQueueLimits struct {
	// Items is the maximum accepted-active batches per cell.
	Items int64
	// Bytes is the maximum accepted-active staged bytes per cell.
	Bytes int64
}

// AttributedCount declares both item and staged-byte units.
type AttributedCount struct {
	// Items is the number of batches in this accounting class.
	Items int64
	// Bytes is the staged payload bytes in this accounting class.
	Bytes int64
}

// AttributedAccounting contains mutually exclusive terminal outcomes and cumulative accepted work.
type AttributedAccounting struct {
	// Accepted counts all batches accepted for delivery.
	Accepted AttributedCount
	// Forwarded counts acknowledged successful deliveries.
	Forwarded AttributedCount
	// Rejected counts definitive receiver rejections.
	Rejected AttributedCount
	// DroppedBeforeAcceptance counts offers that never entered accepted work.
	DroppedBeforeAcceptance AttributedCount
	// Undrained counts accepted work without a known terminal receiver outcome.
	Undrained AttributedCount
}

// AttributedQueueConfig configures independent cells and optional process-wide queued overlap.
type AttributedQueueConfig struct {
	// Limits configures independent per-cell accepted-active bounds.
	Limits AttributedQueueLimits
	// Process owns optional process-wide accepted queue reservations.
	Process *ProcessSubmissionAdmission
	// Recorders maps each exact cell reference to its only recorder.
	Recorders map[string]AttributedRecorder
	// Offline enables local telemetry drops without enqueue or retry.
	Offline bool
	// Logger receives terminal worker panic reports without payload bodies.
	Logger logging.LoggerInterface
}

type attributedQueueItem struct {
	payload     AttributedPayload
	reservation *processQueueReservation
}

type attributedRejectionIdentity struct {
	cellReference string
	kind          AttributedKind
	path          string
	errorType     string
}

type attributedCellQueue struct {
	recorder             AttributedRecorder
	queue                chan attributedQueueItem
	done                 chan struct{}
	active               AttributedCount
	accounting           AttributedAccounting
	reservations         map[*processQueueReservation]struct{}
	lastRejection        *attributedRejectionIdentity
	suppressedRejections int
}

// AttributedQueue owns one delivery goroutine and one bounded queue per configured cell.
// Drain closes admission, joins cell workers within its context, and freezes exact terminal accounting.
type AttributedQueue struct {
	ctx     context.Context
	cancel  context.CancelFunc
	limits  AttributedQueueLimits
	process *ProcessSubmissionAdmission
	offline bool
	logger  logging.LoggerInterface

	admission        sync.RWMutex
	workersAccepting bool

	mu          sync.Mutex
	cells       map[string]*attributedCellQueue
	started     bool
	accepting   bool
	draining    bool
	drainDone   chan struct{}
	final       bool
	terminalErr error
}

// NewAttributedQueue validates configuration and captures each exact cell recorder without starting workers.
func NewAttributedQueue(ctx context.Context, config AttributedQueueConfig) (*AttributedQueue, error) {
	maxInt := int64(^uint(0) >> 1)
	if config.Limits.Items <= 0 || config.Limits.Items > maxInt || config.Limits.Bytes <= 0 {
		return nil, ErrInvalidAttributedQueueConfig
	}
	logger := config.Logger
	if logger == nil {
		logger = logging.NewLogger(nil)
	}
	queueCtx, cancel := context.WithCancel(ctx)
	queue := &AttributedQueue{
		ctx:              queueCtx,
		cancel:           cancel,
		limits:           config.Limits,
		process:          config.Process,
		offline:          config.Offline,
		logger:           logger,
		cells:            make(map[string]*attributedCellQueue, len(config.Recorders)),
		accepting:        true,
		workersAccepting: true,
		drainDone:        make(chan struct{}),
	}
	for cell, recorder := range config.Recorders {
		if cell == "" || recorder == nil {
			cancel()
			return nil, ErrInvalidAttributedQueueConfig
		}
		queue.cells[cell] = &attributedCellQueue{
			recorder:     recorder,
			queue:        make(chan attributedQueueItem, int(config.Limits.Items)),
			done:         make(chan struct{}),
			reservations: make(map[*processQueueReservation]struct{}),
		}
	}
	return queue, nil
}

// Start launches one owned delivery worker per exact cell. Repeated calls are no-ops.
func (q *AttributedQueue) Start() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.started || !q.accepting {
		return
	}
	q.started = true
	for cellReference, cell := range q.cells {
		go q.run(cellReference, cell)
	}
}

func (q *AttributedQueue) run(cellReference string, cell *attributedCellQueue) {
	defer func() {
		q.admission.Lock()
		q.workersAccepting = false
		q.admission.Unlock()
		close(cell.done)
	}()
	defer func() {
		if recovered := recover(); recovered != nil {
			header := boundedAttributedDiagnostic(fmt.Sprintf(
				"attributed queue goroutine panic cell=%q panic_type=%T",
				boundedAttributedDiagnostic(cellReference, attributedDiagnosticIdentifierBytes),
				recovered,
			), attributedDiagnosticBytes)
			stack := boundedAttributedDiagnostic(string(debug.Stack()), attributedPanicStackBytes)
			message := boundedAttributedDiagnostic(header+"\n"+stack, attributedPanicDiagnosticBytes)
			q.logger.Error(message)
			q.finalize(ErrAttributedWorkerPanic)
		}
	}()
	for {
		select {
		case <-q.ctx.Done():
			return
		case item, open := <-cell.queue:
			if !open || q.ctx.Err() != nil {
				return
			}
			err := cell.recorder.Record(q.ctx, item.payload)
			q.finish(cellReference, cell, item, err)
		}
	}
}

func boundedAttributedDiagnostic(value string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	value = strings.ToValidUTF8(value, "\uFFFD")
	if len(value) <= maxBytes {
		return value
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut]
}

// pendingRejectionSummary reports the remembered identity and its suppressed total when the
// periodic summaries have not covered them yet. Callers hold q.mu.
func pendingRejectionSummary(cell *attributedCellQueue) (*attributedRejectionIdentity, int) {
	if cell.lastRejection == nil || cell.suppressedRejections%attributedRejectionSummaryInterval == 0 {
		return nil, 0
	}
	previous := *cell.lastRejection
	return &previous, cell.suppressedRejections
}

func (q *AttributedQueue) finish(cellReference string, cell *attributedCellQueue, item attributedQueueItem, err error) {
	identity := attributedRejectionIdentity{}
	if err != nil {
		identity = attributedRejectionIdentity{
			cellReference: boundedAttributedDiagnostic(cellReference, attributedDiagnosticIdentifierBytes),
			kind:          item.payload.Kind(),
			path:          boundedAttributedDiagnostic(item.payload.Path(), attributedDiagnosticIdentifierBytes),
			errorType:     fmt.Sprintf("%T", err),
		}
	}

	q.mu.Lock()
	if q.final {
		q.mu.Unlock()
		return
	}
	if errors.Is(err, ErrReceiverOutcomeUnknown) || (q.ctx.Err() != nil && errors.Is(err, q.ctx.Err())) {
		item.reservation.release()
		delete(cell.reservations, item.reservation)
		q.mu.Unlock()
		return
	}
	cell.active.Items--
	cell.active.Bytes -= item.payload.Bytes()
	suppressed := 0
	var flush *attributedRejectionIdentity
	flushSuppressed := 0
	if err != nil {
		cell.accounting.Rejected.Items++
		cell.accounting.Rejected.Bytes += item.payload.Bytes()
		if cell.lastRejection != nil && *cell.lastRejection == identity {
			cell.suppressedRejections++
		} else {
			flush, flushSuppressed = pendingRejectionSummary(cell)
			cell.lastRejection = &identity
			cell.suppressedRejections = 0
		}
		suppressed = cell.suppressedRejections
	} else {
		cell.accounting.Forwarded.Items++
		cell.accounting.Forwarded.Bytes += item.payload.Bytes()
		flush, flushSuppressed = pendingRejectionSummary(cell)
		cell.lastRejection = nil
		cell.suppressedRejections = 0
	}
	item.reservation.release()
	delete(cell.reservations, item.reservation)
	q.mu.Unlock()
	if flush != nil {
		message := fmt.Sprintf(
			"attributed recorder rejection final suppressed_total=%d cell=%q kind=%s path=%q error_type=%s",
			flushSuppressed,
			flush.cellReference,
			flush.kind.String(),
			flush.path,
			flush.errorType,
		)
		q.logger.Warning(boundedAttributedDiagnostic(message, attributedDiagnosticBytes))
	}
	if err != nil && (suppressed == 0 || suppressed%attributedRejectionSummaryInterval == 0) {
		summary := ""
		if suppressed > 0 {
			summary = fmt.Sprintf("suppressed=%d ", suppressed)
		}
		message := fmt.Sprintf(
			"attributed recorder rejection %scell=%q kind=%s path=%q error_type=%s",
			summary,
			identity.cellReference,
			identity.kind.String(),
			identity.path,
			identity.errorType,
		)
		q.logger.Warning(boundedAttributedDiagnostic(message, attributedDiagnosticBytes))
	}
}

// Stage admits one immutable batch or accounts it once as dropped before acceptance.
func (q *AttributedQueue) Stage(ctx context.Context, payload AttributedPayload) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	cell, ok := q.cells[payload.cellReference]
	if !ok {
		return ErrUnknownAttributedCell
	}
	if !q.accepting {
		q.drop(cell, payload)
		return ErrAttributedQueueClosed
	}
	if err := q.ctx.Err(); err != nil {
		q.drop(cell, payload)
		return err
	}
	if err := ctx.Err(); err != nil {
		q.drop(cell, payload)
		return err
	}
	if q.offline && payload.kind == AttributedTelemetry {
		q.drop(cell, payload)
		return nil
	}
	if payload.kind.String() == "unknown" || payload.path == "" {
		q.drop(cell, payload)
		return ErrInvalidAttributedPayload
	}
	if cell.active.Items >= q.limits.Items || payload.Bytes() > q.limits.Bytes-cell.active.Bytes {
		q.drop(cell, payload)
		return ErrQueueFull
	}
	var reservation *processQueueReservation
	if q.process != nil {
		var err error
		reservation, err = q.process.reserveQueue(1, payload.Bytes())
		if err != nil {
			q.drop(cell, payload)
			return err
		}
	}
	item := attributedQueueItem{payload: payload, reservation: reservation}
	q.admission.RLock()
	defer q.admission.RUnlock()
	if !q.workersAccepting {
		reservation.release()
		q.drop(cell, payload)
		if err := q.ctx.Err(); err != nil {
			return err
		}
		return ErrAttributedQueueClosed
	}
	select {
	case cell.queue <- item:
		cell.active.Items++
		cell.active.Bytes += payload.Bytes()
		cell.accounting.Accepted.Items++
		cell.accounting.Accepted.Bytes += payload.Bytes()
		cell.reservations[reservation] = struct{}{}
		return nil
	default:
		reservation.release()
		q.drop(cell, payload)
		return ErrQueueFull
	}
}

func (q *AttributedQueue) drop(cell *attributedCellQueue, payload AttributedPayload) {
	cell.accounting.DroppedBeforeAcceptance.Items++
	cell.accounting.DroppedBeforeAcceptance.Bytes += payload.Bytes()
}

// Accounting returns a consistent terminal or in-progress snapshot for one exact cell.
func (q *AttributedQueue) Accounting(cellReference string) AttributedAccounting {
	q.mu.Lock()
	defer q.mu.Unlock()
	cell, ok := q.cells[cellReference]
	if !ok {
		return AttributedAccounting{}
	}
	return cell.accounting
}

// Drain closes admission and all cell queues, then waits for each independent worker within ctx.
// A later call after expiry retains frozen accounting but can join already-started workers.
func (q *AttributedQueue) Drain(ctx context.Context) error {
	q.mu.Lock()
	if q.final {
		q.mu.Unlock()
		return q.terminalResult(ctx)
	}
	if q.draining {
		done := q.drainDone
		q.mu.Unlock()
		select {
		case <-done:
			return q.terminalResult(ctx)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	q.draining = true
	q.accepting = false
	started := q.started
	if started {
		for _, cell := range q.cells {
			close(cell.queue)
		}
	}
	q.mu.Unlock()

	if started {
		for _, cell := range q.cells {
			select {
			case <-cell.done:
			case <-ctx.Done():
				q.finalize(ctx.Err())
				return ctx.Err()
			}
		}
	}
	q.finalize(nil)
	return q.terminalResult(ctx)
}

func (q *AttributedQueue) terminalResult(ctx context.Context) error {
	q.mu.Lock()
	started := q.started
	terminalErr := q.terminalErr
	q.mu.Unlock()
	if started {
		for _, cell := range q.cells {
			select {
			case <-cell.done:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	return terminalErr
}

func (q *AttributedQueue) finalize(err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.final {
		return
	}
	q.accepting = false
	q.final = true
	if q.terminalErr == nil {
		q.terminalErr = err
	}
	defer close(q.drainDone)
	for _, cell := range q.cells {
		cell.accounting.Undrained.Items += cell.active.Items
		cell.accounting.Undrained.Bytes += cell.active.Bytes
		cell.active = AttributedCount{}
		for reservation := range cell.reservations {
			reservation.release()
			delete(cell.reservations, reservation)
		}
	}
	q.cancel()
}
