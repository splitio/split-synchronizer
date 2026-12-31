package controllers

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/splitio/go-split-commons/v10/service"
	cmnStorage "github.com/splitio/go-split-commons/v10/storage"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/caching"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/controllers/middleware"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/flagsets"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
)

var errResponseEncodingMismatch = errors.New("final response encoding differs from its generation key")

const (
	generationPinContextKey      = "proxy.generation-pin"
	generationKeyContextKey      = "proxy.generation-key"
	generationFlagSetsContextKey = "proxy.generation-flag-sets"
	generationSkipCacheKey       = "proxy.generation-skip-cache"
)

// SDKDependencies is the complete SDK serving view supplied by one pinned generation.
type SDKDependencies struct {
	// Fetcher is the cell-scoped upstream split fetcher.
	Fetcher service.SplitFetcher
	// SplitStorage serves splits only from the pinned generation.
	SplitStorage storage.ProxySplitStorage
	// SegmentStorage serves segments only from the pinned generation.
	SegmentStorage storage.ProxySegmentStorage
	// RuleBasedSegmentStorage serves rule-based segments only from the pinned generation.
	RuleBasedSegmentStorage storage.ProxyRuleBasedSegmentsStorage
	// FlagSetMatcher evaluates the pinned generation's flag-set selection.
	FlagSetMatcher flagsets.FlagSetMatcher
	// LargeSegmentStorage serves large segments only from the pinned generation.
	LargeSegmentStorage cmnStorage.LargeSegmentsStorage
	// SpecVersion is the pinned flag representation specification.
	SpecVersion string
}

// GenerationPin owns one request's complete immutable generation and its exact-once release.
type GenerationPin interface {
	// Identity returns the complete immutable generation identity.
	Identity() caching.GenerationIdentity
	// UpperCursors returns the complete pinned upper cursor bounds.
	UpperCursors() caching.CursorBounds
	// Responses returns the response map owned by this pinned generation.
	Responses() *caching.ResponseMap
	// Release releases the request pin exactly once.
	Release() error
}

// SDKGenerationPin is a generation pin with a complete SDK dependency view.
type SDKGenerationPin interface {
	GenerationPin
	// SDKDependencies returns the complete pinned SDK serving view.
	SDKDependencies() SDKDependencies
}

// GenerationSource pins the current complete generation for one exact resolved cell.
type GenerationSource interface {
	// Pin acquires the current complete generation for the request lifetime.
	Pin(context.Context) (GenerationPin, error)
}

// PinResolvedGeneration pins after exact cell admission and holds the pin through final write or cancellation.
func PinResolvedGeneration(logger logging.LoggerInterface) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		if _, ok := middleware.CellPermitFromContext(ctx); !ok {
			abortCellOverloaded(ctx)
			return
		}
		runtime, ok := middleware.ResolvedCell(ctx)
		if !ok {
			abortCellOverloaded(ctx)
			return
		}
		source, ok := runtime.(GenerationSource)
		if !ok {
			abortCellOverloaded(ctx)
			return
		}
		pin, err := source.Pin(ctx.Request.Context())
		if err != nil {
			abortCellOverloaded(ctx)
			return
		}
		ctx.Set(generationPinContextKey, pin)
		defer func() {
			if err := pin.Release(); err != nil {
				logger.Error("generation pin release failed (route ", ctx.FullPath(), ", cell ", pin.Identity().Cell, "): ", err)
			}
		}()
		ctx.Next()
	}
}

// GenerationPinFromContext returns the request's held generation pin.
func GenerationPinFromContext(ctx *gin.Context) (GenerationPin, bool) {
	value, ok := ctx.Get(generationPinContextKey)
	if !ok {
		return nil, false
	}
	pin, ok := value.(GenerationPin)
	return pin, ok
}

