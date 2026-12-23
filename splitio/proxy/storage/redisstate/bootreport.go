package redisstate

import (
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

// BootReport is the outcome of the proxy boot, shown after boot on the admin observability and health routes.
// It carries counts and names of sources only, never keys or payloads.
type BootReport struct {
	Source                     string   `json:"source"`
	Reason                     string   `json:"reason"`
	SkippedSegments            int      `json:"skippedSegments"`
	Flags                      int      `json:"flags"`
	RuleBasedSegments          int      `json:"ruleBasedSegments"` // -1 when the count could not be read
	Segments                   int      `json:"segments"`
	BootDurationMs             int64    `json:"bootDurationMs"` // time to the boot decision and restore, not until the proxy is ready
	InitialSyncComplete        bool     `json:"initialSyncComplete"`
	PendingSegmentRebuilds     []string `json:"pendingSegmentRebuilds,omitempty"`
	PendingSegmentRebuildCount int      `json:"pendingSegmentRebuildCount,omitempty"`
}

// BootReporter is implemented by whatever holds the boot report for the admin handlers.
type BootReporter interface {
	BootReport() BootReport
}

// BootReportHolder keeps the boot report. The boot goroutine sets it and the first sync callback marks the initial
// sync complete, while admin handlers read it, so every access takes the mutex. The zero value reports an empty
// report; use a pointer.
type BootReportHolder struct {
	mu     sync.Mutex // guards report
	report BootReport
}

// Set stores the report, keeping an initial sync completion that was already marked.
func (h *BootReportHolder) Set(r BootReport) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r.InitialSyncComplete = r.InitialSyncComplete || h.report.InitialSyncComplete
	r.PendingSegmentRebuilds = append([]string(nil), h.report.PendingSegmentRebuilds...)
	r.PendingSegmentRebuildCount = h.report.PendingSegmentRebuildCount
	h.report = r
}

// SetPendingSegmentRebuilds replaces the sanitized pending-rebuild status.
func (h *BootReportHolder) SetPendingSegmentRebuilds(names []string) {
	sanitized := make([]string, len(names))
	for i, name := range names {
		sanitized[i] = strings.ToValidUTF8(name, "�")
	}
	sort.Strings(sanitized)
	if len(sanitized) > 100 {
		sanitized = sanitized[:100]
	}
	for i, name := range sanitized {
		if len(name) <= 256 {
			continue
		}
		prefix := name[:253]
		for len(prefix) > 0 && !utf8.ValidString(prefix) {
			prefix = prefix[:len(prefix)-1]
		}
		sanitized[i] = prefix + "..."
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.report.PendingSegmentRebuilds = append([]string(nil), sanitized...)
	h.report.PendingSegmentRebuildCount = len(names)
}

// MarkInitialSyncComplete records that the first sync finished.
func (h *BootReportHolder) MarkInitialSyncComplete() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.report.InitialSyncComplete = true
}

// BootReport returns a copy of the report.
func (h *BootReportHolder) BootReport() BootReport {
	h.mu.Lock()
	defer h.mu.Unlock()
	report := h.report
	report.PendingSegmentRebuilds = append([]string(nil), h.report.PendingSegmentRebuilds...)
	return report
}
