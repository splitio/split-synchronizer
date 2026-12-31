package redisstate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	config "github.com/splitio/go-split-commons/v10/conf"
	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-toolkit/v5/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResyncWritesFullStateFromSource(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	src := &wtSource{
		flags:   []dtos.SplitDTO{wtFlag("on", 10, "ACTIVE"), wtFlag("old", 11, "ARCHIVED")},
		flagsCn: 11,
		rbs:     []dtos.RuleBasedSegmentDTO{{Name: "rb", ChangeNumber: 12, Status: "ACTIVE"}},
		rbsCn:   12,
		segs: []SegmentState{{
			Name:         "s1",
			Active:       map[string]int64{"k1": 3, "k2": 4},
			Removed:      map[string]int64{"k3": 5},
			ChangeNumber: 6,
		}},
	}
	if err := e.w.Start(src); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the resync", func() bool { return e.client.count() == 4 && e.w.Status().PendingChanges == 0 })
	e.stop()

	// a resync reads meta, then the flag and rule-based segment data hashes
	assert.Equal(t, []string{e.w.keys.MetaUnprefixed(), e.w.keys.MetaUnprefixed(), e.w.keys.Unprefixed().FlagData(), e.w.keys.Unprefixed().RuleBasedSegmentData()}, e.client.hgetKeys(), "Start reads meta once for the shared namespace check, then the resync reads meta, the flag and the rule-based segment hashes")
	assert.Equal(t, int64(0), e.w.Status().Resyncs, "the startup resync is not counted")

	calls := e.client.evals()
	require.Len(t, calls, 4)

	flagCall := calls[0]
	assert.Equal(t, FlagScript, flagCall.script)
	assert.Equal(t, int64(11), wtFlagCursor(flagCall.args))
	flagEnts := map[string]wtEnt{}
	for _, en := range wtEntities(flagCall.args) {
		flagEnts[en.name] = en
	}
	require.Len(t, flagEnts, 2)
	assert.Equal(t, "0", flagEnts["on"].removed)
	assert.Equal(t, "1", flagEnts["old"].removed, "ARCHIVED is removed")

	rbsCall := calls[1]
	assert.Equal(t, RuleBasedSegmentScript, rbsCall.script)
	assert.Equal(t, int64(12), wtFlagCursor(rbsCall.args))

	assert.Equal(t, SegmentRepairScript, calls[2].script, "a segment rewrite starts with the repair call")
	segCall := calls[3]
	assert.Equal(t, SegmentScript, segCall.script)
	name, cursor, adds, rems := wtSegArgs(segCall.args)
	assert.Equal(t, "s1", name)
	assert.Equal(t, int64(6), cursor)
	assert.Equal(t, []wtSegKey{{key: "k1", cn: 3}, {key: "k2", cn: 4}}, adds, "per-key change numbers")
	assert.Equal(t, []wtSegKey{{key: "k3", cn: 5}}, rems)
}

func TestResyncSourceErrorIsRetried(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	src := &wtSource{
		flags:      wtFlags("f1"),
		flagsCn:    1,
		flagsFails: 2,
		segs:       []SegmentState{{Name: "s", Active: map[string]int64{"k": 1}, ChangeNumber: 1}},
		segsFails:  1,
	}
	if err := e.w.Start(src); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the resync", func() bool { return e.client.count() == 4 && e.w.Status().PendingChanges == 0 })
	e.stop()

	assert.Equal(t, 3, src.flagsCalls, "two failed reads, then a successful one")
	assert.Equal(t, int64(0), e.w.Status().FailedRounds, "source errors are retried inside the round")
	assert.Equal(t, 3, e.log.errorCount(), "two flag read errors and one segment listing error are logged")
	calls := e.client.evals()
	require.Len(t, calls, 4)
	assert.Equal(t, SegmentScript, calls[3].script)
	name, _, _, _ := wtSegArgs(calls[3].args)
	assert.Equal(t, "s", name, "the segment is written after the retried listing")
}

func TestResyncSkipsUpToDateSegments(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	meta := map[string]string{}
	meta[e.w.keys.SegmentCursorField("up")] = "6"
	meta[e.w.keys.SegmentCursorField("ahead")] = "9"
	meta[e.w.keys.SegmentCursorField("behind")] = "5"
	meta[e.w.keys.SegmentCursorField("bogus")] = "abc"
	e.client.meta = meta
	seg := func(name string) SegmentState {
		return SegmentState{Name: name, Active: map[string]int64{"k": 6}, ChangeNumber: 6}
	}
	src := &wtSource{segs: []SegmentState{seg("up"), seg("ahead"), seg("behind"), seg("bogus"), seg("absent")}}
	if err := e.w.Start(src); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the resync", func() bool { return e.client.count() == 8 && e.w.Status().PendingChanges == 0 })
	e.stop()

	written := map[string]bool{}
	for _, c := range e.client.evals() {
		if c.script == SegmentScript {
			name, _, _, _ := wtSegArgs(c.args)
			written[name] = true
		}
	}
	assert.Equal(t, map[string]bool{"behind": true, "bogus": true, "absent": true}, written)
	// the resync reads meta, then the flag and rule-based segment hashes, before it decides which segments to skip
	assert.Equal(t, []string{e.w.keys.MetaUnprefixed(), e.w.keys.MetaUnprefixed(), e.w.keys.Unprefixed().FlagData(), e.w.keys.Unprefixed().RuleBasedSegmentData()}, e.client.hgetKeys())
}

func TestResyncDetectsMismatchBeforeWriting(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.meta = map[string]string{"fingerprint": "another-configuration"}
	src := &wtSource{flags: wtFlags("f1"), flagsCn: 1, segs: []SegmentState{{Name: "s", ChangeNumber: 1}}}
	if err := e.w.Start(src); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the mismatch", func() bool { return e.w.Status().EnvironmentMismatch })
	e.stop()

	assert.Equal(t, 0, e.client.count(), "nothing is written when the fingerprint differs")
	assert.Equal(t, 0, src.flagsCalls, "the source is not read")
	assert.GreaterOrEqual(t, e.log.errorCount(), 1)
}

func TestResyncSkipsBadArgsChunkWithoutRetry(t *testing.T) {
	opts := wtOptions()
	opts.ChunkSize = 1
	e := newWtEnv(t, opts)
	e.client.fail = func(_ int, c wtCall) error {
		ents := wtEntities(c.args)
		if len(ents) == 1 && ents[0].name == "b" {
			return errors.New("PROXY_BAD_ARGS")
		}
		return nil
	}
	src := &wtSource{flags: wtFlags("a", "b", "c"), flagsCn: 5}
	if err := e.w.Start(src); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the resync", func() bool { return e.client.count() == 4 })
	e.stop()

	bCalls := 0
	for _, c := range e.client.evals() {
		if ents := wtEntities(c.args); len(ents) == 1 && ents[0].name == "b" {
			bCalls++
		}
	}
	assert.Equal(t, 1, bCalls, "a refused chunk is not retried")
	assert.Equal(t, 1, src.flagsCalls, "a refused chunk during a resync does not schedule another pass")
	assert.Equal(t, int64(1), e.w.Status().RejectedChanges)
}

func TestResyncIsolatesBadEntity(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.fail = func(_ int, c wtCall) error {
		if wtHasArg(c.args, "bad") {
			return errors.New("PROXY_BAD_ARGS")
		}
		return nil
	}
	src := &wtSource{
		flags:   wtFlags("a", "bad", "c"),
		flagsCn: 5,
		segs:    []SegmentState{{Name: "s", Active: map[string]int64{"bad": 3, "g1": 3}, ChangeNumber: 3}},
	}
	if err := e.w.Start(src); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the resync", func() bool { return e.client.count() == 9 })
	e.stop()

	var flagsWritten, keysWritten []string
	for _, c := range e.client.evals() {
		switch c.script {
		case FlagScript:
			if c.args[2] != e.w.keys.FlagCursorField() || wtHasArg(c.args, "bad") {
				continue
			}
			assert.Equal(t, int64(-1), wtFlagCursor(c.args), "no accepted call carries the cursor past a skipped entity")
			for _, en := range wtEntities(c.args) {
				flagsWritten = append(flagsWritten, en.name)
			}
		case SegmentScript:
			_, cursor, adds, _ := wtSegArgs(c.args)
			if wtHasArg(c.args, "bad") {
				continue
			}
			assert.Equal(t, int64(-1), cursor, "no accepted call carries the cursor past a skipped key")
			for _, k := range adds {
				keysWritten = append(keysWritten, k.key)
			}
		}
	}
	assert.Equal(t, []string{"a", "c"}, flagsWritten, "the good flags are written")
	assert.Equal(t, []string{"g1"}, keysWritten, "the good segment key is written")
	assert.Equal(t, int64(2), e.w.Status().RejectedChanges, "one refused flag and one refused key")
	assert.Equal(t, 1, src.flagsCalls, "a refusal during a resync does not schedule another pass")
}

func TestResyncRewritesSegmentWithCurrentCursorButMissingKeys(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.meta = map[string]string{e.w.keys.SegmentCursorField("up"): "6"}
	e.client.checkFail = func() error { return errors.New("ERR PROXY_COUNT_MISMATCH") }
	src := &wtSource{segs: []SegmentState{{Name: "up", Active: map[string]int64{"k": 6}, ChangeNumber: 6}}}
	if err := e.w.Start(src); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the rewrite", func() bool { return e.client.count() == 4 && e.w.Status().PendingChanges == 0 })
	e.stop()

	assert.Len(t, e.client.checks, 1)
	assert.Equal(t, SegmentRepairScript, e.client.evals()[2].script, "the repair deletes the keys and resets the cursor in one call")
	assert.Equal(t, SegmentScript, e.client.evals()[3].script)
}

// segDoneSource closes done once the segment listing has finished, which is after the last segment was written
type segDoneSource struct {
	*wtSource
	once   sync.Once
	done   chan struct{}
	passes atomic.Int32
	calls  atomic.Int32
}

func newSegDoneSource(src *wtSource) *segDoneSource {
	return &segDoneSource{wtSource: src, done: make(chan struct{})}
}

func (s *segDoneSource) Segments(visit func(SegmentState) error) error {
	s.calls.Add(1)
	err := s.wtSource.Segments(visit)
	if err == nil {
		s.passes.Add(1)
		s.once.Do(func() { close(s.done) })
	}
	return err
}

// scoredClient is the writer client plus ZSCORE from the go-redis lease client, as the production wiring builds it.
type scoredClient struct {
	Client
	ScoreReader
}

// newRealWriter builds a Writer that talks to the Redis of the script env
func newRealWriter(t *testing.T, e *scriptEnv, opts Options) (*Writer, *wtLogger) {
	t.Helper()
	log := &wtLogger{}
	lease, err := NewLeaseClient(&config.RedisConfig{Host: "localhost", Port: 6379, Database: 0, Network: "tcp"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = lease.Close() })
	w, err := NewWriter(scoredClient{Client: e.client, ScoreReader: lease}, e.keys, wtFingerprint, opts, log)
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	return w, log
}

func (s *segDoneSource) wait(t *testing.T) {
	t.Helper()
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the segment resync")
	}
}

// gatedClient is a real client whose next Eval can be held until the test releases it
type gatedClient struct {
	*redis.PrefixedRedisClient
	mu      sync.Mutex
	gate    chan struct{}
	blocked chan struct{}
}

// holdNext makes the next Eval block; blocked is closed once it does
func (c *gatedClient) holdNext() (release func(), blocked <-chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gate = make(chan struct{})
	c.blocked = make(chan struct{})
	var once sync.Once
	gate := c.gate
	return func() { once.Do(func() { close(gate) }) }, c.blocked
}

func (c *gatedClient) Eval(script string, keys []string, args ...interface{}) error {
	c.mu.Lock()
	gate, blocked := c.gate, c.blocked
	if script != PurgeScript {
		c.gate, c.blocked = nil, nil
	} else {
		gate = nil
	}
	c.mu.Unlock()
	if gate != nil {
		close(blocked)
		<-gate
	}
	return c.PrefixedRedisClient.Eval(script, keys, args...)
}

