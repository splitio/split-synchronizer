package common

import (
	"github.com/splitio/go-split-commons/v10/engine/grammar/constants"
	"github.com/splitio/go-split-commons/v10/storage"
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
