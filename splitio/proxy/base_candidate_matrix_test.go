package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/splitio/go-split-commons/v10/dtos"
)

const bcmSDKKey = "bcmsdkkey"

type bcmRequest struct {
	path  string
	since int64
}

type bcmCloud struct {
	server   *httptest.Server
	mu       sync.Mutex
	requests []bcmRequest
	hold     chan struct{}
}

func bcmNewCloud(t *testing.T) *bcmCloud {
	t.Helper()
	cloud := &bcmCloud{}
	cloud.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		since := int64(-1)
		if parsed, err := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64); err == nil {
			since = parsed
		}
		cloud.mu.Lock()
		cloud.requests = append(cloud.requests, bcmRequest{path: r.URL.Path, since: since})
		hold := cloud.hold
		cloud.mu.Unlock()

		if r.URL.Path == "/splitChanges" && hold != nil {
			select {
			case <-hold:
			case <-r.Context().Done():
				return
			}
		}

		w.Header().Set("Content-Type", "application/json")
		var payload interface{} = map[string]interface{}{}
		switch r.URL.Path {
		case "/splitChanges":
			splits := []dtos.SplitDTO{}
			if since < 5 {
				splits = append(splits, startSegmentFlag())
			}
			payload = map[string]interface{}{"splits": splits, "since": since, "till": 5}
		case "/segmentChanges/segA":
			added := []string{}
			if since < 5 {
				added = []string{"k1", "k2"}
			}
			payload = map[string]interface{}{"name": "segA", "added": added, "removed": []string{}, "since": since, "till": 5}
		}
		_ = json.NewEncoder(w).Encode(payload)
	}))
	t.Cleanup(cloud.server.Close)
	t.Cleanup(cloud.releaseSplitChanges)
	return cloud
}

func (c *bcmCloud) holdSplitChanges() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hold = make(chan struct{})
}

func (c *bcmCloud) releaseSplitChanges() {
	c.mu.Lock()
	hold := c.hold
	c.hold = nil
	c.mu.Unlock()
	if hold != nil {
		close(hold)
	}
}

func (c *bcmCloud) mark() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.requests)
}

func (c *bcmCloud) countsSince(mark int) map[string]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	counts := make(map[string]int)
	for _, request := range c.requests[mark:] {
		key := fmt.Sprintf("%s?since=%d", request.path, request.since)
		counts[key]++
	}
	return counts
}

type bcmSafeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *bcmSafeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *bcmSafeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type bcmProc struct {
	cmd        *exec.Cmd
	out        *bcmSafeBuffer
	serverPort int
	adminPort  int
}

func bcmStart(t *testing.T, binary, cloudURL, prefix string, extraArgs ...string) *bcmProc {
	t.Helper()
	serverPort := int(freeTCPPort(t))
	adminPort := int(freeTCPPort(t))
	proc := &bcmProc{out: &bcmSafeBuffer{}, serverPort: serverPort, adminPort: adminPort}
	args := []string{
		"--apikey=startTestApikey-0123456789abcdef",
		"--flag-spec-version=1.2",
		"--client-apikeys=" + bcmSDKKey,
		"--server-host=127.0.0.1",
		"--server-port=" + strconv.Itoa(serverPort),
		"--admin-host=127.0.0.1",
		"--admin-port=" + strconv.Itoa(adminPort),
		"--streaming-enabled=false",
		"--redis-state-enabled=true",
		"--redis-state-namespace=startns",
		"--redis-host=localhost",
		"--redis-port=6379",
		"--redis-prefix=" + prefix,
		"--redis-pool=10",
	}
	args = append(args, extraArgs...)
	proc.cmd = exec.Command(binary, args...)
	proc.cmd.Env = append(os.Environ(),
		"SPLIT_PROXY_SDK_URL="+cloudURL,
		"SPLIT_PROXY_EVENTS_URL="+cloudURL,
		"SPLIT_PROXY_AUTH_SERVICE_URL="+cloudURL,
		"SPLIT_PROXY_STREAMING_SERVICE_URL="+cloudURL,
		"SPLIT_PROXY_TELEMETRY_SERVICE_URL="+cloudURL,
	)
	proc.cmd.Stdout = proc.out
	proc.cmd.Stderr = proc.out
	if err := proc.cmd.Start(); err != nil {
		t.Fatalf("start %s: %v\n%s", binary, err, proc.out.String())
	}
	t.Cleanup(func() {
		if proc.cmd.ProcessState == nil {
			_ = proc.cmd.Process.Kill()
			_ = proc.cmd.Wait()
		}
	})
	return proc
}

