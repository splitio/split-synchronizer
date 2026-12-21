package persistent

import (
	"bytes"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-toolkit/v5/logging"
	bolt "go.etcd.io/bbolt"
)

const splitChangesCollectionName = "SPLIT_CHANGES_COLLECTION"

// SplitChangesCollectionCursorBucket is the Bolt bucket containing feature flag cursor metadata.
const SplitChangesCollectionCursorBucket = splitChangesCollectionName + cursorMetadataSuffix

// SplitChangesCollection represents a collection of SplitChangesItem
type SplitChangesCollection struct {
	collection       CollectionWrapper
	changeNumber     int64
	servedTillCap    int64
	hasServedTillCap bool
	mutex            sync.RWMutex
}

// NewSplitChangesCollection returns an instance of SplitChangesCollection
func NewSplitChangesCollection(db DBWrapper, logger logging.LoggerInterface) *SplitChangesCollection {
	collection := &BoltDBCollectionWrapper{db: db, name: splitChangesCollectionName, logger: logger}
	result := &SplitChangesCollection{collection: collection}
	changeNumber, found, err := collection.loadChangeNumber()
	if err != nil {
		logger.Error("error loading feature flag cursor: ", err)
	} else if found {
		result.changeNumber = changeNumber
	}
	servedTillCap, capped, err := collection.loadServedTillCap()
	if err != nil {
		logger.Error("error loading feature flag restore cap: ", err)
	} else if capped {
		result.servedTillCap = servedTillCap
		result.hasServedTillCap = true
	}
	return result
}

// Update persists the entity batch and cursor atomically.
// Errors are logged, not returned; use UpdateWithError when the caller must stop on a failed write.
func (c *SplitChangesCollection) Update(toAdd []dtos.SplitDTO, toRemove []dtos.SplitDTO, cn int64) {
	if err := c.UpdateWithError(toAdd, toRemove, cn); err != nil {
		c.collection.Logger().Error("error persisting feature flags: ", err)
	}
}

// UpdateWithError is Update returning the write errors instead of logging them.
// The changeNumber advances only after the atomic transaction commits.
func (c *SplitChangesCollection) UpdateWithError(toAdd []dtos.SplitDTO, toRemove []dtos.SplitDTO, cn int64) error {
	encoded, err := encodeChanges(toAdd, toRemove)
	if err != nil {
		return err
	}

	c.mutex.Lock()
	defer c.mutex.Unlock()
	if cn < c.changeNumber {
		return nil
	}
	atomic, ok := c.collection.(interface {
		saveChangesBatch([]encodedChange, int64) error
	})
	if !ok {
		return errors.New("saving feature flags requires atomic batch support")
	}
	if err := atomic.saveChangesBatch(encoded, cn); err != nil {
		return fmt.Errorf("saving feature flags and cursor: %w", err)
	}
	c.changeNumber = cn
	return nil
}

// ReplaceAllWithError replaces every stored entity and the cursor in one transaction: entities absent from splits are removed.
// The cursor advances only after the transaction commits.
func (c *SplitChangesCollection) ReplaceAllWithError(splits []dtos.SplitDTO, cn int64) error {
	encoded, err := encodeChanges(splits, nil)
	if err != nil {
		return err
	}
	wrapper, ok := c.collection.(*BoltDBCollectionWrapper)
	if !ok {
		return errors.New("replacing feature flags requires a Bolt collection")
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
		return wrapper.saveChangeNumberTx(tx, cn)
	})
	if err != nil {
		return fmt.Errorf("replacing feature flags and cursor: %w", err)
	}
	c.changeNumber = cn
	return nil
}

// encodeChanges converts the entity batch into Bolt records.
func encodeChanges(toAdd []dtos.SplitDTO, toRemove []dtos.SplitDTO) ([]encodedChange, error) {
	items := NewChangesItems(len(toAdd) + len(toRemove))
	var errs []error
	process := func(split *dtos.SplitDTO) {
		asJSON, err := json.Marshal(split)
		if err != nil {
			errs = append(errs, fmt.Errorf("encoding feature flag %q: %w", split.Name, err))
			return
		}
		items.Append(ChangesItem{
			ChangeNumber: split.ChangeNumber,
			Name:         split.Name,
			Status:       split.Status,
			JSON:         string(asJSON),
		})
	}

	for _, split := range toAdd {
		process(&split)
	}

	for _, split := range toRemove {
		process(&split)
	}

	encoded := make([]encodedChange, 0, len(items.items))
	for idx := range items.items {
		value, err := encodeItem(items.items[idx])
		if err != nil {
			errs = append(errs, fmt.Errorf("encoding feature flag %q: %w", items.items[idx].Name, err))
			continue
		}
		encoded = append(encoded, encodedChange{key: []byte(items.items[idx].Name), value: value})
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return encoded, nil
}

// FetchAll return a SplitChangesItem
func (c *SplitChangesCollection) FetchAll() ([]dtos.SplitDTO, error) {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	items, err := c.collection.FetchAll()
	if err != nil {
		return nil, err
	}

	toReturn := make([]dtos.SplitDTO, 0)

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

		var parsed dtos.SplitDTO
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
func (c *SplitChangesCollection) ChangeNumber() int64 {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	return c.changeNumber
}

// PublishIfCurrent invokes publish only while the committed cursor still equals cn.
func (c *SplitChangesCollection) PublishIfCurrent(cn int64, publish func()) bool {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	if c.changeNumber != cn {
		return false
	}
	publish()
	return true
}

// SetChangeNumber seeds the cursor after stored data was loaded at startup
func (c *SplitChangesCollection) SetChangeNumber(cn int64) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.changeNumber = cn
}

// SetRestoreCursor persists the committed cursor and restore cap in one transaction.
func (c *SplitChangesCollection) SetRestoreCursor(cn int64) error {
	wrapper, ok := c.collection.(*BoltDBCollectionWrapper)
	if !ok {
		return errors.New("restoring feature flag cursor requires a Bolt collection")
	}
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if err := wrapper.saveRestoreCursor(cn); err != nil {
		return fmt.Errorf("saving feature flag restore cursor: %w", err)
	}
	c.restoreCursorCommittedLocked(cn)
	return nil
}

func (c *SplitChangesCollection) restoreCursorCommittedLocked(cn int64) {
	c.changeNumber = cn
	c.servedTillCap = cn
	c.hasServedTillCap = true
}

// ServedTillCap returns the persisted restore cap, if one exists.
func (c *SplitChangesCollection) ServedTillCap() (int64, bool) {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	return c.servedTillCap, c.hasServedTillCap
}

// ClearServedTillCap removes the persisted cap after the first successful synchronization.
func (c *SplitChangesCollection) ClearServedTillCap() error {
	wrapper, ok := c.collection.(*BoltDBCollectionWrapper)
	if !ok {
		return errors.New("clearing feature flag restore cap requires a Bolt collection")
	}
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if err := wrapper.clearServedTillCap(); err != nil {
		return fmt.Errorf("clearing feature flag restore cap: %w", err)
	}
	c.servedTillCap = 0
	c.hasServedTillCap = false
	return nil
}
