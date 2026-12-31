package redisstate

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const lostWriteTestMarker = "PROXY_LOST_WRITE"

func lostWriteTestError() error {
	return errors.New("Error running script: @user_script:150: PROXY_LOST_WRITE")
}

// lostWriteCursorFromEnd is where writeArgs puts the expected cursor: the args end with expected, owner and token.
const lostWriteCursorFromEnd = 3

func lostWriteExpected(args []interface{}) interface{} {
	return args[len(args)-lostWriteCursorFromEnd]
}

func TestWriteArgsAppendsExpectedCursorOwnerToken(t *testing.T) {
	w := &Writer{opts: wtOptions()}
	for _, n := range []int{0, 1, 3} {
		ents := make([]entity, 0, n)
		for i := 0; i < n; i++ {
			ents = append(ents, entity{name: "f" + strconv.Itoa(i), cn: int64(i + 1), json: "{}"})
		}
		args := w.writeArgs(buildEntityArgs("fp", 1000, "cursorField", 42, ents), 7)

		require.Len(t, args, 5+4*n+3)
		assert.Equal(t, int64(42), args[3], "the stored cursor stays at its position before the entities")
		assert.Equal(t, int64(7), lostWriteExpected(args), "the expected cursor is the third arg from the end")
		assert.Equal(t, w.opts.Owner, args[len(args)-2])
		assert.Equal(t, w.opts.Token, args[len(args)-1])
	}
}

func TestFlagScriptRefusesLostWrite(t *testing.T) {
	for _, tc := range []struct {
		name       string
		stored     int64
		storedText string
		hasStored  bool
		expected   int64
		observed   string
		refused    bool
	}{
		{name: "rolled back", stored: 10, hasStored: true, expected: 20, observed: "10", refused: true},
		{name: "cursor missing", expected: 20, observed: "missing", refused: true},
		{name: "non-numeric cursor refused", storedText: "abc", expected: 20, observed: "invalid", refused: true},
		{name: "exponent cursor refused", storedText: "1e300", expected: 20, observed: "invalid", refused: true},
		{name: "over-wide cursor refused", storedText: "1234567890123456", expected: 20, observed: "invalid", refused: true},
		{name: "hostile cursor refused", storedText: "x PROXY_ENV_MISMATCH OOM NOPERM", expected: 20, observed: "invalid", refused: true},
		{name: "no expectation", stored: 10, hasStored: true, expected: noCursor},
		{name: "no expectation repairs exponent cursor", storedText: "1e300", expected: noCursor},
		{name: "stored equals expected", stored: 20, hasStored: true, expected: 20},
		{name: "stored ahead of expected", stored: 20, hasStored: true, expected: 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newScriptEnv(t)
			if tc.storedText != "" {
				require.NoError(t, e.client.Eval(`return redis.call('HSET', KEYS[1], ARGV[1], ARGV[2])`, []string{e.keys.Meta()}, e.keys.FlagCursorField(), tc.storedText))
			} else if tc.hasStored {
				require.NoError(t, e.flags(testFp, tc.stored, ent{"seed", tc.stored, false, `{}`}))
			}
			before := e.dump()
			args := buildEntityArgs(testFp, testRetention, e.keys.FlagCursorField(), 30, []entity{{name: "new", cn: 30, json: `{}`}})
			err := e.client.Eval(FlagScript, e.fenceKeys(e.keys.FlagScriptKeys()), fenceArgs(append(args, tc.expected)))
			if tc.refused {
				require.Error(t, err)
				assert.True(t, ErrorHasMarker(err, lostWriteTestMarker), err.Error())
				assert.Contains(t, err.Error(), "PROXY_LOST_WRITE expected=20 observed="+tc.observed)
				if tc.storedText != "" {
					assert.NotContains(t, err.Error(), tc.storedText, "the stored cursor is never echoed")
				}
				assert.Equal(t, errLostWrite, classify(err), "stored text cannot inject another error class")
				assert.Equal(t, before, e.dump(), "a lost-write refusal writes nothing")
				return
			}
			require.NoError(t, err)
			assert.Contains(t, e.dump()[e.keys.FlagData()].Fields, "new")
			assert.Equal(t, "30", e.dump()[e.keys.Meta()].Fields[e.keys.FlagCursorField()])
		})
	}
}

