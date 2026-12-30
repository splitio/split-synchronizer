package proxy

import (
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/splitio/split-synchronizer/v5/splitio/proxy/caching"
)

func newTestGenerationStore(value string) (*GenerationStore, *atomic.Int64) {
	var closes atomic.Int64
	return NewGenerationStore(value, func() error {
		closes.Add(1)
		return nil
	}), &closes
}

func newPanicTestGenerationStore(panicValue any) (*GenerationStore, *atomic.Int64) {
	var closes atomic.Int64
	return NewGenerationStore("shared-flags", func() error {
		closes.Add(1)
		panic(panicValue)
	}), &closes
}

func requireGenerationClosePanic(t *testing.T, want any, closeFn func() error) {
	t.Helper()
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_ = closeFn()
	}()
	if recovered != want {
		t.Fatalf("close panic = %#v, want exact sentinel %#v", recovered, want)
	}
}

func checkGenerationRepeatedCloseReturns(t *testing.T, name string, closeFn func() error) {
	t.Helper()
	done := make(chan any, 1)
	go func() {
		defer func() { done <- recover() }()
		// Only bounded completion is under test, not a panic-to-error policy.
		_ = closeFn()
	}()
	select {
	case recovered := <-done:
		if recovered != nil {
			t.Errorf("%s repeated call panicked: %v", name, recovered)
		}
	case <-time.After(time.Second):
		t.Errorf("%s repeated call did not return within one second", name)
	}
}

func testGenerationSpec(number int64, stores map[string]*GenerationStore) GenerationSpec {
	if len(stores) == 0 {
		stores = map[string]*GenerationStore{"flags": NewGenerationStore("shared-flags", nil)}
	}
	expectedStores := make([]string, 0, len(stores))
	for name := range stores {
		expectedStores = append(expectedStores, name)
	}
	return GenerationSpec{
		Identity: GenerationIdentity{
			CellReference: "cell-a",
			EnvironmentID: "environment-a",
			Number:        number,
		},
		Stores:          stores,
		ExpectedStores:  expectedStores,
		Cursors:         map[string]int64{"flags": number * 10},
		ExpectedCursors: []string{"flags"},
		HistoryFloor:    number * 2,
		FlagSpecVersion: "1.1",
		FlagSets:        []string{fmt.Sprintf("set-%d", number)},
	}
}

func publishTestGeneration(t *testing.T, generations *GenerationSet, spec GenerationSpec) {
	t.Helper()
	candidate, err := generations.TryStartCandidate()
	if err != nil {
		t.Fatalf("TryStartCandidate: %v", err)
	}
	if err := candidate.Publish(spec); err != nil {
		t.Fatalf("Publish: %v", err)
	}
}

func TestGenerationPinResponsesAreGenerationOwned(t *testing.T) {
	generations := NewGenerationSet()
	publishTestGeneration(t, generations, testGenerationSpec(1, nil))
	first, err := generations.Pin()
	if err != nil {
		t.Fatal(err)
	}
	key := caching.GenerationKey{GenerationIdentity: caching.GenerationIdentity{Cell: "cell-a", Generation: 1}}
	response := caching.GenerationResponse{Key: key, StatusCode: 200, Body: []byte("old"), Successful: true}
	if !first.Responses().Put(response) {
		t.Fatal("first generation response was not inserted")
	}
	if err := first.Release(); err != nil {
		t.Fatal(err)
	}
	publishTestGeneration(t, generations, testGenerationSpec(2, nil))
	second, err := generations.Pin()
	if err != nil {
		t.Fatal(err)
	}
	defer second.Release()
	if _, hit := second.Responses().Get(key); hit {
		t.Fatal("new generation sees the old generation response")
	}
}

func TestGenerationPinResponsesUseProductionBounds(t *testing.T) {
	newPin := func(t *testing.T) *GenerationPin {
		t.Helper()
		generations := NewGenerationSet()
		publishTestGeneration(t, generations, testGenerationSpec(1, nil))
		pin, err := generations.Pin()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := pin.Release(); err != nil {
				t.Errorf("release generation pin: %v", err)
			}
		})
		return pin
	}

	t.Run("entry_cap", func(t *testing.T) {
		pin := newPin(t)
		response := caching.GenerationResponse{
			Key:        caching.GenerationKey{GenerationIdentity: caching.GenerationIdentity{Cell: "cell-a", Generation: 1}},
			StatusCode: 200,
			Body:       []byte("body"),
			Successful: true,
		}
		for i := 0; i < generationResponseCacheEntries; i++ {
			response.Key.Route = fmt.Sprintf("route-%02d", i)
			if !pin.Responses().Put(response) {
				t.Fatalf("production generation refused entry %d", i)
			}
		}
		response.Key.Route = "route-overflow"
		if pin.Responses().Put(response) {
			t.Fatal("production generation accepted an entry past its cap")
		}
	})

	t.Run("byte_cap", func(t *testing.T) {
		const wantBytes = generationResponseCacheBytes
		pin := newPin(t)
		response := caching.GenerationResponse{
			Key:        caching.GenerationKey{GenerationIdentity: caching.GenerationIdentity{Cell: "cell-a", Generation: 1}, Route: "splitChanges"},
			StatusCode: 200,
			Successful: true,
		}
		overhead := caching.RetainedGenerationResponseSize(response)
		if overhead >= wantBytes {
			t.Fatalf("response overhead %d exceeds test cap %d", overhead, wantBytes)
		}
		response.Body = make([]byte, int(wantBytes-overhead))
		if got := caching.RetainedGenerationResponseSize(response); got != wantBytes {
			t.Fatalf("boundary response size = %d, want %d", got, wantBytes)
		}
		if !pin.Responses().Put(response) {
			t.Fatal("production generation refused a response at exactly 1 MiB")
		}
		oversized := response
		oversized.Body = make([]byte, len(response.Body)+1)
		if pin.Responses().Put(oversized) {
			t.Fatal("production generation accepted a response above 1 MiB")
		}
		cached, hit := pin.Responses().Get(response.Key)
		if !hit || len(cached.Body) != len(response.Body) {
			t.Fatalf("oversized replacement changed the boundary response: hit %v, body %d", hit, len(cached.Body))
		}
	})
}

