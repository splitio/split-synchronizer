package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"
)

type onlineRowsHealthBody struct {
	Redis redisstate.BootReport `json:"redis"`
}

func onlineRowsWaitHealth(t *testing.T, url string, pending int, initialSyncComplete bool) (redisstate.BootReport, []byte) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var lastBody []byte
	var lastErr error
	for {
		status, body, err := startGet(url, "")
		lastBody, lastErr = body, err
		if err == nil && status == http.StatusOK {
			var decoded onlineRowsHealthBody
			if err := json.Unmarshal(body, &decoded); err == nil && decoded.Redis.Source == "snapshotFile" &&
				decoded.Redis.PendingSegmentRebuildCount == pending &&
				decoded.Redis.InitialSyncComplete == initialSyncComplete {
				return decoded.Redis, body
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("health did not reach pending=%d initialSyncComplete=%v: status=%d err=%v body=%.300s",
				pending, initialSyncComplete, status, lastErr, lastBody)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestStartOnlinePendingRebuildHealthAndExport(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}

	var segmentCalls atomic.Int32
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseCloud := func() { releaseOnce.Do(func() { close(release) }) }
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		since := r.URL.Query().Get("since")
		if since == "" {
			since = "-1"
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/splitChanges"):
			_, _ = fmt.Fprintf(w, `{"splits":[],"since":%s,"till":%s}`, since, since)
		case strings.Contains(r.URL.Path, "/segmentChanges/segA"):
			if segmentCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			<-release
			_, _ = fmt.Fprintf(w, `{"name":"segA","added":["k1","k2"],"removed":[],"since":%s,"till":5}`, since)
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer cloud.Close()
	defer releaseCloud()

	cfg := startTestConfig(t, cloud.URL, startTestPrefix(t))
	cfg.Sync.SegmentRefreshRateMs = 3600000
	cfg.Initialization.Snapshot = writeStartSnapshotWith(t, cfg, func(db persistent.DBWrapper, logger logging.LoggerInterface) {
		persistent.NewSplitChangesCollection(db, logger).Update([]dtos.SplitDTO{startSegmentFlag()}, nil, 5)
		segments := persistent.NewSegmentChangesCollection(db, logger)
		if err := segments.Restore(persistent.SegmentChangesItem{
			Name: "segA", ExactCursorPresent: true, ExactCursor: 5,
			Keys: map[string]persistent.SegmentKey{
				"k1": {Name: "k1", ChangeNumber: 5},
				"k2": {Name: "k2", ChangeNumber: 5},
			},
		}); err != nil {
			t.Fatalf("restore segment: %v", err)
		}
		if _, err := segments.EnsureSegmentRebuild("segA"); err != nil {
			t.Fatalf("create rebuild marker: %v", err)
		}
	})

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "Failed to perform initial sync", 60*time.Second)

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", cfg.Admin.Port)
	snapshotURL := baseURL + "/admin/snapshot"
	waitForAdminSnapshot(t, snapshotURL, http.StatusServiceUnavailable, startExportGuardRefusedText, 30*time.Second)
	pending, raw := onlineRowsWaitHealth(t, baseURL+"/health/dependencies", 1, false)
	if len(pending.PendingSegmentRebuilds) != 1 || pending.PendingSegmentRebuilds[0] != "segA" {
		t.Fatalf("pending rebuild names = %v, want [segA]", pending.PendingSegmentRebuilds)
	}
	if strings.Contains(string(raw), `"k1"`) || strings.Contains(string(raw), `"k2"`) {
		t.Fatalf("health body leaked segment keys: %.300s", raw)
	}

	releaseCloud()
	cleared, _ := onlineRowsWaitHealth(t, baseURL+"/health/dependencies", 0, true)
	if len(cleared.PendingSegmentRebuilds) != 0 {
		t.Fatalf("pending rebuild names after recovery = %v, want empty", cleared.PendingSegmentRebuilds)
	}
	waitForAdminSnapshot(t, snapshotURL, http.StatusOK, "", 30*time.Second)
}

type onlineRowsExportResult struct {
	status int
	body   []byte
	err    error
}

func onlineRowsExport(url string) onlineRowsExportResult {
	status, body, err := startGet(url, "")
	return onlineRowsExportResult{status: status, body: body, err: err}
}

func onlineRowsExportError(result onlineRowsExportResult) error {
	if result.err != nil {
		return result.err
	}
	switch result.status {
	case http.StatusServiceUnavailable:
		if !strings.Contains(string(result.body), startExportGuardRefusedText) {
			return fmt.Errorf("503 body = %.200s", result.body)
		}
		return nil
	case http.StatusOK:
		if len(result.body) == 0 {
			return fmt.Errorf("200 returned an empty snapshot")
		}
		return nil
	default:
		return fmt.Errorf("status = %d, body = %.200s", result.status, result.body)
	}
}

func TestStartOnlineExportConcurrentCapLift(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}

	var splitCalls atomic.Int32
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseCloud := func() { releaseOnce.Do(func() { close(release) }) }
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		since := r.URL.Query().Get("since")
		if since == "" {
			since = "-1"
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/splitChanges"):
			if splitCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			<-release
			_, _ = fmt.Fprintf(w, `{"splits":[],"since":%s,"till":%s}`, since, since)
		case strings.Contains(r.URL.Path, "/segmentChanges/segA"):
			_, _ = fmt.Fprintf(w, `{"name":"segA","added":[],"removed":[],"since":%s,"till":5}`, since)
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer cloud.Close()
	defer releaseCloud()

	cfg := startTestConfig(t, cloud.URL, startTestPrefix(t))
	startSeedFlagAndSegment(t, cfg)
	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "Failed to perform initial sync", 60*time.Second)

	snapshotURL := fmt.Sprintf("http://127.0.0.1:%d/admin/snapshot", cfg.Admin.Port)
	waitForAdminSnapshot(t, snapshotURL, http.StatusServiceUnavailable, startExportGuardRefusedText, 30*time.Second)

	const workers = 8
	startWorkers := make(chan struct{})
	lift := make(chan struct{})
	first := make(chan onlineRowsExportResult, workers)
	errCh := make(chan error, 1)
	var stop atomic.Bool
	var sawOK atomic.Bool
	var workersDone sync.WaitGroup
	workersDone.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer workersDone.Done()
			<-startWorkers
			first <- onlineRowsExport(snapshotURL)
			<-lift
			for !stop.Load() {
				result := onlineRowsExport(snapshotURL)
				if err := onlineRowsExportError(result); err != nil {
					select {
					case errCh <- err:
					default:
					}
					stop.Store(true)
					return
				}
				if result.status == http.StatusOK {
					sawOK.Store(true)
					stop.Store(true)
					return
				}
				time.Sleep(2 * time.Millisecond)
			}
		}()
	}
	close(startWorkers)
	for i := 0; i < workers; i++ {
		result := <-first
		if err := onlineRowsExportError(result); err != nil {
			t.Fatalf("pre-lift export: %v", err)
		}
		if result.status != http.StatusServiceUnavailable {
			t.Fatalf("pre-lift export status = %d, want 503", result.status)
		}
	}

	close(lift)
	releaseCloud()
	deadline := time.Now().Add(30 * time.Second)
	for !sawOK.Load() && !stop.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	stop.Store(true)
	workersDone.Wait()
	select {
	case err := <-errCh:
		t.Fatalf("concurrent export: %v", err)
	default:
	}
	if !sawOK.Load() {
		t.Fatal("no concurrent export succeeded after the restore caps lifted")
	}
	waitForAdminSnapshot(t, snapshotURL, http.StatusOK, "", 30*time.Second)
}

