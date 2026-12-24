package proxy

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/splitio/split-synchronizer/v5/splitio/common"
	pTasks "github.com/splitio/split-synchronizer/v5/splitio/proxy/tasks"
)

type channelShutdownServer struct {
	name     string
	started  chan<- string
	release  <-chan struct{}
	finished *atomic.Int32
}

func (s *channelShutdownServer) Shutdown(context.Context) error {
	s.started <- s.name
	<-s.release
	s.finished.Add(1)
	return nil
}

type recordingDeferredQueue struct {
	name              string
	task              *pTasks.DeferredRecordingTaskImpl
	started           chan<- string
	shutdownsFinished *atomic.Int32
	ctx               context.Context
	deadline          time.Time
	finishedAtFlush   int32
}

func (q *recordingDeferredQueue) Flush(ctx context.Context) {
	q.ctx = ctx
	q.deadline, _ = ctx.Deadline()
	q.finishedAtFlush = q.shutdownsFinished.Load()
	q.started <- q.name
	q.task.Flush(ctx)
}

func TestProxyShutdownStopsBothServersBeforeFlushingQueues(t *testing.T) {
	logger := &startTestLogger{}
	tasks := []*pTasks.DeferredRecordingTaskImpl{
		pTasks.NewImpressionsFlushTask(nil, logger, 60, 1, 1),
		pTasks.NewImpressionCountFlushTask(nil, logger, 60, 1, 1),
		pTasks.NewEventsFlushTask(nil, logger, 60, 1, 1),
		pTasks.NewTelemetryConfigFlushTask(nil, logger, 60, 1, 1),
		pTasks.NewTelemetryUsageFlushTask(nil, logger, 60, 1, 1),
		pTasks.NewTelemetryKeysClientSideFlushTask(nil, logger, 60, 1, 1),
		pTasks.NewTelemetryKeysServerSideFlushTask(nil, logger, 60, 1, 1),
	}

	shutdownStarted := make(chan string, 2)
	flushStarted := make(chan string, len(tasks))
	sdkRelease := make(chan struct{})
	adminRelease := make(chan struct{})
	var sdkReleaseOnce sync.Once
	var adminReleaseOnce sync.Once
	releaseSDK := func() { sdkReleaseOnce.Do(func() { close(sdkRelease) }) }
	releaseAdmin := func() { adminReleaseOnce.Do(func() { close(adminRelease) }) }
	t.Cleanup(releaseSDK)
	t.Cleanup(releaseAdmin)

	var shutdownsFinished atomic.Int32
	sdk := &channelShutdownServer{name: "sdk", started: shutdownStarted, release: sdkRelease, finished: &shutdownsFinished}
	admin := &channelShutdownServer{name: "admin", started: shutdownStarted, release: adminRelease, finished: &shutdownsFinished}
	queues := make([]deferredFlushQueue, 0, len(tasks))
	recorders := make([]*recordingDeferredQueue, 0, len(tasks))
	for i, task := range tasks {
		if err := task.Stage("s4-private-residue-payload"); err != nil {
			t.Fatalf("Stage queue %d: %v", i, err)
		}
		recorder := &recordingDeferredQueue{
			name:              string(rune('a' + i)),
			task:              task,
			started:           flushStarted,
			shutdownsFinished: &shutdownsFinished,
		}
		recorders = append(recorders, recorder)
		queues = append(queues, recorder)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	wantDeadline, ok := ctx.Deadline()
	if !ok {
		t.Fatal("shutdown context has no deadline")
	}
	done := make(chan struct{})
	go func() {
		proxyShutdown(ctx, sdk, admin, queues...)
		close(done)
	}()

	startedServers := make(map[string]bool)
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for len(startedServers) < 2 {
		select {
		case name := <-shutdownStarted:
			startedServers[name] = true
		case <-timer.C:
			t.Fatalf("SDK and admin Shutdown did not start concurrently; got %v", startedServers)
		}
	}

	releaseSDK()
	select {
	case name := <-flushStarted:
		t.Fatalf("queue %s flushed before admin Shutdown finished", name)
	case <-time.After(50 * time.Millisecond):
	}
	<-ctx.Done()
	releaseAdmin()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("proxy shutdown did not finish after both servers were released")
	}
	for i, recorder := range recorders {
		if recorder.ctx == nil {
			t.Errorf("queue %d was not flushed", i)
			continue
		}
		if recorder.ctx != ctx {
			t.Errorf("queue %d received a different context", i)
		}
		if !recorder.deadline.Equal(wantDeadline) {
			t.Errorf("queue %d deadline = %s, want %s", i, recorder.deadline, wantDeadline)
		}
		if recorder.finishedAtFlush != 2 {
			t.Errorf("queue %d flushed after %d server shutdowns, want 2", i, recorder.finishedAtFlush)
		}
	}
	if !logger.has("Deferred recording flush deadline reached; accepted but unconfirmed batches: 1") {
		t.Errorf("timeout residue was not logged by the concrete Flush implementation; logs:\n%s", logger.dump())
	}
}

