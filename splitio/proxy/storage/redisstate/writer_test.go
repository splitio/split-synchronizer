package redisstate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	config "github.com/splitio/go-split-commons/v10/conf"
	"github.com/splitio/go-split-commons/v10/dtos"
	commonsredis "github.com/splitio/go-split-commons/v10/storage/redis"
	"github.com/splitio/split-synchronizer/v5/splitio/common"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/internal/testenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const wtFingerprint = "fp-test"

// purgeLastField is the field name test fakes use to hold the PurgeScript count that Client.Get returns
const purgeLastField = "purgeLast"

type wtCall struct {
	script string
	keys   []string
	args   []interface{}
}

// wtClient is a fake Client that records every call. fail is consulted for each Eval (n is the 1-based call number)
// and may block; it is set before Start, so the worker reads it without a lock.
type wtClient struct {
	mu         sync.Mutex
	calls      []wtCall
	hgets      []string
	purgeHget  []string
	purgeCalls []wtCall
	purgeFail  func(n int, c wtCall) error
	checks     []wtCall
	checkFail  func() error
	meta       map[string]string
	metaErr    error
	fail       func(n int, c wtCall) error
	scans      int
	deleted    []string
	delCalls   int
	delFail    func(n int, key string) error
	// probes counts the Start probe calls; probeFail, when set, decides the probe result (nil means success)
	probes    int
	probeFail func() error
}

func (c *wtClient) Eval(script string, keys []string, args ...interface{}) error {
	c.mu.Lock()
	if script == startProbeScript {
		c.probes++
		fail := c.probeFail
		c.mu.Unlock()
		if fail != nil {
			return fail()
		}
		return nil
	}
	if script == SegmentCheckScript {
		c.checks = append(c.checks, wtCall{script: script, keys: keys, args: args})
		fail := c.checkFail
		c.mu.Unlock()
		if fail != nil {
			return fail()
		}
		return nil
	}
	call := wtCall{script: script, keys: keys, args: args}
	if script == PurgeScript {
		// startup purge traffic is kept apart from the resync calls that evals and count report
		c.purgeCalls = append(c.purgeCalls, call)
		// the real script sets purgeLast to the number of entries it removed; this fake removes none
		if c.meta == nil {
			c.meta = map[string]string{}
		}
		c.meta[purgeLastField] = "0"
		n := len(c.purgeCalls)
		fail := c.purgeFail
		c.mu.Unlock()
		if fail != nil {
			return fail(n, call)
		}
		return nil
	}
	c.calls = append(c.calls, call)
	n := len(c.calls)
	c.mu.Unlock()
	if c.fail != nil {
		return c.fail(n, call)
	}
	return nil
}

// fromStartupPurge reports whether the calling stack runs under Writer.startupPurge (the purge meta reads)
func fromStartupPurge() bool {
	pcs := make([]uintptr, 64)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(1, pcs)])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, ".(*Writer).startupPurge") {
			return true
		}
		if !more {
			return false
		}
	}
}

func (c *wtClient) HGetAll(key string) (map[string]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if fromStartupPurge() {
		c.purgeHget = append(c.purgeHget, key)
	} else {
		c.hgets = append(c.hgets, key)
	}
	out := map[string]string{}
	// only the meta hash has content in this fake; the data hashes read by resync are empty
	if !strings.HasSuffix(key, ".meta") {
		return out, nil
	}
	if c.metaErr != nil {
		return nil, c.metaErr
	}
	for k, v := range c.meta {
		out[k] = v
	}
	return out, nil
}

func (c *wtClient) Prefix() string { return "" }

// Get returns the purge count the fake PurgeScript recorded in the purgeLast meta field; the key is not checked
func (c *wtClient) Get(key string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.meta[purgeLastField]
	if !ok {
		return "", errors.New("redis: nil")
	}
	return v, nil
}

func (c *wtClient) Scan(uint64, string, int64) ([]string, uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.scans++
	return nil, 0, nil
}

// Del records every key whose DEL succeeds, in call order. delFail is consulted before each key (n is the 1-based call number).
func (c *wtClient) Del(keys ...string) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var n int64
	for _, k := range keys {
		c.delCalls++
		if c.delFail != nil {
			if err := c.delFail(c.delCalls, k); err != nil {
				return n, err
			}
		}
		c.deleted = append(c.deleted, k)
		n++
	}
	return n, nil
}

func wtResetFixture(t *testing.T, c *wtClient) (*wtEnv, []string) {
	t.Helper()
	opts := wtOptions()
	e := &wtEnv{t: t, opts: opts, client: c, clock: newWtClock(), log: &wtLogger{}}
	w, err := NewWriter(withScores(c), wtKeys(t), wtFingerprint, opts, e.log)
	require.NoError(t, err)
	e.w = w
	c.meta = map[string]string{"flags.till": "1", "rbs.till": "1", "seg.s1.till": "1", "seg.s2.till": "-1"}
	u := e.w.keys.Unprefixed()
	want := []string{
		u.PurgeLast(), u.FlagData(), u.FlagIndex(), u.FlagRemoved(),
		u.RuleBasedSegmentData(), u.RuleBasedSegmentIndex(), u.RuleBasedSegmentRemoved(),
		u.FlagPurged(), u.RuleBasedSegmentPurged(),
		u.SegmentActive("s1"), u.SegmentTombstones("s1"), u.SegmentRemovalClock("s1"),
		u.SegmentActive("s2"), u.SegmentTombstones("s2"), u.SegmentRemovalClock("s2"),
		u.Meta(),
	}
	return e, want
}

func TestResetDeletesKnownKeys(t *testing.T) {
	c := &wtClient{}
	e, want := wtResetFixture(t, c)

	require.NoError(t, e.w.Reset())

	assert.Equal(t, 0, c.scans, "Reset must not SCAN")
	meta := e.w.keys.Unprefixed().Meta()
	evals := c.evals()
	require.NotEmpty(t, evals)
	for _, call := range evals {
		assert.Equal(t, ResetScript, call.script, "Reset only runs ResetScript (no KEYS inside EVAL)")
	}
	// step 2: one 'meta' call HDELs the flag and rule-based cursors; segment cursors leave with their segments in step 3
	require.Equal(t, "meta", evals[0].args[2], "the flag and rule-based cursors go first")
	var metaFields []string
	for _, a := range evals[0].args[3:] {
		metaFields = append(metaFields, a.(string))
	}
	assert.ElementsMatch(t, []string{"flags.till", "rbs.till"}, metaFields)
	// step 3: 'del' batches carry the data keys and each segment's cursor field; meta is never in a batch
	// step 4: the last call writes the writer's own fingerprint
	last := len(evals) - 1
	require.Equal(t, "fingerprint", evals[last].args[2], "the last call writes the fingerprint")
	assert.Equal(t, wtFingerprint, evals[last].args[3])
	var cursors, dataKeys []string
	for _, call := range evals[1:last] {
		require.Equal(t, "del", call.args[2])
		assert.NotContains(t, call.keys[2:], meta, "meta is never deleted")
		dataKeys = append(dataKeys, call.keys[2:]...)
		for _, a := range call.args[3:] {
			cursors = append(cursors, a.(string))
		}
	}
	assert.ElementsMatch(t, []string{"seg.s1.till", "seg.s2.till"}, cursors, "each segment's cursor leaves in the same call as its keys")
	var wantData []string
	for _, k := range want {
		if k != meta {
			wantData = append(wantData, k)
		}
	}
	assert.ElementsMatch(t, wantData, dataKeys, "flags, rule-based segments and every segment in meta (including -1)")
	assert.Empty(t, c.deleted, "Reset does not DEL the meta hash; it stays")
}

func TestResetKeepsMetaWhenDelFails(t *testing.T) {
	c := &wtClient{}
	e, _ := wtResetFixture(t, c)
	// the fixture meta has no fence or fingerprint; the real writer always has both
	c.meta[FenceField] = "1"
	c.meta[FingerprintField] = wtFingerprint
	// resetBatch is 500: 200 extra segments give two del batches, the first succeeds and the second fails
	for i := range 200 {
		c.meta[fmt.Sprintf("seg.big%d.till", i)] = "1"
	}
	meta := e.w.keys.Unprefixed().Meta()
	errDel := errors.New("del failed")
	// the fake does not apply script effects, so the meta HDELs, the successful del batch (with its cursors) and the fingerprint write are applied here
	var delivered, failedBatch, failedCursors []string
	dels := 0
	failing := true
	c.fail = func(_ int, call wtCall) error {
		if call.script != ResetScript {
			return nil
		}
		switch call.args[2] {
		case "meta":
			for _, f := range call.args[3:] {
				delete(c.meta, f.(string))
			}
			return nil
		case "fingerprint":
			c.meta[FingerprintField] = call.args[3].(string)
			return nil
		}
		dels++
		if failing && dels == 2 {
			failedBatch = call.keys[2:]
			for _, f := range call.args[3:] {
				failedCursors = append(failedCursors, f.(string))
			}
			return errDel
		}
		delivered = append(delivered, call.keys[2:]...)
		for _, f := range call.args[3:] {
			delete(c.meta, f.(string))
		}
		return nil
	}

	require.ErrorIs(t, e.w.Reset(), errDel)
	// the failed batch keeps its segment cursors, so the rerun can find those segments; the fingerprint is written last and is not reached
	var metaKeys []string
	for k := range c.meta {
		metaKeys = append(metaKeys, k)
	}
	assert.ElementsMatch(t, append([]string{FenceField, FingerprintField}, failedCursors...), metaKeys,
		"the failed batch keeps its cursors; the flag and rule-based cursors are already HDEL'd")
	assert.NotEmpty(t, failedCursors, "the failed batch carries segment cursors")

	u := e.w.keys.Unprefixed()
	flagAndRBS := []string{
		u.PurgeLast(), u.FlagData(), u.FlagIndex(), u.FlagRemoved(),
		u.RuleBasedSegmentData(), u.RuleBasedSegmentIndex(), u.RuleBasedSegmentRemoved(),
		u.FlagPurged(), u.RuleBasedSegmentPurged(),
	}
	assert.Subset(t, delivered, flagAndRBS, "the keys of the batch before the failure are gone")
	for _, k := range failedBatch {
		assert.NotContains(t, delivered, k, "the failed batch was not deleted")
	}
	assert.NotContains(t, delivered, meta, "meta is never deleted")

	// rerun: the segments of the failed batch still have their cursors, so a second Reset deletes them and leaves only fence and fingerprint
	failing = false
	before := len(c.evals())
	require.NoError(t, e.w.Reset())
	var rerunKeys []string
	for _, call := range c.evals()[before:] {
		if call.args[2] == "del" {
			rerunKeys = append(rerunKeys, call.keys[2:]...)
		}
	}
	assert.Subset(t, rerunKeys, failedBatch, "the rerun deletes the segments the failed batch left behind")
	assert.Equal(t, map[string]string{FenceField: "1", FingerprintField: wtFingerprint}, c.meta,
		"after the rerun only fence and fingerprint remain")
}

func (c *wtClient) evals() []wtCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]wtCall(nil), c.calls...)
}

func (c *wtClient) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.calls)
}

func (c *wtClient) hgetKeys() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.hgets...)
}

// purgeEvals are only the PurgeScript calls of the startup purge (evals and count leave them out)
func (c *wtClient) purgeEvals() []wtCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]wtCall(nil), c.purgeCalls...)
}

// wtLogger counts Error lines and Info lines
type wtLogger struct {
	mu        sync.Mutex
	errors    []string
	warns     []string
	infos     int
	infoMsgs  []string
	debugMsgs []string
}

func (l *wtLogger) Error(msg ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errors = append(l.errors, fmt.Sprint(msg...))
}

func (l *wtLogger) Warning(msg ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.warns = append(l.warns, fmt.Sprint(msg...))
}

func (l *wtLogger) Info(msg ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.infos++
	l.infoMsgs = append(l.infoMsgs, fmt.Sprint(msg...))
}

// infoText returns every Info message logged so far, joined by newlines
func (l *wtLogger) infoText() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.infoMsgs, "\n")
}

func (l *wtLogger) Debug(msg ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.debugMsgs = append(l.debugMsgs, fmt.Sprint(msg...))
}

func (l *wtLogger) Verbose(msg ...interface{}) {}

// debugText returns every Debug message logged so far, joined by newlines
func (l *wtLogger) debugText() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.debugMsgs, "\n")
}

// warnText returns every Warning message logged so far, joined by newlines
func (l *wtLogger) warnText() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.warns, "\n")
}

func (l *wtLogger) errorCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.errors)
}

// wtClock is a fake clock that only moves when the test or the fake wait moves it
type wtClock struct {
	mu sync.Mutex
	t  time.Time
}

func newWtClock() *wtClock {
	return &wtClock{t: time.Unix(1700000000, 0)}
}

func (c *wtClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *wtClock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// wtSource is a fake Source. Fields are only touched by the worker, or by the test after Stop.
type wtSource struct {
	flags      []dtos.SplitDTO
	flagsCn    int64
	flagsFails int
	flagsCalls int
	permAt     int // the flags read with this number (1-based) fails with permErr, which classifies as permanent
	permErr    error
	onFlags    func()
	rbs        []dtos.RuleBasedSegmentDTO
	rbsCn      int64
	segs       []SegmentState
	segsFails  int
}

func (s *wtSource) Flags() ([]dtos.SplitDTO, int64, error) {
	s.flagsCalls++
	if s.onFlags != nil {
		s.onFlags()
	}
	if s.permErr != nil && s.flagsCalls == s.permAt {
		return nil, 0, s.permErr
	}
	if s.flagsFails > 0 {
		s.flagsFails--
		return nil, 0, errors.New("local state busy")
	}
	return s.flags, s.flagsCn, nil
}

func (s *wtSource) RuleBasedSegments() ([]dtos.RuleBasedSegmentDTO, int64, error) {
	return s.rbs, s.rbsCn, nil
}

func (s *wtSource) Segments(visit func(SegmentState) error) error {
	if s.segsFails > 0 {
		s.segsFails--
		return errors.New("local state busy")
	}
	for _, seg := range s.segs {
		if err := visit(seg); err != nil {
			return err
		}
	}
	return nil
}

// wtEnv bundles a Writer with its fakes. Waits are instant unless a test replaces w.wait.
type wtEnv struct {
	t      *testing.T
	opts   Options
	client *wtClient
	clock  *wtClock
	log    *wtLogger
	w      *Writer
	once   sync.Once
}

func wtOptions() Options {
	o := DefaultOptions()
	o.MaxAttempts = 3
	o.BackoffMaxWait = time.Hour
	o.Owner = testOwner
	o.Token = testToken
	return o
}

func wtKeys(t *testing.T) Keys {
	t.Helper()
	// the fake client has an empty Prefix(), so the keys must too (NewWriter checks they match)
	k, err := NewKeys("", "apikey-test", "")
	require.NoError(t, err)
	return k
}

func newWtEnv(t *testing.T, opts Options) *wtEnv {
	t.Helper()
	e := &wtEnv{t: t, opts: opts, client: &wtClient{}, clock: newWtClock(), log: &wtLogger{}}
	w, err := NewWriter(withScores(e.client), wtKeys(t), wtFingerprint, opts, e.log)
	require.NoError(t, err)
	w.now = e.clock.Now
	w.wait = func(d time.Duration) bool {
		e.clock.Add(d)
		return !w.stopped()
	}
	e.w = w
	t.Cleanup(e.stop)
	return e
}

// stop stops the writer once; it is safe to call from the test body and from Cleanup
func (e *wtEnv) stop() {
	e.once.Do(func() { e.w.Stop() })
}

// wtWaitUntil polls cond for up to 5 seconds
func wtWaitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// wtWaitDeadline bounds every channel wait in this file so a stuck writer fails the test instead of hanging it
const wtWaitDeadline = 5 * time.Second

// wtHold blocks a hook running on the writer goroutine until ch is closed or sent to. It must not call
// t.Fatal (not the test goroutine), so a timeout is reported with t.Error and the hook returns.
func wtHold[T any](t *testing.T, ch <-chan T, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(wtWaitDeadline):
		t.Errorf("timed out waiting for %s", what)
	}
}

func wtFlag(name string, cn int64, status string) dtos.SplitDTO {
	return dtos.SplitDTO{Name: name, ChangeNumber: cn, Status: status}
}

func wtFlags(names ...string) []dtos.SplitDTO {
	out := make([]dtos.SplitDTO, 0, len(names))
	for _, n := range names {
		out = append(out, wtFlag(n, 1, "ACTIVE"))
	}
	return out
}

func wtKeysOf(n int, prefix string) []string {
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, fmt.Sprintf("%s%d", prefix, i))
	}
	return out
}

type wtEnt struct {
	name    string
	cn      int64
	removed string
	json    string
}

// wtEntities decodes the entity part of a flags or rule-based segments script call
func wtEntities(args []interface{}) []wtEnt {
	n := args[4].(int)
	out := []wtEnt{}
	for i := 0; i < n; i++ {
		b := 5 + 4*i
		out = append(out, wtEnt{name: args[b].(string), cn: args[b+1].(int64), removed: args[b+2].(string), json: args[b+3].(string)})
	}
	return out
}

func wtFlagCursor(args []interface{}) int64 {
	return args[3].(int64)
}

type wtSegKey struct {
	key string
	cn  int64
}

// wtSegArgs decodes a segment script call: name, cursor, adds, removes
func wtSegArgs(args []interface{}) (string, int64, []wtSegKey, []wtSegKey) {
	name := args[2].(string)
	cursor := args[4].(int64)
	nAdd := args[5].(int)
	nRem := args[6].(int)
	var adds, rems []wtSegKey
	for i := 0; i < nAdd; i++ {
		b := 7 + 2*i
		adds = append(adds, wtSegKey{key: args[b].(string), cn: args[b+1].(int64)})
	}
	for i := 0; i < nRem; i++ {
		b := 7 + 2*nAdd + 2*i
		rems = append(rems, wtSegKey{key: args[b].(string), cn: args[b+1].(int64)})
	}
	return name, cursor, adds, rems
}

func TestEntityArgsLayout(t *testing.T) {
	args := buildEntityArgs("fp", 200, "flags.till", 7, []entity{
		{name: "a", cn: 5, removed: false, json: "{}"},
		{name: "b", cn: 6, removed: true, json: "[]"},
	})
	assert.Equal(t, []interface{}{"fp", int64(200), "flags.till", int64(7), 2,
		"a", int64(5), "0", "{}",
		"b", int64(6), "1", "[]",
	}, args)
}

func TestSegmentArgsLayout(t *testing.T) {
	args := buildSegmentArgs("fp", 200, "s", "seg.s.till", 9, []segmentKey{{key: "a", cn: 1}}, []segmentKey{{key: "b", cn: 2}})
	assert.Equal(t, []interface{}{"fp", int64(200), "s", "seg.s.till", int64(9), 1, 1,
		"a", int64(1), "b", int64(2),
	}, args)
}

func TestDecodeRoundTripsWriterOutput(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	flagActive := wtFlag("f1", 5, statusActive)
	flagArchived := wtFlag("f2", 6, statusArchived)
	rbsActive := dtos.RuleBasedSegmentDTO{Name: "r1", ChangeNumber: 4, Status: statusActive}
	rbsArchived := dtos.RuleBasedSegmentDTO{Name: "r2", ChangeNumber: 8, Status: statusArchived}
	e.w.PutFlags([]dtos.SplitDTO{flagActive}, []dtos.SplitDTO{flagArchived}, 6)
	e.w.PutRuleBasedSegments([]dtos.RuleBasedSegmentDTO{rbsActive}, []dtos.RuleBasedSegmentDTO{rbsArchived}, 8)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "both entity writes", func() bool { return e.client.count() == 2 && e.w.Status().PendingChanges == 0 })
	e.stop()

	gotFlags := map[string]dtos.SplitDTO{}
	gotRbs := map[string]dtos.RuleBasedSegmentDTO{}
	for _, c := range e.client.evals() {
		for _, en := range wtEntities(c.args) {
			removed := en.removed == "1"
			if c.keys[2] == e.w.keys.FlagIndex() {
				d, err := DecodeFlag([]byte(en.json), en.cn, removed)
				require.Nil(t, err)
				gotFlags[en.name] = d
			} else {
				d, err := DecodeRuleBasedSegment([]byte(en.json), en.cn, removed)
				require.Nil(t, err)
				gotRbs[en.name] = d
			}
		}
	}
	assert.Equal(t, map[string]dtos.SplitDTO{"f1": flagActive, "f2": flagArchived}, gotFlags)
	assert.Equal(t, map[string]dtos.RuleBasedSegmentDTO{"r1": rbsActive, "r2": rbsArchived}, gotRbs)
}

func TestDecodeScoreOverridesChangeNumberInJSON(t *testing.T) {
	d, err := DecodeFlag([]byte(`{"name":"f","changeNumber":1,"status":"ACTIVE"}`), 42, false)
	require.Nil(t, err)
	assert.Equal(t, int64(42), d.ChangeNumber)
	assert.Equal(t, statusActive, d.Status)
}

func TestDecodeRejectsInvalidJSON(t *testing.T) {
	_, err := DecodeFlag([]byte(`{`), 1, false)
	assert.NotNil(t, err)
	_, err = DecodeRuleBasedSegment([]byte(`{`), 1, false)
	assert.NotNil(t, err)
}