func (c *SdkServerController) forRequest(ctx *gin.Context) (*SdkServerController, bool) {
	pin, ok := GenerationPinFromContext(ctx)
	if !ok {
		return c, true
	}
	sdkPin, ok := pin.(SDKGenerationPin)
	if !ok {
		c.logger.Error("resolved generation pin missing SDK dependency view (route ", ctx.FullPath(), ", cell ", pin.Identity().Cell, ")")
		ctx.AbortWithStatus(http.StatusInternalServerError)
		return nil, false
	}
	deps := sdkPin.SDKDependencies()
	scoped := *c
	scoped.fetcher = deps.Fetcher
	scoped.proxySplitStorage = deps.SplitStorage
	scoped.proxySegmentStorage = deps.SegmentStorage
	scoped.proxyRBSegmentStorage = deps.RuleBasedSegmentStorage
	scoped.fsmatcher = deps.FlagSetMatcher
	scoped.largeSegmentStorage = deps.LargeSegmentStorage
	scoped.specVersion = deps.SpecVersion
	return &scoped, true
}

// CacheGenerationResponses serves controller-owned generation cache hits and coalesces misses.
// Admission and pin acquisition must run before this middleware.
func CacheGenerationResponses(coalescer *caching.Coalescer, logger logging.LoggerInterface) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		permit, ok := middleware.CellPermitFromContext(ctx)
		if !ok {
			abortCellOverloaded(ctx)
			return
		}
		pin, ok := GenerationPinFromContext(ctx)
		if !ok {
			abortCellOverloaded(ctx)
			return
		}
		responses := pin.Responses()
		selection := prepareGenerationFlagSets(ctx, pin)
		key, encoding, cacheable, err := generationKeyForRequest(ctx, pin, selection)
		if err != nil {
			releaseGenerationPin(ctx)
			ctx.AbortWithStatus(http.StatusBadRequest)
			return
		}

		var returnCopyCharge int64
		writeSucceeded := false
		chargeReturnCopy := func(size int64) error {
			if err := permit.Charge(size); err != nil {
				return err
			}
			returnCopyCharge += size
			return nil
		}
		defer func() {
			if writeSucceeded || returnCopyCharge == 0 {
				return
			}
			if err := permit.Rollback(returnCopyCharge); err != nil {
				_ = ctx.Error(err) // Record the rollback failure without changing the response.
				logger.Error("generation response charge rollback failed ", requestLogContext(ctx), ": ", err)
			}
		}()
		writeResponse := func(response caching.GenerationResponse, charge int64) {
			if err := finishGenerationWrite(ctx, response, charge); err != nil {
				_ = ctx.Error(err) // Surface the write error to post-handler observers.
				// Debug level: a client that disconnects mid-response is expected.
				logger.Debug("generation response write failed ", requestLogContext(ctx), ": ", err)
				return
			}
			writeSucceeded = true
		}

		captured := false
		leader := true
		var additionalCharge int64
		captureResponse := func(leaderCtx context.Context) (caching.GenerationResponse, error) {
			captured = true
			capture := newCaptureResponseWriter(ctx.Writer, permit)
			ctx.Writer = capture
			defer func() { ctx.Writer = capture.ResponseWriter }()
			ctx.Next()
			if capture.err != nil {
				return caching.GenerationResponse{}, capture.err
			}
			if err := leaderCtx.Err(); err != nil {
				return caching.GenerationResponse{}, err
			}
			candidate := capture.response(key, pin.UpperCursors())
			candidate, additionalCharge, err = encodeGenerationResponse(candidate, encoding, permit.Charge)
			return candidate, err
		}

		var response caching.GenerationResponse
		if !cacheable {
			response, err = captureResponse(ctx.Request.Context())
		} else {
			ctx.Set(generationKeyContextKey, key)
			cached, hit, cacheErr := responses.GetCharged(key, chargeReturnCopy)
			if cacheErr != nil {
				ctx.Abort()
				serveGenerationError(ctx, cacheErr, logger)
				return
			}
			if hit {
				ctx.Abort()
				writeResponse(cached, 0)
				return
			}

			leader = false
			response, err = coalescer.DoCharged(ctx.Request.Context(), key, func(leaderCtx context.Context) (caching.GenerationResponse, error) {
				leader = true
				cached, hit, cacheErr := responses.GetCharged(key, chargeReturnCopy)
				if cacheErr != nil {
					return caching.GenerationResponse{}, cacheErr
				}
				if hit {
					return cached, nil
				}
				candidate, err := captureResponse(leaderCtx)
				if err != nil {
					return caching.GenerationResponse{}, err
				}
				if candidate.Successful && !ctx.GetBool(generationSkipCacheKey) {
					retainedCharge := caching.RetainedGenerationResponseSize(candidate)
					if err := permit.Charge(retainedCharge); err != nil {
						return caching.GenerationResponse{}, err
					}
					if !responses.Put(candidate) {
						if err := permit.Rollback(retainedCharge); err != nil {
							return caching.GenerationResponse{}, err
						}
					}
				}
				return candidate, nil
			}, chargeReturnCopy)
		}
		ctx.Abort()
		if err != nil {
			serveGenerationError(ctx, err, logger)
			return
		}
		var charge int64
		if !cacheable {
			// Charge the copy as a return copy so that a failed write refunds it.
			if err := chargeReturnCopy(caching.RetainedGenerationResponseSize(response)); err != nil {
				serveGenerationError(ctx, err, logger)
				return
			}
			charge = additionalCharge
		} else if captured && leader {
			// Capture already charged the body bytes; only the non-body retained overhead remains.
			charge = additionalCharge
		}
		writeResponse(response, charge)
	}
}

