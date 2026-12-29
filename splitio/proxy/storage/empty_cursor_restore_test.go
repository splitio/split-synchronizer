package storage

import (
	"testing"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/flagsets"
	"github.com/splitio/go-toolkit/v5/logging"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEffectiveFlagCursorKeepsStoredCursorWithoutEntities(t *testing.T) {
	assert.Equal(t, int64(-1), EffectiveFlagCursor(-1, false, nil))
	assert.Equal(t, int64(-1), EffectiveFlagCursor(-1, true, []dtos.SplitDTO{{ChangeNumber: 9}}))
	assert.Equal(t, int64(9), EffectiveFlagCursor(-1, false, []dtos.SplitDTO{{ChangeNumber: 9}}))
	assert.Equal(t, int64(0), EffectiveFlagCursor(-1, false, []dtos.SplitDTO{{ChangeNumber: 0}}))
}

func TestLegacyRestoreKeepsMinusOneCursorWhenEmpty(t *testing.T) {
	logger := logging.NewLogger(nil)

	flagsDB, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = flagsDB.Discard() })
	require.NoError(t, persistent.NewSplitChangesCollection(flagsDB, logger).UpdateWithError(nil, nil, -1))
	flags := NewProxySplitStorage(flagsDB, logger, flagsets.NewFlagSetFilter(nil), true)
	flagsCN, err := flags.ChangeNumber()
	require.NoError(t, err)
	assert.Equal(t, int64(-1), flagsCN)

	rulesDB, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rulesDB.Discard() })
	require.NoError(t, persistent.NewRBChangesCollection(rulesDB, logger).UpdateWithError(nil, nil, -1))
	rules := NewProxyRuleBasedSegmentsStorage(rulesDB, logger, true)
	rulesCN, err := rules.ChangeNumber()
	require.NoError(t, err)
	assert.Equal(t, int64(-1), rulesCN)
}
