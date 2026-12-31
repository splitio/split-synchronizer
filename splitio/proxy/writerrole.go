package proxy

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync/atomic"
	"time"

	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/go-toolkit/v5/redis"

	"github.com/splitio/split-synchronizer/v5/splitio/common"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"
	"github.com/splitio/split-synchronizer/v5/splitio/util"
)

// roleTimer is the subset of time.Timer the role loop uses, so tests can drive time.
type roleTimer interface {
	C() <-chan time.Time
	Stop() bool
}

// roleClock is the time source of the role loop (D10). Tests inject a manual clock; production uses the real one.
type roleClock interface {
	Now() time.Time
	// Elapsed is a monotonic reading: it never jumps with the wall clock. The self-fence deadline is kept in it.
	Elapsed() time.Duration
	NewTimer(d time.Duration) roleTimer
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

// clockOrigin carries a monotonic reading, so time.Since(clockOrigin) is immune to wall clock changes.
var clockOrigin = time.Now()

func (realClock) Elapsed() time.Duration { return time.Since(clockOrigin) }

func (realClock) NewTimer(d time.Duration) roleTimer { return realTimer{time.NewTimer(d)} }

type realTimer struct{ *time.Timer }

func (t realTimer) C() <-chan time.Time { return t.Timer.C }

// leaseAPI is what the role loop needs from redisstate.LeaseClient.
type leaseAPI interface {
	Acquire(ctx context.Context, keys redisstate.Keys, owner, fingerprint string, ttl time.Duration, newTerm, forceFresh bool) (int64, error)
	Renew(ctx context.Context, keys redisstate.Keys, owner string, ttl time.Duration) (int64, error)
	Release(ctx context.Context, keys redisstate.Keys, owner string, token int64) error
	Close() error
}

// roleWriter is the Writer surface the role loop and the storage facades use. *redisstate.Writer implements it.
type roleWriter interface {
	redisstate.FlagWriter
	redisstate.RuleBasedSegmentWriter
	redisstate.SegmentWriter
	Start(source redisstate.Source) error
	Stop()
	BeginAbort()
	Abort()
	Reset() error
	Dead() bool
	Status() redisstate.Status
	RequestResync()
}

type writerHolder struct{ w roleWriter }

// roleDeps are the seams of the role loop. setupRedisState fills the production values.
type roleDeps struct {
	clock     roleClock
	lease     leaseAPI
	newClient func() (*redis.PrefixedRedisClient, error)
	newWriter func(client *redis.PrefixedRedisClient, keys redisstate.Keys, fingerprint string, opts redisstate.Options) (roleWriter, error)
}

// configClient is the writer client plus CONFIG GET. The go-toolkit prefixed client has none, so the lease client, which
// owns a direct go-redis connection, answers it.
type configClient struct {
	redisstate.Client
	redisstate.ConfigReader
}

// scoreClient is configClient plus ZSCORE, answered by the same go-redis connection. It embeds configClient, not the
// Client interface, so CONFIG GET stays reachable.
type scoreClient struct {
	configClient
	redisstate.ScoreReader
}

// withConfigReader returns the client with CONFIG GET attached, or the client itself when reader is nil.
func withConfigReader(client redisstate.Client, reader redisstate.ConfigReader) redisstate.Client {
	if reader == nil {
		return client
	}
	return configClient{Client: client, ConfigReader: reader}
}

// productionWriterFactory builds the writer factory. config answers the maxmemory-policy probe at writer start; nil means
// the policy stays unknown. When config also reads sorted set scores, the writer gets ZSCORE for its resync checks.
func productionWriterFactory(logger logging.LoggerInterface, config redisstate.ConfigReader) func(*redis.PrefixedRedisClient, redisstate.Keys, string, redisstate.Options) (roleWriter, error) {
	scores, _ := config.(redisstate.ScoreReader)
	return func(client *redis.PrefixedRedisClient, keys redisstate.Keys, fingerprint string, opts redisstate.Options) (roleWriter, error) {
		wc := withConfigReader(client, config)
		if scores != nil {
			wc = scoreClient{configClient: configClient{Client: client, ConfigReader: config}, ScoreReader: scores}
		}
		w, err := redisstate.NewWriter(wc, keys, fingerprint, opts, logger)
		if err != nil {
			return nil, err
		}
		return w, nil
	}
}

// setFault records why this proxy is not the writer. The line is logged once per state change (H-3).
func (s *redisStateSupervisor) setFault(reason string, mismatch bool, code string) {
	s.setNonWriterState(reason, mismatch, false, true, false, redisRoleFault, code)
}

// setStandby records an expected non-writer state: another proxy holds the lease.
func (s *redisStateSupervisor) setStandby(reason string) {
	s.setNonWriterState(reason, false, true, true, false, redisRoleStandby, "")
}

// setWaiting records the state before the first cloud sync. It keeps a startup Redis failure, since nothing has been
// tried against Redis yet.
func (s *redisStateSupervisor) setWaiting(reason string) {
	s.setNonWriterState(reason, false, true, false, false, redisRoleWaiting, "")
}

// setNonWriterState publishes the state in one critical section. A real result (clearFault) also ends a startup
// Redis failure, so a poll never sees the old fault gone and the new state not yet set.
func (s *redisStateSupervisor) setNonWriterState(reason string, mismatch, standby, clearFault, stopped bool, role, code string) {
	s.mtx.Lock()
	changed := s.lastErr != reason || s.mismatch != mismatch
	s.lastErr = reason
	s.mismatch = mismatch
	s.standby = standby
	s.stopped = stopped
	s.clearHeldLeaseLocked()
	if clearFault {
		s.startupFault = false
	}
	if clearFault || !s.startupFault {
		s.role = role
		s.errorCode = code
	}
	s.mtx.Unlock()
	if changed {
		s.logger.Info(fmt.Sprintf("redis state: %s", reason))
	}
}

func (s *redisStateSupervisor) markStopped(code string) {
	s.mtx.Lock()
	s.clearHeldLeaseLocked()
	s.role = redisRoleStopped
	s.errorCode = code
	s.stopped = true
	s.standby = false
	s.mtx.Unlock()
}

func (s *redisStateSupervisor) stopping() bool {
	select {
	case <-s.stop:
		return true
	default:
		return false
	}
}

// sleep waits d on the role clock. It returns false when Stop was called first.
func (s *redisStateSupervisor) sleep(d time.Duration) bool {
	t := s.deps.clock.NewTimer(d)
	defer t.Stop()
	select {
	case <-s.stop:
		return false
	case <-t.C():
		return true
	}
}

// run is the role loop (D10). It starts acquiring only after the source gate opened (D11, INV-5).
func (s *redisStateSupervisor) run() {
	defer close(s.done)
	defer func() {
		if err := s.deps.lease.Close(); err != nil {
			s.logger.Debug(fmt.Sprintf("redis state: closing lease client: %v", err))
		}
	}()
	// cur is the term in progress. It is only touched by this goroutine. The recover below is registered after the lease
	// close so it runs first and can still release the lease.
	var cur *term
	defer func() {
		if r := recover(); r != nil {
			s.logger.Error(fmt.Sprintf("redis state: role loop stopped by a panic: %v\n%s", r, debug.Stack()))
			reason := fmt.Sprintf("role loop stopped: %v", r)
			if cur != nil {
				s.abandon(cur, reason)
				return
			}
			// No term is in progress and the loop is dead: no acquire will run, so this is a stopped writer, not a
			// lease problem.
			s.setNonWriterState(fmt.Sprintf("not writer: %s", reason), false, false, true, true, redisRoleStopped, redisErrRoleLoopStopped)
		}
	}()
	defer s.markStopped("")

	s.setWaiting("not writer: waiting for first cloud sync")
	select {
	case <-s.stop:
		return
	case <-s.gate.wait():
	}

	retry := s.leaseTTL / 3
	failedStarts := 0 // consecutive terms that ended with a permanent Start failure
	for !s.stopping() {
		t, err := s.acquire()
		if err != nil {
			s.reportAcquireError(err)
			wait := retry
			if errors.Is(err, redisstate.ErrLeaseReadOnly) {
				// a wrong endpoint does not heal by retrying fast; a restart with a new config starts clean
				wait = readOnlyAcquireInterval
			}
			if !s.sleep(wait) {
				return
			}
			continue
		}
		cur = t
		permanent := s.hold(t)
		cur = nil
		if s.stopping() {
			return
		}
		wait := retry
		if permanent {
			failedStarts++
			wait = startBackoff(retry, failedStarts)
			s.logger.Error(fmt.Sprintf("redis state: the writer cannot start (%d in a row), the next attempt is in %s: check the Redis version and permissions", failedStarts, wait))
		} else {
			failedStarts = 0
		}
		if !s.sleep(wait) {
			return
		}
	}
}

func (s *redisStateSupervisor) reportAcquireError(err error) {
	switch {
	case errors.Is(err, redisstate.ErrLeaseHeld):
		s.setStandby("not writer")
	case errors.Is(err, redisstate.ErrEnvironmentMismatch):
		s.setFault("not writer: refused: foreign fingerprint; use a different redis-state-namespace, or, only if the stored state is no longer needed, start once with force-fresh-startup and then remove it", true, redisErrMismatch)
	case errors.Is(err, redisstate.ErrSchemaUnsupported):
		s.setFault("not writer: refused: unsupported state schema; use a different redis-state-namespace or delete the keys of that namespace", true, redisErrMismatch)
	case errors.Is(err, redisstate.ErrLeaseReadOnly):
		s.setFault(fmt.Sprintf("not writer: configuration error: the Redis endpoint is a read only replica (READONLY), use the primary endpoint; trying again every %s", readOnlyAcquireInterval), false, redisErrReadOnly)
	case errors.Is(err, errWriterFactory):
		s.setFault(fmt.Sprintf("not writer: %v", err), false, redisErrWriterStart)
	case isRedisUnavailable(err):
		s.setFault(fmt.Sprintf("not writer: %v", err), false, redisErrUnavailable)
	default:
		s.setFault(fmt.Sprintf("not writer: %v", err), false, redisErrAcquire)
	}
}

// detailedLeaseClient is the optional lease capability that also reports the owner seen in the same EVAL. A lease
// client without it still works, but the observability payload then has no owner observation for a refused acquire.
type detailedLeaseClient interface {
	AcquireDetailed(context.Context, redisstate.Keys, string, string, time.Duration, bool, bool) (redisstate.AcquireResult, error)
}

var errWriterFactory = errors.New("redis writer factory failed")

// term is one lease term: one lease token and one Writer.
type term struct {
	token    int64
	sent     time.Duration // immutable pre-Acquire Elapsed reading; anchors the fence and first renewal
	keys     redisstate.Keys
	w        roleWriter
	started  atomic.Bool
	deadline atomic.Int64 // nanoseconds on the monotonic role clock (roleClock.Elapsed), not wall time
	moved    chan struct{}
	fenced   chan struct{} // closed when the self-fence timer aborted the writer
	// fencedNow is set with the stopped state, before Abort is called. A renew or a Reset that finishes late must
	// not bring the lease info or the active writer back after that. Guarded by the supervisor mutex for writes.
	fencedNow atomic.Bool
	done      chan struct{} // closed when the term ends, stops the watcher
	watchDone chan struct{} // closed when the watcher has returned and finished its cleanup
	// startDone is closed when the start goroutine of hold has returned. It stays nil until hold starts it.
	startDone chan struct{}
}

// acquire builds the Redis client and the Writer for a new term, then takes the lease. A nil error means this proxy
// holds the lease at term.token. The Writer is created but not started.
func (s *redisStateSupervisor) acquire() (*term, error) {
	client, err := s.client()
	if err != nil {
		return nil, err
	}
	keys, err := redisstate.NewKeys(client.Prefix(), s.cfg.Apikey, s.cfg.Storage.Redis.Namespace)
	if err != nil {
		return nil, common.NewInitError(fmt.Errorf("error building redis state keys: %w", err), common.ExitInvalidConfiguration)
	}
	fingerprint := util.ConfigFingerprint(s.cfg.Apikey, s.cfg.FlagSpecVersion, s.cfg.FlagSetsFilter)

	sent := s.deps.clock.Elapsed()
	// The lease runs from when the request left, so take the wall clock before the call, not after the reply.
	sentWall := s.deps.clock.Now()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-s.stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	var token int64
	if detailed, ok := s.deps.lease.(detailedLeaseClient); ok {
		var result redisstate.AcquireResult
		result, err = detailed.AcquireDetailed(ctx, keys, s.owner, fingerprint, s.leaseTTL, s.newTerm, s.resetPending)
		token = result.Token
		if result.Owner != "" {
			s.observeOwner(result.Owner, s.deps.clock.Now())
		}
	} else {
		token, err = s.deps.lease.Acquire(ctx, keys, s.owner, fingerprint, s.leaseTTL, s.newTerm, s.resetPending)
	}
	if err != nil {
		return nil, err
	}
	s.newTerm = false

	opts := s.writerOptions()
	opts.Owner = s.owner
	opts.Token = token
	w, err := s.deps.newWriter(client, keys, fingerprint, opts)
	if err != nil {
		s.releaseBestEffort(keys, token)
		s.newTerm = true
		return nil, fmt.Errorf("%w: creating the redis state writer: %w", errWriterFactory, err)
	}
	t := &term{token: token, sent: sent, keys: keys, w: w, moved: make(chan struct{}, 1), fenced: make(chan struct{}), done: make(chan struct{}), watchDone: make(chan struct{})}
	t.deadline.Store(int64(sent + s.leaseTTL - s.leaseTTL/3))
	s.setLease(token, sentWall)
	// The fence is the term number. It carries no host name or process id, so it is safe to log and lets an operator
	// match this term with /admin/observability and with the pod logs.
	s.logger.Info(fmt.Sprintf("redis state: lease acquired, fence %d", token))
	return t, nil
}

// client returns the writer client, building it the first time it is needed. An unreachable Redis is a retryable acquire error.
func (s *redisStateSupervisor) client() (*redis.PrefixedRedisClient, error) {
	if s.redisClient != nil {
		return s.redisClient, nil
	}
	c, err := s.deps.newClient()
	if err != nil {
		return nil, fmt.Errorf("redis client: %w", err)
	}
	s.redisClient = c
	return c, nil
}

func (s *redisStateSupervisor) writerOptions() redisstate.Options {
	redisCfg := s.cfg.Storage.Redis
	options := redisstate.DefaultOptions()
	options.Retention = time.Duration(redisCfg.RetentionHours) * time.Hour
	options.MaxAttempts = int(redisCfg.WriteMaxAttempts)
	options.BackoffMaxWait = time.Duration(redisCfg.WriteBackoffMaxMs) * time.Millisecond
	options.MaxPendingChanges = int(redisCfg.MaxPendingChanges)
	options.ChunkSize = int(redisCfg.ChunkSize)
	options.PurgeBatch = int(redisCfg.PurgeBatch)
	options.StopTimeoutMs = redisCfg.StopTimeoutMs
	return options
}

// watch is the independent self-fence timer (D3, INV-7): it aborts the Writer at the deadline even when the renew call
// is stuck. A renew that succeeds in time moves the deadline and wakes the watcher.
func (s *redisStateSupervisor) watch(t *term) {
	defer close(t.watchDone)
	for {
		wait := time.Duration(t.deadline.Load()) - s.deps.clock.Elapsed()
		if wait < 0 {
			wait = 0
		}
		timer := s.deps.clock.NewTimer(wait)
		select {
		case <-t.done:
			timer.Stop()
			return
		case <-t.moved:
			timer.Stop()
		case <-timer.C():
			if int64(s.deps.clock.Elapsed()) < t.deadline.Load() {
				continue
			}
			// Publish the fenced state, detach the facades and make the writer refuse work before the Release.
			// Release is synchronous and can block up to LeaseCallBound, so admission must already be closed while
			// it waits. Detaching is not enough: a facade call that captured the writer earlier can still enqueue,
			// so BeginAbort closes admission on the writer itself, synchronously. A Renew admitted just before
			// publication may still enter Redis, but it cannot extend a lease deleted by this Release. Only the
			// join with the worker (Abort) runs on its own goroutine, and the watcher waits for it after the
			// Release; the role loop may reach stepDown much later.
			s.publishWriterStopped(t, "lease deadline passed, writer aborted", redisErrSelfFenced)
			s.detach()
			t.w.BeginAbort()
			aborted := make(chan struct{})
			go func() {
				defer close(aborted)
				_ = s.guard(t, "self-fence abort", func() error { t.w.Abort(); return nil })
			}()
			s.releaseBestEffort(t.keys, t.token)
			<-aborted
			close(t.fenced)
			return
		}
	}
}

// publishWriterStopped makes the stopped writer visible: it is no longer the active writer, its status is kept as the
// non-writer state and the lease info is dropped. It does not wait on anything, so it is safe before any cleanup.
// The first call of a term sets the reason, the flags and the log line. A later call (the step down after the
// self-fence, for example) only repeats the clearing, so the cause that stopped the writer first is kept.
func (s *redisStateSupervisor) publishWriterStopped(t *term, reason, code string) {
	mismatch := t.w.Status().EnvironmentMismatch
	msg := fmt.Sprintf("not writer: %s", reason)
	// One critical section: a start goroutine finishing its Reset (setActive) or a late renew (setLeaseUnlessFenced)
	// sees either the fenced flag or the finished state, never a half-published one.
	s.mtx.Lock()
	first := !t.fencedNow.Load()
	t.fencedNow.Store(true)
	s.writer.Store(nil)
	s.generation++
	s.clearHeldLeaseLocked()
	if first {
		s.lastErr, s.mismatch, s.standby, s.stopped, s.startupFault = msg, mismatch, false, true, false
		s.role = redisRoleFault
		if code == redisErrSelfFenced {
			s.role = redisRoleSelfFenced
		} else if code == redisErrRoleLoopStopped {
			s.role = redisRoleStopped
		}
		s.errorCode = code
	}
	s.mtx.Unlock()
	if first {
		s.logger.Info(fmt.Sprintf("redis state: %s", msg))
	}
}

// errAuxPanic marks an auxiliary step of a term that panicked. guard returns it wrapped.
var errAuxPanic = errors.New("auxiliary step of the writer panicked")

// guard runs one auxiliary step of term t. A panic is logged with its stack, the writer is detached and published as
// stopped, and the panic comes back as an error. Callers close their completion signal in a defer, so the join still
// returns.
func (s *redisStateSupervisor) guard(t *term, where string, fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			s.logger.Error(fmt.Sprintf("redis state: %s stopped by a panic: %v\n%s", where, r, debug.Stack()))
			s.detach()
			s.publishWriterStopped(t, fmt.Sprintf("%s stopped: %v", where, r), redisErrRoleLoopStopped)
			err = fmt.Errorf("%w: %s: %v", errAuxPanic, where, r)
		}
	}()
	return fn()
}

