package controllers

import (
	"testing"

	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTelemetryConfigureAttributedBeaconsCoverage(t *testing.T) {
	fixture := newBeaconFixture(t, defaultBeaconTestLimits(), false)
	sink := &beaconDeferredSink{}
	controller := NewTelemetryServerController(logging.NewLogger(nil), sink, sink, sink, sink, func(string) bool { return true })

	require.ErrorIs(t, controller.ConfigureAttributedBeacons(AttributedBeaconConfig{}), ErrInvalidAttributedBeaconConfig)
	assert.Nil(t, controller.beacon)

	config := *fixture.controller.beacon
	require.NoError(t, controller.ConfigureAttributedBeacons(config))
	require.NotNil(t, controller.beacon)
	assert.Equal(t, config.Limits, controller.beacon.Limits)
	assert.Same(t, config.Process, controller.beacon.Process)
	assert.Same(t, config.Queue, controller.beacon.Queue)
	assert.NotNil(t, controller.beacon.Resolve)
}
