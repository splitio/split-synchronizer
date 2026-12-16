package persistent

import (
	"bytes"
	"encoding/binary"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/splitio/go-toolkit/v5/logging"

	bolt "go.etcd.io/bbolt" // new fork maintained by etcd
)

// BoltInMemoryMode used to store ramdom db into temporal folder
const BoltInMemoryMode = ":memory:"
const inMemoryDBName = "splitio_"

// ErrorBucketNotFound error type for bucket not found
var ErrorBucketNotFound = errors.New("Bucket not found")

// ErrSegmentUnreadable marks a segment record that could not be decoded; the collection already logged it
var ErrSegmentUnreadable = errors.New("segment record is unreadable")

// ErrorKeyNotFound error type for key not found within a bucket
var ErrorKeyNotFound = errors.New("key not found")

// ErrBoltPathInUse reports an attempt to open a database already owned by this process.
var ErrBoltPathInUse = errors.New("bolt database path is already open")

const defaultBoltOpenTimeout = time.Second

type boltPathRegistration struct {
	owner *BoltDBWrapper
	info  os.FileInfo
}

var openBoltPaths = struct {
	sync.Mutex
	byPath map[string]boltPathRegistration
}{byPath: make(map[string]boltPathRegistration)}

// DBWrapper defines the interface for a Persistant storage wrapper
type DBWrapper interface {
	Update(func(*bolt.Tx) error) error
	View(func(*bolt.Tx) error) error
	Lock()
	Unlock()
	GetRawSnapshot() ([]byte, error)
}

// BoltDBWrapper is a boltdb-based implmentation of a persistent storage wrapper
type BoltDBWrapper struct {
	wrapped   *bolt.DB
	path      string
	canonical string
	temp      bool // true only for the throwaway file created by BoltInMemoryMode
	mutex     sync.Mutex
	ownership sync.Mutex
	claimed   bool // set once a private candidate has been handed to a new owner
	closed    bool
}

// ClaimPrivateCandidate transfers exclusive ownership of a private BoltInMemoryMode database to the caller.
// It fails for durable databases, for candidates already claimed, and for discarded candidates.
func (b *BoltDBWrapper) ClaimPrivateCandidate() error {
	b.ownership.Lock()
	defer b.ownership.Unlock()
	if !b.temp {
		return errors.New("candidate database is not a private in-memory database")
	}
	if b.closed {
		return errors.New("candidate database is already discarded")
	}
	if b.claimed {
		return errors.New("candidate database is already owned")
	}
	b.claimed = true
	return nil
}

// Discard closes the db and, when it is a BoltInMemoryMode throwaway, removes its file.
// A db opened on a real path is only closed, so a snapshot or user file is never deleted.
func (b *BoltDBWrapper) Discard() error {
	b.ownership.Lock()
	b.closed = true
	b.ownership.Unlock()
	closeErr := b.wrapped.Close()
	if closeErr == nil {
		openBoltPaths.Lock()
		if registration, ok := openBoltPaths.byPath[b.canonical]; ok && registration.owner == b {
			delete(openBoltPaths.byPath, b.canonical)
		}
		openBoltPaths.Unlock()
	}
	if !b.temp {
		return closeErr
	}
	if err := os.Remove(b.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.Join(closeErr, fmt.Errorf("error removing db file: %w", err))
	}
	return closeErr
}

// Update executes a RW function within a transaction
func (b *BoltDBWrapper) Update(f func(tx *bolt.Tx) error) error {
	return b.wrapped.Update(f)
}

// View executes a RO function wihtin a transaction
func (b *BoltDBWrapper) View(f func(tx *bolt.Tx) error) error {
	return b.wrapped.View(f)
}

// Lock grants exclusive access to the referenced db
func (b *BoltDBWrapper) Lock() {
	b.mutex.Lock()
}

// Unlock reliquishes exclusive access to the referenced db
func (b *BoltDBWrapper) Unlock() {
	b.mutex.Unlock()
}

// GetRawSnapshot dumps all the contents of the db into a raw byte buffer
func (b *BoltDBWrapper) GetRawSnapshot() ([]byte, error) {
	var buffer bytes.Buffer
	err := b.View(func(tx *bolt.Tx) error {
		_, err := tx.WriteTo(&buffer)
		return err
	})

	if err != nil {
		return nil, fmt.Errorf("error reading whole db: %w", err)
	}

	return buffer.Bytes(), nil
}

