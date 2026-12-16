package proxy

import (
	"crypto/tls"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/splitio/split-synchronizer/v5/splitio"
	"github.com/splitio/split-synchronizer/v5/splitio/common/impressionlistener"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/caching"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/controllers"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/controllers/middleware"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/flagsets"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/overrides"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/tasks"

	"github.com/splitio/gincache"
	"github.com/splitio/go-split-commons/v10/service"
	cmnStorage "github.com/splitio/go-split-commons/v10/storage"
	"github.com/splitio/go-toolkit/v5/logging"

	"github.com/gin-contrib/cors"
	"github.com/gin-contrib/gzip"
	"github.com/gin-gonic/gin"
)

// Options struct to set options for Proxy mode.
type Options struct {
	// Logger to propagate everywhere
	Logger logging.LoggerInterface

	// Host to where incoming http connections will be listened
	Host string

	// HTTP port to use for the server
	Port int

	// APIKeys used for authenticating proxy requests
	APIKeys []string

	// ImpressionListener to forward incoming impression bulks to
	ImpressionListener impressionlistener.ImpressionBulkListener

	// Whether to do verbose logging in the gin framework
	DebugOn bool

	// used for on-demand feature flag changes fetching when a requested summary is not cached
	SplitFetcher service.SplitFetcher

	// used to resolve splitChanges requests
	ProxySplitStorage storage.ProxySplitStorage

	// used to resolve segmentChanges & mySegments requests
	ProxySegmentStorage storage.ProxySegmentStorage
	// SegmentFetcher is used only for validated online old-since fallback and pending repair.
	SegmentFetcher service.SegmentFetcher

	// used to resolve splitChanges with rule-based segments requests
	ProxyRBSegmentStorage storage.ProxyRuleBasedSegmentsStorage

	// ProxyLargeSegmentStorage
	ProxyLargeSegmentStorage cmnStorage.LargeSegmentsStorage

	// what to do with received impression bulk payloads
	ImpressionsSink tasks.DeferredRecordingTask

	// what to do with received impression count payloads
	ImpressionCountSink tasks.DeferredRecordingTask

	// what to do with received event bulk payloads
	EventsSink tasks.DeferredRecordingTask

	// what to do with incoming telemetry.config payloads
	TelemetryConfigSink tasks.DeferredRecordingTask

	// what to do with incoming telemetry.runtime payloads
	TelemetryUsageSink tasks.DeferredRecordingTask

	// what to do with incoming telemetry.keys/cs payloads
	TelemetryKeysClientSideSink tasks.DeferredRecordingTask

	// what to do with incoming telemetry.keys/ss payloads
	TelemetryKeysServerSideSink tasks.DeferredRecordingTask

	// used to record local metrics
	Telemetry storage.ProxyEndpointTelemetry

	// HTTP cache
	Cache *gincache.Middleware

	// Proxy TLS configuration
	TLSConfig *tls.Config

	FlagSets []string

	FlagSetsStrictMatching bool

	SpecVersion string

	// Offline serves a since outside the cached window from local storage.
	Offline bool

	// Overrides, when set, is applied to every flags response, which then follows OverridesStamp.
	Overrides      *overrides.Overrides
	OverridesStamp int64
}

// API bundles all components required to answer API calls from Split sdks
type API struct {
	server              *http.Server
	sdkConroller        *controllers.SdkServerController
	eventsConroller     *controllers.EventsServerController
	telemetryController *controllers.TelemetryServerController
}

// Start the Proxy service endpoints
func (s *API) Start() error {
	if s.server.TLSConfig != nil {
		return s.server.ListenAndServeTLS("", "") // cert & key set in TLSConfig option
	}
	return s.server.ListenAndServe()
}

var ginRouterModeMutex sync.Mutex

