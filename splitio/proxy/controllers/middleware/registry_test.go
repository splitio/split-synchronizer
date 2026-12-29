package middleware

import (
	"errors"
	"strings"
	"testing"

	proxyconf "github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
)

func TestCredentialRegistryRejectsAmbiguousWhitespace(t *testing.T) {
	for _, tc := range []struct {
		name       string
		bindings   []proxyconf.CredentialBinding
		legacy     []string
		credential string
	}{
		{name: "padded binding", bindings: []proxyconf.CredentialBinding{{Credential: " padded-secret ", CellReference: "cell-a", Scopes: []string{proxyconf.ScopeSDK}}}, credential: "padded-secret"},
		{name: "whitespace binding", bindings: []proxyconf.CredentialBinding{{Credential: "\t ", CellReference: "cell-a", Scopes: []string{proxyconf.ScopeSDK}}}, credential: "\t "},
		{name: "padded legacy", legacy: []string{" padded-secret "}, credential: "padded-secret"},
		{name: "whitespace legacy", legacy: []string{"\t "}, credential: "\t "},
		{name: "inner space binding", bindings: []proxyconf.CredentialBinding{{Credential: "team key", CellReference: "cell-a", Scopes: []string{proxyconf.ScopeSDK}}}, credential: "team key"},
		{name: "inner space legacy", legacy: []string{"team key"}, credential: "team key"},
		{name: "zero-width binding", bindings: []proxyconf.CredentialBinding{{Credential: "abc\u200b", CellReference: "cell-a", Scopes: []string{proxyconf.ScopeSDK}}}, credential: "abc\u200b"},
		{name: "zero-width legacy", legacy: []string{"abc\u200b"}, credential: "abc\u200b"},
		{name: "nul binding", bindings: []proxyconf.CredentialBinding{{Credential: "a\x00b", CellReference: "cell-a", Scopes: []string{proxyconf.ScopeSDK}}}, credential: "a\x00b"},
		{name: "nul legacy", legacy: []string{"a\x00b"}, credential: "a\x00b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewCredentialRegistry(tc.bindings, tc.legacy)
			if !errors.Is(err, ErrInvalidCredential) {
				t.Fatalf("credential validation error = %v, want ErrInvalidCredential", err)
			}
			if strings.Contains(err.Error(), tc.credential) {
				t.Fatal("credential validation error exposed credential material")
			}
		})
	}
}

func TestCredentialRegistryRejectsInvalidBindings(t *testing.T) {
	for _, tc := range []struct {
		name    string
		binding proxyconf.CredentialBinding
	}{
		{name: "missing reference", binding: proxyconf.CredentialBinding{Credential: "secret", Scopes: []string{proxyconf.ScopeSDK}}},
		{name: "reserved legacy reference", binding: proxyconf.CredentialBinding{Credential: "secret", CellReference: proxyconf.LegacyCellReference, Scopes: []string{proxyconf.ScopeSDK}}},
		{name: "uppercase reserved spelling rejected by lowercase pattern", binding: proxyconf.CredentialBinding{Credential: "secret", CellReference: "LEGACY", Scopes: []string{proxyconf.ScopeSDK}}},
		{name: "malformed reference", binding: proxyconf.CredentialBinding{Credential: "secret", CellReference: "Cell/A:01", Scopes: []string{proxyconf.ScopeSDK}}},
		{name: "uppercase reference", binding: proxyconf.CredentialBinding{Credential: "secret", CellReference: "Prod", Scopes: []string{proxyconf.ScopeSDK}}},
		{name: "missing scopes", binding: proxyconf.CredentialBinding{Credential: "secret", CellReference: "cell-a"}},
		{name: "empty scope", binding: proxyconf.CredentialBinding{Credential: "secret", CellReference: "cell-a", Scopes: []string{""}}},
		{name: "unknown scope", binding: proxyconf.CredentialBinding{Credential: "secret", CellReference: "cell-a", Scopes: []string{"unknown"}}},
		{name: "duplicate scope", binding: proxyconf.CredentialBinding{Credential: "secret", CellReference: "cell-a", Scopes: []string{proxyconf.ScopeSDK, proxyconf.ScopeSDK}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewCredentialRegistry([]proxyconf.CredentialBinding{tc.binding}, nil)
			if !errors.Is(err, ErrInvalidBinding) {
				t.Fatalf("binding error = %v, want ErrInvalidBinding", err)
			}
		})
	}
}

