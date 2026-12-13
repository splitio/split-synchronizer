package main

import (
	"os"
	"path/filepath"
	"testing"

	cconf "github.com/splitio/split-synchronizer/v6/splitio/common/conf"
)

func TestSetupConfigEnvironmentPrecedence(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "config.json")
	contents := []byte(`{"storage":{"redis":{"db":4}},"sync":{"advanced":{"streamingEnabled":true}}}`)
	if err := os.WriteFile(filename, contents, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SPLIT_SYNC_REDIS_DB", "9")
	t.Setenv("SPLIT_SYNC_STREAMING_ENABLED", "false")
	cliDB := int64(12)
	cliArgs := &cconf.CliFlags{
		ConfigFile: &filename,
		RawConfig:  cconf.ArgMap{"redis-db": &cliDB},
	}

	cfg, err := setupConfig(cliArgs)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Storage.Redis.Db != 12 {
		t.Error("expected explicit CLI Redis DB to override environment and file. Got: ", cfg.Storage.Redis.Db)
	}
	if cfg.Sync.Advanced.StreamingEnabled {
		t.Error("expected environment streaming setting to override config file")
	}
}

func TestSetupConfigRejectsInvalidEnvironment(t *testing.T) {
	t.Setenv("SPLIT_SYNC_REDIS_DB", "invalid")
	cliArgs := &cconf.CliFlags{ConfigFile: new(string), RawConfig: cconf.ArgMap{}}
	if _, err := setupConfig(cliArgs); err == nil {
		t.Fatal("expected invalid environment value to be rejected")
	}
}
