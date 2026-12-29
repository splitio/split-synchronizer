package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/caching"
	proxyconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/controllers/middleware"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/tasks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBeaconLimitsAndCredentialConflicts(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("MaxBytesReader identity is retained", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/api/testImpressions/beacon", strings.NewReader(`{"token":"secret","entries":[]}`))
		_, err := decodeBeaconMessage(ctx, BeaconLimits{MaxBodyBytes: 8, MaxItems: 1, MaxExpandedBytes: 8}, true)
		var maxBytesErr *http.MaxBytesError
		require.ErrorAs(t, err, &maxBytesErr)
	})

	t.Run("invalid strict configuration is rejected", func(t *testing.T) {
		sink := &beaconDeferredSink{}
		controller := NewEventsServerController(logging.NewLogger(nil), sink, sink, sink, nil, func(string) bool { return true })
		require.ErrorIs(t, controller.ConfigureAttributedBeacons(AttributedBeaconConfig{}), ErrInvalidAttributedBeaconConfig)
		assert.Zero(t, sink.stages.Load())
	})

	t.Run("body item and expanded byte limits reject before credential resolution", func(t *testing.T) {
		for _, test := range []struct {
			name   string
			limits BeaconLimits
			body   string
		}{
			{name: "body", limits: BeaconLimits{MaxBodyBytes: 24, MaxItems: 8, MaxExpandedBytes: 128}, body: `{"token":"secret","sdk":"go","entries":[]}`},
			{name: "items", limits: BeaconLimits{MaxBodyBytes: 256, MaxItems: 1, MaxExpandedBytes: 128}, body: `{"token":"secret","entries":[1,2]}`},
			{name: "expanded bytes", limits: BeaconLimits{MaxBodyBytes: 256, MaxItems: 8, MaxExpandedBytes: 4}, body: `{"token":"secret","entries":[{"x":1}]}`},
		} {
			t.Run(test.name, func(t *testing.T) {
				fixture := newBeaconFixture(t, test.limits, false)
				response := fixture.post(test.body, "")
				assert.Equal(t, http.StatusBadRequest, response.Code)
				assert.Zero(t, fixture.resolutions.Load())
				assert.Zero(t, fixture.runtime.pins.Load())
				assert.Zero(t, fixture.legacySink.stages.Load())
			})
		}
	})

	t.Run("duplicate fields and header body conflicts have no side effects", func(t *testing.T) {
		for _, test := range []struct {
			name       string
			body       string
			header     string
			wantStatus int
		}{
			{name: "duplicate token", body: `{"token":"secret","token":"other","entries":[]}`, wantStatus: http.StatusBadRequest},
			{name: "duplicate entries", body: `{"token":"secret","entries":[],"entries":[]}`, wantStatus: http.StatusBadRequest},
			{name: "nested duplicate", body: `{"token":"secret","entries":[{"x":1,"x":2}]}`, wantStatus: http.StatusBadRequest},
			{name: "header conflict", body: `{"token":"secret","entries":[]}`, header: "Bearer other", wantStatus: http.StatusUnauthorized},
			{name: "malformed header", body: `{"token":"secret","entries":[]}`, header: "Basic secret", wantStatus: http.StatusBadRequest},
		} {
			t.Run(test.name, func(t *testing.T) {
				fixture := newBeaconFixture(t, defaultBeaconTestLimits(), false)
				response := fixture.post(test.body, test.header)
				assert.Equal(t, test.wantStatus, response.Code)
				assert.Zero(t, fixture.resolutions.Load())
				assert.Zero(t, fixture.runtime.pins.Load())
				assert.Zero(t, fixture.legacySink.stages.Load())
				assert.Zero(t, fixture.queue.Accounting("cell-a"))
			})
		}
	})

	t.Run("credential resolution precedes immutable enqueue", func(t *testing.T) {
		fixture := newBeaconFixture(t, defaultBeaconTestLimits(), false)
		response := fixture.post(`{"token":"secret","sdk":"go-1.2.3","entries":[1]}`, "Bearer secret")
		assert.Equal(t, http.StatusNoContent, response.Code)
		assert.Equal(t, int32(1), fixture.resolutions.Load())
		assert.Equal(t, int32(1), fixture.runtime.pins.Load())
		assert.Equal(t, int32(1), fixture.runtime.pin.releases.Load())
		assert.Zero(t, fixture.legacySink.stages.Load())
	})

	t.Run("unknown credential rejects before pin or queue", func(t *testing.T) {
		fixture := newBeaconFixture(t, defaultBeaconTestLimits(), false)
		response := fixture.post(`{"token":"unknown","entries":[]}`, "")
		assert.Equal(t, http.StatusUnauthorized, response.Code)
		assert.Equal(t, int32(1), fixture.resolutions.Load())
		assert.Zero(t, fixture.runtime.pins.Load())
	})

	t.Run("JSON nesting is bounded before credential resolution", func(t *testing.T) {
		for _, test := range []struct {
			name            string
			depth           int
			wantStatus      int
			wantResolutions int32
		}{
			{name: "64 nesting reaches credential resolution", depth: 64, wantStatus: http.StatusUnauthorized, wantResolutions: 1},
			{name: "65 nesting rejects before credential resolution", depth: 65, wantStatus: http.StatusBadRequest},
		} {
			t.Run(test.name, func(t *testing.T) {
				entries := strings.Repeat("[", test.depth) + "null" + strings.Repeat("]", test.depth)
				body := `{"token":"unknown","entries":` + entries + `}`
				fixture := newBeaconFixture(t, BeaconLimits{
					MaxBodyBytes:     int64(len(body)),
					MaxItems:         1,
					MaxExpandedBytes: int64(len(body)),
				}, false)
				response := fixture.post(body, "")
				assert.Equal(t, test.wantStatus, response.Code)
				assert.Equal(t, test.wantResolutions, fixture.resolutions.Load())
				assert.Zero(t, fixture.runtime.pins.Load())
				assert.Zero(t, fixture.legacySink.stages.Load())
			})
		}
	})

	t.Run("legacy accepts nesting beyond the strict cap", func(t *testing.T) {
		deep := strings.Repeat("[", 65) + "null" + strings.Repeat("]", 65)
		body := `{"token":"secret","entries":[1],"unknown":` + deep + `}`
		limits := BeaconLimits{MaxBodyBytes: int64(len(body)), MaxItems: 8, MaxExpandedBytes: int64(len(body))}

		legacy := newBeaconFixture(t, limits, false)
		legacy.controller.beacon.Store(nil)
		response := legacy.post(body, "")
		assert.Equal(t, http.StatusNoContent, response.Code)
		assert.Equal(t, int32(1), legacy.legacySink.stages.Load())

		strict := newBeaconFixture(t, limits, false)
		strictResponse := strict.post(body, "Bearer secret")
		assert.Equal(t, http.StatusBadRequest, strictResponse.Code)
	})

	t.Run("legacy nesting stops at the json.Unmarshal limit", func(t *testing.T) {
		for depth, want := range map[int]int{9999: http.StatusNoContent, 10000: http.StatusBadRequest} {
			deep := strings.Repeat("[", depth) + "null" + strings.Repeat("]", depth)
			body := `{"token":"secret","entries":[1],"unknown":` + deep + `}`
			legacy := newBeaconFixture(t, BeaconLimits{MaxBodyBytes: int64(len(body)), MaxItems: 8, MaxExpandedBytes: int64(len(body))}, false)
			legacy.controller.beacon.Store(nil)
			assert.Equal(t, want, legacy.post(body, "").Code, "depth %d", depth)
			wantStages := int32(0)
			if want == http.StatusNoContent {
				wantStages = 1
			}
			assert.Equal(t, wantStages, legacy.legacySink.stages.Load(), "depth %d", depth)
			assert.Equal(t, want != http.StatusBadRequest, json.Valid([]byte(body)), "depth %d differs from encoding/json", depth)
		}
	})

	t.Run("process decode bound rejects without resolution", func(t *testing.T) {
		fixture := newBeaconFixture(t, defaultBeaconTestLimits(), false)
		release, err := fixture.process.AcquireDecode(context.Background())
		require.NoError(t, err)
		response := fixture.post(`{"token":"secret","entries":[]}`, "")
		release()
		assert.Equal(t, http.StatusServiceUnavailable, response.Code)
		assert.Equal(t, "1", response.Header().Get("Retry-After"))
		assert.Zero(t, fixture.resolutions.Load())
	})

	t.Run("process staging bound rejects before pin or queue", func(t *testing.T) {
		fixture := newBeaconFixture(t, defaultBeaconTestLimits(), false)
		release, err := fixture.process.AcquireStaging(context.Background())
		require.NoError(t, err)
		response := fixture.post(`{"token":"secret","entries":[]}`, "")
		release()
		assert.Equal(t, http.StatusServiceUnavailable, response.Code)
		assert.Equal(t, int32(1), fixture.resolutions.Load())
		assert.Zero(t, fixture.runtime.pins.Load())
	})

	t.Run("process queue full uses 503 only with supported SDK proof", func(t *testing.T) {
		proved := newBeaconFixture(t, defaultBeaconTestLimits(), true)
		assert.Equal(t, http.StatusNoContent, proved.post(`{"token":"secret","entries":[1]}`, "").Code)
		response := proved.post(`{"token":"secret","entries":[2]}`, "")
		assert.Equal(t, http.StatusServiceUnavailable, response.Code)
		assert.Equal(t, "1", response.Header().Get("Retry-After"))
		assert.Empty(t, response.Body.String())
		assert.Equal(t, int64(1), proved.queue.Accounting("cell-a").DroppedBeforeAcceptance)
		items, bytes := proved.process.QueueUsage()
		assert.Equal(t, int64(1), items)
		assert.Equal(t, int64(3), bytes)
		drainCtx, drainCancel := context.WithTimeout(context.Background(), 2*time.Second)
		require.NoError(t, proved.queue.Drain(drainCtx))
		drainCancel()
		items, bytes = proved.process.QueueUsage()
		assert.Zero(t, items)
		assert.Zero(t, bytes)

		legacy := newBeaconFixture(t, defaultBeaconTestLimits(), false)
		assert.Equal(t, http.StatusNoContent, legacy.post(`{"token":"secret","entries":[1]}`, "").Code)
		response = legacy.post(`{"token":"secret","entries":[2]}`, "")
		assert.Equal(t, http.StatusInternalServerError, response.Code)
		assert.Equal(t, `"Impressions queue is full, please retry later."`, strings.TrimSpace(response.Body.String()))
	})

	t.Run("process queue byte limit rejects independently of items", func(t *testing.T) {
		fixture := newBeaconFixtureWithProcessLimits(t, defaultBeaconTestLimits(), true, tasks.ProcessSubmissionLimits{
			Decode: 1, Staging: 1, QueueItems: 2, QueueBytes: 3,
		})
		assert.Equal(t, http.StatusNoContent, fixture.post(`{"token":"secret","entries":[1]}`, "").Code)
		response := fixture.post(`{"token":"secret","entries":[22]}`, "")
		assert.Equal(t, http.StatusServiceUnavailable, response.Code)
		assert.Equal(t, "1", response.Header().Get("Retry-After"))
		assert.Equal(t, int64(1), fixture.queue.Accounting("cell-a").DroppedBeforeAcceptance)
		items, bytes := fixture.process.QueueUsage()
		assert.Equal(t, int64(1), items)
		assert.Equal(t, int64(3), bytes, "the rejected larger payload must not change process reservations")
		drainCtx, drainCancel := context.WithTimeout(context.Background(), 2*time.Second)
		require.NoError(t, fixture.queue.Drain(drainCtx))
		drainCancel()
		items, bytes = fixture.process.QueueUsage()
		assert.Zero(t, items)
		assert.Zero(t, bytes)
	})

	t.Run("legacy response body goldens", func(t *testing.T) {
		routes := []struct {
			name      string
			path      string
			queueFull string
			unknown   string
			handle    func(*EventsServerController, *gin.Context)
		}{
			{name: "impressions", path: "/api/testImpressions/beacon", queueFull: "Impressions queue is full, please retry later.", unknown: "Unknown error when trying to push impressions into the staging queue", handle: (*EventsServerController).TestImpressionsBeacon},
			{name: "impression counts", path: "/api/testImpressions/count/beacon", queueFull: "Impressions count queue is full, please retry later.", unknown: "Unknown error when trying to push impressions into the staging queue", handle: (*EventsServerController).TestImpressionsCountBeacon},
			{name: "events", path: "/api/events/beacon", queueFull: "Events queue is full, please retry later.", unknown: "Unknown error when trying to push events into the staging queue", handle: (*EventsServerController).EventsBulkBeacon},
		}
		for _, route := range routes {
			t.Run(route.name, func(t *testing.T) {
				for _, test := range []struct {
					name            string
					body            string
					validCredential bool
					stageErr        error
					wantStatus      int
					wantBody        string
					wantStages      int32
				}{
					{name: "malformed body", body: `{"token":"secret","entries":[}`, validCredential: true, wantStatus: http.StatusBadRequest, wantBody: "null"},
					{name: "invalid credential", body: `{"token":"secret","entries":[]}`, wantStatus: http.StatusUnauthorized},
					{name: "queue full", body: `{"token":"secret","entries":[]}`, validCredential: true, stageErr: tasks.ErrQueueFull, wantStatus: http.StatusInternalServerError, wantBody: fmt.Sprintf("%q", route.queueFull), wantStages: 1},
					{name: "staging failure", body: `{"token":"secret","entries":[]}`, validCredential: true, stageErr: errors.New("staging sentinel"), wantStatus: http.StatusInternalServerError, wantBody: fmt.Sprintf("%q", route.unknown), wantStages: 1},
				} {
					t.Run(test.name, func(t *testing.T) {
						sink := &beaconDeferredSink{err: test.stageErr}
						controller := NewEventsServerController(logging.NewLogger(nil), sink, sink, sink, nil, func(string) bool { return test.validCredential })
						recorder := httptest.NewRecorder()
						ctx, _ := gin.CreateTestContext(recorder)
						ctx.Request = httptest.NewRequest(http.MethodPost, route.path, strings.NewReader(test.body))
						route.handle(controller, ctx)
						assert.Equal(t, test.wantStatus, recorder.Code)
						assert.Equal(t, test.wantBody, recorder.Body.String())
						assert.Equal(t, test.wantStages, sink.stages.Load())
					})
				}
			})
		}
	})
}

