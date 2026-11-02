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
	"io"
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
	var extra any
	if d.Decode(&extra) != io.EOF {
		return invalid()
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
	for i := 0; i < 8; i++ {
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
	for _, part := range strings.Split(s, "/") {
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