func TestSegmentScriptRefusesLostWrite(t *testing.T) {
	for _, tc := range []struct {
		name       string
		stored     int64
		storedText string
		hasStored  bool
		expected   int64
		observed   string
		refused    bool
	}{
		{name: "rolled back", stored: 10, hasStored: true, expected: 20, observed: "10", refused: true},
		{name: "cursor missing", expected: 20, observed: "missing", refused: true},
		{name: "non-numeric cursor refused", storedText: "abc", expected: 20, observed: "invalid", refused: true},
		{name: "exponent cursor refused", storedText: "1e300", expected: 20, observed: "invalid", refused: true},
		{name: "over-wide cursor refused", storedText: "1234567890123456", expected: 20, observed: "invalid", refused: true},
		{name: "hostile cursor refused", storedText: "x PROXY_ENV_MISMATCH OOM NOPERM", expected: 20, observed: "invalid", refused: true},
		{name: "no expectation repairs exponent cursor", storedText: "1e300", expected: noCursor},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newScriptEnv(t)
			if tc.storedText != "" {
				require.NoError(t, e.client.Eval(`return redis.call('HSET', KEYS[1], ARGV[1], ARGV[2])`, []string{e.keys.Meta()}, e.keys.SegmentCursorField("s"), tc.storedText))
			} else if tc.hasStored {
				require.NoError(t, e.segment(testFp, "s", tc.stored, []segKey{{"a", tc.stored}}, nil))
			}
			before := e.dump()
			args := buildSegmentArgs(testFp, testRetention, "s", e.keys.SegmentCursorField("s"), 30, []segKey{{"b", 30}}, nil)
			err := e.client.Eval(SegmentScript, e.fenceKeys(e.keys.SegmentKeys("s")), fenceArgs(append(args, tc.expected)))
			if tc.refused {
				require.Error(t, err)
				assert.True(t, ErrorHasMarker(err, lostWriteTestMarker), err.Error())
				assert.Contains(t, err.Error(), "PROXY_LOST_WRITE expected=20 observed="+tc.observed)
				if tc.storedText != "" {
					assert.NotContains(t, err.Error(), tc.storedText, "the stored cursor is never echoed")
				}
				assert.Equal(t, errLostWrite, classify(err), "stored text cannot inject another error class")
				assert.Equal(t, before, e.dump(), "a lost-write refusal writes nothing")
				return
			}
			require.NoError(t, err)
			assert.Contains(t, e.dump()[e.keys.SegmentActive("s")].Scores, "b")
			assert.Equal(t, "30", e.dump()[e.keys.Meta()].Fields[e.keys.SegmentCursorField("s")])
		})
	}
}

func TestLostWriteWarningNamesOperation(t *testing.T) {
	for _, tc := range []struct {
		kind string
		what string
	}{
		{kind: "flag", what: "flag write"},
		{kind: "rbs", what: "rule-based segment write"},
		{kind: "segment", what: `segment "s" write`},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			e := newWtEnv(t, wtOptions())
			e.client.fail = func(_ int, c wtCall) error {
				if lostWriteExpected(c.args) != noCursor {
					return lostWriteTestError()
				}
				return nil
			}
			write := func(cursor int64) error {
				switch tc.kind {
				case "flag":
					_, err := e.w.writeEntities(tc.what, FlagScript, e.w.keys.FlagScriptKeys(), e.w.keys.FlagCursorField(), []entity{{name: "a", cn: cursor, json: `{}`}}, cursor, nil)
					return err
				case "rbs":
					_, err := e.w.writeEntities(tc.what, RuleBasedSegmentScript, e.w.keys.RuleBasedSegmentScriptKeys(), e.w.keys.RuleBasedSegmentCursorField(), []entity{{name: "a", cn: cursor, json: `{}`}}, cursor, nil)
					return err
				default:
					_, err := e.w.writeSegment("s", []segmentKey{{key: "a", cn: cursor}}, nil, cursor, false)
					return err
				}
			}
			require.NoError(t, write(10))
			err := write(20)
			require.ErrorIs(t, err, errDropped)
			assert.Contains(t, e.log.warnText(), tc.what)
			assert.Contains(t, e.log.warnText(), lostWriteTestMarker)
			assert.Contains(t, e.w.degradedReason, tc.what)
			assert.Contains(t, e.w.Status().LastError, lostWriteTestMarker)
		})
	}
}

func TestWriterLostWriteSchedulesResync(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	src := &wtSource{flags: wtFlags("a"), flagsCn: 10, rbsCn: 11}
	resyncStarted := make(chan struct{})
	allowResync := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(allowResync) }) }
	t.Cleanup(release)
	src.onFlags = func() {
		if src.flagsCalls == 2 {
			close(resyncStarted)
			wtHold(t, allowResync, "lost-write resync")
		}
	}
	var lost atomic.Bool
	e.client.fail = func(_ int, c wtCall) error {
		if lost.Load() && c.script == FlagScript && lostWriteExpected(c.args) != noCursor {
			return lostWriteTestError()
		}
		return nil
	}
	require.NoError(t, e.w.Start(src))
	wtWaitUntil(t, "the initial resync", func() bool { return e.client.count() == 2 && e.w.Status().PendingChanges == 0 })

	lost.Store(true)
	e.w.PutFlags(wtFlags("b"), nil, 20)
	wtWithinDeadline(t, "the lost-write resync", resyncStarted, 5*time.Second)

	st := e.w.Status()
	assert.False(t, st.Healthy)
	assert.Equal(t, "lost-write", st.ErrorClass)
	assert.Contains(t, st.LastError, lostWriteTestMarker)
	assert.Equal(t, int64(1), st.DroppedChanges)
	assert.Equal(t, 3, e.client.count(), "a lost write is not retried")
	assert.Contains(t, e.log.warnText(), lostWriteTestMarker)
	calls := e.client.evals()
	assert.Equal(t, int64(10), lostWriteExpected(calls[2].args))
	other := e.w.freezeOf(e.w.keys.RuleBasedSegmentCursorField())
	assert.True(t, other.hasLast, "detection does not clear another group's expectation")
	assert.Equal(t, int64(11), other.last)

	release()
	wtWaitUntil(t, "the repairing resync", func() bool {
		return e.client.count() == 5 && e.w.Status().PendingChanges == 0 && e.w.Status().Healthy
	})
}