func TestBeaconLogging(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("strict duplicate fields are quiet", func(t *testing.T) {
		fixture := newBeaconFixture(t, defaultBeaconTestLimits(), false)
		body := `{"token":"credential-marker","sdk":"sdk-metadata-marker","entries":[{"entry-marker":"payload-marker"}],"MiXeD-Marker":1,"mixed-marker":2}`
		response := fixture.post(body, "Bearer authorization-marker")
		assert.Equal(t, http.StatusBadRequest, response.Code)
		assert.Zero(t, fixture.resolutions.Load())
		assert.Zero(t, fixture.runtime.pins.Load())
		assert.Zero(t, fixture.legacySink.stages.Load())
		logs := fixture.logs.String()
		assert.Empty(t, logs)
		for _, marker := range []string{"credential-marker", "authorization-marker", "sdk-metadata-marker", "entry-marker", "payload-marker", "mixed-marker"} {
			assert.NotContains(t, logs, marker)
		}
	})

	t.Run("body read failure retains its server error", func(t *testing.T) {
		fixture := newBeaconFixture(t, defaultBeaconTestLimits(), false)
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/api/testImpressions/beacon", nil)
		ctx.Request.Body = io.NopCloser(iotest.ErrReader(errors.New("body read sentinel")))
		ctx.Request.Header.Set("Authorization", "Bearer authorization-marker")
		fixture.controller.TestImpressionsBeacon(ctx)
		assert.Equal(t, http.StatusInternalServerError, recorder.Code)
		assert.NotContains(t, recorder.Body.String(), "body read sentinel")
		assert.Zero(t, fixture.resolutions.Load())
		assert.Zero(t, fixture.runtime.pins.Load())
		assert.Zero(t, fixture.legacySink.stages.Load())
		logs := fixture.logs.String()
		assert.Contains(t, logs, "Error decoding beacon request body")
		assert.Contains(t, logs, "body read sentinel")
		assert.NotContains(t, logs, "authorization-marker")
	})

	t.Run("legacy invalid credential is quiet", func(t *testing.T) {
		logs := &bytes.Buffer{}
		logger := logging.NewLogger(&logging.LoggerOptions{LogLevel: logging.LevelError, ErrorWriter: logs})
		sink := &beaconDeferredSink{}
		controller := NewEventsServerController(logger, sink, sink, sink, nil, func(string) bool { return false })
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		body := `{"token":"legacy-credential-marker","sdk":"legacy-sdk-marker","entries":[{"entry-marker":"payload-marker"}]}`
		ctx.Request = httptest.NewRequest(http.MethodPost, "/api/events/beacon", strings.NewReader(body))
		ctx.Request.Header.Set("Authorization", "Bearer authorization-marker")
		controller.EventsBulkBeacon(ctx)
		assert.Equal(t, http.StatusUnauthorized, recorder.Code)
		assert.Empty(t, recorder.Body.String())
		assert.Zero(t, sink.stages.Load())
		assert.Empty(t, logs.String())
		for _, marker := range []string{"legacy-credential-marker", "authorization-marker", "legacy-sdk-marker", "entry-marker", "payload-marker"} {
			assert.NotContains(t, logs.String(), marker)
		}
	})

	t.Run("legacy client errors log debug without request data", func(t *testing.T) {
		logs := &bytes.Buffer{}
		logger := logging.NewLogger(&logging.LoggerOptions{LogLevel: logging.LevelDebug, DebugWriter: logs, ErrorWriter: logs})
		sink := &beaconDeferredSink{}
		controller := NewEventsServerController(logger, sink, sink, sink, nil, func(string) bool { return false })
		for _, test := range []struct {
			name       string
			body       string
			wantStatus int
			wantLog    string
		}{
			{name: "malformed body", body: `{"token":"legacy-credential-marker","entries":[}`, wantStatus: http.StatusBadRequest, wantLog: "Invalid beacon request body"},
			{name: "invalid credential", body: `{"token":"legacy-credential-marker","sdk":"legacy-sdk-marker","entries":[{"entry-marker":"payload-marker"}]}`, wantStatus: http.StatusUnauthorized, wantLog: "Invalid credential on beacon request"},
		} {
			t.Run(test.name, func(t *testing.T) {
				logs.Reset()
				recorder := httptest.NewRecorder()
				ctx, _ := gin.CreateTestContext(recorder)
				ctx.Request = httptest.NewRequest(http.MethodPost, "/api/events/beacon", strings.NewReader(test.body))
				controller.EventsBulkBeacon(ctx)
				assert.Equal(t, test.wantStatus, recorder.Code)
				assert.Contains(t, logs.String(), test.wantLog)
				for _, marker := range []string{"legacy-credential-marker", "legacy-sdk-marker", "entry-marker", "payload-marker"} {
					assert.NotContains(t, logs.String(), marker)
				}
			})
		}
	})

	t.Run("strict pin release failure logs one concrete error type and category", func(t *testing.T) {
		fixture := newBeaconFixture(t, defaultBeaconTestLimits(), false)
		pinReleaseErr := errors.New("pin release sentinel" + strings.Repeat("x", 2048))
		fixture.runtime.pin.err = pinReleaseErr
		body := `{"token":"secret","sdk":"sdk-metadata-marker","entries":[{"entries-marker":"payload-marker"}]}`
		response := fixture.post(body, "Bearer secret")
		assert.Equal(t, http.StatusInternalServerError, response.Code)
		assert.Equal(t, `"Unknown error when trying to push impressions into the staging queue"`, strings.TrimSpace(response.Body.String()))
		assert.NotContains(t, response.Body.String(), "pin release sentinel")
		assert.Equal(t, int32(1), fixture.resolutions.Load())
		assert.Equal(t, int32(1), fixture.runtime.pins.Load())
		assert.Equal(t, int32(1), fixture.runtime.pin.releases.Load())
		assert.Zero(t, fixture.legacySink.stages.Load())
		logs := fixture.logs.String()
		const stagingLogPrefix = "Error staging attributed beacon payload: "
		assert.Equal(t, 1, strings.Count(logs, stagingLogPrefix))
		assert.Contains(t, logs, stagingLogPrefix+"error_type=*fmt.wrapErrors category=pin_release")
		for _, marker := range []string{"pin release sentinel", "releasing attributed generation pin", tasks.ErrAttributedPinRelease.Error(), "secret", "sdk-metadata-marker", "entries-marker", "payload-marker", `{"token"`} {
			assert.NotContains(t, logs, marker)
		}
	})

	t.Run("strict queue full responses stay quiet", func(t *testing.T) {
		for _, test := range []struct {
			name       string
			supported  bool
			wantStatus int
			wantBody   string
		}{
			{name: "supported SDK retry", supported: true, wantStatus: http.StatusServiceUnavailable},
			{name: "legacy queue full contract", wantStatus: http.StatusInternalServerError, wantBody: `"Impressions queue is full, please retry later."`},
		} {
			t.Run(test.name, func(t *testing.T) {
				fixture := newBeaconFixture(t, defaultBeaconTestLimits(), test.supported)
				assert.Equal(t, http.StatusNoContent, fixture.post(`{"token":"secret","entries":[1]}`, "").Code)
				response := fixture.post(`{"token":"secret","entries":[2]}`, "")
				assert.Equal(t, test.wantStatus, response.Code)
				assert.Equal(t, test.wantBody, strings.TrimSpace(response.Body.String()))
				assert.Empty(t, fixture.logs.String())
			})
		}
	})

	t.Run("strict queue closed response stays quiet", func(t *testing.T) {
		fixture := newBeaconFixture(t, defaultBeaconTestLimits(), false)
		drainCtx, drainCancel := context.WithTimeout(context.Background(), 2*time.Second)
		require.NoError(t, fixture.queue.Drain(drainCtx))
		drainCancel()
		response := fixture.post(`{"token":"secret","entries":[1]}`, "")
		assert.Equal(t, http.StatusServiceUnavailable, response.Code)
		assert.Equal(t, "1", response.Header().Get("Retry-After"))
		assert.Empty(t, response.Body.String())
		assert.Equal(t, int32(1), fixture.runtime.pin.releases.Load())
		assert.Empty(t, fixture.logs.String())
	})

	t.Run("strict request cancellation stays quiet", func(t *testing.T) {
		fixture := newBeaconFixture(t, defaultBeaconTestLimits(), false)
		requestCtx, cancelRequest := context.WithCancel(context.Background())
		fixture.runtime.pin.onRelease = cancelRequest
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		request := httptest.NewRequest(http.MethodPost, "/api/testImpressions/beacon", strings.NewReader(`{"token":"secret","entries":[1]}`))
		ctx.Request = request.WithContext(requestCtx)
		fixture.controller.TestImpressionsBeacon(ctx)
		assert.Equal(t, http.StatusInternalServerError, recorder.Code)
		assert.Equal(t, `"Unknown error when trying to push impressions into the staging queue"`, strings.TrimSpace(recorder.Body.String()))
		assert.Equal(t, int32(1), fixture.runtime.pin.releases.Load())
		assert.Equal(t, int64(1), fixture.queue.Accounting("cell-a").DroppedBeforeAcceptance)
		assert.Empty(t, fixture.logs.String())
	})
}

