package proxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/splitio/go-split-commons/v10/conf"
	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/synchronizer"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	adminControllers "github.com/splitio/split-synchronizer/v5/splitio/admin/controllers"
	"github.com/splitio/split-synchronizer/v5/splitio/common"
	"github.com/splitio/split-synchronizer/v5/splitio/common/snapshot"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/splitio/split-synchronizer/v5/splitio/util"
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
	t.Run("hook installed during an early graceful stop", func(t *testing.T) {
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

// Readiness must drop as soon as a stop begins, even while the initial sync callback is stuck in its telemetry call.
// Cleanup still waits for the callback, and nothing completes after the stop.
func TestProxyStopClearsReadinessWhileInitialSyncTelemetryIsBlocked(t *testing.T) {
	manager := &blockingSyncManager{entered: make(chan struct{}), release: make(chan struct{})}
	close(manager.release)
	runtime := common.NewRuntime(true, manager, logging.NewLogger(nil), "test", nil, nil, newStaticAppMonitor(), newStaticServicesMonitor())
	health := &proxyHealth{}
	health.setReady()
	runtime.SetShutdownHook(health.stop)

	gate := newSourceGate(false)
	telemetryEntered := make(chan struct{})
	telemetryRelease := make(chan struct{})
	var monitorStarts atomic.Int64
	completed := make(chan bool, 1)
	go func() {
		completed <- health.completeInitialSync(func() {
			gate.open()
			monitorStarts.Add(1)
			close(telemetryEntered)
			<-telemetryRelease
		})
	}()
	select {
	case <-telemetryEntered:
	case <-time.After(time.Second):
		t.Fatal("initial sync callback did not reach telemetry")
	}

	shutdownDone := make(chan struct{})
	go func() {
		runtime.Shutdown()
		close(shutdownDone)
	}()
	assert.Eventually(t, func() bool { return !health.Ready() }, time.Second, time.Millisecond,
		"readiness must clear while the callback is still blocked")
	select {
	case <-manager.entered:
		t.Error("cleanup must not overlap an in-flight initial sync callback")
	case <-time.After(50 * time.Millisecond):
	}

	close(telemetryRelease)
	assert.True(t, <-completed)
	select {
	case <-shutdownDone:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not finish after the callback")
	}

	lateGate := newSourceGate(false)
	assert.False(t, health.completeInitialSync(func() {
		lateGate.open()
		monitorStarts.Add(1)
	}), "a callback after stop must be rejected")
	assert.False(t, lateGate.isOpen(), "a late callback must not open the writer gate")
	assert.Equal(t, int64(1), monitorStarts.Load(), "a late callback must not restart monitors")
	health.setReady()
	assert.False(t, health.Ready(), "a late completion must not restore readiness")
}

// Stop can land after the retry loop has checked for cancellation and before it launches the manager.
func TestInitialSyncRetryStopBeforeAttemptDoesNotStartManager(t *testing.T) {
	status := make(chan int, 1)
	manager := &failingStartManager{status: status}
	retry, err := startBGSync(manager, status, true, func() {})
	require.ErrorIs(t, err, errRetrying)
	require.Equal(t, int64(1), manager.starts.Load())

	attempt := retry.attempt
	attempted := make(chan bool, 1)
	retry.attempt = func() bool {
		retry.Stop()
		ok := attempt()
		attempted <- ok
		return ok
	}
	retry.Start()
	select {
	case ok := <-attempted:
		assert.False(t, ok)
	case <-time.After(time.Second):
		t.Fatal("retry attempt did not return")
	}
	assert.Never(t, func() bool { return manager.starts.Load() > 1 }, 50*time.Millisecond, time.Millisecond,
		"no manager can start after Stop completes")
}

type failingStartManager struct {
	blockingSyncManager
	status chan int
	starts atomic.Int64
}

func (m *failingStartManager) Start() {
	m.starts.Add(1)
	m.status <- synchronizer.Error
}

// startWithBlockedTelemetry runs Start with a warm snapshot and returns once the background initial sync is stuck in its
// telemetry call, which stays blocked until release is called.
func startWithBlockedTelemetry(t *testing.T, prefix string) (*startTestLogger, string, <-chan error, func()) {
	t.Helper()
	var splitCalls atomic.Int64
	telemetryEntered := make(chan struct{})
	telemetryRelease := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(telemetryRelease) }) }
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/metrics/config") {
			enterOnce.Do(func() { close(telemetryEntered) })
			<-telemetryRelease
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/splitChanges") {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		if splitCalls.Add(1) == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		since := r.URL.Query().Get("since")
		_, _ = fmt.Fprintf(w, `{"splits":[],"since":%s,"till":%s}`, since, since)
	}))
	t.Cleanup(cloud.Close)
	t.Cleanup(release)

	cfg := startTestConfig(t, cloud.URL, prefix)
	startSeedRedisFlags(t, cfg)
	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	base := fmt.Sprintf("http://127.0.0.1:%d", cfg.Admin.Port)
	select {
	case <-telemetryEntered:
	case <-time.After(30 * time.Second):
		t.Fatal("the background initial sync never reached telemetry")
	}
	status, _ := bootReportGetJSON(t, base+"/health/readiness")
	require.Equal(t, http.StatusOK, status)

	return logger, base, done, release
}