func TestOverflowThenLiveChangeThenResyncConverges(t *testing.T) {
	e := newScriptEnv(t)
	opts := wtOptions()
	opts.MaxPendingChanges = 1
	client := &gatedClient{PrefixedRedisClient: e.client}
	log := &wtLogger{}
	w, err := NewWriter(withScores(client), e.keys, wtFingerprint, opts, log)
	require.NoError(t, err)
	t.Cleanup(w.Stop)

	state := &wtSource{
		flags:   []dtos.SplitDTO{wtFlag("f1", 1, "ACTIVE")},
		flagsCn: 1,
		segs:    []SegmentState{{Name: "s", Active: map[string]int64{"k1": 1}, ChangeNumber: 1}},
	}
	src := newSegDoneSource(state)
	if err := w.Start(src); err != nil {
		t.Fatal(err)
	}
	src.wait(t)
	wtWaitUntil(t, "the startup resync", func() bool { return w.Status().PendingChanges == 0 })

	release, blocked := client.holdNext()
	t.Cleanup(release)
	w.PutFlags([]dtos.SplitDTO{wtFlag("f2", 2, "ACTIVE")}, nil, 2)
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker did not pick up the flag change")
	}

	w.PutSegment("s", []string{"k2"}, nil, 2)
	w.PutSegment("s", []string{"k3"}, nil, 3)
	require.Equal(t, int64(1), w.Status().Resyncs, "the second segment change overflows the queue")
	require.Equal(t, 2, w.Status().PendingChanges, "the queue dropped k2; only the in-flight flag change and the kept k3 remain")
	require.Equal(t, []string{"k3"}, queuedSegmentAdds(w), "the overflow emptied the queue, so k2 is gone and only k3 is queued")
	w.PutSegment("s", []string{"k4"}, nil, 4)
	require.Equal(t, int64(2), w.Status().Resyncs, "k4 overflows again and drops the queued k3")
	require.Equal(t, 2, w.Status().PendingChanges, "the queue dropped k3; only the in-flight flag change and k4 remain")
	require.Equal(t, []string{"k4"}, queuedSegmentAdds(w), "the second overflow emptied the queue, so only k4 is queued")

	// The resync reads the source before the queued k4 is written, so k4 reaches Redis only through the live change.
	state.flags = []dtos.SplitDTO{wtFlag("f1", 1, "ACTIVE"), wtFlag("f2", 2, "ACTIVE")}
	state.flagsCn = 2
	state.segs = []SegmentState{{Name: "s", Active: map[string]int64{"k1": 1, "k2": 2, "k3": 3}, ChangeNumber: 3}}
	release()
	wtWaitUntil(t, "the second resync and the live change", func() bool {
		return src.passes.Load() >= 2 && w.Status().PendingChanges == 0
	})
	w.Stop()

	d := e.dump()
	sk := e.keys.SegmentKeys("s")
	fk := e.keys.FlagScriptKeys()
	assert.Equal(t, map[string]float64{"f1": 1, "f2": 2}, d[fk[2]].Scores)
	assert.Equal(t, map[string]float64{"k1": 1, "k2": 2, "k3": 3, "k4": 4}, d[sk[1]].Scores, "the dropped key change is restored")
	assert.Equal(t, "2", d[fk[0]].Fields[e.keys.FlagCursorField()])
	assert.Equal(t, "4", d[sk[0]].Fields[e.keys.SegmentCursorField("s")])
	for field := range d[fk[0]].Fields {
		assert.NotContains(t, field, "dirty.", "nothing was skipped, so no marker")
	}
	assert.NotContains(t, d, sk[2], "no tombstones")
}

// queuedSegmentAdds returns the keys waiting to be added in the queued segment changes. The caller must hold the
// worker blocked so the queue is stable.
func queuedSegmentAdds(w *Writer) []string {
	w.mtx.Lock()
	defer w.mtx.Unlock()
	var keys []string
	for _, c := range w.queue {
		for _, k := range c.adds {
			keys = append(keys, k.key)
		}
	}
	return keys
}

// a requested resync with a populated source rewrites the groups Redis lacks, with no marker field
func TestRequestResyncRewritesFlagsFromPopulatedSource(t *testing.T) {
	e := newScriptEnv(t)
	require.Nil(t, e.flags(wtFingerprint, 100, ent{"a", 100, false, `{"name":"a"}`}))
	require.Nil(t, e.rbs(wtFingerprint, 100, ent{"r", 100, false, `{"name":"r"}`}))
	w, _ := newRealWriter(t, e, wtOptions())
	state := &wtSource{flagsCn: -1, rbsCn: -1}
	src := newSegDoneSource(state)
	if err := w.Start(src); err != nil {
		t.Fatal(err)
	}
	src.wait(t)

	state.flags = []dtos.SplitDTO{wtFlag("a", 100, "ACTIVE"), wtFlag("b", 100, "ACTIVE")}
	state.flagsCn = 100
	state.rbsCn = 100
	w.RequestResync()
	wtWaitUntil(t, "the requested resync", func() bool { return src.passes.Load() >= 2 })
	w.Stop()

	d := e.dump()
	meta := d[e.keys.Meta()].Fields
	assert.Equal(t, "100", meta[e.keys.FlagCursorField()])
	assert.Equal(t, "100", meta[e.keys.RuleBasedSegmentCursorField()])
	for f := range meta {
		assert.False(t, strings.HasPrefix(f, "dirty."), "no marker field, found %s", f)
	}
	assert.Equal(t, float64(100), d[e.keys.FlagScriptKeys()[2]].Scores["b"], "the flag missing from Redis is rewritten")
}

// a requested resync against an empty or behind source changes nothing: no key is added and no cursor moves back
func TestRequestResyncEmptySourceChangesNothing(t *testing.T) {
	e := newScriptEnv(t)
	require.Nil(t, e.flags(wtFingerprint, 100, ent{"a", 100, false, `{"name":"a"}`}))
	require.Nil(t, e.rbs(wtFingerprint, 100, ent{"r", 100, false, `{"name":"r"}`}))
	w, _ := newRealWriter(t, e, wtOptions())
	state := &wtSource{flagsCn: -1, rbsCn: -1}
	src := newSegDoneSource(state)
	if err := w.Start(src); err != nil {
		t.Fatal(err)
	}
	src.wait(t)

	w.RequestResync()
	wtWaitUntil(t, "the resync with the empty source", func() bool { return src.passes.Load() >= 2 })
	state.flags = []dtos.SplitDTO{wtFlag("a", 50, "ACTIVE")}
	state.flagsCn = 50
	w.RequestResync()
	wtWaitUntil(t, "the resync with the behind source", func() bool { return src.passes.Load() >= 3 })
	w.Stop()

	d := e.dump()
	meta := d[e.keys.Meta()].Fields
	assert.Equal(t, "100", meta[e.keys.FlagCursorField()], "the cursor never moves back")
	assert.Equal(t, "100", meta[e.keys.RuleBasedSegmentCursorField()])
	assert.Equal(t, float64(100), d[e.keys.FlagScriptKeys()[2]].Scores["a"], "the behind source does not lower a flag")
	assert.Len(t, d[e.keys.FlagScriptKeys()[2]].Scores, 1, "the behind source adds no flag")
}

// a flags and segment write followed by a resync leaves no dirty.* field and no key with "dirty" in the namespace
func TestNoDirtyFieldsWritten(t *testing.T) {
	e := newScriptEnv(t)
	w, _ := newRealWriter(t, e, wtOptions())
	state := &wtSource{
		flags:   []dtos.SplitDTO{wtFlag("on", 10, "ACTIVE")},
		flagsCn: 10,
		rbsCn:   -1,
		segs:    []SegmentState{{Name: "s1", Active: map[string]int64{"k1": 3}, Removed: map[string]int64{"k2": 4}, ChangeNumber: 5}},
	}
	src := newSegDoneSource(state)
	if err := w.Start(src); err != nil {
		t.Fatal(err)
	}
	src.wait(t)
	state.flagsCn = 11
	w.RequestResync()
	wtWaitUntil(t, "the requested resync", func() bool { return src.passes.Load() >= 2 && w.Status().PendingChanges == 0 })
	w.Stop()

	d := e.dump()
	require.Contains(t, d, e.keys.Meta(), "the writes reached Redis")
	for f := range d[e.keys.Meta()].Fields {
		assert.False(t, strings.HasPrefix(f, "dirty."), "no dirty.* field in meta, found %s", f)
	}
	for k := range d {
		assert.NotContains(t, strings.TrimPrefix(k, e.prefix), "dirty", "no dirty key in the namespace, found %s", k)
	}
}

// recordingClient is a real client that records every Eval (script and arguments) in call order
type recordingClient struct {
	*redis.PrefixedRedisClient
	mu    sync.Mutex
	evals []recordedEval
}

type recordedEval struct {
	script string
	args   []interface{}
}

func (c *recordingClient) Eval(script string, keys []string, args ...interface{}) error {
	c.mu.Lock()
	c.evals = append(c.evals, recordedEval{script: script, args: args})
	c.mu.Unlock()
	return c.PrefixedRedisClient.Eval(script, keys, args...)
}

func (c *recordingClient) recorded() []recordedEval {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]recordedEval(nil), c.evals...)
}

// dormantRemovedGone reports whether no tombstone of the segment named dormant still holds the member gone
func dormantRemovedGone(e *scriptEnv) bool {
	_, ok := e.dump()[e.keys.FlagScriptKeys()[3]].Scores["dormant"]
	return !ok
}

func TestStartPurgesDormantTombstones(t *testing.T) {
	e := newScriptEnv(t)
	require.Nil(t, e.flags(testFp, 4, ent{"dormant", 4, true, `{}`}))
	time.Sleep(5 * time.Millisecond)

	opts := wtOptions()
	opts.Retention = time.Millisecond
	rec := &recordingClient{PrefixedRedisClient: e.client}
	w, err := NewWriter(withScores(rec), e.keys, testFp, opts, &wtLogger{})
	require.NoError(t, err)
	src := &wtSource{flags: []dtos.SplitDTO{wtFlag("on", 10, "ACTIVE"), wtFlag("dormant", 4, "ARCHIVED")}, flagsCn: 10}
	if err := w.Start(src); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the startup purge of the dormant tombstone", func() bool {
		purged := slices.ContainsFunc(rec.recorded(), func(c recordedEval) bool { return c.script == PurgeScript })
		return purged && dormantRemovedGone(e) && w.Status().PendingChanges == 0
	})
	w.Stop()

	scripts := []string{}
	for _, c := range rec.recorded() {
		scripts = append(scripts, c.script)
	}
	resyncAt, purgeAt := slices.Index(scripts, FlagScript), slices.Index(scripts, PurgeScript)
	require.GreaterOrEqual(t, resyncAt, 0, "the first resync writes the flags")
	require.GreaterOrEqual(t, purgeAt, 0, "the startup purge runs")
	assert.Greater(t, purgeAt, resyncAt, "the purge runs after the first resync completes")
}

func TestPurgeBatchConfigurable(t *testing.T) {
	e := newScriptEnv(t)
	require.Nil(t, e.flags(testFp, 5, ent{"g1", 6, true, `{}`}, ent{"g2", 7, true, `{}`}, ent{"g3", 8, true, `{}`}))
	time.Sleep(5 * time.Millisecond)

	opts := wtOptions()
	opts.Retention = time.Millisecond
	opts.PurgeBatch = 1
	rec := &recordingClient{PrefixedRedisClient: e.client}
	w, err := NewWriter(withScores(rec), e.keys, testFp, opts, &wtLogger{})
	require.NoError(t, err)
	require.NoError(t, w.purge())

	fk := e.keys.FlagScriptKeys()
	d := e.dump()
	for name, cn := range map[string]float64{"g1": 6, "g2": 7, "g3": 8} {
		assert.NotContains(t, d[fk[1]].Fields, name, "a batch of 1 still purges every expired removal")
		assert.NotContains(t, d[fk[2]].Scores, name, "the index entry goes with the data")
		assert.NotContains(t, d[fk[3]].Scores, name, "the removal entry goes with the data")
		assert.Equal(t, cn, d[fk[4]].Scores[name], "every batch row leaves with its own change number as watermark")
	}
	purges := 0
	for _, c := range rec.recorded() {
		if c.script != PurgeScript {
			continue
		}
		purges++
		assert.Equal(t, int64(1), c.args[2], "the batch value reaches PurgeScript as ARGV[3]")
	}
	assert.Equal(t, 5, purges, "flags: three calls removing one entry each, then one empty call; rule-based segments: one empty call")
}

// a segment group first seen after an overflow starts frozen. Its first live write sends noCursor, and it
// stays frozen until a resync with a Source releases it. The overflow resync fails permanently (flags read on call 2), so
// the overflow is not cleared before the live write.
func TestOverflowFreezesGroupFirstSeenAfterOverflow(t *testing.T) {
	opts := wtOptions()
	opts.MaxPendingChanges = 1
	e := newWtEnv(t, opts)
	gate := make(chan struct{})
	blocked := make(chan struct{})
	var blockOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gate) }) }
	t.Cleanup(release)
	e.client.fail = func(_ int, c wtCall) error {
		if c.script == SegmentScript && wtHasArg(c.args, "k2") {
			blockOnce.Do(func() { close(blocked) })
			<-gate
		}
		return nil
	}
	ws := &wtSource{
		flags:   wtFlags("f1"),
		flagsCn: 1,
		segs:    []SegmentState{{Name: "s", Active: map[string]int64{"k1": 1}, ChangeNumber: 1}},
		permAt:  2,
		permErr: errors.New("WRONGTYPE source flags unreadable"),
	}
	src := newSegDoneSource(ws)
	if err := e.w.Start(src); err != nil {
		t.Fatal(err)
	}
	src.wait(t)
	wtWaitUntil(t, "the startup resync", func() bool { return e.w.Status().PendingChanges == 0 })
	base := e.client.count()

	e.w.PutSegment("s", []string{"k2"}, nil, 2)
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker did not pick up the first segment change")
	}
	e.w.PutSegment("s", []string{"k3"}, nil, 3)
	e.w.PutSegment("n", []string{"k1"}, nil, 4)
	require.Equal(t, int64(1), e.w.Status().Resyncs, "the change of group n overflows the queue")
	release()
	wtWaitUntil(t, "the live write of group n", func() bool { return e.client.count() == base+2 && e.w.Status().PendingChanges == 0 })

	last := e.client.evals()[base+1]
	name, cursor, _, _ := wtSegArgs(last.args)
	require.Equal(t, "n", name)
	assert.Equal(t, noCursor, cursor, "the first write of a group seen after the overflow sends noCursor")

	ws.segs = append(ws.segs, SegmentState{Name: "n", Active: map[string]int64{"k1": 1}, ChangeNumber: 4})
	e.w.RequestResync()
	e.w.PutSegment("n", []string{"k2"}, nil, 5)
	wtWaitUntil(t, "the write after the resync", func() bool {
		calls := e.client.evals()
		return e.w.Status().PendingChanges == 0 && len(calls) > base+2 && calls[len(calls)-1].script == SegmentScript
	})
	calls := e.client.evals()
	name, cursor, _, _ = wtSegArgs(calls[len(calls)-1].args)
	assert.Equal(t, "n", name)
	assert.Equal(t, int64(5), cursor, "a resync with a Source releases group n, so the next write moves its cursor")
}

