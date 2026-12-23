package persistent

import (
	"bytes"
	"encoding/gob"
	"errors"
	"fmt"
	"sync"

	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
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
	Name               string
	Keys               map[string]SegmentKey
	ExactCursorPresent bool
	ExactCursor        int64
	FloorPresent       bool
	Floor              int64
	FloorOrigin        string
	RebuildGeneration  int64
	RebuildTill        int64
	RebuildDigest      string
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
	segmentsTill   map[string]int64
	logger         logging.LoggerInterface
	mutex          sync.RWMutex
	rebuilds       CollectionWrapper
	rebuildMarkers map[string]SegmentRebuildMarker
	floors         map[string]SegmentHistoryFloor
}

func (c *SegmentChangesCollectionImpl) initialize() error {
	all, err := c.FetchAll()
	if err != nil {
		// TODO
		return err
	}

	tills := make(map[string]int64)
	floors := make(map[string]SegmentHistoryFloor)
	for _, segment := range all {
		tills[segment.Name] = segmentCursor(segment)
		if segment.FloorPresent {
			floors[segment.Name] = segmentHistoryFloor(segment)
		}
	}

	c.segmentsTill = tills
	c.floors = floors
	return nil
}

// NewSegmentChangesCollection returns an instance of SegmentChangesCollection
func NewSegmentChangesCollection(db DBWrapper, logger logging.LoggerInterface) *SegmentChangesCollectionImpl {
	collection := &SegmentChangesCollectionImpl{
		collection:     &BoltDBCollectionWrapper{db: db, name: segmentChangesCollectionName, logger: logger},
		segmentsTill:   make(map[string]int64, 0),
		logger:         logger,
		rebuilds:       &BoltDBCollectionWrapper{db: db, name: segmentRebuildCollectionName, logger: logger},
		rebuildMarkers: make(map[string]SegmentRebuildMarker),
		floors:         make(map[string]SegmentHistoryFloor),
	}
	collection.initialize()
	if err := collection.initializeRebuildMarkers(); err != nil {
		logger.Error("error initializing segment rebuild markers:", err)
	}
	return collection
}

// Update persists a segmentChanges update
func (c *SegmentChangesCollectionImpl) Update(name string, toAdd *set.ThreadUnsafeSet, toRemove *set.ThreadUnsafeSet, cn int64) error {
	return c.update(name, toAdd, toRemove, cn, false)
}

