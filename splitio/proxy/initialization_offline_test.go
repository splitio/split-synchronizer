package proxy

import (
	"bytes"
	"context"
	"encoding/gob"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/split-synchronizer/v5/splitio/common"
	"github.com/splitio/split-synchronizer/v5/splitio/common/snapshot"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"
	"github.com/splitio/split-synchronizer/v5/splitio/util"

	goredis "github.com/redis/go-redis/v9"
	config "github.com/splitio/go-split-commons/v10/conf"
	"github.com/splitio/go-split-commons/v10/dtos"
	commonsflagsets "github.com/splitio/go-split-commons/v10/flagsets"
	commonsredis "github.com/splitio/go-split-commons/v10/storage/redis"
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

// The offline health endpoints dereference these monitors, so they must exist and report healthy.
// seedOfflineRedis writes one flag under namespace through the writer and returns the fingerprint an offline config
// must name to read that state.
func seedOfflineRedis(t *testing.T, namespace string) string {
	t.Helper()
	seed := redisStateTestConfig(t)
	seed.Storage.Redis.Namespace = namespace
	startSeedRedisFlags(t, seed)
	return util.ConfigFingerprint(seed.Apikey, seed.FlagSpecVersion, seed.FlagSetsFilter)
}

// offlineRedisCfg is an offline config that reads the redis state of namespace. The snapshot path does not exist, so
// the boot falls through to redis.
func offlineRedisCfg(t *testing.T, namespace, fingerprint string) *pconf.Main {
	t.Helper()
	cfg := redisStateTestConfig(t)
	cfg.Apikey = ""
	cfg.Offline = true
	cfg.Initialization.Snapshot = filepath.Join(t.TempDir(), "absent.snapshot")
	cfg.Storage.Redis.Namespace = namespace
	cfg.Storage.Redis.OfflineFingerprint = fingerprint
	return cfg
}

// writeOfflineBoltSnapshot writes a snapshot of an empty Bolt database with the payload checksum offline mode requires.
func writeOfflineBoltSnapshot(t *testing.T, flagSpec string) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "payload.db")
	db, err := persistent.NewBoltWrapper(dbPath, nil)
	if err != nil {
		t.Fatalf("bolt payload: %v", err)
	}
	if err := db.Discard(); err != nil {
		t.Fatalf("close bolt payload: %v", err)
	}
	payload, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read bolt payload: %v", err)
	}
	return writeTestSnapshot(t, snapshot.Metadata{
		Version:         1,
		Storage:         snapshot.StorageBoltDB,
		Checksum:        snapshot.PayloadChecksum(payload),
		FlagSpecVersion: flagSpec,
	}, payload)
}

// writeOfflineBoltSnapshotWith writes a snapshot of a Bolt database filled by populate, with the payload checksum offline
// mode requires.
func writeOfflineBoltSnapshotWith(t *testing.T, flagSpec string, populate func(t *testing.T, db persistent.DBWrapper)) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "payload.db")
	db, err := persistent.NewBoltWrapper(dbPath, nil)
	if err != nil {
		t.Fatalf("bolt payload: %v", err)
	}
	populate(t, db)
	if err := db.Discard(); err != nil {
		t.Fatalf("close bolt payload: %v", err)
	}
	payload, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read bolt payload: %v", err)
	}
	return writeTestSnapshot(t, snapshot.Metadata{
		Version:         1,
		Storage:         snapshot.StorageBoltDB,
		Checksum:        snapshot.PayloadChecksum(payload),
		FlagSpecVersion: flagSpec,
	}, payload)
}