// after a skipped entity and a process restart, a resync with a Source rewrites the group and releases
// the cursor. With a nil Source nothing repairs the group, so the skipped entity is never sent again.
func TestRestartAfterSkippedEntityRepairsGroupOnlyWithSource(t *testing.T) {
	cases := []struct {
		name string
		src  bool
	}{{"with source", true}, {"nil source", false}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newWtEnv(t, wtOptions())
			refuse := true
			e.client.fail = func(_ int, c wtCall) error {
				if refuse && wtHasArg(c.args, "bad") {
					return errors.New("PROXY_BAD_ARGS")
				}
				return nil
			}
			if err := e.w.Start(&wtSource{flags: wtFlags("a", "bad", "c"), flagsCn: 5}); err != nil {
				t.Fatal(err)
			}
			wtWaitUntil(t, "the first resync", func() bool { return e.w.Status().RejectedChanges == 1 && e.w.Status().PendingChanges == 0 })
			e.stop()

			refuse = false
			mark := len(e.client.evals())
			w2, err := NewWriter(withScores(e.client), e.w.keys, wtFingerprint, wtOptions(), &wtLogger{})
			require.NoError(t, err)
			t.Cleanup(w2.Stop)
			var src Source
			if tc.src {
				src = &wtSource{flags: wtFlags("a", "bad", "c"), flagsCn: 5}
			}
			if err := w2.Start(src); err != nil {
				t.Fatal(err)
			}
			if !tc.src {
				w2.Stop()
				assert.Equal(t, int64(0), w2.Status().Resyncs)
				for _, c := range e.client.evals()[mark:] {
					assert.False(t, c.script == FlagScript && wtHasArg(c.args, "bad"), "nil source: the skipped entity is never sent again")
				}
				return
			}

			wtWaitUntil(t, "the restart resync", func() bool {
				for _, c := range e.client.evals()[mark:] {
					if c.script == FlagScript && c.args[2] == e.w.keys.FlagCursorField() && wtFlagCursor(c.args) == 5 {
						return true
					}
				}
				return false
			})
			e.w.Stop()
			w2.Stop()
			var repaired bool
			for _, c := range e.client.evals()[mark:] {
				if c.script == FlagScript && c.args[2] == e.w.keys.FlagCursorField() && wtFlagCursor(c.args) == 5 {
					repaired = wtHasArg(c.args, "bad")
				}
			}
			assert.True(t, repaired, "the resync with a Source rewrites the skipped entity under the released cursor")
		})
	}
}

// Same-writer case: the group freeze lives in memory, so only the instance that skipped the entity can
// release it. A RequestResync on that instance with a populated Source must rewrite the skipped entity under the
// released cursor (releaseGroup, writer.go).
func TestRequestResyncRepairsSkippedEntityOnSameWriter(t *testing.T) {
	cases := []struct {
		name     string
		after    []string // the flags the Source holds when the repair resync runs
		repaired bool
	}{
		{"source still holds the skipped entity", []string{"a", "bad", "c"}, true},
		{"source drops the skipped entity", []string{"a", "c"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newWtEnv(t, wtOptions())
			refuse := true
			e.client.fail = func(_ int, c wtCall) error {
				if refuse && wtHasArg(c.args, "bad") {
					return errors.New("PROXY_BAD_ARGS")
				}
				return nil
			}
			src := &wtSource{flags: wtFlags("a", "bad", "c"), flagsCn: 5}
			if err := e.w.Start(src); err != nil {
				t.Fatal(err)
			}
			wtWaitUntil(t, "the first resync", func() bool { return e.w.Status().RejectedChanges == 1 && e.w.Status().PendingChanges == 0 })

			refuse = false
			src.flags = wtFlags(tc.after...)
			mark := len(e.client.evals())
			e.w.RequestResync()
			released := func() bool {
				for _, c := range e.client.evals()[mark:] {
					if c.script == FlagScript && c.args[2] == e.w.keys.FlagCursorField() && wtFlagCursor(c.args) == 5 {
						return true
					}
				}
				return false
			}
			wtWaitUntil(t, "the repair resync under cursor 5", released)
			var sentBad bool
			for _, c := range e.client.evals()[mark:] {
				if c.script == FlagScript && wtHasArg(c.args, "bad") {
					sentBad = true
				}
			}
			assert.Equal(t, tc.repaired, sentBad, "the repair resync rewrites the skipped entity only when the source still holds it")
		})
	}
}

// When the meta hash disappears mid-run, the next write is refused as data loss and a resync restores the source state.
func TestFingerprintMissingMidRunRefusesWriteAndSchedulesResync(t *testing.T) {
	e := newScriptEnv(t)
	w, _ := newRealWriter(t, e, wtOptions())
	src := &wtSource{flags: wtFlags("f1"), flagsCn: 1}
	initialIdle := make(chan struct{})
	repairIdle := make(chan struct{})
	var idleCount atomic.Int32
	w.beforeSelect = func() {
		switch idleCount.Add(1) {
		case 1:
			close(initialIdle)
		case 2:
			close(repairIdle)
		}
	}
	if err := w.Start(src); err != nil {
		t.Fatal(err)
	}
	// The first idle point includes the startup purge, whose fenced scripts must finish before meta is deleted.
	wtWithinDeadline(t, "the initial resync and startup purge", initialIdle, 5*time.Second)

	_, err := e.client.Del(e.keys.MetaUnprefixed())
	require.NoError(t, err)
	e.seedLease(testOwner, testToken)
	w.PutFlags([]dtos.SplitDTO{wtFlag("f2", 2, "ACTIVE")}, nil, 2)
	wtWithinDeadline(t, "the refused write and repairing resync", repairIdle, 5*time.Second)
	w.Stop()

	d := e.dump()
	fk := e.keys.FlagScriptKeys()
	assert.True(t, w.Status().Healthy)
	assert.Equal(t, int64(1), w.Status().DroppedChanges, "the live write was refused, not applied")
	assert.Equal(t, wtFingerprint, d[e.keys.Meta()].Fields[FingerprintField], "the resync recreates the fingerprint")
	assert.Equal(t, "1", d[fk[0]].Fields[e.keys.FlagCursorField()], "the resync restores the source cursor")
	assert.NotContains(t, d[fk[1]].Fields, "f2", "the refused live write did not reach Redis")
}

// cutClient is a real client whose link can be cut: while down, every Eval is refused. cutAfter cuts the link once
// that many segment writes went through (0 never cuts). It records each Eval so a test can see what was sent.
type cutClient struct {
	*redis.PrefixedRedisClient
	mu       sync.Mutex
	down     bool
	cutAfter int
	segs     int
	refused  bool
	evals    []cutEval
}

type cutEval struct {
	script string
	keys   []string
}

func (c *cutClient) Eval(script string, keys []string, args ...interface{}) error {
	c.mu.Lock()
	c.evals = append(c.evals, cutEval{script: script, keys: keys})
	if script == SegmentScript {
		c.segs++
		if c.cutAfter > 0 && c.segs > c.cutAfter {
			c.down = true
		}
	}
	if c.down {
		c.refused = true
		c.mu.Unlock()
		return &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	}
	c.mu.Unlock()
	return c.PrefixedRedisClient.Eval(script, keys, args...)
}

func (c *cutClient) setDown(down bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.down = down
}

func (c *cutClient) wasRefused() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.refused
}

func (c *cutClient) recorded() []cutEval {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]cutEval(nil), c.evals...)
}

// a resync cut off mid pass leaves no cursor ahead of its data, and the restart skips only the
// segments whose cursor is current and whose key count matches.
func TestResyncCrashMidwayRestartKeepsCursorsBehindData(t *testing.T) {
	e := newScriptEnv(t)
	opts := wtOptions()
	opts.BackoffMaxWait = 10 * time.Millisecond
	opts.StopTimeoutMs = 200
	newSource := func() *wtSource {
		return &wtSource{flags: wtFlags("f1", "f2"), flagsCn: 2, segs: []SegmentState{
			{Name: "s1", Active: map[string]int64{"a": 1}, ChangeNumber: 1},
			{Name: "s2", Active: map[string]int64{"b": 2, "c": 2}, ChangeNumber: 2},
			{Name: "s3", Active: map[string]int64{"d": 3}, ChangeNumber: 3},
		}}
	}

	cut := &cutClient{PrefixedRedisClient: e.client, cutAfter: 1}
	w, err := NewWriter(withScores(cut), e.keys, wtFingerprint, opts, &wtLogger{})
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	if err := w.Start(newSource()); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the link cut inside the segment pass", cut.wasRefused)
	w.Stop()

	d := e.dump()
	meta := d[e.keys.Meta()].Fields
	fk := e.keys.FlagScriptKeys()
	assert.Equal(t, "2", meta[e.keys.FlagCursorField()], "the flags cursor is written together with the flags")
	assert.Len(t, d[fk[2]].Scores, 2, "both flags are in Redis")
	assert.Equal(t, "1", meta[e.keys.SegmentCursorField("s1")], "s1 was written before the cut")
	assert.Len(t, d[e.keys.SegmentKeys("s1")[1]].Scores, 1)
	assert.Equal(t, "-1", meta[e.keys.SegmentCursorField("s2")], "the repair ran before the cut, so the cut segment has no current cursor")
	assert.NotContains(t, meta, e.keys.SegmentCursorField("s3"), "a segment after the cut has no cursor")
	assert.Empty(t, d[e.keys.SegmentKeys("s2")[1]].Scores, "no data for the cut segment")
	assert.Empty(t, d[e.keys.SegmentKeys("s3")[1]].Scores, "no data for a later segment")

	restart := &cutClient{PrefixedRedisClient: e.client}
	w2, err := NewWriter(withScores(restart), e.keys, wtFingerprint, opts, &wtLogger{})
	require.NoError(t, err)
	t.Cleanup(w2.Stop)
	src2 := newSegDoneSource(newSource())
	if err := w2.Start(src2); err != nil {
		t.Fatal(err)
	}
	src2.wait(t)
	w2.Stop()

	var checked, written []string
	for _, c := range restart.recorded() {
		switch c.script {
		case SegmentCheckScript:
			checked = append(checked, c.keys[1])
		case SegmentScript:
			written = append(written, c.keys[1])
		}
	}
	assert.Equal(t, []string{e.keys.SegmentKeys("s1")[1]}, checked, "only the segment with a current cursor is checked")
	assert.ElementsMatch(t, []string{e.keys.SegmentKeys("s2")[1], e.keys.SegmentKeys("s3")[1]}, written, "the restart skips s1 and rewrites s2 and s3")

	d = e.dump()
	meta = d[e.keys.Meta()].Fields
	assert.Equal(t, "1", meta[e.keys.SegmentCursorField("s1")])
	assert.Equal(t, "2", meta[e.keys.SegmentCursorField("s2")])
	assert.Equal(t, "3", meta[e.keys.SegmentCursorField("s3")])
	assert.Len(t, d[e.keys.SegmentKeys("s2")[1]].Scores, 2)
	assert.Len(t, d[e.keys.SegmentKeys("s3")[1]].Scores, 1)
}

// a flag that Redis holds and the source no longer lists gets a tombstone at the source cursor.
func TestResyncTombstonesRedisOnlyFlag(t *testing.T) {
	e := newScriptEnv(t)
	require.NoError(t, e.flags(wtFingerprint, 7,
		ent{"a", 5, false, `{"name":"a","changeNumber":5,"status":"ACTIVE"}`},
		ent{"b", 7, false, `{"name":"b","changeNumber":7,"status":"ACTIVE"}`}))
	src := newSegDoneSource(&wtSource{flags: []dtos.SplitDTO{wtFlag("a", 5, "ACTIVE")}, flagsCn: 7})
	w, _ := newRealWriter(t, e, wtOptions())
	require.NoError(t, w.Start(src))
	src.wait(t)
	w.Stop()

	fk := e.keys.FlagScriptKeys()
	d := e.dump()
	assert.Contains(t, d[fk[3]].Scores, "b", "b is tombstoned")
	assert.NotContains(t, d[fk[3]].Scores, "a", "a is listed by the source and stays live")
	assert.Equal(t, float64(7), d[fk[2]].Scores["b"], "b is tombstoned at the source cursor")
	assert.Equal(t, float64(5), d[fk[2]].Scores["a"], "a is untouched")
}

