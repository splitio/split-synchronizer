package controllers

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/splitio/go-toolkit/v5/logging"
	adminCommon "github.com/splitio/split-synchronizer/v5/splitio/admin/common"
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
	cellHealthProvider  adminCommon.CellHealthProvider
}

// WithBootReport makes both health bodies carry a "redis" object with the boot report. A nil reporter keeps the bodies
// as they were. It returns the receiver and must be called before Register.
func (c *HealthCheckController) WithBootReport(r redisstate.BootReporter) *HealthCheckController {
	c.bootReport = r
	return c
}

// WithCellHealthProvider adds cell health without changing the existing root health routes.
func (c *HealthCheckController) WithCellHealthProvider(provider adminCommon.CellHealthProvider) *HealthCheckController {
	c.cellHealthProvider = provider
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
}

// RegisterCellHealth mounts cell health on the authenticated admin route group.
func (c *HealthCheckController) RegisterCellHealth(router gin.IRouter) {
	if c.cellHealthProvider != nil {
		router.GET("/health/cells", c.cellHealth)
	}
}

func (c *HealthCheckController) cellHealth(ctx *gin.Context) {
	ctx.JSON(http.StatusOK, c.cellHealthProvider.CellHealth())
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
