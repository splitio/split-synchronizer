package caching

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
)

// ErrTooManyInsertions reports that the request-owned pending-insertion bound is full.
var ErrTooManyInsertions = errors.New("generation cache: too many pending insertions")

// ErrInsertionsPending reports that pruning would race request-owned insertions.
var ErrInsertionsPending = errors.New("generation cache: insertions pending")

// GenerationIdentity identifies one complete immutable cell generation and revision.
type GenerationIdentity struct {
	// Cell is the exact resolved cell reference.
	Cell string
	// Incarnation distinguishes independent incarnations of the cell.
	Incarnation string
	// Generation is the immutable generation number.
	Generation uint64
	// Revision orders publications within one generation.
	Revision uint64
	// Spec is the flag representation specification.
	Spec string
}

// RequestIdentity contains the handler-equivalent request attributes that affect a response.
type RequestIdentity struct {
	// Route is the registered handler route.
	Route string
	// Path is the concrete request path.
	Path string
	// Query contains the request query values before canonicalization.
	Query url.Values
	// Selection is the effective flag-set selection.
	Selection []string
	// Representation identifies the handler's concrete response representation.
	Representation string
	// Encoding is the requested final response encoding.
	Encoding string
}

// GenerationKey is the complete cache and flight identity for one final encoded response.
type GenerationKey struct {
	GenerationIdentity
	// Route is the registered handler route.
	Route string
	// Path is the concrete request path.
	Path string
	// Query is the canonical encoded query identity.
	Query string
	// Selection is the canonical effective flag-set selection.
	Selection string
	// Representation identifies the concrete response representation.
	Representation string
	// Encoding is the normalized final response encoding.
	Encoding string
}

// CursorBounds contains every complete upper cursor bound for a generation.
type CursorBounds map[string]int64

// Equal reports whether two complete cursor-bound sets are equivalent.
func (b CursorBounds) Equal(other CursorBounds) bool {
	if len(b) != len(other) {
		return false
	}
	for name, cursor := range b {
		value, ok := other[name]
		if !ok || value != cursor {
			return false
		}
	}
	return true
}

func cloneCursorBounds(bounds CursorBounds) CursorBounds {
	if bounds == nil {
		return nil
	}
	cloned := make(CursorBounds, len(bounds))
	for name, cursor := range bounds {
		cloned[name] = cursor
	}
	return cloned
}

// GenerationResponse is an immutable candidate final response. Successful insertion also requires
// Equivalent and Published, and excludes Negative and Reset responses.
type GenerationResponse struct {
	// Key is the complete cache and flight identity.
	Key GenerationKey
	// UpperCursors contains the complete generation cursor bounds.
	UpperCursors CursorBounds
	// StatusCode is the final HTTP status.
	StatusCode int
	// Header is the final response header owned by the response.
	Header http.Header
	// Body is the final encoded response body owned by the response.
	Body []byte
	// Successful marks an eligible successful result.
	Successful bool
	// Negative marks a negative SDK result that must not be retained as success.
	Negative bool
	// Equivalent confirms equality with the pinned generation and request identity.
	Equivalent bool
	// Published confirms that the generation was published before insertion.
	Published bool
	// Reset marks an SDK reset signal rather than a cacheable payload.
	Reset bool
	// Flushed records whether the final response requires an explicit flush.
	Flushed bool
}

// Clone returns a response with no mutable slices or maps shared with the receiver.
func (r GenerationResponse) Clone() GenerationResponse {
	cloned := r
	cloned.UpperCursors = cloneCursorBounds(r.UpperCursors)
	cloned.Header = r.Header.Clone()
	cloned.Body = append([]byte(nil), r.Body...)
	return cloned
}

// RetainedGenerationResponseSize accounts for every variable-length value retained by a cache entry.
func RetainedGenerationResponseSize(response GenerationResponse) int64 {
	size := int64(len(response.Body))
	for _, value := range []string{
		response.Key.Cell,
		response.Key.Incarnation,
		response.Key.Spec,
		response.Key.Route,
		response.Key.Path,
		response.Key.Query,
		response.Key.Selection,
		response.Key.Representation,
		response.Key.Encoding,
	} {
		size += int64(len(value))
	}
	for name, values := range response.Header {
		size += int64(len(name))
		for _, value := range values {
			size += int64(len(value))
		}
	}
	for name := range response.UpperCursors {
		size += int64(len(name))
	}
	return size
}

