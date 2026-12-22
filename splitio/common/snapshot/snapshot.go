package snapshot

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/uuid"
)

// Snapshot type constants
const (
	_ = iota
	StorageBoltDB
)

// CellSnapshotMetadataSchema is the supported cell snapshot metadata schema.
const CellSnapshotMetadataSchema = 1

// ErrNonexistantFile represents an error when the snapshot passed in to be decoded is missing
var ErrNonexistantFile = errors.New("cannot find snapshot file")

// ErrEncMetadata represents an error when encoding snapshot metadata
var ErrEncMetadata = errors.New("snapshot metadata cannot be encoded")

// ErrSnapshotSize represents an error when reading the snapshot size
var ErrSnapshotSize = errors.New("invalid snapshot size")

// ErrMetadataSizeRead represents an error when reading the metadata size
var ErrMetadataSizeRead = errors.New("snapshot metadata size cannot be decoded")

// ErrMetadataRead represents an error when metadata cannot be decoded
var ErrMetadataRead = errors.New("snapshot metadata cannot be decoded")

// ErrCellSnapshotMetadata represents invalid, incomplete, unsupported or mismatched cell snapshot metadata.
var ErrCellSnapshotMetadata = errors.New("invalid cell snapshot metadata")

// CellSnapshotCursors contains durable cursors scoped to one cell generation.
type CellSnapshotCursors struct {
	Splits            int64
	RuleBasedSegments int64
	Segments          map[string]int64
}

// CellSnapshotMetadata identifies one complete cell generation in a snapshot.
type CellSnapshotMetadata struct {
	Schema          int
	CellID          string
	EnvironmentID   string
	EnvironmentHash string
	SpecVersion     string
	FlagSets        []string
	Generation      uint64
	Incarnation     uint64
	HistoryFloor    int64
	Cursors         CellSnapshotCursors
	Complete        bool
	// LargeSegmentsRebuild contains serving-only cursors. Large segments must be rebuilt after restore, not treated as durable state.
	LargeSegmentsRebuild map[string]int64
}

// Metadata represents the Snapshot metadata object.
// Checksum and FlagSpecVersion were added after Hash. Older files decode with those fields empty.
// Cell is nil in legacy snapshots. Multi-cell callers must reject that state through ValidateCellIdentity.
type Metadata struct {
	Version         uint64
	Storage         uint64
	Hash            string
	Checksum        string
	FlagSpecVersion string
	Cell            *CellSnapshotMetadata
}

func (m Metadata) validateCellSnapshot() error {
	if err := validateCellSnapshotMetadata(m.Cell); err != nil {
		return err
	}
	if m.Cell != nil && m.FlagSpecVersion != m.Cell.SpecVersion {
		return fmt.Errorf("%w: outer spec %q does not match cell spec %q", ErrCellSnapshotMetadata, m.FlagSpecVersion, m.Cell.SpecVersion)
	}
	return nil
}

// ValidateCellIdentity requires complete cell metadata and matches its configured identity.
func (m Metadata) ValidateCellIdentity(cellID, environmentID, environmentHash, specVersion string, flagSets []string) error {
	if m.Cell == nil {
		return fmt.Errorf("%w: cell metadata is missing", ErrCellSnapshotMetadata)
	}
	if err := m.validateCellSnapshot(); err != nil {
		return err
	}
	if m.Cell.CellID != cellID {
		return fmt.Errorf("%w: cell %q does not match %q", ErrCellSnapshotMetadata, m.Cell.CellID, cellID)
	}
	if m.Cell.EnvironmentID != environmentID {
		return fmt.Errorf("%w: environment ID does not match", ErrCellSnapshotMetadata)
	}
	if m.Cell.EnvironmentHash != environmentHash {
		return fmt.Errorf("%w: environment hash does not match", ErrCellSnapshotMetadata)
	}
	if m.Cell.SpecVersion != specVersion {
		return fmt.Errorf("%w: spec %q does not match %q", ErrCellSnapshotMetadata, m.Cell.SpecVersion, specVersion)
	}
	if !sameSnapshotFlagSets(m.Cell.FlagSets, flagSets) {
		return fmt.Errorf("%w: flag sets do not match", ErrCellSnapshotMetadata)
	}
	return nil
}

func sameSnapshotFlagSets(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	sortedA := slices.Clone(a)
	sortedB := slices.Clone(b)
	slices.Sort(sortedA)
	slices.Sort(sortedB)
	return slices.Equal(sortedA, sortedB)
}