func TestParseCursor(t *testing.T) {
	for _, tc := range []struct {
		name  string
		in    string
		want  int64
		isErr bool
	}{
		{name: "positive", in: "42", want: 42},
		{name: "negative sentinel", in: "-2", want: -2},
		{name: "empty", in: "", isErr: true},
		{name: "not a number", in: "abc", isErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseCursor(tc.in)
			if tc.isErr {
				assert.True(t, errors.Is(err, strconv.ErrSyntax), "%v", err)
				return
			}
			require.Nil(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestWriterRejectsInvalidOptions(t *testing.T) {
	keys := wtKeys(t)
	cases := map[string]func(o *Options){
		"retention":    func(o *Options) { o.Retention = 0 },
		"max attempts": func(o *Options) { o.MaxAttempts = 0 },
		"backoff":      func(o *Options) { o.BackoffMaxWait = 0 },
		"pending":      func(o *Options) { o.MaxPendingChanges = 0 },
		"chunk size":   func(o *Options) { o.ChunkSize = 0 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			o := wtOptions()
			mutate(&o)
			_, err := NewWriter(withScores(&wtClient{}), keys, wtFingerprint, o, &wtLogger{})
			assert.ErrorIs(t, err, ErrInvalidOptions)
		})
	}
	_, err := NewWriter(withScores(&wtClient{}), keys, wtFingerprint, wtOptions(), &wtLogger{})
	assert.NoError(t, err)
}

func TestWriterOptionsCarryOwnerAndToken(t *testing.T) {
	keys := wtKeys(t)
	o := DefaultOptions()
	_, err := NewWriter(withScores(&wtClient{}), keys, wtFingerprint, o, &wtLogger{})
	assert.ErrorIs(t, err, ErrInvalidOptions, "empty owner")

	o.Owner = testOwner
	_, err = NewWriter(withScores(&wtClient{}), keys, wtFingerprint, o, &wtLogger{})
	assert.ErrorIs(t, err, ErrInvalidOptions, "zero token")

	o.Token = MaxToken + 1
	_, err = NewWriter(withScores(&wtClient{}), keys, wtFingerprint, o, &wtLogger{})
	assert.ErrorIs(t, err, ErrInvalidOptions, "token above max")

	o.Token = testToken
	_, err = NewWriter(withScores(&wtClient{}), keys, wtFingerprint, o, &wtLogger{})
	assert.NoError(t, err)
}

func TestWriterDefaultOptions(t *testing.T) {
	keys := wtKeys(t)
	o := DefaultOptions()
	assert.Equal(t, 3, o.MaxAttempts)
	assert.Equal(t, 60*time.Second, o.BackoffMaxWait)
	assert.Equal(t, 3000000, o.MaxPendingChanges)
	assert.Equal(t, 1000, o.ChunkSize)
	assert.Equal(t, 500, o.PurgeBatch)
	assert.Equal(t, int64(10000), o.StopTimeoutMs)

	_, err := NewWriter(withScores(&wtClient{}), keys, wtFingerprint, Options{}, &wtLogger{})
	assert.ErrorIs(t, err, ErrInvalidOptions, "zero Options must be rejected")

	bounds := map[string]func(o *Options){
		"chunk size max":   func(o *Options) { o.ChunkSize = 10000 },
		"purge batch max":  func(o *Options) { o.PurgeBatch = 5000 },
		"stop timeout max": func(o *Options) { o.StopTimeoutMs = 60000 },
	}
	for name, set := range bounds {
		t.Run(name, func(t *testing.T) {
			o := wtOptions()
			set(&o)
			_, err := NewWriter(withScores(&wtClient{}), keys, wtFingerprint, o, &wtLogger{})
			assert.NoError(t, err)
		})
	}

	rejected := map[string]func(o *Options){
		"chunk size 0":       func(o *Options) { o.ChunkSize = 0 },
		"chunk size -1":      func(o *Options) { o.ChunkSize = -1 },
		"chunk size max+1":   func(o *Options) { o.ChunkSize = 10001 },
		"purge batch 0":      func(o *Options) { o.PurgeBatch = 0 },
		"purge batch -1":     func(o *Options) { o.PurgeBatch = -1 },
		"purge batch max+1":  func(o *Options) { o.PurgeBatch = 5001 },
		"stop timeout 0":     func(o *Options) { o.StopTimeoutMs = 0 },
		"stop timeout -1":    func(o *Options) { o.StopTimeoutMs = -1 },
		"stop timeout max+1": func(o *Options) { o.StopTimeoutMs = 60001 },
	}
	for name, mutate := range rejected {
		t.Run(name, func(t *testing.T) {
			o := wtOptions()
			mutate(&o)
			_, err := NewWriter(withScores(&wtClient{}), keys, wtFingerprint, o, &wtLogger{})
			assert.ErrorIs(t, err, ErrInvalidOptions)
		})
	}
}

func TestWarnIfNamespaceInUseLogsReadErrors(t *testing.T) {
	t.Run("hgetall error is debug logged", func(t *testing.T) {
		e := newWtEnv(t, wtOptions())
		e.client.metaErr = errors.New("connection refused")
		e.w.warnIfNamespaceInUse()
		assert.Contains(t, e.log.debugText(), "could not read the meta hash to check the namespace: connection refused")
		assert.Empty(t, e.log.warnText())
		e.stop()
	})

	t.Run("unparseable updatedAtMs is debug logged without the raw value", func(t *testing.T) {
		e := newWtEnv(t, wtOptions())
		e.client.meta = map[string]string{UpdatedAtField: "abc"}
		e.w.warnIfNamespaceInUse()
		assert.Contains(t, e.log.debugText(), "unreadable meta updatedAtMs, skipping the shared namespace check")
		assert.NotContains(t, e.log.debugText(), "abc")
		assert.Empty(t, e.log.warnText())
		e.stop()
	})

	t.Run("a recent write is debug logged and never warns", func(t *testing.T) {
		e := newWtEnv(t, wtOptions())
		e.client.meta = map[string]string{UpdatedAtField: strconv.FormatInt(e.w.now().Add(-5*time.Second).UnixMilli(), 10)}
		e.w.warnIfNamespaceInUse()
		assert.Contains(t, e.log.debugText(), "the namespace was written")
		assert.Empty(t, e.log.warnText())
		e.stop()
	})

	t.Run("missing field logs nothing", func(t *testing.T) {
		e := newWtEnv(t, wtOptions())
		e.w.warnIfNamespaceInUse()
		assert.Empty(t, e.log.debugText())
		assert.Empty(t, e.log.warnText())
		e.stop()
	})
}

func TestWriterSuccess(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.w.PutFlags([]dtos.SplitDTO{wtFlag("f1", 5, "ACTIVE")}, nil, 5)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the flag write", func() bool { return e.client.count() == 1 && e.w.Status().PendingChanges == 0 })
	e.stop()

	calls := e.client.evals()
	require.Len(t, calls, 1)
	assert.Equal(t, FlagScript, calls[0].script)
	assert.Equal(t, slices.Concat(e.w.keys.FlagScriptKeys(), []string{e.w.keys.Lease()}), calls[0].keys, "the lease key is the last KEY")
	args := calls[0].args
	assert.Equal(t, wtFingerprint, args[0])
	assert.Len(t, args, 5+4+1+2, "ARGV carries no clock: the script reads Redis TIME; expected, owner and token are the last three args")
	assert.Equal(t, noCursor, lostWriteExpected(args))
	assert.Equal(t, testOwner, args[len(args)-2])
	assert.Equal(t, testToken, args[len(args)-1])
	assert.Equal(t, e.opts.Retention.Milliseconds(), args[1])
	assert.Equal(t, e.w.keys.FlagCursorField(), args[2])
	assert.Equal(t, int64(5), wtFlagCursor(args))
	ents := wtEntities(args)
	require.Len(t, ents, 1)
	assert.Equal(t, "f1", ents[0].name)
	assert.Equal(t, int64(5), ents[0].cn)
	assert.Equal(t, "0", ents[0].removed)
	assert.Contains(t, ents[0].json, `"name":"f1"`)

	st := e.w.Status()
	assert.True(t, st.Healthy)
	assert.Equal(t, int64(0), st.LagMs)
	assert.Equal(t, int64(0), st.FailedRounds)
}

func TestWriterRedisUnreachable(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.fail = func(int, wtCall) error {
		return &net.OpError{Op: "dial", Err: errors.New("connection refused")}
	}
	e.w.PutFlags(wtFlags("f1"), nil, 1)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	// the change gets MaxAttempts tries, then it is dropped; Redis stays behind until a resync repairs it
	wtWaitUntil(t, "the drop", func() bool { return e.w.Status().FailedRounds == 1 && e.w.Status().PendingChanges == 0 })

	assert.Equal(t, e.opts.MaxAttempts, e.client.count(), "the change is tried MaxAttempts times, then dropped")
	st := e.w.Status()
	assert.False(t, st.Healthy)
	assert.Equal(t, int64(1), st.FailedRounds)
	assert.Contains(t, st.LastError, "connection refused")
	assert.Equal(t, 0, st.PendingChanges, "the change is dropped, Redis behind the source")
	assert.Equal(t, 1, e.log.errorCount(), "one Error line for the dropped change")

	start := time.Now()
	e.stop()
	assert.Less(t, time.Since(start), 2*time.Second, "Stop must return promptly")
}

func TestWriterRecoversAfterOutage(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.fail = func(n int, _ wtCall) error {
		if n <= 3 {
			return &net.OpError{Op: "dial", Err: errors.New("down")}
		}
		return nil
	}
	e.w.PutFlags(wtFlags("f1"), nil, 1)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	// evals 1-3 fail: the first change is dropped after MaxAttempts
	wtWaitUntil(t, "the drop", func() bool { return e.w.Status().FailedRounds == 1 && e.w.Status().PendingChanges == 0 })
	assert.Equal(t, 3, e.client.count(), "the first change gets MaxAttempts tries, then it is dropped")
	assert.Equal(t, 1, e.log.errorCount(), "one Error line for the drop")

	// the outage is over: eval 4 succeeds for the second change
	e.w.PutFlags(wtFlags("f2"), nil, 2)
	wtWaitUntil(t, "recovery", func() bool { return e.client.count() == 4 && e.w.Status().PendingChanges == 0 })
	e.stop()

	assert.Equal(t, 4, e.client.count(), "three failed tries for the dropped change and one applied write for the next change")
	st := e.w.Status()
	// the dropped change is still missing from Redis and Start(nil) has no resync to repair it, so the status stays degraded
	assert.False(t, st.Healthy, "a later successful write does not hide the dropped change")
	assert.NotEmpty(t, st.LastError, "the degraded reason replaces the cleared last error")
	assert.Equal(t, int64(0), st.FailedRounds, "a successful write clears the failed rounds")
	assert.Equal(t, int64(0), st.LagMs)
	assert.Equal(t, e.clock.Now().UnixMilli(), st.LastSuccessUnixMs)
	assert.Equal(t, 1, e.log.errorCount(), "still exactly one Error line: the success logs nothing")
}

func TestWriterPartialFailure(t *testing.T) {
	opts := wtOptions()
	opts.ChunkSize = 2
	e := newWtEnv(t, opts)
	// the chunk holding f2 fails for the first MaxAttempts tries of the first change only
	failures := 0
	e.client.fail = func(_ int, c wtCall) error {
		if wtEntities(c.args)[0].name == "f2" && failures < opts.MaxAttempts {
			failures++
			return &net.OpError{Op: "read", Err: errors.New("i/o timeout")}
		}
		return nil
	}
	e.w.PutFlags(wtFlags("f0", "f1", "f2", "f3", "f4"), nil, 7)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	// chunks [f0 f1] ok (eval 1), [f2 f3] fails 3 times (evals 2-4): the chunk is dropped and [f4] is never sent
	wtWaitUntil(t, "the drop", func() bool { return e.w.Status().FailedRounds == 1 && e.w.Status().PendingChanges == 0 })
	assert.Equal(t, 1+opts.MaxAttempts, e.client.count(), "one good chunk, then MaxAttempts tries of the f2 chunk; the chunk after it is not sent")
	for _, c := range e.client.evals() {
		assert.NotEqual(t, "f4", wtEntities(c.args)[len(wtEntities(c.args))-1].name, "the last chunk, the only one with the real cursor, is not sent after the drop")
		assert.Equal(t, int64(-1), wtFlagCursor(c.args), "no call before the drop carries the real cursor, so the cursor did not advance past the dropped chunk")
	}
	assert.Equal(t, 1, e.log.errorCount(), "one Error line for the dropped chunk")
	assert.False(t, e.w.Status().Healthy)

	// the outage is over: a following change writes all three chunks; the f0 chunk is sent again because the change is new
	e.w.PutFlags(wtFlags("f0", "f1", "f2", "f3", "f4"), nil, 7)
	wtWaitUntil(t, "the following change", func() bool {
		return e.client.count() == 1+opts.MaxAttempts+3 && e.w.Status().PendingChanges == 0
	})
	e.stop()

	assert.Equal(t, 1+opts.MaxAttempts+3, e.client.count(), "the following change writes its three chunks once each, with no further failures")
	calls := e.client.evals()
	firstChunk := 0
	for _, c := range calls {
		if wtEntities(c.args)[0].name == "f0" {
			firstChunk++
		}
		// the drop freezes the group until a resync; Start(nil) makes the resync a no-op, so even the last chunk
		// of the following change sends noCursor and the stored cursor stays behind the data
		assert.Equal(t, int64(-1), wtFlagCursor(c.args), "no call after the drop sends the real cursor while the group is frozen")
	}
	assert.Equal(t, 2, firstChunk, "the f0 chunk is sent once per change: once by the dropped change and once by the following change")
	assert.Equal(t, int64(0), e.w.Status().FailedRounds, "the write after the outage clears the failed rounds")
}

func TestWriterCrashBetweenDataAndCursor(t *testing.T) {
	opts := wtOptions()
	opts.ChunkSize = 2
	e := newWtEnv(t, opts)
	reached := make(chan struct{})
	proceed := make(chan struct{})
	e.client.fail = func(n int, _ wtCall) error {
		if n == 2 {
			close(reached)
			wtHold(t, proceed, "proceed signal")
			// the drain deadline passes while chunk 2 is in flight, so the stop cuts the change short
			e.clock.Add(time.Duration(opts.StopTimeoutMs) * time.Millisecond)
		}
		return nil
	}
	flags := wtFlags("f0", "f1", "f2", "f3", "f4")
	e.w.PutFlags(flags, nil, 7)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	wtWithinDeadline(t, "the first chunk to reach Redis", reached, 5*time.Second)

	stopped := make(chan struct{})
	go func() {
		e.stop()
		close(stopped)
	}()
	wtWaitUntil(t, "stop requested", e.w.stopped)
	close(proceed)
	wtWithinDeadline(t, "Stop to return", stopped, 5*time.Second)

	first := e.client.evals()
	require.Len(t, first, 2, "chunks 1 and 2 only")
	for _, c := range first {
		assert.Equal(t, int64(-1), wtFlagCursor(c.args), "no call before the stop carries the real cursor")
	}

	w2, err := NewWriter(withScores(e.client), e.w.keys, wtFingerprint, opts, e.log)
	require.NoError(t, err)
	w2.now = e.clock.Now
	w2.wait = func(time.Duration) bool { return !w2.stopped() }
	src := &wtSource{flags: flags, flagsCn: 7}
	if err := w2.Start(src); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the resync", func() bool { return e.client.count() == 6 && w2.Status().PendingChanges == 0 })
	w2.Stop()

	var cursors []int64
	for _, c := range e.client.evals() {
		if slices.Equal(c.keys, slices.Concat(e.w.keys.FlagScriptKeys(), []string{e.w.keys.Lease()})) {
			cursors = append(cursors, wtFlagCursor(c.args))
		}
	}
	assert.Equal(t, []int64{-1, -1, -1, -1, 7}, cursors, "the real cursor only ever rides the last chunk, after its data")
}

func TestResetBatchesMetaFields(t *testing.T) {
	c := &wtClient{}
	e, _ := wtResetFixture(t, c)
	const segments = 1200
	c.meta = map[string]string{"fence": "7", "fingerprint": wtFingerprint, "flags.till": "1", "rbs.till": "1"}
	cursors := []string{"flags.till", "rbs.till"}
	for i := 0; i < segments; i++ {
		field := fmt.Sprintf("seg.s%d.till", i)
		c.meta[field] = "1"
		cursors = append(cursors, field)
	}

	require.NoError(t, e.w.Reset())

	var removed, segmentCursors []string
	metaCalls, lastMeta, firstData := 0, -1, -1
	for i, call := range c.evals() {
		switch call.args[2] {
		case "meta":
			metaCalls++
			lastMeta = i
			require.LessOrEqual(t, len(call.args)-3, resetBatch, "a meta call carries at most resetBatch fields")
			for _, a := range call.args[3:] {
				removed = append(removed, a.(string))
			}
		case "del":
			if firstData < 0 {
				firstData = i
			}
			require.LessOrEqual(t, len(call.keys)-2, resetBatch, "a del call carries at most resetBatch data keys")
			for _, a := range call.args[3:] {
				segmentCursors = append(segmentCursors, a.(string))
			}
		}
	}
	// the flag and rule-based cursors go in the meta call; each segment cursor leaves with its segment's keys in a del call
	assert.Equal(t, 1, metaCalls, "two meta fields fit in one meta call")
	assert.ElementsMatch(t, []string{"flags.till", "rbs.till"}, removed, "fence and fingerprint are kept")
	assert.ElementsMatch(t, cursors[2:], segmentCursors, "every segment cursor leaves with its segment's keys")
	require.NotEqual(t, -1, firstData, "the data keys are deleted after the cursors")
	assert.Less(t, lastMeta, firstData, "all meta calls run before the first data call")
}

// wtCallsReturn runs f and fails the test if it does not return in time
func wtCallsReturn(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		f()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(wtWaitDeadline):
		t.Fatalf("%s blocked", what)
	}
}

func TestAbortDoesNotDrainQueuedEntries(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	gate := make(chan struct{})
	e.client.fail = func(n int, _ wtCall) error {
		if n == 1 {
			wtHold(t, gate, "gate signal")
		}
		return nil
	}
	e.w.PutFlags(wtFlags("a"), nil, 1)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the first write in flight", func() bool { return e.client.count() == 1 })
	e.w.PutFlags(wtFlags("b"), nil, 2)
	e.w.PutFlags(wtFlags("c"), nil, 3)

	aborted := make(chan struct{})
	go func() {
		e.w.Abort()
		close(aborted)
	}()
	wtWaitUntil(t, "the writer to refuse input", e.w.stopped)
	select {
	case <-aborted:
		t.Fatal("Abort returned before the in-flight write finished")
	default:
	}

	close(gate)
	select {
	case <-aborted:
	case <-time.After(wtWaitDeadline):
		t.Fatal("Abort did not return")
	}
	select {
	case <-e.w.done:
	case <-time.After(wtWaitDeadline):
		t.Fatal("the writer goroutine did not exit")
	}

	assert.Equal(t, 1, e.client.count(), "only the in-flight write reached Redis, the queued entries were not drained")
	st := e.w.Status()
	assert.Equal(t, 0, st.PendingChanges, "queue cleared")
	assert.GreaterOrEqual(t, st.DroppedChanges, int64(1), "the queued entries are counted as dropped")
}

func TestBeginAbortRefusesChangesWithoutWaitingForTheWorker(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	gate := make(chan struct{})
	e.client.fail = func(n int, _ wtCall) error {
		if n == 1 {
			wtHold(t, gate, "gate signal")
		}
		return nil
	}
	e.w.PutFlags(wtFlags("a"), nil, 1)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the first write in flight", func() bool { return e.client.count() == 1 })

	returned := make(chan struct{})
	go func() {
		e.w.BeginAbort()
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(wtWaitDeadline):
		t.Fatal("BeginAbort waited for the in-flight write")
	}
	assert.True(t, e.w.stopped(), "the writer refuses input as soon as BeginAbort returns")
	before := e.w.Status().DroppedChanges
	e.w.PutFlags(wtFlags("b"), nil, 2)
	assert.Equal(t, before+1, e.w.Status().DroppedChanges, "a change offered after BeginAbort is refused")

	close(gate)
	e.w.Abort()
	assert.Equal(t, 1, e.client.count(), "the refused change never reached Redis")
}

func TestAbortAfterStopIsSafe(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.w.PutFlags(wtFlags("a"), nil, 1)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	wtCallsReturn(t, "Stop", e.w.Stop)
	wtCallsReturn(t, "Abort after Stop", e.w.Abort)
	assert.Equal(t, 0, e.w.Status().PendingChanges)
}

func TestStopAfterAbortIsSafe(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.w.PutFlags(wtFlags("a"), nil, 1)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	wtCallsReturn(t, "Abort", e.w.Abort)
	wtCallsReturn(t, "Stop after Abort", e.w.Stop)
	wtCallsReturn(t, "second Abort", e.w.Abort)
	assert.Equal(t, 0, e.w.Status().PendingChanges)
}

func TestWriterEnvironmentMismatch(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	gate := make(chan struct{})
	e.client.fail = func(n int, _ wtCall) error {
		if n == 1 {
			wtHold(t, gate, "gate signal")
			return errors.New("redis error reply: PROXY_ENV_MISMATCH")
		}
		return nil
	}
	e.w.PutFlags(wtFlags("a"), nil, 1)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	e.w.PutFlags(wtFlags("b"), nil, 2)
	e.w.PutFlags(wtFlags("c"), nil, 3)
	close(gate)
	wtWaitUntil(t, "the mismatch", func() bool { return e.w.Status().EnvironmentMismatch })

	e.w.PutFlags(wtFlags("d"), nil, 4)
	e.w.PutSegment("s", []string{"k"}, nil, 4)
	e.stop()

	assert.Equal(t, 1, e.client.count(), "no retry and nothing sent after the mismatch")
	st := e.w.Status()
	assert.True(t, st.EnvironmentMismatch)
	assert.False(t, st.Healthy)
	assert.Equal(t, ErrEnvironmentMismatch.Error(), st.LastError)
	assert.Equal(t, 0, st.PendingChanges, "queue cleared")
	assert.Equal(t, int64(2), st.RefusedChanges)
	assert.Equal(t, int64(0), st.FailedRounds)
}

func TestSuccessClearsLastError(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.fail = func(n int, _ wtCall) error {
		if n <= 3 {
			return errors.New("BUSY redis is busy")
		}
		return nil
	}
	e.w.PutFlags(wtFlags("a"), nil, 1)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	// evals 1-3 are BUSY: the first change is dropped after MaxAttempts, so the failed round is a drop
	wtWaitUntil(t, "the drop", func() bool { return e.w.Status().FailedRounds == 1 && e.w.Status().PendingChanges == 0 })
	st := e.w.Status()
	assert.False(t, st.Healthy, "the dropped change leaves the writer unhealthy")
	assert.Contains(t, st.LastError, "BUSY redis is busy", "the drop records the last error")
	assert.Equal(t, 3, e.client.count(), "the first change gets MaxAttempts tries, then it is dropped")

	// eval 4 succeeds for the next change: the success clears the error of the dropped change
	e.w.PutFlags(wtFlags("b"), nil, 2)
	wtWaitUntil(t, "the write after the drop", func() bool { return e.client.count() == 4 && e.w.Status().PendingChanges == 0 })
	e.stop()

	assert.Equal(t, 4, e.client.count(), "three BUSY tries, then one successful write of the next change")
	st = e.w.Status()
	assert.False(t, st.Healthy, "the success does not clear the degraded state of the dropped change")
	assert.Contains(t, st.LastError, "BUSY redis is busy", "the sticky reason names the dropped change")
	assert.Equal(t, int64(0), st.FailedRounds, "the successful write clears FailedRounds")
}

func TestResetClearsHealthAndLastError(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.w.recordDrop("flag write", 3, errors.New("BUSY redis is busy"))
	require.False(t, e.w.Status().Healthy)

	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
				_ = e.w.Status()
			}
		}
	}()
	err := e.w.Reset()
	close(done)
	wg.Wait()
	require.NoError(t, err)

	st := e.w.Status()
	assert.True(t, st.Healthy)
	assert.Equal(t, "", st.LastError)
	assert.Empty(t, st.ErrorClass)
	assert.Equal(t, int64(0), st.FailedRounds)
}

func TestNoResyncAfterEnvironmentMismatch(t *testing.T) {
	opts := wtOptions()
	opts.ChunkSize = 1
	e := newWtEnv(t, opts)
	e.client.fail = func(_ int, c wtCall) error {
		for _, ent := range wtEntities(c.args) {
			switch ent.name {
			case "b":
				return errors.New("PROXY_BAD_ARGS")
			case "c":
				return errors.New("redis error reply: PROXY_ENV_MISMATCH")
			}
		}
		return nil
	}
	src := &wtSource{}
	e.w.PutFlags(wtFlags("a", "b", "c"), nil, 7)
	if err := e.w.Start(src); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the mismatch", func() bool { return e.w.Status().EnvironmentMismatch })
	e.stop()

	st := e.w.Status()
	assert.Equal(t, int64(0), st.Resyncs, "a refused chunk must not schedule a resync once the environment mismatches")
	assert.Empty(t, st.ErrorClass, "a prior entity refusal does not leak into the mismatch status")
	assert.Equal(t, 1, src.flagsCalls, "only the startup resync reads the Source")
}

func TestWriterOverflowTriggersResync(t *testing.T) {
	opts := wtOptions()
	opts.MaxPendingChanges = 10
	e := newWtEnv(t, opts)
	e.w.PutSegment("A", wtKeysOf(6, "a"), nil, 1)
	e.w.PutSegment("B", wtKeysOf(6, "b"), nil, 2)

	st := e.w.Status()
	assert.Equal(t, int64(0), st.Resyncs, "no source yet: an overflow without a source is not counted")
	assert.Equal(t, 1, st.PendingChanges, "queue cleared, then the triggering change B is queued")
	assert.Equal(t, 1, e.log.errorCount(), "the dropped count is logged")

	src := &wtSource{
		flags:   wtFlags("f1"),
		flagsCn: 3,
		segs: []SegmentState{
			{Name: "A", Active: wtKeyMap(wtKeysOf(6, "a"), 1), ChangeNumber: 1},
			{Name: "B", Active: wtKeyMap(wtKeysOf(6, "b"), 2), ChangeNumber: 2},
		},
	}
	if err := e.w.Start(src); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the resync", func() bool { return e.client.count() == 7 && e.w.Status().PendingChanges == 0 })
	e.stop()

	assert.Equal(t, 7, e.client.count(), "flags, rule-based segments, a repair and a write per segment, and the queued triggering change B")
	assert.Equal(t, int64(0), e.w.Status().Resyncs, "the startup resync is not counted")
	assert.Equal(t, 1, src.flagsCalls)
	assert.Equal(t, 1, e.log.errorCount())
}

func TestOverflowKeepsTriggeringChange(t *testing.T) {
	opts := wtOptions()
	opts.MaxPendingChanges = 10
	e := newWtEnv(t, opts)
	e.w.PutSegment("A", wtKeysOf(6, "a"), nil, 1)
	e.w.PutSegment("B", wtKeysOf(6, "b"), nil, 2)

	assert.Equal(t, 1, e.w.Status().PendingChanges, "the dropped queue is replaced by the triggering change")
	assert.Equal(t, 1, e.log.errorCount())

	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the triggering change is written", func() bool { return e.client.count() == 1 && e.w.Status().PendingChanges == 0 })
	e.stop()

	calls := e.client.evals()
	if assert.Len(t, calls, 1, "only the triggering change is written, A was dropped") {
		assert.Equal(t, SegmentScript, calls[0].script)
		assert.Equal(t, e.w.keys.SegmentCursorField("B"), calls[0].args[3])
	}
}

func wtKeyMap(keys []string, cn int64) map[string]int64 {
	m := make(map[string]int64, len(keys))
	for _, k := range keys {
		m[k] = cn
	}
	return m
}

func TestWriterRejectsBadSegmentName(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	for _, name := range []string{"", "a*", "b?", "c[1]", `d\e`} {
		e.w.PutSegment(name, []string{"k"}, nil, 1)
	}
	st := e.w.Status()
	assert.Equal(t, int64(5), st.RejectedChanges)
	assert.Equal(t, 5, e.log.errorCount())
	assert.Equal(t, 0, st.PendingChanges)
	assert.Equal(t, 0, e.client.count())
}

func TestSegmentRefusedKeyFreezesGroup(t *testing.T) {
	opts := wtOptions()
	opts.ChunkSize = 1
	e := newWtEnv(t, opts)
	e.client.fail = func(_ int, c wtCall) error {
		_, _, adds, _ := wtSegArgs(c.args)
		for _, k := range adds {
			if k.key == "bad" {
				return errors.New("PROXY_BAD_ARGS")
			}
		}
		return nil
	}
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	e.w.PutSegment("s", []string{"ok1"}, nil, 5)
	wtWaitUntil(t, "the first clean write", func() bool { return e.client.count() == 1 && e.w.Status().PendingChanges == 0 })
	e.w.PutSegment("s", []string{"bad"}, nil, 6)
	wtWaitUntil(t, "the refused write", func() bool { return e.client.count() == 2 && e.w.Status().PendingChanges == 0 })
	e.w.PutSegment("s", []string{"ok2"}, nil, 7)
	wtWaitUntil(t, "the second clean write", func() bool { return e.client.count() == 3 && e.w.Status().PendingChanges == 0 })
	e.stop()

	calls := e.client.evals()
	_, first, _, _ := wtSegArgs(calls[0].args)
	_, last, _, _ := wtSegArgs(calls[2].args)
	assert.Equal(t, int64(5), first)
	assert.Equal(t, int64(5), last, "a clean write after a refused key must not advance the cursor past the last written one")
}

func TestWriterPutDoesNotBlock(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	e.client.fail = func(n int, _ wtCall) error {
		if n == 1 {
			entered <- struct{}{}
			wtHold(t, release, "release signal")
		}
		return nil
	}
	e.w.PutFlags(wtFlags("f1"), nil, 1)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the worker never reached Eval")
	}

	done := make(chan struct{})
	go func() {
		for i := 0; i < 200; i++ {
			e.w.PutFlags(wtFlags("x"), nil, 2)
			e.w.PutSegment("s", []string{"k"}, nil, 2)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Put* blocked while Eval was blocked")
	}
	releaseOnce.Do(func() { close(release) })
	e.stop()
}

func TestWriterSingleLargeChangeNotOverflow(t *testing.T) {
	opts := wtOptions()
	opts.MaxPendingChanges = 100
	e := newWtEnv(t, opts)
	e.w.PutSegment("big", wtKeysOf(300, "k"), nil, 5)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the big write", func() bool { return e.client.count() == 1 && e.w.Status().PendingChanges == 0 })
	e.stop()

	st := e.w.Status()
	assert.Equal(t, int64(0), st.Resyncs)
	assert.Equal(t, 0, e.log.errorCount())
	name, _, adds, _ := wtSegArgs(e.client.evals()[0].args)
	assert.Equal(t, "big", name)
	assert.Len(t, adds, 300)
}

func TestWriterSegmentEmptyChangeWritesCursor(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.w.PutSegment("empty", nil, nil, 42)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the cursor write", func() bool { return e.client.count() == 1 && e.w.Status().PendingChanges == 0 })
	e.stop()

	call := e.client.evals()[0]
	assert.Equal(t, SegmentScript, call.script)
	assert.Equal(t, slices.Concat(e.w.keys.SegmentKeys("empty"), []string{e.w.keys.Lease()}), call.keys, "the lease key is the last KEY")
	assert.Equal(t, e.w.keys.SegmentCursorField("empty"), call.args[3])
	name, cursor, adds, rems := wtSegArgs(call.args)
	assert.Equal(t, "empty", name)
	assert.Equal(t, int64(42), cursor)
	assert.Empty(t, adds)
	assert.Empty(t, rems)
}

func TestWriterSkippedEntityDoesNotAdvanceCursor(t *testing.T) {
	t.Run("marshal error", func(t *testing.T) {
		e := newWtEnv(t, wtOptions())
		e.w.marshal = func(v interface{}) ([]byte, error) {
			if d, ok := v.(dtos.SplitDTO); ok && d.Name == "bad" {
				return nil, errors.New("boom")
			}
			return json.Marshal(v)
		}
		e.w.PutFlags(wtFlags("good", "bad"), nil, 7)
		if err := e.w.Start(nil); err != nil {
			t.Fatal(err)
		}
		wtWaitUntil(t, "the write", func() bool { return e.client.count() == 1 && e.w.Status().PendingChanges == 0 })
		e.stop()

		call := e.client.evals()[0]
		ents := wtEntities(call.args)
		require.Len(t, ents, 1)
		assert.Equal(t, "good", ents[0].name)
		assert.Equal(t, int64(-1), wtFlagCursor(call.args))
		assert.Equal(t, int64(1), e.w.Status().RejectedChanges)
		assert.GreaterOrEqual(t, e.log.errorCount(), 1)
	})

	t.Run("bad args chunk", func(t *testing.T) {
		opts := wtOptions()
		opts.ChunkSize = 1
		e := newWtEnv(t, opts)
		e.client.fail = func(_ int, c wtCall) error {
			if wtEntities(c.args)[0].name == "b" {
				return errors.New("PROXY_BAD_ARGS")
			}
			return nil
		}
		e.w.PutFlags(wtFlags("a", "b", "c"), nil, 7)
		if err := e.w.Start(nil); err != nil {
			t.Fatal(err)
		}
		wtWaitUntil(t, "the write", func() bool { return e.client.count() == 3 && e.w.Status().PendingChanges == 0 })
		e.stop()

		for _, c := range e.client.evals() {
			assert.Equal(t, int64(-1), wtFlagCursor(c.args))
		}
		assert.Equal(t, int64(1), e.w.Status().RejectedChanges)
		assert.Equal(t, int64(0), e.w.Status().FailedRounds)
	})
}

func TestWriterLagCoversResync(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	src := &wtSource{onFlags: func() {
		close(entered)
		wtHold(t, release, "release signal")
	}}
	if err := e.w.Start(src); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the resync never started")
	}

	e.clock.Add(5 * time.Minute)
	assert.GreaterOrEqual(t, e.w.Status().LagMs, int64(5*60*1000), "lag counts the running resync")

	releaseOnce.Do(func() { close(release) })
	wtWaitUntil(t, "the resync to finish", func() bool { return e.w.Status().LagMs == 0 })
	e.stop()
}

func TestWriterBurstWithinCapNoResync(t *testing.T) {
	opts := wtOptions()
	opts.MaxPendingChanges = 100
	e := newWtEnv(t, opts)
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	e.client.fail = func(n int, _ wtCall) error {
		if n == 1 {
			wtHold(t, release, "release signal")
		}
		return nil
	}
	e.w.PutSegment("s0", wtKeysOf(5, "k"), nil, 1)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the first write to block", func() bool { return e.client.count() == 1 })
	for i := 1; i < 10; i++ {
		e.w.PutSegment(fmt.Sprintf("s%d", i), wtKeysOf(5, "k"), nil, 1)
	}
	assert.Equal(t, 10, e.w.Status().PendingChanges)

	releaseOnce.Do(func() { close(release) })
	wtWaitUntil(t, "all writes", func() bool { return e.client.count() == 10 && e.w.Status().PendingChanges == 0 })
	e.stop()

	assert.Equal(t, int64(0), e.w.Status().Resyncs)
	assert.Equal(t, 0, e.log.errorCount())
}

func TestWriterOverflowDuringResyncSchedulesOnePass(t *testing.T) {
	opts := wtOptions()
	opts.MaxPendingChanges = 10
	e := newWtEnv(t, opts)
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	calls := 0
	src := &wtSource{onFlags: func() {
		calls++
		if calls == 1 {
			close(entered)
			wtHold(t, release, "release signal")
		}
	}}
	if err := e.w.Start(src); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the resync never started")
	}

	for i := 0; i < 6; i++ {
		e.w.PutSegment(fmt.Sprintf("s%d", i), wtKeysOf(6, "k"), nil, 1)
	}
	assert.Equal(t, int64(5), e.w.Status().Resyncs, "every overflow is counted (each put after the first overflows: the triggering change is kept)")

	releaseOnce.Do(func() { close(release) })
	wtWaitUntil(t, "the extra pass", func() bool { return e.client.count() == 5 && e.w.Status().PendingChanges == 0 })
	e.stop()

	assert.Equal(t, 2, calls, "exactly one pass after the running resync")
	assert.Equal(t, 5, e.client.count(), "two passes of flags and rule-based segments, plus the queued triggering change")
}

func TestWriterWorkerDoesNotHoldMutexAcrossSource(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	inFlags := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	var enteredOnce sync.Once
	src := &wtSource{onFlags: func() {
		enteredOnce.Do(func() { close(inFlags) })
		wtHold(t, release, "release signal")
	}}
	if err := e.w.Start(src); err != nil {
		t.Fatal(err)
	}
	select {
	case <-inFlags:
	case <-time.After(2 * time.Second):
		t.Fatal("the worker never entered Source.Flags")
	}

	putDone := make(chan struct{})
	go func() {
		e.w.PutFlags(wtFlags("f1"), nil, 2)
		close(putDone)
	}()
	select {
	case <-putDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Put* waited while Source.Flags was blocked: the worker holds the writer mutex across Source.Flags")
	}

	releaseOnce.Do(func() { close(release) })
	wtWaitUntil(t, "the queued write", func() bool { return e.client.count() == 3 && e.w.Status().PendingChanges == 0 })
	e.stop()
}

func TestWriterRefusedLiveChunkSchedulesResync(t *testing.T) {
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
	src := &wtSource{}
	e.w.PutFlags(wtFlags("a", "b"), nil, 7)
	if err := e.w.Start(src); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the live write and the resync pass", func() bool { return e.client.count() == 6 && e.w.Status().PendingChanges == 0 })
	e.stop()

	assert.Equal(t, 2, src.flagsCalls, "the startup resync and one resync scheduled by the refused chunk")
	assert.Equal(t, int64(1), e.w.Status().Resyncs)
	assert.Equal(t, int64(1), e.w.Status().RejectedChanges)
}

// every refused live chunk schedules exactly one resync
func TestRefusedChunkSchedulesOneResync(t *testing.T) {
	opts := wtOptions()
	opts.ChunkSize = 1
	e := newWtEnv(t, opts)
	e.client.fail = func(_ int, c wtCall) error {
		ents := wtEntities(c.args)
		if len(ents) == 1 && (ents[0].name == "b" || ents[0].name == "c") {
			return errors.New("PROXY_BAD_ARGS")
		}
		return nil
	}
	pending := func() bool {
		e.w.mtx.Lock()
		defer e.w.mtx.Unlock()
		return e.w.needResync
	}
	e.w.PutFlags(wtFlags("a", "b"), nil, 7)
	if err := e.w.Start(&wtSource{}); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the first refused chunk and its resync", func() bool {
		return e.w.Status().Resyncs == 1 && e.w.Status().PendingChanges == 0 && !pending()
	})
	e.w.PutFlags(wtFlags("c"), nil, 8)
	wtWaitUntil(t, "the second refused chunk and its resync", func() bool { return e.w.Status().Resyncs == 2 })
	e.stop()

	assert.Equal(t, int64(2), e.w.Status().RejectedChanges, "each live chunk is refused once")
	assert.Equal(t, int64(2), e.w.Status().Resyncs, "one resync per refused live chunk")
}

func TestInvalidSegmentNameSkipsEntity(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.w.PutSegment("", []string{"k0"}, nil, 3)
	e.w.PutSegment("a*b", []string{"k1"}, nil, 3)
	e.w.PutSegment("seg[1]", []string{"k2"}, nil, 3)
	e.w.PutSegment("valid", []string{"k3"}, nil, 3)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the valid segment write", func() bool { return e.client.count() >= 1 && e.w.Status().PendingChanges == 0 })
	e.w.PutFlags(wtFlags("f"), nil, 4)
	wtWaitUntil(t, "the flag write after the invalid names", func() bool { return e.client.count() >= 2 && e.w.Status().PendingChanges == 0 })
	e.stop()

	assert.Equal(t, int64(3), e.w.Status().RejectedChanges, "each invalid name is rejected once")
	assert.Equal(t, 3, e.log.errorCount(), "one Error per invalid name")
	var segNames []string
	var segCursors, flagCursors []int64
	for _, c := range e.client.evals() {
		switch c.script {
		case SegmentScript:
			name, cur, _, _ := wtSegArgs(c.args)
			segNames = append(segNames, name)
			segCursors = append(segCursors, cur)
		case FlagScript:
			flagCursors = append(flagCursors, wtFlagCursor(c.args))
		}
	}
	assert.Equal(t, []string{"valid"}, segNames, "only the valid segment is written")
	assert.Equal(t, []int64{3}, segCursors, "the valid segment is sent with its real cursor")
	assert.Equal(t, []int64{4}, flagCursors, "the flag group is sent with its real cursor")

	g := e.w.groups[e.w.keys.SegmentCursorField("valid")]
	if g != nil {
		assert.Empty(t, g.names, "no skip recorded for the valid segment")
		assert.False(t, g.whole, "no whole-group freeze")
	}
	for _, name := range []string{"", "a*b", "seg[1]"} {
		assert.Nil(t, e.w.groups[e.w.keys.SegmentCursorField(name)], "no group state for invalid name %q", name)
	}
}

// wtHasArg reports whether a script call carries v as a whole argument (entity, key or segment name)
func wtHasArg(args []interface{}, v string) bool {
	for _, a := range args {
		if s, ok := a.(string); ok && s == v {
			return true
		}
	}
	return false
}

func TestWriterRefusedChunkIsolatesBadEntity(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.fail = func(_ int, c wtCall) error {
		if wtHasArg(c.args, "bad") {
			return errors.New("PROXY_BAD_ARGS")
		}
		return nil
	}
	e.w.PutFlags(wtFlags("a", "bad", "c"), nil, 7)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the write", func() bool { return e.client.count() == 4 && e.w.Status().PendingChanges == 0 })
	e.stop()

	var written []string
	for _, c := range e.client.evals() {
		if wtHasArg(c.args, "bad") {
			continue
		}
		for _, en := range wtEntities(c.args) {
			written = append(written, en.name)
		}
	}
	assert.Equal(t, []string{"a", "c"}, written, "the good entities are written one by one")
	for _, c := range e.client.evals() {
		if wtHasArg(c.args, "bad") {
			continue
		}
		assert.Equal(t, int64(-1), wtFlagCursor(c.args), "no accepted call carries the cursor once an entity was skipped")
	}
	assert.Equal(t, int64(1), e.w.Status().RejectedChanges, "only the refused entity is counted as skipped")
	assert.Equal(t, int64(0), e.w.Status().FailedRounds)

	e.log.mu.Lock()
	msgs := append([]string(nil), e.log.errors...)
	e.log.mu.Unlock()
	require.Len(t, msgs, 2, "the refused chunk (with its skipped entity) and the skipped data are logged")
	assert.Contains(t, msgs[0], "chunk of 3 entities", "the chunk refusal is logged once, with the Redis text")
	assert.Contains(t, msgs[0], `"bad"`)
}