func validateTestSnapshot(snapshot GenerationSnapshot) error {
	number := snapshot.Identity.Number
	if number != 1 && number != 2 {
		return fmt.Errorf("unexpected generation %d", number)
	}
	if snapshot.Identity.CellReference != "cell-a" || snapshot.Identity.EnvironmentID != "environment-a" {
		return fmt.Errorf("incomplete identity: %+v", snapshot.Identity)
	}
	if snapshot.Cursors["flags"] != number*10 || snapshot.HistoryFloor != number*2 {
		return fmt.Errorf("mixed cursor or history for generation %d: %+v", number, snapshot)
	}
	if snapshot.FlagSpecVersion != "1.1" || len(snapshot.FlagSets) != 1 || snapshot.FlagSets[0] != fmt.Sprintf("set-%d", number) {
		return fmt.Errorf("mixed spec for generation %d: %+v", number, snapshot)
	}
	if snapshot.Stores["flags"] != "shared-flags" || snapshot.Stores["segments"] != fmt.Sprintf("segments-%d", number) {
		return fmt.Errorf("mixed stores for generation %d: %+v", number, snapshot.Stores)
	}
	return nil
}

func generationCloseWaiterInFrame(target uint64, targetFrame string, buffer []byte) ([]byte, bool) {
	for {
		n := runtime.Stack(buffer, true)
		if n == len(buffer) {
			buffer = make([]byte, 2*len(buffer))
			continue
		}
		headerPrefix := "goroutine " + strconv.FormatUint(target, 10) + " [chan receive]"
		for _, stack := range strings.Split(string(buffer[:n]), "\n\n") {
			header, _, _ := strings.Cut(stack, "\n")
			if !strings.HasPrefix(header, headerPrefix) {
				continue
			}
			if strings.Contains(stack, "\n"+targetFrame+"(") {
				return buffer, true
			}
		}
		return buffer, false
	}
}

func awaitGenerationCloseWaiter(t *testing.T, target uint64, targetFrame string, laterDone <-chan error) (error, bool) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	buffer := make([]byte, 1<<20)
	poll := time.NewTicker(time.Millisecond)
	defer poll.Stop()
	for {
		var found bool
		buffer, found = generationCloseWaiterInFrame(target, targetFrame, buffer)
		if found {
			return nil, false
		}
		select {
		case err := <-laterDone:
			t.Error("later close returned before entering its completion wait")
			return err, true
		case <-deadline.C:
			t.Errorf("later close did not enter completion wait in %s", targetFrame)
			return nil, false
		case <-poll.C:
		}
	}
}

func runGatedConcurrentClose(
	t *testing.T,
	firstClose func() error,
	laterClose func() error,
	laterWaitMethod any,
	closeStarted <-chan struct{},
	finishClose chan struct{},
	checkImmediateState func(),
) (error, error) {
	t.Helper()
	laterWaitFrame := runtime.FuncForPC(reflect.ValueOf(laterWaitMethod).Pointer()).Name()
	firstDone := make(chan error, 1)
	laterDone := make(chan error, 1)
	var finishOnce sync.Once
	finish := func() { finishOnce.Do(func() { close(finishClose) }) }
	defer finish()
	receive := func(name string, results <-chan error) error {
		select {
		case err := <-results:
			return err
		case <-time.After(5 * time.Second):
			t.Errorf("%s close did not return after its gate opened", name)
			return nil
		}
	}

	go func() { firstDone <- firstClose() }()
	started := false
	select {
	case <-closeStarted:
		started = true
	case <-time.After(5 * time.Second):
		t.Error("first close did not reach its gate")
		finish()
	}
	if started && checkImmediateState != nil {
		checkImmediateState()
	}

	laterStarted := make(chan uint64, 1)
	go func() {
		laterStarted <- captureTestGoroutineID()
		laterDone <- laterClose()
	}()
	laterErr, laterReturned := awaitGenerationCloseWaiter(t, <-laterStarted, laterWaitFrame, laterDone)
	finish()
	firstErr := receive("first", firstDone)
	if !laterReturned {
		laterErr = receive("later", laterDone)
	}
	return firstErr, laterErr
}

