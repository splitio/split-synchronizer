package redisstate

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/splitio/go-split-commons/v10/dtos"
)

// SegmentState is the full state of one segment as stored by the proxy
type SegmentState struct {
	// Name is the segment name
	Name string
	// Active maps each key in the segment to its change number
	Active map[string]int64
	// Removed maps each removed key (tombstone) to its change number
	Removed map[string]int64
	// ChangeNumber is the segment change number
	ChangeNumber int64
}

// Source gives the Writer access to the proxy's complete current state, wherever it is held (an in-memory store filled
// from the Split cloud, or any other store). The Writer assumes nothing about the backing store. After a Stop, a resync
// ends at its next retried call (Source or Redis) once the drain deadline has passed.
// Implementations must read the cursor no later than the data it returns. Cursor-behind-data is safe as resync input,
// but for segments it denotes an uncommitted write: boot rejects scores above the cursor until the writer commits it.
type Source interface {
	Flags() ([]dtos.SplitDTO, int64, error)                        // all flags incl. ARCHIVED, and the flag cursor
	RuleBasedSegments() ([]dtos.RuleBasedSegmentDTO, int64, error) // same for rule-based segments
	Segments(visit func(SegmentState) error) error                 // one segment at a time; Redis segments it does not list are kept
}

// missingCursor is the stored cursor assumed for a segment that Redis does not know or whose cursor is unparsable
const missingCursor = int64(-2)

// maxPurgeIterations bounds the expiry purge loop per key set so it cannot spin forever
const maxPurgeIterations = 10000

// resync rewrites the full local state into Redis: meta check, flags, rule-based segments, then segments one by one.
// A segment that Redis holds and the source does not list is left alone: its cursor measures membership progress, not
// deletion, and an orphan only costs Redis memory because a boot restores only the segments a flag or rule-based
// segment references. Only an explicit fenced Reset clears segments.
// The worker holds no mutex while it runs; every Source and client call goes through retry.
func (w *Writer) resync(source Source) error {
	epoch := w.overflowEpochOf()
	w.resyncPass, w.skipsSeen = true, false
	defer func() { w.resyncPass = false }()
	fields, err := w.readMeta()
	if err != nil {
		return fmt.Errorf("reading meta: %w", err)
	}
	if fp, ok := fields[FingerprintField]; ok && fp != w.fingerprint {
		w.enterMismatch()
		return ErrEnvironmentMismatch
	}

	var flags []dtos.SplitDTO
	var flagsCn int64
	err = w.retry("source flags read", func() error {
		var e error
		flags, flagsCn, e = source.Flags()
		if e != nil {
			w.logger.Error(fmt.Sprintf("redis state: reading the flags from the local state failed, retrying: %v", e))
		}
		return e
	})
	if err != nil {
		return fmt.Errorf("reading flags from source: %w", err)
	}
	storedFlags, err := w.readHash(w.keys.Unprefixed().FlagData())
	if err != nil {
		return fmt.Errorf("reading stored flags: %w", err)
	}
	var gone []dtos.SplitDTO
	var goneSkipped []string
	if !sourceEmpty(len(flags), flagsCn) {
		var newer int
		gone, goneSkipped, newer, err = w.unlistedFlags(storedFlags, flags, flagsCn)
		if err != nil {
			return fmt.Errorf("reading flag index scores: %w", err)
		}
		w.logNewerThanCursor("flags", newer, flagsCn)
	} else {
		w.logSkippedRemovals("flags", len(storedFlags))
	}
	all, removals := withRemovals(flags, gone)
	ents, skipped := w.flagEntities(all, removals)
	skipped = append(skipped, goneSkipped...)
	flagField := w.keys.FlagCursorField()
	released := w.releaseGroup(flagField)
	refused, err := w.writeEntities("flag resync", FlagScript, w.keys.FlagScriptKeys(), flagField, ents, flagsCn, skipped)
	if err != nil {
		w.restoreGroup(flagField, released)
		return fmt.Errorf("writing flags: %w", err)
	}
	w.recordResyncCursor(flagField, fields, flagsCn, refused)

	var rbs []dtos.RuleBasedSegmentDTO
	var rbsCn int64
	err = w.retry("source rule-based segments read", func() error {
		var e error
		rbs, rbsCn, e = source.RuleBasedSegments()
		if e != nil {
			w.logger.Error(fmt.Sprintf("redis state: reading the rule-based segments from the local state failed, retrying: %v", e))
		}
		return e
	})
	if err != nil {
		return fmt.Errorf("reading rule-based segments from source: %w", err)
	}
	storedRBS, err := w.readHash(w.keys.Unprefixed().RuleBasedSegmentData())
	if err != nil {
		return fmt.Errorf("reading stored rule-based segments: %w", err)
	}
	var goneRBS []dtos.RuleBasedSegmentDTO
	var goneRBSSkipped []string
	if !sourceEmpty(len(rbs), rbsCn) {
		var newer int
		goneRBS, goneRBSSkipped, newer, err = w.unlistedRuleBasedSegments(storedRBS, rbs, rbsCn)
		if err != nil {
			return fmt.Errorf("reading rule-based segment index scores: %w", err)
		}
		w.logNewerThanCursor("rule-based segments", newer, rbsCn)
	} else {
		w.logSkippedRemovals("rule-based segments", len(storedRBS))
	}
	allRBS, rbsRemovals := withRemovals(rbs, goneRBS)
	rbsEnts, rbsSkipped := w.rbsEntities(allRBS, rbsRemovals)
	rbsSkipped = append(rbsSkipped, goneRBSSkipped...)
	rbsField := w.keys.RuleBasedSegmentCursorField()
	releasedRBS := w.releaseGroup(rbsField)
	refusedRBS, err := w.writeEntities("rule-based segment resync", RuleBasedSegmentScript, w.keys.RuleBasedSegmentScriptKeys(), rbsField, rbsEnts, rbsCn, rbsSkipped)
	if err != nil {
		w.restoreGroup(rbsField, releasedRBS)
		return fmt.Errorf("writing rule-based segments: %w", err)
	}
	w.recordResyncCursor(rbsField, fields, rbsCn, refusedRBS)

	if err := w.resyncSegments(source, fields); err != nil {
		return fmt.Errorf("resyncing segments: %w", err)
	}
	w.clearOverflowIfUnchanged(epoch)
	return nil
}

