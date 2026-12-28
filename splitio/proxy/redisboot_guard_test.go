package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWarmBootServesBelowCursorWithCloudDown(t *testing.T) {
	startRequireRedis(t)
	if os.Getenv(parityRoleEnv) == "" {
		prefix := startTestPrefix(t)
		for _, role := range []string{"cold", "warm"} {
			cmd := exec.Command(os.Args[0], "-test.run=^TestWarmBootServesBelowCursorWithCloudDown$", "-test.count=1", "-test.v")
			cmd.Env = append(os.Environ(), parityRoleEnv+"="+role, parityPrefixEnv+"="+prefix)
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), "--- PASS: "+t.Name()) {
				t.Fatalf("%s child failed: %v\n%s", role, err, out)
			}
		}
		return
	}

	role := os.Getenv(parityRoleEnv)
	cloudURL := closedCloudURL(t)
	var cloud *httptest.Server
	if role == "cold" {
		cloud = httptest.NewServer(http.HandlerFunc(parityCloudHandler))
		defer cloud.Close()
		cloudURL = cloud.URL
	}
	cfg := startTestConfig(t, cloudURL, os.Getenv(parityPrefixEnv))
	cfg.FlagSpecVersion = "1.3"
	cfg.Server.ClientApikeys = []string{paritySDKKey}
	cfg.Storage.Redis.WriteBackoffMaxMs = 200

	logger := &startTestLogger{}
	done := startInBackground(logger, cfg)
	if role == "cold" {
		waitForStartLog(t, done, logger, "Synchronizer tasks started", 60*time.Second)
		parityWaitMirrored(t, os.Getenv(parityPrefixEnv), done, logger)
		return
	}
	waitForStartLog(t, done, logger, "Failed to perform initial sync", 60*time.Second)
	if !logger.has("starting from redis state") {
		t.Fatalf("warm child did not boot from Redis\nlogs:\n%s", logger.dump())
	}

	var status int
	var body []byte
	client := &http.Client{Timeout: 2 * time.Second}
	ready := assert.Eventually(t, func() bool {
		req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/api/segmentChanges/startSeg?since=1", cfg.Server.Port), nil)
		if err != nil {
			return false
		}
		req.Header.Set("Authorization", "Bearer "+paritySDKKey)
		resp, err := client.Do(req)
		if err != nil {
			return false
		}
		body, err = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		status = resp.StatusCode
		return err == nil && status == http.StatusOK
	}, 30*time.Second, 50*time.Millisecond)
	require.True(t, ready, "warm boot did not serve the restored segment\nlogs:\n%s", logger.dump())

	var changes struct {
		Added   []string `json:"added"`
		Removed []string `json:"removed"`
		Since   int64    `json:"since"`
		Till    int64    `json:"till"`
	}
	require.NoError(t, json.Unmarshal(body, &changes))
	assert.Equal(t, int64(1), changes.Since)
	assert.Equal(t, int64(10), changes.Till)
	assert.ElementsMatch(t, []string{"alice", "erin", "frank"}, changes.Added)
	assert.Empty(t, changes.Removed)
}