func TestGenerationPinPublishRetire(t *testing.T) {
	t.Run("complete pins survive one atomic publication and shared stores close at the last holder", func(t *testing.T) {
		generations := NewGenerationSet()
		shared, sharedCloses := newTestGenerationStore("shared-flags")
		segments1, segments1Closes := newTestGenerationStore("segments-1")
		segments2, segments2Closes := newTestGenerationStore("segments-2")
		spec1 := testGenerationSpec(1, map[string]*GenerationStore{"flags": shared, "segments": segments1})
		publishTestGeneration(t, generations, spec1)

		oldPin, err := generations.Pin()
		if err != nil {
			t.Fatalf("Pin: %v", err)
		}
		oldSnapshot, err := oldPin.Snapshot()
		if err != nil {
			t.Fatalf("Snapshot: %v", err)
		}
		if err := validateTestSnapshot(oldSnapshot); err != nil {
			t.Fatal(err)
		}
		spec1.Cursors["flags"] = 999
		spec1.FlagSets[0] = "mutated"
		spec1.Stores["segments"] = shared
		unchanged, err := oldPin.Snapshot()
		if err != nil {
			t.Fatalf("Snapshot after candidate input mutation: %v", err)
		}
		if unchanged.Cursors["flags"] != 10 || unchanged.FlagSets[0] != "set-1" || unchanged.Stores["segments"] != "segments-1" {
			t.Fatalf("published state aliased candidate input: %+v", unchanged)
		}

		spec2 := testGenerationSpec(2, map[string]*GenerationStore{"flags": shared, "segments": segments2})
		candidate, err := generations.TryStartCandidate()
		if err != nil {
			t.Fatalf("TryStartCandidate: %v", err)
		}
		const readers = 4
		var ready sync.WaitGroup
		var wg sync.WaitGroup
		var stopOnce sync.Once
		var errOnce sync.Once
		ready.Add(readers)
		start := make(chan struct{})
		done := make(chan struct{})
		errs := make(chan error, 1)
		reportError := func(err error) {
			if err != nil {
				errOnce.Do(func() { errs <- err })
			}
		}
		stopReaders := func() { stopOnce.Do(func() { close(done) }) }
		defer func() {
			stopReaders()
			wg.Wait()
		}()
		for i := 0; i < readers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				pin, pinErr := generations.Pin()
				if pinErr != nil {
					reportError(pinErr)
					ready.Done()
					return
				}
				snapshot, snapshotErr := pin.Snapshot()
				if snapshotErr == nil {
					snapshotErr = validateTestSnapshot(snapshot)
				}
				reportError(snapshotErr)
				ready.Done()
				<-start
				for {
					select {
					case <-done:
						reportError(pin.Release())
						return
					default:
						current, currentErr := generations.Pin()
						if currentErr != nil {
							reportError(currentErr)
							continue
						}
						value, valueErr := current.Snapshot()
						if valueErr == nil {
							valueErr = validateTestSnapshot(value)
						}
						reportError(valueErr)
						reportError(current.Release())
					}
				}
			}()
		}
		ready.Wait()
		close(start)
		if err := candidate.Publish(spec2); err != nil {
			t.Fatalf("Publish generation 2: %v", err)
		}
		stopReaders()
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Errorf("concurrent pin: %v", err)
		}

		stillOld, err := oldPin.Snapshot()
		if err != nil || stillOld.Identity.Number != 1 || stillOld.Cursors["flags"] != 10 || stillOld.Stores["segments"] != "segments-1" {
			t.Fatalf("old pin changed after publication: %+v, %v", stillOld, err)
		}
		if _, err := oldPin.Retain(); !errors.Is(err, ErrGenerationRetired) {
			t.Fatalf("new pin of retired generation error = %v, want ErrGenerationRetired", err)
		}
		if sharedCloses.Load() != 0 || segments1Closes.Load() != 0 {
			t.Fatal("retired stores closed before the old pin drained")
		}
		if err := oldPin.Release(); err != nil {
			t.Fatalf("release old pin: %v", err)
		}
		if segments1Closes.Load() != 1 || sharedCloses.Load() != 0 {
			t.Fatalf("old stores closes: segments=%d shared=%d, want 1 and 0", segments1Closes.Load(), sharedCloses.Load())
		}

		current, err := generations.Pin()
		if err != nil {
			t.Fatalf("Pin current: %v", err)
		}
		currentSnapshot, err := current.Snapshot()
		if err != nil {
			t.Fatalf("Snapshot current: %v", err)
		}
		if currentSnapshot.Identity.Number != 2 {
			t.Fatalf("current generation = %d, want 2", currentSnapshot.Identity.Number)
		}
		if err := generations.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if sharedCloses.Load() != 0 || segments2Closes.Load() != 0 {
			t.Fatal("current stores closed before the final pin drained")
		}
		if err := current.Release(); err != nil {
			t.Fatalf("release current pin: %v", err)
		}
		if sharedCloses.Load() != 1 || segments2Closes.Load() != 1 {
			t.Fatalf("last holder closes: shared=%d segments=%d, want 1 and 1", sharedCloses.Load(), segments2Closes.Load())
		}
		if _, err := generations.Pin(); !errors.Is(err, ErrGenerationClosed) {
			t.Fatalf("Pin after close error = %v, want ErrGenerationClosed", err)
		}
		if _, err := current.Snapshot(); !errors.Is(err, ErrGenerationPinReleased) {
			t.Fatalf("Snapshot after release error = %v, want ErrGenerationPinReleased", err)
		}
	})

	t.Run("one candidate and at most two live retired generations", func(t *testing.T) {
		generations := NewGenerationSet()
		publishTestGeneration(t, generations, testGenerationSpec(1, map[string]*GenerationStore{}))
		pin1, err := generations.Pin()
		if err != nil {
			t.Fatalf("Pin generation 1: %v", err)
		}
		publishTestGeneration(t, generations, testGenerationSpec(2, map[string]*GenerationStore{}))
		pin2, err := generations.Pin()
		if err != nil {
			t.Fatalf("Pin generation 2: %v", err)
		}
		candidate, err := generations.TryStartCandidate()
		if err != nil {
			t.Fatalf("one live retired generation must not defer: %v", err)
		}
		if _, err := generations.TryStartCandidate(); !errors.Is(err, ErrCandidateInFlight) {
			t.Fatalf("second candidate error = %v, want ErrCandidateInFlight", err)
		}
		candidate.Abort()
		publishTestGeneration(t, generations, testGenerationSpec(3, map[string]*GenerationStore{}))
		if got := generations.liveRetiredGenerations(); got != 2 {
			t.Fatalf("live retired generations = %d, want 2", got)
		}
		if _, err := generations.TryStartCandidate(); !errors.Is(err, ErrGenerationDeferred) {
			t.Fatalf("two held retired generations error = %v, want ErrGenerationDeferred", err)
		}
		if err := pin1.Release(); err != nil {
			t.Fatalf("release oldest pin: %v", err)
		}
		candidate, err = generations.TryStartCandidate()
		if err != nil {
			t.Fatalf("candidate after oldest drain: %v", err)
		}
		if err := candidate.Publish(testGenerationSpec(4, map[string]*GenerationStore{})); err != nil {
			t.Fatalf("Publish generation 4: %v", err)
		}
		if got := generations.liveRetiredGenerations(); got > 2 {
			t.Fatalf("live retired generations = %d, structural cap is 2", got)
		}
		if err := pin2.Release(); err != nil {
			t.Fatalf("release second pin: %v", err)
		}
		if err := generations.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})

	t.Run("publication preserves the no-history marker", func(t *testing.T) {
		generations := NewGenerationSet()
		defer func() {
			if err := generations.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		}()
		spec := testGenerationSpec(1, map[string]*GenerationStore{})
		spec.HistoryFloor = -1
		publishTestGeneration(t, generations, spec)
		pin, err := generations.Pin()
		if err != nil {
			t.Fatalf("Pin: %v", err)
		}
		snapshot, err := pin.Snapshot()
		if err != nil {
			t.Fatalf("Snapshot: %v", err)
		}
		if snapshot.HistoryFloor != -1 {
			t.Fatalf("HistoryFloor = %d, want no-history marker -1", snapshot.HistoryFloor)
		}
		if err := pin.Release(); err != nil {
			t.Fatalf("Release: %v", err)
		}
	})

	t.Run("publication rejects nil and typed-nil stores", func(t *testing.T) {
		for _, test := range []struct {
			name  string
			value any
		}{
			{name: "nil interface", value: nil},
			{name: "typed nil", value: (*int)(nil)},
			{name: "unsafe pointer", value: unsafe.Pointer(nil)},
		} {
			t.Run(test.name, func(t *testing.T) {
				generations := NewGenerationSet()
				defer func() {
					if err := generations.Close(); err != nil {
						t.Errorf("Close: %v", err)
					}
				}()
				candidate, err := generations.TryStartCandidate()
				if err != nil {
					t.Fatalf("TryStartCandidate: %v", err)
				}
				spec := testGenerationSpec(1, map[string]*GenerationStore{
					"flags": NewGenerationStore(test.value, nil),
				})
				const wantError = `generation: store "flags" is incomplete`
				if err := candidate.Publish(spec); err == nil || err.Error() != wantError {
					t.Fatalf("Publish error = %v, want %q", err, wantError)
				}
				probe, err := generations.TryStartCandidate()
				if err != nil {
					t.Fatalf("candidate slot was not released: %v", err)
				}
				probe.Abort()
			})
		}
	})

	t.Run("store close panic releases later waiter", func(t *testing.T) {
		closePanic := errors.New("store close panic")
		store, closes := newPanicTestGenerationStore(closePanic)
		if err := store.retain(); err != nil {
			t.Fatalf("retain: %v", err)
		}
		requireGenerationClosePanic(t, closePanic, store.release)
		checkGenerationRepeatedCloseReturns(t, "store release", store.release)
		if got := closes.Load(); got != 1 {
			t.Errorf("store closes = %d, want exactly 1", got)
		}
	})

	t.Run("set close panic releases later waiter", func(t *testing.T) {
		closePanic := errors.New("set close panic")
		store, closes := newPanicTestGenerationStore(closePanic)
		generations := NewGenerationSet()
		publishTestGeneration(t, generations, testGenerationSpec(1, map[string]*GenerationStore{"flags": store}))
		requireGenerationClosePanic(t, closePanic, generations.Close)
		checkGenerationRepeatedCloseReturns(t, "set close", generations.Close)
		if got := closes.Load(); got != 1 {
			t.Errorf("store closes = %d, want exactly 1", got)
		}
	})

	t.Run("pin close panic releases later waiter", func(t *testing.T) {
		closePanic := errors.New("pin close panic")
		store, closes := newPanicTestGenerationStore(closePanic)
		generations := NewGenerationSet()
		publishTestGeneration(t, generations, testGenerationSpec(1, map[string]*GenerationStore{"flags": store}))
		pin, err := generations.Pin()
		if err != nil {
			t.Fatalf("Pin: %v", err)
		}
		publishTestGeneration(t, generations, testGenerationSpec(2, map[string]*GenerationStore{}))
		if got := closes.Load(); got != 0 {
			t.Fatalf("store closes before pinned generation drained = %d, want 0", got)
		}
		requireGenerationClosePanic(t, closePanic, pin.Release)
		checkGenerationRepeatedCloseReturns(t, "pin release", pin.Release)
		if got := closes.Load(); got != 1 {
			t.Errorf("store closes = %d, want exactly 1", got)
		}
		if err := generations.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})

	t.Run("pin release waits for concurrent close completion", func(t *testing.T) {
		closeStarted := make(chan struct{})
		finishClose := make(chan struct{})
		closeErr := errors.New("pin close error")
		var closes atomic.Int64
		store := NewGenerationStore("shared-flags", func() error {
			closes.Add(1)
			close(closeStarted)
			<-finishClose
			return closeErr
		})
		generations := NewGenerationSet()
		publishTestGeneration(t, generations, testGenerationSpec(1, map[string]*GenerationStore{"flags": store}))
		pin, err := generations.Pin()
		if err != nil {
			t.Fatalf("Pin: %v", err)
		}
		publishTestGeneration(t, generations, testGenerationSpec(2, map[string]*GenerationStore{}))
		firstErr, laterErr := runGatedConcurrentClose(t, pin.Release, pin.Release, (*GenerationPin).Release, closeStarted, finishClose, func() {
			if _, err := pin.Snapshot(); !errors.Is(err, ErrGenerationPinReleased) {
				t.Errorf("Snapshot during release error = %v, want ErrGenerationPinReleased", err)
			}
			if _, err := pin.Retain(); !errors.Is(err, ErrGenerationPinReleased) {
				t.Errorf("Retain during release error = %v, want ErrGenerationPinReleased", err)
			}
		})
		if !errors.Is(firstErr, closeErr) || !errors.Is(laterErr, closeErr) {
			t.Errorf("Release errors = %v and %v, want the close sentinel for both", firstErr, laterErr)
		}
		if got := closes.Load(); got != 1 {
			t.Errorf("store closes = %d, want exactly 1", got)
		}
		if err := generations.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})

	t.Run("set close waits for concurrent close completion", func(t *testing.T) {
		closeStarted := make(chan struct{})
		finishClose := make(chan struct{})
		closeErr := errors.New("set close error")
		var closes atomic.Int64
		store := NewGenerationStore("shared-flags", func() error {
			closes.Add(1)
			close(closeStarted)
			<-finishClose
			return closeErr
		})
		generations := NewGenerationSet()
		publishTestGeneration(t, generations, testGenerationSpec(1, map[string]*GenerationStore{"flags": store}))
		firstErr, laterErr := runGatedConcurrentClose(t, generations.Close, generations.Close, (*GenerationSet).Close, closeStarted, finishClose, func() {
			if _, err := generations.Pin(); !errors.Is(err, ErrGenerationClosed) {
				t.Errorf("Pin during close error = %v, want ErrGenerationClosed", err)
			}
			if _, err := generations.TryStartCandidate(); !errors.Is(err, ErrGenerationClosed) {
				t.Errorf("TryStartCandidate during close error = %v, want ErrGenerationClosed", err)
			}
		})
		if !errors.Is(firstErr, closeErr) || !errors.Is(laterErr, closeErr) {
			t.Errorf("Close errors = %v and %v, want the close sentinel for both", firstErr, laterErr)
		}
		if got := closes.Load(); got != 1 {
			t.Errorf("store closes = %d, want exactly 1", got)
		}
	})

	t.Run("store release waits for concurrent close completion", func(t *testing.T) {
		closeStarted := make(chan struct{})
		finishClose := make(chan struct{})
		closeErr := errors.New("store close error")
		var closes atomic.Int64
		store := NewGenerationStore("shared-flags", func() error {
			closes.Add(1)
			close(closeStarted)
			<-finishClose
			return closeErr
		})
		if err := store.retain(); err != nil {
			t.Fatalf("retain: %v", err)
		}
		firstErr, laterErr := runGatedConcurrentClose(t, store.release, store.release, (*GenerationStore).release, closeStarted, finishClose, func() {
			if err := store.retain(); !errors.Is(err, ErrGenerationRetired) {
				t.Errorf("retain during close error = %v, want ErrGenerationRetired", err)
			}
		})
		if !errors.Is(firstErr, closeErr) || !errors.Is(laterErr, closeErr) {
			t.Errorf("release errors = %v and %v, want the close sentinel for both", firstErr, laterErr)
		}
		if got := closes.Load(); got != 1 {
			t.Errorf("store closes = %d, want exactly 1", got)
		}
	})
}

