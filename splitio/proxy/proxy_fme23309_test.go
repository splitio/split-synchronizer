package proxy

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/caching"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSegmentIntegrityGuardScopesPendingAndOldSince(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dbw.Discard() })
	segments := storage.NewProxySegmentStorage(dbw, logging.NewLogger(nil), false)
	require.NoError(t, segments.MarkPending("s1"))

	oldSinceBypass := false
	router := gin.New()
	router.Use(segmentIntegrityGuard(segments))
	router.GET("/api/segmentChanges/:name", func(ctx *gin.Context) {
		oldSinceBypass = ctx.GetBool(caching.SegmentHistoryTooOldContextKey)
		ctx.Status(http.StatusOK)
	})
	router.GET("/api/mySegments/:key", func(ctx *gin.Context) { ctx.Status(http.StatusOK) })
	router.GET("/api/memberships/:key", func(ctx *gin.Context) { ctx.Status(http.StatusOK) })
	router.GET("/api/splitChanges", func(ctx *gin.Context) { ctx.Status(http.StatusOK) })
	for _, path := range []string{
		"/api/segmentChanges/s1?since=-1",
		"/api/segmentChanges/s1?since=0",
		"/api/mySegments/key",
		"/api/memberships/key",
	} {
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, path, nil))
		assert.Equal(t, http.StatusServiceUnavailable, resp.Code, path)
	}
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/splitChanges?since=-1", nil))
	assert.Equal(t, http.StatusOK, resp.Code)

	require.NoError(t, segments.ReplaceRecovered("s1", map[string]int64{}, 200))
	resp = httptest.NewRecorder()
	router.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/segmentChanges/s1?since=50", nil))
	assert.Equal(t, http.StatusOK, resp.Code)
	assert.True(t, oldSinceBypass)
}
