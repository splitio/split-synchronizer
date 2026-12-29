package controllers

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/splitio/split-synchronizer/v5/splitio/proxy/caching"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/controllers/middleware"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/flagsets"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage"

	"github.com/splitio/go-split-commons/v10/dtos"
	"github.com/splitio/go-split-commons/v10/engine/validator"
	"github.com/splitio/go-split-commons/v10/service"
	"github.com/splitio/go-split-commons/v10/service/api/specs"
	cmnStorage "github.com/splitio/go-split-commons/v10/storage"
	"github.com/splitio/go-toolkit/v5/common"
	"github.com/splitio/go-toolkit/v5/logging"

	"github.com/gin-gonic/gin"
	"golang.org/x/exp/slices"
)

// SdkServerController bundles all request handler for sdk-server apis
type SdkServerController struct {
	logger                logging.LoggerInterface
	fetcher               service.SplitFetcher
	proxySplitStorage     storage.ProxySplitStorage
	proxyRBSegmentStorage storage.ProxyRuleBasedSegmentsStorage
	proxySegmentStorage   storage.ProxySegmentStorage
	fsmatcher             flagsets.FlagSetMatcher
	versionFilter         specs.SplitVersionFilter
	largeSegmentStorage   cmnStorage.LargeSegmentsStorage
	specVersion           string
	// localWhenSinceTooOld answers a since outside the cached window from storage.
	// The cloud fetcher is not called.
	localWhenSinceTooOld bool
	// overlay and overlayStamp, when set, make the flags part of every response follow the startup stamp.
	overlay      flagOverlay
	overlayStamp int64
}

// flagOverlay rewrites a flag before it is served.
type flagOverlay interface {
	Apply(dtos.SplitDTO) dtos.SplitDTO
}

// NewSdkServerController instantiates a new sdk server controller
func NewSdkServerController(
	logger logging.LoggerInterface,
	fetcher service.SplitFetcher,
	proxySplitStorage storage.ProxySplitStorage,
	proxySegmentStorage storage.ProxySegmentStorage,
	proxyRBSegmentStorage storage.ProxyRuleBasedSegmentsStorage,
	fsmatcher flagsets.FlagSetMatcher,
	largeSegmentStorage cmnStorage.LargeSegmentsStorage,
	specVersion string,
) *SdkServerController {
	return &SdkServerController{
		logger:                logger,
		fetcher:               fetcher,
		proxySplitStorage:     proxySplitStorage,
		proxySegmentStorage:   proxySegmentStorage,
		proxyRBSegmentStorage: proxyRBSegmentStorage,
		fsmatcher:             fsmatcher,
		versionFilter:         specs.NewSplitVersionFilter(),
		largeSegmentStorage:   largeSegmentStorage,
		specVersion:           specVersion,
	}
}

// ServeSnapshotWhenSinceTooOld answers a since outside the cached window from local storage.
func (c *SdkServerController) ServeSnapshotWhenSinceTooOld() {
	c.localWhenSinceTooOld = true
}

// SetOverrides applies overlay to every flag served and makes the flags part of each response follow the startup
// stamp: a since below stamp gets every requested flag with till=stamp, anything else gets an empty change.
// The responses never come from the windowed storage lookup, so no flag can be served without the overlay.
func (c *SdkServerController) SetOverrides(overlay flagOverlay, stamp int64) {
	c.overlay, c.overlayStamp = overlay, stamp
}

// Register mounts the sdk-server endpoints onto the supplied router
func (c *SdkServerController) Register(router gin.IRouter) {
	router.GET("/splitChanges", c.SplitChanges)
	router.GET("/segmentChanges/:name", c.SegmentChanges)
	router.GET("/mySegments/:key", c.MySegments)
	router.GET("/memberships/:key", c.Memberships)
}