func TestGenerationRejectsIncompleteConfiguredScope(t *testing.T) {
	tests := []struct {
		name      string
		mutate    func(*GenerationSpec)
		wantError string
	}{
		{name: "nil stores", mutate: func(spec *GenerationSpec) { spec.Stores = nil }, wantError: "generation: at least one store and cursor is required"},
		{name: "empty stores", mutate: func(spec *GenerationSpec) { spec.Stores = map[string]*GenerationStore{} }, wantError: "generation: at least one store and cursor is required"},
		{name: "nil cursors", mutate: func(spec *GenerationSpec) { spec.Cursors = nil }, wantError: "generation: at least one store and cursor is required"},
		{name: "empty cursors", mutate: func(spec *GenerationSpec) { spec.Cursors = map[string]int64{} }, wantError: "generation: at least one store and cursor is required"},
		{name: "missing expected stores", mutate: func(spec *GenerationSpec) { spec.ExpectedStores = nil }, wantError: "generation: expected store and cursor scopes are required"},
		{name: "missing expected cursors", mutate: func(spec *GenerationSpec) { spec.ExpectedCursors = nil }, wantError: "generation: expected store and cursor scopes are required"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			generations := NewGenerationSet()
			candidate, err := generations.TryStartCandidate()
			if err != nil {
				t.Fatalf("TryStartCandidate: %v", err)
			}
			spec := testGenerationSpec(1, nil)
			test.mutate(&spec)
			if err := candidate.Publish(spec); err == nil || err.Error() != test.wantError {
				t.Fatalf("Publish error = %v, want %q", err, test.wantError)
			}
			probe, err := generations.TryStartCandidate()
			if err != nil {
				t.Fatalf("candidate was not released after scope rejection: %v", err)
			}
			probe.Abort()
			if _, err := generations.Pin(); !errors.Is(err, ErrGenerationUnavailable) {
				t.Fatalf("Pin error = %v, want ErrGenerationUnavailable", err)
			}
			if err := generations.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
		})
	}
}

