package berth

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// Error is every error the client returns. Compare with errors.Is against the Err* values,
// which match on Code.
type Error struct {
	// Server codes: unauthorized, capability_disabled, not_found, bad_request, conflict,
	// too_large, rate_limited, quota_exceeded, unavailable, queue_full. Client codes: timeout,
	// network, invalid_response, missing_env.
	Code       string
	Status     int           // HTTP status when the error came from a response
	Message    string        //
	RetryAfter time.Duration // parsed Retry-After on 429
	Err        error         // underlying cause, if any
}

func (e *Error) Error() string {
	if e.Message == "" {
		return "berth: " + e.Code
	}
	return "berth: " + e.Code + ": " + e.Message
}

func (e *Error) Unwrap() error { return e.Err }

func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t.Code == e.Code
}

var (
	ErrUnauthorized       = &Error{Code: "unauthorized"}
	ErrCapabilityDisabled = &Error{Code: "capability_disabled"}
	ErrNotFound           = &Error{Code: "not_found"}
	ErrBadRequest         = &Error{Code: "bad_request"}
	ErrConflict           = &Error{Code: "conflict"}
	ErrTooLarge           = &Error{Code: "too_large"}
	ErrRateLimited        = &Error{Code: "rate_limited"}
	ErrQuotaExceeded      = &Error{Code: "quota_exceeded"}
	ErrUnavailable        = &Error{Code: "unavailable"}
	ErrQueueFull          = &Error{Code: "queue_full"}
	ErrMissingEnv         = &Error{Code: "missing_env"}
)

// responseError maps a non-2xx response; the body is {"error":{"code","message"}}.
func responseError(status int, body []byte, h http.Header) *Error {
	e := &Error{Status: status, Message: fmt.Sprintf("HTTP %d", status)}
	switch {
	case status == 401 || status == 403:
		e.Code = "unauthorized"
	case status == 404:
		e.Code = "not_found"
	case status == 409:
		e.Code = "conflict"
	case status == 413:
		e.Code = "too_large"
	case status == 429:
		e.Code = "rate_limited"
	case status == 507:
		e.Code = "queue_full"
	case status >= 500:
		e.Code = "unavailable"
	default:
		e.Code = "bad_request"
	}
	var b struct {
		Error struct{ Code, Message string } `json:"error"`
	}
	if json.Unmarshal(body, &b) == nil {
		if b.Error.Code != "" {
			e.Code = b.Error.Code
		}
		if b.Error.Message != "" {
			e.Message = b.Error.Message
		}
	}
	if status == 429 {
		e.RetryAfter = parseRetryAfter(h.Get("Retry-After"))
	}
	return e
}

func parseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if s, err := strconv.Atoi(v); err == nil {
		return max(0, time.Duration(s)*time.Second)
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(0, time.Until(t))
	}
	return 0
}
