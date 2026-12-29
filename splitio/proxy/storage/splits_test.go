package storage

import (
	"bytes"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/optimized"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/optimized/mocks"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/flagsets"
	"github.com/splitio/go-toolkit/v5/logging"

	bolt "go.etcd.io/bbolt"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// boltDownDBWrapper makes every local store write fail; reads go to the real in-memory wrapper
type boltDownDBWrapper struct {
	persistent.DBWrapper
}

func (boltDownDBWrapper) Update(func(*bolt.Tx) error) error {
	return errors.New("local store write fails")
}

func TestSplitStorage(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)

	logger := logging.NewLogger(nil)

	toAdd := []dtos.SplitDTO{
		{Name: "f1", ChangeNumber: 1, Status: "ACTIVE", TrafficTypeName: "ttt"},
		{Name: "f2", ChangeNumber: 2, Status: "ACTIVE", TrafficTypeName: "ttt"},
	}
	toAdd2 := []dtos.SplitDTO{{Name: "f3", ChangeNumber: 3, Status: "ACTIVE", TrafficTypeName: "ttt"}}
	toRemove := []dtos.SplitDTO{
		archivedDTOForView(&optimized.FeatureView{Name: "f2", Active: false, LastUpdated: 4, TrafficTypeName: "ttt"}),
	}

	splitC := persistent.NewSplitChangesCollection(dbw, logger)
	splitC.Update(toAdd, nil, 2)

	var historicMock mocks.HistoricStorageMock
	historicMock.On("Update", toAdd2, []dtos.SplitDTO(nil), int64(3)).Once()
	historicMock.On("GetUpdatedSince", int64(2), []string(nil)).Once().Return([]optimized.FeatureView{})

	pss := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), true)

	// validate initial state of the historic cache & replace it with a mock for the next validations
	assert.ElementsMatch(t,
		[]optimized.FeatureView{
			{Name: "f1", Active: true, LastUpdated: 1, FlagSets: []optimized.FlagSetView{}, TrafficTypeName: "ttt"},
			{Name: "f2", Active: true, LastUpdated: 2, FlagSets: []optimized.FlagSetView{}, TrafficTypeName: "ttt"},
		}, pss.historic.GetUpdatedSince(-1, nil))
	pss.historic = &historicMock
	// ----

	changes, err := pss.ChangesSince(-1, nil)
	assert.Nil(t, err)
	assert.Equal(t, int64(-1), changes.Since)
	assert.Equal(t, int64(2), changes.Till)
	assert.ElementsMatch(t, changes.Splits, toAdd)

	changes, err = pss.ChangesSince(2, nil)
	assert.Nil(t, err)
	assert.Equal(t, int64(2), changes.Since)
	assert.Equal(t, int64(2), changes.Till)
	assert.Empty(t, changes.Splits)

	pss.Update(toAdd2, nil, 3)
	historicMock.On("GetUpdatedSince", int64(2), []string(nil)).
		Once().
		Return([]optimized.FeatureView{{Name: "f3", LastUpdated: 3, Active: true, TrafficTypeName: "ttt"}})

	changes, err = pss.ChangesSince(-1, nil)
	assert.Nil(t, err)
	assert.Equal(t, int64(-1), changes.Since)
	assert.Equal(t, int64(3), changes.Till)
	assert.ElementsMatch(t, changes.Splits, append(append([]dtos.SplitDTO(nil), toAdd...), toAdd2...))

	changes, err = pss.ChangesSince(2, nil)
	assert.Nil(t, err)
	assert.Equal(t, int64(2), changes.Since)
	assert.Equal(t, int64(3), changes.Till)
	assert.ElementsMatch(t, changes.Splits, toAdd2)

	// archive split2 and check it's no longer returned
	historicMock.On("Update", []dtos.SplitDTO(nil), toRemove, int64(4)).Once()
	pss.Update(nil, toRemove, 4)
	historicMock.On("GetUpdatedSince", int64(3), []string(nil)).
		Once().
		Return([]optimized.FeatureView{{Name: "f2", LastUpdated: 4, Active: false, TrafficTypeName: "ttt"}})

	changes, err = pss.ChangesSince(-1, nil)
	assert.Nil(t, err)
	assert.Equal(t, int64(-1), changes.Since)
	assert.Equal(t, int64(4), changes.Till)
	assert.ElementsMatch(t,
		[]dtos.SplitDTO{
			{Name: "f1", ChangeNumber: 1, Status: "ACTIVE", TrafficTypeName: "ttt"},
			{Name: "f3", ChangeNumber: 3, Status: "ACTIVE", TrafficTypeName: "ttt"},
		},
		changes.Splits)

	changes, err = pss.ChangesSince(3, nil)
	assert.Nil(t, err)
	assert.Equal(t, int64(3), changes.Since)
	assert.Equal(t, int64(4), changes.Till)
	assert.ElementsMatch(t, toRemove, changes.Splits)

	historicMock.AssertExpectations(t)
}

