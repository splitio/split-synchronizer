package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/flagsets"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"

	"github.com/splitio/split-synchronizer/v5/splitio/common"
	hcServices "github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/services"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"
	"github.com/splitio/split-synchronizer/v5/splitio/util"
)

// BootSource names the source of the proxy state at boot.
type BootSource string

const (
	// BootSourceRedis restores the proxy state from redis.
	BootSourceRedis BootSource = "redis"
	// BootSourceSnapshotFile restores the proxy state from the snapshot file.
	BootSourceSnapshotFile BootSource = "snapshotFile"
	// BootSourceCold starts with no restored state (no usable redis state and no snapshot file).
	BootSourceCold BootSource = "cold"
)

// BootDecision is the boot outcome. State is non-nil whenever redis was read, including absent, corrupt, foreign and
// empty-valid states, and nil only when no read happened. Only BootSourceRedis is restored.
type BootDecision struct {
	Source  BootSource
	State   *redisstate.BootState
	Reason  string
	Restore BootRestoreStats
}

// BootRestoreStats latches the records accepted by the selected Redis restore sink.
type BootRestoreStats struct {
	Known             bool
	Flags             int
	RuleBasedSegments int
	Segments          int
}

// bootReadClient is the boot read client: reader commands, key prefix and Close.
type bootReadClient interface {
	redisstate.ReadClient
	ConfigGet(ctx context.Context, parameter string) (string, error)
	Prefix() string
	Close() error
}

// bootClientOpener builds the boot read client. It is called only after the redis state settings are validated.
type bootClientOpener func(cfg *pconf.Main) (bootReadClient, error)

// newBootReadClient is the injection seam for the boot read client; tests replace it with a fake opener.
var newBootReadClient bootClientOpener = openRedisBootReadClient

// openRedisBootReadClient builds the read client from the redis state config. It opens no connection.
func openRedisBootReadClient(cfg *pconf.Main) (bootReadClient, error) {
	opts, err := common.ParseRedisStateOptions(&cfg.Storage.Redis.Connection)
	if err != nil {
		return nil, common.NewInitError(fmt.Errorf("error parsing redis state config: %w", err), common.ExitInvalidConfiguration)
	}
	client, err := redisstate.NewReadClient(opts)
	if err != nil {
		return nil, common.NewInitError(fmt.Errorf("error building redis state read client: %w", err), common.ExitInvalidConfiguration)
	}
	return client, nil
}

// redisBootFingerprint is the fingerprint a boot read expects. Offline there is no API key to derive it from, so it is
// the configured offline fingerprint (validated by validateOfflineRedisSettings).
func redisBootFingerprint(cfg *pconf.Main) string {
	if cfg.Offline {
		return cfg.Storage.Redis.OfflineFingerprint
	}
	return util.ConfigFingerprint(cfg.Apikey, cfg.FlagSpecVersion, cfg.FlagSetsFilter)
}

// bootMetaTimeout is the one total deadline of the meta-only read that decides between the snapshot file and redis.
// It is a variable so tests can shorten it.
var bootMetaTimeout = 10 * time.Second

// bootOption changes how resolveRedisBootInto decides. Without options the redis state is read in full and wins when valid.
type bootOption func(*bootOptions)

type bootOptions struct {
	// snapshotCN returns the highest flag change number of the usable snapshot file. It is called lazily, only after a
	// valid redis meta. An error that is a *common.InitError aborts the boot; any other error means the snapshot file
	// cannot be opened, so redis is tried whatever its cursor is.
	snapshotCN func() (int64, error)
}

// withSnapshotCN makes the boot compare the redis flags.till with the snapshot change number and pick the newer source.
func withSnapshotCN(f func() (int64, error)) bootOption {
	return func(o *bootOptions) { o.snapshotCN = f }
}

func configPolicyFailureCategory(policyErr error) string {
	if policyErr == nil {
		return "empty-response"
	}
	text := strings.ToLower(policyErr.Error())
	switch {
	case errors.Is(policyErr, context.DeadlineExceeded):
		return "timeout"
	case strings.Contains(text, "noperm"), strings.Contains(text, "permission denied"):
		return "permission-denied"
	case strings.Contains(text, "unknown command"):
		return "command-unavailable"
	case isRedisUnavailable(policyErr):
		return "unavailable"
	default:
		return "error"
	}
}

