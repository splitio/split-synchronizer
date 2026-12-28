package proxy

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/stretchr/testify/require"
)

func TestStopAllDeadlineAndUndrainedWork(t *testing.T) {
	t.Run("serving fences and repeated shutdown are idempotent", func(t *testing.T) {
		runtime, _ := newRefreshRuntime(t)
		for _, reference := range runtime.order {
			require.NoError(t, runtime.refreshCell(context.Background(), reference))
		}
		for _, health := range runtime.CellHealth() {
			require.True(t, health.Ready)
			require.True(t, health.Serving)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		require.NoError(t, runtime.Shutdown(ctx))
		for _, health := range runtime.CellHealth() {
			require.False(t, health.Ready)
			require.False(t, health.Serving)
		}
		require.NoError(t, runtime.Shutdown(context.Background()))
		require.NoError(t, runtime.Close())
		expired, expire := context.WithCancel(context.Background())
		expire()
		for range 20 {
			require.NoError(t, runtime.Shutdown(expired), "a completed result does not depend on a later caller's context")
		}
	})

	t.Run("parallel cell close stops at the absolute deadline", func(t *testing.T) {
		ctx := context.Background()
		cfg, advanced, _ := newRefreshConfig(t)
		runtime, statuses := NewMultiEnvironmentRuntime(ctx, cfg, advanced)
		require.NotNil(t, runtime, "%+v", statuses)
		closeStarted := make(chan struct{}, len(runtime.order))
		releaseClose := make(chan struct{})
		for _, reference := range runtime.order {
			cell, err := runtime.resolve(reference)
			require.NoError(t, err)
			cell.generations = NewGenerationSet()
			candidate, err := cell.generations.TryStartCandidate()
			require.NoError(t, err)
			require.NoError(t, candidate.Publish(GenerationSpec{
				Identity: GenerationIdentity{
					CellReference: reference,
					EnvironmentID: "environment",
					Number:        1,
				},
				Stores: map[string]*GenerationStore{
					"blocking": NewGenerationStore(struct{}{}, func() error {
						closeStarted <- struct{}{}
						<-releaseClose
						return nil
					}),
				},
				HistoryFloor:    -1,
				FlagSpecVersion: "1.0",
			}))
		}

		shutdownCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		shutdownResult := make(chan error, 1)
		go func() { shutdownResult <- runtime.Shutdown(shutdownCtx) }()
		for range runtime.order {
			select {
			case <-closeStarted:
			case <-time.After(time.Second):
				t.Fatal("not every cell close started in parallel")
			}
		}
		cancel()
		select {
		case err := <-shutdownResult:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(time.Second):
			t.Fatal("shutdown did not stop at the caller deadline")
		}
		for _, health := range runtime.CellHealth() {
			require.False(t, health.Ready)
			require.False(t, health.Serving)
		}
		require.ErrorIs(t, runtime.Shutdown(context.Background()), context.Canceled)

		close(releaseClose)
		for _, cell := range runtime.cells {
			require.NoError(t, cell.generations.Close())
		}
	})

	t.Run("stuck worker stops at the absolute deadline", func(t *testing.T) {
		cfg, advanced, _ := newRefreshConfig(t)
		runtime, statuses := NewMultiEnvironmentRuntime(context.Background(), cfg, advanced)
		require.NotNil(t, runtime, "%+v", statuses)
		runtime.workers.Add(1)
		workerReleased := false
		defer func() {
			if !workerReleased {
				runtime.workers.Done()
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		started := time.Now()
		shutdownResult := make(chan error, 1)
		go func() { shutdownResult <- runtime.Shutdown(ctx) }()
		select {
		case err := <-shutdownResult:
			require.ErrorIs(t, err, context.DeadlineExceeded)
		case <-time.After(time.Second):
			runtime.workers.Done()
			workerReleased = true
			<-shutdownResult
			t.Fatal("a stuck worker held shutdown beyond its absolute deadline")
		}
		require.Less(t, time.Since(started), time.Second)
		for _, health := range runtime.CellHealth() {
			require.False(t, health.Ready)
			require.False(t, health.Serving)
		}
		require.ErrorIs(t, runtime.Shutdown(context.Background()), context.DeadlineExceeded)
		runtime.workers.Done()
		workerReleased = true
	})

	t.Run("held pins drain asynchronously while new pins stay fenced", func(t *testing.T) {
		runtime, _ := newRefreshRuntime(t)
		require.NoError(t, runtime.refreshCell(context.Background(), "cell-a"))
		cell, err := runtime.resolve("cell-a")
		require.NoError(t, err)
		pin, err := cell.generations.Pin()
		require.NoError(t, err)
		pinReleased := false
		defer func() {
			if !pinReleased {
				_ = pin.Release()
			}
		}()
		shutdownResult := make(chan error, 1)
		go func() { shutdownResult <- runtime.Shutdown(context.Background()) }()
		select {
		case err := <-shutdownResult:
			require.NoError(t, err, "an established reader must not hold process shutdown hostage")
		case <-time.After(time.Second):
			_ = pin.Release()
			pinReleased = true
			<-shutdownResult
			t.Fatal("shutdown waited for an established generation pin")
		}
		_, err = cell.generations.Pin()
		require.ErrorIs(t, err, ErrGenerationClosed)
		require.NoError(t, pin.Release())
		pinReleased = true
		require.NoError(t, runtime.Shutdown(context.Background()))
	})

	t.Run("close diagnostics contain only safe cell identities", func(t *testing.T) {
		cfg, advanced, _ := newRefreshConfig(t)
		runtime, statuses := NewMultiEnvironmentRuntime(context.Background(), cfg, advanced)
		require.NotNil(t, runtime, "%+v", statuses)
		for _, reference := range runtime.order {
			cell, err := runtime.resolve(reference)
			require.NoError(t, err)
			cell.generations = NewGenerationSet()
			candidate, err := cell.generations.TryStartCandidate()
			require.NoError(t, err)
			require.NoError(t, candidate.Publish(GenerationSpec{
				Identity:        GenerationIdentity{CellReference: reference, EnvironmentID: "environment", Number: 1},
				HistoryFloor:    -1,
				FlagSpecVersion: "1.0",
				Stores: map[string]*GenerationStore{
					"store": NewGenerationStore(struct{}{}, func() error { return errors.New("sensitive local path") }),
				},
			}))
		}
		err := runtime.Shutdown(context.Background())
		require.Error(t, err)
		require.Contains(t, err.Error(), `cell "cell-a"`)
		require.NotContains(t, err.Error(), "sensitive local path")
	})
}

type shutdownStopFunc func()

func (f shutdownStopFunc) Stop() { f() }

func TestAPIShutdownDrainsRequests(t *testing.T) {
	requestStarted := make(chan struct{})
	releaseRequest := make(chan struct{})
	api := &API{
		maxConnections: 8,
		server: &http.Server{Handler: http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
			close(requestStarted)
			<-releaseRequest
			response.WriteHeader(http.StatusNoContent)
		})},
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	serveDone := make(chan error, 1)
	go func() { serveDone <- api.serve(listener) }()
	url := "http://" + listener.Addr().String()
	requestDone := make(chan error, 1)
	go func() {
		response, err := http.Get(url)
		if err == nil {
			err = response.Body.Close()
		}
		requestDone <- err
	}()
	select {
	case <-requestStarted:
	case <-time.After(time.Second):
		t.Fatal("request did not reach the handler")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- api.Shutdown(ctx) }()
	freshClient := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	require.Eventually(t, func() bool {
		response, err := freshClient.Get(url)
		if err != nil {
			return true
		}
		_ = response.Body.Close()
		return false
	}, time.Second, 5*time.Millisecond, "shutdown must close new intake while the old request drains")
	select {
	case err := <-shutdownDone:
		t.Fatalf("shutdown returned before the active request drained: %v", err)
	default:
	}
	close(releaseRequest)
	require.NoError(t, <-requestDone)
	require.NoError(t, <-shutdownDone)
	require.ErrorIs(t, <-serveDone, http.ErrServerClosed)
	require.NoError(t, api.Close())
}

func TestRedisStateStopperSharesDeadline(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	stop := newRedisStateStopper(shutdownStopFunc(func() {
		calls.Add(1)
		close(started)
		<-release
	}), logging.NewLogger(nil))
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { first <- stop(ctx) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("Redis stop did not start")
	}
	cancel()
	require.ErrorIs(t, <-first, context.Canceled)
	second := make(chan error, 1)
	go func() { second <- stop(context.Background()) }()
	select {
	case err := <-second:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("repeated Redis cleanup started a second wait")
	}
	require.Equal(t, int32(1), calls.Load())
	close(release)
}
