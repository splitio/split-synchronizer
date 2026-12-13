//go:build enforce_fips && !windows
// +build enforce_fips,!windows

package splitio

import "crypto/fips140"

func init() {
	if !fips140.Enabled() {
		panic("FIPS build started without FIPS 140-3 mode")
	}
}
