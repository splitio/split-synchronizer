package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/flagsets"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/go-toolkit/v5/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/splitio/split-synchronizer/v5/splitio/common"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"
	"github.com/splitio/split-synchronizer/v5/splitio/util"
)

// settle lets the goroutines woken by the last clock move run before the test looks at their effects.
func settle() {
	for i := 0; i < 5; i++ {
		runtime.Gosched()
	}
	time.Sleep(3 * time.Millisecond)
}

// eventually polls cond for up to 3s of real time. It does not move the fake clock.
func eventually(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", msg)
		}
		time.Sleep(time.Millisecond)
	}
}

// fakeClock is a manual roleClock. Timers fire only from Advance, in due order.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	origin time.Time     // Elapsed counts from here
	skew   time.Duration // wall clock offset added by JumpWall; it never moves Elapsed or the timers
	seq    uint64
	timers []*fakeTimer
}

func newFakeClock() *fakeClock {
	start := time.Unix(1_700_000_000, 0)
	return &fakeClock{now: start, origin: start}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now.Add(c.skew)
}

// Elapsed is the monotonic reading: it moves with Advance only.
func (c *fakeClock) Elapsed() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now.Sub(c.origin)
}

// JumpWall moves the wall clock by d (negative goes back) without moving the monotonic clock or any timer.
func (c *fakeClock) JumpWall(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.skew += d
}

func (c *fakeClock) NewTimer(d time.Duration) roleTimer {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	tm := &fakeTimer{clock: c, when: c.now.Add(d), seq: c.seq, ch: make(chan time.Time, 1)}
	c.timers = append(c.timers, tm)
	return tm
}

// Advance moves the clock by d and fires every timer that comes due, in order. Goroutines get a chance to run after each fire.
func (c *fakeClock) Advance(d time.Duration) {
	c.advance(d, 0)
}

// advanceBounded fails instead of looping when a buggy role keeps creating immediately due timers.
func (c *fakeClock) advanceBounded(t *testing.T, d time.Duration, maxDue int) {
	t.Helper()
	if fired := c.advance(d, maxDue); fired > maxDue {
		t.Fatalf("too many due timers: fired %d, limit %d", fired, maxDue)
	}
}

// advance fires at most maxDue timers when maxDue is positive and returns maxDue+1 when another timer is already due.
func (c *fakeClock) advance(d time.Duration, maxDue int) int {
	settle()
	c.mu.Lock()
	target := c.now.Add(d)
	c.mu.Unlock()
	fired := 0
	for {
		c.mu.Lock()
		var next *fakeTimer
		for _, tm := range c.timers {
			if tm.when.After(target) {
				continue
			}
			if next == nil || tm.when.Before(next.when) || (tm.when.Equal(next.when) && tm.seq < next.seq) {
				next = tm
			}
		}
		if next == nil {
			c.now = target
			c.mu.Unlock()
			settle()
			return fired
		}
		if maxDue > 0 && fired == maxDue {
			c.mu.Unlock()
			return fired + 1
		}
		c.removeLocked(next)
		if next.when.After(c.now) {
			c.now = next.when
		}
		now := c.now
		c.mu.Unlock()
		next.ch <- now
		fired++
		settle()
	}
}

func (c *fakeClock) pendingTimers() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.timers)
}

func (c *fakeClock) createdTimers() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.seq
}

func (c *fakeClock) removeLocked(tm *fakeTimer) bool {
	for i, x := range c.timers {
		if x == tm {
			c.timers = append(c.timers[:i], c.timers[i+1:]...)
			return true
		}
	}
	return false
}

type fakeTimer struct {
	clock *fakeClock
	when  time.Time
	seq   uint64
	ch    chan time.Time
}

func (t *fakeTimer) C() <-chan time.Time { return t.ch }

func (t *fakeTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	return t.clock.removeLocked(t)
}

// gate is a one-shot release signal.
type gate struct {
	ch   chan struct{}
	once sync.Once
}

func newGate() *gate { return &gate{ch: make(chan struct{})} }

func (g *gate) open() { g.once.Do(func() { close(g.ch) }) }

type acquireCall struct {
	owner, fingerprint  string
	newTerm, forceFresh bool
	token               int64
	err                 error
}

type releaseCall struct {
	owner string
	token int64
}

// fakeLease is a scriptable leaseAPI. Each method pops one scripted error per call, when one is queued.
type fakeLease struct {
	mu            sync.Mutex
	token         int64
	acquireErrs   []error
	renewErrs     []error
	releaseErrs   []error
	acquireGate   *gate
	renewGate     *gate
	releaseGate   *gate
	panicRenew    bool
	panicAcquire  bool
	gates         []*gate
	acquires      []acquireCall
	acquiresEntry int
	renews        int
	renewsDone    int
	releasesEntry int
	releases      []releaseCall
	closes        int
	onRenewEntry  func()
	afterRenew    func(call int, err error)
}

func (f *fakeLease) Acquire(_ context.Context, _ redisstate.Keys, owner, fingerprint string, _ time.Duration, newTerm, forceFresh bool) (int64, error) {
	f.mu.Lock()
	f.acquiresEntry++
	g := f.acquireGate
	f.acquireGate = nil
	f.mu.Unlock()
	if g != nil {
		<-g.ch
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.panicAcquire {
		panic("injected acquire panic")
	}
	call := acquireCall{owner: owner, fingerprint: fingerprint, newTerm: newTerm, forceFresh: forceFresh}
	if len(f.acquireErrs) > 0 {
		call.err = f.acquireErrs[0]
		f.acquireErrs = f.acquireErrs[1:]
	}
	if call.err == nil {
		f.token++
		call.token = f.token
	}
	f.acquires = append(f.acquires, call)
	return call.token, call.err
}

func (f *fakeLease) AcquireDetailed(ctx context.Context, keys redisstate.Keys, owner, fingerprint string, ttl time.Duration, newTerm, forceFresh bool) (redisstate.AcquireResult, error) {
	token, err := f.Acquire(ctx, keys, owner, fingerprint, ttl, newTerm, forceFresh)
	if errors.Is(err, redisstate.ErrLeaseHeld) {
		return redisstate.AcquireResult{Owner: "synthetic-foreign-owner"}, err
	}
	if err != nil {
		return redisstate.AcquireResult{}, err
	}
	return redisstate.AcquireResult{Token: token, Owner: owner}, nil
}

func (f *fakeLease) Renew(_ context.Context, _ redisstate.Keys, _ string, _ time.Duration) (int64, error) {
	f.mu.Lock()
	f.renews++
	call := f.renews
	g := f.renewGate
	f.renewGate = nil
	boom := f.panicRenew
	entry := f.onRenewEntry
	f.mu.Unlock()
	if entry != nil {
		entry()
	}
	if boom {
		panic("injected renew panic")
	}
	if g != nil {
		<-g.ch
	}
	f.mu.Lock()
	f.renewsDone++
	var err error
	if len(f.renewErrs) > 0 {
		err = f.renewErrs[0]
		f.renewErrs = f.renewErrs[1:]
	}
	token := f.token
	after := f.afterRenew
	f.mu.Unlock()
	if after != nil {
		after(call, err)
	}
	if err != nil {
		return 0, err
	}
	return token, nil
}

func (f *fakeLease) Release(_ context.Context, _ redisstate.Keys, owner string, token int64) error {
	f.mu.Lock()
	f.releasesEntry++
	g := f.releaseGate
	f.releaseGate = nil
	f.mu.Unlock()
	if g != nil {
		<-g.ch
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releases = append(f.releases, releaseCall{owner: owner, token: token})
	if len(f.releaseErrs) > 0 {
		err := f.releaseErrs[0]
		f.releaseErrs = f.releaseErrs[1:]
		return err
	}
	return nil
}

func (f *fakeLease) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closes++
	return nil
}

func (f *fakeLease) failAcquire(errs ...error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acquireErrs = append(f.acquireErrs, errs...)
}

func (f *fakeLease) failRenew(errs ...error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renewErrs = append(f.renewErrs, errs...)
}

// blockNextAcquire makes the next Acquire call hang until the returned gate is opened.
func (f *fakeLease) blockNextAcquire() *gate {
	f.mu.Lock()
	defer f.mu.Unlock()
	g := newGate()
	f.acquireGate = g
	f.gates = append(f.gates, g)
	return g
}

// blockNextRenew makes the next Renew call hang until the returned gate is opened.
func (f *fakeLease) blockNextRenew() *gate {
	f.mu.Lock()
	defer f.mu.Unlock()
	g := newGate()
	f.renewGate = g
	f.gates = append(f.gates, g)
	return g
}

// blockNextRelease makes the next Release call hang until the returned gate is opened.
func (f *fakeLease) blockNextRelease() *gate {
	f.mu.Lock()
	defer f.mu.Unlock()
	g := newGate()
	f.releaseGate = g
	f.gates = append(f.gates, g)
	return g
}

func (f *fakeLease) openGates() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, g := range f.gates {
		g.open()
	}
}

func (f *fakeLease) acquireCalls() []acquireCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]acquireCall(nil), f.acquires...)
}

func (f *fakeLease) acquireCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.acquires)
}

func (f *fakeLease) acquireEntryCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.acquiresEntry
}

// renewsReturned counts the Renew calls that came back from their gate, with or without an error.
func (f *fakeLease) renewsReturned() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.renewsDone
}

func (f *fakeLease) renewCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.renews
}

func (f *fakeLease) releaseCalls() []releaseCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]releaseCall(nil), f.releases...)
}

func (f *fakeLease) releaseEntryCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.releasesEntry
}

func (f *fakeLease) closeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closes
}

// writerScript holds the Reset script shared by every fakeWriter of a supervisor.
type writerScript struct {
	mu         sync.Mutex
	resetErrs  []error
	resets     int
	hold       *gate
	startErrs  []error
	panicStart atomic.Bool // the next Start panics, then the flag clears
}

// failStart makes the next Start calls on any fakeWriter of this script return errs in order.
func (s *writerScript) failStart(errs ...error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startErrs = append(s.startErrs, errs...)
}

func (s *writerScript) nextStart() error {
	if s.panicStart.CompareAndSwap(true, false) {
		panic("injected start panic")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.startErrs) > 0 {
		err := s.startErrs[0]
		s.startErrs = s.startErrs[1:]
		return err
	}
	return nil
}

// holdReset makes Reset calls hang until the next Abort on any fakeWriter of this script.
func (s *writerScript) holdReset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hold = newGate()
}

func (s *writerScript) releaseHold() {
	s.mu.Lock()
	g := s.hold
	s.mu.Unlock()
	if g != nil {
		g.open()
	}
}

func (s *writerScript) nextReset() error {
	s.mu.Lock()
	s.resets++
	hold := s.hold
	s.mu.Unlock()
	if hold != nil {
		<-hold.ch
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.resetErrs) > 0 {
		err := s.resetErrs[0]
		s.resetErrs = s.resetErrs[1:]
		return err
	}
	return nil
}

func (s *writerScript) failReset(errs ...error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resetErrs = append(s.resetErrs, errs...)
}

func (s *writerScript) resetCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resets
}

// fakeWriter is a roleWriter that records calls. Stop can be made to block with blockStop.
type fakeWriter struct {
	opts        redisstate.Options
	script      *writerScript
	startCalls  atomic.Int32
	stopCalls   atomic.Int32
	aborts      atomic.Int32
	beginAborts atomic.Int32
	puts        atomic.Int32
	resyncs     atomic.Int32
	dead        atomic.Bool
	unhealthy   atomic.Bool
	mismatch    atomic.Bool
	abortGate   atomic.Pointer[gate]
	panicStatus atomic.Bool // the next Status call panics, then the flag clears
	panicStop   atomic.Bool
	panicAbort  atomic.Bool

	panicBeginAbort atomic.Bool

	mu          sync.Mutex
	startSource redisstate.Source
	stopGate    *gate
}

// PutFlags counts every call, including those after BeginAbort: refusing them is the real Writer's job (covered in its
// own tests), so a facade that stays wired shows up here as an extra put.
func (w *fakeWriter) PutFlags(_, _ []dtos.SplitDTO, _ int64)                        { w.puts.Add(1) }
func (w *fakeWriter) PutRuleBasedSegments(_, _ []dtos.RuleBasedSegmentDTO, _ int64) {}
func (w *fakeWriter) PutSegment(_ string, _, _ []string, _ int64)                   {}

func (w *fakeWriter) Start(source redisstate.Source) error {
	w.mu.Lock()
	w.startSource = source
	w.mu.Unlock()
	w.startCalls.Add(1)
	return w.script.nextStart()
}

func (w *fakeWriter) Stop() {
	w.stopCalls.Add(1)
	if w.panicStop.Load() {
		panic("injected stop panic")
	}
	w.mu.Lock()
	g := w.stopGate
	w.mu.Unlock()
	if g != nil {
		<-g.ch
	}
}

func (w *fakeWriter) BeginAbort() {
	w.beginAborts.Add(1)
	if w.panicBeginAbort.Load() {
		panic("injected begin abort panic")
	}
}

