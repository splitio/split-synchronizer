package proxy

import (
	hcServices "github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/services"
	"github.com/splitio/split-synchronizer/v5/splitio/provisional/healthcheck/services/counter"
)

// redisHealthName is the service name of the Redis state mirror in /health/dependencies. The other items carry a URL
// there and the admin dashboard only reads entries that start with https://, so the bare name keeps this item out of
// the dashboard's service tiles.
const redisHealthName = "redis"

// redisHealthSource is what the dependencies item needs from the Redis state supervisor.
type redisHealthSource interface {
	DependencyHealth() (healthy bool, message string)
}

// redisHealthCounter shows the Redis state mirror in /health/dependencies. Its severity is Degraded, so an unhealthy
// mirror moves serviceStatus to degraded and never to down, and it is not part of /health/application. It reads the
// source on every call and has no goroutine, so Start and Stop do nothing. It sets no healthySince: the source has no
// transition time, and a time taken at poll time would be wrong.
type redisHealthCounter struct {
	src redisHealthSource
}

var _ counter.ServicesCounterInterface = (*redisHealthCounter)(nil)

// registerRedisHealth adds the Redis item to the services monitor. Call it only when a Redis state writer exists.
func registerRedisHealth(m *hcServices.MonitorImp, src redisHealthSource) {
	m.Counters = append(m.Counters, &redisHealthCounter{src: src})
}

// registerRedisHealthIfWriter registers the Redis item only when a Redis state supervisor exists.
func registerRedisHealthIfWriter(m *hcServices.MonitorImp, w *redisStateSupervisor) {
	if w == nil {
		return
	}
	registerRedisHealth(m, w)
}

// NotifyHit does nothing: health comes from the source, not from request outcomes.
func (c *redisHealthCounter) NotifyHit(int, string) {}

// Start does nothing.
func (c *redisHealthCounter) Start() {}

// Stop does nothing.
func (c *redisHealthCounter) Stop() {}

// IsHealthy reads the source.
func (c *redisHealthCounter) IsHealthy() counter.HealthyResult {
	healthy, msg := c.src.DependencyHealth()
	return counter.HealthyResult{URL: redisHealthName, Severity: counter.Degraded, Healthy: healthy, LastMessage: msg}
}
