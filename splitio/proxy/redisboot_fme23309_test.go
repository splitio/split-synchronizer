package proxy

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/splitio/go-split-commons/v10/dtos"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSkippedRedisSegmentMakesSourceIneligibleForSnapshotFallback(t *testing.T) {
	cfg := bootTestConfig("trusted.snapshot")
	state := redisstate.BootState{
		Status:          redisstate.BootValid,
		Flags:           []dtos.SplitDTO{{Name: "f1", Status: "ACTIVE"}},
		FlagCursor:      10,
		SegmentCount:    0,
		SegmentCursors:  map[string]int64{},
		SkippedSegments: []string{"s1"},
		SkipReasons:     map[string]string{"s1": "torn"},
	}
	decision, err := decideFromState(cfg, &bootTestLogger{}, state)
	require.NoError(t, err)
	assert.Equal(t, BootSourceSnapshotFile, decision.Source)
}

func TestCompareCompleteSources(t *testing.T) {
	base := func() (sourceSummary, sourceSummary) {
		refs := map[string]bool{"a": true, "z": true}
		return sourceSummary{flagCursor: 1000, rbsCursor: 1000, segmentCursors: map[string]int64{"a": 10, "z": 10}, referencedSegments: refs},
			sourceSummary{flagCursor: 1000, rbsCursor: 1000, segmentCursors: map[string]int64{"a": 10, "z": 10}, referencedSegments: refs}
	}
	tests := []struct {
		name   string
		mutate func(*sourceSummary, *sourceSummary)
		want   bool
	}{
		{"redis flag newer", func(r, s *sourceSummary) { r.flagCursor++ }, true},
		{"snapshot flag newer", func(r, s *sourceSummary) { s.flagCursor++ }, false},
		{"redis rbs newer", func(r, s *sourceSummary) { r.rbsCursor++ }, true},
		{"snapshot rbs newer", func(r, s *sourceSummary) { s.rbsCursor++ }, false},
		{"exact tie keeps snapshot", func(r, s *sourceSummary) {}, false},
		{"redis segment newer", func(r, s *sourceSummary) { r.segmentCursors["a"]++ }, true},
		{"mixed segment loss vetoes higher scalars", func(r, s *sourceSummary) {
			r.flagCursor, r.rbsCursor = 1002, 1002
			r.segmentCursors["a"], r.segmentCursors["z"] = 11, 9
		}, false},
		{"reverse mixed segment loss vetoes", func(r, s *sourceSummary) { r.segmentCursors["a"], r.segmentCursors["z"] = 9, 11 }, false},
		{"missing optional is minus one and zero is present", func(r, s *sourceSummary) { delete(r.segmentCursors, "a"); s.segmentCursors["a"] = 0 }, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, s := base()
			tc.mutate(&r, &s)
			got, _ := compareCompleteSources(r, s)
			assert.Equal(t, tc.want, got)
		})
	}

	r, s := base()
	r.segmentCursors["ignored"] = 9999
	got, _ := compareCompleteSources(r, s)
	assert.False(t, got, "unreferenced rows cannot select redis")
	r, s = base()
	r.referencedSegments = map[string]bool{"Z": true, "a": true, "ä": true}
	s.referencedSegments = r.referencedSegments
	r.segmentCursors = map[string]int64{"Z": 1, "a": 2, "ä": 3}
	s.segmentCursors = map[string]int64{"Z": 2, "a": 1, "ä": 4}
	got, reason := compareCompleteSources(r, s)
	assert.False(t, got)
	assert.Contains(t, reason, "segment Z", "bytewise first difference is deterministic")
}

type policyBootClient struct {
	*bootFakeClient
	policy    map[string]string
	policyErr error
	metaCalls int
}

func (c *policyBootClient) ConfigGet(ctx context.Context, _ string) (map[string]string, error) {
	if errors.Is(c.policyErr, context.DeadlineExceeded) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if c.policyErr != nil {
		return nil, c.policyErr
	}
	return c.policy, nil
}

func (c *policyBootClient) HGetAll(ctx context.Context, key string) (map[string]string, error) {
	c.metaCalls++
	return c.bootFakeClient.HGetAll(ctx, key)
}

func TestRedisBootPolicyGate(t *testing.T) {
	for _, tc := range []struct {
		name      string
		policy    map[string]string
		policyErr error
		refused   bool
	}{
		{"allkeys-lru", map[string]string{"maxmemory-policy": "allkeys-lru"}, nil, true},
		{"volatile-ttl", map[string]string{"maxmemory-policy": "volatile-ttl"}, nil, true},
		{"noeviction", map[string]string{"maxmemory-policy": "noeviction"}, nil, false},
		{"empty unknown", map[string]string{}, nil, false},
		{"denied unknown", nil, errors.New("NOPERM"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := bootTestConfig("trusted.snapshot")
			client := &policyBootClient{bootFakeClient: &bootFakeClient{meta: map[string]string{}}, policy: tc.policy, policyErr: tc.policyErr}
			decision, err := resolveRedisBootInto(cfg, &bootTestLogger{}, func(*pconf.Main) (bootReadClient, error) { return client, nil }, nil)
			require.NoError(t, err)
			assert.Equal(t, BootSourceSnapshotFile, decision.Source)
			if tc.refused {
				assert.Zero(t, client.metaCalls, "policy refusal precedes meta and entity reads")
				assert.Equal(t, "redis eviction policy is not noeviction", decision.Reason)
			} else {
				assert.NotZero(t, client.metaCalls, "unknown and safe policies continue to ordinary source selection")
			}
		})
	}
}

func TestRedisBootPolicyProbeIsBounded(t *testing.T) {
	previous := bootPolicyTimeout
	bootPolicyTimeout = 20 * time.Millisecond
	t.Cleanup(func() { bootPolicyTimeout = previous })
	client := &policyBootClient{bootFakeClient: &bootFakeClient{meta: map[string]string{}}, policyErr: context.DeadlineExceeded}
	cfg := bootTestConfig("trusted.snapshot")
	start := time.Now()
	_, err := resolveRedisBootInto(cfg, &bootTestLogger{}, func(*pconf.Main) (bootReadClient, error) { return client, nil }, nil)
	require.NoError(t, err)
	assert.Less(t, time.Since(start), time.Second)
}
