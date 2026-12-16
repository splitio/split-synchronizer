package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/engine/grammar/constants"
	"github.com/splitio/go-split-commons/v10/flagsets"
	"github.com/splitio/go-toolkit/v5/logging"

	"github.com/splitio/split-synchronizer/v5/splitio/common"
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
	Source BootSource
	State  *redisstate.BootState
	Reason string
}

// bootReadClient is the boot read client: reader commands, key prefix and Close.
type bootReadClient interface {
	redisstate.ReadClient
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

// bootPolicyTimeout bounds the optional CONFIG GET probe. Unknown policy never blocks boot longer than this.
var bootPolicyTimeout = 2 * time.Second

type bootPolicyClient interface {
	ConfigGet(ctx context.Context, parameter string) (map[string]string, error)
}

// bootOption changes how resolveRedisBootInto decides. Without options the redis state is read in full and wins when valid.
type bootOption func(*bootOptions)

type bootOptions struct {
	// snapshotCN is the legacy flag-only comparison seam retained for existing callers.
	snapshotCN func() (int64, error)
	// snapshotSummary returns the fully checked snapshot summary. Production uses this full-result comparison.
	snapshotSummary func() (sourceSummary, error)
}

// withSnapshotCN makes the boot compare the redis flags.till with the snapshot change number and pick the newer source.
func withSnapshotCN(f func() (int64, error)) bootOption {
	return func(o *bootOptions) { o.snapshotCN = f }
}

func withSnapshotSummary(f func() (sourceSummary, error)) bootOption {
	return func(o *bootOptions) { o.snapshotSummary = f }
}

// sourceSummary contains only committed/effective cursors. referencedSegments is the union driver: unreferenced
// rows never affect source ranking. complete is false when any required segment is absent, pending or unreadable.
type sourceSummary struct {
	flagCursor         int64
	rbsCursor          int64
	segmentCursors     map[string]int64
	referencedSegments map[string]bool
	initialized        bool
	complete           bool
	capped             bool
	unsafeHistory      bool
	firstDifference    string
}

func redisSourceSummary(state redisstate.BootState) sourceSummary {
	s := sourceSummary{
		flagCursor:         state.FlagCursor,
		rbsCursor:          state.RuleBasedSegmentCursor,
		segmentCursors:     map[string]int64{},
		referencedSegments: referencedSegments(state.Flags, state.RuleBasedSegments),
		initialized:        state.Status == redisstate.BootValid && (state.FlagCursor >= 0 || state.RuleBasedSegmentCursor >= 0 || state.SegmentCount > 0),
		complete:           state.Status == redisstate.BootValid && len(state.SkippedSegments) == 0,
	}
	for name, cn := range state.SegmentCursors {
		s.segmentCursors[name] = cn
	}
	for name := range s.referencedSegments {
		if cn, ok := s.segmentCursors[name]; !ok || cn < 0 {
			s.complete = false
		}
	}
	return s
}

// compareCompleteSources returns true only for a strictly newer eligible Redis result. Any segment loss vetoes Redis,
// including when its scalar cursors are higher. Exact ties keep the snapshot.
func compareCompleteSources(redis, snapshot sourceSummary) (bool, string) {
	names := map[string]bool{}
	for name := range redis.referencedSegments {
		names[name] = true
	}
	for name := range snapshot.referencedSegments {
		names[name] = true
	}
	ordered := make([]string, 0, len(names))
	for name := range names {
		ordered = append(ordered, name)
	}
	slices.Sort(ordered)

	redisNewerSegment := false
	firstDifference := ""
	for _, name := range ordered {
		rcn, rok := redis.segmentCursors[name]
		if !rok {
			rcn = -1
		}
		scn, sok := snapshot.segmentCursors[name]
		if !sok {
			scn = -1
		}
		if rcn == scn {
			continue
		}
		if firstDifference == "" {
			firstDifference = fmt.Sprintf("segment %s redis=%d snapshot=%d", name, rcn, scn)
		}
		if rcn < scn {
			return false, firstDifference + "; redis segment veto"
		}
		redisNewerSegment = true
	}
	if redis.flagCursor != snapshot.flagCursor {
		return redis.flagCursor > snapshot.flagCursor, fmt.Sprintf("flag cursors redis=%d snapshot=%d", redis.flagCursor, snapshot.flagCursor)
	}
	if redis.rbsCursor != snapshot.rbsCursor {
		return redis.rbsCursor > snapshot.rbsCursor, fmt.Sprintf("rule-based segment cursors redis=%d snapshot=%d", redis.rbsCursor, snapshot.rbsCursor)
	}
	if redisNewerSegment {
		return true, firstDifference
	}
	return false, "committed cursors are equal"
}

func referencedSegments(flags []dtos.SplitDTO, rbs []dtos.RuleBasedSegmentDTO) map[string]bool {
	out := map[string]bool{}
	addMatchers := func(matchers []dtos.MatcherDTO) {
		for _, matcher := range matchers {
			if matcher.MatcherType == constants.MatcherTypeInRuleBasedSegment {
				continue
			}
			if matcher.UserDefinedSegment != nil {
				out[matcher.UserDefinedSegment.SegmentName] = true
			}
		}
	}
	for _, flag := range flags {
		if flag.Status != constants.SplitStatusActive {
			continue
		}
		for _, condition := range flag.Conditions {
			addMatchers(condition.MatcherGroup.Matchers)
		}
	}
	for _, rb := range rbs {
		if rb.Status != constants.SplitStatusActive {
			continue
		}
		for _, condition := range rb.Conditions {
			addMatchers(condition.MatcherGroup.Matchers)
		}
		for _, excluded := range rb.Excluded.Segments {
			if excluded.Type == dtos.TypeStandard {
				out[excluded.Name] = true
			}
		}
	}
	return out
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
// OOM-kills the process. Redis must run with maxmemory-policy noeviction, because an evicting Redis can drop state
// silently. Use AOF with appendfsync always, or restart the proxy after any Redis restart or failover: the writer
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

	if policyClient, ok := client.(bootPolicyClient); ok {
		ctx, cancel := context.WithTimeout(context.Background(), bootPolicyTimeout)
		values, policyErr := policyClient.ConfigGet(ctx, "maxmemory-policy")
		cancel()
		policy := ""
		if policyErr == nil {
			policy = strings.ToLower(strings.TrimSpace(values["maxmemory-policy"]))
		}
		switch {
		case policyErr != nil:
			logger.Info("redis maxmemory-policy could not be verified; continuing with unknown eviction safety")
		case policy == "":
			logger.Info("redis maxmemory-policy is empty or unavailable; continuing with unknown eviction safety")
		case policy != "noeviction":
			logger.Warning(fmt.Sprintf("redis maxmemory-policy %q is not noeviction; refusing the redis boot source", policy))
			return fallbackBootDecision(cfg, nil, "redis eviction policy is not noeviction"), nil
		}
	} else {
		logger.Info("redis maxmemory-policy probe is unsupported; continuing with unknown eviction safety")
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
	var snapSummary sourceSummary
	snapCNKnown := false
	snapSummaryKnown := false
	if opts.snapshotCN != nil || opts.snapshotSummary != nil {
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
		if opts.snapshotSummary != nil {
			summary, cerr := opts.snapshotSummary()
			var initErr *common.InitializationError
			if errors.As(cerr, &initErr) {
				return BootDecision{}, cerr
			}
			if cerr == nil && summary.initialized && summary.complete {
				snapSummary, snapSummaryKnown = summary, true
			}
		} else {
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
	if snapSummaryKnown && state.Status == redisstate.BootValid {
		redisSummary := redisSourceSummary(state)
		redisWins, reason := compareCompleteSources(redisSummary, snapSummary)
		if !redisSummary.complete || !redisWins {
			logger.Info(fmt.Sprintf("using the complete snapshot file after full redis comparison: %s", reason))
			return fallbackBootDecision(cfg, &state, reasonRedisNotNewer), nil
		}
		logger.Info(fmt.Sprintf("using redis after full snapshot comparison: %s", reason))
	}
	if snapCNKnown && state.Status == redisstate.BootValid && state.FlagCursor <= snapCN {
		// The full read reads the meta again and found it no longer newer: the snapshot file wins.
		logger.Info(fmt.Sprintf("redis flags.till %d is not newer than snapshot change number %d, using the snapshot file", state.FlagCursor, snapCN))
		return fallbackBootDecision(cfg, nil, reasonRedisNotNewer), nil
	}
	decision, err := decideFromState(cfg, logger, state)
	if err == nil && snapCNKnown && decision.Source == BootSourceRedis {
		decision.Reason = fmt.Sprintf("redis flags.till %d is newer than snapshot change number %d", state.FlagCursor, snapCN)
	}
	if err == nil && snapSummaryKnown && decision.Source == BootSourceRedis {
		decision.Reason = "redis is strictly newer after full source comparison"
	}
	return decision, err
}

// reasonRedisNotNewer is the boot reason when a valid redis state is not newer than the usable snapshot file.
const reasonRedisNotNewer = "redis state is not newer than the snapshot file"

// recordingSink forwards to the restore sink and keeps the first error it returned, so a failed restore can be told
// apart from a failed read.
type recordingSink struct {
	next redisstate.RestoreSink
	err  error
}

func (r *recordingSink) Entities(flags []dtos.SplitDTO, ruleBasedSegments []dtos.RuleBasedSegmentDTO) error {
	err := r.next.Entities(flags, ruleBasedSegments)
	r.note(err)
	return err
}

func (r *recordingSink) Segment(s redisstate.SegmentState) error {
	err := r.next.Segment(s)
	r.note(err)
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
			logger.Warning(fmt.Sprintf("%d segments were not restored from redis and will be refetched from the cloud: %s",
				len(state.SkippedSegments), skippedSummary(state)))
			if cfg.Offline || cfg.Initialization.Snapshot != "" {
				return fallbackBootDecision(cfg, &state, "redis state has skipped segments"), nil
			}
		}
		logger.Info(fmt.Sprintf("starting from redis state (%d segments, %d flags, %d rule-based segments)",
			state.SegmentCount, len(state.Flags), len(state.RuleBasedSegments)))
		return BootDecision{Source: BootSourceRedis, State: &state, Reason: "valid redis state"}, nil
	case redisstate.BootForeign:
		logger.Warning(fmt.Sprintf("redis state in namespace %s belongs to another environment or configuration (%s), nothing restored from redis; use force-fresh-startup or delete the keys of that namespace to replace it",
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

// liftRestoreTillCaps lifts the till caps ApplyCommittedCursors set. Call it once the first sync has succeeded: the
// sync has then redelivered everything above the committed cursors, so the real till can be served.
func liftRestoreTillCaps(splits *storage.ProxySplitStorageImpl, rbs *storage.ProxyRuleBasedSegmentsStorageImpl, segs *storage.ProxySegmentStorageImpl) error {
	return errors.Join(splits.LiftServedTillCap(), rbs.LiftServedTillCap(), segs.LiftServedTillCaps())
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

// bootAdmin is a minimal admin listener that holds the admin address while the proxy restores its state and runs the
// initial sync, so health probes get an answer instead of a refused connection. It serves 200 on the two health
// routes (liveness: the process is alive) and 503 on everything else. The body keeps the shape of the real health
// endpoint (healthy, healthySince, items) with healthy=false, plus a "redis" object for the boot. The routes are
// unauthenticated, like the real ones. startBootAdmin owns the serve goroutine; stop shuts the server down and joins
// it. The full admin server replaces it once the storages it needs exist.
type bootAdmin struct {
	server    *http.Server  // set before the serve goroutine starts, read-only afterwards
	once      sync.Once     // makes stop idempotent
	done      chan struct{} // closed when the serve goroutine exits
	logger    logging.LoggerInterface
	phase     atomic.Value // current boot phase string, written by setPhase and read by the health handler
	summary   atomic.Value // BootSummary of the boot decision, written by setSummary and read by the health handler
	readiness atomic.Value // optional func() bool, set once segment integrity is known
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

func (b *bootAdmin) setReadiness(ready func() bool) {
	if b != nil && ready != nil {
		b.readiness.Store(ready)
	}
}

// startBootAdmin binds the admin address synchronously, so an unusable address fails the boot before the redis read.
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

	b := &bootAdmin{logger: logger, done: make(chan struct{})}
	b.phase.Store(bootPhaseReading)
	health := func(checkReadiness bool) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			redis := map[string]interface{}{"enabled": true, "bootPhase": b.phase.Load()}
			if s, ok := b.summary.Load().(BootSummary); ok {
				redis["source"] = string(s.Source)
				redis["reason"] = s.Reason
				redis["skippedSegments"] = s.SkippedSegments
			}
			ready := true
			if checkReadiness {
				if check, ok := b.readiness.Load().(func() bool); ok {
					ready = check()
				}
			}
			if !ready {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"healthy":      false,
				"healthySince": nil,
				"items":        []interface{}{},
				"redis":        redis,
			})
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health/application", health(true))
	mux.HandleFunc("GET /health/dependencies", health(false))
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, bootAdminUnavailable, http.StatusServiceUnavailable)
	})

	b.server = &http.Server{Handler: mux, TLSConfig: tlsConfig, ReadHeaderTimeout: 10 * time.Second}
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

func proxySnapshotUnsafe(splits *storage.ProxySplitStorageImpl, rbs *storage.ProxyRuleBasedSegmentsStorageImpl, segments *storage.ProxySegmentStorageImpl) bool {
	return splits.HasServedTillCap() || rbs.HasServedTillCap() || segments.UnsafeSnapshot()
}

func proxySnapshotGuard(splits *storage.ProxySplitStorageImpl, rbs *storage.ProxyRuleBasedSegmentsStorageImpl, segments *storage.ProxySegmentStorageImpl) func() error {
	return func() error {
		if proxySnapshotUnsafe(splits, rbs, segments) {
			return persistent.ErrSnapshotUnsafe
		}
		return nil
	}
}
