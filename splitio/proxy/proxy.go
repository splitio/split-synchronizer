package proxy

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	stdlog "log"
	"maps"
	"net"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/splitio/split-synchronizer/v5/splitio"
	"github.com/splitio/split-synchronizer/v5/splitio/common/impressionlistener"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/caching"
	pconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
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

const (
	outerPreAuthReadHeaderTimeout    = 10 * time.Second
	outerPreAuthReadTimeout          = 30 * time.Second
	outerPreAuthWriteTimeout         = 30 * time.Second
	outerPreAuthIdleTimeout          = 60 * time.Second
	outerPreAuthMaxHeaderBytes       = 1 << 20
	outerPreAuthMaxConnections       = 1024
	outerPreAuthRejectionLogInterval = time.Second
	outerPreAuthLoggerJoinTimeout    = time.Second
)

// Options struct to set options for Proxy mode.
type Options struct {
	// Logger to propagate everywhere
	Logger logging.LoggerInterface

	// Host to where incoming http connections will be listened
	Host string

	// HTTP port to use for the server
	Port int

	// OuterPreAuthMaxConnections overrides the outer connection bound when positive.
	OuterPreAuthMaxConnections int

	// OuterPreAuthWriteTimeout overrides the outer response write timeout when positive.
	OuterPreAuthWriteTimeout time.Duration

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

	// CellResolver authenticates exact cell credentials when multi-environment routing is assembled internally.
	CellResolver *middleware.RequestResolver
	// CellAdmission applies the resolved cell's request and response limits.
	CellAdmission *middleware.CellAdmission
	// CellCoalescer shares only full cell, generation and request identities.
	CellCoalescer *caching.Coalescer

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
	maxConnections      int
	logger              logging.LoggerInterface
	sdkConroller        *controllers.SdkServerController
	eventsConroller     *controllers.EventsServerController
	telemetryController *controllers.TelemetryServerController
}

// Start the Proxy service endpoints
func (s *API) Start() error {
	listener, err := net.Listen("tcp", s.server.Addr)
	if err != nil {
		return err
	}
	defer func() {
		_ = listener.Close() // Serve closes on normal return; this also covers TLS setup errors.
	}()
	return s.serve(listener)
}

func (s *API) serve(listener net.Listener) error {
	bounded := newConnectionBoundListener(listener, s.maxConnections, s.logger)
	defer func() {
		_ = bounded.Close() // Preserve the Serve result; Close also joins the rejection logger.
	}()
	if s.server.TLSConfig != nil {
		return s.server.ServeTLS(bounded, "", "") // cert & key set in TLSConfig option
	}
	return s.server.Serve(bounded)
}

type outerPreAuthAcceptError struct {
	err error
}

func (e *outerPreAuthAcceptError) Error() string {
	return e.err.Error()
}

func (e *outerPreAuthAcceptError) Unwrap() error {
	return e.err
}

func (e *outerPreAuthAcceptError) Timeout() bool {
	return false
}

func (e *outerPreAuthAcceptError) Temporary() bool {
	return true
}

// connectionBoundListener bounds admitted connections and owns one rejection-logging goroutine.
// Close prevents new log records, closes the underlying listener, and joins that goroutine within a bounded wait.
type connectionBoundListener struct {
	net.Listener
	slots  chan struct{}
	logger logging.LoggerInterface

	// rejectionMu guards the monotonic rejection markers and closed together.
	rejectionMu         sync.Mutex
	rejections          uint64
	recoveredRejections uint64
	closed              bool

	rejectionLogWake chan struct{}
	rejectionLogStop chan struct{}
	rejectionLogDone chan struct{}
	closeOnce        sync.Once
	closeErr         error
}

func newConnectionBoundListener(listener net.Listener, maxConnections int, logger logging.LoggerInterface) *connectionBoundListener {
	bounded := &connectionBoundListener{
		Listener: listener,
		slots:    make(chan struct{}, maxConnections),
		logger:   logger,
	}
	if logger != nil {
		bounded.rejectionLogWake = make(chan struct{}, 1)
		bounded.rejectionLogStop = make(chan struct{})
		bounded.rejectionLogDone = make(chan struct{})
		go bounded.logRejections()
	}
	return bounded
}

