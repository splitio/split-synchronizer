package middleware

import (
	"crypto/sha256"
	"strings"

	"github.com/gin-gonic/gin"
)

// APIKeyValidator is a small component that validates apikeys
type APIKeyValidator struct {
	apikeys map[[sha256.Size]byte]struct{}
}

// NewAPIKeyValidator instantiates an apikey validation component
func NewAPIKeyValidator(apikeys []string) *APIKeyValidator {
	toRet := &APIKeyValidator{apikeys: make(map[[sha256.Size]byte]struct{}, len(apikeys))}

	for _, key := range apikeys {
		toRet.apikeys[sha256.Sum256([]byte(key))] = struct{}{}
	}

	return toRet
}

// IsValid checks if an apikey is valid
func (v *APIKeyValidator) IsValid(apikey string) bool {
	_, valid := v.apikeys[sha256.Sum256([]byte(apikey))]
	return valid
}

// AsMiddleware is a function to be used as a gin middleware
func (v *APIKeyValidator) AsMiddleware(ctx *gin.Context) {
	auth := strings.Split(ctx.Request.Header.Get("Authorization"), " ")
	if len(auth) != 2 || auth[0] != "Bearer" || !v.IsValid(auth[1]) {
		ctx.AbortWithStatus(401)
	}
}
