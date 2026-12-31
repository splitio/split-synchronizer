package redisstate

import "strings"

const (
	// EnvMismatchMarker is the error text a script returns when the stored fingerprint differs from the writer's
	EnvMismatchMarker = "PROXY_ENV_MISMATCH"
	// SchemaUnsupportedMarker is the error text a script returns when the stored schema is not version 1.
	SchemaUnsupportedMarker = "PROXY_SCHEMA_UNSUPPORTED"
	// BadArgsMarker is the error text a script returns when its argument count is inconsistent
	BadArgsMarker = "PROXY_BAD_ARGS"
	// LostWriteMarker is the error text a write script returns when Redis no longer has the writer's last acknowledged cursor
	LostWriteMarker = "PROXY_LOST_WRITE"
	// MetaWrongTypeMarker is the error text a script returns when the meta hash key holds another type. Unlike a plain
	// WRONGTYPE (an entity key), it is a round failure: the writer retries it and skips nothing.
	MetaWrongTypeMarker = "PROXY_META_WRONGTYPE"
	// DataWrongTypeMarker is the error text the write scripts return when the data, index or removal key of an entity
	// set holds another type. The script checks all of them before its first write, so a refused call writes nothing.
	DataWrongTypeMarker = "PROXY_DATA_WRONGTYPE"
	// PurgeInvalidMarker is the error text a standalone purge returns when an expired removal row has no numeric change
	// number in the index. The script checks every selected row before its first write, so a refused call writes nothing.
	PurgeInvalidMarker = "PROXY_PURGE_INVALID"
	// FencedMarker is the error text a fenced script returns when the caller no longer holds the writer lease, or when
	// its fencing token is not the one stored in the meta hash. A refused call writes nothing.
	FencedMarker = "PROXY_FENCED"
	// FenceInvalidMarker is raised by the acquire script when the stored fence is not a positive integer
	FenceInvalidMarker = "PROXY_FENCE_INVALID"
)

// wrongTypeMarker is the Redis error for a key that holds another type. Retrying can not fix it, so the writer treats
// it like a refused chunk: the entity is isolated, skipped instead of stalling the queue.
const wrongTypeMarker = "WRONGTYPE"

// ErrorHasMarker reports whether err carries the given script refusal marker
func ErrorHasMarker(err error, marker string) bool {
	return err != nil && strings.Contains(err.Error(), marker)
}

// maxIntDigits bounds the digits isint accepts: Lua numbers are doubles, which hold integers exactly up to 2^53
// (16 digits), so a longer number would be stored rounded.
const maxIntDigits = 15

// luaPrelude defines the helpers every script shares: isint accepts only optionally signed decimal integers of at most
// 15 digits (so "1.5", "1e3", "" and numbers a double would round are refused) and nowMs reads the Redis clock, so the
// removal clock is the one Redis clock. checkType refuses a key that holds a type other than the expected one (or none).
// checkFence refuses a call whose owner does not hold the lease key or whose token is not the fence field of the meta hash.
const luaPrelude = `local function isint(s)
  return s ~= false and s ~= nil and string.match(s, '^%-?%d+$') ~= nil and #(string.gsub(s, '^%-', '')) <= 15
end
local function checkType(key, want)
  local ty = redis.call('TYPE', key)['ok']
  if ty ~= want and ty ~= 'none' then
    error('PROXY_DATA_WRONGTYPE')
  end
end
local function nowMs()
  local t = redis.call('TIME')
  return tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
end
local function checkMeta(key)
  local ty = redis.call('TYPE', key)['ok']
  if ty ~= 'hash' and ty ~= 'none' then
    error('PROXY_META_WRONGTYPE')
  end
  local schema = redis.call('HGET', key, 'schema')
  if schema ~= false and schema ~= '1' then
    error('PROXY_SCHEMA_UNSUPPORTED')
  end
end
local function checkFence(leaseKey, metaKey, owner, token)
  if owner == nil or owner == '' or not isint(token) then
    error('PROXY_BAD_ARGS')
  end
  if redis.call('GET', leaseKey) ~= owner then
    error('PROXY_FENCED')
  end
  if tonumber(redis.call('HGET', metaKey, 'fence')) ~= tonumber(token) then
    error('PROXY_FENCED')
  end
end

local function checkExpected(metaKey, field, expectedRaw)
  local expected = tonumber(expectedRaw)
  if expected < 0 then
    return nil
  end
  local raw = redis.call('HGET', metaKey, field)
  if isint(raw) and tonumber(raw) >= expected then
    return nil
  end
  local observed = raw
  if raw == false or raw == nil then
    observed = 'missing'
  elseif not isint(raw) then
    observed = 'invalid'
  end
  return redis.error_reply('PROXY_LOST_WRITE expected=' .. expectedRaw .. ' observed=' .. observed)
end
`

