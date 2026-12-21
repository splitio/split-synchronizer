package storage

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/flagsets"
	commonsstorage "github.com/splitio/go-split-commons/v10/storage"
	inmemory "github.com/splitio/go-split-commons/v10/storage/inmemory/mutexmap"
	"github.com/splitio/go-toolkit/v5/datastructures/set"
	"github.com/splitio/go-toolkit/v5/logging"
	commonstorage "github.com/splitio/split-synchronizer/v5/splitio/common/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

type generationFlagStorage struct{ ProxySplitStorage }
type generationRuleBasedStorage struct{ ProxyRuleBasedSegmentsStorage }
type generationSegmentStorage struct{ ProxySegmentStorage }
type generationLargeSegmentStorage struct {
	commonsstorage.LargeSegmentsStorage
}

func TestGenerationStoresAreCompleteAndImmutable(t *testing.T) {
	flags := &generationFlagStorage{}
	ruleBased := &generationRuleBasedStorage{}
	segments := &generationSegmentStorage{}
	largeSegments := &generationLargeSegmentStorage{}
	flagSets := []string{"set-b", "set-a"}
	cursors := GenerationCursors{
		Splits:            10,
		RuleBasedSegments: 11,
		Segments:          map[string]int64{"regular": 12},
		LargeSegments:     map[string]int64{"large": 13},
	}

	generation, err := NewGenerationStores(flags, ruleBased, segments, largeSegments, cursors, 4, flagSets)
	require.NoError(t, err)
	assert.Same(t, largeSegments, generation.LargeSegments())
	assert.Equal(t, int64(4), generation.HistoryFloor())
	flagSets[0] = "mutated"
	assert.Equal(t, []string{"set-b", "set-a"}, generation.FlagSets())
	returnedSets := generation.FlagSets()
	returnedSets[1] = "mutated-again"
	assert.Equal(t, []string{"set-b", "set-a"}, generation.FlagSets())

	cursors.Segments["regular"] = 99
	returnedCursors := generation.Cursors()
	assert.Equal(t, int64(12), returnedCursors.Segments["regular"])
	returnedCursors.Segments["regular"] = 100
	returnedCursors.LargeSegments["large"] = 100
	assert.Equal(t, int64(12), generation.Cursors().Segments["regular"])
	assert.Equal(t, int64(13), generation.Cursors().LargeSegments["large"])

	_, err = NewGenerationStores(nil, ruleBased, segments, largeSegments, cursors, 4, nil)
	require.Error(t, err)
	_, err = NewGenerationStores(flags, nil, segments, largeSegments, cursors, 4, nil)
	require.Error(t, err)
	_, err = NewGenerationStores(flags, ruleBased, nil, largeSegments, cursors, 4, nil)
	require.Error(t, err)
	_, err = NewGenerationStores(flags, ruleBased, segments, nil, cursors, 4, nil)
	require.Error(t, err)
	_, err = NewGenerationStores(flags, ruleBased, segments, largeSegments, cursors, -2, nil)
	require.Error(t, err)

	var typedNilFlags *generationFlagStorage
	_, err = NewGenerationStores(typedNilFlags, ruleBased, segments, largeSegments, cursors, 4, nil)
	require.Error(t, err)
	var typedNilRuleBased *generationRuleBasedStorage
	_, err = NewGenerationStores(flags, typedNilRuleBased, segments, largeSegments, cursors, 4, nil)
	require.Error(t, err)
	var typedNilSegments *generationSegmentStorage
	_, err = NewGenerationStores(flags, ruleBased, typedNilSegments, largeSegments, cursors, 4, nil)
	require.Error(t, err)
	var typedNilLargeSegments *generationLargeSegmentStorage
	_, err = NewGenerationStores(flags, ruleBased, segments, typedNilLargeSegments, cursors, 4, nil)
	require.Error(t, err)

	t.Run("candidate ownership rejects nil, durable and already owned candidates", func(t *testing.T) {
		_, err := NewCandidatePersistence(nil)
		require.Error(t, err)

		durable, err := persistent.NewBoltWrapper(filepath.Join(t.TempDir(), "durable.db"), nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = durable.Discard() })
		_, err = NewCandidatePersistence(durable)
		require.Error(t, err)

		candidate := newCandidatePersistenceFixture(t)
		persistence, err := NewCandidatePersistence(candidate)
		require.NoError(t, err)
		_, err = NewCandidatePersistence(candidate)
		require.Error(t, err, "a candidate already owned must be rejected")
		require.NoError(t, persistence.Discard())
	})

	t.Run("discarded candidate reuse is rejected", func(t *testing.T) {
		candidate, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
		require.NoError(t, err)
		require.NoError(t, candidate.Discard())

		_, err = NewCandidatePersistence(candidate)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "already discarded")
		assert.False(t, errors.Is(err, ErrCandidatePersistenceStale))
	})

	t.Run("commit replaces destination exactly", func(t *testing.T) {
		persistence, err := NewCandidatePersistence(newCandidatePersistenceFixture(t))
		require.NoError(t, err)
		t.Cleanup(func() { _ = persistence.Discard() })

		exactPath := filepath.Join(t.TempDir(), "exact.db")
		stale, err := persistent.NewBoltWrapper(exactPath, nil)
		require.NoError(t, err)
		require.NoError(t, stale.Update(func(tx *bolt.Tx) error {
			old, err := tx.CreateBucketIfNotExists([]byte("retired"))
			if err != nil {
				return err
			}
			if err := old.Put([]byte("gone"), []byte("1")); err != nil {
				return err
			}
			cursors, err := tx.CreateBucketIfNotExists([]byte("cursors"))
			if err != nil {
				return err
			}
			return cursors.Put([]byte("stale-cursor"), []byte("7"))
		}))
		require.NoError(t, stale.Discard())

		require.NoError(t, persistence.Commit(context.Background(), exactPath))
		assert.Equal(t, candidateContents, readBoltContents(t, exactPath))
	})

	t.Run("cancellation after mutation is stale and reconciles", func(t *testing.T) {
		persistence, err := NewCandidatePersistence(newCandidatePersistenceFixture(t))
		require.NoError(t, err)
		t.Cleanup(func() { _ = persistence.Discard() })

		exactPath := filepath.Join(t.TempDir(), "exact.db")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		commitCtx := &cancelOnDestinationWriteContext{Context: ctx, path: exactPath, cancel: cancel}
		err = persistence.Commit(commitCtx, exactPath)
		require.ErrorIs(t, err, ErrCandidatePersistenceStale)
		require.ErrorIs(t, err, context.Canceled)

		require.NoError(t, persistence.Commit(context.Background(), exactPath))
		assert.Equal(t, candidateContents, readBoltContents(t, exactPath))
	})

	t.Run("nested bucket fails before mutation", func(t *testing.T) {
		candidate, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
		require.NoError(t, err)
		require.NoError(t, candidate.Update(func(tx *bolt.Tx) error {
			flags, err := tx.CreateBucketIfNotExists([]byte("flags"))
			if err != nil {
				return err
			}
			_, err = flags.CreateBucketIfNotExists([]byte("nested"))
			return err
		}))
		persistence, err := NewCandidatePersistence(candidate)
		require.NoError(t, err)
		t.Cleanup(func() { _ = persistence.Discard() })

		exactPath := filepath.Join(t.TempDir(), "exact.db")
		err = persistence.Commit(context.Background(), exactPath)
		require.Error(t, err)
		assert.False(t, errors.Is(err, ErrCandidatePersistenceStale))
		_, statErr := os.Stat(exactPath)
		assert.True(t, errors.Is(statErr, os.ErrNotExist))
	})

	t.Run("discard is idempotent and commit after discard is rejected", func(t *testing.T) {
		persistence, err := NewCandidatePersistence(newCandidatePersistenceFixture(t))
		require.NoError(t, err)
		require.NoError(t, persistence.Discard())
		require.NoError(t, persistence.Discard())

		exactPath := filepath.Join(t.TempDir(), "exact.db")
		err = persistence.Commit(context.Background(), exactPath)
		require.ErrorIs(t, err, errCandidatePersistenceDiscarded)
		assert.False(t, errors.Is(err, ErrCandidatePersistenceStale))
		_, statErr := os.Stat(exactPath)
		assert.True(t, errors.Is(statErr, os.ErrNotExist))
	})

	t.Run("flag ReplaceAll replaces snapshot, history and cursor", func(t *testing.T) {
		logger := logging.NewLogger(nil)
		dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = dbw.Discard() })
		pss := NewProxySplitStorage(dbw, logger, flagsets.NewFlagSetFilter(nil), true)

		require.NoError(t, pss.ReplaceAll(splitDTOs("old", 10), 10))
		require.NoError(t, pss.ReplaceAll(splitDTOs("new", 20), 20))

		cn, err := pss.ChangeNumber()
		require.NoError(t, err)
		assert.Equal(t, int64(20), cn)
		fromZero, err := pss.ChangesSince(-1, nil)
		require.NoError(t, err)
		assert.Equal(t, int64(20), fromZero.Till)
		assert.Equal(t, splitNamesOf(splitDTOs("new", 20)), splitNamesOf(fromZero.Splits))
		_, err = pss.ChangesSince(10, nil)
		require.Error(t, err, "a cutoff below the new history floor must not be served from old history")
		atCutoff, err := pss.ChangesSince(20, nil)
		require.NoError(t, err)
		assert.Equal(t, int64(20), atCutoff.Till)
		assert.Empty(t, atCutoff.Splits)

		oldNames, newNames := splitNamesOf(splitDTOs("old", 10)), splitNamesOf(splitDTOs("new", 20))
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 100 {
					fromZero, err := pss.ChangesSince(-1, nil)
					if assert.NoError(t, err) {
						assert.Len(t, fromZero.Splits, len(splitNamesOf(fromZero.Splits)))
						switch fromZero.Till {
						case 10:
							assert.Equal(t, oldNames, splitNamesOf(fromZero.Splits))
						case 20:
							assert.Equal(t, newNames, splitNamesOf(fromZero.Splits))
						default:
							assert.Failf(t, "unexpected till", "till %d", fromZero.Till)
						}
					}
					for _, since := range []int64{10, 20} {
						changes, err := pss.ChangesSince(since, nil)
						if err != nil {
							assert.ErrorIs(t, err, ErrSinceParamTooOld)
							continue
						}
						assert.Equal(t, since, changes.Till)
						assert.Empty(t, changes.Splits)
					}
				}
			}()
		}
		for i := range 100 {
			if i%2 == 0 {
				assert.NoError(t, pss.ReplaceAll(splitDTOs("old", 10), 10))
			} else {
				assert.NoError(t, pss.ReplaceAll(splitDTOs("new", 20), 20))
			}
		}
		wg.Wait()
	})

	t.Run("rule-based ReplaceAll replaces snapshot, history and cursor", func(t *testing.T) {
		logger := logging.NewLogger(nil)
		dbw, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = dbw.Discard() })
		rbs := NewProxyRuleBasedSegmentsStorage(dbw, logger, true)

		require.NoError(t, rbs.ReplaceAll(rbsDTOs("old", 10), 10))
		require.NoError(t, rbs.ReplaceAll(rbsDTOs("new", 20), 20))

		cn, err := rbs.ChangeNumber()
		require.NoError(t, err)
		assert.Equal(t, int64(20), cn)
		fromZero, err := rbs.ChangesSince(-1)
		require.NoError(t, err)
		assert.Equal(t, int64(20), fromZero.Till)
		assert.Equal(t, rbsNamesOf(rbsDTOs("new", 20)), rbsNamesOf(fromZero.RuleBasedSegments))
		_, err = rbs.ChangesSince(10)
		require.Error(t, err, "a cutoff below the new history floor must not be served from old history")
		atCutoff, err := rbs.ChangesSince(20)
		require.NoError(t, err)
		assert.Equal(t, int64(20), atCutoff.Till)
		assert.Empty(t, atCutoff.RuleBasedSegments)

		oldNames, newNames := rbsNamesOf(rbsDTOs("old", 10)), rbsNamesOf(rbsDTOs("new", 20))
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 100 {
					fromZero, err := rbs.ChangesSince(-1)
					if assert.NoError(t, err) {
						assert.Len(t, fromZero.RuleBasedSegments, len(rbsNamesOf(fromZero.RuleBasedSegments)))
						switch fromZero.Till {
						case 10:
							assert.Equal(t, oldNames, rbsNamesOf(fromZero.RuleBasedSegments))
						case 20:
							assert.Equal(t, newNames, rbsNamesOf(fromZero.RuleBasedSegments))
						default:
							assert.Failf(t, "unexpected till", "till %d", fromZero.Till)
						}
					}
					for _, since := range []int64{10, 20} {
						changes, err := rbs.ChangesSince(since)
						if err != nil {
							assert.ErrorIs(t, err, ErrSinceParamTooOld)
							continue
						}
						assert.Equal(t, since, changes.Till)
						assert.Empty(t, changes.RuleBasedSegments)
					}
				}
			}()
		}
		for i := range 100 {
			if i%2 == 0 {
				assert.NoError(t, rbs.ReplaceAll(rbsDTOs("old", 10), 10))
			} else {
				assert.NoError(t, rbs.ReplaceAll(rbsDTOs("new", 20), 20))
			}
		}
		wg.Wait()
	})
}

