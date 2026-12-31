package redisstate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/splitio/go-split-commons/v10/conf"
	commonsredis "github.com/splitio/go-split-commons/v10/storage/redis"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/go-toolkit/v5/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testNow       = int64(1000000000)
	testRetention = int64(1000)
	// testLongRetention keeps tombstones for an hour so "kept" assertions never race the real Redis clock
	testLongRetention = int64(3600000)
	testFp            = "fp-A"

	dumpScript = `
local out = {}
for _, k in ipairs(redis.call('KEYS', ARGV[1])) do
  local t = redis.call('TYPE', k).ok
  local v
  if t == 'hash' then v = redis.call('HGETALL', k)
  elseif t == 'string' then v = redis.call('GET', k)
  elseif t == 'zset' then v = redis.call('ZRANGE', k, 0, -1, 'WITHSCORES')
  elseif t == 'set' then v = redis.call('SMEMBERS', k) table.sort(v)
  else v = {t} end
  out[k] = {t = t, v = v}
end
return redis.error_reply(cjson.encode(out))
`
)

// wipeScript deletes every key matching ARGV[1] (for an environment, its Meta() key minus "meta", plus "*") and returns the number of deleted keys. Test helper
// only: it uses KEYS, which production code must not run.
const wipeScript = `local keys = redis.call('KEYS', ARGV[1]) for _, k in ipairs(keys) do redis.call('DEL', k) end return #keys`

type scriptEnv struct {
	t      *testing.T
	client *redis.PrefixedRedisClient
	prefix string
	keys   Keys
}

type dumped struct {
	Type   string
	Str    string
	Fields map[string]string
	Scores map[string]float64
	Set    []string
}

func newScriptClient(t *testing.T, prefix string) *redis.PrefixedRedisClient {
	t.Helper()
	requireRedis(t)
	client, err := commonsredis.NewRedisClient(&conf.RedisConfig{
		Host:     "localhost",
		Port:     6379,
		Database: 0,
		Network:  "tcp",
		Prefix:   prefix,
	}, logging.NewLogger(nil))
	if err != nil {
		t.Skipf("no Redis at localhost:6379, skipping: %v", err)
	}
	return client
}

func newScriptEnv(t *testing.T) *scriptEnv {
	t.Helper()
	prefix := "t-" + t.Name()
	client := newScriptClient(t, prefix)
	keys, err := NewKeys(client.Prefix(), "test-api-key", "")
	require.Nil(t, err)
	e := &scriptEnv{t: t, client: client, prefix: prefix, keys: keys}
	e.wipe()
	e.seedLease(testOwner, testToken)
	t.Cleanup(e.wipe)
	return e
}

// newPrivateScriptEnv uses the fixture's own redis-server for tests that change server-wide ACL or memory settings.
func newPrivateScriptEnv(t *testing.T) (*scriptEnv, *ftServer) {
	t.Helper()
	srv := ftStartRedis(t)
	prefix := "t-" + t.Name()
	client, err := commonsredis.NewRedisClient(srv.cfg(prefix), logging.NewLogger(nil))
	require.NoError(t, err)
	keys, err := NewKeys(client.Prefix(), "test-api-key", "")
	require.NoError(t, err)
	e := &scriptEnv{t: t, client: client, prefix: prefix, keys: keys}
	e.wipe()
	e.seedLease(testOwner, testToken)
	t.Cleanup(e.wipe)
	return e, srv
}

func (e *scriptEnv) wipe() {
	e.t.Helper()
	require.Nil(e.t, e.client.Eval(wipeScript, nil, e.prefix+".*"))
}

func (e *scriptEnv) with(namespace string) *scriptEnv {
	e.t.Helper()
	keys, err := NewKeys(e.client.Prefix(), "test-api-key", namespace)
	require.Nil(e.t, err)
	return &scriptEnv{t: e.t, client: e.client, prefix: e.prefix, keys: keys}
}

const (
	testOwner = "test-owner"
	testToken = int64(1)
)

const seedLeaseScript = `redis.call('SET', KEYS[1], ARGV[1]) redis.call('HSET', KEYS[2], 'fence', ARGV[2]) return 'OK'`

// seedLease makes the env's lease owned by owner at fence token, the way a writer holding the lease would. It does not touch the fingerprint.
func (e *scriptEnv) seedLease(owner string, token int64) {
	e.t.Helper()
	require.Nil(e.t, e.client.Eval(seedLeaseScript, []string{e.keys.Lease(), e.keys.Meta()}, owner, token))
}

// fenceKeys appends the lease key as the last KEY, as the fenced write scripts expect.
func (e *scriptEnv) fenceKeys(keys []string) []string {
	return append(slices.Clone(keys), e.keys.Lease())
}

// fenceArgs appends the owner and token as the last two ARGV.
func fenceArgs(args []interface{}) []interface{} {
	return append(slices.Clone(args), testOwner, testToken)
}

func payload(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.TrimPrefix(err.Error(), "ERR ")
	return msg
}

// dumpAll captures every key of the env prefix: the lease key (its value in Str, its presence in the map) and the fence
// field of the meta hash included. Refused calls are checked against it, so lease or fence tampering is visible.
func (e *scriptEnv) dumpAll() map[string]dumped {
	e.t.Helper()
	err := e.client.Eval(dumpScript, nil, e.prefix+".*")
	require.NotNil(e.t, err)
	raw := map[string]struct {
		T string          `json:"t"`
		V json.RawMessage `json:"v"`
	}{}
	require.Nil(e.t, json.Unmarshal([]byte(payload(err)), &raw), payload(err))
	out := map[string]dumped{}
	for k, item := range raw {
		if item.T == "string" {
			var s string
			require.Nil(e.t, json.Unmarshal(item.V, &s))
			out[k] = dumped{Type: item.T, Str: s}
			continue
		}
		var flat []string
		if string(item.V) != "{}" {
			require.Nil(e.t, json.Unmarshal(item.V, &flat))
		}
		d := dumped{Type: item.T}
		switch item.T {
		case "hash":
			d.Fields = map[string]string{}
			for i := 0; i+1 < len(flat); i += 2 {
				d.Fields[flat[i]] = flat[i+1]
			}
		case "zset":
			d.Scores = map[string]float64{}
			for i := 0; i+1 < len(flat); i += 2 {
				score, perr := strconv.ParseFloat(flat[i+1], 64)
				require.Nil(e.t, perr)
				d.Scores[flat[i]] = score
			}
		case "set":
			d.Set = flat
		}
		out[k] = d
	}
	return out
}

// dump is dumpAll without the lease key and the fence field: the view the existing tests compare. A meta hash left with
// only the fence field is not a real key and is dropped.
func (e *scriptEnv) dump() map[string]dumped {
	e.t.Helper()
	out := e.dumpAll()
	delete(out, e.keys.Lease())
	if m, ok := out[e.keys.Meta()]; ok {
		delete(m.Fields, FenceField)
		if len(m.Fields) == 0 {
			delete(out, e.keys.Meta())
		} else {
			out[e.keys.Meta()] = m
		}
	}
	return out
}

func (e *scriptEnv) names() []string {
	e.t.Helper()
	names := []string{}
	for k := range e.dump() {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// ent and segKey are the writer's own entity and key types, so the tests build ARGV with the production builders
type ent = entity

type segKey = segmentKey

func entityArgs(fp string, retention int64, cursorField string, cursor int64, ents ...ent) []interface{} {
	return append(buildEntityArgs(fp, retention, cursorField, cursor, ents), noCursor)
}

func segmentArgs(fp string, retention int64, name, cursorField string, cursor int64, adds, rems []segKey) []interface{} {
	return append(buildSegmentArgs(fp, retention, name, cursorField, cursor, adds, rems), noCursor)
}

func TestBuiltArgsRunAgainstScripts(t *testing.T) {
	e := newScriptEnv(t)
	ents := []ent{{"a", 5, false, `{"v":1}`}, {"b", 6, true, `{"v":2}`}}
	require.Nil(t, e.client.Eval(FlagScript, e.fenceKeys(e.keys.FlagScriptKeys()), fenceArgs(append(buildEntityArgs(testFp, testRetention, e.keys.FlagCursorField(), 7, ents), noCursor))))

	d := e.dump()
	assert.Equal(t, map[string]string{"a": `{"v":1}`, "b": `{"v":2}`}, d[e.keys.FlagData()].Fields)
	assert.Equal(t, map[string]float64{"a": 5, "b": 6}, d[e.keys.FlagIndex()].Scores)
	assert.Equal(t, map[string]float64{"b": updatedAt(t, d, e.keys.Meta())}, d[e.keys.FlagRemoved()].Scores)
	assert.Equal(t, "7", d[e.keys.Meta()].Fields[e.keys.FlagCursorField()])

	adds := []segKey{{"k1", 3}}
	rems := []segKey{{"k2", 4}}
	require.Nil(t, e.client.Eval(SegmentScript, e.fenceKeys(e.keys.SegmentKeys("s")), fenceArgs(append(buildSegmentArgs(testFp, testRetention, "s", e.keys.SegmentCursorField("s"), 9, adds, rems), noCursor))))

	d = e.dump()
	assert.Equal(t, map[string]float64{"k1": 3}, d[e.keys.SegmentActive("s")].Scores)
	assert.Equal(t, map[string]float64{"k2": 4}, d[e.keys.SegmentTombstones("s")].Scores)
	assert.Equal(t, "9", d[e.keys.Meta()].Fields[e.keys.SegmentCursorField("s")])
}

func (e *scriptEnv) flags(fp string, cursor int64, ents ...ent) error {
	return e.client.Eval(FlagScript, e.fenceKeys(e.keys.FlagScriptKeys()), fenceArgs(entityArgs(fp, testRetention, e.keys.FlagCursorField(), cursor, ents...)))
}

func (e *scriptEnv) rbs(fp string, cursor int64, ents ...ent) error {
	return e.client.Eval(RuleBasedSegmentScript, e.fenceKeys(e.keys.RuleBasedSegmentScriptKeys()), fenceArgs(entityArgs(fp, testRetention, e.keys.RuleBasedSegmentCursorField(), cursor, ents...)))
}

func (e *scriptEnv) segment(fp string, name string, cursor int64, adds, rems []segKey) error {
	return e.segmentWithRetention(fp, testRetention, name, cursor, adds, rems)
}

func (e *scriptEnv) flagsWithRetention(fp string, retention int64, cursor int64, ents ...ent) error {
	return e.client.Eval(FlagScript, e.fenceKeys(e.keys.FlagScriptKeys()), fenceArgs(entityArgs(fp, retention, e.keys.FlagCursorField(), cursor, ents...)))
}

func (e *scriptEnv) rbsWithRetention(fp string, retention int64, cursor int64, ents ...ent) error {
	return e.client.Eval(RuleBasedSegmentScript, e.fenceKeys(e.keys.RuleBasedSegmentScriptKeys()), fenceArgs(entityArgs(fp, retention, e.keys.RuleBasedSegmentCursorField(), cursor, ents...)))
}

func (e *scriptEnv) segmentWithRetention(fp string, retention int64, name string, cursor int64, adds, rems []segKey) error {
	return e.client.Eval(SegmentScript, e.fenceKeys(e.keys.SegmentKeys(name)), fenceArgs(segmentArgs(fp, retention, name, e.keys.SegmentCursorField(name), cursor, adds, rems)))
}

// updatedAt returns meta updatedAtMs, written from Redis TIME by the last applied call. Tests never compare it to a Go clock.
func updatedAt(t *testing.T, d map[string]dumped, metaKey string) float64 {
	t.Helper()
	v, err := strconv.ParseFloat(d[metaKey].Fields[UpdatedAtField], 64)
	require.Nil(t, err)
	require.NotZero(t, v)
	return v
}

// advanceClock repeats an accepted call until the Redis clock has moved past base. Bounded to 2s in 10ms steps, no fixed sleep.
func (e *scriptEnv) advanceClock(t *testing.T, base float64, accepted func() error) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		require.Nil(t, accepted())
		if updatedAt(t, e.dump(), e.keys.Meta()) > base {
			return
		}
		require.True(t, time.Now().Before(deadline), "redis clock did not advance past the tombstone")
		time.Sleep(10 * time.Millisecond)
	}
}

func TestScriptFlagsUpsertAndCursor(t *testing.T) {
	e := newScriptEnv(t)
	fk := e.keys.FlagScriptKeys()

	require.Nil(t, e.flags(testFp, 6, ent{"a", 5, false, `{"v":"a5"}`}, ent{"b", 6, false, `{"v":"b6"}`}))
	d := e.dump()
	assert.Equal(t, map[string]string{"a": `{"v":"a5"}`, "b": `{"v":"b6"}`}, d[fk[1]].Fields)
	assert.Equal(t, map[string]float64{"a": 5, "b": 6}, d[fk[2]].Scores)
	assert.NotContains(t, d, fk[3])
	assert.Equal(t, testFp, d[fk[0]].Fields["fingerprint"])
	assert.Equal(t, "6", d[fk[0]].Fields["flags.till"])

	require.Nil(t, e.flags(testFp, 7, ent{"a", 7, false, `{"v":"a7"}`}))
	d = e.dump()
	assert.Equal(t, `{"v":"a7"}`, d[fk[1]].Fields["a"])
	assert.Equal(t, float64(7), d[fk[2]].Scores["a"])
	assert.Equal(t, "7", d[fk[0]].Fields["flags.till"])

	require.Nil(t, e.flags(testFp, 7, ent{"a", 6, false, `{"v":"a6"}`}))
	d = e.dump()
	assert.Equal(t, `{"v":"a7"}`, d[fk[1]].Fields["a"], "a stale change does not overwrite a newer one")
	assert.Equal(t, float64(7), d[fk[2]].Scores["a"], "a stale change does not move the change number")

	require.Nil(t, e.flags(testFp, 7, ent{"a", 8, true, `{"v":"a8"}`}))
	d = e.dump()
	assert.Equal(t, float64(8), d[fk[2]].Scores["a"])
	assert.Contains(t, d[fk[3]].Scores, "a", "a removal at a newer cn writes a tombstone")

	require.Nil(t, e.rbs(testFp, 3, ent{"r", 3, false, `{"r":1}`}))
	rk := e.keys.RuleBasedSegmentScriptKeys()
	d = e.dump()
	assert.Equal(t, `{"r":1}`, d[rk[1]].Fields["r"])
	assert.Equal(t, "3", d[rk[0]].Fields["rbs.till"])
	assert.Equal(t, "7", d[rk[0]].Fields["flags.till"])
}

func TestScriptFlagsArchivedKeptThenExpired(t *testing.T) {
	e := newScriptEnv(t)
	fk := e.keys.FlagScriptKeys()

	require.Nil(t, e.flagsWithRetention(testFp, testLongRetention, 10, ent{"gone", 10, true, `{"status":"ARCHIVED"}`}, ent{"live", 9, false, `{"status":"ACTIVE"}`}))
	d := e.dump()
	assert.Equal(t, `{"status":"ARCHIVED"}`, d[fk[1]].Fields["gone"])
	assert.Equal(t, updatedAt(t, d, e.keys.Meta()), d[fk[3]].Scores["gone"], "the tombstone is scored with the Redis clock")
	assert.NotContains(t, d[fk[3]].Scores, "live")

	require.Nil(t, e.flagsWithRetention(testFp, testLongRetention, -1))
	d = e.dump()
	assert.Contains(t, d[fk[1]].Fields, "gone", "kept under a long retention")

	require.Nil(t, e.flagsWithRetention(testFp, 0, -1))
	d = e.dump()
	assert.NotContains(t, d[fk[1]].Fields, "gone", "expired on the next purge with retention 0")
	assert.NotContains(t, d[fk[2]].Scores, "gone")
	assert.Contains(t, d[fk[1]].Fields, "live")
	assert.Contains(t, d[fk[2]].Scores, "live")
	assert.NotContains(t, d, fk[3])
}

