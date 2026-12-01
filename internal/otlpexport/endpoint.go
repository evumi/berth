// Package otlpexport provides shared OTLP/HTTP and OTLP/gRPC endpoint parsing,
// SSRF-guarded transport construction, error classification, and raw-protobuf
// export helpers. It intentionally avoids importing go.opentelemetry.io/proto/otlp
// so lightweight binaries like berth-agent can relay OTLP payloads without linking
// OTLP schema packages.
package otlpexport

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/evumi/berth/internal/core"
)

// InputError reports a user-correctable validation error on an OTLP endpoint or protocol.
type InputError struct {
	Field   string
	Message string
}

func (e *InputError) Error() string { return e.Field + ": " + e.Message }
func (e *InputError) Unwrap() error { return core.ErrInvalid }

// Endpoint is a validated, canonical OTLP destination endpoint.
type Endpoint struct {
	Protocol string   // "http" or "grpc"
	URL      *url.URL // normalized https:// URL
	Host     string   // canonical host:port with explicit port
}

// Origin returns scheme://lowercase-host:port for credential-binding comparisons.
func (e *Endpoint) Origin() string {
	if e == nil || e.URL == nil {
		return ""
	}
	return strings.ToLower(e.URL.Scheme) + "://" + strings.ToLower(e.Host)
}

// SameOrigin reports whether two parsed endpoints share the same protocol and origin.
func (e *Endpoint) SameOrigin(other *Endpoint) bool {
	if e == nil || other == nil {
		return false
	}
	return e.Protocol == other.Protocol && e.Origin() == other.Origin()
}

// SignalURL returns the full OTLP/HTTP URL for signal ("traces", "metrics", or "logs").
func (e *Endpoint) SignalURL(signal string) (string, error) {
	if e == nil || e.URL == nil {
		return "", &InputError{Field: "endpoint", Message: "endpoint is empty"}
	}
	if e.Protocol != "http" {
		return "", &InputError{Field: "protocol", Message: "SignalURL requires http protocol"}
	}
	suffix, err := SignalSuffix(signal)
	if err != nil {
		return "", err
	}
	u := *e.URL
	u.Path = applySignalSuffix(u.Path, suffix)
	return u.String(), nil
}

// SignalSuffix returns the standard OTLP/HTTP path suffix ("/v1/traces", "/v1/metrics",
// or "/v1/logs") for a signal name.
func SignalSuffix(signal string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(signal)) {
	case core.OTelSignalTraces:
		return "/v1/traces", nil
	case core.OTelSignalMetrics:
		return "/v1/metrics", nil
	case core.OTelSignalLogs:
		return "/v1/logs", nil
	default:
		return "", &InputError{Field: "signal", Message: fmt.Sprintf("unknown OTLP signal %q", signal)}
	}
}

// GRPCServicePath returns the full gRPC method path for signal ("traces", "metrics", or "logs").
func GRPCServicePath(signal string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(signal)) {
	case core.OTelSignalTraces:
		return "/opentelemetry.proto.collector.trace.v1.TraceService/Export", nil
	case core.OTelSignalMetrics:
		return "/opentelemetry.proto.collector.metrics.v1.MetricsService/Export", nil
	case core.OTelSignalLogs:
		return "/opentelemetry.proto.collector.logs.v1.LogsService/Export", nil
	default:
		return "", &InputError{Field: "signal", Message: fmt.Sprintf("unknown OTLP signal %q", signal)}
	}
}

// ParseEndpoint validates and normalizes an external OTLP/HTTP or OTLP/gRPC endpoint.
// Only https:// URLs without userinfo or fragments are accepted.
//
// For protocol == "http":
//   - If signalSuffix is non-empty (e.g. "/v1/traces", "/v1/logs", or "traces"), it is
//     appended unless the URL path already ends with that suffix.
//   - If signalSuffix is empty, a trailing "/" on an otherwise empty path is trimmed.
//
// For protocol == "grpc":
//   - No path (other than empty or "/") and no query string are permitted.
func ParseEndpoint(protocol, raw, signalSuffix string) (*Endpoint, error) {
	proto := strings.ToLower(strings.TrimSpace(protocol))
	raw = strings.TrimSpace(raw)
	bad := func(msg string) error { return &InputError{Field: "endpoint", Message: msg} }

	if raw == "" || len(raw) > 2048 {
		return nil, bad("endpoint must be an https URL of at most 2048 characters")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Opaque != "" {
		return nil, bad("endpoint must be an https:// URL")
	}
	if u.User != nil {
		return nil, bad("endpoint must not contain credentials; use a header instead")
	}
	if u.Fragment != "" || u.RawFragment != "" {
		return nil, bad("endpoint must not contain a fragment")
	}
	host := u.Hostname()
	if host == "" || strings.ContainsAny(host, " %") {
		return nil, bad("endpoint has no valid host")
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return nil, bad("endpoint has an invalid port")
	}
	lh := strings.TrimSuffix(strings.ToLower(host), ".")
	if lh == "localhost" || strings.HasSuffix(lh, ".localhost") || strings.HasSuffix(lh, ".internal") || strings.HasSuffix(lh, ".local") {
		return nil, bad("endpoint must be a public address")
	}

	switch proto {
	case "http":
		suffix := normalizeSuffix(signalSuffix)
		if suffix != "" {
			u.Path = applySignalSuffix(u.Path, suffix)
		} else if u.Path == "/" {
			u.Path = ""
		} else if len(u.Path) > 1 {
			u.Path = strings.TrimRight(u.Path, "/")
		}
	case "grpc":
		if (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
			return nil, bad("an OTLP/gRPC endpoint is https://host:port without a path")
		}
		u.Path = ""
	default:
		return nil, &InputError{Field: "protocol", Message: "protocol must be http or grpc"}
	}
	return &Endpoint{
		Protocol: proto,
		URL:      u,
		Host:     net.JoinHostPort(host, port),
	}, nil
}

func normalizeSuffix(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	switch strings.ToLower(s) {
	case core.OTelSignalTraces:
		return "/v1/traces"
	case core.OTelSignalMetrics:
		return "/v1/metrics"
	case core.OTelSignalLogs:
		return "/v1/logs"
	}
	if !strings.HasPrefix(s, "/") {
		s = "/" + s
	}
	return strings.TrimRight(s, "/")
}

func applySignalSuffix(basePath, suffix string) string {
	base := strings.TrimRight(basePath, "/")
	if base == "" {
		return suffix
	}
	if strings.HasSuffix(base, suffix) {
		return base
	}
	return base + suffix
}

// SameOrigin reports whether two URL strings refer to the same scheme, host
// (case-insensitive), and effective port (443 for https, 80 for http).
// Used when updating destination endpoints so saved credentials cannot be
// redirected to a different origin without re-entry.
func SameOrigin(a, b string) bool {
	oa, ok := canonicalOrigin(a)
	if !ok {
		return false
	}
	ob, ok := canonicalOrigin(b)
	if !ok {
		return false
	}
	return oa == ob
}

func canonicalOrigin(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || u.Opaque != "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", false
	}
	port := u.Port()
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		default:
			return "", false
		}
	}
	return scheme + "://" + net.JoinHostPort(host, port), true
}
