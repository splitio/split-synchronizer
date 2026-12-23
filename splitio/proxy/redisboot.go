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
type bootReaderWithoutConfig interface {
	redisstate.ReadClient
	Prefix() string
	Close() error
}

type bootReadClient interface {
	bootReaderWithoutConfig
	ConfigGet(ctx context.Context, parameter string) (string, error)
}

// bootClientOpener builds the boot read client. It is called only after the redis state settings are validated.
type bootClientOpener = func(cfg *pconf.Main) (bootReadClient, error)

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

func openBootReadClient(open any, cfg *pconf.Main) (bootReaderWithoutConfig, error) {
	switch opener := open.(type) {
	case func(*pconf.Main) (bootReadClient, error):
		return opener(cfg)
	case func(*pconf.Main) (bootReaderWithoutConfig, error):
		return opener(cfg)
	default:
		return nil, common.NewInitError(fmt.Errorf("unsupported redis boot client opener %T", open), common.ExitInvalidConfiguration)
	}
}

type bootMetaCaptureClient struct {
	bootReaderWithoutConfig
	metaKey string
	raw     map[string]string
}

func (c *bootMetaCaptureClient) HGetAll(ctx context.Context, key string) (map[string]string, error) {
	out, err := c.bootReaderWithoutConfig.HGetAll(ctx, key)
	if key == c.metaKey && err == nil {
		c.raw = out
	}
	return out, err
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
	snapshotSource func() (bootSourceVector, error)
}

func withSnapshotSource(f func() (bootSourceVector, error)) bootOption {
	return func(o *bootOptions) { o.snapshotSource = f }
}