// resolveRedisBootInto reads redis state and picks the boot source. It runs after the snapshot file check: a usable
// snapshot file is compared with the redis meta first (see withSnapshotCN) and redis is read in full only when newer; otherwise a valid state is served. Absent, corrupt, foreign or entity-less states are never served and fall back to
// the snapshot file or cold start. Unreachable redis is not fatal at boot: with redis enabled the cloud is always an
// alternative here (offline mode treats any non-redis decision as unusable, see bootOfflineRedis), so the proxy falls back to the snapshot file
// or cold start and the redis writer keeps retrying. "Redis required" now applies to the writer only. The sink may hold
// partial data after an unreachable read; the caller discards it because the source is not BootSourceRedis. Disabled redis or force-fresh-startup skips the read.
// With a sink, flags, rule-based segments and each segment are restored while the read runs and BootState.Segments
// stays empty. The sink may hold partial data when the decision is not BootSourceRedis or an error is returned, so the
// caller must discard what it wrote. A nil sink keeps every segment payload in BootState.Segments.
//
// Operations notes: The boot read keeps flags and rule-based segments in memory, plus up to parallelism+1 segment
// payloads. Set GOMEMLIMIT to about 0.85 x the container memory limit, so the Go GC works harder before the kernel
// OOM-kills the process. Use maxmemory-policy noeviction (recommended). A volatile-* policy is tolerated because only
// the lease carries a TTL, but lease eviction can force a full resync. A confirmed allkeys-* policy is refused.
// If CONFIG GET is blocked or returns no policy, boot uses Redis with one warning and cannot detect an evicting policy.
// Use AOF with appendfsync always, or restart the proxy after any Redis restart or failover: the writer
// cursors can be ahead of data after a Redis flush or failover (known gap, docs only). Only a single Redis primary is
// supported (no replica reads, no cluster); cluster is rejected at boot. Run one writer proxy per Redis namespace.
// Shutdown: the process manager grace period must exceed the redis-state stop timeout (redis-state-stop-timeout-ms)
// plus the other shutdown stops. A crash can leave temporary splitio_*.db files in the temp directory (the in-memory
// boot database); they are safe to delete.
func resolveRedisBootInto(cfg *pconf.Main, logger logging.LoggerInterface, open bootClientOpener, sink redisstate.RestoreSink, options ...bootOption) (BootDecision, error) {
	var opts bootOptions
	for _, o := range options {
		o(&opts)
	}
	if !cfg.Storage.Redis.Enabled {
		return fallbackBootDecision(cfg, nil, "redis state is disabled"), nil
	}
	if cfg.Initialization.ForceFreshStartup {
		logger.Info("force-fresh-startup is set, redis state is not read")
		return fallbackBootDecision(cfg, nil, "force-fresh-startup"), nil
	}
	if err := validateRedisStateSettings(&cfg.Storage.Redis); err != nil {
		return BootDecision{}, err
	}

	client, err := open(cfg)
	if err != nil {
		return BootDecision{}, err
	}
	// Release the read-only client when the decision is made, not at shutdown. A close error does not change the decision.
	defer func() { _ = client.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), bootMetaTimeout)
	policy, policyErr := client.ConfigGet(ctx, "maxmemory-policy")
	cancel()
	if policyErr == nil && strings.HasPrefix(policy, "allkeys-") {
		logger.Warning(fmt.Sprintf("redis state is not read at boot because maxmemory-policy %s can evict state keys; use noeviction or a volatile-* policy to boot from redis state", policy))
		return fallbackBootDecision(cfg, nil, reasonEvictionPolicy), nil
	}
	if policyErr != nil || policy == "" {
		logger.Warning(fmt.Sprintf("redis maxmemory-policy check inconclusive: policy unknown; attempting to read redis state without eviction-policy confirmation; category=%s", configPolicyFailureCategory(policyErr)))
	}

	keys, err := redisstate.NewKeys(client.Prefix(), cfg.Apikey, cfg.Storage.Redis.Namespace)
	if err != nil {
		return BootDecision{}, common.NewInitError(fmt.Errorf("error building redis state keys: %w", err), common.ExitInvalidConfiguration)
	}
	reader, err := redisstate.NewReader(client, keys, redisBootFingerprint(cfg))
	if err != nil {
		return BootDecision{}, common.NewInitError(fmt.Errorf("error creating redis state reader: %w", err), common.ExitInvalidConfiguration)
	}

	// With a usable snapshot file only the meta is read first, under one total deadline, and the snapshot wins unless
	// redis is valid and strictly newer.
	var snapCN int64
	snapCNKnown := false
	if opts.snapshotCN != nil {
		ctx, cancel := context.WithTimeout(context.Background(), bootMetaTimeout)
		meta, merr := reader.ReadMeta(ctx)
		cancel()
		if merr != nil {
			if errors.Is(merr, redisstate.ErrMetaTimeout) {
				logger.Warning(fmt.Sprintf("redis meta not read within %s, using the snapshot file", bootMetaTimeout))
			} else {
				logger.Warning(fmt.Sprintf("redis state could not be read at boot (%v), using the snapshot file; the redis writer keeps retrying in the background", merr))
			}
			state := redisstate.BootState{Status: redisstate.BootUnreachable, FlagCursor: -1, RuleBasedSegmentCursor: -1}
			return fallbackBootDecision(cfg, &state, "redis unreachable at boot"), nil
		}
		if meta.Status != redisstate.BootValid {
			state := redisstate.BootState{Status: meta.Status, Reason: meta.Reason, FlagCursor: meta.FlagCursor, RuleBasedSegmentCursor: -1}
			if meta.Status == redisstate.BootAbsent {
				logger.Info(fmt.Sprintf("no redis state found (%s), using the snapshot file", meta.Reason))
				return fallbackBootDecision(cfg, &state, "absent redis state"), nil
			}
			return decideFromState(cfg, logger, state)
		}
		cn, cerr := opts.snapshotCN()
		var initErr *common.InitializationError
		if errors.As(cerr, &initErr) {
			return BootDecision{}, cerr
		}
		if cerr == nil {
			snapCN, snapCNKnown = cn, true
			if meta.FlagCursor <= cn {
				state := redisstate.BootState{Status: meta.Status, Reason: meta.Reason, FlagCursor: meta.FlagCursor, RuleBasedSegmentCursor: -1}
				logger.Info(fmt.Sprintf("redis flags.till %d is not newer than snapshot change number %d, using the snapshot file", meta.FlagCursor, cn))
				return fallbackBootDecision(cfg, &state, reasonRedisNotNewer), nil
			}
		}
	}

	// No overall deadline; the reader bounds each call and its read budget.
	logger.Info("reading the proxy state from redis")
	var state redisstate.BootState
	var recorded *recordingSink
	if sink != nil {
		recorded = &recordingSink{next: sink}
		state, err = reader.ReadInto(context.Background(), recorded)
	} else {
		state, err = reader.Read(context.Background(), func(redisstate.SegmentState) error { return nil })
	}
	if err != nil && recorded != nil && recorded.err != nil {
		// A failed restore into the boot storages is a local failure, not a redis reachability one: it stays fatal.
		return BootDecision{}, common.NewInitError(fmt.Errorf("error restoring redis state at boot: %w", recorded.err), common.ExitRedisInitializationFailed)
	}
	if err != nil {
		// The reader sets a status before it returns an error. BootAbsent is the zero value, so it means nothing was set.
		if state.Status == redisstate.BootAbsent {
			state = redisstate.BootState{Status: redisstate.BootUnreachable, FlagCursor: -1, RuleBasedSegmentCursor: -1}
		}
		if cfg.Offline {
			logger.Error(fmt.Sprintf("redis state could not be read at boot (%v), there is no redis writer in offline mode", err))
		} else {
			logger.Error(fmt.Sprintf("redis state could not be read at boot (%v), starting from the snapshot file or the cloud; the redis writer keeps retrying in the background", err))
		}
		return fallbackBootDecision(cfg, &state, "redis unreachable at boot"), nil
	}
	if snapCNKnown && state.Status == redisstate.BootValid && state.FlagCursor <= snapCN {
		// The full read reads the meta again and found it no longer newer: the snapshot file wins.
		logger.Info(fmt.Sprintf("redis flags.till %d is not newer than snapshot change number %d, using the snapshot file", state.FlagCursor, snapCN))
		return fallbackBootDecision(cfg, nil, reasonRedisNotNewer), nil
	}
	decision, err := decideFromState(cfg, logger, state)
	if err == nil && decision.Source == BootSourceRedis {
		decision.Restore.Known = true
		if recorded != nil {
			decision.Restore.Flags = recorded.flags
			decision.Restore.RuleBasedSegments = recorded.ruleBasedSegments
			decision.Restore.Segments = recorded.segments
		} else {
			decision.Restore.Flags = activeFlags(state.Flags)
			decision.Restore.RuleBasedSegments = activeRuleBasedSegments(state.RuleBasedSegments)
			decision.Restore.Segments = state.SegmentCount
		}
	}
	if err == nil && snapCNKnown && decision.Source == BootSourceRedis {
		decision.Reason = fmt.Sprintf("redis flags.till %d is newer than snapshot change number %d", state.FlagCursor, snapCN)
	}
	return decision, err
}

