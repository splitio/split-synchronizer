package controllers

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-toolkit/v5/logging"
	proxyconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/controllers/middleware"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/tasks"
)

const maxBeaconJSONDepth = 64

// maxLegacyBeaconJSONDepth keeps legacy beacons at the nesting json.Unmarshal accepted: 10000 levels
// including the outer object.
const maxLegacyBeaconJSONDepth = 9999

var (
	// ErrInvalidAttributedBeaconConfig reports incomplete strict beacon bounds or adapters.
	ErrInvalidAttributedBeaconConfig = errors.New("invalid attributed beacon configuration")
	// ErrBeaconItemLimit reports too many top-level entries items.
	ErrBeaconItemLimit = errors.New("beacon entries item limit exceeded")
	// ErrBeaconExpandedByteLimit reports an expanded entries payload above its configured bound.
	ErrBeaconExpandedByteLimit = errors.New("beacon expanded entries byte limit exceeded")
)

// BeaconLimits bounds the compressed request body, decoded entries items, and retained expanded bytes.
type BeaconLimits struct {
	// MaxBodyBytes bounds the compressed beacon request body.
	MaxBodyBytes int64
	// MaxItems bounds decoded top-level entries items.
	MaxItems int
	// MaxExpandedBytes bounds retained expanded entries payloads.
	MaxExpandedBytes int64
}

// BeaconResolution binds one authenticated credential to its exact initialized cell runtime.
type BeaconResolution struct {
	// Credential is the authenticated credential and exact cell binding.
	Credential middleware.CredentialResolution
	// Runtime is the initialized runtime for the bound cell.
	Runtime any
}

// BeaconResolverFunc resolves and authorizes a body credential before any pin, listener, sink, or queue access.
type BeaconResolverFunc func(context.Context, string, string) (BeaconResolution, error)

// NewBeaconCredentialResolver adapts S07 exact credential and cell resolution for decoded beacon tokens.
func NewBeaconCredentialResolver(registry *middleware.CredentialRegistry, lookup middleware.CellLookup) BeaconResolverFunc {
	return func(_ context.Context, credential, scope string) (BeaconResolution, error) {
		resolution, err := registry.Authorize(credential, scope)
		if err != nil {
			return BeaconResolution{}, err
		}
		if lookup == nil {
			return BeaconResolution{}, middleware.ErrCellUninitialized
		}
		runtime, initialized := lookup(resolution.CellReference)
		if !initialized || runtime == nil {
			return BeaconResolution{}, middleware.ErrCellUninitialized
		}
		return BeaconResolution{Credential: resolution, Runtime: runtime}, nil
	}
}

// AttributedBeaconConfig enables strict attributed beacon handling without changing legacy defaults.
type AttributedBeaconConfig struct {
	// Limits bounds body decoding and expanded payload ownership.
	Limits BeaconLimits
	// Process owns process-wide decode, staging, and queued-overlap admission.
	Process *tasks.ProcessSubmissionAdmission
	// Queue owns exact-cell attributed batch delivery.
	Queue *tasks.AttributedQueue
	// Resolve authenticates the body credential and binds its exact cell before side effects.
	Resolve BeaconResolverFunc
	// SupportedSDKQueueFullRetry enables retryable queue-full responses only after supported-SDK proof.
	SupportedSDKQueueFullRetry bool
}

func validateAttributedBeaconConfig(config AttributedBeaconConfig) error {
	if config.Limits.MaxBodyBytes <= 0 || config.Limits.MaxItems <= 0 || config.Limits.MaxExpandedBytes <= 0 ||
		config.Process == nil || config.Queue == nil || config.Resolve == nil {
		return ErrInvalidAttributedBeaconConfig
	}
	return nil
}

type beaconReadError struct {
	err error
}

func (e *beaconReadError) Error() string { return e.err.Error() }
func (e *beaconReadError) Unwrap() error { return e.err }

