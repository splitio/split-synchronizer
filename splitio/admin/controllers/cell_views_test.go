package controllers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/splitio/go-toolkit/v5/logging"
	adminCommon "github.com/splitio/split-synchronizer/v5/splitio/admin/common"
	"github.com/splitio/split-synchronizer/v5/splitio/common/snapshot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type cellViewHealthProviderFunc func() []adminCommon.CellHealth

type cellViewBlockingRuntime struct {
	started chan struct{}
	release chan struct{}
}

func (r *cellViewBlockingRuntime) Uptime() time.Duration { return 0 }
func (r *cellViewBlockingRuntime) Kill()                 {}
func (r *cellViewBlockingRuntime) Shutdown() {
	close(r.started)
	<-r.release
}

func (f cellViewHealthProviderFunc) CellHealth() []adminCommon.CellHealth { return f() }

type cellViewSnapshotProviderFunc func(context.Context, string) (adminCommon.CellSnapshotSource, error)

func (f cellViewSnapshotProviderFunc) CellSnapshot(ctx context.Context, reference string) (adminCommon.CellSnapshotSource, error) {
	return f(ctx, reference)
}

type cellViewSnapshotter struct {
	raw       []byte
	contentID string
	idErr     error
	rawErr    error
	calls     atomic.Int32
	gotSpec   string
	gotSets   []string
}

func (s *cellViewSnapshotter) GetRawSnapshot() ([]byte, error) {
	s.calls.Add(1)
	return s.raw, s.rawErr
}

func (s *cellViewSnapshotter) GetRawSnapshotWithContentID(spec string, flagSets []string) ([]byte, string, error) {
	s.calls.Add(1)
	s.gotSpec = spec
	s.gotSets = append([]string(nil), flagSets...)
	if s.idErr != nil {
		return nil, "", s.idErr
	}
	return s.raw, s.contentID, nil
}

type cellViewBlockingSnapshotter struct {
	started chan struct{}
	unblock chan struct{}
}

func (s *cellViewBlockingSnapshotter) GetRawSnapshot() ([]byte, error) {
	close(s.started)
	<-s.unblock
	return []byte("legacy raw state"), nil
}

type cellViewReleaseCheckingWriter struct {
	*httptest.ResponseRecorder
	releases           *atomic.Int32
	releasedBeforeBody atomic.Bool
}

func (w *cellViewReleaseCheckingWriter) Write(p []byte) (int, error) {
	if len(p) > 0 && w.releases.Load() == 1 {
		w.releasedBeforeBody.Store(true)
	}
	return w.ResponseRecorder.Write(p)
}

func completeCellViewMetadata() *snapshot.CellSnapshotMetadata {
	return &snapshot.CellSnapshotMetadata{
		Schema:          snapshot.CellSnapshotMetadataSchema,
		CellID:          "cell-a",
		EnvironmentID:   "environment-a",
		EnvironmentHash: "environment-hash-a",
		SpecVersion:     "1.3",
		FlagSets:        []string{"set-b", "set-a"},
		Generation:      7,
		HistoryFloor:    2,
		Cursors: snapshot.CellSnapshotCursors{
			Splits:            11,
			RuleBasedSegments: 12,
			Segments:          map[string]int64{"segment-a": 13},
		},
		Complete:             true,
		LargeSegmentsRebuild: map[string]int64{"large-a": 14},
	}
}

func cellViewSnapshotRouter(controller *SnapshotController) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	controller.Register(router.Group("/admin"))
	controller.RegisterCellSnapshots(router.Group("/admin"))
	return router
}

func waitForCellViewSignal(t *testing.T, signal <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
	}
}