func TestGenerationPublishesChangedCompleteScope(t *testing.T) {
	generations := NewGenerationSet()
	shared, sharedCloses := newTestGenerationStore("shared-flags")
	publishTestGeneration(t, generations, testGenerationSpec(1, map[string]*GenerationStore{"flags": shared}))
	segments, segmentsCloses := newTestGenerationStore("segments-2")
	spec := testGenerationSpec(2, map[string]*GenerationStore{"flags": shared, "segments": segments})
	spec.Cursors["segments"] = 200
	spec.ExpectedCursors = []string{"flags", "segments"}
	publishTestGeneration(t, generations, spec)

	pin, err := generations.Pin()
	if err != nil {
		t.Fatalf("Pin: %v", err)
	}
	snapshot, err := pin.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(snapshot.Stores) != 2 || snapshot.Stores["flags"] != "shared-flags" || snapshot.Stores["segments"] != "segments-2" {
		t.Fatalf("changed complete stores = %+v", snapshot.Stores)
	}
	if len(snapshot.Cursors) != 2 || snapshot.Cursors["flags"] != 20 || snapshot.Cursors["segments"] != 200 {
		t.Fatalf("changed complete cursors = %+v", snapshot.Cursors)
	}
	if err := pin.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := generations.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if sharedCloses.Load() != 1 || segmentsCloses.Load() != 1 {
		t.Fatalf("changed-scope closes: shared=%d segments=%d, want 1 and 1", sharedCloses.Load(), segmentsCloses.Load())
	}
}

