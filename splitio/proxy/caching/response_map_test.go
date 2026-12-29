package caching_test

import (
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	. "github.com/splitio/split-synchronizer/v5/splitio/proxy/caching"
)

func TestResponseMapIsolationAndAdmission(t *testing.T) {
	baseKey := testGenerationKey(t)
	baseResponse := cacheableGenerationResponse(baseKey, "old")

	t.Run("identity", func(t *testing.T) {
		variants := map[string]func(GenerationKey) GenerationKey{
			"cell":           func(key GenerationKey) GenerationKey { key.Cell = "cell-b"; return key },
			"generation":     func(key GenerationKey) GenerationKey { key.Generation++; return key },
			"revision":       func(key GenerationKey) GenerationKey { key.Revision++; return key },
			"spec":           func(key GenerationKey) GenerationKey { key.Spec = "1.2"; return key },
			"route":          func(key GenerationKey) GenerationKey { key.Route = "segmentChanges"; return key },
			"path":           func(key GenerationKey) GenerationKey { key.Path = "/api/other"; return key },
			"query":          func(key GenerationKey) GenerationKey { key.Query = "since=5"; return key },
			"selection":      func(key GenerationKey) GenerationKey { key.Selection = "a"; return key },
			"representation": func(key GenerationKey) GenerationKey { key.Representation = "flags"; return key },
			"encoding":       func(key GenerationKey) GenerationKey { key.Encoding = "identity"; return key },
		}
		for name, mutate := range variants {
			t.Run(name, func(t *testing.T) {
				responses := NewResponseMap(4, 1<<20)
				if !responses.Put(baseResponse) {
					t.Fatal("base response was not inserted")
				}
				if _, hit := responses.Get(mutate(baseKey)); hit {
					t.Fatal("response crossed a request or generation identity boundary")
				}
				if got, hit := responses.Get(baseKey); !hit || string(got.Body) != "old" {
					t.Fatalf("base response = %q, %v", got.Body, hit)
				}
			})
		}
	})

	t.Run("ineligible", func(t *testing.T) {
		tests := map[string]func(GenerationResponse) GenerationResponse{
			"unsuccessful": func(response GenerationResponse) GenerationResponse { response.Successful = false; return response },
			"negative":     func(response GenerationResponse) GenerationResponse { response.Negative = true; return response },
			"non_2xx": func(response GenerationResponse) GenerationResponse {
				response.StatusCode = http.StatusInternalServerError
				return response
			},
		}
		for name, mutate := range tests {
			t.Run(name, func(t *testing.T) {
				responses := NewResponseMap(1, 1<<20)
				if responses.Put(mutate(baseResponse)) {
					t.Fatal("ineligible response was inserted")
				}
				if _, hit := responses.Get(baseKey); hit {
					t.Fatal("ineligible response was returned")
				}
			})
		}
	})

	t.Run("deep_copy", func(t *testing.T) {
		responses := NewResponseMap(2, 1<<20)
		input := baseResponse
		if !responses.Put(input) {
			t.Fatal("response was not inserted")
		}
		input.Body[0] = 'X'
		input.Header.Set("Content-Type", "text/plain")
		input.UpperCursors["flags"] = 99
		got, hit := responses.Get(baseKey)
		if !hit || string(got.Body) != "old" || got.Header.Get("Content-Type") != "application/json" || got.UpperCursors["flags"] != 1 {
			t.Fatalf("stored response aliased input: %#v", got)
		}
		got.Body[0] = 'Y'
		got.Header.Set("Content-Type", "text/plain")
		got.UpperCursors["flags"] = 100
		again, _ := responses.Get(baseKey)
		if string(again.Body) != "old" || again.Header.Get("Content-Type") != "application/json" || again.UpperCursors["flags"] != 1 {
			t.Fatalf("returned response aliased stored state: %#v", again)
		}
	})

	t.Run("same_key_replacement_accounting", func(t *testing.T) {
		replacement := cacheableGenerationResponse(baseKey, "replacement")
		responses := NewResponseMap(1, RetainedGenerationResponseSize(replacement))
		if !responses.Put(baseResponse) || !responses.Put(replacement) {
			t.Fatal("same-key replacement was refused by stale byte accounting")
		}
		if got, hit := responses.Get(baseKey); !hit || string(got.Body) != "replacement" {
			t.Fatalf("replacement = %q, %v", got.Body, hit)
		}
	})
}

