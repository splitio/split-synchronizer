package persistent

import (
	"bytes"
	"encoding/gob"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	bolt "go.etcd.io/bbolt"
)

const segmentChangesCollectionName = "SEGMENT_CHANGES_COLLECTION"
const segmentRecoveryCollectionName = "SEGMENT_RECOVERY_COLLECTION"

// SegmentKey represents a segment key data
type SegmentKey struct {
	Name         string
	ChangeNumber int64
	Removed      bool
}

// SegmentChangesItem represents an SplitChanges service response
type SegmentChangesItem struct {
	Name string
	// ChangeNumber is the segment cursor. Records stored before it existed decode it as zero.
	ChangeNumber int64
	// ServedTillCap is non-nil only for a Redis restore whose committed cursor must survive Bolt reconstruction.
	ServedTillCap *int64
	// HasServedTillCap preserves a zero cap: Gob flattens a pointer to its value and omits the zero value, so a
	// non-nil pointer to zero would decode as nil without this marker.
	HasServedTillCap bool
	Keys             map[string]SegmentKey
	// Pending marks an unreadable generation that only a validated full replacement can repair.
	Pending bool
	// RebuildFloor is the oldest cursor covered after a full-only rebuild. Older deltas are unavailable.
	RebuildFloor    *int64
	HasRebuildFloor bool
}

func (i *SegmentChangesItem) hasServedTillCap() bool {
	return i.HasServedTillCap || i.ServedTillCap != nil
}

// effectiveCursor is the cursor the segment resumes from: a restore cap wins, otherwise the highest key change number.
func (i *SegmentChangesItem) effectiveCursor() int64 {
	cursor := i.ChangeNumber
	if i.hasServedTillCap() {
		return cursor
	}
	for _, key := range i.Keys {
		if key.ChangeNumber > cursor {
			cursor = key.ChangeNumber
		}
	}
	return cursor
}

func (i *SegmentChangesItem) servedTillCap() int64 {
	if i.ServedTillCap != nil {
		return *i.ServedTillCap
	}
	return 0
}

func (i *SegmentChangesItem) setServedTillCap(cn int64) {
	i.ServedTillCap = &cn
	i.HasServedTillCap = true
}

func (i *SegmentChangesItem) clearServedTillCap() {
	i.ServedTillCap = nil
	i.HasServedTillCap = false
}

func (i *SegmentChangesItem) hasRebuildFloor() bool {
	return i.HasRebuildFloor || i.RebuildFloor != nil
}

func (i *SegmentChangesItem) rebuildFloor() int64 {
	if i.RebuildFloor != nil {
		return *i.RebuildFloor
	}
	return 0
}

// SegmentRecoveryState is independent of the Gob entity record so a checkpoint survives entity corruption.
type SegmentRecoveryState struct {
	HighWater     int64
	HasCheckpoint bool
	Pending       bool
	Floor         int64
	HasFloor      bool
}

var (
	ErrSegmentPending           = errors.New("segment is pending validated recovery")
	ErrSegmentCheckpointUnknown = errors.New("segment has no durable high-water checkpoint")
	ErrSegmentRepairRegressing  = errors.New("segment repair is below the durable high-water checkpoint")
)

type SegmentChangesCollection interface {
	Update(name string, toAdd *set.ThreadUnsafeSet, toRemove *set.ThreadUnsafeSet, cn int64) error
	Fetch(name string) (*SegmentChangesItem, error)
	ChangeNumber(segment string) int64
	SetChangeNumber(segment string, cn int64)
}

// SegmentChangesCollectionImpl represents a collection of SplitChangesItem
type SegmentChangesCollectionImpl struct {
	collection        CollectionWrapper
	db                DBWrapper
	segmentsTill      map[string]int64
	servedTillCaps    map[string]int64
	recovery          map[string]SegmentRecoveryState
	initializationErr error
	logger            logging.LoggerInterface
	writeMutex        sync.Mutex   // serializes writers across Bolt I/O; serving reads never take it
	mutex             sync.RWMutex // guards cursor maps only; never held across Bolt I/O
}

