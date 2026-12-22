package proxy

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
)

func feasibleResources() conf.ResourceConfig {
	return conf.ResourceConfig{FetchPermits: 2, MaxCellBytes: 1000, MaxProcessBytes: 4000}
}

func feasibleEnvelope() ResourceEnvelope {
	// live 100, delta 100 (>= live), candidate 120 (>= live + overhead),
	// non-refresh 50. Sum = 370 <= MaxCellBytes 1000.
	return ResourceEnvelope{
		LiveStateBytes:  100,
		MaxDeltaBytes:   100,
		CandidateBytes:  120,
		NonRefreshBytes: 50,
	}
}

func ownerAccountingEnvelope(t *testing.T) ResourceEnvelope {
	t.Helper()
	envelope, err := (resourceComponents{
		liveExclusiveStores: 40,
		liveSharedStores: []sharedStoreBytes{
			{identity: "shared-flags", bytes: 20},
			{identity: "shared-flags", bytes: 20},
		},
		history:           15,
		membership:        25,
		fetchedDelta:      60,
		decodeClone:       40,
		fullCandidate:     80,
		construction:      10,
		tempBolt:          30,
		responses:         10,
		snapshotRestore:   10,
		postConnections:   10,
		nonRefreshReserve: 20,
	}).envelope()
	if err != nil {
		t.Fatalf("component accounting: %v", err)
	}
	want := ResourceEnvelope{LiveStateBytes: 100, MaxDeltaBytes: 100, CandidateBytes: 120, NonRefreshBytes: 50}
	if envelope != want {
		t.Fatalf("component envelope = %+v, want shared store counted once and every owner included: %+v", envelope, want)
	}
	return envelope
}

