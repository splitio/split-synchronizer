package redisstate

import (
	"errors"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const lostWriteTestMarker = "PROXY_LOST_WRITE"

func lostWriteTestError() error {
	return errors.New("Error running script: @user_script:150: PROXY_LOST_WRITE")
}

func lostWriteExpected(args []interface{}) interface{} {
	return args[len(args)-3]
}

func TestFlagScriptRefusesLostWrite(t *testing.T) {
	for _, tc := range []struct {
		name       string
		stored     int64
		storedText string
		hasStored  bool
		expected   int64
		refused    bool
	}{
		{name: "rolled back", stored: 10, hasStored: true, expected: 20, refused: true},
		{name: "cursor missing", expected: 20, refused: true},
		{name: "non-numeric cursor repairs", storedText: "abc", expected: 20},
		{name: "no expectation", stored: 10, hasStored: true, expected: noCursor},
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
	e := newScriptEnv(t)
	require.NoError(t, e.segment(testFp, "s", 10, []segKey{{"a", 10}}, nil))
	before := e.dump()
	args := buildSegmentArgs(testFp, testRetention, "s", e.keys.SegmentCursorField("s"), 20, []segKey{{"b", 20}}, nil)
	err := e.client.Eval(SegmentScript, e.fenceKeys(e.keys.SegmentKeys("s")), fenceArgs(append(args, int64(20))))
	require.Error(t, err)
	assert.True(t, ErrorHasMarker(err, lostWriteTestMarker), err.Error())
	assert.Equal(t, before, e.dump(), "a lost-write refusal writes nothing")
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
	assert.Equal(t, "unknown", st.ErrorClass)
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

func TestResyncSendsNoExpectation(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	src := &wtSource{
		flags:   wtFlags("a"),
		flagsCn: 10,
		segs:    []SegmentState{{Name: "s", Active: map[string]int64{"k": 20}, ChangeNumber: 20}},
	}
	require.NoError(t, e.w.resync(src))
	writes := 0
	for _, call := range e.client.evals() {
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
	w, err := NewWriter(e.client, e.keys, testFp, opts, &wtLogger{})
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
