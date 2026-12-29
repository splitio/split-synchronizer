package persistent

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/splitio/go-split-commons/v10/dtos"
	bolt "go.etcd.io/bbolt"
)

const (
	largeSegmentsCollectionName = "LARGE_SEGMENTS_COLLECTION"
	// LargeSegmentSpecV10 is the restore and download specification supported by this store.
	LargeSegmentSpecV10 = "1.0"
	// LargeSegmentFormatCSV is the supported downloaded membership format.
	LargeSegmentFormatCSV = 1
	// LargeSegmentEmpty identifies an offline empty definition with no RFD.
	LargeSegmentEmpty = "LS_EMPTY"
	// LargeSegmentNewDefinition identifies an online definition with a CSV RFD.
	LargeSegmentNewDefinition = "LS_NEW_DEFINITION"
)

var (
	largeSegmentsBucket      = []byte(largeSegmentsCollectionName)
	largeSegmentEntityPrefix = []byte("entity:")
	largeSegmentCursorPrefix = []byte("cursor:")
	// ErrLargeSegmentStaleCursor reports an update older than the durable cursor.
	ErrLargeSegmentStaleCursor = errors.New("large segment update is older than the durable cursor")
	// ErrLargeSegmentCommitCommitted reports that Update returned an error but read-back proved the desired state committed.
	ErrLargeSegmentCommitCommitted = errors.New("large segment durable state committed despite the returned error")
	// ErrLargeSegmentCommitUnknown reports that read-back matched neither the previous nor desired state.
	ErrLargeSegmentCommitUnknown = errors.New("large segment durable outcome is unknown")
)

type largeSegmentWriteStep string

const (
	largeSegmentEntityWrite largeSegmentWriteStep = "entity"
	largeSegmentCursorWrite largeSegmentWriteStep = "cursor"
	largeSegmentCommit      largeSegmentWriteStep = "commit"
)

// LargeSegmentEntity is one complete large-segment definition and membership snapshot.
// RFDResponse and Membership are serialized for compatible export and restore. Constructors and stores detach them
// from caller-owned slices, maps and pointers.
type LargeSegmentEntity struct {
	// RFDResponse is the complete persisted large-segment definition.
	RFDResponse dtos.LargeSegmentRFDResponseDTO `json:"definition"`
	// Membership is the complete persisted membership snapshot.
	Membership []string `json:"keys"`
}

// ValidateLargeSegmentDefinition checks the specification and offline/online RFD invariants shared by restore and download.
func ValidateLargeSegmentDefinition(definition dtos.LargeSegmentRFDResponseDTO) error {
	if definition.Name == "" {
		return errors.New("large segment name is required")
	}
	if definition.ChangeNumber < -1 {
		return errors.New("large segment cursor must be at least -1")
	}
	if definition.SpecVersion != LargeSegmentSpecV10 {
		return fmt.Errorf("unsupported large segment spec %q", definition.SpecVersion)
	}
	switch definition.NotificationType {
	case LargeSegmentEmpty:
		if definition.RFD != nil {
			return errors.New("empty large segment definition must not carry an RFD")
		}
	case LargeSegmentNewDefinition:
		if definition.RFD == nil {
			return errors.New("large segment definition is missing its RFD")
		}
		if definition.RFD.Data.Format != LargeSegmentFormatCSV {
			return fmt.Errorf("unsupported large segment RFD format %d", definition.RFD.Data.Format)
		}
		if definition.RFD.Data.FileSize < 0 || definition.RFD.Data.TotalKeys < 0 {
			return errors.New("large segment RFD sizes must not be negative")
		}
		if definition.RFD.Params.URL == "" {
			return errors.New("large segment RFD URL is required")
		}
	default:
		return fmt.Errorf("unsupported large segment notification type %q", definition.NotificationType)
	}
	return nil
}

