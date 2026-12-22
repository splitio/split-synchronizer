package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/splitio/split-synchronizer/v5/splitio/proxy/controllers/middleware"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
)

func TestCellMetricsBoundedLabelsAndCounters(t *testing.T) {
	newMetrics := func(t *testing.T) *CellMetrics {
		t.Helper()
		metrics, err := NewCellMetrics(storage.NewProxyTelemetryFacade(), CellMetricsConfig{
			MaxCells:       2,
			MaxStatusCodes: 4,
		})
		if err != nil {
			t.Fatalf("construct cell metrics: %v", err)
		}
		return metrics
	}

	t.Run("real transitions have exact bounded counters", func(t *testing.T) {
		metrics := newMetrics(t)
		for _, err := range []error{nil, ErrGenerationDeferred, fmt.Errorf("reserve: %w", ErrResourceExhausted), ErrCandidateInFlight, context.Canceled, errors.New("refresh rejected")} {
			if !metrics.RecordRefreshTransition("cell-a", err) {
				t.Fatalf("record refresh %v", err)
			}
		}
		if !metrics.RecordRefreshCursor("cell-a", 1234) {
			t.Fatal("record refresh cursor")
		}
		if metrics.RecordRefreshCursor("cell-a", -1) {
			t.Fatal("accepted negative refresh cursor")
		}
		for _, err := range []error{nil, middleware.ErrAdmissionOverloaded, context.DeadlineExceeded, context.Canceled} {
			if !metrics.RecordAdmissionTransition("cell-a", err) {
				t.Fatalf("record admission %v", err)
			}
		}
		if !metrics.RecordHealthTransition("cell-a", CellBecameHealthy) ||
			!metrics.RecordHealthTransition("cell-a", CellBecameUnhealthy) {
			t.Fatal("record health transitions")
		}
		if metrics.RecordHealthTransition("cell-a", CellHealthTransition(99)) {
			t.Fatal("accepted unknown health transition")
		}
		if CellBecameHealthy.String() != "healthy" || CellBecameUnhealthy.String() != "unhealthy" || CellHealthTransition(99).String() != "unknown" {
			t.Fatal("health transition labels are not fixed")
		}
		for _, age := range []time.Duration{500 * time.Millisecond, time.Second, 10 * time.Second, time.Minute, 2 * time.Minute} {
			if !metrics.RecordPinAge("cell-a", age) {
				t.Fatalf("record pin age %s", age)
			}
		}
		if metrics.RecordPinAge("cell-a", -time.Nanosecond) {
			t.Fatal("accepted negative pin age")
		}
		if !metrics.RecordUncachedPressure("cell-a", 3) ||
			!metrics.RecordScratch("cell-a", 2) ||
			!metrics.RecordOrphans("cell-a", 1) ||
			!metrics.RecordUndrained("cell-a", 4) {
			t.Fatal("record pressure, recovery and undrained counts")
		}
		for name, record := range map[string]func(string, int64) bool{
			"uncached":  metrics.RecordUncachedPressure,
			"scratch":   metrics.RecordScratch,
			"orphans":   metrics.RecordOrphans,
			"undrained": metrics.RecordUndrained,
		} {
			if record("cell-a", -1) || !record("cell-a", 0) {
				t.Errorf("%s count rejected zero or accepted negative", name)
			}
		}
		metrics.RecordPreAuthDrop(errors.New("connection bound"))
		metrics.RecordPreAuthDrop(fmt.Errorf("header read: %w", context.DeadlineExceeded))
		metrics.RecordPreAuthDrop(&net.DNSError{Err: "timeout", Name: "test", IsTimeout: true})
		if !metrics.RecordListenerUndrained(2) || !metrics.RecordListenerUndrained(0) || metrics.RecordListenerUndrained(-1) {
			t.Fatal("listener undrained validation failed")
		}

		want := CellMetricsSnapshot{
			Refresh:          RefreshMetrics{Succeeded: 1, Rejected: 1, Deferred: 3, GenerationCapDeferred: 1},
			Admission:        AdmissionMetrics{Admitted: 1, Rejected: 1, Deferred: 2},
			Health:           HealthMetrics{Healthy: 1, Unhealthy: 1},
			Cursor:           1234,
			PinAgeBuckets:    [4]int64{2, 1, 1, 1},
			UncachedPressure: 3,
			Scratch:          2,
			Orphans:          1,
			Undrained:        4,
		}
		got, ok := metrics.Snapshot("cell-a")
		if !ok || !reflect.DeepEqual(got, want) {
			t.Fatalf("cell-a snapshot = %+v, %v; want %+v", got, ok, want)
		}
		if got := metrics.GlobalSnapshot(); got != (GlobalMetricsSnapshot{PreAuthDrops: 3, PreAuthTimeouts: 2, ListenerUndrained: 2}) {
			t.Errorf("global snapshot = %+v", got)
		}

		if !metrics.RecordRefreshTransition("cell-b", ErrGenerationDeferred) || !metrics.RecordUncachedPressure("cell-b", 1) {
			t.Fatal("record peer cell")
		}
		if got := metrics.CellReferences(); !reflect.DeepEqual(got, []string{"cell-a", "cell-b"}) {
			t.Errorf("metric labels = %v", got)
		}
		peer, _ := metrics.Snapshot("cell-b")
		if peer.Refresh.GenerationCapDeferred != 1 || peer.UncachedPressure != 1 || peer.Refresh.Succeeded != 0 || peer.Undrained != 0 {
			t.Errorf("peer metrics aliased cell-a: %+v", peer)
		}
		if metrics.RecordRefreshTransition("raw-credential", nil) {
			t.Fatal("exceeded fixed cell cardinality")
		}
		if got := metrics.CellReferences(); !reflect.DeepEqual(got, []string{"cell-a", "cell-b"}) {
			t.Errorf("unexpected identity label: %v", got)
		}
		if !metrics.RemoveCell("cell-a") {
			t.Fatal("clean cell-a")
		}
		if _, ok := metrics.Snapshot("cell-a"); ok {
			t.Error("cell-a survived exact cleanup")
		}
		if got := metrics.GlobalSnapshot(); got != (GlobalMetricsSnapshot{PreAuthDrops: 3, PreAuthTimeouts: 2, ListenerUndrained: 2}) {
			t.Errorf("cell cleanup changed global counters: %+v", got)
		}
		if _, err := NewCellMetrics(nil, CellMetricsConfig{MaxCells: 1, MaxStatusCodes: 1}); err == nil {
			t.Error("accepted nil global self-telemetry destination")
		}
	})

	t.Run("concurrent transitions remain independent", func(t *testing.T) {
		metrics := newMetrics(t)
		var wg sync.WaitGroup
		for worker := 0; worker < 8; worker++ {
			cell := "cell-a"
			if worker%2 == 1 {
				cell = "cell-b"
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				for update := 0; update < 100; update++ {
					if !metrics.RecordRefreshTransition(cell, nil) || !metrics.RecordUncachedPressure(cell, 1) {
						t.Errorf("record concurrent metrics for %s", cell)
						return
					}
				}
			}()
		}
		wg.Wait()
		for _, cell := range []string{"cell-a", "cell-b"} {
			snapshot, ok := metrics.Snapshot(cell)
			if !ok || snapshot.Refresh.Succeeded != 400 || snapshot.UncachedPressure != 400 || snapshot.Refresh.Rejected != 0 {
				t.Errorf("%s concurrent snapshot = %+v, %v", cell, snapshot, ok)
			}
		}
	})
}

