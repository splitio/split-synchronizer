package common

import (
	"context"
	"errors"
	"time"

	"github.com/splitio/go-split-commons/v10/engine/grammar/constants"
	"github.com/splitio/go-split-commons/v10/storage"
	commonSnapshot "github.com/splitio/split-synchronizer/v5/splitio/common/snapshot"
	commonStorage "github.com/splitio/split-synchronizer/v5/splitio/common/storage"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/redisstate"
)

var ProducerFeatureFlagsRules = []string{constants.MatcherTypeAllKeys, constants.MatcherTypeInSegment, constants.MatcherTypeWhitelist, constants.MatcherTypeEqualTo, constants.MatcherTypeGreaterThanOrEqualTo, constants.MatcherTypeLessThanOrEqualTo, constants.MatcherTypeBetween,
	constants.MatcherTypeEqualToSet, constants.MatcherTypePartOfSet, constants.MatcherTypeContainsAllOfSet, constants.MatcherTypeContainsAnyOfSet, constants.MatcherTypeStartsWith, constants.MatcherTypeEndsWith, constants.MatcherTypeContainsString, constants.MatcherTypeInSplitTreatment,
	constants.MatcherTypeEqualToBoolean, constants.MatcherTypeMatchesString, constants.MatcherEqualToSemver, constants.MatcherTypeGreaterThanOrEqualToSemver, constants.MatcherTypeLessThanOrEqualToSemver, constants.MatcherTypeBetweenSemver, constants.MatcherTypeInListSemver,
	constants.MatcherTypeInRuleBasedSegment}

// ProxyFeatureFlagsRules adds IN_LARGE_SEGMENT, which the proxy serves to client-side SDKs.
// The synchronizer keeps ProducerFeatureFlagsRules: it does not sync large segments.
var ProxyFeatureFlagsRules = append(append([]string{}, ProducerFeatureFlagsRules...), constants.MatcherTypeInLargeSegment)

var ProducerRuleBasedSegmentRules = []string{constants.MatcherTypeAllKeys, constants.MatcherTypeInSegment, constants.MatcherTypeWhitelist, constants.MatcherTypeEqualTo, constants.MatcherTypeGreaterThanOrEqualTo, constants.MatcherTypeLessThanOrEqualTo, constants.MatcherTypeBetween,
	constants.MatcherTypeEqualToSet, constants.MatcherTypePartOfSet, constants.MatcherTypeContainsAllOfSet, constants.MatcherTypeContainsAnyOfSet, constants.MatcherTypeStartsWith, constants.MatcherTypeEndsWith, constants.MatcherTypeContainsString,
	constants.MatcherTypeEqualToBoolean, constants.MatcherTypeMatchesString, constants.MatcherEqualToSemver, constants.MatcherTypeGreaterThanOrEqualToSemver, constants.MatcherTypeLessThanOrEqualToSemver, constants.MatcherTypeBetweenSemver, constants.MatcherTypeInListSemver,
	constants.MatcherTypeInRuleBasedSegment}

// Storages wraps storages in one struct
type Storages struct {
	SplitStorage             storage.SplitStorage
	SegmentStorage           storage.SegmentStorage
	LocalTelemetryStorage    storage.TelemetryRuntimeConsumer
	EventStorage             storage.EventMultiSdkConsumer
	ImpressionStorage        storage.ImpressionMultiSdkConsumer
	UniqueKeysStorage        storage.UniqueKeysMultiSdkConsumer
	LargeSegmentStorage      storage.LargeSegmentsStorage
	RuleBasedSegmentsStorage storage.RuleBasedSegmentsStorage
	// RedisState is nil unless the proxy writes its state to Redis
	RedisState redisstate.StatusReporter
	// BootReport is nil when the process does not report its boot (split-sync, offline)
	BootReport redisstate.BootReporter
}

// CellHealth is the detached, credential-free health of one cell.
type CellHealth struct {
	Cell            string               `json:"cell"`
	Ready           bool                 `json:"ready"`
	Serving         bool                 `json:"serving"`
	Degraded        bool                 `json:"degraded"`
	RestartRequired bool                 `json:"restartRequired"`
	LastError       string               `json:"lastError"`
	LastSuccess     map[string]time.Time `json:"lastSuccess"`
}

// CellHealthProvider returns detached cell health snapshots.
type CellHealthProvider interface {
	CellHealth() []CellHealth
}

// ErrUnknownCell is returned by a CellSnapshotProvider for a cell that does not exist.
var ErrUnknownCell = errors.New("unknown cell")

// ErrSnapshotRelease marks a CellSnapshotProvider error that also failed to release its generation pin.
var ErrSnapshotRelease = errors.New("cell snapshot release failed")

// CellSnapshotSource owns one selected-cell snapshot source and its generation pin.
type CellSnapshotSource struct {
	Snapshotter commonStorage.Snapshotter
	Hash        string
	Cell        *commonSnapshot.CellSnapshotMetadata
	Release     func() error
}

// CellSnapshotProvider materializes a source only for the exact cell reference.
type CellSnapshotProvider interface {
	CellSnapshot(ctx context.Context, cellReference string) (CellSnapshotSource, error)
}