func TestCellAdminHealthAndSnapshotScope(t *testing.T) {
	t.Run("health JSON includes per-class success", func(t *testing.T) {
		flagsAt := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		segmentsAt := flagsAt.Add(time.Minute)
		provider := cellViewHealthProviderFunc(func() []adminCommon.CellHealth {
			return []adminCommon.CellHealth{{
				Cell:            "cell-a",
				Ready:           true,
				Serving:         false,
				Degraded:        true,
				RestartRequired: true,
				LastError:       "refresh flags failed",
				LastSuccess: map[string]time.Time{
					"flags":             flagsAt,
					"ruleBasedSegments": segmentsAt,
					"segments":          segmentsAt,
				},
			}}
		})
		controller := NewHealthCheckController(logging.NewLogger(nil), nil, nil).WithCellHealthProvider(provider)
		router := gin.New()
		controller.Register(router)
		controller.RegisterCellHealth(router.Group("/admin"))

		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/admin/health/cells", nil))

		assert.Equal(t, http.StatusOK, response.Code)
		assert.JSONEq(t, `[{"cell":"cell-a","ready":true,"serving":false,"degraded":true,"restartRequired":true,"lastError":"refresh flags failed","lastSuccess":{"flags":"2026-12-28T10:00:00Z","ruleBasedSegments":"2026-12-28T10:01:00Z","segments":"2026-12-28T10:01:00Z"}}]`, response.Body.String())
	})

	t.Run("unknown cells are not found", func(t *testing.T) {
		provider := cellViewSnapshotProviderFunc(func(context.Context, string) (adminCommon.CellSnapshotSource, error) {
			return adminCommon.CellSnapshotSource{}, fmt.Errorf("source: %w", adminCommon.ErrUnknownCell)
		})
		router := cellViewSnapshotRouter(NewSnapshotController(logging.NewLogger(nil), nil, "", "", nil).
			WithCellSnapshotProvider(provider))

		unknown := httptest.NewRecorder()
		router.ServeHTTP(unknown, httptest.NewRequest(http.MethodGet, "/admin/cells/cell-b/snapshot", nil))
		assert.Equal(t, http.StatusNotFound, unknown.Code)
	})

	t.Run("one export at a time when cell exports are mounted", func(t *testing.T) {
		legacy := &cellViewSnapshotter{raw: []byte("legacy state")}
		blocking := &cellViewBlockingSnapshotter{started: make(chan struct{}), unblock: make(chan struct{})}
		var providerCalls atomic.Int32
		provider := cellViewSnapshotProviderFunc(func(context.Context, string) (adminCommon.CellSnapshotSource, error) {
			providerCalls.Add(1)
			return adminCommon.CellSnapshotSource{Snapshotter: blocking, Cell: completeCellViewMetadata(), Release: func() error { return nil }}, nil
		})
		controller := NewSnapshotController(logging.NewLogger(nil), legacy, "legacy-hash", "1.3", nil).
			WithCellSnapshotProvider(provider)
		router := cellViewSnapshotRouter(controller)

		firstDone := make(chan struct{})
		go func() {
			router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/admin/cells/cell-a/snapshot", nil))
			close(firstDone)
		}()
		var unblockOnce sync.Once
		unblock := func() { unblockOnce.Do(func() { close(blocking.unblock) }) }
		defer unblock()
		waitForCellViewSignal(t, blocking.started, "first cell export")

		overlap := httptest.NewRecorder()
		router.ServeHTTP(overlap, httptest.NewRequest(http.MethodGet, "/admin/cells/cell-a/snapshot", nil))
		legacyResponse := httptest.NewRecorder()
		router.ServeHTTP(legacyResponse, httptest.NewRequest(http.MethodGet, "/admin/snapshot", nil))

		unblock()
		waitForCellViewSignal(t, firstDone, "first cell export to finish")

		assert.Equal(t, http.StatusTooManyRequests, overlap.Code)
		assert.Equal(t, "1", overlap.Header().Get("Retry-After"))
		assert.Equal(t, http.StatusTooManyRequests, legacyResponse.Code)
		assert.Equal(t, "1", legacyResponse.Header().Get("Retry-After"))
		assert.Equal(t, int32(0), legacy.calls.Load())
		assert.Equal(t, int32(1), providerCalls.Load())
	})

	t.Run("legacy export holds the same gate when cell exports are mounted", func(t *testing.T) {
		blocking := &cellViewBlockingSnapshotter{started: make(chan struct{}), unblock: make(chan struct{})}
		var providerCalls atomic.Int32
		provider := cellViewSnapshotProviderFunc(func(context.Context, string) (adminCommon.CellSnapshotSource, error) {
			providerCalls.Add(1)
			return adminCommon.CellSnapshotSource{}, adminCommon.ErrUnknownCell
		})
		router := cellViewSnapshotRouter(NewSnapshotController(logging.NewLogger(nil), blocking, "legacy-hash", "1.3", nil).
			WithCellSnapshotProvider(provider))

		legacyResponse := httptest.NewRecorder()
		legacyDone := make(chan struct{})
		go func() {
			router.ServeHTTP(legacyResponse, httptest.NewRequest(http.MethodGet, "/admin/snapshot", nil))
			close(legacyDone)
		}()
		var unblockOnce sync.Once
		unblock := func() { unblockOnce.Do(func() { close(blocking.unblock) }) }
		defer unblock()
		waitForCellViewSignal(t, blocking.started, "legacy export")

		overlap := httptest.NewRecorder()
		router.ServeHTTP(overlap, httptest.NewRequest(http.MethodGet, "/admin/cells/cell-a/snapshot", nil))
		unblock()
		waitForCellViewSignal(t, legacyDone, "legacy export to finish")

		assert.Equal(t, http.StatusTooManyRequests, overlap.Code)
		assert.Equal(t, int32(0), providerCalls.Load())
		assert.Equal(t, http.StatusOK, legacyResponse.Code)

		after := httptest.NewRecorder()
		router.ServeHTTP(after, httptest.NewRequest(http.MethodGet, "/admin/cells/cell-a/snapshot", nil))
		assert.Equal(t, http.StatusNotFound, after.Code, "the legacy export must free the gate")
	})

	t.Run("legacy export is not limited without cell exports", func(t *testing.T) {
		require.True(t, acquireSnapshotExport())
		defer snapshotExportGate.Store(false)
		router := cellViewSnapshotRouter(NewSnapshotController(logging.NewLogger(nil), &cellViewSnapshotter{raw: []byte("raw state")}, "hash", "1.3", nil))

		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/admin/snapshot", nil))
		assert.Equal(t, http.StatusOK, response.Code)
	})

	t.Run("cell export writes metadata and releases before streaming", func(t *testing.T) {
		raw := []byte("complete raw Bolt state")
		db := &cellViewSnapshotter{raw: raw, contentID: "cell-content-id"}
		var releases atomic.Int32
		provider := cellViewSnapshotProviderFunc(func(_ context.Context, reference string) (adminCommon.CellSnapshotSource, error) {
			assert.Equal(t, "cell-a", reference)
			return adminCommon.CellSnapshotSource{
				Snapshotter: db,
				Hash:        "cell-hash",
				Cell:        completeCellViewMetadata(),
				Release:     func() error { releases.Add(1); return nil },
			}, nil
		})
		controller := NewSnapshotController(logging.NewLogger(nil), nil, "", "", nil).
			WithCellSnapshotProvider(provider)
		router := cellViewSnapshotRouter(controller)

		response := &cellViewReleaseCheckingWriter{ResponseRecorder: httptest.NewRecorder(), releases: &releases}
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/admin/cells/cell-a/snapshot", nil))

		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		assert.Equal(t, int32(1), releases.Load())
		assert.True(t, response.releasedBeforeBody.Load(), "the source pin must be released before response body streaming")
		assert.Equal(t, "cell-content-id", response.Header().Get("X-Snapshot-Content-Id"))
		assert.Equal(t, strconv.Itoa(response.Body.Len()), response.Header().Get("Content-Length"))
		assert.Contains(t, response.Header().Get("Content-Disposition"), `attachment; filename="split.proxy.`)
		assert.Equal(t, "1.3", db.gotSpec)
		assert.Equal(t, []string{"set-b", "set-a"}, db.gotSets)

		exported, err := snapshot.Decode(response.Body.Bytes())
		require.NoError(t, err)
		assert.Equal(t, completeCellViewMetadata(), exported.Meta().Cell)
		assert.Equal(t, "cell-hash", exported.Meta().Hash)
		assert.Equal(t, "1.3", exported.Meta().FlagSpecVersion)
		assert.Equal(t, snapshot.PayloadChecksum(raw), exported.Meta().Checksum)
		exportedRaw, err := exported.Data()
		require.NoError(t, err)
		assert.Equal(t, raw, exportedRaw)
	})

	t.Run("content ID failure uses raw fallback and releases once", func(t *testing.T) {
		db := &cellViewSnapshotter{raw: []byte("raw fallback"), idErr: errors.New("content ID unavailable")}
		var releases atomic.Int32
		provider := cellViewSnapshotProviderFunc(func(context.Context, string) (adminCommon.CellSnapshotSource, error) {
			return adminCommon.CellSnapshotSource{
				Snapshotter: db, Hash: "cell-hash", Cell: completeCellViewMetadata(),
				Release: func() error { releases.Add(1); return nil },
			}, nil
		})
		controller := NewSnapshotController(logging.NewLogger(nil), nil, "", "", nil).
			WithCellSnapshotProvider(provider)
		response := httptest.NewRecorder()
		cellViewSnapshotRouter(controller).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/admin/cells/cell-a/snapshot", nil))

		assert.Equal(t, http.StatusOK, response.Code)
		assert.NotContains(t, response.Header(), "X-Snapshot-Content-Id")
		assert.Equal(t, int32(2), db.calls.Load(), "the failed content-ID read must fall back to one raw read")
		assert.Equal(t, int32(1), releases.Load())
	})

	t.Run("source errors release once without leaking details", func(t *testing.T) {
		db := &cellViewSnapshotter{idErr: errors.New("content secret"), rawErr: errors.New("raw secret")}
		var releases atomic.Int32
		provider := cellViewSnapshotProviderFunc(func(context.Context, string) (adminCommon.CellSnapshotSource, error) {
			return adminCommon.CellSnapshotSource{
				Snapshotter: db, Hash: "cell-hash", Cell: completeCellViewMetadata(),
				Release: func() error { releases.Add(1); return nil },
			}, nil
		})
		var logs bytes.Buffer
		logger := logging.NewLogger(&logging.LoggerOptions{LogLevel: logging.LevelError, ErrorWriter: &logs})
		controller := NewSnapshotController(logger, nil, "", "", nil).
			WithCellSnapshotProvider(provider)
		response := httptest.NewRecorder()
		cellViewSnapshotRouter(controller).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/admin/cells/cell-a/snapshot", nil))

		assert.Equal(t, http.StatusInternalServerError, response.Code)
		assert.Equal(t, int32(1), releases.Load())
		assert.NotContains(t, response.Body.String(), "secret")
		assert.Contains(t, logs.String(), `cell "cell-a" snapshot export failed: error reading data`)
		assert.NotContains(t, logs.String(), "secret")
	})
}

