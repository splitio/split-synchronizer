package proxy

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/go-toolkit/v5/redis"

	"github.com/splitio/split-synchronizer/v5/splitio/common"
	"github.com/splitio/split-synchronizer/v5/splitio/common/conf"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"

	"github.com/splitio/go-split-commons/v10/dtos"
	commonredis "github.com/splitio/go-split-commons/v10/storage/redis"
)

// stopWaitBound is the hard bound shutdown waits for the Redis writer to stop. It is the drain bound
// plus one worst-case Redis call (dial, read and write timeouts for every attempt, the timeouts are in seconds)
// plus a fixed margin, so a single hung Eval cannot exceed it. The writer client takes no context, so the bound
// has to count the attempts go-redis really makes.
func stopWaitBound(state pconf.RedisState, conn conf.Redis) time.Duration {
	drain := time.Duration(state.StopTimeoutMs) * time.Millisecond
	perCall := time.Duration(conn.DialTimeout+conn.ReadTimeout+conn.WriteTimeout) * time.Second
	return drain + perCall*time.Duration(goRedisAttempts(conn.MaxRetries)) + 5*time.Second
}

// goRedisDefaultRetries is what go-redis uses for MaxRetries 0 (the setting is "unset", not "no retries")
const goRedisDefaultRetries = 3

// goRedisAttempts returns how many times go-redis tries one command for a MaxRetries setting: 0 means the default
// of 3 retries, a negative value disables retries, and any other value n means n retries.
func goRedisAttempts(maxRetries int) int {
	switch {
	case maxRetries == 0:
		return goRedisDefaultRetries + 1
	case maxRetries < 0:
		return 1
	default:
		return maxRetries + 1
	}
}

// stopRedisState stops the Redis writer on shutdown. Stop runs in its own goroutine so that a writer stuck on Redis
// cannot block the process exit. It returns false when Stop did not return within timeout.
func stopRedisState(writer interface{ Stop() }, logger logging.LoggerInterface, timeout time.Duration) bool {
	if writer == nil {
		return true
	}
	logger.Info("stopping redis writer, waiting for the queue to drain")
	done := make(chan struct{})
	go func() {
		writer.Stop()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		logger.Warning(fmt.Sprintf("redis state writer did not stop within %s, continuing shutdown; lease release was not confirmed, so a takeover may have to wait for the lease TTL", timeout))
		return false
	}
}

// Upper bounds for the remaining settings. Chunk size, purge batch and stop timeout use redisstate.Max* so they
// match the limits NewWriter enforces.
const (
	// redisStateMinLeaseTtlMs is 3 x the lease call bound. It is kept independent of redis.connection timeouts.
	redisStateMinLeaseTtlMs = int64(3 * redisstate.LeaseCallBound / time.Millisecond)
	// redisStateMaxLeaseTtlMs keeps the ms to Duration conversion far from int64 overflow.
	redisStateMaxLeaseTtlMs     = 3600000
	redisStateMaxPendingChanges = 10000000
	redisStateMaxWriteAttempts  = 100
	redisStateMaxBackoffMs      = 3600000
	redisStateMaxConnTimeoutSec = 300
	redisStateMaxConnRetries    = 10
	redisStateMaxPoolSize       = 10000
)