// a rule-based segment that Redis holds and the source no longer lists gets a tombstone at the source cursor.
func TestResyncTombstonesRedisOnlyRuleBasedSegment(t *testing.T) {
	e := newScriptEnv(t)
	require.NoError(t, e.rbs(wtFingerprint, 7,
		ent{"a", 5, false, `{"name":"a","changeNumber":5,"status":"ACTIVE"}`},
		ent{"b", 7, false, `{"name":"b","changeNumber":7,"status":"ACTIVE"}`}))
	src := newSegDoneSource(&wtSource{rbs: []dtos.RuleBasedSegmentDTO{{Name: "a", ChangeNumber: 5, Status: "ACTIVE"}}, rbsCn: 7})
	w, _ := newRealWriter(t, e, wtOptions())
	require.NoError(t, w.Start(src))
	src.wait(t)
	w.Stop()

	rk := e.keys.RuleBasedSegmentScriptKeys()
	d := e.dump()
	assert.Contains(t, d[rk[3]].Scores, "b", "b is tombstoned")
	assert.NotContains(t, d[rk[3]].Scores, "a", "a is listed by the source and stays live")
	assert.Equal(t, float64(7), d[rk[2]].Scores["b"], "b is tombstoned at the source cursor")
	assert.Equal(t, float64(5), d[rk[2]].Scores["a"], "a is untouched")
}

// the startup purge reads meta once, never once per PurgeScript call.
func TestPurgeReadsOnlyPurgeLastField(t *testing.T) {
	keys := wtKeys(t)
	meta := map[string]string{}
	for i := 0; i < 150; i++ {
		meta[keys.SegmentCursorField(fmt.Sprint(i))] = "1"
	}
	c := &wtClient{meta: meta}
	w, err := NewWriter(withScores(c), keys, wtFingerprint, wtOptions(), &wtLogger{})
	require.NoError(t, err)
	require.NoError(t, w.startupPurge())
	assert.Len(t, c.purgeHget, 1, "meta is read once, at the start of the purge")
	assert.Len(t, c.purgeCalls, 2, "one PurgeScript call per flag and rule-based segment index, none per segment")
}

// Reset before Start removes the flags, rule-based segments and segment keys of an earlier run.
func TestResetBeforeStartRemovesStaleState(t *testing.T) {
	e := newScriptEnv(t)
	require.NoError(t, e.flags(wtFingerprint, 3, ent{"stale", 3, false, `{"name":"stale","changeNumber":3,"status":"ACTIVE"}`}))
	require.NoError(t, e.rbs(wtFingerprint, 3, ent{"stale", 3, false, `{"name":"stale","changeNumber":3,"status":"ACTIVE"}`}))
	require.NoError(t, e.segment(wtFingerprint, "stale", 3, []segKey{{"k", 3}}, []segKey{{"r", 3}}))
	w, _ := newRealWriter(t, e, wtOptions())
	require.NoError(t, w.Reset())
	src := newSegDoneSource(&wtSource{flags: []dtos.SplitDTO{wtFlag("fresh", 4, "ACTIVE")}, flagsCn: 4})
	require.NoError(t, w.Start(src))
	src.wait(t)
	w.Stop()

	d := e.dump()
	assert.Equal(t, map[string]float64{"fresh": 4}, d[e.keys.FlagScriptKeys()[2]].Scores, "the source flag is present, the stale one is gone")
	assert.NotContains(t, d[e.keys.FlagScriptKeys()[3]].Scores, "stale")
	assert.NotContains(t, d[e.keys.FlagScriptKeys()[1]].Fields, "stale", "the stale flag JSON is gone")
	assert.NotContains(t, d[e.keys.RuleBasedSegmentScriptKeys()[2]].Scores, "stale", "the stale rule-based segment is gone")
	assert.NotContains(t, d[e.keys.RuleBasedSegmentScriptKeys()[1]].Fields, "stale")
	sk := e.keys.SegmentKeys("stale")
	assert.Empty(t, d[sk[1]].Scores, "the stale segment has no active keys")
	assert.Empty(t, d[sk[2]].Scores, "the stale segment has no tombstones")
	assert.NotContains(t, d[e.keys.Meta()].Fields, e.keys.SegmentCursorField("stale"))
}

// a current segment with keys Redis holds beyond the source loses them, and the next resync finds it intact.
func TestResyncSegmentExtraKeysConverges(t *testing.T) {
	e := newScriptEnv(t)
	require.NoError(t, e.segment(wtFingerprint, "s", 5, []segKey{{"a", 5}, {"b", 5}, {"x", 5}}, nil))
	seg := SegmentState{Name: "s", Active: map[string]int64{"a": 5, "b": 5}, ChangeNumber: 5}
	src := newSegDoneSource(&wtSource{segs: []SegmentState{seg}})
	w, _ := newRealWriter(t, e, wtOptions())
	require.NoError(t, w.Start(src))
	src.wait(t)
	w.Stop()
	assert.Equal(t, map[string]float64{"a": 5, "b": 5}, e.dump()[e.keys.SegmentKeys("s")[1]].Scores, "the extra key x is gone")

	cut := &cutClient{PrefixedRedisClient: e.client}
	w2, err := NewWriter(withScores(cut), e.keys, wtFingerprint, wtOptions(), &wtLogger{})
	require.NoError(t, err)
	t.Cleanup(w2.Stop)
	src2 := newSegDoneSource(&wtSource{segs: []SegmentState{seg}})
	require.NoError(t, w2.Start(src2))
	src2.wait(t)
	w2.Stop()

	checks, segWrites := 0, 0
	for _, c := range cut.recorded() {
		switch c.script {
		case SegmentCheckScript:
			checks++
		case SegmentScript:
			segWrites++
		}
	}
	assert.Equal(t, 1, checks, "the second resync checks the segment")
	assert.Zero(t, segWrites, "the second resync writes no segment")
}

// DeleteSegmentKeys removes one segment's keys and nothing else; an invalid name is refused and deletes nothing.
func TestDeleteSegmentKeysLeavesOthers(t *testing.T) {
	e := newScriptEnv(t)
	require.NoError(t, e.segment(wtFingerprint, "s1", 5, []segKey{{"a", 5}}, []segKey{{"r", 5}}))
	require.NoError(t, e.segment(wtFingerprint, "s2", 6, []segKey{{"b", 6}}, []segKey{{"q", 6}}))
	w, _ := newRealWriter(t, e, wtOptions())
	require.NoError(t, w.DeleteSegmentKeys("s1"))

	s1, s2 := e.keys.SegmentKeys("s1"), e.keys.SegmentKeys("s2")
	d := e.dump()
	for _, k := range s1[1:] {
		assert.NotContains(t, d, k, "the keys of s1 are deleted")
	}
	assert.Equal(t, map[string]float64{"b": 6}, d[s2[1]].Scores)
	assert.Equal(t, map[string]float64{"q": 6}, d[s2[2]].Scores)
	assert.Contains(t, d, s2[3])
	meta := d[e.keys.Meta()].Fields
	assert.Equal(t, "-1", meta[e.keys.SegmentCursorField("s1")], "the cursor of s1 is reset to -1")
	assert.Equal(t, "6", meta[e.keys.SegmentCursorField("s2")], "the cursor of s2 is untouched")

	for _, name := range []string{"s*", "", "a[b]"} {
		assert.ErrorIs(t, w.DeleteSegmentKeys(name), ErrInvalidSegmentName, name)
	}
	assert.Equal(t, map[string]float64{"b": 6}, e.dump()[s2[1]].Scores, "an invalid name deletes nothing")
}

// the repair deletes the keys of one segment and resets its cursor to -1 in the same script; the other segment and the
// fingerprint are untouched
func TestRepairResetsCursorWithDelete(t *testing.T) {
	e := newScriptEnv(t)
	require.NoError(t, e.segment(wtFingerprint, "s1", 100, []segKey{{"a", 5}}, []segKey{{"r", 5}}))
	require.NoError(t, e.segment(wtFingerprint, "s2", 6, []segKey{{"b", 6}}, []segKey{{"q", 6}}))
	w, _ := newRealWriter(t, e, wtOptions())
	before := e.dump()[e.keys.Meta()].Fields
	require.NoError(t, w.DeleteSegmentKeys("s1"))

	d := e.dump()
	s1, s2 := e.keys.SegmentKeys("s1"), e.keys.SegmentKeys("s2")
	for _, k := range s1[1:] {
		assert.NotContains(t, d, k, "the keys of s1 are deleted")
	}
	assert.Equal(t, map[string]float64{"b": 6}, d[s2[1]].Scores)
	want := map[string]string{}
	for k, v := range before {
		want[k] = v
	}
	want[e.keys.SegmentCursorField("s1")] = "-1"
	assert.Equal(t, want, d[e.keys.Meta()].Fields, "only the cursor of s1 changes in meta")
}

// a meta key of another type makes the repair script fail with the typed marker, and it deletes nothing
func TestRepairScriptWrongTypeMeta(t *testing.T) {
	e := newScriptEnv(t)
	require.NoError(t, e.segment(wtFingerprint, "s1", 5, []segKey{{"a", 5}}, []segKey{{"r", 5}}))
	opts := wtOptions()
	opts.MaxAttempts = 2
	opts.BackoffMaxWait = 10 * time.Millisecond
	w, _ := newRealWriter(t, e, opts)
	require.NoError(t, e.client.Eval("return redis.call('SET', KEYS[1], 'x')", []string{e.keys.Meta()}))

	err := w.DeleteSegmentKeys("s1")
	assert.True(t, ErrorHasMarker(err, MetaWrongTypeMarker), "meta WRONGTYPE must return the typed marker, got %v", err)
	s1 := e.keys.SegmentKeys("s1")
	for _, k := range s1[1:] {
		assert.Contains(t, e.names(), k, "a refused repair deletes nothing: %s", k)
	}
}

// segFailClient fails the segment write and passes every other script through
type segFailClient struct {
	*redis.PrefixedRedisClient
}

func (c *segFailClient) Eval(script string, keys []string, args ...interface{}) error {
	if script == SegmentScript {
		return errors.New("injected segment write failure")
	}
	return c.PrefixedRedisClient.Eval(script, keys, args...)
}

// a segment with a current cursor but a wrong key count is repaired: when the rewrite then fails, the cursor stays -1
// in Redis, so a restart does not read the partial segment as current
func TestRepairCountMismatchSurvivesFailedRewrite(t *testing.T) {
	e := newScriptEnv(t)
	require.NoError(t, e.segment(wtFingerprint, "s", 5, []segKey{{"a", 5}, {"b", 5}}, nil))
	opts := wtOptions()
	opts.MaxAttempts = 2
	opts.BackoffMaxWait = 10 * time.Millisecond
	w, err := NewWriter(withScores(&segFailClient{PrefixedRedisClient: e.client}), e.keys, wtFingerprint, opts, &wtLogger{})
	require.NoError(t, err)
	t.Cleanup(w.Stop)

	fields := e.dump()[e.keys.Meta()].Fields
	seg := SegmentState{Name: "s", Active: map[string]int64{"a": 5}, ChangeNumber: 5}
	require.Error(t, w.syncSegment(seg, e.keys.SegmentCursorField("s"), fields, false))
	assert.Equal(t, "-1", e.dump()[e.keys.Meta()].Fields[e.keys.SegmentCursorField("s")])
}

// a key Redis holds beyond the source's members of a listed segment (same cursor, extra member) is removed by the
// resync rewrite, and the members the source lists stay.
func TestResyncRemovesStaleSegmentKeyBeyondSource(t *testing.T) {
	e := newScriptEnv(t)
	require.NoError(t, e.segment(wtFingerprint, "keep", 5, []segKey{{"a", 5}, {"zombie", 5}}, nil))
	seg := SegmentState{Name: "keep", Active: map[string]int64{"a": 5}, ChangeNumber: 5}
	src := newSegDoneSource(&wtSource{segs: []SegmentState{seg}})
	w, _ := newRealWriter(t, e, wtOptions())
	require.NoError(t, w.Start(src))
	src.wait(t)
	w.Stop()

	active := e.keys.SegmentKeys("keep")[1]
	assert.Equal(t, map[string]float64{"a": 5}, e.dump()[active].Scores, "the member Redis holds beyond the source is deleted")
}

// a failed segment stream leaves the segments Redis holds in place.
func TestResyncSegmentStreamErrorDropsNothing(t *testing.T) {
	e := newScriptEnv(t)
	require.NoError(t, e.segment(wtFingerprint, "gone", 6, []segKey{{"b", 6}}, nil))
	opts := wtOptions()
	src := newSegDoneSource(&wtSource{segsFails: 100})
	w, _ := newRealWriter(t, e, opts)
	require.NoError(t, w.Start(src))
	wtWaitUntil(t, "the stream is retried up to MaxAttempts", func() bool { return int(src.calls.Load()) >= opts.MaxAttempts })
	w.Stop()
	assert.Contains(t, e.dump(), e.keys.SegmentKeys("gone")[1], "nothing is deleted")
}

