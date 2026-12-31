package persistent

import (
	"bytes"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/splitio/go-toolkit/v5/logging"

	bolt "go.etcd.io/bbolt" // new fork maintained by etcd
)

// BoltInMemoryMode used to store ramdom db into temporal folder
const BoltInMemoryMode = ":memory:"
const inMemoryDBName = "splitio_"
const persistentDBOpenTimeout = time.Second

// ErrorBucketNotFound error type for bucket not found
var ErrorBucketNotFound = errors.New("Bucket not found")

// ErrSegmentUnreadable marks a segment record that could not be decoded; the collection already logged it
var ErrSegmentUnreadable = errors.New("segment record is unreadable")

// ErrorKeyNotFound error type for key not found within a bucket
var ErrorKeyNotFound = errors.New("key not found")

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
	wrapped *bolt.DB
	path    string
	temp    bool // true only for the throwaway file created by BoltInMemoryMode
	options *bolt.Options
	logger  logging.LoggerInterface
	mutex   sync.Mutex
}

// Discard closes the db and, when it is a BoltInMemoryMode throwaway, removes its file.
// A db opened on a real path is only closed, so a snapshot or user file is never deleted.
func (b *BoltDBWrapper) Discard() error {
	closeErr := b.wrapped.Close()
	if !b.temp {
		return closeErr
	}
	if err := os.Remove(b.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.Join(closeErr, fmt.Errorf("error removing db file: %w", err))
	}
	return closeErr
}

type moveToError struct {
	err error
}

func (e *moveToError) Error() string {
	text := e.err.Error()
	var escaped strings.Builder
	escaped.Grow(len(text))
	for _, r := range text {
		if !unicode.IsControl(r) {
			escaped.WriteRune(r)
			continue
		}
		quoted := strconv.QuoteRune(r)
		escaped.WriteString(quoted[1 : len(quoted)-1])
	}
	return escaped.String()
}

func (e *moveToError) Unwrap() error {
	return e.err
}

func proxyOwnershipEvidence(db *bolt.DB) (bool, error) {
	owned := false
	err := db.View(func(tx *bolt.Tx) error {
		for _, name := range []string{splitChangesCollectionName, ruleBasedSegmentsChangesCollectionName, segmentChangesCollectionName} {
			if tx.Bucket([]byte(name)) != nil {
				owned = true
				break
			}
		}
		return nil
	})
	return owned, err
}

// SetLogger routes the wrapper's warnings to logger, ignoring nil. It must be called before concurrent use.
func (b *BoltDBWrapper) SetLogger(logger logging.LoggerInterface) {
	if logger == nil {
		return
	}
	b.logger = logger
}

// MoveTo atomically replaces path with the current database and reopens it there.
// It must be called before concurrent use. A zero-length existing file is an empty placeholder, so it is replaced
// without Bolt validation. A non-empty Bolt destination must contain a proxy-owned collection bucket.
// Errors before destination reopen restore a usable source. After reopen, old-source removal failure is nonfatal.
func (b *BoltDBWrapper) MoveTo(path string) (err error) {
	defer func() {
		if err != nil {
			err = &moveToError{err: err}
		}
	}()

	info, err := os.Stat(path)
	switch {
	case err == nil:
		if info.IsDir() {
			return fmt.Errorf("persistent database destination %q is a directory", path)
		}
		if info.Size() > 0 {
			existing, openErr := bolt.Open(path, 0o600, &bolt.Options{ReadOnly: true, Timeout: persistentDBOpenTimeout})
			if errors.Is(openErr, bolt.ErrTimeout) {
				return fmt.Errorf("persistent database destination %q is in use by another process: %w", path, openErr)
			}
			if openErr != nil {
				return fmt.Errorf("validating persistent database destination %q: %w; if this file is the proxy's own persistent file, delete it, the contents are rebuilt at start", path, openErr)
			}
			owned, ownershipErr := proxyOwnershipEvidence(existing)
			closeErr := existing.Close()
			if ownershipErr != nil {
				if closeErr != nil {
					ownershipErr = errors.Join(ownershipErr, fmt.Errorf("closing persistent database destination %q after validation: %w", path, closeErr))
				}
				return fmt.Errorf("validating persistent database destination %q: %w", path, ownershipErr)
			}
			if closeErr != nil {
				return fmt.Errorf("closing persistent database destination %q after validation: %w", path, closeErr)
			}
			if !owned {
				return fmt.Errorf("persistent database destination %q has no proxy ownership evidence; refusing replacement", path)
			}
		}
	case !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("checking persistent database destination %q: %w", path, err)
	}

	sourcePath := b.path
	sourceTemp := b.temp
	sourceOptions := b.options
	destinationPublished := false
	defer func() {
		if err == nil || destinationPublished {
			return
		}
		options := bolt.Options{Timeout: persistentDBOpenTimeout}
		if sourceOptions != nil {
			options = *sourceOptions
			options.Timeout = persistentDBOpenTimeout
		}
		source, reopenErr := bolt.Open(sourcePath, 0o600, &options)
		if reopenErr != nil {
			err = errors.Join(err, fmt.Errorf("reopening boot source database %q after failed move: %w", sourcePath, reopenErr))
			return
		}
		b.wrapped = source
		b.path = sourcePath
		b.temp = sourceTemp
		b.options = &options
	}()

	if err := b.wrapped.Close(); err != nil {
		return fmt.Errorf("closing temporary boot database: %w", err)
	}
	tmpPath, err := copyBoltFile(sourcePath, path)
	if err != nil {
		return err
	}
	if err := renameBoltFile(tmpPath, path); err != nil {
		removeErr := os.Remove(tmpPath)
		if removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
		return fmt.Errorf("replacing persistent database destination %q: %w", path, err)
	}

	destinationOptions := &bolt.Options{Timeout: persistentDBOpenTimeout}
	reopened, err := bolt.Open(path, 0o600, destinationOptions)
	if err != nil {
		return fmt.Errorf("reopening persistent database %q: %w", path, err)
	}
	b.wrapped = reopened
	b.path = path
	b.temp = false
	b.options = destinationOptions
	destinationPublished = true
	if err := os.Remove(sourcePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		b.logger.Warning(fmt.Sprintf("error removing temporary boot database %q after publishing %q: %v", sourcePath, path, err))
	}
	return nil
}

