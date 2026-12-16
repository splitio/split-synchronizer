package proxy

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/service"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type segmentFetchFunc func(string, *service.SegmentRequestParams) (*dtos.SegmentChangesDTO, error)

func (f segmentFetchFunc) Fetch(name string, params *service.SegmentRequestParams) (*dtos.SegmentChangesDTO, error) {
	return f(name, params)
}

func TestValidatedSegmentWireFields(t *testing.T) {
	valid := []byte(`{"name":"s1","since":50,"till":150,"added":[],"removed":["old"]}`)
	changes, err := decodeValidatedSegmentChanges(valid, "s1", 50)
	require.NoError(t, err)
	assert.Equal(t, []string{"old"}, changes.Removed)
	for _, raw := range []string{
		`{"name":"s1","since":50,"added":[],"removed":[]}`,
		`{"name":"s1","since":null,"till":150,"added":[],"removed":[]}`,
		`{"name":"s1","since":50,"till":150,"added":null,"removed":[]}`,
		`{"name":"other","since":50,"till":150,"added":[],"removed":[]}`,
		`{"name":"s1","since":50,"till":49,"added":[],"removed":[]}`,
	} {
		_, err := decodeValidatedSegmentChanges([]byte(raw), "s1", 50)
		assert.Error(t, err, raw)
	}
	empty, err := decodeValidatedSegmentChanges([]byte(`{"name":"s1","since":0,"till":0,"added":[],"removed":[]}`), "s1", 0)
	require.NoError(t, err)
	assert.Empty(t, empty.Added)
}

func TestSegmentRepairCommitsOnlyTerminalValidatedImage(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dbw.Discard() })
	segments := storage.NewProxySegmentStorage(dbw, logging.NewLogger(nil), false)
	require.NoError(t, segments.MarkPending("s1"))

	pages := []dtos.SegmentChangesDTO{
		{Name: "s1", Since: -1, Till: 100, Added: []string{"a", "b"}, Removed: []string{}},
		{Name: "s1", Since: 100, Till: 150, Added: []string{"c"}, Removed: []string{"a"}},
		{Name: "s1", Since: 150, Till: 150, Added: []string{}, Removed: []string{}},
	}
	calls := 0
	fetcher := segmentFetchFunc(func(name string, params *service.SegmentRequestParams) (*dtos.SegmentChangesDTO, error) {
		require.Equal(t, "s1", name)
		if calls >= len(pages) {
			return nil, errors.New("unexpected extra page")
		}
		page := pages[calls]
		calls++
		assert.Equal(t, page.Since, params.ChangeNumber())
		return &page, nil
	})
	recovery := newSegmentRecovery(segments, fetcher, logging.NewLogger(nil), 0)
	require.NoError(t, recovery.Repair(context.Background(), "s1"))
	assert.Equal(t, 3, calls)
	assert.False(t, segments.HasPending())

	full, err := segments.ChangesSince("s1", -1)
	require.NoError(t, err)
	assert.Equal(t, int64(150), full.Till)
	assert.ElementsMatch(t, []string{"b", "c"}, full.Added)
	assert.Empty(t, full.Removed)
	_, err = segments.ChangesSince("s1", 100)
	assert.ErrorIs(t, err, storage.ErrSinceParamTooOld)
	current, err := segments.ChangesSince("s1", 150)
	require.NoError(t, err)
	assert.Equal(t, int64(150), current.Till)
	assert.Empty(t, current.Added)
	memberships, err := segments.SegmentsFor("c")
	require.NoError(t, err)
	assert.Equal(t, []string{"s1"}, memberships)

	reopened := storage.NewProxySegmentStorage(dbw, logging.NewLogger(nil), true)
	_, err = reopened.ChangesSince("s1", 100)
	assert.ErrorIs(t, err, storage.ErrSinceParamTooOld)
	assert.False(t, reopened.HasPending())
}

func TestSegmentRepairFailurePublishesNoStagedPage(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dbw.Discard() })
	segments := storage.NewProxySegmentStorage(dbw, logging.NewLogger(nil), false)
	require.NoError(t, segments.MarkPending("s1"))
	calls := 0
	fetcher := segmentFetchFunc(func(name string, params *service.SegmentRequestParams) (*dtos.SegmentChangesDTO, error) {
		calls++
		if calls == 1 {
			return &dtos.SegmentChangesDTO{Name: name, Since: -1, Till: 10, Added: []string{"partial"}, Removed: []string{}}, nil
		}
		return nil, errors.New("timeout")
	})
	recovery := newSegmentRecovery(segments, fetcher, logging.NewLogger(nil), 0)
	require.Error(t, recovery.Repair(context.Background(), "s1"))
	assert.True(t, segments.HasPending())
	_, err = segments.ChangesSince("s1", -1)
	assert.ErrorIs(t, err, storage.ErrSegmentUnavailable)
	cn, err := segments.ChangeNumber("s1")
	require.NoError(t, err)
	assert.Equal(t, int64(-1), cn)
}

func TestSegmentRepairPageBudgetIsFinite(t *testing.T) {
	calls := 0
	fetcher := segmentFetchFunc(func(name string, params *service.SegmentRequestParams) (*dtos.SegmentChangesDTO, error) {
		calls++
		since := params.ChangeNumber()
		return &dtos.SegmentChangesDTO{Name: name, Since: since, Till: since + 1, Added: []string{fmt.Sprint(calls)}, Removed: []string{}}, nil
	})
	_, _, err := fetchFullSegmentRepair(context.Background(), "s1", fetcher)
	require.Error(t, err)
	assert.Equal(t, maxSegmentRepairPages, calls)
}