func (w *fakeWriter) Abort() {
	w.aborts.Add(1)
	if w.panicAbort.Load() {
		panic("injected abort panic")
	}
	if g := w.abortGate.Load(); g != nil {
		<-g.ch
	}
	w.beginAborts.Add(1)
	w.script.releaseHold()
}
func (w *fakeWriter) Reset() error { return w.script.nextReset() }
func (w *fakeWriter) Dead() bool   { return w.dead.Load() }
func (w *fakeWriter) Status() redisstate.Status {
	if w.panicStatus.CompareAndSwap(true, false) {
		panic("injected status panic")
	}
	if w.unhealthy.Load() {
		return redisstate.Status{LastError: "redis down", EnvironmentMismatch: w.mismatch.Load()}
	}
	return redisstate.Status{Healthy: true}
}
func (w *fakeWriter) RequestResync() { w.resyncs.Add(1) }

func (w *fakeWriter) source() redisstate.Source {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.startSource
}

// blockStop makes the next Stop call hang until the returned gate is opened.
func (w *fakeWriter) blockStop() *gate {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopGate = newGate()
	return w.stopGate
}

// blockAbort makes Abort hang until the returned gate is opened.
func (w *fakeWriter) blockAbort() *gate {
	g := newGate()
	w.abortGate.Store(g)
	return g
}

// statefulLease models the owner and token checks in RenewScript and ReleaseScript on a manual clock.
type statefulLease struct {
	mu              sync.Mutex
	clock           *fakeClock
	owner           string
	token           int64
	expires         time.Duration
	renewGate       *gate
	renewAfterApply bool
	releaseErrs     []error
	gates           []*gate
	renews          int
	renewsApplied   int
	renewsDone      int
	releases        []releaseCall
}

func (f *statefulLease) Acquire(_ context.Context, _ redisstate.Keys, owner, _ string, ttl time.Duration, _, _ bool) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.token++
	f.owner = owner
	f.expires = f.clock.Elapsed() + ttl
	return f.token, nil
}

func (f *statefulLease) Renew(_ context.Context, _ redisstate.Keys, owner string, ttl time.Duration) (int64, error) {
	f.mu.Lock()
	f.renews++
	g := f.renewGate
	afterApply := f.renewAfterApply
	f.renewGate = nil
	f.renewAfterApply = false
	if g == nil || afterApply {
		token, err := f.applyRenewLocked(owner, ttl)
		f.mu.Unlock()
		if g != nil {
			<-g.ch
		}
		f.mu.Lock()
		f.renewsDone++
		f.mu.Unlock()
		return token, err
	}
	f.mu.Unlock()
	<-g.ch
	f.mu.Lock()
	token, err := f.applyRenewLocked(owner, ttl)
	f.renewsDone++
	f.mu.Unlock()
	return token, err
}

func (f *statefulLease) applyRenewLocked(owner string, ttl time.Duration) (int64, error) {
	f.expireLocked()
	if f.owner == "" || f.owner != owner {
		return 0, redisstate.ErrLeaseLost
	}
	f.expires = f.clock.Elapsed() + ttl
	f.renewsApplied++
	return f.token, nil
}

func (f *statefulLease) Release(_ context.Context, _ redisstate.Keys, owner string, token int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releases = append(f.releases, releaseCall{owner: owner, token: token})
	if len(f.releaseErrs) > 0 {
		err := f.releaseErrs[0]
		f.releaseErrs = f.releaseErrs[1:]
		return err
	}
	f.expireLocked()
	if f.owner == owner && f.token == token {
		f.owner = ""
		f.expires = 0
	}
	return nil
}

func (f *statefulLease) Close() error { return nil }

func (f *statefulLease) expireLocked() {
	if f.owner != "" && f.clock.Elapsed() >= f.expires {
		f.owner = ""
		f.expires = 0
	}
}

func (f *statefulLease) blockNextRenew(afterApply bool) *gate {
	f.mu.Lock()
	defer f.mu.Unlock()
	g := newGate()
	f.renewGate = g
	f.renewAfterApply = afterApply
	f.gates = append(f.gates, g)
	return g
}

func (f *statefulLease) failRelease(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releaseErrs = append(f.releaseErrs, err)
}

func (f *statefulLease) openGates() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, g := range f.gates {
		g.open()
	}
}

func (f *statefulLease) renewCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.renews
}

func (f *statefulLease) renewAppliedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.renewsApplied
}

func (f *statefulLease) renewsReturned() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.renewsDone
}

func (f *statefulLease) releaseCalls() []releaseCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]releaseCall(nil), f.releases...)
}

func (f *statefulLease) snapshot() (string, time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.expireLocked()
	return f.owner, f.expires
}

// syncBuffer is a logger sink safe for concurrent writes.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// roleHarness is a supervisor wired to fakes: a manual clock, a scripted lease and fake Writers.
type roleHarness struct {
	t       *testing.T
	sup     *redisStateSupervisor
	clock   *fakeClock
	lease   *fakeLease
	gate    *sourceGate
	script  *writerScript
	logs    *syncBuffer
	mu      sync.Mutex
	writers []*fakeWriter
}

// newRoleHarness builds a supervisor with a 6s lease (renew and retry every 2s on the fake clock) and starts its role loop.
func newRoleHarness(t *testing.T, forceFresh, gateOpen bool) *roleHarness {
	t.Helper()
	return newRoleHarnessWithLease(t, forceFresh, gateOpen, &fakeLease{}, newFakeClock())
}

// newRoleHarnessWithLease allows the stateful lease fake to reuse the same supervisor and writer harness.
func newRoleHarnessWithLease(t *testing.T, forceFresh, gateOpen bool, lease leaseAPI, clock *fakeClock) *roleHarness {
	t.Helper()
	cfg := redisStateTestConfig(t)
	cfg.Storage.Redis.LeaseTtlMs = 6000
	cfg.Initialization.ForceFreshStartup = forceFresh

	logs := &syncBuffer{}
	logger := logging.NewLogger(&logging.LoggerOptions{
		LogLevel:      logging.LevelDebug,
		ErrorWriter:   logs,
		WarningWriter: logs,
		InfoWriter:    logs,
		DebugWriter:   logs,
		VerboseWriter: logs,
	})
	db, err := persistent.NewBoltWrapper(filepath.Join(t.TempDir(), "state.db"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	splits := storage.NewProxySplitStorage(db, logger, flagsets.NewFlagSetFilter(nil), false)
	rbs := storage.NewProxyRuleBasedSegmentsStorage(db, logger, false)
	segments := storage.NewProxySegmentStorage(db, logger, false)

	raw, err := redis.NewClient(&redis.UniversalOptions{Addrs: []string{"localhost:6379"}})
	require.NoError(t, err)
	client, err := redis.NewPrefixedRedisClient(raw, "")
	require.NoError(t, err)

	h := &roleHarness{
		t:      t,
		clock:  clock,
		gate:   newSourceGate(gateOpen),
		script: &writerScript{},
		logs:   logs,
	}
	if scripted, ok := lease.(*fakeLease); ok {
		h.lease = scripted
	}
	h.sup = newRedisStateSupervisor(cfg, logger, splits, rbs, segments, h.gate, roleDeps{
		clock: h.clock,
		lease: lease,
		newClient: func() (*redis.PrefixedRedisClient, error) {
			return client, nil
		},
		newWriter: func(_ *redis.PrefixedRedisClient, _ redisstate.Keys, _ string, opts redisstate.Options) (roleWriter, error) {
			return h.newWriter(opts), nil
		},
	})
	t.Cleanup(func() {
		if opener, ok := lease.(interface{ openGates() }); ok {
			opener.openGates()
		}
		h.mu.Lock()
		ws := append([]*fakeWriter(nil), h.writers...)
		h.mu.Unlock()
		for _, w := range ws {
			w.mu.Lock()
			g := w.stopGate
			w.mu.Unlock()
			if g != nil {
				g.open()
			}
			if g := w.abortGate.Load(); g != nil {
				g.open()
			}
		}
		stopped := make(chan struct{})
		go func() {
			h.sup.Stop()
			close(stopped)
		}()
		select {
		case <-stopped:
		case <-time.After(3 * time.Second):
			t.Errorf("supervisor Stop did not return within 3s")
		}
	})
	go h.sup.run()
	return h
}

func (h *roleHarness) newWriter(opts redisstate.Options) *fakeWriter {
	w := &fakeWriter{opts: opts, script: h.script}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.writers = append(h.writers, w)
	return w
}

func (h *roleHarness) writerCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.writers)
}

func (h *roleHarness) writerAt(i int) *fakeWriter {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.writers[i]
}

// awaitStarted waits until n writers exist and the newest one has been started, then lets the role loop settle.
func (h *roleHarness) awaitStarted(n int) {
	h.t.Helper()
	eventually(h.t, func() bool {
		return h.writerCount() >= n && h.writerAt(n-1).startCalls.Load() >= 1
	}, "writer started")
	settle()
}

// active returns the Writer the supervisor currently exposes to the storages, or nil.
func (h *roleHarness) active() roleWriter {
	if hld := h.sup.writer.Load(); hld != nil {
		return hld.w
	}
	return nil
}

// logCount counts log lines that end with msg.
func (h *roleHarness) logCount(msg string) int {
	n := 0
	for _, line := range strings.Split(h.logs.String(), "\n") {
		if strings.HasSuffix(strings.TrimSpace(line), msg) {
			n++
		}
	}
	return n
}

// The self-fence deadline is monotonic: a wall clock that jumps back one minute must not delay the abort.
func TestWriterRoleSelfFenceIgnoresWallClockJump(t *testing.T) {
	h := newRoleHarness(t, false, true)
	h.awaitStarted(1)
	w := h.writerAt(0)
	hung := h.lease.blockNextRenew()
	h.clock.Advance(2 * time.Second)
	eventually(t, func() bool { return h.lease.renewCount() == 1 }, "renew in flight")
	h.clock.JumpWall(-time.Minute)
	h.clock.Advance(2 * time.Second) // T0+4 on the monotonic clock, the acquire deadline
	eventually(t, func() bool { return w.aborts.Load() == 1 }, "self-fence abort on time after the wall clock went back")

	hung.open()
	eventually(t, func() bool { return len(h.lease.releaseCalls()) == 1 }, "step down after renew returns")
}

// The renew schedule is monotonic too: a wall clock that jumps back while a renew is in flight must not push the next renew later.
func TestWriterRoleRenewIgnoresWallClockJump(t *testing.T) {
	h := newRoleHarness(t, false, true)
	h.awaitStarted(1)
	slow := h.lease.blockNextRenew()
	h.clock.Advance(2 * time.Second) // TTL/3: the first renew is sent and hangs
	eventually(t, func() bool { return h.lease.renewCount() == 1 }, "renew in flight")
	h.clock.JumpWall(-time.Minute)
	slow.open()
	settle()
	h.clock.Advance(2 * time.Second) // the next renew is due TTL/3 after the first was sent
	eventually(t, func() bool { return h.lease.renewCount() == 2 }, "second renew on schedule after the wall clock went back")
	assert.Empty(t, h.lease.releaseCalls())
}

func TestWriterRoleSelfFencesOnRenewFailure(t *testing.T) {
	t.Run("one failed renew is retried and keeps the writer", func(t *testing.T) {
		h := newRoleHarness(t, false, true)
		h.awaitStarted(1)
		h.lease.failRenew(errors.New("transient"))
		h.clock.Advance(2 * time.Second)
		eventually(t, func() bool { return h.lease.renewCount() == 2 }, "renew retried")
		settle()
		assert.Equal(t, int32(0), h.writerAt(0).aborts.Load())
		assert.Empty(t, h.lease.releaseCalls())
		assert.Equal(t, 1, h.writerCount())
	})

	t.Run("two failed renews step down, then re-acquire a higher term with a new writer", func(t *testing.T) {
		h := newRoleHarness(t, false, true)
		h.awaitStarted(1)
		first := h.writerAt(0)
		h.lease.failRenew(errors.New("transient"), errors.New("transient"))
		h.clock.Advance(2 * time.Second)
		eventually(t, func() bool { return len(h.lease.releaseCalls()) == 1 }, "lease released on step down")
		assert.Equal(t, int32(1), first.aborts.Load())
		rel := h.lease.releaseCalls()[0]
		assert.Equal(t, h.sup.owner, rel.owner)
		assert.Equal(t, int64(1), rel.token)
		assert.Nil(t, h.active())

		h.clock.Advance(2 * time.Second)
		h.awaitStarted(2)
		acq := h.lease.acquireCalls()
		last := acq[len(acq)-1]
		assert.True(t, last.newTerm)
		assert.Equal(t, int64(2), last.token)
		second := h.writerAt(1)
		assert.NotSame(t, first, second)
		assert.Equal(t, int64(2), second.opts.Token)
		assert.Equal(t, h.sup.owner, second.opts.Owner)
		assert.Equal(t, int32(0), second.aborts.Load())
	})

	t.Run("hung renew: the self-fence timer aborts the writer before the renew returns", func(t *testing.T) {
		h := newRoleHarness(t, false, true)
		h.awaitStarted(1)
		w := h.writerAt(0)
		hung := h.lease.blockNextRenew()
		h.clock.Advance(2 * time.Second)
		eventually(t, func() bool { return h.lease.renewCount() == 1 }, "renew in flight")
		h.clock.Advance(2 * time.Second) // T0+4, the acquire deadline
		eventually(t, func() bool { return w.aborts.Load() == 1 }, "self-fence abort while renew hangs")
		require.Len(t, h.lease.releaseCalls(), 1, "the watcher releases before its blocked Abort")

		hung.open()
		eventually(t, func() bool { return len(h.lease.releaseCalls()) == 2 }, "step down after renew returns")
		assert.Equal(t, int32(1), w.aborts.Load())
	})

	t.Run("renew that succeeds only at its deadline does not extend the fence", func(t *testing.T) {
		h := newRoleHarness(t, false, true)
		h.awaitStarted(1)
		w := h.writerAt(0)
		late := h.lease.blockNextRenew()
		h.clock.Advance(2 * time.Second) // renew sent at T0+2, its deadline is T0+6
		eventually(t, func() bool { return h.lease.renewCount() == 1 }, "renew in flight")
		h.clock.Advance(4 * time.Second) // T0+6: the watch aborts at T0+4 on the way
		eventually(t, func() bool { return w.aborts.Load() == 1 }, "writer aborted at the deadline")

		late.open()
		eventually(t, func() bool { return len(h.lease.releaseCalls()) == 1 }, "step down after late renew")
		assert.Equal(t, int32(1), w.aborts.Load())
		assert.Equal(t, int64(1), h.lease.releaseCalls()[0].token)
	})
}

