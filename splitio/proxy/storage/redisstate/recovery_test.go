package redisstate

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recoveryFixture struct {
	env    *wtEnv
	source *wtSource
	tick   chan time.Time
	denied atomic.Bool
	passes atomic.Int64
}

func newRecoveryFixture(t *testing.T, refusal error) *recoveryFixture {
	t.Helper()
	opts := wtOptions()
	opts.MaxAttempts = 1
	f := &recoveryFixture{}
	f.env = newWtEnv(t, opts)
	f.tick = f.env.manualTick()
	f.denied.Store(true)
	f.source = &wtSource{flags: wtFlags("a"), flagsCn: 7}
	f.source.onFlags = func() { f.passes.Add(1) }
	f.env.client.fail = func(_ int, c wtCall) error {
		if f.denied.Load() && len(c.args) > 2 && c.args[2] == f.env.w.keys.FlagCursorField() {
			return refusal
		}
		return nil
	}
	require.NoError(t, f.env.w.Start(f.source))
	wtWaitUntil(t, "the refused resync", func() bool {
		return f.passes.Load() == 1 && f.env.w.Status().RejectedChanges == 1
	})
	f.env.settleTicks(f.tick)
	return f
}

func TestRefusedResyncArmsSlowResync(t *testing.T) {
	f := newRecoveryFixture(t, errors.New("NOPERM this user has no permissions to run a script"))
	assert.Equal(t, f.env.clock.Now().Add(slowResyncInterval), f.env.w.slowResyncAt)
	assert.Equal(t, int64(1), f.passes.Load(), "a refused resync does not immediately request another pass")
	assert.False(t, f.env.w.Status().Healthy)
}

func TestRefusedSegmentRepairArmsSlowResync(t *testing.T) {
	opts := wtOptions()
	opts.MaxAttempts = 1
	e := newWtEnv(t, opts)
	tick := e.manualTick()
	var repairs atomic.Int64
	e.client.fail = func(_ int, call wtCall) error {
		if call.script == SegmentRepairScript {
			repairs.Add(1)
			return errors.New("NOPERM this user has no permissions to run a script")
		}
		return nil
	}
	src := &wtSource{segs: []SegmentState{{
		Name:         "s",
		Active:       map[string]int64{"key": 1},
		ChangeNumber: 1,
	}}}
	require.NoError(t, e.w.Start(src))
	wtWaitUntil(t, "the refused segment repair", func() bool {
		return repairs.Load() == 1 && !e.w.Status().Healthy
	})
	e.settleTicks(tick)

	assert.Equal(t, e.clock.Now().Add(slowResyncInterval), e.w.slowResyncAt)
	assert.Equal(t, int64(1), repairs.Load(), "a refused repair does not immediately request another pass")
}

func TestRefusedResyncDoesNotSpin(t *testing.T) {
	f := newRecoveryFixture(t, errors.New("NOPERM this user has no permissions to run a script"))
	for want := int64(2); want <= 3; want++ {
		f.env.clock.Add(slowResyncInterval)
		f.env.sendTick(f.tick)
		wtWaitUntil(t, "one timed refused resync", func() bool { return f.passes.Load() == want })
		f.env.settleTicks(f.tick)
		assert.Equal(t, want, f.passes.Load(), "one interval starts exactly one pass")
	}
}

func TestSlowResyncRepairsAfterRefusalLifted(t *testing.T) {
	f := newRecoveryFixture(t, errors.New("ERR ACL failure in script: denied on @user_script:121"))
	f.denied.Store(false)
	f.env.clock.Add(slowResyncInterval)
	f.env.sendTick(f.tick)
	wtWaitUntil(t, "the clean timed resync", func() bool {
		return f.passes.Load() == 2 && f.env.w.Status().Healthy
	})

	writes := 0
	for _, call := range f.env.client.evals() {
		if call.script == FlagScript && call.args[2] == f.env.w.keys.FlagCursorField() && len(wtEntities(call.args)) > 0 {
			writes++
		}
	}
	assert.Equal(t, 2, writes, "the entity was attempted once and rewritten after permission was restored")
}

func TestLiveSuccessKeepsDegradedUntilCleanResync(t *testing.T) {
	f := newRecoveryFixture(t, errors.New("NOPERM this user has no permissions to run a script"))
	f.denied.Store(false)
	before := f.env.client.count()
	f.env.w.PutFlags(wtFlags("b"), nil, 8)
	wtWaitUntil(t, "the successful live write", func() bool {
		return f.env.client.count() == before+1 && f.env.w.Status().PendingChanges == 0
	})
	assert.False(t, f.env.w.Status().Healthy, "one live success does not clear the refused resync")
	assert.Equal(t, int64(1), f.passes.Load(), "the live success does not start an immediate resync")

	f.env.clock.Add(slowResyncInterval)
	f.env.sendTick(f.tick)
	wtWaitUntil(t, "the clean timed resync", func() bool {
		return f.passes.Load() == 2 && f.env.w.Status().Healthy
	})
}

