package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/splitio/go-toolkit/v5/logging"
	cconf "github.com/splitio/split-synchronizer/v5/splitio/common/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
)

var _ = pconf.Server{nil, "localhost", 3000, 2, cconf.TLS{}}

func cliFlagsForTest(configFile string, rawConfig cconf.ArgMap) *cconf.CliFlags {
	writeDefaultConfigFile := ""
	versionInfo := false
	return &cconf.CliFlags{
		ConfigFile:             &configFile,
		WriteDefaultConfigFile: &writeDefaultConfigFile,
		VersionInfo:            &versionInfo,
		RawConfig:              rawConfig,
	}
}

func writeProxyConfig(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "proxy.json")
	if err := os.WriteFile(path, []byte(contents), 0644); err != nil {
		t.Fatalf("failed to write config: %v", err)
	}
	return path
}

func TestSetupConfigHTTPCacheSizeDefaultsAndZero(t *testing.T) {
	t.Run("unset retains default", func(t *testing.T) {
		cfg, err := setupConfig(cliFlagsForTest("", nil))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Server.CacheSize != 1000000 {
			t.Fatalf("cache size = %d, want 1000000", cfg.Server.CacheSize)
		}
	})

	for _, testCase := range []struct {
		name     string
		contents string
		want     int64
	}{
		{name: "JSON null retains default", contents: `{"server":{"httpCacheSize":null}}`, want: 1000000},
		{name: "JSON zero remains zero", contents: `{"server":{"httpCacheSize":0}}`, want: 0},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			path := writeProxyConfig(t, testCase.contents)
			cfg, err := setupConfig(cliFlagsForTest(path, nil))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Server.CacheSize != testCase.want {
				t.Fatalf("cache size = %d, want %d", cfg.Server.CacheSize, testCase.want)
			}
		})
	}

	t.Run("CLI zero remains zero", func(t *testing.T) {
		cfg, err := setupConfig(parseProxyCLIForTest(t, "-http-cache-size=0"))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Server.CacheSize != 0 {
			t.Fatalf("cache size = %d, want 0", cfg.Server.CacheSize)
		}
	})
}

func TestSetupConfigHTTPCacheSizePassesThroughCustomValues(t *testing.T) {
	for _, source := range []string{"JSON", "CLI"} {
		for _, size := range []int64{2, 100001, 1000000} {
			t.Run(fmt.Sprintf("%s_%d", source, size), func(t *testing.T) {
				var cliArgs *cconf.CliFlags
				if source == "JSON" {
					path := writeProxyConfig(t, fmt.Sprintf(`{"server":{"httpCacheSize":%d}}`, size))
					cliArgs = cliFlagsForTest(path, nil)
				} else {
					cliArgs = parseProxyCLIForTest(t, fmt.Sprintf("-http-cache-size=%d", size))
				}
				cfg, err := setupConfig(cliArgs)
				if err != nil {
					t.Fatal(err)
				}
				if cfg.Server.CacheSize != size {
					t.Fatalf("cache size = %d, want %d", cfg.Server.CacheSize, size)
				}
			})
		}
	}

	for _, testCase := range []struct {
		jsonSize int64
		cliSize  int64
	}{
		{jsonSize: 2, cliSize: 100001},
		{jsonSize: 100001, cliSize: 2},
	} {
		t.Run(fmt.Sprintf("CLI_%d_overrides_JSON_%d", testCase.cliSize, testCase.jsonSize), func(t *testing.T) {
			path := writeProxyConfig(t, fmt.Sprintf(`{"server":{"httpCacheSize":%d}}`, testCase.jsonSize))
			cliSize := testCase.cliSize
			cfg, err := setupConfig(cliFlagsForTest(path, cconf.ArgMap{"http-cache-size": &cliSize}))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Server.CacheSize != testCase.cliSize {
				t.Fatalf("cache size = %d, want %d", cfg.Server.CacheSize, testCase.cliSize)
			}
		})
	}
}

