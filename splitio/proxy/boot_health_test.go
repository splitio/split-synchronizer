package proxy

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/splitio/go-split-commons/v10/synchronizer"
	"github.com/splitio/go-toolkit/v5/logging"
	adminControllers "github.com/splitio/split-synchronizer/v5/splitio/admin/controllers"
	"github.com/splitio/split-synchronizer/v5/splitio/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBootAdminAtomicHandoff(t *testing.T) {
	cfg := bootTestConfig("")
	cfg.Admin.Host = "127.0.0.1"
	cfg.Admin.Port = freeTCPPort(t)
	admin, err := startBootAdmin(cfg, &bootTestLogger{})
	require.NoError(t, err)
	t.Cleanup(admin.stop)
	base := fmt.Sprintf("http://127.0.0.1:%d", cfg.Admin.Port)

	status, body := bootAdminGet(t, base+"/health/readiness")
	assert.Equal(t, http.StatusServiceUnavailable, status)
	assert.Equal(t, false, body["ready"])

	normal := http.NewServeMux()
	normal.HandleFunc("GET /health/liveness", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"live":true}`))
	})
	normal.HandleFunc("GET /health/readiness", func(w http.ResponseWriter, _ *http.Request) {
		if !admin.health.Ready() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"ready":false}`))
			return
		}
		_, _ = w.Write([]byte(`{"ready":true}`))
	})
	normal.HandleFunc("GET /admin/dashboard", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	admin.promote(normal)
	admin.health.setReady()

	for i := 0; i < 20; i++ {
		status, body = bootAdminGet(t, base+"/health/liveness")
		assert.Equal(t, http.StatusOK, status)
		assert.Equal(t, true, body["live"])
		status, body = bootAdminGet(t, base+"/health/readiness")
		assert.Equal(t, http.StatusOK, status)
		assert.Equal(t, true, body["ready"])
	}
	status, _ = bootAdminGet(t, base+"/admin/dashboard")
	assert.Equal(t, http.StatusOK, status)
}

func TestProxyHealthStopIsSticky(t *testing.T) {
	health := &proxyHealth{}
	health.setReady()
	assert.True(t, health.Ready())
	health.stop()
	assert.False(t, health.Ready())
	health.setReady()
	assert.False(t, health.Ready(), "a late sync or accept cannot resurrect readiness")
}

func TestProxyGracefulShutdownDuringHookInstallationClearsReadiness(t *testing.T) {
	for _, mode := range []string{"online", "offline"} {
		t.Run(mode, func(t *testing.T) {
			manager := &blockingSyncManager{entered: make(chan struct{}), release: make(chan struct{})}
			runtime := common.NewRuntime(true, manager, logging.NewLogger(nil), "test", nil, nil, newStaticAppMonitor(), newStaticServicesMonitor())
			health := &proxyHealth{}
			health.setReady()
			router := gin.New()
			adminControllers.NewShutdownController(runtime).Register(router.Group("/shutdown"))
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, "/shutdown/stop/graceful", nil)
			responseDone := make(chan struct{})
			go func() {
				router.ServeHTTP(response, request)
				close(responseDone)
			}()

			select {
			case <-manager.entered:
			case <-time.After(time.Second):
				t.Fatal("graceful shutdown did not reach manager cleanup")
			}
			// The old startup order promoted this handler before installing the hook. Installing during an early
			// graceful stop must still clear readiness and must synchronize access to the hook.
			runtime.SetShutdownHook(health.stop)
			assert.False(t, health.Ready(), "the early graceful stop must not miss readiness clearing")
			close(manager.release)
			select {
			case <-responseDone:
			case <-time.After(time.Second):
				t.Fatal("graceful shutdown response did not finish")
			}
			assert.Equal(t, http.StatusOK, response.Code)
		})
	}
}

type initialSyncCompleter interface {
	completeInitialSync(func()) bool
}

// runInitialSyncCallback keeps the regression runnable against the original head, which used a separate check.
func runInitialSyncCallback(health *proxyHealth, callback func()) bool {
	if completer, ok := interface{}(health).(initialSyncCompleter); ok {
		return completer.completeInitialSync(callback)
	}
	if !health.canCompleteInitialSync() {
		return false
	}
	callback()
	return true
}