func TestOfflineRedisBootReadOnly(t *testing.T) {
	logger := logging.NewLogger(nil)

	t.Run("snapshot absent and matching redis state boots from redis", func(t *testing.T) {
		fp := seedOfflineRedis(t, "offlinevalid")
		boot, err := bootOffline(logger, offlineRedisCfg(t, "offlinevalid", fp))
		if err != nil {
			t.Fatalf("expected a boot from redis, got %v", err)
		}
		t.Cleanup(func() { _ = boot.dbInstance.Discard() })
		assert.Equal(t, BootSourceRedis, boot.source)
		assert.NotNil(t, boot.splitStorage.Split("startFlag"))
	})

	t.Run("snapshot absent and foreign fingerprint is not used", func(t *testing.T) {
		fp := seedOfflineRedis(t, "offlineforeign")
		_, err := bootOffline(logger, offlineRedisCfg(t, "offlineforeign", fp+"1"))
		assertInvalidConfiguration(t, err)
	})

	t.Run("missing namespace is rejected", func(t *testing.T) {
		fp := seedOfflineRedis(t, "offlinenons")
		_, err := bootOffline(logger, offlineRedisCfg(t, "", fp))
		assertInvalidConfiguration(t, err)
	})

	t.Run("missing offline fingerprint is rejected", func(t *testing.T) {
		seedOfflineRedis(t, "offlinenofp")
		_, err := bootOffline(logger, offlineRedisCfg(t, "offlinenofp", ""))
		assertInvalidConfiguration(t, err)
	})

	t.Run("no snapshot and no redis state is rejected", func(t *testing.T) {
		_, err := bootOffline(logger, offlineRedisCfg(t, "offlineempty", "1"))
		assertInvalidConfiguration(t, err)
	})

	t.Run("newer snapshot is served over redis", func(t *testing.T) {
		fp := seedOfflineRedis(t, "offlinesnap")
		cfg := offlineRedisCfg(t, "offlinesnap", fp)
		cfg.Initialization.Snapshot = writeOfflineBoltSnapshotWith(t, cfg.FlagSpecVersion, func(t *testing.T, db persistent.DBWrapper) {
			persistent.NewSplitChangesCollection(db, logger).Update([]dtos.SplitDTO{startTestFlag("snapFlag", 5)}, nil, 5)
		})
		rec := recordOfflineBootReads(t)
		boot, err := bootOffline(logger, cfg)
		if err != nil {
			t.Fatalf("expected the snapshot to boot, got %v", err)
		}
		t.Cleanup(func() { _ = boot.dbInstance.Discard() })
		assert.Equal(t, BootSourceSnapshotFile, boot.source)
		assert.NotNil(t, boot.splitStorage.Split("snapFlag"))
		assertOfflineBootReadOnly(t, rec, cfg)
	})
}

// TestOfflineRedisBootServesRealTill: redis holds an item above its committed cursor and there is no usable snapshot.
// Offline never runs a first sync to advance the till, so the boot must fail with ExitInvalidConfiguration rather than
// serve the item with till 5.
func TestOfflineRedisBootServesRealTill(t *testing.T) {
	fp := seedOfflineRedisAboveCursor(t, "offlineabove")
	_, err := bootOffline(logging.NewLogger(nil), offlineRedisCfg(t, "offlineabove", fp))
	assertInvalidConfiguration(t, err)
}

// seedOfflineRedisWithRBS seeds the redis state of namespace with flag startFlag at change number 3 and rule based
// segment rbsOffline at change number 4, and returns the offline fingerprint of the seed.
func seedOfflineRedisWithRBS(t *testing.T, namespace string) string {
	t.Helper()
	seed := redisStateTestConfig(t)
	seed.Storage.Redis.Namespace = namespace
	startSeedRedisFlags(t, seed)
	fp := util.ConfigFingerprint(seed.Apikey, seed.FlagSpecVersion, seed.FlagSetsFilter)

	logger := logging.NewLogger(nil)
	redisCfg := &config.RedisConfig{Host: "localhost", Port: 6379, Database: 0, Network: "tcp", Prefix: seed.Storage.Redis.Connection.Prefix}
	wclient, err := commonsredis.NewRedisClient(redisCfg, logger)
	if err != nil {
		t.Fatalf("writer redis client: %v", err)
	}
	keys, err := redisstate.NewKeys(wclient.Prefix(), seed.Apikey, namespace)
	if err != nil {
		t.Fatalf("NewKeys: %v", err)
	}
	opts, release := seedLease(t, redisCfg, keys, fp)
	w, err := redisstate.NewWriter(wclient, keys, fp, opts, logger)
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	if err := w.Start(nil); err != nil {
		t.Fatalf("writer start: %v", err)
	}
	w.PutRuleBasedSegments([]dtos.RuleBasedSegmentDTO{{Name: "rbsOffline", Status: "ACTIVE", ChangeNumber: 4, TrafficTypeName: "user"}}, nil, 4)
	deadline := time.Now().Add(30 * time.Second)
	for w.Status().PendingChanges > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("writer did not drain its queue")
		}
		time.Sleep(5 * time.Millisecond)
	}
	w.Stop()
	release()
	return fp
}