func TestSplitStorageWithFlagsets(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	if err != nil {
		t.Error("error creating bolt wrapper: ", err)
	}

	logger := logging.NewLogger(nil)

	splitC := persistent.NewSplitChangesCollection(dbw, logger)
	splitC.Update(nil, []dtos.SplitDTO{{Name: "f0", ChangeNumber: 0, Status: "ARCHIVED", TrafficTypeName: "ttt"}}, 0)

	pss := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), true)

	pss.Update([]dtos.SplitDTO{
		{Name: "f1", ChangeNumber: 1, Status: "ACTIVE", Sets: []string{"s1", "s2"}},
		{Name: "f2", ChangeNumber: 2, Status: "ACTIVE", Sets: []string{"s2", "s3"}},
	}, nil, 2)

	res, err := pss.ChangesSince(-1, nil)
	assert.Nil(t, err)
	assert.Equal(t, int64(-1), res.Since)
	assert.Equal(t, int64(2), res.Till)
	assert.ElementsMatch(t, []dtos.SplitDTO{
		{Name: "f1", ChangeNumber: 1, Status: "ACTIVE", Sets: []string{"s1", "s2"}},
		{Name: "f2", ChangeNumber: 2, Status: "ACTIVE", Sets: []string{"s2", "s3"}},
	}, res.Splits)

	// check for s1
	res, err = pss.ChangesSince(-1, []string{"s1"})
	assert.Nil(t, err)
	assert.Equal(t, int64(-1), res.Since)
	assert.Equal(t, int64(2), res.Till)
	assert.ElementsMatch(t, []dtos.SplitDTO{
		{Name: "f1", ChangeNumber: 1, Status: "ACTIVE", Sets: []string{"s1", "s2"}},
	}, res.Splits)

	// check for s2
	res, err = pss.ChangesSince(-1, []string{"s2"})
	assert.Nil(t, err)
	assert.Equal(t, int64(-1), res.Since)
	assert.Equal(t, int64(2), res.Till)
	assert.ElementsMatch(t, []dtos.SplitDTO{
		{Name: "f1", ChangeNumber: 1, Status: "ACTIVE", Sets: []string{"s1", "s2"}},
		{Name: "f2", ChangeNumber: 2, Status: "ACTIVE", Sets: []string{"s2", "s3"}},
	}, res.Splits)

	// check for s3
	res, err = pss.ChangesSince(-1, []string{"s3"})
	assert.Nil(t, err)
	assert.Equal(t, int64(-1), res.Since)
	assert.Equal(t, int64(2), res.Till)
	assert.ElementsMatch(t, []dtos.SplitDTO{
		{Name: "f2", ChangeNumber: 2, Status: "ACTIVE", Sets: []string{"s2", "s3"}},
	}, res.Splits)

	// ---------------------------

	// remove f1 from s2
	pss.Update([]dtos.SplitDTO{
		{Name: "f1", ChangeNumber: 3, Status: "ACTIVE", Sets: []string{"s1"}},
	}, nil, 2)

	// fetching from -1 only returns f1
	res, err = pss.ChangesSince(-1, []string{"s2"})
	assert.Nil(t, err)
	assert.Equal(t, int64(-1), res.Since)
	assert.Equal(t, int64(2), res.Till)
	assert.ElementsMatch(t, []dtos.SplitDTO{
		{Name: "f2", ChangeNumber: 2, Status: "ACTIVE", Sets: []string{"s2", "s3"}},
	}, res.Splits)

	// fetching from -1 only returns f1
	res, err = pss.ChangesSince(-1, []string{"s2"})
	assert.Nil(t, err)
	assert.Equal(t, int64(-1), res.Since)
	assert.Equal(t, int64(2), res.Till)
	assert.ElementsMatch(t, []dtos.SplitDTO{
		{Name: "f2", ChangeNumber: 2, Status: "ACTIVE", Sets: []string{"s2", "s3"}},
	}, res.Splits)
}

