package proxy

import (
	"errors"
	"strings"
	"testing"

	"github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
)

func testCells() []conf.CellConfig {
	return []conf.CellConfig{
		{Reference: "cell-a", EnvironmentID: "environment-a", UpstreamAPIKey: "upstream-a", BoltPath: "a.db", SnapshotPath: "a.snapshot"},
		{Reference: "cell-b", EnvironmentID: "environment-b", UpstreamAPIKey: "upstream-b", BoltPath: "b.db"},
	}
}

func TestCellRegistryRequiresExactReference(t *testing.T) {
	registry, err := NewCellRegistry(testCells())
	if err != nil {
		t.Fatalf("NewCellRegistry returned an error: %v", err)
	}
	if registry.Len() != 2 {
		t.Fatalf("Len = %d, want 2", registry.Len())
	}

	for _, reference := range []string{
		"",              // empty: no first-cell fallback
		" cell-a",       // padded
		"cell-a ",       // padded
		"CELL-A",        // case alias
		"./cell-a",      // path-shaped alias
		"environment-a", // environment id alias
		"upstream-a",    // upstream key
		"a.db",          // bolt path
		"legacy",        // reserved adapter reference
		"cell-c",        // unknown cell
	} {
		entry, lookupErr := registry.Resolve(reference)
		if entry != nil || !errors.Is(lookupErr, ErrUnknownCellReference) {
			t.Fatalf("Resolve(%q) = %v, %v; want ErrUnknownCellReference", reference, entry, lookupErr)
		}
	}

	a, err := registry.Resolve("cell-a")
	if err != nil || a.Reference() != "cell-a" || a.EnvironmentID() != "environment-a" || a.BoltPath() != "a.db" || a.SnapshotPath() != "a.snapshot" {
		t.Fatalf("exact reference did not resolve its own cell: %+v %v", a, err)
	}
	b, err := registry.Resolve("cell-b")
	if err != nil || b == a || b.BoltPath() != "b.db" || b.SnapshotPath() != "" {
		t.Fatalf("second cell resolved wrongly (no shared-path fallback): %+v %v", b, err)
	}
	again, err := registry.Resolve("cell-a")
	if err != nil || again != a {
		t.Fatalf("repeated resolve must return the same cell entry: entry=%p want=%p err=%v", again, a, err)
	}
}

func TestCellRegistryRejectsInvalidSetsBeforeConstruction(t *testing.T) {
	duplicate := testCells()
	duplicate[1].Reference = "cell-a"
	padded := testCells()
	padded[0].Reference = "cell-a "
	reserved := testCells()
	reserved[0].Reference = "Legacy"
	empty := testCells()
	empty[0].Reference = ""

	for name, tc := range map[string]struct {
		cells []conf.CellConfig
		want  string
	}{
		"no cells":  {cells: nil, want: "at least one cell"},
		"duplicate": {cells: duplicate, want: "duplicate"},
		"padded":    {cells: padded, want: "invalid"},
		"reserved":  {cells: reserved, want: "reserved"},
		"empty":     {cells: empty, want: "invalid"},
	} {
		t.Run(name, func(t *testing.T) {
			registry, err := NewCellRegistry(tc.cells)
			if registry != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("NewCellRegistry = %v, %v; want error containing %q", registry, err, tc.want)
			}
			for _, cell := range tc.cells {
				if cell.UpstreamAPIKey != "" && strings.Contains(err.Error(), cell.UpstreamAPIKey) {
					t.Fatalf("error leaks an upstream key: %v", err)
				}
			}
		})
	}
}

func TestCellRegistryEntriesAreIndependentAndMasked(t *testing.T) {
	cells := testCells()
	registry, err := NewCellRegistry(cells)
	if err != nil {
		t.Fatalf("NewCellRegistry: %v", err)
	}
	cells[0].Reference = "mutated"
	cells[0].BoltPath = "mutated.db"
	entry, err := registry.Resolve("cell-a")
	if err != nil || entry.BoltPath() != "a.db" {
		t.Fatalf("registry aliased caller config: %v %v", entry, err)
	}
	if text := entry.String(); strings.Contains(text, "upstream-a") || !strings.Contains(text, "cell-a") {
		t.Fatalf("String() = %q must name the cell and never the upstream key", text)
	}
	if refs := registry.References(); len(refs) != 2 || refs[0] != "cell-a" || refs[1] != "cell-b" {
		t.Fatalf("References = %v, want configured order", refs)
	}
}