// reasonRedisNotNewer is the boot reason when a valid redis state is not newer than the usable snapshot file.
const reasonRedisNotNewer = "redis state is not newer than the snapshot file"

// reasonEvictionPolicy is the boot reason when maxmemory-policy can evict state keys. The decision warns about it once, so
// the boot summary stays Info for it.
const reasonEvictionPolicy = "redis maxmemory-policy can evict state keys"

// recordingSink forwards to the restore sink and keeps the first error it returned, so a failed restore can be told
// apart from a failed read.
type recordingSink struct {
	next              redisstate.RestoreSink
	err               error
	flags             int
	ruleBasedSegments int
	segments          int
}

func (r *recordingSink) Entities(flags []dtos.SplitDTO, ruleBasedSegments []dtos.RuleBasedSegmentDTO) error {
	err := r.next.Entities(flags, ruleBasedSegments)
	r.note(err)
	if err == nil {
		r.flags += activeFlags(flags)
		r.ruleBasedSegments += activeRuleBasedSegments(ruleBasedSegments)
	}
	return err
}

func activeFlags(flags []dtos.SplitDTO) int {
	count := 0
	for _, flag := range flags {
		if flag.Status == "ACTIVE" {
			count++
		}
	}
	return count
}

func activeRuleBasedSegments(segments []dtos.RuleBasedSegmentDTO) int {
	count := 0
	for _, segment := range segments {
		if segment.Status == "ACTIVE" {
			count++
		}
	}
	return count
}

