package config

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// Error is every error this package returns. Compare with errors.Is against the Err* values,
// which match on Code.
type Error struct {
	Code       string        // unauthorized, not_found, bad_request, unavailable, rate_limited, timeout, network, invalid_response, missing_env, fallback, closed
	Status     int           // HTTP status when the error came from a response
	Message    string        //
	RetryAfter time.Duration // parsed Retry-After on 429
	Err        error         // underlying cause, if any
}

func (e *Error) Error() string {
	if e.Message == "" {
		return "berth config: " + e.Code
	}
	return "berth config: " + e.Code + ": " + e.Message
}

func (e *Error) Unwrap() error { return e.Err }

func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t.Code == e.Code
}

var (
	ErrUnauthorized = &Error{Code: "unauthorized"}
	ErrNotFound     = &Error{Code: "not_found"}
	ErrBadRequest   = &Error{Code: "bad_request"}
	ErrUnavailable  = &Error{Code: "unavailable"}
	ErrRateLimited  = &Error{Code: "rate_limited"}
	ErrMissingEnv   = &Error{Code: "missing_env"}
	ErrClosed       = &Error{Code: "closed"}
)

// responseError maps a non-200/304 response; body is {"error":{"code","message"}}.
func responseError(status int, body []byte, h http.Header) *Error {
	e := &Error{Status: status, Message: fmt.Sprintf("HTTP %d", status)}
	switch {
	case status == 401 || status == 403:
		e.Code = "unauthorized"
	case status == 404:
		e.Code = "not_found"
	case status == 429:
		e.Code = "rate_limited"
	case status >= 500:
		e.Code = "unavailable"
	default:
		e.Code = "bad_request"
	}
	var b struct {
		Error struct{ Code, Message string } `json:"error"`
	}
	if json.Unmarshal(body, &b) == nil {
		if b.Error.Code != "" && status != 429 {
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

// transient errors mean "server unreachable", where using the fallback is right.
func transient(err error) bool {
	e, ok := err.(*Error)
	if !ok {
		return false
	}
	switch e.Code {
	case "network", "timeout", "unavailable", "rate_limited", "invalid_response":
		return true
	}
	return false
}