func splitDTOs(prefix string, cn int64) []dtos.SplitDTO {
	return []dtos.SplitDTO{
		{Name: prefix + "-a", ChangeNumber: cn, Status: "ACTIVE", TrafficTypeName: "user"},
		{Name: prefix + "-b", ChangeNumber: cn, Status: "ACTIVE", TrafficTypeName: "user"},
	}
}

func rbsDTOs(prefix string, cn int64) []dtos.RuleBasedSegmentDTO {
	return []dtos.RuleBasedSegmentDTO{
		{Name: prefix + "-a", ChangeNumber: cn, Status: "ACTIVE", TrafficTypeName: "user"},
		{Name: prefix + "-b", ChangeNumber: cn, Status: "ACTIVE", TrafficTypeName: "user"},
	}
}

func splitNamesOf(splits []dtos.SplitDTO) map[string]struct{} {
	names := make(map[string]struct{}, len(splits))
	for _, s := range splits {
		names[s.Name] = struct{}{}
	}
	return names
}

func rbsNamesOf(rbs []dtos.RuleBasedSegmentDTO) map[string]struct{} {
	names := make(map[string]struct{}, len(rbs))
	for _, s := range rbs {
		names[s.Name] = struct{}{}
	}
	return names
}

type candidateValidationContext struct {
	context.Context
	candidate       *persistent.BoltDBWrapper
	path            string
	validatedValue  string
	destinationOpen bool
	err             error
}

func (c *candidateValidationContext) Err() error {
	if err := c.Context.Err(); err != nil {
		return err
	}
	if c.err != nil || c.destinationOpen {
		return c.err
	}

	destination, err := persistent.NewBoltWrapper(c.path, nil)
	if err == nil {
		c.err = destination.Discard()
		return c.err
	}
	if !errors.Is(err, persistent.ErrBoltPathInUse) {
		c.err = err
		return err
	}

	c.destinationOpen = true
	c.validatedValue = "read-at-destination-open"
	c.err = c.candidate.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("flags")).Put([]byte("split-a"), []byte(c.validatedValue))
	})
	return c.err
}

type cancelOnDestinationWriteContext struct {
	context.Context
	path            string
	cancel          context.CancelFunc
	destinationOpen bool
}

func (c *cancelOnDestinationWriteContext) Err() error {
	if c.destinationOpen {
		c.cancel()
		return c.Context.Err()
	}
	destination, err := persistent.NewBoltWrapper(c.path, nil)
	if err == nil {
		_ = destination.Discard()
	} else if errors.Is(err, persistent.ErrBoltPathInUse) {
		// The first open observation is the post-open check. Cancel on the next entry check,
		// after destination mutation has begun, rather than relying on a numeric Err call count.
		c.destinationOpen = true
	}
	return c.Context.Err()
}

func newCandidatePersistenceFixture(t *testing.T) *persistent.BoltDBWrapper {
	t.Helper()
	candidate, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	require.NoError(t, candidate.Update(func(tx *bolt.Tx) error {
		cursors, err := tx.CreateBucketIfNotExists([]byte("cursors"))
		if err != nil {
			return err
		}
		if err := cursors.Put([]byte("splits"), []byte("42")); err != nil {
			return err
		}
		flags, err := tx.CreateBucketIfNotExists([]byte("flags"))
		if err != nil {
			return err
		}
		return flags.Put([]byte("split-a"), []byte("v1"))
	}))
	return candidate
}

func readBoltContents(t *testing.T, path string) map[string]map[string]string {
	t.Helper()
	db, err := persistent.NewBoltWrapper(path, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Discard()) }()
	return readDBContents(t, db)
}

func readDBContents(t *testing.T, db persistent.DBWrapper) map[string]map[string]string {
	t.Helper()
	contents := make(map[string]map[string]string)
	require.NoError(t, db.View(func(tx *bolt.Tx) error {
		return tx.ForEach(func(name []byte, b *bolt.Bucket) error {
			entries := make(map[string]string)
			if err := b.ForEach(func(k, v []byte) error {
				entries[string(k)] = string(v)
				return nil
			}); err != nil {
				return err
			}
			contents[string(name)] = entries
			return nil
		})
	}))
	return contents
}

var candidateContents = map[string]map[string]string{
	"cursors": {"splits": "42"},
	"flags":   {"split-a": "v1"},
}

