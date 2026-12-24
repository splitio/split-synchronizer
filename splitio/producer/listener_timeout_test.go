package producer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/provisional"
	"github.com/splitio/go-split-commons/v10/provisional/strategy"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/common"
	"github.com/splitio/split-synchronizer/v5/splitio/common/impressionlistener"
	"github.com/splitio/split-synchronizer/v5/splitio/producer/task"
	hcApplication "github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/application"
	hcServices "github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/services"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProducerRuntimeShutdownDrainsListener(t *testing.T) {
	manager := &producerShutdownManager{}
	var managerStoppedAtCancel atomic.Bool
	started := make(chan struct{}, 2)
	cancelObserved := make(chan struct{}, 1)
	allowReturn := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(allowReturn) })
	}
	transportDone := make(chan struct{})
	var transportDoneOnce sync.Once
	var transportCalls atomic.Int64
	transport := producerListenerRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		defer transportDoneOnce.Do(func() { close(transportDone) })
		transportCalls.Add(1)
		started <- struct{}{}
		<-request.Context().Done()
		managerStoppedAtCancel.Store(manager.stopped.Load())
		cancelObserved <- struct{}{}
		<-allowReturn
		return nil, request.Context().Err()
	})

	listener, err := impressionlistener.NewImpressionBulkListener("http://legacy.invalid", 2, &http.Client{Transport: transport})
	require.NoError(t, err)
	var infoLogs, errorLogs bytes.Buffer
	logger := logging.NewLogger(&logging.LoggerOptions{LogLevel: logging.LevelDebug, InfoWriter: &infoLogs, ErrorWriter: &errorLogs})
	runtimeListener := &producerImpressionListener{
		ImpressionBulkListenerImpl: listener,
		logger:                     logger,
		drainTimeout:               20 * time.Millisecond,
	}
	joinBounded := func(done <-chan struct{}) bool {
		select {
		case <-done:
			return true
		case <-time.After(2 * time.Second):
			return false
		}
	}
	joinListener := func() bool {
		release()
		for attempt := 0; attempt < 2; attempt++ {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			drainErr := listener.Drain(ctx)
			expired := ctx.Err() != nil
			cancel()
			if drainErr != nil && !errors.Is(drainErr, context.DeadlineExceeded) && !errors.Is(drainErr, impressionlistener.ErrNotRunning) {
				t.Errorf("drain listener during cleanup: %v", drainErr)
			}
			if !expired {
				return true
			}
		}
		return false
	}
	var shutdownDone, blockDone chan struct{}
	shutdownLaunched := false
	blockLaunched := false
	t.Cleanup(func() {
		if !joinListener() {
			t.Error("listener goroutine did not finish during cleanup")
		}
		if transportCalls.Load() > 0 && !joinBounded(transportDone) {
			t.Error("listener transport did not finish during cleanup")
		}
		if shutdownLaunched && !joinBounded(shutdownDone) {
			t.Error("producer shutdown goroutine did not finish during cleanup")
		}
		if blockLaunched && !joinBounded(blockDone) {
			t.Error("producer Block goroutine did not finish during cleanup")
		}
	})

	require.ErrorIs(t, impressionlistener.StartMultiEnvironmentListener(runtimeListener), impressionlistener.ErrMultiEnvironmentAttributionUnsupported)
	assert.Zero(t, transportCalls.Load(), "multi-environment admission must not invoke a cross-cell recorder")
	require.NoError(t, runtimeListener.Start())

	observer, err := strategy.NewImpressionObserver(500)
	require.NoError(t, err)
	worker, err := task.NewImpressionWorker(&task.ImpressionWorkerConfig{
		Logger:              logger,
		ImpressionsListener: runtimeListener,
		FetchSize:           10,
		ImpressionManager:   provisional.NewImpressionManager(strategy.NewDebugImpl(observer, true)),
	})
	require.NoError(t, err)
	publish := func(key string) {
		raw, marshalErr := json.Marshal(&dtos.ImpressionQueueObject{
			Metadata: dtos.Metadata{SDKVersion: "manual-test", MachineName: "producer"},
			Impression: dtos.Impression{
				DefinitionName: "flag",
				KeyName:        key,
				Treatment:      "on",
				Time:           1,
			},
		})
		require.NoError(t, marshalErr)
		require.NoError(t, worker.Process([][]byte{raw}, make(chan interface{}, 1)))
	}

	publish("in-flight")
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("listener request did not start")
	}
	publish("queued")

	appMonitor := &producerShutdownApplicationMonitor{}
	servicesMonitor := &producerShutdownServicesMonitor{}
	stopResult := &producerStopResultListener{producerImpressionListener: runtimeListener}
	runtime := common.NewRuntime(false, manager, logger, "producer test", stopResult, nil, appMonitor, servicesMonitor)
	shutdownDone = make(chan struct{})
	blockDone = make(chan struct{})
	shutdownLaunched = true
	go func() {
		runtime.Shutdown()
		close(shutdownDone)
	}()
	blockLaunched = true
	go func() {
		runtime.Block()
		close(blockDone)
	}()
	select {
	case <-shutdownDone:
	case <-time.After(2 * time.Second):
		t.Fatal("producer shutdown did not honor the listener drain deadline")
	}
	require.ErrorIs(t, stopResult.stopErr, context.DeadlineExceeded)
	select {
	case <-blockDone:
	case <-time.After(2 * time.Second):
		t.Fatal("producer runtime did not release Block")
	}

	select {
	case <-cancelObserved:
	case <-time.After(2 * time.Second):
		t.Fatal("listener transport did not observe shutdown cancellation")
	}
	assert.True(t, manager.stopped.Load())
	assert.True(t, managerStoppedAtCancel.Load(), "producer admission must stop before listener draining")
	assert.True(t, appMonitor.stopped)
	assert.True(t, servicesMonitor.stopped)
	assert.Equal(t, impressionlistener.ListenerLossCounters{Undrained: 2}, listener.LossCounters())
	assert.Contains(t, errorLogs.String(), "undrained=2")
	assert.NotContains(t, infoLogs.String(), "Impression listener shutdown: undrained=")
	require.ErrorIs(t, runtimeListener.Submit(nil, &dtos.Metadata{}), impressionlistener.ErrNotRunning)

	publish("post-return")
	assert.Equal(t, int64(1), transportCalls.Load(), "post-return publishing must not invoke the listener transport")
	assert.Equal(t, impressionlistener.ListenerLossCounters{Undrained: 2}, listener.LossCounters())

	release()
	if !joinBounded(transportDone) {
		t.Fatal("listener transport did not finish")
	}
	joinCtx, joinCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer joinCancel()
	require.ErrorIs(t, listener.Drain(joinCtx), context.DeadlineExceeded)
	assert.Equal(t, int64(1), transportCalls.Load(), "the queued bulk must not receive a late callback")
	assert.Equal(t, impressionlistener.ListenerLossCounters{Undrained: 2}, listener.LossCounters(), "late transport completion must not rewrite terminal accounting")
	require.ErrorIs(t, runtimeListener.Stop(false), impressionlistener.ErrNotRunning)
}

