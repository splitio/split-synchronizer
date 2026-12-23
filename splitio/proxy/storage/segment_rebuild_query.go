package storage

// SegmentRebuildPending reports whether a rebuild marker is pending for the segment and, when it is, the marker
// generation. Both values come from a single rebuildState call, so they describe one consistent marker state. It is a
// read-only view of the collection's in-memory state: it takes no publication or mirror-order lock and performs no
// Bolt I/O, so it is safe to call from the fetch path before an upstream request.
func (s *ProxySegmentStorageImpl) SegmentRebuildPending(name string) (generation int64, pending bool) {
	state := s.rebuildState(name)
	if !state.Pending {
		return 0, false
	}
	return state.Marker.Generation, true
}