func (c *SdkServerController) Memberships(ctx *gin.Context) {
	scoped, ok := c.forRequest(ctx)
	if !ok {
		return
	}
	key := ctx.Param("key")
	segmentList, err := scoped.proxySegmentStorage.SegmentsFor(key)
	if err != nil {
		scoped.logger.Error("error fetching segments for user ", requestLogContext(ctx), ": ", err)
		ctx.JSON(http.StatusInternalServerError, gin.H{})
		return
	}

	mySegments := make([]dtos.Segment, 0, len(segmentList))
	for _, segmentName := range segmentList {
		mySegments = append(mySegments, dtos.Segment{Name: segmentName})
	}

	lsList := scoped.largeSegmentStorage.LargeSegmentsForUser(key)
	myLargeSegments := make([]dtos.Segment, 0, len(lsList))
	for _, name := range lsList {
		myLargeSegments = append(myLargeSegments, dtos.Segment{Name: name})
	}

	payoad := dtos.MembershipsResponseDTO{
		MySegments: dtos.Memberships{
			Segments: mySegments,
		},
		MyLargeSegments: dtos.Memberships{
			Segments: myLargeSegments,
		},
	}

	ctx.JSON(http.StatusOK, payoad)
	ctx.Set(caching.SurrogateContextKey, []string{caching.MembershipsSurrogate})
}

