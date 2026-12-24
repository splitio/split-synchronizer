package caching

import (
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/splitio/gincache"
	"github.com/splitio/go-split-commons/v10/dtos"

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

const cacheSize = 1000000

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

// ProxyCache evicts cached responses and prevents pre-eviction handlers from inserting into the current epoch.
type ProxyCache struct {
	*gincache.Middleware
	epoch atomic.Uint64
}

func decorateKey(epoch uint64, rawKey string) string {
	return strconv.FormatUint(epoch, 10) + "::" + rawKey
}

// MakeProxyCache creates and configures a split-proxy-ready cache.
func MakeProxyCache() *ProxyCache {
	cache := &ProxyCache{}
	cache.Middleware = gincache.New(&gincache.Options{
		SuccessfulOnly: true, // we're not interested in caching non-200 responses
		Size:           cacheSize,
		KeyFactory: func(ctx *gin.Context) string {
			return decorateKey(cache.epoch.Load(), keyFactoryFN(ctx))
		},
		// we make each request handler responsible for generating the surrogates.
		// this way we can use segment names as surrogates for mysegments & segment changes
		// with a lot less work
		SurrogateFactory: func(ctx *gin.Context) []string { return ctx.GetStringSlice(SurrogateContextKey) },
	})
	return cache
}

// Evict advances the epoch before removing the previously current raw key.
func (c *ProxyCache) Evict(rawKey string) {
	previousEpoch := c.epoch.Add(1) - 1
	c.Middleware.Evict(decorateKey(previousEpoch, rawKey))
}

// EvictBySurrogate advances the epoch before evicting entries by surrogate.
func (c *ProxyCache) EvictBySurrogate(surrogate string) {
	c.epoch.Add(1)
	c.Middleware.EvictBySurrogate(surrogate)
}

// EvictAll advances the epoch before evicting all entries.
func (c *ProxyCache) EvictAll() {
	c.epoch.Add(1)
	c.Middleware.EvictAll()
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