func decodeBeaconMessage(ctx *gin.Context, limits BeaconLimits, strict bool) (beaconMessage, error) {
	rejectDuplicates := strict
	// The token scanner has no nesting limit of its own, so both modes need one to bound recursion.
	maxDepth := maxLegacyBeaconJSONDepth
	if strict {
		maxDepth = maxBeaconJSONDepth
	}
	var message beaconMessage
	var items int
	var expandedBytes int64
	body := ctx.Request.Body
	if limits.MaxBodyBytes > 0 {
		body = http.MaxBytesReader(ctx.Writer, body, limits.MaxBodyBytes)
		ctx.Request.Body = body
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return message, &beaconReadError{err: err}
	}

	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	opening, err := decoder.Token()
	if err != nil {
		return message, err
	}
	if opening == nil && !rejectDuplicates {
		if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
			if err != nil {
				return message, err
			}
			return message, errors.New("beacon body contains a trailing JSON value")
		}
		return message, nil
	}
	if opening != json.Delim('{') {
		return message, errors.New("beacon body must be a JSON object")
	}
	seen := make(map[string]struct{})
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return message, err
		}
		key, ok := keyToken.(string)
		if !ok {
			return message, errors.New("beacon object key is not a string")
		}
		canonical := strings.ToLower(key)
		if _, duplicate := seen[canonical]; duplicate && rejectDuplicates {
			return message, fmt.Errorf("duplicate beacon field %q", canonical)
		}
		seen[canonical] = struct{}{}

		switch canonical {
		case "token":
			if err := decoder.Decode(&message.Token); err != nil {
				return message, err
			}
		case "sdk":
			if err := decoder.Decode(&message.Sdk); err != nil {
				return message, err
			}
		case "entries":
			start, err := beaconValueOffset(data, decoder.InputOffset())
			if err != nil {
				return message, err
			}
			scannedItems, err := scanBeaconValue(decoder, true, rejectDuplicates, 0, limits.MaxItems, maxDepth)
			if err != nil {
				return message, err
			}
			end := int(decoder.InputOffset())
			if end < start || end > len(data) {
				return message, errors.New("invalid beacon entries offsets")
			}
			message.Entries = append(message.Entries[:0], data[start:end]...)
			items = scannedItems
			expandedBytes = int64(len(message.Entries))
		default:
			if _, err := scanBeaconValue(decoder, false, rejectDuplicates, 0, 0, maxDepth); err != nil {
				return message, err
			}
		}
	}
	closing, err := decoder.Token()
	if err != nil {
		return message, err
	}
	if closing != json.Delim('}') {
		return message, errors.New("beacon object is not closed")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		if err != nil {
			return message, err
		}
		return message, errors.New("beacon body contains a trailing JSON value")
	}
	if limits.MaxItems > 0 && items > limits.MaxItems {
		return message, ErrBeaconItemLimit
	}
	if limits.MaxExpandedBytes > 0 && expandedBytes > limits.MaxExpandedBytes {
		return message, ErrBeaconExpandedByteLimit
	}
	return message, nil
}

func beaconValueOffset(data []byte, offset int64) (int, error) {
	index := int(offset)
	if index < 0 || index > len(data) {
		return 0, errors.New("invalid beacon value offset")
	}
	for index < len(data) && isJSONSpace(data[index]) {
		index++
	}
	if index < len(data) && data[index] == ':' {
		index++
	}
	for index < len(data) && isJSONSpace(data[index]) {
		index++
	}
	if index >= len(data) {
		return 0, errors.New("missing beacon value")
	}
	return index, nil
}

func isJSONSpace(value byte) bool {
	return value == ' ' || value == '\n' || value == '\r' || value == '\t'
}

