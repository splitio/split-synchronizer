package caching_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/splitio/split-synchronizer/v5/splitio/proxy/caching"
)

func testGenerationIdentity() GenerationIdentity {
	return GenerationIdentity{Cell: "cell-a", Incarnation: "inc-a", Generation: 1, Revision: 1, Spec: "1.3"}
}

func testRequestIdentity() RequestIdentity {
	return RequestIdentity{
		Route:          "splitChanges",
		Path:           "/api/splitChanges",
		Query:          url.Values{"since": {"-1"}, "sets": {"b,a"}},
		Selection:      []string{"b", "a"},
		Representation: "rules",
		Encoding:       "GZip",
	}
}

func testGenerationKey(t *testing.T) GenerationKey {
	t.Helper()
	key, err := NewGenerationKey(testGenerationIdentity(), testRequestIdentity())
	if err != nil {
		t.Fatalf("NewGenerationKey() error = %v", err)
	}
	return key
}

func cacheableGenerationResponse(key GenerationKey, body string) GenerationResponse {
	return GenerationResponse{
		Key:          key,
		StatusCode:   http.StatusOK,
		Header:       http.Header{"Content-Type": {"application/json"}},
		Body:         []byte(body),
		Successful:   true,
		Equivalent:   true,
		Published:    true,
		UpperCursors: CursorBounds{"flags": 1, "rules": 1},
	}
}

