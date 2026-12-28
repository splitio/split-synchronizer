package redisstate

import (
	"context"
	"errors"
	"net"
	"strings"
)

// errorClassOf maps an error to the fixed, admin-safe classes exposed in Status.
func errorClassOf(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	head := errHead(msg)
	var netErr net.Error
	switch {
	case head == "READONLY":
		return "readonly"
	case head == "NOAUTH", head == "WRONGPASS":
		return "auth"
	case head == "NOPERM", strings.Contains(msg, "ACL failure"), strings.Contains(msg, "has no permissions"):
		return "permission"
	case head == "OOM", strings.Contains(msg, "OOM command not allowed"):
		return "oom"
	case errors.As(err, &netErr) && netErr.Timeout(), errors.Is(err, context.DeadlineExceeded), msg == "redis: connection pool timeout":
		return "timeout"
	default:
		return "unknown"
	}
}
