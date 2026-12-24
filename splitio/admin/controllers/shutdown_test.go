package controllers

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

type blockingShutdownRuntime struct {
	started  chan struct{}
	release  chan struct{}
	returned chan struct{}
}

func (r *blockingShutdownRuntime) Uptime() time.Duration {
	return 0
}

func (r *blockingShutdownRuntime) Shutdown() {
	close(r.started)
	<-r.release
	close(r.returned)
}

func (r *blockingShutdownRuntime) Kill() {}

func waitForShutdownSignal(t *testing.T, name string, signal <-chan struct{}) {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-signal:
	case <-timer.C:
		t.Errorf("timed out waiting for %s", name)
	}
}

func TestGracefulShutdownHandlerDoesNotWaitForRuntimeShutdown(t *testing.T) {
	runtime := &blockingShutdownRuntime{
		started:  make(chan struct{}),
		release:  make(chan struct{}),
		returned: make(chan struct{}),
	}
	controller := NewShutdownController(runtime)
	router := gin.New()
	controller.Register(router)

	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/stop/graceful", nil)
	handlerReturned := make(chan struct{})
	go func() {
		router.ServeHTTP(response, request)
		close(handlerReturned)
	}()

	var releaseOnce sync.Once
	releaseRuntime := func() {
		releaseOnce.Do(func() {
			close(runtime.release)
		})
	}
	defer func() {
		releaseRuntime()
		waitForShutdownSignal(t, "runtime shutdown cleanup", runtime.returned)
		waitForShutdownSignal(t, "handler cleanup", handlerReturned)
	}()

	waitForShutdownSignal(t, "runtime shutdown to start", runtime.started)
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-handlerReturned:
	case <-timer.C:
		t.Fatal("graceful shutdown handler waited for runtime shutdown")
	}

	if response.Code != http.StatusOK {
		t.Errorf("unexpected status: got %d, want %d", response.Code, http.StatusOK)
	}
	if response.Body.String() != "Signal has been sent: " {
		t.Errorf("unexpected body: got %q, want %q", response.Body.String(), "Signal has been sent: ")
	}

	releaseRuntime()
	waitForShutdownSignal(t, "runtime shutdown to return", runtime.returned)
}