// validateRedisStateSettings rejects values the writer can not run with. It runs before any Redis connection
// attempt, so invalid configuration never reaches the network.
func validateRedisStateSettings(cfg *pconf.RedisState) error {
	invalid := func(format string, args ...interface{}) error {
		return common.NewInitError(fmt.Errorf("invalid redis state configuration: "+format, args...), common.ExitInvalidConfiguration)
	}
	switch {
	case cfg.LeaseTtlMs < redisStateMinLeaseTtlMs || cfg.LeaseTtlMs > redisStateMaxLeaseTtlMs:
		return invalid("leaseTtlMs must be %d..%d, got %d", redisStateMinLeaseTtlMs, redisStateMaxLeaseTtlMs, cfg.LeaseTtlMs)
	case cfg.ChunkSize <= 0 || cfg.ChunkSize > redisstate.MaxChunkSize:
		return invalid("chunkSize must be 1..%d, got %d", redisstate.MaxChunkSize, cfg.ChunkSize)
	case cfg.PurgeBatch <= 0 || cfg.PurgeBatch > redisstate.MaxPurgeBatch:
		return invalid("purgeBatch must be 1..%d, got %d", redisstate.MaxPurgeBatch, cfg.PurgeBatch)
	case cfg.StopTimeoutMs <= 0 || cfg.StopTimeoutMs > redisstate.MaxStopTimeoutMs:
		return invalid("stopTimeoutMs must be 1..%d, got %d", redisstate.MaxStopTimeoutMs, cfg.StopTimeoutMs)
	case cfg.MaxPendingChanges <= 0:
		return invalid("maxPendingChanges must be positive, got %d", cfg.MaxPendingChanges)
	case cfg.MaxPendingChanges > redisStateMaxPendingChanges:
		return invalid("maxPendingChanges must be at most %d, got %d", redisStateMaxPendingChanges, cfg.MaxPendingChanges)
	case cfg.WriteMaxAttempts <= 0 || cfg.WriteMaxAttempts > redisStateMaxWriteAttempts:
		return invalid("writeMaxAttempts must be 1..%d, got %d", redisStateMaxWriteAttempts, cfg.WriteMaxAttempts)
	case cfg.WriteBackoffMaxMs <= 0 || cfg.WriteBackoffMaxMs > redisStateMaxBackoffMs:
		// Above this bound the ms to Duration conversion is at risk of overflowing int64 nanoseconds.
		return invalid("writeBackoffMaxMs must be 1..%d, got %d", redisStateMaxBackoffMs, cfg.WriteBackoffMaxMs)
	case cfg.Connection.DialTimeout < 0 || cfg.Connection.DialTimeout > redisStateMaxConnTimeoutSec:
		return invalid("dialTimeout must be 0..%d seconds, got %d", redisStateMaxConnTimeoutSec, cfg.Connection.DialTimeout)
	case cfg.Connection.ReadTimeout < 0 || cfg.Connection.ReadTimeout > redisStateMaxConnTimeoutSec:
		return invalid("readTimeout must be 0..%d seconds, got %d", redisStateMaxConnTimeoutSec, cfg.Connection.ReadTimeout)
	case cfg.Connection.WriteTimeout < 0 || cfg.Connection.WriteTimeout > redisStateMaxConnTimeoutSec:
		return invalid("writeTimeout must be 0..%d seconds, got %d", redisStateMaxConnTimeoutSec, cfg.Connection.WriteTimeout)
	case cfg.Connection.MaxRetries < 0 || cfg.Connection.MaxRetries > redisStateMaxConnRetries:
		return invalid("maxRetries must be 0..%d, got %d", redisStateMaxConnRetries, cfg.Connection.MaxRetries)
	case cfg.Connection.PoolSize <= 0 || cfg.Connection.PoolSize > redisStateMaxPoolSize:
		return invalid("poolSize must be 1..%d, got %d", redisStateMaxPoolSize, cfg.Connection.PoolSize)
	case cfg.Connection.Db < 0:
		return invalid("db must be 0 or greater, got %d", cfg.Connection.Db)
	case cfg.RetentionHours <= 0:
		return invalid("retentionHours must be positive, got %d", cfg.RetentionHours)
	case cfg.RetentionHours > math.MaxInt64/int64(time.Hour):
		// The writer stores retention as a time.Duration (nanoseconds), so this is the bound that prevents overflow.
		return invalid("retentionHours must be at most %d, got %d", math.MaxInt64/int64(time.Hour), cfg.RetentionHours)
	}
	return nil
}