func validateCellSnapshotMetadata(cell *CellSnapshotMetadata) error {
	if cell == nil {
		return nil
	}
	if cell.Schema != CellSnapshotMetadataSchema {
		return fmt.Errorf("%w: unsupported schema %d", ErrCellSnapshotMetadata, cell.Schema)
	}
	if !cell.Complete {
		return fmt.Errorf("%w: cell state is incomplete", ErrCellSnapshotMetadata)
	}
	if cell.CellID == "" {
		return fmt.Errorf("%w: cell ID is missing", ErrCellSnapshotMetadata)
	}
	if cell.EnvironmentID == "" {
		return fmt.Errorf("%w: environment ID is missing", ErrCellSnapshotMetadata)
	}
	if cell.EnvironmentHash == "" {
		return fmt.Errorf("%w: environment hash is missing", ErrCellSnapshotMetadata)
	}
	if cell.SpecVersion == "" {
		return fmt.Errorf("%w: spec version is missing", ErrCellSnapshotMetadata)
	}
	if cell.Generation == 0 {
		return fmt.Errorf("%w: generation must be positive", ErrCellSnapshotMetadata)
	}
	if cell.Incarnation == 0 {
		return fmt.Errorf("%w: incarnation must be positive", ErrCellSnapshotMetadata)
	}
	if cell.HistoryFloor < -1 {
		return fmt.Errorf("%w: history floor %d is invalid", ErrCellSnapshotMetadata, cell.HistoryFloor)
	}
	validateCursor := func(cursor int64) error {
		if cell.HistoryFloor > cursor {
			return fmt.Errorf("%w: history floor %d exceeds cursor %d", ErrCellSnapshotMetadata, cell.HistoryFloor, cursor)
		}
		return nil
	}
	if err := validateCursor(cell.Cursors.Splits); err != nil {
		return err
	}
	if err := validateCursor(cell.Cursors.RuleBasedSegments); err != nil {
		return err
	}
	for _, cursor := range cell.Cursors.Segments {
		if err := validateCursor(cursor); err != nil {
			return err
		}
	}
	for _, cursor := range cell.LargeSegmentsRebuild {
		if err := validateCursor(cursor); err != nil {
			return err
		}
	}
	return nil
}

// PayloadChecksum is the SHA-256 hex digest of uncompressed snapshot bytes.
func PayloadChecksum(uncompressed []byte) string {
	sum := sha256.Sum256(uncompressed)
	return hex.EncodeToString(sum[:])
}

// Snapshot represents a snapshot struct with metadata and data
type Snapshot struct {
	meta Metadata
	data []byte
}

// New returns an instance of Snapshot object with the parameter set
func New(meta Metadata, data []byte) (*Snapshot, error) {
	if err := meta.validateCellSnapshot(); err != nil {
		return nil, err
	}

	var b bytes.Buffer
	gw, err := gzip.NewWriterLevel(&b, gzip.BestSpeed)
	if err != nil {
		return nil, fmt.Errorf("error building gzip writer: %w", err)
	}
	gw.Write(data)
	gw.Close()

	return &Snapshot{meta: cloneSnapshotMetadata(meta), data: b.Bytes()}, nil
}

func cloneSnapshotMetadata(metadata Metadata) Metadata {
	cloned := metadata
	if metadata.Cell == nil {
		return cloned
	}
	cell := *metadata.Cell
	cell.FlagSets = slices.Clone(cell.FlagSets)
	cell.Cursors.Segments = maps.Clone(cell.Cursors.Segments)
	cell.LargeSegmentsRebuild = maps.Clone(cell.LargeSegmentsRebuild)
	cloned.Cell = &cell
	return cloned
}

// Meta returns a copy of the Snapshot Metadata object
func (s *Snapshot) Meta() Metadata {
	return cloneSnapshotMetadata(s.meta)
}

// Data returns the unzipped Snapshot data
func (s *Snapshot) Data() ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewBuffer(s.data))
	if err != nil {
		return nil, fmt.Errorf("error opening gzip data: %w", err)
	}
	defer gz.Close()
	data, err := io.ReadAll(gz)
	if err != nil {
		return nil, fmt.Errorf("error reading gzip data: %w", err)
	}
	return data, nil
}

