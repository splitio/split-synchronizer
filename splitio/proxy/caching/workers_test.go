package caching

import (
	"errors"
	"testing"
	"time"

	"github.com/splitio/split-synchronizer/v5/splitio/proxy/caching/mocks"
	proxystorage "github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"

	"github.com/splitio/go-split-commons/v10/conf"
	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/engine/grammar"
	"github.com/splitio/go-split-commons/v10/flagsets"
	"github.com/splitio/go-split-commons/v10/healthcheck/application"
	"github.com/splitio/go-split-commons/v10/service"
	"github.com/splitio/go-split-commons/v10/service/api/specs"
	commons "github.com/splitio/go-split-commons/v10/storage/mocks"
	commonsync "github.com/splitio/go-split-commons/v10/synchronizer"
	"github.com/splitio/go-split-commons/v10/synchronizer/worker/segment"
	"github.com/splitio/go-split-commons/v10/synchronizer/worker/split"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestCacheAwareSplitSyncNoChanges(t *testing.T) {
	var splitSyncMock mocks.SplitUpdaterMock
	splitSyncMock.On("SynchronizeSplits", (*int64)(nil)).Return((*split.UpdateResult)(nil), error(nil))
	var cacheFlusherMock mocks.CacheFlusherMock
	var storageMock mocks.SplitStorageMock
	storageMock.On("ChangeNumber").Return(int64(-1), error(nil))
	var rbsStorage commons.MockRuleBasedSegmentStorage
	rbsStorage.On("ChangeNumber").Return(int64(-1), error(nil))

	css := CacheAwareSplitSynchronizer{
		splitStorage: &storageMock,
		rbStorage:    &rbsStorage,
		wrapped:      &splitSyncMock,
		cacheFlusher: &cacheFlusherMock,
	}

	res, err := css.SynchronizeSplits(nil)
	assert.Nil(t, err)
	assert.Nil(t, res)

	splitSyncMock.AssertExpectations(t)
	cacheFlusherMock.AssertExpectations(t)
	storageMock.AssertExpectations(t)
}

func TestCacheAwareSplitSyncChanges(t *testing.T) {
	var splitSyncMock mocks.SplitUpdaterMock
	splitSyncMock.On("SynchronizeSplits", (*int64)(nil)).Return((*split.UpdateResult)(nil), error(nil)).Times(2)

	var rbsStorage commons.MockRuleBasedSegmentStorage
	rbsStorage.On("ChangeNumber").Return(int64(-1), error(nil))

	var cacheFlusherMock mocks.CacheFlusherMock
	cacheFlusherMock.On("EvictBySurrogate", SplitSurrogate).Times(3)

	var storageMock mocks.SplitStorageMock
	storageMock.On("ChangeNumber").Return(int64(-1), error(nil)).Once()
	storageMock.On("ChangeNumber").Return(int64(1), error(nil)).Once()

	css := CacheAwareSplitSynchronizer{
		splitStorage: &storageMock,
		wrapped:      &splitSyncMock,
		rbStorage:    &rbsStorage,
		cacheFlusher: &cacheFlusherMock,
	}

	res, err := css.SynchronizeSplits(nil)
	assert.Nil(t, err)
	assert.Nil(t, res)

	splitSyncMock.On("LocalKill", "someSplit", "off", int64(123)).Return(nil).Once()
	css.LocalKill("someSplit", "off", 123)

	// Test that going from cn > -1 to cn == -1 purges (can happen if the environment if wiped of splits)
	storageMock.On("ChangeNumber").Return(int64(123), error(nil)).Once()
	storageMock.On("ChangeNumber").Return(int64(-1), error(nil)).Once()
	res, err = css.SynchronizeSplits(nil)
	assert.Nil(t, err)
	assert.Nil(t, res)

	splitSyncMock.AssertExpectations(t)
	cacheFlusherMock.AssertExpectations(t)
	storageMock.AssertExpectations(t)
}

func TestCacheAwareSplitSyncError(t *testing.T) {
	var splitSyncMock mocks.SplitUpdaterMock
	expectedErr := assert.AnError
	splitSyncMock.On("SynchronizeSplits", (*int64)(nil)).Return((*split.UpdateResult)(nil), expectedErr).Once()

	var rbsStorage commons.MockRuleBasedSegmentStorage
	rbsStorage.On("ChangeNumber").Return(int64(-1), error(nil))

	var cacheFlusherMock mocks.CacheFlusherMock

	var storageMock mocks.SplitStorageMock
	storageMock.On("ChangeNumber").Return(int64(-1), error(nil)).Once()

	css := CacheAwareSplitSynchronizer{
		splitStorage: &storageMock,
		wrapped:      &splitSyncMock,
		rbStorage:    &rbsStorage,
		cacheFlusher: &cacheFlusherMock,
	}

	res, err := css.SynchronizeSplits(nil)
	assert.Equal(t, expectedErr, err)
	assert.Nil(t, res)

	splitSyncMock.AssertExpectations(t)
	cacheFlusherMock.AssertExpectations(t)
	storageMock.AssertExpectations(t)
}

func TestCacheAwareSplitSyncChangesNewMethod(t *testing.T) {

	// This test is used to test the new method. Eventually commons should be cleaned in order to have a single method for split-synchronization.
	// when that happens, either this or the previous test shold be removed
	var splitSyncMock mocks.SplitUpdaterMock
	splitSyncMock.On("SynchronizeFeatureFlags", (*dtos.SplitChangeUpdate)(nil)).Return((*split.UpdateResult)(nil), error(nil)).Times(2)

	var rbsStorage commons.MockRuleBasedSegmentStorage
	rbsStorage.On("ChangeNumber").Return(int64(-1), error(nil))

	var cacheFlusherMock mocks.CacheFlusherMock
	cacheFlusherMock.On("EvictBySurrogate", SplitSurrogate).Times(2)

	var storageMock mocks.SplitStorageMock
	storageMock.On("ChangeNumber").Return(int64(-1), error(nil)).Once()
	storageMock.On("ChangeNumber").Return(int64(1), error(nil)).Once()

	css := CacheAwareSplitSynchronizer{
		splitStorage: &storageMock,
		rbStorage:    &rbsStorage,
		wrapped:      &splitSyncMock,
		cacheFlusher: &cacheFlusherMock,
	}

	res, err := css.SynchronizeFeatureFlags(nil)
	assert.Nil(t, err)
	assert.Nil(t, res)

	// Test that going from cn > -1 to cn == -1 purges (can happen if the environment if wiped of splits)
	storageMock.On("ChangeNumber").Return(int64(123), error(nil)).Once()
	storageMock.On("ChangeNumber").Return(int64(-1), error(nil)).Once()
	res, err = css.SynchronizeFeatureFlags(nil)
	assert.Nil(t, err)
	assert.Nil(t, res)

	splitSyncMock.AssertExpectations(t)
	cacheFlusherMock.AssertExpectations(t)
	storageMock.AssertExpectations(t)
}

func TestCacheAwareSplitSyncFeatureFlagsError(t *testing.T) {
	var splitSyncMock mocks.SplitUpdaterMock
	expectedErr := assert.AnError
	splitSyncMock.On("SynchronizeFeatureFlags", (*dtos.SplitChangeUpdate)(nil)).Return((*split.UpdateResult)(nil), expectedErr).Once()

	var rbsStorage commons.MockRuleBasedSegmentStorage
	rbsStorage.On("ChangeNumber").Return(int64(-1), error(nil))

	var cacheFlusherMock mocks.CacheFlusherMock

	var storageMock mocks.SplitStorageMock
	storageMock.On("ChangeNumber").Return(int64(-1), error(nil)).Once()

	css := CacheAwareSplitSynchronizer{
		splitStorage: &storageMock,
		rbStorage:    &rbsStorage,
		wrapped:      &splitSyncMock,
		cacheFlusher: &cacheFlusherMock,
	}

	res, err := css.SynchronizeFeatureFlags(nil)
	assert.Equal(t, expectedErr, err)
	assert.Equal(t, &split.UpdateResult{}, res)

	splitSyncMock.AssertExpectations(t)
	cacheFlusherMock.AssertExpectations(t)
	storageMock.AssertExpectations(t)
}

func TestCacheAwareSegmentSyncNoChanges(t *testing.T) {
	var segmentUpdater mocks.SegmentUpdaterMock
	segmentUpdater.On("SynchronizeSegment", "segment1", (*int64)(nil)).Return(&segment.UpdateResult{}, nil).Once()

	var splitStorage mocks.SplitStorageMock
	var cacheFlusher mocks.CacheFlusherMock
	var segmentStorage mocks.SegmentStorageMock
	segmentStorage.On("ChangeNumber", "segment1").Return(int64(0), nil).Once()

	css := CacheAwareSegmentSynchronizer{
		splitStorage:   &splitStorage,
		segmentStorage: &segmentStorage,
		wrapped:        &segmentUpdater,
		cacheFlusher:   &cacheFlusher,
	}

	res, err := css.SynchronizeSegment("segment1", nil)
	assert.Nil(t, err)
	assert.Equal(t, &segment.UpdateResult{}, res)

	segmentUpdater.AssertExpectations(t)
	segmentStorage.AssertExpectations(t)
	splitStorage.AssertExpectations(t)
	cacheFlusher.AssertExpectations(t)
}

func TestCacheAwareSegmentSyncSingle(t *testing.T) {
	var segmentUpdater mocks.SegmentUpdaterMock
	segmentUpdater.On("SynchronizeSegment", "segment1", (*int64)(nil)).Return(&segment.UpdateResult{
		UpdatedKeys:     []string{"k1"},
		NewChangeNumber: 2,
	}, nil).Once()

	var splitStorage mocks.SplitStorageMock

	var cacheFlusher mocks.CacheFlusherMock
	cacheFlusher.On("EvictBySurrogate", MakeSurrogateForSegmentChanges("segment1")).Times(2)
	cacheFlusher.On("Evict", "/api/mySegments/k1").Times(2)
	cacheFlusher.On("Evict", "gzip::/api/mySegments/k1").Times(2)
	cacheFlusher.On("EvictBySurrogate", MembershipsSurrogate).Times(2)

	var segmentStorage mocks.SegmentStorageMock
	segmentStorage.On("ChangeNumber", "segment1").Return(int64(0), nil).Once()

	css := CacheAwareSegmentSynchronizer{
		splitStorage:   &splitStorage,
		segmentStorage: &segmentStorage,
		wrapped:        &segmentUpdater,
		cacheFlusher:   &cacheFlusher,
	}

	res, err := css.SynchronizeSegment("segment1", nil)
	assert.Nil(t, err)
	assert.Equal(t, &segment.UpdateResult{UpdatedKeys: []string{"k1"}, NewChangeNumber: 2}, res)

	//	// Test that going from cn > -1 to cn == -1 purges
	segmentStorage.On("ChangeNumber", "segment1").Return(int64(123), nil).Once()
	segmentUpdater.On("SynchronizeSegment", "segment1", (*int64)(nil)).Return(&segment.UpdateResult{
		UpdatedKeys:     []string{"k1"},
		NewChangeNumber: -1,
	}, nil).Once()
	res, err = css.SynchronizeSegment("segment1", nil)
	assert.Nil(t, err)
	assert.Equal(t, &segment.UpdateResult{UpdatedKeys: []string{"k1"}, NewChangeNumber: -1}, res)

	segmentUpdater.AssertExpectations(t)
	segmentStorage.AssertExpectations(t)
	splitStorage.AssertExpectations(t)
	cacheFlusher.AssertExpectations(t)
}

func TestCacheAwareSegmentSyncSingleError(t *testing.T) {
	var segmentUpdater mocks.SegmentUpdaterMock
	expectedErr := assert.AnError
	segmentUpdater.On("SynchronizeSegment", "segment1", (*int64)(nil)).Return((*segment.UpdateResult)(nil), expectedErr).Once()

	var splitStorage mocks.SplitStorageMock
	var cacheFlusher mocks.CacheFlusherMock
	var segmentStorage mocks.SegmentStorageMock
	segmentStorage.On("ChangeNumber", "segment1").Return(int64(0), nil).Once()

	css := CacheAwareSegmentSynchronizer{
		splitStorage:   &splitStorage,
		segmentStorage: &segmentStorage,
		wrapped:        &segmentUpdater,
		cacheFlusher:   &cacheFlusher,
	}

	res, err := css.SynchronizeSegment("segment1", nil)
	assert.Equal(t, expectedErr, err)
	assert.Nil(t, res)

	segmentUpdater.AssertExpectations(t)
	segmentStorage.AssertExpectations(t)
	splitStorage.AssertExpectations(t)
	cacheFlusher.AssertExpectations(t)
}

func TestCacheAwareSegmentSyncAllSegments(t *testing.T) {
	var segmentUpdater mocks.SegmentUpdaterMock
	segmentUpdater.On("SynchronizeSegments").Return(map[string]segment.UpdateResult{"segment2": {
		UpdatedKeys:     []string{"k1"},
		NewChangeNumber: 1,
	}}, nil).Once()

	var splitStorage mocks.SplitStorageMock
	splitStorage.On("SegmentNames").Return(set.NewSet("segment2")).Once()

	var cacheFlusher mocks.CacheFlusherMock
	cacheFlusher.On("EvictBySurrogate", MakeSurrogateForSegmentChanges("segment2")).Times(1)
	cacheFlusher.On("Evict", "/api/mySegments/k1").Times(3)
	cacheFlusher.On("Evict", "gzip::/api/mySegments/k1").Times(3)
	cacheFlusher.On("EvictBySurrogate", MembershipsSurrogate).Times(3)

	var segmentStorage mocks.SegmentStorageMock
	segmentStorage.On("ChangeNumber", "segment2").Return(int64(0), nil).Once()

	css := CacheAwareSegmentSynchronizer{
		splitStorage:   &splitStorage,
		segmentStorage: &segmentStorage,
		wrapped:        &segmentUpdater,
		cacheFlusher:   &cacheFlusher,
	}

	// Case 1: updated CN
	res, err := css.SynchronizeSegments()
	assert.Nil(t, err)
	assert.Equal(t, map[string]segment.UpdateResult{"segment2": {UpdatedKeys: []string{"k1"}, NewChangeNumber: 1}}, res)

	// Case 2: added segment
	segmentStorage.On("ChangeNumber", "segment3").Return(int64(2), nil).Times(2) // for next test as well
	segmentUpdater.On("SynchronizeSegments").Return(map[string]segment.UpdateResult{"segment3": {
		UpdatedKeys:     []string{"k1"},
		NewChangeNumber: 3,
	}}, nil).Once()
	cacheFlusher.On("EvictBySurrogate", MakeSurrogateForSegmentChanges("segment3")).Times(2) // for next test as well
	splitStorage.On("SegmentNames").Return(set.NewSet("segment3")).Times(2)                  // for next test as well

	res, err = css.SynchronizeSegments()
	assert.Nil(t, err)
	assert.Equal(t, map[string]segment.UpdateResult{"segment3": {UpdatedKeys: []string{"k1"}, NewChangeNumber: 3}}, res)

	//	// Case 3: deleted segment
	segmentUpdater.On("SynchronizeSegments").Return(map[string]segment.UpdateResult{"segment3": {
		UpdatedKeys:     []string{"k1"},
		NewChangeNumber: -1,
	}}, nil).Once()

	res, err = css.SynchronizeSegments()
	assert.Nil(t, err)
	assert.Equal(t, map[string]segment.UpdateResult{"segment3": {UpdatedKeys: []string{"k1"}, NewChangeNumber: -1}}, res)

	segmentUpdater.AssertExpectations(t)
	segmentStorage.AssertExpectations(t)
	splitStorage.AssertExpectations(t)
	cacheFlusher.AssertExpectations(t)
}

func TestCacheAwareSegmentSyncAllSegmentsError(t *testing.T) {
	var segmentUpdater mocks.SegmentUpdaterMock
	expectedErr := assert.AnError
	segmentUpdater.On("SynchronizeSegments").Return((map[string]segment.UpdateResult)(nil), expectedErr).Once()

	var splitStorage mocks.SplitStorageMock
	splitStorage.On("SegmentNames").Return(set.NewSet("segment2")).Once()

	var cacheFlusher mocks.CacheFlusherMock

	var segmentStorage mocks.SegmentStorageMock
	segmentStorage.On("ChangeNumber", "segment2").Return(int64(0), nil).Once()

	css := CacheAwareSegmentSynchronizer{
		splitStorage:   &splitStorage,
		segmentStorage: &segmentStorage,
		wrapped:        &segmentUpdater,
		cacheFlusher:   &cacheFlusher,
	}

	res, err := css.SynchronizeSegments()
	assert.Equal(t, expectedErr, err)
	assert.Nil(t, res)

	segmentUpdater.AssertExpectations(t)
	segmentStorage.AssertExpectations(t)
	splitStorage.AssertExpectations(t)
	cacheFlusher.AssertExpectations(t)
}

// CacheAwareLargeSegmentSynchronizer
func TestSynchronizeLargeSegment(t *testing.T) {
	lsName := "largeSegment1"

	var splitStorage mocks.SplitStorageMock
	var cacheFlusher mocks.CacheFlusherMock
	cacheFlusher.On("EvictBySurrogate", MembershipsSurrogate).Once()

	var largeSegmentStorage mocks.LargeSegmentStorageMock
	largeSegmentStorage.On("ChangeNumber", lsName).Return(int64(-1)).Once()

	var lsUpdater mocks.LargeSegmentUpdaterMock
	cnToReturn := int64(100)
	lsUpdater.On("SynchronizeLargeSegment", lsName, (*int64)(nil)).Return(&cnToReturn, nil).Once()

	clsSync := CacheAwareLargeSegmentSynchronizer{
		wrapped:             &lsUpdater,
		cacheFlusher:        &cacheFlusher,
		largeSegmentStorage: &largeSegmentStorage,
		splitStorage:        &splitStorage,
	}

	cn, err := clsSync.SynchronizeLargeSegment(lsName, nil)
	if err != nil {
		t.Error("Error should be nil. Actual: ", err)
	}

	if *cn != 100 {
		t.Error("ChangeNumber should be 100. Actual: ", *cn)
	}

	cacheFlusher.AssertExpectations(t)
	largeSegmentStorage.AssertExpectations(t)
	lsUpdater.AssertExpectations(t)
}

func TestSynchronizeLargeSegmentHighestPrevious(t *testing.T) {
	lsName := "largeSegment1"

	var splitStorage mocks.SplitStorageMock
	var cacheFlusher mocks.CacheFlusherMock

	var largeSegmentStorage mocks.LargeSegmentStorageMock
	largeSegmentStorage.On("ChangeNumber", lsName).Return(int64(200)).Once()

	var lsUpdater mocks.LargeSegmentUpdaterMock
	cnToReturn := int64(100)
	lsUpdater.On("SynchronizeLargeSegment", lsName, (*int64)(nil)).Return(&cnToReturn, nil).Once()

	clsSync := CacheAwareLargeSegmentSynchronizer{
		wrapped:             &lsUpdater,
		cacheFlusher:        &cacheFlusher,
		largeSegmentStorage: &largeSegmentStorage,
		splitStorage:        &splitStorage,
	}

	cn, err := clsSync.SynchronizeLargeSegment(lsName, nil)
	if err != nil {
		t.Error("Error should be nil. Actual: ", err)
	}

	if *cn != 100 {
		t.Error("ChangeNumber should be 100. Actual: ", *cn)
	}

	splitStorage.AssertExpectations(t)
	cacheFlusher.AssertExpectations(t)
	largeSegmentStorage.AssertExpectations(t)
	lsUpdater.AssertExpectations(t)
}

func TestSynchronizeLargeSegments(t *testing.T) {
	var splitStorage mocks.SplitStorageMock
	splitStorage.On("LargeSegmentNames").Return(set.NewSet("ls1", "ls2"))

	var cacheFlusher mocks.CacheFlusherMock
	cacheFlusher.On("EvictBySurrogate", MembershipsSurrogate).Times(2)

	var cn1 int64 = 100
	var cn2 int64 = 200
	var largeSegmentStorage mocks.LargeSegmentStorageMock
	largeSegmentStorage.On("ChangeNumber", "ls1").Return(cn1 - 50).Once()
	largeSegmentStorage.On("ChangeNumber", "ls2").Return(cn2 - 50).Once()

	var lsUpdater mocks.LargeSegmentUpdaterMock
	result := map[string]*int64{
		"ls1": &cn1,
		"ls2": &cn2,
	}
	lsUpdater.On("SynchronizeLargeSegments").Return(result, nil).Once()

	clsSync := CacheAwareLargeSegmentSynchronizer{
		wrapped:             &lsUpdater,
		cacheFlusher:        &cacheFlusher,
		largeSegmentStorage: &largeSegmentStorage,
		splitStorage:        &splitStorage,
	}

	cn, err := clsSync.SynchronizeLargeSegments()
	if err != nil {
		t.Error("Error should be nil. Actual: ", err)
	}

	if *cn["ls1"] != cn1 {
		t.Error("ChangeNumber should be 100. Actual: ", *cn["ls1"])
	}

	if *cn["ls2"] != cn2 {
		t.Error("ChangeNumber should be 200. Actual: ", *cn["ls2"])
	}

	splitStorage.AssertExpectations(t)
	cacheFlusher.AssertExpectations(t)
	largeSegmentStorage.AssertExpectations(t)
	lsUpdater.AssertExpectations(t)
}

func TestSynchronizeLargeSegmentError(t *testing.T) {
	lsName := "largeSegment1"

	var splitStorage mocks.SplitStorageMock
	var cacheFlusher mocks.CacheFlusherMock

	var largeSegmentStorage mocks.LargeSegmentStorageMock
	largeSegmentStorage.On("ChangeNumber", lsName).Return(int64(-1)).Once()

	var lsUpdater mocks.LargeSegmentUpdaterMock
	expectedErr := assert.AnError
	lsUpdater.On("SynchronizeLargeSegment", lsName, (*int64)(nil)).Return((*int64)(nil), expectedErr).Once()

	clsSync := CacheAwareLargeSegmentSynchronizer{
		wrapped:             &lsUpdater,
		cacheFlusher:        &cacheFlusher,
		largeSegmentStorage: &largeSegmentStorage,
		splitStorage:        &splitStorage,
	}

	cn, err := clsSync.SynchronizeLargeSegment(lsName, nil)
	assert.Equal(t, expectedErr, err)
	assert.Nil(t, cn)

	cacheFlusher.AssertExpectations(t)
	largeSegmentStorage.AssertExpectations(t)
	lsUpdater.AssertExpectations(t)
}

func TestSynchronizeLargeSegmentsError(t *testing.T) {
	var splitStorage mocks.SplitStorageMock
	splitStorage.On("LargeSegmentNames").Return(set.NewSet("ls1", "ls2"))

	var cacheFlusher mocks.CacheFlusherMock

	var largeSegmentStorage mocks.LargeSegmentStorageMock
	largeSegmentStorage.On("ChangeNumber", "ls1").Return(int64(50)).Once()
	largeSegmentStorage.On("ChangeNumber", "ls2").Return(int64(150)).Once()

	var lsUpdater mocks.LargeSegmentUpdaterMock
	expectedErr := assert.AnError
	lsUpdater.On("SynchronizeLargeSegments").Return((map[string]*int64)(nil), expectedErr).Once()

	clsSync := CacheAwareLargeSegmentSynchronizer{
		wrapped:             &lsUpdater,
		cacheFlusher:        &cacheFlusher,
		largeSegmentStorage: &largeSegmentStorage,
		splitStorage:        &splitStorage,
	}

	cn, err := clsSync.SynchronizeLargeSegments()
	assert.Equal(t, expectedErr, err)
	assert.Nil(t, cn)

	splitStorage.AssertExpectations(t)
	cacheFlusher.AssertExpectations(t)
	largeSegmentStorage.AssertExpectations(t)
	lsUpdater.AssertExpectations(t)
}

func TestSynchronizeLargeSegmentUpdateError(t *testing.T) {
	lsName := "largeSegment1"
	lsRFDResponseDTO := &dtos.LargeSegmentRFDResponseDTO{Name: lsName}

	var splitStorage mocks.SplitStorageMock
	var cacheFlusher mocks.CacheFlusherMock

	var largeSegmentStorage mocks.LargeSegmentStorageMock
	largeSegmentStorage.On("ChangeNumber", lsName).Return(int64(-1)).Once()

	var lsUpdater mocks.LargeSegmentUpdaterMock
	expectedErr := assert.AnError
	lsUpdater.On("SynchronizeLargeSegmentUpdate", lsRFDResponseDTO).Return((*int64)(nil), expectedErr).Once()

	clsSync := CacheAwareLargeSegmentSynchronizer{
		wrapped:             &lsUpdater,
		cacheFlusher:        &cacheFlusher,
		largeSegmentStorage: &largeSegmentStorage,
		splitStorage:        &splitStorage,
	}

	cn, err := clsSync.SynchronizeLargeSegmentUpdate(lsRFDResponseDTO)
	assert.Equal(t, expectedErr, err)
	assert.Nil(t, cn)

	cacheFlusher.AssertExpectations(t)
	largeSegmentStorage.AssertExpectations(t)
	lsUpdater.AssertExpectations(t)
}

var (
	errInjectedBoltUpdate    = errors.New("injected Bolt update failure")
	errUnexpectedSecondFetch = errors.New("unexpected second split fetch")
)

type failingBoltWrapper struct {
	*persistent.BoltDBWrapper
}

func (w *failingBoltWrapper) Update(func(*bolt.Tx) error) error {
	return errInjectedBoltUpdate
}

func newSplitSyncTestDB(t *testing.T, failing bool) persistent.DBWrapper {
	t.Helper()
	db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	if failing {
		return &failingBoltWrapper{BoltDBWrapper: db}
	}
	return db
}

type scriptedSplitFetcher struct {
	t        *testing.T
	response dtos.FFResponse
	fetches  int
}

func (f *scriptedSplitFetcher) Fetch(*service.FlagRequestParams) (dtos.FFResponse, error) {
	f.fetches++
	if f.fetches > 1 {
		f.t.Error("a failed storage update caused a second upstream fetch")
		return nil, errUnexpectedSecondFetch
	}
	return f.response, nil
}

func (*scriptedSplitFetcher) IsProxy() bool { return false }

type splitSyncFixture struct {
	synchronizer    *CacheAwareSplitSynchronizer
	splits          *proxystorage.ProxySplitStorageImpl
	rbs             *proxystorage.ProxyRuleBasedSegmentsStorageImpl
	fetcher         *scriptedSplitFetcher
	cacheFlusher    *mocks.CacheFlusherMock
	successfulSyncs int
}

func newSplitSyncFixture(t *testing.T, failingFlagDB bool, failingRBSDB bool, response dtos.FFResponse, specVersion string) *splitSyncFixture {
	t.Helper()
	logger := logging.NewLogger(nil)
	splits := proxystorage.NewProxySplitStorage(newSplitSyncTestDB(t, failingFlagDB), logger, flagsets.NewFlagSetFilter(nil), false)
	rbs := proxystorage.NewProxyRuleBasedSegmentsStorage(newSplitSyncTestDB(t, failingRBSDB), logger, false)
	fetcher := &scriptedSplitFetcher{t: t, response: response}
	cacheFlusher := &mocks.CacheFlusherMock{}
	cacheFlusher.On("EvictBySurrogate", SplitSurrogate).Maybe()
	fixture := &splitSyncFixture{
		splits:       splits,
		rbs:          rbs,
		fetcher:      fetcher,
		cacheFlusher: cacheFlusher,
	}
	telemetry := &commons.MockTelemetryStorage{
		RecordSyncLatencyCall: func(int, time.Duration) {},
		RecordSuccessfulSyncCall: func(int, time.Time) {
			fixture.successfulSyncs++
		},
		RecordSyncErrorCall:      func(int, int) {},
		RecordUpdatesFromSSECall: func(int) {},
	}
	fixture.synchronizer = NewCacheAwareSplitSync(splits, rbs, fetcher, logger, telemetry, cacheFlusher, &application.Dummy{}, flagsets.NewFlagSetFilter(nil), specVersion, grammar.RuleBuilder{})
	return fixture
}

func TestSynchronizeSplitsStopsOnFeatureFlagBoltFailure(t *testing.T) {
	targetTill := int64(11)
	for _, testCase := range []struct {
		name         string
		response     dtos.FFResponse
		till         *int64
		cacheFlushes int
	}{
		{
			name:         "nonterminal",
			cacheFlushes: 1,
			response: &dtos.FFResponseLegacy{SplitChanges: dtos.SplitChangesDTO{
				Since:  -1,
				Till:   10,
				Splits: []dtos.SplitDTO{{Name: "flag", ChangeNumber: 10, Status: "ACTIVE"}},
			}},
		},
		{
			name:         "terminal",
			cacheFlushes: 1,
			response: &dtos.FFResponseLegacy{SplitChanges: dtos.SplitChangesDTO{
				Since:  10,
				Till:   10,
				Splits: []dtos.SplitDTO{{Name: "flag", ChangeNumber: 10, Status: "ACTIVE"}},
			}},
		},
		{
			name: "targeted retry",
			response: &dtos.FFResponseLegacy{SplitChanges: dtos.SplitChangesDTO{
				Since:  -1,
				Till:   10,
				Splits: []dtos.SplitDTO{{Name: "flag", ChangeNumber: 10, Status: "ACTIVE"}},
			}},
			till: &targetTill,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newSplitSyncFixture(t, true, false, testCase.response, specs.FLAG_V1_1)
			result, err := fixture.synchronizer.SynchronizeSplits(testCase.till)
			assert.Nil(t, result)
			require.ErrorIs(t, err, errInjectedBoltUpdate)
			assert.ErrorContains(t, err, "feature flags")
			assert.ErrorContains(t, err, "change number 10")
			assert.Equal(t, 1, fixture.fetcher.fetches)
			assert.Zero(t, fixture.successfulSyncs, "a Bolt update failure must not record a successful sync")
			changeNumber, cnErr := fixture.splits.ChangeNumber()
			require.NoError(t, cnErr)
			assert.Equal(t, int64(-1), changeNumber)
			fixture.cacheFlusher.AssertNumberOfCalls(t, "EvictBySurrogate", testCase.cacheFlushes)
		})
	}
}

