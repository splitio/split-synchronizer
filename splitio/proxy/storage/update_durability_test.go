package storage

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/flagsets"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

// toggledBoltWrapper injects local store failures while reads and normal writes go to the real Bolt wrapper.
type toggledBoltWrapper struct {
	*persistent.BoltDBWrapper
	down bool
}

func (w *toggledBoltWrapper) Update(f func(tx *bolt.Tx) error) error {
	if w.down {
		return errors.New("injected local store failure")
	}
	return w.BoltDBWrapper.Update(f)
}

func TestFailedFeatureFlagWriteDoesNotAdvanceOrPublish(t *testing.T) {
	db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	wrapper := &toggledBoltWrapper{BoltDBWrapper: db}
	splits := NewProxySplitStorage(wrapper, logging.NewLogger(nil), flagsets.NewFlagSetFilter(nil), false)

	splits.Update([]dtos.SplitDTO{{Name: "persisted", ChangeNumber: 7, Status: "ACTIVE"}}, nil, 7)
	require.Equal(t, int64(7), mustCN(t, splits))

	wrapper.down = true
	splits.Update([]dtos.SplitDTO{{Name: "missed", ChangeNumber: 9, Status: "ACTIVE"}}, nil, 9)
	assert.Equal(t, int64(7), mustCN(t, splits), "a failed entity write must not advance the fetch cursor")
	assert.Equal(t, []string{"persisted"}, splitNames(splits.All()), "the failed batch is not served locally")

	splits.Update(nil, nil, 9)
	assert.Equal(t, int64(7), mustCN(t, splits), "a failed empty page must not acknowledge the gap")

	durable := persistent.NewSplitChangesCollection(db, logging.NewLogger(nil))
	assert.Equal(t, int64(7), durable.ChangeNumber())
	all, err := durable.FetchAll()
	require.NoError(t, err)
	require.Len(t, all, 1)
	assert.Equal(t, "persisted", all[0].Name)

	wrapper.down = false
	splits.Update([]dtos.SplitDTO{{Name: "missed", ChangeNumber: 9, Status: "ACTIVE"}}, nil, 9)
	assert.Equal(t, int64(9), mustCN(t, splits))
	assert.ElementsMatch(t, []string{"persisted", "missed"}, splitNames(splits.All()))

	durable = persistent.NewSplitChangesCollection(db, logging.NewLogger(nil))
	assert.Equal(t, int64(9), durable.ChangeNumber(), "the retried page advances the durable cursor")
	all, err = durable.FetchAll()
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"persisted", "missed"}, splitNames(all))
}

func TestFailedRuleBasedSegmentWriteDoesNotAdvanceOrPublish(t *testing.T) {
	db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	wrapper := &toggledBoltWrapper{BoltDBWrapper: db}
	rbs := NewProxyRuleBasedSegmentsStorage(wrapper, logging.NewLogger(nil), false)

	require.NoError(t, rbs.Update([]dtos.RuleBasedSegmentDTO{{Name: "persisted", ChangeNumber: 7, Status: "ACTIVE"}}, nil, 7))
	require.Equal(t, int64(7), mustRBCN(t, rbs))

	wrapper.down = true
	require.Error(t, rbs.Update([]dtos.RuleBasedSegmentDTO{{Name: "missed", ChangeNumber: 9, Status: "ACTIVE"}}, nil, 9))
	assert.Equal(t, int64(7), mustRBCN(t, rbs), "a failed entity write must not advance the fetch cursor")
	assert.Equal(t, []string{"persisted"}, rbsNames(rbs.All()), "the failed batch is not served locally")

	require.Error(t, rbs.Update(nil, nil, 9))
	assert.Equal(t, int64(7), mustRBCN(t, rbs), "a failed empty page must not acknowledge the gap")

	durable := persistent.NewRBChangesCollection(db, logging.NewLogger(nil))
	assert.Equal(t, int64(7), durable.ChangeNumber())
	all, err := durable.FetchAll()
	require.NoError(t, err)
	require.Len(t, all, 1)
	assert.Equal(t, "persisted", all[0].Name)

	wrapper.down = false
	require.NoError(t, rbs.Update([]dtos.RuleBasedSegmentDTO{{Name: "missed", ChangeNumber: 9, Status: "ACTIVE"}}, nil, 9))
	assert.Equal(t, int64(9), mustRBCN(t, rbs))
	assert.ElementsMatch(t, []string{"persisted", "missed"}, rbsNames(rbs.All()))

	durable = persistent.NewRBChangesCollection(db, logging.NewLogger(nil))
	assert.Equal(t, int64(9), durable.ChangeNumber(), "the retried page advances the durable cursor")
	all, err = durable.FetchAll()
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"persisted", "missed"}, rbsNames(all))
}