// An empty source (nothing listed, no change number) is no evidence of removal, so a resync against it keeps
// the flags, rule-based segments and segments Redis holds, even when their stored JSON carries a real change number.
func TestResyncEmptySourceKeepsRedisState(t *testing.T) {
	e := newScriptEnv(t)
	require.NoError(t, e.flags(wtFingerprint, 100, ent{"a", 100, false, `{"name":"a","changeNumber":100,"status":"ACTIVE"}`}))
	require.NoError(t, e.rbs(wtFingerprint, 100, ent{"r", 100, false, `{"name":"r","changeNumber":100,"status":"ACTIVE"}`}))
	require.NoError(t, e.segment(wtFingerprint, "s", 5, []segKey{{"k", 5}}, nil))
	src := newSegDoneSource(&wtSource{flagsCn: -1, rbsCn: -1})
	w, _ := newRealWriter(t, e, wtOptions())
	require.NoError(t, w.Start(src))
	src.wait(t)
	w.Stop()

	d := e.dump()
	assert.Equal(t, float64(100), d[e.keys.FlagScriptKeys()[2]].Scores["a"], "the flag stays in the index")
	assert.NotContains(t, d[e.keys.FlagScriptKeys()[3]].Scores, "a", "the flag is not tombstoned")
	assert.Equal(t, float64(100), d[e.keys.RuleBasedSegmentScriptKeys()[2]].Scores["r"])
	assert.NotContains(t, d[e.keys.RuleBasedSegmentScriptKeys()[3]].Scores, "r")
	assert.Equal(t, map[string]float64{"k": 5}, d[e.keys.SegmentKeys("s")[1]].Scores, "the segment is not dropped")
	assert.Contains(t, d[e.keys.Meta()].Fields, e.keys.SegmentCursorField("s"))
}

// A dropped segment write freezes the segment's group; the next resync releases it and rewrites the segment even though
// Redis looks current (stored cursor and key count match the source). The source holds x where Redis holds b, so only a
// rewrite makes x appear.
func TestResyncRewritesSegmentAfterDroppedWrite(t *testing.T) {
	e := newScriptEnv(t)
	seg := SegmentState{Name: "s", Active: map[string]int64{"a": 5, "x": 6}, ChangeNumber: 6}
	require.NoError(t, e.segment(wtFingerprint, "s", 6, []segKey{{"a", 5}, {"b", 6}}, nil))
	cut := &cutClient{PrefixedRedisClient: e.client}
	opts := wtOptions()
	opts.BackoffMaxWait = 20 * time.Millisecond
	w, err := NewWriter(withScores(cut), e.keys, wtFingerprint, opts, &wtLogger{})
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	src := newSegDoneSource(&wtSource{segs: []SegmentState{seg}})
	require.NoError(t, w.Start(src))
	src.wait(t)
	require.NotContains(t, e.dump()[e.keys.SegmentKeys("s")[1]].Scores, "x", "an intact-looking segment is not rewritten")

	cut.setDown(true)
	w.PutSegment("s", []string{"c"}, nil, 7)
	wtWaitUntil(t, "the segment write used all its attempts", func() bool {
		cut.mu.Lock()
		defer cut.mu.Unlock()
		return cut.segs >= opts.MaxAttempts
	})
	cut.setDown(false)
	wtWaitUntil(t, "the resync rewrites the frozen segment", func() bool {
		return e.dump()[e.keys.SegmentKeys("s")[1]].Scores["x"] == 6
	})
}

func TestSegmentIntactSendsTombstoneCount(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	_, err := e.w.segmentIntact(SegmentState{Name: "up", Active: map[string]int64{"a": 1}, Removed: map[string]int64{"r1": 2, "r2": 3}, ChangeNumber: 3})
	require.NoError(t, err)
	require.Len(t, e.client.checks, 1)
	assert.Equal(t, []interface{}{1, "up", 2}, e.client.checks[0].args, "active count, name, tombstone count")
}

// midRewriteClient is a real client that logs the cursor of every segment write. Once armed it can run a hook after the
// first segment write of the rewrite, and refuse every later segment write with a transient error.
type midRewriteClient struct {
	*redis.PrefixedRedisClient
	mu      sync.Mutex
	armed   bool
	refuse  bool
	calls   int
	onFirst func()
	sent    []int64
}

func (c *midRewriteClient) Eval(script string, keys []string, args ...interface{}) error {
	if script != SegmentScript {
		return c.PrefixedRedisClient.Eval(script, keys, args...)
	}
	c.mu.Lock()
	if c.armed {
		c.calls++
	}
	n, refuse, onFirst := c.calls, c.armed && c.refuse, c.onFirst
	c.mu.Unlock()
	if refuse && n > 1 {
		return &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	}
	err := c.PrefixedRedisClient.Eval(script, keys, args...)
	_, cursor, _, _ := wtSegArgs(args)
	c.mu.Lock()
	c.sent = append(c.sent, cursor)
	c.mu.Unlock()
	if n == 1 && onFirst != nil {
		onFirst()
	}
	return err
}

func (c *midRewriteClient) lastCursor() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sent[len(c.sent)-1]
}

// newMidRewriteWriter builds an unstarted Writer with one-key chunks over a segment "s" that a live change wrote up to cursor 5
func newMidRewriteWriter(t *testing.T, e *scriptEnv) (*Writer, *midRewriteClient) {
	t.Helper()
	opts := wtOptions()
	opts.ChunkSize = 1
	opts.BackoffMaxWait = 5 * time.Millisecond
	c := &midRewriteClient{PrefixedRedisClient: e.client}
	w, err := NewWriter(withScores(c), e.keys, wtFingerprint, opts, &wtLogger{})
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	_, err = w.writeSegment("s", []segmentKey{{key: "a", cn: 5}}, nil, 5, false)
	require.NoError(t, err)
	require.Equal(t, "5", e.dump()[e.keys.Meta()].Fields[e.keys.SegmentCursorField("s")])
	return w, c
}

// a Stop during a segment rewrite leaves the segment partly written; the next live change for it must not raise the
// stored cursor over that partial rewrite
func TestResyncSegmentStopMidRewriteFreezesLiveChange(t *testing.T) {
	e := newScriptEnv(t)
	w, c := newMidRewriteWriter(t, e)
	seg := SegmentState{Name: "s", Active: map[string]int64{"a": 5, "b": 9, "c": 9}, ChangeNumber: 9}
	field := e.keys.SegmentCursorField("s")
	c.armed, c.onFirst = true, w.Stop
	w.resyncPass = true

	err := w.resyncSegment(seg, e.dump()[e.keys.Meta()].Fields)
	require.ErrorIs(t, err, errStopped)

	w.resyncPass = false
	_, err = w.writeSegment("s", []segmentKey{{key: "z", cn: 10}}, nil, 10, false)
	require.NoError(t, err)
	assert.Equal(t, noCursor, c.lastCursor(), "the live change carries no cursor over a partial rewrite")
	cursor, perr := ParseCursor(e.dump()[e.keys.Meta()].Fields[field])
	require.NoError(t, perr)
	assert.LessOrEqual(t, cursor, int64(5), "the stored cursor did not pass the data the rewrite had written")
}

// a rewrite dropped after transient errors leaves the segment partly written; the next live change must not send the
// cursor of an earlier write (g.last) or its own
func TestResyncSegmentDroppedMidRewriteFreezesLiveChange(t *testing.T) {
	e := newScriptEnv(t)
	w, c := newMidRewriteWriter(t, e)
	seg := SegmentState{Name: "s", Active: map[string]int64{"a": 5, "b": 9, "c": 9}, ChangeNumber: 9}
	field := e.keys.SegmentCursorField("s")
	c.armed, c.refuse = true, true
	w.resyncPass = true

	err := w.resyncSegment(seg, e.dump()[e.keys.Meta()].Fields)
	require.ErrorIs(t, err, errDropped)

	c.mu.Lock()
	c.refuse = false
	c.mu.Unlock()
	w.resyncPass = false
	_, err = w.writeSegment("s", []segmentKey{{key: "z", cn: 10}}, nil, 10, false)
	require.NoError(t, err)
	assert.Equal(t, noCursor, c.lastCursor(), "the live change sends neither its own cursor nor the stale last one")
	cursor, perr := ParseCursor(e.dump()[e.keys.Meta()].Fields[field])
	require.NoError(t, perr)
	assert.LessOrEqual(t, cursor, int64(5))
}

// a segment whose stored cursor is behind the source is rewritten from scratch: a key the cloud removed while the
// proxy was down must not stay active under the new cursor
func TestResyncBehindSegmentDropsKeyRemovedInSource(t *testing.T) {
	e := newScriptEnv(t)
	require.NoError(t, e.segment(wtFingerprint, "s", 5, []segKey{{"a", 5}, {"b", 5}}, nil))
	seg := SegmentState{Name: "s", Active: map[string]int64{"a": 5}, ChangeNumber: 6}
	src := newSegDoneSource(&wtSource{segs: []SegmentState{seg}})
	w, _ := newRealWriter(t, e, wtOptions())
	require.NoError(t, w.Start(src))
	src.wait(t)
	w.Stop()

	d := e.dump()
	assert.Equal(t, map[string]float64{"a": 5}, d[e.keys.SegmentKeys("s")[1]].Scores, "the key the source no longer holds is gone")
	assert.Equal(t, "6", d[e.keys.Meta()].Fields[e.keys.SegmentCursorField("s")])
}

// a frozen segment (a dropped write) is rewritten from scratch too, and a rewrite that fails after the repair leaves the cursor at -1
func TestRepairBeforeEveryRewriteSurvivesFailedRewrite(t *testing.T) {
	e := newScriptEnv(t)
	require.NoError(t, e.segment(wtFingerprint, "s", 5, []segKey{{"a", 5}, {"b", 5}}, nil))
	opts := wtOptions()
	opts.MaxAttempts = 2
	opts.BackoffMaxWait = 10 * time.Millisecond
	w, err := NewWriter(withScores(&segFailClient{PrefixedRedisClient: e.client}), e.keys, wtFingerprint, opts, &wtLogger{})
	require.NoError(t, err)
	t.Cleanup(w.Stop)

	field := e.keys.SegmentCursorField("s")
	fields := e.dump()[e.keys.Meta()].Fields
	seg := SegmentState{Name: "s", Active: map[string]int64{"a": 5}, ChangeNumber: 6}
	require.Error(t, w.syncSegment(seg, field, fields, false), "behind: the cursor 5 is below the source cursor 6")
	assert.Equal(t, "-1", e.dump()[e.keys.Meta()].Fields[field])
	assert.NotContains(t, e.dump(), e.keys.SegmentKeys("s")[1], "the old keys went with the repair")
}

// partialSegSource lists its segments in order and fails once, after the first segment was visited
type partialSegSource struct {
	segs   []SegmentState
	failed bool
}

func (s *partialSegSource) Flags() ([]dtos.SplitDTO, int64, error) { return nil, -1, nil }

func (s *partialSegSource) RuleBasedSegments() ([]dtos.RuleBasedSegmentDTO, int64, error) {
	return nil, -1, nil
}

func (s *partialSegSource) Segments(visit func(SegmentState) error) error {
	for i, seg := range s.segs {
		if err := visit(seg); err != nil {
			return err
		}
		if i == 0 && !s.failed {
			s.failed = true
			return errors.New("local state busy")
		}
	}
	return nil
}

// F3-02: a retry of the segment stream skips the segments the failed attempt already rewrote
func TestResyncSegmentStreamRetrySkipsFinishedSegments(t *testing.T) {
	e := newScriptEnv(t)
	cut := &cutClient{PrefixedRedisClient: e.client}
	opts := wtOptions()
	opts.BackoffMaxWait = 10 * time.Millisecond
	w, err := NewWriter(withScores(cut), e.keys, wtFingerprint, opts, &wtLogger{})
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	src := &partialSegSource{segs: []SegmentState{
		{Name: "a", Active: map[string]int64{"k": 5}, ChangeNumber: 5},
		{Name: "b", Active: map[string]int64{"k": 6}, ChangeNumber: 6},
	}}

	require.NoError(t, w.resync(src))

	repairs := map[string]int{}
	for _, c := range cut.evals {
		if c.script == SegmentRepairScript {
			repairs[c.keys[1]]++
		}
	}
	assert.Equal(t, 1, repairs[e.keys.SegmentKeys("a")[1]], "the finished segment is not rewritten by the retry")
	assert.Equal(t, 1, repairs[e.keys.SegmentKeys("b")[1]])
	d := e.dump()
	assert.Equal(t, map[string]float64{"k": 5}, d[e.keys.SegmentKeys("a")[1]].Scores)
	assert.Equal(t, map[string]float64{"k": 6}, d[e.keys.SegmentKeys("b")[1]].Scores)
}

// FME-22637: a flag Redis holds above the source cursor was written by a writer that is ahead of this source, so
// the resync must not tombstone it, whatever the source lists.
func TestResyncKeepsFlagNewerThanSourceCursor(t *testing.T) {
	e := newScriptEnv(t)
	require.NoError(t, e.flags(wtFingerprint, 300, ent{"G", 300, false, `{"name":"G","changeNumber":300,"status":"ACTIVE"}`}))
	w, log := newRealWriter(t, e, wtOptions())
	src := &wtSource{flags: []dtos.SplitDTO{wtFlag("keep", 250, "ACTIVE")}, flagsCn: 250}

	require.NoError(t, w.resync(src))

	d := e.dump()
	assert.NotContains(t, d[e.keys.FlagScriptKeys()[3]].Scores, "G", "G is not tombstoned")
	assert.Equal(t, float64(300), d[e.keys.FlagScriptKeys()[2]].Scores["G"], "G keeps its change number")
	assert.Contains(t, d[e.keys.FlagScriptKeys()[1]].Fields, "G", "G stays in the flag data")
	assert.Contains(t, log.infoText(), "1 stored flags are newer than the source cursor 250", "the skip count is logged at Info")
}