func finishGenerationWrite(ctx *gin.Context, response caching.GenerationResponse, charge int64) error {
	err := writeGenerationResponse(ctx, response, charge)
	if err != nil && errors.Is(err, middleware.ErrAdmissionOverloaded) {
		abortCellOverloaded(ctx)
	}
	return err
}

func prepareGenerationFlagSets(ctx *gin.Context, pin GenerationPin) []string {
	if ctx.FullPath() != "/api/splitChanges" {
		return nil
	}
	sdkPin, ok := pin.(SDKGenerationPin)
	if !ok {
		return nil
	}
	matcher := sdkPin.SDKDependencies().FlagSetMatcher
	selection := matcher.Sanitize(requestedFlagSets(ctx))
	ctx.Set(generationFlagSetsContextKey, selection)
	return selection
}

func requestedFlagSets(ctx *gin.Context) []string {
	if raw, ok := ctx.GetQuery("sets"); ok {
		return strings.Split(raw, ",")
	}
	return nil
}

func effectiveGenerationFlagSets(ctx *gin.Context) ([]string, bool) {
	value, ok := ctx.Get(generationFlagSetsContextKey)
	if !ok {
		return nil, false
	}
	selection, ok := value.([]string)
	return selection, ok
}

func generationKeyForRequest(ctx *gin.Context, pin GenerationPin, selection []string) (caching.GenerationKey, string, bool, error) {
	query, err := url.ParseQuery(ctx.Request.URL.RawQuery)
	if err != nil {
		return caching.GenerationKey{}, "", false, err
	}
	gzipAccepted, cacheable, err := acceptsGzip(ctx.Request.Header.Values("Accept-Encoding"))
	if err != nil {
		return caching.GenerationKey{}, "", false, err
	}
	encoding := "identity"
	if gzipAccepted {
		encoding = "gzip"
	}
	representation := ctx.FullPath()
	if representation == "/api/splitChanges" {
		representation += ":" + ctx.DefaultQuery("s", "legacy")
		if len(query["sets"]) <= 1 && selection != nil {
			if len(selection) == 0 {
				query.Del("sets")
			} else {
				query.Set("sets", strings.Join(selection, ","))
			}
		}
	}
	key, err := caching.NewGenerationKey(pin.Identity(), caching.RequestIdentity{
		Route:          ctx.FullPath(),
		Path:           ctx.Request.URL.Path,
		Query:          query,
		Representation: representation,
		Encoding:       encoding,
	})
	return key, encoding, cacheable, err
}

