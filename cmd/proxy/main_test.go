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
	"github.com/splitio/split-synchronizer/v5/splitio/common"
	cconf "github.com/splitio/split-synchronizer/v5/splitio/common/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
)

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

func TestSetupConfigHTTPCacheSize(t *testing.T) {
	t.Run("RawConfig membership is not explicit CLI presence", func(t *testing.T) {
		size := int64(pconf.DefaultHTTPCacheSize)
		cfg, err := setupConfig(cliFlagsForTest("", cconf.ArgMap{"http-cache-size": &size}), nil)
		if err != nil {
			t.Fatalf("setupConfig returned an error: %v", err)
		}
		if cfg.Server.CacheSize != pconf.DefaultHTTPCacheSize || cfg.Server.CacheSizeSource != pconf.CacheSizeSourceDefault || cfg.Server.SelectedHTTPCacheSize() != 0 {
			t.Fatalf("cache = %d, source = %d, selected = %d", cfg.Server.CacheSize, cfg.Server.CacheSizeSource, cfg.Server.SelectedHTTPCacheSize())
		}
	})

	for _, size := range []int64{0, 100000, 100001, 1000000} {
		t.Run(fmt.Sprintf("JSON_%d", size), func(t *testing.T) {
			path := writeProxyConfig(t, fmt.Sprintf(`{"server":{"httpCacheSize":%d}}`, size))
			cfg, err := setupConfig(cliFlagsForTest(path, nil), nil)
			if err != nil {
				t.Fatalf("setupConfig returned an error: %v", err)
			}
			wantSelected := size
			if size == 0 {
				wantSelected = 0
			}
			if cfg.Server.CacheSize != size || cfg.Server.CacheSizeSource != pconf.CacheSizeSourceExplicit || cfg.Server.SelectedHTTPCacheSize() != wantSelected {
				t.Fatalf("cache = %d, source = %d, selected = %d", cfg.Server.CacheSize, cfg.Server.CacheSizeSource, cfg.Server.SelectedHTTPCacheSize())
			}
		})
	}

	for _, testCase := range []struct {
		jsonSize int64
		cliSize  int64
	}{
		{jsonSize: 100001, cliSize: 100000},
		{jsonSize: 100000, cliSize: 100001},
		{jsonSize: 2, cliSize: 1000000},
	} {
		t.Run(fmt.Sprintf("CLI_%d_overrides_JSON_%d", testCase.cliSize, testCase.jsonSize), func(t *testing.T) {
			path := writeProxyConfig(t, fmt.Sprintf(`{"server":{"httpCacheSize":%d}}`, testCase.jsonSize))
			size := testCase.cliSize
			cfg, err := setupConfig(cliFlagsForTest(path, cconf.ArgMap{"http-cache-size": &size}), &size)
			if err != nil {
				t.Fatalf("setupConfig returned an error: %v", err)
			}
			if cfg.Server.CacheSize != testCase.cliSize || cfg.Server.CacheSizeSource != pconf.CacheSizeSourceExplicit || cfg.Server.SelectedHTTPCacheSize() != testCase.cliSize {
				t.Fatalf("cache = %d, source = %d, selected = %d", cfg.Server.CacheSize, cfg.Server.CacheSizeSource, cfg.Server.SelectedHTTPCacheSize())
			}
		})
	}

	t.Run("absent CLI retains JSON", func(t *testing.T) {
		path := writeProxyConfig(t, `{"server":{"httpCacheSize":100000}}`)
		cfg, err := setupConfig(cliFlagsForTest(path, nil), nil)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Server.SelectedHTTPCacheSize() != 100000 || cfg.Server.CacheSizeSource != pconf.CacheSizeSourceExplicit {
			t.Fatalf("cache = %d, source = %d", cfg.Server.SelectedHTTPCacheSize(), cfg.Server.CacheSizeSource)
		}
	})
}