func writeIncrementalCommitFixture(t *testing.T, db persistent.DBWrapper, splitA, cursor string, manifest *GenerationManifest) {
	t.Helper()
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		flags, err := tx.CreateBucketIfNotExists([]byte("flags"))
		if err != nil {
			return err
		}
		for key, value := range map[string]string{"split-a": splitA, "split-b": "unchanged"} {
			if err := flags.Put([]byte(key), []byte(value)); err != nil {
				return err
			}
		}
		segments, err := tx.CreateBucketIfNotExists([]byte("segments"))
		if err != nil {
			return err
		}
		if err := segments.Put([]byte("segment-a"), []byte("unchanged")); err != nil {
			return err
		}
		cursors, err := tx.CreateBucketIfNotExists([]byte("SPLIT_CHANGES_COLLECTION_CURSOR"))
		if err != nil {
			return err
		}
		parsedCursor, err := strconv.ParseInt(cursor, 10, 64)
		if err != nil {
			return err
		}
		var encodedCursor [8]byte
		binary.BigEndian.PutUint64(encodedCursor[:], uint64(parsedCursor))
		if err := cursors.Put([]byte("changeNumber"), encodedCursor[:]); err != nil {
			return err
		}
		if manifest != nil {
			return WriteGenerationManifest(tx, *manifest)
		}
		return nil
	}))
}

func incrementalCommitManifest(generation uint64, cursor int64) GenerationManifest {
	manifest := testGenerationManifest()
	manifest.Generation = generation
	manifest.HistoryFloor = -1
	manifest.Cursors = GenerationCursors{Splits: cursor}
	return manifest
}

func newIncrementalCommitCandidate(t *testing.T, splitA, cursor string) (*CandidatePersistence, *persistent.BoltDBWrapper) {
	t.Helper()
	candidate, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	writeIncrementalCommitFixture(t, candidate, splitA, cursor, nil)
	persistence, err := NewCandidatePersistence(candidate)
	require.NoError(t, err)
	t.Cleanup(func() { _ = persistence.Discard() })
	return persistence, candidate
}

func newIncrementalCommitDestination(t *testing.T, splitA, cursor string, manifest GenerationManifest) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "incremental.db")
	destination, err := persistent.NewBoltWrapper(path, nil)
	require.NoError(t, err)
	writeIncrementalCommitFixture(t, destination, splitA, cursor, &manifest)
	require.NoError(t, destination.Discard())
	return path
}

func readCommittedManifest(t *testing.T, path string) GenerationManifest {
	t.Helper()
	db, err := persistent.NewBoltWrapper(path, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Discard()) }()
	manifest, err := ReadGenerationManifest(db)
	require.NoError(t, err)
	return manifest
}

func TestIncrementalCommitTouchesOnlyChangedBuckets(t *testing.T) {
	previousManifest := incrementalCommitManifest(6, 42)
	path := newIncrementalCommitDestination(t, "old", "42", previousManifest)
	destination, err := persistent.NewBoltWrapper(path, nil)
	require.NoError(t, err)
	require.NoError(t, destination.Update(func(tx *bolt.Tx) error {
		if err := tx.Bucket([]byte("flags")).Put([]byte("split-stale"), []byte("delete")); err != nil {
			return err
		}
		_, err := tx.CreateBucketIfNotExists([]byte("retired"))
		return err
	}))
	require.NoError(t, destination.Discard())
	persistence, _ := newIncrementalCommitCandidate(t, "new", "43")
	manifest := incrementalCommitManifest(7, 43)
	var writes []string
	observe := func(bucket, key string) { writes = append(writes, bucket+":"+key) }

	require.NoError(t, persistence.commitIncremental(context.Background(), path, manifest, observe))
	require.NotEmpty(t, writes)
	assert.Equal(t, "generation_manifest:manifest", writes[len(writes)-1], "the completed manifest must be written last")
	assert.ElementsMatch(t, []string{"SPLIT_CHANGES_COLLECTION_CURSOR:changeNumber", "flags:split-a"}, writes[:len(writes)-1])
	assert.NotContains(t, writes, "flags:split-b", "an unchanged entity in a dirty bucket must not be rewritten")
	assert.NotContains(t, writes, "segments:segment-a", "an unchanged bucket must not be rewritten")
	assert.Equal(t, manifest, readCommittedManifest(t, path))
	contents := readBoltContents(t, path)
	assert.Equal(t, "new", contents["flags"]["split-a"])
	assert.Equal(t, "unchanged", contents["flags"]["split-b"])
	assert.NotContains(t, contents["flags"], "split-stale")
	assert.NotContains(t, contents, "retired")
	assert.Equal(t, int64(43), readStoredSplitCursor(t, path))
}

func TestSyncBucketEntriesCursorMutationRegressions(t *testing.T) {
	tests := []struct {
		name               string
		candidateEntries   map[string]string
		destinationEntries map[string]string
		wantWrites         []string
	}{
		{
			name:               "insert before current destination key",
			candidateEntries:   map[string]string{"split-a": "new-a", "split-b": "keep-b"},
			destinationEntries: map[string]string{"split-b": "keep-b"},
			wantWrites:         []string{"flags:split-a"},
		},
		{
			name:             "delete consecutive stale keys",
			candidateEntries: map[string]string{"split-c": "keep-c"},
			destinationEntries: map[string]string{
				"split-a": "stale-a", "split-b": "stale-b", "split-c": "keep-c",
				"split-d": "stale-d", "split-e": "stale-e",
			},
		},
		{
			name:               "delete every key from retained bucket",
			candidateEntries:   map[string]string{},
			destinationEntries: map[string]string{"split-a": "stale-a", "split-b": "stale-b", "split-c": "stale-c"},
		},
		{
			name:             "mix inserts updates unchanged keys and deletes",
			candidateEntries: map[string]string{"split-a": "new-a", "split-b": "new-b", "split-c": "keep-c", "split-e": "new-e"},
			destinationEntries: map[string]string{
				"split-b": "old-b", "split-c": "keep-c", "split-d": "stale-d",
				"split-f": "stale-f", "split-g": "stale-g",
			},
			wantWrites: []string{"flags:split-a", "flags:split-b", "flags:split-e"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			candidate, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = candidate.Discard() })
			require.NoError(t, candidate.Update(func(tx *bolt.Tx) error {
				flags, err := tx.CreateBucketIfNotExists([]byte("flags"))
				if err != nil {
					return err
				}
				for key, value := range tt.candidateEntries {
					if err := flags.Put([]byte(key), []byte(value)); err != nil {
						return err
					}
				}
				return nil
			}))

			path := filepath.Join(t.TempDir(), "incremental.db")
			destination, err := persistent.NewBoltWrapper(path, nil)
			require.NoError(t, err)
			require.NoError(t, destination.Update(func(tx *bolt.Tx) error {
				flags, err := tx.CreateBucketIfNotExists([]byte("flags"))
				if err != nil {
					return err
				}
				for key, value := range tt.destinationEntries {
					if err := flags.Put([]byte(key), []byte(value)); err != nil {
						return err
					}
				}
				return nil
			}))

			var writes []string
			observe := func(bucket, key string) { writes = append(writes, bucket+":"+key) }
			require.NoError(t, destination.Update(func(tx *bolt.Tx) error {
				flags := tx.Bucket([]byte("flags"))
				// Materialize the writable node before cursor traversal, as happens when a bucket has
				// already been mutated in its transaction. Bolt then requires explicit repositioning.
				for key, value := range tt.destinationEntries {
					if err := flags.Put([]byte(key), []byte(value)); err != nil {
						return err
					}
				}
				return candidate.View(func(candidateTx *bolt.Tx) error {
					return syncBucketEntries(context.Background(), candidateTx.Bucket([]byte("flags")), flags, []byte("flags"), observe)
				})
			}))
			require.NoError(t, destination.Discard())

			assert.Equal(t, tt.wantWrites, writes, "only dirty entity keys may be written")
			assert.Equal(t, readDBContents(t, candidate), readBoltContents(t, path), "destination entities must exactly match the candidate")
		})
	}
}

func TestCursorOnlyAdvanceCommitsManifestWithoutEntityWrites(t *testing.T) {
	previousManifest := incrementalCommitManifest(6, 42)
	path := newIncrementalCommitDestination(t, "unchanged", "42", previousManifest)
	persistence, _ := newIncrementalCommitCandidate(t, "unchanged", "43")
	manifest := incrementalCommitManifest(7, 43)
	var writes []string
	observe := func(bucket, key string) { writes = append(writes, bucket+":"+key) }

	require.NoError(t, persistence.commitIncremental(context.Background(), path, manifest, observe))
	assert.Equal(t, []string{"SPLIT_CHANGES_COLLECTION_CURSOR:changeNumber", "generation_manifest:manifest"}, writes)
	assert.Equal(t, manifest, readCommittedManifest(t, path))
}

func TestIncrementalCommitSkipsUnchangedCandidate(t *testing.T) {
	previousManifest := incrementalCommitManifest(6, 42)
	path := newIncrementalCommitDestination(t, "unchanged", "42", previousManifest)
	persistence, _ := newIncrementalCommitCandidate(t, "unchanged", "42")
	manifest := incrementalCommitManifest(7, 42)
	var writes []string
	observe := func(bucket, key string) { writes = append(writes, bucket+":"+key) }

	err := persistence.commitIncremental(context.Background(), path, manifest, observe)
	require.ErrorIs(t, err, ErrCandidatePersistenceUnchanged)
	assert.Empty(t, writes, "an unchanged candidate must not start durable entity writes")
	assert.Equal(t, previousManifest, readCommittedManifest(t, path), "the previous completion marker must survive")
}

