package common

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/splitio/split-synchronizer/v5/splitio/common/conf"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseRedisStateOptions(t *testing.T) {
	t.Run("standalone", func(t *testing.T) {
		cfg := &conf.Redis{Host: "redis.local", Port: 1234, Db: 2, Network: "tcp", PoolSize: 5}
		opts, err := ParseRedisStateOptions(cfg)
		assert.NoError(t, err)
		assert.Equal(t, "redis.local", opts.Host)
		assert.Equal(t, 1234, opts.Port)
		assert.Equal(t, 2, opts.Database)
		assert.Empty(t, opts.SentinelAddresses)
		assert.Empty(t, opts.ClusterNodes)
		assert.Nil(t, opts.TLSConfig)
	})

	t.Run("sentinel wins over cluster and standalone", func(t *testing.T) {
		cfg := &conf.Redis{
			Host:                "redis.local",
			SentinelReplication: true,
			SentinelAddresses:   "s1:26379,s2:26379",
			SentinelMaster:      "mymaster",
			ClusterMode:         true,
			ClusterNodes:        "c1:6379",
		}
		opts, err := ParseRedisStateOptions(cfg)
		assert.NoError(t, err)
		assert.Equal(t, []string{"s1:26379", "s2:26379"}, opts.SentinelAddresses)
		assert.Equal(t, "mymaster", opts.SentinelMaster)
		assert.Empty(t, opts.ClusterNodes)
		assert.Empty(t, opts.Host)
	})

	t.Run("cluster wins over standalone", func(t *testing.T) {
		cfg := &conf.Redis{
			Host:              "redis.local",
			ClusterMode:       true,
			ClusterNodes:      "c1:6379,c2:6379",
			ClusterKeyHashTag: "{SPLITIO}",
		}
		opts, err := ParseRedisStateOptions(cfg)
		assert.NoError(t, err)
		assert.Equal(t, []string{"c1:6379", "c2:6379"}, opts.ClusterNodes)
		assert.Equal(t, "{SPLITIO}", opts.ClusterKeyHashTag)
		assert.Empty(t, opts.Host)
	})

	t.Run("tls disabled yields no tls config", func(t *testing.T) {
		opts, err := ParseRedisStateOptions(&conf.Redis{Host: "h", Port: 6379})
		assert.NoError(t, err)
		assert.Nil(t, opts.TLSConfig)
	})

	t.Run("tls with missing CA file fails", func(t *testing.T) {
		cfg := &conf.Redis{Host: "h", TLS: true, TLSCACertificates: []string{"/does/not/exist/ca.pem"}}
		_, err := ParseRedisStateOptions(cfg)
		assert.Error(t, err)
	})

	t.Run("tls client key without certificate fails", func(t *testing.T) {
		cfg := &conf.Redis{Host: "h", TLS: true, TLSClientKey: "key.pem"}
		_, err := ParseRedisStateOptions(cfg)
		assert.Error(t, err)
	})
}

func TestParseTLSConfigMinVersion12(t *testing.T) {
	cfg, err := parseTLSConfig(&conf.Redis{TLS: true, Host: "redis.local"}, true)
	assert.NoError(t, err)
	if assert.NotNil(t, cfg) {
		assert.Equal(t, uint16(tls.VersionTLS12), cfg.MinVersion)
	}
}

func TestParseRedisStateOptionsTrimsAddressLists(t *testing.T) {
	sentinel, err := ParseRedisStateOptions(&conf.Redis{SentinelReplication: true, SentinelAddresses: "a:1, b:2", SentinelMaster: "m"})
	assert.NoError(t, err)
	assert.Equal(t, []string{"a:1", "b:2"}, sentinel.SentinelAddresses)

	cluster, err := ParseRedisStateOptions(&conf.Redis{ClusterMode: true, ClusterNodes: " a:1 ,,b:2, "})
	assert.NoError(t, err)
	assert.Equal(t, []string{"a:1", "b:2"}, cluster.ClusterNodes)
}