// FME-22637: the same guard for rule-based segments
func TestResyncKeepsRuleBasedSegmentNewerThanSourceCursor(t *testing.T) {
	e := newScriptEnv(t)
	require.NoError(t, e.rbs(wtFingerprint, 300, ent{"R", 300, false, `{"name":"R","changeNumber":300,"status":"ACTIVE"}`}))
	w, log := newRealWriter(t, e, wtOptions())
	src := &wtSource{rbs: []dtos.RuleBasedSegmentDTO{{Name: "keep", ChangeNumber: 250, Status: "ACTIVE"}}, rbsCn: 250}

	require.NoError(t, w.resync(src))

	d := e.dump()
	assert.NotContains(t, d[e.keys.RuleBasedSegmentScriptKeys()[3]].Scores, "R", "R is not tombstoned")
	assert.Equal(t, float64(300), d[e.keys.RuleBasedSegmentScriptKeys()[2]].Scores["R"])
	assert.Contains(t, log.infoText(), "1 stored rule-based segments are newer than the source cursor 250")
}

// FME-22637: an entity at or below the source cursor that the source does not list is still tombstoned
func TestResyncStillTombstonesEntitiesBelowSourceCursor(t *testing.T) {
	e := newScriptEnv(t)
	require.NoError(t, e.flags(wtFingerprint, 200, ent{"old", 200, false, `{"name":"old","changeNumber":200,"status":"ACTIVE"}`}))
	require.NoError(t, e.rbs(wtFingerprint, 200, ent{"rold", 200, false, `{"name":"rold","changeNumber":200,"status":"ACTIVE"}`}))
	w, log := newRealWriter(t, e, wtOptions())
	src := &wtSource{
		flags: []dtos.SplitDTO{wtFlag("keep", 250, "ACTIVE")}, flagsCn: 250,
		rbs: []dtos.RuleBasedSegmentDTO{{Name: "rkeep", ChangeNumber: 250, Status: "ACTIVE"}}, rbsCn: 250,
	}

	require.NoError(t, w.resync(src))

	d := e.dump()
	assert.Equal(t, float64(250), d[e.keys.FlagScriptKeys()[2]].Scores["old"], "tombstone at the source cursor")
	assert.Contains(t, d[e.keys.FlagScriptKeys()[3]].Scores, "old")
	assert.Contains(t, d[e.keys.RuleBasedSegmentScriptKeys()[3]].Scores, "rold")
	assert.NotContains(t, log.infoText(), "newer than the source cursor", "nothing was skipped")
}

// FME-22637: the boundary is strict. A stored entity exactly at the source cursor is not newer than it, so it is
// tombstoned as before; one change number above is kept.
func TestResyncTombstonesEntitiesExactlyAtSourceCursor(t *testing.T) {
	e := newScriptEnv(t)
	body := func(name string, cn int64) string {
		return fmt.Sprintf(`{"name":%q,"changeNumber":%d,"status":"ACTIVE"}`, name, cn)
	}
	require.NoError(t, e.flags(wtFingerprint, 251, ent{"at", 250, false, body("at", 250)}, ent{"above", 251, false, body("above", 251)}))
	require.NoError(t, e.rbs(wtFingerprint, 251, ent{"rat", 250, false, body("rat", 250)}, ent{"rabove", 251, false, body("rabove", 251)}))
	w, _ := newRealWriter(t, e, wtOptions())
	src := &wtSource{
		flags: []dtos.SplitDTO{wtFlag("keep", 250, "ACTIVE")}, flagsCn: 250,
		rbs: []dtos.RuleBasedSegmentDTO{{Name: "rkeep", ChangeNumber: 250, Status: "ACTIVE"}}, rbsCn: 250,
	}

	require.NoError(t, w.resync(src))

	d := e.dump()
	assert.Contains(t, d[e.keys.FlagScriptKeys()[3]].Scores, "at", "a flag at the cursor is tombstoned")
	assert.NotContains(t, d[e.keys.FlagScriptKeys()[3]].Scores, "above", "a flag above the cursor is kept")
	assert.Contains(t, d[e.keys.RuleBasedSegmentScriptKeys()[3]].Scores, "rat")
	assert.NotContains(t, d[e.keys.RuleBasedSegmentScriptKeys()[3]].Scores, "rabove")
}

// FME-22637: both flag cursors are equal, and a newer rule-based segment in Redis references segment S, whose own cursor
// is above them. The local source does not list S, but a resync never deletes a segment for that reason: S survives
// while the listed T is updated.
func TestResyncKeepsUnlistedSegmentWithEqualFlagCursors(t *testing.T) {
	e := newScriptEnv(t)
	require.NoError(t, e.flags(wtFingerprint, 300))
	require.NoError(t, e.rbs(wtFingerprint, 300))
	require.NoError(t, e.segment(wtFingerprint, "S", 400, []segKey{{"a", 400}}, nil))
	require.NoError(t, e.segment(wtFingerprint, "T", 100, []segKey{{"t0", 100}}, nil))
	w, _ := newRealWriter(t, e, wtOptions())
	src := &wtSource{
		flags: []dtos.SplitDTO{wtFlag("keep", 300, "ACTIVE")}, flagsCn: 300, rbsCn: 300,
		segs: []SegmentState{{Name: "T", Active: map[string]int64{"t0": 100, "t1": 200}, ChangeNumber: 200}},
	}

	require.NoError(t, w.resync(src))

	d := e.dump()
	assert.Equal(t, "400", d[e.keys.Meta()].Fields[e.keys.SegmentCursorField("S")], "S keeps its cursor")
	assert.Equal(t, map[string]float64{"a": 400}, d[e.keys.SegmentKeys("S")[1]].Scores, "S keeps its keys")
	assert.Equal(t, "200", d[e.keys.Meta()].Fields[e.keys.SegmentCursorField("T")], "T is updated")
	assert.Equal(t, map[string]float64{"t0": 100, "t1": 200}, d[e.keys.SegmentKeys("T")[1]].Scores)
}

// FME-22637: an empty local segment list is not evidence of anything either
func TestResyncEmptySegmentListKeepsRedisSegments(t *testing.T) {
	e := newScriptEnv(t)
	require.NoError(t, e.flags(wtFingerprint, 300))
	require.NoError(t, e.segment(wtFingerprint, "S", 400, []segKey{{"a", 400}}, nil))
	w, _ := newRealWriter(t, e, wtOptions())
	src := &wtSource{flags: []dtos.SplitDTO{wtFlag("keep", 300, "ACTIVE")}, flagsCn: 300}

	require.NoError(t, w.resync(src))

	d := e.dump()
	assert.Equal(t, "400", d[e.keys.Meta()].Fields[e.keys.SegmentCursorField("S")])
	assert.Contains(t, d, e.keys.SegmentKeys("S")[1])
}

// seedAheadSegment puts segment S in Redis at cursor 300 with three active keys and returns a local state that is
// older (cursor 250) and holds one key, so counts differ and the cursor is strictly lower than Redis.
func seedAheadSegment(t *testing.T, e *scriptEnv) SegmentState {
	t.Helper()
	require.NoError(t, e.segment(wtFingerprint, "S", 300, []segKey{{"a", 300}, {"b", 300}, {"c", 300}}, nil))
	return SegmentState{Name: "S", Active: map[string]int64{"a": 250}, ChangeNumber: 250}
}

func assertSegmentUntouched(t *testing.T, e *scriptEnv) {
	t.Helper()
	d := e.dump()
	assert.Equal(t, map[string]float64{"a": 300, "b": 300, "c": 300}, d[e.keys.SegmentKeys("S")[1]].Scores, "the newer keys stay")
	assert.Equal(t, "300", d[e.keys.Meta()].Fields[e.keys.SegmentCursorField("S")], "the newer cursor stays")
}

// FME-22637: a listed segment that Redis holds at a higher cursor is never deleted and rewritten from older local state
func TestResyncDoesNotRollBackSegmentWhenRedisIsAhead(t *testing.T) {
	e := newScriptEnv(t)
	local := seedAheadSegment(t, e)
	w, log := newRealWriter(t, e, wtOptions())
	src := &wtSource{flags: []dtos.SplitDTO{wtFlag("keep", 250, "ACTIVE")}, flagsCn: 250, segs: []SegmentState{local}}

	require.NoError(t, w.resync(src))

	assertSegmentUntouched(t, e)
	assert.Contains(t, log.infoText(), "1 segments are ahead in Redis of the local state", "one aggregated Info line")
}

// FME-22637: the in-pass cursor must not drop to the source value after a skip, or a retry of the source stream
// (which revisits the segment with the same fields map) would see a "current" cursor with other counts and rewrite
func TestResyncSegmentRetryKeepsObservedCursor(t *testing.T) {
	e := newScriptEnv(t)
	local := seedAheadSegment(t, e)
	w, log := newRealWriter(t, e, wtOptions())
	fields := e.dump()[e.keys.Meta()].Fields

	require.NoError(t, w.resyncSegment(local, fields))
	assert.Equal(t, "300", fields[e.keys.SegmentCursorField("S")], "the observed cursor is kept after a skip")
	require.NoError(t, w.resyncSegment(local, fields), "the retry revisits the segment")

	assertSegmentUntouched(t, e)
	assert.Empty(t, log.warnText(), "a segment that is ahead but not frozen only counts in the Info summary")
}

// FME-22637: a group that a dropped write froze is rewritten even when Redis looks current, but not when Redis is ahead
func TestResyncFrozenSegmentNotRewrittenWhenRedisIsAhead(t *testing.T) {
	e := newScriptEnv(t)
	local := seedAheadSegment(t, e)
	w, log := newRealWriter(t, e, wtOptions())
	w.freezeOf(e.keys.SegmentCursorField("S")).freezeWhole()
	fields := e.dump()[e.keys.Meta()].Fields

	require.NoError(t, w.resyncSegment(local, fields))

	assertSegmentUntouched(t, e)
	assert.True(t, w.freezeOf(e.keys.SegmentCursorField("S")).whole, "the freeze stays, so a caught-up resync repairs the lost write")
	assert.True(t, w.skipsSeen, "the pass left a frozen group unrepaired, so it must not clear the overflow state")
	g := w.freezeOf(e.keys.SegmentCursorField("S"))
	assert.True(t, g.ahead, "the pass records that a live write at the Redis cursor repairs the group")
	assert.Equal(t, int64(300), g.aheadOf)
	assert.Contains(t, log.warnText(), `segment "S" stays frozen, Redis cursor 300 is ahead of the source cursor 250;`, "the log names the segment and both cursors")
}

// FME-22637: a segment tombstone is never purged in Redis, by the inline expiry of a later write or by the purge
// pass. Both segments get a removal older than the retention and a later addition. A boot from Redis then reads the
// removal and the cursor, which is what Bolt serves for a "since" before the removal.
func TestSegmentTombstonesSurviveBothPurgePaths(t *testing.T) {
	e := newScriptEnv(t)
	flag := rdFlagWithSegments("f", 10, "inline", "purged")
	raw, err := json.Marshal(flag)
	require.NoError(t, err)
	require.NoError(t, e.flags(testFp, 10, ent{"f", 10, false, string(raw)}))
	for _, name := range []string{"inline", "purged"} {
		require.NoError(t, e.segmentWithRetention(testFp, testLongRetention, name, 5, []segKey{{"kept", 3}}, []segKey{{"old", 5}}))
	}
	base := updatedAt(t, e.dump(), e.keys.Meta())
	e.advanceClock(t, base, func() error {
		return e.segmentWithRetention(testFp, testLongRetention, "inline", 5, nil, nil)
	})

	// inline path: a later addition with a retention of 1 ms would expire the older tombstone
	require.NoError(t, e.segmentWithRetention(testFp, 1, "inline", 9, []segKey{{"later", 9}}, nil))
	// purge path: a writer with a retention of 1 ms
	require.NoError(t, e.segmentWithRetention(testFp, testLongRetention, "purged", 9, []segKey{{"later", 9}}, nil))
	opts := wtOptions()
	opts.Retention = time.Millisecond
	w, err := NewWriter(withScores(e.client), e.keys, testFp, opts, &wtLogger{})
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	require.NoError(t, w.purge())

	d := e.dump()
	for _, name := range []string{"inline", "purged"} {
		sk := e.keys.SegmentKeys(name)
		assert.Equal(t, map[string]float64{"old": 5}, d[sk[2]].Scores, name+": the tombstone survives")
		assert.Contains(t, d[sk[3]].Scores, "old", name+": its removal clock entry survives")
	}

	rc, err := NewReadClient(&config.RedisConfig{Host: "localhost", Port: 6379, Network: "tcp", Prefix: e.prefix})
	require.NoError(t, err)
	t.Cleanup(func() { _ = rc.Close() })
	rkeys, err := NewKeys(rc.Prefix(), "test-api-key", "")
	require.NoError(t, err)
	reader, err := NewReader(rc, rkeys, testFp)
	require.NoError(t, err)
	segs := map[string]SegmentState{}
	state, err := reader.Read(context.Background(), func(s SegmentState) error { segs[s.Name] = s; return nil })
	require.NoError(t, err)
	require.Equal(t, BootValid, state.Status, state.Reason)
	for _, name := range []string{"inline", "purged"} {
		assert.Equal(t, map[string]int64{"old": 5}, segs[name].Removed, name+": boot reads the removal")
		assert.Equal(t, map[string]int64{"kept": 3, "later": 9}, segs[name].Active)
		assert.Equal(t, int64(9), state.SegmentCursors[name], name+": the cursor matches the last change")
	}
}