func TestGenerationCacheIsolationAndStaleInsertion(t *testing.T) {
	t.Run("full identity and handler-equivalent aliases", func(t *testing.T) {
		cache, err := NewGenerationCache(GenerationCacheLimits{MaxBytes: 1024, MaxCellBytes: 512, MaxEntries: 16})
		if err != nil {
			t.Fatal(err)
		}
		key := testGenerationKey(t)
		if !cache.Publish(key.GenerationIdentity) {
			t.Fatal("Publish() rejected the initial generation")
		}
		insertion, err := cache.BeginInsert(key)
		if err != nil {
			t.Fatal(err)
		}
		response := cacheableGenerationResponse(key, `{"splits":[]}`)
		if !insertion.Commit(response) {
			t.Fatal("Commit() rejected a current successful response")
		}
		response.Body[0] = 'X'

		aliasRequest := testRequestIdentity()
		aliasRequest.Query = url.Values{"sets": {"a,b"}, "since": {"-1"}}
		aliasRequest.Selection = []string{"a", "b"}
		aliasRequest.Encoding = "gzip"
		alias, err := NewGenerationKey(key.GenerationIdentity, aliasRequest)
		if err != nil {
			t.Fatal(err)
		}
		if alias != key {
			t.Fatalf("equivalent aliases produced different keys:\n%#v\n%#v", alias, key)
		}
		got, ok := cache.Get(alias)
		if !ok || string(got.Body) != `{"splits":[]}` {
			t.Fatalf("Get(alias) = %#v, %v", got, ok)
		}
		got.Body[0] = 'Y'
		again, _ := cache.Get(key)
		if string(again.Body) != `{"splits":[]}` {
			t.Fatal("a caller mutated retained cache bytes")
		}

		variants := map[string]func(*GenerationKey){
			"cell":           func(k *GenerationKey) { k.Cell = "cell-b" },
			"incarnation":    func(k *GenerationKey) { k.Incarnation = "inc-b" },
			"generation":     func(k *GenerationKey) { k.Generation++ },
			"revision":       func(k *GenerationKey) { k.Revision++ },
			"spec":           func(k *GenerationKey) { k.Spec = "1.2" },
			"selection":      func(k *GenerationKey) { k.Selection = "a" },
			"concrete path":  func(k *GenerationKey) { k.Path = "/api/splitChanges/other" },
			"query":          func(k *GenerationKey) { k.Query = "since=0" },
			"representation": func(k *GenerationKey) { k.Representation = "legacy" },
			"encoding":       func(k *GenerationKey) { k.Encoding = "identity" },
		}
		for name, mutate := range variants {
			t.Run(name, func(t *testing.T) {
				variant := key
				mutate(&variant)
				if _, ok := cache.Get(variant); ok {
					t.Fatalf("variant %q shared another identity's cache entry", name)
				}
			})
		}
	})

	t.Run("late generation and revision cannot insert", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			advance func(*GenerationIdentity)
		}{
			{name: "generation", advance: func(id *GenerationIdentity) { id.Generation++ }},
			{name: "revision", advance: func(id *GenerationIdentity) { id.Revision++ }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cache, _ := NewGenerationCache(GenerationCacheLimits{MaxBytes: 4096, MaxCellBytes: 4096, MaxEntries: 4})
				key := testGenerationKey(t)
				cache.Publish(key.GenerationIdentity)
				control, err := cache.BeginInsert(key)
				if err != nil {
					t.Fatal(err)
				}
				if !control.Commit(cacheableGenerationResponse(key, "current")) {
					t.Fatal("current-generation control did not fit")
				}
				pending, err := cache.BeginInsert(key)
				if err != nil {
					t.Fatal(err)
				}
				next := key.GenerationIdentity
				tc.advance(&next)
				if !cache.Publish(next) {
					t.Fatal("Publish() rejected a newer fence")
				}
				if pending.Commit(cacheableGenerationResponse(key, "stale")) {
					t.Fatal("stale completion inserted after a newer publication")
				}
				cached, ok := cache.Get(key)
				if !ok || string(cached.Body) != "current" {
					t.Fatal("stale completion replaced the current-generation control")
				}
			})
		}
	})

	t.Run("only current successful equivalent published results insert", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(*GenerationResponse)
		}{
			{name: "failed", mutate: func(r *GenerationResponse) { r.Successful = false }},
			{name: "negative", mutate: func(r *GenerationResponse) { r.Negative = true }},
			{name: "non-equivalent", mutate: func(r *GenerationResponse) { r.Equivalent = false }},
			{name: "rejected status", mutate: func(r *GenerationResponse) { r.StatusCode = http.StatusInternalServerError }},
			{name: "gone status", mutate: func(r *GenerationResponse) { r.StatusCode = http.StatusGone }},
			{name: "unpublished", mutate: func(r *GenerationResponse) { r.Published = false }},
			{name: "reset", mutate: func(r *GenerationResponse) { r.Reset = true }},
			{name: "mismatched key", mutate: func(r *GenerationResponse) { r.Key.Path = "/other" }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cache, _ := NewGenerationCache(GenerationCacheLimits{MaxBytes: 4096, MaxCellBytes: 4096, MaxEntries: 4})
				key := testGenerationKey(t)
				cache.Publish(key.GenerationIdentity)
				control, err := cache.BeginInsert(key)
				if err != nil {
					t.Fatal(err)
				}
				if !control.Commit(cacheableGenerationResponse(key, "eligible control")) {
					t.Fatal("eligible control did not fit")
				}
				pending, err := cache.BeginInsert(key)
				if err != nil {
					t.Fatal(err)
				}
				response := cacheableGenerationResponse(key, "not retained")
				tc.mutate(&response)
				if pending.Commit(response) {
					t.Fatal("ineligible response inserted")
				}
				cached, ok := cache.Get(key)
				if !ok || string(cached.Body) != "eligible control" {
					t.Fatal("ineligible response replaced the eligible control")
				}
			})
		}
	})

	t.Run("charged lookup reserves exact size before cloning", func(t *testing.T) {
		cache, err := NewGenerationCache(GenerationCacheLimits{MaxBytes: 4096, MaxCellBytes: 4096, MaxEntries: 4})
		if err != nil {
			t.Fatal(err)
		}
		key := testGenerationKey(t)
		cache.Publish(key.GenerationIdentity)
		pending, err := cache.BeginInsert(key)
		if err != nil {
			t.Fatal(err)
		}
		response := cacheableGenerationResponse(key, "charged lookup")
		if !pending.Commit(response) {
			t.Fatal("charged lookup fixture did not fit")
		}
		wantCharge := RetainedGenerationResponseSize(response)
		chargeCalls := 0
		got, hit, err := cache.GetCharged(key, func(size int64) error {
			chargeCalls++
			if size != wantCharge {
				t.Errorf("lookup charge = %d, want %d", size, wantCharge)
			}
			if stats := cache.Stats(); stats.Entries != 1 || stats.Pending != 0 {
				t.Errorf("charge callback observed locked or changed cache state: %#v", stats)
			}
			return nil
		})
		if err != nil || !hit || chargeCalls != 1 || string(got.Body) != "charged lookup" {
			t.Fatalf("charged lookup = %q, %v, %v, calls %d", got.Body, hit, err, chargeCalls)
		}
		got.Body[0] = 'X'
		retained, ok := cache.Get(key)
		if !ok || string(retained.Body) != "charged lookup" {
			t.Fatal("charged lookup shared mutable retained bytes")
		}

		refusal := errors.New("lookup charge refused")
		refused, hit, err := cache.GetCharged(key, func(size int64) error {
			if size != wantCharge {
				t.Errorf("refused lookup charge = %d, want %d", size, wantCharge)
			}
			return refusal
		})
		if !errors.Is(err, refusal) || !hit || refused.Body != nil || refused.Header != nil || refused.UpperCursors != nil {
			t.Fatalf("refused charged lookup = %#v, %v, %v", refused, hit, err)
		}
		missing := key
		missing.Path = "/missing"
		if _, hit, err := cache.GetCharged(missing, func(int64) error {
			t.Error("cache miss attempted a charge")
			return nil
		}); err != nil || hit {
			t.Fatalf("missing charged lookup = %v, %v", hit, err)
		}
	})

	t.Run("invalid request identities never share successful state", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(*RequestIdentity)
		}{
			{name: "duplicate scalar", mutate: func(r *RequestIdentity) { r.Query["since"] = []string{"-1", "0"} }},
			{name: "repeated sets", mutate: func(r *RequestIdentity) { r.Query["sets"] = []string{"a", "b"} }},
			{name: "selection mismatch", mutate: func(r *RequestIdentity) { r.Selection = []string{"different"} }},
			{name: "unsupported encoding", mutate: func(r *RequestIdentity) { r.Encoding = "br" }},
			{name: "missing concrete path", mutate: func(r *RequestIdentity) { r.Path = "" }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				request := testRequestIdentity()
				tc.mutate(&request)
				if _, err := NewGenerationKey(testGenerationIdentity(), request); err == nil {
					t.Fatal("invalid request identity was accepted")
				}
			})
		}
	})
}