func (c *SegmentChangesCollectionImpl) initialize() error {
	if err := c.loadRecovery(); err != nil {
		return err
	}
	all, err := c.FetchAll()
	if errors.Is(err, ErrorBucketNotFound) {
		err = nil
	}
	if err != nil {
		return err
	}

	tills := make(map[string]int64)
	caps := make(map[string]int64)
	for _, segment := range all {
		state := c.recovery[segment.Name]
		if state.Pending || segment.Pending {
			state.Pending = true
			c.recovery[segment.Name] = state
			continue
		}
		if segment.hasServedTillCap() {
			caps[segment.Name] = segment.servedTillCap()
		}
		cursor := segment.effectiveCursor()
		tills[segment.Name] = cursor
		if !state.HasCheckpoint || cursor > state.HighWater {
			state.HighWater = cursor
			state.HasCheckpoint = true
			c.recovery[segment.Name] = state
			// Legacy readable data seeds the independent checkpoint. Read-only snapshot peeks simply skip persistence.
			_ = c.saveRecovery(segment.Name, state)
		}
		if segment.hasRebuildFloor() {
			state = c.recovery[segment.Name]
			state.Floor = segment.rebuildFloor()
			state.HasFloor = true
			c.recovery[segment.Name] = state
		}
	}

	c.segmentsTill = tills
	c.servedTillCaps = caps
	for name, state := range c.recovery {
		if state.Pending && state.HasCheckpoint {
			c.segmentsTill[name] = state.HighWater
		}
	}
	return nil
}

// NewSegmentChangesCollection returns an instance of SegmentChangesCollection
func NewSegmentChangesCollection(db DBWrapper, logger logging.LoggerInterface) *SegmentChangesCollectionImpl {
	collection := &SegmentChangesCollectionImpl{
		collection:     &BoltDBCollectionWrapper{db: db, name: segmentChangesCollectionName, logger: logger},
		db:             db,
		segmentsTill:   make(map[string]int64, 0),
		servedTillCaps: make(map[string]int64, 0),
		recovery:       make(map[string]SegmentRecoveryState),
		logger:         logger,
	}
	collection.initializationErr = collection.initialize()
	return collection
}

// InitializationError reports a storage-level initialization failure. Individual corrupt recovery records are
// converted to per-segment pending gates by loadRecovery instead.
func (c *SegmentChangesCollectionImpl) InitializationError() error {
	return c.initializationErr
}

func (c *SegmentChangesCollectionImpl) loadRecovery() error {
	return c.db.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(segmentRecoveryCollectionName))
		if bucket == nil {
			return nil
		}
		return bucket.ForEach(func(key, raw []byte) error {
			name := string(key)
			var state SegmentRecoveryState
			if err := gob.NewDecoder(bytes.NewReader(raw)).Decode(&state); err != nil {
				c.logger.Error(fmt.Sprintf("decoding recovery checkpoint for segment %s; recovery is pending: %v", name, err))
				state.Pending = true
			}
			c.recovery[name] = state
			return nil
		})
	})
}

func saveRecoveryTx(tx *bolt.Tx, name string, state SegmentRecoveryState) error {
	bucket, err := tx.CreateBucketIfNotExists([]byte(segmentRecoveryCollectionName))
	if err != nil {
		return err
	}
	encoded, err := encodeItem(state)
	if err != nil {
		return err
	}
	return bucket.Put([]byte(name), encoded)
}

func (c *SegmentChangesCollectionImpl) saveRecovery(name string, state SegmentRecoveryState) error {
	return c.db.Update(func(tx *bolt.Tx) error { return saveRecoveryTx(tx, name, state) })
}

// Recovery returns a copy of one segment's independent checkpoint and rebuild state.
func (c *SegmentChangesCollectionImpl) Recovery(name string) SegmentRecoveryState {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	return c.recovery[name]
}

// RecoveryStates returns a copy of all known recovery states.
func (c *SegmentChangesCollectionImpl) RecoveryStates() map[string]SegmentRecoveryState {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	out := make(map[string]SegmentRecoveryState, len(c.recovery))
	for name, state := range c.recovery {
		out[name] = state
	}
	return out
}

