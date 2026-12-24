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

func TestProcessSubmissionAdmissionStagingAndQueueBounds(t *testing.T) {
	admission, err := NewProcessSubmissionAdmission(ProcessSubmissionLimits{
		Decode: 1, Staging: 1, QueueItems: 1, QueueBytes: 2,
	})
	require.NoError(t, err)

	release, err := admission.AcquireStaging(context.Background())
	require.NoError(t, err)
	_, err = admission.AcquireStaging(context.Background())
	require.ErrorIs(t, err, ErrProcessSubmissionOverloaded)
	release()
	release()
	release, err = admission.AcquireStaging(context.Background())
	require.NoError(t, err, "release must be idempotent and return the staging slot")
	release()

	reservation, err := admission.reserveQueue(1, 2)
	require.NoError(t, err)
	_, err = admission.reserveQueue(1, 1)
	require.ErrorIs(t, err, ErrQueueFull)
	reservation.release()
	reservation.release()
	items, bytes := admission.QueueUsage()
	require.Zero(t, items)
	require.Zero(t, bytes)
}