// luaExpire defines expireEntities, the one purge helper shared by the standalone purge (strict) and the inline expiry of
// the entity script (lenient). It selects up to limit rows of the removal clock older than cutoff. For every valid row it
// writes max(existing watermark, row CN), removes index/removal evidence, and deletes data last, all in one script call.
// A denied watermark leaves readable data and retry evidence; a denied removal can leave only the watermark, which the
// reader ignores and a retry reuses. Before the rows, one HDEL of the empty field is the first write-flagged command, so
// Redis admits later deny-OOM writes at maxmemory. The empty field cannot hold a valid entity. A row is valid when the
// index holds a numeric change number for it. Strict mode raises
// PROXY_PURGE_INVALID with the safely quoted member before any write when a selected row is invalid. Lenient mode leaves an
// invalid row untouched, so
// a resync can rebuild its index entry. Lenient mode pages past invalid rows but inspects at most 10 x limit removal
// rows per invocation, so a larger invalid prefix can leave later valid rows for a future repair; every page is read
// before the first write. Strict purge selection is unchanged. The max is done here, not with ZADD GT, which needs Redis 6.2.
// It returns the number of valid rows it purged.
const luaExpire = `local function expireEntities(dataKey, indexKey, removedKey, purgedKey, cutoff, limit, strict)
  local names = {}
  local cns = {}
  local offset = 0
  local inspected = 0
  local scanCap = 10 * limit
  while #names < limit and (strict or inspected < scanCap) do
    local pageSize = limit - #names
    if not strict then
      pageSize = math.min(pageSize, scanCap - inspected)
    end
    local page = redis.call('ZRANGEBYSCORE', removedKey, '-inf', cutoff, 'LIMIT', offset, pageSize)
    if #page == 0 then
      break
    end
    inspected = inspected + #page
    offset = offset + #page
    for _, name in ipairs(page) do
      local sc = redis.call('ZSCORE', indexKey, name)
      if sc ~= false and sc ~= nil and isint(sc) then
        names[#names + 1] = name
        cns[#names] = tonumber(sc)
      elseif strict then
        error(string.format('PROXY_PURGE_INVALID member=%q', name))
      end
    end
  end
  if #names > 0 then
    redis.call('HDEL', dataKey, '')
  end
  for i, name in ipairs(names) do
    local cn = cns[i]
    local cur = redis.call('ZSCORE', purgedKey, name)
    if cur == false or cur == nil or tonumber(cur) < cn then
      redis.call('ZADD', purgedKey, cn, name)
    end
    redis.call('ZREM', indexKey, name)
    redis.call('ZREM', removedKey, name)
    redis.call('HDEL', dataKey, name)
  end
  return #names
end
`

