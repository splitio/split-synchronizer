package redisstate

import (
	"context"
	"errors"
	"net"
	"strings"
)

// errorClassUnknown is the fixed admin class used when no narrower classification is safe.
const errorClassUnknown = "unknown"

// errorClassOf maps an error to the fixed, admin-safe classes exposed in Status.
func errorClassOf(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	var reply interface {
		error
		RedisError()
	}
	if errors.As(err, &reply) && errHead(msg) != PurgeInvalidMarker {
		msg = reply.Error()
	}
	head := errHead(msg)
	var netErr net.Error
	switch {
	case head == "READONLY":
		return "readonly"
	case head == PurgeInvalidMarker:
		// Member payload can contain ACL/OOM text; the structural marker, not that payload, defines this class.
		return errorClassUnknown
	case head == "NOAUTH", head == "WRONGPASS":
		return "auth"
	case head == "NOPERM", strings.Contains(msg, "ACL failure"), strings.Contains(msg, "has no permissions"):
		return "permission"
	case head == "OOM", strings.Contains(msg, "OOM command not allowed"):
		return "oom"
	case errors.As(err, &netErr) && netErr.Timeout(), errors.Is(err, context.DeadlineExceeded), msg == "redis: connection pool timeout":
		return "timeout"
	default:
		return errorClassUnknown
	}
}