// Through Start: a graceful admin shutdown during a blocked telemetry call must report not-ready right away.
func TestProxyReadinessClearsDuringBlockedInitialSyncTelemetry(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}
	_, base, done, release := startWithBlockedTelemetry(t, startTestPrefix(t))
	stopped := make(chan error, 1)
	go func() {
		resp, err := http.Get(base + "/shutdown/stop/graceful")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				err = fmt.Errorf("graceful stop answered %d", resp.StatusCode)
			}
		}
		stopped <- err
	}()
	assert.Eventually(t, func() bool {
		status, body := bootReportGetJSON(t, base+"/health/readiness")
		return status == http.StatusServiceUnavailable && body["ready"] == false
	}, 2*time.Second, 10*time.Millisecond, "readiness must clear while telemetry is blocked")
	status, _ := bootReportGetJSON(t, base+"/health/liveness")
	assert.Equal(t, http.StatusOK, status)

	release()
	select {
	case err := <-stopped:
		assert.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("graceful stop did not answer")
	}
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Start did not return after the graceful stop")
	}
}

// A force stop must end the process while the initial sync callback is still stuck in its telemetry call, also when a
// graceful stop is already waiting on that callback.
func TestProxyForceShutdownExitsWhileInitialSyncTelemetryIsBlocked(t *testing.T) {
	const modeEnv, prefixEnv, forceSent = "PROXY_FORCE_STOP_MODE", "PROXY_FORCE_STOP_PREFIX", "force stop requested"
	mode := os.Getenv(modeEnv)
	if mode == "" {
		startRequireRedis(t)
		for _, mode := range []string{"force", "force after graceful", "force after SIGTERM"} {
			t.Run(mode, func(t *testing.T) {
				cmd := exec.Command(os.Args[0], "-test.run=^TestProxyForceShutdownExitsWhileInitialSyncTelemetryIsBlocked$", "-test.v")
				// The child dies without running its cleanups, so the parent owns its Redis keys and temp files.
				cmd.Env = append(os.Environ(), modeEnv+"="+mode, prefixEnv+"="+startTestPrefix(t), "TMPDIR="+t.TempDir())
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, "child output:\n%s", out)
				require.Contains(t, string(out), forceSent)
				require.NotContains(t, string(out), "--- ", "the force stop must end the process before the test does:\n%s", out)
			})
		}
		return
	}

	_, base, _, _ := startWithBlockedTelemetry(t, os.Getenv(prefixEnv))
	switch mode {
	case "force after graceful":
		go func() { _, _ = http.Get(base + "/shutdown/stop/graceful") }()
	case "force after SIGTERM":
		require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))
	}
	if mode != "force" {
		require.Eventually(t, func() bool {
			status, _ := bootReportGetJSON(t, base+"/health/readiness")
			return status == http.StatusServiceUnavailable
		}, 2*time.Second, 10*time.Millisecond)
	}
	fmt.Println(forceSent)
	go func() { _, _ = http.Get(base + "/shutdown/stop/force") }()
	// Race builds sleep for a second on exit, and telemetry is never released, so any exit in this window is unblocked.
	time.Sleep(5 * time.Second)
	t.Fatal("the process is still running after the force stop")
}