// validateOfflineRedisSettings checks what offline mode needs from the Redis state settings when Redis is enabled.
// A snapshot is optional here because Redis can supply the state.
func validateOfflineRedisSettings(cfg *pconf.Main) error {
	if !cfg.Offline || !cfg.Storage.Redis.Enabled {
		return nil
	}
	if err := validateRedisStateSettings(&cfg.Storage.Redis); err != nil {
		return err
	}
	if cfg.Storage.Redis.Namespace == "" || cfg.Storage.Redis.OfflineFingerprint == "" {
		return common.NewInitError(fmt.Errorf("invalid redis state configuration: offline mode needs <redis-state-namespace | redis-state-offline-fingerprint> when redis state is enabled"), common.ExitInvalidConfiguration)
	}
	if cfg.Initialization.ForceFreshStartup {
		return common.NewInitError(errors.New("force-fresh-startup does not apply in offline mode: offline never writes or wipes the redis state"), common.ExitInvalidConfiguration)
	}
	return nil
}

var newRedisStateClient = commonredis.NewRedisClient

// setupRedisState builds the Redis writer supervisor that mirrors the proxy state. It returns (nil, nil) when the
// feature is disabled. Configuration errors and non-connection client errors are returned synchronously. The supervisor
// competes for the writer lease only after the gate opens (the first cloud sync completed); a proxy that does not hold
// the lease never writes and never resets Redis. A nil gate counts as open.
func setupRedisState(cfg *pconf.Main, logger logging.LoggerInterface, splits *storage.ProxySplitStorageImpl, rbs *storage.ProxyRuleBasedSegmentsStorageImpl, segments *storage.ProxySegmentStorageImpl, gate *sourceGate) (*redisStateSupervisor, error) {
	if !cfg.Storage.Redis.Enabled {
		return nil, nil
	}

	redisCfg := cfg.Storage.Redis
	if err := validateRedisStateSettings(&redisCfg); err != nil {
		return nil, err
	}
	opts, err := common.ParseRedisStateOptions(&redisCfg.Connection)
	if err != nil {
		return nil, common.NewInitError(fmt.Errorf("error parsing redis state config: %w", err), common.ExitInvalidConfiguration)
	}
	// The prefix and the namespace are checked here, before any connection, so a bad value fails startup instead of
	// being retried by the role loop as "not writer".
	if _, err := redisstate.NewKeys(opts.Prefix, cfg.Apikey, redisCfg.Namespace); err != nil {
		return nil, common.NewInitError(fmt.Errorf("error building redis state keys: %w", err), common.ExitInvalidConfiguration)
	}
	lease, err := redisstate.NewLeaseClient(opts)
	if err != nil {
		return nil, common.NewInitError(fmt.Errorf("error building redis state lease client: %w", err), common.ExitInvalidConfiguration)
	}

	s := newRedisStateSupervisor(cfg, logger, splits, rbs, segments, gate, roleDeps{
		clock:     realClock{},
		lease:     lease,
		newClient: func() (*redis.PrefixedRedisClient, error) { return newRedisStateClient(opts, logger) },
		newWriter: productionWriterFactory(logger, lease),
	})

	// The go-toolkit PrefixedRedisClient has no Close, so on a later setup failure this client is not closed; process exit releases it.
	// An unreachable Redis is not fatal: the role loop builds the client again when it first needs it.
	client, err := s.deps.newClient()
	switch {
	case err == nil:
		s.redisClient = client
	case !isRedisUnavailable(err):
		_ = lease.Close()
		return nil, common.NewInitError(fmt.Errorf("error instantiating redis state client: %w", err), common.ExitRedisInitializationFailed)
	default:
		logger.Error(fmt.Sprintf("redis state: Redis is not reachable, the proxy keeps running and retries in the background: %v", err))
		s.setStartupFault()
	}
	go s.run()
	return s, nil
}