func TestIncrementalCommitFailurePreservesDurableManifest(t *testing.T) {
	previousManifest := incrementalCommitManifest(6, 42)
	path := newIncrementalCommitDestination(t, "old", "42", previousManifest)
	persistence, _ := newIncrementalCommitCandidate(t, "new", "43")
	manifest := incrementalCommitManifest(7, 43)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	observe := func(bucket, _ string) {
		if bucket != string(generationManifestBucket) {
			cancel()
		}
	}

	err := persistence.commitIncremental(ctx, path, manifest, observe)
	require.ErrorIs(t, err, ErrCandidatePersistenceStale)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, previousManifest, readCommittedManifest(t, path))
	contents := readBoltContents(t, path)
	assert.Equal(t, "old", contents["flags"]["split-a"])
	assert.Equal(t, int64(42), readStoredSplitCursor(t, path))
}

func TestCandidatePersistenceCommitStreamsValues(t *testing.T) {
	t.Run("public commit reads values observed at destination open", func(t *testing.T) {
		candidate := newCandidatePersistenceFixture(t)
		persistence, err := NewCandidatePersistence(candidate)
		require.NoError(t, err)
		t.Cleanup(func() { _ = persistence.Discard() })

		exactPath := filepath.Join(t.TempDir(), "exact.db")
		ctx := &candidateValidationContext{Context: context.Background(), candidate: candidate, path: exactPath}
		require.NoError(t, persistence.Commit(ctx, exactPath))
		require.NoError(t, ctx.err)
		require.True(t, ctx.destinationOpen, "Commit must reach the destination-open observation")
		require.NotEmpty(t, ctx.validatedValue)

		// Destination ownership proves validation has finished before this candidate update. Collection
		// persists the earlier value; streaming reads the update inside the destination transaction.
		assert.Equal(t, ctx.validatedValue, readBoltContents(t, exactPath)["flags"]["split-a"])
	})

}

func TestIncrementalCommitRejectsOlderGeneration(t *testing.T) {
	previousManifest := incrementalCommitManifest(7, 42)
	path := newIncrementalCommitDestination(t, "current", "42", previousManifest)
	persistence, _ := newIncrementalCommitCandidate(t, "stale", "41")

	err := persistence.CommitIncremental(context.Background(), path, incrementalCommitManifest(6, 41))
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrCandidatePersistenceStale)
	assert.Equal(t, previousManifest, readCommittedManifest(t, path))
	assert.Equal(t, "current", readBoltContents(t, path)["flags"]["split-a"])
	assert.Equal(t, int64(42), readStoredSplitCursor(t, path))
}

func TestIncrementalCommitRejectsCursorManifestDivergence(t *testing.T) {
	previousManifest := incrementalCommitManifest(6, 42)
	path := newIncrementalCommitDestination(t, "current", "42", previousManifest)
	persistence, _ := newIncrementalCommitCandidate(t, "new", "43")
	manifest := incrementalCommitManifest(7, 44)

	err := persistence.CommitIncremental(context.Background(), path, manifest)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrCandidatePersistenceStale)
	assert.Equal(t, previousManifest, readCommittedManifest(t, path))
	assert.Equal(t, "current", readBoltContents(t, path)["flags"]["split-a"])
	assert.Equal(t, int64(42), readStoredSplitCursor(t, path))
}

func TestIncrementalCommitValidatesEveryCursorKind(t *testing.T) {
	t.Run("rule-based segments", func(t *testing.T) {
		path := newIncrementalCommitDestination(t, "current", "42", incrementalCommitManifest(6, 42))
		persistence, candidate := newIncrementalCommitCandidate(t, "new", "43")
		require.NoError(t, persistent.NewRBChangesCollection(candidate, logging.NewLogger(nil)).UpdateWithError(
			[]dtos.RuleBasedSegmentDTO{{Name: "rule", ChangeNumber: 22}}, nil, 22,
		))

		err := persistence.CommitIncremental(context.Background(), path, incrementalCommitManifest(7, 43))
		require.ErrorContains(t, err, "RULE_BASED_SEGMENTS_CHANGES_COLLECTION cursor 22 does not match manifest cursor 0")
		assert.NotErrorIs(t, err, ErrCandidatePersistenceStale)
		assert.Equal(t, "current", readBoltContents(t, path)["flags"]["split-a"])
	})

	for _, tt := range []struct {
		expected int64
		wantErr  string
	}{
		{expected: -1, wantErr: "stored segment cursor count 1 does not match manifest count 0"},
		{expected: 24, wantErr: `segment "segment" cursor 23 does not match manifest cursor 24`},
	} {
		t.Run(fmt.Sprintf("regular segments expected %d", tt.expected), func(t *testing.T) {
			path := newIncrementalCommitDestination(t, "current", "42", incrementalCommitManifest(6, 42))
			persistence, candidate := newIncrementalCommitCandidate(t, "new", "43")
			require.NoError(t, persistent.NewSegmentChangesCollection(candidate, logging.NewLogger(nil)).Update(
				"segment", set.NewSet("key"), set.NewSet(), 23,
			))
			manifest := incrementalCommitManifest(7, 43)
			if tt.expected >= 0 {
				manifest.Cursors.Segments = map[string]int64{"segment": tt.expected}
			}

			err := persistence.CommitIncremental(context.Background(), path, manifest)
			require.ErrorContains(t, err, tt.wantErr)
			assert.NotErrorIs(t, err, ErrCandidatePersistenceStale)
			assert.Equal(t, "current", readBoltContents(t, path)["flags"]["split-a"])
		})
	}

	t.Run("large segments", func(t *testing.T) {
		path := newIncrementalCommitDestination(t, "current", "42", incrementalCommitManifest(6, 42))
		persistence, _ := newIncrementalCommitCandidate(t, "new", "43")
		manifest := incrementalCommitManifest(7, 43)
		manifest.Cursors.LargeSegments = map[string]int64{"large": 24}

		err := persistence.CommitIncremental(context.Background(), path, manifest)
		require.ErrorIs(t, err, ErrLargeSegmentsRebuildRequired)
		assert.NotErrorIs(t, err, ErrCandidatePersistenceStale)
		assert.Equal(t, "current", readBoltContents(t, path)["flags"]["split-a"])
	})
}

func readStoredSplitCursor(t *testing.T, path string) int64 {
	t.Helper()
	db, err := persistent.NewBoltWrapper(path, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Discard()) }()
	return persistent.NewSplitChangesCollection(db, logging.NewLogger(nil)).ChangeNumber()
}

func TestCandidatePersistencePreservesBucketSequences(t *testing.T) {
	t.Run("full", func(t *testing.T) {
		candidate := newCandidatePersistenceFixture(t)
		require.NoError(t, candidate.Update(func(tx *bolt.Tx) error {
			return tx.Bucket([]byte("flags")).SetSequence(41)
		}))
		persistence, err := NewCandidatePersistence(candidate)
		require.NoError(t, err)
		t.Cleanup(func() { _ = persistence.Discard() })
		path := filepath.Join(t.TempDir(), "destination.db")

		require.NoError(t, persistence.Commit(context.Background(), path))
		assert.Equal(t, uint64(41), readBucketSequence(t, path, "flags"))
	})

	for _, mode := range []string{"existing bucket", "new bucket"} {
		t.Run("incremental "+mode, func(t *testing.T) {
			previousManifest := incrementalCommitManifest(6, 42)
			path := newIncrementalCommitDestination(t, "unchanged", "42", previousManifest)
			persistence, candidate := newIncrementalCommitCandidate(t, "unchanged", "42")
			bucketName := "flags"
			if mode == "new bucket" {
				bucketName = "new"
				require.NoError(t, candidate.Update(func(tx *bolt.Tx) error {
					_, err := tx.CreateBucketIfNotExists([]byte(bucketName))
					return err
				}))
			}
			require.NoError(t, candidate.Update(func(tx *bolt.Tx) error {
				return tx.Bucket([]byte(bucketName)).SetSequence(41)
			}))

			require.NoError(t, persistence.CommitIncremental(context.Background(), path, incrementalCommitManifest(7, 42)))
			assert.Equal(t, uint64(41), readBucketSequence(t, path, bucketName))
		})
	}
}

func readBucketSequence(t *testing.T, path, bucketName string) uint64 {
	t.Helper()
	db, err := persistent.NewBoltWrapper(path, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Discard()) }()
	var sequence uint64
	require.NoError(t, db.View(func(tx *bolt.Tx) error {
		sequence = tx.Bucket([]byte(bucketName)).Sequence()
		return nil
	}))
	return sequence
}