// A delivered SIGTERM still waits for the in-flight callback and then runs the whole cleanup.
func TestProxySIGTERMCleansUpAfterBlockedInitialSyncTelemetry(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}
	logger, base, done, release := startWithBlockedTelemetry(t, startTestPrefix(t))
	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))
	require.Eventually(t, func() bool {
		status, _ := bootReportGetJSON(t, base+"/health/readiness")
		return status == http.StatusServiceUnavailable
	}, 2*time.Second, 10*time.Millisecond, "readiness must clear while telemetry is blocked")
	assert.False(t, logger.has("Shutdown complete"), "cleanup waits for the callback")

	release()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Start did not return after SIGTERM")
	}
	assert.True(t, logger.has("Shutdown complete"))
}

// A launch that happened just before Stop can reach the manager after syncManager.Stop found it idle.
func TestLateManagerStartAfterStopArmsNothing(t *testing.T) {
	health := &proxyHealth{}
	inner := &countingSynchronizer{}
	status := make(chan int, 1)
	manager, err := synchronizer.NewSynchronizerManager(&stopAwareSynchronizer{Synchronizer: inner, health: health},
		logging.NewLogger(nil), conf.AdvancedConfig{}, nil, nil, status, nil, dtos.Metadata{}, nil, nil)
	require.NoError(t, err)

	health.stop()
	manager.Stop()
	manager.Start() // any periodic task would panic: countingSynchronizer implements SyncAll only

	assert.Equal(t, synchronizer.Error, <-status)
	assert.False(t, manager.IsRunning())
	assert.Zero(t, inner.calls.Load())
}

// TestRealManagerStartReturnsAfterError pins the go-split-commons contract that startBGSync relies on: a real
// ManagerImpl whose SyncAll fails sends Error and returns from Start, so the goroutine running Start finishes.
func TestRealManagerStartReturnsAfterError(t *testing.T) {
	status := make(chan int, 1)
	manager, err := synchronizer.NewSynchronizerManager(&failingSyncAllSynchronizer{},
		logging.NewLogger(nil), conf.AdvancedConfig{}, nil, nil, status, nil, dtos.Metadata{}, nil, nil)
	require.NoError(t, err)

	done := make(chan struct{})
	go func() {
		defer close(done)
		manager.Start()
	}()

	select {
	case st := <-status:
		assert.Equal(t, synchronizer.Error, st)
	case <-time.After(5 * time.Second):
		t.Fatal("manager did not send Error after a failed SyncAll")
	}

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("manager.Start did not return after sending Error")
	}
	assert.False(t, manager.IsRunning())
}

// failingSyncAllSynchronizer implements only SyncAll, which fails. The Error path calls nothing else.
type failingSyncAllSynchronizer struct {
	synchronizer.Synchronizer
}

func (s *failingSyncAllSynchronizer) SyncAll() error {
	return errors.New("sync all failed")
}

type countingSynchronizer struct {
	synchronizer.Synchronizer
	calls atomic.Int64
}

func (s *countingSynchronizer) SyncAll() error {
	s.calls.Add(1)
	return nil
}