// MarkPending records a newly detected incomplete source. Unlike legacy corruption, an absent source has a known
// checkpoint of -1 and is therefore eligible for automatic full repair.
func (c *SegmentChangesCollectionImpl) MarkPending(name string) error {
	c.writeMutex.Lock()
	defer c.writeMutex.Unlock()
	state := c.recovery[name]
	if !state.HasCheckpoint {
		state.HighWater = c.ChangeNumber(name)
		state.HasCheckpoint = true
	}
	state.Pending = true
	if err := c.saveRecovery(name, state); err != nil {
		return err
	}
	c.mutex.Lock()
	c.recovery[name] = state
	c.mutex.Unlock()
	return nil
}

// Update persists a segmentChanges update
func (c *SegmentChangesCollectionImpl) Update(name string, toAdd *set.ThreadUnsafeSet, toRemove *set.ThreadUnsafeSet, cn int64) error {
	c.writeMutex.Lock()
	defer c.writeMutex.Unlock()

	if c.Recovery(name).Pending {
		return fmt.Errorf("%w: %w: %s", ErrSegmentUnreadable, ErrSegmentPending, name)
	}

	// A change number below the stored cursor is ignored, so a late writer cannot regress it.
	c.mutex.RLock()
	current, exists := c.segmentsTill[name]
	c.mutex.RUnlock()
	if exists && cn < current {
		return nil
	}

	segmentItem, err := c.fetch(name)
	if err != nil && !errors.Is(err, ErrorKeyNotFound) && !errors.Is(err, ErrorBucketNotFound) {
		// Never delete unreadable state or apply a delta on top of it. The independent checkpoint and pending
		// marker survive reopen, and only ReplaceRecovered can publish a validated full image.
		if markErr := c.markUnreadableLocked(name); markErr != nil {
			return fmt.Errorf("error reading segment %s before update: %v (marker persistence: %v): %w", name, err, markErr, ErrSegmentUnreadable)
		}
		return fmt.Errorf("error reading segment %s before update: %w: %w", name, err, ErrSegmentUnreadable)
	}
	if segmentItem == nil {
		segmentItem = &SegmentChangesItem{}
		segmentItem.Name = name
		segmentItem.Keys = make(map[string]SegmentKey, toAdd.Size()+toRemove.Size())
	}

	for _, removedKey := range toRemove.List() {
		strKey, ok := removedKey.(string)
		if !ok {
			c.logger.Error(fmt.Sprintf("skipping non-string key when updating segment %s: %T::%+v", name, removedKey, removedKey))
			continue
		}
		c.logger.Debug("Removing", strKey, "from", name)
		segmentItem.Keys[strKey] = SegmentKey{
			Name:         strKey,
			Removed:      true,
			ChangeNumber: cn,
		}

	}

	for _, addedKey := range toAdd.List() {
		strKey, ok := addedKey.(string)
		if !ok {
			c.logger.Error(fmt.Sprintf("skipping non-string key when updating segment %s: %T::%+v", name, addedKey, addedKey))
			continue
		}
		c.logger.Debug("Adding", strKey, "in", name)
		segmentItem.Keys[strKey] = SegmentKey{
			Name:         strKey,
			Removed:      false,
			ChangeNumber: cn,
		}
	}

	// The cursor and its independent high-water checkpoint commit with the keys in one transaction.
	segmentItem.ChangeNumber = cn
	state := c.Recovery(name)
	if !state.HasCheckpoint || cn > state.HighWater {
		state.HighWater = cn
	}
	state.HasCheckpoint = true
	state.Pending = false
	err = c.saveRecordWithRecovery(name, segmentItem, state)
	if err != nil {
		return fmt.Errorf("error saving segment changes to bolt: %w", err)
	}
	c.mutex.Lock()
	c.segmentsTill[name] = cn
	c.recovery[name] = state
	c.mutex.Unlock()
	return nil
}

