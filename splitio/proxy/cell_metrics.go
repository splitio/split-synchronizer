package proxy

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"time"

	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
)

const (
	refreshSucceededCounter = iota
	refreshRejectedCounter
	refreshDeferredCounter
	generationCapDeferredCounter
	admissionAdmittedCounter
	admissionRejectedCounter
	admissionDeferredCounter
	healthHealthyCounter
	healthUnhealthyCounter
	pinAgeSecondCounter
	pinAgeTenSecondsCounter
	pinAgeMinuteCounter
	pinAgeOverMinuteCounter
	uncachedPressureCounter
	scratchCounter
	orphanCounter
	undrainedCounter
	cellMetricCounterCount
)

// CellMetricsConfig configures fixed cell and endpoint-status cardinality.
type CellMetricsConfig struct {
	// MaxCells is the maximum number of independently attributed cells.
	MaxCells int
	// MaxStatusCodes includes concrete HTTP statuses and one overflow label.
	MaxStatusCodes int
}

// CellMetrics owns bounded per-cell transition counters and one global
// self-telemetry destination. The embedded registry also makes CellMetrics a
// drop-in ProxyEndpointTelemetry value for later startup wiring. Global
// pre-auth and listener counters have no cell labels. No goroutines are started.
type CellMetrics struct {
	*storage.CellTelemetryRegistry
	preAuthDrops      atomic.Int64
	preAuthTimeouts   atomic.Int64
	listenerUndrained atomic.Int64
}

// NewCellMetrics constructs the production attributed-telemetry API with fixed
// counter and pin-age buckets. Later S09/S23 wiring supplies real transitions.
func NewCellMetrics(global storage.ProxyEndpointTelemetry, config CellMetricsConfig) (*CellMetrics, error) {
	registry, err := storage.NewCellTelemetryRegistry(global, storage.CellTelemetryRegistryConfig{
		MaxCells:       config.MaxCells,
		MaxStatusCodes: config.MaxStatusCodes,
		CounterCount:   cellMetricCounterCount,
	})
	if err != nil {
		return nil, err
	}
	return &CellMetrics{CellTelemetryRegistry: registry}, nil
}

// CellHealthTransition identifies a real observed health edge, not a poll of
// unchanged state. No free-form health message becomes a metric label.
type CellHealthTransition int

const (
	// CellBecameHealthy records a transition into healthy state.
	CellBecameHealthy CellHealthTransition = iota + 1
	// CellBecameUnhealthy records a transition into unhealthy state.
	CellBecameUnhealthy
)

// String returns the bounded transition label.
func (t CellHealthTransition) String() string {
	switch t {
	case CellBecameHealthy:
		return "healthy"
	case CellBecameUnhealthy:
		return "unhealthy"
	default:
		return "unknown"
	}
}

// RefreshMetrics contains mutually exclusive refresh outcomes. Total refresh
// attempts are the sum of all four fields; there is no duplicate total counter.
type RefreshMetrics struct {
	// Succeeded counts completed refreshes.
	Succeeded int64
	// Rejected counts terminal refresh failures.
	Rejected int64
	// Deferred counts transient resource, candidate and context deferrals.
	Deferred int64
	// GenerationCapDeferred counts ErrGenerationDeferred separately.
	GenerationCapDeferred int64
}

// AdmissionMetrics contains mutually exclusive admission outcomes.
type AdmissionMetrics struct {
	// Admitted counts acquired admission.
	Admitted int64
	// Rejected counts refused admission, including capacity overload.
	Rejected int64
	// Deferred counts context cancellation and deadline outcomes.
	Deferred int64
}

// HealthMetrics counts real healthy and unhealthy transition edges.
type HealthMetrics struct {
	// Healthy counts CellBecameHealthy inputs.
	Healthy int64
	// Unhealthy counts CellBecameUnhealthy inputs.
	Unhealthy int64
}

// CellMetricsSnapshot is a detached fixed-schema counter snapshot. Cell
// identity is supplied by the lookup key, never copied into a free-form label.
type CellMetricsSnapshot struct {
	// Refresh contains exact refresh outcome counts.
	Refresh RefreshMetrics
	// Admission contains exact admission outcome counts.
	Admission AdmissionMetrics
	// Health contains exact health-edge counts.
	Health HealthMetrics
	// Cursor is the latest observed complete refresh cursor.
	Cursor int64
	// PinAgeBuckets counts ages <=1s, <=10s, <=1m and >1m respectively.
	PinAgeBuckets [4]int64
	// UncachedPressure counts reported uncached pressure units.
	UncachedPressure int64
	// Scratch counts reported scratch artifacts.
	Scratch int64
	// Orphans counts reported orphan artifacts.
	Orphans int64
	// Undrained counts accepted work without a terminal outcome.
	Undrained int64
}

// GlobalMetricsSnapshot contains process-level outcomes that have no honest
// resolved-cell attribution.
type GlobalMetricsSnapshot struct {
	// PreAuthDrops counts all pre-auth drop inputs.
	PreAuthDrops int64
	// PreAuthTimeouts counts the subset classified by context or net.Error.
	PreAuthTimeouts int64
	// ListenerUndrained counts submitted listener bulks without an outcome.
	ListenerUndrained int64
}

// RecordRefreshTransition records exactly one outcome from a real refresh
// result. Error contents are inspected only for stable identity classification.
func (m *CellMetrics) RecordRefreshTransition(reference string, err error) bool {
	counter := refreshSucceededCounter
	switch {
	case err == nil:
	case errors.Is(err, ErrGenerationDeferred):
		counter = generationCapDeferredCounter
	case errors.Is(err, ErrResourceExhausted), errors.Is(err, ErrCandidateInFlight),
		errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		counter = refreshDeferredCounter
	default:
		counter = refreshRejectedCounter
	}
	return m.AddCounter(reference, counter, 1)
}

