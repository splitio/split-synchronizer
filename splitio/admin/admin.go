package admin

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"time"

	"github.com/splitio/go-toolkit/v5/logging"
	adminCommon "github.com/splitio/split-synchronizer/v5/splitio/admin/common"
	"github.com/splitio/split-synchronizer/v5/splitio/admin/controllers"
	"github.com/splitio/split-synchronizer/v5/splitio/common"
	cstorage "github.com/splitio/split-synchronizer/v5/splitio/common/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/producer/evcalc"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/application"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/services"

	"github.com/gin-gonic/gin"
)

const baseAdminPath = "/admin"
const baseInfoPath = "/info"
const baseShutdownPath = "/shutdown"

// Options encapsulates dependencies & config options for the Admin server
type Options struct {
	Host                string
	Port                int
	Name                string
	Proxy               bool
	Username            string
	Password            string
	Logger              logging.LoggerInterface
	Storages            adminCommon.Storages
	ImpressionsEvCalc   evcalc.Monitor
	EventsEvCalc        evcalc.Monitor
	Runtime             common.Runtime
	HcAppMonitor        application.MonitorIterface
	HcServicesMonitor   services.MonitorIterface
	Snapshotter         cstorage.Snapshotter
	TLS                 *tls.Config
	FullConfig          interface{}
	FlagSpecVersion     string
	LargeSegmentVersion string
	Hash                string
	// SnapshotFlagSpec is written into exported snapshots. When empty, FlagSpecVersion is used.
	SnapshotFlagSpec string
	// FlagSetsFilter is the flag sets filter the proxy runs with, used to compute snapshot content ids.
	FlagSetsFilter []string
	// CellHealthProvider enables cell health on the existing authenticated admin group.
	CellHealthProvider adminCommon.CellHealthProvider
	// CellSnapshotProvider enables selected-cell exports on a separately authenticated group.
	CellSnapshotProvider adminCommon.CellSnapshotProvider
	// CellSnapshotAuth authenticates SDK scope without inheriting admin Basic Auth.
	CellSnapshotAuth gin.HandlerFunc
	// CellSnapshotReference returns the exact cell reference authenticated by CellSnapshotAuth.
	CellSnapshotReference func(*gin.Context) string
}

type AdminServer struct {
	server *http.Server
}

// warnIfAdminUnauthenticated logs a single warning when basic auth for the admin
// endpoints is not fully configured. It never logs the credential values.
func warnIfAdminUnauthenticated(logger logging.LoggerInterface, host string, port int, username, password string) {
	if logger == nil || (username != "" && password != "") {
		return
	}
	logger.Warning(fmt.Sprintf(
		"Admin endpoints %s, %s and %s are exposed without authentication on %s:%d. "+
			"Set both admin-username and admin-password to require HTTP basic auth.",
		baseAdminPath, baseInfoPath, baseShutdownPath, host, port,
	))
}

// NewServer instantiates a new admin server
func NewServer(options *Options) (*AdminServer, error) {
	if options.CellSnapshotProvider != nil && (options.CellSnapshotAuth == nil || options.CellSnapshotReference == nil) {
		return nil, fmt.Errorf("cell snapshot provider requires authentication and authenticated cell reference")
	}
	warnIfAdminUnauthenticated(options.Logger, options.Host, options.Port, options.Username, options.Password)

	router := gin.New()
	admin := router.Group(baseAdminPath)
	info := router.Group(baseInfoPath)
	shutdown := router.Group(baseShutdownPath)
	if options.Username != "" && options.Password != "" {
		admin = router.Group(baseAdminPath, gin.BasicAuth(gin.Accounts{options.Username: options.Password}))
		info = router.Group(baseInfoPath, gin.BasicAuth(gin.Accounts{options.Username: options.Password}))
		shutdown = router.Group(baseShutdownPath, gin.BasicAuth(gin.Accounts{options.Username: options.Password}))
	}

	dashboardController, err := controllers.NewDashboardController(
		options.Name,
		options.Proxy,
		options.Logger,
		options.Storages,
		options.ImpressionsEvCalc,
		options.EventsEvCalc,
		options.Runtime,
		options.HcAppMonitor,
		options.FlagSpecVersion,
		options.LargeSegmentVersion,
	)
	if err != nil {
		return nil, fmt.Errorf("error instantiating dashboard controller: %w", err)
	}
	dashboardController.Register(admin)

	shutdownController := controllers.NewShutdownController(options.Runtime)
	shutdownController.Register(shutdown)

	healthcheckController := controllers.NewHealthCheckController(
		options.Logger,
		options.HcAppMonitor,
		options.HcServicesMonitor,
	)
	// The unauthenticated health routes show the boot report only when Redis state is enabled (the writer exists), so
	// their body is unchanged for every other proxy. Observability always carries the report.
	if options.Storages.RedisState != nil {
		healthcheckController.WithBootReport(options.Storages.BootReport)
	}
	healthcheckController.Register(router)
	if options.CellHealthProvider != nil {
		healthcheckController.WithCellHealthProvider(options.CellHealthProvider).RegisterCellHealth(admin)
	}

	infoController := controllers.NewInfoController(options.Proxy, options.Runtime, options.FullConfig)
	infoController.Register(info)

	observabilityController, err := controllers.NewObservabilityController(options.Proxy, options.Logger, options.Storages)
	if err != nil {
		return nil, fmt.Errorf("error instantiating observability controller: %w", err)
	}
	observabilityController.Register(admin)

	if options.Snapshotter != nil || options.CellSnapshotProvider != nil {
		snapshotFlagSpec := options.SnapshotFlagSpec
		if snapshotFlagSpec == "" {
			snapshotFlagSpec = options.FlagSpecVersion
		}
		snapshotController := controllers.NewSnapshotController(options.Logger, options.Snapshotter, options.Hash, snapshotFlagSpec, options.FlagSetsFilter)
		snapshotController.Register(admin)
		if options.CellSnapshotProvider != nil {
			snapshotController.WithCellSnapshotProvider(options.CellSnapshotProvider, options.CellSnapshotReference)
			snapshotController.RegisterCellSnapshots(router.Group(baseAdminPath+"/cells", options.CellSnapshotAuth))
		}
	}

	return &AdminServer{
		server: &http.Server{
			Addr:              fmt.Sprintf("%s:%d", options.Host, options.Port),
			Handler:           router,
			TLSConfig:         options.TLS,
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       60 * time.Second,
		},
	}, nil
}

// Shutdown closes admin intake and drains active requests within the caller's process deadline.
func (a *AdminServer) Shutdown(ctx context.Context) error {
	if a == nil || a.server == nil {
		return nil
	}
	return a.server.Shutdown(ctx)
}

// Close force-closes any connections remaining after the shutdown deadline.
func (a *AdminServer) Close() error {
	if a == nil || a.server == nil {
		return nil
	}
	return a.server.Close()
}

func (a *AdminServer) Start() error {
	if a.server.TLSConfig != nil {
		return a.server.ListenAndServeTLS("", "") // cert & key set in TLSConfig option
	}
	return a.server.ListenAndServe()
}