func TestScriptStaleChangeDoesNotOverwriteNewer(t *testing.T) {
	e := newScriptEnv(t)
	fk := e.keys.FlagScriptKeys()

	require.Nil(t, e.flags(testFp, 10, ent{"a", 10, false, `{"v":10}`}))
	require.Nil(t, e.flags(testFp, 10, ent{"a", 5, false, `{"v":5}`}))
	d := e.dump()
	assert.Equal(t, `{"v":10}`, d[fk[1]].Fields["a"])
	assert.Equal(t, float64(10), d[fk[2]].Scores["a"])

	require.Nil(t, e.flags(testFp, 10, ent{"a", 5, true, `{"v":"removed5"}`}))
	d = e.dump()
	assert.Equal(t, `{"v":10}`, d[fk[1]].Fields["a"])
	assert.NotContains(t, d, fk[3])

	require.Nil(t, e.flags(testFp, 11, ent{"a", 11, true, `{"v":"removed11"}`}))
	require.Nil(t, e.flags(testFp, 11, ent{"a", 10, false, `{"v":10}`}))
	d = e.dump()
	assert.Equal(t, `{"v":"removed11"}`, d[fk[1]].Fields["a"])
	assert.Contains(t, d[fk[3]].Scores, "a")
}

func TestScriptSegmentAddRemoveTombstone(t *testing.T) {
	e := newScriptEnv(t)
	sk := e.keys.SegmentKeys("seg.one")

	require.Nil(t, e.segment(testFp, "seg.one", 1, []segKey{{"k1", 1}, {"k2", 1}}, nil))
	d := e.dump()
	assert.Equal(t, map[string]float64{"k1": 1, "k2": 1}, d[sk[1]].Scores)
	assert.Equal(t, "1", d[sk[0]].Fields["seg.seg.one.till"])

	require.Nil(t, e.segment(testFp, "seg.one", 2, nil, []segKey{{"k1", 2}}))
	d = e.dump()
	assert.Equal(t, map[string]float64{"k2": 1}, d[sk[1]].Scores)
	assert.Equal(t, map[string]float64{"k1": 2}, d[sk[2]].Scores)
	assert.Equal(t, map[string]float64{"k1": updatedAt(t, d, sk[0])}, d[sk[3]].Scores)
	assert.Equal(t, "2", d[sk[0]].Fields["seg.seg.one.till"])

	require.Nil(t, e.segment(testFp, "seg.one", 3, []segKey{{"k1", 3}}, nil))
	d = e.dump()
	assert.Equal(t, map[string]float64{"k1": 3, "k2": 1}, d[sk[1]].Scores)
	assert.NotContains(t, d, sk[2])
	assert.NotContains(t, d, sk[3])

	require.Nil(t, e.segment(testFp, "seg.one", 5, nil, []segKey{{"k2", 5}}))
	require.Nil(t, e.segment(testFp, "seg.one", 5, []segKey{{"k2", 4}}, nil))
	d = e.dump()
	assert.NotContains(t, d[sk[1]].Scores, "k2")
	assert.Equal(t, float64(5), d[sk[2]].Scores["k2"])
}

// A key in both lists of one call ends active: add wins within one response.
func TestSegmentAddWinsSameCall(t *testing.T) {
	e := newScriptEnv(t)
	sk := e.keys.SegmentKeys("s")
	require.Nil(t, e.segment(testFp, "s", noCursor, []segKey{{"k", 5}}, []segKey{{"k", 5}}))
	d := e.dump()
	assert.Equal(t, float64(5), d[sk[1]].Scores["k"], "active at cn")
	assert.Empty(t, d[sk[2]].Scores, "no tombstone")
	assert.Empty(t, d[sk[3]].Scores, "no segat entry")
}

// Across calls at an equal cn the existing state is kept: a replayed add never replaces a tombstone.
func TestSegmentReplayAddAfterRemoveKeepsTombstone(t *testing.T) {
	e := newScriptEnv(t)
	sk := e.keys.SegmentKeys("s")
	require.Nil(t, e.segment(testFp, "s", noCursor, nil, []segKey{{"k", 5}}))
	require.Nil(t, e.segment(testFp, "s", noCursor, []segKey{{"k", 5}}, nil))
	d := e.dump()
	assert.Empty(t, d[sk[1]].Scores, "no active key")
	assert.Equal(t, float64(5), d[sk[2]].Scores["k"], "tombstone kept")
}

// Across calls at an equal cn the existing state is kept: a replayed removal never replaces an active key.
func TestSegmentReplayRemoveAfterAddKeepsActive(t *testing.T) {
	e := newScriptEnv(t)
	sk := e.keys.SegmentKeys("s")
	require.Nil(t, e.segment(testFp, "s", noCursor, []segKey{{"k", 5}}, nil))
	require.Nil(t, e.segment(testFp, "s", noCursor, nil, []segKey{{"k", 5}}))
	d := e.dump()
	assert.Equal(t, float64(5), d[sk[1]].Scores["k"], "active kept")
	assert.Empty(t, d[sk[2]].Scores, "no tombstone")
}

// A higher cn wins in either direction; a lower cn is ignored.
func TestSegmentHigherCnWinsLowerIgnored(t *testing.T) {
	e := newScriptEnv(t)
	sk := e.keys.SegmentKeys("s")
	require.Nil(t, e.segment(testFp, "s", noCursor, []segKey{{"k", 5}}, nil))
	require.Nil(t, e.segment(testFp, "s", noCursor, nil, []segKey{{"k", 6}}))
	d := e.dump()
	assert.Empty(t, d[sk[1]].Scores, "removal at the higher cn")
	assert.Equal(t, float64(6), d[sk[2]].Scores["k"])

	require.Nil(t, e.segment(testFp, "s", noCursor, []segKey{{"k", 4}}, nil))
	d = e.dump()
	assert.Empty(t, d[sk[1]].Scores, "a lower add is ignored")
	assert.Equal(t, float64(6), d[sk[2]].Scores["k"], "tombstone unchanged by a lower add")

	require.Nil(t, e.segment(testFp, "s", noCursor, []segKey{{"k", 7}}, nil))
	d = e.dump()
	assert.Equal(t, float64(7), d[sk[1]].Scores["k"], "a higher add wins")
	assert.Empty(t, d[sk[2]].Scores, "tombstone removed by the higher add")
}

// segment tombstones never expire in Redis (FME-22637): a boot must see every removal that Bolt still serves
func TestScriptSegmentTombstoneDoesNotExpire(t *testing.T) {
	e := newScriptEnv(t)
	sk := e.keys.SegmentKeys("s")

	require.Nil(t, e.segmentWithRetention(testFp, testLongRetention, "s", 2, []segKey{{"keep", 1}}, []segKey{{"old", 2}}))
	d := e.dump()
	assert.Contains(t, d[sk[2]].Scores, "old")
	base := updatedAt(t, d, e.keys.Meta())
	e.advanceClock(t, base, func() error { return e.segmentWithRetention(testFp, testLongRetention, "s", -1, nil, nil) })

	require.Nil(t, e.segmentWithRetention(testFp, 0, "s", -1, nil, nil))
	d = e.dump()
	assert.Contains(t, d[sk[2]].Scores, "old", "kept even with a zero retention")
	assert.Contains(t, d[sk[3]].Scores, "old")
	assert.Contains(t, d[sk[1]].Scores, "keep")
}

func TestScriptEnvironmentMismatchWritesNothing(t *testing.T) {
	e := newScriptEnv(t)
	require.Nil(t, e.flags(testFp, 5, ent{"a", 5, false, `{"v":1}`}))
	require.Nil(t, e.segment(testFp, "s", 1, []segKey{{"k", 1}}, nil))
	before := e.dump()

	err := e.flags("fp-B", 9, ent{"a", 9, false, `{"v":2}`}, ent{"new", 9, false, `{}`})
	require.NotNil(t, err)
	assert.True(t, ErrorHasMarker(err, EnvMismatchMarker), err.Error())

	err = e.rbs("fp-B", 9, ent{"r", 9, false, `{}`})
	require.NotNil(t, err)
	assert.True(t, ErrorHasMarker(err, EnvMismatchMarker), err.Error())

	err = e.segment("fp-B", "s", 9, []segKey{{"x", 9}}, nil)
	require.NotNil(t, err)
	assert.True(t, ErrorHasMarker(err, EnvMismatchMarker), err.Error())

	assert.Equal(t, before, e.dump())
}

func TestScriptUpdatedAtSetOnApplyNotOnRefusal(t *testing.T) {
	e := newScriptEnv(t)
	meta := func() map[string]string { return e.dump()[e.keys.Meta()].Fields }

	require.Nil(t, e.flags(testFp, 5, ent{"a", 5, false, `{"v":1}`}))
	applied := updatedAt(t, e.dump(), e.keys.Meta())
	e.advanceClock(t, applied, func() error { return e.flags(testFp, 5, ent{"a", 5, false, `{"v":1}`}) })
	mark := meta()[UpdatedAtField]

	err := e.flags("fp-B", 9, ent{"a", 9, false, `{"v":2}`})
	require.NotNil(t, err)
	assert.True(t, ErrorHasMarker(err, EnvMismatchMarker), err.Error())
	assert.Equal(t, mark, meta()[UpdatedAtField], "a refused call must not move updatedAtMs")
}

func TestSegmentScriptUpdatedAtNotSetOnRefusal(t *testing.T) {
	e := newScriptEnv(t)
	meta := func() map[string]string { return e.dump()[e.keys.Meta()].Fields }

	require.Nil(t, e.segment(testFp, "s", 1, []segKey{{"k", 1}}, nil))
	applied := updatedAt(t, e.dump(), e.keys.Meta())
	e.advanceClock(t, applied, func() error { return e.segment(testFp, "s", 1, []segKey{{"k", 1}}, nil) })
	mark := meta()[UpdatedAtField]

	before := e.dump()
	err := e.segment("fp-B", "s", 2, []segKey{{"k", 2}}, nil)
	require.NotNil(t, err)
	assert.True(t, ErrorHasMarker(err, EnvMismatchMarker), err.Error())
	assert.Equal(t, mark, meta()[UpdatedAtField], "a refused call must not move updatedAtMs")
	assert.Equal(t, before, e.dump())
}

func TestScriptBadArgsWritesNothing(t *testing.T) {
	e := newScriptEnv(t)

	// Seed valid state so a partial write would be visible as a change
	require.Nil(t, e.flags(testFp, 1, ent{"seed", 1, false, `{}`}))
	require.Nil(t, e.segment(testFp, "s", 1, []segKey{{"seedk", 1}}, nil))
	before := e.dump()

	// ARGV layout: 1 fp, 2 retention, 3 cursorField, 4 cursor, 5 n, then per entity name, cn, removed, json
	args := entityArgs(testFp, testRetention, e.keys.FlagCursorField(), 5, ent{"a", 5, false, `{}`})
	err := e.client.Eval(FlagScript, e.fenceKeys(e.keys.FlagScriptKeys()), fenceArgs(args[:len(args)-1]))
	require.NotNil(t, err)
	assert.True(t, ErrorHasMarker(err, BadArgsMarker), err.Error())

	args = entityArgs(testFp, testRetention, e.keys.FlagCursorField(), 5, ent{"a", 5, false, `{}`})
	args[4] = "x"
	err = e.client.Eval(FlagScript, e.fenceKeys(e.keys.FlagScriptKeys()), fenceArgs(args))
	require.NotNil(t, err)
	assert.True(t, ErrorHasMarker(err, BadArgsMarker), err.Error())

	// Non-numeric change number and invalid removed flag, both must be refused before any write
	args = entityArgs(testFp, testRetention, e.keys.FlagCursorField(), 5, ent{"a", 5, false, `{}`})
	args[6] = "nope"
	err = e.client.Eval(FlagScript, e.fenceKeys(e.keys.FlagScriptKeys()), fenceArgs(args))
	require.NotNil(t, err)
	assert.True(t, ErrorHasMarker(err, BadArgsMarker), err.Error())

	args = entityArgs(testFp, testRetention, e.keys.FlagCursorField(), 5, ent{"a", 5, false, `{}`})
	args[7] = "2"
	err = e.client.Eval(FlagScript, e.fenceKeys(e.keys.FlagScriptKeys()), fenceArgs(args))
	require.NotNil(t, err)
	assert.True(t, ErrorHasMarker(err, BadArgsMarker), err.Error())

	// Segment ARGV: 1 fp, 2 retention, 3 name, 4 cursorField, 5 cursor, 6 nAdd, 7 nRem, then (key, cn) pairs
	sargs := segmentArgs(testFp, testRetention, "s", e.keys.SegmentCursorField("s"), 1, []segKey{{"k", 1}}, nil)
	err = e.client.Eval(SegmentScript, e.fenceKeys(e.keys.SegmentKeys("s")), fenceArgs(append(sargs, "extra")))
	require.NotNil(t, err)
	assert.True(t, ErrorHasMarker(err, BadArgsMarker), err.Error())

	sargs = segmentArgs(testFp, testRetention, "s", e.keys.SegmentCursorField("s"), 1, []segKey{{"k", 1}}, nil)
	sargs[8] = "nope"
	err = e.client.Eval(SegmentScript, e.fenceKeys(e.keys.SegmentKeys("s")), fenceArgs(sargs))
	require.NotNil(t, err)
	assert.True(t, ErrorHasMarker(err, BadArgsMarker), err.Error())

	assert.Equal(t, before, e.dump(), "refused calls must not change any stored key")
}

func TestScriptCursorOnlyMovesForward(t *testing.T) {
	e := newScriptEnv(t)
	fk := e.keys.FlagScriptKeys()
	sk := e.keys.SegmentKeys("s")

	for _, step := range []struct{ send, want string }{{"10", "10"}, {"5", "10"}, {"-1", "10"}, {"10", "10"}, {"11", "11"}} {
		cursor, err := strconv.ParseInt(step.send, 10, 64)
		require.Nil(t, err)
		require.Nil(t, e.flags(testFp, cursor))
		require.Nil(t, e.segment(testFp, "s", cursor, nil, nil))
		d := e.dump()
		assert.Equal(t, step.want, d[fk[0]].Fields["flags.till"], "send %s", step.send)
		assert.Equal(t, step.want, d[sk[0]].Fields["seg.s.till"], "send %s", step.send)
	}
}

func TestScriptCreatesOnlyDocumentedKeys(t *testing.T) {
	e := newScriptEnv(t)

	require.Nil(t, e.flags(testFp, 3, ent{"f1", 2, false, `{}`}, ent{"f2", 3, true, `{}`}))
	require.Nil(t, e.rbs(testFp, 3, ent{"r1", 2, false, `{}`}, ent{"r2", 3, true, `{}`}))
	require.Nil(t, e.segment(testFp, "seg.x", 3, []segKey{{"k1", 1}, {"k2", 1}}, []segKey{{"k2", 3}}))

	want := map[string]bool{}
	for _, list := range [][]string{e.keys.FlagKeys(), e.keys.RuleBasedSegmentKeys(), e.keys.SegmentKeys("seg.x")} {
		for _, k := range list {
			want[k] = true
		}
	}
	wantList := []string{}
	for k := range want {
		wantList = append(wantList, k)
	}
	sort.Strings(wantList)
	assert.Equal(t, wantList, e.names())
}

func TestScriptTombstoneClockNotRefreshedByResend(t *testing.T) {
	e := newScriptEnv(t)
	sk := e.keys.SegmentKeys("s")
	fk := e.keys.FlagScriptKeys()

	require.Nil(t, e.segment(testFp, "s", 2, nil, []segKey{{"k", 2}}))
	d := e.dump()
	tomb := updatedAt(t, d, sk[0])
	assert.Equal(t, map[string]float64{"k": tomb}, d[sk[3]].Scores, fmt.Sprint(d[sk[3]]))

	e.advanceClock(t, tomb, func() error { return e.segment(testFp, "s", 2, nil, []segKey{{"k", 2}}) })
	assert.Equal(t, map[string]float64{"k": tomb}, e.dump()[sk[3]].Scores, "resend must not refresh the segment tombstone clock")

	require.Nil(t, e.flags(testFp, 2, ent{"f", 2, true, `{}`}))
	d = e.dump()
	flagTomb := updatedAt(t, d, fk[0])
	assert.Equal(t, map[string]float64{"f": flagTomb}, d[fk[3]].Scores)

	e.advanceClock(t, flagTomb, func() error { return e.flags(testFp, 2, ent{"f", 2, true, `{}`}) })
	assert.Equal(t, map[string]float64{"f": flagTomb}, e.dump()[fk[3]].Scores, "resend must not refresh the flag tombstone clock")
}