func TestSynchronizeSplitsStopsOnRuleBasedSegmentBoltFailure(t *testing.T) {
	targetTill := int64(11)
	for _, testCase := range []struct {
		name         string
		response     dtos.FFResponse
		till         *int64
		cacheFlushes int
	}{
		{
			name:         "nonterminal",
			cacheFlushes: 1,
			response: &dtos.FFResponseV13{SplitChanges: dtos.RuleChangesDTO{
				FeatureFlags: dtos.FeatureFlagsDTO{Since: 10, Till: 10},
				RuleBasedSegments: dtos.RuleBasedSegmentsDTO{
					Since:             -1,
					Till:              10,
					RuleBasedSegments: []dtos.RuleBasedSegmentDTO{{Name: "rbs", ChangeNumber: 10, Status: "ACTIVE"}},
				},
			}},
		},
		{
			name:         "terminal",
			cacheFlushes: 1,
			response: &dtos.FFResponseV13{SplitChanges: dtos.RuleChangesDTO{
				FeatureFlags: dtos.FeatureFlagsDTO{Since: 10, Till: 10},
				RuleBasedSegments: dtos.RuleBasedSegmentsDTO{
					Since:             10,
					Till:              10,
					RuleBasedSegments: []dtos.RuleBasedSegmentDTO{{Name: "rbs", ChangeNumber: 10, Status: "ACTIVE"}},
				},
			}},
		},
		{
			name: "targeted retry",
			response: &dtos.FFResponseV13{SplitChanges: dtos.RuleChangesDTO{
				FeatureFlags: dtos.FeatureFlagsDTO{Since: 10, Till: 10},
				RuleBasedSegments: dtos.RuleBasedSegmentsDTO{
					Since:             -1,
					Till:              10,
					RuleBasedSegments: []dtos.RuleBasedSegmentDTO{{Name: "rbs", ChangeNumber: 10, Status: "ACTIVE"}},
				},
			}},
			till: &targetTill,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newSplitSyncFixture(t, false, true, testCase.response, specs.FLAG_V1_3)
			result, err := fixture.synchronizer.SynchronizeSplits(testCase.till)
			assert.Nil(t, result)
			require.ErrorIs(t, err, errInjectedBoltUpdate)
			assert.ErrorContains(t, err, "rule-based segments")
			assert.ErrorContains(t, err, "change number 10")
			assert.Equal(t, 1, fixture.fetcher.fetches)
			assert.Zero(t, fixture.successfulSyncs, "a Bolt update failure must not record a successful sync")
			changeNumber, cnErr := fixture.rbs.ChangeNumber()
			require.NoError(t, cnErr)
			assert.Equal(t, int64(-1), changeNumber)
			fixture.cacheFlusher.AssertNumberOfCalls(t, "EvictBySurrogate", testCase.cacheFlushes)
		})
	}
}