func TestDueSlowResyncPreemptsSustainedQueue(t *testing.T) {
	opts := wtOptions()
	opts.MaxAttempts = 1
	e := newWtEnv(t, opts)
	tick := make(chan time.Time, 1)
	e.w.tick = tick
	var denied atomic.Bool
	denied.Store(true)
	var live atomic.Bool
	var writes atomic.Int64
	var passes atomic.Int64
	var writesAtRepair atomic.Int64
	initialIdle := make(chan struct{})
	releaseIdle := make(chan struct{})
	firstLive := make(chan struct{})
	releaseFirstLive := make(chan struct{})
	var idleOnce sync.Once
	e.w.beforeSelect = func() {
		idleOnce.Do(func() {
			close(initialIdle)
			wtHold(t, releaseIdle, "the refused initial resync")
		})
	}
	const maxLive = int64(20)
	e.client.fail = func(_ int, c wtCall) error {
		if denied.Load() && c.script == FlagScript {
			return errors.New("NOPERM this user has no permissions to run a script")
		}
		if live.Load() && c.script == FlagScript && !e.w.resyncPass {
			n := writes.Add(1)
			if n < maxLive {
				e.w.PutFlags(wtFlags(fmt.Sprintf("live-%d", n)), nil, 8+n)
			}
			if n == 1 {
				close(firstLive)
				wtHold(t, releaseFirstLive, "the first live write with a full queue")
			}
		}
		return nil
	}
	src := &wtSource{flags: wtFlags("a"), flagsCn: 7, onFlags: func() {
		if passes.Add(1) == 2 {
			writesAtRepair.Store(writes.Load())
		}
	}}
	require.NoError(t, e.w.Start(src))
	wtWithinDeadline(t, "the armed slow resync", initialIdle, 5*time.Second)
	require.False(t, e.w.slowResyncAt.IsZero())

	denied.Store(false)
	live.Store(true)
	e.w.PutFlags(wtFlags("live-0"), nil, 8)
	close(releaseIdle)
	wtWithinDeadline(t, "the first live call", firstLive, 5*time.Second)
	e.clock.Add(slowResyncInterval)
	tick <- e.clock.Now()
	close(releaseFirstLive)

	wtWaitUntil(t, "the due repair resync", func() bool { return passes.Load() == 2 })
	assert.Less(t, writesAtRepair.Load(), maxLive, "a nonempty queue must not postpone the due maintenance tick until refills stop")
}

func TestRefusedLiveWriteWaitsForArmedSlowResync(t *testing.T) {
	f := newRecoveryFixture(t, errors.New("NOPERM this user has no permissions to run a script"))
	f.env.w.PutFlags(wtFlags("b"), nil, 8)
	wtWaitUntil(t, "the refused live write", func() bool {
		return f.env.w.Status().RejectedChanges >= 2 && f.env.w.Status().PendingChanges == 0
	})
	f.env.settleTicks(f.tick)
	require.Equal(t, int64(1), f.passes.Load(), "an armed slow timer must suppress a duplicate immediate resync")

	f.env.clock.Add(slowResyncInterval)
	f.env.sendTick(f.tick)
	wtWaitUntil(t, "the single timed repair", func() bool { return f.passes.Load() == 2 })
	f.env.settleTicks(f.tick)
	assert.Equal(t, int64(2), f.passes.Load(), "the deadline produces exactly one repair")
}

func TestDroppedChangeWhileCappedDoesNotRequestResync(t *testing.T) {
	opts := wtOptions()
	opts.MaxAttempts = 1
	opts.BackoffMaxWait = time.Second
	e := newWtEnv(t, opts)
	tick := e.manualTick()
	var resyncs atomic.Int64
	e.client.fail = func(int, wtCall) error { return errors.New("redis: connection pool timeout") }
	src := &wtSource{flags: wtFlags("a"), flagsCn: 7, onFlags: func() { resyncs.Add(1) }}
	require.NoError(t, e.w.Start(src))
	wtWaitUntil(t, "the resync drop cap", func() bool { return resyncs.Load() == maxResyncDrops })
	e.settleTicks(tick)

	e.w.PutFlags(wtFlags("b"), nil, 8)
	wtWaitUntil(t, "the dropped live change", func() bool {
		return e.w.Status().DroppedChanges == 1 && e.w.Status().PendingChanges == 0
	})
	e.settleTicks(tick)
	assert.Equal(t, int64(maxResyncDrops), resyncs.Load(), "a capped live drop must not request another resync")
}