// Restore stores the item as-is in one Bolt transaction, keeping each key's ChangeNumber
// and Removed flag (tombstones included).
// The segment's change number is the highest of the item's ChangeNumber and its key change numbers.
func (c *SegmentChangesCollectionImpl) Restore(item SegmentChangesItem) error {
	c.writeMutex.Lock()
	defer c.writeMutex.Unlock()

	// Normalize the presence marker before encoding so a caller-provided pointer to zero survives Gob.
	if item.hasServedTillCap() {
		item.setServedTillCap(item.servedTillCap())
	} else {
		item.clearServedTillCap()
	}
	if c.Recovery(item.Name).Pending {
		return fmt.Errorf("%w: %s", ErrSegmentPending, item.Name)
	}
	till := item.effectiveCursor()
	state := c.Recovery(item.Name)
	if !state.HasCheckpoint || till > state.HighWater {
		state.HighWater = till
	}
	state.HasCheckpoint = true
	state.Pending = false

	if err := c.saveRecordWithRecovery(item.Name, &item, state); err != nil {
		return fmt.Errorf("error restoring segment changes to bolt: %w", err)
	}
	c.mutex.Lock()
	c.segmentsTill[item.Name] = till
	c.recovery[item.Name] = state
	if !item.hasServedTillCap() {
		delete(c.servedTillCaps, item.Name)
	} else {
		c.servedTillCaps[item.Name] = item.servedTillCap()
	}
	c.mutex.Unlock()
	return nil
}

// SetRestoreCursor persists a committed cursor and restore cap without changing segment membership.
func (c *SegmentChangesCollectionImpl) SetRestoreCursor(name string, cn int64) error {
	c.writeMutex.Lock()
	defer c.writeMutex.Unlock()

	item, err := c.fetch(name)
	if err != nil {
		return fmt.Errorf("reading segment %s before restoring its cursor: %w", name, err)
	}
	item.ChangeNumber = cn
	item.setServedTillCap(cn)
	state := c.Recovery(name)
	if !state.HasCheckpoint || cn > state.HighWater {
		state.HighWater = cn
	}
	state.HasCheckpoint = true
	if err := c.saveRecordWithRecovery(name, item, state); err != nil {
		return fmt.Errorf("saving segment %s restore cursor: %w", name, err)
	}
	c.restoreCursorCommitted(name, cn)
	c.mutex.Lock()
	c.recovery[name] = state
	c.mutex.Unlock()
	return nil
}

func (c *SegmentChangesCollectionImpl) restoreCursorCommitted(name string, cn int64) {
	c.mutex.Lock()
	c.segmentsTill[name] = cn
	c.servedTillCaps[name] = cn
	c.mutex.Unlock()
}