// FlagScript atomically upserts feature flags (or any entity set) and their cursor.
// KEYS come from Keys.FlagScriptKeys plus Keys.Lease as the last key. It validates arguments, the fingerprint, the fence
// and the key types before writing anything. Expired removal rows are purged first, with their purged-CN watermark, and
// the entities are then applied against the new watermarks: an archived entity at or below its name's watermark is
// skipped, and any applied active entity clears the watermark of its name.
const FlagScript = luaPrelude + luaExpire + `-- KEYS: 1 meta, 2 data hash, 3 index zset, 4 removed zset, 5 purged zset, 6 lease (last)
-- ARGV: 1 fingerprint, 2 retentionMs, 3 cursorField, 4 cursor, 5 n, then per entity 4 values: name, cn, removed(0|1), json, then expected, owner, token (last three)
if not isint(ARGV[2]) or tonumber(ARGV[2]) < 0 or not isint(ARGV[4]) or not isint(ARGV[5]) or not isint(ARGV[#ARGV - 2]) then
  return redis.error_reply('PROXY_BAD_ARGS')
end
local n = tonumber(ARGV[5])
if n < 0 or #ARGV ~= 8 + n * 4 then
  return redis.error_reply('PROXY_BAD_ARGS')
end
for i = 0, n - 1 do
  local b = 6 + i * 4
  if not isint(ARGV[b + 1]) or (ARGV[b + 2] ~= '0' and ARGV[b + 2] ~= '1') then
    return redis.error_reply('PROXY_BAD_ARGS')
  end
end
local now = nowMs()
checkMeta(KEYS[1])
local fp = redis.call('HGET', KEYS[1], 'fingerprint')
if fp and fp ~= ARGV[1] then
  return redis.error_reply('PROXY_ENV_MISMATCH')
end
checkFence(KEYS[#KEYS], KEYS[1], ARGV[#ARGV - 1], ARGV[#ARGV])
checkType(KEYS[2], 'hash')
checkType(KEYS[3], 'zset')
checkType(KEYS[4], 'zset')
checkType(KEYS[5], 'zset')
local lostWrite = checkExpected(KEYS[1], ARGV[3], ARGV[#ARGV - 2])
if lostWrite then
  return lostWrite
end
if not fp then
  redis.call('HSET', KEYS[1], 'fingerprint', ARGV[1])
end
redis.call('HSET', KEYS[1], 'updatedAtMs', now)
expireEntities(KEYS[2], KEYS[3], KEYS[4], KEYS[5], now - tonumber(ARGV[2]), 100, false)
for i = 0, n - 1 do
  local b = 6 + i * 4
  local name = ARGV[b]
  local cn = tonumber(ARGV[b + 1])
  local cur = tonumber(redis.call('ZSCORE', KEYS[3], name) or '-1')
  local removed = ARGV[b + 2] == '1'
  -- Redis never moves back: cn > cur. A source change number that regresses is a non-goal and is not corrected by resync.
local apply = cn > cur
  local mark = redis.call('ZSCORE', KEYS[5], name)
  if removed and mark ~= false and mark ~= nil and cn <= tonumber(mark) then
    apply = false
  elseif (not apply) and cn == cur then
    if removed then
      apply = (redis.call('ZSCORE', KEYS[4], name) == false)
    else
      apply = true
    end
  end
  if apply then
    redis.call('HSET', KEYS[2], name, ARGV[b + 3])
    redis.call('ZADD', KEYS[3], cn, name)
    if removed then
      -- an entity that is already tombstoned keeps its first removal time, so retention is not restarted by a resync
      if redis.call('ZSCORE', KEYS[4], name) == false then
        redis.call('ZADD', KEYS[4], now, name)
      end
    else
      redis.call('ZREM', KEYS[4], name)
      if mark ~= false and mark ~= nil then
        redis.call('ZREM', KEYS[5], name)
      end
    end
  end
end
if redis.call('HEXISTS', KEYS[1], ARGV[3]) == 0 then
  redis.call('HSET', KEYS[1], ARGV[3], '-1')
end
local current = redis.call('HGET', KEYS[1], ARGV[3])
local till = isint(current) and tonumber(current) or -1
if tonumber(ARGV[4]) > till then
  redis.call('HSET', KEYS[1], ARGV[3], ARGV[4])
end
return 1
`

// RuleBasedSegmentScript is the entity script applied to rule-based segments (KEYS from Keys.RuleBasedSegmentScriptKeys)
const RuleBasedSegmentScript = FlagScript