func TestParseRedisStateOptionsEmptyAddressListsAreErrors(t *testing.T) {
	_, err := ParseRedisStateOptions(&conf.Redis{SentinelReplication: true, SentinelAddresses: " , ", SentinelMaster: "m"})
	assert.EqualError(t, err, "sentinel addresses must not be empty")

	_, err = ParseRedisStateOptions(&conf.Redis{ClusterMode: true, ClusterNodes: ""})
	assert.EqualError(t, err, "cluster nodes must not be empty")
}

func TestParseRedisStateOptionsSentinelMasterValidation(t *testing.T) {
	t.Run("blank master is rejected", func(t *testing.T) {
		_, err := ParseRedisStateOptions(&conf.Redis{SentinelReplication: true, SentinelAddresses: "s1:26379", SentinelMaster: "  "})
		assert.EqualError(t, err, "sentinel master must not be empty")
	})

	t.Run("master is stored trimmed", func(t *testing.T) {
		opts, err := ParseRedisStateOptions(&conf.Redis{SentinelReplication: true, SentinelAddresses: "s1:26379", SentinelMaster: " mymaster "})
		assert.NoError(t, err)
		assert.Equal(t, "mymaster", opts.SentinelMaster)
	})
}

func TestParseRedisStateOptionsPortValidation(t *testing.T) {
	for _, port := range []int{0, -1, 65536} {
		t.Run(fmt.Sprintf("rejects port %d", port), func(t *testing.T) {
			_, err := ParseRedisStateOptions(&conf.Redis{Host: "h", Port: port})
			assert.EqualError(t, err, fmt.Sprintf("redis port must be 1..65535, got %d", port))
		})
	}

	for _, port := range []int{1, 6379, 65535} {
		t.Run(fmt.Sprintf("accepts port %d", port), func(t *testing.T) {
			opts, err := ParseRedisStateOptions(&conf.Redis{Host: "h", Port: port})
			assert.NoError(t, err)
			assert.Equal(t, port, opts.Port)
		})
	}
}

func TestParseRedisStateOptionsTLSServerNameDefault(t *testing.T) {
	cases := []struct {
		name     string
		cfg      conf.Redis
		expected string
	}{
		{
			name:     "sentinel first address with port",
			cfg:      conf.Redis{TLS: true, SentinelReplication: true, SentinelAddresses: "s1.example:26379, s2.example:26379", SentinelMaster: "m"},
			expected: "s1.example",
		},
		{
			name:     "sentinel first address without port",
			cfg:      conf.Redis{TLS: true, SentinelReplication: true, SentinelAddresses: "s1.example", SentinelMaster: "m"},
			expected: "s1.example",
		},
		{
			name:     "cluster first node with port",
			cfg:      conf.Redis{TLS: true, ClusterMode: true, ClusterNodes: "c1.example:6379,c2.example:6379"},
			expected: "c1.example",
		},
		{
			name:     "explicit server name wins",
			cfg:      conf.Redis{TLS: true, TLSServerName: "custom.example", ClusterMode: true, ClusterNodes: "c1.example:6379"},
			expected: "custom.example",
		},
		{
			name:     "sentinel host wins over default localhost host",
			cfg:      conf.Redis{TLS: true, Host: "localhost", SentinelReplication: true, SentinelAddresses: "s1.example:26379", SentinelMaster: "m"},
			expected: "s1.example",
		},
		{
			name:     "cluster node wins over default localhost host",
			cfg:      conf.Redis{TLS: true, Host: "localhost", ClusterMode: true, ClusterNodes: "c1.example:6379"},
			expected: "c1.example",
		},
		{
			name:     "explicit server name wins over sentinel addresses",
			cfg:      conf.Redis{TLS: true, TLSServerName: "custom.example", Host: "localhost", SentinelReplication: true, SentinelAddresses: "s1.example:26379", SentinelMaster: "m"},
			expected: "custom.example",
		},
		{
			name:     "host is used when neither sentinel nor cluster is set",
			cfg:      conf.Redis{TLS: true, Host: "h.example", SentinelAddresses: "s1.example:26379", ClusterNodes: "c1.example:6379"},
			expected: "h.example",
		},
		{
			name:     "host is used when sentinel list is empty",
			cfg:      conf.Redis{TLS: true, Host: "h.example", SentinelReplication: true, SentinelAddresses: " , "},
			expected: "h.example",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			tlsCfg, err := parseTLSConfig(&cfg, true)
			assert.NoError(t, err)
			if assert.NotNil(t, tlsCfg) {
				assert.Equal(t, tc.expected, tlsCfg.ServerName)
			}
		})
	}
}