func TestGetNamesByFlagSets(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	if err != nil {
		t.Error("error creating bolt wrapper: ", err)
	}

	logger := logging.NewLogger(nil)

	splitC := persistent.NewSplitChangesCollection(dbw, logger)
	flags := []dtos.SplitDTO{
		{Name: "f0", ChangeNumber: 0, Status: "ACTIVE", TrafficTypeName: "ttt", Sets: []string{"set_1", "set2"}},
		{Name: "f1", ChangeNumber: 0, Status: "ACTIVE", TrafficTypeName: "ttt", Sets: []string{"set_1"}},
		{Name: "f2", ChangeNumber: 0, Status: "ACTIVE", TrafficTypeName: "ttt", Sets: []string{"set2"}},
		{Name: "f3", ChangeNumber: 0, Status: "ACTIVE", TrafficTypeName: "ttt", Sets: []string{"set_1", "set2"}},
		{Name: "f4", ChangeNumber: 0, Status: "ACTIVE", TrafficTypeName: "ttt", Sets: []string{"set_1", "set6"}},
		{Name: "f5", ChangeNumber: 0, Status: "ACTIVE", TrafficTypeName: "ttt", Sets: []string{"set_5", "set6"}},
	}
	splitC.Update(flags, nil, 0)

	pss := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), true)

	namesBySets := pss.GetNamesByFlagSets([]string{"set_1", "set2"})

	if len(namesBySets) != 2 {
		t.Errorf("namesBySets len should be 3. Actual %v", len(namesBySets))
	}

	if len(namesBySets["set_1"]) != 4 {
		t.Errorf("set_1 len should be 4. Actual %v", len(namesBySets["set_1"]))
	}

	if len(namesBySets["set2"]) != 3 {
		t.Errorf("set2 len should be 3. Actual %v", len(namesBySets["set2"]))
	}
}