// errRenewSkipped means the term is fenced or its deadline passed before a Renew could be admitted.
var errRenewSkipped = errors.New("lease renewal skipped after the fence")

// renewOnce renews the lease and returns nil when the lease is still ours at this token.
func (s *redisStateSupervisor) renewOnce(t *term) (lost bool, err error) {
	sentElapsed := s.deps.clock.Elapsed()
	if t.fencedNow.Load() || sentElapsed >= time.Duration(t.deadline.Load()) {
		return false, errRenewSkipped
	}
	sentWall := s.deps.clock.Now()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fence, err := s.deps.lease.Renew(ctx, t.keys, s.owner, s.leaseTTL)
	if err != nil {
		return errors.Is(err, redisstate.ErrLeaseLost), err
	}
	if fence != t.token {
		return true, fmt.Errorf("fence is %d, this term holds %d", fence, t.token)
	}
	deadline := sentElapsed + s.leaseTTL - s.leaseTTL/3
	if s.deps.clock.Elapsed() < time.Duration(t.deadline.Load()) {
		// Only completion before the deadline currently in force may move it to this renewal's candidate.
		t.deadline.Store(int64(deadline))
		select {
		case t.moved <- struct{}{}:
		default:
		}
		s.lastRenew = sentElapsed
		s.setLeaseUnlessFenced(t, sentWall)
	}
	return false, nil
}

