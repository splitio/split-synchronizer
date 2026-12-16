package caching

import (
	"errors"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/splitio/go-split-commons/v10/dtos"
	healthmocks "github.com/splitio/go-split-commons/v10/healthcheck/mocks"
	"github.com/splitio/go-split-commons/v10/service"
	fetchermocks "github.com/splitio/go-split-commons/v10/service/mocks"
	commonsmocks "github.com/splitio/go-split-commons/v10/storage/mocks"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/caching/mocks"
	proxystorage "github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestSegmentCacheKeysUseCheckedGeneration(t *testing.T) {
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest("GET", "/api/mySegments/key", nil)
	ctx.Set(IntegrityGenerationContextKey, uint64(7))
	assert.Equal(t, "/api/mySegments/key::integrity::7", keyFactoryFN(ctx))
	assert.Equal(t, []string{"/api/mySegments/key::integrity::7", "gzip::/api/mySegments/key::integrity::7"}, MakeMySegmentsEntries("key", 7))
}

func TestSegmentSyncPersistsIncrementalEmptyPages(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dbw.Discard() })
	segments := proxystorage.NewProxySegmentStorage(dbw, logging.NewLogger(nil), false)
	require.NoError(t, segments.Update("segment-1", set.NewSet("key-1"), set.NewSet(), 10))

	var requested []int64
	fetcher := fetchermocks.MockSegmentFetcher{FetchCall: func(name string, options *service.SegmentRequestParams) (*dtos.SegmentChangesDTO, error) {
		require.Equal(t, "segment-1", name)
		since := options.ChangeNumber()
		requested = append(requested, since)
		switch since {
		case 10:
			if len(requested) == 1 {
				return &dtos.SegmentChangesDTO{Name: name, Since: 10, Till: 11}, nil
			}
			// Let the unpatched updater terminate so the test reports the repeated page instead of hanging.
			return &dtos.SegmentChangesDTO{Name: name, Since: 10, Till: 10}, nil
		case 11:
			return &dtos.SegmentChangesDTO{Name: name, Since: 11, Till: 11}, nil
		default:
			return nil, fmt.Errorf("unexpected segment cursor %d", since)
		}
	}}
	telemetry := commonsmocks.MockTelemetryStorage{
		RecordSyncLatencyCall:    func(int, time.Duration) {},
		RecordSuccessfulSyncCall: func(int, time.Time) {},
	}
	monitor := healthmocks.MockApplicationMonitor{NotifyEventCall: func(int) {}}
	var cacheFlusher mocks.CacheFlusherMock
	cacheFlusher.On("EvictBySurrogate", MakeSurrogateForSegmentChanges("segment-1")).Once()
	cacheFlusher.On("EvictBySurrogate", MembershipsSurrogate).Once()

	synchronizer := NewCacheAwareSegmentSync(
		commonsmocks.MockSplitStorage{},
		segments,
		&commonsmocks.MockRuleBasedSegmentStorage{},
		fetcher,
		logging.NewLogger(nil),
		telemetry,
		&cacheFlusher,
		monitor,
	)
	result, err := synchronizer.SynchronizeSegment("segment-1", nil)
	require.NoError(t, err)
	assert.Equal(t, int64(11), result.NewChangeNumber)
	assert.Equal(t, []int64{10, 11}, requested, "the next request must use the empty page's committed cursor")
	cn, err := segments.ChangeNumber("segment-1")
	require.NoError(t, err)
	assert.Equal(t, int64(11), cn)
	response, err := segments.ChangesSince("segment-1", 10)
	require.NoError(t, err)
	assert.Equal(t, int64(11), response.Till)
	assert.Empty(t, response.Added)
	assert.Empty(t, response.Removed)
	cacheFlusher.AssertExpectations(t)
}

