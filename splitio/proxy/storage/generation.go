package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"

	commonsstorage "github.com/splitio/go-split-commons/v10/storage"
	commonstorage "github.com/splitio/split-synchronizer/v5/splitio/common/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	bolt "go.etcd.io/bbolt"
)

// GenerationCursors is the immutable cursor view associated with one complete storage generation.
// Large-segment cursors are durable manifest state; incremental candidate commits reject them until that path
// integrates the durable large-segment collection.
type GenerationCursors struct {
	Splits            int64            `json:"splits"`
	RuleBasedSegments int64            `json:"rule_based_segments"`
	Segments          map[string]int64 `json:"segments"`
	LargeSegments     map[string]int64 `json:"large_segments"`
}

func cloneCursors(cursors GenerationCursors) GenerationCursors {
	cloned := GenerationCursors{
		Splits:            cursors.Splits,
		RuleBasedSegments: cursors.RuleBasedSegments,
		Segments:          make(map[string]int64, len(cursors.Segments)),
		LargeSegments:     make(map[string]int64, len(cursors.LargeSegments)),
	}
	for name, cursor := range cursors.Segments {
		cloned.Segments[name] = cursor
	}
	for name, cursor := range cursors.LargeSegments {
		cloned.LargeSegments[name] = cursor
	}
	return cloned
}

// GenerationStores is a complete storage view. Its references, cursor maps, and flag-set slice cannot be mutated
// through the value returned by NewGenerationStores or its accessors.
type GenerationStores struct {
	flags             ProxySplitStorage
	ruleBasedSegments ProxyRuleBasedSegmentsStorage
	segments          ProxySegmentStorage
	largeSegments     commonsstorage.LargeSegmentsStorage
	cursors           GenerationCursors
	historyFloor      int64
	flagSets          []string
	flagSpecVersion   string
	snapshotter       commonstorage.Snapshotter
}

func nilStorage(storage any) bool {
	value := reflect.ValueOf(storage)
	if !value.IsValid() {
		return true
	}
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}

// NewGenerationStores validates and captures a complete storage view without publishing it.
func NewGenerationStores(
	flags ProxySplitStorage,
	ruleBasedSegments ProxyRuleBasedSegmentsStorage,
	segments ProxySegmentStorage,
	largeSegments commonsstorage.LargeSegmentsStorage,
	cursors GenerationCursors,
	historyFloor int64,
	flagSets []string,
) (GenerationStores, error) {
	if nilStorage(flags) {
		return GenerationStores{}, errors.New("generation flags storage is required")
	}
	if nilStorage(ruleBasedSegments) {
		return GenerationStores{}, errors.New("generation rule-based segments storage is required")
	}
	if nilStorage(segments) {
		return GenerationStores{}, errors.New("generation segments storage is required")
	}
	if nilStorage(largeSegments) {
		return GenerationStores{}, errors.New("generation large segments storage is required")
	}
	if historyFloor < -1 {
		return GenerationStores{}, fmt.Errorf("generation history floor %d is invalid", historyFloor)
	}

	return GenerationStores{
		flags:             flags,
		ruleBasedSegments: ruleBasedSegments,
		segments:          segments,
		largeSegments:     largeSegments,
		cursors:           cloneCursors(cursors),
		historyFloor:      historyFloor,
		flagSets:          append([]string(nil), flagSets...),
	}, nil
}

// Flags returns the generation's feature flag storage.
func (g GenerationStores) Flags() ProxySplitStorage { return g.flags }

// RuleBasedSegments returns the generation's rule-based segment storage.
func (g GenerationStores) RuleBasedSegments() ProxyRuleBasedSegmentsStorage {
	return g.ruleBasedSegments
}

// Segments returns the generation's regular segment storage.
func (g GenerationStores) Segments() ProxySegmentStorage { return g.segments }

