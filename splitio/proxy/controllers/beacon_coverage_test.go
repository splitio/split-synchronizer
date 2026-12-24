package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	proxyconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/controllers/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBeaconMalformedBodyCoverage(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, test := range []struct {
		name   string
		body   string
		legacy bool
	}{
		{name: "empty body"},
		{name: "legacy null with malformed trailing token", body: `null not-json`, legacy: true},
		{name: "legacy null with trailing value", body: `null null`, legacy: true},
		{name: "non-object body", body: `[]`},
		{name: "object key token error", body: `{,`},
		{name: "token decode error", body: `{"token":}`},
		{name: "SDK decode error", body: `{"sdk":}`},
		{name: "missing entries value", body: `{"entries":`},
		{name: "entries value token error", body: `{"entries":}`},
		{name: "nested object key token error", body: `{"entries":[{,}]}`},
		{name: "nested object value error", body: `{"entries":[{"x":}]}`},
		{name: "unknown field value error", body: `{"unknown":}`},
		{name: "nested object closing token error", body: `{"entries":[{]}`},
		{name: "array closing token error", body: `{"entries":[}]`},
		{name: "beacon object closing token error", body: `{"entries":[]]`},
		{name: "malformed trailing token", body: `{"token":"secret"} not-json`},
		{name: "trailing JSON value", body: `{"token":"secret"} null`},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newBeaconFixture(t, defaultBeaconTestLimits(), false)
			if test.legacy {
				fixture.controller.beacon.Store(nil)
			}
			response := fixture.post(test.body, "")
			assert.Equal(t, http.StatusBadRequest, response.Code)
			assert.Zero(t, fixture.resolutions.Load())
			assert.Zero(t, fixture.runtime.pins.Load())
			assert.Zero(t, fixture.legacySink.stages.Load())
			assert.Zero(t, fixture.queue.Accounting("cell-a").Accepted)
			assert.Empty(t, fixture.logs.String(), "malformed request data must not be logged")
		})
	}
}

func TestBeaconLegacyNullCoverage(t *testing.T) {
	fixture := newBeaconFixture(t, defaultBeaconTestLimits(), false)
	fixture.controller.beacon.Store(nil)
	response := fixture.post(`null`, "")
	assert.Equal(t, http.StatusNoContent, response.Code)
	assert.Equal(t, int32(1), fixture.legacySink.stages.Load())
	assert.Zero(t, fixture.resolutions.Load())
	assert.Zero(t, fixture.runtime.pins.Load())
	assert.Zero(t, fixture.queue.Accounting("cell-a").Accepted)
	assert.Empty(t, fixture.logs.String())
}

func TestBeaconScalarEntriesCoverage(t *testing.T) {
	fixture := newBeaconFixture(t, defaultBeaconTestLimits(), false)
	response := fixture.post(`{"token":"unknown","entries":1}`, "")
	assert.Equal(t, http.StatusUnauthorized, response.Code)
	assert.Equal(t, int32(1), fixture.resolutions.Load())
	assert.Zero(t, fixture.runtime.pins.Load())
	assert.Zero(t, fixture.queue.Accounting("cell-a").Accepted)
	assert.Empty(t, fixture.logs.String())
}

func TestBeaconValueOffsetAndDelimiterCoverage(t *testing.T) {
	for _, test := range []struct {
		name       string
		data       string
		offset     int64
		wantIndex  int
		wantErrMsg string
	}{
		{name: "negative offset", offset: -1, wantErrMsg: "invalid beacon value offset"},
		{name: "offset beyond body", data: "1", offset: 2, wantErrMsg: "invalid beacon value offset"},
		{name: "whitespace before and after colon", data: " \t: \n1", wantIndex: 5},
		{name: "missing value", data: " \t: \n", wantErrMsg: "missing beacon value"},
	} {
		t.Run(test.name, func(t *testing.T) {
			index, err := beaconValueOffset([]byte(test.data), test.offset)
			if test.wantErrMsg != "" {
				assert.EqualError(t, err, test.wantErrMsg)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.wantIndex, index)
		})
	}

	t.Run("unexpected closing delimiter", func(t *testing.T) {
		decoder := json.NewDecoder(strings.NewReader(`{}`))
		opening, err := decoder.Token()
		require.NoError(t, err)
		require.Equal(t, json.Delim('{'), opening)
		_, err = scanBeaconValue(decoder, false, false, 0, 0, 0)
		assert.EqualError(t, err, "unexpected JSON delimiter")
	})
}

func TestBeaconCredentialResolverCellCoverage(t *testing.T) {
	registry, err := middleware.NewCredentialRegistry([]proxyconf.CredentialBinding{{
		Credential: "secret", CellReference: "cell-a", Scopes: []string{proxyconf.ScopeEvents},
	}}, nil)
	require.NoError(t, err)

	for _, test := range []struct {
		name   string
		lookup middleware.CellLookup
	}{
		{name: "nil cell lookup"},
		{name: "uninitialized cell", lookup: func(string) (any, bool) { return nil, false }},
		{name: "nil cell runtime", lookup: func(string) (any, bool) { return nil, true }},
	} {
		t.Run(test.name, func(t *testing.T) {
			resolver := NewBeaconCredentialResolver(registry, test.lookup)
			_, err := resolver(context.Background(), "secret", proxyconf.ScopeEvents)
			require.ErrorIs(t, err, middleware.ErrCellUninitialized)
		})
	}
}