func TestLostWriteFailedRoundsFollowPhysicalSuccess(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.w.recordLostWrite("flag write", lostWriteTestError())
	st := e.w.Status()
	assert.False(t, st.Healthy)
	assert.Equal(t, int64(1), st.FailedRounds, "the refusal is a failed round")

	e.w.recordSuccess()
	assert.Zero(t, e.w.Status().FailedRounds, "a physical Redis success resets the counter even while degradation stays sticky")
}

func TestLostWriteGroupSendsNoCursorUntilResync(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	var lost atomic.Bool
	e.client.fail = func(_ int, c wtCall) error {
		if lost.Load() && c.script == FlagScript && lostWriteExpected(c.args) != noCursor {
			return lostWriteTestError()
		}
		return nil
	}
	require.NoError(t, e.w.Start(nil))
	e.w.PutFlags(wtFlags("a"), nil, 10)
	wtWaitUntil(t, "the first write", func() bool { return e.client.count() == 1 && e.w.Status().PendingChanges == 0 })
	lost.Store(true)
	e.w.PutFlags(wtFlags("b"), nil, 20)
	wtWaitUntil(t, "the refused write", func() bool { return e.client.count() == 2 && e.w.Status().PendingChanges == 0 })
	lost.Store(false)
	e.w.PutFlags(wtFlags("c"), nil, 30)
	wtWaitUntil(t, "the queued write", func() bool { return e.client.count() == 3 && e.w.Status().PendingChanges == 0 })

	call := e.client.evals()[2]
	assert.Equal(t, noCursor, wtFlagCursor(call.args), "a frozen group without a last cursor cannot advance Redis")
	assert.Equal(t, noCursor, lostWriteExpected(call.args))
}

func TestLostWriteSegmentGroupSendsNoCursorUntilResync(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	var lost atomic.Bool
	e.client.fail = func(_ int, c wtCall) error {
		if lost.Load() && c.script == SegmentScript && lostWriteExpected(c.args) != noCursor {
			return lostWriteTestError()
		}
		return nil
	}
	require.NoError(t, e.w.Start(nil))
	e.w.PutSegment("s", []string{"a"}, nil, 10)
	wtWaitUntil(t, "the first segment write", func() bool { return e.client.count() == 1 && e.w.Status().PendingChanges == 0 })
	lost.Store(true)
	e.w.PutSegment("s", []string{"b"}, nil, 20)
	wtWaitUntil(t, "the refused segment write", func() bool { return e.client.count() == 2 && e.w.Status().PendingChanges == 0 })
	assert.False(t, e.w.Status().Healthy)
	assert.Equal(t, int64(1), e.w.Status().DroppedChanges)
	g := e.w.freezeOf(e.w.keys.SegmentCursorField("s"))
	assert.False(t, g.hasLast, "the segment lost-write refusal clears its validated expectation")
	lost.Store(false)
	e.w.PutSegment("s", []string{"c"}, nil, 30)
	wtWaitUntil(t, "the queued segment write", func() bool { return e.client.count() == 3 && e.w.Status().PendingChanges == 0 })

	call := e.client.evals()[2]
	_, cursor, _, _ := wtSegArgs(call.args)
	assert.Equal(t, noCursor, cursor, "a frozen segment without a last cursor cannot advance Redis")
	assert.Equal(t, noCursor, lostWriteExpected(call.args))
}

func TestResyncSendsNoExpectation(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	require.NoError(t, lostWriteEntityWrite(e.w, e.w.keys, "flag", []entity{{name: "before", cn: 5, json: `{}`}}, 5))
	require.NoError(t, lostWriteEntityWrite(e.w, e.w.keys, "rbs", []entity{{name: "before", cn: 5, json: `{}`}}, 5))
	before := len(e.client.evals())
	src := &wtSource{
		flags:   wtFlags("a"),
		flagsCn: 10,
		segs:    []SegmentState{{Name: "s", Active: map[string]int64{"k": 20}, ChangeNumber: 20}},
	}
	require.NoError(t, e.w.resync(src))
	writes := 0
	for _, call := range e.client.evals()[before:] {
		if call.script == FlagScript || call.script == SegmentScript {
			assert.Equal(t, noCursor, lostWriteExpected(call.args))
			writes++
		}
	}
	assert.Equal(t, 3, writes, "flags, rule-based segments and one segment were written")
}