func TestWriterOverflowWithoutSourceDoesNotScheduleResync(t *testing.T) {
	opts := wtOptions()
	opts.MaxPendingChanges = 10
	e := newWtEnv(t, opts)
	e.w.PutSegment("A", wtKeysOf(6, "a"), nil, 1)
	e.w.PutSegment("B", wtKeysOf(6, "b"), nil, 2)

	e.w.mtx.Lock()
	canResync := e.w.canResync
	needResync := e.w.needResync
	e.w.mtx.Unlock()
	assert.False(t, canResync, "no source is configured")
	assert.False(t, needResync, "no resync is scheduled without a source")
	assert.Equal(t, int64(0), e.w.Status().Resyncs, "no resync is counted without a source")

	e.log.mu.Lock()
	msgs := append([]string(nil), e.log.errors...)
	e.log.mu.Unlock()
	require.Len(t, msgs, 1)
	assert.Contains(t, msgs[0], "no resync is scheduled because no source is configured")
	assert.NotContains(t, msgs[0], "is scheduled from the local state")
}

func TestOverflowWithoutSourceStaysFrozen(t *testing.T) {
	opts := wtOptions()
	opts.MaxPendingChanges = 10
	e := newWtEnv(t, opts)
	reached := make(chan struct{})
	gate := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gate) }) }
	t.Cleanup(release)
	e.client.fail = func(n int, _ wtCall) error {
		if n == 1 {
			close(reached)
			wtHold(t, gate, "gate signal")
		}
		return nil
	}
	e.w.PutSegment("C", wtKeysOf(1, "c"), nil, 5)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reached:
	case <-time.After(5 * time.Second):
		t.Fatal("the first write did not start")
	}
	e.w.PutSegment("A", wtKeysOf(6, "a"), nil, 6)
	e.w.PutSegment("B", wtKeysOf(6, "b"), nil, 7)
	release()
	wtWaitUntil(t, "the writes", func() bool { return e.client.count() == 2 && e.w.Status().PendingChanges == 0 })
	e.stop()

	assert.Equal(t, int64(0), e.w.Status().Resyncs, "no source is configured, so no resync is counted")
	e.log.mu.Lock()
	msgs := append([]string(nil), e.log.errors...)
	e.log.mu.Unlock()
	require.Len(t, msgs, 1)
	assert.Contains(t, msgs[0], "no resync is scheduled because no source is configured")

	calls := e.client.evals()
	require.Len(t, calls, 2)
	assert.Equal(t, int64(noCursor), calls[1].args[4], "the overflowed group stays frozen and sends no new cursor")
}

func TestOverflowFreezesCursorsUntilResync(t *testing.T) {
	opts := wtOptions()
	opts.MaxPendingChanges = 10
	e := newWtEnv(t, opts)
	reached := make(chan struct{})
	gate := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gate) }) }
	t.Cleanup(release)
	e.client.fail = func(n int, _ wtCall) error {
		if n == 1 {
			close(reached)
			wtHold(t, gate, "gate signal")
		}
		return nil
	}
	src := &wtSource{flags: wtFlags("a", "b"), flagsCn: 8, permAt: 2, permErr: errors.New("WRONGTYPE source flags unreadable")}
	if err := e.w.Start(src); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reached:
	case <-time.After(5 * time.Second):
		t.Fatal("the startup resync did not start")
	}
	e.w.PutSegment("A", wtKeysOf(6, "a"), nil, 6)
	e.w.PutSegment("B", wtKeysOf(6, "b"), nil, 7)
	release()

	flagCursors := func() []int64 {
		var out []int64
		for _, c := range e.client.evals() {
			if c.script == FlagScript && c.args[2] == "flags.till" {
				out = append(out, c.args[3].(int64))
			}
		}
		return out
	}
	segCursors := func() []int64 {
		var out []int64
		for _, c := range e.client.evals() {
			if c.script == SegmentScript {
				out = append(out, c.args[4].(int64))
			}
		}
		return out
	}
	wtWaitUntil(t, "the frozen write after the failed resync pass", func() bool { return len(segCursors()) == 1 && e.w.Status().PendingChanges == 0 })
	e.w.RequestResync()
	e.w.PutSegment("D", wtKeysOf(6, "d"), nil, 12)
	wtWaitUntil(t, "the write after the clean resync", func() bool { return len(segCursors()) == 2 })
	e.stop()

	assert.Equal(t, []int64{int64(noCursor), 12}, segCursors(), "the overflowed group sends no cursor while the failed pass leaves the overflow set, and its real cursor after a clean resync")
	assert.Equal(t, []int64{8, 8}, flagCursors(), "the startup pass and the clean resync each write the flags cursor")
}

// the test protects the retry cap. When the MaxAttempts tries of a change are exhausted the change is dropped,
// not kept and retried; a later change is still written.
func TestWriterMaxAttemptsExhaustedDropsChange(t *testing.T) {
	opts := wtOptions()
	e := newWtEnv(t, opts)
	e.client.fail = func(n int, _ wtCall) error {
		if n <= opts.MaxAttempts {
			return &net.OpError{Op: "dial", Err: errors.New("redis down")}
		}
		return nil
	}
	e.w.PutFlags(wtFlags("a"), nil, 7)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the drop", func() bool { return e.w.Status().FailedRounds == 1 && e.w.Status().PendingChanges == 0 })

	s := e.w.Status()
	assert.False(t, s.Healthy)
	assert.Equal(t, int64(1), s.FailedRounds)
	assert.Equal(t, "dial: redis down", s.LastError)
	assert.Equal(t, 0, s.PendingChanges, "the change is dropped after MaxAttempts, it is not kept for another try")
	assert.Equal(t, 1, e.log.errorCount(), "one error line for the dropped change")
	require.Equal(t, opts.MaxAttempts, e.client.count(), "exactly MaxAttempts tries, no retry after the cap")

	e.w.PutFlags(wtFlags("b"), nil, 8)
	wtWaitUntil(t, "the later change", func() bool { return e.client.count() == opts.MaxAttempts+1 && e.w.Status().PendingChanges == 0 })
	e.stop()

	calls := e.client.evals()
	require.Len(t, calls, opts.MaxAttempts+1)
	for _, c := range calls[:opts.MaxAttempts] {
		assert.Equal(t, "a", wtEntities(c.args)[0].name, "the tries are for the dropped change")
	}
	assert.Equal(t, "b", wtEntities(calls[opts.MaxAttempts].args)[0].name, "the dropped change is not sent again; the later change is")
	assert.False(t, e.w.Status().Healthy, "the dropped change is not repaired, so the status stays degraded")
	assert.Equal(t, int64(0), e.w.Status().FailedRounds, "a successful write clears the failed rounds")
}

// concurrent and repeated calls never block, even while a resync runs, and coalesce into one more pass
func TestRequestResyncConcurrentCallsCoalesce(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	entered := make(chan struct{})
	release := make(chan struct{})
	var once, releaseOnce sync.Once
	releaseGate := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseGate)
	src := newSegDoneSource(&wtSource{flags: wtFlags("a"), flagsCn: 1})
	src.onFlags = func() {
		once.Do(func() {
			close(entered)
			wtHold(t, release, "release signal")
		})
	}
	if err := e.w.Start(src); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the startup resync did not start")
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				e.w.RequestResync()
			}
		}()
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RequestResync blocked while the worker was busy")
	}

	releaseGate()
	wtWaitUntil(t, "the requested resync", func() bool { return src.passes.Load() >= 2 })
	e.stop()
	assert.Equal(t, int32(2), src.passes.Load(), "the startup pass and one coalesced pass")
	assert.Equal(t, int64(0), e.w.Status().Resyncs, "a requested resync is not an overflow event")
}

// before Start, without a source, after Stop and in an environment mismatch the call does nothing
func TestRequestResyncIsNoOpWithoutRunningWriter(t *testing.T) {
	pending := func(w *Writer) bool {
		w.mtx.Lock()
		defer w.mtx.Unlock()
		return w.needResync
	}
	newSrc := func() *segDoneSource { return newSegDoneSource(&wtSource{flags: wtFlags("a"), flagsCn: 1}) }

	t.Run("before Start", func(t *testing.T) {
		e := newWtEnv(t, wtOptions())
		e.w.RequestResync()
		assert.False(t, pending(e.w))
		assert.Equal(t, 0, e.client.count())
	})
	t.Run("without a source", func(t *testing.T) {
		e := newWtEnv(t, wtOptions())
		if err := e.w.Start(nil); err != nil {
			t.Fatal(err)
		}
		e.w.RequestResync()
		e.stop()
		assert.False(t, pending(e.w))
		assert.Equal(t, 0, e.client.count())
	})
	t.Run("after Stop", func(t *testing.T) {
		e := newWtEnv(t, wtOptions())
		src := newSrc()
		if err := e.w.Start(src); err != nil {
			t.Fatal(err)
		}
		src.wait(t)
		e.stop()
		e.w.RequestResync()
		e.w.RequestResync()
		assert.False(t, pending(e.w))
		assert.Equal(t, int32(1), src.passes.Load())
	})
	t.Run("environment mismatch", func(t *testing.T) {
		e := newWtEnv(t, wtOptions())
		e.client.meta = map[string]string{"fingerprint": "another-configuration"}
		if err := e.w.Start(newSrc()); err != nil {
			t.Fatal(err)
		}
		wtWaitUntil(t, "the mismatch", func() bool { return e.w.Status().EnvironmentMismatch })
		e.w.RequestResync()
		e.stop()
		assert.False(t, pending(e.w))
		assert.Equal(t, 0, e.client.count())
	})
}

func TestPutFlagsRemovalListOverridesActiveStatus(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.w.PutFlags(nil, []dtos.SplitDTO{wtFlag("f1", 5, statusActive)}, 5)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the flag write", func() bool { return e.client.count() == 1 })
	e.stop()
	ents := wtEntities(e.client.evals()[0].args)
	require.Len(t, ents, 1)
	assert.Equal(t, "f1", ents[0].name)
	assert.Equal(t, "1", ents[0].removed, "an entity from the removal list is written removed even when ACTIVE")
}

// a rule-based segment from the removal list is written removed even when ACTIVE, and one from the add list keeps the status rule.
func TestPutRuleBasedSegmentsRemovalListOverridesActiveStatus(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.w.PutRuleBasedSegments([]dtos.RuleBasedSegmentDTO{{Name: "added", ChangeNumber: 5, Status: statusActive}},
		[]dtos.RuleBasedSegmentDTO{{Name: "removed", ChangeNumber: 5, Status: statusActive}}, 5)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the rule-based segment write", func() bool { return e.client.count() == 1 })
	e.stop()
	ents := wtEntities(e.client.evals()[0].args)
	require.Len(t, ents, 2)
	byName := map[string]string{}
	for _, en := range ents {
		byName[en.name] = en.removed
	}
	assert.Equal(t, "1", byName["removed"], "an entity from the removal list is written removed even when ACTIVE")
	assert.Equal(t, "0", byName["added"], "an ACTIVE entity from the add list is written active")
}

// 50 goroutines call the Put* methods while the worker drains; run under -race, every call returns and Stop returns.
func TestConcurrentPutsReturnUnderRace(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for g := 0; g < 50; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				name := fmt.Sprintf("f%d", g)
				e.w.PutFlags(wtFlags(name), nil, int64(i+1))
				e.w.PutRuleBasedSegments([]dtos.RuleBasedSegmentDTO{{Name: name, ChangeNumber: int64(i + 1), Status: statusActive}}, nil, int64(i+1))
			}
		}(g)
	}
	putsDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(putsDone)
	}()
	wtWithinDeadline(t, "the concurrent Put calls to return", putsDone, 10*time.Second)
	e.stop()
	assert.Equal(t, int64(0), e.w.Status().RejectedChanges, "no change is rejected")
}

// error classification. The classify tests call it directly; the others run through the writer.

func TestClassifyRedisErrors(t *testing.T) {
	cases := []struct {
		name string
		err  string
		want errClass
	}{
		{"plain BUSY", "BUSY Redis is busy running a script. You can only call SCRIPT KILL or SHUTDOWN NOSAVE.", errTransient},
		{"plain OOM", "OOM command not allowed when used memory > 'maxmemory'.", errTransient},
		{"plain READONLY", "READONLY You can't write against a read only replica.", errConfig},
		{"lua wrapped OOM wins over lua error", "ERR user_script:1: OOM command not allowed when used memory > maxmemory script: 697390339656a7da341b346b26c5ce0552223122, on @user_script:1.", errTransient},
		{"lua wrapped READONLY wins over lua error", "ERR user_script:1: READONLY You can't write against a read only replica. script: 0753be4445ca355585f921a9dcf10d124588b3b9, on @user_script:1.", errConfig},
		{"lua wrapped BUSY", "ERR Error running script (call to f_1a2b): @user_script:1: BUSY Redis is busy running a script.", errTransient},
		{"lua wrapped WRONGTYPE is permanent", "ERR user_script:1: WRONGTYPE Operation against a key holding the wrong kind of value script: 691ad66b169ddb9e0d5fb480aeb7c7887a2c4b59, on @user_script:1.", errPermanent},
		{"NOAUTH is transient", "NOAUTH Authentication required.", errTransient},
		{"unlisted text is unknown", "something Redis has never said", errUnknown},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, classify(errors.New(c.err)), c.err)
		})
	}
}

func TestWrongTypeMetaFailsRound(t *testing.T) {
	opts := wtOptions()
	e := newWtEnv(t, opts)
	meta := e.w.keys.Meta()
	e.client.fail = func(n int, c wtCall) error {
		if n <= opts.MaxAttempts && slices.Contains(c.keys, meta) {
			return errors.New("ERR user_script:1: PROXY_META_WRONGTYPE script: 0, on @user_script:1.")
		}
		return nil
	}
	err := e.w.eval("meta test", "meta-script", []string{meta}, nil)
	require.ErrorIs(t, err, errDropped, "the transient meta error is dropped after the attempt cap, not retried forever")
	assert.Equal(t, opts.MaxAttempts, e.client.count())
	assert.Len(t, e.log.errors, 1, "the drop is logged once at Error level")
	assert.Equal(t, int64(0), e.w.Status().RejectedChanges, "a meta hash WRONGTYPE must not skip anything")
}

func TestSegmentIntactWrongTypeRewrites(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.checkFail = func() error {
		return errors.New("WRONGTYPE Operation against a key holding the wrong kind of value")
	}
	intact, err := e.w.segmentIntact(SegmentState{Name: "seg", Active: map[string]int64{"a": 1}})
	require.NoError(t, err)
	assert.False(t, intact, "a WRONGTYPE segment is rewritten, not treated as intact")
}

func TestSegmentIntactTransientErrorPropagates(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.checkFail = func() error { return errors.New("LOADING Redis is loading the dataset in memory") }
	waits := 0
	e.w.wait = func(time.Duration) bool {
		waits++
		return waits < 5
	}
	intact, err := e.w.segmentIntact(SegmentState{Name: "seg", Active: map[string]int64{"a": 1}})
	require.Error(t, err, "a transient error must propagate, not be read as a missing segment")
	assert.False(t, errors.Is(err, errChunkRejected), "errChunkRejected would trigger a rewrite")
	assert.False(t, intact)
	assert.GreaterOrEqual(t, len(e.client.checks), 2, "transient errors are retried before giving up")
}

func TestUnknownErrorPersistentDropsAfterMaxAttempts(t *testing.T) {
	opts := wtOptions()
	e := newWtEnv(t, opts)
	data := e.w.keys.FlagData()
	e.client.fail = func(int, wtCall) error { return errors.New("ERR something Redis has no marker for") }
	err := e.w.eval("flag write", "flag-script", []string{data}, nil)
	assert.ErrorIs(t, err, errDropped, "an unknown error that persists is dropped, not rejected")
	assert.NotErrorIs(t, err, errChunkRejected, "no per-entity isolation for an unknown error")
	assert.Equal(t, opts.MaxAttempts, e.client.count(), "never retried beyond MaxAttempts, no per-entity retries")
	st := e.w.Status()
	assert.False(t, st.Healthy, "the drop leaves the writer unhealthy")
	e.client.fail = nil
	require.NoError(t, e.w.eval("flag write", "flag-script", []string{data}, nil), "the worker is not stalled by the drop")
}

// the dropped error keeps errDropped and the last Redis error, so callers can see the original class
func TestRetryDroppedErrorKeepsLastClassAndCause(t *testing.T) {
	opts := wtOptions()
	e := newWtEnv(t, opts)
	last := errors.New("redis: connection pool timeout")
	calls := 0
	err := e.w.retry("flag write", func() error {
		calls++
		return last
	})
	assert.ErrorIs(t, err, errDropped, "the transient error runs out of tries")
	assert.ErrorIs(t, err, last, "the original Redis error is still visible")
	assert.ErrorContains(t, err, "last error class transient", "the class of the last error is in the error text")
	assert.Equal(t, opts.MaxAttempts, calls, "retried MaxAttempts times")
}

func TestRetryCapDropsChange(t *testing.T) {
	opts := wtOptions()
	e := newWtEnv(t, opts)
	e.client.fail = func(_ int, c wtCall) error {
		if wtHasArg(c.args, "drop") {
			return errors.New("redis: connection pool timeout")
		}
		return nil
	}
	err := e.w.eval("flag write", "flag-script", []string{e.w.keys.FlagData()}, []interface{}{"drop"})
	assert.ErrorIs(t, err, errDropped, "a transient error is dropped after its bounded attempts")
	assert.Equal(t, opts.MaxAttempts, e.client.count(), "never retried beyond MaxAttempts")
	assert.Equal(t, 1, e.log.errorCount(), "one Error line for the drop")
	st := e.w.Status()
	assert.False(t, st.Healthy)
	assert.NotEmpty(t, st.LastError)

	e.w.PutFlags(wtFlags("drop"), nil, 7)
	e.w.PutSegment("s1", []string{"k"}, nil, 8)
	require.NoError(t, e.w.Start(nil))
	wtWaitUntil(t, "the segment write after the dropped flag change", func() bool {
		return e.w.Status().PendingChanges == 0 && e.client.count() == 2*opts.MaxAttempts+1
	})
	e.stop()

	segments := 0
	for _, c := range e.client.evals() {
		if c.script == SegmentScript {
			segments++
		}
	}
	assert.Equal(t, 1, segments, "the next queued change is still written")
	assert.Equal(t, 2, e.log.errorCount(), "one Error line per dropped change")
}

func TestHealthRecoversAfterSuccess(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	failing := true
	e.client.fail = func(int, wtCall) error {
		if failing {
			return errors.New("redis: connection pool timeout")
		}
		return nil
	}
	data := e.w.keys.FlagData()
	require.ErrorIs(t, e.w.eval("flag write", "flag-script", []string{data}, nil), errDropped)
	require.False(t, e.w.Status().Healthy)

	failing = false
	require.NoError(t, e.w.eval("flag write", "flag-script", []string{data}, nil))
	st := e.w.Status()
	assert.False(t, st.Healthy, "a success after a drop does not clear the degraded state")
	assert.Contains(t, st.LastError, "connection pool timeout")
	e.w.mtx.Lock()
	e.w.degraded, e.w.degradedReason = false, ""
	e.w.mtx.Unlock()
	assert.True(t, e.w.Status().Healthy, "once a resync clears the degraded state the success shows again")
	assert.Empty(t, e.w.Status().LastError)
}

func TestPermanentRejectionMarksUnhealthy(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.fail = func(int, wtCall) error { return errors.New("PROXY_BAD_ARGS") }
	err := e.w.eval("flag write", "flag-script", []string{e.w.keys.FlagData()}, nil)
	assert.ErrorIs(t, err, errChunkRejected)
	assert.Equal(t, 1, e.client.count(), "a permanent rejection is not retried")
	st := e.w.Status()
	assert.False(t, st.Healthy)
	assert.NotEmpty(t, st.LastError)
	assert.Equal(t, int64(0), st.FailedRounds, "a refusal is not a failed round")
}

func TestTransientErrorDoesNotIsolateEntities(t *testing.T) {
	opts := wtOptions()
	opts.ChunkSize = 10
	e := newWtEnv(t, opts)
	e.client.fail = func(int, wtCall) error { return errors.New("redis: connection pool timeout") }
	e.w.PutFlags(wtFlags("a", "b", "c"), nil, 7)
	require.NoError(t, e.w.Start(nil))
	wtWaitUntil(t, "the dropped chunk", func() bool {
		return e.w.Status().PendingChanges == 0 && e.client.count() == opts.MaxAttempts
	})
	e.stop()

	for _, c := range e.client.evals() {
		assert.Len(t, wtEntities(c.args), 3, "a transient error never splits the chunk into single entities")
	}
	assert.Equal(t, int64(0), e.w.Status().RejectedChanges, "no entity is refused")
	g := e.w.groups[e.w.keys.FlagCursorField()]
	require.NotNil(t, g, "the flag group is frozen")
	assert.True(t, g.whole, "the dropped change freezes its group until a resync releases it")
}

func TestDropTriggersBoundedResync(t *testing.T) {
	opts := wtOptions()
	// one try per change so retry() records no waits and the recorded waits are only the resync backoff
	opts.MaxAttempts = 1
	e := newWtEnv(t, opts)
	var down atomic.Bool
	var resyncs atomic.Int64
	e.client.fail = func(int, wtCall) error {
		if down.Load() {
			return errors.New("redis: connection pool timeout")
		}
		return nil
	}
	var mu sync.Mutex
	var waits []time.Duration
	fakeWait := e.w.wait
	e.w.wait = func(d time.Duration) bool {
		mu.Lock()
		waits = append(waits, d)
		mu.Unlock()
		return fakeWait(d)
	}
	cursorWritten := func(cn int64) bool {
		for _, c := range e.client.evals() {
			if c.script == FlagScript && wtFlagCursor(c.args) == cn {
				return true
			}
		}
		return false
	}

	require.NoError(t, e.w.Start(&wtSource{flags: wtFlags("a"), flagsCn: 7, onFlags: func() { resyncs.Add(1) }}))
	wtWaitUntil(t, "the startup resync", func() bool { return cursorWritten(7) && e.w.Status().PendingChanges == 0 })

	down.Store(true)
	e.w.PutFlags(wtFlags("x"), nil, 8)
	wtWaitUntil(t, "resyncs requested while Redis is down", func() bool { return resyncs.Load() >= 3 })

	down.Store(false)
	e.w.PutFlags(wtFlags("y"), nil, 9)
	wtWaitUntil(t, "the cursor catches up after recovery", func() bool {
		// Healthy returns only after a clean resync. The drops hit the resync cap while Redis was down, so the live write
		// of y is what restarts the resync; the static source holds cursor 7, so the cursor 9 of y is not asserted
		return e.w.Status().PendingChanges == 0 && e.w.Status().Healthy
	})
	e.stop()

	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, waits, "retries and resync requests wait with a backoff")
	for _, d := range waits {
		assert.LessOrEqual(t, d, opts.BackoffMaxWait, "every wait is capped by BackoffMaxWait")
	}
	require.GreaterOrEqual(t, len(waits), 3, "the resync backoff waits at least three times")
	assert.Equal(t, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}, waits[:3], "the resync backoff doubles from 1s")
}

func TestClassifyBusyTransientNoauthBounded(t *testing.T) {
	t.Run("BUSY wrapped in a Lua error is retried, not skipped", func(t *testing.T) {
		opts := wtOptions()
		e := newWtEnv(t, opts)
		busy := "ERR Error running script (call to f_1a2b): @user_script:1: BUSY Redis is busy running a script."
		e.client.fail = func(n int, _ wtCall) error {
			if n <= 2 {
				return errors.New(busy)
			}
			return nil
		}
		require.NoError(t, e.w.eval("flag write", "flag-script", []string{e.w.keys.FlagData()}, nil))
		assert.Equal(t, 3, e.client.count())
		assert.Empty(t, e.log.errors, "no round failed, so nothing is logged")
	})
	t.Run("NOAUTH is transient, never isolated per entity", func(t *testing.T) {
		assert.Equal(t, errTransient, classify(errors.New("NOAUTH Authentication required")))
	})
}

func TestClassifyPoolTimeoutIsTransient(t *testing.T) {
	// text of go-redis v9 internal/pool ErrPoolTimeout
	assert.Equal(t, errTransient, classify(errors.New("redis: connection pool timeout")))
}

func TestClassifyConnectionErrorsTransient(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"EOF", io.EOF},
		{"unexpected EOF", io.ErrUnexpectedEOF},
		{"wrapped EOF", fmt.Errorf("read: %w", io.EOF)},
		{"client closed", errors.New("redis: client is closed")},
		{"broken pipe", fmt.Errorf("write tcp 127.0.0.1:1->127.0.0.1:6379: %w", syscall.EPIPE)},
		{"EPIPE in net.OpError", &net.OpError{Op: "write", Net: "tcp", Err: syscall.EPIPE}},
		{"NOAUTH during failover", errors.New("NOAUTH Authentication required")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, errTransient, classify(c.err))
		})
	}
}

func TestClassifyClusterErrorsAndEchoedMarkers(t *testing.T) {
	cases := []struct {
		err  error
		want errClass
	}{
		{errors.New("MOVED 3999 127.0.0.1:6381"), errTransient},
		{errors.New("ASK 3999 127.0.0.1:6381"), errTransient},
		{errors.New("NOREPLICAS Not enough good replicas to write."), errTransient},
		{errors.New("EXECABORT Transaction discarded because of previous errors."), errTransient},
		{errors.New("ERR max number of clients reached"), errTransient},
		{errors.New("redis: connection pool timeout"), errTransient},
		{errors.New("ERR max number of clients reached, try later"), errUnknown},
		{&net.OpError{Op: "dial", Err: errors.New("connection refused")}, errTransient},
		{errors.New("PROXY_BAD_ARGS"), errPermanent},
		{errors.New("PROXY_BAD_ARGS flag OOM"), errPermanent},
		{errors.New("PROXY_BAD_ARGS rule LOADING"), errPermanent},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, classify(c.err), c.err.Error())
	}
}

func TestClassifyTablePinnedToRealErrorStrings(t *testing.T) {
	// Captured from the local Redis at localhost:6379 with EVAL (script errors) and a long script stopped with SCRIPT KILL (BUSY).
	// Rows marked [quoted] come from the Redis and go-redis sources: the local single node cannot produce them.
	cases := []struct {
		name string
		err  string
		want errClass
	}{
		{"direct WRONGTYPE", "WRONGTYPE Operation against a key holding the wrong kind of value", errPermanent},
		{"lua WRONGTYPE", "ERR user_script:1: WRONGTYPE Operation against a key holding the wrong kind of value script: 691ad66b169ddb9e0d5fb480aeb7c7887a2c4b59, on @user_script:1.", errPermanent},
		{"proxy bad args", "ERR PROXY_BAD_ARGS", errPermanent},
		{"proxy meta wrongtype", "ERR user_script:1: PROXY_META_WRONGTYPE script: 0, on @user_script:1.", errTransient},
		{"proxy data wrongtype", "ERR user_script:1: PROXY_DATA_WRONGTYPE script: 0, on @user_script:1.", errPermanent},
		{"proxy data wrongtype reply", "PROXY_DATA_WRONGTYPE", errPermanent},
		{"lua runtime error", "ERR user_script:1: boom script: 82903a0434f1503e152f89c03c9acd881a0e8150, on @user_script:1.", errPermanent},
		{"lua integer error", "ERR value is not an integer or out of range script: da8455f0535fd532821b3713a4eccd80fc4b8457, on @user_script:1.", errPermanent},
		{"lua unknown command", "ERR Unknown Redis command called from script script: ee4002f488cb0514b4fbe5979e61c3bf43204edb, on @user_script:1.", errPermanent},
		{"direct OOM", "OOM command not allowed", errTransient},
		{"lua OOM", "ERR user_script:1: OOM command not allowed when used memory > maxmemory script: 697390339656a7da341b346b26c5ce0552223122, on @user_script:1.", errTransient},
		{"lua READONLY", "ERR user_script:1: READONLY You can't write against a read only replica. script: 0753be4445ca355585f921a9dcf10d124588b3b9, on @user_script:1.", errConfig},
		{"BUSY", "BUSY Redis is busy running a script. You can only call SCRIPT KILL or SHUTDOWN NOSAVE.", errTransient},
		{"[quoted] LOADING", "LOADING Redis is loading the dataset in memory", errTransient},
		{"[quoted] CLUSTERDOWN", "CLUSTERDOWN The cluster is down", errTransient},
		{"[quoted] MOVED", "MOVED 3999 127.0.0.1:6381", errTransient},
		{"[quoted] NOREPLICAS", "NOREPLICAS Not enough good replicas to write.", errTransient},
		{"[quoted] CROSSSLOT", "CROSSSLOT Keys in request don't hash to the same slot", errPermanent},
		{"[quoted] NOAUTH", "NOAUTH Authentication required.", errTransient},
		{"[quoted] MISCONF", "MISCONF Redis is configured to save RDB snapshots, but it's currently unable to persist to disk.", errTransient},
		{"[quoted] WRONGPASS", "WRONGPASS invalid username-password pair or user is disabled.", errUnknown},
		{"[quoted] unlisted", "ERR something Redis has never said", errUnknown},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, classify(errors.New(c.err)), c.err)
		})
	}
}

func TestNilSourceMirrorOnly(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.w.PutFlags(wtFlags("a"), nil, 1)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the queued change to be written", func() bool { return e.w.Status().PendingChanges == 0 })

	e.w.mtx.Lock()
	canResync := e.w.canResync
	needResync := e.w.needResync
	e.w.mtx.Unlock()
	assert.False(t, canResync, "a nil source is mirror-only")
	assert.False(t, needResync, "no startup resync is scheduled without a source")
	assert.Equal(t, int64(0), e.w.Status().Resyncs)
	e.stop()
}

func TestTypedNilSourceMirrorOnly(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	var typedNil *wtSource
	var src Source = typedNil
	if err := e.w.Start(src); err != nil {
		t.Fatal(err)
	}

	e.w.mtx.Lock()
	canResync := e.w.canResync
	needResync := e.w.needResync
	e.w.mtx.Unlock()
	assert.False(t, canResync, "a typed-nil source behaves as nil")
	assert.False(t, needResync, "no startup resync is scheduled for a typed-nil source")
	assert.Equal(t, int64(0), e.w.Status().Resyncs)
	e.stop()
}

func TestPutAfterStopDoesNotEnqueue(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	e.w.Stop()

	done := make(chan struct{})
	go func() {
		e.w.PutFlags(wtFlags("a"), nil, 1)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("PutFlags after Stop did not return")
	}
	assert.Zero(t, e.w.Status().PendingChanges, "a change put after Stop is not queued")
	assert.Equal(t, int64(1), e.w.Status().DroppedChanges, "a refused change is counted as dropped")
	assert.Equal(t, 1, strings.Count(e.log.errorText(), wtRefusedAfterStop), "the refusal is logged once, at Error")
	e.stop()
}

// wtRefusedAfterStop is the text of the one-time log for a change refused after Stop
const wtRefusedAfterStop = "change refused after Stop"

// TestPutDuringDrainIsRefused: once Stop is called, a Put is refused: it is not queued, it is counted as dropped and
// logged once. The drain still ends when the queue empties.
func TestPutDuringDrainIsRefused(t *testing.T) {
	opts := wtOptions()
	opts.StopTimeoutMs = 10000
	e := newWtEnv(t, opts)
	e.w.PutSegment("s1", []string{"m"}, nil, 1)
	entered := make(chan struct{})
	gate := make(chan struct{})
	var once sync.Once
	e.client.fail = func(int, wtCall) error {
		once.Do(func() {
			close(entered)
			wtHold(t, gate, "gate signal")
		})
		return nil
	}
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker did not start writing")
	}

	stopped := make(chan struct{})
	go func() {
		e.w.Stop()
		close(stopped)
	}()
	wtWaitUntil(t, "stop requested", e.w.stopped)
	e.w.PutSegment("late1", []string{"m"}, nil, 1)
	e.w.PutSegment("late2", []string{"m"}, nil, 1)
	close(gate)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return: the drain did not end when the queue emptied")
	}

	var names []string
	for _, c := range e.client.evals() {
		name, _, _, _ := wtSegArgs(c.args)
		names = append(names, name)
	}
	assert.Equal(t, []string{"s1"}, names, "only the change queued before Stop is written")
	assert.Equal(t, int64(2), e.w.Status().DroppedChanges, "both refused changes are counted as dropped")
	assert.Equal(t, 1, strings.Count(e.log.errorText(), wtRefusedAfterStop), "the refusals are logged once, at Error")
}