func TestChangesSince(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)
	logger := logging.NewLogger(nil)

	// Initialize storage with some test data
	pss := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), true)

	// Test case 1: since == -1 and no flagSets
	{
		initialSplits := []dtos.SplitDTO{
			{Name: "split1", ChangeNumber: 10, Status: "ACTIVE", TrafficTypeName: "user"},
			{Name: "split2", ChangeNumber: 10, Status: "ACTIVE", TrafficTypeName: "user"},
		}
		pss.Update(initialSplits, nil, 10)

		changes, err := pss.ChangesSince(-1, nil)
		assert.Nil(t, err)
		assert.Equal(t, int64(-1), changes.Since)
		assert.Equal(t, int64(10), changes.Till)
		assert.ElementsMatch(t, initialSplits, changes.Splits)
	}

	// Test case 2: Error when since is too old
	{
		// The storage was initialized with CN 10, so requesting CN 5 should fail
		changes, err := pss.ChangesSince(5, nil)
		assert.Equal(t, ErrSinceParamTooOld, err)
		assert.Nil(t, changes)
	}

	// Test case 3: Active and archived splits
	{
		// Add a new split and archive an existing one
		toAdd := []dtos.SplitDTO{{Name: "split3", ChangeNumber: 15, Status: "ACTIVE", TrafficTypeName: "user"}}
		toRemove := []dtos.SplitDTO{
			{
				Name:              "split2",
				ChangeNumber:      15,
				Status:            "ARCHIVED",
				TrafficTypeName:   "user",
				TrafficAllocation: 100,
				Algo:              1,
				DefaultTreatment:  "off",
				Conditions:        []dtos.ConditionDTO{},
				Sets:              []string{},
			},
		}

		pss.Update(toAdd, toRemove, 15)

		changes, err := pss.ChangesSince(10, nil)
		assert.Nil(t, err)
		assert.Equal(t, int64(10), changes.Since)
		assert.Equal(t, int64(15), changes.Till)

		// Should include both the new active split and the archived one
		expectedSplits := []dtos.SplitDTO{
			{
				Name:              "split3",
				ChangeNumber:      15,
				Status:            "ACTIVE",
				TrafficTypeName:   "user",
				TrafficAllocation: 0,
				Algo:              0,
				Conditions:        nil,
				Sets:              nil,
			},
			{
				Name:              "split2",
				ChangeNumber:      15,
				Status:            "ARCHIVED",
				TrafficTypeName:   "user",
				TrafficAllocation: 100,
				Algo:              1,
				DefaultTreatment:  "off",
				Conditions:        []dtos.ConditionDTO{},
				Sets:              []string{},
			},
		}
		assert.ElementsMatch(t, expectedSplits, changes.Splits)
	}

	// Test case 4: FlagSets filtering
	{
		// Add splits with flag sets
		flagSetSplits := []dtos.SplitDTO{
			{Name: "split4", ChangeNumber: 20, Status: "ACTIVE", Sets: []string{"set1"}, TrafficTypeName: "user"},
			{Name: "split5", ChangeNumber: 20, Status: "ACTIVE", Sets: []string{"set2"}, TrafficTypeName: "user"},
		}
		pss.Update(flagSetSplits, nil, 20)

		// Test filtering by set1
		changes, err := pss.ChangesSince(15, []string{"set1"})
		assert.Nil(t, err)
		assert.Equal(t, int64(15), changes.Since)
		assert.Equal(t, int64(20), changes.Till)
		expectedSet1 := []dtos.SplitDTO{
			{Name: "split4", ChangeNumber: 20, Status: "ACTIVE", Sets: []string{"set1"}, TrafficTypeName: "user"},
		}
		assert.ElementsMatch(t, expectedSet1, changes.Splits)
	}

	// Test case 5: Proper till calculation with multiple changes
	{
		// Add changes with different change numbers
		changes1 := []dtos.SplitDTO{{Name: "split6", ChangeNumber: 25, Status: "ACTIVE", TrafficTypeName: "user"}}
		changes2 := []dtos.SplitDTO{{Name: "split7", ChangeNumber: 30, Status: "ACTIVE", TrafficTypeName: "user"}}

		pss.Update(changes1, nil, 25)
		pss.Update(changes2, nil, 30)

		changes, err := pss.ChangesSince(20, nil)
		assert.Nil(t, err)
		assert.Equal(t, int64(20), changes.Since)
		assert.Equal(t, int64(30), changes.Till)
		expectedChanges := []dtos.SplitDTO{
			{Name: "split6", ChangeNumber: 25, Status: "ACTIVE", TrafficTypeName: "user"},
			{Name: "split7", ChangeNumber: 30, Status: "ACTIVE", TrafficTypeName: "user"},
		}
		assert.ElementsMatch(t, expectedChanges, changes.Splits)
	}
}

