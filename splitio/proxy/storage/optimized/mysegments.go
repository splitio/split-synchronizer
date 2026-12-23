package optimized

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/splitio/go-toolkit/v5/datastructures/set"
)

// MySegmentsCache defines the interface for a per-user optimized segment storage
type MySegmentsCache interface {
	Update(name string, toAdd *set.ThreadUnsafeSet, toRemove *set.ThreadUnsafeSet) error
	SegmentsForUser(key string) []string
	KeyCount() int
	KeysForSegment(segment string) []string
}

// MySegmentsCacheImpl implements the MySegmentsCache interface
type MySegmentsCacheImpl struct {
	mySegments map[string][]string
	mutex      *sync.RWMutex
}

// NewMySegmentsCache constructs a new MySegments cache
func NewMySegmentsCache() *MySegmentsCacheImpl {
	return &MySegmentsCacheImpl{
		mySegments: make(map[string][]string),
		mutex:      &sync.RWMutex{},
	}
}

// KeyCount retuns the amount of keys who belong to at least one segment
func (m *MySegmentsCacheImpl) KeyCount() int {
	m.mutex.RLock()
	defer m.mutex.RUnlock()
	return len(m.mySegments)
}

// KeysForSegment returns a snapshot of every active member of segment.
func (m *MySegmentsCacheImpl) KeysForSegment(segment string) []string {
	m.mutex.RLock()
	defer m.mutex.RUnlock()
	keys := make([]string, 0)
	for key, segments := range m.mySegments {
		if m.isInSegment(segment, segments) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

// SegmentsForUser returns the list of segments a certain user belongs to
func (m *MySegmentsCacheImpl) SegmentsForUser(key string) []string {
	m.mutex.RLock()
	defer m.mutex.RUnlock()
	userSegments, ok := m.mySegments[key]
	if !ok {
		return []string{}
	}
	return userSegments
}

// Update adds and removes segments to keys. Removals are applied first so that
// a key present in both lists ends up with the segment (add wins), matching Bolt
// and go-split-commons.
func (m *MySegmentsCacheImpl) Update(name string, toAdd *set.ThreadUnsafeSet, toRemove *set.ThreadUnsafeSet) error {
	m.mutex.Lock()
	defer m.mutex.Unlock()

	invalidAdded := []string{}
	invalidRemoved := []string{}
	for _, key := range toAdd.List() {
		if _, ok := key.(string); !ok {
			invalidAdded = append(invalidAdded, fmt.Sprintf("%T::%+v", key, key))
		}
	}
	for _, key := range toRemove.List() {
		if _, ok := key.(string); !ok {
			invalidRemoved = append(invalidRemoved, fmt.Sprintf("%T::%+v", key, key))
		}
	}
	if len(invalidAdded) > 0 || len(invalidRemoved) > 0 {
		return fmt.Errorf("invalid added and removed keys found: %s // %s",
			strings.Join(invalidAdded, ","), strings.Join(invalidRemoved, ","))
	}

	for _, removedKey := range toRemove.List() {
		m.removeSegmentForUser(removedKey.(string), name)
	}
	for _, addedKey := range toAdd.List() {
		m.addSegmentToUser(addedKey.(string), name)
	}
	return nil
}

func (m *MySegmentsCacheImpl) addSegmentToUser(key string, segment string) {
	toAdd := []string{segment}
	userSegments, ok := m.mySegments[key]
	if ok {
		if m.isInSegment(segment, userSegments) {
			return
		}
		toAdd = append(userSegments, toAdd...)
	}
	m.mySegments[key] = toAdd
}

func (m *MySegmentsCacheImpl) removeSegmentForUser(key string, segment string) {
	userSegments, ok := m.mySegments[key]
	if !ok {
		return
	}
	toUpdate := make([]string, 0)
	for _, s := range userSegments {
		if s != segment {
			toUpdate = append(toUpdate, s)
		}
	}
	if len(toUpdate) == 0 {
		delete(m.mySegments, key)
		return
	}
	m.mySegments[key] = toUpdate
}

func (m *MySegmentsCacheImpl) isInSegment(segment string, segments []string) bool {
	for _, s := range segments {
		if s == segment {
			return true
		}
	}
	return false
}
