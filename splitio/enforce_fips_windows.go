//go:build enforce_fips && windows
// +build enforce_fips,windows

package splitio

import (
	_ "crypto/tls/fipsonly"
)
