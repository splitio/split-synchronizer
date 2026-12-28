package impressionlistener_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/common/impressionlistener"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/controllers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListenerTimeoutLossAndDrain(t *testing.T) {
	impressions := []impressionlistener.ImpressionsForListener{{
		TestName: "flag",
		KeyImpressions: []impressionlistener.ImpressionForListener{{
			KeyName: "user", Treatment: "on", Time: 1, ChangeNumber: 2, Label: "label",
		}},
	}}
	metadata := &dtos.Metadata{SDKVersion: "go-1.2.3", MachineIP: "1.2.3.4", MachineName: "machine"}

	t.Run("legacy payload and HTTP status are compatible", func(t *testing.T) {
		type readResult struct {
			body []byte
			err  error
		}
		received := make(chan readResult, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			received <- readResult{body: body, err: err}
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer server.Close()

		listener, err := impressionlistener.NewImpressionBulkListener(server.URL, 1, nil)
		require.NoError(t, err)
		require.NoError(t, listener.Start())
		require.NoError(t, listener.Submit(impressions, metadata))

		select {
		case result := <-received:
			require.NoError(t, result.err)
			assert.JSONEq(t, `{"impressions":[{"testName":"flag","keyImpressions":[{"keyName":"user","treatment":"on","time":1,"changeNumber":2,"label":"label"}]}],"sdkVersion":"go-1.2.3","machineIP":"1.2.3.4","machineName":"machine"}`, string(result.body))
		case <-time.After(2 * time.Second):
			t.Fatal("listener did not post the legacy payload")
		}
		require.Eventually(t, func() bool {
			return listener.LossCounters().Delivered == 1
		}, 2*time.Second, time.Millisecond)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		require.NoError(t, listener.Drain(ctx))
		assert.Equal(t, impressionlistener.ListenerLossCounters{Delivered: 1}, listener.LossCounters())
	})

	t.Run("queue full loss is independent", func(t *testing.T) {
		listener, err := impressionlistener.NewImpressionBulkListener("http://legacy.invalid", 1, nil)
		require.NoError(t, err)
		require.NoError(t, listener.Submit(impressions, metadata))
		require.ErrorIs(t, listener.Submit(impressions, metadata), impressionlistener.ErrQueueFull)
		require.ErrorIs(t, listener.Drain(context.Background()), impressionlistener.ErrNotRunning)
		assert.Equal(t, impressionlistener.ListenerLossCounters{QueueFull: 1}, listener.LossCounters())
	})

	t.Run("HTTP timeout is an independent transport loss", func(t *testing.T) {
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			started <- struct{}{}
			<-release
		}))
		defer server.Close()
		defer close(release)
		listener, err := impressionlistener.NewImpressionBulkListener(server.URL, 1, &http.Client{Timeout: 30 * time.Millisecond})
		require.NoError(t, err)
		require.NoError(t, listener.Start())
		require.NoError(t, listener.Submit(impressions, metadata))
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("listener request did not start")
		}
		require.Eventually(t, func() bool {
			return listener.LossCounters().TransportErrors == 1
		}, 2*time.Second, time.Millisecond)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		require.NoError(t, listener.Drain(ctx))
		assert.Equal(t, impressionlistener.ListenerLossCounters{TransportErrors: 1}, listener.LossCounters())
	})

	t.Run("blocking Stop joins without cancelling in flight post", func(t *testing.T) {
		transportFailure := errors.New("transport failed")
		for _, test := range []struct {
			name         string
			queueAnother bool
			transportErr error
			wantAtStop   impressionlistener.ListenerLossCounters
			wantFinal    impressionlistener.ListenerLossCounters
		}{
			{
				name:         "successful delivery with queued bulk",
				queueAnother: true,
				wantAtStop:   impressionlistener.ListenerLossCounters{Undrained: 2},
			},
			{
				name:         "transport failure",
				transportErr: transportFailure,
				wantAtStop:   impressionlistener.ListenerLossCounters{Undrained: 1},
				wantFinal:    impressionlistener.ListenerLossCounters{TransportErrors: 1},
			},
		} {
			t.Run(test.name, func(t *testing.T) {
				started := make(chan *http.Request, 1)
				release := make(chan struct{})
				var releaseOnce sync.Once
				releaseTransport := func() { releaseOnce.Do(func() { close(release) }) }
				defer releaseTransport()
				transport := roundTripFunc(func(request *http.Request) (*http.Response, error) {
					started <- request
					<-release
					if test.transportErr != nil {
						return nil, test.transportErr
					}
					return &http.Response{
						StatusCode: http.StatusNoContent,
						Body:       io.NopCloser(bytes.NewReader(nil)),
					}, nil
				})
				listener, err := impressionlistener.NewImpressionBulkListener("http://legacy.invalid", 2, &http.Client{Transport: transport})
				require.NoError(t, err)
				require.NoError(t, listener.Start())
				require.NoError(t, listener.Submit(impressions, metadata))

				var request *http.Request
				select {
				case request = <-started:
				case <-time.After(2 * time.Second):
					t.Fatal("listener request did not start")
				}
				if test.queueAnother {
					require.NoError(t, listener.Submit(impressions, metadata))
				}
				stopped := make(chan error, 1)
				go func() { stopped <- listener.Stop(true) }()
				require.Eventually(t, func() bool {
					return listener.LossCounters().Undrained == test.wantAtStop.Undrained
				}, 2*time.Second, time.Millisecond)
				assert.Equal(t, test.wantAtStop, listener.LossCounters())
				assert.NoError(t, request.Context().Err(), "Stop must not cancel the request it joins")
				select {
				case err := <-stopped:
					t.Fatalf("Stop returned before the in-flight post completed: %v", err)
				default:
				}
				releaseTransport()
				select {
				case err := <-stopped:
					require.NoError(t, err)
				case <-time.After(2 * time.Second):
					t.Fatal("Stop did not join the in-flight post")
				}
				counters := listener.LossCounters()
				if test.queueAnother {
					assert.GreaterOrEqual(t, counters.Delivered, int64(1))
					assert.Equal(t, int64(2), counters.Delivered+counters.TransportErrors+counters.Undrained)
					assert.Zero(t, counters.QueueFull)
					assert.Zero(t, counters.TransportErrors)
				} else {
					assert.Equal(t, test.wantFinal, counters)
				}
			})
		}
	})

	t.Run("blocking Stop during drain records joined outcome", func(t *testing.T) {
		started := make(chan *http.Request, 1)
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseTransport := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseTransport()
		transport := roundTripFunc(func(request *http.Request) (*http.Response, error) {
			started <- request
			<-release
			return &http.Response{
				StatusCode: http.StatusNoContent,
				Body:       io.NopCloser(bytes.NewReader(nil)),
			}, nil
		})
		listener, err := impressionlistener.NewImpressionBulkListener("http://legacy.invalid", 2, &http.Client{Transport: transport})
		require.NoError(t, err)
		require.NoError(t, listener.Start())
		require.NoError(t, listener.Submit(impressions, metadata))

		var request *http.Request
		select {
		case request = <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("listener request did not start")
		}
		require.NoError(t, listener.Submit(impressions, metadata))
		drainCtx := &drainReadyContext{Context: context.Background(), ready: make(chan struct{})}
		drained := make(chan error, 1)
		go func() { drained <- listener.Drain(drainCtx) }()
		select {
		case <-drainCtx.ready:
		case <-time.After(2 * time.Second):
			t.Fatal("drain did not reach its wait")
		}

		stopped := make(chan error, 1)
		go func() { stopped <- listener.Stop(true) }()
		require.Eventually(t, func() bool {
			return listener.LossCounters().Undrained == 2
		}, 2*time.Second, time.Millisecond)
		assert.NoError(t, request.Context().Err(), "Stop must not cancel the request it joins")
		select {
		case err := <-stopped:
			t.Fatalf("Stop returned before the in-flight post completed: %v", err)
		default:
		}
		releaseTransport()
		select {
		case err := <-stopped:
			require.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("Stop did not join the in-flight post")
		}
		select {
		case err := <-drained:
			require.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("Drain did not join the worker")
		}
		counters := listener.LossCounters()
		assert.GreaterOrEqual(t, counters.Delivered, int64(1))
		assert.Equal(t, int64(2), counters.Delivered+counters.TransportErrors+counters.Undrained)
		assert.Zero(t, counters.QueueFull)
		assert.Zero(t, counters.TransportErrors)
	})

	t.Run("expired drain counts queued and in flight work as undrained", func(t *testing.T) {
		started := make(chan struct{}, 1)
		cancelled := make(chan struct{})
		allowReturn := make(chan struct{})
		transport := roundTripFunc(func(request *http.Request) (*http.Response, error) {
			started <- struct{}{}
			<-request.Context().Done()
			close(cancelled)
			<-allowReturn
			return nil, request.Context().Err()
		})
		listener, err := impressionlistener.NewImpressionBulkListener("http://legacy.invalid", 2, &http.Client{Transport: transport})
		require.NoError(t, err)
		require.NoError(t, listener.Start())
		require.NoError(t, listener.Submit(impressions, metadata))
		require.NoError(t, listener.Submit(impressions, metadata))

		ctx, cancel := context.WithCancel(context.Background())
		drained := make(chan error, 1)
		go func() { drained <- listener.Drain(ctx) }()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("listener request did not start")
		}
		cancel()
		select {
		case err := <-drained:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(2 * time.Second):
			t.Fatal("drain did not honor its context")
		}
		assert.Equal(t, impressionlistener.ListenerLossCounters{Undrained: 2}, listener.LossCounters())
		require.ErrorIs(t, listener.Submit(impressions, metadata), impressionlistener.ErrNotRunning)
		assert.Equal(t, impressionlistener.ListenerLossCounters{Undrained: 2}, listener.LossCounters())
		select {
		case <-cancelled:
		case <-time.After(2 * time.Second):
			t.Fatal("listener transport did not observe cancellation")
		}
		joinCtx, joinCancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		joinErr := listener.Drain(joinCtx)
		joinCancel()
		close(allowReturn)
		require.ErrorIs(t, joinErr, context.DeadlineExceeded, "a later drain must wait for the non-cooperative transport")
		joinedCtx, joinedCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer joinedCancel()
		require.ErrorIs(t, listener.Drain(joinedCtx), context.Canceled)
	})

	t.Run("concurrent drain returns the stored terminal error", func(t *testing.T) {
		started := make(chan struct{}, 1)
		cancelled := make(chan struct{})
		allowReturn := make(chan struct{})
		var allowReturnOnce sync.Once
		releaseTransport := func() { allowReturnOnce.Do(func() { close(allowReturn) }) }
		defer releaseTransport()
		transport := roundTripFunc(func(request *http.Request) (*http.Response, error) {
			started <- struct{}{}
			<-request.Context().Done()
			close(cancelled)
			<-allowReturn
			return nil, request.Context().Err()
		})
		listener, err := impressionlistener.NewImpressionBulkListener("http://legacy.invalid", 1, &http.Client{Transport: transport})
		require.NoError(t, err)
		require.NoError(t, listener.Start())
		require.NoError(t, listener.Submit(impressions, metadata))
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("listener request did not start")
		}

		ctxA, cancelA := context.WithCancel(context.Background())
		defer cancelA()
		readyA := &drainReadyContext{Context: ctxA, ready: make(chan struct{})}
		drainedA := make(chan error, 1)
		go func() { drainedA <- listener.Drain(readyA) }()
		select {
		case <-readyA.ready:
		case <-time.After(2 * time.Second):
			t.Fatal("first drain did not reach its select")
		}

		ctxB, cancelB := context.WithCancel(context.Background())
		defer cancelB()
		readyB := &drainReadyContext{Context: ctxB, ready: make(chan struct{})}
		drainedB := make(chan error, 1)
		go func() { drainedB <- listener.Drain(readyB) }()
		select {
		case <-readyB.ready:
		case <-time.After(2 * time.Second):
			t.Fatal("second drain did not reach its select")
		}

		cancelA()
		select {
		case err := <-drainedA:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(2 * time.Second):
			t.Fatal("first drain did not honor its context")
		}
		select {
		case <-cancelled:
		case <-time.After(2 * time.Second):
			t.Fatal("listener transport did not observe cancellation")
		}
		releaseTransport()
		select {
		case err := <-drainedB:
			require.ErrorIs(t, err, context.Canceled, "joined drain must return the stored terminal error")
		case <-time.After(2 * time.Second):
			t.Fatal("joined drain did not return after worker exit")
		}
	})

	t.Run("submit after stop is logged by the proxy caller", func(t *testing.T) {
		listener, err := impressionlistener.NewImpressionBulkListener("http://legacy.invalid", 1, nil)
		require.NoError(t, err)
		require.NoError(t, listener.Start())
		require.NoError(t, listener.Stop(true))
		require.ErrorIs(t, listener.Submit(impressions, metadata), impressionlistener.ErrNotRunning)

		logs := &lifecycleLogBuffer{}
		errorLogs := &lifecycleLogBuffer{}
		logger := logging.NewLogger(&logging.LoggerOptions{LogLevel: logging.LevelDebug, DebugWriter: logs, ErrorWriter: errorLogs})
		sink := &lifecycleDeferredSink{}
		controller := controllers.NewEventsServerController(logger, sink, sink, sink, listener, func(string) bool { return true })
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		body := `[{"testName":"flag","keyImpressions":[{"keyName":"user","treatment":"on"}]}]`
		ctx.Request = httptest.NewRequest(http.MethodPost, "/api/testImpressions/bulk", bytes.NewBufferString(body))
		controller.TestImpressionsBulk(ctx)
		assert.Equal(t, http.StatusOK, recorder.Code)
		assert.Equal(t, int32(1), sink.stages.Load())
		require.Eventually(t, func() bool {
			return strings.Contains(logs.String(), "error pushing impressions to listener:") &&
				strings.Contains(logs.String(), impressionlistener.ErrNotRunning.Error())
		}, 2*time.Second, time.Millisecond, "the caller must handle Submit's terminal error")
		assert.NotContains(t, errorLogs.String(), "error pushing impressions to listener:")
		assert.NotContains(t, logs.String(), "keyName")
		assert.NotContains(t, logs.String(), "user")
	})

	t.Run("listener submit failures use expected log levels", func(t *testing.T) {
		for _, test := range []struct {
			name      string
			submitErr error
			wantDebug bool
		}{
			{name: "queue full uses debug", submitErr: impressionlistener.ErrQueueFull, wantDebug: true},
			{name: "unexpected failure uses error", submitErr: errors.New("unexpected listener failure")},
		} {
			t.Run(test.name, func(t *testing.T) {
				listener := &lifecycleListenerFake{submitErr: test.submitErr}
				debugLogs := &lifecycleLogBuffer{}
				errorLogs := &lifecycleLogBuffer{}
				logger := logging.NewLogger(&logging.LoggerOptions{LogLevel: logging.LevelDebug, DebugWriter: debugLogs, ErrorWriter: errorLogs})
				sink := &lifecycleDeferredSink{}
				controller := controllers.NewEventsServerController(logger, sink, sink, sink, listener, func(string) bool { return true })
				recorder := httptest.NewRecorder()
				ctx, _ := gin.CreateTestContext(recorder)
				body := `[{"testName":"flag","keyImpressions":[{"keyName":"user","treatment":"on"}]}]`
				ctx.Request = httptest.NewRequest(http.MethodPost, "/api/testImpressions/bulk", bytes.NewBufferString(body))
				controller.TestImpressionsBulk(ctx)
				assert.Equal(t, http.StatusOK, recorder.Code)
				assert.Equal(t, int32(1), sink.stages.Load())

				expectedLogs := errorLogs
				otherLogs := debugLogs
				if test.wantDebug {
					expectedLogs, otherLogs = otherLogs, expectedLogs
				}
				require.Eventually(t, func() bool {
					return strings.Contains(expectedLogs.String(), "error pushing impressions to listener:") &&
						strings.Contains(expectedLogs.String(), test.submitErr.Error())
				}, 2*time.Second, time.Millisecond)
				assert.NotContains(t, otherLogs.String(), "error pushing impressions to listener:")
				assert.NotContains(t, expectedLogs.String(), "keyName")
				assert.NotContains(t, expectedLogs.String(), "user")
			})
		}
	})

	t.Run("multi environment start rejects before callbacks", func(t *testing.T) {
		listener := &lifecycleListenerFake{}
		require.ErrorIs(t, impressionlistener.StartMultiEnvironmentListener(listener), impressionlistener.ErrMultiEnvironmentAttributionUnsupported)
		require.NoError(t, impressionlistener.StartMultiEnvironmentListener(nil))
		assert.Zero(t, listener.starts.Load())
		assert.Zero(t, listener.submits.Load())
	})

	t.Run("beacon does not call the impression listener", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		listener := &lifecycleListenerFake{}
		sink := &lifecycleDeferredSink{}
		controller := controllers.NewEventsServerController(nil, sink, sink, sink, listener, func(string) bool { return true })
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		body := []byte(`{"token":"secret","sdk":"go-1.2.3","entries":[]}`)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/api/testImpressions/beacon", bytes.NewReader(body))
		controller.TestImpressionsBeacon(ctx)
		assert.Equal(t, http.StatusNoContent, recorder.Code)
		assert.Zero(t, listener.submits.Load())
		assert.Equal(t, int32(1), sink.stages.Load())
	})
}

type drainReadyContext struct {
	context.Context
	ready chan struct{}
	once  sync.Once
}

func (c *drainReadyContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.ready) })
	return c.Context.Done()
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

type lifecycleListenerFake struct {
	starts    atomic.Int32
	submits   atomic.Int32
	submitErr error
}

func (l *lifecycleListenerFake) Submit([]impressionlistener.ImpressionsForListener, *dtos.Metadata) error {
	l.submits.Add(1)
	return l.submitErr
}

func (l *lifecycleListenerFake) Start() error {
	l.starts.Add(1)
	return nil
}

func (*lifecycleListenerFake) Stop(bool) error { return nil }

type lifecycleLogBuffer struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *lifecycleLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(p)
}

func (b *lifecycleLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.String()
}

type lifecycleDeferredSink struct {
	stages atomic.Int32
}

func (s *lifecycleDeferredSink) Stage(interface{}) error {
	s.stages.Add(1)
	return nil
}

func (*lifecycleDeferredSink) Start()          {}
func (*lifecycleDeferredSink) Stop(bool) error { return nil }
func (*lifecycleDeferredSink) IsRunning() bool { return false }