func (l *connectionBoundListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		select {
		case l.slots <- struct{}{}:
			l.recordRejectionRecovery()
			return &connectionBoundConn{Conn: conn, slots: l.slots}, nil
		default:
			closeErr := conn.Close()
			l.recordRejection()
			if closeErr != nil {
				return nil, &outerPreAuthAcceptError{err: fmt.Errorf("closing excess connection: %w", closeErr)}
			}
		}
	}
}

func (l *connectionBoundListener) Close() error {
	l.closeOnce.Do(func() {
		l.rejectionMu.Lock()
		l.closed = true
		l.rejectionMu.Unlock()
		l.closeErr = l.Listener.Close()
		if l.logger != nil {
			close(l.rejectionLogStop)
			select {
			case <-l.rejectionLogDone:
			case <-time.After(outerPreAuthLoggerJoinTimeout):
				stdlog.Printf("outer pre-auth rejection logger did not stop within %s; pending warnings abandoned", outerPreAuthLoggerJoinTimeout)
			}
		}
	})
	return l.closeErr
}

func (l *connectionBoundListener) recordRejection() {
	if l.logger == nil {
		return
	}
	l.rejectionMu.Lock()
	if !l.closed {
		l.rejections++
	}
	l.rejectionMu.Unlock()
	l.signalRejectionLogger()
}

func (l *connectionBoundListener) recordRejectionRecovery() {
	if l.logger == nil {
		return
	}
	l.rejectionMu.Lock()
	if !l.closed && l.rejections > l.recoveredRejections {
		l.recoveredRejections = l.rejections
	}
	l.rejectionMu.Unlock()
	l.signalRejectionLogger()
}

func (l *connectionBoundListener) signalRejectionLogger() {
	if l.logger == nil {
		return
	}
	select {
	case l.rejectionLogWake <- struct{}{}:
	default:
	}
}

type outerPreAuthRejectionLogState struct {
	burstStart       uint64
	loggedRejections uint64
	lastWarning      time.Time
}

func (l *connectionBoundListener) logRejections() {
	defer close(l.rejectionLogDone)
	defer func() {
		if recovered := recover(); recovered != nil {
			stdlog.Printf("outer pre-auth rejection logger stopped after panic: %v\n%s", recovered, debug.Stack())
		}
	}()
	ticker := time.NewTicker(outerPreAuthRejectionLogInterval)
	defer ticker.Stop()
	state := outerPreAuthRejectionLogState{}
	for {
		select {
		case <-l.rejectionLogWake:
			l.flushRejectionWarnings(&state, false)
		case <-ticker.C:
			l.flushRejectionWarnings(&state, false)
		case <-l.rejectionLogStop:
			l.flushRejectionWarnings(&state, true)
			return
		}
	}
}

func (l *connectionBoundListener) flushRejectionWarnings(state *outerPreAuthRejectionLogState, final bool) {
	for {
		l.rejectionMu.Lock()
		rejections := l.rejections
		recoveredRejections := l.recoveredRejections
		l.rejectionMu.Unlock()

		if recoveredRejections > state.burstStart {
			if recoveredRejections > state.loggedRejections {
				l.logger.Warning(outerPreAuthRejectionWarning(outerPreAuthRejectionTail(state, recoveredRejections)))
				state.loggedRejections = recoveredRejections
			}
			state.burstStart = recoveredRejections
			state.lastWarning = time.Time{}
			continue
		}

		if rejections == state.loggedRejections {
			return
		}
		now := time.Now()
		if !final && state.loggedRejections > state.burstStart && now.Sub(state.lastWarning) < outerPreAuthRejectionLogInterval {
			return
		}
		l.logger.Warning(outerPreAuthRejectionWarning(outerPreAuthRejectionTail(state, rejections)))
		state.loggedRejections = rejections
		state.lastWarning = now
	}
}

func outerPreAuthRejectionTail(state *outerPreAuthRejectionLogState, rejections uint64) uint64 {
	if state.loggedRejections > state.burstStart {
		return rejections - state.loggedRejections
	}
	return rejections - state.burstStart - 1
}

