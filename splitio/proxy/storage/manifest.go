package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
	bolt "go.etcd.io/bbolt"
)

const (
	generationManifestSchema   = 1
	maxGenerationManifestBytes = 16 << 20
)

// ErrLargeSegmentsRebuildRequired reports a manifest or commit that carries large segment cursors. Large segments have
// no durable representation, so a generation that serves them must be rebuilt rather than restored.
var ErrLargeSegmentsRebuildRequired = errors.New("large segments require a rebuild and cannot be persisted")

// ErrGenerationManifestMissing reports that the database holds no generation manifest at all, as opposed to one that
// is present but corrupt, unsupported or incomplete.
var ErrGenerationManifestMissing = errors.New("generation manifest is missing")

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