func TestSynchronizeSplitsFlushesCacheAfterPartialUpdate(t *testing.T) {
	for _, testCase := range []struct {
		name          string
		failingFlagDB bool
	}{
		{name: "feature flags advanced and rule-based segments failed", failingFlagDB: false},
		{name: "rule-based segments advanced and feature flags failed", failingFlagDB: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			response := &dtos.FFResponseV13{SplitChanges: dtos.RuleChangesDTO{
				FeatureFlags: dtos.FeatureFlagsDTO{
					Since:  -1,
					Till:   10,
					Splits: []dtos.SplitDTO{{Name: "flag", ChangeNumber: 10, Status: "ACTIVE"}},
				},
				RuleBasedSegments: dtos.RuleBasedSegmentsDTO{
					Since:             -1,
					Till:              10,
					RuleBasedSegments: []dtos.RuleBasedSegmentDTO{{Name: "rbs", ChangeNumber: 10, Status: "ACTIVE"}},
				},
			}}
			fixture := newSplitSyncFixture(t, testCase.failingFlagDB, !testCase.failingFlagDB, response, specs.FLAG_V1_3)

			result, err := fixture.synchronizer.SynchronizeSplits(nil)
			assert.Nil(t, result)
			require.ErrorIs(t, err, errInjectedBoltUpdate)
			assert.Zero(t, fixture.successfulSyncs, "a partial update must not record a successful sync")
			fixture.cacheFlusher.AssertNumberOfCalls(t, "EvictBySurrogate", 1)

			changeNumber, cnErr := fixture.splits.ChangeNumber()
			if testCase.failingFlagDB {
				changeNumber, cnErr = fixture.rbs.ChangeNumber()
			}
			require.NoError(t, cnErr)
			assert.Equal(t, int64(10), changeNumber, "the successful storage must still advance")
		})
	}
}

