// Package moehooks defines typed hook contracts, not business integration.
// Callers authenticate and resolve bindings before invoking hooks. Request rules
// cannot override gate/WAF denial. Deployment failures deny admission; notification
// failures require the caller's built-in fallback. Webhook identity and fork
// checks always remain authoritative host decisions.
package moehooks

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Executor is adapted to the bounded, isolated execution client by the host.
type Executor func(context.Context, string, string, json.RawMessage) (json.RawMessage, error)
type Runner struct{ Execute Executor }
type Error struct{ Code string }

func (e *Error) Error() string { return "hook " + e.Code }
func invalid() error           { return &Error{Code: "invalid_result"} }

// RequestInput intentionally omits headers, cookies, credentials, body and query.
type RequestInput struct {
	Method        string `json:"method"`
	Host          string `json:"host"`
	Path          string `json:"path"`
	ClientIP      string `json:"client_ip"`
	ServiceID     string `json:"service_id"`
	EnvironmentID string `json:"environment_id"`
}
type RequestResult struct {
	Action   string            `json:"action"`
	Status   int               `json:"status,omitempty"`
	Location string            `json:"location,omitempty"`
	Body     string            `json:"body,omitempty"`
	Headers  map[string]string `json:"headers,omitempty"`
}
type DeployInput struct {
	Operation       string `json:"operation"`
	ServiceID       string `json:"service_id"`
	EnvironmentID   string `json:"environment_id"`
	EnvironmentKind string `json:"environment_kind"`
	Commit          string `json:"commit,omitempty"`
	ActorID         string `json:"actor_id,omitempty"`
	FromFork        bool   `json:"from_fork"`
}
type DeployResult struct {
	Allow  bool   `json:"allow"`
	Reason string `json:"reason,omitempty"`
}

// ConvertInput is supplied only AFTER signature verification and binding lookup.
// Payload may contain confidential provider data: callers must never log or
// persist raw inputs/outputs. Authentication headers and secrets stay host-side.
type ConvertInput struct {
	Event   string          `json:"event"`
	Ref     string          `json:"ref"`
	Commit  string          `json:"commit"`
	Payload json.RawMessage `json:"payload"`
}

// ConvertResult cannot select an org, repo, installation, service or environment.
type ConvertResult struct {
	Event  string `json:"event"`
	Ref    string `json:"ref,omitempty"`
	Commit string `json:"commit,omitempty"`
}
type NotificationInput struct {
	Event          string `json:"event"`
	Language       string `json:"language"`
	Project        string `json:"project"`
	Service        string `json:"service"`
	Environment    string `json:"environment"`
	DeploymentID   string `json:"deployment_id,omitempty"`
	DefaultTitle   string `json:"default_title"`
	DefaultMessage string `json:"default_message"`
}
type NotificationResult struct {
	Title   string `json:"title"`
	Message string `json:"message"`
}