func TestCursorAdvancingSegmentFetcherOnlyPersistsIncrementalEmptyPages(t *testing.T) {
	var segmentStorage mocks.SegmentStorageMock
	segmentStorage.On("Update", "segment-1", mock.MatchedBy(func(keys *set.ThreadUnsafeSet) bool { return keys.IsEmpty() }), mock.MatchedBy(func(keys *set.ThreadUnsafeSet) bool { return keys.IsEmpty() }), int64(11)).Return(nil).Once()
	fetcher := cursorAdvancingSegmentFetcher{
		storage: &segmentStorage,
		wrapped: fetchermocks.MockSegmentFetcher{FetchCall: func(name string, options *service.SegmentRequestParams) (*dtos.SegmentChangesDTO, error) {
			switch options.ChangeNumber() {
			case -1:
				return &dtos.SegmentChangesDTO{Name: name, Since: -1, Till: 10}, nil
			case 10:
				return &dtos.SegmentChangesDTO{Name: name, Since: 10, Till: 11}, nil
			case 11:
				return &dtos.SegmentChangesDTO{Name: name, Since: 11, Till: 11}, nil
			case 12:
				return &dtos.SegmentChangesDTO{Name: name, Since: 12, Till: 13, Added: []string{"key-1"}}, nil
			default:
				return nil, errors.New("unexpected cursor")
			}
		}},
	}

	for _, since := range []int64{-1, 10, 11, 12} {
		changes, err := fetcher.Fetch("segment-1", service.MakeSegmentRequestParams().WithChangeNumber(since))
		require.NoError(t, err)
		require.NotNil(t, changes)
	}
	segmentStorage.AssertExpectations(t)
}

func TestCacheAwareSegmentSyncCursorFailureLoggingOwnership(t *testing.T) {
	tests := []struct {
		name              string
		forPolling        bool
		synchronize       func(*CacheAwareSegmentSynchronizer) error
		wantStorageErrors int
	}{
		{
			name: "startup sync all",
			synchronize: func(synchronizer *CacheAwareSegmentSynchronizer) error {
				_, err := synchronizer.SynchronizeSegments()
				return err
			},
			wantStorageErrors: 0,
		},
		{
			name:       "periodic polling",
			forPolling: true,
			synchronize: func(synchronizer *CacheAwareSegmentSynchronizer) error {
				_, err := synchronizer.SynchronizeSegment("segment-1", nil)
				return err
			},
			wantStorageErrors: 0,
		},
		{
			name: "streaming segment update",
			synchronize: func(synchronizer *CacheAwareSegmentSynchronizer) error {
				till := int64(11)
				_, err := synchronizer.SynchronizeSegment("segment-1", &till)
				return err
			},
			wantStorageErrors: 0,
		},
		{
			name: "fire and forget segment update",
			synchronize: func(synchronizer *CacheAwareSegmentSynchronizer) error {
				_, err := synchronizer.SynchronizeSegment("segment-1", nil)
				return err
			},
			wantStorageErrors: 1,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Discard() })
			wrapper := &cursorFailingBoltWrapper{BoltDBWrapper: db}
			logger := &cursorReviewLogger{}
			segments := proxystorage.NewProxySegmentStorage(wrapper, logger, false)
			require.NoError(t, segments.Update("segment-1", set.NewSet("key-1"), set.NewSet(), 10))
			wrapper.down = true

			fetcher := fetchermocks.MockSegmentFetcher{FetchCall: func(name string, options *service.SegmentRequestParams) (*dtos.SegmentChangesDTO, error) {
				return &dtos.SegmentChangesDTO{Name: name, Since: 10, Till: 11}, nil
			}}
			telemetry := commonsmocks.MockTelemetryStorage{
				RecordSyncLatencyCall:    func(int, time.Duration) {},
				RecordSuccessfulSyncCall: func(int, time.Time) {},
			}
			monitor := healthmocks.MockApplicationMonitor{NotifyEventCall: func(int) {}}
			splitStorage := commonsmocks.MockSplitStorage{SegmentNamesCall: func() *set.ThreadUnsafeSet {
				return set.NewSet("segment-1")
			}}
			ruleBasedStorage := &commonsmocks.MockRuleBasedSegmentStorage{}
			ruleBasedStorage.On("Segments").Return(set.NewSet()).Maybe()
			var cacheFlusher mocks.CacheFlusherMock
			constructor := NewCacheAwareSegmentSync
			if test.forPolling {
				constructor = NewCacheAwareSegmentSyncForPolling
			}
			synchronizer := constructor(
				splitStorage,
				segments,
				ruleBasedStorage,
				fetcher,
				logging.NewLogger(nil),
				telemetry,
				&cacheFlusher,
				monitor,
			)

			require.Error(t, test.synchronize(synchronizer))
			assert.Equal(t, test.wantStorageErrors, logger.errors)
		})
	}
}