// resolveRedisBootInto reads redis state and picks the boot source. It runs after the snapshot file check: a usable
// snapshot file is compared with the redis meta first (see withSnapshotSource) and redis is read in full only when newer; otherwise a valid state is served. Absent, corrupt, foreign or entity-less states are never served and fall back to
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
func resolveRedisBootInto(cfg *pconf.Main, logger logging.LoggerInterface, open any, sink redisstate.RestoreSink, options ...bootOption) (BootDecision, error) {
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

	client, err := openBootReadClient(open, cfg)
	if err != nil {
		return BootDecision{}, err
	}
	// Release the read-only client when the decision is made, not at shutdown. A close error does not change the decision.
	defer func() { _ = client.Close() }()

	if reason := redisRestorePolicyRefusal(client); reason != "" {
		if reason == reasonRedisPolicyProbeFail {
			if cfg.Offline {
				logger.Error("redis state could not be read at boot (redis maxmemory-policy probe failed), there is no redis writer in offline mode")
			} else {
				logger.Error("redis state could not be read at boot (redis maxmemory-policy probe failed), starting from the snapshot file or the cloud; the redis writer keeps retrying in the background")
			}
		}
		return fallbackBootDecision(cfg, nil, reason), nil
	}

	keys, err := redisstate.NewKeys(client.Prefix(), cfg.Apikey, cfg.Storage.Redis.Namespace)
	if err != nil {
		return BootDecision{}, common.NewInitError(fmt.Errorf("error building redis state keys: %w", err), common.ExitInvalidConfiguration)
	}
	var readClient redisstate.ReadClient = client
	var metaCapture *bootMetaCaptureClient
	if opts.snapshotSource != nil {
		metaCapture = &bootMetaCaptureClient{bootReaderWithoutConfig: client, metaKey: keys.Meta()}
		readClient = metaCapture
	}
	reader, err := redisstate.NewReader(readClient, keys, redisBootFingerprint(cfg))
	if err != nil {
		return BootDecision{}, common.NewInitError(fmt.Errorf("error creating redis state reader: %w", err), common.ExitInvalidConfiguration)
	}

	// With a usable snapshot file only the meta is read first, under one total deadline, and the snapshot wins unless
	// redis is valid and strictly newer.
	var snapSource bootSourceVector
	snapSourceKnown := false
	if opts.snapshotSource != nil {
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
		var cerr error
		snapSource, cerr = opts.snapshotSource()
		var initErr *common.InitializationError
		if errors.As(cerr, &initErr) {
			return BootDecision{}, cerr
		}
		if cerr == nil {
			snapSourceKnown = true
			if metaCapture != nil {
				if redisMeta, ok := bootRedisMetaSource(meta, metaCapture.raw, keys); ok {
					initialSource := selectBootSource(redisMeta, snapSource)
					// Excluding unreferenced cursors or finding incomplete payloads cannot overturn a preliminary
					// snapshot win. Either discovery can resolve preliminary Cold, so Cold requires the full-read decision.
					if initialSource == BootSourceSnapshotFile {
						return BootDecision{Source: initialSource, Reason: reasonRedisNotNewer}, nil
					}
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
	if snapSourceKnown && state.Status == redisstate.BootValid {
		source := selectBootSource(bootRedisSource(state, cfg.Offline), snapSource)
		if source != BootSourceRedis {
			reason := reasonRedisNotNewer
			if source == BootSourceCold {
				reason = "no complete boot source strictly dominates"
			}
			return BootDecision{Source: source, Reason: reason}, nil
		}
		decision, decisionErr := decideFromState(cfg, logger, state)
		if decisionErr == nil && decision.Source == BootSourceRedis {
			decision.Reason = "redis state is the complete selected boot source"
		}
		return decision, decisionErr
	}
	return decideFromState(cfg, logger, state)
}

type bootSourceSegment struct {
	cursor     int64
	incomplete bool
}

type bootSourceVector struct {
	flagCursor             int64
	ruleBasedSegmentCursor int64
	referencedSegments     map[string]struct{}
	segments               map[string]bootSourceSegment
	ineligible             bool
}

type bootSnapshotMetadata struct {
	flagCursor             int64
	ruleBasedSegmentCursor int64
	flags                  []dtos.SplitDTO
	ruleBasedSegments      []dtos.RuleBasedSegmentDTO
	segments               []persistent.SegmentChangesItem
	rebuilds               map[string]persistent.SegmentRebuildState
}

const bootNoCursor int64 = -1

func (v bootSourceVector) eligible() bool {
	if v.ineligible {
		return false
	}
	for name := range v.referencedSegments {
		segment, ok := v.segments[name]
		if !ok || segment.incomplete {
			return false
		}
	}
	return true
}

func bootRedisMetaSource(meta redisstate.BootMeta, raw map[string]string, keys redisstate.Keys) (bootSourceVector, bool) {
	source := bootSourceVector{
		flagCursor:         meta.FlagCursor,
		referencedSegments: map[string]struct{}{},
		segments:           map[string]bootSourceSegment{},
	}
	rbsCursor, ok := bootRawMetaCursor(raw, keys.RuleBasedSegmentCursorField())
	if !ok {
		return bootSourceVector{}, false
	}
	source.ruleBasedSegmentCursor = rbsCursor
	for field := range raw {
		const prefix, suffix = "seg.", ".till"
		if len(field) <= len(prefix)+len(suffix) || !strings.HasPrefix(field, prefix) || !strings.HasSuffix(field, suffix) {
			continue
		}
		cursor, ok := bootRawMetaCursor(raw, field)
		if !ok {
			return bootSourceVector{}, false
		}
		name := field[len(prefix) : len(field)-len(suffix)]
		source.referencedSegments[name] = struct{}{}
		source.segments[name] = bootSourceSegment{cursor: cursor}
	}
	return source, true
}

func bootRawMetaCursor(meta map[string]string, field string) (int64, bool) {
	raw, ok := meta[field]
	if !ok {
		return bootNoCursor, true
	}
	cursor, err := redisstate.ParseCursor(raw)
	return cursor, err == nil && cursor >= bootNoCursor
}

func selectBootSource(redis, snapshot bootSourceVector) BootSource {
	redisEligible := redis.eligible()
	snapshotEligible := snapshot.eligible()
	if !redisEligible || !snapshotEligible {
		switch {
		case redisEligible:
			return BootSourceRedis
		case snapshotEligible:
			return BootSourceSnapshotFile
		default:
			return BootSourceCold
		}
	}

	flagComparison := compareBootCursor(redis.flagCursor, snapshot.flagCursor)
	rbsComparison := compareBootCursor(redis.ruleBasedSegmentCursor, snapshot.ruleBasedSegmentCursor)
	redisNewer := flagComparison > 0 || rbsComparison > 0
	snapshotNewer := flagComparison < 0 || rbsComparison < 0
	union := make(map[string]struct{}, len(redis.referencedSegments)+len(snapshot.referencedSegments))
	for name := range redis.referencedSegments {
		union[name] = struct{}{}
	}
	for name := range snapshot.referencedSegments {
		union[name] = struct{}{}
	}
	for name := range union {
		redisCursor := bootReferencedCursor(redis, name)
		snapshotCursor := bootReferencedCursor(snapshot, name)
		comparison := compareBootCursor(redisCursor, snapshotCursor)
		redisNewer = redisNewer || comparison > 0
		snapshotNewer = snapshotNewer || comparison < 0
	}
	if redisNewer == snapshotNewer {
		if redisNewer {
			return BootSourceCold
		}
		return BootSourceSnapshotFile
	}
	if redisNewer {
		return BootSourceRedis
	}
	return BootSourceSnapshotFile
}

func compareBootCursor(left, right int64) int {
	switch {
	case left > right:
		return 1
	case left < right:
		return -1
	default:
		return 0
	}
}

func bootReferencedCursor(source bootSourceVector, name string) int64 {
	if _, ok := source.referencedSegments[name]; !ok {
		return bootNoCursor
	}
	return source.segments[name].cursor
}

func bootSnapshotSource(metadata bootSnapshotMetadata, offline bool) bootSourceVector {
	source := bootSourceVector{
		flagCursor:             metadata.flagCursor,
		ruleBasedSegmentCursor: metadata.ruleBasedSegmentCursor,
		referencedSegments:     bootSegmentReferences(metadata.flags, metadata.ruleBasedSegments),
		segments:               map[string]bootSourceSegment{},
	}
	for _, item := range metadata.segments {
		segment := bootPersistentSegment(item)
		if item.FloorPresent && item.FloorOrigin == persistent.SegmentFloorOriginRebuild &&
			(item.RebuildGeneration <= 0 || item.RebuildDigest == "" || item.RebuildTill != item.Floor) {
			// A rebuild-origin floor without a consistent identity cannot authenticate the rebuild it came from.
			segment.incomplete = true
		}
		if offline {
			state := metadata.rebuilds[item.Name]
			inherited := item.FloorPresent || state.Pending || state.Floor.Present
			segment.incomplete = segment.incomplete || inherited
			source.ineligible = source.ineligible || inherited
		}
		source.segments[item.Name] = segment
	}
	if offline {
		for name, state := range metadata.rebuilds {
			if !state.Pending && !state.Floor.Present {
				continue
			}
			source.ineligible = true
			segment := source.segments[name]
			segment.incomplete = true
			source.segments[name] = segment
		}
	}
	return source
}

func bootPersistentSegment(item persistent.SegmentChangesItem) bootSourceSegment {
	if item.ExactCursorPresent {
		return bootSourceSegment{cursor: item.ExactCursor}
	}
	segment := bootSourceSegment{incomplete: len(item.Keys) == 0}
	for _, key := range item.Keys {
		if key.ChangeNumber > segment.cursor {
			segment.cursor = key.ChangeNumber
		}
	}
	return segment
}

func bootRedisSource(state redisstate.BootState, offline bool) bootSourceVector {
	source := bootSourceVector{
		flagCursor:             state.FlagCursor,
		ruleBasedSegmentCursor: state.RuleBasedSegmentCursor,
		referencedSegments:     bootSegmentReferences(state.Flags, state.RuleBasedSegments),
		segments:               map[string]bootSourceSegment{},
		ineligible:             len(state.Flags) == 0 && len(state.RuleBasedSegments) == 0 && state.SegmentCount == 0,
	}
	for name, cursor := range state.SegmentCursors {
		source.segments[name] = bootSourceSegment{cursor: cursor}
	}
	for _, name := range state.SkippedSegments {
		if _, referenced := source.referencedSegments[name]; !referenced {
			continue
		}
		segment := source.segments[name]
		segment.incomplete = true
		source.segments[name] = segment
	}
	if offline {
		for _, flag := range state.Flags {
			source.ineligible = source.ineligible || flag.ChangeNumber > state.FlagCursor
		}
		for _, segment := range state.RuleBasedSegments {
			source.ineligible = source.ineligible || segment.ChangeNumber > state.RuleBasedSegmentCursor
		}
	}
	return source
}

// bootSegmentReferences mirrors redisstate's active matcher rule. That helper is unexported and outside S02's editable files.
func bootSegmentReferences(flags []dtos.SplitDTO, ruleBasedSegments []dtos.RuleBasedSegmentDTO) map[string]struct{} {
	referenced := map[string]struct{}{}
	for _, flag := range flags {
		if flag.Status != "ACTIVE" {
			continue
		}
		for _, condition := range flag.Conditions {
			bootAddMatcherReferences(referenced, condition.MatcherGroup.Matchers)
		}
	}
	for _, segment := range ruleBasedSegments {
		if segment.Status != "ACTIVE" {
			continue
		}
		for _, condition := range segment.Conditions {
			bootAddMatcherReferences(referenced, condition.MatcherGroup.Matchers)
		}
		for _, excluded := range segment.Excluded.Segments {
			if excluded.Type == dtos.TypeStandard {
				referenced[excluded.Name] = struct{}{}
			}
		}
	}
	return referenced
}

func bootAddMatcherReferences(referenced map[string]struct{}, matchers []dtos.MatcherDTO) {
	for _, matcher := range matchers {
		if matcher.MatcherType == constants.MatcherTypeInRuleBasedSegment {
			continue
		}
		if matcher.UserDefinedSegment != nil {
			referenced[matcher.UserDefinedSegment.SegmentName] = struct{}{}
		}
	}
}

const (
	reasonRedisPolicy          = "redis maxmemory-policy is not noeviction"
	reasonRedisPolicyMissing   = "redis maxmemory-policy probe is unavailable"
	reasonRedisPolicyProbeFail = "redis maxmemory-policy probe failed"
)

// redisRestorePolicyRefusal returns a fixed sanitized refusal reason unless Redis explicitly confirms noeviction.
func redisRestorePolicyRefusal(client any) string {
	probe, ok := client.(interface {
		ConfigGet(ctx context.Context, parameter string) (string, error)
	})
	if !ok {
		return reasonRedisPolicyMissing
	}
	ctx, cancel := context.WithTimeout(context.Background(), bootMetaTimeout)
	policy, err := probe.ConfigGet(ctx, "maxmemory-policy")
	cancel()
	if err != nil {
		return reasonRedisPolicyProbeFail
	}
	if policy != "noeviction" {
		return reasonRedisPolicy
	}
	return ""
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
func liftRestoreTillCaps(splits *storage.ProxySplitStorageImpl, rbs *storage.ProxyRuleBasedSegmentsStorageImpl, segs *storage.ProxySegmentStorageImpl) {
	splits.LiftServedTillCap()
	rbs.LiftServedTillCap()
	segs.LiftServedTillCaps()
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
	server  *http.Server  // set before the serve goroutine starts, read-only afterwards
	once    sync.Once     // makes stop idempotent
	done    chan struct{} // closed when the serve goroutine exits
	logger  logging.LoggerInterface
	phase   atomic.Value // current boot phase string, written by setPhase and read by the health handler
	summary atomic.Value // BootSummary of the boot decision, written by setSummary and read by the health handler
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
	health := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		redis := map[string]interface{}{"enabled": true, "bootPhase": b.phase.Load()}
		if s, ok := b.summary.Load().(BootSummary); ok {
			redis["source"] = string(s.Source)
			redis["reason"] = s.Reason
			redis["skippedSegments"] = s.SkippedSegments
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"healthy":      false,
			"healthySince": nil,
			"items":        []interface{}{},
			"redis":        redis,
		})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health/application", health)
	mux.HandleFunc("GET /health/dependencies", health)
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
func newProxyStorages(db persistent.DBWrapper, logger logging.LoggerInterface, cfg *pconf.Main, preloadFromDisk bool, options ...storage.ProxySegmentStorageOption) (
	*storage.ProxySplitStorageImpl, *storage.ProxyRuleBasedSegmentsStorageImpl, *storage.ProxySegmentStorageImpl,
) {
	return storage.NewProxySplitStorage(db, logger, flagsets.NewFlagSetFilter(cfg.FlagSetsFilter), preloadFromDisk),
		storage.NewProxyRuleBasedSegmentsStorage(db, logger, preloadFromDisk),
		storage.NewProxySegmentStorage(db, logger, preloadFromDisk, options...)
}