// ApplyRestoreCursors commits all requested cursor metadata and segment records in one Bolt transaction.
// Collection caches are updated only after the transaction succeeds.
func ApplyRestoreCursors(
	splits *SplitChangesCollection,
	rbs *RBChangesCollection,
	segs *SegmentChangesCollectionImpl,
	flagCursor int64,
	ruleCursor int64,
	segmentCursors map[string]int64,
) error {
	if flagCursor < 0 && ruleCursor < 0 && len(segmentCursors) == 0 {
		return nil
	}
	var db DBWrapper
	var flagWrapper *BoltDBCollectionWrapper
	if flagCursor >= 0 {
		if splits == nil {
			return errors.New("restoring feature flag cursor requires a Bolt collection")
		}
		var ok bool
		if flagWrapper, ok = splits.collection.(*BoltDBCollectionWrapper); !ok {
			return errors.New("restoring feature flag cursor requires a Bolt collection")
		}
		db = flagWrapper.db
	}
	// Every participating collection must live in the DB that runs the transaction, otherwise a cursor would be
	// written to one file while another collection's in-memory cursor advances.
	sameDB := func(other DBWrapper, what string) error {
		if db != nil && other != db {
			return fmt.Errorf("restoring %s cursor requires all collections to share one Bolt database", what)
		}
		return nil
	}
	var ruleWrapper *BoltDBCollectionWrapper
	if ruleCursor >= 0 {
		if rbs == nil {
			return errors.New("restoring rule-based segment cursor requires a Bolt collection")
		}
		var ok bool
		if ruleWrapper, ok = rbs.collection.(*BoltDBCollectionWrapper); !ok {
			return errors.New("restoring rule-based segment cursor requires a Bolt collection")
		}
		if db == nil {
			db = ruleWrapper.db
		}
		if err := sameDB(ruleWrapper.db, "rule-based segment"); err != nil {
			return err
		}
	}
	if len(segmentCursors) > 0 {
		if segs == nil {
			return errors.New("segment collection does not support restore")
		}
		if db == nil {
			db = segs.db
		}
		if err := sameDB(segs.db, "segment"); err != nil {
			return err
		}
	}

	names := make([]string, 0, len(segmentCursors))
	for name := range segmentCursors {
		names = append(names, name)
	}
	sort.Strings(names)

	// Keep every modified collection writer-locked across the transaction and its cache updates. Otherwise an
	// update that fetched a segment before this restore can save its stale record afterward and erase the cursor.
	if flagCursor >= 0 {
		splits.mutex.Lock()
		defer splits.mutex.Unlock()
	}
	if ruleCursor >= 0 {
		rbs.mutex.Lock()
		defer rbs.mutex.Unlock()
	}
	if len(segmentCursors) > 0 {
		segs.writeMutex.Lock()
		defer segs.writeMutex.Unlock()
	}

	recoveryUpdates := make(map[string]SegmentRecoveryState, len(names))
	for _, name := range names {
		state := segs.recovery[name]
		cn := segmentCursors[name]
		if !state.HasCheckpoint || cn > state.HighWater {
			state.HighWater = cn
		}
		state.HasCheckpoint = true
		recoveryUpdates[name] = state
	}

	db.Lock()
	err := db.Update(func(tx *bolt.Tx) error {
		if flagCursor >= 0 {
			if err := flagWrapper.saveRestoreCursorTx(tx, flagCursor); err != nil {
				return err
			}
		}
		if ruleCursor >= 0 {
			if err := ruleWrapper.saveRestoreCursorTx(tx, ruleCursor); err != nil {
				return err
			}
		}
		for _, name := range names {
			bucket, err := tx.CreateBucketIfNotExists([]byte(segmentChangesCollectionName))
			if err != nil {
				return err
			}
			raw := bucket.Get([]byte(name))
			if raw == nil {
				return fmt.Errorf("%w: %s", ErrorKeyNotFound, name)
			}
			item, err := decodeSegmentItem(name, raw)
			if err != nil {
				return err
			}
			if item.Pending || segs.recovery[name].Pending {
				return fmt.Errorf("%w: %s", ErrSegmentPending, name)
			}
			cn := segmentCursors[name]
			item.ChangeNumber = cn
			item.setServedTillCap(cn)
			encoded, err := encodeItem(item)
			if err != nil {
				return err
			}
			if err = bucket.Put([]byte(name), encoded); err != nil {
				return err
			}
			if err := saveRecoveryTx(tx, name, recoveryUpdates[name]); err != nil {
				return err
			}
		}
		return nil
	})
	db.Unlock()
	if err != nil {
		return fmt.Errorf("committing restore cursors: %w", err)
	}
	if flagCursor >= 0 {
		splits.restoreCursorCommittedLocked(flagCursor)
	}
	if ruleCursor >= 0 {
		rbs.restoreCursorCommittedLocked(ruleCursor)
	}
	for _, name := range names {
		segs.restoreCursorCommitted(name, segmentCursors[name])
	}
	if len(names) > 0 {
		segs.mutex.Lock()
		for name, state := range recoveryUpdates {
			segs.recovery[name] = state
		}
		segs.mutex.Unlock()
	}
	return nil
}