// NewGenerationKey validates and canonicalizes handler-equivalent request inputs.
func NewGenerationKey(identity GenerationIdentity, request RequestIdentity) (GenerationKey, error) {
	if identity.Cell == "" || identity.Incarnation == "" || identity.Spec == "" {
		return GenerationKey{}, errors.New("generation cache: incomplete generation identity")
	}
	if request.Route == "" || request.Path == "" || request.Representation == "" {
		return GenerationKey{}, errors.New("generation cache: incomplete request identity")
	}
	encoding := strings.ToLower(strings.TrimSpace(request.Encoding))
	if encoding == "" {
		encoding = "identity"
	}
	if encoding != "identity" && encoding != "gzip" {
		return GenerationKey{}, fmt.Errorf("generation cache: unsupported final encoding %q", encoding)
	}

	query := make(url.Values, len(request.Query))
	for name, values := range request.Query {
		if name == "" || len(values) == 0 {
			return GenerationKey{}, errors.New("generation cache: empty query name or value list")
		}
		query[name] = append([]string(nil), values...)
	}
	for _, name := range []string{"since", "rbSince", "s", "sets"} {
		if len(query[name]) > 1 {
			return GenerationKey{}, fmt.Errorf("generation cache: duplicate scalar query %q", name)
		}
	}

	querySelection, err := canonicalFlagSets(query["sets"])
	if err != nil {
		return GenerationKey{}, err
	}
	selection, err := canonicalFlagSets(request.Selection)
	if err != nil {
		return GenerationKey{}, err
	}
	if querySelection != "" && selection != "" && querySelection != selection {
		return GenerationKey{}, errors.New("generation cache: query and effective flag-set selection differ")
	}
	if selection == "" {
		selection = querySelection
	}
	if querySelection != "" {
		query.Set("sets", selection)
	}
	for name, values := range query {
		if name == "sets" {
			continue
		}
		sort.Strings(values)
		query[name] = values
	}

	return GenerationKey{
		GenerationIdentity: identity,
		Route:              request.Route,
		Path:               request.Path,
		Query:              query.Encode(),
		Selection:          selection,
		Representation:     request.Representation,
		Encoding:           encoding,
	}, nil
}

func canonicalFlagSets(values []string) (string, error) {
	unique := make(map[string]struct{})
	for _, value := range values {
		for _, set := range strings.Split(value, ",") {
			if set == "" || strings.TrimSpace(set) != set {
				return "", errors.New("generation cache: invalid empty or padded flag set")
			}
			unique[set] = struct{}{}
		}
	}
	sets := make([]string, 0, len(unique))
	for set := range unique {
		sets = append(sets, set)
	}
	sort.Strings(sets)
	return strings.Join(sets, ","), nil
}

// GenerationCacheLimits configures hard process and per-cell retained-response bounds.
type GenerationCacheLimits struct {
	// MaxBytes is the process-wide retained-response byte ceiling.
	MaxBytes int64
	// MaxCellBytes is the retained-response byte ceiling for each cell.
	MaxCellBytes int64
	// ReservedCellBytes is the per-cell share protected from cross-cell eviction.
	ReservedCellBytes int64
	// MaxEntries is the process-wide retained-entry and pending-insertion ceiling.
	MaxEntries int
}

// GenerationCacheStats is a point-in-time copy of retained and pending cache usage.
type GenerationCacheStats struct {
	// Bytes is the process-wide retained-response byte total.
	Bytes int64
	// Entries is the number of retained responses.
	Entries int
	// Pending is the number of request-owned pending insertions.
	Pending int
	// CellBytes contains each cell's retained-response byte total.
	CellBytes map[string]int64
}

type cellIncarnation struct {
	cell        string
	incarnation string
}

type generationEntry struct {
	key      GenerationKey
	response GenerationResponse
	sequence uint64
}

// GenerationCache is a synchronous, controller-owned generation cache. It starts no goroutines.
type GenerationCache struct {
	mu       sync.Mutex
	limits   GenerationCacheLimits
	entries  map[GenerationKey]*generationEntry
	fences   map[cellIncarnation]GenerationIdentity
	bytes    int64
	cellByte map[string]int64
	sequence uint64
	pending  int
	drained  chan struct{}
}

// NewGenerationCache validates hard bounds and constructs an empty cache.
func NewGenerationCache(limits GenerationCacheLimits) (*GenerationCache, error) {
	if limits.MaxBytes <= 0 || limits.MaxCellBytes <= 0 || limits.MaxEntries <= 0 {
		return nil, errors.New("generation cache: byte and entry bounds must be positive")
	}
	if limits.MaxCellBytes > limits.MaxBytes {
		return nil, errors.New("generation cache: per-cell byte bound exceeds the process ceiling")
	}
	if limits.ReservedCellBytes < 0 || limits.ReservedCellBytes > limits.MaxCellBytes {
		return nil, errors.New("generation cache: reserved cell share must be between zero and the per-cell byte bound")
	}
	return &GenerationCache{
		limits:   limits,
		entries:  make(map[GenerationKey]*generationEntry),
		fences:   make(map[cellIncarnation]GenerationIdentity),
		cellByte: make(map[string]int64),
		drained:  make(chan struct{}),
	}, nil
}

