package common

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/splitio/split-synchronizer/v5/splitio/common/impressionlistener"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/application"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/services"

	"github.com/splitio/go-split-commons/v10/synchronizer"
	"github.com/splitio/go-toolkit/v5/logging"
)

type lifecycleLogger struct {
	logging.LoggerInterface
}

func (lifecycleLogger) Info(_ ...interface{}) {}

type lifecycleSyncManager struct {
	synchronizer.Manager
	events chan<- string
}

func (m *lifecycleSyncManager) Stop() {
	m.events <- "sync manager"
}

type lifecycleImpressionListener struct {
	impressionlistener.ImpressionBulkListener
	events chan<- string
}

func (l *lifecycleImpressionListener) Stop(_ bool) error {
	l.events <- "impression listener"
	return nil
}

type lifecycleApplicationMonitor struct {
	application.MonitorIterface
	events chan<- string
}

func (m *lifecycleApplicationMonitor) Stop() {
	m.events <- "application monitor"
}

type lifecycleServicesMonitor struct {
	services.MonitorIterface
	events chan<- string
}

func (m *lifecycleServicesMonitor) Stop() {
	m.events <- "services monitor"
}

func waitForRuntimeSignal(t *testing.T, name string, signal <-chan struct{}) {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-signal:
	case <-timer.C:
		t.Errorf("timed out waiting for %s", name)
	}
}

func TestRuntimeShutdownStopsProducersBeforeProxyDrainAndReleasesBlock(t *testing.T) {
	events := make(chan string, 8)
	runtime := &RuntimeImpl{
		logger:          lifecycleLogger{},
		syncManager:     &lifecycleSyncManager{events: events},
		impListener:     &lifecycleImpressionListener{events: events},
		appMonitor:      &lifecycleApplicationMonitor{events: events},
		servicesMonitor: &lifecycleServicesMonitor{events: events},
		blocker:         make(chan struct{}),
	}

	hookStarted := make(chan context.Context, 1)
	hookRelease := make(chan struct{})
	hookReturned := make(chan struct{})
	runtime.SetProxyDrainHook(func(ctx context.Context) {
		events <- "proxy drain"
		hookStarted <- ctx
		<-hookRelease
		close(hookReturned)
	})

	blockReturned := make(chan struct{})
	go func() {
		runtime.Block()
		close(blockReturned)
	}()
	shutdownReturned := make(chan struct{})
	go func() {
		runtime.Shutdown()
		close(shutdownReturned)
	}()

	var releaseOnce sync.Once
	releaseHook := func() {
		releaseOnce.Do(func() {
			close(hookRelease)
		})
	}
	defer func() {
		releaseHook()
		waitForRuntimeSignal(t, "shutdown cleanup", shutdownReturned)
		waitForRuntimeSignal(t, "Block cleanup", blockReturned)
	}()

	for _, want := range []string{"sync manager", "impression listener", "application monitor", "services monitor"} {
		select {
		case got := <-events:
			if got != want {
				t.Fatalf("unexpected lifecycle event: got %q, want %q", got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for %s stop", want)
		}
	}

	select {
	case got := <-events:
		if got != "proxy drain" {
			t.Fatalf("unexpected event after producer stops: got %q, want proxy drain", got)
		}
	case <-shutdownReturned:
		t.Fatal("Shutdown returned without invoking the proxy drain hook")
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for proxy drain hook")
	}

	var hookCtx context.Context
	select {
	case hookCtx = <-hookStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for proxy drain context")
	}
	deadline, ok := hookCtx.Deadline()
	if !ok {
		t.Error("proxy drain context has no absolute deadline")
	} else if remaining := time.Until(deadline); remaining < 4*time.Second || remaining > 5*time.Second {
		t.Errorf("proxy drain deadline is not five seconds: remaining %s", remaining)
	}
	if err := hookCtx.Err(); err != nil {
		t.Errorf("proxy drain context is not live: %v", err)
	}
	select {
	case <-blockReturned:
		t.Error("Block returned before the proxy drain hook")
	default:
	}

	releaseHook()
	waitForRuntimeSignal(t, "proxy drain hook to return", hookReturned)
	waitForRuntimeSignal(t, "Shutdown to return", shutdownReturned)
	waitForRuntimeSignal(t, "Block to return", blockReturned)
}
