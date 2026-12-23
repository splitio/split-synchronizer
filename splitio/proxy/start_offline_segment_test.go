package proxy

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/splitio/split-synchronizer/v5/splitio/util"
)

// TestOfflineRedisSelectedSegmentExactCursorNoFloorLocalBelowR starts a real offline boot from Redis with a segment whose
// committed cursor R is 5. The restored record must keep the exact cursor R and must not carry a floor, because offline
// boots have no upstream. A ChangesSince below R must be served locally without any upstream call.
func TestOfflineRedisSelectedSegmentExactCursorNoFloorLocalBelowR(t *testing.T) {
	var upstreamHits atomic.Int32
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(cloud.Close)
	t.Setenv("SPLIT_PROXY_SDK_URL", cloud.URL)

	seed := redisStateTestConfig(t)
	seed.Storage.Redis.Namespace = "offlinesegexact"
	startSeedFlagAndSegment(t, seed)
	fp := util.ConfigFingerprint(seed.Apikey, seed.FlagSpecVersion, seed.FlagSetsFilter)

	logger := logging.NewLogger(nil)
	boot, err := bootOffline(logger, offlineRedisCfg(t, "offlinesegexact", fp))
	if err != nil {
		t.Fatalf("expected an offline boot from redis, got %v", err)
	}
	t.Cleanup(func() { _ = boot.dbInstance.Discard() })

	if boot.source != BootSourceRedis {
		t.Fatalf("expected redis boot source, got %v", boot.source)
	}

	item, err := persistent.NewSegmentChangesCollection(boot.dbInstance, logger).Fetch("segA")
	if err != nil {
		t.Fatalf("fetch restored segA record: %v", err)
	}
	if !item.ExactCursorPresent || item.ExactCursor != 5 {
		t.Fatalf("expected exact cursor 5 present, got present=%v cursor=%d", item.ExactCursorPresent, item.ExactCursor)
	}
	if item.FloorPresent {
		t.Fatalf("expected no restored floor for an offline boot, got floor=%d origin=%v", item.Floor, item.FloorOrigin)
	}

	res, err := boot.segmentStorage.ChangesSince("segA", 2)
	if err != nil {
		t.Fatalf("below-R ChangesSince must be served locally, got %v", err)
	}
	if res.Till != 5 {
		t.Errorf("expected till 5, got %d", res.Till)
	}
	if len(res.Added) != 2 {
		t.Errorf("expected added keys k1 and k2, got %v", res.Added)
	}
	if len(res.Removed) != 0 {
		t.Errorf("expected no removed keys, got %v", res.Removed)
	}
	if hits := upstreamHits.Load(); hits != 0 {
		t.Errorf("expected no upstream calls, got %d", hits)
	}
}
