package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"

	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	bolt "go.etcd.io/bbolt"
)

const (
	generationManifestSchema   = 1
	maxGenerationManifestBytes = 16 << 20
)

// ErrLargeSegmentsRebuildRequired reports a manifest or commit that carries large segment cursors before membership
// rebuild. A rebuild-only cursor cannot replace durable generation identity.
var ErrLargeSegmentsRebuildRequired = errors.New("large segments require a rebuild and cannot be persisted")

// ErrGenerationManifestMissing reports that the database holds no generation manifest at all, as opposed to one that
// is present but corrupt, unsupported or incomplete.
var ErrGenerationManifestMissing = errors.New("generation manifest is missing")

// ErrGenerationManifestDivergence reports an incomplete state-comparison input or a complete generation whose identity,
// cursors or history differ from the expected durable state.
var ErrGenerationManifestDivergence = errors.New("generation manifest state diverges")

var (
	generationManifestBucket = []byte("generation_manifest")
	generationManifestKey    = []byte("manifest")
)

// GenerationManifest is the durable identity and completion record of one storage generation.
type GenerationManifest struct {
	Schema          int               `json:"schema"`
	CellID          string            `json:"cell_id"`
	EnvironmentID   string            `json:"environment_id"`
	EnvironmentHash string            `json:"environment_hash"`
	SpecVersion     string            `json:"spec_version"`
	FlagSets        []string          `json:"flag_sets"`
	Generation      uint64            `json:"generation"`
	Incarnation     uint64            `json:"incarnation"`
	HistoryFloor    int64             `json:"history_floor"`
	Cursors         GenerationCursors `json:"cursors"`
	Complete        bool              `json:"complete"`
}

// EnvironmentHash returns the hex SHA-256 digest that identifies an environment in a GenerationManifest.
func EnvironmentHash(environment string) string {
	sum := sha256.Sum256([]byte(environment))
	return hex.EncodeToString(sum[:])
}

// WriteGenerationManifest validates the manifest and stores it in its dedicated bucket within tx.
func WriteGenerationManifest(tx *bolt.Tx, manifest GenerationManifest) error {
	if err := validateGenerationManifest(manifest); err != nil {
		return err
	}
	encoded, err := json.Marshal(manifest)
	if err != nil {
		return fmt.Errorf("encoding generation manifest: %w", err)
	}
	if len(encoded) > maxGenerationManifestBytes {
		return fmt.Errorf("generation manifest is %d bytes, exceeds the %d byte limit", len(encoded), maxGenerationManifestBytes)
	}
	bucket, err := tx.CreateBucketIfNotExists(generationManifestBucket)
	if err != nil {
		return fmt.Errorf("creating generation manifest bucket: %w", err)
	}
	return bucket.Put(generationManifestKey, encoded)
}

func validateGenerationManifest(manifest GenerationManifest) error {
	if manifest.Schema != generationManifestSchema {
		return fmt.Errorf("unsupported generation manifest schema %d", manifest.Schema)
	}
	if !manifest.Complete {
		return errors.New("generation manifest is incomplete")
	}
	if manifest.Generation == 0 {
		return errors.New("generation manifest generation must be positive")
	}
	if manifest.Incarnation == 0 {
		return errors.New("generation manifest incarnation must be positive")
	}
	if manifest.HistoryFloor < -1 {
		return fmt.Errorf("generation manifest history floor %d is invalid", manifest.HistoryFloor)
	}
	if len(manifest.Cursors.LargeSegments) != 0 {
		return fmt.Errorf("%w: %d large segment cursors", ErrLargeSegmentsRebuildRequired, len(manifest.Cursors.LargeSegments))
	}
	cursors := []int64{manifest.Cursors.Splits, manifest.Cursors.RuleBasedSegments}
	for _, cursor := range manifest.Cursors.Segments {
		cursors = append(cursors, cursor)
	}
	for _, cursor := range cursors {
		if manifest.HistoryFloor > cursor {
			return fmt.Errorf("generation manifest history floor %d exceeds cursor %d", manifest.HistoryFloor, cursor)
		}
	}
	return nil
}

// ReadGenerationManifest loads the manifest and rejects a missing, corrupt, unsupported or incomplete one.
func ReadGenerationManifest(db persistent.DBWrapper) (GenerationManifest, error) {
	var manifest GenerationManifest
	err := db.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(generationManifestBucket)
		if bucket == nil {
			return ErrGenerationManifestMissing
		}
		encoded := bucket.Get(generationManifestKey)
		if encoded == nil {
			return errors.New("generation manifest bucket holds no manifest record")
		}
		if len(encoded) > maxGenerationManifestBytes {
			return fmt.Errorf("generation manifest is %d bytes, exceeds the %d byte limit", len(encoded), maxGenerationManifestBytes)
		}
		if err := json.Unmarshal(encoded, &manifest); err != nil {
			return fmt.Errorf("decoding generation manifest: %w", err)
		}
		return nil
	})
	if err != nil {
		return GenerationManifest{}, err
	}
	if err := validateGenerationManifest(manifest); err != nil {
		return GenerationManifest{}, err
	}
	return manifest, nil
}