// LargeSegments returns the generation's large segment storage.
func (g GenerationStores) LargeSegments() commonsstorage.LargeSegmentsStorage { return g.largeSegments }

// Cursors returns a deep copy of the generation's cursor view.
func (g GenerationStores) Cursors() GenerationCursors { return cloneCursors(g.cursors) }

// WithSnapshotter returns a copy whose snapshot source belongs to this same generation.
func (g GenerationStores) WithSnapshotter(snapshotter commonstorage.Snapshotter) GenerationStores {
	g.snapshotter = snapshotter
	return g
}

// Snapshotter returns the snapshot source owned by this generation.
func (g GenerationStores) Snapshotter() commonstorage.Snapshotter { return g.snapshotter }

// HistoryFloor returns the oldest supported history cursor, or -1 when no history has been published.
func (g GenerationStores) HistoryFloor() int64 { return g.historyFloor }

// WithFlagSpecVersion returns a copy that records the flag spec version this generation was built for.
func (g GenerationStores) WithFlagSpecVersion(version string) GenerationStores {
	g.flagSpecVersion = version
	return g
}

// FlagSpecVersion returns the spec version this generation serves, or "" when it is unknown.
func (g GenerationStores) FlagSpecVersion() string { return g.flagSpecVersion }

// FlagSets returns a copy of the generation's configured flag-set filter.
func (g GenerationStores) FlagSets() []string { return append([]string(nil), g.flagSets...) }

// ErrCandidatePersistenceStale reports a destination commit that failed or was cancelled after mutation began.
// Its durable outcome is unknown, so the crash ledger must reconcile it against the same candidate and path.
var ErrCandidatePersistenceStale = errors.New("candidate persistence is stale and requires reconciliation")

// ErrCandidatePersistenceUnchanged reports that the durable state already matches the candidate.
var ErrCandidatePersistenceUnchanged = errors.New("candidate persistence is unchanged")

var errCandidatePersistenceDiscarded = errors.New("candidate persistence is discarded")

type destinationPersistence interface {
	persistent.DBWrapper
	Sync() error
	Discard() error
}

// CandidatePersistence owns a private candidate database and copies it to a durable path on Commit.
type CandidatePersistence struct {
	candidate       *persistent.BoltDBWrapper
	openDestination func(string) (destinationPersistence, error)
	discarded       bool
}

func (c *CandidatePersistence) open(path string) (destinationPersistence, error) {
	if c.openDestination != nil {
		return c.openDestination(path)
	}
	return persistent.NewBoltWrapper(path, &bolt.Options{OpenFile: openDestinationFile})
}

// NewCandidatePersistence takes exclusive ownership of a complete private BoltInMemoryMode candidate.
func NewCandidatePersistence(candidate *persistent.BoltDBWrapper) (*CandidatePersistence, error) {
	if candidate == nil {
		return nil, errors.New("candidate database is nil")
	}
	if err := candidate.ClaimPrivateCandidate(); err != nil {
		return nil, err
	}
	return &CandidatePersistence{candidate: candidate}, nil
}

type candidateEntries func(func(key, value []byte) error) error
type candidateBuckets func(func(name []byte, sequence uint64, entries candidateEntries) error) error
type destinationBucketFactory func(name []byte, sequence uint64) (func(key, value []byte) error, error)

