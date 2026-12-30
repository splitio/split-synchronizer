package proxy

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"

	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/service"
	"github.com/splitio/go-split-commons/v10/service/api/specs"
	bolt "go.etcd.io/bbolt"
)

func nextCellGeneration(db persistent.DBWrapper) (int64, error) {
	if db == nil {
		return 0, errors.New("cell generation requires durable storage")
	}
	manifest, err := storage.ReadGenerationManifest(db)
	if errors.Is(err, storage.ErrGenerationManifestMissing) {
		return 1, nil
	}
	if err != nil {
		return 0, fmt.Errorf("reading durable generation: %w", err)
	}
	if manifest.Generation >= uint64(math.MaxInt64) {
		return 0, fmt.Errorf("durable generation %d cannot advance within int64", manifest.Generation)
	}
	return int64(manifest.Generation) + 1, nil
}

// cloneCellDatabase copies every bucket of source into a new private in-memory database, so a candidate starts as a
// complete copy of the serving state. The reserved manifest bucket is never copied.
func cloneCellDatabase(source persistent.DBWrapper) (*persistent.BoltDBWrapper, error) {
	clone, err := newBoltWrapper(persistent.BoltInMemoryMode, nil)
	if err != nil {
		return nil, err
	}
	copyErr := source.View(func(sourceTx *bolt.Tx) error {
		return clone.Update(func(cloneTx *bolt.Tx) error {
			return sourceTx.ForEach(func(name []byte, bucket *bolt.Bucket) error {
				if string(name) == generationManifestBucketName {
					return nil
				}
				created, err := cloneTx.CreateBucketIfNotExists(name)
				if err != nil {
					return err
				}
				if err := created.SetSequence(bucket.Sequence()); err != nil {
					return err
				}
				return bucket.ForEach(func(key, value []byte) error {
					if value == nil {
						return fmt.Errorf("nested bucket %q is not supported in a cell generation", name)
					}
					return created.Put(append([]byte(nil), key...), append([]byte(nil), value...))
				})
			})
		})
	})
	if copyErr != nil {
		return nil, errors.Join(copyErr, clone.Discard())
	}
	return clone, nil
}

const generationManifestBucketName = "generation_manifest"

// cellObservation is the upstream state observed from the committed cursors before any candidate exists. Its
// responses are replayed once to the candidate updaters so an accepted delta is never fetched twice.
type cellObservation struct {
	flags          dtos.FFResponse
	flagSince      int64
	ruleBasedSince int64
	segments       map[string]*dtos.SegmentChangesDTO
	segmentSince   map[string]int64
	segmentErrors  map[string]error
	changed        bool
}

func validateFlagObservation(response dtos.FFResponse, options *service.FlagRequestParams) error {
	if response == nil || options == nil {
		return errors.New("flag response and request cursors are required")
	}
	if response.FFSince() != options.ChangeNumber() || response.FFTill() < options.ChangeNumber() {
		return errors.New("flag response cursor does not advance the requested cursor")
	}
	if options.SpecVersion() == specs.FLAG_V1_3 &&
		(response.RBSince() != options.ChangeNumberRB() || response.RBTill() < options.ChangeNumberRB()) {
		return errors.New("rule-based segment response cursor does not advance the requested cursor")
	}
	for _, flag := range response.FeatureFlags() {
		if flag.Name == "" {
			return errors.New("flag response contains an empty name")
		}
	}
	for _, rule := range response.RuleBasedSegments() {
		if rule.Name == "" {
			return errors.New("rule-based segment response contains an empty name")
		}
	}
	return nil
}

func validateSegmentObservation(name string, since int64, response *dtos.SegmentChangesDTO) error {
	if response == nil {
		return errors.New("segment response is required")
	}
	if response.Name != name {
		return errors.New("segment response name does not match the requested segment")
	}
	if response.Since != since || response.Till < since {
		return errors.New("segment response cursor does not advance the requested cursor")
	}
	return nil
}

// replayFlagFetcher returns the observed flag response for the exact observed cursors once, then the live fetcher.
type replayFlagFetcher struct {
	ctx context.Context
	service.SplitFetcher
	mutex       sync.Mutex
	observation *cellObservation
	used        bool
}

func (f *replayFlagFetcher) Fetch(options *service.FlagRequestParams) (dtos.FFResponse, error) {
	f.mutex.Lock()
	replay := !f.used && f.observation != nil && f.observation.flags != nil &&
		options.ChangeNumber() == f.observation.flagSince && options.ChangeNumberRB() == f.observation.ruleBasedSince
	if replay {
		f.used = true
	}
	f.mutex.Unlock()
	if replay {
		return f.observation.flags, validateFlagObservation(f.observation.flags, options)
	}
	response, err := callWithContext(f.ctx, func() (dtos.FFResponse, error) { return f.SplitFetcher.Fetch(options) })
	if err != nil {
		return nil, err
	}
	if err := validateFlagObservation(response, options); err != nil {
		return nil, err
	}
	return response, nil
}

// replaySegmentFetcher returns each observed segment response once for its exact observed cursor.
type replaySegmentFetcher struct {
	ctx context.Context
	service.SegmentFetcher
	mutex       sync.Mutex
	observation *cellObservation
	used        map[string]bool
}

func (f *replaySegmentFetcher) Fetch(name string, options *service.SegmentRequestParams) (*dtos.SegmentChangesDTO, error) {
	f.mutex.Lock()
	var observed *dtos.SegmentChangesDTO
	var observedErr error
	var failed, replay bool
	if f.observation != nil {
		var ok bool
		observed, ok = f.observation.segments[name]
		observedErr, failed = f.observation.segmentErrors[name]
		replay = !f.used[name] && options.ChangeNumber() == f.observation.segmentSince[name] && (ok || failed)
	}
	if replay {
		if f.used == nil {
			f.used = map[string]bool{}
		}
		f.used[name] = true
	}
	f.mutex.Unlock()
	if replay {
		if failed {
			return nil, observedErr
		}
		return observed, validateSegmentObservation(name, options.ChangeNumber(), observed)
	}
	response, err := callWithContext(f.ctx, func() (*dtos.SegmentChangesDTO, error) { return f.SegmentFetcher.Fetch(name, options) })
	if err != nil {
		return nil, err
	}
	if err := validateSegmentObservation(name, options.ChangeNumber(), response); err != nil {
		return nil, err
	}
	return response, nil
}

// discardCacheFlusher is the cache flusher of a private candidate, which has no response cache to evict.
type discardCacheFlusher struct{}

func (discardCacheFlusher) EvictAll()               {}
func (discardCacheFlusher) Evict(string)            {}
func (discardCacheFlusher) EvictBySurrogate(string) {}

// callWithContext abandons a fetch when ctx ends. The fetcher API takes no context, so the abandoned call finishes
// within the HTTP client timeout and its result is dropped; nothing it returns is ever applied.
func callWithContext[T any](ctx context.Context, call func() (T, error)) (T, error) {
	type outcome struct {
		value T
		err   error
	}
	done := make(chan outcome, 1)
	// The fetcher API cannot cancel an abandoned call. RunSerial releases admission on return, so these calls
	// can transiently exceed FetchPermits until the HTTP client timeout; prompt cancellation is retained.
	// Context-aware transport and any stronger concurrency bound remain H17/later design work.
	go func() {
		value, err := call()
		done <- outcome{value: value, err: err}
	}()
	select {
	case result := <-done:
		return result.value, result.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}