func TestResetOnlyDeletesOwnNamespace(t *testing.T) {
	a := newScriptEnv(t)
	b := a.with("other-env")
	b.seedLease(testOwner, testToken)

	require.Nil(t, a.flags(testFp, 1, ent{"f", 1, false, `{}`}))
	require.Nil(t, a.segment(testFp, "s", 1, []segKey{{"k", 1}}, nil))
	require.Nil(t, b.flags(testFp, 1, ent{"f", 1, false, `{}`}))
	require.Nil(t, a.client.Set("SPLITIO.split.x", "value", 0))

	require.Nil(t, a.client.Eval(wipeScript, nil, strings.TrimSuffix(a.keys.Meta(), "meta")+"*"))

	for _, name := range a.names() {
		assert.NotContains(t, name, "{SPLITIO_PROXY."+a.keys.Env()+"}", name)
	}
	assert.Contains(t, a.names(), b.keys.FlagScriptKeys()[1])
	assert.Contains(t, a.names(), b.keys.Lease(), "the other namespace keeps its lease")
	assert.Contains(t, a.names(), a.prefix+".SPLITIO.split.x")
	assert.Len(t, a.names(), 5)
}

func TestWriterCrashBetweenSegmentChunks(t *testing.T) {
	e := newScriptEnv(t)
	sk := e.keys.SegmentKeys("seg.one")

	// the first chunk registers the name with cursor -1, so a crash here leaves a name that Reset and purge can see
	require.Nil(t, e.segment(testFp, "seg.one", noCursor, []segKey{{"k1", 1}}, nil))
	d := e.dump()
	assert.Equal(t, map[string]float64{"k1": 1}, d[sk[1]].Scores)
	assert.Equal(t, "-1", d[sk[0]].Fields["seg.seg.one.till"], "partially written segment keeps cursor -1")
	assert.True(t, ErrorHasMarker(e.client.Eval(SegmentCheckScript, sk, 1, "seg.one", 0), countMismatchMarker), "a partially written segment is treated as missing")

	require.Nil(t, e.segment(testFp, "seg.one", 1, []segKey{{"k2", 1}}, nil))
	d = e.dump()
	assert.Equal(t, "1", d[sk[0]].Fields["seg.seg.one.till"])
}

// segEval is one SegmentScript call as the writer sent it: the cursor ARGV and the adds and removes it carried
type segEval struct {
	cursor int64
	adds   []string
	rems   []string
}

// segmentCallRecorder records the SegmentScript calls made through the Writer and can fail them from a given call on.
// A failing call is not forwarded to Redis, which simulates a crash or a chunk that never lands.
type segmentCallRecorder struct {
	Client
	failFrom int
	calls    []segEval
	seen     int
}

func (c *segmentCallRecorder) Eval(script string, keys []string, args ...interface{}) error {
	if script != SegmentScript {
		return c.Client.Eval(script, keys, args...)
	}
	c.seen++
	if c.failFrom > 0 && c.seen >= c.failFrom {
		return errors.New("simulated crash between segment chunks")
	}
	// buildSegmentArgs layout: fingerprint, retention, name, cursorField, cursor, nAdds, nRems, then key,cn pairs
	nAdds, nRems := args[5].(int), args[6].(int)
	call := segEval{cursor: args[4].(int64)}
	for i := 0; i < nAdds+nRems; i++ {
		key := args[7+2*i].(string)
		if i < nAdds {
			call.adds = append(call.adds, key)
		} else {
			call.rems = append(call.rems, key)
		}
	}
	c.calls = append(c.calls, call)
	return c.Client.Eval(script, keys, args...)
}

func TestResetAfterPartialSegmentWriteLeavesNoKeys(t *testing.T) {
	e := newScriptEnv(t)
	sk := e.keys.SegmentKeys("seg.one")
	field := e.keys.SegmentCursorField("seg.one")
	e.seedLease(testOwner, testToken)

	// two chunks of one key each; chunk 2 never lands, so the write stops after chunk 1
	rc := &segmentCallRecorder{Client: e.client, failFrom: 2}
	opts := DefaultOptions()
	opts.ChunkSize = 1
	opts.MaxAttempts = 1
	opts.Owner, opts.Token = testOwner, testToken
	w, err := NewWriter(withScores(rc), e.keys, testFp, opts, logging.NewLogger(nil))
	require.Nil(t, err)
	_, err = w.writeSegment("seg.one", []segKey{{"k1", 1}, {"k2", 1}}, nil, 1, false)
	require.ErrorIs(t, err, errDropped, "an unclassified failure on chunk 2 drops the change")
	require.Len(t, rc.calls, 1, "exactly chunk 1 reached Redis")
	assert.Equal(t, noCursor, rc.calls[0].cursor, "chunk 1 carries no real cursor")

	d := e.dump()
	assert.Equal(t, "-1", d[sk[0]].Fields[field], "chunk 1 registered the name with cursor -1")
	assert.Equal(t, map[string]float64{"k1": 1}, d[sk[1]].Scores, "chunk 1 data is written and chunk 2 data is not")

	w2Opts := DefaultOptions()
	w2Opts.Owner, w2Opts.Token = testOwner, testToken
	w2, err := NewWriter(withScores(e.client), e.keys, testFp, w2Opts, logging.NewLogger(nil))
	require.Nil(t, err)
	require.Nil(t, w2.Reset())

	// the meta hash stays (it holds fence and fingerprint), but the segment's data keys are gone and its cursor field is cleared
	names := e.names()
	for _, k := range sk[1:] {
		assert.NotContains(t, names, k, "Reset removes every key of the partially written segment")
	}
	assert.NotContains(t, e.dump()[sk[0]].Fields, field, "Reset clears the segment cursor from meta")
}

func TestScriptSegmentCheckDetectsMissingKeys(t *testing.T) {
	e := newScriptEnv(t)
	sk := e.keys.SegmentKeys("seg.one")

	err := e.client.Eval(SegmentCheckScript, sk, 0, "seg.one", 0)
	assert.True(t, ErrorHasMarker(err, countMismatchMarker), "unknown segment")

	require.Nil(t, e.segment(testFp, "seg.one", 1, []segKey{{"k1", 1}, {"k2", 1}}, nil))
	assert.Nil(t, e.client.Eval(SegmentCheckScript, sk, 2, "seg.one", 0))
	err = e.client.Eval(SegmentCheckScript, sk, 3, "seg.one", 0)
	assert.True(t, ErrorHasMarker(err, countMismatchMarker), "count differs")
}

func TestScriptRuleBasedSegmentArchivedKeptThenExpired(t *testing.T) {
	e := newScriptEnv(t)
	rk := e.keys.RuleBasedSegmentScriptKeys()

	require.Nil(t, e.rbsWithRetention(testFp, testLongRetention, 10, ent{"gone", 10, true, `{"status":"ARCHIVED"}`}, ent{"live", 9, false, `{"status":"ACTIVE"}`}))
	d := e.dump()
	assert.Equal(t, `{"status":"ARCHIVED"}`, d[rk[1]].Fields["gone"])
	assert.Equal(t, updatedAt(t, d, e.keys.Meta()), d[rk[3]].Scores["gone"], "the tombstone is scored with the Redis clock")
	assert.NotContains(t, d[rk[3]].Scores, "live")

	require.Nil(t, e.rbsWithRetention(testFp, testLongRetention, -1))
	d = e.dump()
	assert.Contains(t, d[rk[1]].Fields, "gone", "kept under a long retention")
	assert.Contains(t, d[rk[2]].Scores, "gone")
	assert.Contains(t, d[rk[3]].Scores, "gone")

	require.Nil(t, e.rbsWithRetention(testFp, 0, -1))
	d = e.dump()
	assert.NotContains(t, d[rk[1]].Fields, "gone", "expired on the next purge with retention 0")
	assert.NotContains(t, d[rk[2]].Scores, "gone")
	assert.NotContains(t, d, rk[3])
	assert.Contains(t, d[rk[1]].Fields, "live")
	assert.Contains(t, d[rk[2]].Scores, "live")
}

func TestSegmentCheckUsesCursorField(t *testing.T) {
	e := newScriptEnv(t)
	sk := e.keys.SegmentKeys("seg.one")
	field := e.keys.SegmentCursorField("seg.one")
	check := func(count int64) error { return e.client.Eval(SegmentCheckScript, sk, count, "seg.one", 0) }

	require.Nil(t, e.client.Eval(`redis.call('ZADD', KEYS[1], 1, 'k1') return 1`, sk[1:2]))
	assert.True(t, ErrorHasMarker(check(1), countMismatchMarker), "cursor field missing")

	require.Nil(t, e.client.Eval(`redis.call('HSET', KEYS[1], ARGV[1], '-1') return 1`, sk[0:1], field))
	assert.True(t, ErrorHasMarker(check(1), countMismatchMarker), "cursor field -1 is partial")

	require.Nil(t, e.client.Eval(`redis.call('HSET', KEYS[1], ARGV[1], '3') return 1`, sk[0:1], field))
	assert.Nil(t, check(1), "cursor >= 0 and matching count is intact")
	assert.True(t, ErrorHasMarker(check(2), countMismatchMarker), "count differs")

	require.Nil(t, e.segment(testFp, "seg.empty", 4, nil, nil))
	assert.Nil(t, e.client.Eval(SegmentCheckScript, e.keys.SegmentKeys("seg.empty"), 0, "seg.empty", 0), "empty segment with cursor >= 0 is intact")

	for _, n := range e.names() {
		assert.False(t, strings.HasSuffix(n, ".segments"), "no .segments key: %s", n)
	}
}

func TestScriptMetaWrongTypeIsTypedDataWrongTypeIsTyped(t *testing.T) {
	e := newScriptEnv(t)
	fk := e.keys.FlagScriptKeys()
	cf := e.keys.FlagCursorField()
	args := entityArgs(testFp, testRetention, cf, 6, ent{"a", 5, false, `{}`})
	require.Nil(t, e.client.Eval(`return redis.call('SET', KEYS[1], 'x')`, fk[0:1]))
	err := e.client.Eval(FlagScript, e.fenceKeys(fk), fenceArgs(args))
	assert.True(t, ErrorHasMarker(err, MetaWrongTypeMarker), "meta WRONGTYPE must return the typed marker, got %v", err)
	require.Nil(t, e.client.Eval(`return redis.call('DEL', KEYS[1])`, fk[0:1]))
	e.seedLease(testOwner, testToken)
	require.Nil(t, e.client.Eval(`return redis.call('SET', KEYS[1], 'x')`, fk[1:2]))
	err = e.client.Eval(FlagScript, e.fenceKeys(fk), fenceArgs(args))
	assert.True(t, ErrorHasMarker(err, DataWrongTypeMarker), "entity WRONGTYPE must return its own typed marker, got %v", err)
	assert.False(t, ErrorHasMarker(err, MetaWrongTypeMarker), "entity WRONGTYPE must not carry the meta marker")
}

// F3-03: a data, index or removal key of another type is refused before the first write, so no earlier HSET survives
func TestScriptEntityKeyWrongTypeWritesNothing(t *testing.T) {
	flagArgs := func(e *scriptEnv) []interface{} {
		return entityArgs(testFp, testRetention, e.keys.FlagCursorField(), 6, ent{"a", 5, false, `{}`})
	}
	segArgs := func(e *scriptEnv) []interface{} {
		return segmentArgs(testFp, testRetention, "s", e.keys.SegmentCursorField("s"), 6, []segKey{{"k", 5}}, []segKey{{"r", 5}})
	}
	cases := []struct {
		name   string
		script string
		keys   func(*scriptEnv) []string
		args   func(*scriptEnv) []interface{}
		bad    int
	}{
		{"flag data", FlagScript, func(e *scriptEnv) []string { return e.keys.FlagScriptKeys() }, flagArgs, 1},
		{"flag index", FlagScript, func(e *scriptEnv) []string { return e.keys.FlagScriptKeys() }, flagArgs, 2},
		{"flag removed", FlagScript, func(e *scriptEnv) []string { return e.keys.FlagScriptKeys() }, flagArgs, 3},
		{"flag purged", FlagScript, func(e *scriptEnv) []string { return e.keys.FlagScriptKeys() }, flagArgs, 4},
		{"rbs purged", RuleBasedSegmentScript, func(e *scriptEnv) []string { return e.keys.RuleBasedSegmentScriptKeys() }, flagArgs, 4},
		{"segment active", SegmentScript, func(e *scriptEnv) []string { return e.keys.SegmentKeys("s") }, segArgs, 1},
		{"segment removed", SegmentScript, func(e *scriptEnv) []string { return e.keys.SegmentKeys("s") }, segArgs, 2},
		{"segment clock", SegmentScript, func(e *scriptEnv) []string { return e.keys.SegmentKeys("s") }, segArgs, 3},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newScriptEnv(t)
			keys := c.keys(e)
			require.Nil(t, e.client.Eval(`return redis.call('SET', KEYS[1], 'x')`, keys[c.bad+0:c.bad+1]))
			before := e.dump()
			err := e.client.Eval(c.script, e.fenceKeys(keys), fenceArgs(c.args(e)))
			assert.True(t, ErrorHasMarker(err, DataWrongTypeMarker), "got %v", err)
			assert.Equal(t, before, e.dump(), "a refused call writes nothing, not even the fingerprint or the cursor")
		})
	}
}

// F3-01: a stored cursor that is not a valid script integer counts as -1, so a no-expectation write repairs it.
func TestScriptNonNumericStoredTillIsMinusOne(t *testing.T) {
	for _, stored := range []string{"abc", "1e300"} {
		t.Run(stored, func(t *testing.T) {
			e := newScriptEnv(t)
			setTill := func(field string) {
				t.Helper()
				require.Nil(t, e.client.Eval(`return redis.call('HSET', KEYS[1], ARGV[1], ARGV[2])`, []string{e.keys.Meta()}, field, stored))
			}
			till := func(field string) string { return e.dump()[e.keys.Meta()].Fields[field] }

			setTill(e.keys.FlagCursorField())
			require.Nil(t, e.flags(testFp, 5, ent{"a", 5, false, `{}`}))
			assert.Equal(t, "5", till(e.keys.FlagCursorField()), "the flag script replaces the corrupt cursor")

			setTill(e.keys.SegmentCursorField("s"))
			if stored == "abc" {
				err := e.client.Eval(SegmentCheckScript, e.keys.SegmentKeys("s"), 0, "s", 0)
				assert.True(t, ErrorHasMarker(err, countMismatchMarker), "the check script reports a mismatch, got %v", err)
			}
			require.Nil(t, e.segment(testFp, "s", 7, []segKey{{"k", 7}}, nil))
			assert.Equal(t, "7", till(e.keys.SegmentCursorField("s")), "the segment script replaces the corrupt cursor")
		})
	}
}

// F3-10: the check script checks the meta key type like the other scripts
func TestSegmentCheckScriptMetaWrongType(t *testing.T) {
	e := newScriptEnv(t)
	require.Nil(t, e.client.Eval(`return redis.call('SET', KEYS[1], 'x')`, e.keys.SegmentKeys("s")[0:1]))
	err := e.client.Eval(SegmentCheckScript, e.keys.SegmentKeys("s"), 0, "s", 0)
	assert.True(t, ErrorHasMarker(err, MetaWrongTypeMarker), "got %v", err)
}

// F3-09: numbers past 15 digits would be rounded by Lua doubles, so the scripts refuse them
func TestScriptRefusesTooLongIntegers(t *testing.T) {
	e := newScriptEnv(t)
	cf := e.keys.FlagCursorField()
	cursor := func(v string) error {
		args := entityArgs(testFp, testRetention, cf, 6, ent{"a", 5, false, `{}`})
		args[3] = v
		return e.client.Eval(FlagScript, e.fenceKeys(e.keys.FlagScriptKeys()), fenceArgs(args))
	}
	assert.True(t, ErrorHasMarker(cursor("9007199254740993"), BadArgsMarker), "16 digits")
	assert.True(t, ErrorHasMarker(cursor("-1000000000000000"), BadArgsMarker), "16 digits with a sign")
	assert.Nil(t, cursor("999999999999999"), "15 digits are accepted")
	assert.Equal(t, "999999999999999", e.dump()[e.keys.Meta()].Fields[cf])
}