// sourceEmpty reports a source that holds nothing yet (no entities and no change number). Such a source is not evidence
// that the entities Redis holds were removed, so the pass deletes nothing in that group.
func sourceEmpty(n int, cn int64) bool {
	return n == 0 && cn <= 0
}

// recordResyncCursor certifies the cursor only after a clean entity resync. The script may have retained a higher valid
// pre-read Redis cursor, so the next live expectation is the maximum of that value and the source cursor. A skipped or
// refused pass proves nothing about the stored cursor and keeps its existing frozen state.
func (w *Writer) recordResyncCursor(cursorField string, fields map[string]string, sourceCursor int64, refused bool) {
	g := w.freezeOf(cursorField)
	if refused || g.whole || len(g.names) > 0 {
		stored := storedCursor(fields, cursorField)
		if g.hasLast && stored >= 0 {
			g.last = max(g.last, stored)
		}
		return
	}
	cursor := max(sourceCursor, storedCursor(fields, cursorField))
	if cursor < 0 {
		g.hasLast = false
		return
	}
	g.last, g.hasLast = cursor, true
}

// overflowEpochOf returns the overflow epoch under mtx
func (w *Writer) overflowEpochOf() uint64 {
	w.mtx.Lock()
	defer w.mtx.Unlock()
	return w.overflowEpoch
}

// overflowFrozen reports whether an overflow freezes the cursors of the worker's writes. A resync pass rewrites
// the groups with source cursors, so the overflow does not freeze that pass.
func (w *Writer) overflowFrozen() bool {
	if w.resyncPass {
		return false
	}
	w.mtx.Lock()
	defer w.mtx.Unlock()
	return w.overflow
}

