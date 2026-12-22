package tasks

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAcquireDecodeRejectsCancelledContext(t *testing.T) {
	admission, err := NewProcessSubmissionAdmission(ProcessSubmissionLimits{
		Decode: 1, Staging: 1, QueueItems: 1, QueueBytes: 1,
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	release, err := admission.AcquireDecode(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, release)

	release, err = admission.AcquireDecode(context.Background())
	require.NoError(t, err, "cancelled acquisition must not consume a decode slot")
	release()
}