func scanBeaconValue(decoder *json.Decoder, topLevel, rejectDuplicates bool, depth, maxItems, maxDepth int) (int, error) {
	token, err := decoder.Token()
	if err != nil {
		return 0, err
	}
	delimiter, compound := token.(json.Delim)
	if !compound {
		if topLevel && token != nil {
			return 1, nil
		}
		return 0, nil
	}

	if maxDepth > 0 && depth >= maxDepth {
		return 0, errors.New("beacon JSON nesting depth limit exceeded")
	}

	switch delimiter {
	case '{':
		seen := make(map[string]struct{})
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return 0, err
			}
			key, ok := keyToken.(string)
			if !ok {
				return 0, errors.New("JSON object key is not a string")
			}
			canonical := strings.ToLower(key)
			if _, duplicate := seen[canonical]; duplicate && rejectDuplicates {
				return 0, fmt.Errorf("duplicate JSON field %q", canonical)
			}
			seen[canonical] = struct{}{}
			if _, err := scanBeaconValue(decoder, false, rejectDuplicates, depth+1, 0, maxDepth); err != nil {
				return 0, err
			}
		}
		closing, err := decoder.Token()
		if err != nil {
			return 0, err
		}
		if closing != json.Delim('}') {
			return 0, errors.New("JSON object is not closed")
		}
		if topLevel {
			return 1, nil
		}
		return 0, nil
	case '[':
		items := 0
		for decoder.More() {
			if _, err := scanBeaconValue(decoder, false, rejectDuplicates, depth+1, 0, maxDepth); err != nil {
				return 0, err
			}
			items++
			if maxItems > 0 && items > maxItems {
				return 0, ErrBeaconItemLimit
			}
		}
		closing, err := decoder.Token()
		if err != nil {
			return 0, err
		}
		if closing != json.Delim(']') {
			return 0, errors.New("JSON array is not closed")
		}
		if topLevel {
			return items, nil
		}
		return 0, nil
	default:
		return 0, errors.New("unexpected JSON delimiter")
	}
}

func checkBeaconCredentialConflict(request *http.Request, token string) error {
	values := request.Header.Values("Authorization")
	if len(values) == 0 {
		return nil
	}
	if len(values) != 1 {
		return middleware.ErrConflictingCredentialSelector
	}
	parts := strings.Split(values[0], " ")
	if len(parts) != 2 || parts[0] != "Bearer" || parts[1] == "" {
		return middleware.ErrMalformedCredentialSelector
	}
	if subtle.ConstantTimeCompare([]byte(parts[1]), []byte(token)) != 1 {
		return middleware.ErrConflictingCredentialSelector
	}
	return nil
}

type legacyBeaconStage func(dtos.Metadata, json.RawMessage) error

