package redisstate

import (
	"encoding/json"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestBootReportHolderConcurrent(t *testing.T) {
	h := &BootReportHolder{}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(3)
		go func() { defer wg.Done(); h.Set(BootReport{Source: "redis", Flags: 3}) }()
		go func() { defer wg.Done(); h.MarkInitialSyncComplete() }()
		go func() { defer wg.Done(); _ = h.BootReport() }()
	}
	wg.Wait()
	got := h.BootReport()
	assert.Equal(t, "redis", got.Source)
	assert.True(t, got.InitialSyncComplete, "a completion mark is never lost to a later Set")
}

func TestBootReportWireIncludesModeZerosAndUnknowns(t *testing.T) {
	h := &BootReportHolder{}
	h.Set(BootReport{Source: "redis", BootMode: "offline", Flags: 0, RuleBasedSegments: -1, Segments: 0, SkippedSegments: -1})
	raw, err := json.Marshal(h.BootReport())
	assert.NoError(t, err)
	var body map[string]interface{}
	assert.NoError(t, json.Unmarshal(raw, &body))
	assert.Equal(t, "offline", body["bootMode"])
	assert.Equal(t, float64(0), body["flags"])
	assert.Equal(t, float64(-1), body["ruleBasedSegments"])
	assert.Equal(t, float64(-1), body["skippedSegments"])
	assert.Equal(t, false, body["initialSyncComplete"])
	h.MarkInitialSyncComplete()
	assert.True(t, h.BootReport().InitialSyncComplete)
}

func TestBootReportHolderSetKeepsCompletion(t *testing.T) {
	h := &BootReportHolder{}
	h.MarkInitialSyncComplete()
	h.Set(BootReport{Source: "cold"})
	assert.True(t, h.BootReport().InitialSyncComplete)
}