func TestResourceGovernorBudgets(t *testing.T) {
	t.Run("accepts a feasible envelope", func(t *testing.T) {
		g, err := NewResourceGovernor(feasibleResources(), feasibleEnvelope())
		if err != nil || g == nil {
			t.Fatalf("NewResourceGovernor = %v, %v; want success", g, err)
		}
	})

	t.Run("rejects malformed, negative and overflowing limits before allocation", func(t *testing.T) {
		cases := map[string]func(*conf.ResourceConfig, *ResourceEnvelope){
			"zero cell bytes":     func(r *conf.ResourceConfig, e *ResourceEnvelope) { r.MaxCellBytes = 0 },
			"negative cell bytes": func(r *conf.ResourceConfig, e *ResourceEnvelope) { r.MaxCellBytes = -1 },
			"zero process bytes":  func(r *conf.ResourceConfig, e *ResourceEnvelope) { r.MaxProcessBytes = 0 },
			"negative process":    func(r *conf.ResourceConfig, e *ResourceEnvelope) { r.MaxProcessBytes = -5 },
			"cell above process":  func(r *conf.ResourceConfig, e *ResourceEnvelope) { r.MaxCellBytes = 5000 },
			"negative live":       func(r *conf.ResourceConfig, e *ResourceEnvelope) { e.LiveStateBytes = -1 },
			"negative delta":      func(r *conf.ResourceConfig, e *ResourceEnvelope) { e.MaxDeltaBytes = -1 },
			"negative candidate":  func(r *conf.ResourceConfig, e *ResourceEnvelope) { e.CandidateBytes = -1 },
			"negative nonrefresh": func(r *conf.ResourceConfig, e *ResourceEnvelope) { e.NonRefreshBytes = -1 },
			"delta below envelope": func(r *conf.ResourceConfig, e *ResourceEnvelope) {
				e.MaxDeltaBytes = e.LiveStateBytes - 1
			},
			"candidate below full state": func(r *conf.ResourceConfig, e *ResourceEnvelope) {
				e.CandidateBytes = e.LiveStateBytes - 1
			},
			"delta plus candidate overflow": func(r *conf.ResourceConfig, e *ResourceEnvelope) {
				r.MaxCellBytes = math.MaxInt64
				r.MaxProcessBytes = math.MaxInt64
				e.LiveStateBytes = 0
				e.MaxDeltaBytes = math.MaxInt64
				e.CandidateBytes = 1
				e.NonRefreshBytes = 0
			},
			"enclosing ceiling overflow": func(r *conf.ResourceConfig, e *ResourceEnvelope) {
				r.MaxCellBytes = math.MaxInt64
				r.MaxProcessBytes = math.MaxInt64
				e.LiveStateBytes = 0
				e.MaxDeltaBytes = math.MaxInt64
				e.CandidateBytes = 0
				e.NonRefreshBytes = 1
			},
			"infeasible cell ceiling while base live": func(r *conf.ResourceConfig, e *ResourceEnvelope) {
				r.MaxCellBytes = 300 // live 100 + delta 100 + candidate 120 + nonrefresh 50 = 370
			},
			"infeasible process ceiling while base live": func(r *conf.ResourceConfig, e *ResourceEnvelope) {
				r.MaxProcessBytes = 360 // < 370
			},
		}
		for name, mutate := range cases {
			t.Run(name, func(t *testing.T) {
				r := feasibleResources()
				e := feasibleEnvelope()
				mutate(&r, &e)
				g, err := NewResourceGovernor(r, e)
				if g != nil || err == nil {
					t.Fatalf("NewResourceGovernor = %v, %v; want rejection before allocation", g, err)
				}
			})
		}
	})

	t.Run("no aggregate process permit is introduced", func(t *testing.T) {
		g, err := NewResourceGovernor(feasibleResources(), feasibleEnvelope())
		if err != nil {
			t.Fatalf("NewResourceGovernor: %v", err)
		}
		// Only byte ceilings exist; there is no process-wide concurrency permit.
		if g.ProcessPermitCapacity() != 0 {
			t.Fatalf("ProcessPermitCapacity = %d, want 0 (no aggregate C_process permit)", g.ProcessPermitCapacity())
		}
	})

	t.Run("all required owners fit at the exact enclosing boundary", func(t *testing.T) {
		envelope := ownerAccountingEnvelope(t)
		resources := conf.ResourceConfig{FetchPermits: 2, MaxCellBytes: 370, MaxProcessBytes: 370}
		g, err := NewResourceGovernor(resources, envelope)
		if err != nil || g == nil {
			t.Fatalf("exact 370-byte envelope = %v, %v; want success", g, err)
		}
		for _, ceiling := range []string{"cell", "process"} {
			r := resources
			if ceiling == "cell" {
				r.MaxCellBytes = 369
				r.MaxProcessBytes = 370
			} else {
				r.MaxCellBytes = 369
				r.MaxProcessBytes = 369
			}
			g, err := NewResourceGovernor(r, envelope)
			if g != nil || err == nil {
				t.Fatalf("%s ceiling 369 = %v, %v; want rejection with live base retained", ceiling, g, err)
			}
		}
		conflicting := resourceComponents{liveSharedStores: []sharedStoreBytes{{identity: "shared", bytes: 20}, {identity: "shared", bytes: 21}}}
		if _, err := conflicting.envelope(); err == nil {
			t.Fatal("conflicting byte counts for one shared-store identity must fail")
		}
		overflow := resourceComponents{fetchedDelta: math.MaxInt64, decodeClone: 1}
		if _, err := overflow.envelope(); err == nil {
			t.Fatal("component addition overflow must fail before governor construction")
		}
	})

	t.Run("rejection cannot discard an eligible live base", func(t *testing.T) {
		g := newTestResourceGovernor(t)
		live, err := g.TryReserveDelta(context.Background(), "cell-a", 100)
		if err != nil {
			t.Fatalf("reserve live base: %v", err)
		}
		retained, err := live.Complete(true)
		if err != nil {
			t.Fatalf("retain live base: %v", err)
		}
		invalid := feasibleResources()
		invalid.MaxCellBytes = 1
		if rejected, err := NewResourceGovernor(invalid, feasibleEnvelope()); rejected != nil || err == nil {
			t.Fatalf("invalid successor construction = %v, %v", rejected, err)
		}
		if got := g.CellUsed("cell-a"); got != 100 {
			t.Fatalf("live base after rejection = %d, want 100", got)
		}
		retained.Release()
	})
}

func newTestResourceGovernor(t *testing.T) *ResourceGovernor {
	t.Helper()
	g, err := NewResourceGovernor(feasibleResources(), feasibleEnvelope())
	if err != nil {
		t.Fatalf("NewResourceGovernor: %v", err)
	}
	return g
}