func TestGracefulShutdownReturnsBeforeRuntimeStop(t *testing.T) {
	runtime := &cellViewBlockingRuntime{started: make(chan struct{}), release: make(chan struct{})}
	var releaseOnce sync.Once
	releaseRuntime := func() { releaseOnce.Do(func() { close(runtime.release) }) }
	defer releaseRuntime()
	router := gin.New()
	NewShutdownController(runtime).Register(router.Group("/shutdown"))
	response := httptest.NewRecorder()
	responseDone := make(chan struct{})
	go func() {
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/shutdown/stop/graceful", nil))
		close(responseDone)
	}()
	select {
	case <-runtime.started:
	case <-time.After(time.Second):
		t.Fatal("graceful shutdown did not reach the runtime")
	}
	select {
	case <-responseDone:
	case <-time.After(time.Second):
		releaseRuntime()
		<-responseDone
		t.Fatal("graceful response waited for the runtime to finish")
	}
	require.Equal(t, http.StatusOK, response.Code)
	require.Equal(t, "Signal has been sent: ", response.Body.String())
	releaseRuntime()
}

func TestCellSnapshotDiagnosticsDoNotExposeSourceErrors(t *testing.T) {
	var logs bytes.Buffer
	logger := logging.NewLogger(&logging.LoggerOptions{LogLevel: logging.LevelWarning, WarningWriter: &logs})
	db := &cellViewSnapshotter{raw: []byte("raw state"), idErr: errors.New("sensitive local path")}
	provider := cellViewSnapshotProviderFunc(func(context.Context, string) (adminCommon.CellSnapshotSource, error) {
		return adminCommon.CellSnapshotSource{
			Snapshotter: db, Cell: completeCellViewMetadata(),
			Release: func() error { return nil },
		}, nil
	})
	controller := NewSnapshotController(logger, nil, "", "", nil).
		WithCellSnapshotProvider(provider)
	response := httptest.NewRecorder()
	cellViewSnapshotRouter(controller).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/admin/cells/cell-a/snapshot", nil))
	require.Equal(t, http.StatusOK, response.Code)
	require.NotContains(t, logs.String(), "sensitive local path")
}