// newRedisStateSupervisor builds a supervisor without starting its role loop.
func newRedisStateSupervisor(cfg *pconf.Main, logger logging.LoggerInterface, splits *storage.ProxySplitStorageImpl, rbs *storage.ProxyRuleBasedSegmentsStorageImpl, segments *storage.ProxySegmentStorageImpl, gate *sourceGate, deps roleDeps) *redisStateSupervisor {
	s := &redisStateSupervisor{
		cfg:          cfg,
		logger:       logger,
		splits:       splits,
		rbs:          rbs,
		segments:     segments,
		gate:         gate,
		deps:         deps,
		owner:        newLeaseOwner(),
		leaseTTL:     time.Duration(cfg.Storage.Redis.LeaseTtlMs) * time.Millisecond,
		resetPending: cfg.Initialization.ForceFreshStartup,
		standby:      true, // not a fault before the role loop reports its first state
		role:         redisRoleWaiting,
		stop:         make(chan struct{}),
		done:         make(chan struct{}),
	}
	s.logger.Info(fmt.Sprintf("redis state writer shutdown wait bound %s (drain %d ms, per-call timeouts %d+%d+%d s, retries %d)",
		stopWaitBound(cfg.Storage.Redis, cfg.Storage.Redis.Connection), cfg.Storage.Redis.StopTimeoutMs, cfg.Storage.Redis.Connection.DialTimeout,
		cfg.Storage.Redis.Connection.ReadTimeout, cfg.Storage.Redis.Connection.WriteTimeout, cfg.Storage.Redis.Connection.MaxRetries))
	return s
}

// newLeaseOwner returns an id that is stable for this process and unique across proxies. A failed hostname or random read
// is ignored: the pid and the random bytes keep the id unique, with less margin when the random read fails.
func newLeaseOwner() string {
	host, _ := os.Hostname()
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%s-%d-%s", host, os.Getpid(), hex.EncodeToString(b))
}

