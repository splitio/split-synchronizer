package controllers

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/application"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/services"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"
)

// HealthCheckController description
type HealthCheckController struct {
	logger              logging.LoggerInterface
	appMonitor          application.MonitorIterface
	dependenciesMonitor services.MonitorIterface
	bootReport          redisstate.BootReporter
	proxyProbes         bool
	readiness           ProbeReadiness
}

// ProbeReadiness is the proxy SDK serving state, independent of application and dependency monitors.
type ProbeReadiness interface {
	Ready() bool
}

// WithProxyProbes enables the proxy-only unauthenticated liveness and readiness routes.
func (c *HealthCheckController) WithProxyProbes(readiness ProbeReadiness) *HealthCheckController {
	c.proxyProbes = true
	c.readiness = readiness
	return c
}

// WithBootReport makes both health bodies carry a "redis" object with the boot report. A nil reporter keeps the bodies
// as they were. It returns the receiver and must be called before Register.
func (c *HealthCheckController) WithBootReport(r redisstate.BootReporter) *HealthCheckController {
	c.bootReport = r
	return c
}

// appHealthBody is the application status plus the optional boot report. The embedded dto keeps its own keys.
type appHealthBody struct {
	application.HealthDto
	Redis *redisstate.BootReport `json:"redis,omitempty"`
}

// dependenciesHealthBody is the dependencies status plus the optional boot report.
type dependenciesHealthBody struct {
	services.HealthDto
	Redis *redisstate.BootReport `json:"redis,omitempty"`
}

// bootReportOrNil returns a copy of the current boot report, or nil when none is configured.
func (c *HealthCheckController) bootReportOrNil() *redisstate.BootReport {
	if c.bootReport == nil {
		return nil
	}
	r := c.bootReport.BootReport()
	return &r
}

func (c *HealthCheckController) appHealth(ctx *gin.Context) {
	status := c.appMonitor.GetHealthStatus()
	body := appHealthBody{HealthDto: status, Redis: c.bootReportOrNil()}
	if status.Healthy {
		ctx.JSON(http.StatusOK, body)
		return
	}
	ctx.JSON(http.StatusInternalServerError, body)
}

func (c *HealthCheckController) dependenciesHealth(ctx *gin.Context) {
	ctx.JSON(http.StatusOK, dependenciesHealthBody{HealthDto: c.dependenciesMonitor.GetHealthStatus(), Redis: c.bootReportOrNil()})
}

// Register the dashboard endpoints
func (c *HealthCheckController) Register(router gin.IRouter) {
	router.GET("/health/application", c.appHealth)
	router.GET("/health/dependencies", c.dependenciesHealth)
	if c.proxyProbes {
		router.GET("/health/liveness", func(ctx *gin.Context) { ctx.JSON(http.StatusOK, gin.H{"live": true}) })
		router.GET("/health/readiness", func(ctx *gin.Context) {
			ready := c.readiness != nil && c.readiness.Ready()
			status := http.StatusServiceUnavailable
			if ready {
				status = http.StatusOK
			}
			ctx.JSON(status, gin.H{"ready": ready})
		})
	}
}

// NewHealthCheckController instantiates a new HealthCheck controller
func NewHealthCheckController(
	logger logging.LoggerInterface,
	appMonitor application.MonitorIterface,
	dependenciesMonitor services.MonitorIterface,
) *HealthCheckController {
	return &HealthCheckController{
		logger:              logger,
		appMonitor:          appMonitor,
		dependenciesMonitor: dependenciesMonitor,
	}
}
