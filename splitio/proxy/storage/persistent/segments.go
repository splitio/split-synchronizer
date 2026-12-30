package persistent

import (
	"bytes"
	"encoding/gob"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	bolt "go.etcd.io/bbolt"
)

const segmentChangesCollectionName = "SEGMENT_CHANGES_COLLECTION"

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

type SegmentChangesCollection interface {
	Update(name string, toAdd *set.ThreadUnsafeSet, toRemove *set.ThreadUnsafeSet, cn int64) error
	Fetch(name string) (*SegmentChangesItem, error)
	ChangeNumber(segment string) int64
	SetChangeNumber(segment string, cn int64)
}

// SegmentChangesCollectionImpl represents a collection of SplitChangesItem
type SegmentChangesCollectionImpl struct {
	collection     CollectionWrapper
	db             DBWrapper
	segmentsTill   map[string]int64
	servedTillCaps map[string]int64
	logger         logging.LoggerInterface
	writeMutex     sync.Mutex   // serializes writers across Bolt I/O; serving reads never take it
	mutex          sync.RWMutex // guards cursor maps only; never held across Bolt I/O
}

func (c *SegmentChangesCollectionImpl) initialize() error {
	all, err := c.FetchAll()
	if err != nil {
		// TODO
		return err
	}

	tills := make(map[string]int64)
	caps := make(map[string]int64)
	for _, segment := range all {
		if segment.hasServedTillCap() {
			caps[segment.Name] = segment.servedTillCap()
		}
		tills[segment.Name] = segment.effectiveCursor()
	}

	c.segmentsTill = tills
	c.servedTillCaps = caps
	return nil
}

// NewSegmentChangesCollection returns an instance of SegmentChangesCollection
func NewSegmentChangesCollection(db DBWrapper, logger logging.LoggerInterface) *SegmentChangesCollectionImpl {
	collection := &SegmentChangesCollectionImpl{
		collection:     &BoltDBCollectionWrapper{db: db, name: segmentChangesCollectionName, logger: logger},
		db:             db,
		segmentsTill:   make(map[string]int64, 0),
		servedTillCaps: make(map[string]int64, 0),
		logger:         logger,
	}
	collection.initialize()
	return collection
}

