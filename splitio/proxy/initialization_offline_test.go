package proxy

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/split-synchronizer/v5/splitio/common"
	"github.com/splitio/split-synchronizer/v5/splitio/common/snapshot"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"

	"github.com/splitio/go-split-commons/v10/dtos"
	commonsflagsets "github.com/splitio/go-split-commons/v10/flagsets"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/stretchr/testify/assert"
)

func writeTestSnapshot(t *testing.T, meta snapshot.Metadata, payload []byte) string {
	t.Helper()
	snap, err := snapshot.New(meta, payload)
	assert.Nil(t, err)
	raw, err := snap.Encode()
	assert.Nil(t, err)
	path := filepath.Join(t.TempDir(), "proxy.snapshot")
	assert.Nil(t, os.WriteFile(path, raw, 0644))
	return path
}

func assertInvalidConfiguration(t *testing.T, err error) {
	t.Helper()
	var initErr *common.InitializationError
	if assert.True(t, errors.As(err, &initErr), "expected an initialization error, got %v", err) {
		assert.Equal(t, common.ExitInvalidConfiguration, initErr.ExitCode())
	}
}

func TestLoadOfflineSnapshot(t *testing.T) {
	payload := []byte("bolt-bytes")
	validMeta := snapshot.Metadata{
		Version:         1,
		Storage:         snapshot.StorageBoltDB,
		Hash:            "unrelated-hash",
		Checksum:        snapshot.PayloadChecksum(payload),
		FlagSpecVersion: "1.3",
	}

	t.Run("valid snapshot loads regardless of hash", func(t *testing.T) {
		cfg := &pconf.Main{FlagSpecVersion: "1.2"}
		cfg.Initialization.Snapshot = writeTestSnapshot(t, validMeta, payload)
		snap, data, err := loadOfflineSnapshot(cfg)
		assert.Nil(t, err)
		assert.Equal(t, payload, data)
		assert.Equal(t, "1.3", snap.Meta().FlagSpecVersion)
	})

	t.Run("api key is rejected", func(t *testing.T) {
		cfg := &pconf.Main{Apikey: "someKey", FlagSpecVersion: "1.3"}
		cfg.Initialization.Snapshot = writeTestSnapshot(t, validMeta, payload)
		_, _, err := loadOfflineSnapshot(cfg)
		assertInvalidConfiguration(t, err)
	})

	t.Run("missing snapshot path is rejected", func(t *testing.T) {
		_, _, err := loadOfflineSnapshot(&pconf.Main{FlagSpecVersion: "1.3"})
		assertInvalidConfiguration(t, err)
	})

	t.Run("unreadable snapshot file is rejected", func(t *testing.T) {
		cfg := &pconf.Main{FlagSpecVersion: "1.3"}
		cfg.Initialization.Snapshot = filepath.Join(t.TempDir(), "missing.snapshot")
		_, _, err := loadOfflineSnapshot(cfg)
		assertInvalidConfiguration(t, err)
	})

	t.Run("snapshot without checksum is rejected", func(t *testing.T) {
		meta := validMeta
		meta.Checksum = ""
		cfg := &pconf.Main{FlagSpecVersion: "1.3"}
		cfg.Initialization.Snapshot = writeTestSnapshot(t, meta, payload)
		_, _, err := loadOfflineSnapshot(cfg)
		assertInvalidConfiguration(t, err)
	})

	t.Run("unsupported configured spec is rejected", func(t *testing.T) {
		cfg := &pconf.Main{FlagSpecVersion: "9.9"}
		cfg.Initialization.Snapshot = writeTestSnapshot(t, validMeta, payload)
		_, _, err := loadOfflineSnapshot(cfg)
		assertInvalidConfiguration(t, err)
	})

	t.Run("checksum mismatch is rejected", func(t *testing.T) {
		meta := validMeta
		meta.Checksum = snapshot.PayloadChecksum([]byte("other-bytes"))
		cfg := &pconf.Main{FlagSpecVersion: "1.3"}
		cfg.Initialization.Snapshot = writeTestSnapshot(t, meta, payload)
		_, _, err := loadOfflineSnapshot(cfg)
		assertInvalidConfiguration(t, err)
	})
}

// Treatment overrides (FME-19233) rely on offline loading leaving the Bolt data untouched,
// so a re-exported snapshot keeps the checksum of the file that was loaded.
func TestOfflineLoadPreservesExportChecksum(t *testing.T) {
	logger := logging.NewLogger(nil)
	src, err := persistent.NewBoltWrapper(filepath.Join(t.TempDir(), "src.db"), nil)
	assert.Nil(t, err)
	storage.NewProxySplitStorage(src, logger, commonsflagsets.NewFlagSetFilter(nil), false).Update(
		[]dtos.SplitDTO{{Name: "s1", Status: "ACTIVE", ChangeNumber: 10}, {Name: "s2", Status: "ACTIVE", ChangeNumber: 12}},
		nil,
		12,
	)
	exported, err := src.GetRawSnapshot()
	assert.Nil(t, err)

	path, err := snapshot.WritePayloadToTmpFile(exported)
	assert.Nil(t, err)
	defer os.Remove(path)
	db, err := persistent.NewBoltWrapper(path, nil)
	assert.Nil(t, err)
	storage.NewProxySplitStorage(db, logger, commonsflagsets.NewFlagSetFilter(nil), true)
	storage.NewProxyRuleBasedSegmentsStorage(db, logger, true)
	storage.NewProxySegmentStorage(db, logger, true)

	reexported, err := db.GetRawSnapshot()
	assert.Nil(t, err)
	assert.Equal(t, snapshot.PayloadChecksum(exported), snapshot.PayloadChecksum(reexported))
}