// clearOverflowIfUnchanged ends the overflow freeze after a resync with a source completed with no skip in any group,
// and no overflow happened since the resync started. A skip keeps the overflow, so the frozen groups stay frozen.
func (w *Writer) clearOverflowIfUnchanged(epoch uint64) {
	if w.skipsSeen || w.purgeRepairPending {
		return
	}
	w.mtx.Lock()
	defer w.mtx.Unlock()
	if w.overflowEpoch == epoch {
		w.overflow = false
		w.degraded = false
		w.degradedReason = ""
		w.degradedClass = ""
	}
}

// clearPurgeRepairDegraded clears the refusal retained through a repair resync only after its purge recheck succeeds.
// An overflow that survived the repair keeps the writer degraded and schedules the resync that ends the overflow.
// A skip in the repair resync (an invalid segment name) keeps it degraded until a resync completes with no skip.
func (w *Writer) clearPurgeRepairDegraded() {
	w.mtx.Lock()
	defer w.mtx.Unlock()
	if w.overflow {
		w.scheduleResyncLocked()
		return
	}
	if w.skipsSeen {
		return
	}
	w.degraded = false
	w.degradedReason = ""
	w.degradedClass = ""
}

// readMeta reads the meta hash once per resync. Errors are retried like a failed script call. A WRONGTYPE reply means
// a foreign key sits at the meta name: it is permanent, so it is not retried, but it counts as a failed round and
// LastError names it, so the stopped mirror is visible in Status and not only in the log.
func (w *Writer) readMeta() (map[string]string, error) {
	fields, raw, err := w.readHashRaw(w.keys.MetaUnprefixed())
	if err != nil && raw != nil && errHead(raw.Error()) == "WRONGTYPE" {
		w.recordMetaWrongType(raw)
	}
	return fields, err
}

// readHash reads a whole hash by its unprefixed name. Errors are retried like a failed script call.
func (w *Writer) readHash(key string) (map[string]string, error) {
	fields, _, err := w.readHashRaw(key)
	return fields, err
}

// readHashRaw is readHash that also returns the last Redis error unwrapped, so a caller can look at the reply text.
func (w *Writer) readHashRaw(key string) (map[string]string, error, error) {
	if err := w.readOnlyGate("redis hash read"); err != nil {
		return nil, nil, err
	}
	var fields map[string]string
	var raw error
	err := w.retry("redis hash read", func() error {
		f, e := w.client.HGetAll(key)
		raw = e
		if e == nil {
			fields = f
			w.recordSuccess()
		}
		return e
	})
	return fields, raw, err
}

// withRemovals appends the entities the source does not list and marks them removed, so the script tombstones them
func withRemovals[T any](listed, gone []T) ([]T, []bool) {
	all := make([]T, 0, len(listed)+len(gone))
	all = append(all, listed...)
	all = append(all, gone...)
	removals := make([]bool, len(all))
	for i := len(listed); i < len(all); i++ {
		removals[i] = true
	}
	return all, removals
}

// logSkippedRemovals says that an empty source left count stored entities of a group in Redis. An empty source is not
// evidence that they were removed, so nothing is tombstoned or deleted.
func (w *Writer) logSkippedRemovals(group string, count int) {
	if count > 0 {
		w.logger.Info(fmt.Sprintf("redis state: the local state lists no %s, %d stored %s are kept in Redis", group, count, group))
	}
}

// logNewerThanCursor says that count stored entities of a group were left unchanged because their change number is above
// the source cursor: another writer, ahead of this source, wrote them.
func (w *Writer) logNewerThanCursor(group string, count int, cursor int64) {
	if count > 0 {
		w.logger.Info(fmt.Sprintf("redis state: %d stored %s are newer than the source cursor %d, they are left unchanged in Redis", count, group, cursor))
	}
}