// readOnlyAcquireInterval is the pause between lease attempts while Redis answers READONLY
const readOnlyAcquireInterval = 5 * time.Minute

// maxStartBackoff caps the wait between attempts after repeated permanent Start failures.
const maxStartBackoff = 5 * time.Minute

// startBackoff doubles the retry interval for each consecutive permanent Start failure, up to maxStartBackoff.
func startBackoff(retry time.Duration, failures int) time.Duration {
	d := retry
	for i := 1; i < failures && d < maxStartBackoff; i++ {
		d *= 2
	}
	if d > maxStartBackoff {
		d = maxStartBackoff
	}
	return d
}

// hold runs one term until the proxy steps down or Stop is called. It returns true when the term ended because
// Start failed with a permanent error (a *common.InitializationError such as Redis < 5.0 or a rejected probe).
func (s *redisStateSupervisor) hold(t *term) (permanentStartFailure bool) {
	go func() {
		// watch closes t.fenced only as its last statement, so a panic here means fenced is still open.
		if s.guard(t, "self-fence watcher", func() error { s.watch(t); return nil }) != nil {
			_ = s.guard(t, "self-fence admission close", func() error { t.w.BeginAbort(); return nil })
			_ = s.guard(t, "self-fence abort", func() error { t.w.Abort(); return nil })
			close(t.fenced)
		}
	}()
	defer func() {
		close(t.done)
		<-t.watchDone
	}()
	s.lastRenew = s.deps.clock.Elapsed()

	startRes := make(chan error, 1)
	t.startDone = make(chan struct{})
	go func() {
		defer close(t.startDone)
		startRes <- s.guard(t, "writer start", func() error { return s.startWriter(t) })
	}()

	interval := s.leaseTTL / 3
	first := interval - (s.deps.clock.Elapsed() - t.sent)
	if first < 0 {
		first = 0
	}
	timer := s.deps.clock.NewTimer(first)
	timerC := timer.C()
	defer func() { timer.Stop() }()
	for {
		select {
		case <-s.stop:
			s.shutdown(t, startRes, timer)
			return false
		case <-t.fenced:
			s.stepDown(t, startRes, "self-fence: no successful renew before the deadline", redisErrSelfFenced, false)
			return false
		case err := <-startRes:
			startRes = nil
			if errors.Is(err, errTermFenced) || (err != nil && t.fencedNow.Load() && !errors.Is(err, errAuxPanic)) {
				// The watcher already published the stop and owns Release plus Abort. Keep the original cause,
				// leave a failed Reset pending, and wait for t.fenced before stepping down once.
				if err != nil {
					s.logger.Debug(fmt.Sprintf("redis state: the fenced writer start returned: %v", err))
				}
				continue
			}
			if err != nil {
				s.stepDown(t, nil, fmt.Sprintf("starting the writer: %v", err), redisErrWriterStart, true)
				var initErr *common.InitializationError
				return errors.As(err, &initErr)
			}
			t.started.Store(true)
			s.markWriter(t)
		case <-timerC:
			skipped, reason, code := s.renewTickResult(t)
			if reason != "" {
				s.stepDown(t, startRes, reason, code, true)
				return false
			}
			if skipped {
				timerC = nil
				continue
			}
			next := interval - (s.deps.clock.Elapsed() - s.lastRenew)
			if next < 0 {
				next = 0
			}
			timer = s.deps.clock.NewTimer(next)
			timerC = timer.C()
		}
	}
}