func TestStartRejectsOverridesFileOutsideOfflineMode(t *testing.T) {
	logger := logging.NewLogger(nil)
	const wantMsg = "treatment overrides require offline mode in this version"

	t.Run("fails without offline mode", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "overrides.yaml")
		assert.Nil(t, os.WriteFile(path, []byte(`new_checkout: "off"`), 0644))
		cfg := &pconf.Main{Apikey: "someKey", FlagSpecVersion: "1.3"}
		cfg.Initialization.OverridesFile = path

		err := Start(logger, cfg)
		assertInvalidConfiguration(t, err)
		assert.Contains(t, err.Error(), wantMsg)
	})

	t.Run("fails without offline mode even when the file is empty", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "overrides.yaml")
		assert.Nil(t, os.WriteFile(path, nil, 0644))
		cfg := &pconf.Main{Apikey: "someKey", FlagSpecVersion: "1.3"}
		cfg.Initialization.OverridesFile = path

		err := Start(logger, cfg)
		assertInvalidConfiguration(t, err)
		assert.Contains(t, err.Error(), wantMsg)
	})

	t.Run("unset option does not trigger the check", func(t *testing.T) {
		err := Start(logger, &pconf.Main{FlagSpecVersion: "1.3"})
		if assert.NotNil(t, err) {
			assert.NotContains(t, err.Error(), wantMsg)
		}
	})
}

func TestStartRejectsInvalidHTTPCacheSize(t *testing.T) {
	type invalidCacheSize struct {
		name        string
		size        int64
		wantMessage string
	}
	testCases := []invalidCacheSize{
		{name: "negative", size: -1, wantMessage: "http cache size must be non-negative"},
	}
	maxInt := int64(^uint(0) >> 1)
	if maxInt < int64(^uint64(0)>>1) {
		testCases = append(testCases, invalidCacheSize{
			name: "platform range", size: int64(uint64(maxInt) + 1), wantMessage: "http cache size exceeds platform int range",
		})
	}

	for _, offline := range []bool{false, true} {
		for _, testCase := range testCases {
			t.Run(fmt.Sprintf("offline_%t_%s", offline, testCase.name), func(t *testing.T) {
				cfg := &pconf.Main{Offline: offline, FlagSpecVersion: "1.3"}
				cfg.Server.CacheSize = testCase.size
				err := Start(logging.NewLogger(nil), cfg)
				assertInvalidConfiguration(t, err)
				assert.Contains(t, err.Error(), testCase.wantMessage)
				assert.NotContains(t, err.Error(), "error parsing client key")
				assert.NotContains(t, err.Error(), "offline mode requires a snapshot")
			})
		}
	}
}

func TestOfflineWarnsWhenFlagSetsFilterIsConfigured(t *testing.T) {
	logger := &mockLogger{}
	warnOfflineFlagSetsFilter(logger, nil)
	warnOfflineFlagSetsFilter(logger, []string{})
	if len(logger.warnings) != 0 {
		t.Errorf("no warning expected without a filter, got %v", logger.warnings)
	}

	warnOfflineFlagSetsFilter(logger, []string{"set_a", "set_b"})
	if len(logger.warnings) != 1 {
		t.Fatalf("expected exactly one warning, got %v", logger.warnings)
	}
	if !strings.Contains(logger.warnings[0], "set_a,set_b") || !strings.Contains(logger.warnings[0], "ignored") {
		t.Errorf("warning should name the filter and say it is ignored: %q", logger.warnings[0])
	}
}

// The offline health endpoints dereference these monitors, so they must exist and report healthy (G5).
func TestOfflineStaticMonitorsReportHealthy(t *testing.T) {
	app := newStaticAppMonitor()
	services := newStaticServicesMonitor()

	app.Start()
	services.Start()
	app.NotifyEvent(0)
	app.Reset(0, 0)

	appStatus := app.GetHealthStatus()
	assert.True(t, appStatus.Healthy)
	assert.NotNil(t, appStatus.HealthySince)
	assert.NotNil(t, appStatus.Items)
	assert.Empty(t, appStatus.Items)

	svcStatus := services.GetHealthStatus()
	assert.Equal(t, "healthy", svcStatus.Status)
	if assert.Len(t, svcStatus.Items, 1) {
		assert.True(t, svcStatus.Items[0].Healthy)
		assert.Equal(t, "cloud checks disabled", svcStatus.Items[0].Message)
	}

	app.Stop()
	services.Stop()
}

func TestOfflineWarnsWhenSnapshotReferencesLargeSegments(t *testing.T) {
	logger := &mockLogger{}
	warnOfflineLargeSegments(logger, nil)
	warnOfflineLargeSegments(logger, set.NewSet())
	if len(logger.warnings) != 0 {
		t.Fatalf("no warning expected without large segments, got %v", logger.warnings)
	}

	warnOfflineLargeSegments(logger, set.NewSet("seg_a", "seg_b"))
	if len(logger.warnings) != 1 {
		t.Fatalf("expected exactly one warning, got %v", logger.warnings)
	}
	msg := logger.warnings[0]
	if !strings.Contains(msg, "seg_a") || !strings.Contains(msg, "seg_b") {
		t.Errorf("warning should name the large segments: %q", msg)
	}
	if !strings.Contains(msg, "default treatment") {
		t.Errorf("warning should say flags return the default treatment: %q", msg)
	}
}
