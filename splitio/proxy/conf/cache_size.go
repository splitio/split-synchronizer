package conf

import (
	"bytes"
	"encoding/json"
	"fmt"
)

const (
	// CacheSizeSourceUnspecified indicates a configuration that did not pass through default population.
	CacheSizeSourceUnspecified int64 = iota
	// CacheSizeSourceDefault indicates the value populated from the s-def tag.
	CacheSizeSourceDefault
	// CacheSizeSourceExplicit indicates a value supplied by JSON, CLI, or the setter.
	CacheSizeSourceExplicit

	// DefaultHTTPCacheSize is the legacy HTTP cache entry capacity.
	DefaultHTTPCacheSize = 1000000
)

// SetHTTPCacheSize records an explicitly selected HTTP cache size.
func (s *Server) SetHTTPCacheSize(size int64) {
	s.CacheSize = size
	s.CacheSizeSource = CacheSizeSourceExplicit
}

// SelectedHTTPCacheSize returns zero for the implicit legacy default and the exact value otherwise.
func (s *Server) SelectedHTTPCacheSize() int64 {
	if s.CacheSize == 0 {
		return 0
	}
	if s.CacheSizeSource == CacheSizeSourceDefault && s.CacheSize == DefaultHTTPCacheSize {
		return 0
	}
	return s.CacheSize
}

// UnmarshalJSON tracks whether httpCacheSize was explicitly present without exposing that metadata.
func (s *Server) UnmarshalJSON(data []byte) error {
	type serverAlias Server

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if _, ok := fields["-"]; ok {
		return fmt.Errorf("json: unknown field %q", "-")
	}

	decoded := serverAlias(*s)
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*s = Server(decoded)

	if raw, ok := fields["httpCacheSize"]; ok && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		s.CacheSizeSource = CacheSizeSourceExplicit
	}
	return nil
}

// PrepareDefaultConfig writes an explicit zero so generated defaults retain the implicit legacy capacity.
func (m *Main) PrepareDefaultConfig() {
	m.Server.CacheSize = 0
}