// isRedisUnavailable reports whether err means Redis could not be reached, as opposed to a configuration or protocol error.
func isRedisUnavailable(err error) bool {
	var netErr net.Error
	if errors.As(err, &netErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	// Typed errors first. The text below is the fallback for errors that arrive as plain strings (go-redis and the dial
	// helpers format some of them with %s, which drops the syscall error), so both are needed.
	for _, errno := range []syscall.Errno{syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.EHOSTUNREACH, syscall.ENETUNREACH, syscall.ETIMEDOUT} {
		if errors.Is(err, errno) {
			return true
		}
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, redisSentinelsUnreachable) || strings.Contains(text, "connection refused") ||
		strings.Contains(text, "connection reset") || strings.Contains(text, "i/o timeout") || strings.Contains(text, "no route to host")
}

// redisSentinelsUnreachable is the message go-redis (v9.7.3, sentinel.go) returns when no sentinel answers. It is a
// plain error with no exported value, so the message is the only thing to match on.
const redisSentinelsUnreachable = "all sentinels specified in configuration are unreachable"

// redisStateSupervisor owns the writer role for the lifetime of the proxy (D10). The role loop in writerrole.go
// acquires the lease after the gate opens, runs one Writer per term and steps down when the lease is lost.
type redisStateSupervisor struct {
	cfg      *pconf.Main
	logger   logging.LoggerInterface
	splits   *storage.ProxySplitStorageImpl
	rbs      *storage.ProxyRuleBasedSegmentsStorageImpl
	segments *storage.ProxySegmentStorageImpl
	gate     *sourceGate
	deps     roleDeps
	owner    string
	leaseTTL time.Duration

	// Owned by the role loop goroutine (the term's start goroutine writes resetPending, and the loop reads it only
	// after receiving that goroutine's result).
	redisClient  *redis.PrefixedRedisClient
	resetPending bool
	newTerm      bool
	lastRenew    time.Duration // roleClock.Elapsed reading of the last successful renew (monotonic)

	writer atomic.Pointer[writerHolder]

	stop     chan struct{}
	stopOnce sync.Once
	done     chan struct{} // closed when the role loop has returned

	mtx          sync.Mutex
	lastErr      string
	mismatch     bool
	stopped      bool                 // guarded by mtx: this proxy's own writer stopped and no acquire attempt has run since
	standby      bool                 // guarded by mtx: the last non-writer state is expected, not a fault
	startupFault bool                 // guarded by mtx: Redis was unreachable at startup and no acquire attempt has run since
	lease        redisstate.LeaseInfo // guarded by mtx
	role         string               // guarded by mtx
	errorCode    string               // guarded by mtx
	generation   uint64               // guarded by mtx; changes when the active writer term changes
}

// detach removes the writer from the storages so they stop queuing changes for a writer that is gone.
func (s *redisStateSupervisor) detach() {
	s.splits.WithRedisWriter(nil)
	s.rbs.WithRedisWriter(nil)
	s.segments.WithRedisWriter(nil)
}

// Status reports the writer status while this proxy is the writer. Otherwise it reports unhealthy with the last lease
// error, and EnvironmentMismatch when the lease was refused for a foreign fingerprint (D10).
func (s *redisStateSupervisor) Status() redisstate.Status {
	if h := s.writer.Load(); h != nil {
		return h.w.Status()
	}
	s.mtx.Lock()
	defer s.mtx.Unlock()
	return redisstate.Status{LastError: s.lastErr, EnvironmentMismatch: s.mismatch}
}

// Lease returns this proxy's view of its writer lease. Holder is false while it is not the writer.
func (s *redisStateSupervisor) Lease() redisstate.LeaseInfo {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	return s.lease
}

// setLease records a newly acquired term. A renew timestamp stays unknown until a renew actually succeeds.
func (s *redisStateSupervisor) setLease(fence int64, observed time.Time) {
	s.mtx.Lock()
	s.observeOwnerLocked(s.owner, observed)
	s.lease.Holder = true
	s.lease.Fence = fence
	s.lease.Term = fence
	s.lease.LastRenewUnixMs = 0
	s.role = redisRoleStarting
	s.errorCode = ""
	s.mtx.Unlock()
}

// observeOwnerLocked hashes an owner returned by the lease script and records when it was observed.
func (s *redisStateSupervisor) observeOwnerLocked(owner string, observed time.Time) {
	if owner == "" {
		return
	}
	hash := sha256.Sum256([]byte(owner))
	hashText := hex.EncodeToString(hash[:])
	observedMs := observed.UnixMilli()
	s.lease.OwnerHash = &hashText
	s.lease.OwnerObservedAtUnixMs = &observedMs
}

func (s *redisStateSupervisor) observeOwner(owner string, observed time.Time) {
	s.mtx.Lock()
	s.observeOwnerLocked(owner, observed)
	s.mtx.Unlock()
}

func (s *redisStateSupervisor) clearHeldLeaseLocked() {
	s.lease.Holder = false
	s.lease.Fence = 0
	s.lease.Term = 0
	s.lease.LastRenewUnixMs = 0
}

// setLeaseUnlessFenced is setLease for a renew. When the self-fence timer already fenced the term, the lease info
// stays cleared. The check and the write share one critical section with clearLease, so a renew that returns while
// Abort is still blocked cannot bring the lease back.
func (s *redisStateSupervisor) setLeaseUnlessFenced(t *term, renewed time.Time) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if t.fencedNow.Load() {
		return
	}
	s.observeOwnerLocked(s.owner, renewed)
	s.lease.Holder = true
	s.lease.Fence = t.token
	s.lease.Term = t.token
	s.lease.LastRenewUnixMs = renewed.UnixMilli()
}