func TestGenerationCandidateConstructionFailureStoreOwnership(t *testing.T) {
	t.Run("validation_preserves_live_and_deduplicates", func(t *testing.T) {
		generations := NewGenerationSet()
		shared, sharedCloses := newTestGenerationStore("shared-flags")
		publishTestGeneration(t, generations, testGenerationSpec(1, map[string]*GenerationStore{"shared": shared}))
		fresh, freshCloses := newTestGenerationStore("fresh")
		candidate, err := generations.TryStartCandidate()
		if err != nil {
			t.Fatalf("TryStartCandidate: %v", err)
		}
		spec := testGenerationSpec(2, map[string]*GenerationStore{
			"shared":  shared,
			"fresh-a": fresh,
			"fresh-b": fresh,
		})
		spec.FlagSpecVersion = ""
		const wantError = "generation: flag spec version is required"
		if err := candidate.Publish(spec); err == nil || err.Error() != wantError {
			t.Fatalf("Publish error = %v, want %q", err, wantError)
		}
		if freshCloses.Load() != 1 || sharedCloses.Load() != 0 {
			t.Fatalf("validation closes: fresh=%d shared=%d, want 1 and 0", freshCloses.Load(), sharedCloses.Load())
		}
		pin, err := generations.Pin()
		if err != nil {
			t.Fatalf("Pin live generation: %v", err)
		}
		snapshot, err := pin.Snapshot()
		if err != nil {
			t.Fatalf("Snapshot: %v", err)
		}
		if got := snapshot.Stores["shared"]; got != "shared-flags" {
			t.Fatalf("live shared store = %v, want shared-flags", got)
		}
		if err := pin.Release(); err != nil {
			t.Fatalf("Release live pin: %v", err)
		}
		if err := candidate.Publish(spec); !errors.Is(err, ErrGenerationCandidateComplete) {
			t.Fatalf("repeated Publish error = %v, want ErrGenerationCandidateComplete", err)
		}
		if freshCloses.Load() != 1 || sharedCloses.Load() != 0 {
			t.Fatalf("repeated Publish closes: fresh=%d shared=%d, want 1 and 0", freshCloses.Load(), sharedCloses.Load())
		}
		for i := 0; i < 2; i++ {
			if err := generations.Close(); err != nil {
				t.Fatalf("Close %d: %v", i+1, err)
			}
		}
		if freshCloses.Load() != 1 || sharedCloses.Load() != 1 {
			t.Fatalf("closes after repeated set close: fresh=%d shared=%d, want 1 and 1", freshCloses.Load(), sharedCloses.Load())
		}
	})

	t.Run("invalid_specs_preserve_live_state_and_store_ownership", func(t *testing.T) {
		tests := []struct {
			name      string
			mutate    func(*GenerationSpec)
			wantError string
		}{
			{name: "empty cell reference", mutate: func(spec *GenerationSpec) { spec.Identity.CellReference = "" }, wantError: "generation: complete cell and environment identity is required"},
			{name: "empty environment", mutate: func(spec *GenerationSpec) { spec.Identity.EnvironmentID = "" }, wantError: "generation: complete cell and environment identity is required"},
			{name: "negative generation", mutate: func(spec *GenerationSpec) { spec.Identity.Number = -1 }, wantError: "generation: generation must not be negative and history floor must not be less than -1"},
			{name: "invalid history floor", mutate: func(spec *GenerationSpec) { spec.HistoryFloor = -2 }, wantError: "generation: generation must not be negative and history floor must not be less than -1"},
			{name: "empty store key", mutate: func(spec *GenerationSpec) { spec.Stores[""] = spec.Stores["fresh"] }, wantError: `generation: store "" is incomplete`},
			{name: "nil store", mutate: func(spec *GenerationSpec) { spec.Stores["nil"] = nil }, wantError: `generation: store "nil" is incomplete`},
			{name: "nil cursors", mutate: func(spec *GenerationSpec) { spec.Cursors = nil }, wantError: "generation: at least one store and cursor is required"},
			{name: "empty cursors", mutate: func(spec *GenerationSpec) { spec.Cursors = map[string]int64{} }, wantError: "generation: at least one store and cursor is required"},
			{name: "missing expected store scope", mutate: func(spec *GenerationSpec) { spec.ExpectedStores = nil }, wantError: "generation: expected store and cursor scopes are required"},
			{name: "missing expected cursor scope", mutate: func(spec *GenerationSpec) { spec.ExpectedCursors = nil }, wantError: "generation: expected store and cursor scopes are required"},
			{name: "missing expected store", mutate: func(spec *GenerationSpec) { spec.ExpectedStores = append(spec.ExpectedStores, "missing") }, wantError: "generation: stores do not match the expected scope"},
			{name: "extra store", mutate: func(spec *GenerationSpec) { spec.Stores["extra"] = spec.Stores["fresh"] }, wantError: "generation: stores do not match the expected scope"},
			{name: "missing expected cursor", mutate: func(spec *GenerationSpec) { spec.ExpectedCursors = append(spec.ExpectedCursors, "segments") }, wantError: "generation: cursors do not match the expected scope"},
			{name: "extra cursor", mutate: func(spec *GenerationSpec) { spec.Cursors["segments"] = 20 }, wantError: "generation: cursors do not match the expected scope"},
		}
		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				generations := NewGenerationSet()
				shared, sharedCloses := newTestGenerationStore("shared-flags")
				publishTestGeneration(t, generations, testGenerationSpec(1, map[string]*GenerationStore{"shared": shared}))
				candidate, err := generations.TryStartCandidate()
				if err != nil {
					t.Fatalf("TryStartCandidate: %v", err)
				}
				fresh, freshCloses := newTestGenerationStore("fresh")
				spec := testGenerationSpec(2, map[string]*GenerationStore{"fresh": fresh})
				test.mutate(&spec)
				if err := candidate.Publish(spec); err == nil || err.Error() != test.wantError {
					t.Fatalf("Publish error = %v, want %q", err, test.wantError)
				}
				nextCandidate, err := generations.TryStartCandidate()
				if err != nil {
					t.Fatalf("candidate was not released after validation failure: %v", err)
				}
				nextCandidate.Abort()
				if freshCloses.Load() != 1 || sharedCloses.Load() != 0 {
					t.Fatalf("validation closes: fresh=%d shared=%d, want 1 and 0", freshCloses.Load(), sharedCloses.Load())
				}
				pin, err := generations.Pin()
				if err != nil {
					t.Fatalf("Pin live generation: %v", err)
				}
				snapshot, err := pin.Snapshot()
				if err != nil {
					t.Fatalf("Snapshot: %v", err)
				}
				if snapshot.Identity != testGenerationSpec(1, nil).Identity || snapshot.Stores["shared"] != "shared-flags" {
					t.Fatalf("live generation changed after invalid candidate: %+v", snapshot)
				}
				if err := pin.Release(); err != nil {
					t.Fatalf("Release live pin: %v", err)
				}
				if err := generations.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				if got := sharedCloses.Load(); got != 1 {
					t.Fatalf("shared store closes after set close = %d, want 1", got)
				}
			})
		}
	})

	t.Run("partial_retention_closes_retained_and_unprocessed", func(t *testing.T) {
		for iteration := 0; iteration < 32; iteration++ {
			t.Run(fmt.Sprintf("iteration_%02d", iteration), func(t *testing.T) {
				generations := NewGenerationSet()
				shared, sharedCloses := newTestGenerationStore("shared-flags")
				publishTestGeneration(t, generations, testGenerationSpec(1, map[string]*GenerationStore{"shared": shared}))
				failed, failedCloses := newTestGenerationStore("failed")
				if err := failed.retain(); err != nil {
					t.Fatalf("retain failed-store fixture: %v", err)
				}
				if err := failed.release(); err != nil {
					t.Fatalf("release failed-store fixture: %v", err)
				}
				if got := failedCloses.Load(); got != 1 {
					t.Fatalf("pre-closed store closes = %d, want 1", got)
				}
				freshA, freshACloses := newTestGenerationStore("fresh-a")
				freshB, freshBCloses := newTestGenerationStore("fresh-b")
				duplicate, duplicateCloses := newTestGenerationStore("duplicate")
				candidate, err := generations.TryStartCandidate()
				if err != nil {
					t.Fatalf("TryStartCandidate: %v", err)
				}
				spec := testGenerationSpec(2, map[string]*GenerationStore{
					"shared":      shared,
					"failed":      failed,
					"fresh-a":     freshA,
					"fresh-b":     freshB,
					"duplicate-a": duplicate,
					"duplicate-b": duplicate,
				})
				if err := candidate.Publish(spec); !errors.Is(err, ErrGenerationRetired) {
					t.Fatalf("Publish error = %v, want ErrGenerationRetired", err)
				}
				for name, closes := range map[string]*atomic.Int64{
					"fresh-a":   freshACloses,
					"fresh-b":   freshBCloses,
					"duplicate": duplicateCloses,
				} {
					if got := closes.Load(); got != 1 {
						t.Errorf("%s closes = %d, want exactly 1", name, got)
					}
				}
				if got := failedCloses.Load(); got != 1 {
					t.Errorf("failed store closes = %d, want exactly 1", got)
				}
				if got := sharedCloses.Load(); got != 0 {
					t.Errorf("live shared store closes = %d, want 0 before set close", got)
				}
				if err := generations.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				if got := sharedCloses.Load(); got != 1 {
					t.Errorf("shared store closes after set close = %d, want exactly 1", got)
				}
			})
		}
	})

	t.Run("abort_before_publish_retains_caller_ownership", func(t *testing.T) {
		generations := NewGenerationSet()
		candidate, err := generations.TryStartCandidate()
		if err != nil {
			t.Fatalf("TryStartCandidate: %v", err)
		}
		fresh, freshCloses := newTestGenerationStore("fresh")
		candidate.Abort()
		if got := freshCloses.Load(); got != 0 {
			t.Fatalf("aborted unused store closes = %d, want 0", got)
		}
		publishTestGeneration(t, generations, testGenerationSpec(1, map[string]*GenerationStore{"flags": fresh}))
		if got := freshCloses.Load(); got != 0 {
			t.Fatalf("published store closes before set close = %d, want 0", got)
		}
		if err := generations.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if got := freshCloses.Load(); got != 1 {
			t.Fatalf("published store closes after set close = %d, want exactly 1", got)
		}
	})

	t.Run("validation_joins_store_close_error", func(t *testing.T) {
		generations := NewGenerationSet()
		candidate, err := generations.TryStartCandidate()
		if err != nil {
			t.Fatalf("TryStartCandidate: %v", err)
		}
		closeErr := errors.New("candidate store close sentinel")
		var closes atomic.Int64
		store := NewGenerationStore("fresh", func() error {
			closes.Add(1)
			return closeErr
		})
		spec := testGenerationSpec(1, map[string]*GenerationStore{"flags": store})
		spec.FlagSpecVersion = ""
		const wantValidation = "generation: flag spec version is required"
		err = candidate.Publish(spec)
		if err == nil || !errors.Is(err, closeErr) || !strings.Contains(err.Error(), wantValidation) {
			t.Fatalf("Publish error = %v, want validation text %q and close sentinel", err, wantValidation)
		}
		if got := closes.Load(); got != 1 {
			t.Fatalf("store closes = %d, want exactly 1", got)
		}
		if err := candidate.Publish(spec); !errors.Is(err, ErrGenerationCandidateComplete) {
			t.Fatalf("repeated Publish error = %v, want ErrGenerationCandidateComplete", err)
		}
		if got := closes.Load(); got != 1 {
			t.Fatalf("store closes after repeated Publish = %d, want exactly 1", got)
		}
	})
}

