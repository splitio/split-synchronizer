package persistent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateUniqueCellPaths(t *testing.T) {
	dir, err := os.MkdirTemp(mustWorkingDirectory(t), ".cell-paths-")
	if err != nil {
		t.Fatalf("create temporary path directory: %v", err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Errorf("remove temporary path directory: %v", err)
		}
	})
	existing := filepath.Join(dir, "existing.db")
	initialDB, err := NewBoltWrapper(existing, nil)
	if err != nil {
		t.Fatalf("create existing db: %v", err)
	}
	if err = initialDB.Discard(); err != nil {
		t.Fatalf("close existing db: %v", err)
	}
	relative, err := filepath.Rel(mustWorkingDirectory(t), existing)
	if err != nil {
		t.Fatal(err)
	}
	symlink := filepath.Join(dir, "symlink.db")
	checkLinkSetup(t, os.Symlink(existing, symlink), "symlink")
	hardlink := filepath.Join(dir, "hardlink.db")
	checkLinkSetup(t, os.Link(existing, hardlink), "hardlink")
	missing := filepath.Join(dir, "missing.db")
	dangling := filepath.Join(dir, "dangling.db")
	checkLinkSetup(t, os.Symlink(missing, dangling), "dangling symlink")

	tests := []struct {
		name    string
		paths   map[string]string
		wantErr string
	}{
		{name: "duplicate", paths: map[string]string{"a": existing, "b": existing}, wantErr: "alias the same database"},
		{name: "relative absolute", paths: map[string]string{"a": existing, "b": relative}, wantErr: "alias the same database"},
		{name: "cleaned", paths: map[string]string{"a": existing, "b": dir + string(filepath.Separator) + "." + string(filepath.Separator) + "existing.db"}, wantErr: "alias the same database"},
		{name: "symlink", paths: map[string]string{"a": existing, "b": symlink}, wantErr: "alias the same database"},
		{name: "hardlink", paths: map[string]string{"a": existing, "b": hardlink}, wantErr: "alias the same database"},
		{name: "nonexistent target alias", paths: map[string]string{"a": missing, "b": dir + string(filepath.Separator) + string(filepath.Separator) + "missing.db"}, wantErr: "alias the same database"},
		{name: "dangling symlink", paths: map[string]string{"a": dangling}, wantErr: "unresolved database symlink"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := ValidateUniqueCellPaths(test.paths); err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("path validation error = %v, want substring %q", err, test.wantErr)
			}
		})
	}

	other := filepath.Join(dir, "other.db")
	if err := ValidateUniqueCellPaths(map[string]string{"a": missing, "b": other}); err != nil {
		t.Fatalf("independent paths were rejected: %v", err)
	}
	resolvedDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{missing, other} {
		canonical, err := canonicalBoltPath(path)
		if err != nil {
			t.Fatalf("canonicalBoltPath(%q) error = %v", path, err)
		}
		want := filepath.Join(resolvedDir, filepath.Base(path))
		if canonical != want {
			t.Fatalf("canonicalBoltPath(%q) = %q, want %q", path, canonical, want)
		}
	}

	db, err := NewBoltWrapper(existing, nil)
	if err != nil {
		t.Fatalf("open existing db: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Discard(); err != nil {
			t.Errorf("close existing db: %v", err)
		}
	})
	if err = ValidateUniqueCellPaths(map[string]string{"new": missing, "open": existing}); !errors.Is(err, ErrBoltPathInUse) {
		t.Fatalf("open path error = %v, want ErrBoltPathInUse", err)
	}
}

func checkLinkSetup(t *testing.T, err error, kind string) {
	t.Helper()
	if err == nil {
		return
	}
	if errors.Is(err, os.ErrPermission) || errors.Is(err, errors.ErrUnsupported) {
		t.Skipf("%s setup is not permitted or supported on this filesystem: %v", kind, err)
	}
	t.Fatalf("create %s: %v", kind, err)
}

func mustWorkingDirectory(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestValidateUniqueCellPathsRejectsInvalidPathsAndOpenAliases(t *testing.T) {
	dir := t.TempDir()

	t.Run("directory is rejected", func(t *testing.T) {
		if err := ValidateUniqueCellPaths(map[string]string{"a": dir}); err == nil || !strings.Contains(err.Error(), "database path is a directory") {
			t.Fatalf("directory path error = %v", err)
		}
	})

	rejected := map[string]struct {
		path string
		want string
	}{
		"dot-dot segment":      {path: filepath.Join(dir, "a") + string(filepath.Separator) + ".." + string(filepath.Separator) + "x.db", want: `must not contain ".." segments`},
		"terminal dot segment": {path: filepath.Join(dir, "dotted-missing.db") + string(filepath.Separator) + ".", want: `must not end in a "." segment`},
		"trailing separator":   {path: filepath.Join(dir, "new") + "/", want: "not end in a separator"},
		"empty path":           {path: "", want: "requires a durable database path"},
		"in-memory path":       {path: BoltInMemoryMode, want: "requires a durable database path"},
	}
	for name, c := range rejected {
		t.Run(name, func(t *testing.T) {
			if err := ValidateUniqueCellPaths(map[string]string{"a": c.path}); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error = %v, want it to contain %q", err, c.want)
			}
		})
	}

	t.Run("empty cell name", func(t *testing.T) {
		if err := ValidateUniqueCellPaths(map[string]string{"": filepath.Join(dir, "x.db")}); err == nil || !strings.Contains(err.Error(), "requires a durable database path") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("non-regular file is rejected", func(t *testing.T) {
		if _, err := os.Stat(os.DevNull); err != nil {
			t.Skip("no null device")
		}
		if err := ValidateUniqueCellPaths(map[string]string{"a": os.DevNull}); err == nil || !strings.Contains(err.Error(), "database path is not a regular file") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("path beneath a regular file cannot be inspected", func(t *testing.T) {
		parent := filepath.Join(dir, "regular-file")
		if err := os.WriteFile(parent, []byte("not a directory"), 0600); err != nil {
			t.Fatalf("create regular file: %v", err)
		}
		path := parent + string(filepath.Separator) + "child.db"
		if err := ValidateUniqueCellPaths(map[string]string{"a": path}); err == nil || !strings.Contains(err.Error(), "database path cannot be inspected") {
			t.Fatalf("error = %v, want database path inspection failure", err)
		}
	})

	t.Run("nonexistent parent is rejected", func(t *testing.T) {
		path := filepath.Join(dir, "no", "such", "x.db")
		if err := ValidateUniqueCellPaths(map[string]string{"a": path}); err == nil || !strings.Contains(err.Error(), "resolving database parent") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("alias of an open database wraps ErrBoltPathInUse", func(t *testing.T) {
		open := filepath.Join(dir, "open.db")
		db, err := NewBoltWrapper(open, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := db.Discard(); err != nil {
				t.Errorf("close open db: %v", err)
			}
		})
		hardlink := filepath.Join(dir, "open-hardlink.db")
		checkLinkSetup(t, os.Link(open, hardlink), "open-database hardlink")
		if err := ValidateUniqueCellPaths(map[string]string{"a": hardlink}); !errors.Is(err, ErrBoltPathInUse) {
			t.Fatalf("open alias error = %v, want ErrBoltPathInUse", err)
		}
		if err := ValidateUniqueCellPaths(map[string]string{"a": open}); !errors.Is(err, ErrBoltPathInUse) {
			t.Fatalf("open path error = %v, want ErrBoltPathInUse", err)
		}
	})
}