func (r *recordingSink) Segment(s redisstate.SegmentState) error {
	err := r.next.Segment(s)
	r.note(err)
	if err == nil {
		r.segments++
	}
	return err
}

func (r *recordingSink) note(err error) {
	if err != nil && r.err == nil {
		r.err = err
	}
}

// decideFromState maps a redis boot state already read by resolveRedisBootInto to a boot decision. It logs why a state
// is not served and falls back through fallbackBootDecision. It does not touch redis.
func decideFromState(cfg *pconf.Main, logger logging.LoggerInterface, state redisstate.BootState) (BootDecision, error) {
	namespace := cfg.Storage.Redis.Namespace
	if namespace == "" {
		namespace = "(default, derived from the api key)"
	}

	switch state.Status {
	case redisstate.BootValid:
		if len(state.Flags) == 0 && len(state.RuleBasedSegments) == 0 && state.SegmentCount == 0 {
			logger.Warning(fmt.Sprintf("redis state holds no flags, rule-based segments or segments (%s), treated as absent, nothing restored from redis", state.Reason))
			return fallbackBootDecision(cfg, &state, "redis state holds no entities"), nil
		}
		if len(state.SkippedSegments) > 0 {
			fate := "will be refetched from the cloud"
			if cfg.Offline {
				fate = "are not fetched, offline mode runs no sync"
			}
			logger.Warning(fmt.Sprintf("%d segments were not restored from redis and %s: %s",
				len(state.SkippedSegments), fate, skippedSummary(state)))
		}
		logger.Info(fmt.Sprintf("starting from redis state (%d segments, %d flags, %d rule-based segments)",
			state.SegmentCount, len(state.Flags), len(state.RuleBasedSegments)))
		return BootDecision{Source: BootSourceRedis, State: &state, Reason: "valid redis state"}, nil
	case redisstate.BootForeign:
		if state.Reason == redisstate.ReasonUnsupportedSchema {
			logger.Warning(fmt.Sprintf("redis state in namespace %s has %s, nothing restored from redis; use a different redis-state-namespace or delete the keys of that namespace", namespace, redisstate.ReasonUnsupportedSchema))
			return fallbackBootDecision(cfg, &state, state.Reason), nil
		}
		if state.Reason == redisstate.ReasonForeignUnsupportedSchema {
			logger.Warning(fmt.Sprintf("redis state in namespace %s belongs to another environment or configuration and has %s, nothing restored from redis; choose one: (1) set a different redis-state-namespace, or (2) delete the keys of that namespace",
				namespace, redisstate.ReasonUnsupportedSchema))
			return fallbackBootDecision(cfg, &state, "foreign redis state"), nil
		}
		logger.Warning(fmt.Sprintf("redis state in namespace %s belongs to another environment or configuration (%s), nothing restored from redis. Choose one: (1) set a different redis-state-namespace, (2) delete the keys of that namespace, or (3) set force-fresh-startup, which replaces the foreign state",
			namespace, state.Reason))
		return fallbackBootDecision(cfg, &state, "foreign redis state"), nil
	case redisstate.BootCorrupt:
		if state.BudgetExhausted {
			logger.Error(fmt.Sprintf("restore time limit reached (%s): reading all state from redis (feature flags, rule-based segments and segments) did not finish within the time allowed for the whole restore, so nothing was restored from redis. Starting from the snapshot file or empty, data may be stale until the first sync completes", state.Reason))
			return fallbackBootDecision(cfg, &state, "redis restore time limit reached"), nil
		}
		logger.Warning(fmt.Sprintf("redis state is corrupt (%s), nothing restored from redis", state.Reason))
		return fallbackBootDecision(cfg, &state, "corrupt redis state"), nil
	case redisstate.BootAbsent:
		logger.Warning(fmt.Sprintf("no redis state found (%s), nothing restored from redis", state.Reason))
		return fallbackBootDecision(cfg, &state, "absent redis state"), nil
	default:
		logger.Warning(fmt.Sprintf("unexpected redis state status %s, nothing restored from redis", state.Status))
		return fallbackBootDecision(cfg, &state, "unexpected redis state status"), nil
	}
}

