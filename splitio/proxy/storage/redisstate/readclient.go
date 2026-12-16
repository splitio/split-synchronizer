package redisstate

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	goredis "github.com/redis/go-redis/v9"

	config "github.com/splitio/go-split-commons/v10/conf"
)

// ErrInvalidReadConfig is returned when the Redis configuration cannot be turned into a read client.
var ErrInvalidReadConfig = errors.New("invalid redis configuration for reading the redis state")

// RedisReadClient reads redis state with go-redis directly; go-toolkit's prefixed client lacks ZSCAN and HGETALL for
// this layout. Keys passed in already carry the prefix from Prefix(). Close releases the pool.
type RedisReadClient struct {
	client goredis.UniversalClient
	prefix string
}

// NewReadClient builds a read client from the Redis config (standalone, sentinel, TLS). Cluster mode is rejected: the
// proxy refuses it at boot, so the reader never needs a hash tag. It opens no connection until the first command.
func NewReadClient(cfg *config.RedisConfig) (*RedisReadClient, error) {
	if cfg == nil {
		return nil, fmt.Errorf("%w: nil config", ErrInvalidReadConfig)
	}
	opts, prefix, err := universalOptions(cfg)
	if err != nil {
		return nil, err
	}
	return &RedisReadClient{client: goredis.NewUniversalClient(opts), prefix: prefix}, nil
}

// Prefix returns the writer's key prefix. Build Keys with it.
func (c *RedisReadClient) Prefix() string {
	return c.prefix
}

// HGetAll returns every field and value of the hash at key.
func (c *RedisReadClient) HGetAll(ctx context.Context, key string) (map[string]string, error) {
	return c.client.HGetAll(ctx, key).Result()
}

// ZScan returns one page of the sorted set at key as flattened member, score pairs, and the next cursor (0 when
// complete).
func (c *RedisReadClient) ZScan(ctx context.Context, key string, cursor uint64, count int64) ([]string, uint64, error) {
	return c.client.ZScan(ctx, key, cursor, "", count).Result()
}

// ZCard returns the number of members of the sorted set at key (0 when it does not exist).
func (c *RedisReadClient) ZCard(ctx context.Context, key string) (int64, error) {
	return c.client.ZCard(ctx, key).Result()
}

// HGet returns one hash field. found is false when the key or the field does not exist.
func (c *RedisReadClient) HGet(ctx context.Context, key, field string) (string, bool, error) {
	v, err := c.client.HGet(ctx, key, field).Result()
	if errors.Is(err, goredis.Nil) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return v, true, nil
}

// ConfigGet returns one Redis configuration parameter. It is intentionally not part of ReadClient: boot treats it
// as an optional capability and keeps data-read clients unchanged.
func (c *RedisReadClient) ConfigGet(ctx context.Context, parameter string) (map[string]string, error) {
	return c.client.ConfigGet(ctx, parameter).Result()
}

// ReadSegmentGeneration runs read against one WATCH-pinned connection and verifies a read-only MULTI/EXEC before
// the caller may publish the result. Watching all three keys detects same-value ABA rewrites as well as cursor moves.
func (c *RedisReadClient) ReadSegmentGeneration(ctx context.Context, metaKey, activeKey, removedKey string, read func(ReadClient) error) error {
	err := c.client.Watch(ctx, func(tx *goredis.Tx) error {
		if err := read(&txReadClient{tx: tx}); err != nil {
			return err
		}
		_, err := tx.TxPipelined(ctx, func(pipe goredis.Pipeliner) error {
			pipe.Exists(ctx, metaKey)
			pipe.Exists(ctx, activeKey)
			pipe.Exists(ctx, removedKey)
			return nil
		})
		if errors.Is(err, goredis.TxFailedErr) {
			return tornf("segment changed while it was read")
		}
		return err
	}, metaKey, activeKey, removedKey)
	if err == nil || errors.Is(err, errCorrupt) || errors.Is(err, ErrUnreachable) {
		return err
	}
	if isTransient(err) {
		return fmt.Errorf("%w: verifying segment generation: %w", ErrUnreachable, err)
	}
	return fmt.Errorf("%w: %v", errTransactionUnsupported, err)
}

type txReadClient struct{ tx *goredis.Tx }

func (c *txReadClient) HGetAll(ctx context.Context, key string) (map[string]string, error) {
	return c.tx.HGetAll(ctx, key).Result()
}

func (c *txReadClient) ZScan(ctx context.Context, key string, cursor uint64, count int64) ([]string, uint64, error) {
	return c.tx.ZScan(ctx, key, cursor, "", count).Result()
}

func (c *txReadClient) ZCard(ctx context.Context, key string) (int64, error) {
	return c.tx.ZCard(ctx, key).Result()
}

func (c *txReadClient) HGet(ctx context.Context, key, field string) (string, bool, error) {
	v, err := c.tx.HGet(ctx, key, field).Result()
	if errors.Is(err, goredis.Nil) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return v, true, nil
}

// Close releases the connection pool. Close the client once; the caller owns it. A second call does not panic and
// returns goredis.ErrClosed ("redis: client is closed").
func (c *RedisReadClient) Close() error {
	return c.client.Close()
}

// universalOptions maps the config to go-redis options and returns the writer's prefix. It mirrors go-split-commons
// NewRedisClient, which does not export this mapping.
func universalOptions(cfg *config.RedisConfig) (*goredis.UniversalOptions, string, error) {
	if len(cfg.ClusterNodes) > 0 {
		return nil, "", fmt.Errorf("%w: redis cluster is not supported", ErrInvalidReadConfig)
	}

	// The socket read timeout must not be shorter than readCallTimeout: a single HGETALL of a very large flag hash
	// can take longer than the writer's ReadTimeout (default 10s) and would fail with i/o timeout at boot.
	readTimeout := time.Duration(cfg.ReadTimeout) * time.Second
	if readTimeout < readCallTimeout {
		readTimeout = readCallTimeout
	}

	opts := &goredis.UniversalOptions{
		Password:     cfg.Password,
		Username:     cfg.Username,
		DB:           cfg.Database,
		TLSConfig:    cfg.TLSConfig,
		MaxRetries:   cfg.MaxRetries,
		PoolSize:     cfg.PoolSize,
		DialTimeout:  time.Duration(cfg.DialTimeout) * time.Second,
		ReadTimeout:  readTimeout,
		WriteTimeout: time.Duration(cfg.WriteTimeout) * time.Second,
		// Lets the per-call context deadline cut a stuck socket read; without it the 30 s socket timeout governs.
		ContextTimeoutEnabled: true,
	}
	prefix := cfg.Prefix

	switch {
	case len(cfg.SentinelAddresses) > 0:
		if cfg.SentinelMaster == "" {
			return nil, "", fmt.Errorf("%w: sentinel master name is required", ErrInvalidReadConfig)
		}
		opts.MasterName = cfg.SentinelMaster
		opts.Addrs = cfg.SentinelAddresses
	default:
		opts.Addrs = []string{net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))}
	}
	return opts, prefix, nil
}
