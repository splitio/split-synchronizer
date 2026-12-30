package redisstate

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	config "github.com/splitio/go-split-commons/v10/conf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewReadClientStandalone(t *testing.T) {
	cfg := &config.RedisConfig{
		Host:         "redis.internal",
		Port:         6380,
		Database:     3,
		Username:     "reader",
		Password:     "test-password",
		Prefix:       "pfx",
		MaxRetries:   2,
		PoolSize:     7,
		DialTimeout:  4,
		ReadTimeout:  5,
		WriteTimeout: 6,
	}
	rc, err := NewReadClient(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rc.Close() })

	assert.Equal(t, "pfx", rc.Prefix())
	c, ok := rc.client.(*goredis.Client)
	require.True(t, ok, "standalone config must build a plain go-redis client")
	opts := c.Options()
	assert.Equal(t, "redis.internal:6380", opts.Addr)
	assert.Equal(t, 3, opts.DB)
	assert.Equal(t, "reader", opts.Username)
	assert.Equal(t, "test-password", opts.Password)
	assert.Equal(t, 2, opts.MaxRetries)
	assert.Equal(t, 7, opts.PoolSize)
	assert.Equal(t, 4*time.Second, opts.DialTimeout)
	assert.Equal(t, readCallTimeout, opts.ReadTimeout, "cfg.ReadTimeout=5 is below readCallTimeout, so the floor applies")
	assert.Equal(t, 6*time.Second, opts.WriteTimeout)
}

func TestNewReadClientSentinel(t *testing.T) {
	cfg := &config.RedisConfig{
		SentinelAddresses: []string{"s1:26379", "s2:26379"},
		SentinelMaster:    "mymaster",
		Prefix:            "pfx",
		Database:          1,
		Password:          "test-password",
	}
	opts, prefix, err := universalOptions(cfg)
	require.NoError(t, err)
	assert.Equal(t, "mymaster", opts.MasterName)
	assert.Equal(t, []string{"s1:26379", "s2:26379"}, opts.Addrs)
	assert.Equal(t, 1, opts.DB)
	assert.Equal(t, "pfx", prefix)

	rc, err := NewReadClient(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rc.Close() })
	assert.Equal(t, "pfx", rc.Prefix())

	_, _, err = universalOptions(&config.RedisConfig{SentinelAddresses: []string{"s1:26379"}, Prefix: "pfx"})
	assert.ErrorIs(t, err, ErrInvalidReadConfig, "sentinel without a master name must be rejected")

	_, err = NewReadClient(&config.RedisConfig{
		SentinelAddresses: []string{"s1:26379"},
		SentinelMaster:    "mymaster",
		ClusterNodes:      []string{"c1:7000"},
	})
	assert.ErrorIs(t, err, ErrInvalidReadConfig, "sentinel and cluster are mutually exclusive")
}

func TestNewReadClientRejectsCluster(t *testing.T) {
	_, err := NewReadClient(&config.RedisConfig{ClusterNodes: []string{"c1:7000", "c2:7000"}, Prefix: "pfx"})
	assert.ErrorIs(t, err, ErrInvalidReadConfig)
	_, _, err = universalOptions(&config.RedisConfig{ClusterNodes: []string{"c1:7000"}, ClusterKeyHashTag: "{app}"})
	assert.ErrorIs(t, err, ErrInvalidReadConfig)
}

func TestNewReadClientTLS(t *testing.T) {
	tlsCfg := &tls.Config{ServerName: "redis.internal", MinVersion: tls.VersionTLS12}

	standalone := &config.RedisConfig{Host: "redis.internal", Port: 6380, TLSConfig: tlsCfg}
	opts, _, err := universalOptions(standalone)
	require.NoError(t, err)
	assert.Same(t, tlsCfg, opts.TLSConfig)

	rc, err := NewReadClient(standalone)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rc.Close() })
	c, ok := rc.client.(*goredis.Client)
	require.True(t, ok)
	require.NotNil(t, c.Options().TLSConfig)
	assert.Equal(t, "redis.internal", c.Options().TLSConfig.ServerName)
	assert.Equal(t, uint16(tls.VersionTLS12), c.Options().TLSConfig.MinVersion, "MinVersion is passed through unchanged")
	assert.False(t, c.Options().TLSConfig.InsecureSkipVerify, "certificate verification stays on")

	sentinelOpts, _, err := universalOptions(&config.RedisConfig{
		SentinelAddresses: []string{"s1:26379"},
		SentinelMaster:    "mymaster",
		TLSConfig:         tlsCfg,
	})
	require.NoError(t, err)
	assert.Same(t, tlsCfg, sentinelOpts.TLSConfig)

	plain, _, err := universalOptions(&config.RedisConfig{Host: "redis.internal", Port: 6379})
	require.NoError(t, err)
	assert.Nil(t, plain.TLSConfig, "no TLS config must leave TLS off")
}

