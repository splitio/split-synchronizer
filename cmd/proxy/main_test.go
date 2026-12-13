package main

import (
	"os"
	"path/filepath"
	"testing"

	cconf "github.com/splitio/split-synchronizer/v5/splitio/common/conf"
)

func TestSetupConfigEnvironmentPrecedence(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "config.json")
	contents := []byte(`{"server":{"port":5000},"sync":{"advanced":{"streamingEnabled":true}}}`)
	if err := os.WriteFile(filename, contents, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SPLIT_PROXY_SERVER_PORT", "4000")
	t.Setenv("SPLIT_PROXY_STREAMING_ENABLED", "false")
	cliPort := int64(3000)
	cliArgs := &cconf.CliFlags{
		ConfigFile: &filename,
		RawConfig:  cconf.ArgMap{"server-port": &cliPort},
	}

	cfg, err := setupConfig(cliArgs)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Port != 3000 {
		t.Error("expected explicit CLI port to override environment and file. Got: ", cfg.Server.Port)
	}
	if cfg.Sync.Advanced.StreamingEnabled {
		t.Error("expected environment streaming setting to override config file")
	}
}

func TestSetupConfigEnvironmentDefaultOverridesFile(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(filename, []byte(`{"server":{"port":5000}}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SPLIT_PROXY_SERVER_PORT", "3000")
	cliArgs := &cconf.CliFlags{ConfigFile: &filename, RawConfig: cconf.ArgMap{}}

	cfg, err := setupConfig(cliArgs)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Port != 3000 {
		t.Error("expected default-valued environment port to override file. Got: ", cfg.Server.Port)
	}
}

func TestSetupConfigRejectsInvalidEnvironment(t *testing.T) {
	t.Setenv("SPLIT_PROXY_SERVER_PORT", "invalid")
	cliArgs := &cconf.CliFlags{ConfigFile: new(string), RawConfig: cconf.ArgMap{}}
	if _, err := setupConfig(cliArgs); err == nil {
		t.Fatal("expected invalid environment value to be rejected")
	}
}