// unlistedFlags returns the stored flags the source does not list. Each gets the source cursor as change number:
// the removal happened at or before it, and a tombstone scored at a lower stored change number would be
// missed by a client that already holds a newer one. A stored flag above the cursor was written by a writer that is
// ahead of this source, so it is not returned and only counted (newer): the script applies a removal at an equal change
// number, so a tombstone would delete a live flag. An unreadable JSON, or a change number that differs from the index
// score, is returned as a skip, so the cursor does not pass it and nothing is repaired automatically.
func (w *Writer) unlistedFlags(stored map[string]string, listed []dtos.SplitDTO, cursor int64) (out []dtos.SplitDTO, skipped []string, newer int, err error) {
	in := make(map[string]bool, len(listed))
	for _, d := range listed {
		in[d.Name] = true
	}
	names := unlistedNames(stored, in)
	scores, err := w.indexScores(w.keys.FlagIndex(), names)
	if err != nil {
		return nil, nil, 0, err
	}
	for _, name := range names {
		raw := stored[name]
		var d dtos.SplitDTO
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			w.logger.Error(fmt.Sprintf("redis state: stored flag %q has unreadable JSON, its removal is not written", name))
			skipped = append(skipped, name)
			continue
		}
		if score, found := scores[name]; found && score != float64(d.ChangeNumber) {
			w.logger.Error(fmt.Sprintf("redis state: stored flag %q has a change number that differs from its index score, its removal is not written", name))
			skipped = append(skipped, name)
			continue
		}
		if d.ChangeNumber > cursor {
			newer++
			continue
		}
		d.Name = name
		d.ChangeNumber = cursor
		out = append(out, d)
	}
	return out, skipped, newer, nil
}

// indexScores returns the scores the index sorted set key holds for names, ChunkSize names per round trip. Errors are
// retried like a failed hash read.
func (w *Writer) indexScores(key string, names []string) (map[string]float64, error) {
	scores := make(map[string]float64, len(names))
	for len(names) > 0 {
		part := names[:min(len(names), w.opts.ChunkSize)]
		names = names[len(part):]
		if err := w.readOnlyGate("redis score read"); err != nil {
			return nil, err
		}
		err := w.retry("redis score read", func() error {
			found, e := w.scores.ZScores(key, part)
			if e == nil {
				maps.Copy(scores, found)
				w.recordSuccess()
			}
			return e
		})
		if err != nil {
			return nil, err
		}
	}
	return scores, nil
}

// unlistedNames returns the names of stored that are not listed
func unlistedNames(stored map[string]string, listed map[string]bool) []string {
	names := make([]string, 0)
	for name := range stored {
		if !listed[name] {
			names = append(names, name)
		}
	}
	return names
}

// unlistedRuleBasedSegments is unlistedFlags for rule-based segments
func (w *Writer) unlistedRuleBasedSegments(stored map[string]string, listed []dtos.RuleBasedSegmentDTO, cursor int64) (out []dtos.RuleBasedSegmentDTO, skipped []string, newer int, err error) {
	in := make(map[string]bool, len(listed))
	for _, d := range listed {
		in[d.Name] = true
	}
	names := unlistedNames(stored, in)
	scores, err := w.indexScores(w.keys.RuleBasedSegmentIndex(), names)
	if err != nil {
		return nil, nil, 0, err
	}
	for _, name := range names {
		raw := stored[name]
		var d dtos.RuleBasedSegmentDTO
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			w.logger.Error(fmt.Sprintf("redis state: stored rule-based segment %q has unreadable JSON, its removal is not written", name))
			skipped = append(skipped, name)
			continue
		}
		if score, found := scores[name]; found && score != float64(d.ChangeNumber) {
			w.logger.Error(fmt.Sprintf("redis state: stored rule-based segment %q has a change number that differs from its index score, its removal is not written", name))
			skipped = append(skipped, name)
			continue
		}
		if d.ChangeNumber > cursor {
			newer++
			continue
		}
		d.Name = name
		d.ChangeNumber = cursor
		out = append(out, d)
	}
	return out, skipped, newer, nil
}