func (r Runner) call(ctx context.Context, kind, source string, input any, out any) error {
	if r.Execute == nil {
		return &Error{Code: "unavailable"}
	}
	b, err := json.Marshal(input)
	if err != nil || len(b) > 128<<10 {
		return &Error{Code: "invalid_input"}
	}
	raw, err := r.Execute(ctx, kind, source, b)
	if err != nil {
		return &Error{Code: "execution_failed"}
	}
	if ctx.Err() != nil {
		return &Error{Code: "execution_failed"}
	}
	if len(raw) > 32<<10 || !utf8.Valid(raw) {
		return invalid()
	}
	// An object is required; null would otherwise decode to a zero-valued result.
	raw = bytes.TrimSpace(raw)
	if len(raw) < 2 || raw[0] != '{' {
		return invalid()
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(out) != nil {
		return invalid()
	}
	for _, c := range raw[d.InputOffset():] {
		if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			return invalid()
		}
	}
	return nil
}
func text(s string, max int, multiline bool) bool {
	if len(s) > max || !utf8.ValidString(s) {
		return false
	}
	for _, c := range s {
		if unicode.IsControl(c) && !(multiline && (c == '\n' || c == '\t')) {
			return false
		}
	}
	return true
}
func redirect(s string) bool {
	if !text(s, 2048, false) || !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") || strings.Contains(s, "\\") {
		return false
	}
	u, err := url.Parse(s)
	if err != nil || u.Host != "" || u.Scheme != "" {
		return false
	}
	// Decode every escape layer to reject encoded header/control and authority tricks.
	decoded := s
	for range 8 {
		next, err := url.PathUnescape(decoded)
		if err != nil {
			return false
		}
		if !text(next, 2048, false) || strings.HasPrefix(next, "//") || strings.Contains(next, "\\") {
			return false
		}
		if next == decoded {
			return true
		}
		decoded = next
	}
	return false
}
func (r Runner) Request(ctx context.Context, source string, in RequestInput) (RequestResult, error) {
	var out RequestResult
	if err := r.call(ctx, "request", source, in, &out); err != nil {
		return RequestResult{}, err
	}
	if !text(out.Body, 8<<10, true) {
		return RequestResult{}, invalid()
	}
	if len(out.Headers) > 1 {
		return RequestResult{}, invalid()
	}
	for k, v := range out.Headers {
		if k != "Retry-After" || v == "" || len(v) > 5 {
			return RequestResult{}, invalid()
		}
		for _, c := range v {
			if c < '0' || c > '9' {
				return RequestResult{}, invalid()
			}
		}
		n, err := strconv.Atoi(v)
		if err != nil || n > 86400 {
			return RequestResult{}, invalid()
		}
	}
	switch out.Action {
	case "allow", "log":
		if out.Status != 0 || out.Location != "" || out.Body != "" || len(out.Headers) != 0 {
			return RequestResult{}, invalid()
		}
	case "block":
		if out.Status != 0 && out.Status != 403 || out.Location != "" || out.Body != "" || len(out.Headers) != 0 {
			return RequestResult{}, invalid()
		}
		out.Status = 403
	case "redirect":
		if !redirect(out.Location) || out.Body != "" || len(out.Headers) != 0 {
			return RequestResult{}, invalid()
		}
		if out.Status == 0 {
			out.Status = 302
		}
		if out.Status != 301 && out.Status != 302 && out.Status != 303 && out.Status != 307 && out.Status != 308 {
			return RequestResult{}, invalid()
		}
	case "respond":
		if out.Status < 400 || out.Status > 599 || out.Location != "" {
			return RequestResult{}, invalid()
		}
	default:
		return RequestResult{}, invalid()
	}
	return out, nil
}
func (r Runner) Deploy(ctx context.Context, source string, in DeployInput) (DeployResult, error) {
	var wire struct {
		Allow  *bool  `json:"allow"`
		Reason string `json:"reason,omitempty"`
	}
	if err := r.call(ctx, "deploy", source, in, &wire); err != nil {
		return DeployResult{}, err
	}
	if wire.Allow == nil {
		return DeployResult{}, invalid()
	}
	switch wire.Reason {
	case "", "policy_denied", "approval_required", "outside_window", "untrusted_source":
	default:
		return DeployResult{}, invalid()
	}
	return DeployResult{Allow: *wire.Allow, Reason: wire.Reason}, nil
}

var commitRE = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

