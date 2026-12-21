//go:build !darwin && !linux

package storage

import "os"

// openDestinationFile retains the resolved-parent and Lstat checks outside the Linux and macOS implementations.
func openDestinationFile(path string, flag int, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(path, flag, perm)
}