func (p *bcmProc) stop(t *testing.T) {
	t.Helper()
	if p.cmd.ProcessState != nil {
		return
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	done := make(chan error, 1)
	go func() { done <- p.cmd.Wait() }()
	select {
	case <-done:
		return
	case <-time.After(60 * time.Second):
		_ = p.cmd.Process.Kill()
		<-done
		t.Fatalf("proxy did not stop within 60s\n%s", bcmTail(p.out.String(), 40))
	}
}

func (p *bcmProc) get(t *testing.T, path, key string) (int, []byte) {
	t.Helper()
	url := fmt.Sprintf("http://127.0.0.1:%d%s", p.serverPort, path)
	status, body, err := startGet(url, key)
	if err != nil {
		t.Fatalf("GET %s: %v\n%s", url, err, bcmTail(p.out.String(), 40))
	}
	return status, body
}

func (p *bcmProc) waitServing(t *testing.T) {
	t.Helper()
	flagName := startSegmentFlag().Name
	url := fmt.Sprintf("http://127.0.0.1:%d/api/splitChanges?since=-1", p.serverPort)
	deadline := time.Now().Add(60 * time.Second)
	var status int
	var body []byte
	var err error
	for time.Now().Before(deadline) {
		status, body, err = startGet(url, bcmSDKKey)
		if err == nil && status == http.StatusOK && strings.Contains(string(body), flagName) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("proxy did not serve %s within 60s: status=%d err=%v body=%.200s\n%s",
		flagName, status, err, body, bcmTail(p.out.String(), 40))
}

func bcmAssertServes(t *testing.T, p *bcmProc) {
	t.Helper()
	status, body := p.get(t, "/api/splitChanges?since=-1", bcmSDKKey)
	if status != http.StatusOK {
		t.Fatalf("splitChanges status=%d want 200 body=%.200s", status, body)
	}
	if !strings.Contains(string(body), startSegmentFlag().Name) {
		t.Fatalf("splitChanges does not contain %s: %.200s", startSegmentFlag().Name, body)
	}
	var splits struct {
		Till int64 `json:"till"`
	}
	if err := json.Unmarshal(body, &splits); err != nil {
		t.Fatalf("decode splitChanges: %v", err)
	}
	if splits.Till > 5 {
		t.Fatalf("splitChanges till=%d want <= 5", splits.Till)
	}

	status, body = p.get(t, "/api/segmentChanges/segA?since=-1", bcmSDKKey)
	if status != http.StatusOK {
		t.Fatalf("segmentChanges since=-1 status=%d want 200 body=%.200s", status, body)
	}
	var segment dtos.SegmentChangesDTO
	if err := json.Unmarshal(body, &segment); err != nil {
		t.Fatalf("decode segmentChanges since=-1: %v", err)
	}
	if segment.Till > 5 {
		t.Fatalf("segmentChanges since=-1 till=%d want <= 5", segment.Till)
	}
	remaining := map[string]int{"k1": 1, "k2": 1}
	if len(segment.Added) != len(remaining) {
		t.Fatalf("segmentChanges since=-1 added=%v want [k1 k2]", segment.Added)
	}
	for _, key := range segment.Added {
		if remaining[key] != 1 {
			t.Fatalf("segmentChanges since=-1 added=%v want exactly [k1 k2]", segment.Added)
		}
		remaining[key]--
	}

	status, body = p.get(t, "/api/segmentChanges/segA?since=5", bcmSDKKey)
	if status != http.StatusOK {
		t.Fatalf("segmentChanges since=5 status=%d want 200 body=%.200s", status, body)
	}
	segment = dtos.SegmentChangesDTO{}
	if err := json.Unmarshal(body, &segment); err != nil {
		t.Fatalf("decode segmentChanges since=5: %v", err)
	}
	if segment.Till > 5 || len(segment.Added) != 0 {
		t.Fatalf("segmentChanges since=5 till=%d added=%v want till <= 5 and no added keys", segment.Till, segment.Added)
	}
}

func bcmCleanRedis(t *testing.T, prefix string) {
	t.Helper()
	client := goredis.NewClient(&goredis.Options{Addr: "localhost:6379"})
	defer func() { _ = client.Close() }()
	ctx := context.Background()
	keys, err := client.Keys(ctx, prefix+"*").Result()
	if err != nil {
		t.Fatalf("list Redis keys for %s: %v", prefix, err)
	}
	if len(keys) > 0 {
		if err := client.Del(ctx, keys...).Err(); err != nil {
			t.Fatalf("delete Redis keys for %s: %v", prefix, err)
		}
	}
}

func bcmTail(output string, lineCount int) string {
	lines := strings.Split(strings.TrimRight(output, "\n"), "\n")
	if len(lines) > lineCount {
		lines = lines[len(lines)-lineCount:]
	}
	return strings.Join(lines, "\n")
}

func (p *bcmProc) snapshot() (int, []byte, http.Header, error) {
	url := fmt.Sprintf("http://127.0.0.1:%d/admin/snapshot", p.adminPort)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return 0, nil, nil, err
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, body, resp.Header, err
}

func bcmWaitSnapshot(t *testing.T, p *bcmProc) ([]byte, string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	var status int
	var body []byte
	var header http.Header
	var err error
	for time.Now().Before(deadline) {
		status, body, header, err = p.snapshot()
		if err == nil && status == http.StatusOK {
			return body, header.Get("X-Snapshot-Content-Id")
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("/admin/snapshot did not return 200 within 60s: status=%d err=%v body=%.200s\n%s",
		status, err, body, bcmTail(p.out.String(), 40))
	return nil, ""
}

func TestBaseCandidateUpgradeRollbackIntegration(t *testing.T) {
	baseBinary := os.Getenv("FME23309_BASE_BINARY")
	candidateBinary := os.Getenv("FME23309_CANDIDATE_BINARY")
	baseSHA := os.Getenv("FME23309_BASE_SHA")
	candidateSHA := os.Getenv("FME23309_CANDIDATE_SHA")
	if baseBinary == "" || candidateBinary == "" || baseSHA == "" || candidateSHA == "" {
		t.Skip("UNVERIFIED: FME23309_BASE_BINARY, FME23309_CANDIDATE_BINARY, FME23309_BASE_SHA and FME23309_CANDIDATE_SHA are required")
	}
	t.Logf("base SHA=%s candidate SHA=%s", baseSHA, candidateSHA)
	startRequireRedis(t)

	t.Run("upgrade", func(t *testing.T) {
		prefix := startTestPrefix(t)
		bcmCleanRedis(t, prefix)
		cloud := bcmNewCloud(t)

		baseMark := cloud.mark()
		base := bcmStart(t, baseBinary, cloud.server.URL, prefix)
		base.waitServing(t)
		bcmAssertServes(t, base)
		base.stop(t)
		t.Logf("base cloud request counts: %v", cloud.countsSince(baseMark))

		candidateMark := cloud.mark()
		candidate := bcmStart(t, candidateBinary, cloud.server.URL, prefix)
		candidate.waitServing(t)
		bcmAssertServes(t, candidate)
		if !strings.Contains(candidate.out.String(), "source=redis") {
			t.Fatalf("candidate did not boot from the Redis state the base wrote (cold sync would pass the checks above)\n%s", bcmTail(candidate.out.String(), 40))
		}
		candidate.stop(t)
		t.Logf("candidate cloud request counts: %v", cloud.countsSince(candidateMark))
	})

	t.Run("normal_rollback", func(t *testing.T) {
		prefix := startTestPrefix(t)
		bcmCleanRedis(t, prefix)
		cloud := bcmNewCloud(t)

		candidateMark := cloud.mark()
		candidate := bcmStart(t, candidateBinary, cloud.server.URL, prefix)
		candidate.waitServing(t)
		bcmAssertServes(t, candidate)
		candidate.stop(t)
		t.Logf("candidate cloud request counts: %v", cloud.countsSince(candidateMark))

		baseMark := cloud.mark()
		base := bcmStart(t, baseBinary, cloud.server.URL, prefix)
		base.waitServing(t)
		bcmAssertServes(t, base)
		base.stop(t)
		counts := cloud.countsSince(baseMark)
		if strings.Contains(base.out.String(), "source=redis") {
			if counts["/splitChanges?since=-1"] != 0 {
				t.Fatalf("base restored from Redis but requested a cold split sync: counts=%v\n%s", counts, bcmTail(base.out.String(), 40))
			}
		} else {
			t.Logf("base output did not identify a Redis boot, so restoration cannot be tied to the cold-sync assertion; base cloud request counts: %v", counts)
		}
		t.Logf("base cloud request counts: %v", counts)
	})

	t.Run("pre_sync_export_and_rollback", func(t *testing.T) {
		prefix := startTestPrefix(t)
		bcmCleanRedis(t, prefix)
		cloud := bcmNewCloud(t)

		base := bcmStart(t, baseBinary, cloud.server.URL, prefix)
		base.waitServing(t)
		bcmAssertServes(t, base)
		base.stop(t)

		cloud.holdSplitChanges()
		candidateMark := cloud.mark()
		candidate := bcmStart(t, candidateBinary, cloud.server.URL, prefix)
		snapshotURL := fmt.Sprintf("http://127.0.0.1:%d/admin/snapshot", candidate.adminPort)
		status, body, err := startGet(snapshotURL, "")
		if err != nil {
			t.Fatalf("GET %s while the initial sync is held: %v\n%s", snapshotURL, err, bcmTail(candidate.out.String(), 40))
		}
		if status != http.StatusServiceUnavailable {
			t.Fatalf("GET %s while the initial sync is held returned status=%d want 503 body=%.200s\n%s", snapshotURL, status, body, bcmTail(candidate.out.String(), 40))
		}
		cloud.releaseSplitChanges()
		candidate.waitServing(t)
		bcmAssertServes(t, candidate)
		if !strings.Contains(candidate.out.String(), "source=redis") {
			t.Fatalf("candidate did not boot from the Redis state the base wrote before the held sync\n%s", bcmTail(candidate.out.String(), 40))
		}
		candidate.stop(t)
		t.Logf("candidate cloud request counts: %v", cloud.countsSince(candidateMark))

		rollback := bcmStart(t, baseBinary, cloud.server.URL, prefix)
		rollback.waitServing(t)
		bcmAssertServes(t, rollback)
		if !strings.Contains(rollback.out.String(), "source=redis") {
			t.Fatalf("base rollback did not boot from the Redis state the candidate wrote\n%s", bcmTail(rollback.out.String(), 40))
		}
		rollback.stop(t)
	})

	t.Run("snapshot_rollback", func(t *testing.T) {
		prefixA := startTestPrefix(t)
		bcmCleanRedis(t, prefixA)
		cloud := bcmNewCloud(t)

		candidate := bcmStart(t, candidateBinary, cloud.server.URL, prefixA)
		snapshotBody, _ := bcmWaitSnapshot(t, candidate)
		snapshotPath := filepath.Join(t.TempDir(), "snap")
		if err := os.WriteFile(snapshotPath, snapshotBody, 0o600); err != nil {
			t.Fatalf("write candidate snapshot: %v\n%s", err, bcmTail(candidate.out.String(), 40))
		}
		candidate.stop(t)

		prefixB := startTestPrefix(t)
		bcmCleanRedis(t, prefixB)
		base := bcmStart(t, baseBinary, cloud.server.URL, prefixB, "--snapshot="+snapshotPath)
		base.waitServing(t)
		bcmAssertServes(t, base)
		if !strings.Contains(base.out.String(), "source=snapshotFile") {
			t.Fatalf("base did not log that it loaded the snapshot file\n%s", bcmTail(base.out.String(), 40))
		}
		base.stop(t)
	})

	t.Run("content_id_equal", func(t *testing.T) {
		prefixA := startTestPrefix(t)
		bcmCleanRedis(t, prefixA)
		cloud := bcmNewCloud(t)

		base := bcmStart(t, baseBinary, cloud.server.URL, prefixA)
		_, baseContentID := bcmWaitSnapshot(t, base)
		base.stop(t)
		if baseContentID == "" {
			t.Fatalf("base binary %s did not emit X-Snapshot-Content-Id\n%s", baseBinary, bcmTail(base.out.String(), 40))
		}

		prefixB := startTestPrefix(t)
		bcmCleanRedis(t, prefixB)
		candidate := bcmStart(t, candidateBinary, cloud.server.URL, prefixB)
		_, candidateContentID := bcmWaitSnapshot(t, candidate)
		candidate.stop(t)
		if candidateContentID == "" {
			t.Fatalf("candidate binary %s did not emit X-Snapshot-Content-Id\n%s", candidateBinary, bcmTail(candidate.out.String(), 40))
		}
		if candidateContentID != baseContentID {
			t.Fatalf("snapshot content IDs differ: base=%q candidate=%q\n%s", baseContentID, candidateContentID, bcmTail(candidate.out.String(), 40))
		}
	})

	t.Run("retained_floor_rollback", func(t *testing.T) {
		const message = "UNVERIFIED: rollback after a completed rebuild with a retained floor is recorded separately and is not part of the normal rollback pass claim"
		t.Log(message)
		t.Skip(message)
	})
}
