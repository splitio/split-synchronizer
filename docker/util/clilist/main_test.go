package main

import (
	"encoding/json"
	"strings"
	"testing"

	cconf "github.com/splitio/split-synchronizer/v5/splitio/common/conf"
	proxy "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
)

func TestOptionCollectorSkipsIgnoredJSONFields(t *testing.T) {
	var collector OptionCollector
	VisitConfig(proxy.Main{}, collector.Collect)

	foundCacheSize := false
	for _, option := range collector.collected {
		if option.CliArg == "" || option.Env == "" || option.JSON == "" || option.JSON == "-" || option.JSON == "CacheSizeSource" {
			t.Fatalf("metadata produced an option: %+v", option)
		}
		if option.CliArg == "http-cache-size" {
			foundCacheSize = true
			if option.JSON != "httpCacheSize" || option.Env != "HTTP_CACHE_SIZE" || option.Default != "1000000" {
				t.Fatalf("http cache option = %+v", option)
			}
		}
	}
	if !foundCacheSize {
		t.Fatal("existing http-cache-size option was not generated")
	}

	cfg := proxy.Main{}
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
