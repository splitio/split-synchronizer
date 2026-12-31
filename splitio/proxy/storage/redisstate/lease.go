package redisstate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	goredis "github.com/redis/go-redis/v9"

	config "github.com/splitio/go-split-commons/v10/conf"
)

// LeaseCallBound is the deadline of every lease call (acquire, renew, release). It is named and fixed, not configurable:
// the minimum lease TTL is three times this bound so one renew always fits in its interval.
const LeaseCallBound = 2 * time.Second

var (
	// ErrLeaseHeld is returned by Acquire when another owner holds the lease key. The caller stays a non-writer.
	ErrLeaseHeld = errors.New("redis state writer lease is held by another proxy")
	// ErrLeaseLost is returned by Renew when the lease key no longer belongs to the caller (expired, released or taken
	// over). The caller must stop writing at once.
	ErrLeaseLost = errors.New("redis state writer lease is not held by this proxy")
	// ErrLeaseReadOnly is returned by Acquire when Redis answers READONLY: the configured endpoint is a read only
	// replica. It is a configuration error, so the caller should retry slowly and show it in Status.
	ErrLeaseReadOnly = errors.New("redis state writer lease cannot be taken, the configured Redis endpoint is a read only replica (READONLY)")
	// ErrSchemaUnsupported is returned when the stored state schema is not version 1.
	ErrSchemaUnsupported = errors.New("redis state schema is unsupported")
)

// AcquireScript takes the writer lease and returns {token, 1, owner} when acquired or {0, 0, holder} when another owner holds it.
// KEYS: 1 lease, 2 meta. ARGV: 1 owner, 2 fingerprint, 3 ttlMs, 4 newTerm (0|1), 5 forceFresh (0|1).
// Order: checkMeta (including schema), foreign fingerprint refusal (unless forceFresh), lease check (held returns
// {0, 0} and writes nothing), then write an absent fingerprint and schema=1, fence bump or same-term reuse, SET lease PX.
// A refused call writes nothing, including when forceFresh is set.
const AcquireScript = luaPrelude + `if ARGV[1] == nil or ARGV[1] == '' or ARGV[2] == nil or ARGV[2] == '' or not isint(ARGV[3]) or tonumber(ARGV[3]) <= 0 or (ARGV[4] ~= '0' and ARGV[4] ~= '1') or (ARGV[5] ~= '0' and ARGV[5] ~= '1') then
  error('PROXY_BAD_ARGS')
end
checkMeta(KEYS[2])
local stored = redis.call('HGET', KEYS[2], 'fingerprint')
if stored ~= false and stored ~= ARGV[2] and ARGV[5] ~= '1' then
  error('PROXY_ENV_MISMATCH')
end
local cur = redis.call('GET', KEYS[1])
if cur ~= false and cur ~= ARGV[1] then
  return {0, 0, cur}
end
local fence = redis.call('HGET', KEYS[2], 'fence')
if fence ~= false and (not isint(fence) or tonumber(fence) <= 0) then
  error('` + FenceInvalidMarker + `')
end
if stored == false then
  redis.call('HSET', KEYS[2], 'fingerprint', ARGV[2])
end
if redis.call('HGET', KEYS[2], 'schema') == false then
  redis.call('HSET', KEYS[2], 'schema', '1')
end
local token = false
if cur ~= false and ARGV[4] == '0' then
  token = redis.call('HGET', KEYS[2], 'fence')
end
if not token then
  token = redis.call('HINCRBY', KEYS[2], 'fence', 1)
end
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[3])
return {tonumber(token), 1, ARGV[1]}
`

// RenewScript extends the lease when the caller still owns it and returns the current fence.
// KEYS: 1 lease, 2 meta. ARGV: 1 owner, 2 ttlMs. A foreign or missing lease raises PROXY_FENCED.
const RenewScript = luaPrelude + `if ARGV[1] == nil or ARGV[1] == '' or not isint(ARGV[2]) or tonumber(ARGV[2]) <= 0 then
  error('PROXY_BAD_ARGS')
end
if redis.call('GET', KEYS[1]) ~= ARGV[1] then
  error('PROXY_FENCED')
end
redis.call('PEXPIRE', KEYS[1], ARGV[2])
return tonumber(redis.call('HGET', KEYS[2], 'fence'))
`

// ReleaseScript deletes the lease only when it belongs to the owner AND the stored fence equals the token, so a late
// release from an older term never deletes a newer term's lease. Returns 1 when deleted, 0 otherwise.
// KEYS: 1 lease, 2 meta. ARGV: 1 owner, 2 token.
const ReleaseScript = luaPrelude + `if ARGV[1] == nil or ARGV[1] == '' or not isint(ARGV[2]) then
  error('PROXY_BAD_ARGS')
end
if redis.call('GET', KEYS[1]) == ARGV[1] and tonumber(redis.call('HGET', KEYS[2], 'fence')) == tonumber(ARGV[2]) then
  return redis.call('DEL', KEYS[1])
end
return 0
`