func TestResponseMapBoundsAndConcurrency(t *testing.T) {
	t.Run("entry_full_does_not_evict", func(t *testing.T) {
		responses := NewResponseMap(2, 1<<20)
		first := cacheableGenerationResponse(testGenerationKey(t), "first")
		second := first
		second.Key.Route = "second"
		third := first
		third.Key.Route = "third"
		if !responses.Put(first) || !responses.Put(second) {
			t.Fatal("initial entries were refused")
		}
		if responses.Put(third) {
			t.Fatal("entry-full map inserted a new key")
		}
		if got, hit := responses.Get(first.Key); !hit || string(got.Body) != "first" {
			t.Fatal("entry-full insertion evicted the first value")
		}
		if _, hit := responses.Get(third.Key); hit {
			t.Fatal("refused third value became visible")
		}
	})

	t.Run("byte_full_and_oversized_do_not_evict", func(t *testing.T) {
		first := cacheableGenerationResponse(testGenerationKey(t), "first")
		size := RetainedGenerationResponseSize(first)
		responses := NewResponseMap(4, size)
		if !responses.Put(first) {
			t.Fatal("response at the byte cap was refused")
		}
		second := first
		second.Key.Route = "second"
		if responses.Put(second) {
			t.Fatal("byte-full map inserted another key")
		}
		if got, hit := responses.Get(first.Key); !hit || string(got.Body) != "first" {
			t.Fatal("byte-full insertion evicted the existing value")
		}
		oversized := NewResponseMap(1, size-1)
		if oversized.Put(first) {
			t.Fatal("oversized response was inserted")
		}
	})

	t.Run("non_positive_limits_disable_insertion", func(t *testing.T) {
		response := cacheableGenerationResponse(testGenerationKey(t), "body")
		for _, limits := range [][2]int64{{0, 10}, {1, 0}, {-1, 10}, {1, -1}} {
			responses := NewResponseMap(int(limits[0]), limits[1])
			if responses.Put(response) {
				t.Fatalf("limits %v inserted a response", limits)
			}
		}
	})

	t.Run("concurrent_access_stays_bounded", func(t *testing.T) {
		const (
			maxEntries = 64
			keyCount   = 128
		)
		responses := NewResponseMap(maxEntries, 1<<20)
		baseKey := testGenerationKey(t)
		start := make(chan struct{})
		writersDone := make(chan struct{})
		errs := make(chan error, 1)
		var accepted atomic.Int64
		var writers sync.WaitGroup
		writers.Add(2)
		for worker := 0; worker < 2; worker++ {
			go func(worker int) {
				defer writers.Done()
				<-start
				for i := worker; i < keyCount; i += 2 {
					response := cacheableGenerationResponse(baseKey, fmt.Sprintf("body-%03d", i))
					response.Key.Route = fmt.Sprintf("route-%03d", i)
					if responses.Put(response) {
						accepted.Add(1)
					}
				}
				for i := 0; i < 32; i++ {
					shared := cacheableGenerationResponse(baseKey, "body-000")
					shared.Key.Route = "route-000"
					responses.Put(shared)
				}
			}(worker)
		}
		go func() {
			writers.Wait()
			close(writersDone)
		}()

		var readers sync.WaitGroup
		readers.Add(2)
		for reader := 0; reader < 2; reader++ {
			go func(reader int) {
				defer readers.Done()
				<-start
				for iteration := 0; ; iteration++ {
					select {
					case <-writersDone:
						return
					default:
					}
					index := (reader + iteration) % keyCount
					for _, index := range []int{index, 0} {
						key := baseKey
						key.Route = fmt.Sprintf("route-%03d", index)
						got, hit := responses.Get(key)
						if hit && string(got.Body) != fmt.Sprintf("body-%03d", index) {
							select {
							case errs <- fmt.Errorf("route %d body = %q", index, got.Body):
							default:
							}
							return
						}
					}
				}
			}(reader)
		}
		close(start)
		writers.Wait()
		readers.Wait()
		select {
		case err := <-errs:
			t.Fatal(err)
		default:
		}
		if got := accepted.Load(); got != maxEntries {
			t.Fatalf("accepted distinct insertions = %d, want %d", got, maxEntries)
		}

		hits := 0
		for i := 0; i < keyCount; i++ {
			key := baseKey
			key.Route = fmt.Sprintf("route-%03d", i)
			got, hit := responses.Get(key)
			if !hit {
				continue
			}
			hits++
			if want := fmt.Sprintf("body-%03d", i); string(got.Body) != want {
				t.Fatalf("route %d body = %q, want %q", i, got.Body, want)
			}
		}
		if hits != maxEntries {
			t.Fatalf("concurrent map retained %d entries, want %d", hits, maxEntries)
		}
	})
}

func TestResponseMapGetChargedRefusalSkipsClone(t *testing.T) {
	key := GenerationKey{}
	response := GenerationResponse{Key: key, StatusCode: http.StatusOK, Body: []byte("body"), Successful: true}
	response.Body = make([]byte, 1<<20)
	responses := NewResponseMap(1, 1<<20)
	if !responses.Put(response) {
		t.Fatal("boundary response was not inserted")
	}
	var charged int64
	got, hit, err := responses.GetCharged(key, func(size int64) error {
		charged = size
		return nil
	})
	if err != nil || !hit || charged != 1<<20 || len(got.Body) != 1<<20 {
		t.Fatalf("charged lookup = %d bytes, %v, %d, %v", len(got.Body), hit, charged, err)
	}
	refused := errors.New("refused")
	if _, hit, err = responses.GetCharged(key, func(int64) error { return refused }); !hit || !errors.Is(err, refused) {
		t.Fatalf("refused lookup hit/error = %v/%v", hit, err)
	}
	// 100 clones would allocate 100 MiB; half of that leaves room for other goroutines and instrumentation.
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := 0; i < 100; i++ {
		_, _, _ = responses.GetCharged(key, func(int64) error { return refused })
	}
	runtime.ReadMemStats(&after)
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated >= 50<<20 {
		t.Fatalf("refused charges allocated %d bytes; clone must be skipped", allocated)
	}
}