func TestSetupConfigRejectsInvalidHTTPCacheSize(t *testing.T) {
	for name, contents := range map[string]string{
		"wrong type":     `{"server":{"httpCacheSize":"two"}}`,
		"int64 overflow": `{"server":{"httpCacheSize":9223372036854775808}}`,
		"unknown field":  `{"server":{"unknown":2}}`,
		"literal dash":   `{"server":{"-":2}}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := writeProxyConfig(t, contents)
			cfg, err := setupConfig(cliFlagsForTest(path, nil), nil)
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

	t.Run("null retains implicit default", func(t *testing.T) {
		path := writeProxyConfig(t, `{"server":{"httpCacheSize":null}}`)
		cfg, err := setupConfig(cliFlagsForTest(path, nil), nil)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Server.CacheSize != pconf.DefaultHTTPCacheSize || cfg.Server.CacheSizeSource != pconf.CacheSizeSourceDefault || cfg.Server.SelectedHTTPCacheSize() != 0 {
			t.Fatalf("cache = %d, source = %d, selected = %d", cfg.Server.CacheSize, cfg.Server.CacheSizeSource, cfg.Server.SelectedHTTPCacheSize())
		}
	})
}

func parseProxyCLIForTest(t *testing.T, args ...string) (*cconf.CliFlags, *int64) {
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

func TestParseCLIArgsTracksExplicitHTTPCacheSize(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		args     []string
		want     int64
		explicit bool
	}{
		{name: "omitted"},
		{name: "zero", args: []string{"-http-cache-size=0"}, want: 0, explicit: true},
		{name: "boundary", args: []string{"-http-cache-size=100000"}, want: 100000, explicit: true},
		{name: "explicit default", args: []string{"-http-cache-size=1000000"}, want: 1000000, explicit: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			cliArgs, explicit := parseProxyCLIForTest(t, testCase.args...)
			if testCase.explicit != (explicit != nil) {
				t.Fatalf("explicit cache size = %v, want presence %t", explicit, testCase.explicit)
			}
			if explicit != nil && *explicit != testCase.want {
				t.Fatalf("explicit cache size = %d, want %d", *explicit, testCase.want)
			}
			cfg, err := setupConfig(cliArgs, explicit)
			if err != nil {
				t.Fatal(err)
			}
			if testCase.explicit {
				if cfg.Server.CacheSizeSource != pconf.CacheSizeSourceExplicit || cfg.Server.SelectedHTTPCacheSize() != testCase.want {
					t.Fatalf("cache = %d, source = %d", cfg.Server.SelectedHTTPCacheSize(), cfg.Server.CacheSizeSource)
				}
				for _, offline := range []bool{false, true} {
					cfg.Offline = offline
					if testCase.want == 1000000 {
						assertStartRejectsCacheSize(t, cfg, "httpCacheSize", "100000")
					} else {
						assertStartPassesCacheValidation(t, cfg)
					}
				}
			} else if cfg.Server.CacheSizeSource != pconf.CacheSizeSourceDefault || cfg.Server.SelectedHTTPCacheSize() != 0 {
				t.Fatalf("omitted CLI cache = %d, source = %d", cfg.Server.SelectedHTTPCacheSize(), cfg.Server.CacheSizeSource)
			}
		})
	}

	t.Run("JSON plus explicit default CLI", func(t *testing.T) {
		path := writeProxyConfig(t, `{"server":{"httpCacheSize":2}}`)
		cliArgs, explicit := parseProxyCLIForTest(t, "-config="+path, "-http-cache-size=1000000")
		if explicit == nil || *explicit != 1000000 {
			t.Fatalf("explicit cache size = %v", explicit)
		}
		cfg, err := setupConfig(cliArgs, explicit)
		if err != nil {
			t.Fatal(err)
		}
		for _, offline := range []bool{false, true} {
			cfg.Offline = offline
			assertStartRejectsCacheSize(t, cfg, "httpCacheSize", "100000")
		}
	})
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

func assertStartRejectsCacheSize(t *testing.T, cfg *pconf.Main, messages ...string) {
	t.Helper()
	err := proxy.Start(logging.NewLogger(nil), cfg)
	var initErr *common.InitializationError
	if !errors.As(err, &initErr) || initErr.ExitCode() != common.ExitInvalidConfiguration {
		t.Fatalf("Start error = %v, want ExitInvalidConfiguration", err)
	}
	for _, message := range messages {
		if !strings.Contains(err.Error(), message) {
			t.Fatalf("Start error = %q, want it to contain %q", err, message)
		}
	}
	if strings.Contains(err.Error(), "error parsing client key") || strings.Contains(err.Error(), "offline mode requires a snapshot") {
		t.Fatalf("cache validation did not fail before mode validation: %v", err)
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

func TestSetupConfigAndStartValidateHTTPCacheSize(t *testing.T) {
	for _, source := range []string{"JSON", "CLI"} {
		for _, size := range []int64{-1, 0, 100000, 100001, 1000000} {
			t.Run(fmt.Sprintf("%s_%d", source, size), func(t *testing.T) {
				var configFile string
				var rawConfig cconf.ArgMap
				var explicit *int64
				if source == "JSON" {
					configFile = writeProxyConfig(t, fmt.Sprintf(`{"server":{"httpCacheSize":%d}}`, size))
				} else {
					explicit = new(int64)
					*explicit = size
					rawConfig = cconf.ArgMap{"http-cache-size": explicit}
				}
				cfg, err := setupConfig(cliFlagsForTest(configFile, rawConfig), explicit)
				if err != nil {
					t.Fatal(err)
				}
				for _, offline := range []bool{false, true} {
					cfg.Offline = offline
					switch {
					case size < 0:
						assertStartRejectsCacheSize(t, cfg, "http cache size must be non-negative")
					case size > 100000:
						assertStartRejectsCacheSize(t, cfg, "httpCacheSize", "100000")
					default:
						assertStartPassesCacheValidation(t, cfg)
					}
				}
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
	if string(server["httpCacheSize"]) != "0" {
		t.Fatalf("generated httpCacheSize = %s, want 0", server["httpCacheSize"])
	}
	if _, ok := server["CacheSizeSource"]; ok || strings.Contains(string(raw), `"-":`) {
		t.Fatalf("generated config contains provenance metadata: %s", raw)
	}

	cfg, err := setupConfig(cliFlagsForTest(path, nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.SelectedHTTPCacheSize() != 0 || cfg.Server.CacheSizeSource != pconf.CacheSizeSourceExplicit {
		t.Fatalf("reloaded cache = %d, source = %d", cfg.Server.SelectedHTTPCacheSize(), cfg.Server.CacheSizeSource)
	}
	for _, offline := range []bool{false, true} {
		cfg.Offline = offline
		assertStartPassesCacheValidation(t, cfg)
	}
}