// TestStopDrainsQueueWithinTimeout: Stop keeps the worker draining until the drain deadline (StopTimeoutMs after
// Stop), then drops what is left, counts it and writes no cursor for it.
func TestStopDrainsQueueWithinTimeout(t *testing.T) {
	opts := wtOptions()
	opts.StopTimeoutMs = 1000
	e := newWtEnv(t, opts)
	for _, s := range []string{"s1", "s2", "s3", "s4", "s5"} {
		e.w.PutSegment(s, []string{"m"}, nil, 1)
	}
	entered := make(chan struct{})
	gate := make(chan struct{})
	var once sync.Once
	// the first Eval blocks until the test has called Stop; every Eval then takes 400ms of fake time
	e.client.fail = func(int, wtCall) error {
		once.Do(func() {
			close(entered)
			wtHold(t, gate, "gate signal")
		})
		e.clock.Add(400 * time.Millisecond)
		return nil
	}
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker did not start writing")
	}

	stopped := make(chan struct{})
	go func() {
		e.w.Stop()
		close(stopped)
	}()
	wtWaitUntil(t, "stop requested", e.w.stopped)
	close(gate)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return")
	}

	var names []string
	for _, c := range e.client.evals() {
		name, _, _, _ := wtSegArgs(c.args)
		names = append(names, name)
	}
	assert.Equal(t, []string{"s1", "s2", "s3"}, names, "changes are written while the drain deadline has not passed; s4 is cut off at the deadline and s5 is never sent")
	assert.Contains(t, e.log.errorText(), "2 queued changes dropped", "the cut-off change in flight and the queued s5 are counted")
}

// TestStopReportsLeftoverCount: a healthy Redis takes every queued change before Stop returns, so nothing is left,
// and the log does not promise that a startup resync recovers dropped changes.
func TestStopReportsLeftoverCount(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	for _, s := range []string{"s1", "s2", "s3"} {
		e.w.PutSegment(s, []string{"m"}, nil, 1)
	}
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	e.w.Stop()

	assert.Len(t, e.client.evals(), 3, "every queued change is written before the drain deadline")
	info := e.log.infoText()
	assert.Contains(t, info, "0 queued changes dropped", "zero leftovers are reported")
	assert.NotContains(t, strings.ToLower(info), "recover", "the log makes no promise of startup recovery")
	assert.NotContains(t, strings.ToLower(info), "resync", "the log makes no promise of startup recovery")
}

func TestStopServicesQueuedChangeWhenStopAndWorkReadyTogether(t *testing.T) {
	for i := 0; i < 200; i++ {
		if !t.Run(fmt.Sprintf("iteration-%03d", i), func(t *testing.T) {
			opts := wtOptions()
			opts.StopTimeoutMs = 1000
			e := newWtEnv(t, opts)
			entered := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			e.w.beforeSelect = func() {
				once.Do(func() {
					close(entered)
					wtHold(t, release, "enqueue and Stop at the empty-queue seam")
				})
			}
			e.client.fail = func(int, wtCall) error {
				e.clock.Add(100 * time.Millisecond)
				return nil
			}
			require.NoError(t, e.w.Start(nil))
			wtHold(t, entered, "the empty-queue seam")
			e.w.PutSegment("queued", []string{"member"}, nil, 1)

			started := e.clock.Now()
			stopped := make(chan struct{})
			go func() {
				e.w.Stop()
				close(stopped)
			}()
			wtWaitUntil(t, "Stop requested", e.w.stopped)
			close(release)
			wtHold(t, stopped, "writer Stop")

			calls := e.client.evals()
			require.Len(t, calls, 1, "a change accepted before Stop must be written even when the stop case wins")
			name, _, _, _ := wtSegArgs(calls[0].args)
			assert.Equal(t, "queued", name)
			status := e.w.Status()
			assert.Zero(t, status.PendingChanges)
			assert.Zero(t, status.DroppedChanges)
			assert.LessOrEqual(t, e.clock.Now().Sub(started), time.Second, "the drain stays within StopTimeoutMs")
			e.stop()
		}) {
			t.FailNow()
		}
	}
}

func TestStopOnEmptyQueueReturnsPromptly(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	require.NoError(t, e.w.Start(nil))
	stopped := make(chan struct{})
	go func() {
		e.w.Stop()
		close(stopped)
	}()
	wtHold(t, stopped, "Stop on an empty queue")

	select {
	case <-e.w.done:
	default:
		t.Fatal("Stop returned before the worker exited")
	}
	assert.Empty(t, e.client.evals())
	assert.Zero(t, e.w.Status().PendingChanges)
	assert.Zero(t, e.w.Status().DroppedChanges)
	e.stop()
}

// wtBlockedWait replaces w.wait with the real sleep and signals waiting when the first backoff between attempts (1s) starts
func wtBlockedWait(e *wtEnv, waiting chan<- struct{}) {
	e.w.wait = func(d time.Duration) bool {
		if d >= time.Second {
			select {
			case waiting <- struct{}{}:
			default:
			}
		}
		return e.w.sleep(d)
	}
}

// TestStopWakesBackoffForOneImmediateAttempt: Redis is down and the worker sleeps in a 60s backoff. Redis comes back
// one second later and Stop wakes the worker: one immediate attempt succeeds and the queued change is written.
func TestStopWakesBackoffForOneImmediateAttempt(t *testing.T) {
	opts := wtOptions()
	opts.MaxAttempts = 2
	opts.BackoffMaxWait = time.Minute
	opts.StopTimeoutMs = 5000
	e := newWtEnv(t, opts)
	waiting := make(chan struct{}, 1)
	wtBlockedWait(e, waiting)
	var down atomic.Bool
	down.Store(true)
	e.client.fail = func(int, wtCall) error {
		if down.Load() {
			return &net.OpError{Op: "dial", Err: errors.New("down")}
		}
		return nil
	}
	e.w.PutSegment("s1", []string{"m"}, nil, 1)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker did not enter the backoff between attempts")
	}

	down.Store(false)
	e.clock.Add(time.Second)
	stopped := make(chan struct{})
	go func() {
		e.w.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return")
	}

	assert.Len(t, e.client.evals(), 2, "one failed attempt before the backoff and one immediate attempt after Stop")
	assert.Zero(t, e.w.Status().PendingChanges, "the queued change is written after the wake")
	assert.Contains(t, e.log.infoText(), "0 queued changes dropped", "nothing is left at the deadline")
}

// TestStopDrainDeadlineCapsBackoffWait: Redis is down at Stop and BackoffMaxWait (60s) is far past the drain bound
// (1s). The waits are capped at the drain deadline, the worker exits there, and the changes it still holds are
// dropped and counted.
func TestStopDrainDeadlineCapsBackoffWait(t *testing.T) {
	opts := wtOptions()
	opts.MaxAttempts = 3
	opts.BackoffMaxWait = time.Minute
	opts.StopTimeoutMs = 1000
	e := newWtEnv(t, opts)
	waiting := make(chan struct{}, 1)
	wtBlockedWait(e, waiting)
	e.client.fail = func(int, wtCall) error {
		e.clock.Add(400 * time.Millisecond)
		return &net.OpError{Op: "dial", Err: errors.New("down")}
	}
	e.w.PutSegment("s1", []string{"m"}, nil, 1)
	e.w.PutSegment("s2", []string{"m"}, nil, 1)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker did not enter the backoff between attempts")
	}

	start := time.Now()
	stopped := make(chan struct{})
	go func() {
		e.w.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop did not return within 3s: the 60s backoff was not capped at the 1s drain deadline")
	}
	assert.GreaterOrEqual(t, time.Since(start), 500*time.Millisecond, "the waits left before the deadline are paced in real time, not spun through")
	assert.Contains(t, e.log.errorText(), "1 queued changes dropped", "the change cut off at the deadline is counted by Stop")
	assert.Equal(t, int64(2), e.w.Status().DroppedChanges, "the first change ran out of tries before the deadline and was dropped, the second was cut off")
	assert.Contains(t, e.log.errorText(), "dropped after 3 attempts", "a change that runs out of tries before the deadline is dropped and logged like any other")
}

// TestStopNotBlockedByHungEvalWriterSide: an Eval that never returns keeps the worker inside the
// call. Stop does not return, the drain deadline passing does not end the worker (the toolkit Eval takes no context,
// so the worker cannot check the deadline mid-call), and once the Eval is released the worker exits and Stop returns.
// The outer wait (stopWaitBound) is tested in package proxy.
func TestStopNotBlockedByHungEvalWriterSide(t *testing.T) {
	opts := wtOptions()
	opts.StopTimeoutMs = 1000
	e := newWtEnv(t, opts)
	e.w.PutSegment("s1", []string{"m"}, nil, 1)
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	e.client.fail = func(int, wtCall) error {
		once.Do(func() {
			close(entered)
			wtHold(t, release, "release signal")
		})
		return nil
	}
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	wtWithinDeadline(t, "the worker enters the Eval", entered, 5*time.Second)

	stopped := make(chan struct{})
	go func() {
		e.w.Stop()
		close(stopped)
	}()
	wtWaitUntil(t, "stop requested", e.w.stopped)
	// the drain deadline (StopTimeoutMs after Stop) passes while the Eval is still blocked
	e.clock.Add(time.Duration(opts.StopTimeoutMs)*time.Millisecond + time.Second)
	select {
	case <-stopped:
		t.Fatal("Stop returned while the Eval was still blocked")
	case <-e.w.done:
		t.Fatal("the worker exited while the Eval was still blocked")
	case <-time.After(200 * time.Millisecond):
	}

	close(release)
	wtWithinDeadline(t, "the worker exits after the Eval is released", e.w.done, 5*time.Second)
	wtWithinDeadline(t, "Stop returns after the worker exits", stopped, 5*time.Second)
	assert.Len(t, e.client.evals(), 1, "no Eval is sent once the drain deadline has passed")
}

// wtRejectFlag makes the script refuse the flag entity name with change number cn, as PROXY_BAD_ARGS does
func wtRejectFlag(name string, cn int64) func(int, wtCall) error {
	return func(_ int, c wtCall) error {
		if c.script != FlagScript {
			return nil
		}
		for _, en := range wtEntities(c.args) {
			if en.name == name && en.cn == cn {
				return errors.New("PROXY_BAD_ARGS refused entity " + name)
			}
		}
		return nil
	}
}

func TestSkippedEntityFreezesGroupCursor(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.fail = wtRejectFlag("bad", 5)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	e.w.PutFlags([]dtos.SplitDTO{wtFlag("ok0", 3, "ACTIVE")}, nil, 3)
	wtWaitUntil(t, "the first flag write", func() bool { return e.client.count() == 1 && e.w.Status().PendingChanges == 0 })
	e.w.PutFlags([]dtos.SplitDTO{wtFlag("bad", 5, "ACTIVE")}, nil, 5)
	wtWaitUntil(t, "the refused flag write", func() bool { return e.client.count() == 2 && e.w.Status().PendingChanges == 0 })
	e.w.PutFlags([]dtos.SplitDTO{wtFlag("ok1", 7, "ACTIVE")}, nil, 7)
	wtWaitUntil(t, "the write after the skip", func() bool { return e.client.count() == 3 && e.w.Status().PendingChanges == 0 })
	e.stop()

	calls := e.client.evals()
	require.Len(t, calls, 3)
	assert.Equal(t, int64(3), wtFlagCursor(calls[0].args))
	assert.Equal(t, int64(3), wtFlagCursor(calls[2].args), "the frozen group sends its last written cursor, not 7")
}

func TestFrozenCursorAdvancesAfterCleanWrite(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.fail = wtRejectFlag("bad", 5)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	e.w.PutFlags([]dtos.SplitDTO{wtFlag("ok0", 3, "ACTIVE")}, nil, 3)
	wtWaitUntil(t, "the first flag write", func() bool { return e.client.count() == 1 && e.w.Status().PendingChanges == 0 })
	e.w.PutFlags([]dtos.SplitDTO{wtFlag("bad", 5, "ACTIVE")}, nil, 5)
	wtWaitUntil(t, "the refused flag write", func() bool { return e.client.count() == 2 && e.w.Status().PendingChanges == 0 })
	e.w.PutFlags([]dtos.SplitDTO{wtFlag("bad", 6, "ACTIVE")}, nil, 6)
	wtWaitUntil(t, "the clean rewrite of the skipped flag", func() bool { return e.client.count() == 3 && e.w.Status().PendingChanges == 0 })
	e.w.PutFlags([]dtos.SplitDTO{wtFlag("ok1", 7, "ACTIVE")}, nil, 7)
	wtWaitUntil(t, "the write after the release", func() bool { return e.client.count() == 4 && e.w.Status().PendingChanges == 0 })
	e.stop()

	calls := e.client.evals()
	require.Len(t, calls, 4)
	assert.Equal(t, int64(6), wtFlagCursor(calls[2].args), "the clean write of the skipped entity advances the frozen cursor")
	assert.Equal(t, int64(7), wtFlagCursor(calls[3].args), "a released group sends the change number again")
}

func TestSkippedFlagDoesNotFreezeSegments(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.fail = wtRejectFlag("bad", 5)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	e.w.PutSegment("s1", []string{"a"}, nil, 4)
	wtWaitUntil(t, "the first segment write", func() bool { return e.client.count() == 1 && e.w.Status().PendingChanges == 0 })
	e.w.PutFlags([]dtos.SplitDTO{wtFlag("bad", 5, "ACTIVE")}, nil, 5)
	wtWaitUntil(t, "the refused flag write", func() bool { return e.client.count() == 2 && e.w.Status().PendingChanges == 0 })
	e.w.PutSegment("s1", []string{"b"}, nil, 9)
	wtWaitUntil(t, "the segment write after the skip", func() bool { return e.client.count() == 3 && e.w.Status().PendingChanges == 0 })
	e.stop()

	calls := e.client.evals()
	require.Len(t, calls, 3)
	_, cur, _, _ := wtSegArgs(calls[2].args)
	assert.Equal(t, int64(9), cur, "a skipped flag does not freeze the segment cursor")
}

func wtRejectAny(rules ...func(int, wtCall) error) func(int, wtCall) error {
	return func(n int, c wtCall) error {
		for _, r := range rules {
			if err := r(n, c); err != nil {
				return err
			}
		}
		return nil
	}
}

func TestRequestResyncReleasesFrozenCursors(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.fail = wtRejectFlag("bad", 5)
	src := &wtSource{}
	if err := e.w.Start(src); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the startup resync", func() bool { return e.client.count() == 2 && e.w.Status().PendingChanges == 0 })
	e.w.PutFlags([]dtos.SplitDTO{wtFlag("ok0", 3, "ACTIVE")}, nil, 3)
	wtWaitUntil(t, "the first flag write", func() bool { return e.client.count() == 3 && e.w.Status().PendingChanges == 0 })
	e.w.PutFlags([]dtos.SplitDTO{wtFlag("bad", 5, "ACTIVE")}, nil, 5)
	wtWaitUntil(t, "the refused flag write and its resync", func() bool { return e.client.count() == 6 && e.w.Status().PendingChanges == 0 })
	e.w.PutFlags([]dtos.SplitDTO{wtFlag("ok1", 7, "ACTIVE")}, nil, 7)
	wtWaitUntil(t, "the write after the skip", func() bool { return e.client.count() == 7 && e.w.Status().PendingChanges == 0 })

	src.flags = []dtos.SplitDTO{wtFlag("ok0", 3, "ACTIVE"), wtFlag("ok1", 7, "ACTIVE")}
	src.flagsCn = 9
	e.w.RequestResync()
	wtWaitUntil(t, "the resync that drops the skipped entity", func() bool { return e.client.count() == 9 && e.w.Status().PendingChanges == 0 })
	calls := e.client.evals()
	assert.Equal(t, int64(9), wtFlagCursor(calls[7].args), "a clean resync rewrites the group and releases the frozen cursor")

	src.flags = []dtos.SplitDTO{wtFlag("ok0", 3, "ACTIVE"), wtFlag("bad", 5, "ACTIVE"), wtFlag("ok1", 7, "ACTIVE")}
	src.flagsCn = 11
	e.w.RequestResync()
	wtWaitUntil(t, "the resync that re-skips the entity", func() bool { return e.client.count() == 14 && e.w.Status().PendingChanges == 0 })
	calls = e.client.evals()
	assert.Equal(t, int64(9), wtFlagCursor(calls[12].args), "a re-skipped entity keeps the group frozen at the last written cursor")
}

// wtRejectSegKey refuses a segment write that carries the given key, as the script does for inconsistent arguments.
func wtRejectSegKey(key string) func(int, wtCall) error {
	return func(_ int, c wtCall) error {
		if c.script != SegmentScript {
			return nil
		}
		_, _, adds, rems := wtSegArgs(c.args)
		for _, k := range append(adds, rems...) {
			if k.key == key {
				return errors.New("PROXY_BAD_ARGS refused key")
			}
		}
		return nil
	}
}

// TestRejectedSegmentKeyIsNotLogged: a segment key the script refuses is skipped, and the key never appears in a log line.
func TestRejectedSegmentKeyIsNotLogged(t *testing.T) {
	const secretKey = "secret-key-7f3a"
	e := newWtEnv(t, wtOptions())
	e.client.fail = wtRejectSegKey(secretKey)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	e.w.PutSegment("seg", []string{"ok-key", secretKey}, nil, 5)
	wtWaitUntil(t, "the segment write", func() bool { return e.client.count() >= 1 && e.w.Status().PendingChanges == 0 })
	e.stop()

	e.log.mu.Lock()
	msgs := append([]string(nil), e.log.errors...)
	e.log.mu.Unlock()
	require.NotEmpty(t, msgs, "the skipped key is reported")
	for _, m := range msgs {
		assert.NotContains(t, m, secretKey, "a segment key is not logged")
	}
	assert.Equal(t, int64(1), e.w.Status().RejectedChanges, "the refused key is counted as skipped")
}

func TestFreezeReleaseRules(t *testing.T) {
	t.Run("two skipped entities release only when both are clean", func(t *testing.T) {
		e := newWtEnv(t, wtOptions())
		e.client.fail = wtRejectAny(wtRejectFlag("bad1", 5), wtRejectFlag("bad2", 6))
		if err := e.w.Start(nil); err != nil {
			t.Fatal(err)
		}
		e.w.PutFlags([]dtos.SplitDTO{wtFlag("ok0", 3, "ACTIVE")}, nil, 3)
		wtWaitUntil(t, "the first flag write", func() bool { return e.client.count() == 1 && e.w.Status().PendingChanges == 0 })
		e.w.PutFlags([]dtos.SplitDTO{wtFlag("bad1", 5, "ACTIVE")}, nil, 5)
		wtWaitUntil(t, "the first refused flag write", func() bool { return e.client.count() == 2 && e.w.Status().PendingChanges == 0 })
		e.w.PutFlags([]dtos.SplitDTO{wtFlag("bad2", 6, "ACTIVE")}, nil, 6)
		wtWaitUntil(t, "the second refused flag write", func() bool { return e.client.count() == 3 && e.w.Status().PendingChanges == 0 })
		e.w.PutFlags([]dtos.SplitDTO{wtFlag("bad1", 8, "ACTIVE")}, nil, 8)
		wtWaitUntil(t, "the clean write of the first entity", func() bool { return e.client.count() == 4 && e.w.Status().PendingChanges == 0 })
		e.w.PutFlags([]dtos.SplitDTO{wtFlag("ok1", 9, "ACTIVE")}, nil, 9)
		wtWaitUntil(t, "the write while the second entity is still skipped", func() bool { return e.client.count() == 5 && e.w.Status().PendingChanges == 0 })
		e.w.PutFlags([]dtos.SplitDTO{wtFlag("bad2", 10, "ACTIVE")}, nil, 10)
		wtWaitUntil(t, "the clean write of the second entity", func() bool { return e.client.count() == 6 && e.w.Status().PendingChanges == 0 })
		e.w.PutFlags([]dtos.SplitDTO{wtFlag("ok2", 11, "ACTIVE")}, nil, 11)
		wtWaitUntil(t, "the write after both releases", func() bool { return e.client.count() == 7 && e.w.Status().PendingChanges == 0 })
		e.stop()

		calls := e.client.evals()
		require.Len(t, calls, 7)
		assert.Equal(t, int64(3), wtFlagCursor(calls[3].args), "the group stays frozen while bad2 is still skipped")
		assert.Equal(t, int64(3), wtFlagCursor(calls[4].args), "the group stays frozen while bad2 is still skipped")
		assert.Equal(t, int64(10), wtFlagCursor(calls[5].args), "the clean write of bad2 is the last skipped entity, so the cursor advances")
		assert.Equal(t, int64(11), wtFlagCursor(calls[6].args), "a released group sends the change number again")
	})

	t.Run("skipped-set cap falls back to a whole-group freeze", func(t *testing.T) {
		o := wtOptions()
		o.MaxPendingChanges = 2
		e := newWtEnv(t, o)
		e.client.fail = wtRejectAny(wtRejectFlag("bad1", 5), wtRejectFlag("bad2", 6), wtRejectFlag("bad3", 7))
		if err := e.w.Start(nil); err != nil {
			t.Fatal(err)
		}
		e.w.PutFlags([]dtos.SplitDTO{wtFlag("ok0", 3, "ACTIVE")}, nil, 3)
		wtWaitUntil(t, "the first flag write", func() bool { return e.client.count() == 1 && e.w.Status().PendingChanges == 0 })
		for i, name := range []string{"bad1", "bad2", "bad3"} {
			e.w.PutFlags([]dtos.SplitDTO{wtFlag(name, int64(5+i), "ACTIVE")}, nil, int64(5+i))
			wtWaitUntil(t, "the refused flag write "+name, func() bool { return e.client.count() == 2+i && e.w.Status().PendingChanges == 0 })
		}
		e.w.PutFlags([]dtos.SplitDTO{wtFlag("bad1", 8, "ACTIVE")}, nil, 8)
		wtWaitUntil(t, "the clean write of bad1", func() bool { return e.client.count() == 5 && e.w.Status().PendingChanges == 0 })
		e.w.PutFlags([]dtos.SplitDTO{wtFlag("bad2", 9, "ACTIVE")}, nil, 9)
		wtWaitUntil(t, "the clean write of bad2", func() bool { return e.client.count() == 6 && e.w.Status().PendingChanges == 0 })
		e.w.PutFlags([]dtos.SplitDTO{wtFlag("bad3", 10, "ACTIVE")}, nil, 10)
		wtWaitUntil(t, "the clean write of bad3", func() bool { return e.client.count() == 7 && e.w.Status().PendingChanges == 0 })
		e.w.PutFlags([]dtos.SplitDTO{wtFlag("ok2", 11, "ACTIVE")}, nil, 11)
		wtWaitUntil(t, "the write after the clean rewrites", func() bool { return e.client.count() == 8 && e.w.Status().PendingChanges == 0 })
		e.stop()

		calls := e.client.evals()
		require.Len(t, calls, 8)
		assert.Equal(t, int64(3), wtFlagCursor(calls[7].args), "after the cap the whole group stays frozen even when every named entity is clean")
	})

	t.Run("a marshal failure counts as a skip", func(t *testing.T) {
		e := newWtEnv(t, wtOptions())
		orig := e.w.marshal
		e.w.marshal = func(v interface{}) ([]byte, error) {
			if d, ok := v.(dtos.SplitDTO); ok && d.Name == "bad" {
				return nil, errors.New("cannot marshal")
			}
			return orig(v)
		}
		if err := e.w.Start(nil); err != nil {
			t.Fatal(err)
		}
		e.w.PutFlags([]dtos.SplitDTO{wtFlag("ok0", 3, "ACTIVE")}, nil, 3)
		wtWaitUntil(t, "the first flag write", func() bool { return e.client.count() == 1 && e.w.Status().PendingChanges == 0 })
		e.w.PutFlags([]dtos.SplitDTO{wtFlag("bad", 5, "ACTIVE"), wtFlag("ok1", 7, "ACTIVE")}, nil, 7)
		wtWaitUntil(t, "the write with the marshal failure", func() bool { return e.client.count() == 2 && e.w.Status().PendingChanges == 0 })
		e.w.PutFlags([]dtos.SplitDTO{wtFlag("ok2", 9, "ACTIVE")}, nil, 9)
		wtWaitUntil(t, "the write after the marshal failure", func() bool { return e.client.count() == 3 && e.w.Status().PendingChanges == 0 })
		e.stop()

		calls := e.client.evals()
		require.Len(t, calls, 3)
		assert.Equal(t, int64(3), wtFlagCursor(calls[1].args), "the write that skipped an entity sends the last written cursor")
		assert.Equal(t, int64(3), wtFlagCursor(calls[2].args), "the group stays frozen after a marshal failure, whose entity name stays pending until it is written cleanly")
	})
}

func TestMirrorOnlyRestartAcceptedGap(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.fail = wtRejectFlag("bad", 5)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	e.w.PutFlags([]dtos.SplitDTO{wtFlag("ok0", 3, "ACTIVE")}, nil, 3)
	wtWaitUntil(t, "the first flag write", func() bool { return e.client.count() == 1 && e.w.Status().PendingChanges == 0 })
	e.w.PutFlags([]dtos.SplitDTO{wtFlag("bad", 5, "ACTIVE")}, nil, 5)
	wtWaitUntil(t, "the refused flag write", func() bool { return e.client.count() == 2 && e.w.Status().PendingChanges == 0 })
	e.stop()

	restarted, err := NewWriter(withScores(e.client), wtKeys(t), wtFingerprint, wtOptions(), e.log)
	require.NoError(t, err)
	t.Cleanup(restarted.Stop)
	if err := restarted.Start(nil); err != nil {
		t.Fatal(err)
	}
	restarted.PutFlags([]dtos.SplitDTO{wtFlag("ok1", 7, "ACTIVE")}, nil, 7)
	wtWaitUntil(t, "the first write after restart", func() bool { return e.client.count() == 3 && restarted.Status().PendingChanges == 0 })

	calls := e.client.evals()
	require.Len(t, calls, 3)
	assert.Equal(t, int64(7), wtFlagCursor(calls[2].args), "accepted limitation: the freeze is lost on a mirror-only restart, so the first write advances the cursor past the skipped entity")
}

func TestPurgeLoopHonorsStop(t *testing.T) {
	c := &wtClient{meta: map[string]string{}}
	opts := wtOptions()
	opts.PurgeBatch = 2
	w, err := NewWriter(withScores(c), wtKeys(t), wtFingerprint, opts, &wtLogger{})
	require.NoError(t, err)
	c.purgeFail = func(n int, call wtCall) error {
		if call.script != PurgeScript {
			return nil
		}
		if n == 3 {
			w.Stop()
		}
		c.meta[purgeLastField] = "2"
		if n > 50 {
			c.meta[purgeLastField] = "0"
		}
		return nil
	}

	err = w.purge()

	assert.ErrorIs(t, err, errStopped)
	purges := len(c.purgeEvals())
	assert.Equal(t, 3, purges, "the loop checks stopped between PurgeScript calls and stops after the call that saw the stop")
}

// TestStopWithPendingResync: Stop during a running resync with another resync pending and changes queued.
// The running resync stops at its next Eval, the pending one is skipped, and the queue is written first.
func TestStopWithPendingResync(t *testing.T) {
	opts := wtOptions()
	opts.StopTimeoutMs = 1000
	e := newWtEnv(t, opts)
	src := &wtSource{
		flags:   wtFlags("f1"),
		flagsCn: 5,
		rbs:     []dtos.RuleBasedSegmentDTO{{Name: "rb1", ChangeNumber: 5}},
		rbsCn:   5,
	}
	entered := make(chan struct{})
	gate := make(chan struct{})
	var once sync.Once
	// the first Eval is the running resync's flag write; it blocks until the test has queued work and called Stop
	e.client.fail = func(int, wtCall) error {
		once.Do(func() {
			close(entered)
			wtHold(t, gate, "gate signal")
		})
		e.clock.Add(100 * time.Millisecond)
		return nil
	}
	if err := e.w.Start(src); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the resync did not start")
	}
	e.w.RequestResync()
	for _, s := range []string{"s1", "s2", "s3"} {
		e.w.PutSegment(s, []string{"m"}, nil, 1)
	}

	stopped := make(chan struct{})
	go func() {
		e.w.Stop()
		close(stopped)
	}()
	wtWaitUntil(t, "stop requested", e.w.stopped)
	close(gate)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return")
	}

	calls := e.client.evals()
	require.Len(t, calls, 4, "the flag write, then the three queued segments: the running resync does not reach its rule-based write and the pending resync does not run")
	var names []string
	for _, c := range calls {
		if c.script == SegmentScript {
			name, _, _, _ := wtSegArgs(c.args)
			names = append(names, name)
		}
	}
	assert.Equal(t, []string{"s1", "s2", "s3"}, names, "the queue is served first")
	assert.Equal(t, 1, src.flagsCalls, "the pending resync is skipped, so the source is read by one resync only")
	assert.Contains(t, e.log.errorText(), "pending resync skipped during the shutdown drain")
	assert.Contains(t, e.log.infoText(), "resync cut short by Stop")
	assert.Contains(t, e.log.infoText(), "0 queued changes dropped")
}

// TestPurgeRunsAfterResyncAndAbortsOnDrain: the startup purge runs after the first resync, and with many
// segments it aborts between PurgeScript calls when draining starts.
func TestPurgeRunsAfterResyncAndAbortsOnDrain(t *testing.T) {
	opts := wtOptions()
	opts.PurgeBatch = 1
	opts.StopTimeoutMs = 1000

	// purge runs after the resync: the first PurgeScript call must see every resync write already made
	e := newWtEnv(t, opts)
	e.client.meta = map[string]string{}
	for i := 1; i <= 5; i++ {
		e.client.meta[e.w.keys.SegmentCursorField(fmt.Sprintf("seg%d", i))] = "1"
	}
	var resyncCallsAtPurge int
	e.client.purgeFail = func(n int, _ wtCall) error {
		if n == 1 {
			e.client.mu.Lock()
			resyncCallsAtPurge = len(e.client.calls)
			e.client.mu.Unlock()
		}
		return nil
	}
	if err := e.w.Start(&wtSource{flags: wtFlags("f1"), flagsCn: 5}); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "two purge targets", func() bool { return len(e.client.purgeEvals()) == 2 })
	e.w.Stop()
	require.Len(t, e.client.purgeEvals(), 2, "flags and rule-based segments, the five segments named in meta are not purged")
	assert.Greater(t, resyncCallsAtPurge, 0, "the first resync write happened before the first purge call")
	assert.Equal(t, resyncCallsAtPurge, len(e.client.evals()), "no resync write follows the purge")

	// with many segments the purge pass aborts between PurgeScript calls once draining starts
	e2 := newWtEnv(t, opts)
	e2.client.meta = map[string]string{}
	for i := 1; i <= 5; i++ {
		e2.client.meta[e2.w.keys.SegmentCursorField(fmt.Sprintf("seg%d", i))] = "1"
	}
	entered := make(chan struct{})
	gate := make(chan struct{})
	var once sync.Once
	// every purge call reports a full batch so the pass keeps going; the second call blocks until Stop has been called
	e2.client.purgeFail = func(n int, _ wtCall) error {
		if n == 2 {
			once.Do(func() {
				close(entered)
				wtHold(t, gate, "gate signal")
			})
		}
		e2.client.mu.Lock()
		e2.client.meta[purgeLastField] = "1"
		e2.client.mu.Unlock()
		return nil
	}
	if err := e2.w.Start(&wtSource{}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the purge pass did not start")
	}
	stopped := make(chan struct{})
	go func() {
		e2.w.Stop()
		close(stopped)
	}()
	wtWaitUntil(t, "stop requested", e2.w.stopped)
	close(gate)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return")
	}
	assert.Len(t, e2.client.purgeEvals(), 2, "the pass aborts at the next PurgeScript call after the drain starts")
	assert.Contains(t, e2.log.infoText(), "expiry purge cut short by Stop")
}