// SplitChanges Returns a diff containing changes in feature flags from a certain point in time until now.
func (c *SdkServerController) SplitChanges(ctx *gin.Context) {
	scoped, ok := c.forRequest(ctx)
	if !ok {
		return
	}
	since, err := strconv.ParseInt(ctx.DefaultQuery("since", "-1"), 10, 64)
	if err != nil {
		since = -1
	}

	rbsince, err := strconv.ParseInt(ctx.DefaultQuery("rbSince", "-1"), 10, 64)
	if err != nil {
		rbsince = -1
	}

	rawSets := requestedFlagSets(ctx)
	sets, ok := effectiveGenerationFlagSets(ctx)
	if !ok {
		sets = scoped.fsmatcher.Sanitize(rawSets)
	}
	if !slices.Equal(sets, rawSets) {
		scoped.logger.Warning(fmt.Sprintf("SDK [%s] is sending flagsets unordered or with duplicates.", ctx.Request.Header.Get("SplitSDKVersion")))
	}

	scoped.logger.Debug(fmt.Sprintf("SDK Fetches Feature Flags Since: %d, RBSince: %d", since, rbsince))

	rules, upstream, err := scoped.fetchRulesSince(since, rbsince, sets)
	if err != nil {
		scoped.logger.Error("error fetching splitChanges payload ", requestLogContext(ctx), ": ", err)
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if upstream {
		ctx.Set(generationSkipCacheKey, true)
	}

	sParam, _ := ctx.GetQuery("s")
	spec, err := specs.ParseAndValidate(sParam)
	if err != nil {
		scoped.logger.Error(fmt.Sprintf("error parsing spec version: %s.", err))
		ctx.JSON(http.StatusBadRequest, gin.H{"code": 400, "message": err.Error()})
		return
	}

	rules.FeatureFlags.Splits = scoped.patchUnsupportedMatchers(rules.FeatureFlags.Splits, spec)

	if spec == specs.FLAG_V1_3 {
		ctx.JSON(http.StatusOK, rules)
		ctx.Set(caching.SurrogateContextKey, []string{caching.SplitSurrogate})
		ctx.Set(caching.StickyContextKey, true)
		return
	}
	ctx.JSON(http.StatusOK, dtos.SplitChangesDTO{
		Splits: rules.FeatureFlags.Splits,
		Since:  rules.FeatureFlags.Since,
		Till:   rules.FeatureFlags.Till,
	})
	ctx.Set(caching.SurrogateContextKey, []string{caching.SplitSurrogate})
	ctx.Set(caching.StickyContextKey, true)
}

// SegmentChanges Returns a diff containing changes in feature flags from a certain point in time until now.
func (c *SdkServerController) SegmentChanges(ctx *gin.Context) {
	scoped, ok := c.forRequest(ctx)
	if !ok {
		return
	}
	since, err := strconv.ParseInt(ctx.DefaultQuery("since", "-1"), 10, 64)
	if err != nil {
		since = -1
	}

	segmentName := ctx.Param("name")
	scoped.logger.Debug(fmt.Sprintf("SDK Fetches Segment: %s Since: %d", segmentName, since))
	payload, err := scoped.proxySegmentStorage.ChangesSince(segmentName, since)
	if err != nil {
		if errors.Is(err, storage.ErrSegmentNotFound) {
			scoped.logger.Error("the following segment was requested and is not present ", requestLogContext(ctx), ": ", segmentName)
			ctx.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
			return
		}

		scoped.logger.Error("error fetching segmentChanges payload ", requestLogContext(ctx), ": ", err)
		ctx.JSON(http.StatusInternalServerError, nil)
		return
	}

	ctx.JSON(http.StatusOK, payload)
	ctx.Set(caching.SurrogateContextKey, []string{caching.MakeSurrogateForSegmentChanges(segmentName)})
	ctx.Set(caching.StickyContextKey, true)
}

// MySegments Returns a diff containing changes in feature flags from a certain point in time until now.
func (c *SdkServerController) MySegments(ctx *gin.Context) {
	scoped, ok := c.forRequest(ctx)
	if !ok {
		return
	}
	key := ctx.Param("key")
	segmentList, err := scoped.proxySegmentStorage.SegmentsFor(key)
	if err != nil {
		scoped.logger.Error("error fetching segments for user ", requestLogContext(ctx), ": ", err)
		ctx.JSON(http.StatusInternalServerError, gin.H{})
		return
	}

	mySegments := make([]dtos.MySegmentDTO, 0, len(segmentList))
	for _, segmentName := range segmentList {
		mySegments = append(mySegments, dtos.MySegmentDTO{Name: segmentName})
	}

	ctx.JSON(http.StatusOK, gin.H{"mySegments": mySegments})
	ctx.Set(caching.SurrogateContextKey, caching.MakeSurrogateForMySegments(mySegments))
}

// requestLogContext identifies the registered route and resolved cell in error logs.
func requestLogContext(ctx *gin.Context) string {
	return fmt.Sprintf("(route %s, cell %s)", ctx.FullPath(), middleware.ResolvedCellReference(ctx))
}

// fetchRulesSince returns the changes after the given cursors. upstream reports that the cell upstream
// served them, so the caller must not cache the response.
func (c *SdkServerController) fetchRulesSince(since int64, rbsince int64, sets []string) (rules *dtos.RuleChangesDTO, upstream bool, err error) {
	if c.overlay != nil {
		overridden, err := c.fetchOverriddenRules(since, rbsince, sets)
		return overridden, false, err
	}

	splits, err := c.proxySplitStorage.ChangesSince(since, sets)
	rbs, rbsErr := c.proxyRBSegmentStorage.ChangesSince(rbsince)
	if err != nil && !errors.Is(err, storage.ErrSinceParamTooOld) {
		return nil, false, fmt.Errorf("unexpected error fetching feature flag changes from storage: %w", err)
	}

	if rbsErr != nil && !errors.Is(rbsErr, storage.ErrSinceParamTooOld) {
		return nil, false, fmt.Errorf("unexpected error fetching rule-based segments changes from storage: %w", rbsErr)
	}

	if c.localWhenSinceTooOld && (errors.Is(err, storage.ErrSinceParamTooOld) || errors.Is(rbsErr, storage.ErrSinceParamTooOld)) {
		if errors.Is(err, storage.ErrSinceParamTooOld) {
			splits, err = c.fullSplitChanges(since, sets)
			if err != nil {
				return nil, false, err
			}
		}
		if errors.Is(rbsErr, storage.ErrSinceParamTooOld) {
			rbs, rbsErr = c.fullRuleBasedChanges(rbsince)
			if rbsErr != nil {
				return nil, false, rbsErr
			}
		}
	}

	if err == nil && rbsErr == nil {
		return &dtos.RuleChangesDTO{
			FeatureFlags: dtos.FeatureFlagsDTO{
				Splits: splits.Splits,
				Till:   splits.Till,
				Since:  splits.Since,
			},
			RuleBasedSegments: *rbs,
		}, false, nil
	}

	// A since older than the cached window goes to the cell upstream, also under a
	// generation pin. The caller keeps that response out of the cache.
	fetchOptions := service.MakeFlagRequestParams().WithSpecVersion(common.StringRef(c.specVersion)).WithChangeNumber(since).WithChangeNumberRB(rbsince).WithFlagSetsFilter(strings.Join(sets, ","))
	ruleChanges, err := c.fetcher.Fetch(fetchOptions)
	if err != nil {
		return nil, true, err
	}
	return &dtos.RuleChangesDTO{
		FeatureFlags: dtos.FeatureFlagsDTO{
			Splits: ruleChanges.FeatureFlags(),
			Till:   ruleChanges.FFTill(),
			Since:  ruleChanges.FFSince(),
		},
		RuleBasedSegments: dtos.RuleBasedSegmentsDTO{
			RuleBasedSegments: ruleChanges.RuleBasedSegments(),
			Till:              ruleChanges.RBTill(),
			Since:             ruleChanges.RBSince(),
		},
	}, true, nil
}

// fetchOverriddenRules builds a response for a proxy running with an overrides file.
// Feature flags follow the startup stamp. Rule-based segments are not overridden and keep their own window.
func (c *SdkServerController) fetchOverriddenRules(since int64, rbsince int64, sets []string) (*dtos.RuleChangesDTO, error) {
	flags := dtos.FeatureFlagsDTO{Splits: []dtos.SplitDTO{}, Since: since, Till: since}
	if since < c.overlayStamp {
		full, err := c.proxySplitStorage.ChangesSince(-1, sets)
		if err != nil {
			return nil, fmt.Errorf("error fetching feature flags from storage: %w", err)
		}
		flags.Splits = make([]dtos.SplitDTO, len(full.Splits))
		for i := range full.Splits {
			flags.Splits[i] = c.overlay.Apply(full.Splits[i])
		}
		flags.Till = c.overlayStamp
	}

	rbs, err := c.proxyRBSegmentStorage.ChangesSince(rbsince)
	if errors.Is(err, storage.ErrSinceParamTooOld) {
		rbs, err = c.fullRuleBasedChanges(rbsince)
	}
	if err != nil {
		return nil, fmt.Errorf("unexpected error fetching rule-based segments changes from storage: %w", err)
	}
	return &dtos.RuleChangesDTO{FeatureFlags: flags, RuleBasedSegments: *rbs}, nil
}

type changeNumberReader interface {
	ChangeNumber() (int64, error)
}

// fullSplitChanges returns every stored flag matching sets. Till is the storage change number so it never drops below since.
func (c *SdkServerController) fullSplitChanges(since int64, sets []string) (*dtos.SplitChangesDTO, error) {
	reader, ok := c.proxySplitStorage.(changeNumberReader)
	if !ok {
		return nil, fmt.Errorf("split storage cannot report its change number")
	}
	cn, err := reader.ChangeNumber()
	if err != nil {
		return nil, fmt.Errorf("error fetching feature flag change number: %w", err)
	}
	full, err := c.proxySplitStorage.ChangesSince(-1, sets)
	if err != nil {
		return nil, fmt.Errorf("error fetching feature flags from storage: %w", err)
	}
	return &dtos.SplitChangesDTO{Since: since, Till: cn, Splits: full.Splits}, nil
}

func (c *SdkServerController) fullRuleBasedChanges(since int64) (*dtos.RuleBasedSegmentsDTO, error) {
	full, err := c.proxyRBSegmentStorage.ChangesSince(-1)
	if err != nil {
		return nil, fmt.Errorf("error fetching rule-based segments from storage: %w", err)
	}
	return &dtos.RuleBasedSegmentsDTO{Since: since, Till: full.Till, RuleBasedSegments: full.RuleBasedSegments}, nil
}

func (c *SdkServerController) shouldOverrideSplitCondition(split *dtos.SplitDTO, version string) bool {
	for _, condition := range split.Conditions {
		for _, matcher := range condition.MatcherGroup.Matchers {
			if c.versionFilter.ShouldFilter(matcher.MatcherType, version) {
				return true
			}
		}
	}
	return false
}

func (c *SdkServerController) patchUnsupportedMatchers(splits []dtos.SplitDTO, version string) []dtos.SplitDTO {
	for si := range splits {
		if c.shouldOverrideSplitCondition(&splits[si], version) {
			splits[si].Conditions = validator.MakeUnsupportedMatcherConditionReplacement()
		}
	}
	return splits
}
