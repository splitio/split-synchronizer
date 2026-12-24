package caching_test

import (
	"net/http"
	"net/url"
	"testing"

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

	variants := map[string]func(*GenerationKey){
		"cell":           func(k *GenerationKey) { k.Cell = "cell-b" },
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
			if variant == key {
				t.Fatalf("variant %q did not change response identity", name)
			}
		})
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
