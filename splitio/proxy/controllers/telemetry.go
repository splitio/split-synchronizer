package controllers

import (
	"encoding/json"
	"io"
	"net/http"
	"sync/atomic"

	"github.com/splitio/split-synchronizer/v5/splitio/proxy/internal"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/tasks"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-toolkit/v5/logging"

	"github.com/gin-gonic/gin"
)

// TelemetryServerController bundles all request handler for sdk-server apis
type TelemetryServerController struct {
	logger             logging.LoggerInterface
	configSink         tasks.DeferredRecordingTask
	usageSink          tasks.DeferredRecordingTask
	keysClientSideSink tasks.DeferredRecordingTask
	keysServerSideSink tasks.DeferredRecordingTask
	apikeyValidator    func(string) bool
	beacon             atomic.Pointer[AttributedBeaconConfig]
}

// NewTelemetryServerController returns a new events server controller
func NewTelemetryServerController(
	logger logging.LoggerInterface,
	configSync tasks.DeferredRecordingTask,
	usageSync tasks.DeferredRecordingTask,
	keysClientSideSink tasks.DeferredRecordingTask,
	keysServerSideSink tasks.DeferredRecordingTask,
	apikeyValidator func(string) bool,
) *TelemetryServerController {
	return &TelemetryServerController{
		logger:             logger,
		configSink:         configSync,
		keysClientSideSink: keysClientSideSink,
		keysServerSideSink: keysServerSideSink,
		usageSink:          usageSync,
		apikeyValidator:    apikeyValidator,
	}
}

// ConfigureAttributedBeacons enables bounded exact-cell beacon submission for this controller.
// It must be called before Register and before the server starts serving.
// Configuration is published atomically to request handlers.
func (c *TelemetryServerController) ConfigureAttributedBeacons(config AttributedBeaconConfig) error {
	if err := validateAttributedBeaconConfig(config); err != nil {
		return err
	}
	c.beacon.Store(&config)
	return nil
}

// Register mounts telemetry-related endpoints onto the supplied router
func (c *TelemetryServerController) Register(router gin.IRouter, beacon gin.IRouter) {
	router.POST("/metrics/config", c.Config)
	router.POST("/v1/metrics/config", c.Config)
	router.POST("/metrics/usage", c.Usage)
	router.POST("/v1/metrics/usage", c.Usage)
	router.POST("/keys/cs", c.keysClientSide)
	router.POST("/v1/keys/cs", c.keysClientSide)
	router.POST("/keys/ss", c.keysServerSide)
	router.POST("/v1/keys/ss", c.keysServerSide)

	// beacon endpoints
	beacon.POST("/metrics/usage/beacon", c.UsageBeacon)
	beacon.POST("/v1/metrics/usage/beacon", c.UsageBeacon)
	beacon.POST("/keys/cs/beacon", c.keysClientSideBeacon)
	beacon.POST("/v1/keys/cs/beacon", c.keysClientSideBeacon)
}

// Config endpoint accepts telemtetry config objects
func (c *TelemetryServerController) Config(ctx *gin.Context) {
	metadata := metadataFromHeaders(ctx)
	data, err := io.ReadAll(ctx.Request.Body)
	if err != nil {
		c.logger.Error(err)
		ctx.JSON(http.StatusInternalServerError, nil)
		return
	}

	err = c.configSink.Stage(internal.NewRawTelemetryConfig(metadata, data))
	if err != nil {
		if err == tasks.ErrQueueFull {
			ctx.AbortWithStatusJSON(500, "Config telemetry queue queue is full, please retry later.")
		} else {
			ctx.AbortWithStatusJSON(500, "Unknown error when trying to push config telemetry into the staging queue")
		}
		return
	}
	ctx.JSON(http.StatusOK, nil)
}

// Usage endpoint accepts telemtetry config objects
func (c *TelemetryServerController) Usage(ctx *gin.Context) {
	metadata := metadataFromHeaders(ctx)
	data, err := io.ReadAll(ctx.Request.Body)
	if err != nil {
		c.logger.Error(err)
		ctx.JSON(http.StatusInternalServerError, nil)
		return
	}

	err = c.usageSink.Stage(internal.NewRawTelemetryUsage(metadata, data))
	if err != nil {
		if err == tasks.ErrQueueFull {
			ctx.AbortWithStatusJSON(500, "Usage telemetry queue is full, please retry later.")
		} else {
			ctx.AbortWithStatusJSON(500, "Unknown error when trying to push usage telemetry into the staging queue")
		}
		return
	}
	ctx.JSON(http.StatusOK, nil)
}

func (c *TelemetryServerController) UsageBeacon(ctx *gin.Context) {
	serveBeacon(
		ctx,
		c.beacon.Load(),
		c.apikeyValidator,
		tasks.AttributedTelemetry,
		"/metrics/usage",
		telemetryBeaconScope(),
		func(metadata dtos.Metadata, entries json.RawMessage) error {
			return c.usageSink.Stage(internal.NewRawTelemetryUsage(metadata, entries))
		},
		"Usage telemetry queue is full, please retry later.",
		"Unknown error when trying to push usage telemetry into the staging queue",
		c.logger,
	)
}

func (c *TelemetryServerController) keysClientSide(ctx *gin.Context) {
	metadata := metadataFromHeaders(ctx)
	data, err := io.ReadAll(ctx.Request.Body)
	if err != nil {
		c.logger.Error("Error reading request body in keys/cs endpoint: ", err)
		ctx.JSON(http.StatusInternalServerError, nil)
		return
	}

	code := http.StatusOK
	err = c.keysClientSideSink.Stage(internal.NewRawTelemetryKeysClientSide(metadata, data))
	if err != nil {
		if err == tasks.ErrQueueFull {
			ctx.AbortWithStatusJSON(500, "Keys Client Side queue is full, please retry later.")
		} else {
			ctx.AbortWithStatusJSON(500, "Unknown error when trying to push keys Client Side into the staging queue")
		}
		return
	}
	ctx.JSON(code, nil)
}

func (c *TelemetryServerController) keysClientSideBeacon(ctx *gin.Context) {
	serveBeacon(
		ctx,
		c.beacon.Load(),
		c.apikeyValidator,
		tasks.AttributedTelemetry,
		"/keys/cs",
		telemetryBeaconScope(),
		func(metadata dtos.Metadata, entries json.RawMessage) error {
			return c.keysClientSideSink.Stage(internal.NewRawTelemetryKeysClientSide(metadata, entries))
		},
		"Keys Client Side queue is full, please retry later.",
		"Unknown error when trying to push keys client side into the staging queue",
		c.logger,
	)
}

func (c *TelemetryServerController) keysServerSide(ctx *gin.Context) {
	metadata := metadataFromHeaders(ctx)
	data, err := io.ReadAll(ctx.Request.Body)
	if err != nil {
		c.logger.Error("Error reading request body in keys/ss endpoint: ", err)
		ctx.JSON(http.StatusInternalServerError, nil)
		return
	}

	code := http.StatusOK
	err = c.keysServerSideSink.Stage(internal.NewRawTelemetryKeysServerSide(metadata, data))
	if err != nil {
		if err == tasks.ErrQueueFull {
			ctx.AbortWithStatusJSON(500, "Keys Server Side queue is full, please retry later.")
		} else {
			ctx.AbortWithStatusJSON(500, "Unknown error when trying to push keys Server Side into the staging queue")
		}
		return
	}
	ctx.JSON(code, nil)
}