func acceptsGzip(values []string) (bool, bool, error) {
	accepted := false
	zeroQuality := false
	for _, value := range values {
		for _, item := range strings.Split(value, ",") {
			parts := strings.Split(item, ";")
			if strings.TrimSpace(strings.ToLower(parts[0])) != "gzip" {
				continue
			}
			quality := 1.0
			qualitySeen := false
			for _, parameter := range parts[1:] {
				parameter = strings.TrimSpace(parameter)
				name, raw, found := strings.Cut(parameter, "=")
				if !found {
					if strings.EqualFold(parameter, "q") {
						return false, false, errors.New("invalid gzip quality")
					}
					continue
				}
				if !strings.EqualFold(strings.TrimSpace(name), "q") {
					continue
				}
				if qualitySeen {
					return false, false, errors.New("duplicate gzip quality")
				}
				qualitySeen = true
				parsed, err := parseGzipQuality(raw)
				if err != nil {
					return false, false, err
				}
				quality = parsed
			}
			if quality == 0 {
				zeroQuality = true
				continue
			}
			accepted = true
		}
	}
	return accepted, accepted || !zeroQuality, nil
}

func parseGzipQuality(raw string) (float64, error) {
	value := strings.TrimSpace(raw)
	if value == "0" || value == "1" {
		return strconv.ParseFloat(value, 64)
	}
	if len(value) < 2 || len(value) > 5 || value[1] != '.' || (value[0] != '0' && value[0] != '1') {
		return 0, errors.New("invalid gzip quality")
	}
	for index := 2; index < len(value); index++ {
		if value[index] < '0' || value[index] > '9' || (value[0] == '1' && value[index] != '0') {
			return 0, errors.New("invalid gzip quality")
		}
	}
	quality, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return 0, errors.New("invalid gzip quality")
	}
	return quality, nil
}

type captureResponseWriter struct {
	gin.ResponseWriter
	permit      *middleware.CellPermit
	header      http.Header
	body        bytes.Buffer
	status      int
	wroteHeader bool
	flushed     bool
	err         error
}

func newCaptureResponseWriter(writer gin.ResponseWriter, permit *middleware.CellPermit) *captureResponseWriter {
	return &captureResponseWriter{ResponseWriter: writer, permit: permit, header: make(http.Header), status: http.StatusOK}
}

func (w *captureResponseWriter) Header() http.Header { return w.header }

func (w *captureResponseWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.status = status
}

func (w *captureResponseWriter) WriteHeaderNow() {
	w.wroteHeader = true
}

func (w *captureResponseWriter) Write(body []byte) (int, error) {
	w.WriteHeaderNow()
	if w.err != nil {
		return 0, w.err
	}
	if err := w.permit.Charge(int64(len(body))); err != nil {
		w.err = err
		return 0, err
	}
	return w.body.Write(body)
}

func (w *captureResponseWriter) WriteString(value string) (int, error) {
	return w.Write([]byte(value))
}

func (w *captureResponseWriter) Status() int { return w.status }
func (w *captureResponseWriter) Size() int   { return w.body.Len() }
func (w *captureResponseWriter) Written() bool {
	return w.wroteHeader
}
func (w *captureResponseWriter) Flush() {
	w.WriteHeaderNow()
	w.flushed = true
}

func (w *captureResponseWriter) response(key caching.GenerationKey, cursors caching.CursorBounds) caching.GenerationResponse {
	return caching.GenerationResponse{
		Key:          key,
		UpperCursors: cursors,
		StatusCode:   w.status,
		Header:       w.header,
		Body:         w.body.Bytes(),
		Successful:   w.status >= http.StatusOK && w.status < http.StatusMultipleChoices,
		Negative:     w.status == http.StatusNotFound || w.status == http.StatusGone,
		Flushed:      w.flushed,
	}
}