func TestCandidatePersistenceRejectsTemporaryDestination(t *testing.T) {
	t.Run("full", func(t *testing.T) {
		persistence, err := NewCandidatePersistence(newCandidatePersistenceFixture(t))
		require.NoError(t, err)
		t.Cleanup(func() { _ = persistence.Discard() })

		err = persistence.Commit(context.Background(), persistent.BoltInMemoryMode)
		require.ErrorContains(t, err, "destination database must use a durable path")
		assert.NotErrorIs(t, err, ErrCandidatePersistenceStale)
	})

	t.Run("incremental", func(t *testing.T) {
		persistence, _ := newIncrementalCommitCandidate(t, "new", "43")
		err := persistence.CommitIncremental(context.Background(), persistent.BoltInMemoryMode, incrementalCommitManifest(7, 43))
		require.ErrorContains(t, err, "destination database must use a durable path")
		assert.NotErrorIs(t, err, ErrCandidatePersistenceStale)
	})
}

// writerCommitsOnErrContext simulates another writer committing the destination after the pre-open checks.
type writerCommitsOnErrContext struct {
	context.Context
	t        *testing.T
	path     string
	manifest GenerationManifest
	fired    bool
}

func (c *writerCommitsOnErrContext) Err() error {
	if !c.fired {
		c.fired = true
		other, err := persistent.NewBoltWrapper(c.path, nil)
		require.NoError(c.t, err)
		writeIncrementalCommitFixture(c.t, other, "other-writer", "42", &c.manifest)
		require.NoError(c.t, other.Discard())
	}
	return c.Context.Err()
}

func TestAbandonedCommitNeverRemovesDestination(t *testing.T) {
	t.Run("committed destination written by another writer survives an abandoned commit", func(t *testing.T) {
		committedManifest := incrementalCommitManifest(7, 42)
		path := filepath.Join(t.TempDir(), "incremental.db")
		persistence, _ := newIncrementalCommitCandidate(t, "new", "41")
		ctx := &writerCommitsOnErrContext{Context: context.Background(), t: t, path: path, manifest: committedManifest}

		err := persistence.CommitIncremental(ctx, path, incrementalCommitManifest(6, 41))
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrCandidatePersistenceStale)
		assert.Equal(t, committedManifest, readCommittedManifest(t, path))
		assert.Equal(t, "other-writer", readBoltContents(t, path)["flags"]["split-a"])
	})

	t.Run("incomplete new destination is kept and reconciles on retry", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "incremental.db")
		persistence, _ := newIncrementalCommitCandidate(t, "new", "43")
		manifest := incrementalCommitManifest(7, 43)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		commitCtx := &cancelOnDestinationWriteContext{Context: ctx, path: path, cancel: cancel}

		err := persistence.CommitIncremental(commitCtx, path, manifest)
		require.ErrorIs(t, err, context.Canceled)
		assert.NotErrorIs(t, err, ErrCandidatePersistenceStale)
		_, statErr := os.Stat(path)
		require.NoError(t, statErr, "an abandoned destination must not be unlinked")

		db, err := persistent.NewBoltWrapper(path, nil)
		require.NoError(t, err)
		_, err = ReadGenerationManifest(db)
		require.Error(t, err, "an incomplete destination has no generation manifest")
		require.NoError(t, db.Discard())

		require.NoError(t, persistence.CommitIncremental(context.Background(), path, manifest))
		assert.Equal(t, manifest, readCommittedManifest(t, path))
	})
}

func TestSyncParentDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "destination.db")
	require.NoError(t, os.Mkdir(filepath.Dir(path), 0755))
	require.NoError(t, os.WriteFile(path, []byte("data"), 0644))
	require.NoError(t, syncParentDirectory(path))
	err := syncParentDirectory(filepath.Join(filepath.Dir(path), "missing", "destination.db"))
	require.Error(t, err)
	assert.ErrorContains(t, err, "opening destination parent directory")
}

func TestCandidatePersistenceReservesManifestBucket(t *testing.T) {
	for _, mode := range []string{"full", "incremental"} {
		t.Run(mode, func(t *testing.T) {
			candidate := newCandidatePersistenceFixture(t)
			require.NoError(t, candidate.Update(func(tx *bolt.Tx) error {
				return WriteGenerationManifest(tx, testGenerationManifest())
			}))
			persistence, err := NewCandidatePersistence(candidate)
			require.NoError(t, err)
			t.Cleanup(func() { _ = persistence.Discard() })

			path := filepath.Join(t.TempDir(), "destination.db")
			if mode == "full" {
				err = persistence.Commit(context.Background(), path)
			} else {
				err = persistence.CommitIncremental(context.Background(), path, testGenerationManifest())
			}
			require.Error(t, err)
			assert.NotErrorIs(t, err, ErrCandidatePersistenceStale)
			_, statErr := os.Stat(path)
			assert.ErrorIs(t, statErr, os.ErrNotExist)
		})
	}
}

func TestCommitRefusesDestinationWithGenerationManifest(t *testing.T) {
	previousManifest := incrementalCommitManifest(6, 42)
	path := newIncrementalCommitDestination(t, "current", "42", previousManifest)
	persistence, _ := newIncrementalCommitCandidate(t, "new", "43")

	err := persistence.Commit(context.Background(), path)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrCandidatePersistenceStale)
	assert.Equal(t, previousManifest, readCommittedManifest(t, path))
	contents := readBoltContents(t, path)
	assert.Equal(t, "current", contents["flags"]["split-a"])
	assert.Equal(t, int64(42), readStoredSplitCursor(t, path))
}

func TestIncrementalCommitIncarnationAndGenerationOrdering(t *testing.T) {
	t.Run("older incarnation cannot overwrite a newer one", func(t *testing.T) {
		previousManifest := incrementalCommitManifest(7, 42)
		path := newIncrementalCommitDestination(t, "current", "42", previousManifest)
		persistence, _ := newIncrementalCommitCandidate(t, "stale", "43")
		older := incrementalCommitManifest(8, 43)
		older.Incarnation = previousManifest.Incarnation - 1

		err := persistence.CommitIncremental(context.Background(), path, older)
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrCandidatePersistenceStale)
		assert.NotErrorIs(t, err, ErrCandidatePersistenceUnchanged)
		assert.Equal(t, previousManifest, readCommittedManifest(t, path))
		assert.Equal(t, "current", readBoltContents(t, path)["flags"]["split-a"])
	})

	t.Run("newer incarnation may restart the generation sequence", func(t *testing.T) {
		previousManifest := incrementalCommitManifest(7, 42)
		path := newIncrementalCommitDestination(t, "current", "42", previousManifest)
		persistence, _ := newIncrementalCommitCandidate(t, "new", "43")
		restarted := incrementalCommitManifest(1, 43)
		restarted.Incarnation = previousManifest.Incarnation + 1

		require.NoError(t, persistence.CommitIncremental(context.Background(), path, restarted))
		assert.Equal(t, restarted, readCommittedManifest(t, path))
		assert.Equal(t, "new", readBoltContents(t, path)["flags"]["split-a"])
		assert.Equal(t, int64(43), readStoredSplitCursor(t, path))
	})

	t.Run("same generation exact retry is unchanged without writes", func(t *testing.T) {
		previousManifest := incrementalCommitManifest(6, 42)
		path := newIncrementalCommitDestination(t, "unchanged", "42", previousManifest)
		persistence, _ := newIncrementalCommitCandidate(t, "unchanged", "42")
		var writes []string
		observe := func(bucket, key string) { writes = append(writes, bucket+":"+key) }

		err := persistence.commitIncremental(context.Background(), path, previousManifest, observe)
		require.ErrorIs(t, err, ErrCandidatePersistenceUnchanged)
		assert.Empty(t, writes)
		assert.Equal(t, previousManifest, readCommittedManifest(t, path))
	})

	t.Run("same generation with divergent entities is rejected", func(t *testing.T) {
		previousManifest := incrementalCommitManifest(6, 42)
		path := newIncrementalCommitDestination(t, "current", "42", previousManifest)
		persistence, _ := newIncrementalCommitCandidate(t, "new", "43")

		err := persistence.CommitIncremental(context.Background(), path, incrementalCommitManifest(6, 43))
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrCandidatePersistenceStale)
		assert.NotErrorIs(t, err, ErrCandidatePersistenceUnchanged)
		assert.Equal(t, previousManifest, readCommittedManifest(t, path))
		assert.Equal(t, "current", readBoltContents(t, path)["flags"]["split-a"])
		assert.Equal(t, int64(42), readStoredSplitCursor(t, path))
	})

	manifestDivergence := []struct {
		name      string
		durable   func(*GenerationManifest)
		candidate func(*GenerationManifest)
	}{
		{name: "spec version", candidate: func(m *GenerationManifest) { m.SpecVersion = "1.3" }},
		{name: "flag sets", candidate: func(m *GenerationManifest) { m.FlagSets = []string{"set-a"} }},
		{name: "history floor", candidate: func(m *GenerationManifest) { m.HistoryFloor = 0 }},
		{name: "split cursor", durable: func(m *GenerationManifest) { m.Cursors.Splits = 41 }},
	}
	for _, tt := range manifestDivergence {
		t.Run("same generation with divergent manifest "+tt.name+" is rejected", func(t *testing.T) {
			durableManifest := incrementalCommitManifest(6, 42)
			if tt.durable != nil {
				tt.durable(&durableManifest)
			}
			path := newIncrementalCommitDestination(t, "unchanged", "42", durableManifest)
			persistence, _ := newIncrementalCommitCandidate(t, "unchanged", "42")
			candidateManifest := incrementalCommitManifest(6, 42)
			if tt.candidate != nil {
				tt.candidate(&candidateManifest)
			}

			err := persistence.CommitIncremental(context.Background(), path, candidateManifest)
			require.Error(t, err)
			assert.NotErrorIs(t, err, ErrCandidatePersistenceStale)
			assert.NotErrorIs(t, err, ErrCandidatePersistenceUnchanged)
			assert.Equal(t, durableManifest, readCommittedManifest(t, path))
		})
	}
}