func TestGenerationPublicationRejectsStaleAndForeignCandidates(t *testing.T) {
	tests := []struct {
		name   string
		number int64
		mutate func(*GenerationSpec)
	}{
		{name: "stale generation", number: 1},
		{name: "equal generation", number: 2},
		{name: "foreign cell", number: 3, mutate: func(spec *GenerationSpec) { spec.Identity.CellReference = "cell-b" }},
		{name: "foreign environment", number: 3, mutate: func(spec *GenerationSpec) { spec.Identity.EnvironmentID = "environment-b" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			generations := NewGenerationSet()
			defer func() {
				if err := generations.Close(); err != nil {
					t.Errorf("Close: %v", err)
				}
			}()
			publishTestGeneration(t, generations, testGenerationSpec(2, map[string]*GenerationStore{}))
			rejectedStore, closes := newTestGenerationStore("rejected")
			spec := testGenerationSpec(test.number, map[string]*GenerationStore{"flags": rejectedStore})
			if test.mutate != nil {
				test.mutate(&spec)
			}
			candidate, err := generations.TryStartCandidate()
			if err != nil {
				t.Fatalf("TryStartCandidate: %v", err)
			}
			err = candidate.Publish(spec)
			if !errors.Is(err, ErrGenerationInvalidPublication) {
				t.Fatalf("publication error = %v, want ErrGenerationInvalidPublication", err)
			}
			if err := candidate.Publish(spec); !errors.Is(err, ErrGenerationCandidateComplete) {
				t.Fatalf("reusing rejected candidate error = %v, want ErrGenerationCandidateComplete", err)
			}
			if closes.Load() != 1 {
				t.Fatalf("rejected candidate store closes = %d, want exactly 1", closes.Load())
			}
			pin, err := generations.Pin()
			if err != nil {
				t.Fatalf("Pin after rejected publication: %v", err)
			}
			snapshot, err := pin.Snapshot()
			if err != nil {
				t.Fatalf("Snapshot after rejected publication: %v", err)
			}
			if snapshot.Identity != testGenerationSpec(2, nil).Identity {
				t.Fatalf("current identity changed after rejection: %+v", snapshot.Identity)
			}
			if err := pin.Release(); err != nil {
				t.Fatalf("Release current pin: %v", err)
			}
			publishTestGeneration(t, generations, testGenerationSpec(3, map[string]*GenerationStore{}))
		})
	}
}