// Publish records a newer current insertion fence. Stale or incomplete publications are ignored.
func (c *GenerationCache) Publish(identity GenerationIdentity) bool {
	if identity.Cell == "" || identity.Incarnation == "" || identity.Spec == "" {
		return false
	}
	key := cellIncarnation{cell: identity.Cell, incarnation: identity.Incarnation}
	c.mu.Lock()
	defer c.mu.Unlock()
	current, ok := c.fences[key]
	if ok {
		if identity.Generation < current.Generation ||
			(identity.Generation == current.Generation && identity.Revision < current.Revision) {
			return false
		}
		if identity.Generation == current.Generation && identity.Revision == current.Revision {
			return identity == current
		}
	}
	c.fences[key] = identity
	return true
}

// Prune removes the retained fence and cached entries for exactly one cell incarnation.
// It returns ErrInsertionsPending without mutation while any insertion is pending.
// Callers must stop all publishers for the retired incarnation and Drain before Prune.
// No publisher may remain because an old publisher could otherwise recreate the fence.
func (c *GenerationCache) Prune(cell, incarnation string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending != 0 {
		return ErrInsertionsPending
	}
	delete(c.fences, cellIncarnation{cell: cell, incarnation: incarnation})
	for _, entry := range c.entries {
		if entry.key.Cell == cell && entry.key.Incarnation == incarnation {
			c.removeLocked(entry)
		}
	}
	return nil
}

// Get returns an independent copy of a retained response.
func (c *GenerationCache) Get(key GenerationKey) (GenerationResponse, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return GenerationResponse{}, false
	}
	return entry.response.Clone(), true
}

// GetCharged reserves the exact retained size before returning an independent copy of a retained response.
// The charge callback runs without the cache lock. A true hit with an error returns no cloned response.
func (c *GenerationCache) GetCharged(key GenerationKey, charge func(int64) error) (GenerationResponse, bool, error) {
	c.mu.Lock()
	entry, ok := c.entries[key]
	if !ok {
		c.mu.Unlock()
		return GenerationResponse{}, false, nil
	}
	response := entry.response
	c.mu.Unlock()
	if charge != nil {
		if err := charge(RetainedGenerationResponseSize(response)); err != nil {
			return GenerationResponse{}, true, err
		}
	}
	return response.Clone(), true, nil
}

// Stats returns a point-in-time copy of cache usage.
func (c *GenerationCache) Stats() GenerationCacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	stats := GenerationCacheStats{
		Bytes:     c.bytes,
		Entries:   len(c.entries),
		Pending:   c.pending,
		CellBytes: make(map[string]int64, len(c.cellByte)),
	}
	for cell, bytes := range c.cellByte {
		stats.CellBytes[cell] = bytes
	}
	return stats
}

// GenerationInsertion is one request-owned pending insertion. Commit or Abort releases it exactly once.
type GenerationInsertion struct {
	cache *GenerationCache
	key   GenerationKey
	once  sync.Once
}