func TestScriptRejectsInvalidNumbers(t *testing.T) {
	e := newScriptEnv(t)
	fk := e.keys.FlagScriptKeys()
	cf := e.keys.FlagCursorField()
	rejected := func(err error) {
		t.Helper()
		assert.True(t, ErrorHasMarker(err, BadArgsMarker), "expected PROXY_BAD_ARGS, got %v", err)
		assert.Empty(t, e.names(), "a rejected call writes nothing")
	}

	rejected(e.client.Eval(FlagScript, e.fenceKeys(fk), fenceArgs(entityArgs(testFp, -1, cf, 6, ent{"a", 5, false, `{}`}))))

	cursorText := entityArgs(testFp, testRetention, cf, 6, ent{"a", 5, false, `{}`})
	cursorText[3] = "1.5"
	rejected(e.client.Eval(FlagScript, e.fenceKeys(fk), fenceArgs(cursorText)))

	countText := entityArgs(testFp, testRetention, cf, 6, ent{"a", 5, false, `{}`})
	countText[4] = "1e3"
	rejected(e.client.Eval(FlagScript, e.fenceKeys(fk), fenceArgs(countText)))

	entityCn := entityArgs(testFp, testRetention, cf, 6, ent{"a", 5, false, `{}`})
	entityCn[6] = "1.5"
	rejected(e.client.Eval(FlagScript, e.fenceKeys(fk), fenceArgs(entityCn)))

	sk := e.keys.SegmentKeys("seg.one")
	segRetention := segmentArgs(testFp, -1, "seg.one", e.keys.SegmentCursorField("seg.one"), 1, []segKey{{"k1", 1}}, nil)
	rejected(e.client.Eval(SegmentScript, e.fenceKeys(sk), fenceArgs(segRetention)))

	segCount := segmentArgs(testFp, testRetention, "seg.one", e.keys.SegmentCursorField("seg.one"), 1, []segKey{{"k1", 1}}, nil)
	segCount[5] = "1.5"
	rejected(e.client.Eval(SegmentScript, e.fenceKeys(sk), fenceArgs(segCount)))

	flagExpected := append(buildEntityArgs(testFp, testRetention, cf, 6, []entity{{name: "a", cn: 5, json: `{}`}}), "1.5")
	rejected(e.client.Eval(FlagScript, e.fenceKeys(fk), fenceArgs(flagExpected)))

	segExpected := append(buildSegmentArgs(testFp, testRetention, "seg.one", e.keys.SegmentCursorField("seg.one"), 1, []segKey{{"k1", 1}}, nil), "1.5")
	rejected(e.client.Eval(SegmentScript, e.fenceKeys(sk), fenceArgs(segExpected)))

	validExpected := append(buildEntityArgs(testFp, testRetention, cf, 6, []entity{{name: "a", cn: 5, json: `{}`}}), noCursor)
	require.NoError(t, e.client.Eval(FlagScript, e.fenceKeys(fk), fenceArgs(validExpected)))
}

func TestSegmentRegisteredOnFirstChunk(t *testing.T) {
	e := newScriptEnv(t)
	sk := e.keys.SegmentKeys("seg.one")
	field := e.keys.SegmentCursorField("seg.one")

	require.Nil(t, e.segment(testFp, "seg.one", noCursor, []segKey{{"k1", 1}}, nil))
	assert.Equal(t, "-1", e.dump()[sk[0]].Fields[field], "first chunk registers the name with cursor -1")

	require.Nil(t, e.segment(testFp, "seg.one", 10, []segKey{{"k2", 10}}, nil))
	assert.Equal(t, "10", e.dump()[sk[0]].Fields[field], "last chunk sets the cursor")

	require.Nil(t, e.segment(testFp, "seg.one", noCursor, []segKey{{"k3", 10}}, nil))
	assert.Equal(t, "10", e.dump()[sk[0]].Fields[field], "a later first chunk never lowers the cursor")
}

func TestSegmentTieAcrossChunks(t *testing.T) {
	e := newScriptEnv(t)
	e.seedLease(testOwner, testToken)

	addThenRemove := e.keys.SegmentKeys("seg.add")
	require.Nil(t, e.segment(testFp, "seg.add", noCursor, []segKey{{"k1", 5}}, nil))
	require.Nil(t, e.segment(testFp, "seg.add", 5, nil, []segKey{{"k1", 5}}))
	d := e.dump()
	assert.Equal(t, map[string]float64{"k1": 5}, d[addThenRemove[1]].Scores, "the existing add stays on an equal cn")
	assert.Empty(t, d[addThenRemove[2]].Scores)

	removeThenAdd := e.keys.SegmentKeys("seg.rem")
	require.Nil(t, e.segment(testFp, "seg.rem", noCursor, nil, []segKey{{"k2", 5}}))
	require.Nil(t, e.segment(testFp, "seg.rem", 5, []segKey{{"k2", 5}}, nil))
	d = e.dump()
	assert.Empty(t, d[removeThenAdd[1]].Scores, "the existing tombstone stays on an equal cn")
	assert.Equal(t, map[string]float64{"k2": 5}, d[removeThenAdd[2]].Scores)

	lower := e.keys.SegmentKeys("seg.low")
	require.Nil(t, e.segment(testFp, "seg.low", noCursor, []segKey{{"k3", 9}}, nil))
	require.Nil(t, e.segment(testFp, "seg.low", 9, nil, []segKey{{"k3", 4}}))
	d = e.dump()
	assert.Equal(t, map[string]float64{"k3": 9}, d[lower[1]].Scores, "a lower cn arriving later is ignored")
	assert.Empty(t, d[lower[2]].Scores)

	// one segment in three chunks: the chunks go out in order and only the last one carries the real cursor
	rc := &segmentCallRecorder{Client: e.client}
	opts := DefaultOptions()
	opts.ChunkSize = 1
	opts.Owner, opts.Token = testOwner, testToken
	w, err := NewWriter(withScores(rc), e.keys, testFp, opts, logging.NewLogger(nil))
	require.Nil(t, err)
	_, err = w.writeSegment("seg.chunk", []segKey{{"k4", 5}, {"k5", 5}}, []segKey{{"k4", 5}}, 5, false)
	require.Nil(t, err)
	require.Len(t, rc.calls, 3, "one Eval per chunk")
	assert.Equal(t, segEval{cursor: noCursor, adds: []string{"k4"}}, rc.calls[0], "chunk 1 is the first add, no real cursor")
	assert.Equal(t, segEval{cursor: noCursor, adds: []string{"k5"}}, rc.calls[1], "chunk 2 is the second add, no real cursor")
	assert.Equal(t, segEval{cursor: 5, rems: []string{"k4"}}, rc.calls[2], "the last chunk is the remove and carries the cursor")
	chunk := e.keys.SegmentKeys("seg.chunk")
	d = e.dump()
	assert.Equal(t, map[string]float64{"k4": 5, "k5": 5}, d[chunk[1]].Scores, "the add of k4 stays active on an equal cn across chunks")
	assert.Empty(t, d[chunk[2]].Scores, "no tombstone")
}

