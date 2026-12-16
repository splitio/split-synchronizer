package redisstate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/engine/grammar/constants"
)

// BootStatus classifies the redis state found at boot.
type BootStatus int

const (
	// BootAbsent means no usable state: meta is empty or holds no cursor and no segment.
	BootAbsent BootStatus = iota
	// BootForeign means the state has another fingerprint. Nothing is restored.
	BootForeign
	// BootCorrupt means the state cannot be trusted as a whole. Nothing is restored.
	BootCorrupt
	// BootUnreachable means redis could not be read after retries. Fatal at boot.
	BootUnreachable
	// BootValid means flags and rule-based segments are complete and cursors are usable.
	BootValid
)

// String returns the status name for logs.
func (s BootStatus) String() string {
	switch s {
	case BootAbsent:
		return "absent"
	case BootForeign:
		return "foreign"
	case BootCorrupt:
		return "corrupt"
	case BootUnreachable:
		return "unreachable"
	case BootValid:
		return "valid"
	default:
		return "unknown"
	}
}

// ErrUnreachable is returned by Reader.Read when redis cannot be read after retries. Fatal at boot.
var ErrUnreachable = errors.New("redis state unreachable")

// errCorrupt marks untrustworthy data. It becomes BootCorrupt or a skipped segment.
var errCorrupt = errors.New("redis state corrupt")

// ErrBudgetExhausted marks a read that ran out of its restore time budget. It always comes with errCorrupt, so the
// outcome is BootCorrupt with BudgetExhausted set.
var ErrBudgetExhausted = errors.New("restore budget exhausted")

// errTorn marks a cross-key disagreement a live writer can cause between reads of one entity group. Only this is
// retried.
var errTorn = errors.New("redis state changed while it was read")

const (
	// zscanCount is the ZSCAN page size. Each page is one round trip, so a bigger page cuts the read time on a remote
	// redis; it is bounded so a single call does not block the server for long. Measured with 5 segments of 200k keys
	// (BenchmarkReaderBootInto): on a local Redis the page size barely matters once 2 or more segments are read at once,
	// but with 5 ms per call a boot takes 2.5 s at 5000 against 11.9 s at 500 with one reader. 10000 gains a further
	// 1.3 to 1.5x only on huge segments over a slow link, at the price of longer blocking calls, so 5000 is kept.
	// Segments under one page (the common case) are unaffected by this value.
	zscanCount = 5000
	// defaultSegmentParallelism is how many segments are read from redis at once. The sink still receives them one at a
	// time and in order, so the sink needs no locking. At most this many segment payloads are held at once.
	// Measured: with 5 ms per call, 200 small segments boot in 3.5 s at 1, 0.9 s at 4 and 0.5 s at 8; on a local Redis 4
	// is already at the floor (about 320 ms for 1M keys). Peak heap grows with it, about 15 MB per 200k-key segment held
	// (16 MB at 1, 66 MB at 4, 81 MB at 8), so 8 trades memory for speed only on a slow link. 4 is the default.
	defaultSegmentParallelism = 4
	// readCallTimeout bounds each redis call. Scans have no total bound, so a progressing scan never fails.
	readCallTimeout = 30 * time.Second
	// defaultRestoreBudget bounds the whole read. A local Redis reads and restores 2M segment keys in about 2.5 s
	// (restore benchmark in the storage package), so 30 minutes leaves room for a slow or remote Redis and very
	// large segments.
	defaultRestoreBudget = 30 * time.Minute
	// defaultRetryPause is the wait before retrying a transient error or a torn read.
	defaultRetryPause = 200 * time.Millisecond
	// readAttempts is the total attempts for one redis call on transient errors.
	readAttempts = 3
	// tornReadAttempts is the total attempts (first read included) per entity group.
	tornReadAttempts = 3
	// maxPresize caps the map size taken from ZCARD, so a wrong count cannot cause a huge allocation.
	maxPresize = 1 << 24
	// maxExactScore (2^53): float64 cannot tell it from 2^53+1, so it and above are rejected.
	maxExactScore = 1 << 53
)

// ReadClient is the subset of redis commands the reader needs. The go-redis implementation is RedisReadClient.
type ReadClient interface {
	HGetAll(ctx context.Context, key string) (map[string]string, error)
	ZScan(ctx context.Context, key string, cursor uint64, count int64) ([]string, uint64, error)
	// ZCard returns the member count of a sorted set. The reader calls it only for a set larger than one ZSCAN page,
	// to size the result map once instead of growing it.
	ZCard(ctx context.Context, key string) (int64, error)
	// HGet returns one hash field; found is false when the key or field does not exist.
	HGet(ctx context.Context, key, field string) (value string, found bool, err error)
}

