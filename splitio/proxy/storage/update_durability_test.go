package storage

import (
	"errors"
	"fmt"
	"testing"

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
