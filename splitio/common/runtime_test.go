package common

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/splitio/split-synchronizer/v5/splitio/common/impressionlistener"
	"github.com/splitio/split-synchronizer/v5/splitio/log"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/application"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/services"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/stretchr/testify/require"
)

type runtimeSyncManagerFake struct{ stops atomic.Int32 }

func (*runtimeSyncManagerFake) Start()                                   {}
func (m *runtimeSyncManagerFake) Stop()                                  { m.stops.Add(1) }
func (*runtimeSyncManagerFake) IsRunning() bool                          { return false }
func (*runtimeSyncManagerFake) StartBGSync(chan int, bool, func()) error { return nil }

type runtimeAppMonitorFake struct{ stops atomic.Int32 }

func (*runtimeAppMonitorFake) GetHealthStatus() application.HealthDto { return application.HealthDto{} }
func (*runtimeAppMonitorFake) NotifyEvent(int)                        {}
func (*runtimeAppMonitorFake) Reset(int, int)                         {}
func (*runtimeAppMonitorFake) Start()                                 {}
func (m *runtimeAppMonitorFake) Stop()                                { m.stops.Add(1) }

type runtimeServicesMonitorFake struct{ stops atomic.Int32 }

func (*runtimeServicesMonitorFake) GetHealthStatus() services.HealthDto { return services.HealthDto{} }
func (*runtimeServicesMonitorFake) Start()                              {}
func (m *runtimeServicesMonitorFake) Stop()                             { m.stops.Add(1) }

func newRuntimeShutdownFixture() (*RuntimeImpl, *runtimeSyncManagerFake, *runtimeAppMonitorFake, *runtimeServicesMonitorFake) {
	manager := &runtimeSyncManagerFake{}
	app := &runtimeAppMonitorFake{}
	servicesMonitor := &runtimeServicesMonitorFake{}
	runtime := NewRuntime(false, manager, logging.NewLogger(nil), "test", nil, nil, app, servicesMonitor)
	return runtime, manager, app, servicesMonitor
}

func TestRuntimeShutdownUsesAbsoluteDeadline(t *testing.T) {
	t.Run("all steps share one deadline and run once", func(t *testing.T) {
		runtime, manager, app, servicesMonitor := newRuntimeShutdownFixture()
		var intakeDeadline, drainDeadline time.Time
		var intakeCalls, drainCalls atomic.Int32
		runtime.RegisterShutdownHooks(func(ctx context.Context) error {
			intakeCalls.Add(1)
			intakeDeadline, _ = ctx.Deadline()
			return nil
		}, func(ctx context.Context) error {
			drainCalls.Add(1)
			drainDeadline, _ = ctx.Deadline()
			return nil
		})
		runtime.Shutdown()
		runtime.Shutdown()
		runtime.Block()
		runtime.Block()
		require.Equal(t, int32(1), intakeCalls.Load())
		require.Equal(t, int32(1), drainCalls.Load())
		require.Equal(t, intakeDeadline, drainDeadline)
		require.False(t, intakeDeadline.IsZero())
		require.Equal(t, int32(1), manager.stops.Load())
		require.Equal(t, int32(1), app.stops.Load())
		require.Equal(t, int32(1), servicesMonitor.stops.Load())
	})

	t.Run("expiry skips later legacy waits but still runs terminal drain", func(t *testing.T) {
		runtime, manager, app, servicesMonitor := newRuntimeShutdownFixture()
		runtime.shutdownTimeout = 40 * time.Millisecond
		var intakeDeadline, drainDeadline time.Time
		var drainCalls atomic.Int32
		runtime.RegisterShutdownHooks(func(ctx context.Context) error {
			intakeDeadline, _ = ctx.Deadline()
			<-ctx.Done()
			return ctx.Err()
		}, func(ctx context.Context) error {
			drainCalls.Add(1)
			drainDeadline, _ = ctx.Deadline()
			require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
			return ctx.Err()
		})
		started := time.Now()
		runtime.Shutdown()
		require.Less(t, time.Since(started), time.Second)
		runtime.Block()
		require.Equal(t, intakeDeadline, drainDeadline)
		require.Equal(t, int32(1), drainCalls.Load())
		require.Zero(t, manager.stops.Load())
		require.Zero(t, app.stops.Load())
		require.Zero(t, servicesMonitor.stops.Load())
	})

	t.Run("concurrent shutdown and block callers share one completion", func(t *testing.T) {
		runtime, manager, _, _ := newRuntimeShutdownFixture()
		started := make(chan struct{})
		release := make(chan struct{})
		var intakeCalls atomic.Int32
		runtime.RegisterShutdownHooks(func(context.Context) error {
			intakeCalls.Add(1)
			close(started)
			<-release
			return nil
		}, nil)
		const callers = 6
		var wait sync.WaitGroup
		wait.Add(callers)
		for range callers {
			go func() {
				defer wait.Done()
				runtime.Shutdown()
				runtime.Block()
			}()
		}
		<-started
		returned := make(chan struct{})
		go func() { wait.Wait(); close(returned) }()
		select {
		case <-returned:
			t.Fatal("shutdown returned before the intake hook completed")
		case <-time.After(40 * time.Millisecond):
		}
		close(release)
		select {
		case <-returned:
		case <-time.After(2 * time.Second):
			t.Fatal("concurrent callers did not share shutdown completion")
		}
		require.Equal(t, int32(1), intakeCalls.Load())
		require.Equal(t, int32(1), manager.stops.Load())
	})

	t.Run("signal enters the same shutdown path", func(t *testing.T) {
		runtime, manager, _, _ := newRuntimeShutdownFixture()
		require.NoError(t, runtime.RegisterShutdownHandler())
		t.Cleanup(func() { signal.Stop(runtime.osSignals) })
		runtime.osSignals <- syscall.SIGTERM
		done := make(chan struct{})
		go func() { runtime.Block(); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("signal did not release Block")
		}
		require.Equal(t, int32(1), manager.stops.Load())
	})
}