// NewLargeSegmentEntity validates and detaches a real RFD definition and its downloaded membership.
func NewLargeSegmentEntity(definition dtos.LargeSegmentRFDResponseDTO, membership dtos.LargeSegment) (LargeSegmentEntity, error) {
	if err := ValidateLargeSegmentDefinition(definition); err != nil {
		return LargeSegmentEntity{}, err
	}
	entity := LargeSegmentEntity{RFDResponse: cloneLargeSegmentDefinition(definition), Membership: slices.Clone(membership.Keys)}
	normalizeLargeSegmentMembership(&entity.Membership)
	if entity.RFDResponse.RFD != nil {
		entity.RFDResponse.RFD.Data.TotalKeys = int64(len(entity.Membership))
	}
	if err := entity.validateNamesAndCursor(membership.Name, membership.ChangeNumber); err != nil {
		return LargeSegmentEntity{}, err
	}
	return entity, nil
}

func (e LargeSegmentEntity) validateNamesAndCursor(membershipName string, membershipCN int64) error {
	if err := ValidateLargeSegmentDefinition(e.RFDResponse); err != nil {
		return err
	}
	if e.RFDResponse.Name != membershipName {
		return errors.New("large segment definition and membership names differ")
	}
	if membershipCN < -1 {
		return errors.New("large segment cursor must be at least -1")
	}
	if e.RFDResponse.ChangeNumber != membershipCN {
		return errors.New("large segment definition and membership cursors differ")
	}
	if e.RFDResponse.RFD != nil && e.RFDResponse.RFD.Data.TotalKeys != int64(len(e.Membership)) {
		return errors.New("large segment RFD and membership key counts differ")
	}
	if e.RFDResponse.NotificationType == LargeSegmentEmpty && len(e.Membership) != 0 {
		return errors.New("empty large segment must not carry members")
	}
	return nil
}

func (e LargeSegmentEntity) validate() error {
	return e.validateNamesAndCursor(e.RFDResponse.Name, e.RFDResponse.ChangeNumber)
}

// Name returns the large-segment name shared by the definition and membership.
func (e LargeSegmentEntity) Name() string { return e.RFDResponse.Name }

// ChangeNumber returns the membership change number. An empty-page cursor can be newer and is read from the store.
func (e LargeSegmentEntity) ChangeNumber() int64 { return e.RFDResponse.ChangeNumber }

// Keys returns a detached, deterministically ordered membership slice.
func (e LargeSegmentEntity) Keys() []string { return slices.Clone(e.Membership) }

// Definition returns a deep copy of the RFD response.
func (e LargeSegmentEntity) Definition() dtos.LargeSegmentRFDResponseDTO {
	return cloneLargeSegmentDefinition(e.RFDResponse)
}

// Clone returns an independent entity.
func (e LargeSegmentEntity) Clone() LargeSegmentEntity {
	return LargeSegmentEntity{RFDResponse: e.Definition(), Membership: e.Keys()}
}

// EstimateBytes returns a conservative retained ownership estimate, including membership and RFD-owned data.
func (e LargeSegmentEntity) EstimateBytes() int64 {
	size := int64(256 + len(e.RFDResponse.Name) + len(e.RFDResponse.NotificationType) + len(e.RFDResponse.SpecVersion))
	for _, key := range e.Membership {
		size += int64(24 + len(key))
	}
	if rfd := e.RFDResponse.RFD; rfd != nil {
		size += int64(128 + len(rfd.Params.Method) + len(rfd.Params.URL) + len(rfd.Params.Body))
		for name, values := range rfd.Params.Headers {
			size += int64(32 + len(name))
			for _, value := range values {
				size += int64(16 + len(value))
			}
		}
	}
	return size
}

func cloneLargeSegmentDefinition(definition dtos.LargeSegmentRFDResponseDTO) dtos.LargeSegmentRFDResponseDTO {
	cloned := definition
	if definition.RFD != nil {
		rfd := *definition.RFD
		rfd.Params.Body = slices.Clone(definition.RFD.Params.Body)
		rfd.Params.Headers = definition.RFD.Params.Headers.Clone()
		cloned.RFD = &rfd
	}
	return cloned
}

