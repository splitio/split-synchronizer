package caching

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

// GenerationIdentity identifies one complete immutable cell generation and revision.
type GenerationIdentity struct {
	// Cell is the exact resolved cell reference.
	Cell string
	// Generation is the immutable generation number.
	Generation uint64
	// Revision orders publications within one generation.
	Revision uint64
	// Spec is the flag representation specification.
	Spec string
}

// RequestIdentity contains the handler-equivalent request attributes that affect a response.
type RequestIdentity struct {
	// Route is the registered handler route.
	Route string
	// Path is the concrete request path.
	Path string
	// Query contains the request query values before canonicalization.
	Query url.Values
	// Selection is the effective flag-set selection.
	Selection []string
	// Representation identifies the handler's concrete response representation.
	Representation string
	// Encoding is the requested final response encoding.
	Encoding string
}

// GenerationKey is the complete cache and flight identity for one final encoded response.
type GenerationKey struct {
	GenerationIdentity
	// Route is the registered handler route.
	Route string
	// Path is the concrete request path.
	Path string
	// Query is the canonical encoded query identity.
	Query string
	// Selection is the canonical effective flag-set selection.
	Selection string
	// Representation identifies the concrete response representation.
	Representation string
	// Encoding is the normalized final response encoding.
	Encoding string
}

// CursorBounds contains every complete upper cursor bound for a generation.
type CursorBounds map[string]int64

// Equal reports whether two complete cursor-bound sets are equivalent.
func (b CursorBounds) Equal(other CursorBounds) bool {
	if len(b) != len(other) {
		return false
	}
	for name, cursor := range b {
		value, ok := other[name]
		if !ok || value != cursor {
			return false
		}
	}
	return true
}

func cloneCursorBounds(bounds CursorBounds) CursorBounds {
	if bounds == nil {
		return nil
	}
	cloned := make(CursorBounds, len(bounds))
	for name, cursor := range bounds {
		cloned[name] = cursor
	}
	return cloned
}

// GenerationResponse is an immutable final response candidate.
type GenerationResponse struct {
	// Key is the complete cache and flight identity.
	Key GenerationKey
	// UpperCursors contains the complete generation cursor bounds.
	UpperCursors CursorBounds
	// StatusCode is the final HTTP status.
	StatusCode int
	// Header is the final response header owned by the response.
	Header http.Header
	// Body is the final encoded response body owned by the response.
	Body []byte
	// Successful marks an eligible successful result.
	Successful bool
	// Negative marks a negative SDK result that must not be retained as success.
	Negative bool
	// Flushed records whether the final response requires an explicit flush.
	Flushed bool
}

// Clone returns a response with no mutable slices or maps shared with the receiver.
func (r GenerationResponse) Clone() GenerationResponse {
	cloned := r
	cloned.UpperCursors = cloneCursorBounds(r.UpperCursors)
	cloned.Header = r.Header.Clone()
	cloned.Body = append([]byte(nil), r.Body...)
	return cloned
}

// RetainedGenerationResponseSize accounts for every variable-length value retained by a cache entry.
func RetainedGenerationResponseSize(response GenerationResponse) int64 {
	size := int64(len(response.Body))
	for _, value := range []string{
		response.Key.Cell,
		response.Key.Spec,
		response.Key.Route,
		response.Key.Path,
		response.Key.Query,
		response.Key.Selection,
		response.Key.Representation,
		response.Key.Encoding,
	} {
		size += int64(len(value))
	}
	for name, values := range response.Header {
		size += int64(len(name))
		for _, value := range values {
			size += int64(len(value))
		}
	}
	for name := range response.UpperCursors {
		size += int64(len(name))
	}
	return size
}

// NewGenerationKey validates and canonicalizes handler-equivalent request inputs.
func NewGenerationKey(identity GenerationIdentity, request RequestIdentity) (GenerationKey, error) {
	if identity.Cell == "" || identity.Spec == "" {
		return GenerationKey{}, errors.New("generation cache: incomplete generation identity")
	}
	if request.Route == "" || request.Path == "" || request.Representation == "" {
		return GenerationKey{}, errors.New("generation cache: incomplete request identity")
	}
	encoding := strings.ToLower(strings.TrimSpace(request.Encoding))
	if encoding == "" {
		encoding = "identity"
	}
	if encoding != "identity" && encoding != "gzip" {
		return GenerationKey{}, fmt.Errorf("generation cache: unsupported final encoding %q", encoding)
	}

	query := make(url.Values, len(request.Query))
	for name, values := range request.Query {
		if name == "" || len(values) == 0 {
			return GenerationKey{}, errors.New("generation cache: empty query name or value list")
		}
		query[name] = append([]string(nil), values...)
	}
	for _, name := range []string{"since", "rbSince", "s", "sets"} {
		if len(query[name]) > 1 {
			return GenerationKey{}, fmt.Errorf("generation cache: duplicate scalar query %q", name)
		}
	}

	querySelection, err := canonicalFlagSets(query["sets"])
	if err != nil {
		return GenerationKey{}, err
	}
	selection, err := canonicalFlagSets(request.Selection)
	if err != nil {
		return GenerationKey{}, err
	}
	if querySelection != "" && selection != "" && querySelection != selection {
		return GenerationKey{}, errors.New("generation cache: query and effective flag-set selection differ")
	}
	if selection == "" {
		selection = querySelection
	}
	if querySelection != "" {
		query.Set("sets", selection)
	}
	for name, values := range query {
		if name == "sets" {
			continue
		}
		sort.Strings(values)
		query[name] = values
	}

	return GenerationKey{
		GenerationIdentity: identity,
		Route:              request.Route,
		Path:               request.Path,
		Query:              query.Encode(),
		Selection:          selection,
		Representation:     request.Representation,
		Encoding:           encoding,
	}, nil
}

func canonicalFlagSets(values []string) (string, error) {
	unique := make(map[string]struct{})
	for _, value := range values {
		for _, set := range strings.Split(value, ",") {
			if set == "" || strings.TrimSpace(set) != set {
				return "", errors.New("generation cache: invalid empty or padded flag set")
			}
			unique[set] = struct{}{}
		}
	}
	sets := make([]string, 0, len(unique))
	for set := range unique {
		sets = append(sets, set)
	}
	sort.Strings(sets)
	return strings.Join(sets, ","), nil
}
