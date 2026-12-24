package persistent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type identifiedPath struct {
	cell string
	path string
	info os.FileInfo
}

func identifyCellPath(cell, path string) (identifiedPath, error) {
	if cell == "" || path == "" || path == BoltInMemoryMode {
		return identifiedPath{}, fmt.Errorf("cell path %q requires a durable database path", cell)
	}
	if strings.HasSuffix(path, "/") || strings.HasSuffix(path, string(filepath.Separator)) {
		return identifiedPath{}, fmt.Errorf("cell path %q database path must name a file, not end in a separator", cell)
	}
	segments := strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == filepath.Separator })
	for i, segment := range segments {
		if segment == ".." {
			return identifiedPath{}, fmt.Errorf("cell path %q database path must not contain \"..\" segments", cell)
		}
		if i == len(segments)-1 && segment == "." {
			return identifiedPath{}, fmt.Errorf("cell path %q database path must not end in a \".\" segment", cell)
		}
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		if _, err = filepath.EvalSymlinks(path); err != nil {
			return identifiedPath{}, fmt.Errorf("cell path %q has an unresolved database symlink: %w", cell, err)
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return identifiedPath{}, fmt.Errorf("cell path %q database path cannot be inspected: %w", cell, err)
	}
	resolved, err := canonicalBoltPath(path)
	if err != nil {
		return identifiedPath{}, fmt.Errorf("cell path %q database path: %w", cell, err)
	}
	info, err := os.Stat(resolved)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return identifiedPath{}, fmt.Errorf("cell path %q database identity: %w", cell, err)
	}
	if err == nil {
		if info.IsDir() {
			return identifiedPath{}, fmt.Errorf("cell path %q database path is a directory", cell)
		}
		if !info.Mode().IsRegular() {
			return identifiedPath{}, fmt.Errorf("cell path %q database path is not a regular file", cell)
		}
		return identifiedPath{cell: cell, path: resolved, info: info}, nil
	}
	return identifiedPath{cell: cell, path: resolved}, nil
}

// ValidateUniqueCellPaths canonicalizes durable cell paths for comparison and rejects aliases and paths already open in this process.
// Validation is advisory: files can change after it, so the Bolt open path remains the final authority.
func ValidateUniqueCellPaths(paths map[string]string) error {
	identified := make([]identifiedPath, 0, len(paths))
	cells := make([]string, 0, len(paths))
	for cell := range paths {
		cells = append(cells, cell)
	}
	sort.Strings(cells)
	for _, cell := range cells {
		identifiedCell, err := identifyCellPath(cell, paths[cell])
		if err != nil {
			return err
		}
		identified = append(identified, identifiedCell)
	}

	openBoltPaths.Lock()
	defer openBoltPaths.Unlock()
	for i, candidate := range identified {
		for j := 0; j < i; j++ {
			other := identified[j]
			if candidate.path == other.path || (candidate.info != nil && other.info != nil && os.SameFile(candidate.info, other.info)) {
				return fmt.Errorf("cell paths %q and %q alias the same database", other.cell, candidate.cell)
			}
		}
		if registration, ok := openBoltPaths.byPath[candidate.path]; ok && registration.owner != nil {
			return fmt.Errorf("cell path %q: %w", candidate.cell, ErrBoltPathInUse)
		}
		if candidate.info != nil {
			for _, registration := range openBoltPaths.byPath {
				if registration.owner != nil && registration.info != nil && os.SameFile(candidate.info, registration.info) {
					return fmt.Errorf("cell path %q aliases an open database: %w", candidate.cell, ErrBoltPathInUse)
				}
			}
		}
	}
	return nil
}