// A force-fresh boot that falls back to a snapshot holding an empty segment must finish its first sync, serve the SDK
// port and keep the restored data, with Redis state enabled or disabled.
func TestStartForceFreshSnapshotWithEmptySegmentBecomesReady(t *testing.T) {
	for _, c := range []struct {
		name  string
		redis bool
	}{{name: "redis enabled", redis: true}, {name: "redis disabled"}} {
		t.Run(c.name, func(t *testing.T) {
			if c.redis {
				startRequireRedis(t)
			}
			if !isolatedStartTest(t) {
				return
			}
			var mtx sync.Mutex
			var emptySinces []string
			cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
				switch {
				case strings.HasSuffix(r.URL.Path, "/splitChanges"):
					_, _ = fmt.Fprintf(w, `{"splits":[],"since":%d,"till":%d}`, since, since)
				case strings.Contains(r.URL.Path, "/segmentChanges/"):
					name := path.Base(r.URL.Path)
					if name == "seg_empty" {
						mtx.Lock()
						emptySinces = append(emptySinces, r.URL.Query().Get("since"))
						mtx.Unlock()
					}
					_, _ = fmt.Fprintf(w, `{"name":%q,"added":[],"removed":[],"since":%d,"till":%d}`, name, since, max(since, 1000))
				default:
					_, _ = w.Write([]byte(`{}`))
				}
			}))
			t.Cleanup(cloud.Close)

			cfg := startTestConfig(t, cloud.URL, startTestPrefix(t))
			cfg.Initialization.ForceFreshStartup = true
			if c.redis {
				startSeedRedisFlags(t, cfg)
			} else {
				cfg.Storage.Redis.Enabled = false
			}
			cfg.Initialization.Snapshot = writeEmptySegmentSnapshot(t, cfg)

			logger := &startTestLogger{}
			done := startInBackground(logger, cfg)
			waitForStartLog(t, done, logger, "Synchronizer tasks started", 20*time.Second)
			admin := fmt.Sprintf("http://127.0.0.1:%d", cfg.Admin.Port)
			require.Eventually(t, func() bool {
				status, _ := bootReportGetJSON(t, admin+"/health/readiness")
				return status == http.StatusOK
			}, 10*time.Second, 20*time.Millisecond)

			sdk := func(route string) map[string]any {
				req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/api/%s", cfg.Server.Port, route), nil)
				require.NoError(t, err)
				req.Header.Set("Authorization", "Bearer "+cfg.Server.ClientApikeys[0])
				resp, err := http.DefaultClient.Do(req)
				require.NoError(t, err)
				defer func() { _ = resp.Body.Close() }()
				require.Equal(t, http.StatusOK, resp.StatusCode, route)
				var body map[string]any
				require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
				return body
			}
			splits := sdk("splitChanges?since=-1")["splits"].([]any)
			require.Len(t, splits, 1)
			assert.Equal(t, "segmentFlag", splits[0].(map[string]any)["name"])
			assert.Empty(t, sdk("segmentChanges/seg_empty?since=-1")["added"])
			assert.Equal(t, []any{"member"}, sdk("segmentChanges/seg_members?since=-1")["added"])
			assert.Equal(t, []any{"gone"}, sdk("segmentChanges/seg_tombstones?since=1")["removed"])
			assert.Equal(t, []any{map[string]any{"id": "", "name": "seg_members"}}, sdk("mySegments/member")["mySegments"])

			_, body := bootReportGetJSON(t, admin+"/admin/observability")
			report := bootReportField(t, body, "bootReport")
			assert.Equal(t, "snapshotFile", report["source"])
			assert.Equal(t, float64(3), report["segments"])
			assert.Equal(t, float64(0), report["skippedSegments"])
			assert.Equal(t, true, report["initialSyncComplete"])

			mtx.Lock()
			defer mtx.Unlock()
			require.GreaterOrEqual(t, len(emptySinces), 2)
			assert.Equal(t, []string{"-1", "1000"}, emptySinces[:2])
		})
	}
}

// writeEmptySegmentSnapshot writes a snapshot with one flag that references an empty segment, one with a member and one
// with only a tombstone, stored through the same storage calls a running proxy uses.
func writeEmptySegmentSnapshot(t *testing.T, cfg *pconf.Main) string {
	t.Helper()
	logger := logging.NewLogger(nil)
	dbPath := filepath.Join(t.TempDir(), "payload.db")
	db, err := persistent.NewBoltWrapper(dbPath, nil)
	require.NoError(t, err)

	flag := startTestFlag("segmentFlag", 5)
	for _, name := range []string{"seg_empty", "seg_members", "seg_tombstones"} {
		flag.Conditions = append(flag.Conditions, dtos.ConditionDTO{
			ConditionType: "ROLLOUT",
			MatcherGroup: dtos.MatcherGroupDTO{Combiner: "AND", Matchers: []dtos.MatcherDTO{{
				MatcherType:        "IN_SEGMENT",
				UserDefinedSegment: &dtos.UserDefinedSegmentMatcherDataDTO{SegmentName: name},
			}}},
		})
	}
	persistent.NewSplitChangesCollection(db, logger).Update([]dtos.SplitDTO{flag}, nil, 5)
	segments := storage.NewProxySegmentStorage(db, logger, false)
	require.NoError(t, segments.Update("seg_empty", set.NewSet(), set.NewSet(), 1000))
	require.NoError(t, segments.Update("seg_members", set.NewSet("member"), set.NewSet(), 1000))
	require.NoError(t, segments.Update("seg_tombstones", set.NewSet(), set.NewSet("gone"), 1000))
	require.NoError(t, db.Discard())

	payload, err := os.ReadFile(dbPath)
	require.NoError(t, err)
	hash := util.HashAPIKey(cfg.Apikey + cfg.FlagSpecVersion + strings.Join(cfg.FlagSetsFilter, "::"))
	return writeTestSnapshot(t, snapshot.Metadata{Version: 1, Storage: 1, Hash: strconv.Itoa(int(hash)), FlagSpecVersion: cfg.FlagSpecVersion}, payload)
}