// TestOfflineBootSelectsStrictFreshestCompleteSource: redis wins only when every component is at least as new as the
// snapshot and one is strictly newer. An exact tie keeps the snapshot, and opposing components are rejected.
func TestOfflineBootSelectsStrictFreshestCompleteSource(t *testing.T) {
	logger := logging.NewLogger(nil)
	flagSnapshot := func(t *testing.T, flagSpec, name string, cn int64) string {
		return writeOfflineBoltSnapshotWith(t, flagSpec, func(t *testing.T, db persistent.DBWrapper) {
			persistent.NewSplitChangesCollection(db, logger).Update([]dtos.SplitDTO{startTestFlag(name, cn)}, nil, cn)
		})
	}

	t.Run("redis newer than snapshot gives redis", func(t *testing.T) {
		fp := seedOfflineRedis(t, "selredisnewer")
		cfg := offlineRedisCfg(t, "selredisnewer", fp)
		cfg.Initialization.Snapshot = flagSnapshot(t, cfg.FlagSpecVersion, "oldFlag", 2)
		rec := recordOfflineBootReads(t)
		boot, err := bootOffline(logger, cfg)
		if err != nil {
			t.Fatalf("expected a boot from redis, got %v", err)
		}
		t.Cleanup(func() { _ = boot.dbInstance.Discard() })
		assert.Equal(t, BootSourceRedis, boot.source)
		assertOfflineBootReadOnly(t, rec, cfg)
	})

	t.Run("snapshot newer than redis gives snapshot", func(t *testing.T) {
		fp := seedOfflineRedis(t, "selsnapnewer")
		cfg := offlineRedisCfg(t, "selsnapnewer", fp)
		cfg.Initialization.Snapshot = flagSnapshot(t, cfg.FlagSpecVersion, "snapFlag", 5)
		boot, err := bootOffline(logger, cfg)
		if err != nil {
			t.Fatalf("expected the snapshot to boot, got %v", err)
		}
		t.Cleanup(func() { _ = boot.dbInstance.Discard() })
		assert.Equal(t, BootSourceSnapshotFile, boot.source)
	})

	t.Run("exact tie gives snapshot", func(t *testing.T) {
		fp := seedOfflineRedis(t, "seltie")
		cfg := offlineRedisCfg(t, "seltie", fp)
		cfg.Initialization.Snapshot = flagSnapshot(t, cfg.FlagSpecVersion, "startFlag", 3)
		boot, err := bootOffline(logger, cfg)
		if err != nil {
			t.Fatalf("expected the snapshot to boot, got %v", err)
		}
		t.Cleanup(func() { _ = boot.dbInstance.Discard() })
		assert.Equal(t, BootSourceSnapshotFile, boot.source)
	})

	t.Run("opposing components are rejected", func(t *testing.T) {
		fp := seedOfflineRedisWithRBS(t, "selopposing")
		cfg := offlineRedisCfg(t, "selopposing", fp)
		cfg.Initialization.Snapshot = flagSnapshot(t, cfg.FlagSpecVersion, "snapFlag", 5)
		_, err := bootOffline(logger, cfg)
		assertInvalidConfiguration(t, err)
	})
}

// writeCorruptOfflineSnapshot writes a snapshot whose payload is not a Bolt database and whose checksum does not match.
func writeCorruptOfflineSnapshot(t *testing.T, flagSpec string) string {
	t.Helper()
	return writeTestSnapshot(t, snapshot.Metadata{
		Version:         1,
		Storage:         snapshot.StorageBoltDB,
		Checksum:        "0000",
		FlagSpecVersion: flagSpec,
	}, []byte("not a bolt database"))
}

