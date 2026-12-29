package storage

import (
	"bytes"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/storage"
	"github.com/splitio/go-split-commons/v10/storage/inmemory/mutexmap"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRBFromDisk(t *testing.T) {
	logger := logging.NewLogger(nil)

	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)

	rbs := []dtos.RuleBasedSegmentDTO{
		{Name: "rbs1", ChangeNumber: 10, Status: "ACTIVE", TrafficTypeName: "user"},
		{Name: "rbs2", ChangeNumber: 10, Status: "ACTIVE", TrafficTypeName: "user"},
	}

	disk := persistent.NewRBChangesCollection(dbw, logger)
	disk.Update(rbs, nil, 10)
	rbsStorage := NewProxyRuleBasedSegmentsStorage(dbw, logger, true)
	assert.ElementsMatch(t, rbs, rbsStorage.All())
}

func TestRBStorage(t *testing.T) {
	logger := logging.NewLogger(nil)

	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)
	rbsStorage := NewProxyRuleBasedSegmentsStorage(dbw, logger, true)

	rbs := []dtos.RuleBasedSegmentDTO{
		{Name: "rbs1", ChangeNumber: 10, Status: "ACTIVE", TrafficTypeName: "user"},
		{Name: "rbs2", ChangeNumber: 10, Status: "ACTIVE", TrafficTypeName: "user"},
	}
	rbsStorage.Update(rbs, nil, 10)

	assert.ElementsMatch(t, rbs, rbsStorage.All())
	cn, _ := rbsStorage.ChangeNumber()
	assert.Equal(t, int64(10), cn)
	assert.False(t, rbsStorage.Contains([]string{"rbs1", "rbs2", "rbs3"}))
	assert.True(t, rbsStorage.Contains([]string{"rbs1", "rbs2"}))

	fetchMany := rbsStorage.FetchMany([]string{"rbs1", "rbs2", "rbs3"})
	assert.Equal(t, 3, len(fetchMany))
	assert.Equal(t, "rbs1", fetchMany["rbs1"].Name)
	assert.Equal(t, "rbs2", fetchMany["rbs2"].Name)
	assert.Nil(t, fetchMany["rbs3"])

	rbs1, _ := rbsStorage.GetRuleBasedSegmentByName("rbs1")
	assert.Equal(t, rbs[0], *rbs1)
	rbs2, _ := rbsStorage.GetRuleBasedSegmentByName("rbs2")
	assert.Equal(t, rbs[1], *rbs2)
	rbs3, _ := rbsStorage.GetRuleBasedSegmentByName("rbs3")
	assert.Nil(t, rbs3)
	assert.Equal(t, set.NewSet(), rbsStorage.LargeSegments())

	newRBS := []dtos.RuleBasedSegmentDTO{
		{Name: "rbs3", ChangeNumber: 15, Status: "ACTIVE", TrafficTypeName: "user"},
		{Name: "rbs4", ChangeNumber: 15, Status: "ACTIVE", TrafficTypeName: "user"},
	}
	assert.Nil(t, rbsStorage.ReplaceAll(newRBS, 15))
	names, _ := rbsStorage.RuleBasedSegmentNames()
	assert.ElementsMatch(t, []string{"rbs3", "rbs4"}, names)
	assert.Equal(t, set.NewSet(), rbsStorage.Segments())

	rbsStorage.SetChangeNumber(20)
	newCN, _ := rbsStorage.ChangeNumber()
	assert.Equal(t, int64(20), newCN)

	rbsToAdd := []dtos.RuleBasedSegmentDTO{
		{Name: "rbs5", ChangeNumber: 25, Status: "ACTIVE", TrafficTypeName: "user"},
	}
	rbsToRemove := []dtos.RuleBasedSegmentDTO{
		{Name: "rbs3", ChangeNumber: 25, Status: "ARCHIVED"},
	}
	assert.Nil(t, rbsStorage.Update(rbsToAdd, rbsToRemove, 25))
	allRBS := rbsStorage.All()
	expectedRBS := []dtos.RuleBasedSegmentDTO{
		{Name: "rbs4", ChangeNumber: 15, Status: "ACTIVE", TrafficTypeName: "user"},
		{Name: "rbs5", ChangeNumber: 25, Status: "ACTIVE", TrafficTypeName: "user"},
	}
	assert.ElementsMatch(t, expectedRBS, allRBS)
}