// Encode returns the bytes slice snapshot representation
// Snapshot Layout:
//
//				         |metadata-size|metadata|data|
//
//	        metadata-size: uint64 (8 bytes) specifies the amount of metadata bytes
//	        metadata: Gob encoded of Metadata struct
//	        data: Proxy data, byte slice. The Metadata have information about it, Storage, Gzipped and version.
func (s *Snapshot) Encode() ([]byte, error) {

	metaBytes, err := metaToBytes(s.meta)
	if err != nil {
		return nil, fmt.Errorf("%w | %s", ErrEncMetadata, err)
	}

	metaBytesLen, err := lenToBytes(int64(len(metaBytes)))
	if err != nil {
		return nil, fmt.Errorf("%w | %s", ErrEncMetadata, err)
	}

	totalBytes := len(metaBytesLen) + len(metaBytes) + len(s.data)
	var snapbytes = make([]byte, totalBytes, totalBytes)

	// copying metadata-size
	for i := 0; i < len(metaBytesLen); i++ {
		snapbytes[i] = metaBytesLen[i]
	}

	// copying metadata
	metadataOffset := len(metaBytesLen)
	for i := 0; i < len(metaBytes); i++ {
		snapbytes[metadataOffset+i] = metaBytes[i]
	}

	// copying data
	dataOffset := len(metaBytesLen) + len(metaBytes)
	for i := 0; i < len(s.data); i++ {
		snapbytes[dataOffset+i] = s.data[i]
	}

	return snapbytes, nil
}

// WriteDataToTmpFile writes the data field (unzipped) to a temporal file
func (s *Snapshot) WriteDataToTmpFile() (string, error) {
	path := tmpDataPath()
	return path, s.WriteDataToFile(path)
}

// WritePayloadToTmpFile writes an already decompressed payload to a temporary file and returns the path
func WritePayloadToTmpFile(payload []byte) (string, error) {
	path := tmpDataPath()
	return path, ioutil.WriteFile(path, payload, 0644)
}

func tmpDataPath() string {
	tmpDir := os.TempDir()
	if !strings.HasSuffix(tmpDir, "/") {
		tmpDir = tmpDir + "/"
	}
	return fmt.Sprintf("%ssplit.proxy.%s.data", tmpDir, strings.ReplaceAll(uuid.NewString(), "-", ""))
}

// WriteDataToFile writes the data field (unzipped) to a given file path
func (s *Snapshot) WriteDataToFile(path string) error {
	snapData, err := s.Data()
	if err != nil {
		return err
	}

	err = ioutil.WriteFile(path, snapData, 0644)
	if err != nil {
		return err
	}

	return nil
}

// DecodeFromFile decodes a snapshot file from a given path
func DecodeFromFile(path string) (*Snapshot, error) {
	snapshotFilePath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("error getting absolute path to snapshot: %w", err)
	}

	if !snapshotExists(snapshotFilePath) {
		return nil, ErrNonexistantFile
	}

	snapshotBytes, err := ioutil.ReadFile(snapshotFilePath)
	if err != nil {
		return nil, fmt.Errorf("error reading snapshot file")
	}

	return Decode(snapshotBytes)
}

// Decode decode a byte slice and returns the Snapshot object
func Decode(snap []byte) (*Snapshot, error) {

	if len(snap) < 8 {
		return nil, ErrSnapshotSize
	}

	metadataSize, err := bytesToUint64(snap[0:8])
	if err != nil {
		return nil, fmt.Errorf("%w | %s", ErrMetadataSizeRead, err)
	}

	remainder := snap[8:]
	if metadataSize > uint64(len(remainder)) {
		return nil, ErrSnapshotSize
	}
	metadata, err := bytesToMetadata(remainder[:metadataSize])
	if err != nil {
		return nil, fmt.Errorf("%w | %s", ErrMetadataRead, err)
	}
	if err := metadata.validateCellSnapshot(); err != nil {
		return nil, err
	}

	return &Snapshot{meta: *metadata, data: remainder[metadataSize:]}, nil
}

func metaToBytes(meta Metadata) ([]byte, error) {
	var buff bytes.Buffer
	encErr := gob.NewEncoder(&buff).Encode(meta)
	if encErr != nil {
		return nil, encErr
	}

	return buff.Bytes(), nil
}

func bytesToMetadata(b []byte) (*Metadata, error) {
	var buff bytes.Buffer
	buff.Write(b)

	var meta = Metadata{}
	err := gob.NewDecoder(&buff).Decode(&meta)
	if err != nil {
		return nil, err
	}

	return &meta, nil
}

func lenToBytes(l int64) ([]byte, error) {
	var b bytes.Buffer
	length := uint64(l)
	err := binary.Write(&b, binary.LittleEndian, length)
	if err != nil {
		return nil, err
	}

	return b.Bytes(), nil
}

func bytesToUint64(bt []byte) (uint64, error) {
	var b bytes.Buffer
	b.Write(bt)

	var length uint64
	err := binary.Read(&b, binary.LittleEndian, &length)
	if err != nil {
		return 0, err
	}

	return length, nil
}

func snapshotExists(filename string) bool {
	info, err := os.Stat(filename)
	if os.IsNotExist(err) {
		return false
	}
	return !info.IsDir()
}