type cellViewCountingRuntime struct {
	cellViewBlockingRuntime
	shutdowns chan struct{}
}

func (r *cellViewCountingRuntime) Shutdown() { r.shutdowns <- struct{}{} }

func TestRepeatedGracefulStopShutsDownOnce(t *testing.T) {
	runtime := &cellViewCountingRuntime{shutdowns: make(chan struct{}, 3)}
	router := gin.New()
	NewShutdownController(runtime).Register(router.Group("/shutdown"))
	for i := 0; i < 3; i++ {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/shutdown/stop/graceful", nil))
		require.Equal(t, http.StatusOK, response.Code)
		want := "Signal has been sent: "
		if i > 0 {
			want = "Shutdown already in progress"
		}
		require.Equal(t, want, response.Body.String())
	}
	waitForCellViewSignal(t, runtime.shutdowns, "runtime shutdown")
	select {
	case <-runtime.shutdowns:
		t.Fatal("a repeated stop request started another shutdown")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestCellSnapshotSourceFailuresAreLoggedPerStage(t *testing.T) {
	complete := func() adminCommon.CellSnapshotSource {
		return adminCommon.CellSnapshotSource{
			Snapshotter: &cellViewSnapshotter{raw: []byte("raw state")}, Hash: "cell-hash",
			Cell: completeCellViewMetadata(), Release: func() error { return nil },
		}
	}
	cases := []struct {
		name    string
		source  func() (adminCommon.CellSnapshotSource, error)
		message string
	}{
		{"provider error", func() (adminCommon.CellSnapshotSource, error) {
			return adminCommon.CellSnapshotSource{}, errors.New("provider secret")
		}, "error reading data"},
		{"incomplete source", func() (adminCommon.CellSnapshotSource, error) {
			source := complete()
			source.Cell = nil
			return source, nil
		}, "error reading data"},
		{"invalid metadata", func() (adminCommon.CellSnapshotSource, error) {
			source := complete()
			source.Cell = &snapshot.CellSnapshotMetadata{}
			return source, nil
		}, "error building snapshot"},
		{"release error", func() (adminCommon.CellSnapshotSource, error) {
			source := complete()
			source.Release = func() error { return errors.New("release secret") }
			return source, nil
		}, "error releasing snapshot"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := logging.NewLogger(&logging.LoggerOptions{LogLevel: logging.LevelError, ErrorWriter: &logs})
			provider := cellViewSnapshotProviderFunc(func(context.Context, string) (adminCommon.CellSnapshotSource, error) {
				return tc.source()
			})
			controller := NewSnapshotController(logger, nil, "", "", nil).
				WithCellSnapshotProvider(provider)
			response := httptest.NewRecorder()
			cellViewSnapshotRouter(controller).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/admin/cells/cell-a/snapshot", nil))

			assert.Equal(t, http.StatusInternalServerError, response.Code)
			assert.JSONEq(t, `{"error":"`+tc.message+`"}`, response.Body.String())
			assert.Contains(t, logs.String(), `cell "cell-a" snapshot export failed: `+tc.message)
			assert.NotContains(t, logs.String(), "secret")
		})
	}
}

func TestGracefulStopResponseIsSentBeforeHandlerReturns(t *testing.T) {
	runtime := &cellViewCountingRuntime{shutdowns: make(chan struct{}, 1)}
	router := gin.New()
	NewShutdownController(runtime).Register(router.Group("/shutdown"))
	exit := make(chan struct{})
	// Holding the handler open stands for a process that exits as soon as Shutdown completes.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		router.ServeHTTP(w, r)
		<-exit
	}))
	defer server.Close()
	defer close(exit)

	response, err := (&http.Client{Timeout: time.Second}).Get(server.URL + "/shutdown/stop/graceful")
	require.NoError(t, err)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, "Signal has been sent: ", string(body))
	waitForCellViewSignal(t, runtime.shutdowns, "runtime shutdown")
}