func TestRetentionUsesRedisTime(t *testing.T) {
	e := newScriptEnv(t)
	fk := e.keys.FlagScriptKeys()

	require.Nil(t, e.flagsWithRetention(testFp, testLongRetention, 6, ent{"a", 5, true, `{"a":1}`}))
	assert.Contains(t, e.dump()[fk[3]].Scores, "a", "tombstone kept under a long window")
	require.Nil(t, e.flagsWithRetention(testFp, 0, 6))
	assert.NotContains(t, e.dump()[fk[3]].Scores, "a", "retentionMs=0 purges the earlier tombstone on the next call")

	require.Nil(t, e.flagsWithRetention(testFp, testLongRetention, 7, ent{"b", 6, true, `{"b":1}`}))
	deadline := time.Now().Add(2 * time.Second)
	for {
		require.Nil(t, e.flagsWithRetention(testFp, 1, 7))
		if _, ok := e.dump()[fk[3]].Scores["b"]; !ok {
			break
		}
		require.True(t, time.Now().Before(deadline), "tombstone b not purged within 2s of Redis time")
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPartialRewriteKeepsCursorButFailsCheck(t *testing.T) {
	e := newScriptEnv(t)
	sk := e.keys.SegmentKeys("seg.one")
	field := e.keys.SegmentCursorField("seg.one")

	require.Nil(t, e.segment(testFp, "seg.one", 100, []segKey{{"k1", 1}, {"k2", 1}}, nil))
	require.Nil(t, e.segment(testFp, "seg.one", noCursor, []segKey{{"k3", 2}}, nil))
	assert.Equal(t, "100", e.dump()[sk[0]].Fields[field], "a partial rewrite keeps the old cursor")
	assert.True(t, ErrorHasMarker(e.client.Eval(SegmentCheckScript, sk, 4, "seg.one", 0), countMismatchMarker), "the full count of 4 fails against 3 keys")
}

func TestFrozenNewSegmentCursorMinusOneCheck(t *testing.T) {
	e := newScriptEnv(t)
	sk := e.keys.SegmentKeys("seg.new")

	require.Nil(t, e.segment(testFp, "seg.new", noCursor, []segKey{{"k1", 1}}, nil))
	for i := 0; i < 2; i++ {
		assert.True(t, ErrorHasMarker(e.client.Eval(SegmentCheckScript, sk, 1, "seg.new", 0), countMismatchMarker), "startup check %d asks for a rewrite", i)
	}

	require.Nil(t, e.segment(testFp, "seg.new", 3, []segKey{{"k1", 1}}, nil))
	assert.Nil(t, e.client.Eval(SegmentCheckScript, sk, 1, "seg.new", 0), "a clean write sets the cursor and the check passes")
}

func TestPurgeRefusesForeignFingerprint(t *testing.T) {
	e := newScriptEnv(t)
	require.Nil(t, e.flags(testFp, 5, ent{"a", 5, false, `{"v":1}`}, ent{"gone", 6, true, `{}`}))
	before := e.dump()

	err := e.client.Eval(PurgeScript, e.fenceKeys(e.keys.FlagScriptKeys()), fenceArgs([]interface{}{"fp-B", int64(0), int64(500), int64(1)}))
	require.NotNil(t, err)
	assert.True(t, ErrorHasMarker(err, EnvMismatchMarker), err.Error())
	assert.Equal(t, before, e.dump(), "a foreign fingerprint deletes nothing, even an expired removal")

	w, werr := NewWriter(withScores(e.client), e.keys, "fp-B", wtOptions(), &wtLogger{})
	require.NoError(t, werr)
	assert.ErrorIs(t, w.purge(), ErrEnvironmentMismatch)
	assert.True(t, w.Status().EnvironmentMismatch)
	assert.Equal(t, before, e.dump())
}

func TestPurgeRunsWithoutSource(t *testing.T) {
	e := newScriptEnv(t)
	require.Nil(t, e.flags(testFp, 5, ent{"a", 5, false, `{"v":1}`}, ent{"gone", 6, true, `{}`}))
	time.Sleep(5 * time.Millisecond)

	opts := wtOptions()
	opts.Retention = time.Millisecond
	w, err := NewWriter(withScores(e.client), e.keys, testFp, opts, &wtLogger{})
	require.NoError(t, err)
	require.NoError(t, w.purge())

	fk := e.keys.FlagScriptKeys()
	d := e.dump()
	assert.Contains(t, d[fk[1]].Fields, "a", "a live flag is kept")
	assert.NotContains(t, d[fk[1]].Fields, "gone")
	assert.NotContains(t, d[fk[2]].Scores, "gone")
	assert.NotContains(t, d[fk[3]].Scores, "gone")
}

// boundarySeedScript writes one removal marker: KEYS[1] tombstones (score 1), KEYS[2] removal clock (ARGV[2]).
const boundarySeedScript = `redis.call('ZADD', KEYS[1], 1, ARGV[1])
redis.call('ZADD', KEYS[2], ARGV[2], ARGV[1])
return 1
`

// boundaryClockScript stores the Redis clock in the meta hash field probe, so the test can read it back.
const boundaryClockScript = "\n" + luaPrelude + `redis.call('HSET', KEYS[1], 'probe', nowMs())
return 1
`

func boundaryClock(t *testing.T, e *scriptEnv, meta string) int64 {
	t.Helper()
	require.Nil(t, e.client.Eval(boundaryClockScript, []string{meta}))
	v, err := strconv.ParseInt(e.dump()[meta].Fields["probe"], 10, 64)
	require.Nil(t, err)
	return v
}

// PurgeScript expires a removal marker when its clock score is at or before now - retention (inclusive).
// The markers sit exactly at the cutoff, one below it (expired) and one above it (kept, the retention+1 case).
// The Redis clock is sampled before and after the purge; the attempt is repeated if the millisecond ticked, so the
// cutoff the script uses is known exactly.
func TestScriptPurgeRetentionBoundary(t *testing.T) {
	e := newScriptEnv(t)
	sk := e.keys.SegmentKeys("s")
	meta := e.keys.Meta()
	const retention = int64(1000)
	for attempt := 0; ; attempt++ {
		require.Less(t, attempt, 50, "the Redis clock ticked between the samples on every attempt")
		e.wipe()
		e.seedLease(testOwner, testToken)
		t0 := boundaryClock(t, e, meta)
		cutoff := t0 - retention
		require.Nil(t, e.client.Eval(boundarySeedScript, []string{sk[2], sk[3]}, "at", cutoff))
		require.Nil(t, e.client.Eval(boundarySeedScript, []string{sk[2], sk[3]}, "below", cutoff-1))
		require.Nil(t, e.client.Eval(boundarySeedScript, []string{sk[2], sk[3]}, "above", cutoff+1))
		require.Nil(t, e.client.Eval(PurgeScript, e.fenceKeys(append(slices.Clone(sk), e.keys.PurgeLast())), fenceArgs([]interface{}{testFp, retention, int64(100), int64(0)})))
		if boundaryClock(t, e, meta) != t0 {
			continue
		}
		d := e.dump()
		assert.Equal(t, map[string]float64{"above": float64(cutoff + 1)}, d[sk[3]].Scores, "retention+1 is kept")
		assert.Equal(t, map[string]float64{"above": 1}, d[sk[2]].Scores, "the markers at and below the cutoff left the index")
		count, err := e.client.Get(e.keys.Unprefixed().PurgeLast())
		require.NoError(t, err)
		assert.Equal(t, "2", count, "the at-cutoff and below-cutoff markers were expired, counted in the purge count key")
		assert.NotContains(t, d[meta].Fields, "purgeLast", "the count no longer grows the meta hash")
		return
	}
}

// TestClassifyMisconfIsTransient checks that a MISCONF reply (Redis refuses writes after a failed background save) is
// retried like the other server-state errors instead of being dropped as unknown.
func TestClassifyMisconfIsTransient(t *testing.T) {
	err := errors.New("MISCONF Redis is configured to save RDB snapshots, but it's currently unable to persist to disk. Commands that may modify the data set are disabled.")
	assert.Equal(t, errTransient, classify(err))
}

func TestSegmentCheckDetectsTombstoneCountDifference(t *testing.T) {
	e := newScriptEnv(t)
	sk := e.keys.SegmentKeys("seg.one")

	require.Nil(t, e.segment(testFp, "seg.one", 5, []segKey{{"k1", 1}, {"k2", 1}}, []segKey{{"r1", 2}}))
	assert.Nil(t, e.client.Eval(SegmentCheckScript, sk, 2, "seg.one", 1), "matching active and tombstone counts")
	assert.True(t, ErrorHasMarker(e.client.Eval(SegmentCheckScript, sk, 2, "seg.one", 0), countMismatchMarker), "equal active count, Redis holds one tombstone more")
	assert.True(t, ErrorHasMarker(e.client.Eval(SegmentCheckScript, sk, 2, "seg.one", 2), countMismatchMarker), "equal active count, Redis holds one tombstone fewer (a lost removal)")
}

func TestSegmentCheckBadTombstoneArg(t *testing.T) {
	e := newScriptEnv(t)
	sk := e.keys.SegmentKeys("seg.one")

	require.Nil(t, e.segment(testFp, "seg.one", 5, []segKey{{"k1", 1}}, nil))
	for name, args := range map[string][]interface{}{
		"missing":     {1, "seg.one"},
		"not integer": {1, "seg.one", "x"},
	} {
		err := e.client.Eval(SegmentCheckScript, sk, args...)
		assert.True(t, ErrorHasMarker(err, BadArgsMarker), name)
	}
}

// a repair with a foreign stored fingerprint returns the env mismatch marker and changes nothing
func TestRepairScriptForeignFingerprint(t *testing.T) {
	e := newScriptEnv(t)
	require.NoError(t, e.segment("other-fp", "s1", 5, []segKey{{"a", 5}}, []segKey{{"r", 5}}))
	before := e.dump()

	err := e.client.Eval(SegmentRepairScript, e.fenceKeys(e.keys.SegmentKeys("s1")), fenceArgs([]interface{}{wtFingerprint, e.keys.SegmentCursorField("s1")}))
	assert.True(t, ErrorHasMarker(err, EnvMismatchMarker), "foreign fingerprint must return the env mismatch marker, got %v", err)
	assert.Equal(t, before, e.dump(), "a refused repair deletes nothing and keeps the cursor")
}

// a repair with no stored fingerprint proceeds, and does not write the writer fingerprint
func TestRepairScriptAbsentFingerprint(t *testing.T) {
	e := newScriptEnv(t)
	require.NoError(t, e.segment(wtFingerprint, "s1", 5, []segKey{{"a", 5}}, []segKey{{"r", 5}}))
	require.NoError(t, e.client.Eval("return redis.call('HDEL', KEYS[1], 'fingerprint')", []string{e.keys.Meta()}))

	require.NoError(t, e.client.Eval(SegmentRepairScript, e.fenceKeys(e.keys.SegmentKeys("s1")), fenceArgs([]interface{}{wtFingerprint, e.keys.SegmentCursorField("s1")})))
	d := e.dump()
	s1 := e.keys.SegmentKeys("s1")
	for _, k := range s1[1:] {
		assert.NotContains(t, e.names(), k, "repair deletes the segment key %s", k)
	}
	assert.Equal(t, "-1", d[e.keys.Meta()].Fields[e.keys.SegmentCursorField("s1")], "repair resets the cursor")
	assert.NotContains(t, d[e.keys.Meta()].Fields, "fingerprint", "an absent fingerprint is not written by repair")
}

// a drop with a foreign stored fingerprint returns the env mismatch marker and deletes nothing
func TestDropScriptForeignFingerprint(t *testing.T) {
	e := newScriptEnv(t)
	require.NoError(t, e.segment("other-fp", "s1", 5, []segKey{{"a", 5}}, []segKey{{"r", 5}}))
	before := e.dump()

	err := e.client.Eval(SegmentDropScript, e.fenceKeys(e.keys.SegmentKeys("s1")), fenceArgs([]interface{}{wtFingerprint, "s1"}))
	assert.True(t, ErrorHasMarker(err, EnvMismatchMarker), "foreign fingerprint must return the env mismatch marker, got %v", err)
	assert.Equal(t, before, e.dump(), "a refused drop deletes nothing and keeps the cursor")
}

const delLeaseScript = `return redis.call('DEL', KEYS[1])`

// fencedWriteCall is one fenced write script with a valid call shape, without its lease key and fence ARGV.
type fencedWriteCall struct {
	name   string
	script string
	keys   []string
	args   []interface{}
}

func fencedWriteCalls(e *scriptEnv) []fencedWriteCall {
	return []fencedWriteCall{
		{"flag", FlagScript, e.keys.FlagScriptKeys(), entityArgs(testFp, testRetention, e.keys.FlagCursorField(), 5, ent{"a", 5, false, `{"v":1}`})},
		{"rule-based segment", RuleBasedSegmentScript, e.keys.RuleBasedSegmentScriptKeys(), entityArgs(testFp, testRetention, e.keys.RuleBasedSegmentCursorField(), 5, ent{"r", 5, false, `{"r":1}`})},
		{"segment", SegmentScript, e.keys.SegmentKeys("s"), segmentArgs(testFp, testRetention, "s", e.keys.SegmentCursorField("s"), 5, []segKey{{"k", 5}}, nil)},
		{"segment drop", SegmentDropScript, e.keys.SegmentKeys("s"), []interface{}{testFp, "s"}},
		{"segment repair", SegmentRepairScript, e.keys.SegmentKeys("s"), []interface{}{testFp, e.keys.SegmentCursorField("s")}},
		{"purge", PurgeScript, e.keys.FlagScriptKeys(), []interface{}{testFp, testRetention, int64(100), int64(0)}},
		// ResetScript entries: keys are the data keys only, resetCall adds lease and meta; owner and token come first.
		{"reset meta", ResetScript, nil, []interface{}{"meta", e.keys.FlagCursorField()}},
		{"reset del", ResetScript, []string{e.keys.FlagData(), e.keys.FlagIndex(), e.keys.FlagRemoved()}, []interface{}{"del", e.keys.FlagCursorField()}},
		{"reset fingerprint", ResetScript, nil, []interface{}{"fingerprint", testFp}},
	}
}

// callFenced runs a fenced write script with the lease key as the last KEY and the given owner and token as the last two ARGV.
// ResetScript has its own layout (lease and meta first, owner and token before the mode), so it goes through resetCall.
func callFenced(e *scriptEnv, c fencedWriteCall, owner, token interface{}) error {
	if c.script == ResetScript {
		return resetCall(e, c.keys, owner, token, c.args...)
	}
	keys := append(slices.Clone(c.keys), e.keys.Lease())
	args := append(slices.Clone(c.args), owner, token)
	return e.client.Eval(c.script, keys, args)
}

// seedWriterState writes flags, a rule-based segment and a segment under the valid lease so every script has data to refuse to touch.
func seedWriterState(e *scriptEnv) {
	e.t.Helper()
	require.Nil(e.t, e.flags(testFp, 5, ent{"a", 5, false, `{"v":1}`}))
	require.Nil(e.t, e.rbs(testFp, 3, ent{"r", 3, false, `{"r":1}`}))
	require.Nil(e.t, e.segment(testFp, "s", 1, []segKey{{"k", 1}}, nil))
}

// resetCall runs ResetScript: KEYS lease, meta, then the data keys; ARGV owner, token, mode, then the arguments.
func resetCall(e *scriptEnv, data []string, owner, token interface{}, argv ...interface{}) error {
	keys := append([]string{e.keys.Lease(), e.keys.Meta()}, data...)
	args := append([]interface{}{owner, token}, argv...)
	return e.client.Eval(ResetScript, keys, args)
}

func TestScriptsRefuseUnsupportedSchema(t *testing.T) {
	e := newScriptEnv(t)
	seedWriterState(e)
	require.NoError(t, e.client.Eval("return redis.call('HSET', KEYS[1], 'schema', '2')", []string{e.keys.Meta()}))
	before := e.dumpAll()

	for _, call := range fencedWriteCalls(e) {
		err := callFenced(e, call, testOwner, testToken)
		require.Error(t, err, call.name)
		assert.True(t, ErrorHasMarker(err, SchemaUnsupportedMarker), "%s: %v", call.name, err)
		assert.Equal(t, before, e.dumpAll(), "%s wrote with an unsupported schema", call.name)
	}

	err := e.client.Eval(SegmentCheckScript, e.keys.SegmentKeys("s"), 1, "s", 0)
	require.Error(t, err)
	assert.True(t, ErrorHasMarker(err, SchemaUnsupportedMarker), "segment check: %v", err)
	assert.Equal(t, before, e.dumpAll(), "segment check wrote with an unsupported schema")
}

func TestResetRefusesUnsupportedSchema(t *testing.T) {
	e := newScriptEnv(t)
	seedWriterState(e)
	require.NoError(t, e.client.Eval("return redis.call('HSET', KEYS[1], 'schema', '2')", []string{e.keys.Meta()}))
	before := e.dumpAll()

	err := resetCall(e, nil, testOwner, testToken, "fingerprint", testFp)
	require.Error(t, err)
	assert.True(t, ErrorHasMarker(err, SchemaUnsupportedMarker), "%v", err)
	assert.Equal(t, before, e.dumpAll(), "reset modified or downgraded an unsupported schema")
}

func TestFencedScriptsRefuseStaleFence(t *testing.T) {
	cases := []struct {
		name  string
		owner interface{}
		token interface{}
		setup func(e *scriptEnv)
	}{
		{"stale token", testOwner, testToken + 1, nil},
		{"wrong owner", "other-owner", testToken, nil},
		{"lease key missing", testOwner, testToken, func(e *scriptEnv) {
			require.Nil(e.t, e.client.Eval(delLeaseScript, []string{e.keys.Lease()}))
		}},
		{"lease and meta absent", testOwner, testToken, func(e *scriptEnv) { e.wipe() }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newScriptEnv(t)
			seedWriterState(e)
			if tc.setup != nil {
				tc.setup(e)
			}
			before := e.dump()
			for _, call := range fencedWriteCalls(e) {
				err := callFenced(e, call, tc.owner, tc.token)
				require.NotNil(t, err, call.name)
				assert.True(t, ErrorHasMarker(err, FencedMarker), "%s: %s", call.name, err.Error())
				assert.Equal(t, before, e.dump(), "%s wrote while fenced", call.name)
			}
		})
	}
}

func TestFencedScriptsBadArgs(t *testing.T) {
	cases := []struct {
		name  string
		owner interface{}
		token interface{}
	}{
		{"empty owner", "", testToken},
		{"non-integer token", testOwner, "abc"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newScriptEnv(t)
			seedWriterState(e)
			before := e.dump()
			for _, call := range fencedWriteCalls(e) {
				err := callFenced(e, call, tc.owner, tc.token)
				require.NotNil(t, err, call.name)
				assert.True(t, ErrorHasMarker(err, BadArgsMarker), "%s: %s", call.name, err.Error())
				assert.Equal(t, before, e.dump(), "%s wrote on bad args", call.name)
			}
		})
	}
}

// fencedArgvCall runs a write script with the given owner/token prefix in place of the usual two fence ARGV.
// Non-reset scripts take the prefix after their own ARGV; ResetScript takes it before the mode arguments.
func fencedArgvCall(e *scriptEnv, c fencedWriteCall, prefix []interface{}) error {
	if c.script == ResetScript {
		keys := append([]string{e.keys.Lease(), e.keys.Meta()}, c.keys...)
		args := append(slices.Clone(prefix), c.args...)
		return e.client.Eval(c.script, keys, args)
	}
	keys := append(slices.Clone(c.keys), e.keys.Lease())
	args := append(slices.Clone(c.args), prefix...)
	return e.client.Eval(c.script, keys, args)
}

func TestWriteScriptsRejectMissingToken(t *testing.T) {
	cases := []struct {
		name   string
		prefix []interface{}
	}{
		{"token dropped", []interface{}{testOwner}},
		{"owner and token dropped", []interface{}{}},
		{"empty token", []interface{}{testOwner, ""}},
		{"extra argv after owner and token", []interface{}{testOwner, testToken, "extra"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newScriptEnv(t)
			seedWriterState(e)
			before := e.dump()
			for _, call := range fencedWriteCalls(e) {
				err := fencedArgvCall(e, call, tc.prefix)
				require.NotNil(t, err, call.name)
				assert.True(t, ErrorHasMarker(err, BadArgsMarker), "%s: %s", call.name, err.Error())
				assert.Equal(t, before, e.dump(), "%s wrote on bad args", call.name)
			}
		})
	}
}

func TestFingerprintMismatchBeforeFence(t *testing.T) {
	e := newScriptEnv(t)
	seedWriterState(e)
	before := e.dump()
	for _, call := range fencedWriteCalls(e) {
		if call.script == ResetScript {
			// reset scripts run checkFence only, with no fingerprint compare, so there is no env mismatch to report
			continue
		}
		// every write script takes the fingerprint as its first ARGV
		call.args = slices.Clone(call.args)
		call.args[0] = "fp-B"
		err := callFenced(e, call, testOwner, testToken+1)
		require.NotNil(t, err, call.name)
		assert.True(t, ErrorHasMarker(err, EnvMismatchMarker), "%s: %s", call.name, err.Error())
		assert.Equal(t, before, e.dump(), "%s wrote on env mismatch", call.name)
	}
}

func TestResetScriptStaleTokenDeletesNothing(t *testing.T) {
	e := newScriptEnv(t)
	seedWriterState(e)
	before := e.dump()
	identities := []struct {
		owner interface{}
		token interface{}
	}{
		{testOwner, testToken + 1},
		{"other-owner", testToken},
	}
	for _, id := range identities {
		err := resetCall(e, []string{e.keys.FlagData(), e.keys.FlagIndex(), e.keys.FlagRemoved()}, id.owner, id.token, "del")
		require.NotNil(t, err)
		assert.True(t, ErrorHasMarker(err, FencedMarker), err.Error())

		err = resetCall(e, nil, id.owner, id.token, "meta", e.keys.FlagCursorField())
		require.NotNil(t, err)
		assert.True(t, ErrorHasMarker(err, FencedMarker), err.Error())
	}
	assert.Equal(t, before, e.dump(), "a fenced reset must delete nothing in either mode")
}

func TestResetScriptMetaModeRejectsFenceAndFingerprint(t *testing.T) {
	e := newScriptEnv(t)
	seedWriterState(e)
	before := e.dump()
	for _, fields := range [][]interface{}{
		{FenceField},
		{FingerprintField},
		{e.keys.FlagCursorField(), FenceField},
		{e.keys.FlagCursorField(), FingerprintField},
	} {
		err := resetCall(e, nil, testOwner, testToken, append([]interface{}{"meta"}, fields...)...)
		require.NotNil(t, err, fields)
		assert.True(t, ErrorHasMarker(err, BadArgsMarker), "%v: %s", fields, err.Error())
		assert.Equal(t, before, e.dump(), "a refused meta reset must leave the fields untouched")
	}

	err := resetCall(e, nil, testOwner, testToken, "wipe")
	require.NotNil(t, err)
	assert.True(t, ErrorHasMarker(err, BadArgsMarker), err.Error())
	assert.Equal(t, before, e.dump(), "an unknown mode must change nothing")
}

func TestResetScriptModes(t *testing.T) {
	e := newScriptEnv(t)
	seedWriterState(e)
	before := e.dump()
	meta := e.keys.Meta()

	require.Nil(t, resetCall(e, nil, testOwner, testToken, "meta", e.keys.FlagCursorField()))
	after := e.dump()
	assert.NotContains(t, after[meta].Fields, e.keys.FlagCursorField(), "mode meta removes the listed field")
	assert.Equal(t, testFp, after[meta].Fields[FingerprintField], "mode meta keeps the fingerprint")
	// dump strips the fence field, so the fence is checked behaviourally: a stale token is still refused
	assert.True(t, ErrorHasMarker(resetCall(e, nil, testOwner, testToken+1, "meta"), FencedMarker), "mode meta keeps the fence")
	assert.Equal(t, before[e.keys.FlagData()], after[e.keys.FlagData()], "mode meta keeps data keys")
	assert.Equal(t, before[e.keys.SegmentKeys("s")[1]], after[e.keys.SegmentKeys("s")[1]], "mode meta keeps segment data")

	require.Nil(t, resetCall(e, []string{e.keys.FlagData(), e.keys.FlagIndex()}, testOwner, testToken, "del"))
	after = e.dump()
	assert.NotContains(t, after, e.keys.FlagData(), "mode del deletes the data key")
	assert.NotContains(t, after, e.keys.FlagIndex(), "mode del deletes the index key")
	assert.Equal(t, before[e.keys.FlagRemoved()], after[e.keys.FlagRemoved()], "mode del leaves unlisted keys")
	assert.Equal(t, testFp, after[meta].Fields[FingerprintField], "mode del leaves meta")
	assert.True(t, ErrorHasMarker(resetCall(e, nil, testOwner, testToken+1, "meta"), FencedMarker), "mode del leaves the fence")
}

const delFenceFieldScript = `return redis.call('HDEL', KEYS[1], 'fence')`