type recordingLogger struct {
	logging.LoggerInterface
	errors, debugs []string
}

func (l *recordingLogger) Error(msg ...interface{}) { l.errors = append(l.errors, fmt.Sprint(msg...)) }
func (l *recordingLogger) Debug(msg ...interface{}) { l.debugs = append(l.debugs, fmt.Sprint(msg...)) }

func TestStopQuietLoggerDemotesOnlyTheStopSentinel(t *testing.T) {
	rec := &recordingLogger{}
	l := stopQuietLogger{LoggerInterface: rec}

	l.Error(fmt.Sprintf("error performing syncAll operation: %s", errProxyStopping))
	l.Error(fmt.Sprintf("error performing syncAll operation: %s", errors.New("cloud unreachable")))

	assert.Len(t, rec.debugs, 1)
	assert.Equal(t, []string{"error performing syncAll operation: cloud unreachable"}, rec.errors)
}

// Drives the real sync manager, so a change to the line it logs on a failed first sync fails here instead of silently
// bringing back an Error entry on every normal SIGTERM.
func TestStopQuietLoggerWithTheRealManager(t *testing.T) {
	rec := &recordingLogger{LoggerInterface: logging.NewLogger(nil)}
	health := &proxyHealth{}
	status := make(chan int, 1)
	manager, err := synchronizer.NewSynchronizerManager(&stopAwareSynchronizer{Synchronizer: &countingSynchronizer{}, health: health},
		stopQuietLogger{LoggerInterface: rec}, conf.AdvancedConfig{}, nil, nil, status, nil, dtos.Metadata{}, nil, nil)
	require.NoError(t, err)

	health.stop()
	manager.Stop()
	manager.Start()

	assert.Equal(t, synchronizer.Error, <-status)
	assert.Empty(t, rec.errors, "an expected stop must not be logged at error")
	require.Len(t, rec.debugs, 1)
	assert.Contains(t, rec.debugs[0], errProxyStopping.Error())
}

// A typed-nil readiness must answer 503, not panic into a 500 on every probe.
func TestReadinessRouteWithATypedNilHealthAnswers503(t *testing.T) {
	var health *proxyHealth
	router := gin.New()
	adminControllers.NewHealthCheckController(logging.NewLogger(nil), newStaticAppMonitor(), newStaticServicesMonitor()).
		WithProxyProbes(health).Register(router)

	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/health/readiness", nil))

	assert.Equal(t, http.StatusServiceUnavailable, response.Code)
	assert.JSONEq(t, `{"ready":false}`, response.Body.String())
}

type failingHealthWriter struct{ *httptest.ResponseRecorder }

func (failingHealthWriter) Write([]byte) (int, error) { return 0, errors.New("client went away") }

func TestBootHealthEncodeErrorsLogged(t *testing.T) {
	cfg := bootTestConfig("")
	cfg.Admin.Host = "127.0.0.1"
	cfg.Admin.Port = freeTCPPort(t)
	logger := &bootTestLogger{}
	admin, err := startBootAdmin(cfg, logger)
	require.NoError(t, err)
	t.Cleanup(admin.stop)
	handler := admin.handler.Load().(bootHandler).Handler

	paths := []string{"/health/application", "/health/liveness", "/health/readiness", "/health/dependencies"}
	for _, path := range paths {
		handler.ServeHTTP(failingHealthWriter{httptest.NewRecorder()}, httptest.NewRequest(http.MethodGet, path, nil))
	}
	assert.Equal(t, len(paths), logger.countContaining("warning", "health response was not written"))
}