func normalizeLargeSegmentMembership(keys *[]string) {
	slices.Sort(*keys)
	*keys = slices.Compact(*keys)
}

// LargeSegmentsStorage persists each large-segment entity and its cursor in one Bolt transaction.
// A write mutex serializes writers. Cursor reads use a separate mutex and never perform Bolt I/O while holding it.
type LargeSegmentsStorage struct {
	db          DBWrapper
	writeMutex  sync.Mutex
	mutex       sync.RWMutex
	cursors     map[string]int64
	uncertain   bool                              // writeMutex: an unmatched outcome blocks later writers until ReconcileDurableState
	beforeWrite func(largeSegmentWriteStep) error // immutable test seam; nil in production wiring
	beforeRead  func(string)                      // immutable test seam; nil in production wiring
}

// NewLargeSegmentsStorage opens the dedicated large-segment bucket and reconstructs durable cursors.
func NewLargeSegmentsStorage(db DBWrapper) (*LargeSegmentsStorage, error) {
	if db == nil {
		return nil, errors.New("large segment storage requires a Bolt database")
	}
	cursors, err := readLargeSegmentDurableCursors(db)
	if err != nil {
		return nil, fmt.Errorf("loading large segment cursors: %w", err)
	}
	return &LargeSegmentsStorage{db: db, cursors: cloneLargeSegmentCursors(cursors)}, nil
}

// Commit durably writes the entity and cursor together. Any Update error is classified by durable read-back.
func (s *LargeSegmentsStorage) Commit(entity LargeSegmentEntity) error {
	prepared, encoded, err := prepareLargeSegmentEntity(entity)
	if err != nil {
		return err
	}
	s.writeMutex.Lock()
	defer s.writeMutex.Unlock()
	if s.uncertain {
		return ErrLargeSegmentCommitUnknown
	}
	if current := s.ChangeNumber(prepared.Name()); prepared.ChangeNumber() < current {
		return fmt.Errorf("%w: current %d, candidate %d", ErrLargeSegmentStaleCursor, current, prepared.ChangeNumber())
	}
	before, err := readLargeSegmentPairState(s.db, s.beforeRead, prepared.Name())
	if err != nil {
		return fmt.Errorf("reading large segment pair before commit: %w", err)
	}
	desired := before.clone()
	desired.entities[prepared.Name()] = largeSegmentEntityDigest(sha256.Sum256(encoded))
	desired.cursors[prepared.Name()] = prepared.ChangeNumber()
	writeErr := s.db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists(largeSegmentsBucket)
		if err != nil {
			return err
		}
		if err := writeLargeSegmentPairTx(bucket, prepared, encoded, prepared.ChangeNumber(), s.beforeWrite); err != nil {
			return err
		}
		return observeLargeSegmentWrite(s.beforeWrite, largeSegmentCommit)
	})
	if err := s.finishLargeSegmentWrite(before, desired, writeErr, prepared.Name()); err != nil {
		return fmt.Errorf("committing large segment %q entity and cursor: %w", prepared.Name(), err)
	}
	return nil
}

// WriteLargeSegmentEntityAndCursorTx writes the pair into a caller-owned candidate transaction, allowing M3 to include
// other stores and metadata in the same atomic commit. The caller retains base/monotonicity and publication ordering.
func WriteLargeSegmentEntityAndCursorTx(tx *bolt.Tx, entity LargeSegmentEntity) error {
	prepared, encoded, err := prepareLargeSegmentEntity(entity)
	if err != nil {
		return err
	}
	bucket, err := tx.CreateBucketIfNotExists(largeSegmentsBucket)
	if err != nil {
		return err
	}
	return writeLargeSegmentPairTx(bucket, prepared, encoded, prepared.ChangeNumber(), nil)
}

// WriteLargeSegmentGenerationTx replaces the complete large-segment generation inside a caller-owned M3 transaction.
func WriteLargeSegmentGenerationTx(tx *bolt.Tx, entities []LargeSegmentEntity) error {
	prepared, encoded, err := prepareLargeSegmentEntities(entities)
	if err != nil {
		return err
	}
	cursors := make(map[string]int64, len(prepared))
	for _, entity := range prepared {
		cursors[entity.Name()] = entity.ChangeNumber()
	}
	return writeLargeSegmentGenerationTx(tx, prepared, encoded, cursors, nil)
}