func outerPreAuthRejectionWarning(suppressed uint64) string {
	message := "outer pre-auth connection limit reached; rejecting excess connection"
	if suppressed > 0 {
		message = fmt.Sprintf("%s; suppressed=%d", message, suppressed)
	}
	return message
}

type connectionBoundConn struct {
	net.Conn
	slots chan struct{}
	once  sync.Once
}

func (c *connectionBoundConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() { <-c.slots })
	return err
}

// pinUnlessFenced pins the serving generation unless the owning runtime's shutdown has started.
func pinUnlessFenced(generations *GenerationSet, fenced *atomic.Bool) (*GenerationPin, error) {
	if fenced != nil && fenced.Load() {
		return nil, ErrGenerationClosed
	}
	pinned, err := generations.Pin()
	if err != nil {
		return nil, err
	}
	// Shutdown may have started between the check above and the pin.
	if fenced != nil && fenced.Load() {
		return nil, errors.Join(ErrGenerationClosed, pinned.Release())
	}
	return pinned, nil
}

func (s *cellGenerationSource) Pin(ctx context.Context) (controllers.GenerationPin, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pinned, err := pinUnlessFenced(s.generations, s.fenced)
	if err != nil {
		return nil, err
	}
	snapshot, err := pinned.Snapshot()
	if err != nil {
		return nil, errors.Join(err, pinned.Release())
	}
	if snapshot.Identity.Number < 0 {
		return nil, errors.Join(errors.New("cell generation identity is negative"), pinned.Release())
	}
	dependencies := controllers.SDKDependencies{
		Fetcher:        s.fetcher,
		FlagSetMatcher: flagsets.NewMatcher(s.strict, snapshot.FlagSets),
		SpecVersion:    snapshot.FlagSpecVersion,
	}
	var ok bool
	if dependencies.SplitStorage, ok = snapshot.Stores["flags"].(storage.ProxySplitStorage); !ok {
		return nil, errors.Join(errors.New("cell generation has no split store"), pinned.Release())
	}
	if dependencies.SegmentStorage, ok = snapshot.Stores["segments"].(storage.ProxySegmentStorage); !ok {
		return nil, errors.Join(errors.New("cell generation has no segment store"), pinned.Release())
	}
	if dependencies.RuleBasedSegmentStorage, ok = snapshot.Stores["ruleBasedSegments"].(storage.ProxyRuleBasedSegmentsStorage); !ok {
		return nil, errors.Join(errors.New("cell generation has no rule-based segment store"), pinned.Release())
	}
	if dependencies.LargeSegmentStorage, ok = snapshot.Stores["largeSegments"].(cmnStorage.LargeSegmentsStorage); !ok {
		return nil, errors.Join(errors.New("cell generation has no large-segment store"), pinned.Release())
	}
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(err, pinned.Release())
	}
	return &cellGenerationPin{
		pin:      pinned,
		snapshot: snapshot,
		identity: caching.GenerationIdentity{
			Cell: snapshot.Identity.CellReference, Generation: uint64(snapshot.Identity.Number), Revision: 1, Spec: snapshot.FlagSpecVersion,
		},
		cursors:      caching.CursorBounds(snapshot.Cursors),
		dependencies: dependencies,
	}, nil
}

type cellGenerationPin struct {
	pin          *GenerationPin
	snapshot     GenerationSnapshot
	identity     caching.GenerationIdentity
	cursors      caching.CursorBounds
	dependencies controllers.SDKDependencies
}

func (p *cellGenerationPin) Identity() caching.GenerationIdentity { return p.identity }
func (p *cellGenerationPin) UpperCursors() caching.CursorBounds   { return maps.Clone(p.cursors) }
func (p *cellGenerationPin) Responses() *caching.ResponseMap      { return p.pin.Responses() }
func (p *cellGenerationPin) Release() error                       { return p.pin.Release() }
func (p *cellGenerationPin) SDKDependencies() controllers.SDKDependencies {
	return p.dependencies
}

