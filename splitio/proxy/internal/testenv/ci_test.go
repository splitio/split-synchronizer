package testenv

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCIEnabledPolicy(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{value: "", want: false},
		{value: "true", want: true},
		{value: "1", want: true},
		{value: "false", want: false},
		{value: "0", want: false},
		{value: "FALSE", want: false},
		{value: " 0 ", want: false},
	} {
		assert.Equal(t, tc.want, CIEnabled(tc.value), "CI=%q", tc.value)
	}
}