// clearLease records that this proxy no longer holds the lease while retaining the last owner observation.
func (s *redisStateSupervisor) clearLease() {
	s.mtx.Lock()
	s.clearHeldLeaseLocked()
	s.mtx.Unlock()
}

const (
	redisRoleWaiting    = "waiting"
	redisRoleStandby    = "standby"
	redisRoleStarting   = "starting"
	redisRoleWriter     = "writer"
	redisRoleFault      = "fault"
	redisRoleSelfFenced = "self-fenced"
	redisRoleStopped    = "stopped"

	redisErrUnavailable     = redisstate.ErrorCodeRedisUnavailable
	redisErrAcquire         = redisstate.ErrorCodeLeaseAcquireFailed
	redisErrReadOnly        = redisstate.ErrorCodeRedisReadOnly
	redisErrMismatch        = redisstate.ErrorCodeEnvironmentMismatch
	redisErrWriterStart     = redisstate.ErrorCodeWriterStartFailed
	redisErrWriterUnhealthy = redisstate.ErrorCodeWriterUnhealthy
	redisErrSelfFenced      = redisstate.ErrorCodeLeaseSelfFenced
	redisErrLeaseLost       = redisstate.ErrorCodeLeaseLost
	redisErrRenew           = redisstate.ErrorCodeLeaseRenewFailed
	redisErrWriterStopped   = redisstate.ErrorCodeWriterStopped
	redisErrRoleLoopStopped = redisstate.ErrorCodeRoleLoopStopped
)

// Snapshot returns a coherent role/lease view and writer counters from that same term. It reads everything in one
// critical section: the writer's own lock is only ever taken inside s.mtx, never the other way round, so a term change
// cannot land between the role and the counters.
func (s *redisStateSupervisor) Snapshot() redisstate.StateSnapshot {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	snapshot := redisstate.StateSnapshot{Role: s.role, ErrorCode: s.errorCode, Lease: s.lease}
	holder := s.writer.Load()
	if holder != nil {
		snapshot.Status = holder.w.Status()
	} else {
		snapshot.Status = redisstate.Status{LastError: s.lastErr, EnvironmentMismatch: s.mismatch, MaxmemoryPolicyState: redisstate.MaxmemoryStateNotProbed}
	}
	if snapshot.Role == "" {
		snapshot.Role = redisRoleWaiting
	}
	if snapshot.Status.MaxmemoryPolicyState == "" {
		snapshot.Status.MaxmemoryPolicyState = redisstate.MaxmemoryStateNotProbed
		if holder != nil {
			snapshot.Status.MaxmemoryPolicyState = redisstate.MaxmemoryStateUnknown
		}
	}
	if snapshot.Role == redisRoleWriter {
		switch {
		case snapshot.Status.EnvironmentMismatch:
			snapshot.ErrorCode = redisErrMismatch
		case !snapshot.Status.Healthy:
			snapshot.ErrorCode = redisErrWriterUnhealthy
		default:
			snapshot.ErrorCode = ""
		}
	}
	return snapshot
}

// The only texts /health/dependencies can show for the Redis mirror. That route has no authentication, so it never
// carries the error text (it can name Redis hosts and ports). The detail stays in the logs and in /admin/observability.
const (
	healthReasonWriterFailing = "redis writes are failing"
	healthReasonMismatch      = "redis state belongs to another environment"
	healthReasonNoLease       = "cannot take the writer lease"
	healthReasonUnreachable   = "redis was unreachable at startup"
	healthReasonStopped       = "the redis writer stopped"
)