func TestSetupConfigRejectsInvalidHTTPCacheSize(t *testing.T) {
	for name, contents := range map[string]string{
		"wrong type":     `{"server":{"httpCacheSize":"two"}}`,
		"int64 overflow": `{"server":{"httpCacheSize":9223372036854775808}}`,
		"unknown field":  `{"server":{"unknown":2}}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := writeProxyConfig(t, contents)
			cfg, err := setupConfig(cliFlagsForTest(path, nil))
			if err == nil {
				t.Fatal("setupConfig should reject invalid httpCacheSize")
			}
			if !strings.Contains(err.Error(), "error parsing config file") {
				t.Fatalf("error = %q, want wrapped config parse error", err)
			}
			if cfg != nil {
				t.Fatal("setupConfig should not return config after a parse error")
			}
		})
	}
}

func parseProxyCLIForTest(t *testing.T, args ...string) *cconf.CliFlags {
	t.Helper()
	previousFlags := flag.CommandLine
	previousArgs := os.Args
	flag.CommandLine = flag.NewFlagSet("proxy", flag.ContinueOnError)
	flag.CommandLine.SetOutput(io.Discard)
	os.Args = append([]string{"proxy"}, args...)
	t.Cleanup(func() {
		flag.CommandLine = previousFlags
		os.Args = previousArgs
	})
	return parseCliArgs()
}

func TestPublicCLIRejectsMalformedHTTPCacheSize(t *testing.T) {
	for _, value := range []string{"not-an-int", "9223372036854775808"} {
		t.Run(value, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, "go", "run", ".", "-http-cache-size="+value)
			output, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("public CLI accepted invalid cache size: %s", output)
			}
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
				t.Fatalf("go run error = %v, output: %s", err, output)
			}
			for _, expected := range []string{"invalid value", "http-cache-size", "exit status 2"} {
				if !strings.Contains(string(output), expected) {
					t.Fatalf("output does not contain %q: %s", expected, output)
				}
			}
		})
	}
}

func assertStartPassesCacheValidation(t *testing.T, cfg *pconf.Main) {
	t.Helper()
	err := proxy.Start(logging.NewLogger(nil), cfg)
	if err == nil {
		t.Fatal("expected initialization to stop at mode-specific validation")
	}
	expected := "error parsing client key"
	if cfg.Offline {
		expected = "offline mode requires a snapshot"
	}
	if !strings.Contains(err.Error(), expected) {
		t.Fatalf("Start error = %q, want it to contain %q", err, expected)
	}
}

func TestSetupConfigAndStartAcceptSmallHTTPCacheSize(t *testing.T) {
	for _, source := range []string{"JSON", "CLI"} {
		for _, offline := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s_offline_%t", source, offline), func(t *testing.T) {
				var cliArgs *cconf.CliFlags
				if source == "JSON" {
					path := writeProxyConfig(t, `{"server":{"httpCacheSize":2}}`)
					cliArgs = cliFlagsForTest(path, nil)
				} else {
					cliArgs = parseProxyCLIForTest(t, "-http-cache-size=2")
				}
				cfg, err := setupConfig(cliArgs)
				if err != nil {
					t.Fatal(err)
				}
				cfg.Offline = offline
				assertStartPassesCacheValidation(t, cfg)
			})
		}
	}
}

func TestGeneratedDefaultConfigHTTPCacheSizeRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "defaults.json")
	if err := cconf.WriteDefaultConfigFile(path, &pconf.Main{}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var generated map[string]json.RawMessage
	if err := json.Unmarshal(raw, &generated); err != nil {
		t.Fatal(err)
	}
	var server map[string]json.RawMessage
	if err := json.Unmarshal(generated["server"], &server); err != nil {
		t.Fatal(err)
	}
	if string(server["httpCacheSize"]) != "1000000" {
		t.Fatalf("generated httpCacheSize = %s, want 1000000", server["httpCacheSize"])
	}
	if _, ok := server["CacheSizeSource"]; ok || strings.Contains(string(raw), `"-":`) {
		t.Fatalf("generated config contains provenance metadata: %s", raw)
	}

	for name, configPath := range map[string]string{
		"generated default":           path,
		"pre-change explicit default": writeProxyConfig(t, `{"server":{"httpCacheSize":1000000}}`),
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := setupConfig(cliFlagsForTest(configPath, nil))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Server.CacheSize != 1000000 {
				t.Fatalf("reloaded cache size = %d, want 1000000", cfg.Server.CacheSize)
			}
		})
	}
}