func TestRuntimeShutdownExtendedDeadline(t *testing.T) {
	runtime, _, _, _ := newRuntimeShutdownFixture()
	runtime.ExtendShutdownDeadline(95 * time.Second)
	var deadline time.Time
	runtime.RegisterShutdownHooks(nil, func(ctx context.Context) error {
		deadline, _ = ctx.Deadline()
		return nil
	})
	started := time.Now()
	runtime.Shutdown()
	require.WithinDuration(t, started.Add(125*time.Second), deadline, 5*time.Second)
}

func TestRuntimeShutdownExpiryStillAccountsForListener(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer server.Close()
	defer close(release)
	listener, err := impressionlistener.NewImpressionBulkListener(server.URL, 2, nil)
	require.NoError(t, err)
	require.NoError(t, listener.Start())
	require.NoError(t, listener.Submit(nil, &dtos.Metadata{}))

	var warnings bytes.Buffer
	runtime, _, _, _ := newRuntimeShutdownFixture()
	runtime.logger = logging.NewLogger(&logging.LoggerOptions{LogLevel: logging.LevelWarning, WarningWriter: &warnings})
	runtime.impListener = listener
	runtime.shutdownTimeout = 20 * time.Millisecond
	runtime.RegisterShutdownHooks(func(ctx context.Context) error {
		<-ctx.Done()
		return nil
	}, nil)
	runtime.Shutdown()

	require.Equal(t, int64(1), listener.LossCounters().Undrained)
	require.Contains(t, warnings.String(), "undrained=1")
	require.ErrorIs(t, listener.Submit(nil, &dtos.Metadata{}), impressionlistener.ErrNotRunning)
}

func TestRuntimeShutdownReportsHookErrors(t *testing.T) {
	var warnings, infos bytes.Buffer
	runtime, _, _, _ := newRuntimeShutdownFixture()
	runtime.logger = logging.NewLogger(&logging.LoggerOptions{LogLevel: logging.LevelInfo, WarningWriter: &warnings, InfoWriter: &infos})
	runtime.RegisterShutdownHooks(
		func(context.Context) error { return errors.New("intake broke at https://user:hunter2@host") },
		func(context.Context) error { return context.DeadlineExceeded },
	)
	runtime.Shutdown()

	require.Contains(t, warnings.String(), "Shutdown intake failed")
	require.Contains(t, warnings.String(), "Shutdown drain failed: deadline exceeded")
	require.NotContains(t, warnings.String(), "hunter2")
	require.NotContains(t, infos.String(), "Shutdown complete")
}

func TestRuntimeShutdownSlackCannotStarveDrain(t *testing.T) {
	release := make(chan struct{})
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		posts.Add(1)
		<-release
	}))
	defer server.Close()
	defer close(release)

	runtime, manager, app, servicesMonitor := newRuntimeShutdownFixture()
	runtime.slackWriter = log.NewSlackWriter(server.URL, "channel")
	runtime.slackTimeout = 100 * time.Millisecond
	var drainErr error
	runtime.RegisterShutdownHooks(nil, func(ctx context.Context) error {
		drainErr = ctx.Err()
		require.Zero(t, posts.Load(), "the message is sent after the work that protects data")
		return nil
	})
	started := time.Now()
	runtime.Shutdown()

	require.Less(t, time.Since(started), 5*time.Second, "a hung webhook is bounded by its own limit")
	require.NoError(t, drainErr)
	// The post may still be on its way when the Slack wait ends.
	require.Eventually(t, func() bool { return posts.Load() == 1 }, 5*time.Second, time.Millisecond)
	require.Equal(t, int32(1), manager.stops.Load())
	require.Equal(t, int32(1), app.stops.Load())
	require.Equal(t, int32(1), servicesMonitor.stops.Load())
}
