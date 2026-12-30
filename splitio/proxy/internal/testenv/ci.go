// Package testenv holds shared policy helpers for tests.
package testenv

import "strings"

// CIEnabled reports whether a CI environment value means CI. Empty, "0" and "false" (any case, surrounding
// whitespace ignored) mean not CI.
func CIEnabled(value string) bool {
	v := strings.ToLower(strings.TrimSpace(value))
	return v != "" && v != "0" && v != "false"
}