func TestResyncRepairClearsSegmentExpectation(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	field := e.w.keys.SegmentCursorField("s")
	g := e.w.freezeOf(field)
	g.last, g.hasLast = 5, true
	s := SegmentState{Name: "s", Active: map[string]int64{"k": 6}, ChangeNumber: 6}
	require.NoError(t, e.w.syncSegment(s, field, map[string]string{field: "1"}, false))
	calls := e.client.evals()
	require.NotEmpty(t, calls)
	call := calls[len(calls)-1]
	require.Equal(t, SegmentScript, call.script)
	assert.Equal(t, noCursor, lostWriteExpected(call.args), "the repair reset the stored cursor before rewriting")
}

func TestResyncRecordsIntactSegmentCursor(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stored string
		last   int64
	}{
		{name: "intact", stored: "6", last: 6},
		{name: "ahead", stored: "9", last: 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newWtEnv(t, wtOptions())
			field := e.w.keys.SegmentCursorField("s")
			e.client.meta = map[string]string{field: tc.stored}
			src := &wtSource{segs: []SegmentState{{Name: "s", Active: map[string]int64{"k": 6}, ChangeNumber: 6}}}
			require.NoError(t, e.w.resync(src))
			_, err := e.w.writeSegment("s", []segmentKey{{key: "next", cn: tc.last + 1}}, nil, tc.last+1, false)
			require.NoError(t, err)
			calls := e.client.evals()
			call := calls[len(calls)-1]
			require.Equal(t, SegmentScript, call.script)
			assert.Equal(t, tc.last, lostWriteExpected(call.args))
		})
	}
}

func TestNonIsintSegmentCursorIsRepairedOnceBeforeLiveWrite(t *testing.T) {
	srv := ftStartRedis(t)
	log := &wtLogger{}
	w, keys, _ := ftWriter(t, srv, "ftnonisintsegment", ftOpts(), log)
	counter := &ftEvalCounter{Client: w.client}
	w.client = counter
	ctx := context.Background()
	field := keys.SegmentCursorField("s")
	require.NoError(t, srv.admin.HSet(ctx, keys.Meta(), field, "+100").Err())
	src := &ftSource{flagsCn: 50, segs: []SegmentState{ftSeg("s", 0, 1, 50)}}

	require.NoError(t, w.resync(src))
	counter.mu.Lock()
	repairs := counter.evals[SegmentScript]
	counter.mu.Unlock()
	assert.Equal(t, 1, repairs, "a non-isint cursor requires exactly one source-backed repair")
	stored, err := srv.admin.HGet(ctx, keys.Meta(), field).Result()
	require.NoError(t, err)
	assert.Equal(t, "50", stored)

	_, err = w.writeSegment("s", []segmentKey{{key: "next", cn: 60}}, nil, 60, false)
	require.NoError(t, err)
	counter.mu.Lock()
	writes := counter.evals[SegmentScript]
	counter.mu.Unlock()
	assert.Equal(t, 2, writes, "the next live write is accepted without another repair")
	assert.Empty(t, log.ftErrors())
}

func lostWriteEntityWrite(w *Writer, keys Keys, kind string, ents []entity, cursor int64) error {
	if kind == "rbs" {
		_, err := w.writeEntities("rule-based segment write", RuleBasedSegmentScript, keys.RuleBasedSegmentScriptKeys(), keys.RuleBasedSegmentCursorField(), ents, cursor, nil)
		return err
	}
	_, err := w.writeEntities("flag write", FlagScript, keys.FlagScriptKeys(), keys.FlagCursorField(), ents, cursor, nil)
	return err
}

func TestResyncPreservesStoredExpectation(t *testing.T) {
	for _, kind := range []string{"flag", "rbs"} {
		for _, tc := range []struct {
			name     string
			stored   string
			sourceCn int64
			want     int64
		}{
			{name: "ahead", stored: "100", sourceCn: 50, want: 100},
			{name: "plus sign is not a Lua integer", stored: "+100", sourceCn: 50, want: 50},
			{name: "too many digits is not a Lua integer", stored: "0000000000000100", sourceCn: 50, want: 50},
			{name: "empty source", stored: "100", sourceCn: 0, want: 100},
			{name: "missing stored", sourceCn: 50, want: 50},
			{name: "negative cursors", stored: "-1", sourceCn: noCursor, want: noCursor},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				e := newWtEnv(t, wtOptions())
				field := e.w.keys.FlagCursorField()
				if kind == "rbs" {
					field = e.w.keys.RuleBasedSegmentCursorField()
				}
				e.client.meta = map[string]string{}
				if tc.stored != "" {
					e.client.meta[field] = tc.stored
				}
				src := &wtSource{flagsCn: tc.sourceCn, rbsCn: tc.sourceCn}
				require.NoError(t, e.w.resync(src))

				require.NoError(t, lostWriteEntityWrite(e.w, e.w.keys, kind, nil, 60))
				calls := e.client.evals()
				require.NotEmpty(t, calls)
				assert.Equal(t, tc.want, lostWriteExpected(calls[len(calls)-1].args), "the first live write must retain the validated resync floor")

				require.NoError(t, lostWriteEntityWrite(e.w, e.w.keys, kind, nil, 70))
				calls = e.client.evals()
				wantNext := max(tc.want, int64(60))
				assert.Equal(t, wantNext, lostWriteExpected(calls[len(calls)-1].args), "a lower live success must not weaken the next expectation")
			})
		}
	}
}