func TestSynchronizeSplitsRecordsSuccessfulTerminalSync(t *testing.T) {
	response := &dtos.FFResponseLegacy{SplitChanges: dtos.SplitChangesDTO{
		Since:  10,
		Till:   10,
		Splits: []dtos.SplitDTO{{Name: "flag", ChangeNumber: 10, Status: "ACTIVE"}},
	}}
	fixture := newSplitSyncFixture(t, false, false, response, specs.FLAG_V1_1)
	result, err := fixture.synchronizer.SynchronizeSplits(nil)
	require.NoError(t, err)
	assert.NotNil(t, result)
	assert.Equal(t, 1, fixture.fetcher.fetches)
	assert.Equal(t, 1, fixture.successfulSyncs)
}

func TestSynchronizeFeatureFlagsBoltFailureThroughSynchronizer(t *testing.T) {
	previousChangeNumber := int64(-1)
	update := dtos.NewSplitChangeUpdate(
		dtos.NewBaseUpdate(dtos.NewBaseMessage(0, "split-sync-test"), 10),
		&previousChangeNumber,
		&dtos.SplitDTO{Name: "flag", ChangeNumber: 10, Status: "ACTIVE"},
	)
	response := &dtos.FFResponseV13{SplitChanges: dtos.RuleChangesDTO{
		FeatureFlags:      dtos.FeatureFlagsDTO{Since: 10, Till: 10},
		RuleBasedSegments: dtos.RuleBasedSegmentsDTO{Since: 10, Till: 10},
	}}
	fixture := newSplitSyncFixture(t, true, false, response, specs.FLAG_V1_3)
	productionSync := commonsync.NewSynchronizer(
		conf.AdvancedConfig{},
		commonsync.SplitTasks{},
		commonsync.Workers{SplitUpdater: fixture.synchronizer},
		logging.NewLogger(nil),
		nil,
	)

	err := productionSync.SynchronizeFeatureFlags(update)
	require.ErrorIs(t, err, errInjectedBoltUpdate)
	assert.ErrorContains(t, err, "feature flags")
	assert.ErrorContains(t, err, "change number 10")
}