func (c *SegmentChangesCollectionImpl) update(name string, toAdd *set.ThreadUnsafeSet, toRemove *set.ThreadUnsafeSet, cn int64, deferClear bool) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	marker, rebuilding := c.rebuildMarkers[name]
	var segmentItem *SegmentChangesItem
	var err error
	if rebuilding {
		segmentItem = &SegmentChangesItem{Name: name, Keys: make(map[string]SegmentKey, toAdd.Size()+toRemove.Size())}
	} else {
		segmentItem, err = c.fetch(name)
		if errors.Is(err, ErrSegmentUnreadable) {
			c.logger.Error(fmt.Sprintf("segment %s is unreadable, preparing a full rebuild: %s", name, err))
			if _, markerErr := c.ensureSegmentRebuildMarker(name); markerErr != nil {
				return fmt.Errorf("persisting rebuild marker for segment %s: %w (read error: %v): %w", name, markerErr, err, ErrSegmentUnreadable)
			}
			if delErr := c.collection.Delete([]byte(name)); delErr != nil {
				c.logger.Error(fmt.Sprintf("segment %s could not be dropped: %s", name, delErr))
				return fmt.Errorf("error dropping unreadable segment %s: %w (read error: %v): %w", name, delErr, err, ErrSegmentUnreadable)
			}
			delete(c.segmentsTill, name)
			return fmt.Errorf("error reading segment %s before update, it will be rebuilt: %w", name, err)
		}
		if err != nil && !errors.Is(err, ErrorKeyNotFound) && !errors.Is(err, ErrorBucketNotFound) {
			return fmt.Errorf("error reading segment %s before update: %w", name, err)
		}
		if segmentItem == nil {
			segmentItem = &SegmentChangesItem{Name: name, Keys: make(map[string]SegmentKey, toAdd.Size()+toRemove.Size())}
		}
	}

	added := make([]string, 0, toAdd.Size())
	removed := make([]string, 0, toRemove.Size())
	for _, removedKey := range toRemove.List() {
		strKey, ok := removedKey.(string)
		if !ok {
			c.logger.Error(fmt.Sprintf("skipping non-string key when updating segment %s: %T::%+v", name, removedKey, removedKey))
			continue
		}
		c.logger.Debug("Removing", strKey, "from", name)
		removed = append(removed, strKey)
		segmentItem.Keys[strKey] = SegmentKey{Name: strKey, Removed: true, ChangeNumber: cn}
	}
	for _, addedKey := range toAdd.List() {
		strKey, ok := addedKey.(string)
		if !ok {
			c.logger.Error(fmt.Sprintf("skipping non-string key when updating segment %s: %T::%+v", name, addedKey, addedKey))
			continue
		}
		c.logger.Debug("Adding", strKey, "in", name)
		added = append(added, strKey)
		segmentItem.Keys[strKey] = SegmentKey{Name: strKey, Removed: false, ChangeNumber: cn}
	}

	segmentItem.ExactCursorPresent = true
	segmentItem.ExactCursor = cn
	if rebuilding {
		segmentItem.FloorPresent = true
		segmentItem.Floor = cn
		segmentItem.FloorOrigin = SegmentFloorOriginRebuild
		segmentItem.RebuildGeneration = marker.Generation
		segmentItem.RebuildTill = cn
		segmentItem.RebuildDigest = SegmentRebuildDigest(name, added, removed)
	}
	if err = c.collection.SaveAs([]byte(name), segmentItem); err != nil {
		return fmt.Errorf("error saving segment changes to bolt: %w", err)
	}
	if rebuilding {
		c.floors[name] = segmentHistoryFloor(*segmentItem)
		if !deferClear {
			if err := c.clearSegmentRebuildMarkerLocked(name, marker.Generation); err != nil {
				return fmt.Errorf("error clearing rebuild marker for segment %s: %w", name, err)
			}
		}
	}
	c.segmentsTill[name] = cn
	return nil
}

// Restore stores the item as-is in one Bolt transaction, keeping each key's ChangeNumber
// and Removed flag (tombstones included).
// The segment's change number is the highest key change number, or zero when there are no keys.
func (c *SegmentChangesCollectionImpl) Restore(item SegmentChangesItem) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	if err := c.collection.SaveAs([]byte(item.Name), &item); err != nil {
		return fmt.Errorf("error restoring segment changes to bolt: %w", err)
	}
	c.segmentsTill[item.Name] = segmentCursor(item)
	c.updateFloorViewLocked(item)
	return nil
}

// Fetch return a SegmentChangesItem
func (c *SegmentChangesCollectionImpl) Fetch(name string) (*SegmentChangesItem, error) {
	c.mutex.RLock()
	item, err := c.collection.FetchBy([]byte(name))
	c.mutex.RUnlock()
	if err != nil {
		return nil, err
	}
	return decodeSegmentItem(name, item)
}

// fetch must be called with c.mutex held (read or write)
func (c *SegmentChangesCollectionImpl) fetch(name string) (*SegmentChangesItem, error) {
	item, err := c.collection.FetchBy([]byte(name))
	if err != nil {
		return nil, err
	}
	return decodeSegmentItem(name, item)
}

// decodeSegmentItem decodes gob bytes returned by FetchBy. It does not touch shared state.
func decodeSegmentItem(name string, item []byte) (*SegmentChangesItem, error) {
	var decodeBuffer bytes.Buffer
	decodeBuffer.Write(item)
	dec := gob.NewDecoder(&decodeBuffer)

	var q SegmentChangesItem
	errq := dec.Decode(&q)
	if errq != nil {
		return nil, fmt.Errorf("decoding segment %s: %w: %w", name, errq, ErrSegmentUnreadable)
	}
	return &q, nil
}

// FetchAll return a list of SegmentChangesItem
func (c *SegmentChangesCollectionImpl) FetchAll() ([]SegmentChangesItem, error) {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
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
	if _, pending := c.rebuildMarkers[segment]; pending {
		return -1
	}
	value, exists := c.segmentsTill[segment]
	if exists {
		return value
	}
	return -1
}

// SetChangeNumber returns changeNumber
func (c *SegmentChangesCollectionImpl) SetChangeNumber(segment string, cn int64) {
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