func TestSkippedResyncDoesNotCertifyStoredCursor(t *testing.T) {
	for _, kind := range []string{"flag", "rbs"} {
		t.Run(kind, func(t *testing.T) {
			e := newWtEnv(t, wtOptions())
			field := e.w.keys.FlagCursorField()
			script := FlagScript
			src := &wtSource{flags: wtFlags("a"), flagsCn: 50, rbsCn: 50}
			if kind == "rbs" {
				field = e.w.keys.RuleBasedSegmentCursorField()
				script = RuleBasedSegmentScript
				src.rbs = []dtos.RuleBasedSegmentDTO{{Name: "a", ChangeNumber: 1, Status: statusActive}}
			}
			e.client.meta = map[string]string{field: "100"}
			e.client.fail = func(_ int, c wtCall) error {
				if c.script == script {
					return errors.New("PROXY_BAD_ARGS")
				}
				return nil
			}
			require.NoError(t, e.w.resync(src))
			g := e.w.freezeOf(field)
			assert.False(t, g.hasLast, "a skipped resync must not certify the pre-read stored cursor")
			assert.NotEmpty(t, g.names, "the skipped entity keeps the group frozen")
		})
	}
}

func TestPartiallyRefusedResyncPreservesStoredExpectation(t *testing.T) {
	for _, kind := range []string{"flag", "rbs"} {
		t.Run(kind, func(t *testing.T) {
			opts := wtOptions()
			opts.ChunkSize = 2
			e := newWtEnv(t, opts)
			field := e.w.keys.FlagCursorField()
			script := FlagScript
			src := &wtSource{flags: wtFlags("a", "b"), flagsCn: 50, rbsCn: 50}
			if kind == "rbs" {
				field = e.w.keys.RuleBasedSegmentCursorField()
				script = RuleBasedSegmentScript
				src.rbs = []dtos.RuleBasedSegmentDTO{{Name: "a", ChangeNumber: 1, Status: statusActive}, {Name: "b", ChangeNumber: 1, Status: statusActive}}
			}
			e.client.meta = map[string]string{field: "100"}
			calls := 0
			e.client.fail = func(_ int, c wtCall) error {
				if c.script == script {
					calls++
					if calls == 1 {
						return errors.New("PROXY_BAD_ARGS")
					}
				}
				return nil
			}
			require.NoError(t, e.w.resync(src))
			assert.GreaterOrEqual(t, calls, 3, "the scenario includes a refused chunk and successful single-entity retries")
			g := e.w.freezeOf(field)
			require.Empty(t, g.names, "every single-entity retry must succeed")
			assert.True(t, g.hasLast)
			assert.Equal(t, int64(100), g.last, "successful singles must not lower the prior validated expectation")

			require.NoError(t, lostWriteEntityWrite(e.w, e.w.keys, kind, nil, 60))
			recorded := e.client.evals()
			require.NotEmpty(t, recorded)
			assert.Equal(t, int64(100), lostWriteExpected(recorded[len(recorded)-1].args))
		})
	}
}