// go-split-commons NewRedisClient builds its options inline and hides the client, so this table mirrors its
// option mapping at the pinned libCommonsVersion. The version pin below forces a re-check on upgrade.
const libCommonsVersion = "v10.2.1"

func TestReadClientOptionMappingMatchesLibrary(t *testing.T) {
	// go.mod is read instead of debug.ReadBuildInfo: test binaries built by Go 1.26 carry no dependency list.
	mod, err := os.ReadFile("../../../../go.mod")
	require.NoError(t, err)
	var got string
	for _, line := range strings.Split(string(mod), "\n") {
		if fields := strings.Fields(line); len(fields) >= 2 && fields[0] == "github.com/splitio/go-split-commons/v10" {
			got = fields[1]
		}
	}
	require.Equal(t, libCommonsVersion, got, "go-split-commons changed: re-read storage/redis/redis.go NewRedisClient, update this table and libCommonsVersion")

	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	common := config.RedisConfig{
		Username: "u", Password: "p", Database: 2, MaxRetries: 3, PoolSize: 9,
		DialTimeout: 1, ReadTimeout: 2, WriteTimeout: 3, TLSConfig: tlsCfg, Prefix: "pfx",
	}
	with := func(f func(*config.RedisConfig)) *config.RedisConfig {
		c := common
		f(&c)
		return &c
	}

	cases := []struct {
		name       string
		cfg        *config.RedisConfig
		wantAddrs  []string
		wantMaster string
		wantPrefix string
	}{
		{"standalone", with(func(c *config.RedisConfig) { c.Host, c.Port = "h", 6380 }), []string{"h:6380"}, "", "pfx"},
		{"sentinel", with(func(c *config.RedisConfig) { c.SentinelAddresses, c.SentinelMaster = []string{"s1:1", "s2:1"}, "m" }), []string{"s1:1", "s2:1"}, "m", "pfx"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts, prefix, err := universalOptions(tc.cfg)
			require.NoError(t, err)
			assert.Equal(t, tc.wantAddrs, opts.Addrs)
			assert.Equal(t, tc.wantMaster, opts.MasterName)
			assert.Equal(t, tc.wantPrefix, prefix)
			assert.Equal(t, "u", opts.Username)
			assert.Equal(t, "p", opts.Password)
			assert.Equal(t, 2, opts.DB)
			assert.Equal(t, 3, opts.MaxRetries)
			assert.Equal(t, 9, opts.PoolSize)
			assert.Equal(t, time.Second, opts.DialTimeout)
			assert.Equal(t, readCallTimeout, opts.ReadTimeout, "cfg.ReadTimeout=2 is below readCallTimeout, so the floor applies")
			assert.Equal(t, 3*time.Second, opts.WriteTimeout)
			assert.Same(t, tlsCfg, opts.TLSConfig)
		})
	}

	t.Run("invalid configurations the library rejects", func(t *testing.T) {
		for name, cfg := range map[string]*config.RedisConfig{
			"sentinel and cluster": {SentinelAddresses: []string{"s:1"}, SentinelMaster: "m", ClusterNodes: []string{"c:1"}},
			"sentinel no master":   {SentinelAddresses: []string{"s:1"}},
			"bad hash tag":         {ClusterNodes: []string{"c:1"}, ClusterKeyHashTag: "app"},
		} {
			_, _, err := universalOptions(cfg)
			assert.ErrorIs(t, err, ErrInvalidReadConfig, name)
		}
	})
}

func TestUniversalOptionsReadTimeoutFloorsAtReadCallTimeout(t *testing.T) {
	cases := []struct {
		name    string
		seconds int
		want    time.Duration
	}{
		{"small writer read timeout is raised to the read call bound", 1, readCallTimeout},
		{"large writer read timeout is kept", 120, 120 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts, _, err := universalOptions(&config.RedisConfig{ReadTimeout: tc.seconds})
			require.NoError(t, err)
			assert.Equal(t, tc.want, opts.ReadTimeout)
		})
	}
}