type fileSyncFault struct {
	err     error
	commits int
	syncs   int
}

type fileSyncFaultDestination struct {
	db    *bolt.DB
	fault *fileSyncFault
	mutex sync.Mutex
}

func (d *fileSyncFaultDestination) Update(update func(*bolt.Tx) error) error {
	if err := d.db.Update(update); err != nil {
		return err
	}
	d.fault.commits++
	// The NoSync commit has written its metadata page. Report the injected failure where Bolt would fsync it.
	return d.fault.err
}

func (d *fileSyncFaultDestination) View(view func(*bolt.Tx) error) error {
	return d.db.View(view)
}

func (d *fileSyncFaultDestination) Sync() error {
	d.fault.syncs++
	if d.fault.err != nil {
		return d.fault.err
	}
	return d.db.Sync()
}

func (d *fileSyncFaultDestination) Discard() error {
	return d.db.Close()
}

func (d *fileSyncFaultDestination) Lock() {
	d.mutex.Lock()
}

func (d *fileSyncFaultDestination) Unlock() {
	d.mutex.Unlock()
}

func (d *fileSyncFaultDestination) GetRawSnapshot() ([]byte, error) {
	var buffer bytes.Buffer
	err := d.db.View(func(tx *bolt.Tx) error {
		_, err := tx.WriteTo(&buffer)
		return err
	})
	return buffer.Bytes(), err
}

func TestIncrementalCommitExactRetryDoesNotAcknowledgeFailedFileSync(t *testing.T) {
	path := filepath.Join(t.TempDir(), "incremental.db")
	persistence, _ := newIncrementalCommitCandidate(t, "new", "43")
	manifest := incrementalCommitManifest(7, 43)
	injectedSyncErr := errors.New("injected file sync failure after metadata write")
	fault := &fileSyncFault{err: injectedSyncErr}
	persistence.openDestination = func(path string) (destinationPersistence, error) {
		db, err := bolt.Open(path, 0o644, &bolt.Options{NoSync: true})
		if err != nil {
			return nil, err
		}
		return &fileSyncFaultDestination{db: db, fault: fault}, nil
	}

	err := persistence.CommitIncremental(context.Background(), path, manifest)
	require.ErrorIs(t, err, ErrCandidatePersistenceStale)
	require.ErrorIs(t, err, injectedSyncErr)
	require.NotErrorIs(t, err, ErrCandidatePersistenceUnchanged)
	require.Equal(t, 1, fault.commits)
	require.Zero(t, fault.syncs)
	require.NoError(t, syncParentDirectory(path), "only the database file sync is faulty")

	err = persistence.CommitIncremental(context.Background(), path, manifest)
	require.ErrorIs(t, err, ErrCandidatePersistenceStale, "an exact retry must not acknowledge an unflushed metadata page")
	require.ErrorIs(t, err, injectedSyncErr)
	require.NotErrorIs(t, err, ErrCandidatePersistenceUnchanged)
	require.Equal(t, 1, fault.commits, "the exact retry must not write the candidate again")
	require.Equal(t, 1, fault.syncs)

	fault.err = nil
	err = persistence.CommitIncremental(context.Background(), path, manifest)
	require.ErrorIs(t, err, ErrCandidatePersistenceUnchanged, "a retry may acknowledge only after the file sync succeeds")
	require.Equal(t, 1, fault.commits)
	require.Equal(t, 2, fault.syncs)
	assert.Equal(t, manifest, readCommittedManifest(t, path))
}

func TestParentDirectorySyncIsRequiredOnEveryCommitOutcome(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permission-denied directory sync requires a non-root POSIX user")
	}
	for _, mode := range []string{"full", "incremental"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			// Registered after TempDir, so restored permissions run before TempDir removes the directory.
			t.Cleanup(func() { _ = os.Chmod(dir, 0755) })
			path := filepath.Join(dir, "destination.db")

			var commit func() error
			if mode == "full" {
				persistence, err := NewCandidatePersistence(newCandidatePersistenceFixture(t))
				require.NoError(t, err)
				t.Cleanup(func() { _ = persistence.Discard() })
				commit = func() error { return persistence.Commit(context.Background(), path) }
			} else {
				persistence, _ := newIncrementalCommitCandidate(t, "new", "43")
				manifest := incrementalCommitManifest(7, 43)
				commit = func() error { return persistence.CommitIncremental(context.Background(), path, manifest) }
			}

			// Without read permission the parent directory cannot be opened for fsync.
			require.NoError(t, os.Chmod(dir, 0300))
			require.ErrorIs(t, commit(), ErrCandidatePersistenceStale, "first attempt must report the failed directory sync")
			require.ErrorIs(t, commit(), ErrCandidatePersistenceStale, "retry against the existing file must still sync the directory")

			require.NoError(t, os.Chmod(dir, 0755))
			err := commit()
			if mode == "full" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrCandidatePersistenceUnchanged)
			}
		})
	}
}

func TestGenerationPersistenceEndToEndReopen(t *testing.T) {
	logger := logging.NewLogger(nil)
	candidate, err := persistent.NewBoltWrapper(persistent.BoltInMemoryMode, nil)
	require.NoError(t, err)
	flags := NewProxySplitStorage(candidate, logger, flagsets.NewFlagSetFilter(nil), true)
	ruleBased := NewProxyRuleBasedSegmentsStorage(candidate, logger, true)
	segments := NewProxySegmentStorage(candidate, logger, true)
	require.NoError(t, flags.ReplaceAll(splitDTOs("split", 42), 42))
	require.NoError(t, ruleBased.ReplaceAll(rbsDTOs("rule", 41), 41))
	require.NoError(t, segments.Update("segment", set.NewSet("key-a"), set.NewSet(), 23))

	manifest := GenerationManifest{
		Schema:          generationManifestSchema,
		CellID:          "cell-1",
		EnvironmentID:   "env-id-1",
		EnvironmentHash: EnvironmentHash("env-1"),
		SpecVersion:     "1.2",
		FlagSets:        []string{"set-a"},
		Generation:      3,
		Incarnation:     1,
		HistoryFloor:    -1,
		Cursors: GenerationCursors{
			Splits:            42,
			RuleBasedSegments: 41,
			Segments:          map[string]int64{"segment": 23},
			LargeSegments:     map[string]int64{},
		},
		Complete: true,
	}
	persistence, err := NewCandidatePersistence(candidate)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "generation.db")
	require.NoError(t, persistence.CommitIncremental(context.Background(), path, manifest))
	require.NoError(t, persistence.Discard())

	reopened, err := persistent.NewBoltWrapper(path, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, reopened.Discard()) }()
	got, err := ReadGenerationManifest(reopened)
	require.NoError(t, err)
	assert.Equal(t, manifest, got)

	generation, err := NewGenerationStores(
		NewProxySplitStorage(reopened, logger, flagsets.NewFlagSetFilter(nil), true),
		NewProxyRuleBasedSegmentsStorage(reopened, logger, true),
		NewProxySegmentStorage(reopened, logger, true),
		inmemory.NewLargeSegmentsStorage(),
		got.Cursors, got.HistoryFloor, got.FlagSets,
	)
	require.NoError(t, err)
	assert.Equal(t, manifest.Cursors, generation.Cursors())
	assert.Equal(t, []string{"set-a"}, generation.FlagSets())

	splitChanges, err := generation.Flags().ChangesSince(-1, nil)
	require.NoError(t, err)
	assert.Equal(t, int64(42), splitChanges.Till)
	assert.Equal(t, splitNamesOf(splitDTOs("split", 42)), splitNamesOf(splitChanges.Splits))

	ruleChanges, err := generation.RuleBasedSegments().ChangesSince(-1)
	require.NoError(t, err)
	assert.Equal(t, int64(41), ruleChanges.Till)
	assert.Equal(t, rbsNamesOf(rbsDTOs("rule", 41)), rbsNamesOf(ruleChanges.RuleBasedSegments))

	segmentChanges, err := generation.Segments().ChangesSince("segment", -1)
	require.NoError(t, err)
	assert.Equal(t, int64(23), segmentChanges.Till)
	assert.Equal(t, "segment", segmentChanges.Name)
	require.Len(t, segmentChanges.Added, 1)
	assert.Equal(t, "key-a", segmentChanges.Added[0])
}