// resyncSegments streams the segments from the source. A segment whose stored cursor is already at or above the
// source cursor is skipped. The first error from writing a segment stops the stream and is returned.
func (w *Writer) resyncSegments(source Source, fields map[string]string) error {
	var fatal error
	ahead := map[string]struct{}{}
	defer func() {
		if len(ahead) > 0 {
			w.logger.Info(fmt.Sprintf("redis state: %d segments are ahead in Redis of the local state, they are left unchanged", len(ahead)))
		}
	}()
	err := w.retry("source segments read", func() error {
		e := source.Segments(func(s SegmentState) error {
			if fatal != nil {
				return fatal
			}
			if segmentAhead(s, w.keys.SegmentCursorField(s.Name), fields) {
				ahead[s.Name] = struct{}{}
			}
			fatal = w.resyncSegment(s, fields)
			return fatal
		})
		if fatal != nil {
			return nil
		}
		if e != nil {
			w.logger.Error(fmt.Sprintf("redis state: reading the segments from the local state failed, retrying: %v", e))
		}
		return e
	})
	if fatal != nil {
		return fatal
	}
	return err
}

// invalidSegmentNameReason is the degradation reason of a segment the source lists with a name Redis cannot key
const invalidSegmentNameReason = "a segment name is invalid, the segment is not resynced"

// resyncSegment writes one segment unless Redis already holds it up to its change number, with a matching key
// count.
func (w *Writer) resyncSegment(s SegmentState, fields map[string]string) error {
	if !validSegmentName(s.Name) {
		w.reject(fmt.Sprintf("redis state: segment name %q contains glob characters or is empty, not resynced", s.Name))
		w.skipsSeen = true
		w.mtx.Lock()
		if w.purgeRepairPending {
			// the purge refusal is what the recheck after this pass decides; the invalid name is the cause that remains
			w.degradedReason, w.degradedClass = invalidSegmentNameReason, errorClassUnknown
		}
		w.markDegradedLocked(invalidSegmentNameReason, errorClassUnknown)
		w.mtx.Unlock()
		return nil
	}
	field := w.keys.SegmentCursorField(s.Name)
	released := w.releaseGroup(field)
	frozen := released.whole || len(released.names) > 0
	ahead := segmentAhead(s, field, fields)
	err := w.syncSegment(s, field, fields, frozen)
	if err == nil && ahead && frozen {
		// the lost live write is not repaired, so the freeze stays until a source that caught up repairs it, and the
		// pass must not clear the overflow state
		w.restoreGroup(field, released)
		w.skipsSeen = true
		g := w.freezeOf(field)
		g.ahead, g.aheadOf = true, storedCursor(fields, field)
		w.logger.Warning(fmt.Sprintf("redis state: segment %q stays frozen, Redis cursor %d is ahead of the source cursor %d; the writer stays degraded until a live write reaches that cursor and a resync repairs it", s.Name, storedCursor(fields, field), s.ChangeNumber))
	}
	if err == nil {
		if !w.freezeOf(field).whole {
			// a retry of the stream sees this segment as current and only checks it, instead of rewriting it. A
			// higher cursor that Redis holds is kept: lowering it to the source value would let the retry rewrite.
			fields[field] = strconv.FormatInt(max(s.ChangeNumber, storedCursor(fields, field)), 10)
		}
	} else {
		w.restoreGroup(field, released)
		// the rewrite may have stopped half way, so the stored data is not the source state. Freeze the whole group
		// and forget the last cursor: a live change before the next resync must send no cursor, neither its own nor a stale one.
		g := w.freezeOf(field)
		g.freezeWhole()
		g.hasLast = false
	}
	return err
}

// segmentAhead reports that Redis holds the segment strictly above the source cursor (a faster writer, or this source is
// behind). Every repair would replace newer state with older local state, so none runs, frozen group or not.
func segmentAhead(s SegmentState, field string, fields map[string]string) bool {
	return storedCursor(fields, field) > s.ChangeNumber
}