// seedOfflineRedisAboveCursor seeds the redis state of namespace with flag aboveCursor at change number 5 in the flag
// data and index, above the committed cursor of the seed. It returns the offline fingerprint of the seed.
func seedOfflineRedisAboveCursor(t *testing.T, namespace string) string {
	t.Helper()
	seed := redisStateTestConfig(t)
	seed.Storage.Redis.Namespace = namespace
	keys := startSeedRedisFlags(t, seed)
	fp := util.ConfigFingerprint(seed.Apikey, seed.FlagSpecVersion, seed.FlagSetsFilter)
	above, err := json.Marshal(startTestFlag("aboveCursor", 5))
	if err != nil {
		t.Fatalf("marshal flag: %v", err)
	}
	raw := goredis.NewClient(&goredis.Options{Addr: "localhost:6379"})
	defer func() { _ = raw.Close() }()
	if err := raw.HSet(context.Background(), keys.FlagData(), "aboveCursor", string(above)).Err(); err != nil {
		t.Fatalf("seed flag data: %v", err)
	}
	if err := raw.ZAdd(context.Background(), keys.FlagIndex(), goredis.Z{Score: 5, Member: "aboveCursor"}).Err(); err != nil {
		t.Fatalf("seed flag index: %v", err)
	}
	return fp
}

// writeOfflineMarkerSnapshot writes a snapshot holding an inherited pending rebuild marker for segment seg.
func writeOfflineMarkerSnapshot(t *testing.T, flagSpec string) string {
	t.Helper()
	return writeOfflineBoltSnapshotWith(t, flagSpec, func(t *testing.T, db persistent.DBWrapper) {
		if _, err := persistent.NewSegmentChangesCollection(db, logging.NewLogger(nil)).EnsureSegmentRebuild("seg"); err != nil {
			t.Fatalf("ensure rebuild marker: %v", err)
		}
	})
}

// TestOfflineBootUnreadableSourceTriesOtherOrInitError: an unreadable snapshot falls back to a complete redis state, and
// without a usable alternate the boot fails with ExitInvalidConfiguration. Above-cursor redis data with no usable
// snapshot is rejected, as TestOfflineRedisBootServesRealTill covers. A snapshot with a pending rebuild marker is
// ineligible, so it falls back to complete redis or is rejected when redis is disabled.
func TestOfflineBootUnreadableSourceTriesOtherOrInitError(t *testing.T) {
	logger := logging.NewLogger(nil)

	t.Run("corrupt snapshot with complete redis boots from redis", func(t *testing.T) {
		fp := seedOfflineRedis(t, "corruptredis")
		cfg := offlineRedisCfg(t, "corruptredis", fp)
		cfg.Initialization.Snapshot = writeCorruptOfflineSnapshot(t, cfg.FlagSpecVersion)
		boot, err := bootOffline(logger, cfg)
		if err != nil {
			t.Fatalf("expected a boot from redis, got %v", err)
		}
		t.Cleanup(func() { _ = boot.dbInstance.Discard() })
		assert.Equal(t, BootSourceRedis, boot.source)
	})

	t.Run("corrupt snapshot with foreign redis fingerprint is rejected", func(t *testing.T) {
		fp := seedOfflineRedis(t, "corruptforeign")
		cfg := offlineRedisCfg(t, "corruptforeign", fp+"1")
		cfg.Initialization.Snapshot = writeCorruptOfflineSnapshot(t, cfg.FlagSpecVersion)
		_, err := bootOffline(logger, cfg)
		assertInvalidConfiguration(t, err)
	})

	t.Run("above-cursor redis with complete snapshot boots from snapshot", func(t *testing.T) {
		fp := seedOfflineRedisAboveCursor(t, "abovesnap")
		cfg := offlineRedisCfg(t, "abovesnap", fp)
		cfg.Initialization.Snapshot = writeOfflineBoltSnapshot(t, cfg.FlagSpecVersion)
		boot, err := bootOffline(logger, cfg)
		if err != nil {
			t.Fatalf("expected the snapshot to boot, got %v", err)
		}
		t.Cleanup(func() { _ = boot.dbInstance.Discard() })
		assert.Equal(t, BootSourceSnapshotFile, boot.source)
	})

	t.Run("above-cursor redis with no usable snapshot is rejected", func(t *testing.T) {
		fp := seedOfflineRedisAboveCursor(t, "aboveempty")
		_, err := bootOffline(logger, offlineRedisCfg(t, "aboveempty", fp))
		assertInvalidConfiguration(t, err)
	})

	t.Run("pending rebuild marker snapshot with complete redis boots from redis", func(t *testing.T) {
		fp := seedOfflineRedis(t, "markerredis")
		cfg := offlineRedisCfg(t, "markerredis", fp)
		cfg.Initialization.Snapshot = writeOfflineMarkerSnapshot(t, cfg.FlagSpecVersion)
		boot, err := bootOffline(logger, cfg)
		if err != nil {
			t.Fatalf("expected a boot from redis, got %v", err)
		}
		t.Cleanup(func() { _ = boot.dbInstance.Discard() })
		assert.Equal(t, BootSourceRedis, boot.source)
	})

	t.Run("pending rebuild marker snapshot with redis disabled is rejected", func(t *testing.T) {
		cfg := offlineRedisCfg(t, "markernoredis", "1")
		cfg.Storage.Redis.Enabled = false
		cfg.Initialization.Snapshot = writeOfflineMarkerSnapshot(t, cfg.FlagSpecVersion)
		_, err := bootOffline(logger, cfg)
		assertInvalidConfiguration(t, err)
	})
}