func prepareLargeSegmentEntity(entity LargeSegmentEntity) (LargeSegmentEntity, []byte, error) {
	prepared := entity.Clone()
	normalizeLargeSegmentMembership(&prepared.Membership)
	if err := prepared.validate(); err != nil {
		return LargeSegmentEntity{}, nil, err
	}
	encoded, err := json.Marshal(prepared)
	if err != nil {
		return LargeSegmentEntity{}, nil, fmt.Errorf("encoding large segment %q: %w", prepared.Name(), err)
	}
	return prepared, encoded, nil
}

type preparedLargeSegment struct {
	entity  LargeSegmentEntity
	encoded []byte
}

func prepareLargeSegmentEntities(entities []LargeSegmentEntity) ([]LargeSegmentEntity, [][]byte, error) {
	pairs := make([]preparedLargeSegment, len(entities))
	names := make(map[string]struct{}, len(entities))
	for idx := range entities {
		var err error
		pairs[idx].entity, pairs[idx].encoded, err = prepareLargeSegmentEntity(entities[idx])
		if err != nil {
			return nil, nil, err
		}
		if _, exists := names[pairs[idx].entity.Name()]; exists {
			return nil, nil, fmt.Errorf("duplicate large segment %q", pairs[idx].entity.Name())
		}
		names[pairs[idx].entity.Name()] = struct{}{}
	}
	slices.SortFunc(pairs, func(a, b preparedLargeSegment) int {
		return strings.Compare(a.entity.Name(), b.entity.Name())
	})
	prepared := make([]LargeSegmentEntity, len(pairs))
	encoded := make([][]byte, len(pairs))
	for idx := range pairs {
		prepared[idx] = pairs[idx].entity
		encoded[idx] = pairs[idx].encoded
	}
	return prepared, encoded, nil
}

func writeLargeSegmentPairTx(bucket *bolt.Bucket, entity LargeSegmentEntity, encoded []byte, cursor int64, observe func(largeSegmentWriteStep) error) error {
	if err := observeLargeSegmentWrite(observe, largeSegmentEntityWrite); err != nil {
		return err
	}
	if err := bucket.Put(largeSegmentEntityKey(entity.Name()), encoded); err != nil {
		return err
	}
	if err := observeLargeSegmentWrite(observe, largeSegmentCursorWrite); err != nil {
		return err
	}
	encodedCursor, err := encodeLargeSegmentCursor(cursor)
	if err != nil {
		return err
	}
	return bucket.Put(largeSegmentCursorKey(entity.Name()), encodedCursor)
}

func writeLargeSegmentGenerationTx(tx *bolt.Tx, prepared []LargeSegmentEntity, encoded [][]byte, cursors map[string]int64, observe func(largeSegmentWriteStep) error) error {
	if err := tx.DeleteBucket(largeSegmentsBucket); err != nil && !errors.Is(err, bolt.ErrBucketNotFound) {
		return err
	}
	bucket, err := tx.CreateBucketIfNotExists(largeSegmentsBucket)
	if err != nil {
		return err
	}
	for idx := range prepared {
		cursor, ok := cursors[prepared[idx].Name()]
		if !ok {
			return fmt.Errorf("large segment %q effective cursor is required", prepared[idx].Name())
		}
		if err := writeLargeSegmentPairTx(bucket, prepared[idx], encoded[idx], cursor, observe); err != nil {
			return err
		}
	}
	return observeLargeSegmentWrite(observe, largeSegmentCommit)
}

func observeLargeSegmentWrite(observe func(largeSegmentWriteStep) error, step largeSegmentWriteStep) error {
	if observe != nil {
		return observe(step)
	}
	return nil
}

func largeSegmentEntityKey(name string) []byte { return []byte("entity:" + name) }
func largeSegmentCursorKey(name string) []byte { return []byte("cursor:" + name) }

