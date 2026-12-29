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
	cells, upstreamKeys, err := validateCells(config)
	if err != nil {
		return err
	}
	if err := validateCredentials(config, cells, upstreamKeys); err != nil {
		return err
	}
	return validateResources(config)
}

// cellSeen tracks the values that must be unique across cells.
type cellSeen struct {
	references     map[string]struct{}
	environmentIDs map[string]struct{}
	upstreamKeys   map[string]struct{}
	paths          map[string]string
}

// validateCells validates each cell in order and returns the cell references and upstream API keys
// that validateCredentials needs.
func validateCells(config *Main) (cells, upstreamKeys map[string]struct{}, err error) {
	multi := &config.MultiEnvironment
	seen := &cellSeen{
		references:     make(map[string]struct{}, len(multi.Cells)),
		environmentIDs: make(map[string]struct{}, len(multi.Cells)),
		upstreamKeys:   make(map[string]struct{}, len(multi.Cells)),
		paths:          make(map[string]string, 2*len(multi.Cells)),
	}
	for i := range multi.Cells {
		if err := validateCell(config, i, &multi.Cells[i], seen); err != nil {
			return nil, nil, err
		}
	}
	if err := persistent.ValidateUniqueCellPaths(seen.paths); err != nil {
		return nil, nil, fmt.Errorf("multi-environment database paths: %w", err)
	}
	return seen.references, seen.upstreamKeys, nil
}

// validateCell validates one cell and fills in its defaults. Checks run in the order listed here.
func validateCell(config *Main, i int, cell *CellConfig, seen *cellSeen) error {
	if len(cell.DownloadHosts) > maximumDownloadHosts {
		return fmt.Errorf("multi-environment cell %d accepts at most %d download hosts", i, maximumDownloadHosts)
	}
	if err := validateCellReference(i, cell, seen.references); err != nil {
		return err
	}
	if cell.Redis != nil {
		return fmt.Errorf("multi-environment cell %q contains reserved per-cell Redis configuration", cell.Reference)
	}
	if err := validateCellEnvironmentID(cell, seen.environmentIDs); err != nil {
		return err
	}
	if err := validateCellFlagSpecVersion(config, cell); err != nil {
		return err
	}
	if err := validateCellFlagSets(config, cell); err != nil {
		return err
	}
	if err := validateCellUpstreamKey(config, cell, seen.upstreamKeys); err != nil {
		return err
	}
	return validateCellPaths(config, cell, seen.paths)
}

// validateCellReference checks the cell reference shape and uniqueness, then records it in references.
func validateCellReference(i int, cell *CellConfig, references map[string]struct{}) error {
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
	if _, exists := references[cell.Reference]; exists {
		return fmt.Errorf("multi-environment duplicate cell reference %q", cell.Reference)
	}
	references[cell.Reference] = struct{}{}
	return nil
}

// validateCellEnvironmentID checks that the cell has a unique, trimmed environment ID.
func validateCellEnvironmentID(cell *CellConfig, environmentIDs map[string]struct{}) error {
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
	return nil
}

// validateCellFlagSpecVersion defaults the cell flag spec version to the root one and checks it is supported.
func validateCellFlagSpecVersion(config *Main, cell *CellConfig) error {
	if cell.FlagSpecVersion == "" {
		if specs.Match(config.FlagSpecVersion) == nil {
			return fmt.Errorf("multi-environment ROOT flagSpecVersion is invalid: %q", config.FlagSpecVersion)
		}
		cell.FlagSpecVersion = config.FlagSpecVersion
	}
	if specs.Match(cell.FlagSpecVersion) == nil {
		return fmt.Errorf("multi-environment cell %q has unsupported flagSpecVersion", cell.Reference)
	}
	return nil
}

// validateCellFlagSets defaults the cell flag sets to the root ones and replaces them with the sanitized list.
func validateCellFlagSets(config *Main, cell *CellConfig) error {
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
	return nil
}

// validateCellUpstreamKey checks the cell upstream API key, if it has one, and records it in upstreamKeys.
func validateCellUpstreamKey(config *Main, cell *CellConfig, upstreamKeys map[string]struct{}) error {
	if cell.UpstreamAPIKey == "" {
		if !config.Offline || cell.SnapshotPath == "" {
			return fmt.Errorf("multi-environment cell %q requires an upstream API key unless it is a fully configured offline snapshot cell with snapshotPath", cell.Reference)
		}
		return nil
	}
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
	return nil
}

