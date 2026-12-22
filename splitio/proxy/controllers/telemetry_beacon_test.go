package controllers

import (
	"testing"

	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTelemetryAttributedBeaconConcurrentConfiguration(t *testing.T) {
	fixture := newBeaconFixture(t, defaultBeaconTestLimits(), false)
	sink := &beaconDeferredSink{}
	controller := NewTelemetryServerController(logging.NewLogger(nil), sink, sink, sink, sink, func(string) bool { return true })
	config := concurrentBeaconTestConfig(fixture)
	require.NoError(t, controller.ConfigureAttributedBeacons(config))
	runAttributedBeaconConfigurationRace(t, config, controller.ConfigureAttributedBeacons, controller.UsageBeacon)
}

func TestTelemetryConfigureAttributedBeaconsCoverage(t *testing.T) {
	fixture := newBeaconFixture(t, defaultBeaconTestLimits(), false)
	sink := &beaconDeferredSink{}
	controller := NewTelemetryServerController(logging.NewLogger(nil), sink, sink, sink, sink, func(string) bool { return true })

	require.ErrorIs(t, controller.ConfigureAttributedBeacons(AttributedBeaconConfig{}), ErrInvalidAttributedBeaconConfig)
	assert.Nil(t, controller.beacon.Load())

	config := *fixture.controller.beacon.Load()
	require.NoError(t, controller.ConfigureAttributedBeacons(config))
	beacon := controller.beacon.Load()
	require.NotNil(t, beacon)
	assert.Equal(t, config.Limits, beacon.Limits)
	assert.Same(t, config.Process, beacon.Process)
	assert.Same(t, config.Queue, beacon.Queue)
	assert.NotNil(t, beacon.Resolve)
}