func TestLowerLiveWritePreservesEntityRollbackDetection(t *testing.T) {
	for _, kind := range []string{"flag", "rbs"} {
		for _, sourceCn := range []int64{50, 0} {
			t.Run(kind+"/"+strconv.FormatInt(sourceCn, 10), func(t *testing.T) {
				e := newScriptEnv(t)
				w, err := NewWriter(withScores(e.client), e.keys, testFp, wtOptions(), &wtLogger{})
				require.NoError(t, err)
				write := func(name string, cn int64) error {
					return lostWriteEntityWrite(w, e.keys, kind, []entity{{name: name, cn: cn, json: `{}`}}, cn)
				}
				require.NoError(t, write("a", 100))
				src := &wtSource{flagsCn: sourceCn, rbsCn: sourceCn}
				require.NoError(t, w.resync(src))
				require.NoError(t, write("b", 60), "a lower live cursor remains valid while Redis retains the higher cursor")

				field := e.keys.FlagCursorField()
				dataKey, indexKey := e.keys.FlagData(), e.keys.FlagIndex()
				if kind == "rbs" {
					field = e.keys.RuleBasedSegmentCursorField()
					dataKey, indexKey = e.keys.RuleBasedSegmentData(), e.keys.RuleBasedSegmentIndex()
				}
				require.Equal(t, "100", e.dumpAll()[e.keys.Meta()].Fields[field], "resync and the lower live write must not lower Redis")
				require.NoError(t, e.client.Eval(`redis.call('HDEL', KEYS[1], 'b') redis.call('ZREM', KEYS[2], 'b') redis.call('HSET', KEYS[3], ARGV[1], '60') return 1`, []string{dataKey, indexKey, e.keys.Meta()}, field))
				before := e.dumpAll()

				err = write("c", 70)
				require.ErrorIs(t, err, errDropped, "the next write must detect the rollback below the validated floor")
				assert.True(t, ErrorHasMarker(err, LostWriteMarker), err)
				assert.Contains(t, err.Error(), "expected=100 observed=60")
				assert.Equal(t, before, e.dumpAll(), "the rollback refusal writes nothing")
				assert.False(t, w.Status().Healthy)

				src = &wtSource{flagsCn: 70, rbsCn: 70}
				if kind == "rbs" {
					src.rbs = []dtos.RuleBasedSegmentDTO{
						{Name: "a", ChangeNumber: 100, Status: statusActive},
						{Name: "b", ChangeNumber: 60, Status: statusActive},
						{Name: "c", ChangeNumber: 70, Status: statusActive},
					}
				} else {
					src.flags = []dtos.SplitDTO{wtFlag("a", 100, statusActive), wtFlag("b", 60, statusActive), wtFlag("c", 70, statusActive)}
				}
				require.NoError(t, w.resync(src))
				assert.Equal(t, "70", e.dumpAll()[e.keys.Meta()].Fields[field])
				assert.Contains(t, e.dumpAll()[dataKey].Fields, "b")
				assert.Contains(t, e.dumpAll()[dataKey].Fields, "c")
				assert.True(t, w.Status().Healthy)
			})
		}
	}
}

func TestLowerLiveWritePreservesSegmentRollbackDetection(t *testing.T) {
	e := newScriptEnv(t)
	w, err := NewWriter(withScores(e.client), e.keys, testFp, wtOptions(), &wtLogger{})
	require.NoError(t, err)
	_, err = w.writeSegment("s", []segmentKey{{key: "a", cn: 100}}, nil, 100, false)
	require.NoError(t, err)
	_, err = w.writeSegment("s", []segmentKey{{key: "b", cn: 60}}, nil, 60, false)
	require.NoError(t, err)
	require.NoError(t, e.client.Eval(`redis.call('ZREM', KEYS[1], 'b') redis.call('HSET', KEYS[2], ARGV[1], '60') return 1`, []string{e.keys.SegmentActive("s"), e.keys.Meta()}, e.keys.SegmentCursorField("s")))
	before := e.dumpAll()

	_, err = w.writeSegment("s", []segmentKey{{key: "c", cn: 70}}, nil, 70, false)
	require.ErrorIs(t, err, errDropped, "a lower segment success must not weaken rollback detection")
	assert.True(t, ErrorHasMarker(err, LostWriteMarker), err)
	assert.Contains(t, err.Error(), "expected=100 observed=60")
	assert.Equal(t, before, e.dumpAll(), "the rollback refusal writes nothing")
	assert.False(t, w.Status().Healthy)

	src := &wtSource{segs: []SegmentState{{Name: "s", Active: map[string]int64{"a": 100, "b": 60, "c": 70}, ChangeNumber: 70}}}
	require.NoError(t, w.resync(src))
	assert.Equal(t, "70", e.dumpAll()[e.keys.Meta()].Fields[e.keys.SegmentCursorField("s")])
	assert.Contains(t, e.dumpAll()[e.keys.SegmentActive("s")].Scores, "b")
	assert.Contains(t, e.dumpAll()[e.keys.SegmentActive("s")].Scores, "c")
	assert.True(t, w.Status().Healthy)
}

func TestResetClearsExpectations(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	_, err := e.w.writeEntities("flag write", FlagScript, e.w.keys.FlagScriptKeys(), e.w.keys.FlagCursorField(), []entity{{name: "a", cn: 10, json: `{}`}}, 10, nil)
	require.NoError(t, err)
	g := e.w.freezeOf(e.w.keys.FlagCursorField())
	require.True(t, g.hasLast)
	require.NoError(t, e.w.Reset())
	assert.False(t, g.hasLast)
	_, err = e.w.writeEntities("flag write", FlagScript, e.w.keys.FlagScriptKeys(), e.w.keys.FlagCursorField(), []entity{{name: "b", cn: 20, json: `{}`}}, 20, nil)
	require.NoError(t, err)
	calls := e.client.evals()
	assert.Equal(t, noCursor, lostWriteExpected(calls[len(calls)-1].args))
}