func TestWriterRoleStop(t *testing.T) {
	h := newRoleHarness(t, false, true)
	h.awaitStarted(1)
	w := h.writerAt(0)
	drain := w.blockStop()

	stopped := make(chan struct{})
	go func() {
		h.sup.Stop()
		close(stopped)
	}()
	eventually(t, func() bool { return w.stopCalls.Load() == 1 }, "writer drain started")

	h.clock.Advance(2 * time.Second)
	eventually(t, func() bool { return h.lease.renewCount() == 1 }, "renew during drain")
	h.clock.Advance(2 * time.Second)
	eventually(t, func() bool { return h.lease.renewCount() == 2 }, "renew keeps running during drain")
	assert.Empty(t, h.lease.releaseCalls(), "lease must be held until the writer Stop returns")
	assert.Equal(t, 0, h.lease.closeCount())

	drain.open()
	eventually(t, func() bool { return len(h.lease.releaseCalls()) == 1 }, "lease released after drain")
	rel := h.lease.releaseCalls()[0]
	assert.Equal(t, h.sup.owner, rel.owner)
	assert.Equal(t, int64(1), rel.token)

	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("supervisor Stop did not return within 3s")
	}
	eventually(t, func() bool { return h.lease.closeCount() == 1 }, "lease client closed")
}

func awaitSignal(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for: %s", msg)
	}
}

func newRenewFixture(lease leaseAPI, clock *fakeClock) (*redisStateSupervisor, *syncBuffer) {
	logs := &syncBuffer{}
	logger := logging.NewLogger(&logging.LoggerOptions{
		LogLevel:      logging.LevelDebug,
		ErrorWriter:   logs,
		WarningWriter: logs,
		InfoWriter:    logs,
		DebugWriter:   logs,
		VerboseWriter: logs,
	})
	return &redisStateSupervisor{
		deps:     roleDeps{clock: clock, lease: lease},
		logger:   logger,
		owner:    "owner",
		leaseTTL: 6 * time.Second,
	}, logs
}

func TestFencedTermStopsRenewingWhileAbortBlocked(t *testing.T) {
	h := newRoleHarness(t, false, true)
	h.awaitStarted(1)
	w := h.writerAt(0)
	abort := w.blockAbort()
	hung := h.lease.blockNextRenew()
	h.clock.Advance(2 * time.Second)
	eventually(t, func() bool { return h.lease.renewCount() == 1 }, "renew in flight")
	h.clock.Advance(2 * time.Second)
	eventually(t, func() bool { return w.aborts.Load() == 1 }, "watcher Abort blocked")

	admitted := h.lease.renewCount()
	timersBeforeReturn := h.clock.createdTimers()
	hung.open()
	eventually(t, func() bool { return h.lease.renewsReturned() == 1 }, "in-flight renew returned")
	eventually(t, func() bool { return h.clock.createdTimers() > timersBeforeReturn }, "post-Renew timer rearm")
	h.clock.advanceBounded(t, 10*time.Second, 4)
	assert.Equal(t, admitted, h.lease.renewCount(), "a fenced term must not admit another Renew")
	assert.LessOrEqual(t, h.clock.pendingTimers(), 1, "a fenced term must not accumulate timers")

	abort.open()
	eventually(t, func() bool {
		return h.logCount("redis state: stepping down: self-fence: no successful renew before the deadline") == 1
	}, "bounded step-down after Abort returns")
	assert.Nil(t, h.active())
	assert.False(t, h.sup.Lease().Holder)
}

func TestFirstRenewAnchoredAtAcquireSend(t *testing.T) {
	tests := []struct {
		name    string
		latency time.Duration
		late    bool
	}{
		{name: "below_interval/fast", latency: time.Second},
		{name: "below_interval/late", latency: time.Second, late: true},
		{name: "between_interval_and_fence/fast", latency: 3 * time.Second},
		{name: "between_interval_and_fence/late", latency: 3 * time.Second, late: true},
		{name: "exactly_at_fence", latency: 4 * time.Second},
		{name: "beyond_fence", latency: 5 * time.Second},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newRoleHarness(t, false, false)
			acquire := h.lease.blockNextAcquire()
			entries := make(chan time.Duration, 4)
			h.lease.onRenewEntry = func() { entries <- h.clock.Elapsed() }
			var late *gate
			if tc.late {
				late = h.lease.blockNextRenew()
			}
			h.gate.open()
			eventually(t, func() bool { return h.lease.acquireEntryCount() == 1 }, "Acquire entered")
			h.clock.Advance(tc.latency)
			acquire.open()
			eventually(t, func() bool { return h.lease.acquireCount() == 1 && h.writerCount() == 1 }, "Acquire returned")
			w := h.writerAt(0)
			eventually(t, func() bool { return h.clock.createdTimers() >= 2 }, "watch and hold timers armed")

			if tc.latency >= 4*time.Second {
				h.clock.Advance(0)
				eventually(t, func() bool { return w.aborts.Load() == 1 }, "watcher fence stayed anchored at acquire send")
				assert.Zero(t, h.lease.renewCount(), "no Renew is admitted at or after the fence")
				assert.Contains(t, h.sup.Status().LastError, "lease deadline passed")
				return
			}

			firstAt := 2 * time.Second
			if tc.latency > 2*time.Second {
				firstAt = tc.latency
			}
			h.clock.Advance(firstAt - tc.latency)
			require.Equal(t, 1, h.lease.renewCount(), "first Renew entry is anchored at acquire send")
			select {
			case got := <-entries:
				assert.Equal(t, firstAt, got)
			case <-time.After(3 * time.Second):
				t.Fatal("Renew entry timestamp was not recorded")
			}

			if tc.late {
				h.clock.Advance(4*time.Second - firstAt)
				eventually(t, func() bool { return w.aborts.Load() == 1 }, "late completion did not move the watcher fence")
				late.open()
				eventually(t, func() bool { return h.lease.renewsReturned() == 1 }, "late Renew returned")
				assert.Contains(t, h.sup.Status().LastError, "lease deadline passed")
				assert.False(t, h.sup.Lease().Holder)
				return
			}

			assert.Equal(t, h.clock.Now().UnixMilli(), h.sup.Lease().LastRenewUnixMs)
			h.clock.Advance(2 * time.Second)
			require.Equal(t, 2, h.lease.renewCount(), "valid completion advanced the deadline and renewal schedule")
			select {
			case got := <-entries:
				assert.Equal(t, firstAt+2*time.Second, got)
			case <-time.After(3 * time.Second):
				t.Fatal("second Renew entry timestamp was not recorded")
			}
			assert.Zero(t, w.aborts.Load())
			assert.NotNil(t, h.active())
		})
	}
}

func TestRenewOnceRefusesAtDeadline(t *testing.T) {
	tests := []struct {
		name    string
		elapsed time.Duration
		offset  time.Duration
	}{
		{name: "exactly_at_deadline", elapsed: 4 * time.Second},
		{name: "past_deadline", elapsed: 5 * time.Second, offset: -time.Nanosecond},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clock := newFakeClock()
			lease := &fakeLease{token: 1}
			s, _ := newRenewFixture(lease, clock)
			const holdEntryRenew = time.Second
			s.lastRenew = holdEntryRenew
			clock.Advance(tc.elapsed)
			deadline := clock.Elapsed() + tc.offset
			tm := &term{token: 1, moved: make(chan struct{}, 1)}
			tm.deadline.Store(int64(deadline))

			lost, err := s.renewOnce(tm)

			assert.False(t, lost)
			require.Error(t, err, "renewOnce must refuse entry at or after its deadline")
			assert.Zero(t, lease.renewCount())
			assert.Equal(t, deadline, time.Duration(tm.deadline.Load()), "a skipped Renew leaves the deadline unchanged")
			assert.Zero(t, len(tm.moved), "a skipped Renew does not notify the watcher")
			assert.Equal(t, holdEntryRenew, s.lastRenew, "a skipped Renew leaves lastRenew unchanged")
		})
	}
}

func TestRenewOnceLateCompletionKeepsDeadline(t *testing.T) {
	clock := newFakeClock()
	lease := &fakeLease{token: 1}
	s, _ := newRenewFixture(lease, clock)
	const holdEntryRenew = time.Second
	s.lastRenew = holdEntryRenew
	tm := &term{token: 1, moved: make(chan struct{}, 1)}
	const deadline = 4 * time.Second
	tm.deadline.Store(int64(deadline))
	clock.Advance(2 * time.Second)
	blocked := lease.blockNextRenew()
	result := make(chan renewCallResult, 1)
	go func() {
		lost, err := s.renewOnce(tm)
		result <- renewCallResult{lost: lost, err: err}
	}()
	eventually(t, func() bool { return lease.renewCount() == 1 }, "late Renew entered")
	clock.Advance(2 * time.Second)
	blocked.open()
	select {
	case got := <-result:
		require.NoError(t, got.err)
		assert.False(t, got.lost)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for late Renew")
	}
	assert.Equal(t, deadline, time.Duration(tm.deadline.Load()), "a late completion leaves the deadline unchanged")
	assert.Zero(t, len(tm.moved), "a late completion does not notify the watcher")
	assert.Equal(t, holdEntryRenew, s.lastRenew, "a late completion leaves lastRenew unchanged")
}

func TestNoRenewAfterFenceOnRetryAndShutdown(t *testing.T) {
	t.Run("retry", func(t *testing.T) {
		clock := newFakeClock()
		lease := &fakeLease{token: 1}
		lease.failRenew(errors.New("transient"))
		s, _ := newRenewFixture(lease, clock)
		tm := &term{token: 1, moved: make(chan struct{}, 1)}
		tm.deadline.Store(int64(6 * time.Second))
		lease.afterRenew = func(call int, err error) {
			if call == 1 {
				tm.fencedNow.Store(true)
			}
		}
		assert.Empty(t, s.renewTick(tm))
		require.Equal(t, 1, lease.renewCount(), "the immediate retry must observe the published fence")
	})

	t.Run("shutdown", func(t *testing.T) {
		h := newRoleHarness(t, false, true)
		h.awaitStarted(1)
		w := h.writerAt(0)
		drain := w.blockStop()
		abort := w.blockAbort()
		hung := h.lease.blockNextRenew()
		h.clock.Advance(2 * time.Second)
		eventually(t, func() bool { return h.lease.renewCount() == 1 }, "renew in flight")
		h.clock.Advance(2 * time.Second)
		eventually(t, func() bool { return w.aborts.Load() == 1 }, "watcher Abort blocked")
		timersBeforeReturn := h.clock.createdTimers()
		hung.open()
		eventually(t, func() bool { return h.lease.renewsReturned() == 1 }, "renew returned")
		eventually(t, func() bool { return h.clock.createdTimers() > timersBeforeReturn }, "hold rearmed its timer")

		stopped := make(chan struct{})
		go func() {
			h.sup.Stop()
			close(stopped)
		}()
		eventually(t, func() bool { return w.stopCalls.Load() == 1 }, "shutdown drain blocked in Stop")
		admitted := h.lease.renewCount()
		timers := h.clock.createdTimers()
		h.clock.Advance(time.Second)
		assert.Equal(t, admitted, h.lease.renewCount(), "shutdown must not Renew after the fence")
		assert.Equal(t, timers, h.clock.createdTimers(), "a skipped shutdown Renew must not be rearmed")

		abort.open()
		drain.open()
		awaitSignal(t, stopped, "supervisor Stop")
	})
}

type renewCallResult struct {
	lost bool
	err  error
}