func TestChangesSinceReplaysRemovalAndIgnoresRollback(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)
	pss := NewProxySplitStorage(dbw, logging.NewLogger(nil), flagsets.NewFlagSetFilter(nil), false)
	w := &recordingFlagWriter{}
	pss.WithRedisWriter(w)

	f1 := dtos.SplitDTO{Name: "f1", ChangeNumber: 1, Status: "ACTIVE", TrafficTypeName: "ttt"}
	f2 := dtos.SplitDTO{Name: "f2", ChangeNumber: 2, Status: "ACTIVE", TrafficTypeName: "ttt"}
	removed := dtos.SplitDTO{Name: "f2", ChangeNumber: 3, Status: "ARCHIVED", TrafficTypeName: "ttt"}
	pss.Update([]dtos.SplitDTO{f1}, nil, 1)
	pss.Update([]dtos.SplitDTO{f2}, nil, 2)
	pss.Update(nil, []dtos.SplitDTO{removed}, 3)
	pss.Update([]dtos.SplitDTO{{Name: "f1", ChangeNumber: 2, Status: "ACTIVE", TrafficTypeName: "stale"}}, nil, 2)

	replay, err := pss.ChangesSince(2, nil)
	if assert.NoError(t, err) {
		assert.Equal(t, int64(3), replay.Till)
		if assert.Len(t, replay.Splits, 1) {
			assert.Equal(t, "f2", replay.Splits[0].Name)
			assert.Equal(t, "ARCHIVED", replay.Splits[0].Status)
			assert.Equal(t, int64(3), replay.Splits[0].ChangeNumber)
		}
	}

	snapshot, err := pss.ChangesSince(-1, nil)
	if assert.NoError(t, err) {
		assert.Equal(t, int64(3), snapshot.Till)
		assert.Equal(t, []dtos.SplitDTO{f1}, snapshot.Splits)
	}
	cn, err := pss.ChangeNumber()
	assert.NoError(t, err)
	assert.Equal(t, int64(3), cn)
	assert.Equal(t, 3, w.calls, "the lower change number must not be queued for Redis")
	assert.Equal(t, []dtos.SplitDTO{f1, f2}, w.toAdd)
	assert.Equal(t, []dtos.SplitDTO{removed}, w.toRemove)
}

func TestGetAllFlagSetNames(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	if err != nil {
		t.Error("error creating bolt wrapper: ", err)
	}

	logger := logging.NewLogger(nil)

	splitC := persistent.NewSplitChangesCollection(dbw, logger)
	flags := []dtos.SplitDTO{
		{Name: "f0", ChangeNumber: 0, Status: "ACTIVE", TrafficTypeName: "ttt", Sets: []string{"set_1", "set2"}},
		{Name: "f1", ChangeNumber: 0, Status: "ACTIVE", TrafficTypeName: "ttt", Sets: []string{"set_1"}},
		{Name: "f2", ChangeNumber: 0, Status: "ACTIVE", TrafficTypeName: "ttt", Sets: []string{"set2"}},
		{Name: "f3", ChangeNumber: 0, Status: "ACTIVE", TrafficTypeName: "ttt", Sets: []string{"set_1", "set2"}},
		{Name: "f4", ChangeNumber: 0, Status: "ACTIVE", TrafficTypeName: "ttt", Sets: []string{"set_1", "set6"}},
		{Name: "f5", ChangeNumber: 0, Status: "ACTIVE", TrafficTypeName: "ttt", Sets: []string{"set_5", "set6"}},
	}
	splitC.Update(flags, nil, 0)

	pss := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), true)

	setNames := pss.GetAllFlagSetNames()

	if len(setNames) != 4 {
		t.Errorf("setNames len should be 4. Actual %v", len(setNames))
	}
}

func TestSplitSnapshotFromDiskWithBucketNotFoundError(t *testing.T) {
	logger := logging.NewLogger(nil)

	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)

	splitStorage := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), true)

	assert.Empty(t, splitStorage.All())
	assert.Equal(t, int64(-1), splitStorage.oldestKnownCN)
}