func TestRBSChangesSince(t *testing.T) {
	logger := logging.NewLogger(nil)

	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)
	pss := NewProxyRuleBasedSegmentsStorage(dbw, logger, true)

	// From -1
	rbs := []dtos.RuleBasedSegmentDTO{
		{Name: "rbs1", ChangeNumber: 10, Status: "ACTIVE", TrafficTypeName: "user"},
		{Name: "rbs2", ChangeNumber: 10, Status: "ACTIVE", TrafficTypeName: "user"},
	}
	pss.Update(rbs, nil, 10)
	changes, err := pss.ChangesSince(-1)
	assert.Nil(t, err)
	assert.Equal(t, int64(-1), changes.Since)
	assert.Equal(t, int64(10), changes.Till)
	assert.ElementsMatch(t, rbs, changes.RuleBasedSegments)

	changes, err = pss.ChangesSince(5)
	assert.Equal(t, ErrSinceParamTooOld, err)
	assert.Nil(t, changes)

	// Add a new rule-based segment and archive an existing one
	toAdd := []dtos.RuleBasedSegmentDTO{{Name: "rbs3", ChangeNumber: 15, Status: "ACTIVE", TrafficTypeName: "user"}}
	toRemove := []dtos.RuleBasedSegmentDTO{
		{
			Name:            "rbs2",
			ChangeNumber:    15,
			Status:          "ARCHIVED",
			TrafficTypeName: "user",
			Conditions:      []dtos.RuleBasedConditionDTO{},
		},
	}
	pss.Update(toAdd, toRemove, 15)
	changes, err = pss.ChangesSince(10)
	assert.Nil(t, err)
	assert.Equal(t, int64(10), changes.Since)
	assert.Equal(t, int64(15), changes.Till)

	// Should include both the new active rule-based segment and the archived one
	expectedRBSs := []dtos.RuleBasedSegmentDTO{
		{Name: "rbs2", ChangeNumber: 15, Status: "ARCHIVED"},
		{Name: "rbs3", ChangeNumber: 15, Status: "ACTIVE", TrafficTypeName: "user"},
	}
	assert.ElementsMatch(t, expectedRBSs, changes.RuleBasedSegments)

	changes1 := []dtos.RuleBasedSegmentDTO{{Name: "rbs6", ChangeNumber: 25, Status: "ACTIVE", TrafficTypeName: "user"}}
	changes2 := []dtos.RuleBasedSegmentDTO{{Name: "rbs7", ChangeNumber: 30, Status: "ACTIVE", TrafficTypeName: "user"}}
	pss.Update(changes1, nil, 25)
	pss.Update(changes2, nil, 30)
	changes, err = pss.ChangesSince(20)
	assert.Nil(t, err)
	assert.Equal(t, int64(20), changes.Since)
	assert.Equal(t, int64(30), changes.Till)
	expectedChanges := []dtos.RuleBasedSegmentDTO{
		{Name: "rbs6", ChangeNumber: 25, Status: "ACTIVE", TrafficTypeName: "user"},
		{Name: "rbs7", ChangeNumber: 30, Status: "ACTIVE", TrafficTypeName: "user"},
	}
	assert.ElementsMatch(t, expectedChanges, changes.RuleBasedSegments)
}

func TestRBSnapshotFromDiskWithBucketNotFoundError(t *testing.T) {
	logger := logging.NewLogger(nil)

	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)

	rbsStorage := NewProxyRuleBasedSegmentsStorage(dbw, logger, true)

	assert.Empty(t, rbsStorage.All())
	assert.Equal(t, int64(-1), rbsStorage.oldestKnownCN)
}

func TestRBSnapshotFromDiskWithOtherError(t *testing.T) {
	logger := logging.NewLogger(nil)

	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)

	disk := persistent.NewRBChangesCollection(dbw, logger)
	disk.Update([]dtos.RuleBasedSegmentDTO{
		{Name: "rbs1", ChangeNumber: 10, Status: "ACTIVE", TrafficTypeName: "user"},
	}, nil, 10)

	rbsStorage := NewProxyRuleBasedSegmentsStorage(dbw, logger, true)

	assert.NotEmpty(t, rbsStorage.All())
	assert.Equal(t, int64(10), rbsStorage.oldestKnownCN)
}

type recordingRBWriter struct {
	calls    int
	resyncs  int
	toAdd    []dtos.RuleBasedSegmentDTO
	toRemove []dtos.RuleBasedSegmentDTO
	cn       int64
}

func (r *recordingRBWriter) RequestResync() { r.resyncs++ }