// ReplaceRecovered atomically publishes a validated full image, its cursor and its rebuild floor. A legacy corrupt
// record without a durable checkpoint and any regressing repair are rejected.
func (c *SegmentChangesCollectionImpl) ReplaceRecovered(item SegmentChangesItem, floor int64) error {
	c.writeMutex.Lock()
	defer c.writeMutex.Unlock()

	state := c.Recovery(item.Name)
	if floor < 0 {
		return fmt.Errorf("invalid negative recovery floor %d", floor)
	}
	if state.Pending && !state.HasCheckpoint {
		return fmt.Errorf("%w: %s", ErrSegmentCheckpointUnknown, item.Name)
	}
	if state.HasCheckpoint && floor < state.HighWater {
		return fmt.Errorf("%w: segment %s floor %d is below %d", ErrSegmentRepairRegressing, item.Name, floor, state.HighWater)
	}
	item.ChangeNumber = floor
	item.Pending = false
	item.clearServedTillCap()
	item.RebuildFloor = &floor
	item.HasRebuildFloor = true
	if item.Keys == nil {
		item.Keys = map[string]SegmentKey{}
	}
	state.Pending = false
	state.HasCheckpoint = true
	if floor > state.HighWater {
		state.HighWater = floor
	}
	state.Floor = floor
	state.HasFloor = true
	if err := c.saveRecordWithRecovery(item.Name, &item, state); err != nil {
		return fmt.Errorf("committing recovered segment %s: %w", item.Name, err)
	}
	c.mutex.Lock()
	c.segmentsTill[item.Name] = floor
	delete(c.servedTillCaps, item.Name)
	c.recovery[item.Name] = state
	c.mutex.Unlock()
	return nil
}

// ServedTillCaps returns a copy of the persisted segment restore caps.
func (c *SegmentChangesCollectionImpl) ServedTillCaps() map[string]int64 {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	caps := make(map[string]int64, len(c.servedTillCaps))
	for name, cn := range c.servedTillCaps {
		caps[name] = cn
	}
	return caps
}

// ClearServedTillCaps removes all persisted restore caps after the first successful synchronization.
func (c *SegmentChangesCollectionImpl) ClearServedTillCaps() error {
	c.writeMutex.Lock()
	defer c.writeMutex.Unlock()

	for name := range c.ServedTillCaps() {
		item, err := c.fetch(name)
		if err != nil {
			return fmt.Errorf("reading segment %s before clearing its restore cap: %w", name, err)
		}
		item.clearServedTillCap()
		if err := c.saveRecord(name, item); err != nil {
			return fmt.Errorf("clearing segment %s restore cap: %w", name, err)
		}
		c.mutex.Lock()
		delete(c.servedTillCaps, name)
		c.mutex.Unlock()
	}
	return nil
}

func mergeRecoveryState(current, other SegmentRecoveryState) SegmentRecoveryState {
	if other.HasCheckpoint && (!current.HasCheckpoint || other.HighWater > current.HighWater) {
		current.HighWater = other.HighWater
		current.HasCheckpoint = true
	}
	current.Pending = current.Pending || other.Pending
	if other.HasFloor && (!current.HasFloor || other.Floor > current.Floor) {
		current.Floor = other.Floor
		current.HasFloor = true
	}
	return current
}