// corruptOfflineSegmentRecord stores an undecodable segment record under name, as the segment decode error path reads it.
func corruptOfflineSegmentRecord(t *testing.T, db persistent.DBWrapper, name string) {
	t.Helper()
	err := db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte("SEGMENT_CHANGES_COLLECTION"))
		if err != nil {
			return err
		}
		var encoded bytes.Buffer
		if err := gob.NewEncoder(&encoded).Encode("corrupt"); err != nil {
			return err
		}
		return bucket.Put([]byte(name), encoded.Bytes())
	})
	if err != nil {
		t.Fatalf("corrupt segment record: %v", err)
	}
}

// TestOfflineTerminalHandlerWiredThroughBothPaths: the terminal handler passed to bootOffline must run once when an
// unreadable segment is read, on the snapshot path and on the redis path, and not on a non-terminal miss.
func TestOfflineTerminalHandlerWiredThroughBothPaths(t *testing.T) {
	logger := logging.NewLogger(nil)

	run := func(t *testing.T, cfg *pconf.Main) {
		var calls atomic.Int32
		handler := storage.WithSegmentTerminalErrorHandler(func(error) { calls.Add(1) })
		boot, err := bootOffline(logger, cfg, handler)
		if err != nil {
			t.Fatalf("expected a boot, got %v", err)
		}
		t.Cleanup(func() { _ = boot.dbInstance.Discard() })

		_, err = boot.segmentStorage.ChangesSince("absent", -1)
		assert.Error(t, err)
		assert.Equal(t, int32(0), calls.Load(), "a missing segment is not a terminal error")

		corruptOfflineSegmentRecord(t, boot.dbInstance, "seg1")
		_, err = boot.segmentStorage.ChangesSince("seg1", -1)
		assert.Error(t, err)
		assert.Equal(t, int32(1), calls.Load(), "the terminal handler must run exactly once")
	}

	t.Run("snapshot only", func(t *testing.T) {
		cfg := redisStateTestConfig(t)
		cfg.Apikey = ""
		cfg.Offline = true
		cfg.Storage.Redis.Enabled = false
		cfg.Initialization.Snapshot = writeOfflineBoltSnapshot(t, cfg.FlagSpecVersion)
		run(t, cfg)
	})

	t.Run("redis state", func(t *testing.T) {
		fp := seedOfflineRedis(t, "terminalredis")
		cfg := offlineRedisCfg(t, "terminalredis", fp)
		run(t, cfg)
	})
}

// TestOfflineTerminalHandlerKillsOnce: 20 concurrent terminal errors call kill exactly once.
func TestOfflineTerminalHandlerKillsOnce(t *testing.T) {
	logger := logging.NewLogger(nil)
	db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	if err != nil {
		t.Fatalf("bolt: %v", err)
	}
	t.Cleanup(func() { _ = db.Discard() })

	var kills atomic.Int32
	segments := storage.NewProxySegmentStorage(db, logger, true, offlineTerminalHandler(logger, func() { kills.Add(1) }))
	corruptOfflineSegmentRecord(t, db, "seg1")

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = segments.ChangesSince("seg1", -1)
		}()
	}
	wg.Wait()
	assert.Equal(t, int32(1), kills.Load())
}

// offlineReadCommands are the only commands the offline boot read may issue.
var offlineReadCommands = map[string]bool{"HGetAll": true, "ZScan": true, "ZCard": true, "HGet": true, "Prefix": true, "Close": true}

// offlineBootRecorder collects the commands issued through the boot read clients of one test.
type offlineBootRecorder struct {
	mtx   sync.Mutex
	calls []string
}