// wtQueued returns a copy of the queue (the worker is not started in these tests)
func wtQueued(w *Writer) []*change {
	w.mtx.Lock()
	defer w.mtx.Unlock()
	return append([]*change(nil), w.queue...)
}

func wtQueuedSize(w *Writer) int {
	w.mtx.Lock()
	defer w.mtx.Unlock()
	return w.queuedSize
}

func TestEnqueueCoalescesFlagChanges(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	t0 := e.clock.Now()
	e.w.PutFlags([]dtos.SplitDTO{wtFlag("a", 5, statusActive), wtFlag("b", 5, statusActive)}, nil, 5)
	e.clock.Add(time.Second)
	e.w.PutFlags([]dtos.SplitDTO{wtFlag("b", 4, statusActive), wtFlag("c", 6, statusActive)}, []dtos.SplitDTO{wtFlag("a", 6, statusArchived)}, 6)
	e.clock.Add(time.Second)
	e.w.PutFlags(nil, []dtos.SplitDTO{wtFlag("b", 5, statusArchived)}, 5)
	e.w.PutRuleBasedSegments([]dtos.RuleBasedSegmentDTO{{Name: "r1", ChangeNumber: 2, Status: statusActive}}, nil, 2)
	e.w.PutRuleBasedSegments(nil, []dtos.RuleBasedSegmentDTO{{Name: "r1", ChangeNumber: 9, Status: statusArchived}}, 9)

	q := wtQueued(e.w)
	require.Len(t, q, 2, "one queued change per group: flags and rule-based segments")
	flags := q[0]
	require.Equal(t, kindFlags, flags.kind)
	cn := map[string]int64{}
	removed := map[string]bool{}
	for i, d := range flags.flags {
		cn[d.Name] = d.ChangeNumber
		removed[d.Name] = d.Status != statusActive || flags.removals[i]
	}
	assert.Equal(t, map[string]int64{"a": 6, "b": 5, "c": 6}, cn, "per name the higher change number wins, cn is kept per entry")
	assert.Equal(t, map[string]bool{"a": true, "b": true, "c": false}, removed, "equal cn: the later arrival wins; removed entries stay")
	assert.Equal(t, int64(6), flags.cn, "the change number of the merged change is the max")
	assert.Equal(t, 3, flags.size, "queuedSize counts distinct merged entities")
	assert.Equal(t, t0, flags.enqueuedAt, "the merged change keeps the oldest enqueue time")

	rbs := q[1]
	require.Equal(t, kindRuleBasedSegments, rbs.kind)
	require.Len(t, rbs.rbs, 1)
	assert.Equal(t, int64(9), rbs.rbs[0].ChangeNumber)
	assert.Equal(t, statusArchived, rbs.rbs[0].Status)
	assert.Equal(t, 4, wtQueuedSize(e.w), "queuedSize is the merged distinct size: 3 flags + 1 rule-based segment")
}

func TestEnqueueCoalescesSegmentChanges(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.w.PutSegment("s", []string{"k1", "k2"}, []string{"k3"}, 5)
	e.w.PutSegment("s", []string{"k3", "k4"}, []string{"k4"}, 5)
	e.w.PutSegment("s", []string{"k2"}, nil, 4)
	e.w.PutSegment("s", nil, []string{"k2"}, 6)
	e.w.PutSegment("other", []string{"k1"}, nil, 6)

	q := wtQueued(e.w)
	require.Len(t, q, 2, "a different segment name is never merged")
	s := q[0]
	require.Equal(t, "s", s.segment)
	adds := map[string]int64{}
	for _, k := range s.adds {
		adds[k.key] = k.cn
	}
	rems := map[string]int64{}
	for _, k := range s.rems {
		rems[k.key] = k.cn
	}
	assert.Len(t, s.adds, 2, "no key is listed twice")
	assert.Equal(t, map[string]int64{"k1": 5, "k4": 5}, adds, "k4 is added in its own change; the add of k3 at the same cn does not replace its removal")
	assert.Equal(t, map[string]int64{"k2": 6, "k3": 5}, rems, "higher cn removes k2; the lower cn add at 4 is ignored; k3 stays removed at the equal cn")
	assert.Equal(t, int64(6), s.cn, "the change number of the merged change is the max")
	assert.Equal(t, 4, s.size, "size is the merged distinct key count")
	assert.Equal(t, 5, wtQueuedSize(e.w), "queuedSize is 4 merged keys plus 1 key of the other segment")
}

// A key in both lists of one PutSegment is queued only as an add: add wins within one response.
func TestPutSegmentKeyInBothListsAddWins(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.w.PutSegment("s", []string{"k"}, []string{"k"}, 5)
	q := wtQueued(e.w)
	require.Len(t, q, 1)
	require.Len(t, q[0].adds, 1)
	assert.Equal(t, segmentKey{key: "k", cn: 5}, q[0].adds[0])
	assert.Empty(t, q[0].rems, "the removal of the same key is not queued")
	assert.Equal(t, 1, q[0].size)
}

// At an equal change number the existing entry stays whatever the arrival order
func TestEnqueueSegmentTieKeepsExistingBothOrders(t *testing.T) {
	cases := map[string]struct {
		first, second func(w *Writer)
		keptAdd       bool
	}{
		"add then removal": {
			first:   func(w *Writer) { w.PutSegment("s", []string{"k"}, nil, 5) },
			second:  func(w *Writer) { w.PutSegment("s", nil, []string{"k"}, 5) },
			keptAdd: true,
		},
		"removal then add": {
			first:  func(w *Writer) { w.PutSegment("s", nil, []string{"k"}, 5) },
			second: func(w *Writer) { w.PutSegment("s", []string{"k"}, nil, 5) },
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newWtEnv(t, wtOptions())
			tc.first(e.w)
			tc.second(e.w)
			q := wtQueued(e.w)
			require.Len(t, q, 1)
			assert.Equal(t, 1, q[0].size)
			if tc.keptAdd {
				assert.Empty(t, q[0].rems, "the removal at the equal cn does not replace the add")
				require.Len(t, q[0].adds, 1)
				assert.Equal(t, segmentKey{key: "k", cn: 5}, q[0].adds[0])
				return
			}
			assert.Empty(t, q[0].adds, "the add at the equal cn does not replace the removal")
			require.Len(t, q[0].rems, 1)
			assert.Equal(t, segmentKey{key: "k", cn: 5}, q[0].rems[0])
		})
	}
}

func TestCoalesceSkipsInflightAndKeepsGroupOrder(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.w.PutFlags(wtFlags("a"), nil, 1)
	e.w.PutSegment("s1", []string{"k1"}, nil, 1)
	e.w.PutFlags(wtFlags("b"), nil, 2)

	q := wtQueued(e.w)
	require.Len(t, q, 2, "the second flag change merges into the first; the segment change stays second")
	assert.Equal(t, kindFlags, q[0].kind)
	assert.Equal(t, kindSegment, q[1].kind)
	assert.Len(t, q[0].flags, 2)

	job, ok := e.w.next()
	require.True(t, ok)
	require.Equal(t, kindFlags, job.change.kind)
	require.Len(t, job.change.flags, 2)

	e.w.PutFlags(wtFlags("c"), nil, 3)
	q = wtQueued(e.w)
	require.Len(t, q, 2)
	assert.Equal(t, kindSegment, q[0].kind)
	assert.Equal(t, kindFlags, q[1].kind, "a flag change is not merged into the in-flight change: it is appended")
	assert.Len(t, job.change.flags, 2, "the in-flight change is unchanged")

	job, ok = e.w.next()
	require.True(t, ok)
	require.Equal(t, kindSegment, job.change.kind)
	e.w.PutSegment("s1", []string{"k2"}, nil, 4)
	q = wtQueued(e.w)
	require.Len(t, q, 2, "the popped segment left the group index: the new segment change is appended")
	assert.Len(t, q[1].adds, 1)

	e.w.enterMismatch()
	require.NoError(t, e.w.Reset())
	assert.Empty(t, wtQueued(e.w), "the clear empties the queue")
	e.w.PutFlags(wtFlags("d"), nil, 5)
	q = wtQueued(e.w)
	require.Len(t, q, 1, "the clear dropped the group index: no merge into a removed change")
	assert.Len(t, q[0].flags, 1)
}

func wtNamedFlags(prefix string, n int, cn int64) []dtos.SplitDTO {
	out := make([]dtos.SplitDTO, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, wtFlag(fmt.Sprintf("%s%d", prefix, i), cn, statusActive))
	}
	return out
}

func wtOverflowed(w *Writer) bool {
	w.mtx.Lock()
	defer w.mtx.Unlock()
	return w.overflow
}

func TestCoalesceOutOfOrderCnKeepsHigherCn(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.w.PutFlags(nil, []dtos.SplitDTO{wtFlag("a", 7, statusArchived)}, 7)
	e.w.PutFlags([]dtos.SplitDTO{wtFlag("a", 5, statusActive)}, nil, 5)
	e.w.PutSegment("s", nil, []string{"k"}, 7)
	e.w.PutSegment("s", []string{"k"}, nil, 5)

	q := wtQueued(e.w)
	require.Len(t, q, 2)
	flags := q[0]
	require.Len(t, flags.flags, 1)
	assert.Equal(t, int64(7), flags.flags[0].ChangeNumber, "the higher cn entry is kept; the later lower cn arrival does not replace it")
	assert.Equal(t, statusArchived, flags.flags[0].Status)
	assert.True(t, flags.removals[0])
	assert.Equal(t, int64(7), flags.cn, "the change number of the merged change is the max")

	seg := q[1]
	assert.Empty(t, seg.adds, "a lower cn add does not undo a higher cn removal")
	assert.Equal(t, []segmentKey{{key: "k", cn: 7}}, seg.rems)
	assert.Equal(t, int64(7), seg.cn)
}

func TestOverflowTestedAfterMerge(t *testing.T) {
	opts := wtOptions()
	opts.MaxPendingChanges = 1000
	e := newWtEnv(t, opts)
	e.w.PutFlags(wtNamedFlags("a", 600, 1), nil, 1)
	e.w.PutFlags(wtNamedFlags("a", 500, 2), nil, 2)

	assert.False(t, wtOverflowed(e.w), "re-updates of queued names merge and never overflow")
	assert.Equal(t, 600, wtQueuedSize(e.w), "queuedSize counts the distinct merged names")
	assert.Len(t, wtQueued(e.w), 1)
	assert.Equal(t, int64(0), e.w.Status().Resyncs)

	e.w.PutFlags(wtNamedFlags("b", 500, 3), nil, 3)

	assert.True(t, wtOverflowed(e.w), "a genuinely new set of names overflows")
	q := wtQueued(e.w)
	require.Len(t, q, 1, "the triggering change is enqueued after the clear")
	assert.Len(t, q[0].flags, 500)
}

func TestCoalesceCostIndependentOfQueuedChangeSize(t *testing.T) {
	ten := wtKeysOf(10, "k")
	measure := func(n int) float64 {
		e := newWtEnv(t, wtOptions())
		e.w.PutSegment("s", wtKeysOf(n, "k"), nil, 1)
		cn := int64(2)
		e.w.PutSegment("s", ten, nil, cn)
		queued := wtQueued(e.w)
		require.Len(t, queued, 1)
		ptr := reflect.ValueOf(queued[0].pos).Pointer()
		allocs := testing.AllocsPerRun(50, func() {
			cn++
			e.w.PutSegment("s", ten, nil, cn)
		})
		assert.Equal(t, ptr, reflect.ValueOf(wtQueued(e.w)[0].pos).Pointer(), "the name map is built once and reused by later merges")
		assert.Equal(t, n, len(wtQueued(e.w)[0].pos), "the map indexes every queued key")
		return allocs
	}
	small := measure(1000)
	big := measure(1000000)
	assert.InDelta(t, small, big, 0.5, "allocations of a 10-entity merge do not depend on the queued size")
}

func TestMergeIntoLargeQueuedChangeUsesNameIndex(t *testing.T) {
	const n = 1000000
	perOp := func(size int) (time.Duration, *wtEnv) {
		e := newWtEnv(t, wtOptions())
		e.w.PutSegment("s", wtKeysOf(size, "k"), nil, 1)
		e.w.PutSegment("s", []string{"warm"}, nil, 2)
		best := time.Duration(1 << 62)
		for r := 0; r < 3; r++ {
			start := time.Now()
			for i := 0; i < 1000; i++ {
				e.w.PutSegment("s", []string{fmt.Sprintf("new-%d-%d", r, i)}, nil, 2)
				if el := time.Since(start); el > 10*time.Second {
					t.Fatalf("single-name merge %d of round %d took over 10s with %d names queued: the merge rescans the change", i, r, size)
				}
			}
			best = min(best, time.Since(start))
		}
		return best, e
	}
	small, _ := perOp(1000)
	big, e := perOp(n)
	assert.LessOrEqual(t, float64(big), 5*float64(small), "per-op time of single-name merges must not grow with the queued size")

	e.w.PutSegment("s", nil, []string{"k5"}, 3)
	q := wtQueued(e.w)
	require.Len(t, q, 1)
	assert.Len(t, q[0].adds, n+1+3000-1, "1M initial keys, 1 warm key, 3000 new keys, minus k5")
	assert.Equal(t, []segmentKey{{key: "k5", cn: 3}}, q[0].rems)
	assert.Equal(t, int64(3), q[0].cn)
}

func TestOverflowMergedTriggerKept(t *testing.T) {
	opts := wtOptions()
	opts.MaxPendingChanges = 1000
	e := newWtEnv(t, opts)
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	var enter sync.Once
	src := &wtSource{onFlags: func() {
		enter.Do(func() {
			close(entered)
			wtHold(t, release, "release signal")
		})
	}}
	if err := e.w.Start(src); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the startup resync never started")
	}

	e.w.PutFlags(wtNamedFlags("a", 600, 1), nil, 1)
	e.w.PutFlags(wtNamedFlags("b", 500, 2), nil, 2)

	assert.True(t, wtOverflowed(e.w), "600 queued names plus 500 new names exceed the cap")
	assert.Equal(t, int64(1), e.w.Status().Resyncs, "a source is configured: the overflow schedules and counts one resync")
	q := wtQueued(e.w)
	if assert.Len(t, q, 1, "the queue is cleared, then the triggering change is enqueued") {
		assert.Len(t, q[0].flags, 500, "the original unmerged trigger is kept, not merged into the dropped 600")
		assert.Equal(t, "b0", q[0].flags[0].Name)
		assert.Equal(t, 500, q[0].size)
	}
	assert.Equal(t, 500, wtQueuedSize(e.w), "queuedSize counts only the kept trigger")
	releaseOnce.Do(func() { close(release) })
	e.stop()
}

func TestMismatchResetClearsGroupIndex(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.w.PutFlags(wtFlags("a"), nil, 1)
	e.w.PutFlags(wtFlags("b"), nil, 2)
	require.Len(t, wtQueued(e.w), 1)

	e.w.enterMismatch()
	require.NoError(t, e.w.Reset())
	assert.Empty(t, wtQueued(e.w), "mismatch and Reset empty the queue")
	assert.Equal(t, 0, wtQueuedSize(e.w))
	// Reset runs ResetScript through Eval, so the fake records it; only calls after this point are the write of c
	base := e.client.count()

	e.w.PutFlags(wtFlags("c"), nil, 3)
	q := wtQueued(e.w)
	if assert.Len(t, q, 1, "the group index is empty: c is a fresh slot, not merged into a removed change") {
		assert.Equal(t, "c", q[0].flags[0].Name)
	}
	assert.Equal(t, 1, wtQueuedSize(e.w), "queuedSize equals the queue contents")

	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the write of c", func() bool { return e.client.count() == base+1 && e.w.Status().PendingChanges == 0 })
	e.stop()
	calls := e.client.evals()[base:]
	if assert.Len(t, calls, 1) {
		ents := wtEntities(calls[0].args)
		if assert.Len(t, ents, 1) {
			assert.Equal(t, "c", ents[0].name)
		}
	}
}

func TestCoalescedChangeCursorAndChunks(t *testing.T) {
	opts := wtOptions()
	opts.ChunkSize = 2

	e := newWtEnv(t, opts)
	e.w.PutFlags([]dtos.SplitDTO{wtFlag("a", 1, statusActive), wtFlag("b", 1, statusActive)}, nil, 1)
	e.w.PutFlags([]dtos.SplitDTO{wtFlag("c", 2, statusActive)}, nil, 2)
	e.w.PutFlags([]dtos.SplitDTO{wtFlag("a", 5, statusActive)}, nil, 5)
	require.Len(t, wtQueued(e.w), 1, "one merged change")
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the merged change is written", func() bool { return e.client.count() == 2 && e.w.Status().PendingChanges == 0 })
	e.stop()
	calls := e.client.evals()
	if assert.Len(t, calls, 2, "three entities in chunks of two") {
		assert.Equal(t, noCursor, wtFlagCursor(calls[0].args), "only the last chunk carries the cursor")
		first := wtEntities(calls[0].args)
		if assert.Len(t, first, 2) {
			assert.Equal(t, int64(5), first[0].cn, "the merged entity carries its newest cn")
		}
		assert.Equal(t, int64(5), wtFlagCursor(calls[1].args), "the last chunk sends the newest cn of the merged change")
		last := wtEntities(calls[1].args)
		if assert.Len(t, last, 1) {
			assert.Equal(t, "c", last[0].name)
		}
	}

	skip := newWtEnv(t, opts)
	skip.w.PutFlags([]dtos.SplitDTO{wtFlag("s", 4, statusActive)}, nil, 4)
	skip.client.fail = wtRejectFlag("x", 6)
	if err := skip.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the first change is written", func() bool { return skip.client.count() == 1 && skip.w.Status().PendingChanges == 0 })
	skip.w.PutFlags([]dtos.SplitDTO{wtFlag("x", 6, statusActive), wtFlag("y", 7, statusActive)}, nil, 7)
	wtWaitUntil(t, "x is skipped and y is written", func() bool { return skip.client.count() == 4 && skip.w.Status().PendingChanges == 0 })
	skip.stop()
	skipCalls := skip.client.evals()
	last := skipCalls[len(skipCalls)-1]
	assert.Equal(t, int64(4), wtFlagCursor(last.args), "with x skipped the group sends the last written cursor, not 7")
	if ents := wtEntities(last.args); assert.Len(t, ents, 1) {
		assert.Equal(t, "y", ents[0].name)
	}

	replay := newWtEnv(t, opts)
	replay.w.PutFlags([]dtos.SplitDTO{wtFlag("a", 3, statusActive), wtFlag("b", 3, statusActive)}, nil, 3)
	replay.w.PutFlags([]dtos.SplitDTO{wtFlag("c", 2, statusActive)}, nil, 2)
	replay.client.fail = func(n int, _ wtCall) error {
		if n == 2 {
			return &net.OpError{Op: "dial", Err: errors.New("connection refused")}
		}
		return nil
	}
	if err := replay.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the replayed chunk is written", func() bool { return replay.client.count() == 3 && replay.w.Status().PendingChanges == 0 })
	replay.stop()
	rc := replay.client.evals()
	if assert.Len(t, rc, 3, "the refused send is retried once; only the failed chunk is replayed") {
		assert.Equal(t, noCursor, wtFlagCursor(rc[0].args), "the first chunk of the merged change carries no cursor")
		assert.Equal(t, rc[1].args, rc[2].args, "the replayed last chunk is identical: idempotent on replay")
		assert.Equal(t, int64(3), wtFlagCursor(rc[2].args))
	}
}

func TestOutageQueueBoundedByDistinctEntities(t *testing.T) {
	opts := wtOptions()
	opts.MaxPendingChanges = 50
	e := newWtEnv(t, opts)
	var down atomic.Bool
	down.Store(true)
	e.client.fail = func(int, wtCall) error {
		if down.Load() {
			return &net.OpError{Op: "dial", Err: errors.New("connection refused")}
		}
		return nil
	}
	e.w.wait = func(time.Duration) bool {
		time.Sleep(time.Millisecond)
		return !e.w.stopped()
	}
	one := func(i int) []dtos.SplitDTO {
		return []dtos.SplitDTO{wtFlag(fmt.Sprintf("f%d", i%10), int64(i+1), statusActive)}
	}

	e.w.PutFlags(one(0), nil, 1)
	if err := e.w.Start(nil); err != nil {
		t.Fatal(err)
	}
	wtWaitUntil(t, "the first change is in flight", func() bool { return e.client.count() >= 1 })
	// each change is dropped after MaxAttempts, so the queue keeps moving while changes arrive; its size stays
	// within the 10 distinct flags however many changes arrive (re-updates of a queued name merge)
	maxQueued := 0
	for i := 1; i < 1000; i++ {
		e.w.PutFlags(one(i), nil, int64(i+1))
		if q := wtQueuedSize(e.w); q > maxQueued {
			maxQueued = q
		}
	}
	assert.LessOrEqual(t, maxQueued, 10, "the queue never holds more entities than the 10 distinct flags during the outage")
	assert.False(t, wtOverflowed(e.w), "re-updates of queued names merge: no overflow during the outage")
	assert.Equal(t, int64(0), e.w.Status().Resyncs)
	wtWaitUntil(t, "a change is dropped after MaxAttempts", func() bool { return e.w.Status().FailedRounds >= 1 })

	// the outage ends; a later change carries all 10 flags with new change numbers, so the final state is written by it
	down.Store(false)
	final := make([]dtos.SplitDTO, 0, 10)
	for k := 0; k < 10; k++ {
		final = append(final, wtFlag(fmt.Sprintf("f%d", k), int64(2000+k), statusActive))
	}
	e.w.PutFlags(final, nil, 2010)
	wtWaitUntil(t, "the final change is written after the outage", func() bool {
		return e.w.Status().FailedRounds == 0 && e.w.Status().PendingChanges == 0 && e.w.Status().LastSuccessUnixMs != 0
	})
	e.stop()

	calls := e.client.evals()
	last := calls[len(calls)-1]
	got := map[string]int64{}
	for _, en := range wtEntities(last.args) {
		got[en.name] = en.cn
	}
	want := map[string]int64{}
	for k := 0; k < 10; k++ {
		want[fmt.Sprintf("f%d", k)] = int64(2000 + k)
	}
	// the group stays frozen after the drops and Start(nil) makes the resync a no-op, so the cursor is not sent
	assert.Equal(t, want, got, "the last write holds the final change for every flag")
	assert.Equal(t, int64(-1), wtFlagCursor(last.args), "the frozen group sends no real cursor without a resync")
}

// wtWithinDeadline fails the test unless ch is closed within d
func wtWithinDeadline(t *testing.T, what string, ch <-chan struct{}, d time.Duration) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(d):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// TestWorkerPanicIsRecoveredAndReported: a panic in the worker run loop, in a resync pass and in a Source
// callback is recovered: one Error line with a stack, Healthy false, LastError set, Put* does not panic and Stop returns.
func TestWorkerPanicIsRecoveredAndReported(t *testing.T) {
	const deadline = 5 * time.Second
	cases := []struct {
		name  string
		panic string
		setup func(e *wtEnv) Source
	}{
		{
			name:  "worker run loop",
			panic: "eval panic payload",
			setup: func(e *wtEnv) Source {
				e.client.fail = func(int, wtCall) error { panic("eval panic payload") }
				return nil
			},
		},
		{
			name:  "resync pass",
			panic: "resync panic payload",
			setup: func(e *wtEnv) Source {
				e.client.fail = func(int, wtCall) error { panic("resync panic payload") }
				return &wtSource{segs: []SegmentState{{Name: "s", Active: map[string]int64{"k": 1}, ChangeNumber: 1}}}
			},
		},
		{
			name:  "source callback",
			panic: "source panic payload",
			setup: func(e *wtEnv) Source {
				return &wtSource{onFlags: func() { panic("source panic payload") }}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newWtEnv(t, wtOptions())
			src := tc.setup(e)
			if err := e.w.Start(src); err != nil {
				t.Fatal(err)
			}
			e.w.PutFlags(wtFlags("a"), nil, 1)

			wtWithinDeadline(t, "the worker to exit after the panic", e.w.done, deadline)

			e.log.mu.Lock()
			errs := append([]string(nil), e.log.errors...)
			e.log.mu.Unlock()
			require.Len(t, errs, 1, "exactly one Error line")
			assert.Contains(t, errs[0], "goroutine ", "the Error line carries a stack")
			assert.NotContains(t, errs[0], tc.panic, "the Error line carries no panic payload")

			st := e.w.Status()
			assert.False(t, st.Healthy, "Status.Healthy is false after the panic")
			assert.NotEmpty(t, st.LastError, "Status.LastError is set")
			assert.NotContains(t, st.LastError, tc.panic, "LastError carries no payload")

			queuedBefore := len(wtQueued(e.w))
			require.NotPanics(t, func() {
				e.w.PutFlags(wtFlags("b"), nil, 2)
				e.w.PutSegment("s", []string{"k"}, nil, 3)
				e.w.PutRuleBasedSegments(nil, nil, 4)
			}, "Put* after the worker died does not panic")
			assert.Len(t, wtQueued(e.w), queuedBefore, "Put* after the worker died queues nothing")

			stopped := make(chan struct{})
			go func() {
				e.w.Stop()
				close(stopped)
			}()
			wtWithinDeadline(t, "Stop after the worker died", stopped, deadline)
		})
	}
}

// TestStopTwiceAndConcurrentWithStart: Stop twice, Stop without a successful Start and Stop
// concurrent with Start all return, and once Stop returns the worker has exited.
func TestStopTwiceAndConcurrentWithStart(t *testing.T) {
	const deadline = 5 * time.Second

	t.Run("stop twice", func(t *testing.T) {
		e := newWtEnv(t, wtOptions())
		if err := e.w.Start(nil); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			ret := make(chan struct{})
			go func() {
				e.w.Stop()
				close(ret)
			}()
			wtWithinDeadline(t, fmt.Sprintf("Stop call %d to return", i+1), ret, deadline)
		}
		select {
		case <-e.w.done:
		default:
			t.Fatal("the worker has not exited after Stop returned")
		}
	})

	t.Run("stop without a started worker", func(t *testing.T) {
		e := newWtEnv(t, wtOptions())
		for i := 0; i < 2; i++ {
			ret := make(chan struct{})
			go func() {
				e.w.Stop()
				close(ret)
			}()
			wtWithinDeadline(t, fmt.Sprintf("Stop call %d without Start to return", i+1), ret, deadline)
		}
		if err := e.w.Start(nil); err != nil {
			t.Fatal(err)
		}
		e.w.mtx.Lock()
		started := e.w.started
		e.w.mtx.Unlock()
		assert.False(t, started, "Start after Stop does not launch a worker")
	})

	t.Run("stop concurrent with start", func(t *testing.T) {
		for i := 0; i < 50; i++ {
			e := newWtEnv(t, wtOptions())
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				assert.NoError(t, e.w.Start(nil))
			}()
			go func() {
				defer wg.Done()
				e.w.Stop()
			}()
			joined := make(chan struct{})
			go func() {
				wg.Wait()
				close(joined)
			}()
			wtWithinDeadline(t, "Start and Stop to return", joined, deadline)

			e.w.mtx.Lock()
			started := e.w.started
			e.w.mtx.Unlock()
			if started {
				select {
				case <-e.w.done:
				default:
					t.Fatalf("iteration %d: the worker still runs after Stop returned", i)
				}
			}
		}
	})
}

// redisReply is a Redis error reply as the client returns it (it implements the RedisError marker)
type redisReply string

func (r redisReply) Error() string { return string(r) }
func (redisReply) RedisError()     {}

// a probe that fails with a script error means the server is too old for TIME-then-write scripts
func TestStartProbeFailsOnScriptErrorWithMinimumVersion(t *testing.T) {
	t.Run("script error", func(t *testing.T) {
		c := &wtClient{probeFail: func() error {
			return redisReply("ERR Write commands not allowed after non deterministic commands")
		}}
		opts := wtOptions()
		log := &wtLogger{}
		w, err := NewWriter(withScores(c), wtKeys(t), wtFingerprint, opts, log)
		require.NoError(t, err)

		startErr := w.Start(nil)
		var initErr *common.InitializationError
		require.ErrorAs(t, startErr, &initErr)
		assert.Equal(t, common.ExitRedisInitializationFailed, initErr.ExitCode())
		assert.Contains(t, startErr.Error(), "5.0")

		stopped := make(chan struct{})
		go func() {
			w.Stop()
			close(stopped)
		}()
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Fatal("Stop did not return after a failed Start")
		}
		assert.Equal(t, 1, c.probes)
		assert.Empty(t, c.purgeEvals(), "no worker must run after a failed probe")
		assert.Empty(t, c.evals(), "no worker must run after a failed probe")
	})

	t.Run("transport error is not a version error", func(t *testing.T) {
		c := &wtClient{probeFail: func() error {
			return &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
		}}
		e := &wtEnv{t: t, opts: wtOptions(), client: c, clock: newWtClock(), log: &wtLogger{}}
		w, err := NewWriter(withScores(c), wtKeys(t), wtFingerprint, e.opts, e.log)
		require.NoError(t, err)
		e.w = w

		require.NoError(t, w.Start(nil))
		wtWaitUntil(t, "worker started after a transport error at probe", func() bool { return len(c.purgeEvals()) > 0 })
		e.stop()
		assert.Equal(t, 1, c.probes)
	})
}

// an auth or permission reply at probe keeps its own message and does not claim the server is too old
func TestStartProbeAuthErrorKeepsOwnMessage(t *testing.T) {
	for _, msg := range []string{
		"WRONGPASS invalid username-password pair or user is disabled.",
		"NOPERM this user has no permissions to run the 'eval' command",
	} {
		t.Run(msg, func(t *testing.T) {
			c := &wtClient{probeFail: func() error { return redisReply(msg) }}
			w, err := NewWriter(withScores(c), wtKeys(t), wtFingerprint, wtOptions(), &wtLogger{})
			require.NoError(t, err)

			startErr := w.Start(nil)
			var initErr *common.InitializationError
			require.ErrorAs(t, startErr, &initErr)
			assert.Equal(t, common.ExitRedisInitializationFailed, initErr.ExitCode())
			assert.Contains(t, startErr.Error(), msg)
			assert.NotContains(t, startErr.Error(), "5.0")
			w.Stop()
		})
	}
}

// NewWriter rejects keys built for a different prefix than the client uses
func TestNewWriterRejectsPrefixMismatch(t *testing.T) {
	c := &wtClient{}
	keys, err := NewKeys("other", "test-api-key", "")
	require.NoError(t, err)
	_, err = NewWriter(withScores(c), keys, wtFingerprint, wtOptions(), &wtLogger{})
	require.ErrorIs(t, err, ErrInvalidOptions)

	keys, err = NewKeys("", "test-api-key", "")
	require.NoError(t, err)
	w, err := NewWriter(withScores(c), keys, wtFingerprint, wtOptions(), &wtLogger{})
	require.NoError(t, err)
	w.Stop()
}

