package proxy

import (
	"errors"
	"fmt"

	"github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
)

// ErrUnknownCellReference reports that a reference is not an exact registered
// opaque cell reference. There is no empty, first-cell, alias, upstream-key or
// other-cell fallback.
var ErrUnknownCellReference = errors.New("cell registry: unknown cell reference")

// CellEntry is the immutable identity of one registered cell. It carries the
// exact validated persistence paths and never the upstream API key.
type CellEntry struct {
	reference     string
	environmentID string
	boltPath      string
	snapshotPath  string
}

// Reference returns the opaque registry key.
func (e *CellEntry) Reference() string { return e.reference }

// EnvironmentID returns the configured environment identity.
func (e *CellEntry) EnvironmentID() string { return e.environmentID }

// BoltPath returns the exact validated Bolt path of this cell.
func (e *CellEntry) BoltPath() string { return e.boltPath }

// SnapshotPath returns the optional exact snapshot path, empty when unset.
func (e *CellEntry) SnapshotPath() string { return e.snapshotPath }

// String names the cell for diagnostics without any credential.
func (e *CellEntry) String() string {
	return fmt.Sprintf("cell %q (environment %q)", e.reference, e.environmentID)
}

// CellRegistry maps exact opaque references to immutable cell entries. It is
// read-only after construction and safe for concurrent use.
type CellRegistry struct {
	order   []string
	entries map[string]*CellEntry
}

// NewCellRegistry builds a registry from validated cell configuration. It
// rejects an empty set, invalid or padded references, the reserved legacy
// reference and duplicates before any entry exists. Errors never include
// credentials. Path aliasing is validated upstream by conf.ValidateMultiEnvironment.
func NewCellRegistry(cells []conf.CellConfig) (*CellRegistry, error) {
	if len(cells) == 0 {
		return nil, errors.New("cell registry: at least one cell is required")
	}
	registry := &CellRegistry{
		order:   make([]string, 0, len(cells)),
		entries: make(map[string]*CellEntry, len(cells)),
	}
	for i, cell := range cells {
		if conf.IsReservedCellReference(cell.Reference) {
			return nil, fmt.Errorf("cell registry: cell %d uses the reserved reference %q", i, conf.LegacyCellReference)
		}
		if !conf.ValidCellReference(cell.Reference) {
			return nil, fmt.Errorf("cell registry: cell %d has an invalid reference", i)
		}
		if _, exists := registry.entries[cell.Reference]; exists {
			return nil, fmt.Errorf("cell registry: duplicate reference %q", cell.Reference)
		}
		registry.entries[cell.Reference] = &CellEntry{
			reference:     cell.Reference,
			environmentID: cell.EnvironmentID,
			boltPath:      cell.BoltPath,
			snapshotPath:  cell.SnapshotPath,
		}
		registry.order = append(registry.order, cell.Reference)
	}
	return registry, nil
}

// Resolve returns the entry registered under exactly reference, or
// ErrUnknownCellReference.
func (r *CellRegistry) Resolve(reference string) (*CellEntry, error) {
	entry, ok := r.entries[reference]
	if !ok {
		return nil, ErrUnknownCellReference
	}
	return entry, nil
}

// Len returns the number of registered cells.
func (r *CellRegistry) Len() int { return len(r.entries) }

// References returns the registered references in configured order.
func (r *CellRegistry) References() []string {
	return append([]string(nil), r.order...)
}