// syncSegment is the body of resyncSegment. A segment Redis holds above the source cursor is left alone. A segment whose group a dropped write froze is rewritten even when Redis
// looks current, because the lost change may have swapped keys without changing the count. Every rewrite starts with
// the repair call: the write only adds keys, so the keys Redis holds beyond the source (removed in the cloud while the
// proxy was down) are deleted first, and the cursor is reset to -1 in the same call so no restart sees a current
// cursor over a partial segment.
func (w *Writer) syncSegment(s SegmentState, field string, fields map[string]string, frozen bool) error {
	if segmentAhead(s, field, fields) {
		w.recordStoredCursor(field, fields)
		return nil
	}
	if !frozen && storedCursor(fields, field) >= s.ChangeNumber {
		intact, err := w.segmentIntact(s)
		if err != nil {
			return fmt.Errorf("checking segment %q: %w", s.Name, err)
		}
		if intact {
			w.recordStoredCursor(field, fields)
			return nil
		}
		w.logger.Warning(fmt.Sprintf("redis state: segment %s has a current cursor but a different key count in Redis, rewriting it", s.Name))
	}
	if err := w.deleteSegmentKeys(s.Name); err != nil {
		return fmt.Errorf("deleting keys of segment %q: %w", s.Name, err)
	}
	_, err := w.writeSegment(s.Name, toSegmentKeys(s.Active), toSegmentKeys(s.Removed), s.ChangeNumber, false)
	if err != nil {
		return fmt.Errorf("writing segment %q: %w", s.Name, err)
	}
	return nil
}

// recordStoredCursor retains the cursor Redis actually acknowledged for an intact segment.
// Missing or invalid cursors must not manufacture a lost-write expectation.
func (w *Writer) recordStoredCursor(field string, fields map[string]string) {
	stored := storedCursor(fields, field)
	if stored < 0 {
		return
	}
	g := w.freezeOf(field)
	g.last, g.hasLast = stored, true
}

// storedCursor parses only the decimal integer grammar accepted by the Lua isint guard; anything else means missingCursor.
func storedCursor(fields map[string]string, field string) int64 {
	raw := fields[field]
	digits := strings.TrimPrefix(raw, "-")
	if digits == "" || len(digits) > maxIntDigits {
		return missingCursor
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return missingCursor
		}
	}
	v, err := ParseCursor(raw)
	if err != nil {
		return missingCursor
	}
	return v
}

// toSegmentKeys converts a key map into a list sorted by key, so the calls are deterministic
func toSegmentKeys(m map[string]int64) []segmentKey {
	out := make([]segmentKey, 0, len(m))
	for k, cn := range m {
		out = append(out, segmentKey{key: k, cn: cn})
	}
	slices.SortFunc(out, func(a, b segmentKey) int { return strings.Compare(a.key, b.key) })
	return out
}

// segmentIntact reports whether Redis registers the segment and holds as many active keys and tombstones as the local state
func (w *Writer) segmentIntact(s SegmentState) (bool, error) {
	intact := false
	err := w.retry("segment check", func() error {
		e := w.client.Eval(SegmentCheckScript, w.keys.SegmentKeys(s.Name), len(s.Active), s.Name, len(s.Removed))
		if ErrorHasMarker(e, countMismatchMarker) {
			return nil
		}
		if e == nil {
			intact = true
		}
		return e
	})
	if errors.Is(err, errChunkRejected) {
		return false, nil
	}
	return intact, err
}

// purgeBatch returns the entries removed per PurgeScript call (Options.PurgeBatch, validated by NewWriter)
func (w *Writer) purgeBatch() int64 {
	return int64(w.opts.PurgeBatch)
}