func TestBeaconCredentialRejectionCoverage(t *testing.T) {
	t.Run("multiple authorization headers", func(t *testing.T) {
		fixture := newBeaconFixture(t, defaultBeaconTestLimits(), false)
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/api/testImpressions/beacon", strings.NewReader(`{"token":"secret","entries":[]}`))
		ctx.Request.Header.Add("Authorization", "Bearer secret")
		ctx.Request.Header.Add("Authorization", "Bearer secret")
		fixture.controller.TestImpressionsBeacon(ctx)
		assert.Equal(t, http.StatusBadRequest, recorder.Code)
		assert.Zero(t, fixture.resolutions.Load())
		assert.Zero(t, fixture.runtime.pins.Load())
		assert.Zero(t, fixture.queue.Accounting("cell-a").Accepted)
		assert.Empty(t, fixture.logs.String())
	})

	t.Run("forbidden credential scope", func(t *testing.T) {
		fixture := newBeaconFixture(t, defaultBeaconTestLimits(), false)
		fixture.controller.beacon.Load().Resolve = func(context.Context, string, string) (BeaconResolution, error) {
			return BeaconResolution{}, middleware.ErrForbiddenScope
		}
		response := fixture.post(`{"token":"secret","entries":[]}`, "")
		assert.Equal(t, http.StatusForbidden, response.Code)
		assert.Zero(t, fixture.runtime.pins.Load())
		assert.Zero(t, fixture.queue.Accounting("cell-a").Accepted)
		assert.Empty(t, fixture.logs.String())
	})
}

func TestBeaconNilBodyCoverage(t *testing.T) {
	fixture := newBeaconFixture(t, defaultBeaconTestLimits(), false)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/testImpressions/beacon", nil)
	ctx.Request.Body = nil
	ctx.Request.Header.Set("Authorization", "Bearer authorization-marker")
	fixture.controller.TestImpressionsBeacon(ctx)
	assert.Equal(t, http.StatusBadRequest, recorder.Code)
	assert.Contains(t, fixture.logs.String(), "Nil body for beacon request.")
	assert.NotContains(t, fixture.logs.String(), "authorization-marker")
	assert.Zero(t, fixture.resolutions.Load())
	assert.Zero(t, fixture.runtime.pins.Load())
	assert.Zero(t, fixture.queue.Accounting("cell-a").Accepted)
}

func TestBeaconPostResolutionOverloadCoverage(t *testing.T) {
	t.Run("cell is uninitialized", func(t *testing.T) {
		fixture := newBeaconFixture(t, defaultBeaconTestLimits(), false)
		fixture.controller.beacon.Load().Resolve = func(context.Context, string, string) (BeaconResolution, error) {
			return BeaconResolution{}, middleware.ErrCellUninitialized
		}
		response := fixture.post(`{"token":"secret","entries":[]}`, "")
		assert.Equal(t, http.StatusServiceUnavailable, response.Code)
		assert.Equal(t, "1", response.Header().Get("Retry-After"))
		assert.Zero(t, fixture.runtime.pins.Load())
		assert.Zero(t, fixture.queue.Accounting("cell-a").Accepted)
		assert.Empty(t, fixture.logs.String())
	})

	t.Run("runtime does not source generations", func(t *testing.T) {
		fixture := newBeaconFixture(t, defaultBeaconTestLimits(), false)
		fixture.controller.beacon.Load().Resolve = func(context.Context, string, string) (BeaconResolution, error) {
			return BeaconResolution{
				Credential: middleware.CredentialResolution{CellReference: "cell-a"},
				Runtime:    struct{}{},
			}, nil
		}
		response := fixture.post(`{"token":"secret","entries":[]}`, "")
		assert.Equal(t, http.StatusServiceUnavailable, response.Code)
		assert.Equal(t, "1", response.Header().Get("Retry-After"))
		assert.Zero(t, fixture.runtime.pins.Load())
		assert.Zero(t, fixture.queue.Accounting("cell-a").Accepted)
		assert.Empty(t, fixture.logs.String())
	})

	t.Run("generation pin failure", func(t *testing.T) {
		fixture := newBeaconFixture(t, defaultBeaconTestLimits(), false)
		runtime := &beaconPinErrorRuntime{}
		fixture.controller.beacon.Load().Resolve = func(context.Context, string, string) (BeaconResolution, error) {
			return BeaconResolution{
				Credential: middleware.CredentialResolution{CellReference: "cell-a"},
				Runtime:    runtime,
			}, nil
		}
		response := fixture.post(`{"token":"secret","entries":[]}`, "")
		assert.Equal(t, http.StatusServiceUnavailable, response.Code)
		assert.Equal(t, "1", response.Header().Get("Retry-After"))
		assert.Equal(t, 1, runtime.calls)
		assert.Zero(t, fixture.queue.Accounting("cell-a").Accepted)
		assert.Empty(t, fixture.logs.String())
	})
}

type beaconPinErrorRuntime struct {
	calls int
}

func (r *beaconPinErrorRuntime) Pin(context.Context) (GenerationPin, error) {
	r.calls++
	return nil, errors.New("pin sentinel")
}