// BeginInsert reserves one bounded pending-insertion slot without retaining a response.
func (c *GenerationCache) BeginInsert(key GenerationKey) (*GenerationInsertion, error) {
	if key.Cell == "" || key.Incarnation == "" || key.Spec == "" || key.Route == "" || key.Path == "" || key.Representation == "" {
		return nil, errors.New("generation cache: incomplete insertion key")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending >= c.limits.MaxEntries {
		return nil, ErrTooManyInsertions
	}
	if c.pending == 0 {
		c.drained = make(chan struct{})
	}
	c.pending++
	return &GenerationInsertion{cache: c, key: key}, nil
}

// Commit inserts only a current, successful, equivalent, published response and releases the slot.
func (i *GenerationInsertion) Commit(response GenerationResponse) bool {
	return i.CommitCharged(response, nil)
}

// CommitCharged charges the exact retained size immediately before cloning. A charge refusal skips
// retention without cloning. The callback runs without the cache lock; fence and capacity are revalidated before cloning.
func (i *GenerationInsertion) CommitCharged(response GenerationResponse, charge func(int64) error) bool {
	committed := false
	i.once.Do(func() {
		committed = i.cache.commit(i.key, response, charge)
	})
	return committed
}

// Abort releases the pending-insertion slot without retaining a response.
func (i *GenerationInsertion) Abort() {
	i.once.Do(func() { i.cache.finishInsertion() })
}

func (c *GenerationCache) commit(key GenerationKey, response GenerationResponse, charge func(int64) error) bool {
	defer c.finishInsertion()
	if response.Key != key || !response.Successful || response.Negative || !response.Equivalent || !response.Published || response.Reset ||
		response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return false
	}

	size := RetainedGenerationResponseSize(response)
	// prepare computes removals without mutating cache state. The caller holds c.mu.
	prepare := func() ([]*generationEntry, bool) {
		fence, ok := c.fences[cellIncarnation{cell: key.Cell, incarnation: key.Incarnation}]
		if !ok || fence != key.GenerationIdentity {
			return nil, false
		}
		if size > c.limits.MaxCellBytes || size > c.limits.MaxBytes {
			return nil, false
		}
		victims := make([]*generationEntry, 0, 1)
		excluded := make(map[GenerationKey]struct{})
		cellDeltas := make(map[string]int64)
		totalBytes := c.bytes
		entries := len(c.entries)
		discard := func(entry *generationEntry) {
			victims = append(victims, entry)
			excluded[entry.key] = struct{}{}
			entrySize := RetainedGenerationResponseSize(entry.response)
			cellDeltas[entry.key.Cell] += entrySize
			totalBytes -= entrySize
			entries--
		}
		if existing, ok := c.entries[key]; ok {
			discard(existing)
		}
		for size > c.limits.MaxCellBytes-(c.cellByte[key.Cell]-cellDeltas[key.Cell]) {
			victim := c.victimLocked(key.Cell, excluded, cellDeltas)
			if victim == nil {
				return nil, false
			}
			discard(victim)
		}
		for size > c.limits.MaxBytes-totalBytes || entries+1 > c.limits.MaxEntries {
			victim := c.victimLocked("", excluded, cellDeltas)
			if victim == nil {
				return nil, false
			}
			discard(victim)
		}
		return victims, true
	}

	c.mu.Lock()
	_, prepared := prepare()
	c.mu.Unlock()
	if !prepared {
		return false
	}
	if charge != nil {
		if err := charge(size); err != nil {
			return false
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	victims, prepared := prepare()
	if !prepared {
		return false
	}
	for _, victim := range victims {
		c.removeLocked(victim)
	}
	c.sequence++
	c.entries[key] = &generationEntry{key: key, response: response.Clone(), sequence: c.sequence}
	c.bytes += size
	c.cellByte[key.Cell] += size
	return true
}

func (c *GenerationCache) finishInsertion() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pending--
	if c.pending == 0 {
		close(c.drained)
	}
}

func (c *GenerationCache) victimLocked(cell string, excluded map[GenerationKey]struct{}, cellDeltas map[string]int64) *generationEntry {
	var oldest *generationEntry
	var superseded *generationEntry
	for _, entry := range c.entries {
		if _, skip := excluded[entry.key]; skip {
			continue
		}
		if cell != "" && entry.key.Cell != cell {
			continue
		}
		fence, ok := c.fences[cellIncarnation{cell: entry.key.Cell, incarnation: entry.key.Incarnation}]
		isSuperseded := ok && (entry.key.Generation < fence.Generation ||
			(entry.key.Generation == fence.Generation && entry.key.Revision < fence.Revision))
		if isSuperseded {
			if superseded == nil || entry.sequence < superseded.sequence {
				superseded = entry
			}
			continue
		}
		if cell == "" && c.cellByte[entry.key.Cell]-cellDeltas[entry.key.Cell]-RetainedGenerationResponseSize(entry.response) < c.limits.ReservedCellBytes {
			continue
		}
		if oldest == nil || entry.sequence < oldest.sequence {
			oldest = entry
		}
	}
	if superseded != nil {
		return superseded
	}
	return oldest
}

func (c *GenerationCache) removeLocked(entry *generationEntry) {
	delete(c.entries, entry.key)
	size := RetainedGenerationResponseSize(entry.response)
	c.bytes -= size
	c.cellByte[entry.key.Cell] -= size
	if c.cellByte[entry.key.Cell] == 0 {
		delete(c.cellByte, entry.key.Cell)
	}
}

// Drain waits for request-owned pending insertions without starting a goroutine.
func (c *GenerationCache) Drain(ctx context.Context) error {
	for {
		c.mu.Lock()
		if c.pending == 0 {
			c.mu.Unlock()
			return nil
		}
		drained := c.drained
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-drained:
		}
	}
}
