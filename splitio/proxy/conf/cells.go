package conf

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/splitio/go-split-commons/v10/service/api/specs"
	commonconf "github.com/splitio/split-synchronizer/v5/splitio/common/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/storage/persistent"
)

// LegacyCellReference is reserved for the canonical single-environment adapter.
const LegacyCellReference = "legacy"

const (
	maximumCellCount                    = 5
	maximumDownstreamCredentialBindings = 1024
	maximumFlagSetEntries               = 1024
	maximumDownloadHosts                = 16
	maximumByteSetting                  = int64(1 << 40)
)

var cellReferencePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// placeholderUpstreamSDKKey is the documentation placeholder that must never reach a cell.
const placeholderUpstreamSDKKey = "SDK_API_KEY"

// hasInvisibleRune reports control or format characters, including NUL, embedded newlines and zero-width marks.
func hasInvisibleRune(value string) bool {
	for _, r := range value {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return true
		}
	}
	return false
}

func validCredentialValue(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if unicode.IsSpace(r) {
			return false
		}
	}
	return !hasInvisibleRune(value)
}

// ValidCredential reports whether a downstream credential is non-empty and free of whitespace and invisible runes,
// so that it can be presented as a Bearer token.
func ValidCredential(credential string) bool {
	return validCredentialValue(credential)
}

// ValidCellReference reports whether the reference has the opaque, filesystem-safe cell reference shape.
func ValidCellReference(reference string) bool {
	return cellReferencePattern.MatchString(reference)
}

// IsReservedCellReference reports whether the reference collides, ignoring case, with the legacy adapter cell.
func IsReservedCellReference(reference string) bool {
	return strings.EqualFold(reference, LegacyCellReference)
}

// ValidateMultiEnvironment validates the complete startup configuration before runtime construction.
// On success it also normalises the config: CLI JSON moves into the structured cells and credentials
// fields (the JSON fields are cleared), and each cell gets its default flag spec version and flag sets.
func ValidateMultiEnvironment(config *Main) error {
	if config == nil || !config.MultiEnvironment.Enabled {
		return validateMultiEnvironment(config)
	}

	candidate := *config
	candidate.MultiEnvironment = cloneMultiEnvironmentForValidation(config.MultiEnvironment)
	if err := validateMultiEnvironment(&candidate); err != nil {
		return err
	}
	config.MultiEnvironment = candidate.MultiEnvironment
	return nil
}

func cloneMultiEnvironmentForValidation(multi MultiEnvironment) MultiEnvironment {
	cloned := multi
	if multi.Cells != nil {
		cloned.Cells = append([]CellConfig{}, multi.Cells...)
		for i := range cloned.Cells {
			if multi.Cells[i].FlagSetsFilter != nil {
				cloned.Cells[i].FlagSetsFilter = append([]string{}, multi.Cells[i].FlagSetsFilter...)
			}
			if multi.Cells[i].DownloadHosts != nil {
				cloned.Cells[i].DownloadHosts = append([]string{}, multi.Cells[i].DownloadHosts...)
			}
			if multi.Cells[i].Redis != nil {
				cloned.Cells[i].Redis = append(json.RawMessage{}, multi.Cells[i].Redis...)
			}
		}
	}
	if multi.Credentials != nil {
		cloned.Credentials = append([]CredentialBinding{}, multi.Credentials...)
		for i := range cloned.Credentials {
			if multi.Credentials[i].Scopes != nil {
				cloned.Credentials[i].Scopes = append([]string{}, multi.Credentials[i].Scopes...)
			}
		}
	}
	return cloned
}

func normalizeMultiEnvironmentJSON(multi *MultiEnvironment) error {
	if multi.CellsJSON != "" {
		if len(multi.Cells) > 0 {
			return errors.New("multi-environment cells: exactly one of structured cells or CLI JSON may be supplied")
		}
		var cells []CellConfig
		if err := decodeStrictJSON(multi.CellsJSON, &cells); err != nil {
			return errors.New("multi-environment cells CLI JSON is invalid")
		}
		multi.Cells = cells
		multi.CellsJSON = ""
	}
	if multi.CredentialsJSON != "" {
		if len(multi.Credentials) > 0 {
			return errors.New("multi-environment credentials: exactly one of structured credentials or CLI JSON may be supplied")
		}
		var credentials []CredentialBinding
		if err := decodeStrictJSON(multi.CredentialsJSON, &credentials); err != nil {
			return errors.New("multi-environment credentials CLI JSON is invalid")
		}
		multi.Credentials = credentials
		multi.CredentialsJSON = ""
	}
	return nil
}