func copyCandidateBuckets(ctx context.Context, buckets candidateBuckets, createBucket destinationBucketFactory) error {
	return buckets(func(name []byte, sequence uint64, entries candidateEntries) error {
		put, err := createBucket(name, sequence)
		if err != nil {
			return err
		}
		return entries(func(key, value []byte) error {
			if value == nil {
				return fmt.Errorf("nested bucket %q is not supported in candidate persistence", name)
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			// Bucket.Put retains value until the destination commits, after the candidate View has closed.
			return put(append([]byte(nil), key...), append([]byte(nil), value...))
		})
	})
}

type candidateWriteObserver func(bucket, key string)

func sameManifestState(left, right GenerationManifest) bool {
	return left.Schema == right.Schema && left.CellID == right.CellID && left.EnvironmentID == right.EnvironmentID && left.Incarnation == right.Incarnation &&
		left.EnvironmentHash == right.EnvironmentHash && left.SpecVersion == right.SpecVersion &&
		slices.Equal(left.FlagSets, right.FlagSets) && left.HistoryFloor == right.HistoryFloor &&
		left.Cursors.Splits == right.Cursors.Splits &&
		left.Cursors.RuleBasedSegments == right.Cursors.RuleBasedSegments &&
		maps.Equal(left.Cursors.Segments, right.Cursors.Segments) &&
		maps.Equal(left.Cursors.LargeSegments, right.Cursors.LargeSegments) &&
		left.Complete == right.Complete
}

func bucketEntriesEqual(ctx context.Context, candidate, destination *bolt.Bucket) (bool, error) {
	if candidate.Sequence() != destination.Sequence() {
		return false, nil
	}
	candidateCursor := candidate.Cursor()
	destinationCursor := destination.Cursor()
	candidateKey, candidateValue := candidateCursor.First()
	destinationKey, destinationValue := destinationCursor.First()
	for candidateKey != nil || destinationKey != nil {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if candidateKey == nil || destinationKey == nil ||
			!bytes.Equal(candidateKey, destinationKey) || !bytes.Equal(candidateValue, destinationValue) {
			return false, nil
		}
		candidateKey, candidateValue = candidateCursor.Next()
		destinationKey, destinationValue = destinationCursor.Next()
	}
	return true, nil
}

func candidateBucketsEqual(ctx context.Context, candidateTx, destinationTx *bolt.Tx) (bool, error) {
	equal := true
	if err := candidateTx.ForEach(func(name []byte, candidate *bolt.Bucket) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		destination := destinationTx.Bucket(name)
		if destination == nil {
			equal = false
			return nil
		}
		bucketEqual, err := bucketEntriesEqual(ctx, candidate, destination)
		if err != nil {
			return err
		}
		if !bucketEqual {
			equal = false
		}
		return nil
	}); err != nil {
		return false, err
	}
	if err := destinationTx.ForEach(func(name []byte, _ *bolt.Bucket) error {
		if !bytes.Equal(name, generationManifestBucket) && candidateTx.Bucket(name) == nil {
			equal = false
		}
		return nil
	}); err != nil {
		return false, err
	}
	return equal, nil
}

func bucketHasNestedBucket(bucket *bolt.Bucket) (bool, error) {
	nested := false
	err := bucket.ForEach(func(_, value []byte) error {
		if value == nil {
			nested = true
		}
		return nil
	})
	return nested, err
}

func putCandidateBucket(ctx context.Context, destination, candidate *bolt.Bucket, name []byte, observe candidateWriteObserver) error {
	if destination.Sequence() != candidate.Sequence() {
		if err := destination.SetSequence(candidate.Sequence()); err != nil {
			return err
		}
	}
	return candidate.ForEach(func(key, value []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if value == nil {
			return fmt.Errorf("nested bucket %q is not supported in candidate persistence", name)
		}
		if err := destination.Put(append([]byte(nil), key...), append([]byte(nil), value...)); err != nil {
			return err
		}
		if observe != nil {
			observe(string(name), string(key))
		}
		return nil
	})
}