func TestParseTLSConfigNonStrictServerName(t *testing.T) {
	cfg := conf.Redis{TLS: true, Host: "localhost", SentinelReplication: true, SentinelAddresses: "s1.example:26379", SentinelMaster: "m"}
	tlsCfg, err := parseTLSConfig(&cfg, false)
	assert.NoError(t, err)
	if assert.NotNil(t, tlsCfg) {
		assert.Equal(t, "localhost", tlsCfg.ServerName)
	}
}

func TestParseTLSConfigDisabledReturnsNil(t *testing.T) {
	for _, strict := range []bool{true, false} {
		cfg := conf.Redis{Host: "localhost", SentinelReplication: true, SentinelAddresses: "s1.example:26379"}
		tlsCfg, err := parseTLSConfig(&cfg, strict)
		assert.NoError(t, err)
		assert.Nil(t, tlsCfg)
	}
}

func TestParseRedisOptionsKeepsSynchronizerBehavior(t *testing.T) {
	t.Run("tls has no minimum version", func(t *testing.T) {
		opts, err := ParseRedisOptions(&conf.Redis{TLS: true, Host: "redis.local", Port: 6379})
		assert.NoError(t, err)
		if assert.NotNil(t, opts.TLSConfig) {
			assert.Equal(t, uint16(0), opts.TLSConfig.MinVersion)
			assert.Equal(t, "redis.local", opts.TLSConfig.ServerName)
		}
	})

	t.Run("tls server name is not derived from address lists", func(t *testing.T) {
		opts, err := ParseRedisOptions(&conf.Redis{TLS: true, ClusterMode: true, ClusterNodes: "c1.example:6379"})
		assert.NoError(t, err)
		if assert.NotNil(t, opts.TLSConfig) {
			assert.Equal(t, "", opts.TLSConfig.ServerName)
		}
	})

	t.Run("no start-time validation", func(t *testing.T) {
		opts, err := ParseRedisOptions(&conf.Redis{Host: "h", Port: 0})
		assert.NoError(t, err)
		assert.Equal(t, 0, opts.Port)

		opts, err = ParseRedisOptions(&conf.Redis{SentinelReplication: true})
		assert.NoError(t, err)
		assert.Equal(t, []string{""}, opts.SentinelAddresses)
		assert.Equal(t, "", opts.SentinelMaster)

		opts, err = ParseRedisOptions(&conf.Redis{ClusterMode: true, ClusterNodes: "a:1, b:2"})
		assert.NoError(t, err)
		assert.Equal(t, []string{"a:1", " b:2"}, opts.ClusterNodes)
	})
}

func TestParseRedisStateOptionsTLSMinVersion12(t *testing.T) {
	opts, err := ParseRedisStateOptions(&conf.Redis{TLS: true, Host: "redis.local", Port: 6379})
	assert.NoError(t, err)
	if assert.NotNil(t, opts.TLSConfig) {
		assert.Equal(t, uint16(tls.VersionTLS12), opts.TLSConfig.MinVersion)
	}
}

func TestHostOf(t *testing.T) {
	cases := map[string]string{
		"[::1]":         "::1",
		"[::1]:26379":   "::1",
		"host:26379":    "host",
		"host":          "host",
		"10.0.0.1:6379": "10.0.0.1",
		"":              "",
	}
	for in, want := range cases {
		assert.Equal(t, want, hostOf(in), in)
	}
}

// testCert is a certificate with its key, used to build chains for the TLS tests
type testCert struct {
	cert *x509.Certificate
	der  []byte
	key  *ecdsa.PrivateKey
}

// newTestCert issues a certificate signed by parent (self-signed when parent is nil)
func newTestCert(t *testing.T, cn string, isCA bool, dns []string, notAfter time.Time, parent *testCert) *testCert {
	t.Helper()
	return newTestCertEKU(t, cn, isCA, dns, notAfter, parent, x509.ExtKeyUsageServerAuth)
}

