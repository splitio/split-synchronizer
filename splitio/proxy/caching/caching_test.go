package caching

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/splitio/gincache"
	"github.com/splitio/go-split-commons/v10/dtos"

	"github.com/gin-gonic/gin"

	"github.com/stretchr/testify/assert"
)

func TestCacheKeysDoNotOverlap(t *testing.T) {

	url1, _ := url.Parse("http://proxy.split.io/api/spitChanges?since=-1")
	c1 := &gin.Context{Request: &http.Request{URL: url1}}

	url2, _ := url.Parse("http://proxy.split.io/api/spitChanges?s=1.1&since=-1")
	c2 := &gin.Context{Request: &http.Request{URL: url2}}

	assert.NotEqual(t, keyFactoryFN(c1), keyFactoryFN(c2))
}

func TestSegmentSurrogates(t *testing.T) {
	assert.Equal(t, segmentPrefix+"segment1", MakeSurrogateForSegmentChanges("segment1"))
	assert.NotEqual(t, MakeSurrogateForSegmentChanges("segment1"), MakeSurrogateForSegmentChanges("segment2"))
}

func TestMySegmentKeyGeneration(t *testing.T) {
	entries := MakeMySegmentsEntries("k1")
	assert.Equal(t, "/api/mySegments/k1", entries[0])
	assert.Equal(t, "gzip::/api/mySegments/k1", entries[1])
}

func TestMySegmentsSurrogates(t *testing.T) {
	assert.Equal(t, []string(nil), MakeSurrogateForMySegments([]dtos.MySegmentDTO{{Name: "segment1"}, {Name: "segment2"}}))
}

type cacheFactorySpy struct {
	options    []gincache.Options
	middleware *gincache.Middleware
}

func installCacheFactorySpy(t *testing.T) *cacheFactorySpy {
	t.Helper()
	spy := &cacheFactorySpy{middleware: &gincache.Middleware{}}
	previous := ginCacheFactory
	ginCacheFactory = func(options *gincache.Options) *gincache.Middleware {
		spy.options = append(spy.options, *options)
		return spy.middleware
	}
	t.Cleanup(func() { ginCacheFactory = previous })
	return spy
}

func TestMakeProxyCacheDefaults(t *testing.T) {
	spy := installCacheFactorySpy(t)
	if cache := MakeProxyCache(); cache != spy.middleware {
		t.Fatal("legacy constructor did not use the cache factory")
	}
	cache, err := MakeProxyCacheWithSize(0)
	if err != nil || cache != spy.middleware {
		t.Fatalf("MakeProxyCacheWithSize(0) = %v, %v", cache, err)
	}
	if len(spy.options) != 2 {
		t.Fatalf("factory calls = %d, want 2", len(spy.options))
	}
	for _, options := range spy.options {
		if options.Size != cacheSize || !options.SuccessfulOnly {
			t.Fatalf("factory options = %+v, want Size=%d and SuccessfulOnly", options, cacheSize)
		}
	}
}

func TestMakeProxyCacheWithSizeUsesExactAllocationHint(t *testing.T) {
	spy := installCacheFactorySpy(t)
	for _, size := range []int64{1, 2, 100000} {
		cache, err := MakeProxyCacheWithSize(size)
		if err != nil || cache != spy.middleware {
			t.Fatalf("MakeProxyCacheWithSize(%d) = %v, %v", size, cache, err)
		}
	}
	if len(spy.options) != 3 {
		t.Fatalf("factory calls = %d, want 3", len(spy.options))
	}
	for idx, size := range []int{1, 2, 100000} {
		if spy.options[idx].Size != size || !spy.options[idx].SuccessfulOnly {
			t.Fatalf("options[%d] = %+v, want Size=%d and SuccessfulOnly", idx, spy.options[idx], size)
		}
	}
}