func TestGenerationCacheBoundsAndDrain(t *testing.T) {
	cache, err := NewGenerationCache(GenerationCacheLimits{MaxBytes: 16384, MaxCellBytes: 8192, MaxEntries: 2})
	if err != nil {
		t.Fatal(err)
	}
	key := testGenerationKey(t)
	key.Path = "/one"
	cache.Publish(key.GenerationIdentity)
	put := func(k GenerationKey, body string) bool {
		pending, err := cache.BeginInsert(k)
		if err != nil {
			t.Fatalf("BeginInsert() error = %v", err)
		}
		return pending.Commit(cacheableGenerationResponse(k, body))
	}
	if !put(key, "aa") {
		t.Fatal("first entry was not inserted")
	}
	second := key
	second.Generation = 2
	second.Path = "/two"
	cache.Publish(second.GenerationIdentity)
	if !put(second, "bbbb") {
		t.Fatal("second entry was not inserted")
	}
	otherCell := key
	otherCell.Cell = "cell-b"
	otherCell.Path = "/three"
	cache.Publish(otherCell.GenerationIdentity)
	if !put(otherCell, "ccc") {
		t.Fatal("cross-cell entry was not inserted")
	}
	if _, ok := cache.Get(key); ok {
		t.Fatal("capacity eviction did not prefer the superseded generation")
	}
	if _, ok := cache.Get(second); !ok {
		t.Fatal("current generation was evicted before superseded data")
	}

	fourth := otherCell
	fourth.Path = "/four"
	if !put(fourth, "d") {
		t.Fatal("entry-secondary insertion failed")
	}
	stats := cache.Stats()
	if stats.Entries > 2 || stats.Bytes > 16384 || stats.CellBytes["cell-b"] > 8192 {
		t.Fatalf("cache exceeded hard bounds: %#v", stats)
	}

	oversized := otherCell
	oversized.Path = "/oversized"
	if put(oversized, strings.Repeat("x", 8192)) {
		t.Fatal("oversized entry was retained")
	}

	pendingKey := otherCell
	pendingKey.Path = "/pending"
	pending, err := cache.BeginInsert(pendingKey)
	if err != nil {
		t.Fatal(err)
	}
	commitDone := make(chan struct{})
	go func() {
		defer close(commitDone)
		next := pendingKey.GenerationIdentity
		next.Generation++
		cache.Publish(next)
		if pending.Commit(cacheableGenerationResponse(pendingKey, "late")) {
			t.Error("late pending insertion committed")
		}
	}()
	<-commitDone
	drained := make(chan error, 1)
	go func() { drained <- cache.Drain(context.Background()) }()
	select {
	case err := <-drained:
		if err != nil {
			t.Fatalf("Drain() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Drain() did not finish after pending insertion completion")
	}

	cancelled, cancel := context.WithCancel(context.Background())
	blocked, err := cache.BeginInsert(pendingKey)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := cache.Drain(cancelled); err != context.Canceled {
		t.Fatalf("Drain(cancelled) error = %v, want context.Canceled", err)
	}
	blocked.Abort()
	blocked.Abort()
	if err := cache.Drain(context.Background()); err != nil {
		t.Fatalf("Drain() after Abort() error = %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			cache.Get(otherCell)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			cache.Stats()
		}
	}()
	wg.Wait()

	t.Run("retained metadata counts against tiny body limits", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(*GenerationKey, *GenerationResponse)
		}{
			{name: "large header", mutate: func(_ *GenerationKey, response *GenerationResponse) {
				response.Header["X-Large"] = []string{strings.Repeat("h", 256)}
			}},
			{name: "large query", mutate: func(key *GenerationKey, response *GenerationResponse) {
				key.Query = "q=" + strings.Repeat("q", 256)
				response.Key = *key
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cache, err := NewGenerationCache(GenerationCacheLimits{MaxBytes: 1, MaxCellBytes: 1, MaxEntries: 2})
				if err != nil {
					t.Fatal(err)
				}
				key := testGenerationKey(t)
				cache.Publish(key.GenerationIdentity)
				response := cacheableGenerationResponse(key, "x")
				tc.mutate(&key, &response)
				pending, err := cache.BeginInsert(key)
				if err != nil {
					t.Fatal(err)
				}
				if pending.Commit(response) {
					t.Fatal("body-only accounting retained metadata beyond the byte ceiling")
				}
				if stats := cache.Stats(); stats.Bytes != 0 || stats.Entries != 0 || stats.Pending != 0 {
					t.Fatalf("rejected metadata insertion retained capacity: %#v", stats)
				}
			})
		}
	})

	t.Run("hot cell cannot evict idle cell reserved share", func(t *testing.T) {
		hotKey := testGenerationKey(t)
		hotKey.Path = "/hot-1"
		idleKey := hotKey
		idleKey.Cell = "cell-idle"
		idleKey.Path = "/idle"
		hotResponse := cacheableGenerationResponse(hotKey, strings.Repeat("h", 400))
		idleResponse := cacheableGenerationResponse(idleKey, strings.Repeat("i", 100))
		hotSize := RetainedGenerationResponseSize(hotResponse)
		idleSize := RetainedGenerationResponseSize(idleResponse)
		maxBytes := idleSize + 2*hotSize + hotSize/2
		cache, err := NewGenerationCache(GenerationCacheLimits{
			MaxBytes: maxBytes, MaxCellBytes: maxBytes, ReservedCellBytes: idleSize, MaxEntries: 8,
		})
		if err != nil {
			t.Fatal(err)
		}
		cache.Publish(hotKey.GenerationIdentity)
		cache.Publish(idleKey.GenerationIdentity)
		putResponse := func(response GenerationResponse) {
			t.Helper()
			pending, err := cache.BeginInsert(response.Key)
			if err != nil {
				t.Fatal(err)
			}
			if !pending.Commit(response) {
				t.Fatalf("response at %s was not inserted", response.Key.Path)
			}
		}
		putResponse(idleResponse)
		putResponse(hotResponse)
		secondHot := hotResponse
		secondHot.Key.Path = "/hot-2"
		putResponse(secondHot)
		thirdHot := hotResponse
		thirdHot.Key.Path = "/hot-3"
		putResponse(thirdHot)
		if _, ok := cache.Get(idleKey); !ok {
			t.Fatal("hot cell evicted the idle cell's protected reserved share")
		}
		if _, ok := cache.Get(hotKey); ok {
			t.Fatal("oldest hot entry was not evicted before protected idle data")
		}
		if _, ok := cache.Get(secondHot.Key); !ok {
			t.Fatal("newer hot entry was evicted")
		}
		if _, ok := cache.Get(thirdHot.Key); !ok {
			t.Fatal("new hot entry was not retained")
		}
	})

	t.Run("pending insertion drains across publication with pinned readers", func(t *testing.T) {
		fixture := newMountedCacheFixture(t, GenerationCacheLimits{MaxBytes: 8192, MaxCellBytes: 4096, ReservedCellBytes: 512, MaxEntries: 8})
		readerA, err := fixture.runtime.Pin(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		readerB, err := fixture.runtime.Pin(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		key := testGenerationKey(t)
		fixture.cache.Publish(key.GenerationIdentity)
		pending, err := fixture.cache.BeginInsert(key)
		if err != nil {
			t.Fatal(err)
		}
		drained := make(chan error, 1)
		go func() { drained <- fixture.cache.Drain(context.Background()) }()
		select {
		case err := <-drained:
			t.Fatalf("Drain finished with a pending pinned-reader insertion: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
		next := key.GenerationIdentity
		next.Generation++
		fixture.cache.Publish(next)
		if pending.Commit(cacheableGenerationResponse(key, "stale")) {
			t.Fatal("stale pending insertion committed while readers were pinned")
		}
		select {
		case err := <-drained:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Drain did not finish after the pinned insertion completed")
		}
		if readerA.(*mountedGenerationPin).SDKDependencies().SplitStorage == nil || readerB.(*mountedGenerationPin).SDKDependencies().SplitStorage == nil {
			t.Fatal("pinned reader lost its complete storage view during drain")
		}
		if err := readerA.Release(); err != nil {
			t.Fatal(err)
		}
		if err := readerB.Release(); err != nil {
			t.Fatal(err)
		}
		if fixture.runtime.releases.Load() != 2 || fixture.cache.Stats().Pending != 0 {
			t.Fatalf("pinned-reader drain leaked releases or pending work: releases %d, stats %#v", fixture.runtime.releases.Load(), fixture.cache.Stats())
		}
	})

	t.Run("concurrent commit eviction and readers retain hard bounds", func(t *testing.T) {
		cache, err := NewGenerationCache(GenerationCacheLimits{MaxBytes: 8192, MaxCellBytes: 4096, ReservedCellBytes: 512, MaxEntries: 8})
		if err != nil {
			t.Fatal(err)
		}
		base := testGenerationKey(t)
		cache.Publish(base.GenerationIdentity)
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for worker := 0; worker < 8; worker++ {
			wg.Add(1)
			go func(worker int) {
				defer wg.Done()
				for iteration := 0; iteration < 50; iteration++ {
					key := base
					key.Path = "/concurrent/" + string(rune('a'+worker)) + "/" + string(rune('a'+iteration%26))
					key.Generation = uint64(iteration%4 + 1)
					key.Revision = uint64(iteration % 3)
					cache.Publish(key.GenerationIdentity)
					pending, err := cache.BeginInsert(key)
					if err != nil {
						errs <- err
						return
					}
					pending.Commit(cacheableGenerationResponse(key, "concurrent"))
					cache.Get(key)
				}
			}(worker)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Error(err)
		}
		if err := cache.Drain(context.Background()); err != nil {
			t.Fatal(err)
		}
		stats := cache.Stats()
		if stats.Bytes > 8192 || stats.Entries > 8 || stats.Pending != 0 || stats.CellBytes["cell-a"] > 4096 {
			t.Fatalf("concurrent commit and eviction exceeded bounds: %#v", stats)
		}
	})

	t.Run("rejected charged commits preserve retained entries", func(t *testing.T) {
		commit := func(t *testing.T, cache *GenerationCache, response GenerationResponse) {
			t.Helper()
			cache.Publish(response.Key.GenerationIdentity)
			pending, err := cache.BeginInsert(response.Key)
			if err != nil {
				t.Fatal(err)
			}
			if !pending.Commit(response) {
				t.Fatal("fixture response did not fit")
			}
		}
		assertEntry := func(t *testing.T, cache *GenerationCache, key GenerationKey, want string) {
			t.Helper()
			cached, ok := cache.Get(key)
			if !ok || string(cached.Body) != want {
				t.Fatalf("retained entry = %q, %v; want %q, true", cached.Body, ok, want)
			}
		}
		assertStats := func(t *testing.T, cache *GenerationCache, want GenerationCacheStats) {
			t.Helper()
			if got := cache.Stats(); !reflect.DeepEqual(got, want) {
				t.Fatalf("cache accounting changed after rejection: got %#v, want %#v", got, want)
			}
		}

		t.Run("charge refusal preserves same key and eviction victim", func(t *testing.T) {
			key := testGenerationKey(t)
			key.Path = "/one"
			victim := key
			victim.Path = "/two"
			original := cacheableGenerationResponse(key, "old")
			victimResponse := cacheableGenerationResponse(victim, "victim")
			replacement := cacheableGenerationResponse(key, strings.Repeat("replacement", 2))
			limit := RetainedGenerationResponseSize(original) + RetainedGenerationResponseSize(victimResponse)
			cache, err := NewGenerationCache(GenerationCacheLimits{MaxBytes: limit, MaxCellBytes: limit, MaxEntries: 4})
			if err != nil {
				t.Fatal(err)
			}
			commit(t, cache, original)
			commit(t, cache, victimResponse)
			before := cache.Stats()
			pending, err := cache.BeginInsert(key)
			if err != nil {
				t.Fatal(err)
			}
			chargeCalls := 0
			committed := pending.CommitCharged(replacement, func(size int64) error {
				chargeCalls++
				if size != RetainedGenerationResponseSize(replacement) {
					t.Errorf("charge size = %d, want %d", size, RetainedGenerationResponseSize(replacement))
				}
				return errors.New("charge refused")
			})
			if committed || chargeCalls != 1 {
				t.Fatalf("rejected charge committed = %v, calls = %d", committed, chargeCalls)
			}
			assertEntry(t, cache, key, "old")
			assertEntry(t, cache, victim, "victim")
			assertStats(t, cache, before)
		})

		t.Run("fence advance during charge preserves same key", func(t *testing.T) {
			cache, err := NewGenerationCache(GenerationCacheLimits{MaxBytes: 4096, MaxCellBytes: 4096, MaxEntries: 4})
			if err != nil {
				t.Fatal(err)
			}
			key := testGenerationKey(t)
			original := cacheableGenerationResponse(key, "original")
			commit(t, cache, original)
			before := cache.Stats()
			pending, err := cache.BeginInsert(key)
			if err != nil {
				t.Fatal(err)
			}
			next := key.GenerationIdentity
			next.Revision++
			committed := pending.CommitCharged(cacheableGenerationResponse(key, "replacement"), func(int64) error {
				if !cache.Publish(next) {
					t.Fatal("newer fence was rejected")
				}
				return nil
			})
			if committed {
				t.Fatal("stale response committed after its charge")
			}
			assertEntry(t, cache, key, "original")
			assertStats(t, cache, before)
		})

		t.Run("partial capacity plan preserves every victim", func(t *testing.T) {
			incoming := testGenerationKey(t)
			incoming.Path = "/new"
			first := incoming
			first.Cell = "cell-b"
			first.Path = "/one"
			second := first
			second.Path = "/two"
			reserved := incoming
			reserved.Cell = "cell-c"
			reserved.Path = "/tri"
			responses := []GenerationResponse{
				cacheableGenerationResponse(first, "same"),
				cacheableGenerationResponse(second, "same"),
				cacheableGenerationResponse(reserved, "same"),
			}
			size := RetainedGenerationResponseSize(responses[0])
			for _, response := range responses[1:] {
				if got := RetainedGenerationResponseSize(response); got != size {
					t.Fatalf("fixture size = %d, want %d", got, size)
				}
			}
			cache, err := NewGenerationCache(GenerationCacheLimits{
				MaxBytes: 3 * size, MaxCellBytes: 2 * size, ReservedCellBytes: size, MaxEntries: 4,
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, response := range responses {
				commit(t, cache, response)
			}
			before := cache.Stats()
			cache.Publish(incoming.GenerationIdentity)
			pending, err := cache.BeginInsert(incoming)
			if err != nil {
				t.Fatal(err)
			}
			chargeCalls := 0
			committed := pending.CommitCharged(cacheableGenerationResponse(incoming, "larger"), func(int64) error {
				chargeCalls++
				return nil
			})
			if committed || chargeCalls != 0 {
				t.Fatalf("capacity rejection committed = %v, charge calls = %d", committed, chargeCalls)
			}
			for _, response := range responses {
				assertEntry(t, cache, response.Key, "same")
			}
			assertStats(t, cache, before)
		})
	})

	t.Run("charge callback can reenter cache without deadlock or double charge", func(t *testing.T) {
		cache, err := NewGenerationCache(GenerationCacheLimits{MaxBytes: 4096, MaxCellBytes: 4096, MaxEntries: 4})
		if err != nil {
			t.Fatal(err)
		}
		key := testGenerationKey(t)
		cache.Publish(key.GenerationIdentity)
		pending, err := cache.BeginInsert(key)
		if err != nil {
			t.Fatal(err)
		}
		response := cacheableGenerationResponse(key, "charged")
		wantCharge := RetainedGenerationResponseSize(response)
		chargeCalls := 0
		var chargedBytes int64
		committed := make(chan bool, 1)
		go func() {
			committed <- pending.CommitCharged(response, func(size int64) error {
				chargeCalls++
				chargedBytes = size
				stats := cache.Stats()
				if stats.Pending != 1 {
					return fmt.Errorf("reentrant stats pending = %d, want 1", stats.Pending)
				}
				return nil
			})
		}()
		select {
		case ok := <-committed:
			if !ok {
				t.Fatal("reentrant charge callback prevented insertion")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("charge callback deadlocked while re-entering cache stats")
		}
		if chargeCalls != 1 || chargedBytes != wantCharge {
			t.Fatalf("charge calls/bytes = %d/%d, want 1/%d", chargeCalls, chargedBytes, wantCharge)
		}
	})

	t.Run("blocking charge revalidates a concurrent stale fence", func(t *testing.T) {
		cache, err := NewGenerationCache(GenerationCacheLimits{MaxBytes: 4096, MaxCellBytes: 4096, MaxEntries: 4})
		if err != nil {
			t.Fatal(err)
		}
		key := testGenerationKey(t)
		cache.Publish(key.GenerationIdentity)
		pending, err := cache.BeginInsert(key)
		if err != nil {
			t.Fatal(err)
		}
		response := cacheableGenerationResponse(key, "stale")
		started := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		chargeCalls := 0
		var chargedBytes int64
		committed := make(chan bool, 1)
		go func() {
			committed <- pending.CommitCharged(response, func(size int64) error {
				chargeCalls++
				chargedBytes = size
				close(started)
				<-release
				return nil
			})
		}()
		<-started
		next := key.GenerationIdentity
		next.Generation++
		published := make(chan bool, 1)
		go func() { published <- cache.Publish(next) }()
		select {
		case ok := <-published:
			if !ok {
				t.Fatal("newer generation publication was rejected")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("publication deadlocked behind the foreign charge callback")
		}
		unblock()
		select {
		case ok := <-committed:
			if ok {
				t.Fatal("stale response inserted after its charge callback")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("stale charged insertion did not finish")
		}
		if chargeCalls != 1 || chargedBytes != RetainedGenerationResponseSize(response) {
			t.Fatalf("stale charge calls/bytes = %d/%d", chargeCalls, chargedBytes)
		}
		if stats := cache.Stats(); stats.Entries != 0 || stats.Bytes != 0 || stats.Pending != 0 {
			t.Fatalf("stale charged insertion retained state: %#v", stats)
		}
	})

	t.Run("blocking charge revalidates capacity before cloning", func(t *testing.T) {
		key := testGenerationKey(t)
		key.Path = "/one"
		response := cacheableGenerationResponse(key, "same")
		other := key
		other.Path = "/two"
		otherResponse := cacheableGenerationResponse(other, "same")
		size := RetainedGenerationResponseSize(response)
		if otherSize := RetainedGenerationResponseSize(otherResponse); otherSize != size {
			t.Fatalf("fixture sizes differ: %d and %d", size, otherSize)
		}
		cache, err := NewGenerationCache(GenerationCacheLimits{MaxBytes: size, MaxCellBytes: size, MaxEntries: 4})
		if err != nil {
			t.Fatal(err)
		}
		cache.Publish(key.GenerationIdentity)
		pending, err := cache.BeginInsert(key)
		if err != nil {
			t.Fatal(err)
		}
		started := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		chargeCalls := 0
		committed := make(chan bool, 1)
		go func() {
			committed <- pending.CommitCharged(response, func(int64) error {
				chargeCalls++
				close(started)
				<-release
				return nil
			})
		}()
		<-started
		otherCommitted := make(chan bool, 1)
		go func() {
			otherPending, err := cache.BeginInsert(other)
			if err != nil {
				otherCommitted <- false
				return
			}
			otherCommitted <- otherPending.Commit(otherResponse)
		}()
		select {
		case ok := <-otherCommitted:
			if !ok {
				t.Fatal("competing insertion did not fit the initial capacity")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("competing insertion deadlocked behind the charge callback")
		}
		unblock()
		select {
		case ok := <-committed:
			if !ok {
				t.Fatal("charged insertion could not revalidate feasible capacity")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("capacity-charged insertion did not finish")
		}
		stats := cache.Stats()
		if chargeCalls != 1 || stats.Bytes != size || stats.Entries != 1 || stats.Pending != 0 {
			t.Fatalf("charged insertion exceeded capacity or double charged: calls %d, stats %#v, size %d", chargeCalls, stats, size)
		}
		if _, ok := cache.Get(key); !ok {
			t.Fatal("charged response was not retained after capacity revalidation")
		}
		if _, ok := cache.Get(other); ok {
			t.Fatal("capacity revalidation retained both competing responses")
		}
	})

	t.Run("mounted ME routes retain controller cache ownership and bounds", func(t *testing.T) {
		assertMountedCacheRoutes(t, GenerationCacheLimits{MaxBytes: 32768, MaxCellBytes: 16384, ReservedCellBytes: 2048, MaxEntries: 8})
	})
}

func TestGenerationCachePrunesRetiredCellIncarnation(t *testing.T) {
	newCache := func(t *testing.T) *GenerationCache {
		t.Helper()
		cache, err := NewGenerationCache(GenerationCacheLimits{MaxBytes: 16384, MaxCellBytes: 8192, MaxEntries: 16})
		if err != nil {
			t.Fatal(err)
		}
		return cache
	}
	put := func(t *testing.T, cache *GenerationCache, key GenerationKey, body string) GenerationResponse {
		t.Helper()
		if !cache.Publish(key.GenerationIdentity) {
			t.Fatal("Publish() rejected a test generation")
		}
		pending, err := cache.BeginInsert(key)
		if err != nil {
			t.Fatal(err)
		}
		response := cacheableGenerationResponse(key, body)
		if !pending.Commit(response) {
			t.Fatal("Commit() rejected a cacheable test response")
		}
		return response
	}

	t.Run("exact incarnation pruning preserves unrelated state and accounting", func(t *testing.T) {
		cache := newCache(t)
		target := testGenerationKey(t)
		target.Path = "/target/one"
		targetSecond := target
		targetSecond.Path = "/target/two"
		otherIncarnation := target
		otherIncarnation.Incarnation = "inc-b"
		otherIncarnation.Path = "/other-incarnation"
		otherCell := target
		otherCell.Cell = "cell-b"
		otherCell.Path = "/other-cell"
		put(t, cache, target, "target one")
		put(t, cache, targetSecond, "target two")
		otherIncarnationResponse := put(t, cache, otherIncarnation, "other incarnation")
		otherCellResponse := put(t, cache, otherCell, "other cell")

		if err := cache.Prune(target.Cell, target.Incarnation); err != nil {
			t.Fatalf("Prune() error = %v", err)
		}
		for _, key := range []GenerationKey{target, targetSecond} {
			if _, ok := cache.Get(key); ok {
				t.Fatalf("Prune() retained target entry %s", key.Path)
			}
		}
		for _, key := range []GenerationKey{otherIncarnation, otherCell} {
			if _, ok := cache.Get(key); !ok {
				t.Fatalf("Prune() removed unrelated entry %s", key.Path)
			}
		}
		wantOtherIncarnationBytes := RetainedGenerationResponseSize(otherIncarnationResponse)
		wantOtherCellBytes := RetainedGenerationResponseSize(otherCellResponse)
		stats := cache.Stats()
		if stats.Entries != 2 || stats.Bytes != wantOtherIncarnationBytes+wantOtherCellBytes || stats.Pending != 0 ||
			len(stats.CellBytes) != 2 || stats.CellBytes[target.Cell] != wantOtherIncarnationBytes || stats.CellBytes[otherCell.Cell] != wantOtherCellBytes {
			t.Fatalf("Prune() accounting = %#v, want entries 2, bytes %d, cell bytes %d/%d", stats, wantOtherIncarnationBytes+wantOtherCellBytes, wantOtherIncarnationBytes, wantOtherCellBytes)
		}

		stale, err := cache.BeginInsert(target)
		if err != nil {
			t.Fatal(err)
		}
		if stale.Commit(cacheableGenerationResponse(target, "stale")) {
			t.Fatal("pruned incarnation retained its publication fence")
		}
	})

	t.Run("pending insertion refuses without mutation", func(t *testing.T) {
		cache := newCache(t)
		key := testGenerationKey(t)
		put(t, cache, key, "retained")
		pendingKey := key
		pendingKey.Path = "/pending"
		pending, err := cache.BeginInsert(pendingKey)
		if err != nil {
			t.Fatal(err)
		}
		before := cache.Stats()
		if err := cache.Prune(key.Cell, key.Incarnation); !errors.Is(err, ErrInsertionsPending) {
			pending.Abort()
			t.Fatalf("Prune() error = %v, want ErrInsertionsPending", err)
		}
		if after := cache.Stats(); !reflect.DeepEqual(after, before) {
			t.Fatalf("Prune() mutated stats while refusing: before %#v, after %#v", before, after)
		}
		if _, ok := cache.Get(key); !ok {
			t.Fatal("Prune() removed a retained entry while refusing")
		}
		if _, ok := cache.Get(pendingKey); ok {
			t.Fatal("pending response was visible before commit")
		}
		if !pending.Commit(cacheableGenerationResponse(pendingKey, "committed")) {
			t.Fatal("Prune() removed the fence while refusing")
		}
	})

	t.Run("post-drain cleanup permits fresh recreation", func(t *testing.T) {
		cache := newCache(t)
		key := testGenerationKey(t)
		put(t, cache, key, "retired")
		pendingKey := key
		pendingKey.Path = "/pending"
		pending, err := cache.BeginInsert(pendingKey)
		if err != nil {
			t.Fatal(err)
		}
		if err := cache.Prune(key.Cell, key.Incarnation); !errors.Is(err, ErrInsertionsPending) {
			pending.Abort()
			t.Fatalf("Prune() error = %v, want ErrInsertionsPending", err)
		}
		pending.Abort()
		if err := cache.Drain(context.Background()); err != nil {
			t.Fatalf("Drain() error = %v", err)
		}
		if err := cache.Prune(key.Cell, key.Incarnation); err != nil {
			t.Fatalf("Prune() after Drain() error = %v", err)
		}
		if _, ok := cache.Get(key); ok {
			t.Fatal("Prune() after Drain() retained the retired entry")
		}
		if stats := cache.Stats(); stats.Entries != 0 || stats.Bytes != 0 || stats.Pending != 0 || len(stats.CellBytes) != 0 {
			t.Fatalf("Prune() after Drain() left accounting state: %#v", stats)
		}

		if !cache.Publish(key.GenerationIdentity) {
			t.Fatal("Publish() rejected fresh recreation")
		}
		fresh, err := cache.BeginInsert(key)
		if err != nil {
			t.Fatal(err)
		}
		freshResponse := cacheableGenerationResponse(key, "fresh")
		if !fresh.Commit(freshResponse) {
			t.Fatal("fresh incarnation insertion was rejected")
		}
		got, ok := cache.Get(key)
		if !ok || string(got.Body) != "fresh" {
			t.Fatalf("Get() after recreation = %#v, %v", got, ok)
		}
		wantBytes := RetainedGenerationResponseSize(freshResponse)
		if stats := cache.Stats(); stats.Entries != 1 || stats.Bytes != wantBytes || stats.Pending != 0 || stats.CellBytes[key.Cell] != wantBytes {
			t.Fatalf("fresh recreation accounting = %#v, want one entry and %d bytes", stats, wantBytes)
		}
	})
}
