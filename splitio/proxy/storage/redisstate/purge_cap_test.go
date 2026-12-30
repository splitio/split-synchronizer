package redisstate

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPurgeStopsAtIterationCap(t *testing.T) {
	opts := wtOptions()
	opts.PurgeBatch = 1
	e := newWtEnv(t, opts)
	e.client.purgeFail = func(_ int, _ wtCall) error {
		e.client.mu.Lock()
		defer e.client.mu.Unlock()
		e.client.meta[purgeLastField] = "1"
		return nil
	}

	require.NoError(t, e.w.purge())
	calls := e.client.purgeEvals()
	require.Len(t, calls, 2*maxPurgeIterations)

	targets := [][]string{e.w.keys.FlagScriptKeys(), e.w.keys.RuleBasedSegmentScriptKeys()}
	for i, target := range targets {
		wantKeys := slices.Concat(target, []string{e.w.keys.PurgeLast(), e.w.keys.Lease()})
		group := calls[i*maxPurgeIterations : (i+1)*maxPurgeIterations]
		for _, call := range group {
			assert.Equal(t, PurgeScript, call.script)
			assert.Equal(t, wantKeys, call.keys)
		}
	}

	require.Len(t, e.log.warns, 2)
	for _, warning := range e.log.warns {
		assert.Contains(t, warning, "stopping until the next purge or start")
	}
}
