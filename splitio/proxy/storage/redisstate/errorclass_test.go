package redisstate

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type redisWireError string

func (e redisWireError) Error() string { return string(e) }
func (redisWireError) RedisError()     {}

func TestErrorClassOf(t *testing.T) {
	timeoutErr := &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}
	var netErr net.Error = timeoutErr
	require.True(t, netErr.Timeout(), "the table uses a real timeout net.Error")

	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "nil", err: nil, want: ""},
		{name: "oom", err: errors.New("OOM command not allowed when used memory > 'maxmemory'."), want: "oom"}, //nolint:revive // Redis wire text is intentionally capitalized.
		{name: "timeout net error", err: timeoutErr, want: "timeout"},
		{name: "non-timeout net error", err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}, want: "unknown"},
		{name: "context deadline", err: context.DeadlineExceeded, want: "timeout"},
		{name: "pool timeout", err: errors.New("redis: connection pool timeout"), want: "timeout"},
		{name: "noauth", err: errors.New("NOAUTH Authentication required."), want: "auth"}, //nolint:revive // Redis wire text is intentionally capitalized.
		{name: "wrongpass", err: errors.New("WRONGPASS invalid username-password pair"), want: "auth"},
		{name: "noperm", err: errors.New("NOPERM this user has no permissions"), want: "permission"},
		{
			name: "script ACL failure",
			err:  errors.New("ERR ACL failure in script: User p3r6limited has no permissions to run the 'zadd' command script: 42c17204f56119bac7ce565fde3406e88793512b, on @user_script:121."), //nolint:revive // Redis wire text is intentionally capitalized.
			want: "permission",
		},
		{name: "readonly", err: errors.New("READONLY You can't write against a read only replica."), want: "readonly"}, //nolint:revive // Redis wire text is intentionally capitalized.
		{name: "wrapped readonly", err: fmt.Errorf("sync: %w", redisWireError("READONLY You can't write against a read only replica.")), want: "readonly"},
		{name: "wrapped OOM", err: fmt.Errorf("purge: %w", redisWireError("OOM command not allowed when used memory > 'maxmemory'.")), want: "oom"},
		{name: "wrapped non-Redis text stays unknown", err: fmt.Errorf("sync: %w", errors.New("READONLY You can't write against a read only replica.")), want: "unknown"}, //nolint:revive // Redis wire text is intentionally capitalized.
		{name: "wrongtype is unknown", err: errors.New("WRONGTYPE Operation against a key holding the wrong kind of value"), want: "unknown"},
		{name: "purge member ACL text is payload", err: errors.New(`ERR user_script:12: PROXY_PURGE_INVALID member="ACL failure"`), want: "unknown"},
		{name: "purge member permission text is payload", err: errors.New(`ERR user_script:12: PROXY_PURGE_INVALID member="has no permissions"`), want: "unknown"},
		{name: "purge member OOM text is payload", err: errors.New(`ERR user_script:12: PROXY_PURGE_INVALID member="OOM command not allowed"`), want: "unknown"},
		{name: "purge marker wrapping wire OOM stays unknown", err: fmt.Errorf("ERR user_script:12: %s member=%q: %w", PurgeInvalidMarker, "member", redisWireError("OOM command not allowed when used memory > 'maxmemory'.")), want: "unknown"}, //nolint:revive // Redis wire text is intentionally capitalized.
		{name: "purge marker wrapping wire NOPERM stays unknown", err: fmt.Errorf("ERR user_script:12: %s member=%q: %w", PurgeInvalidMarker, "member", redisWireError("NOPERM this user has no permissions")), want: "unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, errorClassOf(tt.err))
		})
	}
}