func TestEventsAttributedBeaconConcurrentConfiguration(t *testing.T) {
	fixture := newBeaconFixture(t, defaultBeaconTestLimits(), false)
	config := concurrentBeaconTestConfig(fixture)
	require.NoError(t, fixture.controller.ConfigureAttributedBeacons(config))
	runAttributedBeaconConfigurationRace(t, config, fixture.controller.ConfigureAttributedBeacons, fixture.controller.TestImpressionsBeacon)
}

func concurrentBeaconTestConfig(fixture *beaconFixture) AttributedBeaconConfig {
	return AttributedBeaconConfig{
		Limits:  defaultBeaconTestLimits(),
		Process: fixture.process,
		Queue:   fixture.queue,
		Resolve: func(context.Context, string, string) (BeaconResolution, error) {
			return BeaconResolution{}, middleware.ErrCellUninitialized
		},
	}
}

func runAttributedBeaconConfigurationRace(t *testing.T, config AttributedBeaconConfig, configure func(AttributedBeaconConfig) error, handle func(*gin.Context)) {
	t.Helper()
	const iterations = 100
	start := make(chan struct{})
	var workers sync.WaitGroup
	workers.Add(2)
	go func() {
		defer workers.Done()
		<-start
		for i := 0; i < iterations; i++ {
			if err := configure(config); err != nil {
				t.Errorf("configure attributed beacons: %v", err)
				return
			}
		}
	}()
	go func() {
		defer workers.Done()
		<-start
		for i := 0; i < iterations; i++ {
			recorder := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(recorder)
			ctx.Request = httptest.NewRequest(http.MethodPost, "/api/beacon", strings.NewReader(`{"token":"secret","entries":[]}`))
			handle(ctx)
			if recorder.Code != http.StatusServiceUnavailable {
				t.Errorf("beacon handler status = %d, want %d", recorder.Code, http.StatusServiceUnavailable)
				return
			}
		}
	}()
	close(start)
	workers.Wait()
}

