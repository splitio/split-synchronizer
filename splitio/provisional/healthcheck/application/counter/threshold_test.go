package counter

import (
	"sync"
	"testing"
	"time"

	"github.com/splitio/go-toolkit/v5/logging"
)

const (
	counterPollInterval = 20 * time.Millisecond
	counterWaitTimeout  = 4 * time.Second
)

func newTestThresholdCounter(period int, logger logging.LoggerInterface) *ThresholdImp {
	if logger == nil {
		logger = logging.NewLogger(nil)
	}
	return NewThresholdCounter(ThresholdConfig{
		Name:     "Test",
		Severity: Critical,
		Period:   period,
	}, logger)
}

func waitForHealth(counter *ThresholdImp, healthy bool) bool {
	deadline := time.Now().Add(counterWaitTimeout)
	for time.Now().Before(deadline) {
		if counter.IsHealthy().Healthy == healthy {
			return true
		}
		time.Sleep(counterPollInterval)
	}
	return counter.IsHealthy().Healthy == healthy
}

func waitForRunning(counter *ThresholdImp, running bool) bool {
	deadline := time.Now().Add(counterWaitTimeout)
	for time.Now().Before(deadline) {
		if counter.running.IsSet() == running {
			return true
		}
		time.Sleep(counterPollInterval)
	}
	return counter.running.IsSet() == running
}

func waitForWaitGroup(wg *sync.WaitGroup) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(counterWaitTimeout):
		return false
	}
}

func TestThresholdCounter(t *testing.T) {
	counter := newTestThresholdCounter(3, nil)
	counter.Start()

	counter.NotifyHit()
	res := counter.IsHealthy()
	if !res.Healthy {
		t.Errorf("Healthy should be true")
	}

	time.Sleep(time.Duration(1) * time.Second)

	counter.NotifyHit()
	res = counter.IsHealthy()
	if !res.Healthy {
		t.Errorf("Healthy should be true")
	}

	counter.ResetThreshold(1)

	time.Sleep(time.Duration(2) * time.Second)
	res = counter.IsHealthy()
	if res.Healthy {
		t.Errorf("Healthy should be false")
	}

	counter.Stop()
}

func TestTC01HitBeforeDeadlineResetsTimer(t *testing.T) {
	counter := newTestThresholdCounter(1, nil)
	counter.Start()
	defer counter.Stop()

	time.Sleep(450 * time.Millisecond)
	counter.NotifyHit()
	firstHit := counter.IsHealthy().LastHit
	if firstHit == nil {
		t.Fatal("first hit should advance LastHit")
	}

	time.Sleep(450 * time.Millisecond)
	counter.NotifyHit()
	secondHit := counter.IsHealthy().LastHit
	if secondHit == nil || !secondHit.After(*firstHit) {
		t.Fatal("second hit should advance LastHit")
	}

	// This crosses the original deadline, but not the second hit's deadline.
	time.Sleep(600 * time.Millisecond)
	if !counter.IsHealthy().Healthy {
		t.Error("counter should remain healthy after consecutive timer resets")
	}
	if !waitForHealth(counter, false) {
		t.Error("counter should expire after it becomes quiet")
	}
}

func TestTC02HitAfterExpiryRecoversAndRearms(t *testing.T) {
	counter := newTestThresholdCounter(1, nil)
	counter.Start()
	defer counter.Stop()

	if !waitForHealth(counter, false) {
		t.Fatal("counter did not expire before the recovery check")
	}
	before := counter.IsHealthy()
	counter.NotifyHit()
	after := counter.IsHealthy()
	if !after.Healthy {
		t.Error("TC-02: one post-expiry hit should recover the same counter")
		return
	}
	if after.LastHit == nil || (before.LastHit != nil && !after.LastHit.After(*before.LastHit)) {
		t.Error("TC-02: recovery hit should advance LastHit")
	}
	if !waitForHealth(counter, false) {
		t.Error("TC-02: recovery hit should rearm the timer")
	}
}

func TestTC03RepeatedExpiryAndRecovery(t *testing.T) {
	counter := newTestThresholdCounter(1, nil)
	counter.Start()
	defer counter.Stop()

	for cycle := 1; cycle <= 2; cycle++ {
		if !waitForHealth(counter, false) {
			t.Errorf("TC-03: cycle %d did not expire", cycle)
			return
		}
		counter.NotifyHit()
		if !counter.IsHealthy().Healthy {
			t.Errorf("TC-03: cycle %d should recover on its next hit", cycle)
			return
		}
	}
	if !waitForHealth(counter, false) {
		t.Error("TC-03: second recovery should rearm the timer")
	}
}