// Writer keys come from NewKeys(client.Prefix(), ...); go-toolkit adds Prefix()+"." to each unprefixed key
// (the writer's errHead path). The reader must produce the same full key name for every topology.
func TestReadClientPrefixMatchesWriterKeys(t *testing.T) {
	cases := []struct {
		name       string
		cfg        *config.RedisConfig
		wantPrefix string
	}{
		{"standalone", &config.RedisConfig{Host: "h", Port: 6379, Prefix: "pfx"}, "pfx"},
		{"sentinel", &config.RedisConfig{SentinelAddresses: []string{"s1:26379"}, SentinelMaster: "m", Prefix: "pfx"}, "pfx"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if strings.HasPrefix(tc.wantPrefix, "{") {
				t.Skip("NewKeys rejects braces in the key prefix, so the default cluster hash tag cannot be built yet")
			}
			rc, err := NewReadClient(tc.cfg)
			require.NoError(t, err)
			t.Cleanup(func() { _ = rc.Close() })
			require.Equal(t, tc.wantPrefix, rc.Prefix())

			keys, err := NewKeys(rc.Prefix(), "test-apikey", "")
			require.NoError(t, err)
			writerFullMeta := rc.Prefix() + "." + keys.MetaUnprefixed()
			assert.Equal(t, writerFullMeta, keys.Meta(), "reader prefix plus writer unprefixed key must equal the writer key")
			if strings.HasPrefix(tc.wantPrefix, "{") {
				assert.True(t, strings.HasPrefix(keys.Meta(), tc.wantPrefix+"."), "cluster keys must carry the hash tag")
			}
		})
	}
}

func TestReadClientCloseTwice(t *testing.T) {
	rc, err := NewReadClient(&config.RedisConfig{Host: "redis.internal", Port: 6379, Prefix: "pfx"})
	require.NoError(t, err)

	require.NoError(t, rc.Close(), "first Close must succeed")

	var second error
	require.NotPanics(t, func() { second = rc.Close() }, "second Close must not panic")
	assert.ErrorIs(t, second, goredis.ErrClosed, "second Close returns go-redis ErrClosed")
}