func defaultBeaconTestLimits() BeaconLimits {
	return BeaconLimits{MaxBodyBytes: 1024, MaxItems: 8, MaxExpandedBytes: 1024}
}

type beaconFixture struct {
	controller  *EventsServerController
	queue       *tasks.AttributedQueue
	process     *tasks.ProcessSubmissionAdmission
	runtime     *beaconTestRuntime
	legacySink  *beaconDeferredSink
	logs        *bytes.Buffer
	resolutions atomic.Int32
}

func newBeaconFixture(t *testing.T, limits BeaconLimits, supportedSDKQueueFullRetry bool) *beaconFixture {
	t.Helper()
	return newBeaconFixtureWithProcessLimits(t, limits, supportedSDKQueueFullRetry, tasks.ProcessSubmissionLimits{
		Decode: 1, Staging: 1, QueueItems: 1, QueueBytes: 1024,
	})
}

func newBeaconFixtureWithProcessLimits(t *testing.T, limits BeaconLimits, supportedSDKQueueFullRetry bool, processLimits tasks.ProcessSubmissionLimits) *beaconFixture {
	t.Helper()
	process, err := tasks.NewProcessSubmissionAdmission(processLimits)
	require.NoError(t, err)
	queue, err := tasks.NewAttributedQueue(context.Background(), tasks.AttributedQueueConfig{
		Limits:  tasks.AttributedQueueLimits{Items: 8, Bytes: 1024},
		Process: process,
		Recorders: map[string]tasks.AttributedRecorder{
			"cell-a": tasks.AttributedRecorderFunc(func(context.Context, tasks.AttributedPayload) error { return nil }),
		},
		Logger: logging.NewLogger(nil),
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		require.NoError(t, queue.Drain(ctx))
	})

	registry, err := middleware.NewCredentialRegistry([]proxyconf.CredentialBinding{{
		Credential: "secret", CellReference: "cell-a", Scopes: []string{proxyconf.ScopeEvents},
	}}, nil)
	require.NoError(t, err)
	runtime := &beaconTestRuntime{pin: &beaconTestPin{}}
	adapter := NewBeaconCredentialResolver(registry, func(reference string) (any, bool) {
		if reference != "cell-a" {
			return nil, false
		}
		return runtime, true
	})
	sink := &beaconDeferredSink{}
	logs := &bytes.Buffer{}
	logger := logging.NewLogger(&logging.LoggerOptions{LogLevel: logging.LevelError, ErrorWriter: logs})
	controller := NewEventsServerController(logger, sink, sink, sink, nil, func(string) bool { return true })
	fixture := &beaconFixture{controller: controller, queue: queue, process: process, runtime: runtime, legacySink: sink, logs: logs}
	require.NoError(t, controller.ConfigureAttributedBeacons(AttributedBeaconConfig{
		Limits:  limits,
		Process: process,
		Queue:   queue,
		Resolve: func(ctx context.Context, credential, scope string) (BeaconResolution, error) {
			fixture.resolutions.Add(1)
			return adapter(ctx, credential, scope)
		},
		SupportedSDKQueueFullRetry: supportedSDKQueueFullRetry,
	}))
	return fixture
}