func encodeLargeSegmentCursor(cursor int64) ([]byte, error) {
	encoded := bytes.NewBuffer(make([]byte, 0, 8))
	if err := binary.Write(encoded, binary.BigEndian, cursor); err != nil {
		return nil, fmt.Errorf("encoding large segment cursor: %w", err)
	}
	return encoded.Bytes(), nil
}

func decodeLargeSegmentCursor(cursor []byte) (int64, error) {
	var decoded int64
	if err := binary.Read(bytes.NewReader(cursor), binary.BigEndian, &decoded); err != nil {
		return 0, fmt.Errorf("decoding large segment cursor: %w", err)
	}
	return decoded, nil
}

// AdvanceCursor persists an empty-page cursor without changing any membership or another segment's cursor.
func (s *LargeSegmentsStorage) AdvanceCursor(name string, cursor int64) error {
	if name == "" {
		return errors.New("large segment name is required")
	}
	if cursor < -1 {
		return errors.New("large segment cursor must be at least -1")
	}
	s.writeMutex.Lock()
	defer s.writeMutex.Unlock()
	if s.uncertain {
		return ErrLargeSegmentCommitUnknown
	}
	if current := s.ChangeNumber(name); cursor < current {
		return fmt.Errorf("%w: current %d, candidate %d", ErrLargeSegmentStaleCursor, current, cursor)
	}
	before, err := readLargeSegmentPairState(s.db, s.beforeRead, name)
	if err != nil {
		return fmt.Errorf("reading large segment pair before cursor commit: %w", err)
	}
	if _, ok := before.entities[name]; !ok {
		return fmt.Errorf("advancing large segment %q cursor without its durable entity: %w", name, ErrorKeyNotFound)
	}
	if _, ok := before.cursors[name]; !ok {
		return fmt.Errorf("advancing large segment %q cursor without a complete durable pair: %w", name, ErrorKeyNotFound)
	}
	desired := before.clone()
	desired.cursors[name] = cursor
	writeErr := s.db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists(largeSegmentsBucket)
		if err != nil {
			return err
		}
		if err := observeLargeSegmentWrite(s.beforeWrite, largeSegmentCursorWrite); err != nil {
			return err
		}
		encodedCursor, err := encodeLargeSegmentCursor(cursor)
		if err != nil {
			return err
		}
		if err := bucket.Put(largeSegmentCursorKey(name), encodedCursor); err != nil {
			return err
		}
		return observeLargeSegmentWrite(s.beforeWrite, largeSegmentCommit)
	})
	if err := s.finishLargeSegmentWrite(before, desired, writeErr, name); err != nil {
		return fmt.Errorf("committing large segment %q empty-page cursor: %w", name, err)
	}
	return nil
}

// ReplaceAll atomically replaces the complete durable large-segment generation before any publication.
func (s *LargeSegmentsStorage) ReplaceAll(entities []LargeSegmentEntity) error {
	cursors := make(map[string]int64, len(entities))
	for _, entity := range entities {
		cursors[entity.Name()] = entity.ChangeNumber()
	}
	return s.replaceAll(entities, cursors)
}

// ReplaceAllWithCursors atomically replaces the generation using a complete effective cursor map.
func (s *LargeSegmentsStorage) ReplaceAllWithCursors(entities []LargeSegmentEntity, cursors map[string]int64) error {
	return s.replaceAll(entities, cursors)
}