type watchFixture struct {
	sup    *redisStateSupervisor
	lease  *statefulLease
	clock  *fakeClock
	logs   *syncBuffer
	writer *fakeWriter
	term   *term
	t      *testing.T
}

func newWatchFixture(t *testing.T) *watchFixture {
	t.Helper()
	clock := newFakeClock()
	lease := &statefulLease{clock: clock}
	s, logs := newRenewFixture(lease, clock)
	db, err := persistent.NewBoltWrapper(filepath.Join(t.TempDir(), "state.db"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	s.splits = storage.NewProxySplitStorage(db, s.logger, flagsets.NewFlagSetFilter(nil), false)
	s.rbs = storage.NewProxyRuleBasedSegmentsStorage(db, s.logger, false)
	s.segments = storage.NewProxySegmentStorage(db, s.logger, false)
	w := &fakeWriter{script: &writerScript{}}
	tm := &term{
		token:     1,
		w:         w,
		moved:     make(chan struct{}, 1),
		fenced:    make(chan struct{}),
		done:      make(chan struct{}),
		watchDone: make(chan struct{}),
	}
	tm.deadline.Store(int64(4 * time.Second))
	_, err = lease.Acquire(context.Background(), redisstate.Keys{}, s.owner, "fingerprint", s.leaseTTL, true, false)
	require.NoError(t, err)
	s.setLease(tm.token, clock.Now())
	f := &watchFixture{sup: s, lease: lease, clock: clock, logs: logs, writer: w, term: tm, t: t}
	t.Cleanup(func() {
		lease.openGates()
		if g := w.abortGate.Load(); g != nil {
			g.open()
		}
		close(tm.done)
		<-tm.watchDone
	})
	go s.watch(tm)
	eventually(t, func() bool { return clock.pendingTimers() == 1 }, "watcher timer armed")
	return f
}

func (f *watchFixture) startRenew() <-chan renewCallResult {
	result := make(chan renewCallResult, 1)
	go func() {
		lost, err := f.sup.renewOnce(f.term)
		result <- renewCallResult{lost: lost, err: err}
	}()
	eventually(f.t, func() bool { return f.lease.renewCount() == 1 }, "Renew entered after admission")
	return result
}

func (f *watchFixture) awaitRenew(result <-chan renewCallResult) renewCallResult {
	f.t.Helper()
	select {
	case got := <-result:
		return got
	case <-time.After(3 * time.Second):
		f.t.Fatal("timed out waiting for Renew result")
		return renewCallResult{}
	}
}

func TestReleaseBeforeAbortPreventsLateRenewExtension(t *testing.T) {
	t.Run("renew_before_release_delayed_success", func(t *testing.T) {
		f := newWatchFixture(t)
		response := f.lease.blockNextRenew(true)
		result := f.startRenew()
		eventually(t, func() bool { return f.lease.renewAppliedCount() == 1 }, "Renew applied before its delayed response")
		f.clock.Advance(4 * time.Second)
		awaitSignal(t, f.term.fenced, "watcher Release and Abort")
		require.Len(t, f.lease.releaseCalls(), 1, "Release must precede Abort")
		response.open()
		got := f.awaitRenew(result)
		require.NoError(t, got.err)
		assert.False(t, got.lost)
		owner, _ := f.lease.snapshot()
		assert.Empty(t, owner, "Release removes the lease even though Renew returned success later")
	})

	t.Run("release_before_renew_lease_lost", func(t *testing.T) {
		f := newWatchFixture(t)
		apply := f.lease.blockNextRenew(false)
		result := f.startRenew()
		f.clock.Advance(4 * time.Second)
		awaitSignal(t, f.term.fenced, "watcher Release and Abort")
		require.Len(t, f.lease.releaseCalls(), 1, "Release must precede Abort")
		apply.open()
		got := f.awaitRenew(result)
		assert.True(t, got.lost)
		require.ErrorIs(t, got.err, redisstate.ErrLeaseLost)
		owner, _ := f.lease.snapshot()
		assert.Empty(t, owner, "a late Renew must not recreate a released lease")
	})

	t.Run("release_error_uses_ttl_fallback", func(t *testing.T) {
		f := newWatchFixture(t)
		f.lease.failRelease(errors.New("release failed"))
		apply := f.lease.blockNextRenew(false)
		result := f.startRenew()
		f.clock.Advance(4 * time.Second)
		awaitSignal(t, f.term.fenced, "Abort runs after the Release error")
		assert.Equal(t, int32(1), f.writer.aborts.Load())
		require.Len(t, f.lease.releaseCalls(), 1)
		assert.Contains(t, f.logs.String(), "releasing the lease failed")
		apply.open()
		got := f.awaitRenew(result)
		require.NoError(t, got.err)
		owner, expiry := f.lease.snapshot()
		assert.Equal(t, f.sup.owner, owner)
		assert.Equal(t, 10*time.Second, expiry, "the one admitted late Renew extends the lease by one TTL")
	})

	t.Run("fenced_lease_lost_reset", func(t *testing.T) {
		clock := newFakeClock()
		lease := &statefulLease{clock: clock}
		h := newRoleHarnessWithLease(t, true, false, lease, clock)
		h.script.failReset(fmt.Errorf("reset lease moved: %w", redisstate.ErrFenced))
		h.script.holdReset()
		h.gate.open()
		eventually(t, func() bool { return h.script.resetCount() == 1 }, "Reset in progress")
		w := h.writerAt(0)
		abort := w.blockAbort()
		response := lease.blockNextRenew(true)
		h.clock.Advance(2 * time.Second)
		eventually(t, func() bool { return lease.renewAppliedCount() == 1 }, "Renew applied and response blocked")
		h.clock.Advance(2 * time.Second)
		eventually(t, func() bool { return w.aborts.Load() == 1 }, "watcher Abort blocked after Release")

		h.script.releaseHold()
		response.open()
		eventually(t, func() bool { return lease.renewsReturned() == 1 }, "late Renew response returned")
		startResult := "redis state: the fenced writer start returned:"
		startFailure := "redis state: stepping down: starting the writer:"
		eventually(t, func() bool {
			logs := h.logs.String()
			return strings.Contains(logs, startResult) || strings.Contains(logs, startFailure)
		}, "hold consumed the fenced Reset result")
		require.NotContains(t, h.logs.String(), startFailure, "a fenced Reset error must not start a second step-down")
		assert.Equal(t, int32(1), w.aborts.Load(), "hold waits for the watcher Abort")
		assert.Contains(t, h.sup.Status().LastError, "lease deadline passed")

		abort.open()
		originalCause := "redis state: stepping down: self-fence: no successful renew before the deadline"
		eventually(t, func() bool { return h.logCount(originalCause) == 1 }, "one original-cause step-down")
		assert.Equal(t, 1, h.logCount(originalCause))
		h.clock.Advance(2 * time.Second)
		h.awaitStarted(2)
		assert.Equal(t, 2, h.script.resetCount(), "failed Reset stays pending for the next term")
		assert.True(t, h.sup.Lease().Holder)
		assert.Equal(t, int64(2), h.sup.Lease().Fence, "old watcher cleanup must not clear the next term")
		assert.Len(t, lease.releaseCalls(), 2, "the later step-down Release is harmless")
	})

	t.Run("lease_lost_renew_waits_for_watcher_cleanup", func(t *testing.T) {
		h := newRoleHarness(t, true, false)
		h.script.holdReset()
		h.gate.open()
		eventually(t, func() bool { return h.script.resetCount() == 1 }, "Reset in progress")
		w := h.writerAt(0)
		h.lease.failRenew(redisstate.ErrLeaseLost)
		renew := h.lease.blockNextRenew()
		release := h.lease.blockNextRelease()
		h.clock.Advance(2 * time.Second)
		eventually(t, func() bool { return h.lease.renewCount() == 1 }, "Renew in flight")
		h.clock.Advance(2 * time.Second)
		eventually(t, func() bool { return h.lease.releaseEntryCount() == 1 }, "watcher Release in flight")
		eventually(t, func() bool { return w.aborts.Load() == 1 }, "Abort starts while the watcher Release is blocked")

		renew.open()
		warning := "redis state: stepping down: lease lost:"
		eventually(t, func() bool { return strings.Contains(h.logs.String(), warning) }, "lease-lost step-down")
		eventually(t, func() bool { return len(h.lease.releaseCalls()) == 1 }, "step-down Release returned")
		h.clock.Advance(2 * time.Second)
		require.Equal(t, 1, h.lease.acquireCount(), "next Acquire must wait for old watcher cleanup")

		release.open()
		h.clock.Advance(2 * time.Second)
		h.awaitStarted(2)
		assert.True(t, h.sup.Lease().Holder)
		assert.Equal(t, int64(2), h.sup.Lease().Fence, "old watcher cleanup must not clear the next term")
	})
}

func TestSelfFenceRefusesWriterActivityWhileReleaseBlocks(t *testing.T) {
	h := newRoleHarness(t, false, true)
	h.awaitStarted(1)
	w := h.writerAt(0)
	flag := func(cn int64) []dtos.SplitDTO {
		return []dtos.SplitDTO{{Name: fmt.Sprintf("flag-%d", cn), ChangeNumber: cn, Status: "ACTIVE"}}
	}
	h.sup.splits.Update(flag(1), nil, 1)
	require.Equal(t, int32(1), w.puts.Load(), "an attached facade reaches the writer before the fence")

	abort := w.blockAbort()
	hung := h.lease.blockNextRenew()
	release := h.lease.blockNextRelease()
	h.clock.Advance(2 * time.Second)
	eventually(t, func() bool { return h.lease.renewCount() == 1 }, "Renew in flight")
	h.clock.Advance(2 * time.Second)
	eventually(t, func() bool { return h.lease.releaseEntryCount() == 1 }, "watcher Release blocked")

	assert.NotZero(t, w.beginAborts.Load(), "admission is closed synchronously, before the blocking Release")
	assert.Nil(t, h.active())
	h.sup.splits.Update(flag(2), nil, 2)
	assert.Equal(t, int32(1), w.puts.Load(), "the fence detached the facades, so a later update does not reach the writer while Release is blocked")
	eventually(t, func() bool { return w.aborts.Load() == 1 }, "the worker join runs while Release is blocked")

	abort.open()
	release.open()
	hung.open()
}

func TestSelfFenceRefusesCapturedWriterWhileReleaseBlocks(t *testing.T) {
	h := newRoleHarness(t, false, true)
	h.awaitStarted(1)
	w := h.writerAt(0)
	splits := h.sup.splits
	flag := func(cn int64) []dtos.SplitDTO {
		return []dtos.SplitDTO{{Name: fmt.Sprintf("flag-%d", cn), ChangeNumber: cn, Status: "ACTIVE"}}
	}
	splits.Update(flag(1), nil, 1)
	require.Equal(t, int32(1), w.puts.Load(), "the captured facade reaches the writer before the fence")

	abort := w.blockAbort()
	hung := h.lease.blockNextRenew()
	release := h.lease.blockNextRelease()
	h.clock.Advance(2 * time.Second)
	eventually(t, func() bool { return h.lease.renewCount() == 1 }, "Renew in flight")
	h.clock.Advance(2 * time.Second)
	eventually(t, func() bool { return h.lease.releaseEntryCount() == 1 }, "watcher Release blocked")

	assert.NotZero(t, w.beginAborts.Load(), "the captured writer's admission is closed before the blocking Release")
	assert.Nil(t, h.active())
	splits.Update(flag(2), nil, 2)
	assert.Equal(t, int32(1), w.puts.Load(), "a facade captured before the fence is detached, so its later update is refused while Release is blocked")
	eventually(t, func() bool { return w.aborts.Load() == 1 }, "the worker join runs while Release is blocked")

	abort.open()
	release.open()
	hung.open()
}

func TestSetActiveWiresFacadesOnlyWhileUnfenced(t *testing.T) {
	flag := func(cn int64) []dtos.SplitDTO {
		return []dtos.SplitDTO{{Name: fmt.Sprintf("flag-%d", cn), ChangeNumber: cn, Status: "ACTIVE"}}
	}

	t.Run("unfenced_activation_wires", func(t *testing.T) {
		f := newWatchFixture(t)
		require.True(t, f.sup.setActive(f.term))
		f.sup.splits.Update(flag(1), nil, 1)
		assert.Equal(t, int32(1), f.writer.puts.Load(), "an unfenced term is wired to its writer")
	})

	t.Run("fence_before_activation_wires_nothing", func(t *testing.T) {
		f := newWatchFixture(t)
		f.sup.publishWriterStopped(f.term, "fenced", redisErrSelfFenced)
		require.False(t, f.sup.setActive(f.term))
		f.sup.splits.Update(flag(1), nil, 1)
		assert.Zero(t, f.writer.puts.Load(), "a fenced term must not wire the facades to its writer")
	})
}

func TestWriterRoleNonWriterLogs(t *testing.T) {
	h := newRoleHarness(t, false, true)
	h.lease.failAcquire(redisstate.ErrLeaseHeld, redisstate.ErrLeaseHeld, redisstate.ErrLeaseHeld, redisstate.ErrLeaseHeld)
	eventually(t, func() bool { return h.lease.acquireCount() == 1 }, "first acquire")

	for i := 0; i < 3; i++ {
		h.clock.Advance(2 * time.Second) // TTL/3
		want := i + 2
		eventually(t, func() bool { return h.lease.acquireCount() == want }, "retry acquire")
	}
	settle()
	assert.Equal(t, 4, h.lease.acquireCount())
	assert.Equal(t, 0, h.writerCount(), "no writer is built while the lease is held elsewhere")
	assert.Equal(t, 1, h.logCount("redis state: not writer"), "the not-writer line is logged once")
}

func TestForeignFingerprintRefusalLogsRemedy(t *testing.T) {
	h := newRoleHarness(t, false, false)
	eventually(t, func() bool { return h.sup.Status().LastError == "not writer: waiting for first cloud sync" }, "initial waiting state")
	reason := "not writer: refused: foreign fingerprint; use a different redis-state-namespace, or, only if the stored state is no longer needed, start once with force-fresh-startup and then remove it"

	h.sup.reportAcquireError(redisstate.ErrEnvironmentMismatch)
	h.sup.reportAcquireError(redisstate.ErrEnvironmentMismatch)

	status := h.sup.Status()
	assert.Equal(t, reason, status.LastError)
	assert.True(t, status.EnvironmentMismatch)
	assert.Equal(t, redisErrMismatch, h.sup.Snapshot().ErrorCode)
	assert.Equal(t, 1, h.logCount("redis state: "+reason), "the refusal and remedy are logged once per state change")
}

func TestSchemaUnsupportedRefusalReportsFault(t *testing.T) {
	h := newRoleHarness(t, false, false)
	eventually(t, func() bool { return h.sup.Status().LastError == "not writer: waiting for first cloud sync" }, "initial waiting state")
	reason := "not writer: refused: unsupported state schema; use a different redis-state-namespace or delete the keys of that namespace"

	h.sup.reportAcquireError(redisstate.ErrSchemaUnsupported)
	h.sup.reportAcquireError(redisstate.ErrSchemaUnsupported)

	status := h.sup.Status()
	assert.Equal(t, reason, status.LastError)
	assert.NotContains(t, status.LastError, "force-fresh-startup")
	assert.True(t, status.EnvironmentMismatch)
	assert.Equal(t, redisErrMismatch, h.sup.Snapshot().ErrorCode)
	assert.Equal(t, 1, h.logCount("redis state: "+reason), "the schema refusal is logged once per state change")
}

func TestWriterRoleReadOnlyAcquireRetriesSlowly(t *testing.T) {
	h := newRoleHarness(t, false, true)
	readOnly := fmt.Errorf("%w: READONLY You can't write against a read only replica", redisstate.ErrLeaseReadOnly)
	h.lease.failAcquire(readOnly, readOnly)
	eventually(t, func() bool { return h.lease.acquireCount() == 1 }, "first acquire")
	eventually(t, func() bool { return strings.Contains(h.sup.Status().LastError, "read only replica") }, "configuration error in Status")
	assert.Contains(t, h.sup.Status().LastError, "configuration error")

	h.clock.Advance(4*time.Minute + 59*time.Second)
	settle()
	assert.Equal(t, 1, h.lease.acquireCount(), "no fast retry while the endpoint is read only")

	h.clock.Advance(time.Second)
	eventually(t, func() bool { return h.lease.acquireCount() == 2 }, "slow probe after 5m")
	h.clock.Advance(readOnlyAcquireInterval)
	h.awaitStarted(1)
	assert.Equal(t, 3, h.lease.acquireCount(), "the endpoint is fixed: the next probe takes the lease")
}

// A nil reader leaves the writer client as it is; a reader is reachable through the wrapped client.
func TestWithConfigReader(t *testing.T) {
	base := &fakeConfigBase{}
	assert.Same(t, base, withConfigReader(base, nil))

	wrapped := withConfigReader(base, fakePolicy("allkeys-lru"))
	reader, ok := wrapped.(redisstate.ConfigReader)
	require.True(t, ok)
	v, err := reader.ConfigGet("maxmemory-policy")
	require.NoError(t, err)
	assert.Equal(t, "allkeys-lru", v)
	assert.Equal(t, "p.", wrapped.Prefix(), "the Client methods still reach the base client")
}

type fakeConfigBase struct{}

func (*fakeConfigBase) Eval(string, []string, ...interface{}) error { return nil }
func (*fakeConfigBase) HGetAll(string) (map[string]string, error)   { return nil, nil }
func (*fakeConfigBase) Prefix() string                              { return "p." }
func (*fakeConfigBase) Del(...string) (int64, error)                { return 0, nil }
func (*fakeConfigBase) Get(string) (string, error)                  { return "", nil }

type fakePolicy string

func (p fakePolicy) ConfigGet(string) (string, error) { return string(p), nil }

func TestWriterRoleResetPending(t *testing.T) {
	t.Run("forced fresh startup carries forceFresh until Reset succeeds", func(t *testing.T) {
		h := newRoleHarness(t, true, true)
		h.script.failReset(errors.New("reset boom"))

		eventually(t, func() bool { return h.lease.acquireCount() == 1 }, "first acquire")
		eventually(t, func() bool { return len(h.lease.releaseCalls()) == 1 }, "step down after failed Reset")
		assert.Equal(t, int32(1), h.writerAt(0).aborts.Load())
		assert.Equal(t, 1, h.script.resetCount())

		h.clock.Advance(2 * time.Second)
		h.awaitStarted(2)
		assert.Equal(t, 2, h.script.resetCount())

		h.lease.failRenew(errors.New("transient"), errors.New("transient"))
		h.clock.Advance(2 * time.Second)
		eventually(t, func() bool { return len(h.lease.releaseCalls()) == 2 }, "step down of the second term")

		h.clock.Advance(2 * time.Second)
		h.awaitStarted(3)

		acq := h.lease.acquireCalls()
		require.Len(t, acq, 3)
		assert.True(t, acq[0].forceFresh)
		assert.True(t, acq[1].forceFresh, "Reset failed on term 1, so term 2 still forces fresh")
		assert.True(t, acq[1].newTerm)
		assert.False(t, acq[2].forceFresh, "Reset succeeded on term 2")
		assert.True(t, acq[2].newTerm)
		assert.Equal(t, 2, h.script.resetCount(), "Reset is not called again after it succeeded")
	})

	t.Run("without forced fresh startup Reset is never called", func(t *testing.T) {
		h := newRoleHarness(t, false, true)
		h.awaitStarted(1)
		h.lease.failRenew(errors.New("transient"), errors.New("transient"))
		h.clock.Advance(2 * time.Second)
		eventually(t, func() bool { return len(h.lease.releaseCalls()) == 1 }, "step down")

		h.clock.Advance(2 * time.Second)
		h.awaitStarted(2)
		for i, c := range h.lease.acquireCalls() {
			assert.False(t, c.forceFresh, "acquire %d", i)
		}
		assert.Equal(t, 0, h.script.resetCount())
	})
}

func TestPromotionStartsFreshWriterAndResyncs(t *testing.T) {
	h := newRoleHarness(t, false, true)
	h.lease.failAcquire(redisstate.ErrLeaseHeld)
	eventually(t, func() bool { return h.lease.acquireCount() == 1 }, "first acquire")
	settle()
	assert.Equal(t, 0, h.writerCount(), "no writer while the lease is held elsewhere")

	h.clock.Advance(2 * time.Second)
	h.awaitStarted(1)
	w1 := h.writerAt(0)
	assert.Equal(t, int32(1), w1.startCalls.Load())
	assert.NotNil(t, w1.source(), "Start gets a non-nil source")
	assert.Equal(t, int32(0), w1.resyncs.Load(), "the supervisor does not request a resync")
	assert.Equal(t, int64(1), w1.opts.Token)

	h.lease.failRenew(errors.New("transient"), errors.New("transient"))
	h.clock.Advance(2 * time.Second)
	eventually(t, func() bool { return len(h.lease.releaseCalls()) == 1 }, "step down")
	assert.Equal(t, int32(1), w1.aborts.Load())
	assert.Equal(t, int32(0), w1.stopCalls.Load(), "the old writer is aborted, not stopped")

	h.clock.Advance(2 * time.Second)
	h.awaitStarted(2)
	w2 := h.writerAt(1)
	assert.NotSame(t, w1, w2)
	assert.Equal(t, int32(1), w2.startCalls.Load())
	assert.Greater(t, w2.opts.Token, w1.opts.Token)
	assert.Equal(t, int32(0), w2.resyncs.Load())
}

func TestNonWriterStatusReportsLeaseErrorAndRefused(t *testing.T) {
	h := newRoleHarness(t, false, false)
	settle()
	assert.Equal(t, 0, h.lease.acquireCount(), "no Acquire while the source gate is closed")
	st := h.sup.Status()
	assert.False(t, st.Healthy)
	assert.Equal(t, "not writer: waiting for first cloud sync", st.LastError)
	assert.False(t, st.EnvironmentMismatch)

	h.lease.failAcquire(redisstate.ErrLeaseHeld)
	h.gate.open()
	eventually(t, func() bool { return h.lease.acquireCount() == 1 }, "acquire after the gate opened")
	eventually(t, func() bool { return h.sup.Status().LastError == "not writer" }, "lease held reported")
	assert.False(t, h.sup.Status().EnvironmentMismatch)

	h.lease.failAcquire(redisstate.ErrEnvironmentMismatch)
	h.clock.Advance(2 * time.Second)
	eventually(t, func() bool { return h.sup.Status().EnvironmentMismatch }, "mismatch reported")
	assert.Contains(t, h.sup.Status().LastError, "refused")

	h.lease.failAcquire(errors.New("network melted 42"))
	h.clock.Advance(2 * time.Second)
	eventually(t, func() bool { return strings.Contains(h.sup.Status().LastError, "network melted 42") }, "generic error reported")
	assert.False(t, h.sup.Status().EnvironmentMismatch)
}

func TestWriterRoleStepDownClearsWriterStartedDuringStepDown(t *testing.T) {
	// The source gate is closed so the first Reset cannot run before holdReset is set.
	h := newRoleHarness(t, true, false)
	h.script.holdReset()
	h.gate.open()
	eventually(t, func() bool { return h.script.resetCount() == 1 }, "Reset in progress")

	h.lease.failRenew(errors.New("transient"), errors.New("transient"))
	h.clock.Advance(2 * time.Second)
	eventually(t, func() bool { return len(h.lease.releaseCalls()) == 1 }, "step down")
	settle()
	assert.Nil(t, h.sup.Writer(), "the writer started during step down must not stay published")
	assert.True(t, strings.HasPrefix(h.sup.Status().LastError, "not writer"))
	assert.Nil(t, h.active())
}

// TestWriterRolePanicStepsDownFully covers PR review comment 4: a panic in the role loop detaches the facades, clears
// the published writer, aborts the Writer and releases the lease, so Status does not report a live writer.
// A panic before any term exists leaves a dead role loop: the public reason says the writer stopped, not that the
// lease cannot be taken.
func TestWriterRolePanicWithoutTermReportsStopped(t *testing.T) {
	h := newRoleHarness(t, false, false)
	h.lease.mu.Lock()
	h.lease.panicAcquire = true
	h.lease.mu.Unlock()
	h.gate.open()
	select {
	case <-h.sup.done:
	case <-time.After(3 * time.Second):
		t.Fatal("role loop did not exit after the panic")
	}
	assert.True(t, strings.HasPrefix(h.sup.Status().LastError, "not writer: role loop stopped"))
	healthy, msg := h.sup.DependencyHealth()
	assert.False(t, healthy)
	assert.Equal(t, healthReasonStopped, msg)
}

func TestWriterRolePanicStepsDownFully(t *testing.T) {
	h := newRoleHarness(t, false, true)
	h.awaitStarted(1)
	w := h.writerAt(0)
	require.NotNil(t, h.active(), "precondition: the writer is published")

	h.lease.mu.Lock()
	h.lease.panicRenew = true
	h.lease.mu.Unlock()
	h.clock.Advance(2 * time.Second) // next renew tick panics
	eventually(t, func() bool { return len(h.lease.releaseCalls()) == 1 }, "lease released after the panic")
	eventually(t, func() bool { return w.aborts.Load() == 1 }, "writer aborted after the panic")

	assert.Nil(t, h.active(), "no live writer is published after the panic")
	assert.True(t, strings.HasPrefix(h.sup.Status().LastError, "not writer: role loop stopped"))
	assert.Equal(t, h.sup.owner, h.lease.releaseCalls()[0].owner)
	assert.Equal(t, int64(1), h.lease.releaseCalls()[0].token)
	assert.Equal(t, 1, h.lease.closeCount())
	select {
	case <-h.sup.done:
	case <-time.After(3 * time.Second):
		t.Fatal("role loop did not exit after the panic")
	}
}

// TestWriterRoleContainsAuxiliaryPanics: a panic in each auxiliary step of a term (watch, start, the self-fence Abort and
// the shutdown drain) is logged with its stack, publishes a stopped writer and still lets the completion signals close.
func TestWriterRoleContainsAuxiliaryPanics(t *testing.T) {
	checkStopped := func(t *testing.T, h *roleHarness, reason string) {
		t.Helper()
		assert.Contains(t, h.sup.Status().LastError, reason)
		assert.Contains(t, h.logs.String(), "stopped by a panic")
		assert.Contains(t, h.logs.String(), "goroutine ")
		healthy, msg := h.sup.DependencyHealth()
		assert.False(t, healthy)
		assert.Equal(t, healthReasonStopped, msg)
	}
	awaitStop := func(t *testing.T, h *roleHarness) {
		t.Helper()
		stopped := make(chan struct{})
		go func() {
			h.sup.Stop()
			close(stopped)
		}()
		awaitSignal(t, stopped, "supervisor stopped after the panic")
		awaitSignal(t, h.sup.done, "role loop exited after the panic")
	}

	t.Run("begin abort after watch", func(t *testing.T) {
		h := newRoleHarness(t, false, true)
		h.awaitStarted(1)
		w := h.writerAt(0)
		w.panicStatus.Store(true)
		w.panicBeginAbort.Store(true)
		renew := h.lease.blockNextRenew()
		h.clock.Advance(5 * time.Second)
		eventually(t, func() bool { return w.aborts.Load() == 1 }, "writer aborted although BeginAbort panicked")
		checkStopped(t, h, "self-fence watcher stopped: injected status panic")
		assert.Contains(t, h.logs.String(), "admission close stopped by a panic: injected begin abort panic")
		renew.open()
		awaitStop(t, h)
	})

	t.Run("watch", func(t *testing.T) {
		h := newRoleHarness(t, false, true)
		h.awaitStarted(1)
		w := h.writerAt(0)
		w.panicStatus.Store(true) // publishWriterStopped reads Status, so the watcher panics at the fence
		renew := h.lease.blockNextRenew()
		h.clock.Advance(5 * time.Second)
		eventually(t, func() bool { return strings.Contains(h.sup.Status().LastError, "self-fence watcher stopped") }, "watcher panic published")
		checkStopped(t, h, "self-fence watcher stopped: injected status panic")
		renew.open()
		// The term steps down like a self-fence: the writer is aborted once and the lease released before Stop returns.
		eventually(t, func() bool { return len(h.lease.releaseCalls()) == 1 }, "lease released after the watcher panic")
		assert.Equal(t, int32(1), w.aborts.Load())
		assert.Equal(t, int64(1), h.lease.releaseCalls()[0].token)
		awaitStop(t, h)
	})

	t.Run("start", func(t *testing.T) {
		h := newRoleHarness(t, false, false)
		h.script.panicStart.Store(true)
		h.gate.open()
		eventually(t, func() bool { return len(h.lease.releaseCalls()) == 1 }, "lease released after the start panic")
		assert.Equal(t, int32(1), h.writerAt(0).aborts.Load())
		checkStopped(t, h, "writer start stopped: injected start panic")
		awaitStop(t, h)
	})

	t.Run("abort", func(t *testing.T) {
		h := newRoleHarness(t, false, true)
		h.awaitStarted(1)
		w := h.writerAt(0)
		w.panicAbort.Store(true)
		renew := h.lease.blockNextRenew()
		h.clock.Advance(5 * time.Second) // the deadline passes, the watcher fences and its Abort panics
		eventually(t, func() bool { return w.aborts.Load() == 1 }, "self-fence abort called")
		// The fence published first, so its reason stays; the Abort panic is logged with its stack.
		checkStopped(t, h, "lease deadline passed, writer aborted")
		assert.Contains(t, h.logs.String(), "self-fence abort stopped by a panic: injected abort panic")
		renew.open()
		awaitStop(t, h)
	})

	t.Run("drain", func(t *testing.T) {
		h := newRoleHarness(t, false, true)
		h.awaitStarted(1)
		w := h.writerAt(0)
		w.panicStop.Store(true)
		stopped := make(chan struct{})
		go func() {
			h.sup.Stop()
			close(stopped)
		}()
		eventually(t, func() bool { return len(h.lease.releaseCalls()) == 1 }, "lease released after the drain panic")
		awaitSignal(t, stopped, "supervisor stopped after the drain panic")
		checkStopped(t, h, "shutdown drain stopped: injected stop panic")
	})
}

func TestWriterRoleStepsDownWhenWriterDies(t *testing.T) {
	h := newRoleHarness(t, false, true)
	h.awaitStarted(1)
	w := h.writerAt(0)
	w.dead.Store(true)

	h.clock.Advance(2 * time.Second) // next renew tick
	eventually(t, func() bool { return len(h.lease.releaseCalls()) == 1 }, "step down on dead writer")
	assert.Equal(t, int32(1), w.aborts.Load())
	assert.Equal(t, int64(1), h.lease.releaseCalls()[0].token)
	assert.Contains(t, h.sup.Status().LastError, "not writer")

	h.clock.Advance(2 * time.Second)
	h.awaitStarted(2)
	assert.Equal(t, 2, h.writerCount(), "a new writer is built for the new term")
	acq := h.lease.acquireCalls()
	assert.True(t, acq[len(acq)-1].newTerm)
}

// TestPermanentStartFailureBacksOff checks that a permanent Start failure (an InitializationError) is retried with a
// doubling wait instead of every TTL/3, and that a transient failure keeps the plain retry interval.
func TestPermanentStartFailureBacksOff(t *testing.T) {
	permanent := common.NewInitError(errors.New("redis state writer start probe rejected by Redis"), common.ExitRedisInitializationFailed)
	h := newRoleHarness(t, false, true)
	h.script.failStart(permanent, permanent, errors.New("transient"))
	// the lease is 6s, so the plain retry is 2s
	eventually(t, func() bool { return h.writerCount() >= 1 && h.writerAt(0).startCalls.Load() == 1 }, "first start fails")
	settle()

	h.clock.Advance(2 * time.Second) // 1st failure waits 2s
	eventually(t, func() bool { return h.writerCount() == 2 }, "second attempt after 2s")
	settle()

	h.clock.Advance(2 * time.Second) // 2nd failure waits 4s: 2s is not enough
	settle()
	assert.Equal(t, 2, h.writerCount(), "no attempt before the doubled wait")
	h.clock.Advance(2 * time.Second)
	eventually(t, func() bool { return h.writerCount() == 3 }, "third attempt after 4s")
	settle()

	// the third failure is transient: the wait goes back to 2s
	h.clock.Advance(2 * time.Second)
	h.awaitStarted(4)
	assert.Equal(t, 2, h.logCount("check the Redis version and permissions"), "one Error line per permanent failure")
}

func TestStartBackoffIsCapped(t *testing.T) {
	assert.Equal(t, 2*time.Second, startBackoff(2*time.Second, 1))
	assert.Equal(t, 8*time.Second, startBackoff(2*time.Second, 3))
	assert.Equal(t, maxStartBackoff, startBackoff(2*time.Second, 40))
}

// TestForceFreshResetRequiresLeaseAndKeepsFence is the plan T14 entry point for the proxy package: the supervisor
// carries forceFresh until Reset succeeds and runs Reset once per process, and the Redis state forces a fresh start
// only after a connection. The Reset script behaviour (keeps fence and fingerprint, fenced per batch, cursors first)
// is covered in redisstate: TestResetKeepsFenceAndFingerprintAndRemovesCursorsFirst,
// TestResetStopsWithErrFencedWhenLeaseMoves, TestResetWithStaleTokenDeletesNothing and the TestResetF* tests.
func TestForceFreshResetRequiresLeaseAndKeepsFence(t *testing.T) {
	t.Run("supervisor", TestWriterRoleResetPending)
	t.Run("only after connect", TestRedisStateForceFreshResetOnlyAfterConnect)
}

// countingWriter counts Start calls and the startup resync reads of the term's Writer.
type countingWriter struct {
	roleWriter
	owner  string
	token  int64
	starts atomic.Int32
	reads  *atomic.Int32
}

func (w *countingWriter) Start(src redisstate.Source) error {
	w.starts.Add(1)
	return w.roleWriter.Start(&countingSource{Source: src, reads: w.reads})
}

type countingSource struct {
	redisstate.Source
	reads *atomic.Int32
}

func (s *countingSource) Flags() ([]dtos.SplitDTO, int64, error) {
	s.reads.Add(1)
	return s.Source.Flags()
}

// twoSupervisorNode is one proxy of TestTwoSupervisorsOneRedisSingleWriter: a real supervisor on the real clock and the real lease client.
type twoSupervisorNode struct {
	sup     *redisStateSupervisor
	mu      sync.Mutex
	writers []*countingWriter
	reads   atomic.Int32
}

func (n *twoSupervisorNode) lastWriter() *countingWriter {
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.writers) == 0 {
		return nil
	}
	return n.writers[len(n.writers)-1]
}

func (n *twoSupervisorNode) isWriter() bool { return n.sup.writer.Load() != nil }

func newTwoSupervisorNode(t *testing.T, cfg *pconf.Main) *twoSupervisorNode {
	t.Helper()
	logger, splits, rbs, segments := newRedisStateTestStorages(t)
	opts, err := common.ParseRedisOptions(&cfg.Storage.Redis.Connection)
	require.NoError(t, err)
	lease, err := redisstate.NewLeaseClient(opts)
	require.NoError(t, err)

	n := &twoSupervisorNode{}
	factory := productionWriterFactory(logger, lease)
	n.sup = newRedisStateSupervisor(cfg, logger, splits, rbs, segments, newSourceGate(true), roleDeps{
		clock:     realClock{},
		lease:     lease,
		newClient: func() (*redis.PrefixedRedisClient, error) { return newRedisStateClient(opts, logger) },
		newWriter: func(c *redis.PrefixedRedisClient, k redisstate.Keys, fp string, o redisstate.Options) (roleWriter, error) {
			w, err := factory(c, k, fp, o)
			if err != nil {
				return nil, err
			}
			cw := &countingWriter{roleWriter: w, owner: o.Owner, token: o.Token, reads: &n.reads}
			n.mu.Lock()
			n.writers = append(n.writers, cw)
			n.mu.Unlock()
			return cw, nil
		},
	})
	go n.sup.run()
	t.Cleanup(n.sup.Stop)
	return n
}

// The production factory reads maxmemory-policy from the real Redis through the lease client: the live writer gets the
// policy in Status although the go-toolkit client has no CONFIG GET.
func TestProductionWriterReadsMaxmemoryPolicy(t *testing.T) {
	startRequireRedis(t)
	cfg := redisStateTestConfig(t)
	cfg.Storage.Redis.Connection.Prefix = "t-policy-" + strings.ReplaceAll(t.Name(), "/", "-")
	opts, err := common.ParseRedisOptions(&cfg.Storage.Redis.Connection)
	require.NoError(t, err)
	lease, err := redisstate.NewLeaseClient(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = lease.Close() })
	client, err := newRedisStateClient(opts, logging.NewLogger(nil))
	require.NoError(t, err)
	keys, err := redisstate.NewKeys(client.Prefix(), cfg.Apikey, cfg.Storage.Redis.Namespace)
	require.NoError(t, err)
	wopts := redisstate.DefaultOptions()
	wopts.Owner, wopts.Token = "policy-owner", 1

	w, err := productionWriterFactory(logging.NewLogger(nil), lease)(client, keys, "fp", wopts)
	require.NoError(t, err)
	require.NoError(t, w.Start(nil))
	t.Cleanup(w.Stop)

	st := w.(*redisstate.Writer).Status()
	assert.NotEmpty(t, st.MaxmemoryPolicy, "the policy of the test Redis is known")
}