// FME-22637: flag and rule-based segment tombstones still expire (retention 168h by default); only segments stopped
func TestFlagAndRuleBasedSegmentTombstonesStillExpire(t *testing.T) {
	e := newScriptEnv(t)
	require.NoError(t, e.flags(testFp, 5, ent{"f", 5, true, `{"name":"f","changeNumber":5,"status":"ARCHIVED"}`}))
	require.NoError(t, e.rbs(testFp, 5, ent{"r", 5, true, `{"name":"r","changeNumber":5,"status":"ARCHIVED"}`}))
	base := updatedAt(t, e.dump(), e.keys.Meta())
	e.advanceClock(t, base, func() error { return e.flags(testFp, 5) })
	opts := wtOptions()
	opts.Retention = time.Millisecond
	w, err := NewWriter(withScores(e.client), e.keys, testFp, opts, &wtLogger{})
	require.NoError(t, err)
	t.Cleanup(w.Stop)

	require.NoError(t, w.purge())

	d := e.dump()
	assert.NotContains(t, d, e.keys.FlagScriptKeys()[3], "the flag tombstone expired")
	assert.NotContains(t, d, e.keys.RuleBasedSegmentScriptKeys()[3], "the rule-based segment tombstone expired")
}

// F3-04: a flag Redis holds but the source does not list is tombstoned at the source cursor, so a restored proxy that
// serves "since N" with N below the cursor reports the removal. A stored change number above the cursor is kept live
// (FME-22637).
func TestResyncTombstonesRedisOnlyEntitiesAtSourceCursor(t *testing.T) {
	e := newScriptEnv(t)
	json := func(name string, cn int64) string {
		return fmt.Sprintf(`{"name":%q,"changeNumber":%d,"status":"ACTIVE"}`, name, cn)
	}
	require.NoError(t, e.flags(wtFingerprint, 200, ent{"gone", 100, false, json("gone", 100)}, ent{"ahead", 200, false, json("ahead", 200)}))
	require.NoError(t, e.rbs(wtFingerprint, 100, ent{"rgone", 100, false, json("rgone", 100)}))
	w, _ := newRealWriter(t, e, wtOptions())
	src := &wtSource{
		flags: []dtos.SplitDTO{wtFlag("keep", 150, "ACTIVE")}, flagsCn: 150,
		rbs: []dtos.RuleBasedSegmentDTO{{Name: "rkeep", ChangeNumber: 150, Status: "ACTIVE"}}, rbsCn: 150,
	}

	require.NoError(t, w.resync(src))

	d := e.dump()
	assert.Equal(t, float64(150), d[e.keys.FlagScriptKeys()[2]].Scores["gone"], "tombstone at the source cursor")
	assert.Contains(t, d[e.keys.FlagScriptKeys()[3]].Scores, "gone")
	assert.Equal(t, float64(200), d[e.keys.FlagScriptKeys()[2]].Scores["ahead"], "a stored change number above the cursor is kept")
	assert.NotContains(t, d[e.keys.FlagScriptKeys()[3]].Scores, "ahead", "and it is not tombstoned")
	assert.Equal(t, float64(150), d[e.keys.RuleBasedSegmentScriptKeys()[2]].Scores["rgone"])
	assert.Contains(t, d[e.keys.RuleBasedSegmentScriptKeys()[3]].Scores, "rgone")
}

// F3-06: an empty source keeps what Redis holds in every group and says so, with the counts
func TestResyncEmptySourceLogsSkippedRemovals(t *testing.T) {
	e := newScriptEnv(t)
	require.NoError(t, e.flags(wtFingerprint, 100, ent{"a", 100, false, `{"name":"a","changeNumber":100,"status":"ACTIVE"}`}))
	require.NoError(t, e.rbs(wtFingerprint, 100, ent{"r", 100, false, `{"name":"r","changeNumber":100,"status":"ACTIVE"}`}))
	require.NoError(t, e.segment(wtFingerprint, "s1", 5, []segKey{{"k", 5}}, nil))
	require.NoError(t, e.segment(wtFingerprint, "s2", 5, []segKey{{"k", 5}}, nil))
	w, log := newRealWriter(t, e, wtOptions())

	require.NoError(t, w.resync(&wtSource{flagsCn: -1, rbsCn: -1}))

	text := log.infoText()
	assert.Contains(t, text, "1 stored flags are kept", text)
	assert.Contains(t, text, "1 stored rule-based segments are kept", text)
}

// F3-11: the exported repair refuses to run while the worker runs, so it can not interleave with a live segment write
func TestDeleteSegmentKeysRefusedWhileWorkerRuns(t *testing.T) {
	e := newScriptEnv(t)
	require.NoError(t, e.segment(wtFingerprint, "s1", 5, []segKey{{"a", 5}}, nil))
	w, _ := newRealWriter(t, e, wtOptions())
	require.NoError(t, w.Start(nil))

	assert.ErrorIs(t, w.DeleteSegmentKeys("s1"), ErrWorkerRunning)
	assert.Contains(t, e.dump(), e.keys.SegmentKeys("s1")[1], "nothing is deleted")

	w.Stop()
	assert.NoError(t, w.DeleteSegmentKeys("s1"), "allowed again once the worker has stopped")
}

// a resync must not refresh the removal time of a flag or rule-based segment that is already tombstoned, otherwise
// restarts more frequent than the retention keep the tombstone from ever expiring
func TestResyncKeepsRemovalTimeOfAlreadyTombstonedEntities(t *testing.T) {
	e := newScriptEnv(t)
	require.NoError(t, e.flags(wtFingerprint, 100, ent{"gone", 100, true, `{"name":"gone","changeNumber":100,"status":"ARCHIVED"}`}))
	require.NoError(t, e.rbs(wtFingerprint, 100, ent{"rgone", 100, true, `{"name":"rgone","changeNumber":100,"status":"ARCHIVED"}`}))
	fk, rk := e.keys.FlagScriptKeys(), e.keys.RuleBasedSegmentScriptKeys()
	before := e.dump()
	flagTime, rbsTime := before[fk[3]].Scores["gone"], before[rk[3]].Scores["rgone"]
	require.NotZero(t, flagTime)
	require.NotZero(t, rbsTime)
	time.Sleep(20 * time.Millisecond)

	w, _ := newRealWriter(t, e, wtOptions())
	src := &wtSource{
		flags: []dtos.SplitDTO{wtFlag("keep", 150, "ACTIVE")}, flagsCn: 150,
		rbs: []dtos.RuleBasedSegmentDTO{{Name: "rkeep", ChangeNumber: 150, Status: "ACTIVE"}}, rbsCn: 150,
	}
	require.NoError(t, w.resync(src))

	after := e.dump()
	assert.Equal(t, flagTime, after[fk[3]].Scores["gone"], "the flag tombstone keeps its removal time")
	assert.Equal(t, rbsTime, after[rk[3]].Scores["rgone"], "the rule-based segment tombstone keeps its removal time")
}

func TestReAddedThenRemovedEntitiesGetAFreshRemovalTime(t *testing.T) {
	e := newScriptEnv(t)
	fk, rk := e.keys.FlagScriptKeys(), e.keys.RuleBasedSegmentScriptKeys()

	require.NoError(t, e.flags(wtFingerprint, 100, ent{"f", 100, true, `{"name":"f","changeNumber":100,"status":"ARCHIVED"}`}))
	require.NoError(t, e.rbs(wtFingerprint, 100, ent{"r", 100, true, `{"name":"r","changeNumber":100,"status":"ARCHIVED"}`}))
	first := e.dump()
	flagT1, rbsT1 := first[fk[3]].Scores["f"], first[rk[3]].Scores["r"]
	require.NotZero(t, flagT1)
	require.NotZero(t, rbsT1)
	time.Sleep(20 * time.Millisecond)

	require.NoError(t, e.flags(wtFingerprint, 200, ent{"f", 200, false, `{"name":"f","changeNumber":200,"status":"ACTIVE"}`}))
	require.NoError(t, e.rbs(wtFingerprint, 200, ent{"r", 200, false, `{"name":"r","changeNumber":200,"status":"ACTIVE"}`}))
	readded := e.dump()
	assert.NotContains(t, readded[fk[3]].Scores, "f", "a re-added flag is no longer tombstoned")
	assert.NotContains(t, readded[rk[3]].Scores, "r", "a re-added rule-based segment is no longer tombstoned")
	time.Sleep(20 * time.Millisecond)

	require.NoError(t, e.flags(wtFingerprint, 300, ent{"f", 300, true, `{"name":"f","changeNumber":300,"status":"ARCHIVED"}`}))
	require.NoError(t, e.rbs(wtFingerprint, 300, ent{"r", 300, true, `{"name":"r","changeNumber":300,"status":"ARCHIVED"}`}))
	last := e.dump()
	assert.Greater(t, last[fk[3]].Scores["f"], flagT1, "the second removal of a flag gets a new removal time")
	assert.Greater(t, last[rk[3]].Scores["r"], rbsT1, "the second removal of a rule-based segment gets a new removal time")
}

// FME-22637: sourceReachedAhead fires once for a live segment write at or above the recorded Redis cursor
func TestSourceReachedAheadFiresOnceAtTheRecordedCursor(t *testing.T) {
	e := newScriptEnv(t)
	w, _ := newRealWriter(t, e, wtOptions())
	g := w.freezeOf(e.keys.SegmentCursorField("S"))
	g.ahead, g.aheadOf = true, 300

	assert.False(t, w.sourceReachedAhead(nil))
	assert.False(t, w.sourceReachedAhead(&change{kind: kindFlags, cn: 400}), "only segment writes count")
	assert.False(t, w.sourceReachedAhead(&change{kind: kindSegment, segment: "other", cn: 400}), "another segment")
	assert.False(t, w.sourceReachedAhead(&change{kind: kindSegment, segment: "S", cn: 299}), "below the Redis cursor")
	assert.True(t, w.sourceReachedAhead(&change{kind: kindSegment, segment: "S", cn: 300}))
	assert.False(t, w.sourceReachedAhead(&change{kind: kindSegment, segment: "S", cn: 301}), "one write asks for one resync")
}

// FME-22637: a failed segment write restores the ahead mark that releaseGroup cleared
func TestRestoreGroupKeepsAheadMark(t *testing.T) {
	e := newScriptEnv(t)
	w, _ := newRealWriter(t, e, wtOptions())
	field := e.keys.SegmentCursorField("S")
	g := w.freezeOf(field)
	g.freezeWhole()
	g.ahead, g.aheadOf = true, 300

	released := w.releaseGroup(field)
	assert.False(t, w.freezeOf(field).ahead)
	w.restoreGroup(field, released)

	assert.True(t, w.freezeOf(field).ahead)
	assert.Equal(t, int64(300), w.freezeOf(field).aheadOf)
}

// FME-22637: a segment frozen while Redis is ahead is repaired by the resync that the first live write at the Redis
// cursor requests, with no other trigger. A live write below that cursor requests nothing.
func TestAheadFrozenSegmentRepairedWhenSourceCatchesUp(t *testing.T) {
	e := newScriptEnv(t)
	local := seedAheadSegment(t, e)
	require.NoError(t, e.flags(wtFingerprint, 250))
	w, _ := newRealWriter(t, e, wtOptions())
	field := e.keys.SegmentCursorField("S")
	w.freezeOf(field).freezeWhole()
	state := &wtSource{flagsCn: 250, rbsCn: -1, segs: []SegmentState{local}}
	src := newSegDoneSource(state)
	require.NoError(t, w.Start(src))
	src.wait(t)
	wtWaitUntil(t, "the first pass to mark the group", func() bool { return src.passes.Load() >= 1 })
	assertSegmentUntouched(t, e)

	w.PutSegment("S", nil, nil, 280)
	wtWaitUntil(t, "the write below the cursor", func() bool { return w.Status().PendingChanges == 0 })
	assert.Equal(t, int32(1), src.passes.Load(), "a write below the Redis cursor requests no resync")

	state.segs = []SegmentState{{Name: "S", Active: map[string]int64{"a": 300, "b": 300, "c": 300}, ChangeNumber: 300}}
	w.PutSegment("S", nil, nil, 300)
	wtWaitUntil(t, "the resync after the source caught up", func() bool { return src.passes.Load() >= 2 })
	w.Stop()

	assert.False(t, w.freezeOf(field).whole, "the repair releases the freeze")
	assert.False(t, w.freezeOf(field).ahead)
	assert.Equal(t, "300", e.dump()[e.keys.Meta()].Fields[field])
}

