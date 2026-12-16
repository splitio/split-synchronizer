package redisstate

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReaderSkipsSegmentWithAboveCursorScores(t *testing.T) {
	s := newRdFixture(t)
	s.seedValid()
	k := s.keys
	s.scores(k.SegmentActive("s1"), map[string]int64{"partial-new-chunk": 31})

	state, segs, err := rdRead(context.Background(), s.reader())
	require.NoError(t, err)
	assert.Equal(t, BootValid, state.Status)
	assert.Contains(t, state.SkippedSegments, "s1")
	assert.NotContains(t, state.SegmentCursors, "s1")
	assert.Contains(t, state.SegmentCursors, "s2")
	for _, seg := range segs {
		assert.NotEqual(t, "s1", seg.Name)
		assert.NotContains(t, seg.Active, "partial-new-chunk")
	}
}
