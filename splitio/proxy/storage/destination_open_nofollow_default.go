//go:build !darwin && !linux

package storage

import "os"

// openDestinationFile verifies that the opened handle still matches the destination directory entry.
func openDestinationFile(path string, flag int, perm os.FileMode) (*os.File, error) {
	return openDestinationFileWithRecheck(path, flag, perm)
}