func TestMakeProxyCacheWithSizeRejectsInvalidSizes(t *testing.T) {
	spy := installCacheFactorySpy(t)
	for _, testCase := range []struct {
		size        int64
		wantMessage []string
	}{
		{size: -1, wantMessage: []string{"http cache size must be non-negative"}},
		{size: 100001, wantMessage: []string{"httpCacheSize", "100000"}},
		{size: 1000000, wantMessage: []string{"httpCacheSize", "100000"}},
	} {
		cache, err := MakeProxyCacheWithSize(testCase.size)
		if err == nil || cache != nil {
			t.Fatalf("MakeProxyCacheWithSize(%d) = %v, %v; want nil, error", testCase.size, cache, err)
		}
		for _, message := range testCase.wantMessage {
			assert.Contains(t, err.Error(), message)
		}
	}
	if len(spy.options) != 0 {
		t.Fatalf("invalid sizes reached factory %d times", len(spy.options))
	}

	maxInt := int64(^uint(0) >> 1)
	normalized, err := normalizeCacheSize(maxInt)
	if err == nil || normalized != 0 {
		t.Fatalf("normalizeCacheSize(MaxInt) = %d, %v; want maximum error", normalized, err)
	}
	assert.Contains(t, err.Error(), "httpCacheSize")
	assert.Contains(t, err.Error(), "100000")
	if maxInt < int64(^uint64(0)>>1) {
		normalized, err = normalizeCacheSize(int64(uint64(maxInt) + 1))
		if err == nil || normalized != 0 {
			t.Fatalf("normalizeCacheSize(MaxInt+1) = %d, %v; want range error", normalized, err)
		}
		assert.Contains(t, err.Error(), "http cache size exceeds platform int range")
	}
	if len(spy.options) != 0 {
		t.Fatalf("range checks reached factory %d times", len(spy.options))
	}
}

func TestMakeProxyCacheWithSizeCapacity(t *testing.T) {
	for _, testCase := range []struct {
		size     int64
		keyCount int
	}{
		{size: 1, keyCount: 2},
		{size: 2, keyCount: 3},
	} {
		t.Run(fmt.Sprintf("size_%d", testCase.size), func(t *testing.T) {
			assertCacheCapacity(t, testCase.size, testCase.keyCount)
		})
	}
}

func assertCacheCapacity(t *testing.T, size int64, keyCount int) {
	t.Helper()
	cache, err := MakeProxyCacheWithSize(size)
	if err != nil {
		t.Fatalf("MakeProxyCacheWithSize(%d) returned an error: %v", size, err)
	}

	handlerCalls := 0
	failMisses := false
	router := gin.New()
	router.Use(cache.Handle)
	router.GET("/api/splitChanges", func(ctx *gin.Context) {
		handlerCalls++
		if failMisses {
			ctx.String(http.StatusInternalServerError, "miss")
			return
		}
		ctx.String(http.StatusOK, "cached")
	})

	request := func(key int) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/splitChanges?key=%d", key), nil)
		router.ServeHTTP(response, req)
		return response
	}

	for key := 0; key < keyCount; key++ {
		if response := request(key); response.Code != http.StatusOK {
			t.Fatalf("population request %d returned status %d", key, response.Code)
		}
	}
	if handlerCalls != keyCount {
		t.Fatalf("population handler calls = %d, want %d", handlerCalls, keyCount)
	}

	failMisses = true
	cachedResponses := 0
	misses := 0
	for key := 0; key < keyCount; key++ {
		switch response := request(key); response.Code {
		case http.StatusOK:
			cachedResponses++
		case http.StatusInternalServerError:
			misses++
		default:
			t.Fatalf("probe request %d returned unexpected status %d", key, response.Code)
		}
	}
	if cachedResponses != int(size) || misses != keyCount-int(size) {
		t.Fatalf("probe results = %d cached, %d misses; want %d cached, %d misses", cachedResponses, misses, size, keyCount-int(size))
	}
	if handlerCalls != keyCount+misses {
		t.Fatalf("total handler calls = %d, want %d", handlerCalls, keyCount+misses)
	}
}