// sameFlagSets reports whether a and b hold the same flag set names, ignoring order. The inputs are not modified.
func sameFlagSets(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	sortedA := slices.Clone(a)
	sortedB := slices.Clone(b)
	slices.Sort(sortedA)
	slices.Sort(sortedB)
	return slices.Equal(sortedA, sortedB)
}

// ValidateGenerationManifestIdentity checks that the manifest belongs to the given cell, environment ID, environment secret, spec and flag sets.
func ValidateGenerationManifestIdentity(manifest GenerationManifest, cellID, environmentID, environment, specVersion string, flagSets []string) error {
	if manifest.CellID != cellID {
		return fmt.Errorf("generation manifest cell %q does not match %q", manifest.CellID, cellID)
	}
	if manifest.EnvironmentID != environmentID {
		return errors.New("generation manifest environment ID does not match")
	}
	if manifest.EnvironmentHash != EnvironmentHash(environment) {
		return errors.New("generation manifest environment does not match")
	}
	if manifest.SpecVersion != specVersion {
		return fmt.Errorf("generation manifest spec %q does not match %q", manifest.SpecVersion, specVersion)
	}
	if !sameFlagSets(manifest.FlagSets, flagSets) {
		return errors.New("generation manifest flag sets do not match")
	}
	return nil
}

// ValidateGenerationManifestState verifies complete cell/environment/incarnation/generation identity, scoped cursors,
// history, spec and completion. Flag-set order remains insignificant, matching ValidateGenerationManifestIdentity.
func ValidateGenerationManifestState(manifest, expected GenerationManifest) error {
	if !manifest.Complete || !expected.Complete {
		return fmt.Errorf("%w: state comparison requires two complete manifests", ErrGenerationManifestDivergence)
	}
	matches := manifest.Schema == expected.Schema &&
		manifest.CellID == expected.CellID &&
		manifest.EnvironmentID == expected.EnvironmentID &&
		manifest.EnvironmentHash == expected.EnvironmentHash &&
		manifest.SpecVersion == expected.SpecVersion &&
		sameFlagSets(manifest.FlagSets, expected.FlagSets) &&
		manifest.Generation == expected.Generation &&
		manifest.Incarnation == expected.Incarnation &&
		manifest.HistoryFloor == expected.HistoryFloor &&
		manifest.Cursors.Splits == expected.Cursors.Splits &&
		manifest.Cursors.RuleBasedSegments == expected.Cursors.RuleBasedSegments &&
		maps.Equal(manifest.Cursors.Segments, expected.Cursors.Segments) &&
		maps.Equal(manifest.Cursors.LargeSegments, expected.Cursors.LargeSegments) &&
		manifest.Complete == expected.Complete
	if !matches {
		return ErrGenerationManifestDivergence
	}
	return nil
}

// GenerationManifestEnvelope describes the complete enclosing byte allowance for a manifest write.
type GenerationManifestEnvelope struct {
	// MaxBytes is the complete enclosing byte allowance.
	MaxBytes int64
	// OtherBytes is the enclosing ownership outside the manifest and its cursor maps.
	OtherBytes int64
}

// GenerationManifestRequiredBytes includes the serialized manifest, conservative cursor-map ownership and all other
// enclosing bytes on the same explicit-byte basis.
func GenerationManifestRequiredBytes(manifest GenerationManifest, otherBytes int64) (int64, error) {
	if err := validateGenerationManifest(manifest); err != nil {
		return 0, err
	}
	if otherBytes < 0 {
		return 0, errors.New("generation manifest other enclosing bytes must not be negative")
	}
	encoded, err := json.Marshal(manifest)
	if err != nil {
		return 0, fmt.Errorf("encoding generation manifest: %w", err)
	}
	required := int64(len(encoded))
	if err := addManifestOwnershipBytes(&required, otherBytes); err != nil {
		return 0, err
	}
	if err := addManifestOwnershipBytes(&required, 64); err != nil {
		return 0, err
	}
	for name := range manifest.Cursors.Segments {
		if err := addManifestOwnershipBytes(&required, int64(40+len(name))); err != nil {
			return 0, err
		}
	}
	for name := range manifest.Cursors.LargeSegments {
		if err := addManifestOwnershipBytes(&required, int64(40+len(name))); err != nil {
			return 0, err
		}
	}
	return required, nil
}

func addManifestOwnershipBytes(total *int64, bytes int64) error {
	if bytes < 0 || *total > math.MaxInt64-bytes {
		return errors.New("generation manifest enclosing bytes overflow int64")
	}
	*total += bytes
	return nil
}

// WriteGenerationManifestWithinEnvelope rejects infeasible state before creating a bucket or mutating durable data.
func WriteGenerationManifestWithinEnvelope(tx *bolt.Tx, manifest GenerationManifest, envelope GenerationManifestEnvelope) error {
	required, err := GenerationManifestRequiredBytes(manifest, envelope.OtherBytes)
	if err != nil {
		return err
	}
	if envelope.MaxBytes <= 0 {
		return errors.New("generation manifest envelope must be positive")
	}
	if required > envelope.MaxBytes {
		return fmt.Errorf("generation manifest enclosing requirement %d exceeds the %d byte limit", required, envelope.MaxBytes)
	}
	return WriteGenerationManifest(tx, manifest)
}