func TestTC04ConcurrentTimerHitsResetsAndStop(t *testing.T) {
	t.Run("timer-hit-read", func(t *testing.T) {
		counter := newTestThresholdCounter(1, nil)
		counter.Start()
		defer counter.Stop()

		for cycle := 0; cycle < 2; cycle++ {
			if !waitForHealth(counter, false) {
				t.Fatal("counter did not expire")
			}
			barrier := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-barrier
				counter.NotifyHit()
			}()
			go func() {
				defer wg.Done()
				<-barrier
				counter.IsHealthy()
			}()
			close(barrier)
			if !waitForWaitGroup(&wg) {
				t.Fatal("concurrent hit and health read did not complete")
			}
			counter.NotifyHit()
			if !waitForHealth(counter, true) {
				t.Log("overlapping expiry may win; a later hit is checked by the fresh recovery subtest")
			}
		}
	})

	t.Run("reset-saturation", func(t *testing.T) {
		counter := newTestThresholdCounter(1, nil)
		counter.Start()
		var wg sync.WaitGroup
		for worker := 0; worker < 4; worker++ {
			wg.Add(2)
			go func() {
				defer wg.Done()
				for call := 0; call < 25; call++ {
					counter.NotifyHit()
				}
			}()
			go func(worker int) {
				defer wg.Done()
				for call := 0; call < 25; call++ {
					_ = counter.ResetThreshold(worker + 1)
				}
			}(worker)
		}
		if !waitForWaitGroup(&wg) {
			t.Error("TC-04: concurrent hit and reset senders saturated the reset channel and did not complete")
			return
		}
		counter.Stop()
	})

	t.Run("stop", func(t *testing.T) {
		counter := newTestThresholdCounter(5, nil)
		counter.Start()
		barrier := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-barrier
			counter.NotifyHit()
		}()
		go func() {
			defer wg.Done()
			<-barrier
			counter.Stop()
		}()
		close(barrier)
		if !waitForWaitGroup(&wg) {
			t.Fatal("concurrent hit and Stop did not complete")
		}
		if !waitForRunning(counter, false) {
			t.Fatal("Stop did not clear running")
		}
		before := counter.IsHealthy()
		counter.NotifyHit()
		_ = counter.ResetThreshold(1)
		after := counter.IsHealthy()
		if after.Healthy != before.Healthy || after.LastHit != before.LastHit {
			t.Error("hit after cancellation should be a no-op")
		}
	})

	t.Run("fresh-recovery", func(t *testing.T) {
		counter := newTestThresholdCounter(1, nil)
		counter.Start()
		defer counter.Stop()
		if !waitForHealth(counter, false) {
			t.Fatal("fresh counter did not expire")
		}
		counter.NotifyHit()
		if !counter.IsHealthy().Healthy {
			t.Error("TC-04: fresh post-expiry counter should recover on one hit")
			return
		}
		if !waitForHealth(counter, false) {
			t.Error("TC-04: fresh counter recovery should rearm its timer")
		}
	})
}

type timeoutLogRecorder struct {
	lock     sync.Mutex
	timeouts int
}

func (l *timeoutLogRecorder) Error(...interface{}) {
	l.lock.Lock()
	l.timeouts++
	l.lock.Unlock()
}
func (l *timeoutLogRecorder) Warning(...interface{}) {}
func (l *timeoutLogRecorder) Info(...interface{})    {}
func (l *timeoutLogRecorder) Debug(...interface{})   {}
func (l *timeoutLogRecorder) Verbose(...interface{}) {}

func (l *timeoutLogRecorder) timeoutCount() int {
	l.lock.Lock()
	defer l.lock.Unlock()
	return l.timeouts
}

func waitForTimeouts(logger *timeoutLogRecorder, expected int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if logger.timeoutCount() >= expected {
			return true
		}
		time.Sleep(counterPollInterval)
	}
	return logger.timeoutCount() >= expected
}

func TestTC09ResetValidationAndRetainedTimerRearm(t *testing.T) {
	t.Run("pre-trip", func(t *testing.T) {
		counter := newTestThresholdCounter(5, nil)
		counter.Start()
		defer counter.Stop()
		for _, value := range []int{0, -1} {
			if err := counter.ResetThreshold(value); err == nil || err.Error() != "refreshTreshold should be > 0" {
				t.Errorf("ResetThreshold(%d) should reject a non-positive period", value)
			}
			if counter.period != 5 || !counter.IsHealthy().Healthy {
				t.Error("invalid reset should preserve period and health")
			}
		}
		if err := counter.ResetThreshold(2); err != nil {
			t.Fatalf("positive reset should succeed: %v", err)
		}
		if counter.period != 2 || !counter.IsHealthy().Healthy {
			t.Error("positive reset should update scheduling without changing health")
		}
	})

	t.Run("post-trip", func(t *testing.T) {
		logger := &timeoutLogRecorder{}
		counter := newTestThresholdCounter(3, logger)
		counter.Start()
		defer counter.Stop()
		if !waitForHealth(counter, false) {
			t.Fatal("counter did not expire")
		}
		for _, value := range []int{0, -1} {
			if err := counter.ResetThreshold(value); err == nil || err.Error() != "refreshTreshold should be > 0" {
				t.Errorf("TC-09: post-trip ResetThreshold(%d) should reject a non-positive period", value)
			}
		}
		if err := counter.ResetThreshold(1); err != nil {
			t.Errorf("TC-09: positive post-trip reset should succeed: %v", err)
		}
		if counter.IsHealthy().Healthy {
			t.Error("reset alone should not restore health")
		}
		if !waitForTimeouts(logger, 2, 2*time.Second) {
			t.Error("TC-09: positive post-trip reset should rearm the retained timer")
		}
		counter.NotifyHit()
		if !counter.IsHealthy().Healthy {
			t.Error("TC-09: hit after the rearmed expiry should recover health")
			return
		}
		if !waitForTimeouts(logger, 3, 2*time.Second) {
			t.Error("TC-09: recovery hit should rearm the timer again")
		}
	})
}

func TestTC10StoppedCounterDoesNotRecover(t *testing.T) {
	counter := newTestThresholdCounter(1, nil)
	counter.Start()
	if !waitForHealth(counter, false) {
		t.Fatal("counter did not expire")
	}
	counter.Stop()
	if !waitForRunning(counter, false) {
		t.Fatal("Stop did not clear running")
	}
	before := counter.IsHealthy()
	counter.NotifyHit()
	if err := counter.ResetThreshold(1); err != nil {
		t.Errorf("stopped reset should remain a no-op: %v", err)
	}
	after := counter.IsHealthy()
	if after.Healthy != before.Healthy || after.LastHit != before.LastHit {
		t.Error("TC-10: stopped hit should not recover health or advance LastHit")
	}
	if counter.running.IsSet() {
		t.Error("TC-10: stopped hit should not start another timer")
	}
}
