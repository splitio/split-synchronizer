package conf

import (
	"encoding/json"
	"strings"
	"testing"

	cconf "github.com/splitio/split-synchronizer/v5/splitio/common/conf"
)

func TestSelectedHTTPCacheSizeProvenance(t *testing.T) {
	zero := Main{}
	if zero.Server.CacheSizeSource != CacheSizeSourceUnspecified || zero.Server.SelectedHTTPCacheSize() != 0 {
		t.Fatalf("zero-valued config selected %d with source %d", zero.Server.SelectedHTTPCacheSize(), zero.Server.CacheSizeSource)
	}

	for _, size := range []int64{100000, 1000000} {
		raw := Main{Server: Server{CacheSize: size}}
		if raw.Server.CacheSizeSource != CacheSizeSourceUnspecified || raw.Server.SelectedHTTPCacheSize() != size {
			t.Fatalf("raw size %d selected %d with source %d", size, raw.Server.SelectedHTTPCacheSize(), raw.Server.CacheSizeSource)
		}
	}

	defaulted := Main{}
	if err := cconf.PopulateDefaults(&defaulted); err != nil {
		t.Fatal(err)
	}
	if defaulted.Server.CacheSize != DefaultHTTPCacheSize || defaulted.Server.CacheSizeSource != CacheSizeSourceDefault {
		t.Fatalf("defaulted cache = %d with source %d", defaulted.Server.CacheSize, defaulted.Server.CacheSizeSource)
	}
	if selected := defaulted.Server.SelectedHTTPCacheSize(); selected != 0 {
		t.Fatalf("unchanged defaults selected %d, want 0", selected)
	}

	defaulted.Server.SetHTTPCacheSize(DefaultHTTPCacheSize)
	if defaulted.Server.CacheSizeSource != CacheSizeSourceExplicit || defaulted.Server.SelectedHTTPCacheSize() != DefaultHTTPCacheSize {
		t.Fatalf("setter selected %d with source %d", defaulted.Server.SelectedHTTPCacheSize(), defaulted.Server.CacheSizeSource)
	}
}

func TestServerJSONTracksHTTPCacheSizePresence(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		json       string
		wantSize   int64
		wantSource int64
		wantSelect int64
	}{
		{name: "absent", json: `{}`, wantSize: DefaultHTTPCacheSize, wantSource: CacheSizeSourceDefault, wantSelect: 0},
		{name: "null", json: `{"httpCacheSize":null}`, wantSize: DefaultHTTPCacheSize, wantSource: CacheSizeSourceDefault, wantSelect: 0},
		{name: "zero", json: `{"httpCacheSize":0}`, wantSize: 0, wantSource: CacheSizeSourceExplicit, wantSelect: 0},
		{name: "boundary", json: `{"httpCacheSize":100000}`, wantSize: 100000, wantSource: CacheSizeSourceExplicit, wantSelect: 100000},
		{name: "oversized", json: `{"httpCacheSize":100001}`, wantSize: 100001, wantSource: CacheSizeSourceExplicit, wantSelect: 100001},
		{name: "explicit default", json: `{"httpCacheSize":1000000}`, wantSize: DefaultHTTPCacheSize, wantSource: CacheSizeSourceExplicit, wantSelect: DefaultHTTPCacheSize},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			server := Server{CacheSize: DefaultHTTPCacheSize, CacheSizeSource: CacheSizeSourceDefault}
			if err := json.Unmarshal([]byte(testCase.json), &server); err != nil {
				t.Fatalf("UnmarshalJSON returned an error: %v", err)
			}
			if server.CacheSize != testCase.wantSize || server.CacheSizeSource != testCase.wantSource || server.SelectedHTTPCacheSize() != testCase.wantSelect {
				t.Fatalf("cache = %d, source = %d, selected = %d; want %d, %d, %d",
					server.CacheSize, server.CacheSizeSource, server.SelectedHTTPCacheSize(), testCase.wantSize, testCase.wantSource, testCase.wantSelect)
			}
		})
	}
}

func TestServerJSONRejectsMetadataPropertyAndOmitsMetadata(t *testing.T) {
	server := Server{}
	if err := json.Unmarshal([]byte(`{"-":100000}`), &server); err == nil || !strings.Contains(err.Error(), `unknown field "-"`) {
		t.Fatalf("literal dash error = %v", err)
	}

	cfg := Main{}
	if err := cconf.PopulateDefaults(&cfg); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "CacheSizeSource") || strings.Contains(string(encoded), `"-":`) {
		t.Fatalf("marshaled config contains cache provenance metadata: %s", encoded)
	}
}
