package redisstate

import (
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

func TestBootReportHolderSetKeepsCompletion(t *testing.T) {
	h := &BootReportHolder{}
	h.MarkInitialSyncComplete()
	h.Set(BootReport{Source: "cold"})
	assert.True(t, h.BootReport().InitialSyncComplete)
}
