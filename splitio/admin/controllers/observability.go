package controllers

import (
	"fmt"
	"unicode/utf8"

	"github.com/splitio/split-synchronizer/v5/splitio/admin/common"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/observability"
	pstorage "github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"

	"github.com/splitio/go-toolkit/v5/logging"

	"github.com/gin-gonic/gin"
)

type ObservabilityDto struct {
	ActiveSplits   []string       `json:"activeSplits"`
	ActiveSegments map[string]int `json:"activeSegments"`
	ActiveFlagSets []string       `json:"activeFlagSets"`
}

// ObservabilityController interface is used to have a single constructor that returns the apropriate controller
type ObservabilityController interface {
	Register(gin.IRouter)
}

// SyncObservabilityController exposes an observability endpoint exposing cached feature flags & segments information
type SyncObservabilityController struct {
	logger   logging.LoggerInterface
	splits   observability.ObservableSplitStorage
	segments observability.ObservableSegmentStorage
}

// Register mounts the controller endpoints onto the supplied router
func (c *SyncObservabilityController) Register(router gin.IRouter) {
	router.GET("/observability", c.observability)
}

func (c *SyncObservabilityController) observability(ctx *gin.Context) {
	ctx.JSON(200, ObservabilityDto{
		ActiveSplits:   c.splits.SplitNames(),
		ActiveSegments: c.segments.NamesAndCount(),
		ActiveFlagSets: c.splits.GetAllFlagSetNames(),
	})
}

// ProxyObservabilityController exposes an observability endpoint exposing cached feature flags & segments information
type ProxyObservabilityController struct {
	logger     logging.LoggerInterface
	telemetry  pstorage.TimeslicedProxyEndpointTelemetry
	splits     observability.ObservableSplitStorage
	segments   observability.ObservableSegmentStorage
	redisState redisstate.StatusReporter
	bootReport redisstate.BootReporter
}

// Register mounts the controller endpoints onto the supplied router
func (c *ProxyObservabilityController) Register(router gin.IRouter) {
	router.GET("/observability", c.observability)
}

func (c *ProxyObservabilityController) observability(ctx *gin.Context) {
	body := gin.H{
		"activeSplits":            c.splits.SplitNames(),
		"activeSegments":          c.segments.NamesAndCount(),
		"activeFlagSets":          c.splits.GetAllFlagSetNames(),
		"proxyEndpointStats":      c.telemetry.TimeslicedReport(),
		"proxyEndpointStatsTotal": c.telemetry.TotalMetricsReport(),
	}
	if c.redisState != nil {
		status := c.redisState.Status()
		status.LastError = truncateStatusError(status.LastError, maxRedisStateErrorBytes)
		body["redisState"] = redisStateBody{Status: status, Lease: leaseOf(c.redisState)}
	}
	if c.bootReport != nil {
		body["bootReport"] = c.bootReport.BootReport()
	}
	ctx.JSON(200, body)
}

// leaseReporter is implemented by a Redis state reporter that also knows its writer lease.
type leaseReporter interface {
	Lease() redisstate.LeaseInfo
}

// redisStateBody is the redisState section. The embedded Status keeps its own top-level keys; lease sits beside them.
type redisStateBody struct {
	redisstate.Status
	Lease *redisstate.LeaseInfo `json:"lease,omitempty"`
}

// leaseOf returns the lease info of r, or nil when r does not report one.
func leaseOf(r redisstate.StatusReporter) *redisstate.LeaseInfo {
	lr, ok := r.(leaseReporter)
	if !ok {
		return nil
	}
	l := lr.Lease()
	return &l
}

// maxRedisStateErrorBytes bounds the error text exposed on the endpoint, since it can carry raw network error text.
const maxRedisStateErrorBytes = 200

// truncateStatusError cuts s to at most maxBytes without splitting a UTF-8 sequence.
func truncateStatusError(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// NewObservabilityController constructs and returns the appropriate struct dependeing on whether the app is split-proxy or split-sync
func NewObservabilityController(proxy bool, logger logging.LoggerInterface, storagePack common.Storages) (ObservabilityController, error) {

	splitStorage, ok := storagePack.SplitStorage.(observability.ObservableSplitStorage)
	if !ok {
		return nil, fmt.Errorf("invalid feature flag storage supplied: %T", storagePack.SplitStorage)
	}

	segmentStorage, ok := storagePack.SegmentStorage.(observability.ObservableSegmentStorage)
	if !ok {
		return nil, fmt.Errorf("invalid segment storage supplied: %T", storagePack.SegmentStorage)
	}

	if !proxy {
		return &SyncObservabilityController{
			logger:   logger,
			splits:   splitStorage,
			segments: segmentStorage,
		}, nil

	}

	telemetry, ok := storagePack.LocalTelemetryStorage.(pstorage.TimeslicedProxyEndpointTelemetry)
	if !ok {
		return nil, fmt.Errorf("invalid local telemetry storage supplied: %T", storagePack.LocalTelemetryStorage)
	}

	return &ProxyObservabilityController{
		logger:     logger,
		splits:     splitStorage,
		segments:   segmentStorage,
		telemetry:  telemetry,
		redisState: storagePack.RedisState,
		bootReport: storagePack.BootReport,
	}, nil

}
