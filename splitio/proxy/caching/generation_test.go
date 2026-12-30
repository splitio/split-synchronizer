package caching_test

import (
	"errors"
	"net/http"
	"net/url"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/splitio/split-synchronizer/v5/splitio/proxy/caching"
)

func testGenerationIdentity() GenerationIdentity {
	return GenerationIdentity{Cell: "cell-a", Generation: 1, Revision: 1, Spec: "1.3"}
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
		UpperCursors: CursorBounds{"flags": 1, "rules": 1},
	}
}

func TestGenerationKeyCanonicalization(t *testing.T) {
	key := testGenerationKey(t)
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
}

func TestNewGenerationKeyRejectsInvalidIdentities(t *testing.T) {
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

	identity := testGenerationIdentity()
	identity.Cell = ""
	if _, err := NewGenerationKey(identity, testRequestIdentity()); err == nil {
		t.Fatal("incomplete generation identity was accepted")
	}
}

func TestGenerationCacheGetChargedRefusalSkipsClone(t *testing.T) {
	t.Run("refused_large_response_skips_clone_allocation", func(t *testing.T) {
		key := testGenerationKey(t)
		response := cacheableGenerationResponse(key, strings.Repeat("x", 1<<20))
		responses := NewResponseMap(1, RetainedGenerationResponseSize(response))
		if !responses.Put(response) {
			t.Fatal("large test response was not inserted")
		}
		refused := errors.New("large return copy charge refused")
		chargeCalls := 0
		var chargedBytes int64
		charge := func(size int64) error {
			chargeCalls++
			chargedBytes = size
			return refused
		}
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		got, hit, err := responses.GetCharged(key, charge)
		runtime.ReadMemStats(&after)
		if err != refused {
			t.Fatalf("GetCharged() error = %v, want original refusal %v", err, refused)
		}
		if !hit || !reflect.DeepEqual(got, GenerationResponse{}) {
			t.Fatalf("GetCharged() response/hit = %#v/%v, want empty/true", got, hit)
		}
		if chargeCalls != 1 || chargedBytes != RetainedGenerationResponseSize(response) {
			t.Fatalf("charge calls/bytes = %d/%d, want 1/%d", chargeCalls, chargedBytes, RetainedGenerationResponseSize(response))
		}
		if allocated := after.TotalAlloc - before.TotalAlloc; allocated >= 512*1024 {
			t.Fatalf("refused GetCharged() allocated %d bytes, want less than %d", allocated, 512*1024)
		}
	})

	key := testGenerationKey(t)
	response := cacheableGenerationResponse(key, "retained response")
	responses := NewResponseMap(1, RetainedGenerationResponseSize(response))
	if !responses.Put(response) {
		t.Fatal("test response was not inserted")
	}

	refused := errors.New("return copy charge refused")
	wantCharge := RetainedGenerationResponseSize(response)
	chargeCalls := 0
	var chargedBytes int64
	reentryDone := make(chan struct{})
	var reentryOnce sync.Once
	var reentryResponse GenerationResponse
	var reentryHit bool
	startReentry := func() {
		reentryOnce.Do(func() {
			go func() {
				defer close(reentryDone)
				reentryResponse, reentryHit = responses.Get(key)
			}()
		})
	}
	awaitReentry := func(description string) {
		select {
		case <-reentryDone:
			if !reentryHit || !reflect.DeepEqual(reentryResponse, response) {
				t.Errorf("%s: reentrant Get() = %#v, %v", description, reentryResponse, reentryHit)
			}
		case <-time.After(2 * time.Second):
			t.Errorf("%s: charge callback could not re-enter ResponseMap.Get", description)
		}
	}
	t.Cleanup(func() {
		startReentry()
		awaitReentry("cleanup")
	})

	got, hit, err := responses.GetCharged(key, func(size int64) error {
		chargeCalls++
		chargedBytes = size
		startReentry()
		awaitReentry("charge callback")
		return refused
	})
	if err != refused {
		t.Fatalf("GetCharged() error = %v, want original refusal %v", err, refused)
	}
	if !hit {
		t.Fatal("GetCharged() reported a miss for a retained response")
	}
	if !reflect.DeepEqual(got, GenerationResponse{}) {
		t.Fatalf("GetCharged() response = %#v, want empty", got)
	}
	if chargeCalls != 1 || chargedBytes != wantCharge {
		t.Fatalf("charge calls/bytes = %d/%d, want 1/%d", chargeCalls, chargedBytes, wantCharge)
	}

	ordinary, hit := responses.Get(key)
	if !hit || !reflect.DeepEqual(ordinary, response) {
		t.Fatalf("ordinary Get() after refusal = %#v, %v", ordinary, hit)
	}
}