func TestSplitSnapshotFromDiskWithSuccess(t *testing.T) {
	logger := logging.NewLogger(nil)

	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)

	disk := persistent.NewSplitChangesCollection(dbw, logger)
	splits := []dtos.SplitDTO{
		{Name: "split1", ChangeNumber: 10, Status: "ACTIVE", TrafficTypeName: "user"},
		{Name: "split2", ChangeNumber: 10, Status: "ACTIVE", TrafficTypeName: "user"},
	}
	disk.Update(splits, nil, 10)

	splitStorage := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), true)

	assert.ElementsMatch(t, splits, splitStorage.All())
	assert.Equal(t, int64(10), splitStorage.oldestKnownCN)
}

type recordingFlagWriter struct {
	calls    int
	resyncs  int
	toAdd    []dtos.SplitDTO
	toRemove []dtos.SplitDTO
	cn       int64
}

func (r *recordingFlagWriter) RequestResync() { r.resyncs++ }

func (r *recordingFlagWriter) PutFlags(toAdd, toRemove []dtos.SplitDTO, cn int64) {
	r.calls++
	r.toAdd = append(r.toAdd, toAdd...)
	r.toRemove = append(r.toRemove, toRemove...)
	r.cn = cn
}

func TestProxySplitStorageForwardsToRedisWriter(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)
	pss := NewProxySplitStorage(dbw, logging.NewLogger(nil), flagsets.NewFlagSetFilter(nil), false)

	w := &recordingFlagWriter{}
	pss.WithRedisWriter(w)

	toAdd := []dtos.SplitDTO{{Name: "f1", ChangeNumber: 5, Status: "ACTIVE", TrafficTypeName: "ttt"}}
	toRemove := []dtos.SplitDTO{{Name: "f2", ChangeNumber: 5, Status: "ARCHIVED", TrafficTypeName: "ttt"}}
	pss.Update(toAdd, toRemove, 5)

	assert.Equal(t, 1, w.calls)
	assert.Equal(t, toAdd, w.toAdd)
	assert.Equal(t, toRemove, w.toRemove)
	assert.Equal(t, int64(5), w.cn)
}

// lockProbeFlagWriter records whether the storage mutex is free when the sink is invoked
type lockProbeFlagWriter struct {
	pss       *ProxySplitStorageImpl
	mutexFree []bool
	calls     []probeCall
}

type probeCall struct {
	cn      int64
	added   int
	removed int
}

func (r *lockProbeFlagWriter) PutFlags(toAdd, toRemove []dtos.SplitDTO, cn int64) {
	free := r.pss.mtx.TryLock()
	if free {
		r.pss.mtx.Unlock()
	}
	r.mutexFree = append(r.mutexFree, free)
	r.calls = append(r.calls, probeCall{cn: cn, added: len(toAdd), removed: len(toRemove)})
}

func TestProxySplitStorageRedisWriterCalledAfterUnlock(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)
	pss := NewProxySplitStorage(dbw, logging.NewLogger(nil), flagsets.NewFlagSetFilter(nil), false)

	w := &lockProbeFlagWriter{pss: pss}
	pss.WithRedisWriter(w)

	pss.Update([]dtos.SplitDTO{{Name: "f1", ChangeNumber: 7, Status: "ACTIVE", TrafficTypeName: "ttt"}}, nil, 7)
	pss.Update(nil, []dtos.SplitDTO{{Name: "f1", ChangeNumber: 8, Status: "ARCHIVED", TrafficTypeName: "ttt"}}, 8)

	// sink must run with p.mtx released, and calls must arrive in Update order
	assert.Equal(t, []bool{true, true}, w.mutexFree)
	assert.Equal(t, []probeCall{{cn: 7, added: 1, removed: 0}, {cn: 8, added: 0, removed: 1}}, w.calls)
}

func TestProxySplitStorageEmptyUpdateDoesNotForward(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)
	pss := NewProxySplitStorage(dbw, logging.NewLogger(nil), flagsets.NewFlagSetFilter(nil), false)

	w := &recordingFlagWriter{}
	pss.WithRedisWriter(w)
	pss.Update(nil, nil, 6)

	assert.Equal(t, 0, w.calls)
}