// flagsOnlySource lists one flag at a change number. It is the local state of a resync in the wiring test.
type flagsOnlySource struct {
	emptyRedisStateSource
	flags []dtos.SplitDTO
	cn    int64
}

func (s flagsOnlySource) Flags() ([]dtos.SplitDTO, int64, error) { return s.flags, s.cn, nil }

// errorLogger keeps the error lines, so a test can check what the writer reported.
type errorLogger struct {
	logging.LoggerInterface
	mtx    sync.Mutex
	errors []string
}

func (l *errorLogger) Error(msg ...interface{}) {
	l.mtx.Lock()
	defer l.mtx.Unlock()
	l.errors = append(l.errors, fmt.Sprint(msg...))
}

func (l *errorLogger) logged() []string {
	l.mtx.Lock()
	defer l.mtx.Unlock()
	return append([]string(nil), l.errors...)
}

// The production factory hands the lease client to the writer as ZSCORE too, so a resync keeps a stored flag whose JSON
// change number differs from its index score: no tombstone is written for it.
func TestProductionWriterKeepsFlagWithJSONIndexMismatch(t *testing.T) {
	startRequireRedis(t)
	cfg := redisStateTestConfig(t)
	cfg.Storage.Redis.Connection.Prefix = "t-idxmis-" + strings.ReplaceAll(t.Name(), "/", "-")
	opts, err := common.ParseRedisOptions(&cfg.Storage.Redis.Connection)
	require.NoError(t, err)
	lease, err := redisstate.NewLeaseClient(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = lease.Close() })
	client, err := newRedisStateClient(opts, logging.NewLogger(nil))
	require.NoError(t, err)
	keys, err := redisstate.NewKeys(client.Prefix(), cfg.Apikey, cfg.Storage.Redis.Namespace)
	require.NoError(t, err)

	ctx := context.Background()
	admin := goredis.NewClient(&goredis.Options{Addr: "localhost:6379"})
	t.Cleanup(func() { _ = admin.Close() })
	purge := func() {
		iter := admin.Scan(ctx, 0, cfg.Storage.Redis.Connection.Prefix+"*", 100).Iterator()
		for iter.Next(ctx) {
			admin.Del(ctx, iter.Val())
		}
	}
	purge()
	t.Cleanup(purge)

	const fp = "fp-index-mismatch"
	token, err := lease.Acquire(ctx, keys, "owner", fp, time.Minute, true, false)
	require.NoError(t, err)
	require.NoError(t, admin.HSet(ctx, keys.FlagData(), "b", `{"name":"b","changeNumber":5,"status":"ACTIVE"}`).Err())
	require.NoError(t, admin.ZAdd(ctx, keys.FlagIndex(), goredis.Z{Score: 7, Member: "b"}).Err())

	wopts := redisstate.DefaultOptions()
	wopts.Owner, wopts.Token = "owner", token
	logger := &errorLogger{LoggerInterface: logging.NewLogger(nil)}
	w, err := productionWriterFactory(logger, lease)(client, keys, fp, wopts)
	require.NoError(t, err)
	src := flagsOnlySource{flags: []dtos.SplitDTO{{Name: "a", ChangeNumber: 7, Status: "ACTIVE"}}, cn: 7}
	require.NoError(t, w.Start(src))
	t.Cleanup(w.Stop)

	waitForCondition(t, "the listed flag is written", func() bool {
		return admin.HExists(ctx, keys.FlagData(), "a").Val()
	})
	score, err := admin.ZScore(ctx, keys.FlagIndex(), "b").Result()
	require.NoError(t, err, "b is not tombstoned by a mismatched index score")
	assert.Equal(t, float64(7), score)
	assert.True(t, slices.ContainsFunc(logger.logged(), func(m string) bool {
		return strings.Contains(m, `stored flag "b"`) && strings.Contains(m, "index score")
	}), "the skip of b is logged by name")
}