// FetchForRedisState reads a segment record, its cursor and its recovery metadata in one Bolt view. The visitor can
// therefore reject a full-only rebuild even when it commits after segment enumeration but before the record read.
func (c *SegmentChangesCollectionImpl) FetchForRedisState(name string) (*SegmentChangesItem, int64, SegmentRecoveryState, error) {
	state := c.Recovery(name)
	if state.Pending || state.HasFloor {
		return nil, 0, state, nil
	}
	var item *SegmentChangesItem
	err := c.db.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(segmentChangesCollectionName))
		if bucket == nil {
			return ErrorBucketNotFound
		}
		raw := bucket.Get([]byte(name))
		if raw == nil {
			return fmt.Errorf("%w: %s", ErrorKeyNotFound, name)
		}
		decoded, err := decodeSegmentItem(name, raw)
		if err != nil {
			return err
		}
		item = decoded
		if recoveryBucket := tx.Bucket([]byte(segmentRecoveryCollectionName)); recoveryBucket != nil {
			if rawRecovery := recoveryBucket.Get([]byte(name)); rawRecovery != nil {
				var persisted SegmentRecoveryState
				if err := gob.NewDecoder(bytes.NewReader(rawRecovery)).Decode(&persisted); err != nil {
					return fmt.Errorf("decoding recovery checkpoint for segment %s: %w", name, err)
				}
				state = mergeRecoveryState(state, persisted)
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrorKeyNotFound) || errors.Is(err, ErrorBucketNotFound) {
			return nil, 0, state, err
		}
		markErr := c.markUnreadable(name)
		state = mergeRecoveryState(state, c.Recovery(name))
		if markErr != nil {
			return nil, 0, state, fmt.Errorf("%w (persisting pending marker: %v): %w", err, markErr, ErrSegmentUnreadable)
		}
		return nil, 0, state, fmt.Errorf("%w: %w", err, ErrSegmentUnreadable)
	}
	state = mergeRecoveryState(state, c.Recovery(name))
	if item.Pending {
		state.Pending = true
	}
	if item.hasRebuildFloor() {
		state = mergeRecoveryState(state, SegmentRecoveryState{Floor: item.rebuildFloor(), HasFloor: true})
	}
	if state.Pending || state.HasFloor {
		return nil, 0, state, nil
	}
	return item, item.effectiveCursor(), state, nil
}

// Fetch returns a readable, healthy SegmentChangesItem and records newly discovered corruption before failing.
func (c *SegmentChangesCollectionImpl) Fetch(name string) (*SegmentChangesItem, error) {
	item, err := c.fetch(name)
	if err == nil || errors.Is(err, ErrorKeyNotFound) || errors.Is(err, ErrorBucketNotFound) || errors.Is(err, ErrSegmentPending) {
		return item, err
	}
	markErr := c.markUnreadable(name)
	if markErr != nil {
		return nil, fmt.Errorf("%w (persisting pending marker: %v): %w", err, markErr, ErrSegmentUnreadable)
	}
	return nil, fmt.Errorf("%w: %w", err, ErrSegmentUnreadable)
}

// fetch reads the record through the collection wrapper. It takes no collection lock and never writes, so writer
// methods can call it while holding writeMutex. The public Fetch owns corruption marking.
func (c *SegmentChangesCollectionImpl) fetch(name string) (*SegmentChangesItem, error) {
	raw, err := c.collection.FetchBy([]byte(name))
	if err != nil {
		return nil, err
	}
	item, err := decodeSegmentItem(name, raw)
	if err != nil {
		return nil, err
	}
	if item.Pending || c.Recovery(name).Pending {
		return nil, fmt.Errorf("%w: %s: %w", ErrSegmentUnreadable, name, ErrSegmentPending)
	}
	return item, nil
}

// saveRecord stores the segment record in one Bolt transaction. It bypasses BoltDBCollectionWrapper.SaveAs,
// which holds the shared db lock across the commit and would block readers.
func (c *SegmentChangesCollectionImpl) saveRecord(name string, item *SegmentChangesItem) error {
	encoded, err := encodeItem(item)
	if err != nil {
		return err
	}
	return c.db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte(segmentChangesCollectionName))
		if err != nil {
			return err
		}
		return bucket.Put([]byte(name), encoded)
	})
}

func (c *SegmentChangesCollectionImpl) saveRecordWithRecovery(name string, item *SegmentChangesItem, state SegmentRecoveryState) error {
	encoded, err := encodeItem(item)
	if err != nil {
		return err
	}
	return c.db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte(segmentChangesCollectionName))
		if err != nil {
			return err
		}
		if err := bucket.Put([]byte(name), encoded); err != nil {
			return err
		}
		return saveRecoveryTx(tx, name, state)
	})
}

func (c *SegmentChangesCollectionImpl) markUnreadable(name string) error {
	if c.db == nil {
		return nil
	}
	c.writeMutex.Lock()
	defer c.writeMutex.Unlock()
	return c.markUnreadableLocked(name)
}