func TestProxySplitStorageWithoutWriterUnchanged(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)
	pss := NewProxySplitStorage(dbw, logging.NewLogger(nil), flagsets.NewFlagSetFilter(nil), false)

	pss.Update([]dtos.SplitDTO{{Name: "f1", ChangeNumber: 7, Status: "ACTIVE", TrafficTypeName: "ttt"}}, nil, 7)

	assert.Nil(t, pss.redis)
	cn, err := pss.ChangeNumber()
	assert.Nil(t, err)
	assert.Equal(t, int64(7), cn)
	assert.Equal(t, []string{"f1"}, pss.SplitNames())
}

// The writer forward does not depend on the local store write; a failing local store does not stop the change from reaching the writer
// A failed Bolt write does not block Redis: Bolt is planned for removal and Redis becomes the durable copy.
func TestSplitUpdateQueuesRedisOnBoltFailure(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)
	logger := logging.NewLogger(nil)
	pss := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), false)
	pss.db = persistent.NewSplitChangesCollection(boltDownDBWrapper{dbw}, logger)

	w := &recordingFlagWriter{}
	pss.WithRedisWriter(w)

	toAdd := []dtos.SplitDTO{{Name: "f1", ChangeNumber: 5, Status: "ACTIVE", TrafficTypeName: "ttt"}}
	pss.Update(toAdd, nil, 5)

	assert.Equal(t, 1, w.calls, "the change is still enqueued when the local store write fails")
	assert.Equal(t, 0, w.resyncs, "no Bolt-based resync is requested, it would rewrite the old Bolt state")
	cn, err := pss.ChangeNumber()
	assert.Nil(t, err)
	assert.Equal(t, int64(-1), cn, "a failed write must not publish a cursor the next fetch would skip")
	assert.Empty(t, pss.All(), "the failed batch is not served locally until it is persisted")
}

// The Bolt failure log says the change was queued for Redis only when a writer is attached.
func TestSplitUpdateBoltFailureLogMentionsQueueOnlyWithWriter(t *testing.T) {
	for _, attached := range []bool{false, true} {
		var buf bytes.Buffer
		logger := logging.NewLogger(&logging.LoggerOptions{ErrorWriter: &buf, LogLevel: logging.LevelError})
		dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
		assert.Nil(t, err)
		pss := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), false)
		pss.db = persistent.NewSplitChangesCollection(boltDownDBWrapper{dbw}, logger)
		if attached {
			pss.WithRedisWriter(&recordingFlagWriter{})
		}
		pss.Update([]dtos.SplitDTO{{Name: "f1", ChangeNumber: 5, Status: "ACTIVE", TrafficTypeName: "ttt"}}, nil, 5)
		assert.Contains(t, buf.String(), "error persisting feature flags at change number 5")
		assert.Equal(t, attached, strings.Contains(buf.String(), "queued for Redis"), "writer attached: %v", attached)
	}
}

// An older result that arrives last (overlapping fetches) must not replace the newer state.
func TestSplitUpdateIgnoresOlderChangeNumber(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)
	pss := NewProxySplitStorage(dbw, logging.NewLogger(nil), flagsets.NewFlagSetFilter(nil), false)
	w := &recordingFlagWriter{}
	pss.WithRedisWriter(w)

	pss.Update([]dtos.SplitDTO{{Name: "f1", ChangeNumber: 25, Status: "ACTIVE", TrafficTypeName: "ttt"}}, nil, 25)
	pss.Update([]dtos.SplitDTO{{Name: "f1", ChangeNumber: 20, Status: "ACTIVE", TrafficTypeName: "old"}}, nil, 20)

	cn, err := pss.ChangeNumber()
	assert.Nil(t, err)
	assert.Equal(t, int64(25), cn)
	assert.Equal(t, "ttt", pss.Split("f1").TrafficTypeName, "the older flag body was not applied")
	assert.Equal(t, 1, w.calls, "the older change is not queued for Redis")

	pss.Update([]dtos.SplitDTO{{Name: "f2", ChangeNumber: 25, Status: "ACTIVE", TrafficTypeName: "ttt"}}, nil, 25)
	assert.Equal(t, 2, w.calls, "an equal change number is still applied")
}