// SegmentGenerationReadClient is the optional transactional capability required to certify a segment generation.
// ReadSegmentGeneration must pin reads to one WATCHed connection and succeed only after a read-only EXEC verifies
// that none of the three watched keys changed. ReadClient deliberately remains unchanged for non-segment callers.
type SegmentGenerationReadClient interface {
	ReadSegmentGeneration(ctx context.Context, metaKey, activeKey, removedKey string, read func(ReadClient) error) error
}

var errTransactionUnsupported = errors.New("redis transactional segment read is unsupported")

// legacySegmentGenerationReadClient keeps deterministic legacy test doubles executable. Production reads use
// RedisReadClient, whose transactional capability is mandatory and whose capability errors skip the segment.
type legacySegmentGenerationReadClient struct{ ReadClient }

func (c legacySegmentGenerationReadClient) ReadSegmentGeneration(_ context.Context, _, _, _ string, read func(ReadClient) error) error {
	return read(c.ReadClient)
}

// BootState is the redis state read at boot. Cursors are committed change numbers; noCursor (-1) means none stored.
// SkippedSegments lists segments that were not restored.
type BootState struct {
	Status                 BootStatus
	Reason                 string
	Flags                  []dtos.SplitDTO
	RuleBasedSegments      []dtos.RuleBasedSegmentDTO
	FlagCursor             int64
	RuleBasedSegmentCursor int64
	SegmentCursors         map[string]int64
	// Segments holds the segment payloads only for Read with a callback. ReadInto leaves it empty so a sink can
	// restore each segment and let it go.
	Segments []SegmentState
	// SegmentCount is the number of segments handed over, whichever Read form was used.
	SegmentCount    int
	SkippedSegments []string
	// SkipReasons maps each skipped segment name to why it was not restored.
	SkipReasons map[string]string
	// BudgetExhausted is set on a BootCorrupt state when the restore time budget ran out.
	BudgetExhausted bool
}

// Reader reads the redis boot state. It never writes to redis. Build it with NewReader.
type Reader struct {
	client      ReadClient
	keys        Keys
	fingerprint string
	budget      time.Duration
	retryPause  time.Duration
	parallelism int
}

// ReaderOption changes a Reader default. The options are unexported: only tests change the defaults.
type ReaderOption func(*readerConfig)

type readerConfig struct {
	budget      time.Duration
	retryPause  time.Duration
	parallelism int
}

func withSegmentParallelism(n int) ReaderOption {
	return func(c *readerConfig) { c.parallelism = n }
}

func withRestoreBudget(d time.Duration) ReaderOption {
	return func(c *readerConfig) { c.budget = d }
}

func withRetryPause(d time.Duration) ReaderOption {
	return func(c *readerConfig) { c.retryPause = d }
}

// NewReader returns a Reader that accepts only state written with the given fingerprint.
func NewReader(client ReadClient, keys Keys, fingerprint string, opts ...ReaderOption) (*Reader, error) {
	if client == nil {
		return nil, errors.New("redis state reader needs a read client")
	}
	if fingerprint == "" {
		return nil, errors.New("redis state reader needs a fingerprint")
	}
	cfg := readerConfig{budget: defaultRestoreBudget, retryPause: defaultRetryPause, parallelism: defaultSegmentParallelism}
	for _, opt := range opts {
		opt(&cfg)
	}
	if cfg.parallelism < 1 {
		cfg.parallelism = 1
	}
	return &Reader{client: client, keys: keys, fingerprint: fingerprint, budget: cfg.budget, retryPause: cfg.retryPause, parallelism: cfg.parallelism}, nil
}

// RestoreSink receives a valid state as it is read. Entities is called once, after the flags and rule-based segments
// are read and validated and before any segment. Segment is then called once per restorable segment, and the reader
// keeps no reference to the payload afterwards.
type RestoreSink interface {
	Entities(flags []dtos.SplitDTO, ruleBasedSegments []dtos.RuleBasedSegmentDTO) error
	Segment(SegmentState) error
}

// visitSink adapts a segment callback to RestoreSink; it ignores the entities.
type visitSink struct{ visit func(SegmentState) error }

func (v visitSink) Entities([]dtos.SplitDTO, []dtos.RuleBasedSegmentDTO) error { return nil }

func (v visitSink) Segment(s SegmentState) error {
	if v.visit == nil {
		return nil
	}
	return v.visit(s)
}

// Read classifies the state and, when valid, calls visit once per segment after reading meta (the cursors). Every
// visited segment is also kept in BootState.Segments. Use ReadInto to stream without keeping the payloads.
// Corrupt, foreign and absent state return a nil error. Unreachable redis returns BootUnreachable and ErrUnreachable.
// A visit error is returned wrapped. Check err first: BootState is meaningful on error only for BootUnreachable.
func (r *Reader) Read(ctx context.Context, visit func(SegmentState) error) (BootState, error) {
	return r.readWith(ctx, visitSink{visit: visit}, true)
}

