package common

import (
	"sync/atomic"
	"testing"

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