func syncBucketEntries(ctx context.Context, candidate, destination *bolt.Bucket, name []byte, observe candidateWriteObserver) error {
	if destination.Sequence() != candidate.Sequence() {
		if err := destination.SetSequence(candidate.Sequence()); err != nil {
			return err
		}
	}
	candidateCursor := candidate.Cursor()
	destinationCursor := destination.Cursor()
	candidateKey, candidateValue := candidateCursor.First()
	destinationKey, destinationValue := destinationCursor.First()
	for candidateKey != nil || destinationKey != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		comparison := 0
		if candidateKey == nil {
			comparison = 1
		} else if destinationKey == nil {
			comparison = -1
		} else {
			comparison = bytes.Compare(candidateKey, destinationKey)
		}
		switch {
		case comparison < 0:
			if err := destination.Put(append([]byte(nil), candidateKey...), append([]byte(nil), candidateValue...)); err != nil {
				return err
			}
			if observe != nil {
				observe(string(name), string(candidateKey))
			}
			destinationCursor.Seek(candidateKey)
			destinationKey, destinationValue = destinationCursor.Next()
			candidateKey, candidateValue = candidateCursor.Next()
		case comparison > 0:
			deletedKey := append([]byte(nil), destinationKey...)
			if err := destinationCursor.Delete(); err != nil {
				return err
			}
			destinationKey, destinationValue = destinationCursor.Seek(deletedKey)
		default:
			if !bytes.Equal(candidateValue, destinationValue) {
				if err := destination.Put(append([]byte(nil), candidateKey...), append([]byte(nil), candidateValue...)); err != nil {
					return err
				}
				if observe != nil {
					observe(string(name), string(candidateKey))
				}
				destinationCursor.Seek(candidateKey)
			}
			candidateKey, candidateValue = candidateCursor.Next()
			destinationKey, destinationValue = destinationCursor.Next()
		}
	}
	return nil
}

func syncCandidateBuckets(ctx context.Context, candidateTx, destinationTx *bolt.Tx, observe candidateWriteObserver) error {
	if err := candidateTx.ForEach(func(name []byte, candidate *bolt.Bucket) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		destination := destinationTx.Bucket(name)
		if destination == nil {
			created, err := destinationTx.CreateBucketIfNotExists(name)
			if err != nil {
				return err
			}
			return putCandidateBucket(ctx, created, candidate, name, observe)
		}
		nested, err := bucketHasNestedBucket(destination)
		if err != nil {
			return err
		}
		if nested {
			if err := destinationTx.DeleteBucket(name); err != nil {
				return err
			}
			destination, err = destinationTx.CreateBucketIfNotExists(name)
			if err != nil {
				return err
			}
			return putCandidateBucket(ctx, destination, candidate, name, observe)
		}
		return syncBucketEntries(ctx, candidate, destination, name, observe)
	}); err != nil {
		return err
	}
	var stale [][]byte
	if err := destinationTx.ForEach(func(name []byte, _ *bolt.Bucket) error {
		if !bytes.Equal(name, generationManifestBucket) && candidateTx.Bucket(name) == nil {
			stale = append(stale, append([]byte(nil), name...))
		}
		return nil
	}); err != nil {
		return err
	}
	for _, name := range stale {
		if err := destinationTx.DeleteBucket(name); err != nil {
			return err
		}
	}
	return nil
}

// CommitIncremental writes only changed keys and writes the completed manifest last in the same transaction.
// Incarnations are epochs: an older incarnation is rejected and a newer one may restart the generation sequence.
// Within one incarnation an older generation is rejected, and a repeat of the durable generation is accepted only as
// an exact retry. A newer candidate identical to durable state returns ErrCandidatePersistenceUnchanged without writing.
func (c *CandidatePersistence) CommitIncremental(ctx context.Context, exactBoltPath string, manifest GenerationManifest) error {
	return c.commitIncremental(ctx, exactBoltPath, manifest, nil)
}