// validateCellPaths checks the cell database paths and records them in paths for the cross-cell uniqueness check.
func validateCellPaths(config *Main, cell *CellConfig, paths map[string]string) error {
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
	return nil
}

func validateCredentials(config *Main, cells, upstreamKeys map[string]struct{}) error {
	multi := &config.MultiEnvironment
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
		if err := validateCredentialSecret(config, i, binding.Credential, upstreamKeys, credentials); err != nil {
			return err
		}
		credentials[binding.Credential] = struct{}{}
		if err := validateCredentialCell(i, binding.CellReference, cells); err != nil {
			return err
		}
		if err := validateCredentialScopes(i, binding.Scopes, validScopes); err != nil {
			return err
		}
	}
	return nil
}

// validateCredentialSecret checks a downstream credential value against the upstream keys, legacy keys and other bindings.
func validateCredentialSecret(config *Main, i int, credential string, upstreamKeys, credentials map[string]struct{}) error {
	if credential == "" {
		return fmt.Errorf("multi-environment credential %d: credential is required", i)
	}
	if !ValidCredential(credential) {
		return fmt.Errorf("multi-environment credential %d contains whitespace or invisible characters", i)
	}
	if strings.EqualFold(credential, placeholderUpstreamSDKKey) {
		return fmt.Errorf("multi-environment credential %d is a placeholder", i)
	}
	if credential == config.Apikey {
		return fmt.Errorf("multi-environment credential %d must not reuse the upstream API key", i)
	}
	for _, legacy := range config.Server.ClientApikeys {
		if credential == legacy {
			return fmt.Errorf("multi-environment credential %d must not reuse a legacy client API key", i)
		}
	}
	if _, isUpstream := upstreamKeys[credential]; isUpstream {
		return fmt.Errorf("multi-environment credential %d must not reuse an upstream API key", i)
	}
	if _, exists := credentials[credential]; exists {
		return fmt.Errorf("multi-environment duplicate credential at binding %d", i)
	}
	return nil
}

// validateCredentialCell checks that the binding names a known cell.
func validateCredentialCell(i int, cellReference string, cells map[string]struct{}) error {
	if cellReference == "" {
		return fmt.Errorf("multi-environment credential %d: cell reference is required", i)
	}
	if _, exists := cells[cellReference]; !exists {
		return fmt.Errorf("multi-environment credential %d names an unknown cell reference", i)
	}
	return nil
}

// validateCredentialScopes checks that the binding has at least one scope, and that every scope is known and unique.
func validateCredentialScopes(i int, scopes []string, validScopes map[string]struct{}) error {
	if len(scopes) == 0 {
		return fmt.Errorf("multi-environment credential %d requires at least one scope", i)
	}
	seen := make(map[string]struct{}, len(scopes))
	for _, scope := range scopes {
		if _, exists := validScopes[scope]; !exists {
			return fmt.Errorf("multi-environment credential %d has unknown scope", i)
		}
		if _, exists := seen[scope]; exists {
			return fmt.Errorf("multi-environment credential %d has duplicate scope %q", i, scope)
		}
		seen[scope] = struct{}{}
	}
	return nil
}

func validateResources(config *Main) error {
	if err := validateTimeouts(config); err != nil {
		return err
	}
	multi := &config.MultiEnvironment
	maxInt := int64(^uint(0) >> 1)
	resources := &multi.Resources
	if resources.FetchPermits <= 0 {
		return errors.New("multi-environment resources.fetchPermits must be positive")
	}
	if resources.FetchPermits > maxInt {
		return errors.New("multi-environment resources.fetchPermits exceeds the platform int range")
	}
	if err := validateBufferSizes(config); err != nil {
		return err
	}
	if resources.MaxJitterMs < 0 {
		return errors.New("multi-environment resources.maxJitterMs must not be negative")
	}
	if resources.MaxJitterMs > int64(math.MaxInt64)/int64(time.Millisecond) {
		return errors.New("multi-environment resources.maxJitterMs exceeds the duration range")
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
	return nil
}

// validateTimeouts checks the initialization and HTTP client timeouts.
func validateTimeouts(config *Main) error {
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
	return nil
}

// validateBufferSizes checks the impression, event and telemetry buffers, and that their sum fits the platform int range.
func validateBufferSizes(config *Main) error {
	maxInt := int64(^uint(0) >> 1)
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