// ErrSnapshotUnsafe marks restore caps, pending recovery, rebuild floors or unreadable safety records that must not
// be exported to older readers. It is never a content-ID fallback error.
var ErrSnapshotUnsafe = errors.New("snapshot is unsafe to export")

// GuardedSnapshotter validates durable safety metadata and the in-memory guard in the same read transaction used
// for bytes and content ID. Durable guards are cleared before memory guards, so every race remains fail-closed.
type GuardedSnapshotter struct {
	db           *BoltDBWrapper
	memoryUnsafe func() bool
}

func NewGuardedSnapshotter(db *BoltDBWrapper, memoryUnsafe func() bool) *GuardedSnapshotter {
	return &GuardedSnapshotter{db: db, memoryUnsafe: memoryUnsafe}
}

func validateSnapshotSafetyTx(tx *bolt.Tx) error {
	for _, bucketName := range []string{splitChangesCollectionName + cursorMetadataSuffix, ruleBasedSegmentsChangesCollectionName + cursorMetadataSuffix} {
		if bucket := tx.Bucket([]byte(bucketName)); bucket != nil && bucket.Get([]byte(servedTillCapField)) != nil {
			return fmt.Errorf("%w: active restore cap", ErrSnapshotUnsafe)
		}
	}
	if bucket := tx.Bucket([]byte(segmentChangesCollectionName)); bucket != nil {
		err := bucket.ForEach(func(key, raw []byte) error {
			item, err := decodeSegmentItem(string(key), raw)
			if err != nil {
				return fmt.Errorf("%w: %v", ErrSnapshotUnsafe, err)
			}
			if item.Pending || item.hasServedTillCap() || item.hasRebuildFloor() {
				return fmt.Errorf("%w: segment %s has a recovery guard", ErrSnapshotUnsafe, key)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if bucket := tx.Bucket([]byte(segmentRecoveryCollectionName)); bucket != nil {
		err := bucket.ForEach(func(key, raw []byte) error {
			var state SegmentRecoveryState
			if err := gob.NewDecoder(bytes.NewReader(raw)).Decode(&state); err != nil {
				return fmt.Errorf("%w: unreadable recovery metadata", ErrSnapshotUnsafe)
			}
			if state.Pending || state.HasFloor {
				return fmt.Errorf("%w: segment %s has recovery history", ErrSnapshotUnsafe, key)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (g *GuardedSnapshotter) checkSafetyTx(tx *bolt.Tx) error {
	if err := validateSnapshotSafetyTx(tx); err != nil {
		return err
	}
	if g.memoryUnsafe != nil && g.memoryUnsafe() {
		return ErrSnapshotUnsafe
	}
	return nil
}

func (g *GuardedSnapshotter) GetRawSnapshot() ([]byte, error) {
	var buffer bytes.Buffer
	err := g.db.View(func(tx *bolt.Tx) error {
		if err := g.checkSafetyTx(tx); err != nil {
			return err
		}
		_, err := tx.WriteTo(&buffer)
		return err
	})
	if err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func (g *GuardedSnapshotter) GetRawSnapshotWithContentID(flagSpecVersion string, flagSets []string) ([]byte, string, error) {
	var buffer bytes.Buffer
	var contentID string
	err := g.db.View(func(tx *bolt.Tx) error {
		if err := g.checkSafetyTx(tx); err != nil {
			return err
		}
		if _, err := tx.WriteTo(&buffer); err != nil {
			return err
		}
		var err error
		contentID, err = computeContentID(tx, flagSpecVersion, flagSets)
		return err
	})
	if err != nil {
		return nil, "", err
	}
	return buffer.Bytes(), contentID, nil
}

// GetRawSnapshotWithContentID dumps all the contents of the db into a raw byte buffer and computes its
// content identifier. Both are produced from the same read transaction.
func (b *BoltDBWrapper) GetRawSnapshotWithContentID(flagSpecVersion string, flagSets []string) ([]byte, string, error) {
	var buffer bytes.Buffer
	var contentID string
	err := b.View(func(tx *bolt.Tx) error {
		if _, err := tx.WriteTo(&buffer); err != nil {
			return fmt.Errorf("error reading whole db: %w", err)
		}

		var err error
		contentID, err = computeContentID(tx, flagSpecVersion, flagSets)
		return err
	})

	if err != nil {
		return nil, "", err
	}

	return buffer.Bytes(), contentID, nil
}

// SourceCursorPresence reports whether committed flag and rule-based-segment cursor metadata exists. It distinguishes
// a valid empty source from an uninitialized empty Bolt payload without changing the snapshot format.
func SourceCursorPresence(db DBWrapper) (flags, ruleBasedSegments bool, err error) {
	err = db.View(func(tx *bolt.Tx) error {
		for _, check := range []struct {
			bucket string
			dst    *bool
		}{
			{splitChangesCollectionName + cursorMetadataSuffix, &flags},
			{ruleBasedSegmentsChangesCollectionName + cursorMetadataSuffix, &ruleBasedSegments},
		} {
			bucket := tx.Bucket([]byte(check.bucket))
			if bucket == nil {
				continue
			}
			raw := bucket.Get([]byte(changeNumberField))
			if raw == nil {
				continue
			}
			if len(raw) != 8 {
				return fmt.Errorf("invalid %s cursor metadata", check.bucket)
			}
			*check.dst = true
		}
		return nil
	})
	return flags, ruleBasedSegments, err
}

// CollectionItem is the item into a collection
type CollectionItem interface {
	SetID(id uint64)
	ID() uint64
}

// CollectionWrapper defines the set of methods that should be implemented by a collection
type CollectionWrapper interface {
	Delete(key []byte) error
	SaveAs(key []byte, item interface{}) error
	Save(item CollectionItem) (uint64, error)
	Update(item CollectionItem) error
	Fetch(id uint64) ([]byte, error)
	FetchBy(key []byte) ([]byte, error)
	FetchAll() ([][]byte, error)
	Logger() logging.LoggerInterface
}

// BoltDBCollectionWrapper wraps a boltdb collection (aka bucket)
type BoltDBCollectionWrapper struct {
	db     DBWrapper
	name   string
	logger logging.LoggerInterface
}

// Delete removess an item into collection under key parameter
func (c *BoltDBCollectionWrapper) Delete(key []byte) error {
	c.db.Lock()
	defer c.db.Unlock()

	// Insert value in DB
	return c.db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte(c.name))
		if err != nil {
			return err
		}

		err = bucket.Delete(key)
		if err != nil {
			return err
		}

		return nil
	})
}

type encodedChange struct {
	key   []byte
	value []byte
}

const (
	cursorMetadataSuffix = "_CURSOR"
	changeNumberField    = "changeNumber"
	servedTillCapField   = "servedTillCap"
)

func (c *BoltDBCollectionWrapper) saveMetadataInt64Tx(tx *bolt.Tx, field string, value int64) error {
	metadata, err := tx.CreateBucketIfNotExists([]byte(c.name + cursorMetadataSuffix))
	if err != nil {
		return err
	}
	encoded, err := binary.Append(make([]byte, 0, 8), binary.BigEndian, value)
	if err != nil {
		return err
	}
	return metadata.Put([]byte(field), encoded)
}

func (c *BoltDBCollectionWrapper) saveChangeNumberTx(tx *bolt.Tx, changeNumber int64) error {
	return c.saveMetadataInt64Tx(tx, changeNumberField, changeNumber)
}

func (c *BoltDBCollectionWrapper) saveRestoreCursorTx(tx *bolt.Tx, changeNumber int64) error {
	if err := c.saveChangeNumberTx(tx, changeNumber); err != nil {
		return err
	}
	return c.saveMetadataInt64Tx(tx, servedTillCapField, changeNumber)
}

// saveChangesBatch stores all entity records and the collection cursor in one transaction.
func (c *BoltDBCollectionWrapper) saveChangesBatch(items []encodedChange, changeNumber int64) error {
	c.db.Lock()
	defer c.db.Unlock()
	return c.db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte(c.name))
		if err != nil {
			return err
		}
		for _, item := range items {
			if err := bucket.Put(item.key, item.value); err != nil {
				return fmt.Errorf("saving %q: %w", item.key, err)
			}
		}

		return c.saveChangeNumberTx(tx, changeNumber)
	})
}

func (c *BoltDBCollectionWrapper) loadChangeNumber() (int64, bool, error) {
	return c.loadMetadataInt64(changeNumberField)
}

func (c *BoltDBCollectionWrapper) loadServedTillCap() (int64, bool, error) {
	return c.loadMetadataInt64(servedTillCapField)
}

func (c *BoltDBCollectionWrapper) loadMetadataInt64(field string) (int64, bool, error) {
	c.db.Lock()
	defer c.db.Unlock()
	var value int64
	var found bool
	err := c.db.View(func(tx *bolt.Tx) error {
		metadata := tx.Bucket([]byte(c.name + cursorMetadataSuffix))
		if metadata == nil {
			return nil
		}
		raw := metadata.Get([]byte(field))
		if raw == nil {
			return nil
		}
		if len(raw) != 8 {
			return fmt.Errorf("invalid %s length %d in %s", field, len(raw), c.name)
		}
		if _, err := binary.Decode(raw, binary.BigEndian, &value); err != nil {
			return err
		}
		found = true
		return nil
	})
	return value, found, err
}

// ValidateStoredCursors checks that a transaction's durable cursors exactly match a generation manifest.
func ValidateStoredCursors(tx *bolt.Tx, splits, ruleBased int64, segments map[string]int64) error {
	for _, expected := range []struct {
		collection string
		cursor     int64
	}{
		{collection: splitChangesCollectionName, cursor: splits},
		{collection: ruleBasedSegmentsChangesCollectionName, cursor: ruleBased},
	} {
		actual, err := effectiveCollectionCursor(tx, expected.collection)
		if err != nil {
			return err
		}
		if actual != expected.cursor {
			return fmt.Errorf("%s cursor %d does not match manifest cursor %d", expected.collection, actual, expected.cursor)
		}
	}

	storedSegments := make(map[string]int64)
	bucket := tx.Bucket([]byte(segmentChangesCollectionName))
	if bucket != nil {
		if err := bucket.ForEach(func(name, value []byte) error {
			if value == nil {
				return fmt.Errorf("nested segment bucket %q is not supported", name)
			}
			item, err := decodeSegmentItem(string(name), value)
			if err != nil {
				return err
			}
			storedSegments[string(name)] = item.effectiveCursor()
			return nil
		}); err != nil {
			return fmt.Errorf("reading segment cursors: %w", err)
		}
	}
	if len(storedSegments) != len(segments) {
		return fmt.Errorf("stored segment cursor count %d does not match manifest count %d", len(storedSegments), len(segments))
	}
	for name, expected := range segments {
		actual, ok := storedSegments[name]
		if !ok || actual != expected {
			return fmt.Errorf("segment %q cursor %d does not match manifest cursor %d", name, actual, expected)
		}
	}
	return nil
}

// EffectiveCursor is the cursor a flag or rule-based segment snapshot resumes from. A persisted restore cap means the
// stored cursor is authoritative; legacy snapshots without one advance to the newest entity. Publication, restore and
// boot all use it so they cannot disagree.
func EffectiveCursor(stored int64, hasRestoreCap bool, maxEntity int64) int64 {
	if !hasRestoreCap && maxEntity > stored {
		return maxEntity
	}
	return stored
}

func readMetadataInt64Tx(tx *bolt.Tx, collection, field string) (int64, bool, error) {
	metadata := tx.Bucket([]byte(collection + cursorMetadataSuffix))
	if metadata == nil {
		return 0, false, nil
	}
	raw := metadata.Get([]byte(field))
	if raw == nil {
		return 0, false, nil
	}
	if len(raw) != 8 {
		return 0, false, fmt.Errorf("invalid %s %s length %d", collection, field, len(raw))
	}
	var value int64
	if _, err := binary.Decode(raw, binary.BigEndian, &value); err != nil {
		return 0, false, fmt.Errorf("decoding %s %s: %w", collection, field, err)
	}
	return value, true, nil
}

// effectiveCollectionCursor applies EffectiveCursor to a flag or rule-based segment collection inside tx. Entities
// that FetchAll would skip as undecodable are skipped here too.
func effectiveCollectionCursor(tx *bolt.Tx, collection string) (int64, error) {
	stored, _, err := readMetadataInt64Tx(tx, collection, changeNumberField)
	if err != nil {
		return 0, err
	}
	_, hasCap, err := readMetadataInt64Tx(tx, collection, servedTillCapField)
	if err != nil {
		return 0, err
	}
	maxEntity := int64(0)
	if bucket := tx.Bucket([]byte(collection)); bucket != nil && !hasCap {
		if err := bucket.ForEach(func(_, value []byte) error {
			var item ChangesItem
			if gob.NewDecoder(bytes.NewReader(value)).Decode(&item) != nil {
				return nil
			}
			var parsed struct {
				ChangeNumber int64 `json:"changeNumber"`
			}
			if json.Unmarshal([]byte(item.JSON), &parsed) != nil {
				return nil
			}
			if parsed.ChangeNumber > maxEntity {
				maxEntity = parsed.ChangeNumber
			}
			return nil
		}); err != nil {
			return 0, err
		}
	}
	return EffectiveCursor(stored, hasCap, maxEntity), nil
}

// saveRestoreCursor stores the committed cursor and its restore cap together.
func (c *BoltDBCollectionWrapper) saveRestoreCursor(changeNumber int64) error {
	c.db.Lock()
	defer c.db.Unlock()
	return c.db.Update(func(tx *bolt.Tx) error {
		return c.saveRestoreCursorTx(tx, changeNumber)
	})
}

func (c *BoltDBCollectionWrapper) clearServedTillCap() error {
	c.db.Lock()
	defer c.db.Unlock()
	return c.db.Update(func(tx *bolt.Tx) error {
		metadata := tx.Bucket([]byte(c.name + cursorMetadataSuffix))
		if metadata == nil {
			return nil
		}
		return metadata.Delete([]byte(servedTillCapField))
	})
}

// encodeItem gob-encodes item. An error rolls back the enclosing transaction instead of storing an empty value.
func encodeItem(item interface{}) ([]byte, error) {
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(item); err != nil {
		return nil, fmt.Errorf("encoding item: %w", err)
	}
	return buf.Bytes(), nil
}

// SaveAs saves an item into collection under key parameter
func (c *BoltDBCollectionWrapper) SaveAs(key []byte, item interface{}) error {

	c.db.Lock()
	defer c.db.Unlock()

	// Insert value in DB
	return c.db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte(c.name))
		if err != nil {
			return err
		}

		encoded, err := encodeItem(item)
		if err != nil {
			return err
		}

		return bucket.Put(key, encoded)
	})
}

// Save an item into collection setting autoincrement ID
func (c *BoltDBCollectionWrapper) Save(item CollectionItem) (uint64, error) {
	c.db.Lock()
	defer c.db.Unlock()

	var id uint64
	// Insert value in DB
	updateError := c.db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte(c.name))
		if err != nil {
			return err
		}

		id, _ = bucket.NextSequence()
		item.SetID(id)

		encoded, err := encodeItem(item)
		if err != nil {
			return err
		}

		return bucket.Put(itob(id), encoded)
	})

	if updateError != nil {
		c.logger.Error(updateError)
		return 0, updateError
	}

	return id, nil
}