func TestIncrementalCommitRejectsUnreadableDestinationManifestBeforeMutation(t *testing.T) {
	tests := []struct {
		name    string
		encoded []byte
		wantErr string
	}{
		{name: "corrupt JSON", encoded: []byte("not json"), wantErr: "decoding generation manifest"},
		{
			name:    "unsupported schema",
			encoded: []byte(fmt.Sprintf(`{"schema":%d}`, generationManifestSchema+1)),
			wantErr: fmt.Sprintf("unsupported generation manifest schema %d", generationManifestSchema+1),
		},
		{
			name:    "oversized",
			encoded: bytes.Repeat([]byte("x"), maxGenerationManifestBytes+1),
			wantErr: "exceeds the",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := newIncrementalCommitDestination(t, "current", "42", incrementalCommitManifest(6, 42))
			destination, err := persistent.NewBoltWrapper(path, nil)
			require.NoError(t, err)
			require.NoError(t, destination.Update(func(tx *bolt.Tx) error {
				return tx.Bucket(generationManifestBucket).Put(generationManifestKey, tt.encoded)
			}))
			require.NoError(t, destination.Discard())
			before := readBoltContents(t, path)

			persistence, _ := newIncrementalCommitCandidate(t, "new", "43")
			err = persistence.CommitIncremental(context.Background(), path, incrementalCommitManifest(7, 43))
			require.ErrorContains(t, err, tt.wantErr)
			assert.NotErrorIs(t, err, ErrCandidatePersistenceStale)
			assert.Equal(t, before, readBoltContents(t, path))
		})
	}
}

func TestValidateStoredCursorsUsesEffectiveLegacyCursor(t *testing.T) {
	db, err := persistent.NewBoltWrapper(filepath.Join(t.TempDir(), "legacy.db"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Discard() })
	flags := persistent.NewSplitChangesCollection(db, logging.NewLogger(nil))
	require.NoError(t, flags.UpdateWithError([]dtos.SplitDTO{{Name: "f", ChangeNumber: 9, Status: "ACTIVE"}}, nil, 3))

	check := func(splits int64) error {
		return db.View(func(tx *bolt.Tx) error {
			return persistent.ValidateStoredCursors(tx, splits, 0, map[string]int64{})
		})
	}
	require.Error(t, check(3), "raw cursor 3 would be reopened as 9")
	require.NoError(t, check(9))
}

type generationSnapshotterStub struct {
	commonstorage.Snapshotter
}

func TestGenerationStoresCopyHelpersKeepOriginalUnchanged(t *testing.T) {
	cursors := GenerationCursors{Segments: map[string]int64{}, LargeSegments: map[string]int64{}}
	original, err := NewGenerationStores(&generationFlagStorage{}, &generationRuleBasedStorage{}, &generationSegmentStorage{}, &generationLargeSegmentStorage{}, cursors, 0, nil)
	require.NoError(t, err)

	snapshotter := &generationSnapshotterStub{}
	derived := original.WithSnapshotter(snapshotter).WithFlagSpecVersion("1.3")
	assert.Nil(t, original.Snapshotter())
	assert.Empty(t, original.FlagSpecVersion())
	assert.Same(t, snapshotter, derived.Snapshotter())
	assert.Equal(t, "1.3", derived.FlagSpecVersion())
}

func TestIncrementalCommitReplacesDestinationBucketWithNestedBucket(t *testing.T) {
	path := newIncrementalCommitDestination(t, "current", "42", incrementalCommitManifest(6, 42))
	destination, err := persistent.NewBoltWrapper(path, nil)
	require.NoError(t, err)
	require.NoError(t, destination.Update(func(tx *bolt.Tx) error {
		_, err := tx.Bucket([]byte("flags")).CreateBucket([]byte("nested"))
		return err
	}))
	require.NoError(t, destination.Discard())

	persistence, _ := newIncrementalCommitCandidate(t, "new", "43")
	require.NoError(t, persistence.CommitIncremental(context.Background(), path, incrementalCommitManifest(7, 43)))
	assert.Equal(t, "new", readBoltContents(t, path)["flags"]["split-a"])
}

// cancelAfterContext reports cancellation from its limit-th Err call on, so every ctx check in a commit is reached.
type cancelAfterContext struct {
	context.Context
	checks, limit int
}

func (c *cancelAfterContext) Err() error {
	c.checks++
	if c.checks > c.limit {
		return context.Canceled
	}
	return nil
}

func TestIncrementalCommitCancellationAtEveryCheckLeavesConsistentDestination(t *testing.T) {
	var rolledBack, committedThenCancelled, succeeded int
	var lastErr error
	oldPath := newIncrementalCommitDestination(t, "current", "42", incrementalCommitManifest(6, 42))
	oldContents := readBoltContents(t, oldPath)
	newPath := newIncrementalCommitDestination(t, "current", "42", incrementalCommitManifest(6, 42))
	completedPersistence, _ := newIncrementalCommitCandidate(t, "new", "43")
	require.NoError(t, completedPersistence.CommitIncremental(context.Background(), newPath, incrementalCommitManifest(7, 43)))
	newContents := readBoltContents(t, newPath)
	require.NotEqual(t, oldContents, newContents)

	for limit := 0; limit < 40; limit++ {
		path := newIncrementalCommitDestination(t, "current", "42", incrementalCommitManifest(6, 42))
		persistence, _ := newIncrementalCommitCandidate(t, "new", "43")
		ctx := &cancelAfterContext{Context: context.Background(), limit: limit}

		err := persistence.CommitIncremental(ctx, path, incrementalCommitManifest(7, 43))
		lastErr = err
		contents := readBoltContents(t, path)
		flags := contents["flags"]["split-a"]
		manifest := readCommittedManifest(t, path)
		switch {
		case err == nil:
			succeeded++
			require.Equal(t, "new", flags, "limit %d", limit)
			require.Equal(t, uint64(7), manifest.Generation, "limit %d", limit)
			require.Equal(t, newContents, contents, "limit %d: a completed commit must hold wholly new state", limit)
		case errors.Is(err, ErrCandidatePersistenceStale):
			require.ErrorIs(t, err, context.Canceled, "limit %d", limit)
			switch flags {
			case "current":
				rolledBack++
				require.Equal(t, uint64(6), manifest.Generation, "limit %d", limit)
				require.Equal(t, oldContents, contents, "limit %d: a rolled back commit must hold wholly old state", limit)
			case "new":
				committedThenCancelled++
				require.Equal(t, uint64(7), manifest.Generation, "limit %d", limit)
				require.Equal(t, newContents, contents, "limit %d: a committed cancellation must hold wholly new state", limit)
			default:
				t.Fatalf("limit %d: unexpected durable flag value %q", limit, flags)
			}
		default:
			require.ErrorIs(t, err, context.Canceled, "limit %d", limit)
			require.Equal(t, oldContents, contents, "limit %d: cancellation before mutation must hold wholly old state", limit)
		}
	}
	require.NotZero(t, rolledBack, "no limit rolled back a cancelled mutation")
	require.NotZero(t, committedThenCancelled, "no limit committed before observing cancellation")
	require.NotZero(t, succeeded, "limit range never let the commit finish")
	require.NoError(t, lastErr, "the largest cancellation limit must complete successfully")
}

func TestCommitCancellationAtEveryCheckNeverCorruptsDestination(t *testing.T) {
	var cancelledBeforeMutation, cancelledAfterMutation, succeeded int
	var sawRolledBack, sawCommittedThenCancelled bool
	// A full commit refuses a destination that already holds a manifest, so seed a plain legacy one
	// with the same buckets and cursor the candidate writes.
	seedLegacyDestination := func(path string) {
		destination, err := persistent.NewBoltWrapper(path, nil)
		require.NoError(t, err)
		writeIncrementalCommitFixture(t, destination, "current", "42", nil)
		require.NoError(t, destination.Discard())
	}
	oldPath := filepath.Join(t.TempDir(), "old.db")
	seedLegacyDestination(oldPath)
	oldContents := readBoltContents(t, oldPath)
	newPath := filepath.Join(t.TempDir(), "new.db")
	seedLegacyDestination(newPath)
	fullPersistence, _ := newIncrementalCommitCandidate(t, "new", "43")
	require.NoError(t, fullPersistence.Commit(context.Background(), newPath))
	newContents := readBoltContents(t, newPath)
	require.NotEqual(t, oldContents, newContents, "the seed must differ from the candidate in every bucket")

	for limit := 0; limit < 40; limit++ {
		path := filepath.Join(t.TempDir(), "exact.db")
		seedLegacyDestination(path)
		persistence, _ := newIncrementalCommitCandidate(t, "new", "43")
		ctx := &cancelAfterContext{Context: context.Background(), limit: limit}

		err := persistence.Commit(ctx, path)
		contents := readBoltContents(t, path)
		flags := contents["flags"]["split-a"]
		switch {
		case err == nil:
			succeeded++
			require.Equal(t, newContents, contents, "limit %d: a completed commit must hold exactly the new data", limit)
		case errors.Is(err, ErrCandidatePersistenceStale):
			cancelledAfterMutation++
			require.ErrorIs(t, err, context.Canceled, "limit %d", limit)
			require.Contains(t, []string{"current", "new"}, flags, "limit %d: a cancelled mutation must leave all-old or all-new data", limit)
			if flags == "new" {
				sawCommittedThenCancelled = true
				require.Equal(t, newContents, contents, "limit %d: a cancelled mutation must not leave a mix of old and new buckets", limit)
			} else {
				sawRolledBack = true
				require.Equal(t, oldContents, contents, "limit %d: a rolled back mutation must restore every old bucket", limit)
			}
		default:
			cancelledBeforeMutation++
			require.ErrorIs(t, err, context.Canceled, "limit %d", limit)
			require.Equal(t, oldContents, contents, "limit %d: cancellation before mutation must not touch the destination", limit)
		}
	}
	require.NotZero(t, cancelledBeforeMutation, "no limit cancelled before mutation")
	require.NotZero(t, cancelledAfterMutation, "no limit cancelled after mutation began, so rollback was never exercised")
	require.NotZero(t, succeeded, "limit range never let the commit finish")
	require.True(t, sawRolledBack || sawCommittedThenCancelled, "mutation outcome was never observed")
}