// TestTwoSupervisorsOneRedisSingleWriter is the in-process stand-in for two proxies on one Redis: two supervisors with
// distinct owners, the real lease client and the real clock share one namespace with a 300 ms lease. It is not a
// multi-process or Sentinel run.
func TestTwoSupervisorsOneRedisSingleWriter(t *testing.T) {
	startRequireRedis(t)
	cfg := redisStateTestConfig(t)
	cfg.Storage.Redis.LeaseTtlMs = 300
	cfg.Storage.Redis.Connection.Prefix = "t-twosup-" + strings.ReplaceAll(t.Name(), "/", "-")
	opts, err := common.ParseRedisOptions(&cfg.Storage.Redis.Connection)
	require.NoError(t, err)

	admin := goredis.NewClient(&goredis.Options{Addr: "localhost:6379"})
	t.Cleanup(func() { _ = admin.Close() })
	ctx := context.Background()
	purge := func() {
		iter := admin.Scan(ctx, 0, cfg.Storage.Redis.Connection.Prefix+"*", 100).Iterator()
		for iter.Next(ctx) {
			admin.Del(ctx, iter.Val())
		}
	}
	purge()
	t.Cleanup(purge)

	client, err := newRedisStateClient(opts, logging.NewLogger(nil))
	require.NoError(t, err)
	keys, err := redisstate.NewKeys(client.Prefix(), cfg.Apikey, cfg.Storage.Redis.Namespace)
	require.NoError(t, err)
	fence := func() int64 {
		v, err := admin.HGet(ctx, keys.Meta(), redisstate.FenceField).Int64()
		if err != nil {
			return 0
		}
		return v
	}

	a := newTwoSupervisorNode(t, cfg)
	b := newTwoSupervisorNode(t, cfg)
	require.NotEqual(t, a.sup.owner, b.sup.owner)

	within := func(d time.Duration, cond func() bool, msg string) {
		t.Helper()
		deadline := time.Now().Add(d)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for: %s (a: %q b: %q)", msg, a.sup.Status().LastError, b.sup.Status().LastError)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}

	within(5*time.Second, func() bool { return a.isWriter() != b.isWriter() }, "exactly one supervisor holds the lease")
	holder, other := a, b
	if b.isWriter() {
		holder, other = b, a
	}
	within(2*time.Second, func() bool { return other.sup.Status().LastError == "not writer" }, "the other supervisor reports not writer")
	assert.False(t, other.isWriter())
	assert.Nil(t, other.lastWriter(), "no Writer is built while the lease is held elsewhere")
	holderWriter := holder.lastWriter()
	require.NotNil(t, holderWriter)
	fenceBefore := fence()
	require.Equal(t, holderWriter.token, fenceBefore)
	within(2*time.Second, func() bool { return holder.reads.Load() == 1 }, "the holder's startup resync")

	// Stay stable for several renew intervals: still one writer, same token.
	time.Sleep(700 * time.Millisecond)
	assert.True(t, holder.isWriter() && !other.isWriter(), "one writer across several renew intervals")
	assert.Equal(t, fenceBefore, fence())
	assert.Equal(t, int32(1), holder.reads.Load(), "no resync without a takeover")

	// Stop the holder: the lease is released and the other takes over.
	stopped := time.Now()
	holder.sup.Stop()
	within(300*time.Millisecond+100*time.Millisecond+2*time.Second, other.isWriter, "takeover by the other supervisor")
	t.Logf("takeover took %s", time.Since(stopped))
	newWriter := other.lastWriter()
	require.NotNil(t, newWriter)
	assert.Greater(t, newWriter.token, holderWriter.token, "the fence strictly increases")
	assert.Equal(t, newWriter.token, fence())
	within(2*time.Second, func() bool { return other.reads.Load() == 1 }, "the takeover resync")
	time.Sleep(300 * time.Millisecond)
	assert.Equal(t, int32(1), other.reads.Load(), "exactly one resync for the takeover term")
	assert.Equal(t, int32(1), newWriter.starts.Load())

	// A write with the old token is refused and changes nothing.
	before, err := admin.HGetAll(ctx, keys.Meta()).Result()
	require.NoError(t, err)
	staleOpts := redisstate.DefaultOptions()
	staleOpts.Owner = holderWriter.owner
	staleOpts.Token = holderWriter.token
	fp := util.ConfigFingerprint(cfg.Apikey, cfg.FlagSpecVersion, cfg.FlagSetsFilter)
	stale, err := redisstate.NewWriter(noScoresClient{client}, keys, fp, staleOpts, logging.NewLogger(nil))
	require.NoError(t, err)
	err = stale.Reset()
	require.Error(t, err)
	assert.ErrorIs(t, err, redisstate.ErrFenced)
	after, err := admin.HGetAll(ctx, keys.Meta()).Result()
	require.NoError(t, err)
	assert.Equal(t, before, after, "the stale token changed nothing")
	assert.Equal(t, newWriter.owner, admin.Get(ctx, keys.Lease()).Val(), "the lease still belongs to the new holder")
}

func TestDependencyHealthStandbyHealthyFaultsDegraded(t *testing.T) {
	t.Run("waiting for the first cloud sync is healthy", func(t *testing.T) {
		h := newRoleHarness(t, false, false)
		eventually(t, func() bool { return h.sup.Status().LastError != "" }, "waiting state reported")
		healthy, _ := h.sup.DependencyHealth()
		assert.True(t, healthy)
	})

	t.Run("another proxy holds the lease is healthy", func(t *testing.T) {
		h := newRoleHarness(t, false, false)
		h.lease.failAcquire(redisstate.ErrLeaseHeld)
		h.gate.open()
		eventually(t, func() bool { return h.sup.Status().LastError == "not writer" }, "lease held reported")
		healthy, _ := h.sup.DependencyHealth()
		assert.True(t, healthy)
	})

	t.Run("an acquire error is unhealthy with the error as message", func(t *testing.T) {
		h := newRoleHarness(t, false, false)
		h.lease.failAcquire(errors.New("network melted 42"))
		h.gate.open()
		eventually(t, func() bool { return strings.Contains(h.sup.Status().LastError, "network melted 42") }, "acquire error reported")
		healthy, msg := h.sup.DependencyHealth()
		assert.False(t, healthy)
		assert.Equal(t, healthReasonNoLease, msg)
		assert.NotContains(t, msg, "network melted", "the unauthenticated route never carries the error text")
	})

	t.Run("a foreign fingerprint refusal is unhealthy", func(t *testing.T) {
		h := newRoleHarness(t, false, false)
		h.lease.failAcquire(redisstate.ErrEnvironmentMismatch)
		h.gate.open()
		eventually(t, func() bool { return h.sup.Status().EnvironmentMismatch }, "refusal reported")
		healthy, _ := h.sup.DependencyHealth()
		assert.False(t, healthy)
	})

	t.Run("the active writer follows its own status", func(t *testing.T) {
		h := newRoleHarness(t, false, true)
		h.awaitStarted(1)
		healthy, _ := h.sup.DependencyHealth()
		assert.True(t, healthy)

		h.writerAt(0).unhealthy.Store(true)
		healthy, msg := h.sup.DependencyHealth()
		assert.False(t, healthy)
		assert.Equal(t, healthReasonWriterFailing, msg)
	})

	t.Run("a lease lost after being the writer is unhealthy until the next state", func(t *testing.T) {
		h := newRoleHarness(t, false, true)
		h.awaitStarted(1)
		h.lease.failRenew(errors.New("transient"), errors.New("transient"))
		h.clock.Advance(2 * time.Second)
		eventually(t, func() bool { return h.sup.Status().LastError != "" }, "step down reported")
		healthy, _ := h.sup.DependencyHealth()
		assert.False(t, healthy)
	})
}

// A startup Redis failure survives the "waiting for first cloud sync" state and ends with the first real result.
func TestStartupFaultEndsWithTheFirstRealState(t *testing.T) {
	for name, tc := range map[string]struct {
		acquireErr  error
		wantHealthy bool
		wantMessage string
	}{
		"another proxy holds the lease":    {acquireErr: redisstate.ErrLeaseHeld, wantHealthy: true},
		"acquire fails for another reason": {acquireErr: errors.New("boom"), wantMessage: healthReasonNoLease},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRoleHarness(t, false, false)
			eventually(t, func() bool { return h.sup.Status().LastError != "" }, "waiting state reported")
			h.sup.setStartupFault()
			healthy, msg := h.sup.DependencyHealth()
			assert.False(t, healthy)
			assert.Equal(t, healthReasonUnreachable, msg)

			h.lease.failAcquire(tc.acquireErr)
			h.gate.open()
			eventually(t, func() bool { return h.lease.acquireCount() == 1 }, "acquire attempted")
			eventually(t, func() bool { _, m := h.sup.DependencyHealth(); return m != healthReasonUnreachable }, "fault replaced")
			healthy, msg = h.sup.DependencyHealth()
			assert.Equal(t, tc.wantHealthy, healthy)
			assert.Equal(t, tc.wantMessage, msg)
		})
	}
}