// renewTick checks the Writer, then renews with one immediate retry and returns the step-down reason.
func (s *redisStateSupervisor) renewTick(t *term) string {
	_, reason, _ := s.renewTickResult(t)
	return reason
}

// renewTickResult also reports a skipped renewal and the observability error code.
func (s *redisStateSupervisor) renewTickResult(t *term) (skipped bool, reason, code string) {
	if t.started.Load() && t.w.Dead() {
		return false, "the writer stopped (worker died, environment mismatch or fenced)", redisErrWriterStopped
	}
	lost, err := s.renewOnce(t)
	if errors.Is(err, errRenewSkipped) {
		return true, "", ""
	}
	if err == nil {
		return false, "", ""
	}
	if lost {
		return false, fmt.Sprintf("lease lost: %v", err), redisErrLeaseLost
	}
	s.logger.Warning(fmt.Sprintf("redis state: lease renew failed, retrying once: %v", err))
	if lost, err = s.renewOnce(t); errors.Is(err, errRenewSkipped) {
		return true, "", ""
	} else if err != nil {
		if lost {
			return false, fmt.Sprintf("lease lost: %v", err), redisErrLeaseLost
		}
		return false, fmt.Sprintf("lease renew failed twice: %v", err), redisErrRenew
	}
	return false, "", ""
}