func gitRef(s string) bool {
	if s == "" {
		return true
	}
	if len(s) > 255 || !text(s, 255, false) || strings.HasPrefix(s, "-") || strings.ContainsAny(s, " ~^:?*[\\") || strings.Contains(s, "..") || strings.Contains(s, "@{") || s == "@" {
		return false
	}
	for part := range strings.SplitSeq(s, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}
func (r Runner) Convert(ctx context.Context, source string, in ConvertInput) (ConvertResult, error) {
	var out ConvertResult
	if err := r.call(ctx, "webhook", source, in, &out); err != nil {
		return ConvertResult{}, err
	}
	// "ignore" lets a converter acknowledge unrelated provider events (pings,
	// issue comments) without deploying; it must not carry deploy fields.
	if out.Event == "ignore" && out.Ref == "" && out.Commit == "" {
		return out, nil
	}
	if out.Event != "deploy" || !gitRef(out.Ref) || out.Commit != "" && !commitRE.MatchString(out.Commit) || out.Ref == "" && out.Commit == "" {
		return ConvertResult{}, invalid()
	}
	return out, nil
}

// Notify returns plain text only. Renderers must escape it for their destination;
// scripts cannot select HTML mode, channel credentials or delivery destinations.
func (r Runner) Notify(ctx context.Context, source string, in NotificationInput) (NotificationResult, error) {
	var out NotificationResult
	if err := r.call(ctx, "notification", source, in, &out); err != nil {
		return NotificationResult{}, err
	}
	if strings.TrimSpace(out.Title) == "" || strings.TrimSpace(out.Message) == "" || !text(out.Title, 256, false) || !text(out.Message, 8<<10, true) {
		return NotificationResult{}, invalid()
	}
	return out, nil
}

// ---------- Low-frequency OpenTelemetry hooks ----------

// OTelSamplingInput is evaluated on a low-frequency control loop (never per-span).
type OTelSamplingInput struct {
	ServiceID              string  `json:"service_id"`
	EnvironmentKind        string  `json:"environment_kind"`
	RecentDeploymentAgeSec int64   `json:"recent_deployment_age_sec"`
	RPM                    float64 `json:"rpm"`
	ErrorRate              float64 `json:"error_rate"`
	P95MS                  float64 `json:"p95_ms"`
	CurrentRatio           float64 `json:"current_ratio"`
}

// OTelSamplingResult holds optional sampling and retention overrides clamped by the host.
type OTelSamplingResult struct {
	TracesSamplerRatio *float64 `json:"traces_sampler_ratio,omitempty"`
	SlowThresholdMS    *int     `json:"slow_threshold_ms,omitempty"`
	StoreNormalRatio   *float64 `json:"store_normal_ratio,omitempty"`
}

// OTelAlertInput is supplied when an OTel alert rule transitions state.
type OTelAlertInput struct {
	Event              string  `json:"event"`
	Service            string  `json:"service"`
	Environment        string  `json:"environment"`
	Operation          string  `json:"operation,omitempty"`
	ErrorRate          float64 `json:"error_rate"`
	P95MS              float64 `json:"p95_ms"`
	RPM                float64 `json:"rpm"`
	SampleTraceID      string  `json:"sample_trace_id,omitempty"`
	SampleErrorType    string  `json:"sample_error_type,omitempty"`
	SampleErrorMessage string  `json:"sample_error_message,omitempty"`
	DefaultTitle       string  `json:"default_title"`
	DefaultMessage     string  `json:"default_message"`
}

// OTelAlertResult enriches or suppresses an OTel alert notification.
type OTelAlertResult struct {
	Suppress bool              `json:"suppress,omitempty"`
	Severity string            `json:"severity,omitempty"`
	Title    string            `json:"title,omitempty"`
	Message  string            `json:"message,omitempty"`
	Tags     map[string]string `json:"tags,omitempty"`
}

// OTelErrorGroupInput classifies a redacted error pattern into a custom error group.
type OTelErrorGroupInput struct {
	Service            string `json:"service"`
	Operation          string `json:"operation,omitempty"`
	HTTPStatus         int    `json:"http_status,omitempty"`
	ErrorType          string `json:"error_type,omitempty"`
	ErrorMessagePrefix string `json:"error_message_prefix,omitempty"`
}

// OTelErrorGroupResult is a validated printable fingerprint and optional label.
type OTelErrorGroupResult struct {
	Fingerprint string `json:"fingerprint"`
	Label       string `json:"label,omitempty"`
}

func clampRatio(v float64) (float64, bool) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	if v < 0 {
		return 0, true
	}
	if v > 1 {
		return 1, true
	}
	return v, true
}