type countingFlagWriter struct{ calls atomic.Int64 }

func (c *countingFlagWriter) PutFlags(_, _ []dtos.SplitDTO, _ int64) { c.calls.Add(1) }

// The writer can be attached while the sync is already calling Update (Redis came back after startup).
func TestFlagWriterAttachedAfterStartupIsRaceFree(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)
	pss := NewProxySplitStorage(dbw, logging.NewLogger(nil), flagsets.NewFlagSetFilter(nil), false)
	w := &countingFlagWriter{}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for cn := int64(1); cn <= 200; cn++ {
			pss.Update([]dtos.SplitDTO{{Name: "f1", ChangeNumber: cn, Status: "ACTIVE", TrafficTypeName: "ttt"}}, nil, cn)
		}
	}()
	pss.WithRedisWriter(w)
	<-done

	pss.Update([]dtos.SplitDTO{{Name: "f1", ChangeNumber: 201, Status: "ACTIVE", TrafficTypeName: "ttt"}}, nil, 201)
	assert.Greater(t, w.calls.Load(), int64(0), "updates after the attach reach the writer")
}

func TestSplitStalePublicationLogsAndSkipsRedis(t *testing.T) {
	tests := []struct {
		name   string
		update func(*ProxySplitStorageImpl) error
	}{
		{
			name: "update",
			update: func(splits *ProxySplitStorageImpl) error {
				return splits.UpdateWithError([]dtos.SplitDTO{{Name: "stale", ChangeNumber: 5, Status: "ACTIVE"}}, nil, 5)
			},
		},
		{
			name: "empty update",
			update: func(splits *ProxySplitStorageImpl) error {
				return splits.UpdateWithError(nil, nil, 5)
			},
		},
		{
			name: "candidate",
			update: func(splits *ProxySplitStorageImpl) error {
				return splits.UpdateCandidate([]dtos.SplitDTO{{Name: "stale", ChangeNumber: 5, Status: "ACTIVE"}}, nil, 5)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var buf bytes.Buffer
			logger := logging.NewLogger(&logging.LoggerOptions{DebugWriter: &buf, LogLevel: logging.LevelDebug})
			db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Discard() })
			splits := NewProxySplitStorage(db, logger, flagsets.NewFlagSetFilter(nil), false)
			rbs := persistent.NewRBChangesCollection(db, logger)
			require.NoError(t, persistent.ApplyRestoreCursors(splits.db, rbs, nil, 10, 11, nil))
			writer := &recordingFlagWriter{}
			splits.WithRedisWriter(writer)

			require.NoError(t, test.update(splits))
			assert.Contains(t, buf.String(), "skipping stale feature flag publication at change number 5")
			assert.Equal(t, 0, writer.calls, "stale state must not be enqueued to Redis")
		})
	}
}

func TestSplitReplaceAllWithoutHooksUsesDefaults(t *testing.T) {
	logger := logging.NewLogger(nil)
	db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	pss := &ProxySplitStorageImpl{
		db:            persistent.NewSplitChangesCollection(db, logger),
		flagSets:      flagsets.NewFlagSetFilter(nil),
		logger:        logger,
		oldestKnownCN: -1,
	}

	require.NoError(t, pss.ReplaceAll([]dtos.SplitDTO{{Name: "split1", ChangeNumber: 5, Status: "ACTIVE"}}, 5))
	assert.Equal(t, []string{"split1"}, pss.SplitNames())
	assert.Equal(t, int64(5), pss.OldestKnownCN())
	history := pss.historic.GetUpdatedSince(-1, nil)
	require.Len(t, history, 1)
	assert.Equal(t, "split1", history[0].Name)
}