func (r *recordingRBWriter) PutRuleBasedSegments(toAdd, toRemove []dtos.RuleBasedSegmentDTO, cn int64) {
	r.calls++
	r.toAdd = append(r.toAdd, toAdd...)
	r.toRemove = append(r.toRemove, toRemove...)
	r.cn = cn
}

func TestRBSStorageForwardsToRedisWriter(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)
	rbs := NewProxyRuleBasedSegmentsStorage(dbw, logging.NewLogger(nil), false)

	w := &recordingRBWriter{}
	rbs.WithRedisWriter(w)

	toAdd := []dtos.RuleBasedSegmentDTO{{Name: "rb1", ChangeNumber: 5, Status: "ACTIVE"}}
	toRemove := []dtos.RuleBasedSegmentDTO{{Name: "rb2", ChangeNumber: 5, Status: "ARCHIVED"}}
	assert.Nil(t, rbs.Update(toAdd, toRemove, 5))

	assert.Equal(t, 1, w.calls)
	assert.Equal(t, toAdd, w.toAdd)
	assert.Equal(t, toRemove, w.toRemove)
	assert.Equal(t, int64(5), w.cn)
}

func TestRBSStorageEmptyUpdateDoesNotForward(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)
	rbs := NewProxyRuleBasedSegmentsStorage(dbw, logging.NewLogger(nil), false)

	w := &recordingRBWriter{}
	rbs.WithRedisWriter(w)
	assert.Nil(t, rbs.Update(nil, nil, 6))

	assert.Equal(t, 0, w.calls)
}

func TestRBSStorageWithoutWriterUnchanged(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)
	rbs := NewProxyRuleBasedSegmentsStorage(dbw, logging.NewLogger(nil), false)

	assert.Nil(t, rbs.Update([]dtos.RuleBasedSegmentDTO{{Name: "rb1", ChangeNumber: 7, Status: "ACTIVE"}}, nil, 7))

	assert.Nil(t, rbs.redis)
	cn, err := rbs.ChangeNumber()
	assert.Nil(t, err)
	assert.Equal(t, int64(7), cn)
	names, err := rbs.RuleBasedSegmentNames()
	assert.Nil(t, err)
	assert.Equal(t, []string{"rb1"}, names)
}

// The writer forward does not depend on the local store write; a failing local store does not stop the change from reaching the writer
// A failed Bolt write is returned to the caller and still reaches Redis (Bolt is planned for removal).
func TestRuleBasedSegmentUpdateQueuesRedisOnBoltFailure(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)
	logger := logging.NewLogger(nil)
	rbs := NewProxyRuleBasedSegmentsStorage(dbw, logger, false)
	rbs.db = persistent.NewRBChangesCollection(boltDownDBWrapper{dbw}, logger)

	w := &recordingRBWriter{}
	rbs.WithRedisWriter(w)

	toAdd := []dtos.RuleBasedSegmentDTO{{Name: "rb1", ChangeNumber: 5, Status: "ACTIVE"}}
	assert.NotNil(t, rbs.Update(toAdd, nil, 5))

	assert.Equal(t, 1, w.calls, "the change is still enqueued when the local store write fails")
	assert.Equal(t, 0, w.resyncs, "no Bolt-based resync is requested")
	cn, err := rbs.ChangeNumber()
	assert.Nil(t, err)
	assert.Equal(t, int64(-1), cn, "a failed write must not publish a cursor the next fetch would skip")
	assert.Empty(t, rbs.All(), "the failed batch is not served locally until it is persisted")
}

// An older result that arrives last must not replace the newer state.
func TestRuleBasedSegmentUpdateIgnoresOlderChangeNumber(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)
	rbs := NewProxyRuleBasedSegmentsStorage(dbw, logging.NewLogger(nil), false)
	w := &recordingRBWriter{}
	rbs.WithRedisWriter(w)

	assert.Nil(t, rbs.Update([]dtos.RuleBasedSegmentDTO{{Name: "rb1", ChangeNumber: 25, Status: "ACTIVE", TrafficTypeName: "ttt"}}, nil, 25))
	assert.Nil(t, rbs.Update([]dtos.RuleBasedSegmentDTO{{Name: "rb1", ChangeNumber: 20, Status: "ACTIVE", TrafficTypeName: "old"}}, nil, 20))

	cn, err := rbs.ChangeNumber()
	assert.Nil(t, err)
	assert.Equal(t, int64(25), cn)
	assert.Equal(t, 1, w.calls, "the older change is not queued for Redis")
	assert.Equal(t, int64(25), w.cn)
}

