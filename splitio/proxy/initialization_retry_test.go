package proxy

import (
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/splitio/go-split-commons/v10/synchronizer"
)

// startCompletionManager blocks its first Start after reporting Error. The second Start reports Ready.
type startCompletionManager struct {
	synchronizer.Manager
	status        chan int
	firstStatus   int
	releaseFirst  chan struct{}
	firstReturned chan struct{}
	secondStarted chan struct{}
	starts        atomic.Int64
}

func (m *startCompletionManager) Start() {
	switch m.starts.Add(1) {
	case 1:
		m.status <- m.firstStatus
		<-m.releaseFirst
		close(m.firstReturned)
	case 2:
		close(m.secondStarted)
		m.status <- synchronizer.Ready
	default:
		m.status <- synchronizer.Error
	}
}

func TestColdRetryJoinsPreviousManagerStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := &startCompletionManager{
			status:        make(chan int, 1),
			firstStatus:   synchronizer.Error,
			releaseFirst:  make(chan struct{}),
			firstReturned: make(chan struct{}),
			secondStarted: make(chan struct{}),
		}
		type startResult struct {
			retry *initialSyncRetry
			err   error
		}
		result := make(chan startResult, 1)
		go func() {
			retry, err := startBGSync(manager, manager.status, false, func() {})
			result <- startResult{retry: retry, err: err}
		}()

		// Let the first Error reach the cold retry loop. The first Start remains blocked.
		synctest.Wait()
		// Advance the configured first backoff on synctest's virtual clock, then let the retry run or block.
		time.Sleep(coldStartBackoff(1))
		synctest.Wait()
		select {
		case <-manager.secondStarted:
			t.Error("second Manager.Start began before the first invocation returned")
		default:
		}

		close(manager.releaseFirst)
		synctest.Wait()
		// A fixed implementation may reach the first backoff only after the first Start is released.
		time.Sleep(coldStartBackoff(1))
		synctest.Wait()

		select {
		case <-manager.firstReturned:
		default:
			t.Fatal("first Manager.Start did not return after it was released")
		}
		select {
		case <-manager.secondStarted:
		default:
			t.Fatal("second Manager.Start did not begin after the first invocation returned")
		}
		select {
		case got := <-result:
			if got.retry != nil {
				t.Error("cold start returned a background retry after the second Manager.Start reported Ready")
			}
			if got.err != nil {
				t.Errorf("startBGSync error = %v, want nil", got.err)
			}
		default:
			t.Fatal("startBGSync did not complete after the second Manager.Start reported Ready")
		}
		if got := manager.starts.Load(); got != 2 {
			t.Errorf("Manager.Start calls = %d, want 2", got)
		}
	})
}

func TestStartBGSyncReturnsOnReadyBeforeManagerStartReturns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := &startCompletionManager{
			status:        make(chan int, 1),
			firstStatus:   synchronizer.Ready,
			releaseFirst:  make(chan struct{}),
			firstReturned: make(chan struct{}),
			secondStarted: make(chan struct{}),
		}
		type startResult struct {
			retry *initialSyncRetry
			err   error
		}
		result := make(chan startResult, 1)
		go func() {
			retry, err := startBGSync(manager, manager.status, false, func() {})
			result <- startResult{retry: retry, err: err}
		}()

		synctest.Wait()
		var got startResult
		returned := false
		select {
		case got = <-result:
			returned = true
		default:
			t.Error("startBGSync did not return after Manager.Start reported Ready")
		}

		close(manager.releaseFirst)
		synctest.Wait()
		if !returned {
			select {
			case got = <-result:
			default:
				t.Fatal("startBGSync did not return after the first Manager.Start was released")
			}
		}
		if got.retry != nil {
			t.Error("startBGSync returned a retry after Manager.Start reported Ready")
		}
		if got.err != nil {
			t.Errorf("startBGSync error = %v, want nil", got.err)
		}
		select {
		case <-manager.firstReturned:
		default:
			t.Fatal("first Manager.Start did not return after it was released")
		}
		if got := manager.starts.Load(); got != 1 {
			t.Errorf("Manager.Start calls = %d, want 1", got)
		}
	})
}