// ReadInto is Read for a RestoreSink. BootState.Segments stays empty; SegmentCount and SegmentCursors are filled.
// A sink error is returned wrapped and is not a corrupt state, so the caller must treat it as fatal. When the outcome
// is not BootValid, or the read fails after some segments were handed over, the caller must discard what the sink
// wrote.
func (r *Reader) ReadInto(ctx context.Context, sink RestoreSink) (BootState, error) {
	return r.readWith(ctx, sink, false)
}

func (r *Reader) readWith(ctx context.Context, sink RestoreSink, retain bool) (BootState, error) {
	budgetCtx, cancel := context.WithTimeout(ctx, r.budget)
	defer cancel()
	state, err := r.read(budgetCtx, sink, retain)
	switch {
	case err == nil:
		return state, nil
	case errors.Is(err, errCorrupt):
		return BootState{Status: BootCorrupt, Reason: err.Error(), BudgetExhausted: errors.Is(err, ErrBudgetExhausted), FlagCursor: noCursor, RuleBasedSegmentCursor: noCursor}, nil
	case errors.Is(err, ErrUnreachable):
		return BootState{Status: BootUnreachable, Reason: err.Error(), FlagCursor: noCursor, RuleBasedSegmentCursor: noCursor}, err
	default:
		return BootState{}, err
	}
}

// ErrMetaTimeout is returned by ReadMeta, wrapped with ErrUnreachable, when the caller's deadline expired before the
// meta was read. It is not a corrupt state and not an exhausted restore budget.
var ErrMetaTimeout = errors.New("redis meta read timed out")

// BootMeta is what the meta hash alone says about the stored state. FlagCursor is -1 when there is none.
type BootMeta struct {
	Status     BootStatus
	Reason     string
	FlagCursor int64
}

// ReadMeta reads only the meta hash (one HGETALL) and classifies it the way the full read does: absent, foreign,
// corrupt (no fingerprint, unparsable cursor) or valid. Valid means the meta looks usable; the entities are not read,
// so the full read can still find the state corrupt or empty. The caller's deadline bounds the whole call; an expired
// deadline returns BootUnreachable with an error wrapping ErrMetaTimeout and ErrUnreachable. Other unreachable
// errors wrap ErrUnreachable.
func (r *Reader) ReadMeta(ctx context.Context) (BootMeta, error) {
	m, err := r.readMeta(ctx)
	switch {
	case err == nil:
		return BootMeta{Status: m.status, Reason: m.reason, FlagCursor: m.flagCursor}, nil
	case errors.Is(err, ErrBudgetExhausted):
		return BootMeta{Status: BootUnreachable, Reason: err.Error(), FlagCursor: noCursor}, fmt.Errorf("%w: %w", ErrUnreachable, ErrMetaTimeout)
	case errors.Is(err, errCorrupt):
		return BootMeta{Status: BootCorrupt, Reason: err.Error(), FlagCursor: noCursor}, nil
	case errors.Is(err, ErrUnreachable):
		return BootMeta{Status: BootUnreachable, Reason: err.Error(), FlagCursor: noCursor}, err
	default:
		return BootMeta{}, err
	}
}

// parsedMeta is the meta hash with its status and cursors. status is BootValid when the other fields are usable.
type parsedMeta struct {
	status     BootStatus
	reason     string
	raw        map[string]string
	flagCursor int64
	rbsCursor  int64
	names      []string
}

// readMeta is the one meta parser, shared by read and ReadMeta. A non-valid status carries its reason and no cursors.
func (r *Reader) readMeta(ctx context.Context) (parsedMeta, error) {
	meta, err := readCall(ctx, r.retryPause, "meta", func(c context.Context) (map[string]string, error) {
		return r.client.HGetAll(c, r.keys.Meta())
	})
	if err != nil {
		return parsedMeta{}, err
	}
	if len(meta) == 0 {
		return parsedMeta{status: BootAbsent, reason: "no redis state", flagCursor: noCursor, rbsCursor: noCursor}, nil
	}
	fingerprint, ok := meta[FingerprintField]
	if !ok {
		return parsedMeta{}, corruptf("meta has no fingerprint")
	}
	if fingerprint != r.fingerprint {
		return parsedMeta{status: BootForeign, reason: "fingerprint differs", flagCursor: noCursor, rbsCursor: noCursor}, nil
	}
	flagCursor, err := optionalCursor(meta, r.keys.FlagCursorField())
	if err != nil {
		return parsedMeta{}, err
	}
	rbsCursor, err := optionalCursor(meta, r.keys.RuleBasedSegmentCursorField())
	if err != nil {
		return parsedMeta{}, err
	}
	return parsedMeta{status: BootValid, reason: "valid", raw: meta, flagCursor: flagCursor, rbsCursor: rbsCursor, names: segmentNamesOf(meta)}, nil
}