// fallbackBootDecision is used when redis is not usable: the snapshot file if configured, else cold start.
// The snapshot block still validates the file.
func fallbackBootDecision(cfg *pconf.Main, state *redisstate.BootState, reason string) BootDecision {
	if cfg.Initialization.Snapshot != "" {
		return BootDecision{Source: BootSourceSnapshotFile, State: state, Reason: reason}
	}
	return BootDecision{Source: BootSourceCold, State: state, Reason: reason}
}

// applyCommittedCursors is the injection seam for the cursor step, so its failure can be injected.
var applyCommittedCursors = storage.ApplyCommittedCursors

// applyRedisCursors sets the committed cursors of a redis boot decision after the sink restored the entities. Any other
// source is a no-op. It must run before setupRedisState so the Redis writer starts after the restore.
func applyRedisCursors(boot BootDecision, splits *storage.ProxySplitStorageImpl, rbs *storage.ProxyRuleBasedSegmentsStorageImpl, segs *storage.ProxySegmentStorageImpl) error {
	if boot.Source != BootSourceRedis || boot.State == nil {
		return nil
	}
	if err := applyCommittedCursors(*boot.State, splits, rbs, segs); err != nil {
		return common.NewInitError(fmt.Errorf("error applying redis state cursors: %w", err), common.ExitRedisInitializationFailed)
	}
	return nil
}

