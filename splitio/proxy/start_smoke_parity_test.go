package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"
)

const (
	startSmokeOutEnv    = "SPLIT_PROXY_START_SMOKE_OUT"
	startSmokePrefixEnv = "SPLIT_PROXY_START_SMOKE_PREFIX"
	startSmokeFlagPath  = "/api/splitChanges?s=1.2&since=-1&rbSince=-1"
	startSmokeSegPath   = "/api/segmentChanges/segA?since=-1"
	startSmokeCIDHeader = "X-Snapshot-Content-Id"
)

// startSmokeCloud serves startSegFlag (cn 5, IN_SEGMENT segA) and segA (k1, k2 till 5) to a sync from since -1,
// and empty deltas at since 5, so both cold and warm boots see the same cloud data.
func startSmokeCloud(t *testing.T) *httptest.Server {
	t.Helper()
	flagJSON, err := json.Marshal(startSegmentFlag())
	if err != nil {
		t.Fatalf("marshal flag: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		since := r.URL.Query().Get("since")
		if since == "" {
			since = "-1"
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/splitChanges"):
			if since == "-1" || since == "0" || since == "1" || since == "2" || since == "3" || since == "4" {
				_, _ = fmt.Fprintf(w, `{"splits":[%s],"since":%s,"till":5}`, flagJSON, since)
			} else {
				_, _ = fmt.Fprintf(w, `{"splits":[],"since":%s,"till":%s}`, since, since)
			}
		case strings.Contains(r.URL.Path, "/segmentChanges/segA"):
			if since == "-1" || since == "0" {
				_, _ = fmt.Fprintf(w, `{"name":"segA","added":["k1","k2"],"removed":[],"since":%s,"till":5}`, since)
			} else {
				_, _ = fmt.Fprintf(w, `{"name":"segA","added":[],"removed":[],"since":%s,"till":%s}`, since, since)
			}
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// startSmokeGet performs a GET with optional bearer key and returns status, headers and body.
func startSmokeGet(url, key string) (int, http.Header, []byte, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return 0, nil, nil, err
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, body, err
}

// startSmokeWaitBody polls url until it returns 200 with wantBody inside, then returns status, headers and body.
func startSmokeWaitBody(t *testing.T, url, key, wantBody string, timeout time.Duration) (http.Header, []byte) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		status, hdr, body, err := startSmokeGet(url, key)
		if err == nil && status == http.StatusOK && strings.Contains(string(body), wantBody) {
			return hdr, body
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not return 200 with %q within %s; last status=%d err=%v body=%.200s",
				url, wantBody, timeout, status, err, body)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// startSmokeWaitCursor polls the flag cursor committed in Redis until it equals want.
func startSmokeWaitCursor(t *testing.T, prefix string, want string, timeout time.Duration) string {
	t.Helper()
	keys, err := redisstate.NewKeys(prefix, startSmokeApikey, "startns")
	if err != nil {
		t.Fatalf("redis keys: %v", err)
	}
	raw := goredis.NewClient(&goredis.Options{Addr: "localhost:6379"})
	defer func() { _ = raw.Close() }()
	deadline := time.Now().Add(timeout)
	for {
		got, err := raw.HGet(context.Background(), keys.Meta(), keys.FlagCursorField()).Result()
		if err != nil && err != goredis.Nil {
			t.Fatalf("read flag cursor from redis: %v", err)
		}
		if got == want {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("flag cursor did not reach %q within %s; last=%q", want, timeout, got)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// startSmokeApikey matches the apikey that startTestConfig sets, so the child can compute its Redis keys.
const startSmokeApikey = "startTestApikey-0123456789abcdef"

// startSmokeRunChild runs the named child test in its own process against prefix and writes its records to out.
func startSmokeRunChild(t *testing.T, name, prefix, out string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+name+"$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), startChildEnv+"="+name, startSmokeOutEnv+"="+out, startSmokePrefixEnv+"="+prefix)
	raw, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(raw), "--- PASS: "+name) {
		t.Fatalf("child %s failed: %v\n%s", name, err, raw)
	}
}

// startSmokeChild boots one proxy against the shared prefix, records its SDK and Admin responses under phase, and
// returns so the process exits. It only runs with startSmokeOutEnv set.
func startSmokeChild(t *testing.T, phase string) {
	t.Helper()
	out := os.Getenv(startSmokeOutEnv)
	if out == "" {
		t.Skip("runs only as a child of TestStartColdThenWarmSmokeParity")
	}
	startRequireRedis(t)
	if !isolatedStartTest(t) {
		return
	}
	prefix := os.Getenv(startSmokePrefixEnv)
	if prefix == "" {
		t.Fatalf("%s is not set", startSmokePrefixEnv)
	}

	cloud := startSmokeCloud(t)
	cfg := startTestConfig(t, cloud.URL, prefix)
	cfg.Server.ClientApikeys = []string{startExportGuardSDKKey}

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)

	summary := ""
	logger.mu.Lock()
	for _, m := range logger.msgs {
		if strings.Contains(m, "redis boot summary:") {
			summary = m
		}
	}
	logger.mu.Unlock()
	wantSource := map[string]string{"cold": "source=cold", "warm": "source=redis"}[phase]
	if !strings.Contains(summary, wantSource) {
		t.Fatalf("%s boot: want %q in boot summary, got %q", phase, wantSource, summary)
	}

	base := fmt.Sprintf("http://127.0.0.1:%d", cfg.Server.Port)
	_, flagBody := startSmokeWaitBody(t, base+startSmokeFlagPath, startExportGuardSDKKey, startSegFlagName, 60*time.Second)
	_, segBody := startSmokeWaitBody(t, base+startSmokeSegPath, startExportGuardSDKKey, `"k1"`, 60*time.Second)

	cursor := startSmokeWaitCursor(t, prefix, "5", 60*time.Second)

	adminURL := fmt.Sprintf("http://127.0.0.1:%d/admin/snapshot", cfg.Admin.Port)
	cidHdr, snapBody := startSmokeWaitBody(t, adminURL, "", "", 60*time.Second)

	writes := map[string][]byte{
		phase + "-splitChanges.json":   flagBody,
		phase + "-segmentChanges.json": segBody,
		phase + "-snapshot.bin":        snapBody,
		phase + "-snapshot-cid.txt":    []byte(cidHdr.Get(startSmokeCIDHeader)),
		phase + "-boot.txt":            []byte(summary),
		phase + "-cursor.txt":          []byte(cursor),
	}
	for name, data := range writes {
		if err := os.WriteFile(filepath.Join(out, name), data, 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
}

// startSegFlagName is the name of the flag served by startSmokeCloud.
const startSegFlagName = "startSegFlag"

// TestStartSmokeColdChild is the cold leg of TestStartColdThenWarmSmokeParity. It only runs as its child.
func TestStartSmokeColdChild(t *testing.T) {
	startSmokeChild(t, "cold")
}

// TestStartSmokeWarmChild is the warm leg of TestStartColdThenWarmSmokeParity. It only runs as its child.
func TestStartSmokeWarmChild(t *testing.T) {
	startSmokeChild(t, "warm")
}

type smokeSplitsResp struct {
	Splits []struct {
		Name         string `json:"name"`
		ChangeNumber int64  `json:"changeNumber"`
	} `json:"splits"`
	Till int64 `json:"till"`
}

type smokeSegResp struct {
	Name    string   `json:"name"`
	Added   []string `json:"added"`
	Removed []string `json:"removed"`
	Till    int64    `json:"till"`
}

// TestStartColdThenWarmSmokeParity boots a cold proxy with an empty Redis prefix, then a warm proxy on the same
// prefix, and checks that SDK responses, the Admin snapshot content identity, the boot source and the flag cursor
// agree between the two boots.
func TestStartColdThenWarmSmokeParity(t *testing.T) {
	startRequireRedis(t)
	if os.Getenv(startChildEnv) != "" {
		t.Skip("parent test does not run inside a child process")
	}
	prefix := startTestPrefix(t)
	out := t.TempDir()

	startSmokeRunChild(t, "TestStartSmokeColdChild", prefix, out)
	startSmokeRunChild(t, "TestStartSmokeWarmChild", prefix, out)

	read := func(name string) []byte {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(out, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return b
	}

	var coldFlags, warmFlags smokeSplitsResp
	if err := json.Unmarshal(read("cold-splitChanges.json"), &coldFlags); err != nil {
		t.Fatalf("decode cold splitChanges: %v", err)
	}
	if err := json.Unmarshal(read("warm-splitChanges.json"), &warmFlags); err != nil {
		t.Fatalf("decode warm splitChanges: %v", err)
	}
	flatten := func(r smokeSplitsResp) []string {
		var s []string
		for _, sp := range r.Splits {
			s = append(s, fmt.Sprintf("%s@%d", sp.Name, sp.ChangeNumber))
		}
		sort.Strings(s)
		return s
	}
	if got := flatten(coldFlags); fmt.Sprint(got) != "[startSegFlag@5]" {
		t.Errorf("cold flags: want [startSegFlag@5], got %v", got)
	}
	if fmt.Sprint(flatten(coldFlags)) != fmt.Sprint(flatten(warmFlags)) {
		t.Errorf("flags differ: cold=%v warm=%v", flatten(coldFlags), flatten(warmFlags))
	}
	if coldFlags.Till != warmFlags.Till {
		t.Errorf("flags till differ: cold=%d warm=%d", coldFlags.Till, warmFlags.Till)
	}

	var coldSeg, warmSeg smokeSegResp
	if err := json.Unmarshal(read("cold-segmentChanges.json"), &coldSeg); err != nil {
		t.Fatalf("decode cold segmentChanges: %v", err)
	}
	if err := json.Unmarshal(read("warm-segmentChanges.json"), &warmSeg); err != nil {
		t.Fatalf("decode warm segmentChanges: %v", err)
	}
	for _, s := range []*smokeSegResp{&coldSeg, &warmSeg} {
		sort.Strings(s.Added)
	}
	if fmt.Sprint(coldSeg.Added) != "[k1 k2]" || coldSeg.Name != "segA" || coldSeg.Till != 5 {
		t.Errorf("cold segA: want name=segA added=[k1 k2] till=5, got name=%s added=%v till=%d", coldSeg.Name, coldSeg.Added, coldSeg.Till)
	}
	if coldSeg.Name != warmSeg.Name || fmt.Sprint(coldSeg.Added) != fmt.Sprint(warmSeg.Added) || coldSeg.Till != warmSeg.Till {
		t.Errorf("segment differs: cold=%+v warm=%+v", coldSeg, warmSeg)
	}

	coldCID := string(read("cold-snapshot-cid.txt"))
	warmCID := string(read("warm-snapshot-cid.txt"))
	if coldCID == "" || warmCID == "" {
		t.Fatalf("missing %s header: cold=%q warm=%q", startSmokeCIDHeader, coldCID, warmCID)
	}
	if coldCID != warmCID {
		t.Errorf("snapshot content id differs: cold=%q warm=%q", coldCID, warmCID)
	}

	if got := string(read("cold-boot.txt")); !strings.Contains(got, "source=cold") {
		t.Errorf("cold boot summary: want source=cold, got %q", got)
	}
	if got := string(read("warm-boot.txt")); !strings.Contains(got, "source=redis") {
		t.Errorf("warm boot summary: want source=redis, got %q", got)
	}

	if got := string(read("warm-cursor.txt")); got != "5" {
		t.Errorf("flag cursor after warm boot: want 5, got %q", got)
	}
	if len(read("cold-snapshot.bin")) == 0 || len(read("warm-snapshot.bin")) == 0 {
		t.Errorf("admin snapshot body is empty")
	}
}
