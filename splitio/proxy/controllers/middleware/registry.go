package middleware

import (
	"errors"

	proxyconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
)

// LegacyCellReference is the explicit single cell used by the legacy flat-key adapter.
const LegacyCellReference = proxyconf.LegacyCellReference

// Credential registry failures do not include credential material.
var (
	ErrUnknownCredential   = errors.New("unknown credential")
	ErrForbiddenScope      = errors.New("credential scope is forbidden")
	ErrDuplicateCredential = errors.New("duplicate credential binding")
	ErrInvalidCredential   = errors.New("credential is empty or contains whitespace or invisible characters")
	ErrInvalidBinding      = errors.New("credential binding has an invalid cell reference or route scopes")
)

// CredentialResolution is an immutable cell and route-scope binding.
type CredentialResolution struct {
	CellReference string
	Legacy        bool
	scopes        []string
}

// Scopes returns a copy of the resolved route scopes.
func (r CredentialResolution) Scopes() []string {
	return append([]string(nil), r.scopes...)
}

// HasScope reports whether the binding grants the requested route scope.
func (r CredentialResolution) HasScope(scope string) bool {
	for _, candidate := range r.scopes {
		if candidate == scope {
			return true
		}
	}
	return false
}

// CredentialRegistry is an immutable startup snapshot. Rotation occurs by constructing a new registry on restart.
type CredentialRegistry struct {
	bindings map[string]CredentialResolution
}

// RouteScopes returns every scope retained by legacy flat API keys.
func RouteScopes() []string {
	return proxyconf.ValidRouteScopes()
}

// NewCredentialRegistry validates and captures bindings for multi-environment routing.
// Legacy startup does not use this registry: NewAPIKeyValidator retains the legacy flat-key behavior.
// The legacyCredentials argument is used only for collision checks when constructing this strict registry.
// Callers must build it from configuration that already passed proxyconf.ValidateMultiEnvironment,
// which also verifies that cells exist and that no credential reuses a cell upstream key or a legacy client key.
func NewCredentialRegistry(bindings []proxyconf.CredentialBinding, legacyCredentials []string) (*CredentialRegistry, error) {
	registry := &CredentialRegistry{bindings: make(map[string]CredentialResolution, len(bindings)+len(legacyCredentials))}
	add := func(credential string, resolution CredentialResolution) error {
		if !proxyconf.ValidCredential(credential) {
			return ErrInvalidCredential
		}
		if _, exists := registry.bindings[credential]; exists {
			return ErrDuplicateCredential
		}
		resolution.scopes = append([]string(nil), resolution.scopes...)
		registry.bindings[credential] = resolution
		return nil
	}

	validScopes := make(map[string]struct{}, len(proxyconf.ValidRouteScopes()))
	for _, scope := range proxyconf.ValidRouteScopes() {
		validScopes[scope] = struct{}{}
	}
	for _, binding := range bindings {
		if !proxyconf.ValidCellReference(binding.CellReference) || proxyconf.IsReservedCellReference(binding.CellReference) || len(binding.Scopes) == 0 {
			return nil, ErrInvalidBinding
		}
		scopes := make(map[string]struct{}, len(binding.Scopes))
		for _, scope := range binding.Scopes {
			if _, valid := validScopes[scope]; !valid {
				return nil, ErrInvalidBinding
			}
			if _, duplicate := scopes[scope]; duplicate {
				return nil, ErrInvalidBinding
			}
			scopes[scope] = struct{}{}
		}
		if err := add(binding.Credential, CredentialResolution{
			CellReference: binding.CellReference,
			scopes:        binding.Scopes,
		}); err != nil {
			return nil, err
		}
	}
	for _, credential := range legacyCredentials {
		if err := add(credential, CredentialResolution{
			CellReference: LegacyCellReference,
			Legacy:        true,
			scopes:        RouteScopes(),
		}); err != nil {
			return nil, err
		}
	}
	return registry, nil
}

// Resolve returns the immutable binding for a credential without authorizing any route. Request paths must use Authorize.
func (r *CredentialRegistry) Resolve(credential string) (CredentialResolution, error) {
	if r == nil {
		return CredentialResolution{}, ErrUnknownCredential
	}
	resolution, ok := r.bindings[credential]
	if !ok {
		return CredentialResolution{}, ErrUnknownCredential
	}
	resolution.scopes = resolution.Scopes()
	return resolution, nil
}

// Authorize returns the binding for a credential only when it grants the requested route scope.
func (r *CredentialRegistry) Authorize(credential, scope string) (CredentialResolution, error) {
	if r == nil {
		return CredentialResolution{}, ErrUnknownCredential
	}
	// Check the internal binding first so denied and unknown requests never copy scopes.
	resolution, ok := r.bindings[credential]
	if !ok {
		return CredentialResolution{}, ErrUnknownCredential
	}
	if !resolution.HasScope(scope) {
		return CredentialResolution{}, ErrForbiddenScope
	}
	resolution.scopes = resolution.Scopes()
	return resolution, nil
}