// Update an item into collection with current item ID
func (c *BoltDBCollectionWrapper) Update(item CollectionItem) error {
	if !(item.ID() > 0) {
		c.logger.Error("Trying to update an item with ID 0")
		return errors.New("Invalid ID, it must be grater than zero")
	}

	c.db.Lock()
	defer c.db.Unlock()

	// Insert value in DB
	updateError := c.db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte(c.name))
		if err != nil {
			return err
		}

		id := item.ID()

		encoded, err := encodeItem(item)
		if err != nil {
			return err
		}

		return bucket.Put(itob(id), encoded)
	})

	if updateError != nil {
		c.logger.Error(updateError)
		return updateError
	}

	return nil
}

// Fetch returns an item from collection
func (c *BoltDBCollectionWrapper) Fetch(id uint64) ([]byte, error) {

	c.db.Lock()
	defer c.db.Unlock()

	var item []byte
	err := c.db.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(c.name))
		if bucket == nil {
			return ErrorBucketNotFound
		}

		itemRef := bucket.Get(itob(id))
		if itemRef == nil {
			return ErrorKeyNotFound
		}
		item = make([]byte, len(itemRef))
		copy(item, itemRef)

		return nil
	})

	if err != nil {
		return nil, err
	}

	return item, nil
}

// FetchBy returns an item from collection given a key
func (c *BoltDBCollectionWrapper) FetchBy(key []byte) ([]byte, error) {

	c.db.Lock()
	defer c.db.Unlock()

	var item []byte
	err := c.db.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(c.name))
		if bucket == nil {
			return ErrorBucketNotFound
		}

		itemRef := bucket.Get(key)
		if itemRef == nil {
			return ErrorKeyNotFound
		}

		item = make([]byte, len(itemRef))
		copy(item, itemRef)
		return nil
	})

	if err != nil {
		return nil, err
	}

	return item, nil
}