func TestResetDelModeRemovesCursorFieldsWithKeys(t *testing.T) {
	e := newScriptEnv(t)
	seedWriterState(e)
	meta := e.keys.Meta()
	sk := e.keys.SegmentKeys("s")
	cursor := e.keys.SegmentCursorField("s")
	require.Contains(t, e.dump()[meta].Fields, cursor, "the segment cursor is seeded")

	require.Nil(t, resetCall(e, sk[1:], testOwner, testToken, "del", cursor))
	d := e.dump()
	for _, k := range sk[1:] {
		assert.NotContains(t, d, k, "mode del removes the segment key %s", k)
	}
	assert.NotContains(t, d[meta].Fields, cursor, "the cursor leaves in the same call as its keys")
	assert.Equal(t, testFp, d[meta].Fields[FingerprintField], "mode del keeps the fingerprint")
	assert.Contains(t, d, e.keys.FlagData(), "unlisted data keys stay")
	assert.Contains(t, d[meta].Fields, e.keys.FlagCursorField(), "unlisted cursor fields stay")
}

func TestResetDelModeRefusesFenceFingerprintAndControlKeys(t *testing.T) {
	e := newScriptEnv(t)
	seedWriterState(e)
	before := e.dumpAll()
	data := []string{e.keys.FlagData(), e.keys.FlagIndex()}

	for _, fields := range [][]interface{}{
		{FenceField},
		{FingerprintField},
		{e.keys.SegmentCursorField("s"), FenceField},
		{e.keys.SegmentCursorField("s"), FingerprintField},
	} {
		err := resetCall(e, data, testOwner, testToken, append([]interface{}{"del"}, fields...)...)
		require.NotNil(t, err, fields)
		assert.True(t, ErrorHasMarker(err, BadArgsMarker), "%v: %s", fields, err.Error())
		assert.Equal(t, before, e.dumpAll(), "a refused del must delete nothing (%v)", fields)
	}

	for _, keys := range [][]string{
		{e.keys.Meta()},
		{e.keys.Lease()},
		{e.keys.FlagData(), e.keys.Meta()},
		{e.keys.FlagData(), e.keys.Lease()},
	} {
		err := resetCall(e, keys, testOwner, testToken, "del")
		require.NotNil(t, err, keys)
		assert.True(t, ErrorHasMarker(err, BadArgsMarker), "%v: %s", keys, err.Error())
		assert.Equal(t, before, e.dumpAll(), "a del over the control keys %v must delete nothing", keys)
	}
}

func TestResetFingerprintModeTakesOverForeignFingerprint(t *testing.T) {
	e := newScriptEnv(t)
	seedWriterState(e)
	meta := e.keys.Meta()
	before := e.dumpAll()[meta].Fields

	require.Nil(t, resetCall(e, nil, testOwner, testToken, "fingerprint", "fp-B"))
	after := e.dumpAll()
	assert.Equal(t, "fp-B", after[meta].Fields[FingerprintField], "mode fingerprint rewrites the foreign fingerprint")
	assert.Equal(t, before[FenceField], after[meta].Fields[FenceField], "mode fingerprint keeps the fence")
	for field, value := range before {
		if field == FingerprintField {
			continue
		}
		assert.Equal(t, value, after[meta].Fields[field], "mode fingerprint keeps field %s", field)
	}
	require.Nil(t, e.flags("fp-B", 6, ent{"a", 6, false, `{"v":3}`}), "a write under the taken-over fingerprint succeeds")
}

func TestResetFingerprintModeRefusesBadArgs(t *testing.T) {
	e := newScriptEnv(t)
	seedWriterState(e)
	before := e.dumpAll()
	cases := []struct {
		name string
		data []string
		argv []interface{}
	}{
		{"empty value", nil, []interface{}{"fingerprint", ""}},
		{"missing value", nil, []interface{}{"fingerprint"}},
		{"extra argument", nil, []interface{}{"fingerprint", "fp-B", "extra"}},
		{"data key passed", []string{e.keys.FlagData()}, []interface{}{"fingerprint", "fp-B"}},
	}
	for _, tc := range cases {
		err := resetCall(e, tc.data, testOwner, testToken, tc.argv...)
		require.NotNil(t, err, tc.name)
		assert.True(t, ErrorHasMarker(err, BadArgsMarker), "%s: %s", tc.name, err.Error())
		assert.Equal(t, before, e.dumpAll(), "%s must write nothing", tc.name)
	}
}

func TestResetFingerprintModeStaleTokenWritesNothing(t *testing.T) {
	e := newScriptEnv(t)
	seedWriterState(e)
	before := e.dumpAll()
	err := resetCall(e, nil, testOwner, testToken+1, "fingerprint", "fp-B")
	require.NotNil(t, err)
	assert.True(t, ErrorHasMarker(err, FencedMarker), err.Error())
	err = resetCall(e, nil, "other-owner", testToken, "fingerprint", "fp-B")
	require.NotNil(t, err)
	assert.True(t, ErrorHasMarker(err, FencedMarker), err.Error())
	assert.Equal(t, before, e.dumpAll(), "a fenced fingerprint reset must write nothing")
}

func TestFencedWritesRefuseMissingFenceField(t *testing.T) {
	e := newScriptEnv(t)
	seedWriterState(e)
	require.Nil(t, e.client.Eval(delFenceFieldScript, []string{e.keys.Meta()}))
	before := e.dumpAll()
	require.NotContains(t, before[e.keys.Meta()].Fields, FenceField)
	require.NotEmpty(t, before[e.keys.Lease()].Str, "the lease is still held")

	for _, call := range fencedWriteCalls(e) {
		err := callFenced(e, call, testOwner, testToken)
		require.NotNil(t, err, call.name)
		assert.True(t, ErrorHasMarker(err, FencedMarker), "%s: %s", call.name, err.Error())
		assert.Equal(t, before, e.dumpAll(), "%s wrote with the fence field missing", call.name)
	}
}

func TestFencedPurgeCountKeyUnwrittenWhenRefused(t *testing.T) {
	e := newScriptEnv(t)
	seedWriterState(e)
	before := e.dumpAll()
	keys := e.fenceKeys(append(slices.Clone(e.keys.FlagScriptKeys()), e.keys.PurgeLast()))
	require.Len(t, keys, 7)

	for _, id := range []struct {
		owner interface{}
		token interface{}
	}{{testOwner, testToken + 1}, {"other-owner", testToken}} {
		err := e.client.Eval(PurgeScript, keys, []interface{}{testFp, testRetention, int64(100), int64(1), id.owner, id.token})
		require.NotNil(t, err)
		assert.True(t, ErrorHasMarker(err, FencedMarker), err.Error())
		assert.NotContains(t, e.dumpAll(), e.keys.PurgeLast(), "a refused purge must not write the count key")
		assert.Equal(t, before, e.dumpAll(), "a refused purge must write nothing")
	}
}

const zaddRawScript = `redis.call('ZADD', KEYS[1], ARGV[1], ARGV[2]) return 1`

func (e *scriptEnv) zadd(key string, score int64, member string) {
	e.t.Helper()
	require.Nil(e.t, e.client.Eval(zaddRawScript, []string{key}, score, member))
}

// purgeEntities runs the standalone entity purge on the script keys; the retention is passed in milliseconds
func (e *scriptEnv) purgeEntities(keys []string, retention int64, withCount bool) error {
	k := slices.Clone(keys)
	if withCount {
		k = append(k, e.keys.PurgeLast())
	}
	return e.client.Eval(PurgeScript, e.fenceKeys(k), fenceArgs([]interface{}{testFp, retention, int64(100), int64(1)}))
}

// entityGroup is one of the two entity groups the F8 watermark covers
type entityGroup struct {
	name  string
	keys  func(*scriptEnv) []string
	write func(*scriptEnv, string, int64, int64, ...ent) error
}

var entityGroups = []entityGroup{
	{"flags", func(e *scriptEnv) []string { return e.keys.FlagScriptKeys() },
		func(e *scriptEnv, fp string, retention, cursor int64, ents ...ent) error {
			return e.flagsWithRetention(fp, retention, cursor, ents...)
		}},
	{"rule-based segments", func(e *scriptEnv) []string { return e.keys.RuleBasedSegmentScriptKeys() },
		func(e *scriptEnv, fp string, retention, cursor int64, ents ...ent) error {
			return e.rbsWithRetention(fp, retention, cursor, ents...)
		}},
}

// seedPurged leaves name purged at cn: archived with a long retention, then standalone purge with retention 0
func seedPurged(t *testing.T, e *scriptEnv, g entityGroup, name string, cn int64) {
	t.Helper()
	payload := fmt.Sprintf(`{"name":%q,"changeNumber":%d,"status":"ARCHIVED"}`, name, cn)
	require.Nil(t, g.write(e, testFp, testLongRetention, cn, ent{name, cn, true, payload}))
	require.Nil(t, e.purgeEntities(g.keys(e), 0, false))
}

func assertPurged(t *testing.T, e *scriptEnv, g entityGroup, name string, wantWatermark float64) {
	t.Helper()
	k := g.keys(e)
	d := e.dump()
	assert.NotContains(t, d[k[1]].Fields, name, "data entry gone")
	assert.NotContains(t, d[k[2]].Scores, name, "index entry gone")
	assert.NotContains(t, d[k[3]].Scores, name, "removal entry gone")
	assert.Equal(t, wantWatermark, d[k[4]].Scores[name], "watermark")
}

func newPurgeACLClient(t *testing.T, e *scriptEnv, srv *ftServer, command string) (*scriptEnv, func()) {
	t.Helper()
	user := "purge-no-" + command
	ctx := context.Background()
	require.NoError(t, srv.admin.Do(ctx, "ACL", "SETUSER", user, "on", ">pw", "~*", "&*", "+@all", "-"+command).Err())
	cfg := srv.cfg(e.prefix)
	cfg.Username, cfg.Password = user, "pw"
	// The toolkit's PrefixedRedisClient has no Close method, so this client cannot be closed in t.Cleanup. Its pooled
	// connections end when the test's private redis-server is killed at cleanup.
	client, err := commonsredis.NewRedisClient(cfg, logging.NewLogger(nil))
	require.NoError(t, err)
	limited := &scriptEnv{t: t, client: client, prefix: e.prefix, keys: e.keys}
	return limited, func() {
		t.Helper()
		require.NoError(t, srv.admin.Do(ctx, "ACL", "SETUSER", user, "+"+command).Err())
	}
}

func assertPurgeACLDenied(t *testing.T, err error, command string) {
	t.Helper()
	require.Error(t, err)
	if strings.Contains(err.Error(), "can't run this command or subcommand") {
		return // Redis 6.2 hides the denied command inside script errors.
	}
	assert.Contains(t, err.Error(), "no permissions")
	assert.Contains(t, err.Error(), command)
}

func purgeBootValidator(t *testing.T, e *scriptEnv, srv *ftServer) func() {
	t.Helper()
	rc, err := NewReadClient(srv.cfg(e.prefix))
	require.NoError(t, err)
	t.Cleanup(func() { _ = rc.Close() })
	r, err := NewReader(rc, e.keys, testFp, withRetryPause(10*time.Millisecond))
	require.NoError(t, err)
	return func() {
		t.Helper()
		state, err := r.Read(context.Background(), nil)
		require.NoError(t, err)
		assert.Equal(t, BootValid, state.Status, state.Reason)
	}
}

func setPurgeMaxmemory(t *testing.T, srv *ftServer) {
	t.Helper()
	ctx := context.Background()
	originalMaxmemory, err := srv.admin.ConfigGet(ctx, "maxmemory").Result()
	require.NoError(t, err)
	originalPolicy, err := srv.admin.ConfigGet(ctx, "maxmemory-policy").Result()
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = srv.admin.ConfigSet(ctx, "maxmemory", originalMaxmemory["maxmemory"]).Err()
		_ = srv.admin.ConfigSet(ctx, "maxmemory-policy", originalPolicy["maxmemory-policy"]).Err()
	})
	require.NoError(t, srv.admin.ConfigSet(ctx, "maxmemory-policy", "noeviction").Err())
	require.NoError(t, srv.admin.ConfigSet(ctx, "maxmemory", "1").Err())
}

func assertPurgeSurvivor(t *testing.T, e *scriptEnv, g entityGroup, before map[string]dumped) {
	t.Helper()
	after := e.dumpWithoutClock()
	k := g.keys(e)
	assert.Equal(t, before[k[1]].Fields["survivor"], after[k[1]].Fields["survivor"], "unrelated entity payload")
	assert.Equal(t, before[k[2]].Scores["survivor"], after[k[2]].Scores["survivor"], "unrelated entity index")
	assert.Equal(t, before[k[3]].Scores["survivor"], after[k[3]].Scores["survivor"], "unrelated entity removal evidence")
}

func TestPurgeDeniedIndexRemovalPreservesReadableState(t *testing.T) {
	for _, g := range entityGroups {
		t.Run(g.name, func(t *testing.T) {
			e, srv := newPrivateScriptEnv(t)
			k := g.keys(e)
			const name = "expired"
			const cn = int64(9)
			require.NoError(t, g.write(e, testFp, testLongRetention, cn,
				ent{name, cn, true, `{"name":"expired","changeNumber":9,"status":"ARCHIVED"}`},
				ent{"survivor", cn, false, `{"name":"survivor","changeNumber":9,"status":"ACTIVE"}`}))
			before := e.dumpWithoutClock()
			assertBootValid := purgeBootValidator(t, e, srv)
			limited, restore := newPurgeACLClient(t, e, srv, "zrem")

			err := limited.purgeEntities(k, 0, false)
			assertPurgeACLDenied(t, err, "zrem")
			assertBootValid()
			d := e.dump()
			assert.Contains(t, d[k[1]].Fields, name, "entity data survives denied index removal")
			assert.Contains(t, d[k[2]].Scores, name, "index evidence survives")
			assert.Contains(t, d[k[3]].Scores, name, "removal evidence survives")
			assert.Equal(t, float64(cn), d[k[4]].Scores[name], "the watermark can precede destructive removal")
			assertPurgeSurvivor(t, e, g, before)

			restore()
			setPurgeMaxmemory(t, srv)
			require.NoError(t, limited.purgeEntities(k, 0, false), "retry skips the existing watermark and completes")
			assertPurged(t, e, g, name, float64(cn))
			assertBootValid()
			assertPurgeSurvivor(t, e, g, before)
		})
	}
}

func TestPurgeDeniedDataDeleteWritesNothing(t *testing.T) {
	for _, g := range entityGroups {
		t.Run(g.name, func(t *testing.T) {
			e, srv := newPrivateScriptEnv(t)
			k := g.keys(e)
			const name = "expired"
			const cn = int64(9)
			require.NoError(t, g.write(e, testFp, testLongRetention, cn,
				ent{name, cn, true, `{"name":"expired","changeNumber":9,"status":"ARCHIVED"}`},
				ent{"survivor", cn, false, `{"name":"survivor","changeNumber":9,"status":"ACTIVE"}`}))
			before := e.dumpWithoutClock()
			assertBootValid := purgeBootValidator(t, e, srv)
			limited, _ := newPurgeACLClient(t, e, srv, "hdel")

			err := limited.purgeEntities(k, 0, false)
			assertPurgeACLDenied(t, err, "hdel")
			assert.Equal(t, before, e.dumpWithoutClock(), "denying the first write leaves all purge evidence untouched")
			assertBootValid()
		})
	}
}

func TestPurgeWithExistingWatermarkDoesNotNeedZADD(t *testing.T) {
	for _, g := range entityGroups {
		for _, mark := range []int64{9, 20} {
			t.Run(fmt.Sprintf("%s mark %d", g.name, mark), func(t *testing.T) {
				e, srv := newPrivateScriptEnv(t)
				k := g.keys(e)
				const name = "expired"
				const cn = int64(9)
				require.NoError(t, g.write(e, testFp, testLongRetention, cn,
					ent{name, cn, true, `{"name":"expired","changeNumber":9,"status":"ARCHIVED"}`},
					ent{"survivor", cn, false, `{"name":"survivor","changeNumber":9,"status":"ACTIVE"}`}))
				require.NoError(t, e.client.Eval(zaddRawScript, []string{k[4]}, mark, name))
				before := e.dumpWithoutClock()
				assertBootValid := purgeBootValidator(t, e, srv)
				limited, _ := newPurgeACLClient(t, e, srv, "zadd")

				require.NoError(t, limited.purgeEntities(k, 0, false), "an equal or higher watermark skips ZADD")
				assertPurged(t, e, g, name, float64(mark))
				assertBootValid()
				assertPurgeSurvivor(t, e, g, before)
			})
		}
	}
}