// RecordRefreshCursor records the latest complete non-negative refresh cursor.
func (m *CellMetrics) RecordRefreshCursor(reference string, cursor int64) bool {
	return m.SetCursor(reference, cursor)
}

// RecordAdmissionTransition records exactly one real admission outcome.
func (m *CellMetrics) RecordAdmissionTransition(reference string, err error) bool {
	counter := admissionAdmittedCounter
	switch {
	case err == nil:
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		counter = admissionDeferredCounter
	default:
		counter = admissionRejectedCounter
	}
	return m.AddCounter(reference, counter, 1)
}

// RecordHealthTransition records one validated health edge.
func (m *CellMetrics) RecordHealthTransition(reference string, transition CellHealthTransition) bool {
	switch transition {
	case CellBecameHealthy:
		return m.AddCounter(reference, healthHealthyCounter, 1)
	case CellBecameUnhealthy:
		return m.AddCounter(reference, healthUnhealthyCounter, 1)
	default:
		return false
	}
}

// RecordPinAge records one age in a fixed four-bucket distribution. Negative
// ages are rejected and never become labels.
func (m *CellMetrics) RecordPinAge(reference string, age time.Duration) bool {
	if age < 0 {
		return false
	}
	counter := pinAgeOverMinuteCounter
	switch {
	case age <= time.Second:
		counter = pinAgeSecondCounter
	case age <= 10*time.Second:
		counter = pinAgeTenSecondsCounter
	case age <= time.Minute:
		counter = pinAgeMinuteCounter
	}
	return m.AddCounter(reference, counter, 1)
}

// RecordUncachedPressure adds real non-negative uncached pressure units.
func (m *CellMetrics) RecordUncachedPressure(reference string, count int64) bool {
	return m.addCount(reference, uncachedPressureCounter, count)
}

// RecordScratch adds real non-negative scratch-artifact counts.
func (m *CellMetrics) RecordScratch(reference string, count int64) bool {
	return m.addCount(reference, scratchCounter, count)
}

// RecordOrphans adds real non-negative orphan-artifact counts.
func (m *CellMetrics) RecordOrphans(reference string, count int64) bool {
	return m.addCount(reference, orphanCounter, count)
}

// RecordUndrained adds real non-negative accepted-but-undrained item counts.
func (m *CellMetrics) RecordUndrained(reference string, count int64) bool {
	return m.addCount(reference, undrainedCounter, count)
}

func (m *CellMetrics) addCount(reference string, counter int, count int64) bool {
	if count < 0 {
		return false
	}
	if count == 0 {
		return true
	}
	return m.AddCounter(reference, counter, count)
}

// RecordPreAuthDrop records a process-level drop and classifies timeout using
// error identity only. Error text and connection identities are never retained.
func (m *CellMetrics) RecordPreAuthDrop(err error) {
	m.preAuthDrops.Add(1)
	var networkError net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &networkError) && networkError.Timeout()) {
		m.preAuthTimeouts.Add(1)
	}
}

// RecordListenerUndrained adds exact process-level listener undrained counts.
func (m *CellMetrics) RecordListenerUndrained(count int64) bool {
	if count < 0 {
		return false
	}
	if count > 0 {
		m.listenerUndrained.Add(count)
	}
	return true
}

// Snapshot returns detached fixed counters for exactly reference.
func (m *CellMetrics) Snapshot(reference string) (CellMetricsSnapshot, bool) {
	counters, ok := m.Counters(reference)
	if !ok {
		return CellMetricsSnapshot{}, false
	}
	cursor, ok := m.Cursor(reference)
	if !ok {
		return CellMetricsSnapshot{}, false
	}
	return CellMetricsSnapshot{
		Refresh: RefreshMetrics{
			Succeeded:             counters[refreshSucceededCounter],
			Rejected:              counters[refreshRejectedCounter],
			Deferred:              counters[refreshDeferredCounter],
			GenerationCapDeferred: counters[generationCapDeferredCounter],
		},
		Admission: AdmissionMetrics{
			Admitted: counters[admissionAdmittedCounter],
			Rejected: counters[admissionRejectedCounter],
			Deferred: counters[admissionDeferredCounter],
		},
		Health: HealthMetrics{
			Healthy:   counters[healthHealthyCounter],
			Unhealthy: counters[healthUnhealthyCounter],
		},
		Cursor: cursor,
		PinAgeBuckets: [4]int64{
			counters[pinAgeSecondCounter],
			counters[pinAgeTenSecondsCounter],
			counters[pinAgeMinuteCounter],
			counters[pinAgeOverMinuteCounter],
		},
		UncachedPressure: counters[uncachedPressureCounter],
		Scratch:          counters[scratchCounter],
		Orphans:          counters[orphanCounter],
		Undrained:        counters[undrainedCounter],
	}, true
}

// GlobalSnapshot returns a consistent final view of process-level counters.
func (m *CellMetrics) GlobalSnapshot() GlobalMetricsSnapshot {
	return GlobalMetricsSnapshot{
		PreAuthDrops:      m.preAuthDrops.Load(),
		PreAuthTimeouts:   m.preAuthTimeouts.Load(),
		ListenerUndrained: m.listenerUndrained.Load(),
	}
}

var _ storage.ProxyEndpointTelemetry = (*CellMetrics)(nil)
var _ storage.CellEndpointTelemetry = (*CellMetrics)(nil)
