package caching

import (
	"errors"
	"fmt"
	"strings"

	"github.com/splitio/gincache"
	"github.com/splitio/go-split-commons/v10/dtos"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"

	"github.com/gin-gonic/gin"
)

const (
	// SurrogateContextKey is the gin context key used to store surrogates generated on each response
	SurrogateContextKey = "surrogates"

	// StickyContextKey should be set to (boolean) true whenever we want an entry to be kept in cache when making room
	// for new entries
	StickyContextKey = gincache.StickyEntry

	// SplitSurrogate key (we only need one, since all splitChanges should be expired when an update is processed)
	SplitSurrogate = "sp"

	// MembershipsSurrogate key (we only need one, since all memberships should be expired when an update is processed)
	MembershipsSurrogate = "mem"

	// AuthSurrogate key (having push disabled, it's safe to cache this and return it on all requests)
	AuthSurrogate = "au"

	segmentPrefix = "se::"
)

const (
	cacheSize            = pconf.DefaultHTTPCacheSize
	maxExplicitCacheSize = 100000
)

type cacheFactory func(options *gincache.Options) *gincache.Middleware

var ginCacheFactory cacheFactory = gincache.New

// MakeSurrogateForSegmentChanges creates a surrogate key for the segment being queried
func MakeSurrogateForSegmentChanges(segmentName string) string {
	return segmentPrefix + segmentName
}

// MakeSurrogateForMySegments creates a list surrogate keys for all the segments involved
func MakeSurrogateForMySegments(mysegments []dtos.MySegmentDTO) []string {
	// Since we are now evicting individually for every updated key, we don't need surrogates for mySegments
	return nil
}

// MakeMySegmentsEntry create a cache entry key for mysegments
func MakeMySegmentsEntries(key string) []string {
	return []string{
		"/api/mySegments/" + key,
		"gzip::/api/mySegments/" + key,
	}
}

// MakeProxyCache creates and configures a split-proxy-ready cache
func MakeProxyCache() *gincache.Middleware {
	return makeProxyCache(cacheSize, ginCacheFactory)
}

// MakeProxyCacheWithSize creates a split-proxy-ready cache with the configured entry capacity.
func MakeProxyCacheWithSize(size int64) (*gincache.Middleware, error) {
	return makeProxyCacheWithFactory(size, ginCacheFactory)
}

func makeProxyCacheWithFactory(size int64, factory cacheFactory) (*gincache.Middleware, error) {
	normalized, err := normalizeCacheSize(size)
	if err != nil {
		return nil, err
	}
	return makeProxyCache(normalized, factory), nil
}

func normalizeCacheSize(size int64) (int, error) {
	if size < 0 {
		return 0, errors.New("http cache size must be non-negative")
	}
	if size > int64(^uint(0)>>1) {
		return 0, errors.New("http cache size exceeds platform int range")
	}
	if size == 0 {
		return cacheSize, nil
	}
	if size > maxExplicitCacheSize {
		return 0, fmt.Errorf("httpCacheSize must not exceed %d", maxExplicitCacheSize)
	}
	return int(size), nil
}

func makeProxyCache(size int, factory cacheFactory) *gincache.Middleware {
	return factory(&gincache.Options{
		SuccessfulOnly: true, // we're not interested in caching non-200 responses
		Size:           size,
		KeyFactory:     keyFactoryFN,
		// we make each request handler responsible for generating the surrogates.
		// this way we can use segment names as surrogates for mysegments & segment changes
		// with a lot less work
		SurrogateFactory: func(ctx *gin.Context) []string { return ctx.GetStringSlice(SurrogateContextKey) },
	})
}

func keyFactoryFN(ctx *gin.Context) string {
	var encodingPrefix string
	if strings.Contains(ctx.Request.Header.Get("Accept-Encoding"), "gzip") {
		encodingPrefix = "gzip::"
	}

	if strings.HasPrefix(ctx.Request.URL.Path, "/api/auth") || strings.HasPrefix(ctx.Request.URL.Path, "/api/v2/auth") {
		// For auth requests, since we don't support streaming yet, we only need a single entry in the table,
		// so we strip the query-string which contains the user-list
		return encodingPrefix + ctx.Request.URL.Path
	}
	return encodingPrefix + ctx.Request.URL.Path + ctx.Request.URL.RawQuery
}
