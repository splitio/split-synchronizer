package controllers

import (
	"errors"
	"net/http"
	"testing"

	"github.com/splitio/split-synchronizer/v5/splitio/common/snapshot"
	proxyStorage "github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSnapshotExportNormalContentIdentityUnchanged(t *testing.T) {
	source, err := snapshot.DecodeFromFile("../../../test/snapshot/proxy.snapshot")
	require.NoError(t, err)
	data, err := source.Data()
	require.NoError(t, err)
	snapshotter := &fakeContentSnapshotter{data: data, id: "stable-content-id"}
	splits := &proxyStorage.ProxySplitStorageImpl{}
	rbs := &proxyStorage.ProxyRuleBasedSegmentsStorageImpl{}
	segments := &proxyStorage.ProxySegmentStorageImpl{}
	pending := false
	guard := restoreCapGuard(splits, rbs, segments, &pending)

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
	assert.Equal(t, "stable-content-id", baseline.Header().Get("X-Snapshot-Content-Id"))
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

	t.Run("storage errors stay sanitized with a clear guard", func(t *testing.T) {
		resp := serveSnapshot(t, &fakeContentSnapshotter{
			idErr: errors.New("private content error"), rawErr: errors.New("private storage error"),
		}, func() bool { return false })
		assert.Equal(t, http.StatusInternalServerError, resp.Code)
		assert.JSONEq(t, `{"error":"error reading data"}`, resp.Body.String())
		assert.NotContains(t, resp.Body.String(), "private")
	})
}