// New instantiates a new Server
func New(options *Options) *API {
	ginRouterModeMutex.Lock()
	defer ginRouterModeMutex.Unlock()
	if !options.DebugOn {
		gin.SetMode(gin.ReleaseMode)
	}

	apikeyValidator := middleware.NewAPIKeyValidator(options.APIKeys)
	authController := controllers.NewAuthServerController()
	sdkController := setupSdkController(options)
	eventsController := setupEventsController(options, apikeyValidator)
	telemetryController := setupTelemetryController(options, apikeyValidator)

	router := gin.New()
	router.Use(gin.Recovery())
	router.Use(setupCorsMiddleware())
	router.Use(middleware.SetEndpoint)
	router.Use(middleware.NewProxyMetricsMiddleware(options.Telemetry).Track)

	// split the main router into regular & beacon endpoints
	regular := router.Group("/api")
	regular.Use(apikeyValidator.AsMiddleware)
	regular.Use(segmentIntegrityGuard(options.ProxySegmentStorage))
	regular.Use(gzip.Gzip(gzip.DefaultCompression))

	// Beacon endpoints group
	beacon := router.Group("/api")

	var cacheableRouter gin.IRouter = regular
	// If we got a cache in the options, fork the router, add the caching middleware,
	// and pass it to Auth & Sdk controllers
	if options.Cache != nil {
		cacheableRouter = router.Group("/api")
		cacheableRouter.Use(apikeyValidator.AsMiddleware)
		cacheableRouter.Use(segmentIntegrityGuard(options.ProxySegmentStorage))
		cacheableRouter.Use(func(ctx *gin.Context) {
			if ctx.GetBool(caching.SegmentHistoryTooOldContextKey) {
				ctx.Next()
				return
			}
			options.Cache.Handle(ctx)
		})
		cacheableRouter.Use(gzip.Gzip(gzip.DefaultCompression))
	}
	cacheableRouter.Use(func(c *gin.Context) {
		c.Header("Harness-FME-Proxy-Version", splitio.Version)
		c.Header("Harness-FME-FlagSpec", options.SpecVersion)
		c.Next()
	})
	authController.Register(cacheableRouter)
	sdkController.Register(cacheableRouter)
	eventsController.Register(regular, beacon)
	telemetryController.Register(regular, beacon)

	return &API{
		server: &http.Server{
			Addr:      fmt.Sprintf("0.0.0.0:%d", options.Port),
			Handler:   router,
			TLSConfig: options.TLSConfig,
		},
		sdkConroller:        sdkController,
		eventsConroller:     eventsController,
		telemetryController: telemetryController,
	}
}

func setupSdkController(options *Options) *controllers.SdkServerController {
	controller := controllers.NewSdkServerController(
		options.Logger,
		options.SplitFetcher,
		options.ProxySplitStorage,
		options.ProxySegmentStorage,
		options.ProxyRBSegmentStorage,
		flagsets.NewMatcher(options.FlagSetsStrictMatching, options.FlagSets),
		options.ProxyLargeSegmentStorage,
		options.SpecVersion,
	)
	if options.SegmentFetcher != nil {
		controller.WithSegmentFetcher(options.SegmentFetcher)
	}
	if options.Offline {
		controller.ServeSnapshotWhenSinceTooOld()
	}
	if options.Overrides != nil {
		controller.SetOverrides(options.Overrides, options.OverridesStamp)
	}
	return controller
}

type checkedSegmentIntegrity interface {
	IntegritySnapshot() (uint64, bool)
	SegmentIntegrity(name string) (uint64, bool, int64, bool)
}

func segmentIntegrityGuard(segmentStorage storage.ProxySegmentStorage) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		checked, ok := segmentStorage.(checkedSegmentIntegrity)
		if !ok {
			ctx.Next()
			return
		}
		path := ctx.Request.URL.Path
		segmentRoute := strings.HasPrefix(path, "/api/segmentChanges/")
		membershipRoute := strings.HasPrefix(path, "/api/mySegments/") || strings.HasPrefix(path, "/api/memberships/")
		if !segmentRoute && !membershipRoute {
			ctx.Next()
			return
		}
		generation, anyPending := checked.IntegritySnapshot()
		pending := anyPending
		if segmentRoute {
			name := strings.TrimPrefix(path, "/api/segmentChanges/")
			var floor int64
			var hasFloor bool
			generation, pending, floor, hasFloor = checked.SegmentIntegrity(name)
			if !pending && hasFloor {
				since, err := strconv.ParseInt(ctx.DefaultQuery("since", "-1"), 10, 64)
				if err == nil && since >= 0 && since < floor {
					ctx.Set(caching.SegmentHistoryTooOldContextKey, true)
				}
			}
		}
		if pending {
			ctx.JSON(http.StatusServiceUnavailable, gin.H{"error": storage.ErrSegmentUnavailable.Error()})
			ctx.Abort()
			return
		}
		ctx.Set(caching.IntegrityGenerationContextKey, generation)
		ctx.Next()
	}
}

func setupEventsController(options *Options, apikeyValidator *middleware.APIKeyValidator) *controllers.EventsServerController {
	return controllers.NewEventsServerController(
		options.Logger,
		options.ImpressionsSink,
		options.ImpressionCountSink,
		options.EventsSink,
		options.ImpressionListener,
		apikeyValidator.IsValid,
	)
}

func setupTelemetryController(options *Options, apikeyValidator *middleware.APIKeyValidator) *controllers.TelemetryServerController {
	return controllers.NewTelemetryServerController(
		options.Logger,
		options.TelemetryConfigSink,
		options.TelemetryUsageSink,
		options.TelemetryKeysClientSideSink,
		options.TelemetryKeysServerSideSink,
		apikeyValidator.IsValid,
	)
}

func setupCorsMiddleware() func(*gin.Context) {
	corsConfig := cors.DefaultConfig()
	corsConfig.AllowAllOrigins = true
	corsConfig.AllowHeaders = []string{
		"Origin",
		"Content-Length",
		"Content-Type",
		"SplitSDKMachineName",
		"SplitSDKMachineIP",
		"SplitSDKVersion",
		"SplitSDKImpressionsMode",
		"Authorization",
	}
	return cors.New(corsConfig)
}
