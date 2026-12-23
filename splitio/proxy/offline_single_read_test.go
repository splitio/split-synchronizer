package proxy

import (
	"testing"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/common/snapshot"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/stretchr/testify/assert"
)

// With Redis enabled the snapshot file is decoded once: the copy that is compared with Redis is the copy that is served.
func TestOfflineRedisEnabledReadsSnapshotFileOnce(t *testing.T) {
	startRequireRedis(t)
	logger := logging.NewLogger(nil)
	fp := seedOfflineRedis(t, "singleread")
	cfg := offlineRedisCfg(t, "singleread", fp)
	cfg.Initialization.Snapshot = writeOfflineBoltSnapshotWith(t, cfg.FlagSpecVersion, func(t *testing.T, db persistent.DBWrapper) {
		persistent.NewSplitChangesCollection(db, logger).Update([]dtos.SplitDTO{startTestFlag("snapFlag", 5)}, nil, 5)
	})

	loads := 0
	orig := loadOfflineSnapshotFn
	loadOfflineSnapshotFn = func(c *pconf.Main) (*snapshot.Snapshot, []byte, error) {
		loads++
		return orig(c)
	}
	t.Cleanup(func() { loadOfflineSnapshotFn = orig })

	boot, err := bootOffline(logger, cfg)
	if err != nil {
		t.Fatalf("expected the newer snapshot to boot, got %v", err)
	}
	t.Cleanup(func() { _ = boot.dbInstance.Discard() })
	assert.Equal(t, BootSourceSnapshotFile, boot.source)
	assert.Equal(t, 1, loads, "the snapshot file must be loaded exactly once")
}