// startWriter runs the fenced Reset (once per process, D9), wires the facades and starts the Writer.
func (s *redisStateSupervisor) startWriter(t *term) error {
	if s.resetPending {
		if err := t.w.Reset(); err != nil {
			return fmt.Errorf("resetting redis state: %w", err)
		}
		s.resetPending = false
	}
	if !s.setActive(t) {
		return errTermFenced
	}
	if err := t.w.Start(s.gate.wrap(storage.NewRedisStateSource(s.splits, s.rbs, s.segments))); err != nil {
		return err
	}
	return nil
}

// errTermFenced is the start result of a term whose stopped state was already published (self-fence or step down).
var errTermFenced = errors.New("the term was fenced before the writer started")

// setActive publishes the writer as active and wires the facades to it. It returns false, and changes nothing, when the term was already fenced.
func (s *redisStateSupervisor) setActive(t *term) bool {
	s.mtx.Lock()
	if t.fencedNow.Load() {
		s.mtx.Unlock()
		return false
	}
	s.writer.Store(&writerHolder{w: t.w})
	// Wired in the same critical section as the fenced check: publishWriterStopped takes this mutex before the
	// watcher or the step down detaches, so a fence either finds the facades wired and detaches them, or has already
	// been seen above and nothing is wired to an aborting writer.
	s.splits.WithRedisWriter(t.w)
	s.rbs.WithRedisWriter(t.w)
	s.segments.WithRedisWriter(t.w)
	s.generation++
	s.role = redisRoleStarting
	s.lastErr = ""
	s.mismatch = false
	s.standby = false
	s.stopped = false
	s.startupFault = false
	s.mtx.Unlock()
	s.logger.Info("redis state: this proxy is the writer")
	return true
}