func TestCellSnapshotCleanupAndCancellationDiagnostics(t *testing.T) {
	serve := func(t *testing.T, source adminCommon.CellSnapshotSource, sourceErr error) string {
		var logs bytes.Buffer
		logger := logging.NewLogger(&logging.LoggerOptions{LogLevel: logging.LevelWarning, ErrorWriter: &logs, WarningWriter: &logs})
		provider := cellViewSnapshotProviderFunc(func(context.Context, string) (adminCommon.CellSnapshotSource, error) {
			return source, sourceErr
		})
		controller := NewSnapshotController(logger, nil, "", "", nil).
			WithCellSnapshotProvider(provider)
		response := httptest.NewRecorder()
		cellViewSnapshotRouter(controller).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/admin/cells/cell-a/snapshot", nil))
		require.Equal(t, http.StatusInternalServerError, response.Code)
		return logs.String()
	}

	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(cause.Error()+" is not logged", func(t *testing.T) {
			assert.Empty(t, serve(t, adminCommon.CellSnapshotSource{}, fmt.Errorf("source: %w", cause)))
		})
	}

	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(cause.Error()+" with a release failure logs only the release", func(t *testing.T) {
			release := fmt.Errorf("%w: %w", adminCommon.ErrSnapshotRelease, errors.New("release secret"))
			logs := serve(t, adminCommon.CellSnapshotSource{}, errors.Join(cause, release))
			assert.Contains(t, logs, `cell "cell-a" snapshot release failed`)
			assert.NotContains(t, logs, "error reading data")
			assert.NotContains(t, logs, "secret")
		})
	}

	t.Run("deferred release failure is logged", func(t *testing.T) {
		logs := serve(t, adminCommon.CellSnapshotSource{
			Snapshotter: &cellViewSnapshotter{idErr: errors.New("content secret"), rawErr: errors.New("raw secret")}, Cell: completeCellViewMetadata(),
			Release: func() error { return errors.New("release secret") },
		}, nil)
		assert.Contains(t, logs, `cell "cell-a" snapshot release failed`)
		assert.NotContains(t, logs, "secret")
	})
}

func TestLegacySnapshotContentIDWarningKeepsItsError(t *testing.T) {
	var logs bytes.Buffer
	logger := logging.NewLogger(&logging.LoggerOptions{LogLevel: logging.LevelWarning, WarningWriter: &logs})
	db := &cellViewSnapshotter{raw: []byte("raw state"), idErr: errors.New("id lookup broke")}
	router := gin.New()
	NewSnapshotController(logger, db, "hash", "1.3", nil).Register(router.Group("/admin"))
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/admin/snapshot", nil))

	require.Equal(t, http.StatusOK, response.Code)
	require.Contains(t, logs.String(), "without X-Snapshot-Content-Id header: ")
	require.Contains(t, logs.String(), "id lookup broke")
}