// lockProbeRBSWriter records whether the storage mutex is free when the sink is invoked
type lockProbeRBSWriter struct {
	p         *ProxyRuleBasedSegmentsStorageImpl
	mutexFree []bool
	cns       []int64
}

func (r *lockProbeRBSWriter) PutRuleBasedSegments(toAdd, toRemove []dtos.RuleBasedSegmentDTO, cn int64) {
	free := r.p.mtx.TryLock()
	if free {
		r.p.mtx.Unlock()
	}
	r.mutexFree = append(r.mutexFree, free)
	r.cns = append(r.cns, cn)
}

func TestProxyRuleBasedSegmentsRedisWriterCalledAfterUnlock(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)
	p := NewProxyRuleBasedSegmentsStorage(dbw, logging.NewLogger(nil), false)
	w := &lockProbeRBSWriter{p: p}
	p.WithRedisWriter(w)

	assert.NoError(t, p.Update([]dtos.RuleBasedSegmentDTO{{Name: "r1", ChangeNumber: 7, Status: "ACTIVE"}}, nil, 7))
	assert.NoError(t, p.Update(nil, []dtos.RuleBasedSegmentDTO{{Name: "r1", ChangeNumber: 8, Status: "ARCHIVED"}}, 8))

	assert.Equal(t, []bool{true, true}, w.mutexFree)
	assert.Equal(t, []int64{7, 8}, w.cns)
}

type countingRBWriter struct{ calls atomic.Int64 }

func (c *countingRBWriter) PutRuleBasedSegments(_, _ []dtos.RuleBasedSegmentDTO, _ int64) {
	c.calls.Add(1)
}

// The writer can be attached while the sync is already calling Update (Redis came back after startup).
func TestRBSWriterAttachedAfterStartupIsRaceFree(t *testing.T) {
	dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	assert.Nil(t, err)
	rbs := NewProxyRuleBasedSegmentsStorage(dbw, logging.NewLogger(nil), false)
	w := &countingRBWriter{}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for cn := int64(1); cn <= 200; cn++ {
			assert.Nil(t, rbs.Update([]dtos.RuleBasedSegmentDTO{{Name: "rb1", ChangeNumber: cn, Status: "ACTIVE"}}, nil, cn))
		}
	}()
	rbs.WithRedisWriter(w)
	<-done

	assert.Nil(t, rbs.Update([]dtos.RuleBasedSegmentDTO{{Name: "rb1", ChangeNumber: 201, Status: "ACTIVE"}}, nil, 201))
	assert.Greater(t, w.calls.Load(), int64(0), "updates after the attach reach the writer")
}

func TestRBSStalePublicationLogsAndSkipsRedis(t *testing.T) {
	tests := []struct {
		name   string
		update func(*ProxyRuleBasedSegmentsStorageImpl) error
	}{
		{
			name: "update",
			update: func(rbs *ProxyRuleBasedSegmentsStorageImpl) error {
				return rbs.UpdateWithoutLogging([]dtos.RuleBasedSegmentDTO{{Name: "stale", ChangeNumber: 5, Status: "ACTIVE"}}, nil, 5)
			},
		},
		{
			name: "empty update",
			update: func(rbs *ProxyRuleBasedSegmentsStorageImpl) error {
				return rbs.UpdateWithoutLogging(nil, nil, 5)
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
			splits := persistent.NewSplitChangesCollection(db, logger)
			rbs := NewProxyRuleBasedSegmentsStorage(db, logger, false)
			require.NoError(t, persistent.ApplyRestoreCursors(splits, rbs.db, nil, 10, 11, nil))
			writer := &recordingRBWriter{}
			rbs.WithRedisWriter(writer)

			require.NoError(t, test.update(rbs))
			assert.Contains(t, buf.String(), "skipping stale rule-based segment publication at change number 5")
			assert.Equal(t, 0, writer.calls, "stale state must not be enqueued to Redis")
		})
	}
}

type erroringRuleBasedSegmentSnapshot struct {
	storage.RuleBasedSegmentsStorage
	err error
}

func (s *erroringRuleBasedSegmentSnapshot) Update(_, _ []dtos.RuleBasedSegmentDTO, _ int64) error {
	return s.err
}