// FetchAll fetch all saved items
func (c *BoltDBCollectionWrapper) FetchAll() ([][]byte, error) {

	c.db.Lock()
	defer c.db.Unlock()

	toReturn := make([][]byte, 0)
	err := c.db.View(func(tx *bolt.Tx) error {
		// Assume bucket exists and has keys
		bucket := tx.Bucket([]byte(c.name))
		if bucket == nil {
			return ErrorBucketNotFound
		}

		cursor := bucket.Cursor()

		for k, v := cursor.First(); k != nil; k, v = cursor.Next() {
			it := make([]byte, len(v))
			copy(it, v)
			toReturn = append(toReturn, it)
		}

		return nil
	})

	if err != nil {
		return nil, err
	}

	return toReturn, err
}

// Logger returns a reference to a logger
func (c *BoltDBCollectionWrapper) Logger() logging.LoggerInterface {
	return c.logger
}

func canonicalBoltPath(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolving absolute database path: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err == nil {
		return resolved, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("resolving database path: %w", err)
	}
	parent, parentErr := filepath.EvalSymlinks(filepath.Dir(absolute))
	if parentErr != nil {
		return "", fmt.Errorf("resolving database parent: %w", parentErr)
	}
	return filepath.Join(parent, filepath.Base(absolute)), nil
}