func TestSynchronizeFeatureFlagsReportsBoltFailure(t *testing.T) {
	previousChangeNumber := int64(-1)
	baseUpdate := dtos.NewBaseUpdate(dtos.NewBaseMessage(0, "split-sync-test"), 10)
	for _, testCase := range []struct {
		name          string
		failingFlagDB bool
		update        *dtos.SplitChangeUpdate
	}{
		{
			name:          "feature flag",
			failingFlagDB: true,
			update: dtos.NewSplitChangeUpdate(baseUpdate, &previousChangeNumber, &dtos.SplitDTO{
				Name: "flag", ChangeNumber: 10, Status: "ACTIVE",
			}),
		},
		{
			name: "rule-based segment",
			update: dtos.NewRuleBasedSegmentChangeUpdate(baseUpdate, &previousChangeNumber, &dtos.RuleBasedSegmentDTO{
				Name: "rbs", ChangeNumber: 10, Status: "ACTIVE",
			}),
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			response := &dtos.FFResponseV13{SplitChanges: dtos.RuleChangesDTO{
				FeatureFlags:      dtos.FeatureFlagsDTO{Since: 10, Till: 10},
				RuleBasedSegments: dtos.RuleBasedSegmentsDTO{Since: 10, Till: 10},
			}}
			fixture := newSplitSyncFixture(t, testCase.failingFlagDB, !testCase.failingFlagDB, response, specs.FLAG_V1_3)
			result, err := fixture.synchronizer.SynchronizeFeatureFlags(testCase.update)
			require.NotNil(t, result)
			require.ErrorIs(t, err, errInjectedBoltUpdate)
			assert.ErrorContains(t, err, "change number 10")
			assert.Zero(t, fixture.fetcher.fetches)

			var changeNumber int64
			var cnErr error
			if testCase.failingFlagDB {
				assert.Equal(t, []string{"flag"}, result.UpdatedSplits)
				assert.Equal(t, int64(10), result.NewChangeNumber)
				assert.ErrorContains(t, err, "feature flags")
				changeNumber, cnErr = fixture.splits.ChangeNumber()
			} else {
				assert.Equal(t, []string{"rbs"}, result.UpdatedRuleBasedSegments)
				assert.Equal(t, int64(10), result.NewRBChangeNumber)
				assert.ErrorContains(t, err, "rule-based segments")
				changeNumber, cnErr = fixture.rbs.ChangeNumber()
			}
			require.NoError(t, cnErr)
			assert.Equal(t, int64(-1), changeNumber)
			fixture.cacheFlusher.AssertNotCalled(t, "EvictBySurrogate", SplitSurrogate)
		})
	}
}