// Update persists a segmentChanges update
func (c *SegmentChangesCollectionImpl) Update(name string, toAdd *set.ThreadUnsafeSet, toRemove *set.ThreadUnsafeSet, cn int64) error {
	c.writeMutex.Lock()
	defer c.writeMutex.Unlock()

	// A change number below the stored cursor is ignored, so a late writer cannot regress it.
	c.mutex.RLock()
	current, exists := c.segmentsTill[name]
	c.mutex.RUnlock()
	if exists && cn < current {
		return nil
	}

	segmentItem, err := c.fetch(name)
	if err != nil && !errors.Is(err, ErrorKeyNotFound) && !errors.Is(err, ErrorBucketNotFound) {
		// The record cannot be read and applying a delta on top of it is not possible. Drop it and forget the change
		// number so the next fetch starts from -1 and rebuilds the segment from a full snapshot. This update is not applied.
		// This layer does not log: the returned error carries the read and drop failures, and the caller owns the log.
		if delErr := c.deleteRecord(name); delErr != nil {
			return fmt.Errorf("error dropping unreadable segment %s: %w (read error: %v): %w", name, delErr, err, ErrSegmentUnreadable)
		}
		c.mutex.Lock()
		delete(c.segmentsTill, name)
		delete(c.servedTillCaps, name)
		c.mutex.Unlock()
		return fmt.Errorf("error reading segment %s before update, it will be rebuilt: %w: %w", name, err, ErrSegmentUnreadable)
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

	// The cursor is stored in the same record as the keys, so entities and cursor commit in one transaction.
	segmentItem.ChangeNumber = cn
	err = c.saveRecord(name, segmentItem)
	if err != nil {
		return fmt.Errorf("error saving segment changes to bolt: %w", err)
	}
	c.mutex.Lock()
	c.segmentsTill[name] = cn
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
	till := item.effectiveCursor()

	if err := c.saveRecord(item.Name, &item); err != nil {
		return fmt.Errorf("error restoring segment changes to bolt: %w", err)
	}
	c.mutex.Lock()
	c.segmentsTill[item.Name] = till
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
	if err := c.saveRecord(name, item); err != nil {
		return fmt.Errorf("saving segment %s restore cursor: %w", name, err)
	}
	c.restoreCursorCommitted(name, cn)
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

// Fetch return a SegmentChangesItem
func (c *SegmentChangesCollectionImpl) Fetch(name string) (*SegmentChangesItem, error) {
	return c.fetch(name)
}

// fetch reads the record through the collection wrapper. It takes no collection lock.
func (c *SegmentChangesCollectionImpl) fetch(name string) (*SegmentChangesItem, error) {
	item, err := c.collection.FetchBy([]byte(name))
	if err != nil {
		return nil, err
	}
	return decodeSegmentItem(name, item)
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

// PruneUnreferenced deletes candidate segment records whose names are no longer referenced.
func (c *SegmentChangesCollectionImpl) PruneUnreferenced(referenced []string) error {
	keep := make(map[string]struct{}, len(referenced))
	for _, name := range referenced {
		keep[name] = struct{}{}
	}
	c.writeMutex.Lock()
	defer c.writeMutex.Unlock()
	deleted := make([]string, 0)
	err := c.db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(segmentChangesCollectionName))
		if bucket == nil {
			return nil
		}
		cursor := bucket.Cursor()
		for key, _ := cursor.First(); key != nil; key, _ = cursor.Next() {
			name := string(key)
			if _, ok := keep[name]; ok {
				continue
			}
			deleted = append(deleted, name)
		}
		for _, name := range deleted {
			if err := bucket.Delete([]byte(name)); err != nil {
				return fmt.Errorf("error pruning unreferenced segment %s: %w", name, err)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	c.mutex.Lock()
	defer c.mutex.Unlock()
	for _, name := range deleted {
		delete(c.segmentsTill, name)
		delete(c.servedTillCaps, name)
	}
	return nil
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
	items, err := c.collection.FetchAll()
	if err != nil {
		return nil, err
	}

	var toReturn = make([]SegmentChangesItem, 0)
	for _, item := range items {
		if item == nil {
			continue
		}

		var q SegmentChangesItem
		var decodeBuffer bytes.Buffer
		decodeBuffer.Write(item)
		errq := gob.NewDecoder(&decodeBuffer).Decode(&q)
		if errq != nil {
			c.collection.Logger().Error("decode error:", errq)
			continue
		}

		toReturn = append(toReturn, q)
	}

	return toReturn, nil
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

// SetChangeNumber updates cursor metadata and conservatively caps serving.
// Cursor-only restoration must use the legacy path until caps are cleared.
func (c *SegmentChangesCollectionImpl) SetChangeNumber(segment string, cn int64) {
	c.writeMutex.Lock()
	defer c.writeMutex.Unlock()
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.segmentsTill[segment] = cn
	c.servedTillCaps[segment] = cn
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

// NoChange returns an empty response without Bolt fetch or decode only when since equals the complete durable cursor.
// The history floor and served-till cap are evaluated from cursor metadata under the map lock.
func (c *SegmentChangesCollectionImpl) NoChange(name string, since, historyFloor int64) (*dtos.SegmentChangesDTO, bool) {
	if since < 0 || (historyFloor >= 0 && since < historyFloor) {
		return nil, false
	}
	c.mutex.RLock()
	cursor, exists := c.segmentsTill[name]
	_, hasCap := c.servedTillCaps[name]
	c.mutex.RUnlock()
	if !exists || hasCap || since != cursor {
		return nil, false
	}
	return &dtos.SegmentChangesDTO{Name: name, Since: since, Till: cursor, Added: []string{}, Removed: []string{}}, true
}

var _ SegmentChangesCollection = (*SegmentChangesCollectionImpl)(nil)
