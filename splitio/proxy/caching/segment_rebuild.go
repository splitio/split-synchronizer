package caching

import (
	"fmt"
	"sync"
	"time"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/service"
)

const segmentRebuildMaxAttempts = 3

// segmentRebuildBackoff is the sleep applied after the first and second failed attempts of one invocation.
var segmentRebuildBackoff = [segmentRebuildMaxAttempts - 1]time.Duration{100 * time.Millisecond, 200 * time.Millisecond}

// SegmentRebuildExhaustedError is returned for one sync invocation when a pending rebuild could not be published
// after every bounded attempt. The marker and history floor stay in place for the next scheduled invocation.
type SegmentRebuildExhaustedError struct {
	Segment  string
	Attempts int
}

func (e *SegmentRebuildExhaustedError) Error() string {
	return fmt.Sprintf("segment %s rebuild was not published after %d attempts", e.Segment, e.Attempts)
}

type segmentRebuildPendingQuery interface {
	SegmentRebuildPending(name string) (generation int64, pending bool)
}

type segmentRebuildRegistrar interface {
	RegisterSegmentRebuild(name string, generation, till int64, added, removed []string) error
}

type segmentRebuildStaleReader interface {
	SegmentRebuildStaleKeys(name string, generation int64) []string
}

type segmentRebuildStorage interface {
	segmentRebuildPendingQuery
	segmentRebuildRegistrar
	segmentRebuildStaleReader
}

// requireSegmentRebuildStorage checks every capability the rebuild path needs and names the missing one.
func requireSegmentRebuildStorage(store any) (segmentRebuildStorage, error) {
	if _, ok := store.(segmentRebuildPendingQuery); !ok {
		return nil, fmt.Errorf("segment storage %T does not expose a pending rebuild marker query", store)
	}
	if _, ok := store.(segmentRebuildRegistrar); !ok {
		return nil, fmt.Errorf("segment storage %T does not accept rebuild registrations", store)
	}
	if _, ok := store.(segmentRebuildStaleReader); !ok {
		return nil, fmt.Errorf("segment storage %T does not expose rebuild stale keys", store)
	}
	return store.(segmentRebuildStorage), nil
}

// cursorAdvancingSegmentFetcher forces from -1 fetches while a rebuild marker is pending and registers the response.
// Attempts are counted per sync invocation, identified by the request params the pinned updater reuses for its loop.
type cursorAdvancingSegmentFetcher struct {
	wrapped service.SegmentFetcher
	storage segmentRebuildStorage
	sleep   func(time.Duration)

	mu         sync.Mutex
	attempts   map[*service.SegmentRequestParams]int
	registered map[string]int64
}

func newCursorAdvancingSegmentFetcher(wrapped service.SegmentFetcher, storage segmentRebuildStorage, sleep func(time.Duration)) *cursorAdvancingSegmentFetcher {
	return &cursorAdvancingSegmentFetcher{
		wrapped:    wrapped,
		storage:    storage,
		sleep:      sleep,
		attempts:   make(map[*service.SegmentRequestParams]int),
		registered: make(map[string]int64),
	}
}

func (f *cursorAdvancingSegmentFetcher) resetAttempts(params *service.SegmentRequestParams) {
	f.mu.Lock()
	delete(f.attempts, params)
	f.mu.Unlock()
}

// Fetch implements service.SegmentFetcher.
func (f *cursorAdvancingSegmentFetcher) Fetch(name string, params *service.SegmentRequestParams) (*dtos.SegmentChangesDTO, error) {
	generation, pending := f.storage.SegmentRebuildPending(name)
	if !pending {
		f.resetAttempts(params)
		return f.wrapped.Fetch(name, params)
	}

	f.mu.Lock()
	done := f.attempts[params]
	if done >= segmentRebuildMaxAttempts {
		delete(f.attempts, params)
		f.mu.Unlock()
		return nil, &SegmentRebuildExhaustedError{Segment: name, Attempts: done}
	}
	f.attempts[params] = done + 1
	f.mu.Unlock()
	if done > 0 {
		f.sleep(segmentRebuildBackoff[done-1])
	}

	changes, err := f.wrapped.Fetch(name, params.WithChangeNumber(-1))
	if err != nil {
		f.resetAttempts(params)
		return nil, err
	}
	if err := f.storage.RegisterSegmentRebuild(name, generation, changes.Till, changes.Added, changes.Removed); err != nil {
		f.resetAttempts(params)
		return nil, fmt.Errorf("registering segment %s rebuild response: %w", name, err)
	}
	f.mu.Lock()
	f.registered[name] = generation
	if changes.Till == changes.Since {
		delete(f.attempts, params)
	}
	f.mu.Unlock()
	return changes, nil
}

// takePublished returns the stale keys of the authenticated rebuilds registered for name that were published since
// the last call. An empty name drains every segment. Registrations that were never published yield no keys.
func (f *cursorAdvancingSegmentFetcher) takePublished(name string) []string {
	f.mu.Lock()
	taken := make(map[string]int64)
	for registeredName, generation := range f.registered {
		if name == "" || name == registeredName {
			taken[registeredName] = generation
			delete(f.registered, registeredName)
		}
	}
	f.mu.Unlock()

	var stale []string
	for registeredName, generation := range taken {
		stale = append(stale, f.storage.SegmentRebuildStaleKeys(registeredName, generation)...)
	}
	return stale
}
