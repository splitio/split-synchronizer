package proxy

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/splitio/go-split-commons/v10/synchronizer"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/common"
)

// proxyHealth is the proxy-only deployment probe state. Stopping is sticky and wins over every late completion.
type proxyHealth struct {
	ready     atomic.Bool
	stopping  atomic.Bool
	lifecycle sync.Mutex
}

func (h *proxyHealth) Ready() bool {
	return h != nil && h.ready.Load() && !h.stopping.Load()
}

func (h *proxyHealth) setReady() {
	if h != nil && !h.stopping.Load() {
		h.ready.Store(true)
	}
}

func (h *proxyHealth) stop() {
	if h != nil {
		// Readiness clears first: an in-flight initial sync completion can block on network I/O. The lock then makes
		// the caller wait for it, so cleanup never overlaps it.
		h.stopping.Store(true)
		h.ready.Store(false)
		h.lifecycle.Lock()
		defer h.lifecycle.Unlock()
	}
}

func (h *proxyHealth) canCompleteInitialSync() bool {
	return h != nil && !h.stopping.Load()
}

// completeInitialSync makes the callback's gate and monitor transitions atomic with respect to shutdown.
func (h *proxyHealth) completeInitialSync(complete func()) bool {
	if h == nil {
		return false
	}
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()
	if h.stopping.Load() {
		return false
	}
	complete()
	return true
}

var errProxyStopping = errors.New("proxy is stopping")

// stopAwareSynchronizer refuses the full sync once the proxy is stopping. A manager whose Start goroutine only runs
// after syncManager.Stop found nothing to stop then gives up instead of arming its periodic tasks.
type stopAwareSynchronizer struct {
	synchronizer.Synchronizer
	health *proxyHealth
}

func (s *stopAwareSynchronizer) SyncAll() error {
	if !s.health.canCompleteInitialSync() {
		return errProxyStopping
	}
	return s.Synchronizer.SyncAll()
}

// stopQuietLogger demotes the manager's "syncAll failed" line to Debug when the only cause is a stop in progress, so a
// normal SIGTERM does not log an Error. Every other message passes through unchanged.
//
// It depends on the text go-split-commons' manager logs: "error performing syncAll operation: <err>", one string
// argument ending in the error text (synchronizer/manager.go). The manager has no hook for this and SyncAll cannot
// return nil here, because startBGSync blocks on the manager's status. TestStopQuietLoggerWithTheRealManager drives
// the real manager, so a change to that line fails a test instead of silently bringing the Error log back.
type stopQuietLogger struct {
	logging.LoggerInterface
}

func (l stopQuietLogger) Error(msg ...interface{}) {
	if len(msg) == 1 {
		if text, ok := msg[0].(string); ok && strings.HasSuffix(text, errProxyStopping.Error()) {
			l.LoggerInterface.Debug(text)
			return
		}
	}
	l.LoggerInterface.Error(msg...)
}

// sdkAcceptListener publishes readiness only when net/http has entered its accept loop.
type sdkAcceptListener struct {
	net.Listener
	health *proxyHealth
}

func (l *sdkAcceptListener) Accept() (net.Conn, error) {
	l.health.setReady()
	return l.Listener.Accept()
}

// serveProxySDK binds the configured SDK address before returning and owns the serving goroutine. Any serve exit
// clears readiness. The returned channel receives exactly one result.
func serveProxySDK(api *API, health *proxyHealth, beforeServe func()) (<-chan error, error) {
	listener, err := api.Bind()
	if err != nil {
		health.stop()
		return nil, common.NewInitError(fmt.Errorf("error starting proxy SDK server: %w", err), common.ExitTaskInitialization)
	}
	if beforeServe != nil {
		beforeServe()
	}
	return serveProxySDKOnListener(api, health, listener), nil
}

func serveProxySDKOnListener(api *API, health *proxyHealth, listener net.Listener) <-chan error {
	result := make(chan error, 1)
	go func() {
		err := api.Serve(&sdkAcceptListener{Listener: listener, health: health})
		health.stop()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			err = common.NewInitError(fmt.Errorf("proxy SDK server stopped: %w", err), common.ExitTaskInitialization)
		}
		result <- err
		close(result)
	}()
	return result
}