// purge removes the expired removal markers of the flag and rule-based segment removal indexes. Segment tombstones are
// never purged: a boot from Redis must see every removal Bolt still serves, at the cost of Redis memory that grows
// with removals. Each index is purged in PurgeScript calls of at most PurgeBatch entries, repeated while a call removed
// a full batch. It checks stopped() between calls and returns errStopped when the writer stops first. A fingerprint
// mismatch returns ErrEnvironmentMismatch and deletes nothing. It does not need a Source.
func (w *Writer) purge() error {
	batch := w.purgeBatch()
	retention := w.opts.Retention.Milliseconds()
	type target struct {
		label   string
		keys    []string
		hasData string
	}
	targets := []target{{"flags", w.keys.FlagScriptKeys(), "1"}, {"rule-based segments", w.keys.RuleBasedSegmentScriptKeys(), "1"}}
	for _, t := range targets {
		for iter := 1; ; iter++ {
			if w.stopped() {
				return errStopped
			}
			if iter > maxPurgeIterations {
				w.logger.Warning(fmt.Sprintf("redis state: expiry purge still had rows after %d batches, stopping until the next purge or start", maxPurgeIterations))
				break
			}
			err := w.retry("expiry purge", func() error {
				err := w.writeEval(PurgeScript, slices.Concat(t.keys, []string{w.keys.PurgeLast(), w.keys.Lease()}), w.fingerprint, retention, batch, t.hasData, w.opts.Owner, w.opts.Token)
				if err != nil && errHead(err.Error()) == PurgeInvalidMarker {
					// Keep the Redis error first so retry's exact-head classification still sees the marker.
					return fmt.Errorf("%w: purging %s", err, t.label)
				}
				return err
			})
			if err != nil {
				return err
			}
			removed, err := w.purgeLastCount()
			if errors.Is(err, errPurgeCountInvalid) {
				w.recordPurgeCountInvalid(errPurgeCountInvalid)
			}
			if err != nil {
				return err
			}
			if removed < batch {
				break
			}
		}
	}
	return nil
}

// startupPurge is the expiry pass at writer start and every purgeInterval: meta gives the fingerprint check, then purge.
// A purge that fails is logged and reruns at the next purge or start. A transient drop also requests a resync so the
// writer can clear degradation after Redis recovers. It returns errStopped so the worker exits.
func (w *Writer) startupPurge() error {
	fields, err := w.readMeta()
	if err != nil {
		if errors.Is(err, errDropped) {
			w.RequestResync()
		}
		// READONLY is already logged by enterReadOnly, as in the purge branch below
		if !errors.Is(err, errReadOnly) {
			w.logger.Error(fmt.Sprintf("redis state: reading meta for the expiry purge failed, it reruns at the next purge or start: %v", err))
		}
		return nil
	}
	if fp, ok := fields[FingerprintField]; ok && fp != w.fingerprint {
		w.enterMismatch()
		return ErrEnvironmentMismatch
	}
	err = w.purge()
	if errors.Is(err, errChunkRejected) && errorChainHasHead(err, PurgeInvalidMarker) {
		// The purge cannot pass its invalid row. Rebuild from Source on the bounded slow schedule instead of spinning,
		// then recheck the orphan before allowing the clean resync to clear degradation.
		w.purgeRepairPending = true
		w.armSlowResync()
	} else if err == nil {
		w.purgeRepairPending = false
	}
	if errors.Is(err, errDropped) {
		w.RequestResync()
	}
	switch {
	case errors.Is(err, errStopped):
		w.logger.Info("redis state: expiry purge cut short by Stop, it reruns at the next purge or start")
		return err
	case err != nil && !errors.Is(err, ErrFenced) && !errors.Is(err, errReadOnly):
		w.logger.Error(fmt.Sprintf("redis state: the expiry purge stopped early, it reruns at the next purge or start: %v", err))
	}
	return nil
}

var errPurgeCountInvalid = errors.New("redis state: reading the purge count: invalid cursor")

// purgeLastCount returns the count of the last PurgeScript call. It retries GET failures, but a deterministic parse
// refusal is terminal and sanitized because ParseCursor includes the corrupt value in its error text. It has no status
// side effects: the purge loop records errPurgeCountInvalid once, when it receives that error.
func (w *Writer) purgeLastCount() (int64, error) {
	var raw string
	err := w.retry("purge count read", func() error {
		var e error
		raw, e = w.client.Get(w.keys.Unprefixed().PurgeLast())
		return e
	})
	if err != nil {
		return 0, err
	}
	n, err := ParseCursor(raw)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", errDropped, errPurgeCountInvalid)
	}
	return n, nil
}