type chargedResponseBuffer struct {
	bytes.Buffer
	charge func(int64) error
}

func (b *chargedResponseBuffer) Write(body []byte) (int, error) {
	if b.charge != nil {
		if err := b.charge(int64(len(body))); err != nil {
			return 0, err
		}
	}
	return b.Buffer.Write(body)
}

func encodeGenerationResponse(response caching.GenerationResponse, encoding string, charge func(int64) error) (caching.GenerationResponse, int64, error) {
	current := response.Header.Get("Content-Encoding")
	if encoding == "identity" {
		if current != "" && current != "identity" {
			return caching.GenerationResponse{}, 0, errResponseEncodingMismatch
		}
		return response, caching.RetainedGenerationResponseSize(response) - int64(len(response.Body)), nil
	}
	if current != "" {
		if current != "gzip" {
			return caching.GenerationResponse{}, 0, errResponseEncodingMismatch
		}
		return response, caching.RetainedGenerationResponseSize(response) - int64(len(response.Body)), nil
	}
	if len(response.Body) == 0 {
		return response, caching.RetainedGenerationResponseSize(response) - int64(len(response.Body)), nil
	}
	var compressed chargedResponseBuffer
	compressed.charge = charge
	writer := gzip.NewWriter(&compressed)
	if _, err := writer.Write(response.Body); err != nil {
		closeErr := writer.Close()
		return caching.GenerationResponse{}, 0, errors.Join(err, closeErr)
	}
	if err := writer.Close(); err != nil {
		return caching.GenerationResponse{}, 0, fmt.Errorf("finish gzip response: %w", err)
	}
	response.Body = compressed.Bytes()
	response.Header.Set("Content-Encoding", "gzip")
	response.Header.Add("Vary", "Accept-Encoding")
	response.Header.Del("Content-Length")
	return response, caching.RetainedGenerationResponseSize(response) - int64(len(response.Body)), nil
}

func releaseGenerationPin(ctx *gin.Context) {
	if pin, ok := GenerationPinFromContext(ctx); ok {
		// The middleware defer reports release errors and keeps cleanup exact-once.
		_ = pin.Release()
	}
}

func writeGenerationResponse(ctx *gin.Context, response caching.GenerationResponse, charge int64) error {
	if permit, ok := middleware.CellPermitFromContext(ctx); ok && charge > 0 {
		if err := permit.Charge(charge); err != nil {
			releaseGenerationPin(ctx)
			return err
		}
	}
	releaseGenerationPin(ctx)
	header := ctx.Writer.Header()
	for name, values := range response.Header {
		header[name] = append([]string(nil), values...)
	}
	ctx.Writer.WriteHeader(response.StatusCode)
	if len(response.Body) > 0 {
		if _, err := ctx.Writer.Write(response.Body); err != nil {
			// Client write errors terminate the response; pin and permit cleanup remain deferred.
			return err
		}
	}
	if response.Flushed {
		ctx.Writer.Flush()
	}
	return nil
}

func serveGenerationError(ctx *gin.Context, err error, logger logging.LoggerInterface) {
	releaseGenerationPin(ctx)
	if errors.Is(err, middleware.ErrAdmissionOverloaded) || errors.Is(err, caching.ErrTooManyFlights) || errors.Is(err, caching.ErrTooManyWaiters) {
		abortCellOverloaded(ctx)
		return
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	logger.Error("generation response failed ", requestLogContext(ctx), ": ", err)
	ctx.AbortWithStatus(http.StatusInternalServerError)
}

func abortCellOverloaded(ctx *gin.Context) {
	ctx.Header("Retry-After", "1")
	ctx.Header("Content-Length", "0")
	ctx.Writer.Header().Del("Content-Encoding")
	ctx.Writer.Header().Del("Content-Type")
	ctx.AbortWithStatus(http.StatusServiceUnavailable)
}
