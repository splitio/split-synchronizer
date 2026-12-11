package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	cconf "github.com/splitio/split-synchronizer/v5/splitio/common/conf"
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
	t.Run("default", func(t *testing.T) {
		cfg, err := setupConfig(cliFlagsForTest("", nil))
		if err != nil {
			t.Fatalf("setupConfig returned an error: %v", err)
		}
		if cfg.Server.CacheSize != 1000000 {
			t.Fatalf("cache size = %d, want 1000000", cfg.Server.CacheSize)
		}
	})

	t.Run("JSON", func(t *testing.T) {
		path := writeProxyConfig(t, `{"server":{"httpCacheSize":2}}`)
		cfg, err := setupConfig(cliFlagsForTest(path, nil))
		if err != nil {
			t.Fatalf("setupConfig returned an error: %v", err)
		}
		if cfg.Server.CacheSize != 2 {
			t.Fatalf("cache size = %d, want 2", cfg.Server.CacheSize)
		}
	})

	t.Run("CLI", func(t *testing.T) {
		size := int64(3)
		cfg, err := setupConfig(cliFlagsForTest("", cconf.ArgMap{"http-cache-size": &size}))
		if err != nil {
			t.Fatalf("setupConfig returned an error: %v", err)
		}
		if cfg.Server.CacheSize != 3 {
			t.Fatalf("cache size = %d, want 3", cfg.Server.CacheSize)
		}
	})

	t.Run("CLI overrides JSON", func(t *testing.T) {
		path := writeProxyConfig(t, `{"server":{"httpCacheSize":2}}`)
		size := int64(3)
		cfg, err := setupConfig(cliFlagsForTest(path, cconf.ArgMap{"http-cache-size": &size}))
		if err != nil {
			t.Fatalf("setupConfig returned an error: %v", err)
		}
		if cfg.Server.CacheSize != 3 {
			t.Fatalf("cache size = %d, want 3", cfg.Server.CacheSize)
		}
	})
}

func TestSetupConfigRejectsInvalidHTTPCacheSize(t *testing.T) {
	for name, contents := range map[string]string{
		"wrong type":     `{"server":{"httpCacheSize":"two"}}`,
		"int64 overflow": `{"server":{"httpCacheSize":9223372036854775808}}`,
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