// changes that cannot drain by the Stop deadline are dropped and counted in the Info log. While
// they are queued Status reports them. A restart with a Source restores them; without one Redis stays behind.
func TestQueueLossOnStopLogsAndReportsPending(t *testing.T) {
	cases := []struct {
		name string
		src  bool
	}{{"with source", true}, {"nil source", false}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newScriptEnv(t)
			opts := wtOptions()
			opts.BackoffMaxWait = 10 * time.Millisecond
			opts.StopTimeoutMs = 200
			cut := &cutClient{PrefixedRedisClient: e.client}
			log := &wtLogger{}
			w, err := NewWriter(withScores(cut), e.keys, wtFingerprint, opts, log)
			require.NoError(t, err)
			t.Cleanup(w.Stop)
			src := newSegDoneSource(&wtSource{flags: wtFlags("f1"), flagsCn: 1})
			if err := w.Start(src); err != nil {
				t.Fatal(err)
			}
			src.wait(t)
			wtWaitUntil(t, "the startup resync", func() bool { return w.Status().PendingChanges == 0 })

			cut.setDown(true)
			w.PutFlags([]dtos.SplitDTO{wtFlag("f2", 2, "ACTIVE")}, nil, 2)
			w.PutSegment("s", []string{"k"}, nil, 1)
			wtWaitUntil(t, "both changes pending behind the failing link", func() bool {
				s := w.Status()
				return s.PendingChanges == 2 && s.LagMs > 0
			})
			w.Stop()
			// the tries of both changes end before the drain deadline, so each is dropped and logged by the worker, not by Stop
			assert.Contains(t, log.errorText(), "dropped after 3 attempts")
			assert.Equal(t, int64(2), w.Status().DroppedChanges)
			assert.Equal(t, 0, w.Status().PendingChanges, "Stop empties the queue it reported as dropped")

			fk := e.keys.FlagScriptKeys()
			d := e.dump()
			assert.Equal(t, "1", d[e.keys.Meta()].Fields[e.keys.FlagCursorField()], "the dropped flag change never moved the cursor")
			assert.Len(t, d[fk[2]].Scores, 1, "f2 was not written")
			assert.NotContains(t, d[e.keys.Meta()].Fields, e.keys.SegmentCursorField("s"), "the dropped segment change has no cursor")

			if tc.src {
				restart, err := NewWriter(withScores(&cutClient{PrefixedRedisClient: e.client}), e.keys, wtFingerprint, opts, &wtLogger{})
				require.NoError(t, err)
				t.Cleanup(restart.Stop)
				src2 := newSegDoneSource(&wtSource{flags: wtFlags("f1", "f2"), flagsCn: 2, segs: []SegmentState{
					{Name: "s", Active: map[string]int64{"k": 1}, ChangeNumber: 1},
				}})
				if err := restart.Start(src2); err != nil {
					t.Fatal(err)
				}
				src2.wait(t)
				restart.Stop()

				d = e.dump()
				assert.Equal(t, "2", d[e.keys.Meta()].Fields[e.keys.FlagCursorField()], "the resync restores the dropped flag")
				assert.Len(t, d[fk[2]].Scores, 2)
				assert.Equal(t, "1", d[e.keys.Meta()].Fields[e.keys.SegmentCursorField("s")], "the resync restores the dropped segment")
				return
			}

			restart, err := NewWriter(withScores(&cutClient{PrefixedRedisClient: e.client}), e.keys, wtFingerprint, opts, &wtLogger{})
			require.NoError(t, err)
			t.Cleanup(restart.Stop)
			if err := restart.Start(nil); err != nil {
				t.Fatal(err)
			}
			restart.Stop()
			assert.Equal(t, int64(0), restart.Status().Resyncs, "no resync without a Source")

			d = e.dump()
			assert.Equal(t, "1", d[e.keys.Meta()].Fields[e.keys.FlagCursorField()], "without a Source Redis stays behind")
			assert.Len(t, d[fk[2]].Scores, 1)
			assert.NotContains(t, d[e.keys.Meta()].Fields, e.keys.SegmentCursorField("s"))
		})
	}
}

// TestPurgeBatchSizesAndRepeatsOnFullBatch: purgeBatch sends Options.PurgeBatch to PurgeScript and purge repeats a target while a call removes a full batch, then moves to the next target.
func TestPurgeBatchSizesAndRepeatsOnFullBatch(t *testing.T) {
	t.Run("full batches repeat the target", func(t *testing.T) {
		opts := wtOptions()
		opts.PurgeBatch = 2
		e := newWtEnv(t, opts)
		e.client.meta = map[string]string{}
		// the first two purge calls remove a full batch of 2, later calls remove nothing
		e.client.purgeFail = func(n int, _ wtCall) error {
			e.client.mu.Lock()
			defer e.client.mu.Unlock()
			if n <= 2 {
				e.client.meta[purgeLastField] = "2"
			}
			return nil
		}
		if err := e.w.Start(&wtSource{flags: wtFlags("f1"), flagsCn: 5}); err != nil {
			t.Fatal(err)
		}
		wtWaitUntil(t, "the purge passes to finish", func() bool { return len(e.client.purgeEvals()) >= 4 })
		e.w.Stop()
		calls := e.client.purgeEvals()
		require.Len(t, calls, 4, "flags: full, full, short (3 calls); rule-based segments: short (1 call)")
		for _, c := range calls {
			assert.Equal(t, int64(2), c.args[2], "batch argument")
		}
	})
}

// restoreGroup puts back the names that releaseGroup cleared after a failed write, merged with any name skipped since then
func TestRestoreGroupMergesNamesAfterFailedWrite(t *testing.T) {
	e, _ := wtResetFixture(t, &wtClient{})
	const field = "flags.till"
	e.w.freezeOf(field).names["a"] = struct{}{}
	old := e.w.releaseGroup(field)
	require.Empty(t, e.w.freezeOf(field).names)
	e.w.freezeOf(field).names["b"] = struct{}{}
	e.w.restoreGroup(field, old)
	g := e.w.freezeOf(field)
	assert.Equal(t, map[string]struct{}{"a": {}, "b": {}}, g.names)
	assert.False(t, g.whole)
}

func TestStatusErrorClassOnDrop(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.fail = func(int, wtCall) error {
		return errors.New("OOM command not allowed when used memory > 'maxmemory'.")
	}

	require.ErrorIs(t, e.w.eval("flag write", "flag-script", []string{e.w.keys.FlagData()}, nil), errDropped)
	st := e.w.Status()
	assert.False(t, st.Healthy)
	assert.Equal(t, "oom", st.ErrorClass)
}

func TestStatusErrorClassOnRefusal(t *testing.T) {
	tests := []struct {
		name  string
		reply string
		want  string
	}{
		{name: "refused entity", reply: "PROXY_BAD_ARGS", want: "refused-entity"},
		{name: "permission", reply: "NOPERM this user has no permissions to run the 'eval' command", want: "permission"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newWtEnv(t, wtOptions())
			e.client.fail = func(int, wtCall) error { return errors.New(tt.reply) }

			require.ErrorIs(t, e.w.eval("flag write", "flag-script", []string{e.w.keys.FlagData()}, nil), errChunkRejected)
			st := e.w.Status()
			assert.False(t, st.Healthy)
			assert.Equal(t, tt.want, st.ErrorClass)
		})
	}
}

func TestStatusErrorClassReadOnly(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.fail = func(n int, _ wtCall) error {
		if n <= e.opts.MaxAttempts {
			return errors.New("OOM command not allowed when used memory > 'maxmemory'.")
		}
		return errors.New("READONLY You can't write against a read only replica.")
	}

	require.ErrorIs(t, e.w.eval("flag write", "flag-script", []string{e.w.keys.FlagData()}, nil), errDropped)
	require.Equal(t, "oom", e.w.Status().ErrorClass)
	require.ErrorIs(t, e.w.eval("flag write", "flag-script", []string{e.w.keys.FlagData()}, nil), errDropped)
	assert.Equal(t, "readonly", e.w.Status().ErrorClass, "READONLY overrides the earlier dropped-write class")
}

func TestStatusErrorClassStickyWhileDegraded(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.fail = func(n int, _ wtCall) error {
		if n <= e.opts.MaxAttempts {
			return errors.New("OOM command not allowed when used memory > 'maxmemory'.")
		}
		return nil
	}

	require.ErrorIs(t, e.w.eval("flag write", "flag-script", []string{e.w.keys.FlagData()}, nil), errDropped)
	require.Equal(t, "oom", e.w.Status().ErrorClass)
	require.NoError(t, e.w.eval("flag write", "flag-script", []string{e.w.keys.FlagData()}, nil))
	st := e.w.Status()
	assert.False(t, st.Healthy, "a successful write does not repair the dropped change")
	assert.Equal(t, "oom", st.ErrorClass)
}

func TestStatusErrorClassClearedByCleanResync(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.fail = func(n int, _ wtCall) error {
		if n <= e.opts.MaxAttempts {
			return errors.New("OOM command not allowed when used memory > 'maxmemory'.")
		}
		return nil
	}

	require.ErrorIs(t, e.w.eval("flag write", "flag-script", []string{e.w.keys.FlagData()}, nil), errDropped)
	require.Equal(t, "oom", e.w.Status().ErrorClass)
	require.NoError(t, e.w.resync(&wtSource{flags: wtFlags("a"), flagsCn: 1}))
	st := e.w.Status()
	assert.True(t, st.Healthy)
	assert.Empty(t, st.LastError)
	assert.Empty(t, st.ErrorClass)
}

func TestClearOverflowErrorClassOnlyWhenFreezeEnds(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.fail = func(n int, _ wtCall) error {
		if n <= e.opts.MaxAttempts {
			return errors.New("OOM command not allowed when used memory > 'maxmemory'.")
		}
		return nil
	}
	require.ErrorIs(t, e.w.eval("flag write", "flag-script", []string{e.w.keys.FlagData()}, nil), errDropped)

	e.w.mtx.Lock()
	e.w.overflow = true
	e.w.overflowEpoch = 42
	e.w.mtx.Unlock()
	e.w.recordSuccess()
	require.Equal(t, "oom", e.w.Status().ErrorClass)
	overflow := func() bool {
		e.w.mtx.Lock()
		defer e.w.mtx.Unlock()
		return e.w.overflow
	}

	e.w.clearOverflowIfUnchanged(41)
	assert.True(t, overflow(), "a newer overflow keeps the freeze active")
	assert.Equal(t, "oom", e.w.Status().ErrorClass)

	e.w.skipsSeen = true
	e.w.clearOverflowIfUnchanged(42)
	assert.True(t, overflow(), "a skipped resync keeps the freeze active")
	assert.Equal(t, "oom", e.w.Status().ErrorClass)

	e.w.skipsSeen = false
	e.w.clearOverflowIfUnchanged(42)
	assert.False(t, overflow())
	assert.Empty(t, e.w.Status().ErrorClass)
}

// restoreGroup keeps a whole-group freeze: the names are dropped and the group stays frozen
func TestRestoreGroupKeepsWholeFreeze(t *testing.T) {
	e, _ := wtResetFixture(t, &wtClient{})
	const field = "flags.till"
	g := e.w.freezeOf(field)
	g.names["a"] = struct{}{}
	g.whole = true
	old := e.w.releaseGroup(field)
	require.False(t, e.w.freezeOf(field).whole)
	e.w.freezeOf(field).names["c"] = struct{}{}
	e.w.restoreGroup(field, old)
	g = e.w.freezeOf(field)
	assert.True(t, g.whole)
	assert.Empty(t, g.names)
}

// a meta fingerprint that differs from the writer's stops the startup purge before any PurgeScript call
func TestStartupPurgeFingerprintMismatchSkipsPurge(t *testing.T) {
	c := &wtClient{}
	e, _ := wtResetFixture(t, c)
	c.meta = map[string]string{FingerprintField: "other-fp"}
	err := e.w.startupPurge()
	assert.ErrorIs(t, err, ErrEnvironmentMismatch)
	assert.Empty(t, c.purgeEvals())
}

// a purge that fails is logged and returns nil, so the worker goes on and the purge reruns at the next start
func TestStartupPurgeLogsFailureAndReturnsNil(t *testing.T) {
	c := &wtClient{}
	c.purgeFail = func(int, wtCall) error { return errors.New("boom") }
	e, _ := wtResetFixture(t, c)
	c.meta = map[string]string{}
	assert.NoError(t, e.w.startupPurge())
	assert.GreaterOrEqual(t, e.log.errorCount(), 1)
}

func TestStartupPurgeDropRequestsResync(t *testing.T) {
	tests := []struct {
		name string
		arm  func(*wtClient)
	}{
		{"meta_read", func(c *wtClient) {
			c.metaErr = &net.OpError{Op: "read", Err: errors.New("i/o timeout")}
		}},
		{"purge_script", func(c *wtClient) {
			c.purgeFail = func(int, wtCall) error {
				return &net.OpError{Op: "read", Err: errors.New("i/o timeout")}
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newWtEnv(t, wtOptions())
			// Start(source) enables this contract; call startupPurge directly without starting a worker.
			e.w.canResync = true
			e.client.meta = map[string]string{}
			tt.arm(e.client)

			require.NoError(t, e.w.startupPurge())
			assert.False(t, e.w.Status().Healthy)
			e.w.mtx.Lock()
			scheduled := e.w.needResync
			e.w.mtx.Unlock()
			assert.True(t, scheduled, "a dropped purge must schedule the resync that clears degradation")
		})
	}
}

type purgeCountGetClient struct {
	*wtClient
	get func() (string, error)
}

func (c *purgeCountGetClient) Get(string) (string, error) { return c.get() }

func TestStartupPurgeInvalidCountSchedulesResync(t *testing.T) {
	opts := wtOptions()
	opts.MaxAttempts = 1
	e := newWtEnv(t, opts)
	e.w.canResync = true
	e.client.meta = map[string]string{}
	e.w.client = &purgeCountGetClient{wtClient: e.client, get: func() (string, error) { return "invalid", nil }}

	require.NoError(t, e.w.startupPurge())
	status := e.w.Status()
	assert.False(t, status.Healthy)
	assert.Equal(t, "unknown", status.ErrorClass)
	assert.Contains(t, status.LastError, "purge count")
	e.w.mtx.Lock()
	scheduled := e.w.needResync
	e.w.mtx.Unlock()
	assert.True(t, scheduled, "an invalid purge count exhausts retry as errDropped and requests repair")
}

func TestStartupPurgeInvalidCountSanitizesControlMarkers(t *testing.T) {
	for _, raw := range []string{"x PROXY_FENCED", "x PROXY_ENV_MISMATCH", "x OOM command not allowed", "x no permissions"} {
		t.Run(raw, func(t *testing.T) {
			opts := wtOptions()
			opts.MaxAttempts = 1
			e := newWtEnv(t, opts)
			e.w.canResync = true
			e.client.meta = map[string]string{}
			e.w.client = &purgeCountGetClient{wtClient: e.client, get: func() (string, error) { return raw, nil }}

			require.NoError(t, e.w.startupPurge())
			status := e.w.Status()
			assert.False(t, e.w.Dead(), "purge-count text must not fence or stop the writer")
			assert.Equal(t, "unknown", status.ErrorClass)
			assert.False(t, status.Healthy)
			assert.Zero(t, status.FailedRounds, "a local parse refusal is not a transient failed round")
			assert.NotContains(t, status.LastError, raw)
			assert.NotContains(t, e.log.errorText(), raw)
			assert.Contains(t, status.LastError, "reading the purge count")
		})
	}
}

func TestPurgeCountGetErrorIsRetried(t *testing.T) {
	opts := wtOptions()
	opts.MaxAttempts = 2
	e := newWtEnv(t, opts)
	var calls atomic.Int64
	e.w.client = &purgeCountGetClient{wtClient: e.client, get: func() (string, error) {
		if calls.Add(1) == 1 {
			return "", errors.New("temporary GET failure")
		}
		return "0", nil
	}}

	n, err := e.w.purgeLastCount()
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Equal(t, int64(2), calls.Load(), "only the external GET failure is retried")
}

func TestPurgeCountInvalidIsNotRetried(t *testing.T) {
	opts := wtOptions()
	opts.MaxAttempts = 2
	e := newWtEnv(t, opts)
	var calls atomic.Int64
	const raw = "corrupt-cursor"
	client := &purgeCountGetClient{wtClient: e.client, get: func() (string, error) {
		calls.Add(1)
		return raw, nil
	}}
	e.w.client = client
	n, err := e.w.purgeLastCount()
	require.ErrorIs(t, err, errDropped)
	require.ErrorIs(t, err, errPurgeCountInvalid)
	assert.Zero(t, n)
	assert.Equal(t, int64(1), calls.Load(), "a deterministic parse failure must not cause another GET")
	assert.NotContains(t, err.Error(), raw, "the corrupt value is never echoed")
	assert.True(t, e.w.Status().Healthy, "the getter has no status side effect; the purge loop records the error")

	client.get = func() (string, error) { calls.Add(1); return "1", nil }
	n, err = e.w.purgeLastCount()
	require.NoError(t, err)
	assert.Equal(t, int64(1), n, "a later successful purge uses its new count")
	assert.Equal(t, int64(2), calls.Load())
}

func TestStartupPurgeLogsPurgeInvalidTargetAndMember(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.meta = map[string]string{}
	e.client.purgeFail = func(int, wtCall) error {
		return fmt.Errorf("ERR user_script:12: %s member=%q", PurgeInvalidMarker, `bad "quoted" name`)
	}

	assert.NoError(t, e.w.startupPurge())
	assert.Len(t, e.client.purgeEvals(), 1, "a permanent startup refusal is not retried and stops before rule-based segments")
	assert.Contains(t, e.log.errorText(), "purging flags")
	assert.Contains(t, e.log.errorText(), `member="bad \"quoted\" name"`)
	assert.Contains(t, e.w.Status().LastError, "purging flags")
	assert.Contains(t, e.w.Status().LastError, `member="bad \"quoted\" name"`)
	assert.False(t, e.w.Status().Healthy, "a no-Source writer remains unhealthy after purge-invalid")
	assert.Equal(t, e.clock.Now().Add(slowResyncInterval), e.w.slowResyncAt, "purge-invalid arms bounded slow repair")
	assert.False(t, e.w.needResync, "purge-invalid does not request an immediate resync")
}

func TestPurgeInvalidSchedulesBoundedRepair(t *testing.T) {
	opts := wtOptions()
	opts.MaxAttempts = 1
	e := newWtEnv(t, opts)
	tick := e.manualTick()
	var passes atomic.Int64
	src := &wtSource{flags: wtFlags("a"), flagsCn: 7, onFlags: func() { passes.Add(1) }}
	e.client.purgeFail = func(int, wtCall) error {
		return fmt.Errorf("ERR user_script:12: %s member=%q", PurgeInvalidMarker, "broken")
	}
	require.NoError(t, e.w.Start(src))
	wtWaitUntil(t, "the initial purge-invalid refusal", func() bool {
		return passes.Load() == 1 && len(e.client.purgeEvals()) == 1 && !e.w.Status().Healthy
	})
	e.settleTicks(tick)
	require.Equal(t, int64(1), passes.Load(), "purge-invalid causes no immediate Source loop")
	require.Equal(t, e.clock.Now().Add(slowResyncInterval), e.w.slowResyncAt)

	e.clock.Add(slowResyncInterval)
	e.sendTick(tick)
	wtWaitUntil(t, "the timed Source reconstruction and purge recheck", func() bool {
		return passes.Load() == 2 && len(e.client.purgeEvals()) == 2
	})
	e.settleTicks(tick)
	assert.Equal(t, int64(2), passes.Load(), "one deadline runs exactly one repair")
	assert.Len(t, e.client.purgeEvals(), 2, "the repair rechecks purge once without a tight purge loop")
	assert.False(t, e.w.Status().Healthy, "a persistently refused purge keeps health degraded")

	e.client.purgeFail = nil
	e.clock.Add(slowResyncInterval)
	e.sendTick(tick)
	wtWaitUntil(t, "the successful purge recheck", func() bool { return passes.Load() == 3 && e.w.Status().Healthy })
	assert.Len(t, e.client.purgeEvals(), 4, "health clears only after both entity groups purge successfully")
}

func TestPurgeInvalidRepairRechecksOrphanBeforeClearingHealth(t *testing.T) {
	srv := ftStartRedis(t)
	log := &wtLogger{}
	opts := ftOpts()
	opts.MaxAttempts = 1
	w, keys, _ := ftWriter(t, srv, "ftpurgeinvalidorphan", opts, log)
	counter := &ftEvalCounter{Client: w.client}
	w.client = counter
	purges := func() int {
		counter.mu.Lock()
		defer counter.mu.Unlock()
		return counter.evals[PurgeScript]
	}
	clock := newWtClock()
	w.now = clock.Now
	tick := make(chan time.Time)
	w.tick = tick
	require.NoError(t, srv.admin.ZAdd(context.Background(), keys.FlagRemoved(), goredis.Z{Score: 0, Member: "orphan"}).Err())
	var passes atomic.Int64
	src := &wtSource{flags: wtFlags("a"), flagsCn: 7, onFlags: func() { passes.Add(1) }}
	require.NoError(t, w.Start(src))
	wtWaitUntil(t, "the initial real purge-invalid refusal", func() bool {
		return passes.Load() == 1 && purges() == 1 && !w.Status().Healthy
	})

	clock.Add(slowResyncInterval)
	select {
	case tick <- clock.Now():
	case <-time.After(5 * time.Second):
		t.Fatal("the writer did not take the repair tick")
	}
	wtWaitUntil(t, "the real orphan repair and purge recheck", func() bool {
		return passes.Load() == 2 && (purges() >= 2 || w.Status().Healthy)
	})
	for i := 0; i < 2; i++ {
		select {
		case tick <- clock.Now():
		case <-time.After(5 * time.Second):
			t.Fatal("the writer did not settle the repair ticks")
		}
	}
	assert.Equal(t, 2, purges(), "the repair must recheck the orphan instead of waiting an hour")
	assert.False(t, w.Status().Healthy, "the still-invalid orphan must keep the writer unhealthy")
}

func TestPurgeInvalidRepairKeepsInvalidSegmentNameDegraded(t *testing.T) {
	opts := wtOptions()
	opts.MaxAttempts = 1
	e := newWtEnv(t, opts)
	tick := e.manualTick()
	var passes atomic.Int64
	src := &wtSource{flags: wtFlags("a"), flagsCn: 7, onFlags: func() { passes.Add(1) }}
	e.client.purgeFail = func(int, wtCall) error {
		return fmt.Errorf("ERR user_script:12: %s member=%q", PurgeInvalidMarker, "broken")
	}
	require.NoError(t, e.w.Start(src))
	wtWaitUntil(t, "the initial purge-invalid refusal", func() bool {
		return passes.Load() == 1 && len(e.client.purgeEvals()) == 1 && !e.w.Status().Healthy
	})

	src.segs = []SegmentState{{Name: "bad*name", Active: wtKeyMap(wtKeysOf(2, "k"), 1), ChangeNumber: 1}}
	e.client.purgeFail = nil
	e.clock.Add(slowResyncInterval)
	e.sendTick(tick)
	wtWaitUntil(t, "the repair resync and successful purge recheck", func() bool {
		return passes.Load() == 2 && len(e.client.purgeEvals()) >= 3
	})
	e.settleTicks(tick)
	assert.False(t, e.w.Status().Healthy, "an invalid segment name seen by the repair keeps health degraded")
	e.w.mtx.Lock()
	assert.Equal(t, invalidSegmentNameReason, e.w.degradedReason)
	e.w.mtx.Unlock()

	src.segs = []SegmentState{{Name: "valid", Active: wtKeyMap(wtKeysOf(2, "v"), 2), ChangeNumber: 2}}
	e.w.RequestResync()
	wtWaitUntil(t, "the clean resync after the source is fixed", func() bool {
		return passes.Load() == 3 && e.w.Status().Healthy
	})
}

func TestPurgeInvalidStatusIgnoresHostileMemberText(t *testing.T) {
	for _, text := range []string{"ACL failure", "has no permissions", "OOM command not allowed"} {
		t.Run(text, func(t *testing.T) {
			e := newWtEnv(t, wtOptions())
			e.client.meta = map[string]string{}
			e.client.purgeFail = func(int, wtCall) error {
				return fmt.Errorf("ERR user_script:12: %s member=%q", PurgeInvalidMarker, text)
			}
			require.NoError(t, e.w.startupPurge())
			assert.Equal(t, "refused-entity", e.w.Status().ErrorClass, "quoted member text cannot select an admin error class")
		})
	}
}

// a purge refused with READONLY is logged once by enterReadOnly, not again by the purge handler
func TestStartupPurgeReadOnlyLogsOnce(t *testing.T) {
	c := &wtClient{}
	c.purgeFail = func(int, wtCall) error { return wtReadOnlyErr() }
	e, _ := wtResetFixture(t, c)
	c.meta = map[string]string{}
	assert.NoError(t, e.w.startupPurge())
	assert.Equal(t, 1, e.log.errorCount())
	assert.Contains(t, e.log.errorText(), "READONLY")
	assert.NotContains(t, e.log.errorText(), "purge stopped early")
}

// with the READONLY gate armed, the meta read is refused without a call and the purge adds no second Error
func TestStartupPurgeGatedMetaReadLogsNothingMore(t *testing.T) {
	c := &wtClient{}
	e, _ := wtResetFixture(t, c)
	c.meta = map[string]string{}
	_ = e.w.enterReadOnly("test", wtReadOnlyErr())
	require.Equal(t, 1, e.log.errorCount())
	assert.NoError(t, e.w.startupPurge())
	assert.Equal(t, 1, e.log.errorCount(), "the gated meta read does not log the same episode again")
}

// terminal fencing and a WRONGTYPE meta key take precedence over a stale READONLY message in Status
func TestStatusStaleReadOnlyDoesNotHideLaterFailure(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	_ = e.w.enterReadOnly("test", wtReadOnlyErr())
	require.Contains(t, e.w.Status().LastError, "READONLY")
	e.w.recordMetaWrongType(errors.New("WRONGTYPE boom"))
	assert.Contains(t, e.w.Status().LastError, "WRONGTYPE")
	assert.NotContains(t, e.w.Status().LastError, "READONLY")

	e2 := newWtEnv(t, wtOptions())
	_ = e2.w.enterReadOnly("test", wtReadOnlyErr())
	e2.w.enterFenced(errors.New("fenced boom"))
	assert.Contains(t, e2.w.Status().LastError, "fenced boom")
}

// a full PurgeBatch removal repeats the PurgeScript call until a short batch is removed
func TestStartupPurgeRepeatsWhileBatchIsFull(t *testing.T) {
	c := &wtClient{}
	c.purgeFail = func(n int, _ wtCall) error {
		c.mu.Lock()
		defer c.mu.Unlock()
		if n == 1 {
			c.meta[purgeLastField] = "2"
		}
		return nil
	}
	e, _ := wtResetFixture(t, c)
	c.meta = map[string]string{}
	e.w.opts.PurgeBatch = 2
	require.NoError(t, e.w.startupPurge())
	calls := c.purgeEvals()
	require.Len(t, calls, 3)
	for _, call := range calls {
		assert.Equal(t, int64(2), call.args[2])
	}
}

// errorText returns every Error message logged so far, joined by newlines
func (l *wtLogger) errorText() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.errors, "\n")
}

// wtPanicOnEval makes the first Eval panic, which kills the worker through recoverWorker
func wtPanicOnEval(e *wtEnv) {
	e.client.fail = func(int, wtCall) error { panic("status test panic") }
}

func TestStatusStaysDegradedAfterOverflowWithoutSource(t *testing.T) {
	opts := wtOptions()
	opts.MaxPendingChanges = 10
	e := newWtEnv(t, opts)
	e.w.PutSegment("A", wtKeysOf(6, "a"), nil, 1)
	e.w.PutSegment("B", wtKeysOf(6, "b"), nil, 2)

	st := e.w.Status()
	assert.False(t, st.Healthy, "an overflow with no Source to repair it is unhealthy")
	assert.Contains(t, st.LastError, "pending", "the reason names the overflow")

	require.NoError(t, e.w.Start(nil))
	wtWaitUntil(t, "the queued change is written", func() bool { return e.client.count() == 1 && e.w.Status().PendingChanges == 0 })

	st = e.w.Status()
	assert.False(t, st.Healthy, "a later successful Eval must not hide the lost changes")
	assert.NotEmpty(t, st.LastError)
}

func TestStatusHealthyAgainAfterCleanResync(t *testing.T) {
	opts := wtOptions()
	opts.MaxPendingChanges = 10
	e := newWtEnv(t, opts)
	e.w.PutSegment("A", wtKeysOf(6, "a"), nil, 1)
	e.w.PutSegment("B", wtKeysOf(6, "b"), nil, 2)
	assert.False(t, e.w.Status().Healthy, "unhealthy after the overflow")

	require.NoError(t, e.w.Start(&wtSource{}))
	wtWaitUntil(t, "the resync repairs the overflow", func() bool {
		st := e.w.Status()
		return st.Healthy && st.PendingChanges == 0
	})
	assert.Empty(t, e.w.Status().LastError)
}

func TestStatusUnhealthyAfterDropSurvivesNextSuccess(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.fail = func(n int, _ wtCall) error {
		if n <= 3 {
			return &net.OpError{Op: "dial", Err: errors.New("down")}
		}
		return nil
	}
	e.w.PutFlags(wtFlags("a"), nil, 1)
	require.NoError(t, e.w.Start(nil))
	wtWaitUntil(t, "the change is dropped", func() bool { return e.w.Status().DroppedChanges == 1 })
	e.w.PutFlags(wtFlags("b"), nil, 2)
	wtWaitUntil(t, "the next change is written", func() bool { return e.client.count() == 4 && e.w.Status().PendingChanges == 0 })
	assert.False(t, e.w.Status().Healthy, "the dropped change is still missing from Redis, no resync ran")
}

func TestDroppedChangesCountsOverflow(t *testing.T) {
	opts := wtOptions()
	opts.MaxPendingChanges = 10
	e := newWtEnv(t, opts)
	e.w.PutSegment("A", wtKeysOf(6, "a"), nil, 1)
	e.w.PutSegment("B", wtKeysOf(6, "b"), nil, 2)
	assert.Equal(t, int64(1), e.w.Status().DroppedChanges, "the queued change A was dropped by the overflow")
}

func TestDroppedChangesCountsRetryExhaustion(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.fail = func(int, wtCall) error { return &net.OpError{Op: "dial", Err: errors.New("down")} }
	e.w.PutFlags(wtFlags("a"), nil, 1)
	require.NoError(t, e.w.Start(nil))
	wtWaitUntil(t, "the change is dropped", func() bool { return e.w.Status().FailedRounds == 1 })
	assert.Equal(t, int64(1), e.w.Status().DroppedChanges)
}

func TestDroppedChangesNotCountedForResyncDrop(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.fail = func(int, wtCall) error { return &net.OpError{Op: "dial", Err: errors.New("down")} }
	require.NoError(t, e.w.Start(&wtSource{flags: wtFlags("a"), flagsCn: 1}))
	wtWaitUntil(t, "the resync drops", func() bool { return e.w.Status().FailedRounds >= 1 })
	assert.Equal(t, int64(0), e.w.Status().DroppedChanges, "a resync pass holds no queued change, so nothing is counted")
}

func TestStopCountsDroppedChangesAndLogsError(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.w.PutSegment("s1", []string{"m"}, nil, 1)
	e.w.PutSegment("s2", []string{"m"}, nil, 1)
	e.w.Stop()

	assert.Equal(t, int64(2), e.w.Status().DroppedChanges)
	assert.Contains(t, e.log.errorText(), "2 queued changes dropped")
}

func TestStopWithoutDropsLogsInfo(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	require.NoError(t, e.w.Start(nil))
	e.w.Stop()
	assert.Zero(t, e.log.errorCount())
	assert.Contains(t, e.log.infoText(), "0 queued changes dropped")
}

func TestStopCountsDroppedChangesOnEnterMismatch(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.w.PutSegment("s1", []string{"m"}, nil, 1)
	e.w.PutSegment("s2", []string{"m"}, nil, 1)
	e.w.enterMismatch()
	assert.Equal(t, int64(2), e.w.Status().DroppedChanges)
}

func TestDeadWorkerRefusalsAreCountedAndLoggedOnce(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	wtPanicOnEval(e)
	require.NoError(t, e.w.Start(nil))
	e.w.PutFlags(wtFlags("a"), nil, 1)
	wtWithinDeadline(t, "the worker to exit", e.w.done, 5*time.Second)
	before := e.log.errorCount()

	e.w.PutFlags(wtFlags("b"), nil, 2)
	e.w.PutSegment("s", []string{"k"}, nil, 3)
	e.w.PutRuleBasedSegments(nil, nil, 4)

	assert.Equal(t, int64(3), e.w.Status().RefusedChanges)
	assert.Equal(t, before+1, e.log.errorCount(), "the first refusal logs one Error line, the others stay at debug")
	assert.Contains(t, e.log.errors[before], "worker")
}

func TestRecoverWorkerClearsQueueAndPendingWork(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	wtPanicOnEval(e)
	e.w.PutFlags(wtFlags("a"), nil, 1)
	e.w.PutSegment("s", []string{"k"}, nil, 2)
	require.NoError(t, e.w.Start(&wtSource{}))
	wtWithinDeadline(t, "the worker to exit", e.w.done, 5*time.Second)

	st := e.w.Status()
	assert.Zero(t, st.PendingChanges, "a dead worker holds no pending change")
	assert.Zero(t, st.LagMs, "a dead worker reports no lag")
	assert.Equal(t, int64(2), st.DroppedChanges, "the in-flight change and the queued one are counted")
	e.w.mtx.Lock()
	needResync, since := e.w.needResync, e.w.resyncSince
	e.w.mtx.Unlock()
	assert.False(t, needResync)
	assert.True(t, since.IsZero())
}