func TestCellMetricsGlobalSnapshotTimeoutSubset(t *testing.T) {
	metrics := &CellMetrics{}
	start := make(chan struct{})
	done := make(chan struct{})
	violations := make(chan GlobalMetricsSnapshot, 1)
	const readerCount = 4
	readerDone := make([]<-chan struct{}, readerCount)
	var stopOnce sync.Once
	stopReaders := func() {
		stopOnce.Do(func() { close(done) })
	}
	joinReaders := func() bool {
		joined := true
		for _, completed := range readerDone {
			select {
			case <-completed:
			case <-time.After(2 * time.Second):
				joined = false
			}
		}
		return joined
	}
	for reader := 0; reader < readerCount; reader++ {
		completed := make(chan struct{})
		readerDone[reader] = completed
		go func() {
			defer close(completed)
			<-start
			for {
				select {
				case <-done:
					return
				default:
					snapshot := metrics.GlobalSnapshot()
					if snapshot.PreAuthTimeouts > snapshot.PreAuthDrops {
						select {
						case violations <- snapshot:
						default:
						}
						return
					}
				}
			}
		}()
	}
	t.Cleanup(func() {
		stopReaders()
		if !joinReaders() {
			t.Error("global snapshot readers did not finish during cleanup")
		}
	})
	close(start)
	for update := 0; update < 100000; update++ {
		metrics.RecordPreAuthDrop(context.DeadlineExceeded)
	}
	stopReaders()
	if !joinReaders() {
		t.Fatal("global snapshot readers did not finish")
	}
	select {
	case snapshot := <-violations:
		t.Fatalf("timeout count exceeded drop count: %+v", snapshot)
	default:
	}
}