func TestCredentialRegistryResolution(t *testing.T) {
	bindings := []proxyconf.CredentialBinding{
		{Credential: "old-secret", CellReference: "cell-a1", Scopes: []string{proxyconf.ScopeSDK}},
		{Credential: "new-secret", CellReference: "cell-a1", Scopes: []string{proxyconf.ScopeSDK}},
		{Credential: "delivery-secret", CellReference: "cell-b", Scopes: []string{proxyconf.ScopeEvents, proxyconf.ScopeTelemetry}},
	}
	registry, err := NewCredentialRegistry(bindings, []string{"flat-secret"})
	if err != nil {
		t.Fatalf("NewCredentialRegistry() error = %v", err)
	}

	for _, credential := range []string{"old-secret", "new-secret"} {
		resolved, err := registry.Authorize(credential, proxyconf.ScopeSDK)
		if err != nil {
			t.Fatalf("Resolve(%q) error = %v", credential, err)
		}
		if resolved.CellReference != "cell-a1" {
			t.Fatalf("Resolve(%q) cell = %q", credential, resolved.CellReference)
		}
		if resolved.Legacy {
			t.Fatalf("Resolve(%q) marked an explicit cell binding as legacy", credential)
		}
	}

	resolved, err := registry.Resolve("delivery-secret")
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	resolved.scopes[0] = "mutated"
	for _, scope := range []string{proxyconf.ScopeEvents, proxyconf.ScopeTelemetry} {
		if _, err := registry.Authorize("delivery-secret", scope); err != nil {
			t.Fatalf("mutating resolved scopes changed registry authorization for %q: %v", scope, err)
		}
	}
	if _, err := registry.Authorize("delivery-secret", proxyconf.ScopeSDK); !errors.Is(err, ErrForbiddenScope) {
		t.Fatalf("forbidden scope error = %v", err)
	}
	if _, err := registry.Authorize("not-configured", proxyconf.ScopeSDK); !errors.Is(err, ErrUnknownCredential) {
		t.Fatalf("unknown credential error = %v", err)
	} else if strings.Contains(err.Error(), "not-configured") {
		t.Fatalf("error exposed the credential: %v", err)
	}
	if _, err := registry.Resolve("OLD-SECRET"); !errors.Is(err, ErrUnknownCredential) {
		t.Fatalf("case-variant credential error = %v, want exact case-sensitive lookup", err)
	} else if strings.Contains(err.Error(), "OLD-SECRET") {
		t.Fatalf("case-variant lookup error exposed the credential: %v", err)
	}

	legacy, err := registry.Resolve("flat-secret")
	if err != nil {
		t.Fatalf("legacy Resolve() error = %v", err)
	}
	if legacy.CellReference != LegacyCellReference {
		t.Fatalf("legacy cell = %q, want %q", legacy.CellReference, LegacyCellReference)
	}
	if !legacy.Legacy {
		t.Fatal("legacy flat-key resolution did not retain its legacy identity")
	}
	for _, scope := range RouteScopes() {
		if _, err := registry.Authorize("flat-secret", scope); err != nil {
			t.Errorf("legacy credential lost scope %q: %v", scope, err)
		}
	}

	_, err = NewCredentialRegistry([]proxyconf.CredentialBinding{
		{Credential: "duplicate-secret", CellReference: "cell-a", Scopes: []string{proxyconf.ScopeSDK}},
		{Credential: "duplicate-secret", CellReference: "cell-b", Scopes: []string{proxyconf.ScopeSDK}},
	}, nil)
	if !errors.Is(err, ErrDuplicateCredential) {
		t.Fatalf("duplicate binding error = %v", err)
	}
	if strings.Contains(err.Error(), "duplicate-secret") {
		t.Fatalf("duplicate error exposed the credential: %v", err)
	}
}

func TestLegacyFlatKeysBypassMultiEnvironmentRegistry(t *testing.T) {
	// Legacy startup uses this validator directly, not the strict multi-environment registry.
	validator := NewAPIKeyValidator([]string{" padded-secret ", " padded-secret ", "team key", ""})
	for _, credential := range []string{" padded-secret ", "team key", ""} {
		if !validator.IsValid(credential) {
			t.Errorf("legacy validator rejected an exactly matched configured key %q", credential)
		}
	}
}

func TestCredentialRegistryEdgeCases(t *testing.T) {
	var nilRegistry *CredentialRegistry
	if _, err := nilRegistry.Resolve("secret"); !errors.Is(err, ErrUnknownCredential) {
		t.Fatalf("nil registry error = %v", err)
	}
	if _, err := nilRegistry.Authorize("secret", proxyconf.ScopeSDK); !errors.Is(err, ErrUnknownCredential) {
		t.Fatalf("nil registry authorize error = %v", err)
	}

	scopes := []string{proxyconf.ScopeSDK}
	registry, err := NewCredentialRegistry([]proxyconf.CredentialBinding{{Credential: "secret", CellReference: "cell-a", Scopes: scopes}}, []string{"flat"})
	if err != nil {
		t.Fatal(err)
	}
	scopes[0] = proxyconf.ScopeEvents
	if _, err := registry.Authorize("secret", proxyconf.ScopeSDK); err != nil {
		t.Fatalf("mutating the caller's scopes changed the registry: %v", err)
	}
	if _, err := registry.Authorize("secret", ""); !errors.Is(err, ErrForbiddenScope) {
		t.Fatalf("empty scope error = %v", err)
	}

	if _, err := NewCredentialRegistry([]proxyconf.CredentialBinding{{Credential: "flat", CellReference: "cell-a", Scopes: []string{proxyconf.ScopeSDK}}}, []string{"flat"}); !errors.Is(err, ErrDuplicateCredential) {
		t.Fatalf("legacy and explicit collision error = %v", err)
	}
	if _, err := NewCredentialRegistry(nil, []string{"duplicate-flat", "duplicate-flat"}); !errors.Is(err, ErrDuplicateCredential) {
		t.Fatalf("exact duplicate legacy-key error = %v, want ErrDuplicateCredential", err)
	} else if strings.Contains(err.Error(), "duplicate-flat") {
		t.Fatalf("duplicate legacy-key error exposed the credential: %v", err)
	}
	if _, err := NewCredentialRegistry(nil, []string{""}); !errors.Is(err, ErrInvalidCredential) {
		t.Fatalf("empty legacy credential error = %v", err)
	}
}