// newTestCertEKU is newTestCert with an explicit extended key usage
func newTestCertEKU(t *testing.T, cn string, isCA bool, dns []string, notAfter time.Time, parent *testCert, eku x509.ExtKeyUsage) *testCert {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-2 * time.Hour),
		NotAfter:              notAfter,
		DNSNames:              dns,
		IsCA:                  isCA,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{eku},
	}
	if isCA {
		tmpl.KeyUsage = x509.KeyUsageCertSign | x509.KeyUsageCRLSign
	}
	signer, signerKey := tmpl, key
	if parent != nil {
		signer, signerKey = parent.cert, parent.key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, signer, &key.PublicKey, signerKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &testCert{cert: cert, der: der, key: key}
}

// writeRootPEM stores the certificate as a PEM file for TLSCACertificates
func writeRootPEM(t *testing.T, c *testCert) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "root.pem")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.der}), 0o600))
	return path
}

// handshake runs a TLS handshake between a server presenting chain (leaf first) and a client using cfg. It returns the
// client side error.
func handshake(t *testing.T, chain []*testCert, cfg *tls.Config) error {
	t.Helper()
	server := tls.Certificate{PrivateKey: chain[0].key}
	for _, c := range chain {
		server.Certificate = append(server.Certificate, c.der)
	}
	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{server}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() }) // teardown only
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.(*tls.Conn).Handshake() // the client side reports the outcome
	}()
	conn, err := net.DialTimeout("tcp", l.Addr().String(), 5*time.Second)
	require.NoError(t, err)
	defer conn.Close()
	client := tls.Client(conn, cfg)
	return client.Handshake()
}

