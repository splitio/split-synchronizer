package impressionlistener

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"runtime/debug"
	"sync"
	"time"

	"github.com/splitio/go-split-commons/v10/dtos"
)

// ErrInvalidQueueSize is returned when attemptingn to construct a listener with an invalid queue size
var ErrInvalidQueueSize = errors.New("queue size must be at least 1")

// ErrQueueFull is returned when attempting to push an impression bulk in a full queue
var ErrQueueFull = errors.New("queue is full, cannot add impression bulk")

// ErrAlreadyRunning is returned when attempting to start an already running listener
var ErrAlreadyRunning = errors.New("listener is already running")

// ErrNotRunning is returned when attempting to stop a non-running listener
var ErrNotRunning = errors.New("listener is not running")

// ErrMultiEnvironmentAttributionUnsupported rejects listener enablement until exact attribution exists.
var ErrMultiEnvironmentAttributionUnsupported = errors.New("multi-environment impression listener requires exact payload attribution")

// ImpressionBulkListener speciefies the interface of a secondary impression listener
type ImpressionBulkListener interface {
	Submit(imps []ImpressionsForListener, metadata *dtos.Metadata) error
	Start() error
	Stop(bool) error
}

// ListenerLossCounters counts independent listener outcomes in submitted-bulk units.
type ListenerLossCounters struct {
	// Delivered counts submitted bulks that reached the listener endpoint.
	Delivered int64
	// QueueFull counts submitted bulks dropped because the listener queue was full.
	QueueFull int64
	// TransportErrors counts submitted bulks lost to HTTP transport failures.
	TransportErrors int64
	// Undrained counts submitted bulks without a terminal outcome at drain.
	Undrained int64
}

// impressionListenerPostBody bundles all the data posted by the impression's listener
type impressionListenerPostBody struct {
	Impressions []ImpressionsForListener `json:"impressions"`
	SdkVersion  string                   `json:"sdkVersion"`
	MachineIP   string                   `json:"machineIP"`
	MachineName string                   `json:"machineName"`
}

// ImpressionBulkListenerImpl is an implementation of the ImpressionBulkListener interface.
// One started goroutine owns HTTP delivery; Stop or Drain owns its terminal signal and join.
type ImpressionBulkListenerImpl struct {
	endpoint   string
	httpClient *http.Client
	queue      chan impressionListenerPostBody

	mu          sync.Mutex
	running     bool
	stopped     bool
	draining    bool
	terminal    bool
	drainErr    error
	outstanding int64
	counters    ListenerLossCounters
	stopCh      chan struct{}
	doneCh      chan struct{}
	changedCh   chan struct{}
}

// NewImpressionBulkListener constructs a new impression listner
func NewImpressionBulkListener(endpoint string, queueSize int, httpClient *http.Client) (*ImpressionBulkListenerImpl, error) {
	if httpClient == nil {
		httpClient = &http.Client{}
	}

	if queueSize < 1 {
		return nil, ErrInvalidQueueSize
	}

	return &ImpressionBulkListenerImpl{
		endpoint:   endpoint,
		httpClient: httpClient,
		queue:      make(chan impressionListenerPostBody, queueSize),
	}, nil
}

// StartMultiEnvironmentListener rejects ME enablement before Start or Submit callbacks.
// A nil listener means the integration is disabled and is accepted.
func StartMultiEnvironmentListener(listener ImpressionBulkListener) error {
	if listener == nil {
		return nil
	}
	return ErrMultiEnvironmentAttributionUnsupported
}

// Submit attempts to push an impression bulk into the queue
// Will fail if the queue is full
func (l *ImpressionBulkListenerImpl) Submit(imps []ImpressionsForListener, metadata *dtos.Metadata) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stopped || l.draining {
		return ErrNotRunning
	}
	select {
	case l.queue <- impressionListenerPostBody{
		Impressions: imps,
		SdkVersion:  metadata.SDKVersion,
		MachineIP:   metadata.MachineIP,
		MachineName: metadata.MachineName,
	}:
		l.outstanding++
		return nil
	default:
		l.counters.QueueFull++
		return ErrQueueFull
	}
}

// LossCounters returns a consistent snapshot of independent submitted-bulk outcomes.
func (l *ImpressionBulkListenerImpl) LossCounters() ListenerLossCounters {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.counters
}

// Start the bg task that will take bulks from the queue and post them
func (l *ImpressionBulkListenerImpl) Start() error {
	l.mu.Lock()
	if l.running || l.stopped {
		l.mu.Unlock()
		return ErrAlreadyRunning
	}
	l.running = true
	l.terminal = false
	l.drainErr = nil
	l.stopCh = make(chan struct{})
	l.doneCh = make(chan struct{})
	l.changedCh = make(chan struct{})
	stopCh := l.stopCh
	doneCh := l.doneCh
	l.mu.Unlock()

	go l.run(stopCh, doneCh)
	return nil
}