func sanitizeText(s string, maxBytes int, multiline bool) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "")
	}
	var b strings.Builder
	b.Grow(min(len(s), maxBytes))
	for _, r := range s {
		if unicode.IsControl(r) && !(multiline && (r == '\n' || r == '\t')) {
			continue
		}
		if b.Len()+utf8.RuneLen(r) > maxBytes {
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// OTelSampling invokes the low-frequency dynamic sampling hook and clamps ratios to [0, 1]
// and slow_threshold_ms to [50, 60000].
func (r Runner) OTelSampling(ctx context.Context, source string, in OTelSamplingInput) (OTelSamplingResult, error) {
	var out OTelSamplingResult
	if err := r.call(ctx, "otel_sampling", source, in, &out); err != nil {
		return OTelSamplingResult{}, err
	}
	if out.TracesSamplerRatio != nil {
		v, ok := clampRatio(*out.TracesSamplerRatio)
		if !ok {
			return OTelSamplingResult{}, invalid()
		}
		out.TracesSamplerRatio = &v
	}
	if out.StoreNormalRatio != nil {
		v, ok := clampRatio(*out.StoreNormalRatio)
		if !ok {
			return OTelSamplingResult{}, invalid()
		}
		out.StoreNormalRatio = &v
	}
	if out.SlowThresholdMS != nil {
		ms := *out.SlowThresholdMS
		if ms < 50 {
			ms = 50
		} else if ms > 60000 {
			ms = 60000
		}
		out.SlowThresholdMS = &ms
	}
	return out, nil
}

// OTelAlert invokes the alert enrichment hook, capping lengths and stripping control chars.
func (r Runner) OTelAlert(ctx context.Context, source string, in OTelAlertInput) (OTelAlertResult, error) {
	var out OTelAlertResult
	if err := r.call(ctx, "otel_alert", source, in, &out); err != nil {
		return OTelAlertResult{}, err
	}
	sev := strings.ToLower(strings.TrimSpace(out.Severity))
	switch sev {
	case "", "info", "warning", "critical":
		out.Severity = sev
	case "warn":
		out.Severity = "warning"
	default:
		return OTelAlertResult{}, invalid()
	}
	out.Title = sanitizeText(out.Title, 256, false)
	out.Message = sanitizeText(out.Message, 4096, true)
	if len(out.Tags) > 16 {
		return OTelAlertResult{}, invalid()
	}
	if len(out.Tags) > 0 {
		clean := make(map[string]string, len(out.Tags))
		for k, v := range out.Tags {
			ck := sanitizeText(k, 64, false)
			if ck == "" {
				return OTelAlertResult{}, invalid()
			}
			clean[ck] = sanitizeText(v, 256, false)
		}
		out.Tags = clean
	}
	return out, nil
}

// OTelErrorGroup invokes the low-frequency error fingerprinting hook and requires printable
// strings of at most 128 bytes.
func (r Runner) OTelErrorGroup(ctx context.Context, source string, in OTelErrorGroupInput) (OTelErrorGroupResult, error) {
	var out OTelErrorGroupResult
	if err := r.call(ctx, "otel_error_group", source, in, &out); err != nil {
		return OTelErrorGroupResult{}, err
	}
	out.Fingerprint = strings.TrimSpace(out.Fingerprint)
	out.Label = strings.TrimSpace(out.Label)
	if out.Fingerprint == "" || !text(out.Fingerprint, 128, false) {
		return OTelErrorGroupResult{}, invalid()
	}
	if out.Label != "" && !text(out.Label, 128, false) {
		return OTelErrorGroupResult{}, invalid()
	}
	return out, nil
}
