package controllers

import (
	"net/http"
	"os"
	"testing"

	"github.com/splitio/split-synchronizer/v5/splitio/common/snapshot"
	proxyStorage "github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSnapshotExportNormalContentIdentityUnchanged(t *testing.T) {
	source, err := snapshot.DecodeFromFile("../../../test/snapshot/proxy.snapshot")
	require.NoError(t, err)
	dataPath, err := source.WriteDataToTmpFile()
	require.NoError(t, err)
	snapshotter, err := persistent.NewBoltWrapper(dataPath, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, snapshotter.Discard())
		assert.NoError(t, os.Remove(dataPath))
	})
	splits := &proxyStorage.ProxySplitStorageImpl{}
	rbs := &proxyStorage.ProxyRuleBasedSegmentsStorageImpl{}
	segments := &proxyStorage.ProxySegmentStorageImpl{}
	guard := restoreCapGuard(splits, rbs, segments)

	baseline := serveSnapshot(t, snapshotter, guard)
	require.Equal(t, http.StatusOK, baseline.Code)
	splits.CapServedTill(10)
	rbs.CapServedTill(20)
	segments.CapServedTill("segment", 30)
	refused := serveSnapshot(t, snapshotter, guard)
	require.Equal(t, http.StatusServiceUnavailable, refused.Code)
	splits.LiftServedTillCap()
	rbs.LiftServedTillCap()
	segments.LiftServedTillCaps()
	afterLift := serveSnapshot(t, snapshotter, guard)
	require.Equal(t, http.StatusOK, afterLift.Code)

	assert.Equal(t, baseline.Body.Bytes(), afterLift.Body.Bytes())
	assert.Equal(t, baseline.Header().Get("Content-Type"), afterLift.Header().Get("Content-Type"))
	assert.Equal(t, baseline.Header().Get("Content-Length"), afterLift.Header().Get("Content-Length"))
	assert.Equal(t, "51c31fe0e1bf3378473aaa840cff3b47789e077ecfa2a78f9e3fef12e0cef33c", baseline.Header().Get("X-Snapshot-Content-Id"))
	assert.Equal(t, baseline.Header().Get("X-Snapshot-Content-Id"), afterLift.Header().Get("X-Snapshot-Content-Id"))
	baselineSnapshot, err := snapshot.Decode(baseline.Body.Bytes())
	require.NoError(t, err)
	afterLiftSnapshot, err := snapshot.Decode(afterLift.Body.Bytes())
	require.NoError(t, err)
	assert.Equal(t, baselineSnapshot.Meta(), afterLiftSnapshot.Meta())
	baselineData, err := baselineSnapshot.Data()
	require.NoError(t, err)
	afterLiftData, err := afterLiftSnapshot.Data()
	require.NoError(t, err)
	assert.Equal(t, baselineData, afterLiftData)
}