// liftSettledRestoreCaps lifts the till caps of the groups with no item above their committed cursor. Offline calls it
// after applyRedisCursors, because no first sync will lift the caps. A group with such an item keeps its cap.
func liftSettledRestoreCaps(boot BootDecision, splits *storage.ProxySplitStorageImpl, rbs *storage.ProxyRuleBasedSegmentsStorageImpl, segs *storage.ProxySegmentStorageImpl) error {
	if boot.Source != BootSourceRedis || boot.State == nil {
		return nil
	}
	if err := storage.ReleaseSettledCaps(*boot.State, splits, rbs, segs); err != nil {
		return common.NewInitError(fmt.Errorf("error releasing settled redis state caps: %w", err), common.ExitRedisInitializationFailed)
	}
	return nil
}

// liftRestoreTillCaps lifts the till caps ApplyCommittedCursors set. Call it once the first sync has succeeded: the
// sync has then redelivered everything above the committed cursors, so the real till can be served.
func liftRestoreTillCaps(splits *storage.ProxySplitStorageImpl, rbs *storage.ProxyRuleBasedSegmentsStorageImpl, segs *storage.ProxySegmentStorageImpl) {
	splits.LiftServedTillCap()
	rbs.LiftServedTillCap()
	segs.LiftServedTillCaps()
}

// warnWarmRestoreLargeSegments tells the operator which large segments a redis warm restore references. Large-segment keys
// are not stored in redis, so flags that use them return the default treatment until the large-segment sync fetches them.
// Names that only rule-based segments reference get their own line, because the large-segment sync follows feature flags.
// It does nothing for a boot that did not restore from redis.
func warnWarmRestoreLargeSegments(logger logging.LoggerInterface, boot BootDecision, splits *storage.ProxySplitStorageImpl, rbs *storage.ProxyRuleBasedSegmentsStorageImpl) {
	if boot.Source != BootSourceRedis {
		return
	}
	flagNames := splits.LargeSegmentNames()
	warnLargeSegments(logger, "warm restore: the redis state", flagNames, "Flags that use them return the default treatment until the large-segment sync fetches them.")
	warnLargeSegments(logger, "warm restore: a rule-based segment in the redis state", largeSegmentsReferencedOnlyByRBS(flagNames, rbs), "The large-segment sync only fetches names that feature flags reference.")
}

func largeSegmentsReferencedOnlyByRBS(flagNames *set.ThreadUnsafeSet, rbs *storage.ProxyRuleBasedSegmentsStorageImpl) *set.ThreadUnsafeSet {
	rbsOnly := set.NewSet()
	for _, name := range rbs.LargeSegments().List() {
		if !flagNames.Has(name) {
			rbsOnly.Add(name)
		}
	}
	return rbsOnly
}

// maxLoggedSkipped caps how many skipped segments are named in one log line.
const maxLoggedSkipped = 20