func (s *LargeSegmentsStorage) replaceAll(entities []LargeSegmentEntity, cursors map[string]int64) error {
	prepared, encoded, err := prepareLargeSegmentEntities(entities)
	if err != nil {
		return err
	}
	desiredCursors := make(map[string]int64, len(prepared))
	for _, entity := range prepared {
		name := entity.Name()
		cursor, ok := cursors[name]
		if !ok {
			return fmt.Errorf("large segment %q effective cursor is required", name)
		}
		if cursor < -1 {
			return fmt.Errorf("large segment %q effective cursor must be at least -1", name)
		}
		if cursor < entity.ChangeNumber() {
			return fmt.Errorf("large segment %q effective cursor %d is behind definition cursor %d", name, cursor, entity.ChangeNumber())
		}
		desiredCursors[name] = cursor
	}
	for name := range cursors {
		if _, ok := desiredCursors[name]; !ok {
			return fmt.Errorf("unknown large segment %q effective cursor", name)
		}
	}
	s.writeMutex.Lock()
	defer s.writeMutex.Unlock()
	if s.uncertain {
		return ErrLargeSegmentCommitUnknown
	}
	before, err := readLargeSegmentDurableState(s.db, s.beforeRead)
	if err != nil {
		return fmt.Errorf("reading large segment state before replacement: %w", err)
	}
	desired := newLargeSegmentDurableState()
	for idx := range prepared {
		desired.entities[prepared[idx].Name()] = largeSegmentEntityDigest(sha256.Sum256(encoded[idx]))
		desired.cursors[prepared[idx].Name()] = desiredCursors[prepared[idx].Name()]
	}
	writeErr := s.db.Update(func(tx *bolt.Tx) error {
		return writeLargeSegmentGenerationTx(tx, prepared, encoded, desiredCursors, s.beforeWrite)
	})
	if err := s.finishLargeSegmentWrite(before, desired, writeErr); err != nil {
		return fmt.Errorf("replacing durable large segment generation: %w", err)
	}
	return nil
}

// ReconcileDurableState reads and validates the complete store after an unknown outcome and permits later writers.
func (s *LargeSegmentsStorage) ReconcileDurableState() error {
	s.writeMutex.Lock()
	defer s.writeMutex.Unlock()
	entityCursors := make(map[string]int64)
	state, err := readLargeSegmentDurableStateWithEntityVisitor(s.db, func(name string, encoded []byte) error {
		entity, err := decodeLargeSegmentEntity(name, encoded)
		if err != nil {
			return err
		}
		entityCursors[name] = entity.ChangeNumber()
		return nil
	}, s.beforeRead)
	if err != nil {
		return err
	}
	for name, definitionCursor := range entityCursors {
		cursor, ok := state.cursors[name]
		if !ok {
			return fmt.Errorf("reconciling large segment %q: durable cursor is missing", name)
		}
		if cursor < -1 {
			return fmt.Errorf("reconciling large segment %q: durable cursor %d is below -1", name, cursor)
		}
		if cursor < definitionCursor {
			return fmt.Errorf("reconciling large segment %q: effective cursor %d is behind definition cursor %d", name, cursor, definitionCursor)
		}
	}
	for name := range state.cursors {
		if _, ok := entityCursors[name]; !ok {
			return fmt.Errorf("reconciling large segment %q: durable entity is missing", name)
		}
	}
	s.replaceCursors(state.cursors)
	s.uncertain = false
	return nil
}

func (s *LargeSegmentsStorage) finishLargeSegmentWrite(before, desired largeSegmentDurableState, writeErr error, pair ...string) error {
	if writeErr == nil {
		s.applyReconciledCursors(desired.cursors, pair...)
		s.uncertain = false
		return nil
	}
	var after largeSegmentDurableState
	var readErr error
	if len(pair) > 0 {
		after, readErr = readLargeSegmentPairState(s.db, s.beforeRead, pair[0])
	} else {
		after, readErr = readLargeSegmentDurableState(s.db, s.beforeRead)
	}
	if readErr != nil {
		s.uncertain = true
		return errors.Join(ErrLargeSegmentCommitUnknown, writeErr, fmt.Errorf("reading back large segment outcome: %w", readErr))
	}
	switch {
	case after.equal(before):
		s.uncertain = false
		return writeErr
	case after.equal(desired):
		s.applyReconciledCursors(desired.cursors, pair...)
		s.uncertain = false
		return errors.Join(ErrLargeSegmentCommitCommitted, writeErr)
	default:
		s.uncertain = true
		return errors.Join(ErrLargeSegmentCommitUnknown, writeErr)
	}
}