var openBoltSource = func(sourcePath string) (io.ReadCloser, error) {
	// #nosec G304 -- sourcePath is the wrapper-owned Bolt path, not an unrelated user-supplied read target.
	return os.Open(sourcePath)
}

var renameBoltFile = os.Rename
var syncBoltFile = (*os.File).Sync

func copyBoltFile(sourcePath, destinationPath string) (tmpPath string, err error) {
	source, err := openBoltSource(sourcePath)
	if err != nil {
		return "", fmt.Errorf("opening temporary boot database %q: %w", sourcePath, err)
	}

	tmp, err := os.CreateTemp(filepath.Dir(destinationPath), "."+filepath.Base(destinationPath)+".tmp-*")
	if err != nil {
		if closeErr := source.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		return "", fmt.Errorf("creating persistent database temporary file beside %q: %w", destinationPath, err)
	}
	tmpPath = tmp.Name()
	defer func() {
		if tmp != nil {
			err = errors.Join(err, tmp.Close())
		}
		if err != nil {
			if removeErr := os.Remove(tmpPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				err = errors.Join(err, removeErr)
			}
		}
	}()
	// Close the source before the cleanup defer decides whether the temporary file must be removed.
	defer func() { err = errors.Join(err, source.Close()) }()
	if _, err = io.Copy(tmp, source); err != nil {
		return tmpPath, fmt.Errorf("copying temporary boot database beside %q: %w", destinationPath, err)
	}
	if err = syncBoltFile(tmp); err != nil {
		return tmpPath, fmt.Errorf("syncing persistent database temporary file beside %q: %w", destinationPath, err)
	}
	if err = tmp.Close(); err != nil {
		return tmpPath, fmt.Errorf("closing persistent database temporary file beside %q: %w", destinationPath, err)
	}
	tmp = nil
	return tmpPath, nil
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

// CollectionItem is the item into a collection
type CollectionItem interface {
	SetID(id uint64)
	ID() uint64
}

// CollectionWrapper defines the set of methods that should be implemented by a collection
type CollectionWrapper interface {
	Delete(key []byte) error
	SaveAs(key []byte, item interface{}) error
	SaveAllAs(items []KeyedItem) error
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

// KeyedItem is an item to store under Key
type KeyedItem struct {
	Key  []byte
	Item interface{}
}

// SaveAllAs saves every item under its key in one transaction. Either all items are stored or none is.
func (c *BoltDBCollectionWrapper) SaveAllAs(items []KeyedItem) error {
	c.db.Lock()
	defer c.db.Unlock()

	return c.db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte(c.name))
		if err != nil {
			return err
		}

		for _, it := range items {
			encoded, err := encodeItem(it.Item)
			if err != nil {
				return fmt.Errorf("item %q: %w", it.Key, err)
			}
			if err := bucket.Put(it.Key, encoded); err != nil {
				return fmt.Errorf("item %q: %w", it.Key, err)
			}
		}
		return nil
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

// NewGeneratedBoltWrapper opens a database file the caller generated for this run. Discard removes it until MoveTo
// publishes it elsewhere.
func NewGeneratedBoltWrapper(path string) (*BoltDBWrapper, error) {
	wrapper, err := NewBoltWrapper(path, nil)
	if err != nil {
		if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			err = fmt.Errorf("%w (also failed to remove %s: %v)", err, path, rmErr)
		}
		return nil, err
	}
	wrapper.temp = true
	return wrapper, nil
}

// NewBoltWrapper creates a new instance of BoltDB wrapper
func NewBoltWrapper(path string, options *bolt.Options) (*BoltDBWrapper, error) {
	dbpath := path
	if path == BoltInMemoryMode {
		dbpath = filepath.Join(os.TempDir(), fmt.Sprintf("%s_%d.db", inMemoryDBName, time.Now().UnixNano()))
		if options == nil {
			// The temp file is a throwaway, never reused after a restart, so fsync is skipped.
			options = &bolt.Options{NoSync: true}
		}
	}

	var err error
	wrapper := &BoltDBWrapper{path: dbpath, temp: path == BoltInMemoryMode, options: options, logger: logging.NewLogger(nil)}
	wrapper.wrapped, err = bolt.Open(dbpath, 0644, options)
	if err != nil {
		if wrapper.temp {
			// bolt may have created the throwaway file before failing; a missing file is fine
			if rmErr := os.Remove(dbpath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				err = fmt.Errorf("%w (also failed to remove %s: %v)", err, dbpath, rmErr)
			}
		}
		return nil, fmt.Errorf("error opening db: %w", err)
	}
	return wrapper, nil
}