// SegmentScript atomically applies key additions, removals (tombstones) and the cursor of one segment.
// A key in both lists of one call ends active (add wins). Across calls a tie at an equal cn keeps the existing state.
// KEYS come from Keys.SegmentKeys plus Keys.Lease as the last key.
const SegmentScript = luaPrelude + `-- KEYS: 1 meta, 2 active zset, 3 removed zset, 4 segat zset (removal ms), 5 lease (last)
-- ARGV: 1 fingerprint, 2 retentionMs (validated, unused: segment tombstones do not expire), 3 name, 4 cursorField, 5 cursor, 6 nAdd, 7 nRemove, then nAdd pairs (key, cn), then nRemove pairs (key, cn), then expected, owner, token (last three)
local nAdd = tonumber(ARGV[6])
local nRem = tonumber(ARGV[7])
if not isint(ARGV[2]) or tonumber(ARGV[2]) < 0 or not isint(ARGV[5]) or not isint(ARGV[6]) or not isint(ARGV[7]) or not isint(ARGV[#ARGV - 2]) then
  return redis.error_reply('PROXY_BAD_ARGS')
end
if nAdd < 0 or nRem < 0 or #ARGV ~= 10 + 2 * (nAdd + nRem) then
  return redis.error_reply('PROXY_BAD_ARGS')
end
local base = 7 + 2 * nAdd
for i = 0, nAdd - 1 do
  if not isint(ARGV[9 + 2 * i]) then
    return redis.error_reply('PROXY_BAD_ARGS')
  end
end
for i = 0, nRem - 1 do
  if not isint(ARGV[base + 2 + 2 * i]) then
    return redis.error_reply('PROXY_BAD_ARGS')
  end
end
local now = nowMs()
checkMeta(KEYS[1])
local fp = redis.call('HGET', KEYS[1], 'fingerprint')
if fp and fp ~= ARGV[1] then
  return redis.error_reply('PROXY_ENV_MISMATCH')
end
checkFence(KEYS[#KEYS], KEYS[1], ARGV[#ARGV - 1], ARGV[#ARGV])
checkType(KEYS[2], 'zset')
checkType(KEYS[3], 'zset')
checkType(KEYS[4], 'zset')
local lostWrite = checkExpected(KEYS[1], ARGV[4], ARGV[#ARGV - 2])
if lostWrite then
  return lostWrite
end
if not fp then
  redis.call('HSET', KEYS[1], 'fingerprint', ARGV[1])
end
redis.call('HSET', KEYS[1], 'updatedAtMs', now)
if redis.call('HEXISTS', KEYS[1], ARGV[4]) == 0 then
  redis.call('HSET', KEYS[1], ARGV[4], '-1')
end
-- The removal clock (KEYS[4]) is still written so the key layout stays as before and a writer that still purges
-- segment tombstones keeps working during a rollout; this version never reads it for segments.
-- Conflict rule for keys (add wins within one call):
--   removals run first; a removal applies only when cn > cur, and the keys it applies to are remembered in removedNow.
--   adds run second; an add applies when cn > cur, or when cn == cur and the same call removed the key (add wins).
--   Across calls a tie at an equal cn keeps the existing state: a replayed add never replaces a tombstone at cn,
--   and a replayed removal never replaces an active key at cn. A lower cn is always ignored.
--   Add wins applies to segment keys only; flags and rule-based segments keep last arrival at an equal change number.
local removedNow = {}
for i = 0, nRem - 1 do
  local key = ARGV[base + 1 + 2 * i]
  local cn = tonumber(ARGV[base + 2 + 2 * i])
  local cur = math.max(tonumber(redis.call('ZSCORE', KEYS[2], key) or '-1'), tonumber(redis.call('ZSCORE', KEYS[3], key) or '-1'))
  if cn > cur then
    redis.call('ZADD', KEYS[3], cn, key)
    redis.call('ZADD', KEYS[4], now, key)
    redis.call('ZREM', KEYS[2], key)
    removedNow[key] = true
  end
end
for i = 0, nAdd - 1 do
  local key = ARGV[8 + 2 * i]
  local cn = tonumber(ARGV[9 + 2 * i])
  local cur = math.max(tonumber(redis.call('ZSCORE', KEYS[2], key) or '-1'), tonumber(redis.call('ZSCORE', KEYS[3], key) or '-1'))
  if cn > cur or (cn == cur and removedNow[key]) then
    redis.call('ZADD', KEYS[2], cn, key)
    redis.call('ZREM', KEYS[3], key)
    redis.call('ZREM', KEYS[4], key)
  end
end
local current = redis.call('HGET', KEYS[1], ARGV[4])
local till = isint(current) and tonumber(current) or -1
if tonumber(ARGV[5]) > till then
  redis.call('HSET', KEYS[1], ARGV[4], ARGV[5])
end
-- Segment tombstones are never expired here (ARGV[2], the retention, is only validated): a boot from Redis must see
-- every removal that Bolt still serves. Only flag and rule-based segment tombstones expire.
return 1
`