type largeSegmentEntityDigest [sha256.Size]byte

type largeSegmentDurableState struct {
	entities map[string]largeSegmentEntityDigest
	cursors  map[string]int64
}

func newLargeSegmentDurableState() largeSegmentDurableState {
	return largeSegmentDurableState{entities: make(map[string]largeSegmentEntityDigest), cursors: make(map[string]int64)}
}

func (s largeSegmentDurableState) clone() largeSegmentDurableState {
	cloned := newLargeSegmentDurableState()
	for name, digest := range s.entities {
		cloned.entities[name] = digest
	}
	for name, cursor := range s.cursors {
		cloned.cursors[name] = cursor
	}
	return cloned
}

func (s largeSegmentDurableState) equal(other largeSegmentDurableState) bool {
	if len(s.entities) != len(other.entities) || len(s.cursors) != len(other.cursors) {
		return false
	}
	for name, digest := range s.entities {
		otherDigest, ok := other.entities[name]
		if !ok || digest != otherDigest {
			return false
		}
	}
	for name, cursor := range s.cursors {
		if otherCursor, ok := other.cursors[name]; !ok || cursor != otherCursor {
			return false
		}
	}
	return true
}

func readLargeSegmentPairState(db DBWrapper, observe func(string), name string) (largeSegmentDurableState, error) {
	state := newLargeSegmentDurableState()
	if err := db.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(largeSegmentsBucket)
		if bucket == nil {
			return nil
		}
		if encoded := bucket.Get(largeSegmentEntityKey(name)); encoded != nil {
			if observe != nil {
				observe(name)
			}
			state.entities[name] = largeSegmentEntityDigest(sha256.Sum256(encoded))
		}
		cursor := bucket.Get(largeSegmentCursorKey(name))
		if cursor == nil {
			return nil
		}
		if len(cursor) != 8 {
			return errors.New("large segment cursor record is corrupt")
		}
		decoded, err := decodeLargeSegmentCursor(cursor)
		if err != nil {
			return err
		}
		state.cursors[name] = decoded
		return nil
	}); err != nil {
		return largeSegmentDurableState{}, err
	}
	return state, nil
}

func readLargeSegmentDurableCursors(db DBWrapper) (map[string]int64, error) {
	cursors := make(map[string]int64)
	if err := db.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(largeSegmentsBucket)
		if bucket == nil {
			return nil
		}
		return bucket.ForEach(func(key, value []byte) error {
			switch {
			case bytes.HasPrefix(key, largeSegmentEntityPrefix):
				return nil
			case bytes.HasPrefix(key, largeSegmentCursorPrefix):
				if len(value) != 8 {
					return errors.New("large segment cursor record is corrupt")
				}
				decoded, err := decodeLargeSegmentCursor(value)
				if err != nil {
					return err
				}
				cursors[string(bytes.TrimPrefix(key, largeSegmentCursorPrefix))] = decoded
			default:
				return errors.New("large segment bucket contains an unknown record")
			}
			return nil
		})
	}); err != nil {
		return nil, err
	}
	return cursors, nil
}

func readLargeSegmentDurableState(db DBWrapper, observers ...func(string)) (largeSegmentDurableState, error) {
	return readLargeSegmentDurableStateWithEntityVisitor(db, nil, observers...)
}

func readLargeSegmentDurableStateWithEntityVisitor(db DBWrapper, visitEntity func(string, []byte) error, observers ...func(string)) (largeSegmentDurableState, error) {
	state := newLargeSegmentDurableState()
	if err := db.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(largeSegmentsBucket)
		if bucket == nil {
			return nil
		}
		return bucket.ForEach(func(key, value []byte) error {
			switch {
			case bytes.HasPrefix(key, largeSegmentEntityPrefix):
				name := string(bytes.TrimPrefix(key, largeSegmentEntityPrefix))
				if len(observers) > 0 && observers[0] != nil {
					observers[0](name)
				}
				if visitEntity != nil {
					if err := visitEntity(name, value); err != nil {
						return err
					}
				}
				state.entities[name] = largeSegmentEntityDigest(sha256.Sum256(value))
			case bytes.HasPrefix(key, largeSegmentCursorPrefix):
				if len(value) != 8 {
					return errors.New("large segment cursor record is corrupt")
				}
				decoded, err := decodeLargeSegmentCursor(value)
				if err != nil {
					return err
				}
				state.cursors[string(bytes.TrimPrefix(key, largeSegmentCursorPrefix))] = decoded
			default:
				return errors.New("large segment bucket contains an unknown record")
			}
			return nil
		})
	}); err != nil {
		return largeSegmentDurableState{}, err
	}
	return state, nil
}