func TestSkipNameValidationVerifiesTheChain(t *testing.T) {
	valid := time.Now().Add(time.Hour)
	root := newTestCert(t, "root", true, nil, valid, nil)
	otherRoot := newTestCert(t, "other root", true, nil, valid, nil)
	inter := newTestCert(t, "inter", true, nil, valid, root)
	wrongSAN := newTestCert(t, "leaf", false, []string{"other.example"}, valid, root)
	foreign := newTestCert(t, "leaf", false, []string{"redis.example"}, valid, otherRoot)
	viaInter := newTestCert(t, "leaf", false, []string{"other.example"}, valid, inter)
	expired := newTestCert(t, "leaf", false, []string{"redis.example"}, time.Now().Add(-time.Hour), root)

	cases := []struct {
		name     string
		skipName bool
		chain    []*testCert
		wantErr  bool
	}{
		{"wrong SAN with skip-name connects", true, []*testCert{wrongSAN}, false},
		{"wrong SAN without skip-name fails", false, []*testCert{wrongSAN}, true},
		{"leaf from another CA fails", true, []*testCert{foreign}, true},
		{"leaf plus intermediate under the root connects", true, []*testCert{viaInter, inter}, false},
		{"leaf without its intermediate fails", true, []*testCert{viaInter}, true},
		{"expired leaf fails", true, []*testCert{expired}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := conf.Redis{TLS: true, Host: "redis.example", TLSSkipNameValidation: tc.skipName, TLSCACertificates: []string{writeRootPEM(t, root)}}
			tlsCfg, err := parseTLSConfig(&cfg, true)
			assert.NoError(t, err)

			err = handshake(t, tc.chain, tlsCfg)

			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// a resumed session skips the certificate verification of the handshake, so the check must run in VerifyConnection
func TestSkipNameValidationUsesVerifyConnection(t *testing.T) {
	cfg := conf.Redis{TLS: true, Host: "redis.example", TLSSkipNameValidation: true}
	tlsCfg, err := parseTLSConfig(&cfg, true)
	assert.NoError(t, err)
	assert.True(t, tlsCfg.InsecureSkipVerify, "the built-in name check stays off")
	assert.NotNil(t, tlsCfg.VerifyConnection)
	assert.Nil(t, tlsCfg.VerifyPeerCertificate)
	assert.Error(t, tlsCfg.VerifyConnection(tls.ConnectionState{}), "no peer certificate is an error, not a pass")
}

// the split-sync builder keeps its old behavior: skip-name accepts any certificate
func TestSkipNameValidationNonStrictUnchanged(t *testing.T) {
	valid := time.Now().Add(time.Hour)
	root := newTestCert(t, "root", true, nil, valid, nil)
	otherRoot := newTestCert(t, "other root", true, nil, valid, nil)
	foreign := newTestCert(t, "leaf", false, []string{"redis.example"}, valid, otherRoot)
	cfg := conf.Redis{TLS: true, Host: "redis.example", TLSSkipNameValidation: true, TLSCACertificates: []string{writeRootPEM(t, root)}}
	tlsCfg, err := parseTLSConfig(&cfg, false)
	assert.NoError(t, err)

	assert.True(t, tlsCfg.InsecureSkipVerify)
	assert.Nil(t, tlsCfg.VerifyConnection)
	assert.NoError(t, handshake(t, []*testCert{foreign}, tlsCfg))
}

// a resumed TLS 1.3 session skips the handshake verification, so the check must run in VerifyConnection, which runs on
// every connection. The second connection resumes the first one's session and still goes through the callback.
func TestSkipNameValidationChecksResumedSessions(t *testing.T) {
	valid := time.Now().Add(time.Hour)
	root := newTestCert(t, "root", true, nil, valid, nil)
	leaf := newTestCert(t, "leaf", false, []string{"other.example"}, valid, root)
	cfg := conf.Redis{TLS: true, Host: "redis.example", TLSSkipNameValidation: true, TLSCACertificates: []string{writeRootPEM(t, root)}}
	tlsCfg, err := parseTLSConfig(&cfg, true)
	require.NoError(t, err)
	verify := tlsCfg.VerifyConnection
	var calls, resumed int
	tlsCfg.VerifyConnection = func(state tls.ConnectionState) error {
		calls++
		if state.DidResume {
			resumed++
		}
		return verify(state)
	}
	tlsCfg.ClientSessionCache = tls.NewLRUClientSessionCache(2)

	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{leaf.der}, PrivateKey: leaf.key}}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() }) // teardown only
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				buf := make([]byte, 1)
				_, _ = c.Read(buf) // the handshake finishes and the session ticket is sent while the server reads
			}()
		}
	}()
	for i := 0; i < 2; i++ {
		conn, err := tls.Dial("tcp", l.Addr().String(), tlsCfg)
		require.NoError(t, err)
		_, err = conn.Write([]byte("x"))
		require.NoError(t, err)
		_, _ = conn.Read(make([]byte, 1)) // reading lets the client process the session ticket
		require.NoError(t, conn.Close())
	}

	assert.Equal(t, 2, calls, "the chain is checked on every connection")
	assert.Equal(t, 1, resumed, "the second connection resumed the session")
}

// without a configured CA the system roots are used, and a certificate from a private CA is not trusted by them
func TestSkipNameValidationWithoutCAUsesSystemRoots(t *testing.T) {
	valid := time.Now().Add(time.Hour)
	private := newTestCert(t, "private root", true, nil, valid, nil)
	leaf := newTestCert(t, "leaf", false, []string{"other.example"}, valid, private)
	cfg := conf.Redis{TLS: true, Host: "redis.example", TLSSkipNameValidation: true}
	tlsCfg, err := parseTLSConfig(&cfg, true)
	require.NoError(t, err)
	require.Nil(t, tlsCfg.RootCAs)

	assert.Error(t, handshake(t, []*testCert{leaf}, tlsCfg))
}

// a server certificate that is not valid for server authentication is rejected even when the chain is trusted
func TestSkipNameValidationRejectsWrongKeyUsage(t *testing.T) {
	valid := time.Now().Add(time.Hour)
	root := newTestCert(t, "root", true, nil, valid, nil)
	clientOnly := newTestCertEKU(t, "leaf", false, []string{"redis.example"}, valid, root, x509.ExtKeyUsageClientAuth)
	cfg := conf.Redis{TLS: true, Host: "redis.example", TLSSkipNameValidation: true, TLSCACertificates: []string{writeRootPEM(t, root)}}
	tlsCfg, err := parseTLSConfig(&cfg, true)
	require.NoError(t, err)

	assert.Error(t, handshake(t, []*testCert{clientOnly}, tlsCfg))
}