func onlineRowsDrainRequests(requests <-chan string) {
	for {
		select {
		case <-requests:
		default:
			return
		}
	}
}

func onlineRowsRequestSeen(requests <-chan string, want string) bool {
	seen := false
	for {
		select {
		case got := <-requests:
			seen = seen || got == want
		default:
			return seen
		}
	}
}

func TestStartOnlineExportedFloorRecovery(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}
	exportPath := startExportFixture(t)

	var segmentHits atomic.Int32
	segmentRequests := make(chan string, 128)
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		since := r.URL.Query().Get("since")
		if since == "" {
			since = "-1"
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/splitChanges"):
			_, _ = fmt.Fprintf(w, `{"splits":[],"since":%s,"till":%s}`, since, since)
		case strings.Contains(r.URL.Path, "/segmentChanges/segA"):
			segmentHits.Add(1)
			segmentRequests <- since
			if since == "5" {
				_, _ = fmt.Fprintf(w, `{"name":"segA","added":[],"removed":[],"since":%s,"till":5}`, since)
				return
			}
			_, _ = fmt.Fprintf(w, `{"name":"segA","added":["k1","k2"],"removed":[],"since":%s,"till":5}`, since)
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer cloud.Close()

	cfg := startTestConfig(t, cloud.URL, startTestPrefix(t))
	cfg.Sync.SegmentRefreshRateMs = 3600000
	cfg.Server.ClientApikeys = []string{startExportGuardSDKKey}
	cfg.Initialization.Snapshot = exportPath
	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)
	if !logger.has("redis boot summary: source=snapshotFile") {
		t.Fatal("exported snapshot was not selected for online recovery")
	}

	segmentURL := fmt.Sprintf("http://127.0.0.1:%d/api/segmentChanges/segA", cfg.Server.Port)
	onlineRowsDrainRequests(segmentRequests)
	status, body, err := startGet(segmentURL+"?since=2", startExportGuardSDKKey)
	if err != nil || status != http.StatusOK {
		t.Fatalf("below-floor request: status=%d err=%v body=%.200s", status, err, body)
	}
	if !onlineRowsRequestSeen(segmentRequests, "2") {
		t.Fatal("below-floor request did not reach upstream with since=2")
	}

	onlineRowsDrainRequests(segmentRequests)
	before := segmentHits.Load()
	status, body, err = startGet(segmentURL+"?since=5", startExportGuardSDKKey)
	if err != nil || status != http.StatusOK {
		t.Fatalf("at-floor request: status=%d err=%v body=%.200s", status, err, body)
	}
	if after := segmentHits.Load(); after != before {
		t.Fatalf("at-floor request reached upstream: hits before=%d after=%d", before, after)
	}
}