func TestFailedRuleBasedSegmentEmptyPageLogsTheCause(t *testing.T) {
	db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	wrapper := &toggledBoltWrapper{BoltDBWrapper: db}
	logger := &storageReviewLogger{}
	rbs := NewProxyRuleBasedSegmentsStorage(wrapper, logger, false)
	require.NoError(t, rbs.Update([]dtos.RuleBasedSegmentDTO{{Name: "persisted", ChangeNumber: 7, Status: "ACTIVE"}}, nil, 7))

	wrapper.down = true
	err = rbs.Update(nil, nil, 9)
	require.Error(t, err)
	require.Len(t, logger.errors, 1, "the commons caller discards this error, so storage must log it")
	assert.Contains(t, logger.errors[0], "change number 9")
	assert.Contains(t, logger.errors[0], "injected local store failure")
}

type storageReviewLogger struct {
	errors []string
}

func (l *storageReviewLogger) Error(msg ...interface{}) {
	l.errors = append(l.errors, fmt.Sprint(msg...))
}
func (*storageReviewLogger) Warning(...interface{}) {}
func (*storageReviewLogger) Info(...interface{})    {}
func (*storageReviewLogger) Debug(...interface{})   {}
func (*storageReviewLogger) Verbose(...interface{}) {}

func mustCN(t *testing.T, splits *ProxySplitStorageImpl) int64 {
	t.Helper()
	cn, err := splits.ChangeNumber()
	require.NoError(t, err)
	return cn
}

func mustRBCN(t *testing.T, rbs *ProxyRuleBasedSegmentsStorageImpl) int64 {
	t.Helper()
	cn, err := rbs.ChangeNumber()
	require.NoError(t, err)
	return cn
}

func rbsNames(rbs []dtos.RuleBasedSegmentDTO) []string {
	names := make([]string, 0, len(rbs))
	for _, rb := range rbs {
		names = append(names, rb.Name)
	}
	return names
}

type flagRedisCapture struct {
	changeNumbers []int64
}

func (c *flagRedisCapture) PutFlags(_ []dtos.SplitDTO, _ []dtos.SplitDTO, cn int64) {
	c.changeNumbers = append(c.changeNumbers, cn)
}

type rbsRedisCapture struct {
	changeNumbers []int64
}

func (c *rbsRedisCapture) PutRuleBasedSegments(_ []dtos.RuleBasedSegmentDTO, _ []dtos.RuleBasedSegmentDTO, cn int64) {
	c.changeNumbers = append(c.changeNumbers, cn)
}

type restoreTestBoltWrapper struct {
	*persistent.BoltDBWrapper
	committed chan struct{}
	armed     bool
	once      sync.Once
}

func (w *restoreTestBoltWrapper) Update(f func(*bolt.Tx) error) error {
	err := w.BoltDBWrapper.Update(f)
	if err == nil && w.armed {
		w.once.Do(func() { close(w.committed) })
	}
	return err
}

func TestFlagRestoreSerializesInFlightStaleUpdate(t *testing.T) {
	update := func(splits *ProxySplitStorageImpl, stale dtos.SplitDTO) error {
		return splits.UpdateWithError([]dtos.SplitDTO{stale}, nil, 5)
	}
	t.Run("nonempty", func(t *testing.T) {
		testFlagRestoreRejectsStaleUpdate(t, update, false)
	})
	t.Run("restore between durable update and publication", func(t *testing.T) {
		testFlagRestoreRejectsStaleUpdate(t, update, true)
	})
	t.Run("empty page", func(t *testing.T) {
		testFlagRestoreRejectsStaleUpdate(t, func(splits *ProxySplitStorageImpl, _ dtos.SplitDTO) error {
			return splits.UpdateWithError(nil, nil, 5)
		}, false)
	})
	t.Run("candidate", func(t *testing.T) {
		testFlagRestoreRejectsStaleUpdate(t, func(splits *ProxySplitStorageImpl, stale dtos.SplitDTO) error {
			return splits.UpdateCandidate([]dtos.SplitDTO{stale}, nil, 5)
		}, false)
	})
}

func testFlagRestoreRejectsStaleUpdate(
	t *testing.T,
	update func(*ProxySplitStorageImpl, dtos.SplitDTO) error,
	restoreAfterCommit bool,
) {
	t.Helper()
	db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	wrapper := &restoreTestBoltWrapper{BoltDBWrapper: db, committed: make(chan struct{})}
	logger := logging.NewLogger(nil)
	splits := NewProxySplitStorage(wrapper, logger, flagsets.NewFlagSetFilter(nil), false)
	rbs := NewProxyRuleBasedSegmentsStorage(wrapper, logger, false)
	persisted := dtos.SplitDTO{Name: "persisted", ChangeNumber: 4, Status: "ACTIVE"}
	require.NoError(t, splits.UpdateWithError([]dtos.SplitDTO{persisted}, nil, 4))
	redis := &flagRedisCapture{}
	splits.WithRedisWriter(redis)
	stale := dtos.SplitDTO{Name: "stale", ChangeNumber: 5, Status: "ACTIVE"}

	if restoreAfterCommit {
		wrapper.armed = true
		updateResult := make(chan error, 1)
		restoreErr := func() error {
			splits.mtx.Lock()
			defer splits.mtx.Unlock()
			go func() { updateResult <- update(splits, stale) }()
			select {
			case <-wrapper.committed:
			case err := <-updateResult:
				t.Fatalf("stale update finished before the restore: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for the stale update to commit")
			}
			return persistent.ApplyRestoreCursors(splits.db, rbs.db, nil, 10, 11, nil)
		}()
		updateErr := <-updateResult
		require.NoError(t, restoreErr)
		require.NoError(t, updateErr)
	} else {
		require.NoError(t, persistent.ApplyRestoreCursors(splits.db, rbs.db, nil, 10, 11, nil))
		require.NoError(t, update(splits, stale))
	}

	durable := persistent.NewSplitChangesCollection(db, logger)
	assert.Equal(t, int64(10), durable.ChangeNumber(), "stale update must not regress the restored durable cursor")
	all, err := durable.FetchAll()
	require.NoError(t, err)
	if !restoreAfterCommit {
		assert.Equal(t, []string{"persisted"}, splitNames(all), "stale update must not change durable entities")
	}
	assert.Equal(t, int64(4), mustCN(t, splits), "stale update must not publish the restored proxy snapshot")
	assert.Equal(t, []string{"persisted"}, splitNames(splits.All()), "stale update must not change served entities")
	changes, err := splits.ChangesSince(4, nil)
	require.NoError(t, err)
	assert.Empty(t, changes.Splits, "stale update must not enter served history")
	assert.Empty(t, redis.changeNumbers, "stale update must not enqueue Redis state")
}