// The step-down publishes the non-writer state and drops the lease info before it waits on the lease release, so a
// poll during that wait does not see a healthy standby or a lease that is already given up.
func TestStepDownIsVisibleBeforeTheLeaseReleaseReturns(t *testing.T) {
	h := newRoleHarness(t, false, true)
	h.awaitStarted(1)
	require.True(t, h.sup.Lease().Holder)

	release := newGate()
	h.lease.mu.Lock()
	h.lease.releaseGate = release
	h.lease.mu.Unlock()
	h.lease.failRenew(errors.New("transient"), errors.New("transient"))
	h.clock.Advance(2 * time.Second)

	eventually(t, func() bool { return !h.sup.Lease().Holder }, "lease info cleared while the release is still blocked")
	assert.Empty(t, h.lease.releaseCalls(), "the release has not returned yet")
	healthy, msg := h.sup.DependencyHealth()
	assert.False(t, healthy)
	assert.Equal(t, healthReasonStopped, msg)
	close(release.ch)
}

// A stopped writer reports that it stopped, not that the lease cannot be taken, and keeps the mismatch of its status.
func TestStoppedWriterKeepsItsMismatchAndReason(t *testing.T) {
	h := newRoleHarness(t, false, true)
	h.awaitStarted(1)
	w := h.writerAt(0)
	w.unhealthy.Store(true)
	w.dead.Store(true)

	h.clock.Advance(2 * time.Second)
	eventually(t, func() bool { return len(h.lease.releaseCalls()) == 1 }, "step down on dead writer")
	healthy, msg := h.sup.DependencyHealth()
	assert.False(t, healthy)
	assert.Equal(t, healthReasonStopped, msg, "a stopped writer is not a lease problem")
	assert.False(t, h.sup.Status().EnvironmentMismatch)

	t.Run("environment mismatch survives the stop", func(t *testing.T) {
		h := newRoleHarness(t, false, true)
		h.awaitStarted(1)
		w := h.writerAt(0)
		w.unhealthy.Store(true)
		w.mismatch.Store(true)
		w.dead.Store(true)
		h.clock.Advance(2 * time.Second)
		eventually(t, func() bool { return len(h.lease.releaseCalls()) == 1 }, "step down on dead writer")
		healthy, msg := h.sup.DependencyHealth()
		assert.False(t, healthy)
		assert.Equal(t, healthReasonMismatch, msg)
		assert.True(t, h.sup.Status().EnvironmentMismatch)
	})
}