func TestProxyInitialSyncCompletionIsAtomicWithStop(t *testing.T) {
	health := &proxyHealth{}
	gate := newSourceGate(false)
	entered := make(chan struct{})
	release := make(chan struct{})
	completed := make(chan bool, 1)
	var monitorStarts atomic.Int64
	go func() {
		completed <- runInitialSyncCallback(health, func() {
			close(entered)
			<-release
			gate.open()
			monitorStarts.Add(1)
		})
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("initial sync callback did not start")
	}

	stopDone := make(chan struct{})
	go func() {
		health.stop()
		close(stopDone)
	}()
	stopReturnedBeforeCallback := false
	select {
	case <-stopDone:
		stopReturnedBeforeCallback = true
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	assert.True(t, <-completed)
	select {
	case <-stopDone:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not finish after the initial sync callback")
	}
	assert.False(t, stopReturnedBeforeCallback, "shutdown must wait for an in-flight gate and monitor transition")
	assert.True(t, gate.isOpen())
	assert.Equal(t, int64(1), monitorStarts.Load())

	lateGate := newSourceGate(false)
	assert.False(t, runInitialSyncCallback(health, func() {
		lateGate.open()
		monitorStarts.Add(1)
	}), "a callback after stop must be rejected")
	assert.False(t, lateGate.isOpen(), "a late callback must not open the writer gate")
	assert.Equal(t, int64(1), monitorStarts.Load(), "a late callback must not restart monitors")
}

func TestProxySDKServeExitClearsReadiness(t *testing.T) {
	listener := &failingSDKListener{entered: make(chan struct{}), release: make(chan struct{})}
	api := &API{server: &http.Server{Handler: http.NotFoundHandler()}}
	health := &proxyHealth{}
	result := serveProxySDKOnListener(api, health, listener)

	select {
	case <-listener.entered:
	case <-time.After(time.Second):
		t.Fatal("SDK server did not enter Accept")
	}
	assert.True(t, health.Ready())
	close(listener.release)
	err := <-result
	require.Error(t, err)
	var initErr *common.InitializationError
	assert.True(t, errors.As(err, &initErr), "serve failure must be a typed startup/serve error")
	assert.False(t, health.Ready())
	health.setReady()
	assert.False(t, health.Ready())
}

type failingSDKListener struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (l *failingSDKListener) Accept() (net.Conn, error) {
	l.once.Do(func() { close(l.entered) })
	<-l.release
	return nil, errors.New("permanent accept failure")
}
func (l *failingSDKListener) Close() error   { return nil }
func (l *failingSDKListener) Addr() net.Addr { return &net.TCPAddr{} }

func TestServeProxySDKBindFailure(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer occupied.Close()
	api := &API{server: &http.Server{Addr: occupied.Addr().String(), Handler: http.NotFoundHandler()}}
	health := &proxyHealth{}
	health.setReady()

	result, err := serveProxySDK(api, health, nil)
	require.Error(t, err)
	assert.Nil(t, result)
	assert.False(t, health.Ready())
	var initErr *common.InitializationError
	assert.True(t, errors.As(err, &initErr))
}

type blockingSyncManager struct {
	entered chan struct{}
	release chan struct{}
}

func (m *blockingSyncManager) Start()          {}
func (m *blockingSyncManager) IsRunning() bool { return false }
func (m *blockingSyncManager) Stop() {
	close(m.entered)
	<-m.release
}
func (m *blockingSyncManager) StartBGSync(chan int, bool, func()) error { return nil }

var _ synchronizer.Manager = (*blockingSyncManager)(nil)

func TestProxyShutdownClearsReadinessBeforeCleanup(t *testing.T) {
	manager := &blockingSyncManager{entered: make(chan struct{}), release: make(chan struct{})}
	app := newStaticAppMonitor()
	services := newStaticServicesMonitor()
	runtime := common.NewRuntime(true, manager, logging.NewLogger(nil), "test", nil, nil, app, services)
	health := &proxyHealth{}
	health.setReady()
	runtime.SetShutdownHook(health.stop)

	done := make(chan struct{})
	go func() {
		runtime.Shutdown()
		close(done)
	}()
	select {
	case <-manager.entered:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not reach manager cleanup")
	}
	assert.False(t, health.Ready(), "readiness clears before blocking cleanup")
	close(manager.release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not finish")
	}
	blocked := make(chan struct{})
	go func() {
		runtime.Block()
		close(blocked)
	}()
	select {
	case <-blocked:
	case <-time.After(time.Second):
		t.Fatal("runtime did not unblock")
	}
}