func lostWriteCursor(e *scriptEnv) string {
	return e.dumpAll()[e.keys.Meta()].Fields[e.keys.FlagCursorField()]
}

func lostWriteRestore(t *testing.T, e *scriptEnv, snapshot map[string]dumped) {
	t.Helper()
	e.wipe()
	keys := make([]string, 0, len(snapshot))
	for key := range snapshot {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		item := snapshot[key]
		switch item.Type {
		case "string":
			require.NoError(t, e.client.Eval(`return redis.call('SET', KEYS[1], ARGV[1])`, []string{key}, item.Str))
		case "hash":
			args := make([]interface{}, 0, 2*len(item.Fields))
			for field, value := range item.Fields {
				args = append(args, field, value)
			}
			require.NoError(t, e.client.Eval(`for i = 1, #ARGV, 2 do redis.call('HSET', KEYS[1], ARGV[i], ARGV[i + 1]) end return 1`, []string{key}, args...))
		case "zset":
			args := make([]interface{}, 0, 2*len(item.Scores))
			for member, score := range item.Scores {
				args = append(args, strconv.FormatFloat(score, 'f', -1, 64), member)
			}
			require.NoError(t, e.client.Eval(`for i = 1, #ARGV, 2 do redis.call('ZADD', KEYS[1], ARGV[i], ARGV[i + 1]) end return 1`, []string{key}, args...))
		default:
			t.Fatalf("unsupported snapshot key type %q", item.Type)
		}
	}
}

func TestRollbackWithLeaseIsRepaired(t *testing.T) {
	e := newScriptEnv(t)
	opts := wtOptions()
	w, err := NewWriter(withScores(e.client), e.keys, testFp, opts, &wtLogger{})
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	src := &wtSource{}
	resyncStarted := make(chan struct{})
	allowResync := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(allowResync) }) }
	t.Cleanup(release)
	src.onFlags = func() {
		if src.flagsCalls == 2 {
			close(resyncStarted)
			wtHold(t, allowResync, "rollback repair")
		}
	}
	require.NoError(t, w.Start(src))
	wtWaitUntil(t, "the initial empty resync", func() bool {
		return e.dumpAll()[e.keys.Meta()].Fields[e.keys.RuleBasedSegmentCursorField()] == "0"
	})

	w.PutFlags(wtFlags("a"), nil, 10)
	wtWaitUntil(t, "write a", func() bool { return lostWriteCursor(e) == "10" && w.Status().PendingChanges == 0 })
	beforeB := e.dumpAll()
	lease, fence := beforeB[e.keys.Lease()].Str, beforeB[e.keys.Meta()].Fields[FenceField]
	w.PutFlags(wtFlags("b"), nil, 20)
	wtWaitUntil(t, "write b", func() bool { return lostWriteCursor(e) == "20" && w.Status().PendingChanges == 0 })
	lostWriteRestore(t, e, beforeB)
	restored := e.dumpAll()
	require.Equal(t, lease, restored[e.keys.Lease()].Str)
	require.Equal(t, fence, restored[e.keys.Meta()].Fields[FenceField])

	src.flags, src.flagsCn = wtFlags("a", "b", "c"), 30
	w.PutFlags(wtFlags("c"), nil, 30)
	wtWaitUntil(t, "the next write", func() bool {
		select {
		case <-resyncStarted:
			return true
		default:
			return lostWriteCursor(e) == "30"
		}
	})
	select {
	case <-resyncStarted:
	default:
		t.Fatal("the rolled-back write was accepted and cursor 30 was stored without a resync")
	}
	assert.NotEqual(t, "30", lostWriteCursor(e), "the refused write must not advance the cursor before resync")
	assert.NotContains(t, e.dumpAll()[e.keys.FlagData()].Fields, "c")
	assert.False(t, w.Status().Healthy)
	assert.Equal(t, int64(1), w.Status().DroppedChanges)

	release()
	wtWaitUntil(t, "the rollback repair", func() bool {
		return lostWriteCursor(e) == "30" && w.Status().Healthy && w.Status().PendingChanges == 0
	})
	fields := e.dumpAll()[e.keys.FlagData()].Fields
	assert.Contains(t, fields, "a")
	assert.Contains(t, fields, "b")
	assert.Contains(t, fields, "c")
}