func (f *beaconFixture) post(body, authorization string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/testImpressions/beacon", strings.NewReader(body))
	if authorization != "" {
		ctx.Request.Header.Set("Authorization", authorization)
	}
	f.controller.TestImpressionsBeacon(ctx)
	return recorder
}

type beaconDeferredSink struct {
	stages atomic.Int32
	err    error
}

func (s *beaconDeferredSink) Stage(interface{}) error {
	s.stages.Add(1)
	return s.err
}
func (*beaconDeferredSink) Start()          {}
func (*beaconDeferredSink) Stop(bool) error { return nil }
func (*beaconDeferredSink) IsRunning() bool { return false }

type beaconTestRuntime struct {
	pin  *beaconTestPin
	pins atomic.Int32
}

func (r *beaconTestRuntime) Pin(context.Context) (GenerationPin, error) {
	r.pins.Add(1)
	return r.pin, nil
}

type beaconTestPin struct {
	releases  atomic.Int32
	err       error
	onRelease func()
}

func (*beaconTestPin) Identity() caching.GenerationIdentity { return caching.GenerationIdentity{} }
func (*beaconTestPin) UpperCursors() caching.CursorBounds   { return nil }
func (*beaconTestPin) Responses() *caching.ResponseMap      { return nil }
func (*beaconTestPin) Insert(fn func() error) error         { return fn() }
func (p *beaconTestPin) Release() error {
	p.releases.Add(1)
	if p.onRelease != nil {
		p.onRelease()
	}
	return p.err
}

func TestBeaconStageErrorCategory(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want string
	}{
		{name: "pin release", err: fmt.Errorf("%w: %w", tasks.ErrAttributedPinRelease, errors.New("secret cause")), want: "pin_release"},
		{name: "queue full", err: tasks.ErrQueueFull, want: "queue_full"},
		{name: "queue closed", err: tasks.ErrAttributedQueueClosed, want: "queue_closed"},
		{name: "invalid payload", err: tasks.ErrInvalidAttributedPayload, want: "invalid_payload"},
		{name: "process overloaded", err: tasks.ErrProcessSubmissionOverloaded, want: "process_overloaded"},
		{name: "unknown cell", err: tasks.ErrUnknownAttributedCell, want: "unknown_cell"},
		{name: "arbitrary error", err: errors.New("untyped failure"), want: "unclassified"},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, beaconStageErrorCategory(test.err))
		})
	}
}
