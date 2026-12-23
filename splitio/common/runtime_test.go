package common

import (
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/stretchr/testify/assert"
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

// A hook that blocks must not hold the hook mutex: a repeated Shutdown and SetShutdownHook still return promptly.
func TestBlockingShutdownHookDoesNotHoldTheMutex(t *testing.T) {
	r := &RuntimeImpl{proxy: true}
	entered := make(chan struct{})
	release := make(chan struct{})
	r.SetShutdownHook(func() { close(entered); <-release })

	go r.beginShutdown()
	<-entered

	done := make(chan struct{})
	go func() {
		r.SetShutdownHook(func() {})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("SetShutdownHook blocked behind a running hook")
	}
	close(release)
}