// countMismatchMarker is the error marker SegmentCheckScript returns when Redis does not hold the expected segment
const countMismatchMarker = "PROXY_COUNT_MISMATCH"

// SegmentCheckScript fails with PROXY_COUNT_MISMATCH unless the cursor field of the segment is a number and not
// negative, its active key count is ARGV[1] and its tombstone count is ARGV[3]. KEYS come from Keys.SegmentKeys, ARGV[2] is
// the segment name. Comparing the tombstone count too catches a swap that keeps the active count (a lost removal leaves
// one tombstone fewer); it is a count, not a member checksum.
const SegmentCheckScript = luaPrelude + `-- KEYS: 1 meta, 2 active zset, 3 removed zset, 4 segat zset
-- ARGV: 1 active count, 2 segment name, 3 tombstone count
if #ARGV ~= 3 or not isint(ARGV[1]) or not isint(ARGV[3]) then
  return redis.error_reply('PROXY_BAD_ARGS')
end
checkMeta(KEYS[1])
local till = tonumber(redis.call('HGET', KEYS[1], 'seg.' .. ARGV[2] .. '.till'))
if not till or till < 0 or redis.call('ZCARD', KEYS[2]) ~= tonumber(ARGV[1]) or redis.call('ZCARD', KEYS[3]) ~= tonumber(ARGV[3]) then
  return redis.error_reply('PROXY_COUNT_MISMATCH')
end
return 1
`

// SegmentDropScript deletes a segment: no resync calls it any more (a segment the local state does not list is kept, FME-22637),
// it stays for the explicit cleanup of a later change. It deletes its three keys and its cursor
// field. KEYS come from Keys.SegmentKeys plus Keys.Lease as the last key. It checks the stored fingerprint and the fence
// like the write scripts: a foreign one returns the env mismatch marker and deletes nothing, and an absent one is
// accepted without being written.
// ARGV: 1 fingerprint, 2 segment name, 3 owner, 4 token.
const SegmentDropScript = luaPrelude + `-- KEYS: 1 meta, 2 active zset, 3 removed zset, 4 segat zset, 5 lease (last)
-- ARGV: 1 fingerprint, 2 segment name, 3 owner, 4 token
if #ARGV ~= 4 then
  return redis.error_reply('PROXY_BAD_ARGS')
end
checkMeta(KEYS[1])
local fp = redis.call('HGET', KEYS[1], 'fingerprint')
if fp and fp ~= ARGV[1] then
  return redis.error_reply('PROXY_ENV_MISMATCH')
end
checkFence(KEYS[#KEYS], KEYS[1], ARGV[#ARGV - 1], ARGV[#ARGV])
redis.call('DEL', KEYS[2], KEYS[3], KEYS[4])
redis.call('HDEL', KEYS[1], 'seg.' .. ARGV[2] .. '.till')
return 1
`