// markUnreadableLocked atomically replaces a bad record with a pending marker when possible. On persistence failure
// the bad record remains, while the in-memory gate still closes and the next reopen rediscovers the bad record.
func (c *SegmentChangesCollectionImpl) markUnreadableLocked(name string) error {
	state := c.Recovery(name)
	state.Pending = true
	highWater := int64(-1)
	if state.HasCheckpoint {
		highWater = state.HighWater
	}
	marker := &SegmentChangesItem{Name: name, ChangeNumber: highWater, Pending: true, Keys: map[string]SegmentKey{}}
	err := c.saveRecordWithRecovery(name, marker, state)
	c.mutex.Lock()
	c.recovery[name] = state
	delete(c.servedTillCaps, name)
	if state.HasCheckpoint {
		c.segmentsTill[name] = state.HighWater
	} else {
		delete(c.segmentsTill, name)
	}
	c.mutex.Unlock()
	return err
}

// deleteRecord removes the segment record in one Bolt transaction, without the shared db lock.
func (c *SegmentChangesCollectionImpl) deleteRecord(name string) error {
	return c.db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte(segmentChangesCollectionName))
		if err != nil {
			return err
		}
		return bucket.Delete([]byte(name))
	})
}

// decodeSegmentItem decodes gob bytes returned by FetchBy. It does not touch shared state.
func decodeSegmentItem(name string, item []byte) (*SegmentChangesItem, error) {
	var decodeBuffer bytes.Buffer
	decodeBuffer.Write(item)
	dec := gob.NewDecoder(&decodeBuffer)

	var q SegmentChangesItem
	errq := dec.Decode(&q)
	if errq != nil {
		return nil, fmt.Errorf("decoding segment %s: %w", name, errq)
	}
	return &q, nil
}

// FetchAll return a list of SegmentChangesItem
func (c *SegmentChangesCollectionImpl) FetchAll() ([]SegmentChangesItem, error) {
	var healthy []SegmentChangesItem
	var unreadable []string
	var pending []string
	err := c.db.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(segmentChangesCollectionName))
		if bucket == nil {
			return ErrorBucketNotFound
		}
		return bucket.ForEach(func(key, raw []byte) error {
			name := string(key)
			item, err := decodeSegmentItem(name, raw)
			if err != nil {
				c.logger.Error("decode error:", err)
				unreadable = append(unreadable, name)
				return nil
			}
			state := c.Recovery(name)
			if item.Pending || state.Pending {
				state.Pending = true
				cursor := item.effectiveCursor()
				if cursor >= 0 && (!state.HasCheckpoint || cursor > state.HighWater) {
					state.HighWater = cursor
					state.HasCheckpoint = true
				}
				if item.hasRebuildFloor() && (!state.HasFloor || item.rebuildFloor() > state.Floor) {
					state.Floor = item.rebuildFloor()
					state.HasFloor = true
				}
				c.recovery[name] = state
				pending = append(pending, name)
				return nil
			}
			healthy = append(healthy, *item)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	for _, name := range pending {
		state := c.Recovery(name)
		state.Pending = true
		c.mutex.Lock()
		c.recovery[name] = state
		c.mutex.Unlock()
	}
	for _, name := range unreadable {
		if err := c.markUnreadable(name); err != nil {
			c.logger.Error("error persisting pending segment marker:", err)
		}
	}
	return healthy, nil
}

// ChangeNumber returns changeNumber
func (c *SegmentChangesCollectionImpl) ChangeNumber(segment string) int64 {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	value, exists := c.segmentsTill[segment]
	if exists {
		return value
	}
	return -1
}

// SetChangeNumber returns changeNumber
func (c *SegmentChangesCollectionImpl) SetChangeNumber(segment string, cn int64) {
	c.writeMutex.Lock()
	defer c.writeMutex.Unlock()
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.segmentsTill[segment] = cn
}

// Names returns a snapshot copy of the segment names currently stored
func (c *SegmentChangesCollectionImpl) Names() []string {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	names := make([]string, 0, len(c.segmentsTill))
	for name := range c.segmentsTill {
		names = append(names, name)
	}
	return names
}

var _ SegmentChangesCollection = (*SegmentChangesCollectionImpl)(nil)
