package redisstate

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
)

func TestSetPendingSegmentRebuildsNameCountLimit(t *testing.T) {
	all := make([]string, 101)
	for i := range all {
		all[i] = fmt.Sprintf("seg-%03d", i)
	}

	h := &BootReportHolder{}
	h.SetPendingSegmentRebuilds(all[:100])
	r := h.BootReport()
	assert.Equal(t, all[:100], r.PendingSegmentRebuilds)
	assert.Equal(t, 100, r.PendingSegmentRebuildCount)

	reversed := make([]string, len(all))
	for i := range all {
		reversed[len(all)-1-i] = all[i]
	}
	h.SetPendingSegmentRebuilds(reversed)
	r = h.BootReport()
	assert.Len(t, r.PendingSegmentRebuilds, 100)
	assert.Equal(t, all[:100], r.PendingSegmentRebuilds)
	assert.NotContains(t, r.PendingSegmentRebuilds, "seg-100")
	assert.Equal(t, 101, r.PendingSegmentRebuildCount)
}

func TestSetPendingSegmentRebuildsNameByteLimit(t *testing.T) {
	exact := strings.Repeat("a", 256)
	exceed := strings.Repeat("a", 257)
	accent := strings.Repeat("\u00e9", 200) // 400 bytes, every rune is 2 bytes, byte 253 splits a rune

	h := &BootReportHolder{}
	h.SetPendingSegmentRebuilds([]string{exact, exceed, accent})
	r := h.BootReport()

	assert.Len(t, r.PendingSegmentRebuilds, 3)
	assert.Equal(t, 3, r.PendingSegmentRebuildCount)
	assert.Contains(t, r.PendingSegmentRebuilds, exact)
	assert.Contains(t, r.PendingSegmentRebuilds, strings.Repeat("a", 253)+"...")
	assert.Contains(t, r.PendingSegmentRebuilds, strings.Repeat("\u00e9", 126)+"...")
	for _, name := range r.PendingSegmentRebuilds {
		assert.True(t, utf8.ValidString(name), "name %q is not valid UTF-8", name)
		assert.LessOrEqual(t, len(name), 256)
	}
	for _, name := range r.PendingSegmentRebuilds {
		if strings.HasPrefix(name, "\u00e9") {
			assert.Len(t, name, 255)
		}
	}
}

func TestSetPendingSegmentRebuildsInvalidUTF8Replaced(t *testing.T) {
	h := &BootReportHolder{}
	h.SetPendingSegmentRebuilds([]string{"ok\xffname"})
	r := h.BootReport()

	assert.Equal(t, []string{"ok\uFFFDname"}, r.PendingSegmentRebuilds)
	assert.True(t, utf8.ValidString(r.PendingSegmentRebuilds[0]))
}

func TestSetPendingSegmentRebuildsReplacesPreviousStatus(t *testing.T) {
	h := &BootReportHolder{}
	h.SetPendingSegmentRebuilds([]string{"a", "b", "c"})
	assert.Equal(t, 3, h.BootReport().PendingSegmentRebuildCount)

	h.SetPendingSegmentRebuilds([]string{"z"})
	r := h.BootReport()
	assert.Equal(t, []string{"z"}, r.PendingSegmentRebuilds)
	assert.Equal(t, 1, r.PendingSegmentRebuildCount)

	h.SetPendingSegmentRebuilds(nil)
	r = h.BootReport()
	assert.Empty(t, r.PendingSegmentRebuilds)
	assert.Equal(t, 0, r.PendingSegmentRebuildCount)
}

func TestBootReportSetKeepsPendingStatus(t *testing.T) {
	h := &BootReportHolder{}
	h.SetPendingSegmentRebuilds([]string{"a", "b"})
	h.MarkInitialSyncComplete()

	h.Set(BootReport{Source: "redis", Reason: "test"})
	r := h.BootReport()

	assert.Equal(t, "redis", r.Source)
	assert.True(t, r.InitialSyncComplete)
	assert.Equal(t, []string{"a", "b"}, r.PendingSegmentRebuilds)
	assert.Equal(t, 2, r.PendingSegmentRebuildCount)
}