func TestProducerImpressionListenerStopLogsCleanDrainAtInfo(t *testing.T) {
	listener, err := impressionlistener.NewImpressionBulkListener("http://legacy.invalid", 1, nil)
	require.NoError(t, err)
	var infoLogs, errorLogs bytes.Buffer
	logger := logging.NewLogger(&logging.LoggerOptions{LogLevel: logging.LevelDebug, InfoWriter: &infoLogs, ErrorWriter: &errorLogs})
	runtimeListener := &producerImpressionListener{
		ImpressionBulkListenerImpl: listener,
		logger:                     logger,
		drainTimeout:               20 * time.Millisecond,
	}
	require.NoError(t, runtimeListener.Start())
	require.NoError(t, runtimeListener.Stop(true))
	assert.Contains(t, infoLogs.String(), "Impression listener shutdown: undrained=0")
	assert.Empty(t, errorLogs.String())
}

type producerStopResultListener struct {
	*producerImpressionListener
	stopErr error
}

func (l *producerStopResultListener) Stop(blocking bool) error {
	err := l.producerImpressionListener.Stop(blocking)
	if blocking {
		l.stopErr = err
	}
	return err
}

type producerListenerRoundTripFunc func(*http.Request) (*http.Response, error)

func (f producerListenerRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

type producerShutdownManager struct {
	stopped atomic.Bool
}

func (m *producerShutdownManager) Start() {}
func (m *producerShutdownManager) Stop()  { m.stopped.Store(true) }
func (m *producerShutdownManager) IsRunning() bool {
	return !m.stopped.Load()
}
func (m *producerShutdownManager) StartBGSync(chan int, bool, func()) error { return nil }

type producerShutdownApplicationMonitor struct {
	stopped bool
}

func (m *producerShutdownApplicationMonitor) GetHealthStatus() hcApplication.HealthDto {
	return hcApplication.HealthDto{}
}
func (m *producerShutdownApplicationMonitor) NotifyEvent(int) {}
func (m *producerShutdownApplicationMonitor) Reset(int, int)  {}
func (m *producerShutdownApplicationMonitor) Start()          {}
func (m *producerShutdownApplicationMonitor) Stop()           { m.stopped = true }

type producerShutdownServicesMonitor struct {
	stopped bool
}

func (m *producerShutdownServicesMonitor) GetHealthStatus() hcServices.HealthDto {
	return hcServices.HealthDto{}
}
func (m *producerShutdownServicesMonitor) Start() {}
func (m *producerShutdownServicesMonitor) Stop()  { m.stopped = true }