func TestCursorAdvancingSegmentFetcherLeavesFailureLoggingToItsCaller(t *testing.T) {
	db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	wrapper := &cursorFailingBoltWrapper{BoltDBWrapper: db}
	logger := &cursorReviewLogger{}
	segments := proxystorage.NewProxySegmentStorage(wrapper, logger, false)
	require.NoError(t, segments.Update("segment-1", set.NewSet("key-1"), set.NewSet(), 10))

	wrapper.down = true
	require.Error(t, segments.Update("segment-1", set.NewSet(), set.NewSet(), 11))
	assert.Equal(t, 1, logger.errors, "the existing commons path discards errors and keeps storage-level logging")

	logger.errors = 0
	fetcher := cursorAdvancingSegmentFetcher{
		storage:          segments,
		suppressErrorLog: true,
		wrapped: fetchermocks.MockSegmentFetcher{FetchCall: func(name string, options *service.SegmentRequestParams) (*dtos.SegmentChangesDTO, error) {
			return &dtos.SegmentChangesDTO{Name: name, Since: 10, Till: 11}, nil
		}},
	}
	changes, err := fetcher.Fetch("segment-1", service.MakeSegmentRequestParams().WithChangeNumber(10))
	assert.Nil(t, changes)
	assert.Error(t, err, "the polling worker receives and logs the propagated failure")
	assert.Zero(t, logger.errors, "the propagated path must not also log inside storage")
}

func TestCursorAdvancingSegmentFetcherLogsWhenCallerDiscardsError(t *testing.T) {
	db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	wrapper := &cursorFailingBoltWrapper{BoltDBWrapper: db}
	logger := &cursorReviewLogger{}
	segments := proxystorage.NewProxySegmentStorage(wrapper, logger, false)
	require.NoError(t, segments.Update("segment-1", set.NewSet("key-1"), set.NewSet(), 10))
	wrapper.down = true

	fetcher := cursorAdvancingSegmentFetcher{
		storage: segments,
		wrapped: fetchermocks.MockSegmentFetcher{FetchCall: func(name string, options *service.SegmentRequestParams) (*dtos.SegmentChangesDTO, error) {
			return &dtos.SegmentChangesDTO{Name: name, Since: 10, Till: 11}, nil
		}},
	}
	changes, err := fetcher.Fetch("segment-1", service.MakeSegmentRequestParams().WithChangeNumber(10))
	assert.Nil(t, changes)
	assert.Error(t, err)
	assert.Equal(t, 1, logger.errors, "fire-and-forget callers discard the error, so storage must log it")
}

type cursorFailingBoltWrapper struct {
	*persistent.BoltDBWrapper
	down bool
}

func (w *cursorFailingBoltWrapper) Update(f func(tx *bolt.Tx) error) error {
	if w.down {
		return errors.New("injected local store failure")
	}
	return w.BoltDBWrapper.Update(f)
}

type cursorReviewLogger struct {
	errors int
}

func (l *cursorReviewLogger) Error(...interface{}) { l.errors++ }
func (*cursorReviewLogger) Warning(...interface{}) {}
func (*cursorReviewLogger) Info(...interface{})    {}
func (*cursorReviewLogger) Debug(...interface{})   {}
func (*cursorReviewLogger) Verbose(...interface{}) {}

func TestCursorAdvancingSegmentFetcherReturnsPersistenceFailure(t *testing.T) {
	var segmentStorage mocks.SegmentStorageMock
	segmentStorage.On("Update", "segment-1", mock.Anything, mock.Anything, int64(11)).Return(assert.AnError).Once()
	fetcher := cursorAdvancingSegmentFetcher{
		storage: &segmentStorage,
		wrapped: fetchermocks.MockSegmentFetcher{FetchCall: func(name string, options *service.SegmentRequestParams) (*dtos.SegmentChangesDTO, error) {
			return &dtos.SegmentChangesDTO{Name: name, Since: 10, Till: 11}, nil
		}},
	}

	changes, err := fetcher.Fetch("segment-1", service.MakeSegmentRequestParams().WithChangeNumber(10))
	assert.Nil(t, changes)
	assert.ErrorIs(t, err, assert.AnError)
	segmentStorage.AssertExpectations(t)
}