// When the self-fence timer aborts a writer whose renew is stuck, the fenced state and the cleared lease are visible
// before the renew returns and the role loop reaches the step down.
func TestSelfFenceIsVisibleWhileRenewIsStuck(t *testing.T) {
	h := newRoleHarness(t, false, true)
	h.awaitStarted(1)
	w := h.writerAt(0)
	require.True(t, h.sup.Lease().Holder)
	// Abort blocks like a worker stuck in a Redis call, so the state must be published before it is called.
	abortGate := newGate()
	w.abortGate.Store(abortGate)
	hung := h.lease.blockNextRenew()
	h.clock.Advance(2 * time.Second)
	eventually(t, func() bool { return h.lease.renewCount() == 1 }, "renew in flight")
	h.clock.Advance(2 * time.Second)
	eventually(t, func() bool { return w.aborts.Load() == 1 }, "self-fence abort called and blocked")

	assert.False(t, h.sup.Lease().Holder, "lease info is already cleared while Abort is blocked")
	snapshot := h.sup.Snapshot()
	assert.Equal(t, redisRoleSelfFenced, snapshot.Role)
	assert.Equal(t, redisErrSelfFenced, snapshot.ErrorCode)
	assert.Zero(t, snapshot.Lease.Term)
	assert.NotNil(t, snapshot.Lease.OwnerHash)
	require.Len(t, h.lease.releaseCalls(), 1, "exactly one watcher Release precedes Abort")
	assert.Equal(t, h.sup.owner, h.lease.releaseCalls()[0].owner)
	assert.Equal(t, int64(1), h.lease.releaseCalls()[0].token)
	healthy, msg := h.sup.DependencyHealth()
	assert.False(t, healthy)
	assert.Equal(t, healthReasonStopped, msg)

	// The stuck renew returns while Abort is still blocked: it must not bring the lease info back.
	timersBeforeReturn := h.clock.createdTimers()
	hung.open()
	eventually(t, func() bool { return h.lease.renewsReturned() == 1 }, "stuck renew returned")
	eventually(t, func() bool { return h.clock.createdTimers() > timersBeforeReturn }, "post-Renew timer rearm")
	assert.False(t, h.sup.Lease().Holder, "a late renew does not restore the lease while Abort is blocked")
	abortGate.open()
	eventually(t, func() bool { return len(h.lease.releaseCalls()) == 2 }, "the later step-down Release is harmless")
}

// A forced Reset that finishes after the self-fence published the stopped state must not make the writer active again,
// even while the renew is stuck and the role loop cannot reach the step down.
func TestResetFinishingAfterSelfFenceDoesNotRepublishTheWriter(t *testing.T) {
	h := newRoleHarness(t, true, false)
	h.script.holdReset()
	h.gate.open()
	eventually(t, func() bool { return h.script.resetCount() == 1 }, "Reset in progress")
	starting := h.sup.Snapshot()
	assert.Equal(t, redisRoleStarting, starting.Role)
	assert.Empty(t, starting.ErrorCode)
	assert.True(t, starting.Lease.Holder)
	assert.Zero(t, starting.Lease.LastRenewUnixMs)
	w := h.writerAt(0)
	abortGate := newGate()
	w.abortGate.Store(abortGate)
	hung := h.lease.blockNextRenew()
	h.clock.Advance(2 * time.Second)
	eventually(t, func() bool { return h.lease.renewCount() == 1 }, "renew in flight")
	h.clock.Advance(2 * time.Second)
	eventually(t, func() bool { return w.aborts.Load() == 1 }, "self-fence abort called and blocked")
	require.Len(t, h.lease.releaseCalls(), 1, "exactly one watcher Release precedes Abort")
	healthy, msg := h.sup.DependencyHealth()
	require.False(t, healthy)
	require.Equal(t, healthReasonStopped, msg)

	h.script.releaseHold() // the Reset finishes while the renew is stuck
	settle()
	assert.Nil(t, h.active(), "the fenced term must not publish its writer")
	healthy, msg = h.sup.DependencyHealth()
	assert.False(t, healthy)
	assert.Equal(t, healthReasonStopped, msg)
	assert.False(t, h.sup.Lease().Holder)
	// The renew returns while Abort is still blocked, so the role loop reads the Reset result before t.fenced closes.
	timersBeforeReturn := h.clock.createdTimers()
	hung.open()
	eventually(t, func() bool { return h.lease.renewsReturned() == 1 }, "stuck renew returned")
	eventually(t, func() bool { return h.clock.createdTimers() > timersBeforeReturn }, "post-Renew timer rearm")
	assert.Contains(t, h.sup.Status().LastError, "lease deadline passed", "the original cause stays")
	assert.Len(t, h.lease.releaseCalls(), 1, "only the watcher Release has run before Abort returns")
	abortGate.open()
	eventually(t, func() bool { return len(h.lease.releaseCalls()) == 2 }, "step down after Abort returns")
	assert.Contains(t, h.sup.Status().LastError, "lease deadline passed", "the step down keeps the first stop cause")
	assert.NotContains(t, h.sup.Status().LastError, "starting the writer")
	assert.Equal(t, 0, h.logCount("redis state: stepping down: starting the writer: the term was fenced before the writer started"))
}

// Later stops of the same term (a lease-lost renew, a failed late Reset) go through stepDown, which must keep the
// self-fence cause that was published first.
func TestFirstStopCauseSurvivesLaterStepDowns(t *testing.T) {
	t.Run("a late lease-lost renew", func(t *testing.T) {
		h := newRoleHarness(t, false, true)
		h.awaitStarted(1)
		w := h.writerAt(0)
		abortGate := newGate()
		w.abortGate.Store(abortGate)
		h.lease.failRenew(redisstate.ErrLeaseLost)
		hung := h.lease.blockNextRenew()
		h.clock.Advance(2 * time.Second)
		eventually(t, func() bool { return h.lease.renewCount() == 1 }, "renew in flight")
		h.clock.Advance(2 * time.Second)
		eventually(t, func() bool { return w.aborts.Load() == 1 }, "self-fence abort called and blocked")
		require.Contains(t, h.sup.Status().LastError, "lease deadline passed")

		hung.open() // the renew answers lease lost while Abort is blocked
		eventually(t, func() bool { return w.aborts.Load() == 2 }, "step down reached its own Abort")
		assert.Contains(t, h.sup.Status().LastError, "lease deadline passed", "the first stop cause stays")
		assert.Equal(t, 1, h.logCount("redis state: not writer: lease deadline passed, writer aborted"), "logged once")
		abortGate.open()
	})

	t.Run("a late Reset error", func(t *testing.T) {
		h := newRoleHarness(t, true, false)
		h.script.failReset(errors.New("reset boom"))
		h.script.holdReset()
		h.gate.open()
		eventually(t, func() bool { return h.script.resetCount() == 1 }, "Reset in progress")
		w := h.writerAt(0)
		abortGate := newGate()
		w.abortGate.Store(abortGate)
		hung := h.lease.blockNextRenew()
		h.clock.Advance(2 * time.Second)
		eventually(t, func() bool { return h.lease.renewCount() == 1 }, "renew in flight")
		h.clock.Advance(2 * time.Second)
		eventually(t, func() bool { return w.aborts.Load() == 1 }, "self-fence abort called and blocked")

		h.script.releaseHold() // the Reset fails while Abort is blocked
		hung.open()
		eventually(t, func() bool { return h.lease.renewsReturned() == 1 }, "stuck renew returned")
		settle()
		assert.Contains(t, h.sup.Status().LastError, "lease deadline passed", "the first stop cause stays")
		assert.NotContains(t, h.sup.Status().LastError, "reset boom")
		abortGate.open()
	})
}

// leaseJSON serializes the lease the way /admin/observability does.
func leaseJSON(t *testing.T, l redisstate.LeaseInfo) map[string]interface{} {
	t.Helper()
	raw, err := json.Marshal(l)
	require.NoError(t, err)
	var out map[string]interface{}
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

// The lease view never carries the owner id (host name and process id): not as the holder, not as a standby, not
// after the self-fence, and the fence and renew time are right while it holds.
func TestLeaseViewNeverShowsTheOwner(t *testing.T) {
	t.Run("holder, then self-fenced", func(t *testing.T) {
		h := newRoleHarness(t, false, true)
		h.awaitStarted(1)
		got := leaseJSON(t, h.sup.Lease())
		assert.NotContains(t, got, "owner")
		assert.Equal(t, true, got["holder"])
		assert.Equal(t, float64(1), got["fence"])
		assert.Equal(t, float64(1), got["term"])
		assert.Nil(t, got["lastRenewUnixMs"], "acquire is not a renew")
		assert.NotNil(t, got["ownerHash"])
		assert.NotNil(t, got["ownerObservedAtUnixMs"])

		hung := h.lease.blockNextRenew()
		h.clock.Advance(2 * time.Second)
		eventually(t, func() bool { return h.lease.renewCount() == 1 }, "renew in flight")
		h.clock.Advance(2 * time.Second)
		eventually(t, func() bool { return !h.sup.Lease().Holder }, "self-fence cleared the lease")
		fenced := leaseJSON(t, h.sup.Lease())
		assert.NotContains(t, fenced, "owner")
		assert.Equal(t, false, fenced["holder"])
		assert.Nil(t, fenced["fence"])
		assert.Nil(t, fenced["term"])
		assert.Nil(t, fenced["lastRenewUnixMs"])
		assert.Equal(t, got["ownerHash"], fenced["ownerHash"], "the last observation is historical")
		hung.open()
	})

	t.Run("standby", func(t *testing.T) {
		h := newRoleHarness(t, false, false)
		h.lease.failAcquire(redisstate.ErrLeaseHeld)
		h.gate.open()
		eventually(t, func() bool { return h.sup.Status().LastError == "not writer" }, "standby reported")
		got := leaseJSON(t, h.sup.Lease())
		assert.NotContains(t, got, "owner")
		assert.Equal(t, false, got["holder"])
		assert.NotNil(t, got["ownerHash"])
		assert.NotNil(t, got["ownerObservedAtUnixMs"])
		assert.Nil(t, got["term"])
	})
}

func TestLeaseInfoFollowsAcquireRenewAndStepDown(t *testing.T) {
	h := newRoleHarness(t, false, true)
	start := h.clock.Now()
	h.awaitStarted(1)

	got := h.sup.Lease()
	assert.True(t, got.Holder)
	assert.Equal(t, int64(1), got.Fence)
	assert.Equal(t, int64(1), got.Term)
	assert.Zero(t, got.LastRenewUnixMs)
	assert.NotNil(t, got.OwnerHash)
	assert.NotNil(t, got.OwnerObservedAtUnixMs)
	h.writerAt(0).unhealthy.Store(true)
	degraded := h.sup.Snapshot()
	assert.Equal(t, redisRoleWriter, degraded.Role)
	assert.Equal(t, redisErrWriterUnhealthy, degraded.ErrorCode)
	h.writerAt(0).unhealthy.Store(false)

	h.clock.Advance(2 * time.Second)
	eventually(t, func() bool { return h.lease.renewCount() == 1 }, "first renew")
	eventually(t, func() bool { return h.sup.Lease().LastRenewUnixMs == start.Add(2*time.Second).UnixMilli() }, "renew time moved")
	assert.Equal(t, int64(1), h.sup.Lease().Fence)

	h.lease.failRenew(errors.New("transient"), errors.New("transient"))
	h.clock.Advance(2 * time.Second)
	eventually(t, func() bool { return !h.sup.Lease().Holder }, "lease cleared on step down")
	steppedDown := h.sup.Lease()
	assert.False(t, steppedDown.Holder)
	assert.Zero(t, steppedDown.Fence)
	assert.Zero(t, steppedDown.Term)
	assert.Zero(t, steppedDown.LastRenewUnixMs)
	assert.Equal(t, got.OwnerHash, steppedDown.OwnerHash)
	assert.NotNil(t, steppedDown.OwnerObservedAtUnixMs)
	assert.Equal(t, 1, h.logCount("redis state: lease acquired, fence 1"), "the fence is logged once per acquisition")

	h.clock.Advance(2 * time.Second)
	eventually(t, func() bool { return h.sup.Lease().Fence == 2 }, "next term has a higher fence")
	assert.True(t, h.sup.Lease().Holder)
}

// The admin observability controller finds the lease through this method set.
var _ interface{ Lease() redisstate.LeaseInfo } = (*redisStateSupervisor)(nil)