// LeaseClient runs the writer lease scripts on a dedicated go-redis client. It is separate from the writer and reader
// clients so its 2s deadlines and zero retries do not inherit the long connection timeouts.
type LeaseClient struct {
	client goredis.UniversalClient
}

// NewLeaseClient builds the lease client from the Redis config. Cluster mode is rejected, as for the reader.
func NewLeaseClient(cfg *config.RedisConfig) (*LeaseClient, error) {
	opts, err := leaseOptions(cfg)
	if err != nil {
		return nil, err
	}
	return &LeaseClient{client: goredis.NewUniversalClient(opts)}, nil
}

// leaseOptions maps the config like universalOptions, then overrides the timeouts and retries for lease calls.
func leaseOptions(cfg *config.RedisConfig) (*goredis.UniversalOptions, error) {
	if cfg == nil {
		return nil, fmt.Errorf("%w: nil config", ErrInvalidReadConfig)
	}
	opts, _, err := universalOptions(cfg)
	if err != nil {
		return nil, err
	}
	opts.DialTimeout = LeaseCallBound
	opts.ReadTimeout = LeaseCallBound
	opts.WriteTimeout = LeaseCallBound
	// go-redis treats MaxRetries 0 as the default of 3; -1 disables retries.
	opts.MaxRetries = -1
	opts.ContextTimeoutEnabled = true
	return opts, nil
}

// withBound returns a context that ends after LeaseCallBound.
func withBound(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, LeaseCallBound)
}

// AcquireResult is the validated acquire reply. Owner is the owner observed in the same EVAL, whether this call
// acquired the lease or found another holder. It is internal and must be hashed before it is exposed.
type AcquireResult struct {
	Token int64
	Owner string
}

// Acquire takes the lease for owner and returns the fencing token of this term.
func (c *LeaseClient) Acquire(ctx context.Context, keys Keys, owner, fingerprint string, ttl time.Duration, newTerm, forceFresh bool) (int64, error) {
	result, err := c.AcquireDetailed(ctx, keys, owner, fingerprint, ttl, newTerm, forceFresh)
	return result.Token, err
}

// AcquireDetailed also returns the owner observed by the acquire script. ErrLeaseHeld still reports contention.
func (c *LeaseClient) AcquireDetailed(ctx context.Context, keys Keys, owner, fingerprint string, ttl time.Duration, newTerm, forceFresh bool) (AcquireResult, error) {
	ctx, cancel := withBound(ctx)
	defer cancel()
	res, err := c.client.Eval(ctx, AcquireScript, []string{keys.Lease(), keys.Meta()},
		owner, fingerprint, ttl.Milliseconds(), boolArg(newTerm), boolArg(forceFresh)).Slice()
	if err != nil {
		return AcquireResult{}, acquireError(err)
	}
	return decodeAcquireReply(res, owner)
}

func decodeAcquireReply(res []interface{}, owner string) (AcquireResult, error) {
	if len(res) != 3 {
		return AcquireResult{}, fmt.Errorf("lease acquire: unexpected reply of %d values", len(res))
	}
	token, tokenOK := res[0].(int64)
	acquired, acquiredOK := res[1].(int64)
	observedOwner, ownerOK := res[2].(string)
	if !tokenOK || !acquiredOK || !ownerOK || observedOwner == "" || (acquired != 0 && acquired != 1) {
		return AcquireResult{}, fmt.Errorf("lease acquire: malformed reply")
	}
	switch acquired {
	case 0:
		if token != 0 {
			return AcquireResult{}, fmt.Errorf("lease acquire: malformed held reply")
		}
		return AcquireResult{Owner: observedOwner}, ErrLeaseHeld
	case 1:
		if token <= 0 || observedOwner != owner {
			return AcquireResult{}, fmt.Errorf("lease acquire: malformed acquired reply")
		}
		return AcquireResult{Token: token, Owner: observedOwner}, nil
	default:
		panic("unreachable")
	}
}

// acquireError maps an Acquire script error to the error the caller acts on
func acquireError(err error) error {
	switch {
	case ErrorHasMarker(err, EnvMismatchMarker):
		return ErrEnvironmentMismatch
	case ErrorHasMarker(err, SchemaUnsupportedMarker):
		return ErrSchemaUnsupported
	case classify(err) == errConfig:
		return fmt.Errorf("%w: %w", ErrLeaseReadOnly, err)
	}
	return fmt.Errorf("lease acquire: %w", err)
}