func validateMultiEnvironment(config *Main) error {
	if config == nil {
		return errors.New("multi-environment configuration is required")
	}
	if !config.MultiEnvironment.Enabled {
		return nil
	}
	if strings.TrimSpace(config.Admin.Username) == "" || strings.TrimSpace(config.Admin.Password) == "" {
		return errors.New("multi-environment mode requires both admin username and password")
	}
	if config.Initialization.OverridesFile != "" {
		return errors.New("multi-environment mode is incompatible with treatment overrides")
	}
	if config.Initialization.Snapshot != "" {
		return errors.New("multi-environment mode does not accept initialization.snapshot; configure each cell's snapshotPath")
	}
	if config.Storage.Redis.Enabled {
		return errors.New("multi-environment mode and legacy Redis state are mutually exclusive")
	}

	multi := &config.MultiEnvironment
	if err := normalizeMultiEnvironmentJSON(multi); err != nil {
		return err
	}
	if len(multi.Cells) > maximumCellCount {
		return fmt.Errorf("multi-environment mode accepts at most %d cells", maximumCellCount)
	}
	if len(multi.Cells) == 0 {
		return errors.New("multi-environment mode requires at least one cell")
	}
	cells := make(map[string]struct{}, len(multi.Cells))
	environmentIDs := make(map[string]struct{}, len(multi.Cells))
	upstreamKeys := make(map[string]struct{}, len(multi.Cells))
	paths := make(map[string]string, 2*len(multi.Cells))
	for i := range multi.Cells {
		cell := &multi.Cells[i]
		if len(cell.DownloadHosts) > maximumDownloadHosts {
			return fmt.Errorf("multi-environment cell %d accepts at most %d download hosts", i, maximumDownloadHosts)
		}
		if strings.TrimSpace(cell.Reference) == "" {
			return fmt.Errorf("multi-environment cell %d has an empty reference", i)
		}
		if cell.Reference != strings.TrimSpace(cell.Reference) {
			return fmt.Errorf("multi-environment cell %d reference has ambiguous surrounding whitespace", i)
		}
		if !ValidCellReference(cell.Reference) {
			return fmt.Errorf("multi-environment cell %d reference must match %s", i, cellReferencePattern.String())
		}
		if IsReservedCellReference(cell.Reference) {
			return fmt.Errorf("multi-environment cell %d reference is reserved", i)
		}
		if _, exists := cells[cell.Reference]; exists {
			return fmt.Errorf("multi-environment duplicate cell reference %q", cell.Reference)
		}
		cells[cell.Reference] = struct{}{}
		if cell.Redis != nil {
			return fmt.Errorf("multi-environment cell %q contains reserved per-cell Redis configuration", cell.Reference)
		}
		if cell.EnvironmentID != strings.TrimSpace(cell.EnvironmentID) {
			return fmt.Errorf("multi-environment cell %q environment ID has ambiguous surrounding whitespace", cell.Reference)
		}
		if cell.EnvironmentID == "" {
			return fmt.Errorf("multi-environment cell %q requires an environment ID", cell.Reference)
		}
		if _, exists := environmentIDs[cell.EnvironmentID]; exists {
			return fmt.Errorf("multi-environment cell %q duplicates another cell's environment ID", cell.Reference)
		}
		environmentIDs[cell.EnvironmentID] = struct{}{}
		if cell.FlagSpecVersion == "" {
			if specs.Match(config.FlagSpecVersion) == nil {
				return fmt.Errorf("multi-environment ROOT flagSpecVersion is invalid: %q", config.FlagSpecVersion)
			}
			cell.FlagSpecVersion = config.FlagSpecVersion
		}
		if specs.Match(cell.FlagSpecVersion) == nil {
			return fmt.Errorf("multi-environment cell %q has unsupported flagSpecVersion", cell.Reference)
		}
		if cell.FlagSetsFilter == nil {
			cell.FlagSetsFilter = append([]string(nil), config.FlagSetsFilter...)
		}
		if len(cell.FlagSetsFilter) > maximumFlagSetEntries {
			return fmt.Errorf("multi-environment cell %q accepts at most %d flag-set entries", cell.Reference, maximumFlagSetEntries)
		}
		sanitizedSets, err := commonconf.ValidateFlagsets(cell.FlagSetsFilter)
		if err != nil {
			return fmt.Errorf("multi-environment cell %q has invalid flagSetsFilter", cell.Reference)
		}
		cell.FlagSetsFilter = sanitizedSets
		if cell.UpstreamAPIKey == "" {
			if !config.Offline || cell.SnapshotPath == "" {
				return fmt.Errorf("multi-environment cell %q requires an upstream API key unless it is a fully configured offline snapshot cell with snapshotPath", cell.Reference)
			}
		} else {
			if strings.EqualFold(cell.UpstreamAPIKey, placeholderUpstreamSDKKey) {
				return fmt.Errorf("multi-environment cell %q has a placeholder upstream API key", cell.Reference)
			}
			if !validCredentialValue(cell.UpstreamAPIKey) {
				return fmt.Errorf("multi-environment cell %q upstream API key contains whitespace or invisible characters", cell.Reference)
			}
			if _, exists := upstreamKeys[cell.UpstreamAPIKey]; exists {
				return fmt.Errorf("multi-environment cell %q duplicates another cell's upstream API key", cell.Reference)
			}
			upstreamKeys[cell.UpstreamAPIKey] = struct{}{}
		}
		if cell.BoltPath == "" {
			return fmt.Errorf("multi-environment cell %q requires a boltPath", cell.Reference)
		}
		if cell.BoltPath != strings.TrimSpace(cell.BoltPath) || cell.SnapshotPath != strings.TrimSpace(cell.SnapshotPath) {
			return fmt.Errorf("multi-environment cell %q database path has ambiguous surrounding whitespace", cell.Reference)
		}
		if config.Offline && cell.SnapshotPath == "" {
			return fmt.Errorf("multi-environment offline cell %q requires a snapshotPath", cell.Reference)
		}
		paths[cell.Reference+" bolt path"] = cell.BoltPath
		if cell.SnapshotPath != "" {
			paths[cell.Reference+" snapshot path"] = cell.SnapshotPath
		}
	}
	if err := persistent.ValidateUniqueCellPaths(paths); err != nil {
		return fmt.Errorf("multi-environment database paths: %w", err)
	}

	if len(multi.Credentials) == 0 {
		return errors.New("multi-environment mode requires at least one credential")
	}
	if len(multi.Credentials)+len(config.Server.ClientApikeys) > maximumDownstreamCredentialBindings {
		return fmt.Errorf("multi-environment mode accepts at most %d downstream credential bindings per process, including legacy client API keys", maximumDownstreamCredentialBindings)
	}
	credentials := make(map[string]struct{}, len(multi.Credentials))
	validScopes := make(map[string]struct{})
	for _, scope := range ValidRouteScopes() {
		validScopes[scope] = struct{}{}
	}
	for i := range multi.Credentials {
		binding := &multi.Credentials[i]
		if binding.Credential == "" {
			return fmt.Errorf("multi-environment credential %d: credential is required", i)
		}
		if !ValidCredential(binding.Credential) {
			return fmt.Errorf("multi-environment credential %d contains whitespace or invisible characters", i)
		}
		if strings.EqualFold(binding.Credential, placeholderUpstreamSDKKey) {
			return fmt.Errorf("multi-environment credential %d is a placeholder", i)
		}
		if binding.Credential == config.Apikey {
			return fmt.Errorf("multi-environment credential %d must not reuse the upstream API key", i)
		}
		for _, legacy := range config.Server.ClientApikeys {
			if binding.Credential == legacy {
				return fmt.Errorf("multi-environment credential %d must not reuse a legacy client API key", i)
			}
		}
		if _, isUpstream := upstreamKeys[binding.Credential]; isUpstream {
			return fmt.Errorf("multi-environment credential %d must not reuse an upstream API key", i)
		}
		if _, exists := credentials[binding.Credential]; exists {
			return fmt.Errorf("multi-environment duplicate credential at binding %d", i)
		}
		credentials[binding.Credential] = struct{}{}
		if binding.CellReference == "" {
			return fmt.Errorf("multi-environment credential %d: cell reference is required", i)
		}
		if _, exists := cells[binding.CellReference]; !exists {
			return fmt.Errorf("multi-environment credential %d names an unknown cell reference", i)
		}
		if len(binding.Scopes) == 0 {
			return fmt.Errorf("multi-environment credential %d requires at least one scope", i)
		}
		scopes := make(map[string]struct{}, len(binding.Scopes))
		for _, scope := range binding.Scopes {
			if _, exists := validScopes[scope]; !exists {
				return fmt.Errorf("multi-environment credential %d has unknown scope", i)
			}
			if _, exists := scopes[scope]; exists {
				return fmt.Errorf("multi-environment credential %d has duplicate scope %q", i, scope)
			}
			scopes[scope] = struct{}{}
		}
	}

	maxInt := int64(^uint(0) >> 1)
	if config.Initialization.TimeoutMs <= 0 {
		return errors.New("initialization.timeoutMS must be positive")
	}
	if config.Initialization.TimeoutMs > int64(math.MaxInt64)/int64(time.Millisecond) {
		return errors.New("initialization.timeoutMS exceeds the duration range")
	}
	if config.Sync.Advanced.HTTPTimeoutMs < 1000 {
		return errors.New("sync.advanced.httpTimeoutMs must be at least 1000 because the HTTP client timeout has whole-second resolution")
	}
	if config.Sync.Advanced.HTTPTimeoutMs > int64(math.MaxInt64)/int64(time.Millisecond) || config.Sync.Advanced.HTTPTimeoutMs/1000 > maxInt {
		return errors.New("sync.advanced.httpTimeoutMs exceeds the platform or duration range")
	}
	resources := &multi.Resources
	if resources.FetchPermits <= 0 {
		return errors.New("multi-environment resources.fetchPermits must be positive")
	}
	if resources.FetchPermits > maxInt {
		return errors.New("multi-environment resources.fetchPermits exceeds the platform int range")
	}
	bufferTotal := int64(0)
	for _, buffer := range []struct {
		name  string
		value int64
	}{
		{name: "impressions", value: config.Sync.Advanced.ImpressionsBuffer},
		{name: "events", value: config.Sync.Advanced.EventsBuffer},
		{name: "telemetry", value: config.Sync.Advanced.TelemetryBuffer},
	} {
		if buffer.value < 0 {
			return fmt.Errorf("sync.advanced.%s buffer must not be negative", buffer.name)
		}
		if buffer.value > maxInt {
			return fmt.Errorf("sync.advanced.%s buffer exceeds the platform int range", buffer.name)
		}
		if buffer.value > maxInt-bufferTotal {
			return errors.New("sync.advanced buffer sizes exceed the platform int range")
		}
		bufferTotal += buffer.value
	}
	if resources.MaxJitterMs < 0 {
		return errors.New("multi-environment resources.maxJitterMs must not be negative")
	}
	if resources.MaxJitterMs > int64(math.MaxInt64)/int64(time.Millisecond) {
		return errors.New("multi-environment resources.maxJitterMs exceeds the duration range")
	}
	if resources.MaxProcessBytes <= 0 {
		return errors.New("multi-environment resources.maxProcessBytes must be positive")
	}
	if resources.MaxProcessBytes > maximumByteSetting {
		return errors.New("multi-environment resources.maxProcessBytes must not exceed 1 TiB")
	}
	if resources.MaxProcessBytes > maxInt {
		return errors.New("multi-environment resources.maxProcessBytes exceeds the platform int range")
	}
	if resources.MaxCellBytes <= 0 {
		return errors.New("multi-environment resources.maxCellBytes must be positive")
	}
	if resources.MaxCellBytes > maximumByteSetting {
		return errors.New("multi-environment resources.maxCellBytes must not exceed 1 TiB")
	}
	if resources.MaxCellBytes > maxInt {
		return errors.New("multi-environment resources.maxCellBytes exceeds the platform int range")
	}
	if resources.MaxCellBytes > resources.MaxProcessBytes {
		return errors.New("multi-environment resources.maxCellBytes must not exceed maxProcessBytes")
	}
	return nil
}

// decodeStrictJSON rejects unknown fields and trailing data so a mistyped key cannot be silently ignored.
func decodeStrictJSON(raw string, target interface{}) error {
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return errors.New("unexpected trailing data")
	}
	return nil
}

// ValidateMultiEnvironment applies the package-level multi-environment validation and normalization.
func (m *Main) ValidateMultiEnvironment() error {
	return ValidateMultiEnvironment(m)
}