func TestTemporaryWorkReservationsAreBounded(t *testing.T) {
	ctx := context.Background()

	newGovernor := func(t *testing.T) *ResourceGovernor {
		t.Helper()
		g, err := NewResourceGovernor(feasibleResources(), feasibleEnvelope())
		if err != nil {
			t.Fatalf("NewResourceGovernor: %v", err)
		}
		return g
	}

	t.Run("delta and candidate are separate nonblocking try-reservations", func(t *testing.T) {
		g := newGovernor(t)
		delta, err := g.TryReserveDelta(ctx, "cell-a", 100)
		if err != nil {
			t.Fatalf("TryReserveDelta: %v", err)
		}
		candidate, err := g.TryReserveCandidate(ctx, "cell-a", 120)
		if err != nil {
			t.Fatalf("TryReserveCandidate: %v", err)
		}
		if got := g.CellUsed("cell-a"); got != 220 {
			t.Fatalf("CellUsed = %d, want 220", got)
		}
		retained, err := delta.CompleteMeasured(80)
		if err != nil {
			t.Fatalf("CompleteMeasured: %v", err)
		}
		retained.Release()
		if _, err = candidate.Complete(false); err != nil {
			t.Fatalf("Complete(false): %v", err)
		}
		if got := g.CellUsed("cell-a"); got != 0 {
			t.Fatalf("CellUsed after release = %d, want 0", got)
		}
	})

	t.Run("prompt denial retains no denied work", func(t *testing.T) {
		g := newGovernor(t)
		if _, err := g.TryReserveDelta(ctx, "cell-a", 900); err != nil {
			t.Fatalf("initial delta: %v", err)
		}
		start := time.Now()
		_, err := g.TryReserveCandidate(ctx, "cell-a", 500) // 900 + 500 > 1000
		if !errors.Is(err, ErrResourceExhausted) {
			t.Fatalf("TryReserveCandidate error = %v, want ErrResourceExhausted", err)
		}
		if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
			t.Fatalf("denial blocked for %s; try-reserve must be nonblocking", elapsed)
		}
		// Denied candidate must not have retained bytes.
		if got := g.CellUsed("cell-a"); got != 900 {
			t.Fatalf("CellUsed = %d after denial, want 900 (no denied work retained)", got)
		}
	})

	t.Run("one serial candidate per cell", func(t *testing.T) {
		g := newGovernor(t)
		if _, err := g.TryReserveCandidate(ctx, "cell-a", 100); err != nil {
			t.Fatalf("first candidate: %v", err)
		}
		if _, err := g.TryReserveCandidate(ctx, "cell-a", 100); !errors.Is(err, ErrCandidateInFlight) {
			t.Fatalf("second candidate error = %v, want ErrCandidateInFlight", err)
		}
		// A different cell is independent.
		if _, err := g.TryReserveCandidate(ctx, "cell-b", 100); err != nil {
			t.Fatalf("other cell candidate: %v", err)
		}
	})

	t.Run("CompleteMeasured success retains actual and releases unused plus permit once", func(t *testing.T) {
		g := newGovernor(t)
		res, err := g.TryReserveCandidate(ctx, "cell-a", 200)
		if err != nil {
			t.Fatalf("reserve: %v", err)
		}
		retained, err := res.CompleteMeasured(150)
		if err != nil {
			t.Fatalf("CompleteMeasured(150): %v", err)
		}
		// actual 150 retained, unused 50 released, candidate permit released.
		if got := g.CellUsed("cell-a"); got != 150 {
			t.Fatalf("CellUsed = %d, want 150 (actual retained)", got)
		}
		if got := g.process.used(); got != 150 {
			t.Fatalf("process used = %d, want 150", got)
		}
		// Candidate permit freed: a new candidate can start.
		if _, err = g.TryReserveCandidate(ctx, "cell-a", 10); err != nil {
			t.Fatalf("candidate permit not released exactly once: %v", err)
		}
		// Repeated completion is a no-op with no accounting change.
		again, err := res.CompleteMeasured(150)
		if err != nil || again != retained {
			t.Fatalf("repeated CompleteMeasured = %v, %v; want same retained, no-op", again, err)
		}
		if got := g.CellUsed("cell-a"); got != 150+10 {
			t.Fatalf("CellUsed after repeat = %d, want 160 (no double release)", got)
		}
		if got := g.process.used(); got != 160 {
			t.Fatalf("process used after repeat = %d, want 160", got)
		}
		// Retirement releases measured bytes exactly once.
		retained.Release()
		retained.Release()
		if got := g.CellUsed("cell-a"); got != 10 {
			t.Fatalf("CellUsed after retirement = %d, want 10 (measured bytes released once)", got)
		}
		if got := g.process.used(); got != 10 {
			t.Fatalf("process used after retirement = %d, want 10", got)
		}
	})

	t.Run("CompleteMeasured failure releases all actual, unused and permit", func(t *testing.T) {
		g := newGovernor(t)
		res, err := g.TryReserveCandidate(ctx, "cell-a", 200)
		if err != nil {
			t.Fatalf("reserve: %v", err)
		}
		retained, err := res.CompleteMeasured(0) // failure: actual 0
		if err != nil {
			t.Fatalf("CompleteMeasured(0): %v", err)
		}
		if got := g.CellUsed("cell-a"); got != 0 {
			t.Fatalf("CellUsed = %d after failure, want 0", got)
		}
		if got := g.process.used(); got != 0 {
			t.Fatalf("process used after failure = %d, want 0", got)
		}
		retained.Release() // no-op for a zero charge
		if got := g.CellUsed("cell-a"); got != 0 {
			t.Fatalf("CellUsed = %d after zero release, want 0", got)
		}
		if got := g.process.used(); got != 0 {
			t.Fatalf("process used after repeated zero release = %d, want 0", got)
		}
	})

	t.Run("CompleteMeasured enforces 0 <= actual <= reserved", func(t *testing.T) {
		g := newGovernor(t)
		res, err := g.TryReserveDelta(ctx, "cell-a", 100)
		if err != nil {
			t.Fatalf("reserve: %v", err)
		}
		if _, err = res.CompleteMeasured(-1); !errors.Is(err, ErrInvalidMeasuredBytes) {
			t.Fatalf("CompleteMeasured(-1) = %v, want ErrInvalidMeasuredBytes", err)
		}
		if _, err = res.CompleteMeasured(101); !errors.Is(err, ErrInvalidMeasuredBytes) {
			t.Fatalf("CompleteMeasured(101) = %v, want ErrInvalidMeasuredBytes", err)
		}
		// Neither rejection consumed or retained anything.
		if got := g.CellUsed("cell-a"); got != 100 {
			t.Fatalf("CellUsed = %d, want 100 (unchanged by rejected completion)", got)
		}
	})

	t.Run("Complete wrapper maps success to reserved and failure to zero", func(t *testing.T) {
		g := newGovernor(t)
		okRes, err := g.TryReserveDelta(ctx, "cell-a", 100)
		if err != nil {
			t.Fatalf("reserve: %v", err)
		}
		okRetained, err := okRes.Complete(true)
		if err != nil {
			t.Fatalf("Complete(true): %v", err)
		}
		if got := g.CellUsed("cell-a"); got != 100 {
			t.Fatalf("CellUsed = %d after Complete(true), want 100 (actual=reserved)", got)
		}
		if got := g.process.used(); got != 100 {
			t.Fatalf("process used after Complete(true) = %d, want 100", got)
		}
		okRetained.Release()
		if got := g.process.used(); got != 0 {
			t.Fatalf("process used after wrapper charge release = %d, want 0", got)
		}

		failRes, err := g.TryReserveDelta(ctx, "cell-a", 100)
		if err != nil {
			t.Fatalf("reserve: %v", err)
		}
		if _, err = failRes.Complete(false); err != nil {
			t.Fatalf("Complete(false): %v", err)
		}
		if got := g.CellUsed("cell-a"); got != 0 {
			t.Fatalf("CellUsed = %d after Complete(false), want 0 (actual=0)", got)
		}
		if got := g.process.used(); got != 0 {
			t.Fatalf("process used after Complete(false) = %d, want 0", got)
		}
	})

	t.Run("canceled flight context denies reservation", func(t *testing.T) {
		g := newGovernor(t)
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := g.TryReserveDelta(canceled, "cell-a", 10); !errors.Is(err, context.Canceled) {
			t.Fatalf("TryReserveDelta on canceled ctx = %v, want context.Canceled", err)
		}
		if got := g.CellUsed("cell-a"); got != 0 {
			t.Fatalf("CellUsed = %d, want 0 after canceled reservation", got)
		}
	})

	t.Run("feasible envelope-sized initial and full refresh fits both reservations", func(t *testing.T) {
		e := ownerAccountingEnvelope(t)
		g, err := NewResourceGovernor(conf.ResourceConfig{FetchPermits: 2, MaxCellBytes: 370, MaxProcessBytes: 370}, e)
		if err != nil {
			t.Fatalf("NewResourceGovernor: %v", err)
		}
		live, err := g.TryReserveDelta(ctx, "cell-a", e.LiveStateBytes)
		if err != nil {
			t.Fatalf("reserve eligible live base: %v", err)
		}
		liveCharge, err := live.Complete(true)
		if err != nil {
			t.Fatalf("retain live base: %v", err)
		}
		nonRefresh, err := g.TryReserveDelta(ctx, "cell-a", e.NonRefreshBytes)
		if err != nil {
			t.Fatalf("reserve non-refresh obligations: %v", err)
		}
		nonRefreshCharge, err := nonRefresh.Complete(true)
		if err != nil {
			t.Fatalf("retain non-refresh obligations: %v", err)
		}
		delta, err := g.TryReserveDelta(ctx, "cell-a", e.MaxDeltaBytes)
		if err != nil {
			t.Fatalf("envelope delta with live obligations: %v", err)
		}
		candidate, err := g.TryReserveCandidate(ctx, "cell-a", e.CandidateBytes)
		if err != nil {
			t.Fatalf("envelope candidate with live obligations: %v", err)
		}
		if got := g.process.used(); got != 370 {
			t.Fatalf("process bytes at full envelope = %d, want 370", got)
		}
		deltaCharge, err := delta.Complete(true)
		if err != nil {
			t.Fatalf("delta complete: %v", err)
		}
		candidateCharge, err := candidate.Complete(true)
		if err != nil {
			t.Fatalf("candidate complete: %v", err)
		}
		for _, charge := range []*RetainedCharge{candidateCharge, deltaCharge, nonRefreshCharge, liveCharge} {
			charge.Release()
		}
		if got := g.process.used(); got != 0 {
			t.Fatalf("process bytes after full-envelope release = %d, want 0", got)
		}
	})

	t.Run("process denial releases the exact partial cell charge and candidate permit", func(t *testing.T) {
		g, err := NewResourceGovernor(conf.ResourceConfig{FetchPermits: 2, MaxCellBytes: 1000, MaxProcessBytes: 1000}, feasibleEnvelope())
		if err != nil {
			t.Fatalf("NewResourceGovernor: %v", err)
		}
		blocker, err := g.TryReserveDelta(ctx, "cell-a", 900)
		if err != nil {
			t.Fatalf("reserve process blocker: %v", err)
		}
		beforeCells := len(g.cells)
		if _, err := g.TryReserveCandidate(ctx, "cell-b", 200); !errors.Is(err, ErrResourceExhausted) {
			t.Fatalf("process denial error = %v, want ErrResourceExhausted", err)
		}
		if got := len(g.cells); got != beforeCells {
			t.Fatalf("process denial retained new cell metadata: cells=%d, want %d", got, beforeCells)
		}
		if got := g.CellUsed("cell-b"); got != 0 {
			t.Fatalf("denied cell retained %d bytes, want exact partial release", got)
		}
		if got := g.CellUsed("cell-a"); got != 900 {
			t.Fatalf("unrelated cell charge = %d, want 900", got)
		}
		if _, err := blocker.Complete(false); err != nil {
			t.Fatalf("release blocker: %v", err)
		}
		probe, err := g.TryReserveCandidate(ctx, "cell-b", 200)
		if err != nil {
			t.Fatalf("candidate permit or process bytes were not released: %v", err)
		}
		if _, err := probe.Complete(false); err != nil {
			t.Fatalf("release probe: %v", err)
		}
	})

	t.Run("contention retries identity and overflow suppresses only observed unchanged identity", func(t *testing.T) {
		g := newGovernor(t)
		tracker := &refreshRetryState{}
		identity := refreshIdentity{value: "cell-a|flags|cursor-11|incarnation-a", known: true}
		blocker, err := g.TryReserveDelta(ctx, "cell-a", 900)
		if err != nil {
			t.Fatalf("reserve contention blocker: %v", err)
		}
		if _, err := g.TryReserveCandidate(ctx, "cell-a", 200); !errors.Is(err, ErrResourceExhausted) {
			t.Fatalf("contention error = %v", err)
		}
		if !tracker.allow("cell-a", identity) {
			t.Fatal("transient contention must not suppress the same identity")
		}
		if _, err := blocker.Complete(false); err != nil {
			t.Fatalf("release blocker: %v", err)
		}
		retry, err := g.TryReserveCandidate(ctx, "cell-a", 200)
		if err != nil {
			t.Fatalf("same-identity retry: %v", err)
		}
		if _, err := retry.Complete(false); err != nil {
			t.Fatalf("release retry: %v", err)
		}
		if !g.reservationExceedsCeiling(1001) {
			t.Fatal("over-ceiling reservation was not classified as deterministic overflow")
		}
		beforeCells := len(g.cells)
		if _, err := g.TryReserveDelta(ctx, "cell-overflow", 1001); !errors.Is(err, ErrResourceExhausted) {
			t.Fatalf("deterministic overflow error = %v, want ErrResourceExhausted", err)
		}
		if got := len(g.cells); got != beforeCells {
			t.Fatalf("deterministic overflow retained new cell metadata: cells=%d, want %d", got, beforeCells)
		}
		tracker.rejectOverflow("cell-a", identity)
		if tracker.allow("cell-a", identity) {
			t.Fatal("unchanged observed identity was not suppressed")
		}
		changed := refreshIdentity{value: "cell-a|flags|cursor-12|incarnation-a", known: true}
		if !tracker.allow("cell-a", changed) {
			t.Fatal("changed identity must remain eligible")
		}
		if !tracker.allow("cell-b", identity) {
			t.Fatal("one cell suppression aliased another cell")
		}
		tracker.rejectOverflow("cell-unknown", refreshIdentity{})
		served := refreshIdentity{value: "cell-unknown|flags|served-cursor|incarnation-a", known: true}
		if !tracker.allow("cell-unknown", served) {
			t.Fatal("identity-unknown abort aliased a served cursor")
		}
	})

	t.Run("explicit permit release allows independent observer admission and same-admission retry reacquisition", func(t *testing.T) {
		g := newGovernor(t)
		admission, err := NewFetchAdmission(conf.ResourceConfig{FetchPermits: 1})
		if err != nil {
			t.Fatalf("NewFetchAdmission: %v", err)
		}
		blocker, err := g.TryReserveDelta(ctx, "cell-a", 1000)
		if err != nil {
			t.Fatalf("reserve governor blocker: %v", err)
		}
		releaseFetch, err := admission.Acquire(ctx, 1)
		if err != nil {
			t.Fatalf("acquire fetch: %v", err)
		}
		tracker := &refreshRetryState{}
		identity := refreshIdentity{value: "cell-a|flags|cursor-11|incarnation-a", known: true}
		if !tracker.allow("cell-a", identity) {
			t.Fatal("initial identity is not eligible")
		}
		if _, err := g.TryReserveDelta(ctx, "cell-a", 100); !errors.Is(err, ErrResourceExhausted) {
			t.Fatalf("governor contention error = %v", err)
		}
		releaseFetch()
		retryGate := make(chan struct{})
		retryGateReached := make(chan struct{})
		retryCompleted := make(chan struct{})
		go func() {
			close(retryGateReached)
			<-retryGate
			close(retryCompleted)
		}()
		<-retryGateReached
		observerCtx, cancelObserver := context.WithTimeout(ctx, time.Second)
		observer, err := admission.Acquire(observerCtx, 1)
		cancelObserver()
		if err != nil {
			t.Fatalf("independent observer could not acquire while retry was gated: %v", err)
		}
		observer()
		select {
		case <-retryCompleted:
			t.Fatal("gated retry completed before the independent observation")
		default:
		}
		close(retryGate)
		<-retryCompleted
		if !tracker.allow("cell-a", identity) {
			t.Fatal("retry state did not preserve the same identity through gated retry")
		}
		if _, err := blocker.Complete(false); err != nil {
			t.Fatalf("release governor blocker: %v", err)
		}
		releaseFetch, err = admission.Acquire(ctx, 1)
		if err != nil {
			t.Fatalf("reacquire through governed admission: %v", err)
		}
		delta, err := g.TryReserveDelta(ctx, "cell-a", 100)
		if err != nil {
			t.Fatalf("reservation after gated retry: %v", err)
		}
		if _, err := delta.Complete(false); err != nil {
			t.Fatalf("release delta: %v", err)
		}
		releaseFetch()
		assertFullCapacity(t, admission, 1)
	})

	t.Run("fair arbitration disabled uses bounded backoff and the same identity", func(t *testing.T) {
		g := newGovernor(t)
		admission, err := NewFetchAdmission(conf.ResourceConfig{FetchPermits: 1})
		if err != nil {
			t.Fatalf("NewFetchAdmission: %v", err)
		}
		blocker, err := g.TryReserveDelta(ctx, "cell-a", 1000)
		if err != nil {
			t.Fatalf("reserve governor blocker: %v", err)
		}
		tracker := &refreshRetryState{}
		identity := refreshIdentity{value: "cell-a|flags|cursor-11|incarnation-a", known: true}
		if !tracker.allow("cell-a", identity) {
			t.Fatal("initial identity is not eligible")
		}
		releaseFetch, err := admission.Acquire(ctx, 1)
		if err != nil {
			t.Fatalf("acquire first attempt: %v", err)
		}
		if _, err := g.TryReserveDelta(ctx, "cell-a", 100); !errors.Is(err, ErrResourceExhausted) {
			t.Fatalf("first attempt error = %v", err)
		}
		releaseFetch()
		waitStarted := make(chan struct{})
		backoffDone := make(chan error, 1)
		go func() {
			close(waitStarted)
			backoffDone <- waitRefreshBackoff(ctx, 200*time.Millisecond)
		}()
		<-waitStarted
		observerCtx, cancelObserver := context.WithTimeout(ctx, time.Second)
		observer, err := admission.Acquire(observerCtx, 1)
		cancelObserver()
		if err != nil {
			t.Fatalf("independent observer could not acquire during governor backoff: %v", err)
		}
		observer()
		select {
		case err := <-backoffDone:
			t.Fatalf("backoff ended before independent observation: %v", err)
		default:
		}
		if err := <-backoffDone; err != nil {
			t.Fatalf("bounded backoff: %v", err)
		}
		if !tracker.allow("cell-a", identity) {
			t.Fatal("retry state did not preserve the same identity across backoff")
		}
		if _, err := blocker.Complete(false); err != nil {
			t.Fatalf("release governor blocker: %v", err)
		}
		releaseFetch, err = admission.Acquire(ctx, 1)
		if err != nil {
			t.Fatalf("reacquire after backoff: %v", err)
		}
		delta, err := g.TryReserveDelta(ctx, "cell-a", 100)
		if err != nil {
			t.Fatalf("second attempt: %v", err)
		}
		if _, err := delta.Complete(false); err != nil {
			t.Fatalf("release second attempt: %v", err)
		}
		releaseFetch()
		assertFullCapacity(t, admission, 1)
	})

	t.Run("retirement releases measured bytes after old pins and insertions drain", func(t *testing.T) {
		g := newGovernor(t)
		reservation, err := g.TryReserveCandidate(ctx, "cell-a", 100)
		if err != nil {
			t.Fatalf("reserve measured generation: %v", err)
		}
		charge, err := reservation.CompleteMeasured(80)
		if err != nil {
			t.Fatalf("CompleteMeasured: %v", err)
		}
		generations := NewGenerationSet()
		spec := testGenerationSpec(1, map[string]*GenerationStore{})
		spec.Charge = charge
		publishTestGeneration(t, generations, spec)
		pin, err := generations.Pin()
		if err != nil {
			t.Fatalf("Pin: %v", err)
		}
		publishTestGeneration(t, generations, testGenerationSpec(2, map[string]*GenerationStore{}))
		if _, err := pin.Retain(); !errors.Is(err, ErrGenerationRetired) {
			t.Fatalf("retired pin error = %v", err)
		}
		if err := pin.Insert(func() error { return nil }); !errors.Is(err, ErrGenerationRetired) {
			t.Fatalf("retired insertion error = %v", err)
		}
		if got := g.CellUsed("cell-a"); got != 80 {
			t.Fatalf("measured bytes before old pin drain = %d, want 80", got)
		}
		if err := pin.Release(); err != nil {
			t.Fatalf("release old pin: %v", err)
		}
		if got := g.CellUsed("cell-a"); got != 0 {
			t.Fatalf("measured bytes after old pin drain = %d, want 0", got)
		}
		charge.Release()
		if got := g.CellUsed("cell-a"); got != 0 {
			t.Fatalf("measured bytes after repeated release = %d, want 0", got)
		}
		if err := generations.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}