func TestServeUntilShutdownReturnsInitErrorsAndNilOnShutdown(t *testing.T) {
	tests := []struct {
		name        string
		serverName  string
		addr        string
		startErr    error
		exitCode    int
		wantCode    int
		wantFailure bool
	}{
		{name: "SDK failure", serverName: "proxy API", addr: "127.0.0.1:31001", startErr: errors.New("sdk bind"), exitCode: common.ExitTaskInitialization, wantCode: 5, wantFailure: true},
		{name: "admin failure", serverName: "admin server", addr: "127.0.0.1:31002", startErr: errors.New("admin bind"), exitCode: common.ExitAdminError, wantCode: 6, wantFailure: true},
		{name: "nil is normal", serverName: "proxy API", addr: "127.0.0.1:31003", startErr: nil, exitCode: common.ExitTaskInitialization},
		{name: "server closed is normal", serverName: "admin server", addr: "127.0.0.1:31004", startErr: http.ErrServerClosed, exitCode: common.ExitAdminError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			startCalled := make(chan struct{})
			blockRelease := make(chan struct{})
			blockExited := make(chan struct{})
			var releaseOnce sync.Once
			releaseBlock := func() { releaseOnce.Do(func() { close(blockRelease) }) }
			t.Cleanup(releaseBlock)
			spec := serverSpec{
				name: tt.serverName,
				addr: tt.addr,
				start: func() error {
					close(startCalled)
					return tt.startErr
				},
				exitCode: tt.exitCode,
			}
			done := make(chan error, 1)
			go func() {
				done <- serveUntilShutdown(func() {
					<-blockRelease
					close(blockExited)
				}, spec)
			}()

			if !tt.wantFailure {
				select {
				case <-startCalled:
				case err := <-done:
					t.Fatalf("serveUntilShutdown returned before the server result: %v", err)
				case <-time.After(time.Second):
					t.Fatal("server Start was not called")
				}
				select {
				case err := <-done:
					t.Fatalf("serveUntilShutdown returned before Block: %v", err)
				case <-time.After(50 * time.Millisecond):
				}
				releaseBlock()
			}

			var err error
			select {
			case err = <-done:
			case <-time.After(time.Second):
				t.Fatal("serveUntilShutdown did not return promptly")
			}
			if !tt.wantFailure {
				if err != nil {
					t.Fatalf("normal shutdown returned error: %v", err)
				}
			} else {
				var initErr *common.InitializationError
				if !errors.As(err, &initErr) {
					t.Fatalf("error = %v, want *common.InitializationError", err)
				}
				if initErr.ExitCode() != tt.wantCode {
					t.Errorf("exit code = %d, want %d", initErr.ExitCode(), tt.wantCode)
				}
				releaseBlock()
			}
			select {
			case <-blockExited:
			case <-time.After(time.Second):
				t.Fatal("Block goroutine did not clean up")
			}
		})
	}
}