func TestPurgeDeniedWatermarkPreservesReadableState(t *testing.T) {
	for _, g := range entityGroups {
		t.Run(g.name, func(t *testing.T) {
			e, srv := newPrivateScriptEnv(t)
			k := g.keys(e)
			const name = "expired"
			const cn = int64(9)
			require.NoError(t, g.write(e, testFp, testLongRetention, cn, ent{name, cn, true, `{"name":"expired","changeNumber":9,"status":"ARCHIVED"}`}))

			limited, restoreACL := newPurgeACLClient(t, e, srv, "zadd")
			err := limited.purgeEntities(k, 0, false)
			assertPurgeACLDenied(t, err, "zadd")
			assertBootValid := purgeBootValidator(t, e, srv)
			assertBootValid()
			d := e.dump()
			assert.Contains(t, d[k[1]].Fields, name, "a denied watermark must leave the readable entity unchanged")
			assert.Contains(t, d[k[2]].Scores, name, "the index retry evidence survives")
			assert.Contains(t, d[k[3]].Scores, name, "the removal retry evidence survives")
			assert.NotContains(t, d[k[4]].Scores, name, "the denied watermark was not written")

			restoreACL()
			setPurgeMaxmemory(t, srv)
			require.NoError(t, limited.purgeEntities(k, 0, false), "the retry succeeds after the denied attempt preserved readable evidence")
			assertPurged(t, e, g, name, float64(cn))
			assertBootValid()

			ctx := context.Background()
			require.NoError(t, srv.admin.ConfigSet(ctx, "maxmemory", "0").Err())
			require.NoError(t, srv.admin.ConfigSet(ctx, "maxmemory-policy", "noeviction").Err())
			require.NoError(t, g.write(e, testFp, testLongRetention, cn, ent{name, cn, true, `{"name":"expired","changeNumber":9,"status":"ARCHIVED"}`}))
			assertPurged(t, e, g, name, float64(cn))
			assertBootValid()
		})
	}
}

func TestPurgeMultiRowDeniedWatermarkStopsBeforeDestructiveDelete(t *testing.T) {
	for _, g := range entityGroups {
		t.Run(g.name, func(t *testing.T) {
			e, srv := newPrivateScriptEnv(t)
			k := g.keys(e)
			const cn = int64(9)
			require.NoError(t, g.write(e, testFp, testLongRetention, cn,
				ent{"a-expired", cn, true, `{"name":"a-expired","changeNumber":9,"status":"ARCHIVED"}`},
				ent{"b-expired", cn, true, `{"name":"b-expired","changeNumber":9,"status":"ARCHIVED"}`},
				ent{"survivor", cn, false, `{"name":"survivor","changeNumber":9,"status":"ACTIVE"}`}))
			require.NoError(t, e.client.Eval(zaddRawScript, []string{k[4]}, cn, "a-expired"))
			before := e.dumpWithoutClock()
			assertBootValid := purgeBootValidator(t, e, srv)
			limited, restore := newPurgeACLClient(t, e, srv, "zadd")

			err := limited.purgeEntities(k, 0, false)
			assertPurgeACLDenied(t, err, "zadd")
			assertBootValid()
			assertPurged(t, e, g, "a-expired", float64(cn))
			d := e.dump()
			assert.Contains(t, d[k[1]].Fields, "b-expired", "the row needing a denied watermark is untouched")
			assert.Contains(t, d[k[2]].Scores, "b-expired")
			assert.Contains(t, d[k[3]].Scores, "b-expired")
			assert.NotContains(t, d[k[4]].Scores, "b-expired")
			assertPurgeSurvivor(t, e, g, before)

			restore()
			require.NoError(t, limited.purgeEntities(k, 0, false))
			assertPurged(t, e, g, "a-expired", float64(cn))
			assertPurged(t, e, g, "b-expired", float64(cn))
			assertBootValid()
			assertPurgeSurvivor(t, e, g, before)
		})
	}
}

func TestPurgeRepairsLegacyTornStateAtMaxmemory(t *testing.T) {
	for _, g := range entityGroups {
		t.Run(g.name, func(t *testing.T) {
			e, srv := newPrivateScriptEnv(t)
			k := g.keys(e)
			const name = "expired"
			const cn = int64(9)
			require.NoError(t, g.write(e, testFp, testLongRetention, cn,
				ent{name, cn, true, `{"name":"expired","changeNumber":9,"status":"ARCHIVED"}`},
				ent{"survivor", cn, false, `{"name":"survivor","changeNumber":9,"status":"ACTIVE"}`}))
			require.NoError(t, e.client.Eval(`redis.call('HDEL', KEYS[1], ARGV[1]) return 1`, []string{k[1]}, name))
			before := e.dumpWithoutClock()
			require.NotContains(t, before[k[1]].Fields, name)
			require.Contains(t, before[k[2]].Scores, name)
			require.Contains(t, before[k[3]].Scores, name)

			setPurgeMaxmemory(t, srv)
			require.NoError(t, e.purgeEntities(k, 0, false))
			assertPurged(t, e, g, name, float64(cn))
			purgeBootValidator(t, e, srv)()
			assertPurgeSurvivor(t, e, g, before)
		})
	}
}

func TestInlinePurgeCommandDenialPreservesReadableState(t *testing.T) {
	for _, g := range entityGroups {
		for _, command := range []string{"zadd", "zrem"} {
			t.Run(g.name+" denied "+command, func(t *testing.T) {
				e, srv := newPrivateScriptEnv(t)
				k := g.keys(e)
				const name = "expired"
				const cn = int64(9)
				require.NoError(t, g.write(e, testFp, testLongRetention, cn,
					ent{name, cn, true, `{"name":"expired","changeNumber":9,"status":"ARCHIVED"}`},
					ent{"survivor", cn, false, `{"name":"survivor","changeNumber":9,"status":"ACTIVE"}`}))
				before := e.dumpWithoutClock()
				assertBootValid := purgeBootValidator(t, e, srv)
				limited, restore := newPurgeACLClient(t, e, srv, command)

				err := g.write(limited, testFp, 0, cn+1)
				assertPurgeACLDenied(t, err, command)
				assertBootValid()
				d := e.dump()
				assert.Contains(t, d[k[1]].Fields, name)
				assert.Contains(t, d[k[2]].Scores, name)
				assert.Contains(t, d[k[3]].Scores, name)
				if command == "zrem" {
					assert.Equal(t, float64(cn), d[k[4]].Scores[name])
				} else {
					assert.NotContains(t, d[k[4]].Scores, name)
				}
				assertPurgeSurvivor(t, e, g, before)

				restore()
				require.NoError(t, g.write(limited, testFp, 0, cn+1))
				assertPurged(t, e, g, name, float64(cn))
				assertBootValid()
				assertPurgeSurvivor(t, e, g, before)
			})
		}
	}
}

func TestInlinePurgeAtMaxmemoryWritesNothing(t *testing.T) {
	for _, g := range entityGroups {
		t.Run(g.name, func(t *testing.T) {
			e, srv := newPrivateScriptEnv(t)
			const cn = int64(9)
			require.NoError(t, g.write(e, testFp, testLongRetention, cn,
				ent{"expired", cn, true, `{"name":"expired","changeNumber":9,"status":"ARCHIVED"}`},
				ent{"survivor", cn, false, `{"name":"survivor","changeNumber":9,"status":"ACTIVE"}`}))
			before := e.dumpWithoutClock()
			setPurgeMaxmemory(t, srv)

			err := g.write(e, testFp, 0, cn+1)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "OOM")
			assert.Equal(t, before, e.dumpWithoutClock(), "the entity write is refused before inline expiry")
			purgeBootValidator(t, e, srv)()
		})
	}
}

func TestEmptyPurgeAtMaxmemoryStillRefusesCountWrite(t *testing.T) {
	for _, g := range entityGroups {
		t.Run(g.name, func(t *testing.T) {
			e, srv := newPrivateScriptEnv(t)
			const cn = int64(9)
			require.NoError(t, g.write(e, testFp, testLongRetention, cn,
				ent{"survivor", cn, false, `{"name":"survivor","changeNumber":9,"status":"ACTIVE"}`}))
			before := e.dumpWithoutClock()
			setPurgeMaxmemory(t, srv)

			err := e.purgeEntities(g.keys(e), 0, true)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "OOM")
			assert.Equal(t, before, e.dumpWithoutClock(), "an empty purge must not dirty the script before its count write")
			purgeBootValidator(t, e, srv)()
		})
	}
}

func TestPurgeScriptFreesMemoryAtMaxmemory(t *testing.T) {
	e, srv := newPrivateScriptEnv(t)
	g := entityGroups[0]
	k := g.keys(e)
	const name = "expired"
	const cn = int64(9)
	require.Nil(t, g.write(e, testFp, testLongRetention, cn, ent{name, cn, true, `{"name":"expired","changeNumber":9,"status":"ARCHIVED"}`}))
	require.NotContains(t, e.dump()[k[4]].Scores, name)

	lease, err := NewLeaseClient(srv.cfg(""))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lease.Close() })
	originalMaxmemory, err := lease.ConfigGet("maxmemory")
	require.NoError(t, err)
	originalPolicy, err := lease.ConfigGet("maxmemory-policy")
	require.NoError(t, err)
	setConfig := func(parameter, value string) {
		t.Helper()
		ctx, cancel := withBound(context.Background())
		defer cancel()
		require.NoError(t, lease.client.ConfigSet(ctx, parameter, value).Err())
	}
	t.Cleanup(func() {
		setConfig("maxmemory", originalMaxmemory)
		setConfig("maxmemory-policy", originalPolicy)
	})
	setConfig("maxmemory-policy", "noeviction")
	setConfig("maxmemory", "1")

	require.NoError(t, e.purgeEntities(k, 0, false))
	assertPurged(t, e, g, name, float64(cn))
}

func TestScriptPurgeStoresFlagWatermarkAndBlocksArchivedReplay(t *testing.T) {
	testPurgeStoresWatermark(t, entityGroups[0])
}

func TestScriptPurgeStoresRBSWatermarkAndBlocksArchivedReplay(t *testing.T) {
	testPurgeStoresWatermark(t, entityGroups[1])
}

func testPurgeStoresWatermark(t *testing.T, g entityGroup) {
	e := newScriptEnv(t)
	seedPurged(t, e, g, "n", 5)
	assertPurged(t, e, g, "n", 5)

	before := e.dumpWithoutClock()
	for _, cn := range []int64{5, 3} {
		require.Nil(t, g.write(e, testFp, testLongRetention, 5, ent{"n", cn, true, `{"status":"ARCHIVED"}`}))
		assertPurged(t, e, g, "n", 5)
		assert.Equal(t, before, e.dumpWithoutClock(), "a replayed archived entity changes no key, only the meta clock moves")
	}
}

// dumpWithoutClock is dump without the meta updatedAtMs, the one field every write refreshes
func (e *scriptEnv) dumpWithoutClock() map[string]dumped {
	e.t.Helper()
	out := e.dump()
	if m, ok := out[e.keys.Meta()]; ok {
		delete(m.Fields, "updatedAtMs")
	}
	return out
}

func TestScriptInlineExpiryStoresWatermarkAndBlocksArchivedReplay(t *testing.T) {
	for _, g := range entityGroups {
		t.Run(g.name, func(t *testing.T) {
			e := newScriptEnv(t)
			require.Nil(t, g.write(e, testFp, testLongRetention, 5, ent{"old", 5, true, `{"status":"ARCHIVED"}`}))
			require.Nil(t, g.write(e, testFp, 0, 6, ent{"fresh", 6, false, `{"status":"ACTIVE"}`}))
			assertPurged(t, e, g, "old", 5)

			require.Nil(t, g.write(e, testFp, testLongRetention, 6, ent{"old", 5, true, `{"status":"ARCHIVED"}`}))
			assertPurged(t, e, g, "old", 5)
		})
	}
}

func TestPurgedWatermarkAdmitsOnlyNewerChanges(t *testing.T) {
	for _, g := range entityGroups {
		t.Run(g.name, func(t *testing.T) {
			e := newScriptEnv(t)
			for _, name := range []string{"at", "below", "newer", "active"} {
				seedPurged(t, e, g, name, 10)
			}
			require.Nil(t, g.write(e, testFp, testLongRetention, 20,
				ent{"at", 10, true, `{}`}, ent{"below", 9, true, `{}`},
				ent{"newer", 11, true, `{"v":11}`}, ent{"active", 11, false, `{"v":11}`}))
			k := g.keys(e)
			d := e.dump()
			assert.NotContains(t, d[k[2]].Scores, "at")
			assert.NotContains(t, d[k[2]].Scores, "below")
			assert.Equal(t, float64(11), d[k[2]].Scores["newer"])
			assert.Contains(t, d[k[3]].Scores, "newer", "a newer archived write gets a fresh removal clock")
			assert.Equal(t, float64(11), d[k[2]].Scores["active"])
			assert.NotContains(t, d[k[3]].Scores, "active")
		})
	}
}

func TestActiveReaddAfterPurgeClearsWatermark(t *testing.T) {
	for _, g := range entityGroups {
		t.Run(g.name, func(t *testing.T) {
			e := newScriptEnv(t)
			seedPurged(t, e, g, "a", 10)
			seedPurged(t, e, g, "b", 20)

			// an active write at or below the watermark is applied (the index entry is gone) and clears only its name
			require.Nil(t, g.write(e, testFp, testLongRetention, 20, ent{"a", 7, false, `{"v":7}`}))
			k := g.keys(e)
			d := e.dump()
			assert.NotContains(t, d[k[4]].Scores, "a")
			assert.Equal(t, float64(20), d[k[4]].Scores["b"])

			// the source then catches up and sends the archived row at the old watermark CN: it is accepted, not skipped
			require.Nil(t, g.write(e, testFp, testLongRetention, 20, ent{"a", 10, true, `{"v":10}`}))
			d = e.dump()
			assert.Equal(t, float64(10), d[k[2]].Scores["a"])
			assert.Contains(t, d[k[3]].Scores, "a")
		})
	}
}

func TestPurgeWatermarkNeverRegresses(t *testing.T) {
	e := newScriptEnv(t)
	g := entityGroups[0]
	k := g.keys(e)
	e.zadd(k[4], 20, "n")
	require.Nil(t, g.write(e, testFp, testLongRetention, 5, ent{"n", 5, false, `{}`}))
	// the active write cleared the watermark; seed it again together with a lower-CN removal row
	e.zadd(k[4], 20, "n")
	e.zadd(k[3], testNow, "n")
	require.Nil(t, e.purgeEntities(k, 0, false))
	assert.Equal(t, float64(20), e.dump()[k[4]].Scores["n"], "the watermark must not be lowered by a lower CN row")
}

func TestPurgeWatermarkDoesNotSuppressRetainedTombstones(t *testing.T) {
	e := newScriptEnv(t)
	g := entityGroups[0]
	seedPurged(t, e, g, "purged", 3)
	require.Nil(t, g.write(e, testFp, testLongRetention, 50,
		ent{"hi", 50, true, `{}`}, ent{"lo", 2, true, `{}`}))
	k := g.keys(e)
	before := e.dump()[k[3]].Scores
	require.Contains(t, before, "hi", "the retained tombstone exists before the replay")
	require.Contains(t, before, "lo", "the retained tombstone exists before the replay")
	require.NotZero(t, before["hi"])
	require.NotZero(t, before["lo"])

	require.Nil(t, g.write(e, testFp, testLongRetention, 50, ent{"hi", 50, true, `{}`}, ent{"lo", 2, true, `{}`}))
	after := e.dump()
	assert.Equal(t, before["hi"], after[k[3]].Scores["hi"])
	assert.Equal(t, before["lo"], after[k[3]].Scores["lo"])
	assert.Equal(t, float64(3), after[k[4]].Scores["purged"])

	// a never-seen name below another name's watermark is not suppressed: the watermark is per name
	require.Nil(t, g.write(e, testFp, testLongRetention, 50, ent{"fresh", 2, true, `{}`}))
	fresh := e.dump()
	assert.Contains(t, fresh[k[3]].Scores, "fresh", "a name without its own watermark must be tombstoned")
	assert.Equal(t, float64(2), fresh[k[2]].Scores["fresh"])
}