func (r *Reader) read(ctx context.Context, sink RestoreSink, retain bool) (BootState, error) {
	m, err := r.readMeta(ctx)
	if err != nil {
		return BootState{}, err
	}
	if m.status != BootValid {
		return BootState{Status: m.status, Reason: m.reason, FlagCursor: noCursor, RuleBasedSegmentCursor: noCursor}, nil
	}
	// The cursors are read before the entity data on purpose: a write landing in between leaves cursor <= data, which
	// only re-syncs a little extra and never skips a change.
	meta, flagCursor, rbsCursor, names := m.raw, m.flagCursor, m.rbsCursor, m.names

	var flags []dtos.SplitDTO
	err = r.retryTorn(ctx, func() error {
		var err error
		flags, err = readEntities(ctx, r, "flags", r.keys.FlagData(), r.keys.FlagIndex(), r.keys.FlagRemoved(),
			DecodeFlag, flagChangeNumber, func(d dtos.SplitDTO) (string, string) { return d.Name, d.Status })
		return err
	})
	if err != nil {
		return BootState{}, err
	}
	if flagCursor == noCursor && len(flags) > 0 {
		return BootState{}, corruptf("flags stored without a cursor")
	}

	var rbs []dtos.RuleBasedSegmentDTO
	err = r.retryTorn(ctx, func() error {
		var err error
		rbs, err = readEntities(ctx, r, "rule-based segments", r.keys.RuleBasedSegmentData(), r.keys.RuleBasedSegmentIndex(), r.keys.RuleBasedSegmentRemoved(),
			DecodeRuleBasedSegment, rbsChangeNumber, func(d dtos.RuleBasedSegmentDTO) (string, string) { return d.Name, d.Status })
		return err
	})
	if err != nil {
		return BootState{}, err
	}
	if rbsCursor == noCursor && len(rbs) > 0 {
		return BootState{}, corruptf("rule-based segments stored without a cursor")
	}
	// Neither group has a cursor and neither holds entities: nothing was ever stored, so the state is absent. Segment
	// names in meta do not change this, since segments nothing references are not restorable anyway.
	if flagCursor == noCursor && rbsCursor == noCursor && len(flags) == 0 && len(rbs) == 0 {
		return BootState{Status: BootAbsent, Reason: "no cursors stored", FlagCursor: noCursor, RuleBasedSegmentCursor: noCursor}, nil
	}

	if err := sink.Entities(flags, rbs); err != nil {
		return BootState{}, fmt.Errorf("restoring flags and rule-based segments: %w", err)
	}
	state := BootState{
		Status:                 BootValid,
		Reason:                 "valid",
		Flags:                  flags,
		RuleBasedSegments:      rbs,
		FlagCursor:             flagCursor,
		RuleBasedSegmentCursor: rbsCursor,
		SegmentCursors:         map[string]int64{},
	}
	inMeta := map[string]bool{}
	for _, name := range names {
		inMeta[name] = true
	}
	var toRead []string
	for _, name := range referencedSegmentNames(flags, rbs) {
		if !inMeta[name] {
			state.skipSegment(name, "referenced by a flag or rule-based segment but has no cursor in meta")
			continue
		}
		toRead = append(toRead, name)
	}
	if err := r.readSegments(ctx, meta, toRead, sink, retain, &state); err != nil {
		return BootState{}, err
	}
	return state, nil
}

// skipSegment records a segment that was not restored and why.
func (s *BootState) skipSegment(name, reason string) {
	s.SkippedSegments = append(s.SkippedSegments, name)
	if s.SkipReasons == nil {
		s.SkipReasons = map[string]string{}
	}
	s.SkipReasons[name] = reason
}

// retryTorn repeats an entity group read on errTorn only, up to tornReadAttempts. Other errors return at once. After the
// last attempt a torn flag or rule-based segment group fails the boot, while a torn user segment is skipped (recorded in
// SkipReasons) and resynced from the origin.
func (r *Reader) retryTorn(ctx context.Context, read func() error) error {
	var err error
	for attempt := 1; attempt <= tornReadAttempts; attempt++ {
		if err = read(); !errors.Is(err, errTorn) {
			return err
		}
		if attempt == tornReadAttempts {
			break
		}
		timer := time.NewTimer(r.retryPause)
		select {
		case <-ctx.Done():
			timer.Stop()
			if errors.Is(ctx.Err(), context.Canceled) {
				return fmt.Errorf("%w: retrying a torn read: %w", ErrUnreachable, ctx.Err())
			}
			return budgetf("while retrying a torn read: %v", err)
		case <-timer.C:
		}
	}
	return err
}

// segmentRead is the outcome of reading one segment from redis, before it is handed to the sink.
type segmentRead struct {
	name   string
	seg    SegmentState
	cursor int64
	// skip is the reason the segment was not restored; empty when seg is valid.
	skip string
	err  error
}

