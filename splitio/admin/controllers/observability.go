package controllers

import (
	"fmt"
	"strings"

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
	redisState redisstate.SnapshotReporter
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
		snapshot := c.redisState.Snapshot()
		code := snapshot.ErrorCode
		if code == "" && snapshot.Status.LastError != "" {
			code = inferRedisErrorCode(snapshot.Status.LastError)
		}
		status := snapshot.Status
		status.LastError = redisErrorText(code)
		if status.MaxmemoryPolicyState == "" {
			status.MaxmemoryPolicyState = "unknown"
		}
		var errorCode *string
		if code != "" {
			errorCode = &code
		}
		body["redisState"] = redisStateBody{Status: status, Role: snapshot.Role, ErrorCode: errorCode, Lease: snapshot.Lease}
	}
	if c.bootReport != nil {
		body["bootReport"] = c.bootReport.BootReport()
	}
	ctx.JSON(200, body)
}

// redisStateBody is the single safe snapshot served under redisState.
type redisStateBody struct {
	redisstate.Status
	Role      string               `json:"role"`
	ErrorCode *string              `json:"errorCode"`
	Lease     redisstate.LeaseInfo `json:"lease"`
}

var redisErrorTexts = map[string]string{
	"redis_unavailable":    "Redis is unavailable",
	"lease_acquire_failed": "Cannot acquire the Redis writer lease",
	"redis_read_only":      "Redis endpoint is read-only",
	"environment_mismatch": "Redis state belongs to another environment",
	"writer_start_failed":  "Redis writer could not start",
	"writer_unhealthy":     "Redis writes are degraded",
	"lease_self_fenced":    "Redis writer self-fenced",
	"lease_lost":           "Redis writer lease was lost",
	"lease_renew_failed":   "Redis writer lease renewal failed",
	"writer_stopped":       "Redis writer stopped unexpectedly",
	"role_loop_stopped":    "Redis writer role loop stopped unexpectedly",
}

func redisErrorText(code string) string {
	return redisErrorTexts[code]
}

// inferRedisErrorCode is only a compatibility boundary for older reporter implementations. It never exposes raw text.
func inferRedisErrorCode(raw string) string {
	lower := strings.ToLower(raw)
	switch {
	case strings.Contains(lower, "dial "), strings.Contains(lower, "connection refused"), strings.Contains(lower, "timeout"), strings.Contains(lower, "eof"):
		return "redis_unavailable"
	case strings.Contains(lower, "readonly"):
		return "redis_read_only"
	case strings.Contains(lower, "foreign fingerprint"), strings.Contains(lower, "environment"):
		return "environment_mismatch"
	case strings.Contains(lower, "starting the writer"), strings.Contains(lower, "creating the redis state writer"):
		return "writer_start_failed"
	default:
		return "writer_unhealthy"
	}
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
