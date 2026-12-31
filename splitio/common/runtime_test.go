package common

import (
	"fmt"
	"strings"
	stdsync "sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/application"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/services"

	"github.com/splitio/go-split-commons/v10/synchronizer"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProxyShutdownHookIsSynchronized(t *testing.T) {
	newRuntime := func(proxy bool) *RuntimeImpl {
		return NewRuntime(proxy, nil, logging.NewLogger(nil), "test", nil, nil, nil, nil)
	}

	t.Run("installed before shutdown", func(t *testing.T) {
		runtime := newRuntime(true)
		var calls atomic.Int64
		runtime.SetShutdownHook(func() { calls.Add(1) })
		runtime.beginShutdown()
		runtime.beginShutdown()
		assert.Equal(t, int64(1), calls.Load())
	})

	t.Run("installed after shutdown started", func(t *testing.T) {
		runtime := newRuntime(true)
		runtime.beginShutdown()
		var calls atomic.Int64
		runtime.SetShutdownHook(func() { calls.Add(1) })
		assert.Equal(t, int64(1), calls.Load())
		runtime.SetShutdownHook(func() { calls.Add(1) })
		assert.Equal(t, int64(1), calls.Load(), "the transition runs only once")
	})

	t.Run("non proxy runtime", func(t *testing.T) {
		runtime := newRuntime(false)
		var calls atomic.Int64
		runtime.SetShutdownHook(func() { calls.Add(1) })
		runtime.beginShutdown()
		assert.Zero(t, calls.Load())
	})
}

func TestKillSignalsWithoutRunningShutdownHook(t *testing.T) {
	runtime := NewRuntime(true, nil, logging.NewLogger(nil), "test", nil, nil, nil, nil)
	release := make(chan struct{})
	defer close(release)
	var calls atomic.Int64
	runtime.SetShutdownHook(func() {
		calls.Add(1)
		<-release
	})

	killed := make(chan struct{})
	go func() {
		runtime.Kill()
		close(killed)
	}()
	select {
	case <-killed:
	case <-time.After(time.Second):
		t.Fatal("Kill waited for the shutdown hook")
	}
	assert.Equal(t, syscall.SIGKILL, <-runtime.osSignals)
	assert.Zero(t, calls.Load())
}

// The hook runs outside the hook mutex, and a second Shutdown still waits for it before the cleanup body starts.
func TestShutdownHookRunsOutsideTheMutexAndLaterCallersWait(t *testing.T) {
	r := &RuntimeImpl{proxy: true}
	entered := make(chan struct{})
	release := make(chan struct{})
	r.SetShutdownHook(func() { close(entered); <-release })

	first := make(chan struct{})
	go func() { r.beginShutdown(); close(first) }()
	<-entered

	require.True(t, r.shutdownHookMtx.TryLock(), "the hook must not run while the mutex is held")
	r.shutdownHookMtx.Unlock()

	second := make(chan struct{})
	go func() { r.beginShutdown(); close(second) }()
	select {
	case <-second:
		t.Fatal("a second caller must wait for the running hook")
	case <-time.After(100 * time.Millisecond):
	}

	close(release)
	for _, c := range []chan struct{}{first, second} {
		select {
		case <-c:
		case <-time.After(2 * time.Second):
			t.Fatal("callers did not return after the hook finished")
		}
	}
}

type announceLogger struct {
	logging.LoggerInterface
	mtx   stdsync.Mutex
	infos []string
}

func (l *announceLogger) Info(msg ...interface{}) {
	l.mtx.Lock()
	defer l.mtx.Unlock()
	l.infos = append(l.infos, fmt.Sprint(msg...))
}

func (l *announceLogger) has(text string) int {
	l.mtx.Lock()
	defer l.mtx.Unlock()
	n := 0
	for _, i := range l.infos {
		if strings.Contains(i, text) {
			n++
		}
	}
	return n
}

// The stubs embed the interface they stand in for, so only Stop is implemented and it counts the call.
type syncManagerStub struct {
	synchronizer.Manager
	stops *atomic.Int64
}

func (s syncManagerStub) Stop() { s.stops.Add(1) }

type appMonitorStub struct {
	application.MonitorIterface
	stops *atomic.Int64
}

func (s appMonitorStub) Stop() { s.stops.Add(1) }

type servicesMonitorStub struct {
	services.MonitorIterface
	stops *atomic.Int64
}

func (s servicesMonitorStub) Stop() { s.stops.Add(1) }

// A stalled hook must not hide that a shutdown was received, and a repeated caller must not announce again or start
// cleanup while the first caller is still inside the hook. Once the hook is released both callers return and the
// cleanup runs once.
func TestShutdownIsAnnouncedBeforeAStalledHookFinishes(t *testing.T) {
	log := &announceLogger{LoggerInterface: logging.NewLogger(nil)}
	var stops atomic.Int64
	r := NewRuntime(true, syncManagerStub{stops: &stops}, log, "test", nil, nil,
		appMonitorStub{stops: &stops}, servicesMonitorStub{stops: &stops})
	entered := make(chan struct{})
	release := make(chan struct{})
	r.SetShutdownHook(func() { close(entered); <-release })

	first := make(chan struct{})
	go func() { r.Shutdown(); close(first) }()
	<-entered
	second := make(chan struct{})
	go func() { r.Shutdown(); close(second) }()

	require.Eventually(t, func() bool { return log.has("Shutdown requested") == 1 }, 2*time.Second, 10*time.Millisecond)
	// The second caller is parked on the once-boundary: give it time to misbehave, then check it did not.
	require.Never(t, func() bool {
		select {
		case <-second:
			return true
		default:
		}
		return log.has("Shutdown requested") > 1 || log.has("Starting graceful shutdown") > 0
	}, 200*time.Millisecond, 10*time.Millisecond, "a repeated caller must wait and must not announce or clean up early")

	close(release)
	for _, c := range []chan struct{}{first, second} {
		select {
		case <-c:
		case <-time.After(2 * time.Second):
			t.Fatal("Shutdown did not return after the hook was released")
		}
	}
	assert.Equal(t, 1, log.has("Starting graceful shutdown"), "the cleanup runs once")
	assert.Equal(t, int64(3), stops.Load(), "each collaborator is stopped once")
}