func TestPurgeWrongTypeWritesNothing(t *testing.T) {
	for _, g := range entityGroups {
		for idx, label := range map[int]string{1: "data", 2: "index", 3: "removed", 4: "purged"} {
			t.Run(g.name+" "+label, func(t *testing.T) {
				e := newScriptEnv(t)
				seedPurged(t, e, g, "n", 4)
				require.Nil(t, g.write(e, testFp, testLongRetention, 9, ent{"m", 9, true, `{}`}))
				k := g.keys(e)
				require.Nil(t, e.client.Eval(`redis.call('DEL', KEYS[1]) redis.call('SET', KEYS[1], 'x') return 1`, []string{k[idx]}))
				before := e.dumpAll()
				err := e.purgeEntities(k, 0, true)
				require.NotNil(t, err)
				assert.True(t, ErrorHasMarker(err, DataWrongTypeMarker), err.Error())
				assert.Equal(t, before, e.dumpAll(), "a refused purge writes nothing")
			})
		}
	}
}

func TestPurgeMissingChangeNumberWritesNothing(t *testing.T) {
	const name = `bad "quoted" name`
	for _, g := range entityGroups {
		for label, setup := range map[string]func(e *scriptEnv, k []string){
			"no index entry": func(e *scriptEnv, k []string) {
				require.Nil(e.t, e.client.Eval(`redis.call('ZREM', KEYS[1], ARGV[1]) return 1`, []string{k[2]}, name))
			},
			"nonnumeric cn": func(e *scriptEnv, k []string) {
				require.Nil(e.t, e.client.Eval(`redis.call('ZADD', KEYS[1], '1.5', ARGV[1]) return 1`, []string{k[2]}, name))
			},
		} {
			for _, fingerprint := range []string{"present", "absent"} {
				t.Run(g.name+" "+label+" fingerprint "+fingerprint, func(t *testing.T) {
					e := newScriptEnv(t)
					k := g.keys(e)
					require.Nil(t, g.write(e, testFp, testLongRetention, 9, ent{"good", 8, true, `{}`}, ent{name, 9, true, `{}`}))
					setup(e, k)
					if fingerprint == "absent" {
						// a refused purge must not claim the environment by writing the fingerprint
						require.Nil(t, e.client.Eval(`redis.call('HDEL', KEYS[1], 'fingerprint') return 1`, []string{k[0]}))
					}
					before := e.dumpAll()
					err := e.purgeEntities(k, 0, true)
					require.NotNil(t, err)
					assert.Equal(t, PurgeInvalidMarker, errHead(err.Error()), err.Error())
					assert.Contains(t, err.Error(), `member="bad \"quoted\" name"`, err.Error())
					assert.Equal(t, before, e.dumpAll(), "no fingerprint, watermark, delete or count write")
				})
			}
		}
	}
}

func TestInlinePurgeMissingChangeNumberWritesNothing(t *testing.T) {
	for _, g := range entityGroups {
		for label, setup := range map[string]func(e *scriptEnv, k []string){
			"no index entry": func(e *scriptEnv, k []string) {
				require.Nil(e.t, e.client.Eval(`redis.call('ZREM', KEYS[1], 'bad') return 1`, []string{k[2]}))
			},
			"nonnumeric cn": func(e *scriptEnv, k []string) {
				require.Nil(e.t, e.client.Eval(`redis.call('ZADD', KEYS[1], '1.5', 'bad') return 1`, []string{k[2]}))
			},
		} {
			t.Run(g.name+" "+label, func(t *testing.T) {
				e := newScriptEnv(t)
				k := g.keys(e)
				require.Nil(t, g.write(e, testFp, testLongRetention, 9, ent{"good", 8, true, `{}`}, ent{"bad", 9, true, `{}`}))
				setup(e, k)

				require.Nil(t, g.write(e, testFp, 0, 12, ent{"new", 12, false, `{"v":12}`}))
				d := e.dump()
				assert.Equal(t, float64(12), d[k[2]].Scores["new"], "the entity write still applies")
				assert.Contains(t, d[k[3]].Scores, "bad", "the invalid row is left untouched")
				assert.Contains(t, d[k[1]].Fields, "bad")
				assert.NotContains(t, d[k[4]].Scores, "bad")
				assert.Equal(t, float64(8), d[k[4]].Scores["good"], "later rows still expire")
			})
		}
	}
}

func TestInlineExpiryPagesPastInvalidPrefix(t *testing.T) {
	for _, g := range entityGroups {
		t.Run(g.name, func(t *testing.T) {
			e := newScriptEnv(t)
			k := g.keys(e)
			require.Nil(t, g.write(e, testFp, testLongRetention, 8, ent{"good", 8, true, `{}`}))
			require.Nil(t, e.client.Eval(`
				redis.call('ZADD', KEYS[1], 2, 'good')
				for i = 1, 100 do redis.call('ZADD', KEYS[1], 1, string.format('bad%03d', i)) end
				return 1`, []string{k[3]}))

			require.Nil(t, g.write(e, testFp, 0, 12, ent{"new", 12, false, `{"v":12}`}))
			d := e.dump()
			assert.Equal(t, float64(12), d[k[2]].Scores["new"], "the entity write still applies")
			assert.Equal(t, float64(8), d[k[4]].Scores["good"], "the valid row behind 100 invalid rows is watermarked")
			assert.NotContains(t, d[k[3]].Scores, "good", "and removed from the removal clock")
			assert.NotContains(t, d[k[1]].Fields, "good")
			assert.NotContains(t, d[k[2]].Scores, "good")
			assert.Len(t, d[k[3]].Scores, 100, "every invalid row is left untouched")
		})
	}

	for _, g := range entityGroups {
		for _, tc := range []struct {
			name        string
			invalidRows int
			wantPurged  bool
		}{
			{name: "valid row at the 1000-row cap", invalidRows: 999, wantPurged: true},
			{name: "valid row beyond the 1000-row cap", invalidRows: 1000, wantPurged: false},
		} {
			t.Run(g.name+" "+tc.name, func(t *testing.T) {
				e := newScriptEnv(t)
				k := g.keys(e)
				require.Nil(t, g.write(e, testFp, testLongRetention, 8, ent{"good", 8, true, `{}`}))
				require.Nil(t, e.client.Eval(`
					redis.call('ZADD', KEYS[1], 2, 'good')
					for i = 1, tonumber(ARGV[1]) do redis.call('ZADD', KEYS[1], 1, string.format('bad%04d', i)) end
					return 1`, []string{k[3]}, tc.invalidRows))
				want := e.dumpWithoutClock()

				require.Nil(t, g.write(e, testFp, 0, 8, ent{"new", 12, false, `{"v":12}`}))

				want[k[1]].Fields["new"] = `{"v":12}`
				want[k[2]].Scores["new"] = 12
				if tc.wantPurged {
					delete(want[k[1]].Fields, "good")
					delete(want[k[2]].Scores, "good")
					delete(want[k[3]].Scores, "good")
					want[k[4]] = dumped{Type: "zset", Scores: map[string]float64{"good": 8}}
				}
				assert.Equal(t, want, e.dumpWithoutClock(), "only the entity write and expected in-cap valid-row purge mutate state")

				d := e.dump()
				remaining := tc.invalidRows
				if !tc.wantPurged {
					remaining++
					assert.Contains(t, d[k[1]].Fields, "good", "the valid row beyond the cap keeps its data")
					assert.Equal(t, float64(8), d[k[2]].Scores["good"], "and its index entry")
					assert.Contains(t, d[k[3]].Scores, "good", "and its removal entry")
					assert.NotContains(t, d[k[4]].Scores, "good", "and has no watermark")
				}
				assert.Len(t, d[k[3]].Scores, remaining, "every invalid row and any beyond-cap valid row remain")
			})
		}
	}
}

func TestPurgeEntityModeKeyLayouts(t *testing.T) {
	e := newScriptEnv(t)
	g := entityGroups[0]
	k := g.keys(e)

	seed := func(name string) {
		require.Nil(t, g.write(e, testFp, testLongRetention, 5, ent{name, 5, true, `{}`}))
	}
	seed("n")
	require.Nil(t, e.purgeEntities(k, 0, false))
	d := e.dump()
	assert.Equal(t, "zset", d[k[4]].Type, "the purged key stays a sorted set without a count key")
	assert.Equal(t, float64(5), d[k[4]].Scores["n"])
	assert.NotContains(t, d, e.keys.PurgeLast())
	assertPurged(t, e, g, "n", 5)

	seed("m")
	require.Nil(t, e.purgeEntities(k, 0, true))
	assert.Equal(t, "1", e.dump()[e.keys.PurgeLast()].Str, "the count goes to KEYS[6] with a count key")
	assertPurged(t, e, g, "m", 5)

	before := e.dumpAll()
	for _, bad := range [][]string{k[:4], append(slices.Clone(k), "x", "y")} {
		err := e.client.Eval(PurgeScript, e.fenceKeys(bad), fenceArgs([]interface{}{testFp, int64(0), int64(100), int64(1)}))
		require.NotNil(t, err)
		assert.True(t, ErrorHasMarker(err, BadArgsMarker), err.Error())
	}
	assert.Equal(t, before, e.dumpAll())
}

func TestPurgeSegmentModeKeyLayouts(t *testing.T) {
	for _, withCount := range []bool{false, true} {
		t.Run(fmt.Sprintf("with count %t", withCount), func(t *testing.T) {
			e := newScriptEnv(t)
			k := e.keys.SegmentKeys("s")
			require.Nil(t, e.segmentWithRetention(testFp, testLongRetention, "s", 5,
				[]segKey{{"stay", 1}}, []segKey{{"old", 2}, {"retained", 3}}))
			e.zadd(k[3], 1, "old")
			e.zadd(k[3], int64(e.redisNowMs()+60000), "retained")
			want := e.dumpWithoutClock()

			keys := slices.Clone(k)
			if withCount {
				keys = append(keys, e.keys.PurgeLast())
			}
			require.Nil(t, e.client.Eval(PurgeScript, e.fenceKeys(keys),
				fenceArgs([]interface{}{testFp, int64(0), int64(100), int64(0)})))

			delete(want[k[2]].Scores, "old")
			delete(want[k[3]].Scores, "old")
			if withCount {
				want[e.keys.PurgeLast()] = dumped{Type: "string", Str: "1"}
			}
			after := e.dumpWithoutClock()
			assert.Equal(t, want, after, "segment purge removes only the expired tombstone and optional count")
			assert.Equal(t, map[string]float64{"stay": 1}, after[k[1]].Scores, "active segment keys are untouched")
			assert.Equal(t, map[string]float64{"retained": 3}, after[k[2]].Scores)
			assert.NotContains(t, after, e.keys.FlagPurged(), "segment mode introduces no entity watermark")
		})
	}
}

// redisNowMs returns the Redis server clock in milliseconds, the clock every script stamps removals with
func (e *scriptEnv) redisNowMs() float64 {
	e.t.Helper()
	err := e.client.Eval(`local t = redis.call('TIME') return redis.error_reply(string.format('%d', t[1] * 1000 + math.floor(t[2] / 1000)))`, nil)
	require.NotNil(e.t, err)
	v, perr := strconv.ParseFloat(payload(err), 64)
	require.Nil(e.t, perr, payload(err))
	return v
}

// TestLargePurgeCompletesWithConcurrentReads purges a large batch of expired removals on real Redis while a Reader keeps
// reading the same namespace. The purge must finish within a generous bound and no concurrent read may fail.
func TestLargePurgeCompletesWithConcurrentReads(t *testing.T) {
	e := newScriptEnv(t)
	const removals = 5000
	ents := make([]ent, 0, removals)
	for i := range removals {
		ents = append(ents, ent{fmt.Sprintf("large-%05d", i), int64(i + 1), true, `{}`})
	}
	require.Nil(t, e.flags(testFp, removals+1, ents...))
	time.Sleep(5 * time.Millisecond)

	opts := wtOptions()
	opts.Retention = time.Millisecond
	opts.PurgeBatch = 100
	hold := &firstReadHold{entered: make(chan struct{}), release: make(chan struct{})}
	var releaseOnce sync.Once
	releaseRead := func() { releaseOnce.Do(func() { close(hold.release) }) }
	var reads atomic.Int64
	var batches atomic.Int32
	var overlapped atomic.Bool
	purgeBegun := make(chan struct{})
	w, err := NewWriter(withScores(&purgeSignalClient{PrefixedRedisClient: e.client, begun: func() {
		switch batches.Add(1) {
		case 1:
			close(purgeBegun)
		case 2:
			// The first read has been held since before the purge; it now completes mid-purge.
			releaseRead()
			// Holds the purge between batches until a whole read has run: two more, as one may already be in flight.
			want := reads.Load() + 2
			for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
				if reads.Load() >= want {
					overlapped.Store(true)
					return
				}
			}
		}
	}}), e.keys, testFp, opts, &wtLogger{})
	require.NoError(t, err)

	rc, err := NewReadClient(&conf.RedisConfig{Host: "localhost", Port: 6379, Database: 0, Network: "tcp", Prefix: e.prefix})
	require.NoError(t, err)
	t.Cleanup(func() { _ = rc.Close() })
	rkeys, err := NewKeys(rc.Prefix(), "test-api-key", "")
	require.NoError(t, err)
	r, err := NewReader(rc, rkeys, testFp)
	require.NoError(t, err)

	rc.client.AddHook(hold)
	t.Cleanup(releaseRead)

	stop := make(chan struct{})
	readDone := make(chan struct{})
	var readErr error
	go func() {
		defer close(readDone)
		for {
			select {
			case <-stop:
				return
			default:
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, err := r.ReadMeta(ctx)
			cancel()
			if err != nil {
				readErr = err
				return
			}
			reads.Add(1)
		}
	}()

	select {
	case <-hold.entered:
	case <-time.After(time.Minute):
		releaseRead()
		close(stop)
		<-readDone
		require.FailNow(t, "read did not reach redis")
	}

	purged := make(chan error, 1)
	start := time.Now()
	go func() { purged <- w.purge() }()
	select {
	case <-purgeBegun:
	case <-time.After(time.Minute):
		releaseRead()
		close(stop)
		<-readDone
		require.FailNow(t, "large purge did not start while the read was in flight")
	}

	select {
	case err := <-purged:
		require.NoError(t, err)
	case <-time.After(time.Minute):
		close(stop)
		<-readDone
		require.FailNow(t, "large purge did not complete within a minute")
	}
	elapsed := time.Since(start)
	close(stop)
	<-readDone
	require.NoError(t, readErr, "reads during the purge must succeed")
	require.True(t, overlapped.Load(), "a read must complete while the purge is between batches")
	t.Logf("purged %d removals in %s while %d reads succeeded", removals, elapsed, reads.Load())

	fk := e.keys.FlagScriptKeys()
	d := e.dump()
	assert.Empty(t, d[fk[1]].Fields, "every expired removal leaves the data hash")
	assert.Empty(t, d[fk[2]].Scores, "every index entry leaves with its data")
	assert.Empty(t, d[fk[3]].Scores, "every removal entry leaves with its data")
}

// purgeSignalClient reports when the writer starts its first PurgeScript call.
type purgeSignalClient struct {
	*redis.PrefixedRedisClient
	begun func()
}

func (c *purgeSignalClient) Eval(script string, keys []string, args ...interface{}) error {
	if script == PurgeScript {
		c.begun()
	}
	return c.PrefixedRedisClient.Eval(script, keys, args...)
}

// firstReadHold holds the first HGETALL issued on a read client until release is closed or the call context ends.
type firstReadHold struct {
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (h *firstReadHold) DialHook(next goredis.DialHook) goredis.DialHook { return next }

func (h *firstReadHold) ProcessHook(next goredis.ProcessHook) goredis.ProcessHook {
	return func(ctx context.Context, cmd goredis.Cmder) error {
		if cmd.Name() == "hgetall" {
			first := false
			h.once.Do(func() {
				first = true
				close(h.entered)
			})
			if first {
				select {
				case <-h.release:
				case <-ctx.Done():
				}
			}
		}
		return next(ctx, cmd)
	}
}

func (h *firstReadHold) ProcessPipelineHook(next goredis.ProcessPipelineHook) goredis.ProcessPipelineHook {
	return next
}