// markWriter promotes only a live, current term after Start has returned successfully.
func (s *redisStateSupervisor) markWriter(t *term) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if t.fencedNow.Load() {
		return
	}
	s.role = redisRoleWriter
	s.errorCode = ""
}

// stepDown ends the term: facades detached, Writer aborted without a drain, best-effort release, next acquire is a new term (F-1).
func (s *redisStateSupervisor) stepDown(t *term, startRes <-chan error, reason, code string, abort bool) {
	s.logger.Warning(fmt.Sprintf("redis state: stepping down: %s", reason))
	s.detach()
	// Publish the non-writer state and drop the lease info now, before the waits below, so a poll in between does not
	// see a healthy standby or a lease this proxy has already given up.
	s.publishWriterStopped(t, reason, code)
	if abort {
		t.w.Abort()
	}
	if startRes != nil {
		if err := <-startRes; err != nil {
			s.logger.Debug(fmt.Sprintf("redis state: the aborted writer start returned: %v", err))
		}
		s.detach()
	}
	// The start goroutine has returned, so setActive can no longer run. A start that was still in
	// Reset/Start when the first Store(nil) above ran has now published a writer; clear it again.
	s.writer.Store(nil)
	s.releaseBestEffort(t.keys, t.token)
	s.newTerm = true
}

