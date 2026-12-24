package caching

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestMakeProxyCacheWithSize(t *testing.T) {
	t.Run("NonPositiveUsesLegacyDefault", func(t *testing.T) {
		for _, size := range []int{0, -1} {
			if got := cacheSizeOrDefault(size); got != cacheSize {
				t.Fatalf("cache size %d resolved to %d, want legacy default %d", size, got, cacheSize)
			}
		}
		if got := cacheSizeOrDefault(1); got != 1 {
			t.Fatalf("configured cache size = %d, want 1", got)
		}
	})

	t.Run("ConfiguredLimit", func(t *testing.T) {
		priorMode := gin.Mode()
		t.Cleanup(func() { gin.SetMode(priorMode) })
		gin.SetMode(gin.TestMode)
		cache := MakeProxyCacheWithSize(1)
		router := gin.New()
		router.Use(cache.Handle)
		calls := make(map[string]int)
		router.GET("/:name", func(ctx *gin.Context) {
			path := ctx.Request.URL.Path
			calls[path]++
			ctx.String(http.StatusOK, "%d", calls[path])
		})
		get := func(path string) string {
			t.Helper()
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, path, nil)
			router.ServeHTTP(recorder, request)
			if recorder.Code != http.StatusOK {
				t.Fatalf("GET %s status = %d", path, recorder.Code)
			}
			return recorder.Body.String()
		}

		if got := get("/first"); got != "1" {
			t.Fatalf("first response = %q, want 1", got)
		}
		if got := get("/first"); got != "1" || calls["/first"] != 1 {
			t.Fatalf("cached first response = %q, calls = %d", got, calls["/first"])
		}
		if got := get("/second"); got != "1" {
			t.Fatalf("second response = %q, want 1", got)
		}
		if got := get("/first"); got != "2" || calls["/first"] != 2 {
			t.Fatalf("size-one cache retained both entries: response = %q, calls = %d", got, calls["/first"])
		}
	})

	t.Run("InitialCapacityAndPreInsertion", func(t *testing.T) {
		t.Skip("OI1: approved gincache initial-capacity/pre-insertion eligibility API and version unavailable")
	})
}