// readSegments reads the named segments, up to r.parallelism at a time, and delivers them to the sink one at a time in
// the order given, so the sink and the boot state need no locking and the result does not depend on timing. The
// next segment starts before the current one is delivered, so at most r.parallelism+1 segment payloads are resident, which bounds memory. The first error in delivery
// order cancels the segments still being read and is returned after they stop.
func (r *Reader) readSegments(ctx context.Context, meta map[string]string, names []string, sink RestoreSink, retain bool, state *BootState) error {
	if len(names) == 0 {
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()
	slots := make([]chan segmentRead, len(names))
	start := func(i int) {
		slots[i] = make(chan segmentRead, 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots[i] <- r.fetchSegment(ctx, meta, names[i])
		}()
	}
	for i := 0; i < len(names) && i < r.parallelism; i++ {
		start(i)
	}
	for i := range names {
		res := <-slots[i]
		if next := i + r.parallelism; next < len(names) {
			start(next)
		}
		if err := r.deliverSegment(res, sink, retain, state); err != nil {
			return err
		}
	}
	return nil
}

// deliverSegment hands one read segment to the sink and records it in the boot state. It runs on the caller's
// goroutine only.
func (r *Reader) deliverSegment(res segmentRead, sink RestoreSink, retain bool, state *BootState) error {
	if res.err != nil {
		return res.err
	}
	if res.skip != "" {
		state.skipSegment(res.name, res.skip)
		return nil
	}
	if err := sink.Segment(res.seg); err != nil {
		return fmt.Errorf("restoring segment %s: %w", res.name, err)
	}
	if retain {
		state.Segments = append(state.Segments, res.seg)
	}
	state.SegmentCount++
	state.SegmentCursors[res.name] = res.cursor
	return nil
}

// fetchSegment reads one segment, or reports why it cannot be trusted. A segment whose cursor is -1 is held by a full
// replace in progress or was never committed, so it is skipped whatever its sets hold. The cursor is read again
// after both scans; a change means a writer touched the segment meanwhile (torn read: retried, then skipped). It is
// safe to run concurrently for different segments: it only reads meta and uses the redis client.
//
// Contract: production reads are pinned by WATCH on meta, active and tombstone keys and verified by a read-only
// EXEC before delivery. Any watched-key rewrite, above-cursor score, cursor move or cardinality change retries the
// whole segment; persistent faults skip it instead of certifying a mixed generation.
func (r *Reader) fetchSegment(ctx context.Context, meta map[string]string, name string) segmentRead {
	field := r.keys.SegmentCursorField(name)
	cursor, err := storedCursorOf(meta, field)
	if err != nil {
		return segmentRead{name: name, skip: err.Error()}
	}
	var seg SegmentState
	var held bool
	err = r.retryTorn(ctx, func() error {
		if cursor == noCursor {
			held = true
			return nil
		}
		transactional, ok := r.client.(SegmentGenerationReadClient)
		strict := true
		if !ok {
			transactional = legacySegmentGenerationReadClient{ReadClient: r.client}
			strict = false
		}
		return transactional.ReadSegmentGeneration(ctx, r.keys.Meta(), r.keys.SegmentActive(name), r.keys.SegmentTombstones(name), func(client ReadClient) error {
			// Reader options are immutable; the shallow copy only redirects a real Redis attempt to its pinned
			// transaction. Test fakes deliberately keep the outer client so their fault and mutation hooks are not
			// bypassed by an embedded fake's promoted transactional method.
			pinned := *r
			if _, ok := client.(*txReadClient); ok {
				pinned.client = client
			}
			active, err := pinned.scanScores(ctx, pinned.keys.SegmentActive(name), "segment")
			if err != nil {
				return err
			}
			removed, err := pinned.scanScores(ctx, pinned.keys.SegmentTombstones(name), "segment tombstones")
			if err != nil {
				return err
			}
			current, err := pinned.currentSegmentCursor(ctx, field)
			if err != nil {
				return err
			}
			if current != cursor {
				cursor = current
				return tornf("segment %s cursor changed while it was read", name)
			}
			// Checked before resolveBothSets, which drops entries and would hide an invalid or torn generation.
			activeCard, err := pinned.scoreCard(ctx, pinned.keys.SegmentActive(name), "segment count")
			if err != nil {
				return err
			}
			removedCard, err := pinned.scoreCard(ctx, pinned.keys.SegmentTombstones(name), "segment tombstones count")
			if err != nil {
				return err
			}
			if activeCard != int64(len(active)) || removedCard != int64(len(removed)) {
				return tornf("segment %s changed size while it was read", name)
			}
			if strict {
				for key, score := range active {
					if score > cursor {
						return tornf("segment %s active key %s has score above committed cursor %d", name, key, cursor)
					}
				}
				for key, score := range removed {
					if score > cursor {
						return tornf("segment %s removed key %s has score above committed cursor %d", name, key, cursor)
					}
				}
			}
			resolveBothSets(active, removed)
			seg = SegmentState{Name: name, Active: active, Removed: removed, ChangeNumber: cursor}
			return nil
		})
	})
	if err != nil {
		if errors.Is(err, errTransactionUnsupported) {
			return segmentRead{name: name, skip: err.Error()}
		}
		if errors.Is(err, errCorrupt) && ctx.Err() == nil {
			return segmentRead{name: name, skip: err.Error()}
		}
		return segmentRead{name: name, err: err}
	}
	if held {
		return segmentRead{name: name, skip: "segment cursor is -1: a full replace is in progress or nothing was committed"}
	}
	return segmentRead{name: name, seg: seg, cursor: cursor}
}

// scoreCard reads the member count of a sorted set through readCall. A failure is a read error for the caller.
func (r *Reader) scoreCard(ctx context.Context, key, label string) (int64, error) {
	return readCall(ctx, r.retryPause, label, func(c context.Context) (int64, error) {
		return r.client.ZCard(c, key)
	})
}

// currentSegmentCursor reads a segment cursor straight from meta, to detect a writer that moved it during the scans.
func (r *Reader) currentSegmentCursor(ctx context.Context, field string) (int64, error) {
	type hashField struct {
		value string
		found bool
	}
	got, err := readCall(ctx, r.retryPause, "segment cursor", func(c context.Context) (hashField, error) {
		v, found, err := r.client.HGet(c, r.keys.Meta(), field)
		return hashField{value: v, found: found}, err
	})
	if err != nil {
		return 0, err
	}
	if !got.found {
		// SegmentDropScript or a reset removes the field, so a live writer can cause this: torn, not corrupt.
		return 0, tornf("cursor %s disappeared while the segment was read", field)
	}
	return storedCursorOf(map[string]string{field: got.value}, field)
}

// segmentNamesOf returns the sorted segment names registered in meta. The writer sets a seg.<name>.till field
// atomically with every segment key, so meta is the complete registry.
func segmentNamesOf(meta map[string]string) []string {
	var names []string
	for field := range meta {
		if name, ok := segmentNameOfCursorField(field); ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// referencedSegmentNames keeps the names that a restored flag or rule-based segment references: user-defined matchers
// in conditions, and standard excluded segments of rule-based segments. Unreferenced leftovers are not read or
// restored. Removed (non-ACTIVE) entities keep their stored conditions but are not served, so they reference nothing.
func referencedSegmentNames(flags []dtos.SplitDTO, rbs []dtos.RuleBasedSegmentDTO) []string {
	referenced := map[string]bool{}
	for _, f := range flags {
		if f.Status != statusActive {
			continue
		}
		for _, c := range f.Conditions {
			addMatcherReferences(referenced, c.MatcherGroup.Matchers)
		}
	}
	for _, rb := range rbs {
		if rb.Status != statusActive {
			continue
		}
		for _, c := range rb.Conditions {
			addMatcherReferences(referenced, c.MatcherGroup.Matchers)
		}
		for _, ex := range rb.Excluded.Segments {
			if ex.Type == dtos.TypeStandard {
				referenced[ex.Name] = true
			}
		}
	}
	out := make([]string, 0, len(referenced))
	for name := range referenced {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// addMatcherReferences marks the segments named by the user-defined segment matchers. An IN_RULE_BASED_SEGMENT matcher
// reuses the same field for a rule-based segment name, which is not a segment and has no cursor.
func addMatcherReferences(referenced map[string]bool, matchers []dtos.MatcherDTO) {
	for _, m := range matchers {
		if m.MatcherType == constants.MatcherTypeInRuleBasedSegment {
			continue
		}
		if m.UserDefinedSegment != nil {
			referenced[m.UserDefinedSegment.SegmentName] = true
		}
	}
}

// resolveBothSets drops the stale side of a key present in both sets, which a writer moving it between two ZSCANs can
// cause. The higher change number wins; a tie is an add (add wins, the same rule as the writer script). The sink
// still rejects a key left in both sets, so the reader must resolve every one.
func resolveBothSets(active, removed map[string]int64) {
	for key, removedAt := range removed {
		activeAt, both := active[key]
		if !both {
			continue
		}
		if removedAt > activeAt {
			delete(active, key)
		} else {
			delete(removed, key)
		}
	}
}

func flagChangeNumber(data []byte) (int64, error) {
	var d dtos.SplitDTO
	err := json.Unmarshal(data, &d)
	return d.ChangeNumber, err
}

func rbsChangeNumber(data []byte) (int64, error) {
	var d dtos.RuleBasedSegmentDTO
	err := json.Unmarshal(data, &d)
	return d.ChangeNumber, err
}

// readEntities rebuilds flags or rule-based segments from the data hash, the index and the removed set. For a
// non-removed entity the JSON change number must equal the index score. Cross-read disagreements are errTorn.
func readEntities[T any](ctx context.Context, r *Reader, label, dataKey, indexKey, removedKey string,
	decode func([]byte, int64, bool) (T, error),
	changeNumberOf func([]byte) (int64, error),
	identity func(T) (string, string),
) ([]T, error) {
	data, err := readCall(ctx, r.retryPause, label+" data", func(c context.Context) (map[string]string, error) {
		return r.client.HGetAll(c, dataKey)
	})
	if err != nil {
		return nil, err
	}
	index, err := r.scanScores(ctx, indexKey, label+" index")
	if err != nil {
		return nil, err
	}
	removed, err := r.scanScores(ctx, removedKey, label+" removed")
	if err != nil {
		return nil, err
	}
	if len(data) != len(index) {
		return nil, tornf("%s data and index differ", label)
	}
	for name := range removed {
		if _, ok := index[name]; !ok {
			return nil, tornf("%s removed entry is not indexed", label)
		}
	}

	out := make([]T, 0, len(data))
	for _, name := range slices.Sorted(maps.Keys(data)) {
		cn, ok := index[name]
		if !ok {
			return nil, tornf("%s data has an entry missing from the index", label)
		}
		_, isRemoved := removed[name]
		raw := []byte(data[name])
		if !isRemoved {
			jsonCN, cnErr := changeNumberOf(raw)
			if cnErr != nil {
				return nil, corruptf("%s entry does not decode: %w", label, cnErr)
			}
			if jsonCN != cn {
				return nil, tornf("%s entry change number differs from its index score", label)
			}
		}
		entity, err := decode(raw, cn, isRemoved)
		if err != nil {
			return nil, corruptf("%s entry does not decode: %w", label, err)
		}
		entityName, status := identity(entity)
		if name == "" || entityName != name {
			return nil, corruptf("%s entry name does not match its key", label)
		}
		if !isRemoved && status != statusActive {
			// A flag removed and added back between the data read and the removed scan looks like this: torn, not corrupt.
			return nil, tornf("%s entry is not removed but its status is not ACTIVE", label)
		}
		out = append(out, entity)
	}
	return out, nil
}

// scanScores reads a sorted set with ZSCAN in zscanCount pages. Members repeated across pages are collapsed.
// Non-integer scores are errCorrupt.
func (r *Reader) scanScores(ctx context.Context, key, label string) (map[string]int64, error) {
	type zscanPage struct {
		members []string
		next    uint64
	}
	out := map[string]int64{}
	seenCursors := map[uint64]bool{}
	var cursor uint64
	for {
		page, err := readCall(ctx, r.retryPause, label, func(c context.Context) (zscanPage, error) {
			members, next, err := r.client.ZScan(c, key, cursor, zscanCount)
			return zscanPage{members: members, next: next}, err
		})
		if err != nil {
			return nil, err
		}
		if len(page.members)%2 != 0 {
			return nil, corruptf("%s scan page has an odd number of values", label)
		}
		for i := 0; i < len(page.members); i += 2 {
			score, err := strconv.ParseFloat(page.members[i+1], 64)
			if err != nil || score != math.Trunc(score) || math.Abs(score) >= maxExactScore {
				return nil, corruptf("%s score is not an exact integer", label)
			}
			if score < 0 {
				return nil, corruptf("%s score is negative", label)
			}
			out[page.members[i]] = int64(score)
		}
		if page.next == 0 {
			return out, nil
		}
		if len(seenCursors) == 0 {
			// More than one page: size the map once from ZCARD instead of growing it page by page. A failed or odd
			// count only skips the optimization, it never fails the read.
			card, cerr := readCall(ctx, r.retryPause, label+" count", func(c context.Context) (int64, error) {
				return r.client.ZCard(c, key)
			})
			if cerr == nil && card > int64(len(out)) {
				sized := make(map[string]int64, min(card, maxPresize))
				maps.Copy(sized, out)
				out = sized
			}
		}
		if seenCursors[page.next] {
			return nil, corruptf("%s scan returned the cursor %d twice", label, page.next)
		}
		seenCursors[page.next] = true
		cursor = page.next
	}
}

// readCall runs one redis call, retrying transient errors up to readAttempts times. The n-th retry waits n * pause, so
// with readAttempts 3 the waits are pause and 2 * pause: at most 3 * pause (600 ms at the default 200 ms) per call.
// WRONGTYPE is corrupt and not retried. A connection error or a cancelled caller context is ErrUnreachable. Only a
// spent restore budget is corrupt: any error once the budget (a DeadlineExceeded caller context) has expired, or a
// retry pause it cuts short, because the read was too slow.
func readCall[T any](ctx context.Context, pause time.Duration, what string, call func(context.Context) (T, error)) (T, error) {
	var zero T
	for attempt := 1; ; attempt++ {
		out, err := callWithRetry(ctx, readCallTimeout, call)
		if err == nil {
			return out, nil
		}
		if strings.HasPrefix(err.Error(), "WRONGTYPE") {
			return zero, corruptf("%s has the wrong redis type", what)
		}
		if !isTransient(err) || attempt >= readAttempts || ctx.Err() != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return zero, budgetf("while reading %s", what)
			}
			return zero, fmt.Errorf("%w: reading %s: %w", ErrUnreachable, what, err)
		}
		timer := time.NewTimer(time.Duration(attempt) * pause)
		select {
		case <-ctx.Done():
			timer.Stop()
			if errors.Is(ctx.Err(), context.Canceled) {
				return zero, fmt.Errorf("%w: reading %s: %w", ErrUnreachable, what, ctx.Err())
			}
			return zero, budgetf("while reading %s", what)
		case <-timer.C:
		}
	}
}

// callWithRetry runs call under a fresh deadline and retries once on timeout while ctx is still live.
func callWithRetry[T any](ctx context.Context, timeout time.Duration, call func(context.Context) (T, error)) (T, error) {
	attempt := func() (T, error) {
		callCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return call(callCtx)
	}
	out, err := attempt()
	if err != nil && isTimeout(err) && ctx.Err() == nil {
		return attempt()
	}
	return out, err
}

// isTimeout reports whether err is a context deadline or a network timeout.
func isTimeout(err error) bool {
	var netErr net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout())
}

// transientReplyPrefixes are redis error replies a retry can clear. go-redis v9.7.3 exports no helper for them, so
// they are matched on the reply text of a goredis.Error.
var transientReplyPrefixes = []string{"LOADING", "BUSY", "READONLY", "TRYAGAIN", "MASTERDOWN", "CLUSTERDOWN", "MOVED", "ASK"}

// poolTimeoutMsg is go-redis's pool wait timeout (internal/pool.ErrPoolTimeout). It is unexported, so it is matched
// by its exact text.
const poolTimeoutMsg = "redis: connection pool timeout"

// isTransient reports whether a retry can clear err: a connection reset, refused, broken or timed out, an EOF, a
// transient redis reply (LOADING, BUSY, READONLY, TRYAGAIN, MASTERDOWN, CLUSTERDOWN, MOVED, ASK) or a pool wait
// timeout. Auth and type errors (NOAUTH, NOPERM, WRONGTYPE) are not transient. Typed checks run first; the text
// matches are a fallback for errors that carry no type.
func isTransient(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	// context.DeadlineExceeded also satisfies net.Error. It is not transient here: callWithRetry already retries a
	// per call deadline once, and a second retry layer would multiply the calls.
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() && !errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && (opErr.Op == "dial" || opErr.Op == "read" || opErr.Op == "write") {
		return true
	}
	var replyErr goredis.Error
	if errors.As(err, &replyErr) && hasTransientReplyPrefix(replyErr.Error()) {
		return true
	}
	msg := err.Error()
	if msg == poolTimeoutMsg {
		return true
	}
	for _, s := range []string{"connection reset", "connection refused", "broken pipe", "i/o timeout", "LOADING", "TRYAGAIN"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return msg == "EOF" || strings.HasSuffix(msg, ": EOF") || strings.HasPrefix(msg, "MOVED ") || strings.HasPrefix(msg, "ASK ")
}

// hasTransientReplyPrefix reports whether a redis reply starts with one of the transient reply words.
func hasTransientReplyPrefix(reply string) bool {
	for _, p := range transientReplyPrefixes {
		if strings.HasPrefix(reply, p+" ") {
			return true
		}
	}
	return false
}

// optionalCursor returns the stored cursor, or noCursor when the field is absent.
func optionalCursor(meta map[string]string, field string) (int64, error) {
	if _, ok := meta[field]; !ok {
		return noCursor, nil
	}
	return storedCursorOf(meta, field)
}

// storedCursorOf parses a cursor field of meta. The caller decides whether an error corrupts the whole state or one
// segment.
func storedCursorOf(meta map[string]string, field string) (int64, error) {
	raw, ok := meta[field]
	if !ok {
		return 0, corruptf("cursor %s is missing", field)
	}
	cursor, err := ParseCursor(raw)
	if err != nil {
		return 0, corruptf("cursor %s does not parse: value %q is not an integer", field, truncateForLog(raw))
	}
	if cursor < noCursor {
		return 0, corruptf("cursor %s is below the no-cursor value", field)
	}
	return cursor, nil
}

// truncateForLog caps a raw stored value before it is embedded in a log-bound reason.
// It cuts by bytes, so a multi-byte rune at the cut may be split; that is acceptable for logs.
func truncateForLog(s string) string {
	if len(s) <= 32 {
		return s
	}
	return s[:32] + "..."
}

// tornf is corruptf for a cross-key disagreement that a retry may clear (see errTorn).
func tornf(format string, args ...any) error {
	return tornError{corruptf(format, args...)}
}

// tornError is errCorrupt that also matches errTorn, with the same message.
type tornError struct{ error }

func (e tornError) Unwrap() error        { return e.error }
func (e tornError) Is(target error) bool { return target == errTorn }

func budgetf(format string, args ...any) error {
	return fmt.Errorf("%w: %w: "+format, append([]any{errCorrupt, ErrBudgetExhausted}, args...)...)
}

func corruptf(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{errCorrupt}, args...)...)
}