// SegmentRepairScript deletes the keys of one segment and sets its cursor field to -1 in one atomic call, so no restart
// can read a current cursor over a partially deleted segment. KEYS come from Keys.SegmentKeys plus Keys.Lease as the last
// key. It checks the stored fingerprint and the fence like the write scripts: a foreign one returns the env mismatch
// marker and deletes nothing, and an absent one is accepted without being written.
// ARGV: 1 fingerprint, 2 cursor field of the segment (Keys.SegmentCursorField), 3 owner, 4 token.
const SegmentRepairScript = luaPrelude + `-- KEYS: 1 meta, 2 active zset, 3 removed zset, 4 segat zset, 5 lease (last)
-- ARGV: 1 fingerprint, 2 cursorField, 3 owner, 4 token
if #ARGV ~= 4 then
  return redis.error_reply('PROXY_BAD_ARGS')
end
checkMeta(KEYS[1])
local fp = redis.call('HGET', KEYS[1], 'fingerprint')
if fp and fp ~= ARGV[1] then
  return redis.error_reply('PROXY_ENV_MISMATCH')
end
checkFence(KEYS[#KEYS], KEYS[1], ARGV[#ARGV - 1], ARGV[#ARGV])
redis.call('DEL', KEYS[2], KEYS[3], KEYS[4])
redis.call('HSET', KEYS[1], ARGV[2], '-1')
return 1
`

// PurgeScript removes up to ARGV[3] expired removal markers from one index: the entries of the removal clock zset
// older than the retention (ARGV[2]) leave the index and the clock. KEYS depend on the mode (ARGV[4]):
//   - entity mode (hasData=1, flags and rule-based segments): Keys.FlagScriptKeys or Keys.RuleBasedSegmentScriptKeys
//     (meta, data, index, removed, purged), the optional purge count key (Keys.PurgeLast) at KEYS[6], then Keys.Lease last.
//     6 keys without the count key, 7 with it. Each purged row writes max(existing, its CN) to the purged zset and deletes
//     its data, index and removal entries in the same call (see luaExpire).
//   - segment mode (hasData=0): Keys.SegmentKeys (meta, active, tombstones, removal clock), the optional count key at
//     KEYS[5], then Keys.Lease last. 5 keys without the count key, 6 with it. KEYS[2] is not touched; the writer no longer
//     purges segments, FME-22637.
//
// Any other key count returns PROXY_BAD_ARGS. It checks the fingerprint and the fence like the write scripts (an absent
// fingerprint is set, a foreign one is refused) and writes the number of rows it selected to the string count key, so the
// Writer can repeat the call while the count equals the batch. In entity mode it checks the key types before its first
// write and returns PROXY_PURGE_INVALID, writing nothing (an absent fingerprint is set only after that validation), when a selected row has no numeric CN in the index.
const PurgeScript = luaPrelude + luaExpire + `-- KEYS: see above; ARGV: 1 fingerprint, 2 retentionMs, 3 batch, 4 hasData (0|1), 5 owner, 6 token
if #ARGV ~= 6 or not isint(ARGV[2]) or tonumber(ARGV[2]) < 0 or not isint(ARGV[3]) or tonumber(ARGV[3]) <= 0 then
  return redis.error_reply('PROXY_BAD_ARGS')
end
if ARGV[4] ~= '0' and ARGV[4] ~= '1' then
  return redis.error_reply('PROXY_BAD_ARGS')
end
local entity = ARGV[4] == '1'
local base = 5
if entity then base = 6 end
if #KEYS ~= base and #KEYS ~= base + 1 then
  return redis.error_reply('PROXY_BAD_ARGS')
end
local now = nowMs()
checkMeta(KEYS[1])
local fp = redis.call('HGET', KEYS[1], 'fingerprint')
if fp and fp ~= ARGV[1] then
  return redis.error_reply('PROXY_ENV_MISMATCH')
end
checkFence(KEYS[#KEYS], KEYS[1], ARGV[#ARGV - 1], ARGV[#ARGV])
if entity then
  checkType(KEYS[2], 'hash')
  checkType(KEYS[3], 'zset')
  checkType(KEYS[4], 'zset')
  checkType(KEYS[5], 'zset')
end
if not fp and not entity then
  redis.call('HSET', KEYS[1], 'fingerprint', ARGV[1])
end
local cutoff = now - tonumber(ARGV[2])
local count
if entity then
  count = expireEntities(KEYS[2], KEYS[3], KEYS[4], KEYS[5], cutoff, tonumber(ARGV[3]), true)
  -- the fingerprint is claimed only after strict validation passed: a refused purge writes nothing
  if not fp then
    redis.call('HSET', KEYS[1], 'fingerprint', ARGV[1])
  end
else
  local expired = redis.call('ZRANGEBYSCORE', KEYS[4], '-inf', cutoff, 'LIMIT', 0, tonumber(ARGV[3]))
  for _, name in ipairs(expired) do
    redis.call('ZREM', KEYS[3], name)
    redis.call('ZREM', KEYS[4], name)
  end
  count = #expired
end
if #KEYS == base + 1 then redis.call('SET', KEYS[base], count) end
return 1
`

