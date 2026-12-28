package proxy

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/admin"
	adminCommon "github.com/splitio/split-synchronizer/v5/splitio/admin/common"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type exportGuardSnapshotter struct {
	calls int
}

func (s *exportGuardSnapshotter) GetRawSnapshot() ([]byte, error) {
	s.calls++
	return []byte("payload"), nil
}

func TestOnlineSnapshotExportGuardWiredThroughAdminOptions(t *testing.T) {
	splits := &storage.ProxySplitStorageImpl{}
	rbs := &storage.ProxyRuleBasedSegmentsStorageImpl{}
	segments := &storage.ProxySegmentStorageImpl{}
	snapshotter := &exportGuardSnapshotter{}
	splits.CapServedTill(10)

	server, err := admin.NewServer(&admin.Options{
		Logger:      logging.NewLogger(nil),
		Snapshotter: snapshotter,
		Storages: adminCommon.Storages{
			SplitStorage:   splits,
			SegmentStorage: segments,
		},
		SnapshotExportGuard: onlineSnapshotExportGuard(splits, rbs, segments),
	})
	require.NoError(t, err)

	request := httptest.NewRequest(http.MethodGet, "/admin/snapshot", nil)
	refused := httptest.NewRecorder()
	server.Handler().ServeHTTP(refused, request)
	assert.Equal(t, http.StatusServiceUnavailable, refused.Code)
	assert.JSONEq(t, `{"error":"snapshot export is temporarily unavailable"}`, refused.Body.String())
	assert.Zero(t, snapshotter.calls)

	splits.LiftServedTillCap()
	allowed := httptest.NewRecorder()
	server.Handler().ServeHTTP(allowed, request)
	assert.Equal(t, http.StatusOK, allowed.Code)
	assert.Equal(t, 1, snapshotter.calls)
}