// ConfigGet returns the value of one CONFIG GET parameter, or an empty string when Redis does not know it. It is bound
// by LeaseCallBound. Managed Redis often blocks CONFIG; the error is then the caller's "unknown".
func (c *LeaseClient) ConfigGet(parameter string) (string, error) {
	ctx, cancel := withBound(context.Background())
	defer cancel()
	values, err := c.client.ConfigGet(ctx, parameter).Result()
	if err != nil {
		return "", fmt.Errorf("config get %s: %w", parameter, err)
	}
	return values[parameter], nil
}

// ZScores returns the scores of members in the sorted set key, given with its full prefixed name, in one pipeline.
// An absent member is left out of the result. It is bound by LeaseCallBound.
func (c *LeaseClient) ZScores(key string, members []string) (map[string]float64, error) {
	ctx, cancel := withBound(context.Background())
	defer cancel()
	pipe := c.client.Pipeline()
	cmds := make([]*goredis.FloatCmd, len(members))
	for i, m := range members {
		cmds[i] = pipe.ZScore(ctx, key, m)
	}
	// Exec reports the first failed command, which is goredis.Nil for an absent member; each command is checked below.
	_, _ = pipe.Exec(ctx)
	scores := make(map[string]float64, len(members))
	for i, cmd := range cmds {
		score, err := cmd.Result()
		if errors.Is(err, goredis.Nil) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("zscore %s: %w", key, err)
		}
		scores[members[i]] = score
	}
	return scores, nil
}

// Renew extends the lease for owner and returns the current fence. ErrLeaseLost means the lease is no longer owned by
// owner, and the caller must step down.
func (c *LeaseClient) Renew(ctx context.Context, keys Keys, owner string, ttl time.Duration) (int64, error) {
	ctx, cancel := withBound(ctx)
	defer cancel()
	fence, err := c.client.Eval(ctx, RenewScript, []string{keys.Lease(), keys.Meta()}, owner, ttl.Milliseconds()).Int64()
	if err != nil {
		if ErrorHasMarker(err, FencedMarker) {
			return 0, ErrLeaseLost
		}
		return 0, fmt.Errorf("lease renew: %w", err)
	}
	return fence, nil
}

// Release deletes the lease when it still belongs to owner at this token. A no-op is not an error. The caller logs and
// ignores a returned error; the fenced scripts still reject stale writers.
func (c *LeaseClient) Release(ctx context.Context, keys Keys, owner string, token int64) error {
	ctx, cancel := withBound(ctx)
	defer cancel()
	if err := c.client.Eval(ctx, ReleaseScript, []string{keys.Lease(), keys.Meta()}, owner, token).Err(); err != nil {
		return fmt.Errorf("lease release: %w", err)
	}
	return nil
}

// Close releases the connection pool. The caller owns the client.
func (c *LeaseClient) Close() error {
	return c.client.Close()
}

func boolArg(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// LeaseInfo is the safe writer-lease projection. OwnerHash and OwnerObservedAtUnixMs retain the last successful
// observation after step-down. Current-term numeric fields are serialized as null unless Holder is true.
type LeaseInfo struct {
	Holder                bool
	OwnerHash             *string
	OwnerObservedAtUnixMs *int64
	Fence                 int64
	Term                  int64
	LastRenewUnixMs       int64
}

// MarshalJSON keeps every lease key present while distinguishing unknown and non-held values from numeric zero.
func (l LeaseInfo) MarshalJSON() ([]byte, error) {
	var fence, term, renewed *int64
	if l.Holder && l.Fence > 0 && l.Term == l.Fence {
		fence, term = &l.Fence, &l.Term
		if l.LastRenewUnixMs > 0 {
			renewed = &l.LastRenewUnixMs
		}
	}
	return json.Marshal(struct {
		Holder                bool    `json:"holder"`
		OwnerHash             *string `json:"ownerHash"`
		OwnerObservedAtUnixMs *int64  `json:"ownerObservedAtUnixMs"`
		Fence                 *int64  `json:"fence"`
		Term                  *int64  `json:"term"`
		LastRenewUnixMs       *int64  `json:"lastRenewUnixMs"`
	}{l.Holder, l.OwnerHash, l.OwnerObservedAtUnixMs, fence, term, renewed})
}

// StateSnapshot is one coherent, safe view of the Redis role, writer counters and lease observation.
type StateSnapshot struct {
	Status    Status
	Role      string
	ErrorCode string
	Lease     LeaseInfo
}

// SnapshotReporter is the Redis admin reporter contract.
type SnapshotReporter interface {
	StatusReporter
	Snapshot() StateSnapshot
}