func (r *offlineBootRecorder) note(name string) {
	r.mtx.Lock()
	defer r.mtx.Unlock()
	r.calls = append(r.calls, name)
}

func (r *offlineBootRecorder) reset() {
	r.mtx.Lock()
	defer r.mtx.Unlock()
	r.calls = nil
}

func (r *offlineBootRecorder) recorded() []string {
	r.mtx.Lock()
	defer r.mtx.Unlock()
	return append([]string(nil), r.calls...)
}

// offlineRecordingClient forwards the boot read to the real client and records each command.
type offlineRecordingClient struct {
	bootReadClient
	rec *offlineBootRecorder
}

func (c *offlineRecordingClient) HGetAll(ctx context.Context, key string) (map[string]string, error) {
	c.rec.note("HGetAll")
	return c.bootReadClient.HGetAll(ctx, key)
}

func (c *offlineRecordingClient) ZScan(ctx context.Context, key string, cursor uint64, count int64) ([]string, uint64, error) {
	c.rec.note("ZScan")
	return c.bootReadClient.ZScan(ctx, key, cursor, count)
}

func (c *offlineRecordingClient) ZCard(ctx context.Context, key string) (int64, error) {
	c.rec.note("ZCard")
	return c.bootReadClient.ZCard(ctx, key)
}

func (c *offlineRecordingClient) HGet(ctx context.Context, key, field string) (string, bool, error) {
	c.rec.note("HGet")
	return c.bootReadClient.HGet(ctx, key, field)
}

// recordOfflineBootReads wraps the boot read client seam so every offline boot read of the test is recorded.
func recordOfflineBootReads(t *testing.T) *offlineBootRecorder {
	t.Helper()
	rec := &offlineBootRecorder{}
	orig := newBootReadClient
	newBootReadClient = func(c *pconf.Main) (bootReadClient, error) {
		client, err := orig(c)
		if err != nil {
			return nil, err
		}
		return &offlineRecordingClient{bootReadClient: client, rec: rec}, nil
	}
	t.Cleanup(func() { newBootReadClient = orig })
	return rec
}

// assertOfflineBootReadOnly checks that the offline boot issued only read commands and left no lease key in Redis.
func assertOfflineBootReadOnly(t *testing.T, rec *offlineBootRecorder, cfg *pconf.Main) {
	t.Helper()
	for _, call := range rec.recorded() {
		if !offlineReadCommands[call] {
			t.Errorf("offline boot issued %s, only read commands are allowed", call)
		}
	}
	raw := goredis.NewClient(&goredis.Options{Addr: "localhost:6379"})
	defer func() { _ = raw.Close() }()
	keys, err := redisstate.NewKeys(cfg.Storage.Redis.Connection.Prefix, "", cfg.Storage.Redis.Namespace)
	if err != nil {
		t.Fatalf("NewKeys: %v", err)
	}
	n, err := raw.Exists(context.Background(), keys.Lease()).Result()
	if err != nil {
		t.Fatalf("lease key lookup: %v", err)
	}
	assert.Equal(t, int64(0), n, "offline boot must not leave a lease key")
}

func TestOfflineNeverEvalsLease(t *testing.T) {
	logger := logging.NewLogger(nil)
	rec := recordOfflineBootReads(t)

	t.Run("valid redis state", func(t *testing.T) {
		fp := seedOfflineRedis(t, "offlineeval-valid")
		cfg := offlineRedisCfg(t, "offlineeval-valid", fp)
		rec.reset()
		boot, err := bootOffline(logger, cfg)
		if err != nil {
			t.Fatalf("expected a boot from redis, got %v", err)
		}
		t.Cleanup(func() { _ = boot.dbInstance.Discard() })
		assert.NotEmpty(t, rec.recorded(), "the redis boot must read")
		assertOfflineBootReadOnly(t, rec, cfg)
	})

	t.Run("foreign redis state", func(t *testing.T) {
		fp := seedOfflineRedis(t, "offlineeval-foreign")
		cfg := offlineRedisCfg(t, "offlineeval-foreign", fp+"1")
		rec.reset()
		_, err := bootOffline(logger, cfg)
		assertInvalidConfiguration(t, err)
		assertOfflineBootReadOnly(t, rec, cfg)
	})

	t.Run("no redis state", func(t *testing.T) {
		cfg := offlineRedisCfg(t, "offlineeval-absent", "1")
		rec.reset()
		_, err := bootOffline(logger, cfg)
		assertInvalidConfiguration(t, err)
		assertOfflineBootReadOnly(t, rec, cfg)
	})
}