func TestIncrementalCommitRejectsDifferentCellOrEnvironment(t *testing.T) {
	for name, mutate := range map[string]func(*GenerationManifest){
		"cell":        func(m *GenerationManifest) { m.CellID = "other-cell" },
		"environment": func(m *GenerationManifest) { m.EnvironmentID = "other-env" },
	} {
		t.Run(name, func(t *testing.T) {
			path := newIncrementalCommitDestination(t, "current", "42", incrementalCommitManifest(7, 42))
			before := readBoltContents(t, path)
			persistence, _ := newIncrementalCommitCandidate(t, "next", "43")
			next := incrementalCommitManifest(8, 43)
			mutate(&next)
			err := persistence.CommitIncremental(context.Background(), path, next)
			require.Error(t, err)
			assert.NotErrorIs(t, err, ErrCandidatePersistenceStale)
			assert.Equal(t, before, readBoltContents(t, path))
		})
	}
}

func TestIncrementalCommitRejectsManifestBucketWithoutRecord(t *testing.T) {
	path := newIncrementalCommitDestination(t, "current", "42", incrementalCommitManifest(7, 42))
	db, err := persistent.NewBoltWrapper(path, nil)
	require.NoError(t, err)
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(generationManifestBucket).Delete(generationManifestKey)
	}))
	require.NoError(t, db.Discard())
	before := readBoltContents(t, path)

	persistence, _ := newIncrementalCommitCandidate(t, "next", "43")
	err = persistence.CommitIncremental(context.Background(), path, incrementalCommitManifest(1, 43))
	require.Error(t, err)
	assert.ErrorContains(t, err, "generation manifest bucket holds no manifest record")
	assert.Equal(t, before, readBoltContents(t, path))
}

func requireGenerationTestSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink capability is unavailable: %v", err)
		}
		require.NoError(t, err)
	}
}

func TestVerifyOpenedDestinationChecksPathIdentity(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.db")
	other := filepath.Join(dir, "other.db")
	require.NoError(t, os.WriteFile(target, []byte("target"), 0o600))
	require.NoError(t, os.WriteFile(other, []byte("other"), 0o600))
	file, err := os.Open(target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, file.Close()) })

	require.NoError(t, verifyOpenedDestination(target, file))
	require.Error(t, verifyOpenedDestination(other, file), "a different regular file must fail the identity check")
	link := filepath.Join(dir, "cell.db")
	requireGenerationTestSymlink(t, target, link)
	require.Error(t, verifyOpenedDestination(link, file), "the recheck must use Lstat and reject a final symlink")
}

func TestDestinationOpenRecheckCreatesRegularFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cell.db")
	file, err := openDestinationFileWithRecheck(path, os.O_RDWR|os.O_CREATE, 0o600)
	require.NoError(t, err)
	require.NoError(t, file.Close())
	file, err = openDestinationFileWithRecheck(path, os.O_RDWR|os.O_CREATE, 0o600)
	require.NoError(t, err)
	require.NoError(t, file.Close())
}

func TestDestinationOpenRecheckRetriesExclusiveCreateConflict(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cell.db")
	var flags []int
	openFile := func(path string, flag int, perm os.FileMode) (*os.File, error) {
		flags = append(flags, flag)
		if len(flags) == 2 {
			require.NoError(t, os.WriteFile(path, []byte("winning writer"), perm))
			return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrExist}
		}
		return os.OpenFile(path, flag, perm)
	}

	file, err := openDestinationFileWithRecheckFunc(path, os.O_RDWR|os.O_CREATE, 0o600, openFile)
	require.NoError(t, err)
	require.NoError(t, file.Close())
	require.Len(t, flags, 3)
	assert.Zero(t, flags[0]&(os.O_CREATE|os.O_EXCL))
	assert.NotZero(t, flags[1]&os.O_CREATE)
	assert.NotZero(t, flags[1]&os.O_EXCL)
	assert.Zero(t, flags[2]&(os.O_CREATE|os.O_EXCL))
}

func TestDestinationOpenRecheckReportsReopenError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cell.db")
	opens := 0
	openFile := func(path string, flag int, perm os.FileMode) (*os.File, error) {
		opens++
		switch opens {
		case 2:
			require.NoError(t, os.WriteFile(path, []byte("winning writer"), perm))
			return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrExist}
		case 3:
			require.NoError(t, os.Remove(path))
		}
		return os.OpenFile(path, flag, perm)
	}

	file, err := openDestinationFileWithRecheckFunc(path, os.O_RDWR|os.O_CREATE, 0o600, openFile)
	if err == nil {
		require.NoError(t, file.Close())
	}
	require.Error(t, err)
	assert.ErrorIs(t, err, os.ErrNotExist)
	assert.ErrorContains(t, err, "destination changed during open")
	assert.Equal(t, 3, opens)
}

func TestDestinationOpenRecheckRejectsTruncation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cell.db")
	original := []byte("destination contents must survive")
	require.NoError(t, os.WriteFile(path, original, 0o600))

	file, err := openDestinationFileWithRecheck(path, os.O_RDWR|os.O_TRUNC, 0o600)
	if err == nil {
		require.NoError(t, file.Close())
	}
	assert.Error(t, err)
	assert.ErrorContains(t, err, "truncation")
	contents, readErr := os.ReadFile(path)
	require.NoError(t, readErr)
	assert.Equal(t, original, contents)
}

func TestDestinationOpenRecheckRejectsFinalSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.db")
	link := filepath.Join(dir, "cell.db")
	requireGenerationTestSymlink(t, target, link)

	file, err := openDestinationFileWithRecheck(link, os.O_RDWR|os.O_CREATE, 0o600)
	if err == nil {
		require.NoError(t, file.Close())
	}
	require.Error(t, err)
	_, statErr := os.Stat(target)
	assert.ErrorIs(t, statErr, os.ErrNotExist, "the link target must not be created")
}

func TestDefaultDestinationOpenRejectsFinalSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.db")
	link := filepath.Join(dir, "cell.db")
	requireGenerationTestSymlink(t, target, link)

	destination, err := (&CandidatePersistence{}).open(link)
	if err == nil {
		require.NoError(t, destination.Discard())
	}
	require.Error(t, err, "the default Bolt open must not follow a final-component symlink")
	_, statErr := os.Stat(target)
	assert.ErrorIs(t, statErr, os.ErrNotExist, "the link target must not be created")
}

func TestCommitsRejectSymlinkDestination(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "data", "cell.db")
	require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
	link := filepath.Join(dir, "cell.db")
	requireGenerationTestSymlink(t, target, link)

	persistence, _ := newIncrementalCommitCandidate(t, "next", "43")
	require.Error(t, persistence.CommitIncremental(context.Background(), link, incrementalCommitManifest(1, 43)))
	require.Error(t, persistence.Commit(context.Background(), link))
	_, err := os.Stat(target)
	assert.ErrorIs(t, err, os.ErrNotExist, "the link target must not be created")
}

func TestCommitsResolveDestinationParentBeforeOpen(t *testing.T) {
	dir := t.TempDir()
	realParent := filepath.Join(dir, "real")
	require.NoError(t, os.Mkdir(realParent, 0o755))
	aliasParent := filepath.Join(dir, "alias")
	requireGenerationTestSymlink(t, realParent, aliasParent)
	resolvedRealParent, err := filepath.EvalSymlinks(realParent)
	require.NoError(t, err)

	persistence, _ := newIncrementalCommitCandidate(t, "next", "43")
	var openedPath string
	persistence.openDestination = func(path string) (destinationPersistence, error) {
		openedPath = path
		return persistent.NewBoltWrapper(path, nil)
	}
	require.NoError(t, persistence.CommitIncremental(context.Background(), filepath.Join(aliasParent, "cell.db"), incrementalCommitManifest(1, 43)))
	assert.Equal(t, filepath.Join(resolvedRealParent, "cell.db"), openedPath)
	require.NoError(t, persistence.Commit(context.Background(), filepath.Join(aliasParent, "full.db")))
	assert.Equal(t, filepath.Join(resolvedRealParent, "full.db"), openedPath)
}