// skippedSummary lists the skipped segments with their reasons, capped at maxLoggedSkipped.
func skippedSummary(state redisstate.BootState) string {
	parts := make([]string, 0, maxLoggedSkipped+1)
	for i, name := range state.SkippedSegments {
		if i == maxLoggedSkipped {
			parts = append(parts, fmt.Sprintf("and %d more", len(state.SkippedSegments)-maxLoggedSkipped))
			break
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", name, state.SkipReasons[name]))
	}
	return strings.Join(parts, "; ")
}

// BootSummary is the one-line view of a boot decision, for the boot log line and the boot admin health.
type BootSummary struct {
	Source          BootSource
	Reason          string
	SkippedSegments int
}

// Summary returns the summary of the decision. SkippedSegments is 0 when there is no state.
func (d BootDecision) Summary() BootSummary {
	s := BootSummary{Source: d.Source, Reason: d.Reason}
	if d.State != nil {
		s.SkippedSegments = len(d.State.SkippedSegments)
	}
	return s
}

// logBootSummary logs the boot decision once. It is a warning when redis is enabled but the proxy did not boot from it,
// unless the redis state was turned off or skipped on purpose, or a valid snapshot file was used instead of it.
func logBootSummary(logger logging.LoggerInterface, cfg *pconf.Main, s BootSummary) {
	msg := fmt.Sprintf("redis boot summary: source=%s reason=%q skippedSegments=%d", s.Source, s.Reason, s.SkippedSegments)
	// A snapshot file that was configured but restored nothing is reported as cold (see start); the redis state problem
	// was already warned about once by the decision, so the summary stays Info for it too.
	snapshotFallback := s.Source == BootSourceSnapshotFile || (s.Source == BootSourceCold && cfg.Initialization.Snapshot != "")
	intentional := s.Reason == "force-fresh-startup" || s.Reason == "redis state is disabled" || s.Reason == "valid snapshot file" || s.Reason == reasonRedisNotNewer ||
		s.Reason == reasonEvictionPolicy || s.Reason == redisstate.ReasonUnsupportedSchema ||
		(snapshotFallback && (s.Reason == "absent redis state" || s.Reason == "redis unreachable at boot" ||
			s.Reason == "corrupt redis state" || s.Reason == "foreign redis state"))
	if s.Source != BootSourceRedis && cfg.Storage.Redis.Enabled && !intentional {
		logger.Warning(msg)
		return
	}
	logger.Info(msg)
}

// Boot phases reported under "redis.bootPhase" on the boot admin health routes.
const (
	bootPhaseReading     = "reading"
	bootPhaseInitialSync = "initial-sync"
)

// bootAdminShutdownTimeout bounds how long stop waits for in-flight health requests before forcing the close.
const bootAdminShutdownTimeout = 5 * time.Second

// bootAdminUnavailable is the 503 body for every non-health route while the proxy starts.
const bootAdminUnavailable = "proxy is starting"

// bootAdmin owns the permanent proxy admin socket. It serves temporary health DTOs and unauthenticated deployment
// probes during restore, then atomically swaps to the normal admin handler. Both phases share TLS and the read-header
// bound; stop is used only for startup failure or final process cleanup.
type bootAdmin struct {
	server       *http.Server  // one server and one bound socket for boot and normal serving
	once         sync.Once     // makes stop idempotent
	done         chan struct{} // closed when the serve goroutine exits
	logger       logging.LoggerInterface
	phase        atomic.Value // current boot phase string, written by setPhase and read by the health handler
	summary      atomic.Value // BootSummary of the boot decision, written by setSummary and read by the health handler
	handler      atomic.Value // bootHandler, swapped atomically to the normal admin handler
	health       *proxyHealth
	redisEnabled bool
}

// bootHandler is the one concrete type stored in bootAdmin.handler. atomic.Value panics when two Store calls use
// different concrete types, and the boot mux and the promoted admin handler are different types.
type bootHandler struct{ http.Handler }

// promote swaps in the normal admin handler on the existing socket, without a close/rebind window.
func (b *bootAdmin) promote(handler http.Handler) {
	if b != nil {
		b.handler.Store(bootHandler{Handler: handler})
	}
}

// setSummary records the boot decision summary served under "redis" on the boot health routes. It is safe on a nil receiver.
func (b *bootAdmin) setSummary(s BootSummary) {
	if b != nil {
		b.summary.Store(s)
	}
}

// setPhase records the boot phase served under "redis.bootPhase". It is safe on a nil receiver.
func (b *bootAdmin) setPhase(phase string) {
	if b != nil {
		b.phase.Store(phase)
	}
}

// writeBootHealth writes one health body. A failed write means the client has gone, so it is logged and not retried.
func writeBootHealth(logger logging.LoggerInterface, w http.ResponseWriter, body interface{}) {
	if err := json.NewEncoder(w).Encode(body); err != nil {
		logger.Warning(fmt.Sprintf("boot admin health response was not written: %v", err))
	}
}

// startBootAdmin binds the admin address synchronously after cheap startup validation.
func startBootAdmin(cfg *pconf.Main, logger logging.LoggerInterface) (*bootAdmin, error) {
	tlsConfig, err := util.TLSConfigForServer(&cfg.Admin.TLS)
	if err != nil {
		return nil, common.NewInitError(fmt.Errorf("error setting up admin TLS config: %w", err), common.ExitTLSError)
	}
	addr := fmt.Sprintf("%s:%d", cfg.Admin.Host, cfg.Admin.Port)
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, common.NewInitError(fmt.Errorf("error starting admin server: %w", err), common.ExitAdminError)
	}

	b := &bootAdmin{logger: logger, done: make(chan struct{}), health: &proxyHealth{}, redisEnabled: cfg.Storage.Redis.Enabled && !cfg.Offline}
	b.phase.Store(bootPhaseReading)
	appHealth := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		// Legacy contract: boot stays 200 so orchestrators using this route for liveness do not restart a slow boot.
		// /health/readiness is the boot gate.
		body := map[string]interface{}{
			"healthy":      false,
			"healthySince": nil,
			"items":        []interface{}{},
		}
		if b.redisEnabled {
			redis := map[string]interface{}{"enabled": true, "bootPhase": b.phase.Load()}
			if s, ok := b.summary.Load().(BootSummary); ok {
				redis["source"] = string(s.Source)
				redis["reason"] = s.Reason
				redis["skippedSegments"] = s.SkippedSegments
			}
			body["redis"] = redis
		}
		writeBootHealth(logger, w, body)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health/liveness", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		writeBootHealth(logger, w, map[string]bool{"live": true})
	})
	mux.HandleFunc("GET /health/readiness", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		writeBootHealth(logger, w, map[string]bool{"ready": false})
	})
	mux.HandleFunc("GET /health/application", appHealth)
	mux.HandleFunc("GET /health/dependencies", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		writeBootHealth(logger, w, hcServices.HealthDto{Status: "degraded", Items: []hcServices.ItemDto{}})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, bootAdminUnavailable, http.StatusServiceUnavailable)
	})
	b.handler.Store(bootHandler{Handler: mux})

	b.server = &http.Server{TLSConfig: tlsConfig, ReadHeaderTimeout: 10 * time.Second}
	b.server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.handler.Load().(bootHandler).ServeHTTP(w, r)
	})
	go func() {
		defer close(b.done)
		var serveErr error
		if tlsConfig != nil {
			serveErr = b.server.ServeTLS(listener, "", "")
		} else {
			serveErr = b.server.Serve(listener)
		}
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			logger.Error(fmt.Sprintf("boot admin server stopped: %v", serveErr))
			// Serve closes the listener on return; this covers an error before it took ownership. Nothing to do on failure.
			_ = listener.Close()
		}
	}()
	logger.Info(fmt.Sprintf("admin health endpoints are available on %s while the proxy starts", addr))
	return b, nil
}

// stop releases the admin address. It is safe to call more than once and on a nil receiver.
func (b *bootAdmin) stop() {
	if b == nil {
		return
	}
	b.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), bootAdminShutdownTimeout)
		defer cancel()
		if err := b.server.Shutdown(ctx); err != nil {
			// Shutdown already failed and is reported below; Close only force-drops the remaining connections
			_ = b.server.Close()
			b.logger.Warning(fmt.Sprintf("boot admin server did not shut down cleanly: %v", err))
		}
		<-b.done
	})
}

// newProxyStorages builds the three proxy storages over one db.
func newProxyStorages(db persistent.DBWrapper, logger logging.LoggerInterface, cfg *pconf.Main, preloadFromDisk bool) (
	*storage.ProxySplitStorageImpl, *storage.ProxyRuleBasedSegmentsStorageImpl, *storage.ProxySegmentStorageImpl,
) {
	return storage.NewProxySplitStorage(db, logger, flagsets.NewFlagSetFilter(cfg.FlagSetsFilter), preloadFromDisk),
		storage.NewProxyRuleBasedSegmentsStorage(db, logger, preloadFromDisk),
		storage.NewProxySegmentStorage(db, logger, preloadFromDisk)
}
