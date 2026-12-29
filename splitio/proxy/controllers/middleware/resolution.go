package middleware

import (
	"crypto/sha256"
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

var (
	// ErrMalformedCredentialSelector reports a missing or malformed single Bearer [redacted] in beacon admission.
	ErrMalformedCredentialSelector = errors.New("malformed credential selector")
	// ErrConflictingCredentialSelector reports duplicate, conflicting or mismatched selectors in beacon admission.
	ErrConflictingCredentialSelector = errors.New("conflicting credential selectors")
	// ErrCellUninitialized reports that a beacon's exact resolved cell has no initialized runtime.
	ErrCellUninitialized = errors.New("resolved cell is uninitialized")
)

const (
	resolutionContextKey   = "fme22954-credential-resolution"
	resolvedCellContextKey = "fme22954-" + "resolved-cell"
)

// CellLookup resolves only the exact configured cell reference. The returned runtime is opaque to middleware.
type CellLookup func(reference string) (any, bool)

// RequestResolver performs credential resolution before any cell runtime or data access.
type RequestResolver struct {
	bindings map[[sha256.Size]byte]CredentialResolution
	lookup   CellLookup
}

// NewRequestResolver constructs an exact credential and cell resolver.
func NewRequestResolver(registry *CredentialRegistry, lookup CellLookup) *RequestResolver {
	resolver := &RequestResolver{lookup: lookup}
	if registry != nil {
		resolver.bindings = make(map[[sha256.Size]byte]CredentialResolution, len(registry.bindings))
		for credential, resolution := range registry.bindings {
			resolver.bindings[sha256.Sum256([]byte(credential))] = resolution
		}
	}
	return resolver
}

// ResolveCredentials authenticates one Bearer credential and optionally enforces a route scope.
// It performs no cell lookup, so an authenticated unknown route can terminate as 404 without state access.
func (r *RequestResolver) ResolveCredentials(scope string) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		values := ctx.Request.Header.Values("Authorization")
		if len(values) != 1 {
			ctx.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		parts := strings.Split(values[0], " ")
		if len(parts) != 2 || parts[0] != "Bearer" || parts[1] == "" {
			ctx.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		resolution, err := r.authorize(parts[1], scope)
		if err != nil {
			if errors.Is(err, ErrForbiddenScope) {
				ctx.AbortWithStatus(http.StatusForbidden)
				return
			}
			ctx.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		ctx.Set(resolutionContextKey, resolution)
		ctx.Next()
	}
}

func (r *RequestResolver) authorize(credential, scope string) (CredentialResolution, error) {
	if r.bindings == nil {
		return CredentialResolution{}, ErrUnknownCredential
	}
	resolved, found := r.bindings[sha256.Sum256([]byte(credential))]
	if !found {
		return CredentialResolution{}, ErrUnknownCredential
	}
	if scope != "" && !resolved.HasScope(scope) {
		return CredentialResolution{}, ErrForbiddenScope
	}
	resolved.scopes = resolved.Scopes()
	return resolved, nil
}

// BindResolvedCell resolves only the authenticated cell and rejects an uninitialized cell with empty 503 retry semantics.
func (r *RequestResolver) BindResolvedCell() gin.HandlerFunc {
	return func(ctx *gin.Context) {
		resolution, ok := ResolvedCredential(ctx)
		if !ok {
			ctx.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		if r.lookup == nil {
			abortUninitialized(ctx)
			return
		}
		runtime, initialized := r.lookup(resolution.CellReference)
		if !initialized {
			abortUninitialized(ctx)
			return
		}
		ctx.Set(resolvedCellContextKey, runtime)
		ctx.Next()
	}
}

func abortUninitialized(ctx *gin.Context) {
	ctx.Header("Retry-After", "1")
	ctx.AbortWithStatus(http.StatusServiceUnavailable)
}

// ResolvedCredential returns the request's immutable authenticated binding.
func ResolvedCredential(ctx *gin.Context) (CredentialResolution, bool) {
	value, ok := ctx.Get(resolutionContextKey)
	if !ok {
		return CredentialResolution{}, false
	}
	resolution, ok := value.(CredentialResolution)
	return resolution, ok
}

// ResolvedCellReference returns the exact authenticated cell reference, or empty before authentication.
func ResolvedCellReference(ctx *gin.Context) string {
	resolution, ok := ResolvedCredential(ctx)
	if !ok {
		return ""
	}
	return resolution.CellReference
}

// ResolvedCell returns the opaque initialized runtime bound to the exact authenticated cell.
func ResolvedCell(ctx *gin.Context) (any, bool) {
	value, ok := ctx.Get(resolvedCellContextKey)
	return value, ok
}
