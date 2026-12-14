package persistent

import (
	"bytes"
	"encoding/binary"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-toolkit/v5/logging"
	bolt "go.etcd.io/bbolt"
)

const ruleBasedSegmentsChangesCollectionName = "RULE_BASED_SEGMENTS_CHANGES_COLLECTION"

// RBChangesCollection represents a collection of ChangesItem for rule-based segments
type RBChangesCollection struct {
	collection       CollectionWrapper
	changeNumber     int64
	servedTillCap    int64
	hasServedTillCap bool
	mutex            sync.RWMutex
}

// NewRBChangesCollection returns an instance of RBChangesCollection
func NewRBChangesCollection(db DBWrapper, logger logging.LoggerInterface) *RBChangesCollection {
	collection := &BoltDBCollectionWrapper{db: db, name: ruleBasedSegmentsChangesCollectionName, logger: logger}
	result := &RBChangesCollection{collection: collection}
	changeNumber, found, err := collection.loadChangeNumber()
	if err != nil {
		logger.Error("error loading rule-based segment cursor: ", err)
	} else if found {
		result.changeNumber = changeNumber
	}
	servedTillCap, capped, err := collection.loadServedTillCap()
	if err != nil {
		logger.Error("error loading rule-based segment restore cap: ", err)
	} else if capped {
		result.servedTillCap = servedTillCap
		result.hasServedTillCap = true
	}
	return result
}

// Update persists the entity batch and cursor atomically when backed by Bolt.
// Errors are logged, not returned; use UpdateWithError when the caller must stop on a failed write.
func (c *RBChangesCollection) Update(toAdd []dtos.RuleBasedSegmentDTO, toRemove []dtos.RuleBasedSegmentDTO, cn int64) {
	if err := c.UpdateWithError(toAdd, toRemove, cn); err != nil {
		c.collection.Logger().Error("error persisting rule-based segments: ", err)
	}
}

// UpdateWithError is Update returning the write errors instead of logging them.
// The changeNumber advances only after the atomic transaction commits.
func (c *RBChangesCollection) UpdateWithError(
	toAdd []dtos.RuleBasedSegmentDTO,
	toRemove []dtos.RuleBasedSegmentDTO,
	cn int64,
) error {
	items, encoded, err := encodeRBChanges(toAdd, toRemove)
	if err != nil {
		return err
	}

	c.mutex.Lock()
	defer c.mutex.Unlock()
	if atomic, ok := c.collection.(interface {
		saveChangesBatch([]encodedChange, int64) error
	}); ok {
		if err := atomic.saveChangesBatch(encoded, cn); err != nil {
			return fmt.Errorf("saving rule-based segments and cursor: %w", err)
		}
		c.changeNumber = cn
		return nil
	}

	var errs []error
	for idx := range items {
		if err := c.collection.SaveAs([]byte(items[idx].Name), items[idx]); err != nil {
			errs = append(errs, fmt.Errorf("saving rule-based segment %q: %w", items[idx].Name, err))
		}
	}
	// The cursor only advances when every item was stored, so it never gets ahead of the stored data
	if len(errs) == 0 {
		c.changeNumber = cn
	}
	return errors.Join(errs...)
}

// ReplaceAllWithError replaces every stored entity and the cursor in one transaction: entities absent from rbs are removed.
// The cursor advances only after the transaction commits.
func (c *RBChangesCollection) ReplaceAllWithError(rbs []dtos.RuleBasedSegmentDTO, cn int64) error {
	_, encoded, err := encodeRBChanges(rbs, nil)
	if err != nil {
		return err
	}
	wrapper, ok := c.collection.(*BoltDBCollectionWrapper)
	if !ok {
		return errors.New("replacing rule-based segments requires a Bolt collection")
	}

	c.mutex.Lock()
	defer c.mutex.Unlock()
	wrapper.db.Lock()
	defer wrapper.db.Unlock()
	err = wrapper.db.Update(func(tx *bolt.Tx) error {
		if tx.Bucket([]byte(wrapper.name)) != nil {
			if err := tx.DeleteBucket([]byte(wrapper.name)); err != nil {
				return err
			}
		}
		bucket, err := tx.CreateBucket([]byte(wrapper.name))
		if err != nil {
			return err
		}
		for _, item := range encoded {
			if err := bucket.Put(item.key, item.value); err != nil {
				return fmt.Errorf("saving %q: %w", item.key, err)
			}
		}
		metadata, err := tx.CreateBucketIfNotExists([]byte(wrapper.name + "_CURSOR"))
		if err != nil {
			return err
		}
		var cursorBacking [8]byte
		cursorBytes, err := binary.Append(cursorBacking[:0], binary.BigEndian, cn)
		if err != nil {
			return fmt.Errorf("encoding cursor: %w", err)
		}
		return metadata.Put([]byte("changeNumber"), cursorBytes)
	})
	if err != nil {
		return fmt.Errorf("replacing rule-based segments and cursor: %w", err)
	}
	c.changeNumber = cn
	return nil
}