func TestRequestResyncAfterPanicSchedulesNothing(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	wtPanicOnEval(e)
	require.NoError(t, e.w.Start(&wtSource{}))
	e.w.PutFlags(wtFlags("a"), nil, 1)
	wtWithinDeadline(t, "the worker to exit", e.w.done, 5*time.Second)

	e.w.RequestResync()
	e.w.scheduleRefusedResync()

	e.w.mtx.Lock()
	needResync := e.w.needResync
	e.w.mtx.Unlock()
	assert.False(t, needResync, "no resync is scheduled for a dead worker")
	assert.Zero(t, e.w.Status().LagMs)
	assert.Zero(t, e.w.Status().Resyncs)
}

func TestPanicStaysUnhealthyWithReason(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	wtPanicOnEval(e)
	require.NoError(t, e.w.Start(nil))
	e.w.PutFlags(wtFlags("a"), nil, 1)
	wtWithinDeadline(t, "the worker to exit", e.w.done, 5*time.Second)
	st := e.w.Status()
	assert.False(t, st.Healthy)
	assert.Contains(t, st.LastError, "panic")
}

func TestPutAfterStopLogsErrorOnce(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	require.NoError(t, e.w.Start(nil))
	e.w.Stop()
	e.w.PutFlags(wtFlags("a"), nil, 1)
	e.w.PutFlags(wtFlags("b"), nil, 2)
	assert.Equal(t, 1, strings.Count(e.log.errorText(), wtRefusedAfterStop))
	assert.Equal(t, int64(2), e.w.Status().DroppedChanges)
}

func TestPermanentChunkRefusalIsBounded(t *testing.T) {
	opts := wtOptions()
	opts.ChunkSize = 50
	e := newWtEnv(t, opts)
	e.client.fail = func(int, wtCall) error {
		return errors.New("WRONGTYPE Operation against a key holding the wrong kind of value")
	}
	names := wtKeysOf(40, "f")
	e.w.PutFlags(wtFlags(names...), nil, 9)
	require.NoError(t, e.w.Start(nil))
	wtWaitUntil(t, "the chunk is refused", func() bool { return e.w.Status().RejectedChanges >= 40 && e.w.Status().PendingChanges == 0 })
	e.stop()

	// the probe is one call, then the chunk and at most maxConsecutiveRefusals single-entity calls
	assert.LessOrEqual(t, e.client.count(), 1+1+maxConsecutiveRefusals, "isolation stops after the cap")
	text := e.log.errorText()
	assert.Contains(t, text, "WRONGTYPE", "the Redis text is logged")
	assert.Contains(t, text, "consecutive", "the cap is reported")
	assert.Less(t, e.log.errorCount(), 15, "not one Error line per entity")
	e.w.mtx.Lock()
	whole := e.w.freezeOf(e.w.keys.FlagCursorField()).whole
	e.w.mtx.Unlock()
	assert.True(t, whole, "the group is frozen so the cursor does not pass the skipped data")
}

// wtNopermZadd is the reply of a user that may EVAL but not ZADD
const wtNopermZadd = "ERR ACL failure in script: User nozadd has no permissions to run the 'zadd' command script: abc, on @user_script:65."

func wtRefusedSegmentRun(t *testing.T, chunks int) *wtEnv {
	t.Helper()
	opts := wtOptions()
	opts.ChunkSize = 10
	e := newWtEnv(t, opts)
	e.client.fail = func(int, wtCall) error { return errors.New(wtNopermZadd) }
	members := wtKeysOf(chunks*opts.ChunkSize, "m")
	e.w.PutSegment("big", members, nil, 3)
	require.NoError(t, e.w.Start(nil))
	wtWaitUntil(t, "the segment is refused", func() bool {
		st := e.w.Status()
		return st.RejectedChanges >= int64(len(members)) && st.PendingChanges == 0
	})
	e.stop()
	return e
}

func TestPermanentRefusalLogVolumeIsBoundedBySegmentSize(t *testing.T) {
	var lines, calls []int
	for _, chunks := range []int{4, 12, 100} {
		e := wtRefusedSegmentRun(t, chunks)
		text := e.log.errorText()
		assert.Contains(t, text, "nozadd", "the Redis text is logged (%d chunks)", chunks)
		st := e.w.Status()
		assert.False(t, st.Healthy, "stays unhealthy (%d chunks)", chunks)
		assert.Equal(t, int64(chunks*10), st.RejectedChanges, "every key not written is counted (%d chunks)", chunks)
		assert.Zero(t, st.DroppedChanges, "a permanent refusal is not a transient drop (%d chunks)", chunks)
		lines = append(lines, e.log.errorCount())
		calls = append(calls, e.client.count())
		t.Logf("%d chunks: %d Error lines, %d Eval calls", chunks, e.log.errorCount(), e.client.count())
		// at most one line per refused chunk, plus the summary and the skipped-data line
		assert.LessOrEqual(t, e.log.errorCount(), min(chunks, maxConsecutiveRefusals)+2, "%d chunks", chunks)
	}
	assert.Equal(t, lines[1], lines[2], "the line count does not grow with the segment size")
	assert.Equal(t, calls[1], calls[2], "the Eval calls do not grow with the segment size")
}

func TestPermanentRefusalSummaryCarriesCounts(t *testing.T) {
	e := wtRefusedSegmentRun(t, 12)
	text := e.log.errorText()
	assert.Contains(t, text, "5 consecutive refused chunks")
	assert.Contains(t, text, "120 keys not written")
	assert.Contains(t, text, "nozadd")
	e.w.mtx.Lock()
	whole := e.w.freezeOf(e.w.keys.SegmentCursorField("big")).whole
	e.w.mtx.Unlock()
	assert.True(t, whole, "the segment stays frozen so the cursor does not pass the skipped data")
}

func TestCursorOnlyRefusalIsLoggedAndFreezes(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.fail = func(int, wtCall) error { return errors.New("PROXY_BAD_ARGS cursor") }
	field := e.w.keys.FlagCursorField()
	refused, err := e.w.writeEntities("flag write", FlagScript, e.w.keys.FlagScriptKeys(), field, nil, 5, nil)
	require.NoError(t, err)
	assert.True(t, refused)
	assert.Contains(t, e.log.errorText(), "PROXY_BAD_ARGS", "the refusal of the cursor-only call is logged with the Redis text")
	assert.True(t, e.w.freezeOf(field).whole)
	assert.True(t, e.w.skipsSeen)
}

func TestExhaustedRetriesWhileStoppingContinueUntilDeadline(t *testing.T) {
	opts := wtOptions()
	opts.StopTimeoutMs = 10000
	e := newWtEnv(t, opts)
	stopStarted := make(chan struct{})
	e.client.fail = func(n int, _ wtCall) error {
		if n <= 3 {
			if n == 3 {
				go e.w.Stop()
				wtWithinDeadline(t, "stop requested", stopStarted, 5*time.Second)
			}
			return &net.OpError{Op: "dial", Err: errors.New("down")}
		}
		return nil
	}
	go func() {
		wtWaitUntil(t, "stop requested", e.w.stopped)
		close(stopStarted)
	}()
	e.w.PutSegment("s1", []string{"m"}, nil, 1)
	e.w.PutSegment("s2", []string{"m"}, nil, 1)
	require.NoError(t, e.w.Start(nil))
	wtWaitUntil(t, "the second change is written", func() bool { return e.client.count() == 4 })
	e.stop()

	assert.Equal(t, int64(1), e.w.Status().DroppedChanges, "only s1 is lost, s2 was served within the drain time")
	assert.Contains(t, e.log.errorText(), "dropped after 3 attempts")
}

func TestClassifyNopermAndDisabledEvalArePermanent(t *testing.T) {
	for _, msg := range []string{
		"NOPERM this user has no permissions to run the 'eval' command",
		"ERR unknown command 'EVAL', with args beginning with:",
		"ERR EVAL is disabled",
	} {
		assert.Equal(t, errPermanent, classify(errors.New(msg)), msg)
	}
	assert.Equal(t, errTransient, classify(errors.New("NOAUTH Authentication required")), "NOAUTH stays transient")
}

func TestResyncDropsAreCapped(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.fail = func(n int, _ wtCall) error {
		if n == 1 {
			return nil // the probe
		}
		return &net.OpError{Op: "dial", Err: errors.New("down")}
	}
	require.NoError(t, e.w.Start(&wtSource{flags: wtFlags("a"), flagsCn: 1}))
	wtWaitUntil(t, "the cap is reached", func() bool { return strings.Contains(e.log.errorText(), "retrying only every") })
	before := e.client.count()
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, before, e.client.count(), "no further fast resync after the cap, only the slow one")
	assert.Positive(t, e.w.Status().LagMs, "the lag clock keeps running while Redis is behind")
	assert.False(t, e.w.Status().Healthy)
}

func TestSecondStartDoesNotProbeRedis(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	require.NoError(t, e.w.Start(nil))
	before := e.client.count()
	require.NoError(t, e.w.Start(nil))
	assert.Equal(t, before, e.client.count(), "the second Start returns before touching Redis")
}

// The tests below run against their own redis-server on a free port (never 6379): CLIENT PAUSE, ACL and wrong-typed keys
// change server state. They skip locally when redis-server is not on PATH; CI and PURGE_OOM_TEST=1 require it.

type ftServer struct {
	port     int
	admin    *goredis.Client
	attempts int
}

func ftStartRedis(t *testing.T) *ftServer {
	t.Helper()
	return ftStartRedisWithFirstBind(t, nil)
}

func ftStartRedisWithFirstBind(t *testing.T, firstBind func(int) func() error) *ftServer {
	t.Helper()
	bin, err := exec.LookPath("redis-server")
	if err != nil {
		if os.Getenv("PURGE_OOM_TEST") == "1" || testenv.CIEnabled(os.Getenv("CI")) {
			require.NoError(t, err, "redis-server is required in CI and by the isolated test runner")
		}
		t.Skip("redis-server is not on PATH; skipping private Redis tests")
	}
	const maxAttempts = 3
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		port := listener.Addr().(*net.TCPAddr).Port
		require.NoError(t, listener.Close())
		require.NotEqual(t, 6379, port)
		require.NotEqual(t, 6390, port)
		var releaseCollision func() error
		if attempt == 1 && firstBind != nil {
			releaseCollision = firstBind(port)
		}

		cmd := exec.Command(bin, "--port", strconv.Itoa(port), "--bind", "127.0.0.1", "--save", "", "--appendonly", "no", "--dir", t.TempDir())
		if err := cmd.Start(); err != nil {
			if releaseCollision != nil {
				require.NoError(t, releaseCollision())
			}
			if attempt == maxAttempts {
				require.NoError(t, err, "start private redis-server")
			}
			continue
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		reaped := false
		t.Cleanup(func() {
			if reaped {
				return
			}
			// G-1: process cleanup is best-effort because teardown cannot recover from kill or wait failures.
			_ = cmd.Process.Kill()
			<-done
		})
		admin := goredis.NewClient(&goredis.Options{
			Addr:         fmt.Sprintf("127.0.0.1:%d", port),
			MaxRetries:   -1,
			DialTimeout:  100 * time.Millisecond,
			ReadTimeout:  30 * time.Second,
			WriteTimeout: 30 * time.Second,
		})
		ready := false
		var pingErr error
		deadline := time.Now().Add(time.Second)
		for !ready && !reaped && time.Now().Before(deadline) {
			select {
			case <-done:
				reaped = true
				continue
			default:
			}
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			pingErr = admin.Ping(ctx).Err()
			cancel()
			ready = pingErr == nil
			if !ready {
				time.Sleep(20 * time.Millisecond)
			}
		}
		if releaseCollision != nil {
			require.NoError(t, releaseCollision())
		}
		if ready {
			// G-1: admin cleanup is best-effort because teardown cannot recover from a close failure.
			t.Cleanup(func() { _ = admin.Close() })
			return &ftServer{port: port, admin: admin, attempts: attempt}
		}
		// G-1: closing a failed startup client is best-effort; the startup failure remains the actionable error.
		_ = admin.Close()
		if !reaped {
			// G-1: failed-attempt cleanup is best-effort because teardown cannot recover from a kill failure.
			_ = cmd.Process.Kill()
			<-done
			reaped = true
		}
		if attempt == maxAttempts {
			require.FailNow(t, "private redis-server did not start", "last ping error: %v", pingErr)
		}
	}
	return nil
}

// runTestWithEnv re-runs the named test in a child process. The overrides apply only to the child's cmd.Env, so the
// parent's environment is never mutated. An empty value still overrides an inherited key.
func runTestWithEnv(t *testing.T, name string, env map[string]string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	merged := map[string]string{}
	for _, kv := range os.Environ() {
		key, value, _ := strings.Cut(kv, "=")
		merged[key] = value
	}
	for key, value := range env {
		merged[key] = value
	}
	childEnv := make([]string, 0, len(merged))
	for key, value := range merged {
		childEnv = append(childEnv, key+"="+value)
	}
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.v", "-test.run=^"+name+"$")
	cmd.Env = childEnv
	output, err := cmd.CombinedOutput()
	return string(output), err
}

func TestRunTestWithEnvLeavesParentEnvUnchanged(t *testing.T) {
	t.Setenv("PATH", "/parent-path-sentinel")
	t.Setenv("CI", "parent-ci-sentinel")
	wantPath, wantCI := os.Getenv("PATH"), os.Getenv("CI")
	_, _ = runTestWithEnv(t, "TestRunTestWithEnvNoSuchChildTest", map[string]string{"PATH": "", "CI": ""})
	assert.Equal(t, wantPath, os.Getenv("PATH"))
	assert.Equal(t, wantCI, os.Getenv("CI"))
}

func TestPrivateRedisMissingBinaryPolicy(t *testing.T) {
	if os.Getenv("SPLIT_TEST_PRIVATE_REDIS_MISSING_BINARY") == "1" {
		ftStartRedis(t)
		return
	}
	for _, tc := range []struct {
		name     string
		ci       string
		isolated string
		wantSkip bool
	}{
		{name: "local skip", wantSkip: true},
		{name: "CI requires binary", ci: "1"},
		{name: "isolated runner requires binary", isolated: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output, err := runTestWithEnv(t, "TestPrivateRedisMissingBinaryPolicy", map[string]string{
				"SPLIT_TEST_PRIVATE_REDIS_MISSING_BINARY": "1",
				"PATH":           "",
				"CI":             tc.ci,
				"PURGE_OOM_TEST": tc.isolated,
			})
			if tc.wantSkip {
				require.NoError(t, err, output)
				assert.Contains(t, output, "--- SKIP: TestPrivateRedisMissingBinaryPolicy")
				return
			}
			require.Error(t, err, output)
			assert.Contains(t, output, "redis-server is required")
		})
	}
}

func TestPrivateRedisRetriesFirstBindCollision(t *testing.T) {
	firstPort := 0
	srv := ftStartRedisWithFirstBind(t, func(port int) func() error {
		firstPort = port
		listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		require.NoError(t, err)
		return listener.Close
	})
	assert.Equal(t, 2, srv.attempts)
	assert.NotEqual(t, firstPort, srv.port)
	require.NoError(t, srv.admin.Ping(context.Background()).Err())
}

func (s *ftServer) cfg(prefix string) *config.RedisConfig {
	// MaxRetries -1 turns off the go-redis internal retries so the Writer's own retry policy is what is observed. The
	// timeouts are whole seconds (the config unit), so the call timeout is 1 s.
	return &config.RedisConfig{Host: "127.0.0.1", Port: s.port, Network: "tcp", Prefix: prefix, DialTimeout: 1, ReadTimeout: 1, WriteTimeout: 1, MaxRetries: -1}
}

func (s *ftServer) evalCalls(t *testing.T) int64 {
	t.Helper()
	info, err := s.admin.Info(context.Background(), "commandstats").Result()
	require.NoError(t, err)
	var total int64
	for _, line := range strings.Split(info, "\n") {
		for _, name := range []string{"cmdstat_eval:", "cmdstat_evalsha:"} {
			if rest, ok := strings.CutPrefix(strings.TrimSpace(line), name); ok {
				// calls=12,usec=...
				first := strings.SplitN(rest, ",", 2)[0]
				n, err := strconv.ParseInt(strings.TrimPrefix(first, "calls="), 10, 64)
				require.NoError(t, err)
				total += n
			}
		}
	}
	return total
}

// ftSource is a mutable local state the writer resyncs from.
type ftSource struct {
	mu       sync.Mutex
	flags    []dtos.SplitDTO
	flagsCn  int64
	segs     []SegmentState
	passes   atomic.Int64
	flagCall atomic.Int64
}

func (s *ftSource) Flags() ([]dtos.SplitDTO, int64, error) {
	s.flagCall.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]dtos.SplitDTO(nil), s.flags...), s.flagsCn, nil
}
func (s *ftSource) RuleBasedSegments() ([]dtos.RuleBasedSegmentDTO, int64, error) {
	return nil, -1, nil
}
func (s *ftSource) Segments(visit func(SegmentState) error) error {
	s.mu.Lock()
	segs := append([]SegmentState(nil), s.segs...)
	s.mu.Unlock()
	for _, seg := range segs {
		if err := visit(seg); err != nil {
			return err
		}
	}
	s.passes.Add(1)
	return nil
}

func ftSeg(name string, from, to int, cn int64) SegmentState {
	a := map[string]int64{}
	for i := from; i < to; i++ {
		a[fmt.Sprintf("%s-k%05d", name, i)] = cn
	}
	return SegmentState{Name: name, Active: a, Removed: map[string]int64{}, ChangeNumber: cn}
}

// ftPurgeObserver signals after the two purge-count reads for the empty flag and RBS indexes in the pause test.
type ftPurgeObserver struct {
	Client
	reads atomic.Int32
	done  chan struct{}
}

func (o *ftPurgeObserver) Get(key string) (string, error) {
	value, err := o.Client.Get(key)
	if o.reads.Add(1) == 2 {
		close(o.done)
	}
	return value, err
}

func ftOpts() Options {
	o := DefaultOptions()
	o.BackoffMaxWait = 200 * time.Millisecond
	o.Owner = testOwner
	o.Token = testToken
	return o
}

// ftSeedLease makes the lease owned by testOwner at testToken, the way a writer holding the lease would. It sets only the
// lease key and the meta fence field, so the fingerprint and the other meta fields are left alone.
func ftSeedLease(t *testing.T, srv *ftServer, keys Keys) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, srv.admin.Set(ctx, keys.Lease(), testOwner, 0).Err())
	require.NoError(t, srv.admin.HSet(ctx, keys.Meta(), "fence", testToken).Err())
}

func ftWriter(t *testing.T, srv *ftServer, prefix string, opts Options, log *wtLogger) (*Writer, Keys, *config.RedisConfig) {
	t.Helper()
	cfg := srv.cfg(prefix)
	client, err := commonsredis.NewRedisClient(cfg, log)
	require.NoError(t, err)
	keys, err := NewKeys(client.Prefix(), "ft-key", "")
	require.NoError(t, err)
	ftSeedLease(t, srv, keys)
	w, err := NewWriter(withScores(client), keys, wtFingerprint, opts, log)
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	return w, keys, cfg
}

func ftEventually(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		require.True(t, time.Now().Before(deadline), "timed out waiting for: %s", what)
		time.Sleep(20 * time.Millisecond)
	}
}

func (l *wtLogger) ftErrors() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.errors...)
}

// (1) CLIENT PAUSE longer than the writer's call timeout while it writes.
func TestWriterClientPauseDropsThenRecovers(t *testing.T) {
	srv := ftStartRedis(t)
	log := &wtLogger{}
	w, _, _ := ftWriter(t, srv, "ftpause", ftOpts(), log)
	purgeObserver := &ftPurgeObserver{Client: w.client, done: make(chan struct{})}
	w.client = purgeObserver

	const segCount, keysPer = 5, 3000
	src := &ftSource{flagsCn: 1}
	var names []string
	for j := 0; j < segCount; j++ {
		names = append(names, fmt.Sprintf("seg%d", j))
		src.segs = append(src.segs, ftSeg(names[j], 0, keysPer, 1))
	}
	src.flags = []dtos.SplitDTO{wtFlag("f1", 1, "ACTIVE")}
	require.NoError(t, w.Start(src))
	ftEventually(t, "initial resync", 15*time.Second, func() bool {
		s := w.Status()
		return src.passes.Load() >= 1 && s.Healthy && s.PendingChanges == 0
	})
	select {
	case <-purgeObserver.done:
	case <-time.After(5 * time.Second):
		t.Fatal("startup purge did not complete")
	}
	require.Zero(t, w.Status().DroppedChanges)
	baseErrors := len(log.ftErrors())

	// pause 6 s with a 1 s call timeout and 3 attempts per call: the first change alone cannot get through
	pause := 6 * time.Second
	require.NoError(t, srv.admin.Do(context.Background(), "CLIENT", "PAUSE", strconv.Itoa(int(pause.Milliseconds())), "ALL").Err())
	pausedAt := time.Now()
	src.mu.Lock()
	src.flagsCn = 2
	src.flags = []dtos.SplitDTO{wtFlag("f1", 2, "ACTIVE")}
	for j := range src.segs {
		src.segs[j] = ftSeg(names[j], 0, 2*keysPer, 2)
	}
	src.mu.Unlock()
	for j := 0; j < segCount; j++ {
		add := make([]string, 0, keysPer)
		for i := keysPer; i < 2*keysPer; i++ {
			add = append(add, fmt.Sprintf("%s-k%05d", names[j], i))
		}
		w.PutSegment(names[j], add, nil, 2)
	}
	w.PutFlags([]dtos.SplitDTO{wtFlag("f1", 2, "ACTIVE")}, nil, 2)

	var sawUnhealthy bool
	var passesAtDrop int64
	var stickyViolations, samples int
	var maxErrs int
	deadline := time.Now().Add(25 * time.Second)
	for {
		require.True(t, time.Now().Before(deadline), "no clean resync within 25 s; status=%+v", w.Status())
		s := w.Status()
		samples++
		if n := len(log.ftErrors()) - baseErrors; n > maxErrs {
			maxErrs = n
		}
		if !sawUnhealthy && !s.Healthy {
			passesAtDrop = src.passes.Load()
			sawUnhealthy = true
		}
		if sawUnhealthy && s.Healthy && src.passes.Load() == passesAtDrop {
			stickyViolations++
		}
		if sawUnhealthy && s.Healthy && s.PendingChanges == 0 && src.passes.Load() > passesAtDrop && time.Since(pausedAt) > pause {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	status := w.Status()
	errLines := log.ftErrors()[baseErrors:]
	t.Logf("pause=%s recovered after %s samples=%d status=%+v error_lines=%d", pause, time.Since(pausedAt).Round(time.Millisecond), samples, status, len(errLines))
	for i, l := range errLines {
		if i < 6 {
			t.Logf("error[%d]: %.220s", i, l)
		}
	}
	assert.True(t, sawUnhealthy, "status never turned unhealthy during the pause")
	assert.Zero(t, stickyViolations, "Healthy turned true before a clean resync completed")
	assert.GreaterOrEqual(t, status.DroppedChanges, int64(1), "a change must have been dropped and accounted")
	assert.LessOrEqual(t, status.DroppedChanges, int64(segCount+1))
	// bounded logs: far fewer error lines than the %d keys that were in flight, and no line dumps entity names
	assert.LessOrEqual(t, len(errLines), 30, "error log flood")
	for _, l := range errLines {
		assert.Less(t, len(l), 1500, "an error line is suspiciously long: %.200s", l)
	}

	// consistency restored: the cursors and the member counts in Redis equal the source
	ctx := context.Background()
	keys, err := NewKeys(w.client.Prefix(), "ft-key", "")
	require.NoError(t, err)
	meta := keys.Meta()
	flagCursor, err := srv.admin.HGet(ctx, meta, keys.FlagCursorField()).Result()
	require.NoError(t, err)
	assert.Equal(t, "2", flagCursor)
	for _, n := range names {
		cursor, err := srv.admin.HGet(ctx, meta, keys.SegmentCursorField(n)).Result()
		require.NoError(t, err)
		assert.Equal(t, "2", cursor, n)
		card, err := srv.admin.ZCard(ctx, keys.SegmentActive(n)).Result()
		require.NoError(t, err)
		assert.Equal(t, int64(2*keysPer), card, n)
	}
}

// (2) ACL: a user that may not run scripts, then a user that may run them but not ZADD.
func TestWriterAclRefusalIsPermanentAndBounded(t *testing.T) {
	srv := ftStartRedis(t)
	ctx := context.Background()
	require.NoError(t, srv.admin.Do(ctx, "ACL", "SETUSER", "noeval", "on", ">pw", "~*", "&*", "+@all", "-eval", "-evalsha", "-script", "-fcall").Err())
	require.NoError(t, srv.admin.Do(ctx, "ACL", "SETUSER", "nozadd", "on", ">pw", "~*", "&*", "+@all", "-zadd").Err())

	t.Run("no EVAL permission", func(t *testing.T) {
		log := &wtLogger{}
		cfg := srv.cfg("ftnoeval")
		cfg.Username, cfg.Password = "noeval", "pw"
		client, err := commonsredis.NewRedisClient(cfg, log)
		require.NoError(t, err)
		keys, err := NewKeys(client.Prefix(), "ft-key", "")
		require.NoError(t, err)
		w, err := NewWriter(withScores(client), keys, wtFingerprint, ftOpts(), log)
		require.NoError(t, err)
		t.Cleanup(w.Stop)
		before := srv.evalCalls(t)
		err = w.Start(nil)
		t.Logf("Start error: %v", err)
		require.Error(t, err, "the start probe must be rejected")
		assert.Contains(t, err.Error(), "NOPERM")
		// Start wraps the probe rejection in a fatal InitError (fail fast at boot); the permanent class applies to the worker path
		var initErr *common.InitializationError
		t.Logf("Start error is a common.InitializationError: %v", errors.As(err, &initErr))
		assert.Equal(t, errPermanent, classify(errors.New("NOPERM User noeval has no permissions to run the 'eval' command")))
		time.Sleep(1500 * time.Millisecond)
		// denied commands never reach EVAL stats, so the check is on the writer side: no worker, no logs
		assert.LessOrEqual(t, len(log.ftErrors()), 2)
		assert.Equal(t, before, srv.evalCalls(t))
	})

	t.Run("EVAL allowed but ZADD denied", func(t *testing.T) {
		log := &wtLogger{}
		cfg := srv.cfg("ftnozadd")
		cfg.Username, cfg.Password = "nozadd", "pw"
		client, err := commonsredis.NewRedisClient(cfg, log)
		require.NoError(t, err)
		keys, err := NewKeys(client.Prefix(), "ft-key", "")
		require.NoError(t, err)
		ftSeedLease(t, srv, keys)
		w, err := NewWriter(withScores(client), keys, wtFingerprint, ftOpts(), log)
		require.NoError(t, err)
		t.Cleanup(w.Stop)
		err = w.Start(nil)
		t.Logf("Start error: %v", err)
		if err != nil {
			// the probe may need ZADD; then it is rejected as permanent at start, which is also acceptable
			assert.Equal(t, errPermanent, classify(err))
			return
		}
		before := srv.evalCalls(t)
		big := make([]string, 12000)
		for i := range big {
			big[i] = fmt.Sprintf("k%05d", i)
		}
		w.PutSegment("s1", big, nil, 1)
		w.PutFlags([]dtos.SplitDTO{wtFlag("f1", 1, "ACTIVE")}, nil, 1)
		ftEventually(t, "queue drained", 10*time.Second, func() bool { return w.Status().PendingChanges == 0 })
		afterWrite := srv.evalCalls(t)
		time.Sleep(2 * time.Second)
		idle := srv.evalCalls(t)
		s := w.Status()
		errLines := log.ftErrors()
		t.Logf("status=%+v eval_calls_for_write=%d eval_calls_idle_2s=%d error_lines=%d", s, afterWrite-before, idle-afterWrite, len(errLines))
		for i, l := range errLines {
			if i < 4 {
				t.Logf("error[%d]: %.260s", i, l)
			}
		}
		assert.False(t, s.Healthy)
		assert.Contains(t, s.LastError, "user_script")
		assert.Equal(t, errPermanent, classify(errors.New(s.LastError)))
		assert.Zero(t, idle-afterWrite, "hot loop: Eval calls while idle")
		assert.LessOrEqual(t, afterWrite-before, int64(60), "bounded Eval calls for 12001 keys, independent of the segment size")
		// 12000 keys = 12 chunks of 1000 (plus the flag): the log is allowed to grow per chunk, never per key
		assert.LessOrEqual(t, len(errLines), 12, "error log flood: bounded, not O(chunks)")
		assert.Zero(t, s.DroppedChanges, "a permanent refusal is not a transient drop")
	})
}

// (3) a key of the wrong type where the script expects a hash or a sorted set.
func TestWriterWrongTypeKeyIsPermanentAndBounded(t *testing.T) {
	srv := ftStartRedis(t)
	log := &wtLogger{}
	w, keys, cfg := ftWriter(t, srv, "ftwt", ftOpts(), log)
	ctx := context.Background()
	require.NoError(t, w.Start(nil))
	w.PutFlags([]dtos.SplitDTO{wtFlag("f1", 1, "ACTIVE")}, nil, 1)
	w.PutSegment("s1", []string{"a", "b"}, nil, 1)
	ftEventually(t, "initial write", 10*time.Second, func() bool { s := w.Status(); return s.Healthy && s.PendingChanges == 0 && s.LastSuccessUnixMs > 0 })

	// strings where a hash (flag data) and a sorted set (segment active) are expected
	require.NoError(t, srv.admin.Del(ctx, keys.FlagData(), keys.SegmentActive("s1")).Err())
	require.NoError(t, srv.admin.Set(ctx, keys.FlagData(), "not-a-hash", 0).Err())
	require.NoError(t, srv.admin.Set(ctx, keys.SegmentActive("s1"), "not-a-zset", 0).Err())
	before := srv.evalCalls(t)
	w.PutFlags([]dtos.SplitDTO{wtFlag("f1", 2, "ACTIVE")}, nil, 2)
	w.PutSegment("s1", []string{"c", "d"}, nil, 2)
	ftEventually(t, "queue drained", 10*time.Second, func() bool { return w.Status().PendingChanges == 0 })
	afterWrite := srv.evalCalls(t)
	time.Sleep(1500 * time.Millisecond)
	idle := srv.evalCalls(t)
	s := w.Status()
	errLines := log.ftErrors()
	t.Logf("status=%+v eval_calls=%d idle_calls=%d error_lines=%d", s, afterWrite-before, idle-afterWrite, len(errLines))
	for i, l := range errLines {
		if i < 4 {
			t.Logf("error[%d]: %.260s", i, l)
		}
	}
	assert.False(t, s.Healthy)
	assert.Contains(t, s.LastError, DataWrongTypeMarker)
	assert.Equal(t, errPermanent, classify(errors.New(s.LastError)))
	assert.Equal(t, "PROXY_DATA_WRONGTYPE", DataWrongTypeMarker)
	assert.Zero(t, idle-afterWrite, "hot loop")
	assert.Zero(t, s.DroppedChanges, "permanent class, not a transient drop")
	assert.Greater(t, s.RefusedChanges+s.RejectedChanges, int64(0))
	assert.LessOrEqual(t, len(errLines), 20)
	joined := strings.Join(errLines, "\n")
	assert.Contains(t, joined, DataWrongTypeMarker)
	_ = cfg
}

// TestStartLogsRecentNamespaceWriteAtDebug covers PR review comment 5: a shared namespace is the supported topology,
// so a recent write by the previous term never warns. It is a Debug line only.
func TestStartLogsRecentNamespaceWriteAtDebug(t *testing.T) {
	logsOf := func(updatedAt func(now time.Time) string) (warns []string, debug string) {
		e := newWtEnv(t, wtOptions())
		if v := updatedAt(e.clock.Now()); v != "" {
			e.client.meta = map[string]string{UpdatedAtField: v}
		}
		require.NoError(t, e.w.Start(nil))
		e.stop()
		e.log.mu.Lock()
		warns = append([]string(nil), e.log.warns...)
		e.log.mu.Unlock()
		return warns, e.log.debugText()
	}
	ms := func(tm time.Time) string { return strconv.FormatInt(tm.UnixMilli(), 10) }

	warns, debug := logsOf(func(now time.Time) string { return ms(now.Add(-5 * time.Second)) })
	assert.Empty(t, warns, "a recent write is the previous term of a shared namespace, not a warning")
	assert.Contains(t, debug, "the namespace was written")

	_, debug = logsOf(func(now time.Time) string { return ms(now.Add(-time.Hour)) })
	assert.NotContains(t, debug, "the namespace was written", "an old updatedAtMs is not recent")
	_, debug = logsOf(func(time.Time) string { return "" })
	assert.NotContains(t, debug, "the namespace was written", "an absent updatedAtMs is a fresh namespace")
}

func TestNewWriterRequiresOwnerAndToken(t *testing.T) {
	for _, tc := range []struct {
		name string
		mut  func(*Options)
	}{
		{name: "empty owner", mut: func(o *Options) { o.Owner = "" }},
		{name: "token zero", mut: func(o *Options) { o.Token = 0 }},
		{name: "token negative", mut: func(o *Options) { o.Token = -1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := wtOptions()
			tc.mut(&o)
			_, err := NewWriter(withScores(&wtClient{}), wtKeys(t), wtFingerprint, o, &wtLogger{})
			require.ErrorIs(t, err, ErrInvalidOptions)
		})
	}
}

func TestResetKeepsFenceAndFingerprintAndRemovesCursorsFirst(t *testing.T) {
	srv := ftStartRedis(t)
	log := &wtLogger{}
	w, keys, _ := ftWriter(t, srv, "ftrst2", ftOpts(), log)
	ctx := context.Background()
	require.NoError(t, w.Start(nil))
	w.PutFlags([]dtos.SplitDTO{wtFlag("f1", 1, "ACTIVE")}, nil, 1)
	w.PutSegment("s1", []string{"a", "b"}, nil, 1)
	ftEventually(t, "initial write", 10*time.Second, func() bool {
		s := w.Status()
		return s.Healthy && s.PendingChanges == 0 && s.LastSuccessUnixMs > 0
	})
	w.Stop()
	require.NoError(t, w.Reset())

	meta, err := srv.admin.HGetAll(ctx, keys.Meta()).Result()
	require.NoError(t, err)
	var metaFields []string
	for field := range meta {
		metaFields = append(metaFields, field)
	}
	assert.ElementsMatch(t, []string{"fence", "fingerprint", SchemaField}, metaFields)
	assert.Equal(t, SchemaVersion, meta[SchemaField])
	assert.Equal(t, strconv.FormatInt(testToken, 10), meta["fence"])
	assert.Equal(t, wtFingerprint, meta["fingerprint"])

	data := []string{
		keys.PurgeLast(), keys.FlagData(), keys.FlagIndex(), keys.FlagRemoved(),
		keys.RuleBasedSegmentData(), keys.RuleBasedSegmentIndex(), keys.RuleBasedSegmentRemoved(),
		keys.SegmentActive("s1"), keys.SegmentTombstones("s1"), keys.SegmentRemovalClock("s1"),
	}
	existing, err := srv.admin.Exists(ctx, data...).Result()
	require.NoError(t, err)
	assert.Zero(t, existing, "every data key must be gone after Reset")
}

// ftFenceMover wraps a real client. On the second ResetScript 'del' batch it moves the lease to another owner, so that
// batch and every later one is refused by the script.
type ftFenceMover struct {
	Client
	admin *goredis.Client
	lease string
	dels  int
}

func (c *ftFenceMover) Eval(script string, keys []string, args ...interface{}) error {
	if script == ResetScript && len(args) > 2 && args[2] == "del" {
		c.dels++
		if c.dels == 2 {
			_ = c.admin.Set(context.Background(), c.lease, "other", 0).Err()
		}
	}
	return c.Client.Eval(script, keys, args...)
}

func TestResetStopsWithErrFencedWhenLeaseMoves(t *testing.T) {
	srv := ftStartRedis(t)
	log := &wtLogger{}
	cfg := srv.cfg("ftrst3")
	client, err := commonsredis.NewRedisClient(cfg, log)
	require.NoError(t, err)
	keys, err := NewKeys(client.Prefix(), "ft-key", "")
	require.NoError(t, err)
	ftSeedLease(t, srv, keys)
	ctx := context.Background()

	// 170 segments make 9 fixed data keys plus 510 segment keys. The first del batch takes the 9 fixed keys and
	// 163 whole segments (498 keys, a segment never straddles batches); the second takes the other 7 segments.
	const segments = 170
	const firstBatchSegments = (resetBatch - 9) / 3
	fields := map[string]interface{}{"fingerprint": wtFingerprint, "flags.till": 1, "rbs.till": 1}
	var allData []string
	allData = append(allData, keys.PurgeLast(), keys.FlagData(), keys.FlagIndex(), keys.FlagRemoved(),
		keys.RuleBasedSegmentData(), keys.RuleBasedSegmentIndex(), keys.RuleBasedSegmentRemoved(),
		keys.FlagPurged(), keys.RuleBasedSegmentPurged())
	for i := 0; i < segments; i++ {
		name := fmt.Sprintf("s%03d", i)
		fields["seg."+name+".till"] = 1
		allData = append(allData, keys.SegmentActive(name), keys.SegmentTombstones(name), keys.SegmentRemovalClock(name))
	}
	require.Greater(t, len(allData), resetBatch)
	require.NoError(t, srv.admin.HSet(ctx, keys.Meta(), fields).Err())
	_, err = srv.admin.Pipelined(ctx, func(p goredis.Pipeliner) error {
		for _, k := range allData {
			p.Set(ctx, k, "x", 0)
		}
		return nil
	})
	require.NoError(t, err)

	mover := &ftFenceMover{Client: client, admin: srv.admin, lease: keys.Lease()}
	w, err := NewWriter(withScores(mover), keys, wtFingerprint, ftOpts(), log)
	require.NoError(t, err)
	t.Cleanup(w.Stop)

	err = w.Reset()
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrFenced), "got %v", err)
	assert.Equal(t, 2, mover.dels, "no del batch may be sent after the refused one")

	meta, err := srv.admin.HGetAll(ctx, keys.Meta()).Result()
	require.NoError(t, err)
	var metaFields []string
	for field := range meta {
		metaFields = append(metaFields, field)
	}
	// the refused batch keeps its segment cursors so a rerun can find those segments; the first batch's cursors are gone
	wantMeta := []string{"fence", "fingerprint"}
	for i := firstBatchSegments; i < segments; i++ {
		wantMeta = append(wantMeta, fmt.Sprintf("seg.s%03d.till", i))
	}
	assert.ElementsMatch(t, wantMeta, metaFields, "the refused batch keeps its cursors; the fingerprint is not yet rewritten")

	existing, err := srv.admin.Exists(ctx, allData...).Result()
	require.NoError(t, err)
	assert.Equal(t, int64(len(allData)-(9+3*firstBatchSegments)), existing, "only the first del batch may have removed data keys")
}

