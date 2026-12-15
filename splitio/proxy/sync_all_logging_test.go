package proxy

import (
	"errors"
	"testing"

	synchronizermocks "github.com/splitio/go-split-commons/v10/synchronizer/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSyncAllLeavesInitialFailureToManager(t *testing.T) {
	expected := errors.New("injected startup failure")
	base := &synchronizermocks.MockSynchronizer{SyncAllCall: func() error { return expected }}
	logger := &startTestLogger{}
	synchronizer := &reconciliationLoggingSynchronizer{Synchronizer: base, logger: logger}

	require.ErrorIs(t, synchronizer.SyncAll(), expected)
	assert.Empty(t, logger.msgs, "ManagerImpl.Start owns the initial failure log")
	require.ErrorIs(t, synchronizer.SyncAll(), expected)
	assert.Empty(t, logger.msgs, "startup retries stay with ManagerImpl.Start until one SyncAll succeeds")
}

func TestSyncAllLogsOnlyReconciliationFailures(t *testing.T) {
	expected := errors.New("injected sync failure")
	calls := 0
	base := &synchronizermocks.MockSynchronizer{SyncAllCall: func() error {
		calls++
		if calls == 1 {
			return nil
		}
		return expected
	}}
	logger := &startTestLogger{}
	synchronizer := &reconciliationLoggingSynchronizer{Synchronizer: base, logger: logger}

	require.NoError(t, synchronizer.SyncAll())
	assert.Empty(t, logger.msgs, "the initial startup call does not need reconciliation logging")
	require.ErrorIs(t, synchronizer.SyncAll(), expected)
	require.Len(t, logger.msgs, 1)
	assert.Contains(t, logger.msgs[0], "syncAll reconciliation")
	assert.Contains(t, logger.msgs[0], expected.Error())
}