// F8: a full resync that still lists an archived entity after purge must not recreate it, even through a new Writer
func TestResyncAfterRestartDoesNotRecreatePurgedArchivedEntities(t *testing.T) {
	e := newScriptEnv(t)
	short := wtOptions()
	short.Retention = time.Millisecond
	w1, _ := newRealWriter(t, e, short)
	src := &wtSource{
		flags: []dtos.SplitDTO{wtFlag("keep", 9, "ACTIVE"), wtFlag("gone", 5, "ARCHIVED")}, flagsCn: 10,
		rbs: []dtos.RuleBasedSegmentDTO{{Name: "rkeep", ChangeNumber: 9, Status: "ACTIVE"}, {Name: "rgone", ChangeNumber: 5, Status: "ARCHIVED"}}, rbsCn: 10,
	}
	require.NoError(t, w1.resync(src))
	// purge selects rows removed at or before Redis now minus the retention, and the removal clock is Redis TIME,
	// so wait until the Redis clock has passed the newest tombstone by the retention instead of sleeping
	fk0, rk0 := e.keys.FlagScriptKeys(), e.keys.RuleBasedSegmentScriptKeys()
	d0 := e.dump()
	require.Contains(t, d0[fk0[3]].Scores, "gone", "the archived flag is tombstoned")
	require.Contains(t, d0[rk0[3]].Scores, "rgone", "the archived rule-based segment is tombstoned")
	newest := max(d0[fk0[3]].Scores["gone"], d0[rk0[3]].Scores["rgone"])
	wtWaitUntil(t, "the Redis clock to pass the retention of the tombstones", func() bool {
		return e.redisNowMs() >= newest+float64(short.Retention.Milliseconds())+1
	})
	require.NoError(t, w1.purge())

	fk, rk := e.keys.FlagScriptKeys(), e.keys.RuleBasedSegmentScriptKeys()
	d := e.dump()
	require.NotContains(t, d[fk[2]].Scores, "gone", "purge removed the archived flag")
	require.Equal(t, float64(5), d[fk[4]].Scores["gone"])
	require.Equal(t, float64(5), d[rk[4]].Scores["rgone"])

	long := wtOptions()
	long.Retention = time.Hour
	w2, _ := newRealWriter(t, e, long)
	for i := 0; i < 2; i++ {
		require.NoError(t, w2.resync(src))
		d = e.dump()
		for _, c := range []struct {
			keys []string
			name string
		}{{fk, "gone"}, {rk, "rgone"}} {
			assert.NotContains(t, d[c.keys[1]].Fields, c.name, "data stays absent")
			assert.NotContains(t, d[c.keys[2]].Scores, c.name, "index stays absent")
			assert.NotContains(t, d[c.keys[3]].Scores, c.name, "no retention interval restarts")
			assert.Equal(t, float64(5), d[c.keys[4]].Scores[c.name], "watermark unchanged")
		}
	}
}

func TestPurgeRepairKeepsOverflowDegradedAndSchedulesResync(t *testing.T) {
	opts := wtOptions()
	opts.MaxAttempts = 1
	e := newWtEnv(t, opts)
	tick := e.manualTick()
	var passes atomic.Int64
	thirdStarted := make(chan struct{})
	releaseThird := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseThird) }) }
	t.Cleanup(release)
	src := &wtSource{flags: wtFlags("a"), flagsCn: 7, onFlags: func() {
		if passes.Add(1) == 3 {
			close(thirdStarted)
			<-releaseThird
		}
	}}
	e.client.purgeFail = func(int, wtCall) error {
		return fmt.Errorf("ERR user_script:12: %s member=%q", PurgeInvalidMarker, "broken")
	}
	require.NoError(t, e.w.Start(src))
	wtWaitUntil(t, "the initial purge-invalid refusal", func() bool {
		return passes.Load() == 1 && len(e.client.purgeEvals()) == 1 && !e.w.Status().Healthy
	})

	e.w.mtx.Lock()
	e.w.overflow = true
	e.w.overflowEpoch++
	e.w.mtx.Unlock()
	e.client.purgeFail = nil
	e.clock.Add(slowResyncInterval)
	e.sendTick(tick)
	wtWaitUntil(t, "the repair resync and purge recheck", func() bool { return passes.Load() >= 2 && len(e.client.purgeEvals()) > 1 })

	select {
	case <-thirdStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("a resync was not scheduled after the purge recheck while the overflow remains")
	}
	st := e.w.Status()
	assert.False(t, st.Healthy, "an overflow that survives the purge repair keeps health degraded")
	release()
	wtWaitUntil(t, "the scheduled resync clears the overflow", func() bool {
		st := e.w.Status()
		return st.Healthy && st.PendingChanges == 0
	})
	e.w.mtx.Lock()
	assert.False(t, e.w.overflow, "a clean resync after the repair ends the overflow freeze")
	e.w.mtx.Unlock()
}

func TestResyncInvalidSegmentNameDegradesWithoutReschedule(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	src := &wtSource{
		flags:   wtFlags("a"),
		flagsCn: 3,
		segs: []SegmentState{
			{Name: "bad*name", Active: wtKeyMap(wtKeysOf(2, "k"), 1), ChangeNumber: 1},
			{Name: "valid", Active: wtKeyMap(wtKeysOf(2, "v"), 2), ChangeNumber: 2},
		},
	}
	require.NoError(t, e.w.resync(src))

	st := e.w.Status()
	assert.False(t, st.Healthy, "a segment the pass could not write leaves health degraded")
	assert.NotEmpty(t, st.LastError)
	assert.Equal(t, int64(1), st.RejectedChanges)
	assert.Equal(t, int64(0), st.Resyncs, "the invalid name schedules no resync")
	e.w.mtx.Lock()
	assert.False(t, e.w.needResync, "the invalid name schedules no resync")
	e.w.mtx.Unlock()
	assert.True(t, e.w.slowResyncAt.IsZero(), "the invalid name arms no slow retry")
	_, held := e.w.groups[e.w.keys.SegmentCursorField("bad*name")]
	assert.False(t, held, "the invalid name holds no cursor group")
	assert.Contains(t, e.log.errorText(), "bad*name", "the invalid name is logged")
}

// a stored flag or rule-based segment whose JSON change number differs from its index score is not tombstoned by a
// resync: the pass records a skip, so it is not clean, and nothing is repaired automatically.
func TestResyncJSONIndexMismatchRecordsSkip(t *testing.T) {
	t.Run("flags", func(t *testing.T) {
		e := newScriptEnv(t)
		require.NoError(t, e.flags(wtFingerprint, 7,
			ent{"a", 5, false, `{"name":"a","changeNumber":5,"status":"ACTIVE"}`},
			ent{"b", 7, false, `{"name":"b","changeNumber":5,"status":"ACTIVE"}`}))
		w, _ := newRealWriter(t, e, wtOptions())
		src := &wtSource{flags: []dtos.SplitDTO{wtFlag("a", 5, "ACTIVE")}, flagsCn: 7}

		require.NoError(t, w.resync(src))

		fk := e.keys.FlagScriptKeys()
		d := e.dump()
		assert.Contains(t, d[fk[2]].Scores, "b", "b is not tombstoned by a mismatched index score")
		assert.True(t, w.skipsSeen, "the mismatch makes the pass not clean")
		assert.False(t, w.Status().Healthy, "an unresolved mismatch must show in health")
	})
	t.Run("rule-based segments", func(t *testing.T) {
		e := newScriptEnv(t)
		require.NoError(t, e.rbs(wtFingerprint, 7,
			ent{"a", 5, false, `{"name":"a","changeNumber":5,"status":"ACTIVE"}`},
			ent{"b", 7, false, `{"name":"b","changeNumber":5,"status":"ACTIVE"}`}))
		w, _ := newRealWriter(t, e, wtOptions())
		src := &wtSource{rbs: []dtos.RuleBasedSegmentDTO{{Name: "a", ChangeNumber: 5, Status: "ACTIVE"}}, rbsCn: 7}

		require.NoError(t, w.resync(src))

		rk := e.keys.RuleBasedSegmentScriptKeys()
		d := e.dump()
		assert.Contains(t, d[rk[2]].Scores, "b", "b is not tombstoned by a mismatched index score")
		assert.True(t, w.skipsSeen, "the mismatch makes the pass not clean")
		assert.False(t, w.Status().Healthy, "an unresolved mismatch must show in health")
	})
	t.Run("flags newer than the source", func(t *testing.T) {
		e := newScriptEnv(t)
		require.NoError(t, e.flags(wtFingerprint, 7,
			ent{"a", 5, false, `{"name":"a","changeNumber":5,"status":"ACTIVE"}`},
			ent{"b", 5, false, `{"name":"b","changeNumber":9,"status":"ACTIVE"}`}))
		w, _ := newRealWriter(t, e, wtOptions())
		src := &wtSource{flags: []dtos.SplitDTO{wtFlag("a", 5, "ACTIVE")}, flagsCn: 7}

		require.NoError(t, w.resync(src))

		assert.Contains(t, e.dump()[e.keys.FlagScriptKeys()[2]].Scores, "b")
		assert.True(t, w.skipsSeen, "the mismatch makes the pass not clean")
	})
	t.Run("rule-based segments newer than the source", func(t *testing.T) {
		e := newScriptEnv(t)
		require.NoError(t, e.rbs(wtFingerprint, 7,
			ent{"a", 5, false, `{"name":"a","changeNumber":5,"status":"ACTIVE"}`},
			ent{"b", 5, false, `{"name":"b","changeNumber":9,"status":"ACTIVE"}`}))
		w, _ := newRealWriter(t, e, wtOptions())
		src := &wtSource{rbs: []dtos.RuleBasedSegmentDTO{{Name: "a", ChangeNumber: 5, Status: "ACTIVE"}}, rbsCn: 7}

		require.NoError(t, w.resync(src))

		assert.Contains(t, e.dump()[e.keys.RuleBasedSegmentScriptKeys()[2]].Scores, "b")
		assert.True(t, w.skipsSeen, "the mismatch makes the pass not clean")
	})
}

// failingScores is a ScoreReader whose every read fails.
type failingScores struct{}

func (failingScores) ZScores(string, []string) (map[string]float64, error) {
	return nil, errors.New("score read failed")
}

func TestResyncIndexScoreReadErrorFailsPass(t *testing.T) {
	e := newScriptEnv(t)
	require.NoError(t, e.flags(wtFingerprint, 7,
		ent{"b", 7, false, `{"name":"b","changeNumber":5,"status":"ACTIVE"}`}))
	opts := wtOptions()
	opts.BackoffMaxWait = time.Millisecond
	w, err := NewWriter(scoredClient{Client: e.client, ScoreReader: failingScores{}}, e.keys, wtFingerprint, opts, &wtLogger{})
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	src := &wtSource{flags: []dtos.SplitDTO{wtFlag("a", 5, "ACTIVE")}, flagsCn: 7}

	err = w.resync(src)

	require.ErrorContains(t, err, "reading flag index scores")
	fk := e.keys.FlagScriptKeys()
	assert.Contains(t, e.dump()[fk[2]].Scores, "b", "nothing is written when the score read fails")
}

func TestNewWriterRequiresScoreReader(t *testing.T) {
	_, err := NewWriter(&wtClient{}, wtKeys(t), wtFingerprint, wtOptions(), &wtLogger{})
	require.ErrorIs(t, err, ErrInvalidOptions)
	assert.ErrorContains(t, err, "sorted set scores")
}

func TestResyncRuleBasedSegmentIndexScoreReadErrorFailsPass(t *testing.T) {
	e := newScriptEnv(t)
	require.NoError(t, e.rbs(wtFingerprint, 7,
		ent{"b", 7, false, `{"name":"b","changeNumber":5,"status":"ACTIVE"}`}))
	opts := wtOptions()
	opts.BackoffMaxWait = time.Millisecond
	w, err := NewWriter(scoredClient{Client: e.client, ScoreReader: failingScores{}}, e.keys, wtFingerprint, opts, &wtLogger{})
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	src := &wtSource{rbs: []dtos.RuleBasedSegmentDTO{{Name: "a", ChangeNumber: 5, Status: "ACTIVE"}}, rbsCn: 7}

	err = w.resync(src)

	require.ErrorContains(t, err, "reading rule-based segment index scores")
	rk := e.keys.RuleBasedSegmentScriptKeys()
	assert.Contains(t, e.dump()[rk[2]].Scores, "b", "nothing is written when the score read fails")
}

type countingScores struct{ calls int }

func (c *countingScores) ZScores(string, []string) (map[string]float64, error) {
	c.calls++
	return nil, nil
}

func TestIndexScoresSkipsRedisWhileReadOnlyGateIsActive(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	scores := &countingScores{}
	e.w.scores = scores
	require.ErrorIs(t, e.w.enterReadOnly("test", errors.New("READONLY replica")), errReadOnly)

	_, err := e.w.indexScores(e.w.keys.FlagIndex(), []string{"flag"})

	require.ErrorIs(t, err, errDropped)
	require.ErrorIs(t, err, errReadOnly)
	assert.Zero(t, scores.calls, "the active READONLY gate prevents another Redis call")
}
