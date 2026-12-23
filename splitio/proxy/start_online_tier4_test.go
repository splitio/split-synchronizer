package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/splitio/go-split-commons/v10/dtos"
)

func TestStartOnlineTier4RedisSelectedNoReopen(t *testing.T) {
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}

	var callsMu sync.Mutex
	var segmentCalls []string
	splitsHit := make(chan struct{}, 1)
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
			select {
			case splitsHit <- struct{}{}:
			default:
			}
			<-release
			_, _ = fmt.Fprintf(w, `{"splits":[],"since":%s,"till":%s}`, since, since)
		case strings.Contains(r.URL.Path, "/segmentChanges/segA"):
			callsMu.Lock()
			segmentCalls = append(segmentCalls, since)
			callsMu.Unlock()
			_, _ = fmt.Fprintf(w, `{"name":"segA","added":["cloud-added"],"removed":["cloud-removed"],"since":%s,"till":900}`, since)
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer cloud.Close()
	defer releaseCloud()

	cfg := startTestConfig(t, cloud.URL, startTestPrefix(t))
	cfg.Sync.SegmentRefreshRateMs = 3600000
	cfg.Server.ClientApikeys = []string{startExportGuardSDKKey}
	startSeedFlagAndSegment(t, cfg)

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "redis boot summary: source=redis", 60*time.Second)
	select {
	case <-splitsHit:
	case <-time.After(60 * time.Second):
		t.Fatalf("synchronizer never called /splitChanges\nlogs:\n%s", logger.dump())
	}

	snapshotURL := fmt.Sprintf("http://127.0.0.1:%d/admin/snapshot", cfg.Admin.Port)
	waitForAdminSnapshot(t, snapshotURL, http.StatusServiceUnavailable, startExportGuardRefusedText, 60*time.Second)
	segmentURL := fmt.Sprintf("http://127.0.0.1:%d/api/segmentChanges/segA", cfg.Server.Port)

	for _, since := range []int64{2, -1} {
		encodedSince := strconv.FormatInt(since, 10)
		status, body, err := startGet(segmentURL+"?since="+encodedSince, startExportGuardSDKKey)
		if err != nil || status != http.StatusOK {
			t.Fatalf("since=%d request: status=%d err=%v body=%.200s", since, status, err, body)
		}
		var got dtos.SegmentChangesDTO
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatalf("since=%d response is not JSON: %v body=%.200s", since, err, body)
		}
		want := dtos.SegmentChangesDTO{
			Name: "segA", Since: since, Till: 900,
			Added: []string{"cloud-added"}, Removed: []string{"cloud-removed"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("since=%d response = %#v, want exact upstream DTO %#v", since, got, want)
		}
	}

	status, body, err := startGet(segmentURL+"?since=5", startExportGuardSDKKey)
	if err != nil || status != http.StatusOK {
		t.Fatalf("since=5 request: status=%d err=%v body=%.200s", status, err, body)
	}

	callsMu.Lock()
	gotCalls := append([]string(nil), segmentCalls...)
	callsMu.Unlock()
	if want := []string{"2", "-1"}; !reflect.DeepEqual(gotCalls, want) {
		t.Fatalf("cloud segment calls = %v, want %v; since=5 must be served locally", gotCalls, want)
	}
}