func TestOfflineRedisRejectsForceFresh(t *testing.T) {
	fp := seedOfflineRedis(t, "offlineforcefresh")
	cfg := offlineRedisCfg(t, "offlineforcefresh", fp)
	cfg.Initialization.ForceFreshStartup = true
	_, err := bootOffline(logging.NewLogger(nil), cfg)
	assertInvalidConfiguration(t, err)
	assert.Contains(t, err.Error(), "does not apply in offline mode")
}

// TestOfflineRedisRejectsForceFreshWithUsableSnapshot covers PR review comment 2: the flag is rejected before the
// snapshot is tried, so a readable snapshot file does not let the invalid configuration start.
func TestOfflineRedisRejectsForceFreshWithUsableSnapshot(t *testing.T) {
	fp := seedOfflineRedis(t, "offlineforcefreshsnap")
	cfg := offlineRedisCfg(t, "offlineforcefreshsnap", fp)
	cfg.Initialization.Snapshot = writeOfflineBoltSnapshot(t, cfg.FlagSpecVersion)
	cfg.Initialization.ForceFreshStartup = true
	opens := countBootReads(t)
	_, err := bootOffline(logging.NewLogger(nil), cfg)
	assertInvalidConfiguration(t, err)
	assert.Contains(t, err.Error(), "does not apply in offline mode")
	assert.Equal(t, int32(0), opens.Load())
}

func TestOfflineRedisRejectsCluster(t *testing.T) {
	cfg := redisStateTestConfig(t)
	cfg.Apikey = ""
	cfg.Offline = true
	cfg.Storage.Redis.Namespace = "offlinecluster"
	cfg.Storage.Redis.OfflineFingerprint = "1"
	cfg.Storage.Redis.Connection.ClusterMode = true
	assertInvalidConfiguration(t, Start(logging.NewLogger(nil), cfg))
}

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

// writeUnfetchedSegmentOfflineSnapshot writes a snapshot whose flag f references segment s1 while the snapshot holds no
// record for s1, so the segment was never fetched.
func writeUnfetchedSegmentOfflineSnapshot(t *testing.T, flagSpec string) string {
	t.Helper()
	logger := logging.NewLogger(nil)
	return writeOfflineBoltSnapshotWith(t, flagSpec, func(t *testing.T, db persistent.DBWrapper) {
		persistent.NewSplitChangesCollection(db, logger).Update([]dtos.SplitDTO{bootSourceFlagS1(10)}, nil, 10)
	})
}

// leftoverSnapshotTempFiles lists the snapshot payload files a boot left in dir.
func leftoverSnapshotTempFiles(t *testing.T, dir string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, "split.proxy.*.data"))
	if err != nil {
		t.Fatalf("glob temp files: %v", err)
	}
	return matches
}

func TestOfflineRedisUnreachableRefusesUnfetchedSegmentSnapshot(t *testing.T) {
	logger := logging.NewLogger(nil)

	t.Run("redis enabled and unreachable gives invalid configuration", func(t *testing.T) {
		fp := seedOfflineRedis(t, "unfetchedredisdown")
		cfg := offlineRedisCfg(t, "unfetchedredisdown", fp)
		cfg.Storage.Redis.Connection.Port = int(freeTCPPort(t))
		cfg.Initialization.Snapshot = writeUnfetchedSegmentOfflineSnapshot(t, cfg.FlagSpecVersion)
		boot, err := bootOffline(logger, cfg)
		if boot != nil && boot.dbInstance != nil {
			t.Cleanup(func() { _ = boot.dbInstance.Discard() })
		}
		assertInvalidConfiguration(t, err)
	})

	t.Run("redis disabled accepts the same snapshot as snapshot file", func(t *testing.T) {
		cfg := redisStateTestConfig(t)
		cfg.Apikey = ""
		cfg.Offline = true
		cfg.Storage.Redis.Enabled = false
		cfg.Initialization.Snapshot = writeUnfetchedSegmentOfflineSnapshot(t, cfg.FlagSpecVersion)
		boot, err := bootOffline(logger, cfg)
		if err != nil {
			t.Fatalf("expected a boot from the snapshot file, got %v", err)
		}
		t.Cleanup(func() { _ = boot.dbInstance.Discard() })
		assert.Equal(t, BootSourceSnapshotFile, boot.source)
	})
}