// Fetch returns a detached entity and rejects missing or corrupt durable state.
func (s *LargeSegmentsStorage) Fetch(name string) (LargeSegmentEntity, error) {
	var entity LargeSegmentEntity
	if err := s.db.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(largeSegmentsBucket)
		if bucket == nil {
			return ErrorBucketNotFound
		}
		encoded := bucket.Get(largeSegmentEntityKey(name))
		if encoded == nil {
			return ErrorKeyNotFound
		}
		decoded, err := decodeLargeSegmentEntity(name, encoded)
		if err != nil {
			return err
		}
		entity = decoded
		return nil
	}); err != nil {
		return LargeSegmentEntity{}, err
	}
	return entity.Clone(), nil
}

func decodeLargeSegmentEntity(name string, encoded []byte) (LargeSegmentEntity, error) {
	var entity LargeSegmentEntity
	if err := json.Unmarshal(encoded, &entity); err != nil {
		return LargeSegmentEntity{}, fmt.Errorf("decoding large segment %q: %w", name, err)
	}
	if err := entity.validate(); err != nil {
		return LargeSegmentEntity{}, fmt.Errorf("validating large segment %q: %w", name, err)
	}
	if entity.Name() != name {
		return LargeSegmentEntity{}, fmt.Errorf("validating large segment %q: stored under another segment's key", name)
	}
	return entity, nil
}

// FetchAll returns the complete generation in deterministic name order.
func (s *LargeSegmentsStorage) FetchAll() ([]LargeSegmentEntity, error) {
	entities := make([]LargeSegmentEntity, 0)
	if err := s.db.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(largeSegmentsBucket)
		if bucket == nil {
			return nil
		}
		cursor := bucket.Cursor()
		for key, value := cursor.Seek(largeSegmentEntityPrefix); bytes.HasPrefix(key, largeSegmentEntityPrefix); key, value = cursor.Next() {
			entity, err := decodeLargeSegmentEntity(string(bytes.TrimPrefix(key, largeSegmentEntityPrefix)), value)
			if err != nil {
				return err
			}
			entities = append(entities, entity.Clone())
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return entities, nil
}

// ChangeNumber returns the durable cursor, or -1 when the segment has none.
func (s *LargeSegmentsStorage) ChangeNumber(name string) int64 {
	s.mutex.RLock()
	cursor, ok := s.cursors[name]
	s.mutex.RUnlock()
	if !ok {
		return -1
	}
	return cursor
}

func (s *LargeSegmentsStorage) applyReconciledCursors(cursors map[string]int64, pair ...string) {
	if len(pair) == 0 {
		s.replaceCursors(cursors)
		return
	}
	s.mutex.Lock()
	cursor, exists := cursors[pair[0]]
	if exists {
		s.cursors[pair[0]] = cursor
	} else {
		delete(s.cursors, pair[0])
	}
	s.mutex.Unlock()
}

func (s *LargeSegmentsStorage) replaceCursors(cursors map[string]int64) {
	s.mutex.Lock()
	s.cursors = cloneLargeSegmentCursors(cursors)
	s.mutex.Unlock()
}

func cloneLargeSegmentCursors(cursors map[string]int64) map[string]int64 {
	cloned := make(map[string]int64, len(cursors))
	for name, cursor := range cursors {
		cloned[name] = cursor
	}
	return cloned
}
