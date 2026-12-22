package controllers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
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
				assert.Zero(t, fixture.queue.Accounting("cell-a").Accepted)
			})
		}
	})

	t.Run("duplicate fields and header body conflicts have no side effects", func(t *testing.T) {
		for _, test := range []struct {
			name   string
			body   string
			header string
		}{
			{name: "duplicate token", body: `{"token":"secret","token":"other","entries":[]}`},
			{name: "duplicate entries", body: `{"token":"secret","entries":[],"entries":[]}`},
			{name: "nested duplicate", body: `{"token":"secret","entries":[{"x":1,"x":2}]}`},
			{name: "header conflict", body: `{"token":"secret","entries":[]}`, header: "Bearer other"},
			{name: "malformed header", body: `{"token":"secret","entries":[]}`, header: "Basic secret"},
		} {
			t.Run(test.name, func(t *testing.T) {
				fixture := newBeaconFixture(t, defaultBeaconTestLimits(), false)
				response := fixture.post(test.body, test.header)
				assert.Equal(t, http.StatusBadRequest, response.Code)
				assert.Zero(t, fixture.resolutions.Load())
				assert.Zero(t, fixture.runtime.pins.Load())
				assert.Zero(t, fixture.legacySink.stages.Load())
				assert.Zero(t, fixture.queue.Accounting("cell-a").Accepted)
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
		assert.Equal(t, tasks.AttributedCount{Items: 1, Bytes: 3}, fixture.queue.Accounting("cell-a").Accepted)
	})

	t.Run("unknown credential rejects before pin or queue", func(t *testing.T) {
		fixture := newBeaconFixture(t, defaultBeaconTestLimits(), false)
		response := fixture.post(`{"token":"unknown","entries":[]}`, "")
		assert.Equal(t, http.StatusUnauthorized, response.Code)
		assert.Equal(t, int32(1), fixture.resolutions.Load())
		assert.Zero(t, fixture.runtime.pins.Load())
		assert.Zero(t, fixture.queue.Accounting("cell-a").Accepted)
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
		assert.Zero(t, fixture.queue.Accounting("cell-a").Accepted)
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
		assert.Zero(t, fixture.queue.Accounting("cell-a").Accepted)
	})

	t.Run("process queue full uses 503 only with supported SDK proof", func(t *testing.T) {
		proved := newBeaconFixture(t, defaultBeaconTestLimits(), true)
		assert.Equal(t, http.StatusNoContent, proved.post(`{"token":"secret","entries":[1]}`, "").Code)
		response := proved.post(`{"token":"secret","entries":[2]}`, "")
		assert.Equal(t, http.StatusServiceUnavailable, response.Code)
		assert.Equal(t, "1", response.Header().Get("Retry-After"))
		assert.Empty(t, response.Body.String())
		assert.Equal(t, tasks.AttributedCount{Items: 1, Bytes: 3}, proved.queue.Accounting("cell-a").DroppedBeforeAcceptance)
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
		assert.Equal(t, tasks.AttributedCount{Items: 1, Bytes: 3}, fixture.queue.Accounting("cell-a").Accepted)
		assert.Equal(t, tasks.AttributedCount{Items: 1, Bytes: 4}, fixture.queue.Accounting("cell-a").DroppedBeforeAcceptance)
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

	t.Run("legacy queue full status and body remain unchanged", func(t *testing.T) {
		sink := &beaconDeferredSink{err: tasks.ErrQueueFull}
		controller := NewEventsServerController(logging.NewLogger(nil), sink, sink, sink, nil, func(string) bool { return true })
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/api/testImpressions/beacon", strings.NewReader(`{"token":"secret","entries":[]}`))
		controller.TestImpressionsBeacon(ctx)
		assert.Equal(t, http.StatusInternalServerError, recorder.Code)
		assert.Equal(t, `"Impressions queue is full, please retry later."`, strings.TrimSpace(recorder.Body.String()))
		assert.Equal(t, int32(1), sink.stages.Load())
	})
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
	controller := NewEventsServerController(logging.NewLogger(nil), sink, sink, sink, nil, func(string) bool { return true })
	fixture := &beaconFixture{controller: controller, queue: queue, process: process, runtime: runtime, legacySink: sink}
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
	releases atomic.Int32
}

func (*beaconTestPin) Identity() caching.GenerationIdentity { return caching.GenerationIdentity{} }
func (*beaconTestPin) UpperCursors() caching.CursorBounds   { return nil }
func (*beaconTestPin) Insert(fn func() error) error         { return fn() }
func (p *beaconTestPin) Release() error {
	p.releases.Add(1)
	return nil
}