func TestRBSRestoreSerializesInFlightStaleUpdate(t *testing.T) {
	update := func(rbs *ProxyRuleBasedSegmentsStorageImpl, stale dtos.RuleBasedSegmentDTO) error {
		return rbs.UpdateWithoutLogging([]dtos.RuleBasedSegmentDTO{stale}, nil, 5)
	}
	t.Run("nonempty", func(t *testing.T) {
		testRBSRestoreRejectsStaleUpdate(t, update, false)
	})
	t.Run("restore between durable update and publication", func(t *testing.T) {
		testRBSRestoreRejectsStaleUpdate(t, update, true)
	})
	t.Run("empty page", func(t *testing.T) {
		testRBSRestoreRejectsStaleUpdate(t, func(rbs *ProxyRuleBasedSegmentsStorageImpl, _ dtos.RuleBasedSegmentDTO) error {
			return rbs.UpdateWithoutLogging(nil, nil, 5)
		}, false)
	})
}

func testRBSRestoreRejectsStaleUpdate(
	t *testing.T,
	update func(*ProxyRuleBasedSegmentsStorageImpl, dtos.RuleBasedSegmentDTO) error,
	restoreAfterCommit bool,
) {
	t.Helper()
	db, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	wrapper := &restoreTestBoltWrapper{BoltDBWrapper: db, committed: make(chan struct{})}
	logger := logging.NewLogger(nil)
	splits := NewProxySplitStorage(wrapper, logger, flagsets.NewFlagSetFilter(nil), false)
	rbs := NewProxyRuleBasedSegmentsStorage(wrapper, logger, false)
	persisted := dtos.RuleBasedSegmentDTO{Name: "persisted", ChangeNumber: 4, Status: "ACTIVE"}
	require.NoError(t, rbs.UpdateWithoutLogging([]dtos.RuleBasedSegmentDTO{persisted}, nil, 4))
	redis := &rbsRedisCapture{}
	rbs.WithRedisWriter(redis)
	stale := dtos.RuleBasedSegmentDTO{Name: "stale", ChangeNumber: 5, Status: "ACTIVE"}

	if restoreAfterCommit {
		wrapper.armed = true
		updateResult := make(chan error, 1)
		restoreErr := func() error {
			rbs.mtx.Lock()
			defer rbs.mtx.Unlock()
			go func() { updateResult <- update(rbs, stale) }()
			select {
			case <-wrapper.committed:
			case err := <-updateResult:
				t.Fatalf("stale update finished before the restore: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for the stale update to commit")
			}
			return persistent.ApplyRestoreCursors(splits.db, rbs.db, nil, 10, 11, nil)
		}()
		updateErr := <-updateResult
		require.NoError(t, restoreErr)
		require.NoError(t, updateErr)
	} else {
		require.NoError(t, persistent.ApplyRestoreCursors(splits.db, rbs.db, nil, 10, 11, nil))
		require.NoError(t, update(rbs, stale))
	}

	durable := persistent.NewRBChangesCollection(db, logger)
	assert.Equal(t, int64(11), durable.ChangeNumber(), "stale update must not regress the restored durable cursor")
	all, err := durable.FetchAll()
	require.NoError(t, err)
	if !restoreAfterCommit {
		assert.Equal(t, []string{"persisted"}, rbsNames(all), "stale update must not change durable entities")
	}
	assert.Equal(t, int64(4), mustRBCN(t, rbs), "stale update must not publish the restored proxy snapshot")
	assert.Equal(t, []string{"persisted"}, rbsNames(rbs.All()), "stale update must not change served entities")
	changes, err := rbs.ChangesSince(4)
	require.NoError(t, err)
	assert.Empty(t, changes.RuleBasedSegments, "stale update must not enter served history")
	assert.Empty(t, redis.changeNumbers, "stale update must not enqueue Redis state")
}