func TestResetWithStaleTokenDeletesNothing(t *testing.T) {
	srv := ftStartRedis(t)
	log := &wtLogger{}
	w, _, _ := ftWriter(t, srv, "ftstale", ftOpts(), log)
	require.NoError(t, w.Start(nil))
	w.PutFlags([]dtos.SplitDTO{wtFlag("f1", 1, "ACTIVE")}, nil, 1)
	w.PutSegment("s1", []string{"a", "b"}, nil, 1)
	ftEventually(t, "initial write", 10*time.Second, func() bool {
		s := w.Status()
		return s.Healthy && s.PendingChanges == 0 && s.LastSuccessUnixMs > 0
	})
	w.Stop()

	ctx := context.Background()
	keysBefore, err := srv.admin.Keys(ctx, "*").Result()
	require.NoError(t, err)
	require.NotEmpty(t, keysBefore)
	metaBefore, err := srv.admin.HGetAll(ctx, keysOfMeta(t, srv, "ftstale")).Result()
	require.NoError(t, err)

	opts := ftOpts()
	opts.Token = testToken + 1
	stale, _, _ := ftWriter(t, srv, "ftstale", opts, log)
	err = stale.Reset()
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrFenced), "got %v", err)

	keysAfter, err := srv.admin.Keys(ctx, "*").Result()
	require.NoError(t, err)
	assert.ElementsMatch(t, keysBefore, keysAfter)
	metaAfter, err := srv.admin.HGetAll(ctx, keysOfMeta(t, srv, "ftstale")).Result()
	require.NoError(t, err)
	assert.Equal(t, metaBefore, metaAfter)
}

// keysOfMeta returns the prefixed meta key for a writer prefix
func keysOfMeta(t *testing.T, srv *ftServer, prefix string) string {
	t.Helper()
	keys, err := NewKeys(prefix, "ft-key", "")
	require.NoError(t, err)
	return keys.Meta()
}

func TestFencedWriteIsNotRetried(t *testing.T) {
	srv := ftStartRedis(t)
	log := &wtLogger{}
	cfg := srv.cfg("ftfence")
	client, err := commonsredis.NewRedisClient(cfg, log)
	require.NoError(t, err)
	keys, err := NewKeys(client.Prefix(), "ft-key", "")
	require.NoError(t, err)
	ftSeedLease(t, srv, keys)

	counter := &ftEvalCounter{Client: client}
	opts := ftOpts()
	opts.Token = testToken + 1
	w, err := NewWriter(withScores(counter), keys, wtFingerprint, opts, log)
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	require.NoError(t, w.Start(nil))
	w.PutFlags([]dtos.SplitDTO{wtFlag("f1", 1, "ACTIVE")}, nil, 1)

	ftEventually(t, "first write sent", 10*time.Second, func() bool {
		return counter.writes() > 0
	})
	// Once fenced the worker exits and closes w.done, so the write count is final at this point
	select {
	case <-w.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker did not exit after the fence")
	}
	assert.Equal(t, 1, counter.writes(), "a fenced write must not be retried")
	st := w.Status()
	assert.False(t, st.Healthy)
	assert.Contains(t, st.LastError, FencedMarker)

	// PutFlags after the worker exited is refused, so no further Eval may follow
	w.PutFlags([]dtos.SplitDTO{wtFlag("f2", 2, "ACTIVE")}, nil, 2)
	assert.Equal(t, 1, counter.writes(), "a fenced writer must not send further changes")
}

// ftEvalCounter counts Eval calls per script and passes them through to the real client
type ftEvalCounter struct {
	Client
	mu    sync.Mutex
	evals map[string]int
}

func (c *ftEvalCounter) Eval(script string, keys []string, args ...interface{}) error {
	c.mu.Lock()
	if c.evals == nil {
		c.evals = map[string]int{}
	}
	c.evals[script]++
	c.mu.Unlock()
	return c.Client.Eval(script, keys, args...)
}

// writes counts the Eval calls other than the Start probe
func (c *ftEvalCounter) writes() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	total := 0
	for script, n := range c.evals {
		if script != startProbeScript {
			total += n
		}
	}
	return total
}

// manualTick gives the worker an unbuffered maintenance tick the test sends on. A send returns once the worker received
// it, so after two sends the first tick has been fully processed.
func (e *wtEnv) manualTick() chan time.Time {
	c := make(chan time.Time)
	e.w.tick = c
	return c
}

// sendTick delivers one maintenance tick at the fake clock time and fails the test when the worker does not take it.
func (e *wtEnv) sendTick(c chan time.Time) {
	e.t.Helper()
	select {
	case c <- e.clock.Now():
	case <-time.After(5 * time.Second):
		e.t.Fatal("the worker did not take the maintenance tick")
	}
}

// settleTicks makes sure every earlier tick was processed
func (e *wtEnv) settleTicks(c chan time.Time) {
	e.t.Helper()
	e.sendTick(c)
	e.sendTick(c)
}

// After the resync cap the worker still tries one resync per slowResyncInterval, so a healed Redis converges with no live change.
func TestSlowResyncAfterDropCap(t *testing.T) {
	opts := wtOptions()
	opts.MaxAttempts = 1
	opts.BackoffMaxWait = time.Second
	e := newWtEnv(t, opts)
	tick := e.manualTick()
	var down atomic.Bool
	down.Store(true)
	var resyncs atomic.Int64
	e.client.fail = func(int, wtCall) error {
		if down.Load() {
			return errors.New("redis: connection pool timeout")
		}
		return nil
	}
	require.NoError(t, e.w.Start(&wtSource{flags: wtFlags("a"), flagsCn: 7, onFlags: func() { resyncs.Add(1) }}))
	wtWaitUntil(t, "the resync cap", func() bool {
		return strings.Contains(e.log.errorText(), "retrying only every")
	})
	require.Equal(t, int64(maxResyncDrops), resyncs.Load())

	down.Store(false)
	e.settleTicks(tick)
	assert.Equal(t, int64(maxResyncDrops), resyncs.Load(), "a tick before the interval starts no resync")

	e.clock.Add(slowResyncInterval)
	e.sendTick(tick)
	wtWaitUntil(t, "the slow resync heals the mirror", func() bool {
		st := e.w.Status()
		return st.Healthy && st.PendingChanges == 0 && resyncs.Load() == int64(maxResyncDrops)+1
	})
}

// A resync that still drops at the cap re-arms the slow attempt instead of stopping for good.
func TestSlowResyncRearmsWhileRedisStaysDown(t *testing.T) {
	opts := wtOptions()
	opts.MaxAttempts = 1
	opts.BackoffMaxWait = time.Second
	e := newWtEnv(t, opts)
	tick := e.manualTick()
	var resyncs atomic.Int64
	e.client.fail = func(int, wtCall) error { return errors.New("redis: connection pool timeout") }
	require.NoError(t, e.w.Start(&wtSource{flags: wtFlags("a"), flagsCn: 7, onFlags: func() { resyncs.Add(1) }}))
	wtWaitUntil(t, "the resync cap", func() bool { return resyncs.Load() == int64(maxResyncDrops) })

	for round := int64(1); round <= 2; round++ {
		e.settleTicks(tick)
		e.clock.Add(slowResyncInterval)
		e.sendTick(tick)
		want := int64(maxResyncDrops) + round
		wtWaitUntil(t, "one more slow resync", func() bool { return resyncs.Load() == want })
	}
	assert.Equal(t, 1, strings.Count(e.log.errorText(), "retrying only every"), "the cap line is logged once")
}

// A WRONGTYPE on the meta key is permanent, so it is not retried, but it counts as a failed round and names WRONGTYPE.
func TestWrongTypeMetaCountsFailedRound(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.metaErr = errors.New("WRONGTYPE Operation against a key holding the wrong kind of value")

	_, err := e.w.readMeta()
	require.ErrorIs(t, err, errChunkRejected)
	st := e.w.Status()
	assert.Equal(t, int64(1), st.FailedRounds)
	assert.False(t, st.Healthy)
	assert.Contains(t, st.LastError, "WRONGTYPE")
	assert.Contains(t, st.LastError, "meta")
	assert.Len(t, e.client.hgetKeys(), 1, "a permanent reply is not retried")

	// another reply on the meta key is not a WRONGTYPE round
	e2 := newWtEnv(t, wtOptions())
	e2.client.metaErr = errors.New("NOPERM this user has no permissions to run the 'hgetall' command")
	_, err = e2.w.readMeta()
	require.ErrorIs(t, err, errChunkRejected)
	assert.Equal(t, int64(0), e2.w.Status().FailedRounds)
}

// The same reply through the real resync path ends the resync and shows in Status.
func TestWrongTypeMetaThroughResync(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.client.metaErr = errors.New("WRONGTYPE Operation against a key holding the wrong kind of value")
	require.NoError(t, e.w.Start(&wtSource{flags: wtFlags("a"), flagsCn: 7}))
	wtWaitUntil(t, "the failed round", func() bool { return e.w.Status().FailedRounds >= 1 })
	assert.Contains(t, e.w.Status().LastError, "WRONGTYPE")
	assert.Empty(t, e.client.evals(), "nothing was written")
}

// wtRedisReply is a Redis error reply as the client returns it: the text is the reply, so it starts with its code
type wtRedisReply string

func (r wtRedisReply) Error() string { return string(r) }

func wtReadOnlyErr() error {
	return wtRedisReply("READONLY You can't write against a read only replica")
}

// READONLY is a configuration error: LastError says so, Redis calls stop, and one probe per interval can clear it.
func TestReadOnlyIsConfigurationError(t *testing.T) {
	assert.Equal(t, errConfig, classify(wtReadOnlyErr()))
	assert.Equal(t, "configuration", errConfig.String())

	opts := wtOptions()
	opts.BackoffMaxWait = time.Second
	e := newWtEnv(t, opts)
	tick := e.manualTick()
	var readOnly atomic.Bool
	readOnly.Store(true)
	e.client.fail = func(int, wtCall) error {
		if readOnly.Load() {
			return wtReadOnlyErr()
		}
		return nil
	}
	require.NoError(t, e.w.Start(&wtSource{flags: wtFlags("a"), flagsCn: 7}))
	wtWaitUntil(t, "the configuration error in Status", func() bool {
		return strings.Contains(e.w.Status().LastError, "READONLY")
	})
	st := e.w.Status()
	assert.False(t, st.Healthy)
	assert.Contains(t, st.LastError, "read only replica")
	assert.GreaterOrEqual(t, st.FailedRounds, int64(1))
	// the gated resyncs stop at the meta read, so the cap shows in the log and not in the source reads
	wtWaitUntil(t, "the resync cap", func() bool { return strings.Contains(e.log.errorText(), "retrying only every") })
	e.settleTicks(tick)

	attempts := e.client.count()
	for i := int64(8); i < 12; i++ {
		e.w.PutFlags(wtFlags("x"), nil, i)
	}
	wtWaitUntil(t, "the queue is drained without Redis calls", func() bool { return e.w.Status().PendingChanges == 0 })
	e.settleTicks(tick)
	assert.Equal(t, attempts, e.client.count(), "no Redis call goes out while READONLY and the probe is not due")
	assert.Equal(t, 1, strings.Count(e.log.errorText(), "refused with READONLY"), "the state is logged once")

	// the probe: after the interval one tick sends one resync, which still gets READONLY and arms the next probe
	e.clock.Add(slowResyncInterval)
	e.sendTick(tick)
	wtWaitUntil(t, "the probe reaches Redis", func() bool { return e.client.count() > attempts })
	e.settleTicks(tick)
	probed := e.client.count()
	assert.Contains(t, e.w.Status().LastError, "READONLY")

	// the endpoint is fixed: the next probe succeeds and clears the state
	readOnly.Store(false)
	e.clock.Add(slowResyncInterval)
	e.sendTick(tick)
	wtWaitUntil(t, "the probe succeeds", func() bool {
		st := e.w.Status()
		return st.Healthy && st.LastError == "" && e.client.count() > probed
	})
}

// wtConfigClient is a wtClient that can run CONFIG GET
type wtConfigClient struct {
	*wtClient
	policy string
	err    error
	calls  []string
}

func (c *wtConfigClient) ConfigGet(parameter string) (string, error) {
	c.calls = append(c.calls, parameter)
	return c.policy, c.err
}

// Start reads maxmemory-policy: a known policy other than noeviction warns, an error leaves it unknown, and Start never fails.
func TestMaxmemoryPolicyProbe(t *testing.T) {
	cases := []struct {
		name       string
		client     func() Client
		wantPolicy string
		wantState  string
		wantWarn   bool
	}{
		{"allkeys-lru warns", func() Client { return &wtConfigClient{wtClient: &wtClient{}, policy: "allkeys-lru"} }, "allkeys-lru", "observed", true},
		{"noeviction is recorded without a warning", func() Client { return &wtConfigClient{wtClient: &wtClient{}, policy: "noeviction"} }, "noeviction", "observed", false},
		{"empty policy is unknown", func() Client { return &wtConfigClient{wtClient: &wtClient{}} }, "", "unknown", false},
		{"CONFIG blocked is unknown", func() Client {
			return &wtConfigClient{wtClient: &wtClient{}, err: errors.New("ERR unknown command 'CONFIG'")}
		}, "", "unknown", false},
		{"a client without CONFIG GET is unknown", func() Client { return &wtClient{} }, "", "unknown", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			log := &wtLogger{}
			w, err := NewWriter(withScores(tc.client()), wtKeys(t), wtFingerprint, wtOptions(), log)
			require.NoError(t, err)
			assert.Equal(t, "not-probed", w.Status().MaxmemoryPolicyState)
			require.NoError(t, w.Start(nil))
			defer w.Stop()

			assert.Equal(t, tc.wantPolicy, w.Status().MaxmemoryPolicy)
			assert.Equal(t, tc.wantState, w.Status().MaxmemoryPolicyState)
			if tc.wantWarn {
				assert.Contains(t, log.warnText(), "maxmemory-policy")
				assert.Contains(t, log.warnText(), tc.wantPolicy)
			} else {
				assert.NotContains(t, log.warnText(), "maxmemory-policy")
			}
		})
	}
}

// The purge runs again after purgeInterval without a restart, and not before.
func TestPeriodicPurgeRunsWithoutRestart(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	tick := e.manualTick()
	require.NoError(t, e.w.Start(&wtSource{flags: wtFlags("a"), flagsCn: 7}))
	wtWaitUntil(t, "the startup purge", func() bool { return len(e.client.purgeEvals()) > 0 })
	e.settleTicks(tick)
	first := len(e.client.purgeEvals())

	e.clock.Add(purgeInterval - time.Second)
	e.settleTicks(tick)
	assert.Equal(t, first, len(e.client.purgeEvals()), "no purge before the interval")

	e.clock.Add(time.Second)
	e.sendTick(tick)
	wtWaitUntil(t, "the periodic purge", func() bool { return len(e.client.purgeEvals()) == 2*first })
	e.settleTicks(tick)

	e.clock.Add(purgeInterval)
	e.sendTick(tick)
	wtWaitUntil(t, "the next periodic purge", func() bool { return len(e.client.purgeEvals()) == 3*first })
}

// A READONLY first met by the periodic purge (no live write, no resync running) still ends: a resync is scheduled, the
// probe goes out after the interval and a write that succeeds clears the state.
func TestReadOnlyFoundByPurgeIsCleared(t *testing.T) {
	opts := wtOptions()
	opts.BackoffMaxWait = time.Second
	e := newWtEnv(t, opts)
	tick := e.manualTick()
	var readOnly atomic.Bool
	e.client.purgeFail = func(int, wtCall) error {
		if readOnly.Load() {
			return wtReadOnlyErr()
		}
		return nil
	}
	e.client.fail = func(int, wtCall) error {
		if readOnly.Load() {
			return wtReadOnlyErr()
		}
		return nil
	}
	require.NoError(t, e.w.Start(&wtSource{flags: wtFlags("a"), flagsCn: 7}))
	wtWaitUntil(t, "the startup resync and purge", func() bool {
		return len(e.client.purgeEvals()) > 0 && e.w.Status().Healthy
	})
	e.settleTicks(tick)

	readOnly.Store(true)
	e.clock.Add(purgeInterval)
	e.sendTick(tick)
	wtWaitUntil(t, "the purge meets READONLY", func() bool { return strings.Contains(e.w.Status().LastError, "READONLY") })
	wtWaitUntil(t, "the resync cap", func() bool { return strings.Contains(e.log.errorText(), "retrying only every") })
	e.settleTicks(tick)

	readOnly.Store(false)
	e.clock.Add(slowResyncInterval)
	e.sendTick(tick)
	wtWaitUntil(t, "the probe clears the state", func() bool {
		st := e.w.Status()
		return st.Healthy && st.LastError == ""
	})
}

// PROXY_PURGE_INVALID is a permanent refusal: the writer's retry helper does not retry a permanent class, so the purge
// call is attempted once and the error is returned.
func TestWriterPurgeInvalidIsPermanent(t *testing.T) {
	assert.Equal(t, "PROXY_PURGE_INVALID", PurgeInvalidMarker)
	assert.Equal(t, errPermanent, classify(errors.New("ERR user_script:12: PROXY_PURGE_INVALID script: 0, on @user_script:12")))
	assert.Equal(t, errPermanent, classify(errors.New("PROXY_PURGE_INVALID")))
	for _, marker := range []string{EnvMismatchMarker, FencedMarker} {
		member := "bad " + marker
		err := fmt.Sprintf("ERR user_script:12: %s member=%q script: 0, on @user_script:12", PurgeInvalidMarker, member)
		assert.Equal(t, errPermanent, classify(errors.New(err)), "member text %q must not change the purge refusal class", member)
	}

	t.Run("returned error unwraps the Redis cause", func(t *testing.T) {
		e := newWtEnv(t, wtOptions())
		e.client.meta = map[string]string{}
		cause := errors.New("original Redis detail")
		e.client.purgeFail = func(int, wtCall) error {
			return fmt.Errorf("ERR user_script:12: %s member=%q: %w", PurgeInvalidMarker, `bad "quoted" name`, cause)
		}

		err := e.w.purge()
		require.Error(t, err)
		assert.ErrorIs(t, err, cause)
		assert.ErrorIs(t, err, errChunkRejected)
		assert.Contains(t, err.Error(), "purging flags")
		assert.Contains(t, err.Error(), `member="bad \"quoted\" name"`)
	})

	for _, g := range entityGroups {
		for _, marker := range []string{EnvMismatchMarker, FencedMarker} {
			t.Run(g.name+" "+marker, func(t *testing.T) {
				e := newScriptEnv(t)
				member := "bad " + marker
				k := g.keys(e)
				require.Nil(t, g.write(e, testFp, testLongRetention, 9, ent{"good", 8, true, `{}`}, ent{member, 9, true, `{}`}))
				require.Nil(t, e.client.Eval(`redis.call('ZREM', KEYS[1], ARGV[1]) return 1`, []string{k[2]}, member))
				opts := wtOptions()
				opts.Retention = time.Millisecond
				rec := &recordingClient{PrefixedRedisClient: e.client}
				w, err := NewWriter(withScores(rec), e.keys, testFp, opts, &wtLogger{})
				require.NoError(t, err)
				newest := e.dump()[k[3]].Scores[member]
				wtWaitUntil(t, "the Redis clock to pass the retention of the tombstones", func() bool {
					return e.redisNowMs() >= newest+float64(opts.Retention.Milliseconds())+1
				})
				before := e.dumpAll()

				err = w.purge()
				require.Error(t, err)
				target := "purging " + g.name
				quotedMember := `member="` + member + `"`
				assert.ErrorIs(t, err, errChunkRejected)
				assert.NotErrorIs(t, err, ErrEnvironmentMismatch)
				assert.NotErrorIs(t, err, ErrFenced)
				assert.Contains(t, err.Error(), target)
				assert.Contains(t, err.Error(), quotedMember)
				assert.Contains(t, err.Error(), "user_script:", "the original Redis error text is retained")
				st := w.Status()
				assert.False(t, st.Healthy)
				assert.False(t, st.EnvironmentMismatch)
				assert.Contains(t, st.LastError, target)
				assert.Contains(t, st.LastError, quotedMember)
				purges := 0
				for _, c := range rec.recorded() {
					if c.script == PurgeScript {
						purges++
					}
				}
				wantPurges := 1
				if g.name == "rule-based segments" {
					wantPurges = 2
				}
				assert.Equal(t, wantPurges, purges, "one attempt for the failing target and no target after a flags failure")
				after := e.dumpAll()
				if g.name == "rule-based segments" {
					assert.Equal(t, "0", after[e.keys.PurgeLast()].Str, "the preceding empty flags purge records its count")
					delete(after, e.keys.PurgeLast())
				}
				assert.Equal(t, before, after, "the refused target wrote nothing")
			})
		}
	}
}

func TestWriterStartsUnhealthyUntilInitialCleanResync(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	assert.True(t, e.w.Status().Healthy, "a writer without a Source has no initial sync")
	e.stop()

	e = newWtEnv(t, wtOptions())
	reading := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	src := &wtSource{flags: wtFlags("a"), flagsCn: 1, onFlags: func() {
		once.Do(func() {
			close(reading)
			<-release
		})
	}}
	require.NoError(t, e.w.Start(src))
	select {
	case <-reading:
	case <-time.After(5 * time.Second):
		t.Fatal("the initial resync did not start")
	}
	st := e.w.Status()
	assert.False(t, st.Healthy, "a Source-backed writer is unhealthy before its first clean resync")
	assert.Equal(t, "initial sync", st.LastError)
	close(release)
	wtWaitUntil(t, "the first clean resync clears the initial sync", func() bool {
		st := e.w.Status()
		return st.Healthy && st.PendingChanges == 0
	})
	assert.Empty(t, e.w.Status().LastError)
}

// TestWriterDropsEmptyFlagAndRBSNames keeps entities with an empty name out of Redis, both from a live change and from
// a resync, and still writes the entities that have a name.
func TestWriterDropsEmptyFlagAndRBSNames(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	e.w.PutFlags([]dtos.SplitDTO{wtFlag("", 5, statusActive), wtFlag("live", 5, statusActive)}, nil, 5)
	e.w.PutRuleBasedSegments([]dtos.RuleBasedSegmentDTO{{Name: "", ChangeNumber: 5, Status: statusActive}}, nil, 5)
	require.NoError(t, e.w.Start(nil))
	wtWaitUntil(t, "live writes", func() bool { return e.client.count() == 2 && e.w.Status().PendingChanges == 0 })
	assert.False(t, e.w.Status().Healthy, "a held cursor is not healthy")
	e.stop()

	names := map[string]bool{}
	for _, c := range e.client.evals() {
		assert.Equal(t, noCursor, wtFlagCursor(c.args), "a dropped live name must hold the cursor")
		for _, en := range wtEntities(c.args) {
			names[en.name] = true
		}
	}
	assert.Equal(t, map[string]bool{"live": true}, names, "live changes with an empty name are dropped")
	assert.Contains(t, e.log.errorText(), "empty name", "the dropped live names are logged")

	r := newWtEnv(t, wtOptions())
	src := &wtSource{
		flags:   []dtos.SplitDTO{wtFlag("", 3, statusActive), wtFlag("resynced", 3, statusActive)},
		flagsCn: 3,
		rbs:     []dtos.RuleBasedSegmentDTO{{Name: "", ChangeNumber: 3, Status: statusActive}},
		rbsCn:   3,
	}
	require.NoError(t, r.w.resync(src))
	r.stop()

	resynced := map[string]bool{}
	assert.True(t, r.w.skipsSeen, "a dropped resync name makes the pass not clean")
	for _, c := range r.client.evals() {
		assert.Equal(t, noCursor, wtFlagCursor(c.args), "a dropped resync name must hold the cursor")
		for _, en := range wtEntities(c.args) {
			resynced[en.name] = true
		}
	}
	assert.Equal(t, map[string]bool{"resynced": true}, resynced, "resync drops entities with an empty name")
	assert.Contains(t, r.log.errorText(), "empty name", "the dropped resync names are logged")
}

// a dropped live entity holds the group cursor, so it degrades the writer and schedules the resync that repairs it.
func TestWriterDroppedLiveEntityResyncsAndRecovers(t *testing.T) {
	e := newWtEnv(t, wtOptions())
	src := &wtSource{flags: wtFlags("live"), flagsCn: 3}
	require.NoError(t, e.w.Start(src))
	wtWaitUntil(t, "the startup resync", func() bool { return e.w.Status().Healthy })

	e.w.PutFlags([]dtos.SplitDTO{wtFlag("", 5, statusActive), wtFlag("live", 5, statusActive)}, nil, 5)
	wtWaitUntil(t, "the recovery resync", func() bool {
		s := e.w.Status()
		return s.Resyncs == 1 && s.Healthy && s.PendingChanges == 0
	})

	e.w.PutFlags([]dtos.SplitDTO{wtFlag("live", 9, statusActive)}, nil, 9)
	wtWaitUntil(t, "the later batch to advance the cursor", func() bool {
		calls := e.client.evals()
		return len(calls) > 0 && wtFlagCursor(calls[len(calls)-1].args) == 9
	})
}
