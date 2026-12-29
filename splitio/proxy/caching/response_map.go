package caching

import "sync"

// ResponseMap is a generation-owned bounded response map.
// The mutex guards entries and bytes; cloning and charging happen outside it.
type ResponseMap struct {
	mu         sync.Mutex
	entries    map[GenerationKey]GenerationResponse
	maxEntries int
	maxBytes   int64
	bytes      int64
}

// NewResponseMap constructs a bounded response map. Non-positive limits
// produce a map that safely refuses all insertions.
func NewResponseMap(maxEntries int, maxBytes int64) *ResponseMap {
	return &ResponseMap{
		entries:    make(map[GenerationKey]GenerationResponse),
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
	}
}

// Stats reports the retained entry count and byte size.
func (m *ResponseMap) Stats() (entries int, bytes int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.entries), m.bytes
}

// Get returns a deep copy of the response for key.
func (m *ResponseMap) Get(key GenerationKey) (GenerationResponse, bool) {
	response, hit, _ := m.GetCharged(key, nil)
	return response, hit
}

// GetCharged charges the retained response size before cloning it.
// A charge refusal reports the hit and returns no response copy.
func (m *ResponseMap) GetCharged(key GenerationKey, charge func(int64) error) (GenerationResponse, bool, error) {
	m.mu.Lock()
	response, hit := m.entries[key]
	m.mu.Unlock()
	if !hit {
		return GenerationResponse{}, false, nil
	}
	clone, err := cloneGenerationResponseCharged(response, charge)
	if err != nil {
		return GenerationResponse{}, true, err
	}
	return clone, true, nil
}

// Put stores a deep copy of a successful, non-negative 2xx response.
// It returns false without evicting an existing entry when a limit is full.
func (m *ResponseMap) Put(response GenerationResponse) bool {
	if !response.Successful || response.Negative || response.StatusCode < 200 || response.StatusCode >= 300 {
		return false
	}
	if m.maxEntries <= 0 || m.maxBytes <= 0 {
		return false
	}
	size := RetainedGenerationResponseSize(response)
	if size > m.maxBytes {
		return false
	}
	candidate := response.Clone()

	m.mu.Lock()
	defer m.mu.Unlock()
	previous, replacing := m.entries[response.Key]
	if !replacing && len(m.entries) >= m.maxEntries {
		return false
	}
	bytesWithoutPrevious := m.bytes
	if replacing {
		bytesWithoutPrevious -= RetainedGenerationResponseSize(previous)
	}
	if bytesWithoutPrevious > m.maxBytes-size {
		return false
	}
	m.entries[response.Key] = candidate
	m.bytes = bytesWithoutPrevious + size
	return true
}