func TestOfflineRefusedBootLeavesNoSnapshotTempFile(t *testing.T) {
	logger := logging.NewLogger(nil)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	t.Run("redis unreachable refusal leaves no temp file", func(t *testing.T) {
		dir := t.TempDir()
		fp := seedOfflineRedis(t, "tmpcleanredisdown")
		cfg := offlineRedisCfg(t, "tmpcleanredisdown", fp)
		cfg.Storage.Redis.Connection.Port = int(freeTCPPort(t))
		cfg.Initialization.Snapshot = writeUnfetchedSegmentOfflineSnapshot(t, cfg.FlagSpecVersion)
		boot, err := bootOffline(logger, cfg)
		if boot != nil && boot.dbInstance != nil {
			t.Cleanup(func() { _ = boot.dbInstance.Discard() })
		}
		assertInvalidConfiguration(t, err)
		assert.Empty(t, leftoverSnapshotTempFiles(t, tmp))
		assert.Empty(t, leftoverSnapshotTempFiles(t, dir))
	})

	t.Run("snapshot refused as ineligible leaves no temp file", func(t *testing.T) {
		cfg := redisStateTestConfig(t)
		cfg.Apikey = ""
		cfg.Offline = true
		cfg.Storage.Redis.Enabled = false
		cfg.Initialization.Snapshot = writeOfflineBoltSnapshotWith(t, cfg.FlagSpecVersion, func(t *testing.T, db persistent.DBWrapper) {
			persistent.NewSplitChangesCollection(db, logger).Update([]dtos.SplitDTO{bootSourceFlagS1(10)}, nil, 10)
			bootSourceRestoreS1(t, db, persistent.SegmentChangesItem{
				Name: "s1", ExactCursorPresent: true, ExactCursor: 30,
				FloorPresent: true, Floor: 5, FloorOrigin: persistent.SegmentFloorOriginRebuild,
				RebuildGeneration: 1, RebuildDigest: "", RebuildTill: 5,
			})
		})
		boot, err := bootOffline(logger, cfg)
		if boot != nil && boot.dbInstance != nil {
			t.Cleanup(func() { _ = boot.dbInstance.Discard() })
		}
		if err == nil {
			t.Fatalf("expected the ineligible snapshot to be refused")
		}
		assert.Empty(t, leftoverSnapshotTempFiles(t, tmp))
	})
}

func TestOfflineCorruptSnapshotWithoutUsableRedisIsInvalidConfiguration(t *testing.T) {
	logger := logging.NewLogger(nil)

	t.Run("redis absent gives invalid configuration without a temp file", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("TMPDIR", tmp)
		cfg := redisStateTestConfig(t)
		cfg.Apikey = ""
		cfg.Offline = true
		cfg.Storage.Redis.Enabled = false
		cfg.Initialization.Snapshot = writeCorruptOfflineSnapshot(t, cfg.FlagSpecVersion)
		boot, err := bootOffline(logger, cfg)
		if boot != nil && boot.dbInstance != nil {
			t.Cleanup(func() { _ = boot.dbInstance.Discard() })
		}
		assertInvalidConfiguration(t, err)
		assert.Empty(t, leftoverSnapshotTempFiles(t, tmp))
	})

	t.Run("redis refused gives invalid configuration without a temp file", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("TMPDIR", tmp)
		fp := seedOfflineRedis(t, "corruptredisdown")
		cfg := offlineRedisCfg(t, "corruptredisdown", fp)
		cfg.Storage.Redis.Connection.Port = int(freeTCPPort(t))
		cfg.Initialization.Snapshot = writeCorruptOfflineSnapshot(t, cfg.FlagSpecVersion)
		boot, err := bootOffline(logger, cfg)
		if boot != nil && boot.dbInstance != nil {
			t.Cleanup(func() { _ = boot.dbInstance.Discard() })
		}
		assertInvalidConfiguration(t, err)
		assert.Empty(t, leftoverSnapshotTempFiles(t, tmp))
	})
}