// encodeRBChanges builds the change items and their stored encoding for the given rule-based segments
func encodeRBChanges(toAdd []dtos.RuleBasedSegmentDTO, toRemove []dtos.RuleBasedSegmentDTO) ([]ChangesItem, []encodedChange, error) {
	items := NewChangesItems(len(toAdd) + len(toRemove))
	var errs []error
	process := func(rb *dtos.RuleBasedSegmentDTO) {
		asJSON, err := json.Marshal(rb)
		if err != nil {
			errs = append(errs, fmt.Errorf("encoding rule-based segment %q: %w", rb.Name, err))
			return
		}
		items.Append(ChangesItem{
			ChangeNumber: rb.ChangeNumber,
			Name:         rb.Name,
			Status:       rb.Status,
			JSON:         string(asJSON),
		})
	}

	for _, rb := range toAdd {
		process(&rb)
	}

	for _, rb := range toRemove {
		process(&rb)
	}

	encoded := make([]encodedChange, 0, len(items.items))
	for idx := range items.items {
		value, err := encodeItem(items.items[idx])
		if err != nil {
			errs = append(errs, fmt.Errorf("encoding rule-based segment %q: %w", items.items[idx].Name, err))
			continue
		}
		encoded = append(encoded, encodedChange{key: []byte(items.items[idx].Name), value: value})
	}
	if len(errs) > 0 {
		return nil, nil, errors.Join(errs...)
	}
	return items.items, encoded, nil
}

// FetchAll return a ChangesItem
func (c *RBChangesCollection) FetchAll() ([]dtos.RuleBasedSegmentDTO, error) {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	items, err := c.collection.FetchAll()
	if err != nil {
		return nil, err
	}

	toReturn := make([]dtos.RuleBasedSegmentDTO, 0)

	var decodeBuffer bytes.Buffer
	for _, v := range items {
		var q ChangesItem
		// resets buffer data
		decodeBuffer.Reset()
		decodeBuffer.Write(v)
		dec := gob.NewDecoder(&decodeBuffer)

		errq := dec.Decode(&q)
		if errq != nil {
			c.collection.Logger().Error("decode error:", errq, "|", string(v))
			continue
		}

		var parsed dtos.RuleBasedSegmentDTO
		err := json.Unmarshal([]byte(q.JSON), &parsed)
		if err != nil {
			c.collection.Logger().Error("error decoding feature flag fetched from db: ", err, "|", q.JSON)
			continue
		}
		toReturn = append(toReturn, parsed)
	}

	return toReturn, nil
}

// ChangeNumber returns changeNumber
func (c *RBChangesCollection) ChangeNumber() int64 {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	return c.changeNumber
}

// SetChangeNumber seeds the cursor after stored data was loaded at startup
func (c *RBChangesCollection) SetChangeNumber(cn int64) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.changeNumber = cn
}

// SetRestoreCursor persists the committed cursor and restore cap in one transaction.
func (c *RBChangesCollection) SetRestoreCursor(cn int64) error {
	wrapper, ok := c.collection.(*BoltDBCollectionWrapper)
	if !ok {
		return errors.New("restoring rule-based segment cursor requires a Bolt collection")
	}
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if err := wrapper.saveRestoreCursor(cn); err != nil {
		return fmt.Errorf("saving rule-based segment restore cursor: %w", err)
	}
	c.changeNumber = cn
	c.servedTillCap = cn
	c.hasServedTillCap = true
	return nil
}

func (c *RBChangesCollection) restoreCursorCommitted(cn int64) {
	c.mutex.Lock()
	c.changeNumber = cn
	c.servedTillCap = cn
	c.hasServedTillCap = true
	c.mutex.Unlock()
}

// ServedTillCap returns the persisted restore cap, if one exists.
func (c *RBChangesCollection) ServedTillCap() (int64, bool) {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	return c.servedTillCap, c.hasServedTillCap
}

// ClearServedTillCap removes the persisted cap after the first successful synchronization.
func (c *RBChangesCollection) ClearServedTillCap() error {
	wrapper, ok := c.collection.(*BoltDBCollectionWrapper)
	if !ok {
		return errors.New("clearing rule-based segment restore cap requires a Bolt collection")
	}
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if err := wrapper.clearServedTillCap(); err != nil {
		return fmt.Errorf("clearing rule-based segment restore cap: %w", err)
	}
	c.servedTillCap = 0
	c.hasServedTillCap = false
	return nil
}
