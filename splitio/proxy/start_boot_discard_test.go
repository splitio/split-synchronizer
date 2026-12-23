package proxy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	config "github.com/splitio/go-split-commons/v10/conf"
	"github.com/splitio/go-split-commons/v10/dtos"
	commonsredis "github.com/splitio/go-split-commons/v10/storage/redis"
	"github.com/splitio/go-toolkit/v5/logging"

	"github.com/splitio/split-synchronizer/v5/splitio/common"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"
	"github.com/splitio/split-synchronizer/v5/splitio/util"
)

// discardSegmentsFlag references segA and segB, so the Redis boot restores both segments.
func discardSegmentsFlag() dtos.SplitDTO {
	return dtos.SplitDTO{
		Name:             "discardSegFlag",
		Status:           "ACTIVE",
		ChangeNumber:     5,
		TrafficTypeName:  "user",
		DefaultTreatment: "off",
		Conditions: []dtos.ConditionDTO{{
			ConditionType: "ROLLOUT",
			MatcherGroup: dtos.MatcherGroupDTO{
				Combiner: "AND",
				Matchers: []dtos.MatcherDTO{
					{MatcherType: "IN_SEGMENT", UserDefinedSegment: &dtos.UserDefinedSegmentMatcherDataDTO{SegmentName: "segA"}},
					{MatcherType: "IN_SEGMENT", UserDefinedSegment: &dtos.UserDefinedSegmentMatcherDataDTO{SegmentName: "segB"}},
				},
			},
			Partitions: []dtos.PartitionDTO{{Treatment: "on", Size: 100}},
		}},
	}
}

// discardSeedFlagAndSegments writes flag discardSegFlag (cn 5) and segments segA and segB (keys k1, k2, cn 5) to Redis.
func discardSeedFlagAndSegments(t *testing.T, cfg *pconf.Main) {
	t.Helper()

	logger := logging.NewLogger(nil)
	redisCfg := &config.RedisConfig{
		Host:     "localhost",
		Port:     6379,
		Database: 0,
		Network:  "tcp",
		Prefix:   cfg.Storage.Redis.Connection.Prefix,
	}
	wclient, err := commonsredis.NewRedisClient(redisCfg, logger)
	if err != nil {
		t.Fatalf("redis client: %v", err)
	}
	keys, err := redisstate.NewKeys(wclient.Prefix(), cfg.Apikey, cfg.Storage.Redis.Namespace)
	if err != nil {
		t.Fatalf("redis keys: %v", err)
	}
	fingerprint := util.ConfigFingerprint(cfg.Apikey, cfg.FlagSpecVersion, cfg.FlagSetsFilter)
	opts, release := seedLease(t, redisCfg, keys, fingerprint)
	defer release()

	w, err := redisstate.NewWriter(wclient, keys, fingerprint, opts, logger)
	if err != nil {
		t.Fatalf("writer: %v", err)
	}
	if err := w.Start(nil); err != nil {
		t.Fatalf("writer start: %v", err)
	}
	w.PutFlags([]dtos.SplitDTO{discardSegmentsFlag()}, nil, 5)
	w.PutSegment("segA", []string{"k1", "k2"}, nil, 5)
	w.PutSegment("segB", []string{"k1", "k2"}, nil, 5)

	deadline := time.Now().Add(30 * time.Second)
	for w.Status().PendingChanges > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("writer did not drain pending changes within 30s")
		}
		time.Sleep(20 * time.Millisecond)
	}
	w.Stop()
}

// discardFailSegmentClient fails the ZCard and ZScan reads of one segment key with a terminal error.
// It embeds the counting client, so Close calls are still counted.
type discardFailSegmentClient struct {
	bootCloseCounter
	failKey string
}

func (f *discardFailSegmentClient) ZCard(ctx context.Context, key string) (int64, error) {
	if key == f.failKey {
		return 0, errors.New("ERR injected")
	}
	return f.bootCloseCounter.ZCard(ctx, key)
}

func (f *discardFailSegmentClient) ZScan(ctx context.Context, key string, cursor uint64, count int64) ([]string, uint64, error) {
	if key == f.failKey {
		return nil, 0, errors.New("ERR injected")
	}
	return f.bootCloseCounter.ZScan(ctx, key, cursor, count)
}

// TestStartBootDiscardsPrivateCandidateAfterSiblingReadFailure runs the real start() path. The Redis boot reads
// segA and then fails on segB, so the private Bolt candidate must be discarded and its temp file removed. The
// cold fallback fails because the cloud answers HTTP 500, so start exits with ExitTaskInitialization. Every
// splitChanges request must carry since=-1, so the discarded candidate's flag cursor never reaches the cold sync.
// The snapshot-boot variant is not covered here: a snapshot boot does not reach this path in-process.
func TestStartBootDiscardsPrivateCandidateAfterSiblingReadFailure(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)

	var mu sync.Mutex
	var sinces []string
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/splitChanges") {
			mu.Lock()
			sinces = append(sinces, r.URL.Query().Get("since"))
			mu.Unlock()
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(cloud.Close)

	cfg := startTestConfig(t, cloud.URL, startTestPrefix(t))
	discardSeedFlagAndSegments(t, cfg)

	keys, err := redisstate.NewKeys(cfg.Storage.Redis.Connection.Prefix, cfg.Apikey, cfg.Storage.Redis.Namespace)
	if err != nil {
		t.Fatalf("NewKeys: %v", err)
	}
	failKey := keys.SegmentActive("segB")

	var closes atomic.Int32
	orig := newBootReadClient
	newBootReadClient = func(c *pconf.Main) (bootReadClient, error) {
		client, err := orig(c)
		if err != nil {
			return nil, err
		}
		return &discardFailSegmentClient{
			bootCloseCounter: bootCloseCounter{bootReadClient: client, closes: &closes},
			failKey:          failKey,
		}, nil
	}
	t.Cleanup(func() { newBootReadClient = orig })

	logger := &startTestLogger{}
	assertStartExit(t, start(logger, cfg), common.ExitTaskInitialization, logger)

	mu.Lock()
	recorded := append([]string(nil), sinces...)
	mu.Unlock()
	if len(recorded) == 0 {
		t.Errorf("cloud received no splitChanges request\nlogs:\n%s", logger.dump())
	}
	for _, since := range recorded {
		if since != "-1" {
			t.Errorf("splitChanges since = %q, want -1: a discarded Redis candidate cursor must not reach the cold sync\nall since values: %v", since, recorded)
		}
	}
	if got := closes.Load(); got != 1 {
		t.Errorf("boot read client Close count = %d, want 1\nlogs:\n%s", got, logger.dump())
	}
	if logger.has("source=redis") {
		t.Errorf("redis boot must not succeed after a sibling read failure\nlogs:\n%s", logger.dump())
	}
	if leftover := regularFilesIn(t, tmpDir); len(leftover) != 0 {
		t.Errorf("TMPDIR must hold no regular files after start, found %d: %v\nlogs:\n%s", len(leftover), leftover, logger.dump())
	}
}