func TestRBSUpdatePublishesHistoryAndQueuesRedisOnSnapshotFailure(t *testing.T) {
	var buf bytes.Buffer
	logger := logging.NewLogger(&logging.LoggerOptions{ErrorWriter: &buf, LogLevel: logging.LevelError})
	db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	rbs := NewProxyRuleBasedSegmentsStorage(db, logger, false)
	rbs.snapshot = &erroringRuleBasedSegmentSnapshot{
		RuleBasedSegmentsStorage: mutexmap.NewRuleBasedSegmentsStorage(),
		err:                      errors.New("injected snapshot failure"),
	}
	writer := &recordingRBWriter{}
	rbs.WithRedisWriter(writer)
	toAdd := []dtos.RuleBasedSegmentDTO{{Name: "rb1", ChangeNumber: 5, Status: "ACTIVE"}}

	err = rbs.Update(toAdd, nil, 5)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "error updating rule-based segments snapshot")
	assert.Contains(t, buf.String(), "error updating rule-based segments snapshot")
	assert.Equal(t, 1, writer.calls, "the committed batch must still reach Redis")
	assert.Equal(t, toAdd, writer.toAdd)
	assert.Equal(t, int64(5), writer.cn)
	durable := persistent.NewRBChangesCollection(db, logger)
	assert.Equal(t, int64(5), durable.ChangeNumber())
	stored, err := durable.FetchAll()
	require.NoError(t, err)
	require.Len(t, stored, 1)
	assert.Equal(t, "rb1", stored[0].Name)
	history := rbs.historic.GetUpdatedSince(-1)
	require.Len(t, history, 1, "the committed batch must still reach history")
	assert.Equal(t, "rb1", history[0].Name)
}

func TestRBSReplaceAllSnapshotFailureRetainsPreviousState(t *testing.T) {
	var buf bytes.Buffer
	logger := logging.NewLogger(&logging.LoggerOptions{ErrorWriter: &buf, LogLevel: logging.LevelError})
	db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	rbs := NewProxyRuleBasedSegmentsStorage(db, logger, false)
	require.NoError(t, rbs.Update([]dtos.RuleBasedSegmentDTO{{Name: "old", ChangeNumber: 1, Status: "ACTIVE"}}, nil, 1))
	previousHistory := rbs.historic.GetUpdatedSince(-1)
	require.Len(t, previousHistory, 1)
	snapshotFailure := errors.New("injected snapshot failure")
	rbs.buildSnapshot = func(_, _ []dtos.RuleBasedSegmentDTO, _ int64) (*mutexmap.RuleBasedSegmentsStorageImpl, error) {
		return nil, snapshotFailure
	}

	buf.Reset()
	err = rbs.ReplaceAll([]dtos.RuleBasedSegmentDTO{{Name: "new", ChangeNumber: 5, Status: "ACTIVE"}}, 5)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "building rule-based segment replacement")
	assert.ErrorIs(t, err, snapshotFailure)
	assert.Empty(t, buf.String(), "ReplaceAll leaves error logging to the caller")
	serving, readErr := rbs.ChangesSince(-1)
	require.NoError(t, readErr)
	assert.Equal(t, int64(1), serving.Till)
	assert.Equal(t, []string{"old"}, rbsNames(serving.RuleBasedSegments))
	assert.Equal(t, previousHistory, rbs.historic.GetUpdatedSince(-1))
	assert.Equal(t, int64(1), rbs.OldestKnownCN())
	durable := persistent.NewRBChangesCollection(db, logger)
	assert.Equal(t, int64(1), durable.ChangeNumber())
	stored, err := durable.FetchAll()
	require.NoError(t, err)
	require.Len(t, stored, 1)
	assert.Equal(t, "old", stored[0].Name)
}

func TestRBSReplaceAllWithoutHooksUsesDefaults(t *testing.T) {
	logger := logging.NewLogger(nil)
	db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	rbsStorage := &ProxyRuleBasedSegmentsStorageImpl{
		db:            persistent.NewRBChangesCollection(db, logger),
		logger:        logger,
		oldestKnownCN: -1,
	}

	require.NoError(t, rbsStorage.ReplaceAll([]dtos.RuleBasedSegmentDTO{{Name: "rbs1", ChangeNumber: 5, Status: "ACTIVE"}}, 5))
	assert.Equal(t, []string{"rbs1"}, rbsNames(rbsStorage.All()))
	assert.Equal(t, int64(5), rbsStorage.OldestKnownCN())
	history := rbsStorage.historic.GetUpdatedSince(-1)
	require.Len(t, history, 1)
	assert.Equal(t, "rbs1", history[0].Name)
}
