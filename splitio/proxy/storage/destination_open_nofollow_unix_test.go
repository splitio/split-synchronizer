//go:build darwin || linux

package storage

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDestinationOpenRecheckRejectsFIFOBeforeOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cell.db")
	require.NoError(t, syscall.Mkfifo(path, 0o600))

	file, err := openDestinationFileWithRecheck(path, os.O_RDWR|syscall.O_NONBLOCK, 0)
	if err == nil {
		require.NoError(t, file.Close())
	}
	require.Error(t, err)
	assert.ErrorContains(t, err, "before open")
}