func TestMalformedCursorWithLeaseIsRefusedAndRepaired(t *testing.T) {
	for _, tc := range []struct {
		kind   string
		stored string
	}{
		{kind: "flag", stored: "abc"},
		{kind: "flag", stored: "1e300"},
		{kind: "segment", stored: "abc"},
		{kind: "segment", stored: "1e300"},
	} {
		t.Run(tc.kind+"/"+tc.stored, func(t *testing.T) {
			e := newScriptEnv(t)
			log := &wtLogger{}
			w, err := NewWriter(withScores(e.client), e.keys, testFp, wtOptions(), log)
			require.NoError(t, err)
			t.Cleanup(w.Stop)
			src := &wtSource{}
			resyncStarted := make(chan struct{})
			allowResync := make(chan struct{})
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(allowResync) }) }
			t.Cleanup(release)
			src.onFlags = func() {
				if src.flagsCalls == 2 {
					close(resyncStarted)
					wtHold(t, allowResync, "malformed cursor repair")
				}
			}
			require.NoError(t, w.Start(src))
			wtWaitUntil(t, "the initial empty resync", func() bool {
				return e.dumpAll()[e.keys.Meta()].Fields[e.keys.RuleBasedSegmentCursorField()] == "0"
			})

			cursorField := e.keys.FlagCursorField()
			if tc.kind == "segment" {
				cursorField = e.keys.SegmentCursorField("s")
			}
			cursor := func() string { return e.dumpAll()[e.keys.Meta()].Fields[cursorField] }
			put := func(name string, cn int64) {
				if tc.kind == "flag" {
					w.PutFlags(wtFlags(name), nil, cn)
					return
				}
				w.PutSegment("s", []string{name}, nil, cn)
			}
			contains := func(name string) bool {
				if tc.kind == "flag" {
					_, ok := e.dumpAll()[e.keys.FlagData()].Fields[name]
					return ok
				}
				_, ok := e.dumpAll()[e.keys.SegmentActive("s")].Scores[name]
				return ok
			}
			put("a", 10)
			wtWaitUntil(t, "write a", func() bool { return cursor() == "10" && w.Status().PendingChanges == 0 })
			put("b", 20)
			wtWaitUntil(t, "write b", func() bool { return cursor() == "20" && w.Status().PendingChanges == 0 })

			if tc.kind == "flag" {
				require.NoError(t, e.client.Eval(`redis.call('HDEL', KEYS[1], 'b') redis.call('ZREM', KEYS[2], 'b') redis.call('HSET', KEYS[3], ARGV[1], ARGV[2]) return 1`, []string{e.keys.FlagData(), e.keys.FlagIndex(), e.keys.Meta()}, cursorField, tc.stored))
				src.flags, src.flagsCn = wtFlags("a", "b", "c"), 30
			} else {
				require.NoError(t, e.client.Eval(`redis.call('ZREM', KEYS[1], 'b') redis.call('HSET', KEYS[2], ARGV[1], ARGV[2]) return 1`, []string{e.keys.SegmentActive("s"), e.keys.Meta()}, cursorField, tc.stored))
				src.segs = []SegmentState{{Name: "s", Active: map[string]int64{"a": 10, "b": 20, "c": 30}, ChangeNumber: 30}}
			}
			before := e.dumpAll()
			put("c", 30)
			wtWaitUntil(t, "the post-corruption write", func() bool {
				select {
				case <-resyncStarted:
					return true
				default:
					return contains("c")
				}
			})
			select {
			case <-resyncStarted:
			default:
				t.Fatal("the malformed cursor was accepted without a repair resync")
			}
			assert.Equal(t, before, e.dumpAll(), "the refused live write changes no Redis state")
			assert.Equal(t, tc.stored, cursor())
			assert.False(t, contains("c"))
			assert.False(t, w.Status().Healthy)
			assert.Equal(t, int64(1), w.Status().DroppedChanges)
			status := w.Status()
			assert.Contains(t, status.LastError, "expected=20 observed=invalid")
			assert.NotContains(t, status.LastError, tc.stored, "admin status never exposes raw stored text")
			warning := log.warnText()
			assert.Contains(t, warning, "expected=20 observed=invalid")
			assert.NotContains(t, warning, tc.stored, "the warning never exposes raw stored text")
			if tc.kind == "flag" {
				assert.Contains(t, warning, "flag write")
			} else {
				assert.Contains(t, warning, `segment "s" write`)
			}

			release()
			wtWaitUntil(t, "the malformed cursor repair", func() bool {
				return cursor() == "30" && w.Status().Healthy && w.Status().PendingChanges == 0
			})
			for _, name := range []string{"a", "b", "c"} {
				assert.True(t, contains(name), "repair did not restore %s", name)
			}
			if tc.stored == "1e300" {
				put("d", 40)
				wtWaitUntil(t, "the live write after repair", func() bool { return cursor() == "40" && w.Status().PendingChanges == 0 })
				assert.True(t, contains("d"))
			}
			w.Stop()
			assert.Equal(t, 2, src.flagsCalls, "exactly one additional repair pass runs")
		})
	}
}

func TestLostWriteStatusClassAndAdminText(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.w.recordLostWrite("flag write", lostWriteTestError())
	st := e.w.Status()
	assert.Equal(t, "lost-write", st.ErrorClass, "a lost acknowledged write has its own stable class")
	assert.Contains(t, st.LastError, lostWriteTestMarker)
	assert.Contains(t, e.log.warnText(), "lost an acknowledged cursor")
}