// DependencyHealth reports whether the Redis state mirror is healthy, for /health/dependencies. The active writer is
// healthy when its Status is. A proxy that is not the writer is healthy when that is expected (waiting for the first
// cloud sync, or another proxy holds the lease) and unhealthy when Redis was unreachable at startup and nothing has
// been tried since, or when it could not take the lease for another reason. The message is one of the fixed reasons.
func (s *redisStateSupervisor) DependencyHealth() (healthy bool, message string) {
	if h := s.writer.Load(); h != nil {
		st := h.w.Status()
		switch {
		case st.Healthy:
			return true, ""
		case st.EnvironmentMismatch:
			return false, healthReasonMismatch
		default:
			return false, healthReasonWriterFailing
		}
	}
	s.mtx.Lock()
	defer s.mtx.Unlock()
	switch {
	case s.startupFault:
		return false, healthReasonUnreachable
	case s.standby:
		return true, ""
	case s.mismatch:
		return false, healthReasonMismatch
	case s.stopped:
		return false, healthReasonStopped
	default:
		return false, healthReasonNoLease
	}
}

// setStartupFault records that Redis could not be reached while the supervisor was being built. Any real result of the
// role loop (a non-writer state other than waiting, or becoming the writer) ends it.
func (s *redisStateSupervisor) setStartupFault() {
	s.mtx.Lock()
	s.startupFault = true
	s.role = redisRoleFault
	s.errorCode = redisErrUnavailable
	s.mtx.Unlock()
}

// Writer returns the active Writer, or nil while this proxy is not the writer.
func (s *redisStateSupervisor) Writer() *redisstate.Writer {
	if h := s.writer.Load(); h != nil {
		w, _ := h.w.(*redisstate.Writer)
		return w
	}
	return nil
}

// RequestResync asks the active Writer for a full resync. A proxy that is not the writer has nothing to resync; the
// Writer of its next term resyncs on Start.
func (s *redisStateSupervisor) RequestResync() {
	if h := s.writer.Load(); h != nil {
		h.w.RequestResync()
	}
}

// Stop ends the role loop: the Writer drains, then the lease is released.
func (s *redisStateSupervisor) Stop() {
	s.stopOnce.Do(func() { close(s.stop) })
	<-s.done
}

// sourceGate keeps the Redis writer from reading a partial local state. On a cold boot the storages fill while the
// first sync runs, and a resync scheduled in that window (the startup one, or one after a queue overflow) would see
// only part of the segments and delete the rest from Redis. While the gate is closed the source reads as empty, and the
// writer treats an empty source as no evidence of removal. It is opened when the sync reports ready.
type sourceGate struct {
	ready  atomic.Bool
	opened chan struct{}
	once   sync.Once
}

func newSourceGate(ready bool) *sourceGate {
	g := &sourceGate{opened: make(chan struct{})}
	if ready {
		g.open()
	}
	return g
}

func (g *sourceGate) open() {
	if g != nil {
		g.ready.Store(true)
		g.once.Do(func() { close(g.opened) })
	}
}

// wait returns a channel that is closed once the gate is open. A nil gate is open.
func (g *sourceGate) wait() <-chan struct{} {
	if g == nil {
		c := make(chan struct{})
		close(c)
		return c
	}
	return g.opened
}

func (g *sourceGate) isOpen() bool { return g == nil || g.ready.Load() }

// wrap returns src behind the gate. A nil gate returns src unchanged.
func (g *sourceGate) wrap(src redisstate.Source) redisstate.Source {
	if g == nil {
		return src
	}
	return &gatedSource{Source: src, gate: g}
}

type gatedSource struct {
	redisstate.Source
	gate *sourceGate
}

func (s *gatedSource) Flags() ([]dtos.SplitDTO, int64, error) {
	if !s.gate.isOpen() {
		return nil, 0, nil
	}
	return s.Source.Flags()
}

func (s *gatedSource) RuleBasedSegments() ([]dtos.RuleBasedSegmentDTO, int64, error) {
	if !s.gate.isOpen() {
		return nil, 0, nil
	}
	return s.Source.RuleBasedSegments()
}

func (s *gatedSource) Segments(visit func(redisstate.SegmentState) error) error {
	if !s.gate.isOpen() {
		return nil
	}
	return s.Source.Segments(visit)
}