func TestGenerationPublishDistinguishesPostPublicationCleanup(t *testing.T) {
	closeErr := errors.New("previous store close failed")
	generations := NewGenerationSet()
	publishTestGeneration(t, generations, testGenerationSpec(1, map[string]*GenerationStore{
		"flags": NewGenerationStore("previous", func() error { return closeErr }),
	}))
	candidate, err := generations.TryStartCandidate()
	if err != nil {
		t.Fatalf("TryStartCandidate: %v", err)
	}
	err = candidate.Publish(testGenerationSpec(2, map[string]*GenerationStore{
		"flags": NewGenerationStore("next", nil),
	}))
	var cleanupErr *postPublicationCleanupError
	if !errors.As(err, &cleanupErr) {
		t.Fatalf("post-publication error = %T %v, want postPublicationCleanupError", err, err)
	}
	wantText := `generation: close store "flags": previous store close failed`
	if !errors.Is(err, closeErr) || err.Error() != wantText {
		t.Fatalf("post-publication error lost close identity or text: %v", err)
	}
	if errors.Is(err, ErrGenerationClosed) || errors.Is(err, ErrGenerationInvalidPublication) {
		t.Fatalf("post-publication cleanup reused a pre-publication sentinel: %v", err)
	}
	pin, err := generations.Pin()
	if err != nil {
		t.Fatalf("Pin published generation: %v", err)
	}
	snapshot, err := pin.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot published generation: %v", err)
	}
	if snapshot.Identity.Number != 2 || snapshot.Stores["flags"] != "next" {
		t.Fatalf("new generation is not usable: %+v", snapshot)
	}
	if err := pin.Release(); err != nil {
		t.Fatalf("Release published generation: %v", err)
	}

	invalidCandidate, err := generations.TryStartCandidate()
	if err != nil {
		t.Fatalf("TryStartCandidate for invalid publication: %v", err)
	}
	err = invalidCandidate.Publish(testGenerationSpec(2, map[string]*GenerationStore{}))
	if !errors.Is(err, ErrGenerationInvalidPublication) {
		t.Fatalf("invalid publication error = %v, want ErrGenerationInvalidPublication", err)
	}
	cleanupErr = nil
	if errors.As(err, &cleanupErr) {
		t.Fatalf("pre-publication invalidity was misclassified as cleanup: %v", err)
	}
	if err := generations.Close(); err != nil {
		t.Fatalf("Close generations: %v", err)
	}

	closed := NewGenerationSet()
	closedCandidate, err := closed.TryStartCandidate()
	if err != nil {
		t.Fatalf("TryStartCandidate before close: %v", err)
	}
	if err := closed.Close(); err != nil {
		t.Fatalf("Close before publication: %v", err)
	}
	err = closedCandidate.Publish(testGenerationSpec(1, map[string]*GenerationStore{}))
	if !errors.Is(err, ErrGenerationClosed) {
		t.Fatalf("closed publication error = %v, want ErrGenerationClosed", err)
	}
	cleanupErr = nil
	if errors.As(err, &cleanupErr) {
		t.Fatalf("pre-publication close was misclassified as cleanup: %v", err)
	}
}