func (c *CandidatePersistence) commitIncremental(ctx context.Context, exactBoltPath string, manifest GenerationManifest, observe candidateWriteObserver) error {
	if c.discarded {
		return errCandidatePersistenceDiscarded
	}
	if exactBoltPath == persistent.BoltInMemoryMode {
		return errors.New("destination database must use a durable path")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateGenerationManifest(manifest); err != nil {
		return err
	}

	err := c.validateCandidate()
	if err != nil {
		return fmt.Errorf("reading candidate database: %w", err)
	}
	err = c.candidate.View(func(tx *bolt.Tx) error {
		return validateCandidateManifestCursors(tx, manifest)
	})
	if err != nil {
		return fmt.Errorf("reading candidate database: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	resolvedPath, err := resolveDestinationPath(exactBoltPath)
	if err != nil {
		return err
	}
	exactBoltPath = resolvedPath
	if err := checkDestinationFileEntry(exactBoltPath); err != nil {
		return err
	}
	destination, err := c.open(exactBoltPath)
	if err != nil {
		return fmt.Errorf("opening destination database: %w", err)
	}
	// An abandoned destination is only closed. Unlinking it could remove a database another writer committed meanwhile.
	abandon := func(err error) error {
		return errors.Join(err, destination.Discard())
	}
	if err := ctx.Err(); err != nil {
		return abandon(err)
	}

	previousManifest, manifestErr := ReadGenerationManifest(destination)
	hasPreviousManifest := manifestErr == nil
	switch {
	case hasPreviousManifest:
		if manifest.CellID != previousManifest.CellID || manifest.EnvironmentID != previousManifest.EnvironmentID {
			return abandon(errors.New("destination holds a generation of a different cell or environment"))
		}
		if manifest.Incarnation < previousManifest.Incarnation {
			return abandon(fmt.Errorf("candidate incarnation %d is older than durable incarnation %d", manifest.Incarnation, previousManifest.Incarnation))
		}
		if manifest.Incarnation == previousManifest.Incarnation && manifest.Generation < previousManifest.Generation {
			return abandon(fmt.Errorf("candidate generation %d is older than durable generation %d", manifest.Generation, previousManifest.Generation))
		}
	case errors.Is(manifestErr, ErrGenerationManifestMissing):
		// A missing bucket denotes a fresh or legacy destination; every other read error is fatal.
	default:
		return abandon(fmt.Errorf("reading destination generation manifest: %w", manifestErr))
	}
	entitiesEqual := false
	err = c.candidate.View(func(candidateTx *bolt.Tx) error {
		return destination.View(func(destinationTx *bolt.Tx) error {
			var compareErr error
			entitiesEqual, compareErr = candidateBucketsEqual(ctx, candidateTx, destinationTx)
			return compareErr
		})
	})
	if err != nil {
		return abandon(err)
	}
	unchanged := hasPreviousManifest && entitiesEqual && sameManifestState(previousManifest, manifest)
	if hasPreviousManifest && manifest.Incarnation == previousManifest.Incarnation && manifest.Generation == previousManifest.Generation && !unchanged {
		return abandon(fmt.Errorf("candidate diverges from durable generation %d", manifest.Generation))
	}
	if unchanged {
		// A cached meta page may not have reached disk if an earlier commit failed its file sync, so flush first.
		if err := destination.Sync(); err != nil {
			return abandon(fmt.Errorf("%w: syncing destination database: %w", ErrCandidatePersistenceStale, err))
		}
		if err := destination.Discard(); err != nil {
			return fmt.Errorf("closing destination database: %w", err)
		}
		// Sync before reporting success, so a retry after a failed directory sync cannot skip the durability step.
		if err := syncParentDirectory(exactBoltPath); err != nil {
			return fmt.Errorf("%w: %w", ErrCandidatePersistenceStale, err)
		}
		return ErrCandidatePersistenceUnchanged
	}
	if err := ctx.Err(); err != nil {
		return abandon(err)
	}

	// Mutation begins here: from now on a failure or cancellation leaves the durable outcome unknown.
	err = destination.Update(func(tx *bolt.Tx) error {
		return c.candidate.View(func(candidateTx *bolt.Tx) error {
			if err := validateCandidateManifestCursors(candidateTx, manifest); err != nil {
				return err
			}
			if err := syncCandidateBuckets(ctx, candidateTx, tx, observe); err != nil {
				return err
			}
			if err := WriteGenerationManifest(tx, manifest); err != nil {
				return err
			}
			if observe != nil {
				observe(string(generationManifestBucket), string(generationManifestKey))
			}
			return nil
		})
	})
	if ctxErr := ctx.Err(); err == nil && ctxErr != nil {
		err = ctxErr
	}
	if closeErr := destination.Discard(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = syncParentDirectory(exactBoltPath)
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrCandidatePersistenceStale, err)
	}
	return nil
}

// Commit replaces every bucket of exactBoltPath with the candidate's buckets within one destination transaction,
// so no stale entity or cursor survives. It returns nil only after the destination is closed, which syncs it to disk.
// A destination holding a generation manifest is refused before mutation, because only CommitIncremental may replace one.
func (c *CandidatePersistence) Commit(ctx context.Context, exactBoltPath string) error {
	if c.discarded {
		return errCandidatePersistenceDiscarded
	}
	if exactBoltPath == persistent.BoltInMemoryMode {
		return errors.New("destination database must use a durable path")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	err := c.validateCandidate()
	if err != nil {
		return fmt.Errorf("reading candidate database: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	resolvedPath, err := resolveDestinationPath(exactBoltPath)
	if err != nil {
		return err
	}
	exactBoltPath = resolvedPath
	if err := checkDestinationFileEntry(exactBoltPath); err != nil {
		return err
	}
	destination, err := c.open(exactBoltPath)
	if err != nil {
		return fmt.Errorf("opening destination database: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(err, destination.Discard())
	}
	err = destination.View(func(tx *bolt.Tx) error {
		if tx.Bucket(generationManifestBucket) != nil {
			return errors.New("destination holds a generation manifest that a full commit would replace; use CommitIncremental")
		}
		return nil
	})
	if err != nil {
		return errors.Join(err, destination.Discard())
	}

	// Mutation begins here: from now on a failure or cancellation leaves the durable outcome unknown.
	err = destination.Update(func(tx *bolt.Tx) error {
		var existing [][]byte
		if err := tx.ForEach(func(name []byte, _ *bolt.Bucket) error {
			existing = append(existing, append([]byte(nil), name...))
			return nil
		}); err != nil {
			return err
		}
		for _, name := range existing {
			if err := tx.DeleteBucket(name); err != nil {
				return err
			}
		}
		return c.candidate.View(func(candidateTx *bolt.Tx) error {
			return copyCandidateBuckets(ctx,
				candidateBuckets(func(yield func(name []byte, sequence uint64, entries candidateEntries) error) error {
					return candidateTx.ForEach(func(name []byte, bucket *bolt.Bucket) error {
						return yield(name, bucket.Sequence(), candidateEntries(bucket.ForEach))
					})
				}),
				destinationBucketFactory(func(name []byte, sequence uint64) (func(key, value []byte) error, error) {
					created, err := tx.CreateBucketIfNotExists(name)
					if err != nil {
						return nil, err
					}
					if err := created.SetSequence(sequence); err != nil {
						return nil, err
					}
					return created.Put, nil
				}),
			)
		})
	})
	if ctxErr := ctx.Err(); err == nil && ctxErr != nil {
		err = ctxErr
	}
	if closeErr := destination.Discard(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = syncParentDirectory(exactBoltPath)
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrCandidatePersistenceStale, err)
	}
	return nil
}

func validateCandidateManifestCursors(tx *bolt.Tx, manifest GenerationManifest) error {
	if len(manifest.Cursors.LargeSegments) != 0 {
		return fmt.Errorf("%w: %d large segment cursors", ErrLargeSegmentsRebuildRequired, len(manifest.Cursors.LargeSegments))
	}
	return persistent.ValidateStoredCursors(
		tx, manifest.Cursors.Splits, manifest.Cursors.RuleBasedSegments, manifest.Cursors.Segments,
	)
}

func (c *CandidatePersistence) validateCandidate() error {
	return c.candidate.View(func(tx *bolt.Tx) error {
		return tx.ForEach(func(name []byte, bucket *bolt.Bucket) error {
			if bytes.Equal(name, generationManifestBucket) {
				return errors.New("generation manifest bucket is reserved")
			}
			return bucket.ForEach(func(_, value []byte) error {
				if value == nil {
					return fmt.Errorf("nested bucket %q is not supported in candidate persistence", name)
				}
				return nil
			})
		})
	})
}

// resolveDestinationPath keeps the Bolt open and parent-directory sync on the same resolved parent path.
func resolveDestinationPath(path string) (string, error) {
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return "", fmt.Errorf("resolving destination parent directory: %w", err)
	}
	return filepath.Join(parent, filepath.Base(path)), nil
}

// checkDestinationFileEntry rejects symlinks and non-regular files before open.
// A missing destination may still be created.
func checkDestinationFileEntry(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("inspecting destination path: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return errors.New("destination database path must not be a symlink")
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("destination database path must be a regular file before open, got %s", info.Mode().Type())
	}
	return nil
}

// openDestinationFileWithRecheck avoids following a dangling symlink during creation, then verifies the opened handle.
func openDestinationFileWithRecheck(path string, flag int, perm os.FileMode) (*os.File, error) {
	return openDestinationFileWithRecheckFunc(path, flag, perm, os.OpenFile)
}

func openDestinationFileWithRecheckFunc(path string, flag int, perm os.FileMode, openFile func(string, int, os.FileMode) (*os.File, error)) (*os.File, error) {
	if flag&os.O_TRUNC != 0 {
		return nil, errors.New("destination database open must not request truncation")
	}
	if err := checkDestinationFileEntry(path); err != nil {
		return nil, err
	}
	openFlags := flag &^ (os.O_CREATE | os.O_EXCL | os.O_TRUNC)
	file, err := openFile(path, openFlags, perm)
	if errors.Is(err, os.ErrNotExist) && flag&os.O_CREATE != 0 {
		file, err = openFile(path, openFlags|os.O_CREATE|os.O_EXCL, perm)
		if errors.Is(err, os.ErrExist) {
			if err := checkDestinationFileEntry(path); err != nil {
				return nil, err
			}
			file, err = openFile(path, openFlags, perm)
			if err != nil {
				return nil, fmt.Errorf("destination changed during open: %w", err)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if err := verifyOpenedDestination(path, file); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return file, nil
}

// verifyOpenedDestination compares the opened handle with the final directory entry without following symlinks.
func verifyOpenedDestination(path string, file *os.File) error {
	openedInfo, err := file.Stat()
	if err != nil {
		return fmt.Errorf("stating opened destination database: %w", err)
	}
	pathInfo, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("rechecking destination path: %w", err)
	}
	if !openedInfo.Mode().IsRegular() || !pathInfo.Mode().IsRegular() {
		return errors.New("destination database changed to a non-regular file during open")
	}
	if pathInfo.Mode()&os.ModeSymlink != 0 || !os.SameFile(openedInfo, pathInfo) {
		return errors.New("destination database path is a symlink or changed identity during open")
	}
	return nil
}

func syncParentDirectory(path string) error {
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("opening destination parent directory: %w", err)
	}
	if err := directory.Sync(); err != nil {
		_ = directory.Close()
		return fmt.Errorf("syncing destination parent directory: %w", err)
	}
	if err := directory.Close(); err != nil {
		return fmt.Errorf("closing destination parent directory: %w", err)
	}
	return nil
}

// Discard closes and removes the temporary candidate. It is idempotent and never touches durable state.
func (c *CandidatePersistence) Discard() error {
	if c.discarded {
		return nil
	}
	c.discarded = true
	return c.candidate.Discard()
}