func resolveCellCredentials(resolver *middleware.RequestResolver) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		path := ctx.FullPath()
		scope := pconf.ScopeSDK
		switch {
		case strings.HasPrefix(path, "/api/metrics/"), strings.HasPrefix(path, "/api/v1/metrics/"),
			strings.HasPrefix(path, "/api/keys/"), strings.HasPrefix(path, "/api/v1/keys/"):
			scope = pconf.ScopeTelemetry
		case strings.HasPrefix(path, "/api/testImpressions"), strings.HasPrefix(path, "/api/events"):
			scope = pconf.ScopeEvents
		}
		resolver.ResolveCredentials(scope)(ctx)
	}
}

// New instantiates a new Server
func New(options *Options) *API {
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

	var cacheableRouter gin.IRouter
	if options.CellResolver != nil {
		regular := router.Group("/api")
		regular.Use(resolveCellCredentials(options.CellResolver))
		regular.Use(options.CellResolver.BindResolvedCell())
		regular.Use(options.CellAdmission.Middleware())
		regular.Use(gzip.Gzip(gzip.DefaultCompression))
		beacon := router.Group("/api")
		beacon.Use(resolveCellCredentials(options.CellResolver))
		beacon.Use(options.CellResolver.BindResolvedCell())
		beacon.Use(options.CellAdmission.Middleware())

		cacheableRouter = router.Group("/api")
		cacheableRouter.Use(options.CellResolver.ResolveCredentials(pconf.ScopeSDK))
		cacheableRouter.Use(options.CellResolver.BindResolvedCell())
		cacheableRouter.Use(options.CellAdmission.Middleware())
		cacheableRouter.Use(controllers.PinResolvedGeneration(options.Logger))
		cacheableRouter.Use(controllers.CacheGenerationResponses(options.CellCoalescer, options.Logger))
		cacheableRouter.Use(func(ctx *gin.Context) {
			ctx.Header("Harness-FME-Proxy-Version", splitio.Version)
			if pin, ok := controllers.GenerationPinFromContext(ctx); ok {
				ctx.Header("Harness-FME-FlagSpec", pin.Identity().Spec)
			}
			ctx.Next()
		})
		authController.Register(cacheableRouter)
		sdkController.Register(cacheableRouter)
		eventsController.Register(regular, beacon)
		telemetryController.Register(regular, beacon)
		router.NoRoute(options.CellResolver.ResolveCredentials(""), func(ctx *gin.Context) {
			ctx.Status(http.StatusNotFound)
		})
	} else {
		// split the main router into regular & beacon endpoints
		regular := router.Group("/api")
		regular.Use(apikeyValidator.AsMiddleware)
		regular.Use(gzip.Gzip(gzip.DefaultCompression))

		// Beacon endpoints group
		beacon := router.Group("/api")

		cacheableRouter = regular
		// If we got a cache in the options, fork the router, add the caching middleware,
		// and pass it to Auth & Sdk controllers
		if options.Cache != nil {
			cacheableRouter = router.Group("/api")
			cacheableRouter.Use(apikeyValidator.AsMiddleware)
			cacheableRouter.Use(options.Cache.Handle)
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
	}

	maxConnections := options.OuterPreAuthMaxConnections
	if maxConnections <= 0 {
		maxConnections = outerPreAuthMaxConnections
	}
	writeTimeout := options.OuterPreAuthWriteTimeout
	if writeTimeout <= 0 {
		writeTimeout = outerPreAuthWriteTimeout
	}

	return &API{
		server: &http.Server{
			Addr:              fmt.Sprintf("0.0.0.0:%d", options.Port),
			Handler:           router,
			TLSConfig:         options.TLSConfig,
			ReadHeaderTimeout: outerPreAuthReadHeaderTimeout,
			ReadTimeout:       outerPreAuthReadTimeout,
			WriteTimeout:      writeTimeout,
			IdleTimeout:       outerPreAuthIdleTimeout,
			MaxHeaderBytes:    outerPreAuthMaxHeaderBytes,
		},
		maxConnections:      maxConnections,
		logger:              options.Logger,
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
	if options.Offline {
		controller.ServeSnapshotWhenSinceTooOld()
	}
	if options.Overrides != nil {
		controller.SetOverrides(options.Overrides, options.OverridesStamp)
	}
	return controller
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