// A server that accepts and never answers must not hold a call past its context deadline: the socket read timeout is
// 30 s or more, so only ContextTimeoutEnabled lets the per-call deadline cut the read.
func TestReadClientCallReturnsAtContextDeadline(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = conn.Close() })
		}
	}()
	addr := ln.Addr().(*net.TCPAddr)
	rc, err := NewReadClient(&config.RedisConfig{Host: "127.0.0.1", Port: addr.Port, Prefix: "p", PoolSize: 2, DialTimeout: 2, ReadTimeout: 1})
	require.NoError(t, err)
	t.Cleanup(func() { _ = rc.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = rc.HGetAll(ctx, "k")
	require.Error(t, err)
	assert.Less(t, time.Since(start), 5*time.Second, "the call must end near the 300 ms deadline, not at the 30 s socket timeout")
}

func TestRedisReadClientConfigGetCommandAndContext(t *testing.T) {
	for _, protocol := range []int{2, 3} {
		t.Run(fmt.Sprintf("RESP%d", protocol), func(t *testing.T) {
			t.Run("noeviction and exact command", func(t *testing.T) {
				srv := newConfigRESPserver(t, configValueReply(protocol, "noeviction"), false)
				rc := newConfigRESPclient(t, srv.ln.Addr().String(), protocol)
				got, err := rc.ConfigGet(context.Background(), "maxmemory-policy")
				require.NoError(t, err)
				assert.Equal(t, "noeviction", got)
				assert.Equal(t, []string{"config", "get", "maxmemory-policy"}, srv.configCommand(t))
			})

			t.Run("absent parameter", func(t *testing.T) {
				srv := newConfigRESPserver(t, configValueReply(protocol, ""), false)
				rc := newConfigRESPclient(t, srv.ln.Addr().String(), protocol)
				got, err := rc.ConfigGet(context.Background(), "maxmemory-policy")
				require.NoError(t, err)
				assert.Empty(t, got)
				assert.Equal(t, []string{"config", "get", "maxmemory-policy"}, srv.configCommand(t))
			})

			t.Run("redis error", func(t *testing.T) {
				srv := newConfigRESPserver(t, "-ERR config denied\r\n", false)
				rc := newConfigRESPclient(t, srv.ln.Addr().String(), protocol)
				got, err := rc.ConfigGet(context.Background(), "maxmemory-policy")
				require.Error(t, err)
				assert.Empty(t, got)
				assert.Contains(t, err.Error(), "config denied")
				assert.Equal(t, []string{"config", "get", "maxmemory-policy"}, srv.configCommand(t))
			})

			t.Run("already cancelled context", func(t *testing.T) {
				srv := newConfigRESPserver(t, configValueReply(protocol, "noeviction"), false)
				rc := newConfigRESPclient(t, srv.ln.Addr().String(), protocol)
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				got, err := rc.ConfigGet(ctx, "maxmemory-policy")
				assert.Empty(t, got)
				require.Error(t, err)
				assert.Contains(t, err.Error(), "config get maxmemory-policy")
				assert.ErrorIs(t, err, context.Canceled)
			})

			t.Run("deadline interrupts stalled reply", func(t *testing.T) {
				srv := newConfigRESPserver(t, "", true)
				rc := newConfigRESPclient(t, srv.ln.Addr().String(), protocol)
				ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
				defer cancel()
				start := time.Now()
				got, err := rc.ConfigGet(ctx, "maxmemory-policy")
				assert.Empty(t, got)
				assert.ErrorIs(t, err, context.DeadlineExceeded)
				assert.Less(t, time.Since(start), 2*time.Second)
				assert.Equal(t, []string{"config", "get", "maxmemory-policy"}, srv.configCommand(t))
			})
		})
	}
}

func configValueReply(protocol int, value string) string {
	if value == "" {
		if protocol == 3 {
			return "%0\r\n"
		}
		return "*0\r\n"
	}
	kind := "*2"
	if protocol == 3 {
		kind = "%1"
	}
	return fmt.Sprintf("%s\r\n$16\r\nmaxmemory-policy\r\n$%d\r\n%s\r\n", kind, len(value), value)
}

const configHelloRESP3 = "%7\r\n" +
	"$6\r\nserver\r\n$5\r\nredis\r\n" +
	"$7\r\nversion\r\n$5\r\n9.0.0\r\n" +
	"$5\r\nproto\r\n:3\r\n" +
	"$2\r\nid\r\n:1\r\n" +
	"$4\r\nmode\r\n$10\r\nstandalone\r\n" +
	"$4\r\nrole\r\n$6\r\nmaster\r\n" +
	"$7\r\nmodules\r\n*0\r\n"

type configRESPserver struct {
	ln           net.Listener
	commands     chan []string
	done         chan struct{}
	stall        bool
	connCloseErr error
}

func newConfigRESPserver(t *testing.T, reply string, stall bool) *configRESPserver {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &configRESPserver{ln: ln, commands: make(chan []string, 8), done: make(chan struct{}), stall: stall}
	go s.serve(reply)
	t.Cleanup(func() {
		if err := ln.Close(); err != nil {
			t.Errorf("close CONFIG RESP listener: %v", err)
		}
		select {
		case <-s.done:
			if s.connCloseErr != nil {
				t.Errorf("close accepted CONFIG RESP connection: %v", s.connCloseErr)
			}
		case <-time.After(2 * time.Second):
			t.Error("CONFIG RESP server did not stop")
		}
	})
	return s
}

func (s *configRESPserver) serve(reply string) {
	defer close(s.done)
	conn, err := s.ln.Accept()
	if err != nil {
		return
	}
	defer func() { s.connCloseErr = conn.Close() }()
	reader := bufio.NewReader(conn)
	for {
		cmd, err := readRESPcommand(reader)
		if err != nil {
			return
		}
		s.commands <- cmd
		var out string
		switch strings.ToLower(cmd[0]) {
		case "hello":
			out = configHelloRESP3
		case "config":
			if s.stall {
				continue
			}
			out = reply
		default:
			out = "+OK\r\n"
		}
		if _, err := conn.Write([]byte(out)); err != nil {
			return
		}
	}
}

func (s *configRESPserver) configCommand(t *testing.T) []string {
	t.Helper()
	for {
		select {
		case cmd := <-s.commands:
			if strings.EqualFold(cmd[0], "config") {
				return cmd
			}
		case <-time.After(2 * time.Second):
			t.Fatal("CONFIG command was not received")
			return nil
		}
	}
}

func readRESPcommand(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	if len(line) < 3 || line[0] != '*' {
		return nil, fmt.Errorf("expected RESP array, got %q", line)
	}
	n, err := strconv.Atoi(strings.TrimSpace(line[1:]))
	if err != nil {
		return nil, err
	}
	parts := make([]string, n)
	for i := range parts {
		line, err = r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		if len(line) < 3 || line[0] != '$' {
			return nil, fmt.Errorf("expected RESP bulk string, got %q", line)
		}
		size, err := strconv.Atoi(strings.TrimSpace(line[1:]))
		if err != nil {
			return nil, err
		}
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		parts[i] = string(buf[:size])
	}
	return parts, nil
}

func newConfigRESPclient(t *testing.T, addr string, protocol int) *RedisReadClient {
	t.Helper()
	rc := &RedisReadClient{client: goredis.NewClient(&goredis.Options{
		Addr:                  addr,
		Protocol:              protocol,
		DisableIdentity:       true,
		MaxRetries:            0,
		DialTimeout:           time.Second,
		ReadTimeout:           time.Second,
		WriteTimeout:          time.Second,
		ContextTimeoutEnabled: true,
	})}
	t.Cleanup(func() {
		if err := rc.Close(); err != nil {
			t.Errorf("close CONFIG RESP client: %v", err)
		}
	})
	return rc
}