func boltPathAlreadyOpen(canonical string, info os.FileInfo, owner *BoltDBWrapper) error {
	if registration, ok := openBoltPaths.byPath[canonical]; ok && registration.owner != owner {
		return fmt.Errorf("%w: %s", ErrBoltPathInUse, canonical)
	}
	if info != nil {
		for _, registration := range openBoltPaths.byPath {
			if registration.owner != owner && registration.info != nil && os.SameFile(info, registration.info) {
				return fmt.Errorf("%w: %s aliases an open database", ErrBoltPathInUse, canonical)
			}
		}
	}
	return nil
}

// NewBoltWrapper creates a new instance of BoltDB wrapper.
// Write opens have a finite default timeout. NoSync is forced only for a genuinely temporary database.
func NewBoltWrapper(path string, options *bolt.Options) (*BoltDBWrapper, error) {
	dbpath := path
	temporary := path == BoltInMemoryMode
	if temporary {
		// Keep the exclusively created file: closing and unlinking it would let another process in the shared temp
		// directory claim the path before Bolt opens it. It is removed on every failure path until the wrapper owns it.
		file, err := os.CreateTemp(os.TempDir(), inMemoryDBName+"-*.db")
		if err != nil {
			return nil, fmt.Errorf("creating temporary database: %w", err)
		}
		dbpath = file.Name()
		if err := file.Close(); err != nil {
			_ = os.Remove(dbpath)
			return nil, fmt.Errorf("closing temporary database: %w", err)
		}
	}
	cleanupTemp := temporary
	defer func() {
		if cleanupTemp {
			_ = os.Remove(dbpath)
		}
	}()

	var resolvedOptions bolt.Options
	if options != nil {
		resolvedOptions = *options
	}
	if resolvedOptions.Timeout < 0 {
		return nil, fmt.Errorf("error opening db: negative open timeout %s", resolvedOptions.Timeout)
	}
	if resolvedOptions.Timeout == 0 {
		resolvedOptions.Timeout = defaultBoltOpenTimeout
	}
	resolvedOptions.NoSync = temporary

	canonical, err := canonicalBoltPath(dbpath)
	if err != nil {
		return nil, fmt.Errorf("error opening db: %w", err)
	}
	wrapper := &BoltDBWrapper{path: dbpath, canonical: canonical, temp: temporary}

	openBoltPaths.Lock()
	defer openBoltPaths.Unlock()
	info, statErr := os.Stat(dbpath)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return nil, fmt.Errorf("error stating db: %w", statErr)
	}
	if statErr == nil {
		if err := boltPathAlreadyOpen(canonical, info, wrapper); err != nil {
			return nil, err
		}
	} else if err := boltPathAlreadyOpen(canonical, nil, wrapper); err != nil {
		return nil, err
	}

	wrapper.wrapped, err = bolt.Open(dbpath, 0644, &resolvedOptions)
	if err != nil {
		return nil, fmt.Errorf("error opening db: %w", err)
	}
	info, err = os.Stat(dbpath)
	if err != nil {
		_ = wrapper.wrapped.Close()
		return nil, fmt.Errorf("error identifying db: %w", err)
	}
	if err := boltPathAlreadyOpen(canonical, info, wrapper); err != nil {
		_ = wrapper.wrapped.Close()
		return nil, err
	}
	openBoltPaths.byPath[canonical] = boltPathRegistration{owner: wrapper, info: info}
	cleanupTemp = false
	return wrapper, nil
}