func (l *ImpressionBulkListenerImpl) run(stopCh <-chan struct{}, doneCh chan<- struct{}) {
	defer close(doneCh)
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Printf("impression listener goroutine panic (%T)\n%s", recovered, debug.Stack())
			l.mu.Lock()
			if l.running {
				l.stopLocked()
			}
			l.mu.Unlock()
		}
	}()

	requestContext := listenerRequestContext{done: stopCh}
	for {
		select {
		case <-stopCh:
			return
		case imps := <-l.queue:
			if requestContext.Err() != nil {
				return
			}
			err := l.postWithContext(requestContext, imps)
			l.finish(err)
		}
	}
}

func (l *ImpressionBulkListenerImpl) finish(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.terminal {
		return
	}
	l.outstanding--
	if err != nil {
		l.counters.TransportErrors++
	} else {
		l.counters.Delivered++
	}
	l.signalLocked()
}

// Stop the bg task
func (l *ImpressionBulkListenerImpl) Stop(blocking bool) error {
	l.mu.Lock()
	if !l.running {
		l.mu.Unlock()
		return ErrNotRunning
	}
	doneCh := l.doneCh
	l.stopLocked()
	l.mu.Unlock()

	if blocking {
		<-doneCh
	}
	return nil
}

// Drain rejects new submissions, drains accepted bulks, and joins delivery within ctx.
// At expiry, queued and in-flight bulks are counted once as undrained.
func (l *ImpressionBulkListenerImpl) Drain(ctx context.Context) error {
	l.mu.Lock()
	if l.doneCh == nil {
		l.mu.Unlock()
		return ErrNotRunning
	}
	if !l.running {
		doneCh := l.doneCh
		drainErr := l.drainErr
		l.mu.Unlock()
		if drainErr == nil {
			return ErrNotRunning
		}
		select {
		case <-doneCh:
			return drainErr
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	l.draining = true
	l.mu.Unlock()

	for {
		l.mu.Lock()
		if l.outstanding == 0 && l.running {
			l.stopLocked()
		}
		if !l.running {
			doneCh := l.doneCh
			l.mu.Unlock()
			select {
			case <-doneCh:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		changedCh := l.changedCh
		doneCh := l.doneCh
		l.mu.Unlock()

		select {
		case <-changedCh:
		case <-doneCh:
			return nil
		case <-ctx.Done():
			l.mu.Lock()
			l.drainErr = ctx.Err()
			if l.running {
				l.stopLocked()
			}
			l.mu.Unlock()
			return ctx.Err()
		}
	}
}

func (l *ImpressionBulkListenerImpl) stopLocked() {
	l.stopped = true
	l.draining = true
	l.running = false
	l.terminal = true
	l.counters.Undrained += l.outstanding
	l.outstanding = 0
	close(l.stopCh)
	l.signalLocked()
}

func (l *ImpressionBulkListenerImpl) signalLocked() {
	if l.changedCh == nil {
		return
	}
	close(l.changedCh)
	l.changedCh = make(chan struct{})
}

func (l *ImpressionBulkListenerImpl) post(imps impressionListenerPostBody) error {
	data, err := json.Marshal(imps)
	if err != nil {
		return fmt.Errorf("error serializing impressions: %w", err)
	}

	request, err := http.NewRequest(http.MethodPost, l.endpoint, bytes.NewBuffer(data))
	if err != nil {
		return fmt.Errorf("creating impression listener request: %w", err)
	}
	return l.do(request)
}

func (l *ImpressionBulkListenerImpl) postWithContext(ctx context.Context, imps impressionListenerPostBody) error {
	data, err := json.Marshal(imps)
	if err != nil {
		return fmt.Errorf("error serializing impressions: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, l.endpoint, bytes.NewBuffer(data))
	if err != nil {
		return fmt.Errorf("creating impression listener request: %w", err)
	}
	return l.do(request)
}

func (l *ImpressionBulkListenerImpl) do(request *http.Request) error {
	response, err := l.httpClient.Do(request)
	if err != nil {
		return err
	}
	// Close errors do not change the legacy listener's HTTP status semantics.
	_ = response.Body.Close()
	return nil
}

type listenerRequestContext struct {
	done <-chan struct{}
}

func (listenerRequestContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c listenerRequestContext) Done() <-chan struct{}     { return c.done }
func (c listenerRequestContext) Err() error {
	select {
	case <-c.done:
		return context.Canceled
	default:
		return nil
	}
}
func (listenerRequestContext) Value(any) any { return nil }

var _ ImpressionBulkListener = (*ImpressionBulkListenerImpl)(nil)
