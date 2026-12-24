package caching

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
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

func TestLateInsertAfterEvictBySurrogateIsNotServed(t *testing.T) {
	testLateInsertAfterEvictionIsNotServed(t, "/api/splitChanges", "/api/splitChanges", SplitSurrogate, func(cache gincache.CacheFlusher) {
		cache.EvictBySurrogate(SplitSurrogate)
	})
}

func TestLateInsertAfterDirectEvictIsNotServed(t *testing.T) {
	testLateInsertAfterEvictionIsNotServed(t, "/api/mySegments/:key", "/api/mySegments/k1", "", func(cache gincache.CacheFlusher) {
		cache.Evict("/api/mySegments/k1")
	})
}

func TestLateInsertAfterEvictAllIsNotServed(t *testing.T) {
	testLateInsertAfterEvictionIsNotServed(t, "/api/splitChanges", "/api/splitChanges", "", func(cache gincache.CacheFlusher) {
		cache.EvictAll()
	})
}

func testLateInsertAfterEvictionIsNotServed(t *testing.T, route string, requestPath string, surrogate string, evict func(gincache.CacheFlusher)) {
	cache := MakeProxyCache()
	router := gin.New()
	router.Use(cache.Handle)

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var handlerCalls atomic.Int32
	router.GET(route, func(ctx *gin.Context) {
		if surrogate != "" {
			ctx.Set(SurrogateContextKey, []string{surrogate})
		}
		if handlerCalls.Add(1) == 1 {
			close(firstStarted)
			<-releaseFirst
			ctx.String(http.StatusOK, "old-content")
			return
		}
		ctx.String(http.StatusOK, "new-content")
	})

	oldResponse := httptest.NewRecorder()
	oldRequestDone := make(chan struct{})
	go func() {
		router.ServeHTTP(oldResponse, httptest.NewRequest(http.MethodGet, requestPath, nil))
		close(oldRequestDone)
	}()

	<-firstStarted
	evict(cache)
	close(releaseFirst)
	<-oldRequestDone
	assert.Equal(t, "old-content", oldResponse.Body.String())

	newResponse := httptest.NewRecorder()
	router.ServeHTTP(newResponse, httptest.NewRequest(http.MethodGet, requestPath, nil))
	assert.Equal(t, int32(2), handlerCalls.Load(), "post-eviction request must invoke the handler")
	assert.Equal(t, "new-content", newResponse.Body.String(), "stale late-inserted content must not be served")
}
