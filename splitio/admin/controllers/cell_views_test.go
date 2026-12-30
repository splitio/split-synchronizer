package controllers

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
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

type cellViewScratch struct {
	*os.File
	writeErr      error
	closeErr      error
	removeOnClose bool
}

func (s *cellViewScratch) Write(p []byte) (int, error) {
	if s.writeErr != nil {
		return 0, s.writeErr
	}
	return s.File.Write(p)
}

func (s *cellViewScratch) Close() error {
	closeErr := s.File.Close()
	if s.removeOnClose {
		_ = os.Remove(s.Name())
	}
	if s.closeErr != nil {
		return s.closeErr
	}
	return closeErr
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
	controller.RegisterCellSnapshots(router.Group("/admin/cells"))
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

	t.Run("scope precedes admission and legacy cell overlap shares one gate", func(t *testing.T) {
		blocking := &cellViewBlockingSnapshotter{started: make(chan struct{}), unblock: make(chan struct{})}
		var providerCalls atomic.Int32
		provider := cellViewSnapshotProviderFunc(func(context.Context, string) (adminCommon.CellSnapshotSource, error) {
			providerCalls.Add(1)
			return adminCommon.CellSnapshotSource{}, errors.New("provider must not be called")
		})
		controller := NewSnapshotController(logging.NewLogger(nil), blocking, "legacy-hash", "1.3", nil).
			WithCellSnapshotProvider(provider, func(*gin.Context) string { return "cell-a" })
		router := cellViewSnapshotRouter(controller)

		legacyResponse := httptest.NewRecorder()
		legacyDone := make(chan struct{})
		go func() {
			router.ServeHTTP(legacyResponse, httptest.NewRequest(http.MethodGet, "/admin/snapshot", nil))
			close(legacyDone)
		}()
		var unblockOnce sync.Once
		unblock := func() { unblockOnce.Do(func() { close(blocking.unblock) }) }
		defer unblock()

		select {
		case <-blocking.started:
		case <-time.After(5 * time.Second):
			unblock()
			waitForCellViewSignal(t, legacyDone, "legacy request cleanup")
			t.Fatal("timed out waiting for legacy source materialization")
		}

		mismatch := httptest.NewRecorder()
		router.ServeHTTP(mismatch, httptest.NewRequest(http.MethodGet, "/admin/cells/cell-b/snapshot", nil))
		overlap := httptest.NewRecorder()
		router.ServeHTTP(overlap, httptest.NewRequest(http.MethodGet, "/admin/cells/cell-a/snapshot", nil))

		unblock()
		waitForCellViewSignal(t, legacyDone, "legacy response")

		assert.Equal(t, http.StatusOK, legacyResponse.Code)
		assert.Equal(t, http.StatusForbidden, mismatch.Code, "scope must be rejected before the occupied export gate")
		assert.Equal(t, http.StatusTooManyRequests, overlap.Code)
		assert.Equal(t, "1", overlap.Header().Get("Retry-After"))
		assert.Zero(t, providerCalls.Load(), "neither rejected request may materialize a cell source")
	})

	t.Run("cell export writes metadata and releases before streaming", func(t *testing.T) {
		raw := []byte("complete raw Bolt state")
		db := &cellViewSnapshotter{raw: raw, contentID: "cell-content-id"}
		var releases atomic.Int32
		provider := cellViewSnapshotProviderFunc(func(_ context.Context, reference string) (adminCommon.CellSnapshotSource, error) {
			assert.Equal(t, "cell-a", reference)
			return adminCommon.CellSnapshotSource{
				Snapshotter:     db,
				Hash:            "cell-hash",
				FlagSpecVersion: "1.3",
				FlagSets:        []string{"set-b", "set-a"},
				Cell:            completeCellViewMetadata(),
				Release:         func() error { releases.Add(1); return nil },
			}, nil
		})
		controller := NewSnapshotController(logging.NewLogger(nil), nil, "", "", nil).
			WithCellSnapshotProvider(provider, func(*gin.Context) string { return "cell-a" })
		router := cellViewSnapshotRouter(controller)

		scratchDir := t.TempDir()
		unrelated := filepath.Join(scratchDir, "unrelated.keep")
		require.NoError(t, os.WriteFile(unrelated, []byte("keep"), 0o600))
		originalFactory := newSnapshotScratch
		defer func() { newSnapshotScratch = originalFactory }()
		var ownedName string
		newSnapshotScratch = func() (snapshotScratch, error) {
			file, err := os.CreateTemp(scratchDir, "owned-*.snapshot")
			if err == nil {
				ownedName = file.Name()
			}
			return file, err
		}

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
		assert.NotEmpty(t, ownedName)
		_, err := os.Stat(ownedName)
		assert.ErrorIs(t, err, os.ErrNotExist, "the owned scratch file must be removed after success")
		contents, err := os.ReadFile(unrelated)
		require.NoError(t, err)
		assert.Equal(t, "keep", string(contents))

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
				Snapshotter: db, Hash: "cell-hash", FlagSpecVersion: "1.3", Cell: completeCellViewMetadata(),
				Release: func() error { releases.Add(1); return nil },
			}, nil
		})
		controller := NewSnapshotController(logging.NewLogger(nil), nil, "", "", nil).
			WithCellSnapshotProvider(provider, func(*gin.Context) string { return "cell-a" })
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
				Snapshotter: db, Hash: "cell-hash", FlagSpecVersion: "1.3", Cell: completeCellViewMetadata(),
				Release: func() error { releases.Add(1); return nil },
			}, nil
		})
		var logs bytes.Buffer
		logger := logging.NewLogger(&logging.LoggerOptions{LogLevel: logging.LevelError, ErrorWriter: &logs})
		controller := NewSnapshotController(logger, nil, "", "", nil).
			WithCellSnapshotProvider(provider, func(*gin.Context) string { return "cell-a" })
		response := httptest.NewRecorder()
		cellViewSnapshotRouter(controller).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/admin/cells/cell-a/snapshot", nil))

		assert.Equal(t, http.StatusInternalServerError, response.Code)
		assert.Equal(t, int32(1), releases.Load())
		assert.NotContains(t, response.Body.String(), "secret")
		assert.Contains(t, logs.String(), `cell "cell-a" snapshot export failed: error reading data`)
		assert.NotContains(t, logs.String(), "secret")
	})

	for _, mode := range []string{"write", "close", "open"} {
		t.Run(mode+" scratch failure cleans only owned files and releases", func(t *testing.T) {
			scratchDir := t.TempDir()
			unrelated := filepath.Join(scratchDir, "unrelated.keep")
			require.NoError(t, os.WriteFile(unrelated, []byte("keep"), 0o600))
			originalFactory := newSnapshotScratch
			defer func() { newSnapshotScratch = originalFactory }()
			var ownedName string
			newSnapshotScratch = func() (snapshotScratch, error) {
				file, err := os.CreateTemp(scratchDir, "owned-*.snapshot")
				if err != nil {
					return nil, err
				}
				ownedName = file.Name()
				wrapped := &cellViewScratch{File: file}
				switch mode {
				case "write":
					wrapped.writeErr = syscall.ENOSPC
				case "close":
					wrapped.closeErr = errors.New("close secret")
				case "open":
					wrapped.removeOnClose = true
				}
				return wrapped, nil
			}

			db := &cellViewSnapshotter{raw: []byte("raw state"), contentID: "cell-content-id"}
			var releases atomic.Int32
			provider := cellViewSnapshotProviderFunc(func(context.Context, string) (adminCommon.CellSnapshotSource, error) {
				return adminCommon.CellSnapshotSource{
					Snapshotter: db, Hash: "cell-hash", FlagSpecVersion: "1.3", Cell: completeCellViewMetadata(),
					Release: func() error { releases.Add(1); return nil },
				}, nil
			})
			controller := NewSnapshotController(logging.NewLogger(nil), nil, "", "", nil).
				WithCellSnapshotProvider(provider, func(*gin.Context) string { return "cell-a" })
			response := httptest.NewRecorder()
			cellViewSnapshotRouter(controller).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/admin/cells/cell-a/snapshot", nil))

			assert.Equal(t, http.StatusInternalServerError, response.Code)
			assert.Equal(t, int32(1), releases.Load())
			assert.NotEmpty(t, ownedName)
			_, err := os.Stat(ownedName)
			assert.ErrorIs(t, err, os.ErrNotExist)
			contents, err := os.ReadFile(unrelated)
			require.NoError(t, err)
			assert.Equal(t, "keep", string(contents))
			assert.False(t, strings.Contains(response.Body.String(), ownedName), "response leaks a local path")
			assert.NotContains(t, response.Body.String(), "secret")
		})
	}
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
			Snapshotter: db, FlagSpecVersion: "1.3", Cell: completeCellViewMetadata(),
			Release: func() error { return nil },
		}, nil
	})
	controller := NewSnapshotController(logger, nil, "", "", nil).
		WithCellSnapshotProvider(provider, func(*gin.Context) string { return "cell-a" })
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
			Snapshotter: &cellViewSnapshotter{raw: []byte("raw state")}, Hash: "cell-hash", FlagSpecVersion: "1.3",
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
				WithCellSnapshotProvider(provider, func(*gin.Context) string { return "cell-a" })
			response := httptest.NewRecorder()
			cellViewSnapshotRouter(controller).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/admin/cells/cell-a/snapshot", nil))

			assert.Equal(t, http.StatusInternalServerError, response.Code)
			assert.JSONEq(t, `{"error":"`+tc.message+`"}`, response.Body.String())
			assert.Contains(t, logs.String(), `cell "cell-a" snapshot export failed: `+tc.message)
			assert.NotContains(t, logs.String(), "secret")
		})
	}
}
