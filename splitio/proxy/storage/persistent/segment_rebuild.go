package persistent

import (
	"bytes"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/splitio/go-toolkit/v5/datastructures/set"
)

// Segment rebuild floor origins persisted with segment records.
const (
	SegmentFloorOriginRebuild        = "rebuild"
	SegmentFloorOriginRestoredCursor = "restored-cursor"
)

const segmentRebuildCollectionName = "SEGMENT_REBUILD_COLLECTION"

// SegmentRebuildMarker is the durable state required before an unreadable record can be deleted.
type SegmentRebuildMarker struct {
	Name             string
	Generation       int64
	HighWaterPresent bool
	HighWater        int64
}

// SegmentHistoryFloor describes the oldest cursor that can be served locally.
type SegmentHistoryFloor struct {
	Present           bool
	Value             int64
	Origin            string
	RebuildGeneration int64
	RebuildTill       int64
	RebuildDigest     string
}

// SegmentRebuildState is an immutable snapshot of a segment's rebuild marker and history floor.
type SegmentRebuildState struct {
	Pending bool
	Marker  SegmentRebuildMarker
	Floor   SegmentHistoryFloor
}

// SegmentRebuildCollection exposes rebuild state without changing SegmentChangesCollection.
type SegmentRebuildCollection interface {
	SegmentRebuildState(segment string) SegmentRebuildState
	PendingSegmentRebuilds() []string
}

// SegmentRebuildDigest returns the deterministic identity of a full rebuild payload.
func SegmentRebuildDigest(name string, added, removed []string) string {
	sortedAdded := append([]string(nil), added...)
	sortedRemoved := append([]string(nil), removed...)
	sort.Strings(sortedAdded)
	sort.Strings(sortedRemoved)
	var payload strings.Builder
	write := func(value string) {
		payload.WriteString(strconv.Itoa(len(value)))
		payload.WriteString(":")
		payload.WriteString(value)
		payload.WriteString(";")
	}
	write(name)
	write(strconv.Itoa(len(sortedAdded)))
	for _, key := range sortedAdded {
		write(key)
	}
	write(strconv.Itoa(len(sortedRemoved)))
	for _, key := range sortedRemoved {
		write(key)
	}
	sum := sha256.Sum256([]byte(payload.String()))
	return hex.EncodeToString(sum[:])
}

// SegmentRebuildState returns the current in-memory rebuild state for segment.
func (c *SegmentChangesCollectionImpl) SegmentRebuildState(segment string) SegmentRebuildState {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	marker, pending := c.rebuildMarkers[segment]
	return SegmentRebuildState{Pending: pending, Marker: marker, Floor: c.floors[segment]}
}

// PendingSegmentRebuilds returns the names of all pending rebuilds.
func (c *SegmentChangesCollectionImpl) PendingSegmentRebuilds() []string {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	names := make([]string, 0, len(c.rebuildMarkers))
	for name := range c.rebuildMarkers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// EnsureSegmentRebuild opens or reuses a durable pending marker without deleting the segment record.
func (c *SegmentChangesCollectionImpl) EnsureSegmentRebuild(segment string) (SegmentRebuildMarker, error) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.ensureSegmentRebuildMarker(segment)
}

// UpdateSegmentRebuild saves a full rebuild but leaves its marker pending for explicit publication completion.
func (c *SegmentChangesCollectionImpl) UpdateSegmentRebuild(name string, toAdd *set.ThreadUnsafeSet, toRemove *set.ThreadUnsafeSet, cn int64) error {
	return c.update(name, toAdd, toRemove, cn, true)
}

// ClearSegmentRebuild clears a pending marker only when its generation matches.
func (c *SegmentChangesCollectionImpl) ClearSegmentRebuild(segment string, generation int64) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.clearSegmentRebuildMarkerLocked(segment, generation)
}

func (c *SegmentChangesCollectionImpl) clearSegmentRebuildMarkerLocked(segment string, generation int64) error {
	marker, ok := c.rebuildMarkers[segment]
	if !ok {
		return fmt.Errorf("segment %s has no pending rebuild", segment)
	}
	if marker.Generation != generation {
		return fmt.Errorf("segment %s rebuild generation %d does not match pending generation %d", segment, generation, marker.Generation)
	}
	if err := c.rebuilds.Delete([]byte(segment)); err != nil {
		return err
	}
	delete(c.rebuildMarkers, segment)
	return nil
}

// ensureSegmentRebuildMarker persists a marker before any unreadable record deletion.
// The caller must hold c.mutex for writing.
func (c *SegmentChangesCollectionImpl) ensureSegmentRebuildMarker(segment string) (SegmentRebuildMarker, error) {
	if marker, ok := c.rebuildMarkers[segment]; ok {
		return marker, nil
	}
	marker := SegmentRebuildMarker{Name: segment, Generation: c.floors[segment].RebuildGeneration + 1}
	if highWater, ok := c.segmentsTill[segment]; ok {
		marker.HighWaterPresent = true
		marker.HighWater = highWater
	}
	if err := c.rebuilds.SaveAs([]byte(segment), &marker); err != nil {
		return SegmentRebuildMarker{}, err
	}
	c.rebuildMarkers[segment] = marker
	return marker, nil
}

// segmentCursor returns the exact committed cursor when present, or the legacy key maximum.
func segmentCursor(item SegmentChangesItem) int64 {
	if item.ExactCursorPresent {
		return item.ExactCursor
	}
	var cursor int64
	for _, key := range item.Keys {
		if key.ChangeNumber > cursor {
			cursor = key.ChangeNumber
		}
	}
	return cursor
}

func segmentHistoryFloor(item SegmentChangesItem) SegmentHistoryFloor {
	return SegmentHistoryFloor{
		Present: item.FloorPresent, Value: item.Floor, Origin: item.FloorOrigin,
		RebuildGeneration: item.RebuildGeneration, RebuildTill: item.RebuildTill, RebuildDigest: item.RebuildDigest,
	}
}

// updateFloorViewLocked applies the durable floor only after its record save succeeds.
func (c *SegmentChangesCollectionImpl) updateFloorViewLocked(item SegmentChangesItem) {
	if item.FloorPresent {
		c.floors[item.Name] = segmentHistoryFloor(item)
		return
	}
	delete(c.floors, item.Name)
}

func (c *SegmentChangesCollectionImpl) initializeRebuildMarkers() error {
	items, err := c.rebuilds.FetchAll()
	if errors.Is(err, ErrorBucketNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	markers := make(map[string]SegmentRebuildMarker, len(items))
	for _, raw := range items {
		var marker SegmentRebuildMarker
		if err := gob.NewDecoder(bytes.NewReader(raw)).Decode(&marker); err != nil {
			c.logger.Error("decode segment rebuild marker:", err)
			continue
		}
		markers[marker.Name] = marker
	}
	c.rebuildMarkers = markers
	return nil
}

var _ SegmentRebuildCollection = (*SegmentChangesCollectionImpl)(nil)