func serveBeacon(
	ctx *gin.Context,
	config *AttributedBeaconConfig,
	validateCredential func(string) bool,
	kind tasks.AttributedKind,
	path string,
	scope string,
	stageLegacy legacyBeaconStage,
	queueFullMessage string,
	unknownStageMessage string,
	logger logging.LoggerInterface,
) {
	if ctx.Request.Body == nil {
		if logger != nil {
			logger.Error("Nil body for beacon request.")
		}
		ctx.JSON(http.StatusBadRequest, nil)
		return
	}
	strict := config != nil
	if strict {
		release, err := config.Process.AcquireDecode(ctx.Request.Context())
		if err != nil {
			abortBeaconOverloaded(ctx)
			return
		}
		defer release()
	}
	limits := BeaconLimits{}
	if strict {
		limits = config.Limits
	}
	body, err := decodeBeaconMessage(ctx, limits, strict)
	if err != nil {
		var readErr *beaconReadError
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) || !errors.As(err, &readErr) {
			if logger != nil {
				// Client errors stay off Error, and the message never carries request data.
				logger.Debug("Invalid beacon request body")
			}
			ctx.JSON(http.StatusBadRequest, nil)
			return
		}
		if logger != nil {
			logger.Error("Error decoding beacon request body: ", err)
		}
		ctx.JSON(http.StatusInternalServerError, nil)
		return
	}
	metadata := dtos.Metadata{SDKVersion: body.Sdk, MachineIP: "NA", MachineName: "NA"}
	if !strict {
		if !validateCredential(body.Token) {
			if logger != nil {
				logger.Debug("Invalid credential on beacon request")
			}
			ctx.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		writeBeaconStageResult(ctx, stageLegacy(metadata, body.Entries), false, queueFullMessage, unknownStageMessage, nil)
		return
	}

	if err := checkBeaconCredentialConflict(ctx.Request, body.Token); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, middleware.ErrConflictingCredentialSelector) {
			status = http.StatusUnauthorized
		}
		ctx.AbortWithStatus(status)
		return
	}
	resolution, err := config.Resolve(ctx.Request.Context(), body.Token, scope)
	if err != nil {
		switch {
		case errors.Is(err, middleware.ErrForbiddenScope):
			ctx.AbortWithStatus(http.StatusForbidden)
		case errors.Is(err, middleware.ErrCellUninitialized):
			abortBeaconOverloaded(ctx)
		default:
			ctx.AbortWithStatus(http.StatusUnauthorized)
		}
		return
	}
	releaseStaging, err := config.Process.AcquireStaging(ctx.Request.Context())
	if err != nil {
		abortBeaconOverloaded(ctx)
		return
	}
	defer releaseStaging()
	source, ok := resolution.Runtime.(GenerationSource)
	if !ok {
		abortBeaconOverloaded(ctx)
		return
	}
	pin, err := source.Pin(ctx.Request.Context())
	if err != nil {
		abortBeaconOverloaded(ctx)
		return
	}
	payload, err := tasks.NewAttributedPayload(resolution.Credential.CellReference, kind, path, metadata, body.Entries, pin)
	if err == nil {
		err = config.Queue.Stage(ctx.Request.Context(), payload)
	}
	writeBeaconStageResult(ctx, err, config.SupportedSDKQueueFullRetry, queueFullMessage, unknownStageMessage, logger)
}

func writeBeaconStageResult(ctx *gin.Context, err error, supportedSDKQueueFullRetry bool, queueFullMessage, unknownStageMessage string, logger logging.LoggerInterface) {
	if err == nil {
		ctx.JSON(http.StatusNoContent, nil)
		return
	}
	if errors.Is(err, tasks.ErrAttributedQueueClosed) {
		abortBeaconOverloaded(ctx)
		return
	}
	if errors.Is(err, tasks.ErrQueueFull) {
		if supportedSDKQueueFullRetry {
			abortBeaconOverloaded(ctx)
		} else {
			ctx.AbortWithStatusJSON(http.StatusInternalServerError, queueFullMessage)
		}
		return
	}
	if logger != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		logger.Error(fmt.Sprintf("Error staging attributed beacon payload: error_type=%T category=%s", err, beaconStageErrorCategory(err)))
	}
	ctx.AbortWithStatusJSON(http.StatusInternalServerError, unknownStageMessage)
}

// beaconStageErrorCategory classifies a staging failure without logging any error text, which
// can carry request or store data.
func beaconStageErrorCategory(err error) string {
	switch {
	case errors.Is(err, tasks.ErrAttributedPinRelease):
		return "pin_release"
	case errors.Is(err, tasks.ErrQueueFull):
		return "queue_full"
	case errors.Is(err, tasks.ErrAttributedQueueClosed):
		return "queue_closed"
	case errors.Is(err, tasks.ErrInvalidAttributedPayload):
		return "invalid_payload"
	case errors.Is(err, tasks.ErrProcessSubmissionOverloaded):
		return "process_overloaded"
	case errors.Is(err, tasks.ErrUnknownAttributedCell):
		return "unknown_cell"
	default:
		return "unclassified"
	}
}

func abortBeaconOverloaded(ctx *gin.Context) {
	ctx.Header("Retry-After", "1")
	ctx.AbortWithStatus(http.StatusServiceUnavailable)
}

func eventsBeaconScope() string    { return proxyconf.ScopeEvents }
func telemetryBeaconScope() string { return proxyconf.ScopeTelemetry }