// ResetScript clears the writer state of one environment under the lease. KEYS: 1 lease, 2 meta, then up to 500 data keys.
// ARGV: 1 owner, 2 token, 3 mode, then mode arguments (at most 500 after the mode).
// Every call first runs checkFence, without a fingerprint compare. Modes:
//   - 'meta' HDELs the listed fields (ARGV[4..]) of KEYS[2].
//   - 'del' DELs KEYS[3..]. The optional ARGV[4..] are meta field names (segment cursors) that are HDELed from KEYS[2]
//     after the DEL, in the same call. Refused with PROXY_BAD_ARGS, before any write, when KEYS[3..] contains the lease
//     or meta key.
//   - 'fingerprint' sets the meta fingerprint to ARGV[4] and schema to 1. The fingerprint must be non-empty and the
//     only argument. It takes over a foreign fingerprint after the data has been cleared; it returns 1.
//
// 'fence' and 'fingerprint' are refused as field names in 'meta' and 'del' with PROXY_BAD_ARGS. An unknown mode returns
// PROXY_BAD_ARGS. Modes 'meta' and 'del' return the number of keys and fields removed.
const ResetScript = luaPrelude + `-- KEYS: 1 lease, 2 meta, 3.. data keys (mode del)
-- ARGV: 1 owner, 2 token, 3 mode, 4.. mode arguments
if #ARGV < 3 or #ARGV > 503 or #KEYS < 2 or #KEYS > 502 then
  return redis.error_reply('PROXY_BAD_ARGS')
end
checkFence(KEYS[1], KEYS[2], ARGV[1], ARGV[2])
checkMeta(KEYS[2])
local mode = ARGV[3]
local removed = 0
if mode == 'meta' or mode == 'del' then
  for i = 4, #ARGV do
    if ARGV[i] == 'fence' or ARGV[i] == 'fingerprint' then
      return redis.error_reply('PROXY_BAD_ARGS')
    end
  end
end
if mode == 'meta' then
  if #ARGV > 3 then
    removed = redis.call('HDEL', KEYS[2], unpack(ARGV, 4))
  end
elseif mode == 'del' then
  for i = 3, #KEYS do
    if KEYS[i] == KEYS[1] or KEYS[i] == KEYS[2] then
      return redis.error_reply('PROXY_BAD_ARGS')
    end
  end
  if #KEYS > 2 then
    removed = redis.call('DEL', unpack(KEYS, 3))
  end
  if #ARGV > 3 then
    removed = removed + redis.call('HDEL', KEYS[2], unpack(ARGV, 4))
  end
elseif mode == 'fingerprint' then
  if #ARGV ~= 4 or ARGV[4] == '' or #KEYS ~= 2 then
    return redis.error_reply('PROXY_BAD_ARGS')
  end
  redis.call('HSET', KEYS[2], 'fingerprint', ARGV[4], 'schema', '1')
  removed = 1
else
  return redis.error_reply('PROXY_BAD_ARGS')
end
return removed
`

// startProbeScript is the Start probe. It reads TIME and then writes, the path that needs Redis 5.0 effects
// replication; on an older server it fails with a script error, which Start reports as a minimum-version InitError.
// KEYS: 1 probe key (the writer deletes it again in the same script).
const startProbeScript = `redis.call('TIME')
redis.call('SET', KEYS[1], '1')
redis.call('DEL', KEYS[1])
return 1
`