// abandon ends the term after a panic in the role loop with the same ordering as stepDown: facades detached, Writer
// aborted, best-effort release. The loop does not run again, so the proxy stays a non-writer.
func (s *redisStateSupervisor) abandon(t *term, reason string) {
	s.detach()
	s.publishWriterStopped(t, reason, redisErrRoleLoopStopped)
	t.w.Abort()
	if t.startDone != nil {
		<-t.startDone
		s.detach()
		s.writer.Store(nil)
	}
	s.releaseBestEffort(t.keys, t.token)
	s.newTerm = true
}

// shutdown drains the Writer while an unfenced lease keeps being renewed, then releases it (D10).
func (s *redisStateSupervisor) shutdown(t *term, startRes <-chan error, timer roleTimer) {
	s.detach()
	if startRes != nil {
		// Reset or Start still running: nothing worth draining.
		t.w.Abort()
		if err := <-startRes; err != nil {
			s.logger.Debug(fmt.Sprintf("redis state: the aborted writer start returned: %v", err))
		}
		s.detach()
		s.releaseBestEffort(t.keys, t.token)
		s.writer.Store(nil)
		return
	}
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		_ = s.guard(t, "shutdown drain", func() error { t.w.Stop(); return nil })
	}()
	fenced := t.fenced
	timerC := timer.C()
	for {
		select {
		case <-drained:
			s.releaseBestEffort(t.keys, t.token)
			s.writer.Store(nil)
			return
		case <-fenced:
			// The self-fence timer released the lease and aborted the writer, so Stop returns at once.
			fenced = nil
		case <-timerC:
			if _, err := s.renewOnce(t); errors.Is(err, errRenewSkipped) {
				timerC = nil
				continue
			} else if err != nil {
				s.logger.Warning(fmt.Sprintf("redis state: lease renew during the shutdown drain failed: %v", err))
			}
			timer = s.deps.clock.NewTimer(s.leaseTTL / 3)
			timerC = timer.C()
		}
	}
}

// releaseBestEffort deletes the lease when it is still ours at this token. The error is logged and ignored. The
// watcher calls it while Abort runs; the later step-down call is idempotent. Every call also clears the local lease info.
func (s *redisStateSupervisor) releaseBestEffort(keys redisstate.Keys, token int64) {
	defer s.clearLease()
	if err := s.deps.lease.Release(context.Background(), keys, s.owner, token); err != nil {
		s.logger.Warning(fmt.Sprintf("redis state: releasing the lease failed, it expires on its own: %v", err))
	}
}
