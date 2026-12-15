// Package moewire defines the private Unix-socket protocol for the optional
// execution process. The caller must supply a private listener or inherited FD;
// this protocol has no authentication suitable for a TCP listener.
package moewire

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"time"
)

const (
	Protocol    = 1
	MaxRequest  = 256 << 10
	MaxOutput   = 32 << 10
	MaxResponse = MaxOutput + 1024
)

type Limits struct {
	SourceBytes, InputBytes, OutputBytes, OutputNodes int
	MemoryBytes                                       int64
	Timeout, CompileTimeout                           time.Duration
}
type Request struct {
	Kind   string          `json:"kind"`
	Source string          `json:"source"`
	Input  json.RawMessage `json:"input"`
	Limits Limits          `json:"limits"`
}
type Response struct {
	Output json.RawMessage `json:"output,omitempty"`
	Error  string          `json:"error,omitempty"`
}
type Hello struct {
	Protocol int    `json:"protocol"`
	Version  string `json:"version"`
}

// Executor must honor cancellation. It returns a JSON value or a fixed code.
// Admission remains occupied until it returns, even after its deadline.
type Executor func(context.Context, Request) (json.RawMessage, string)

type Error struct{ Code string }

func (e *Error) Error() string { return "execution plugin " + e.Code }
func fixed(code string) string {
	switch code {
	case "invalid_kind", "invalid_limits", "source_limit", "input_limit", "invalid_input", "timeout", "syntax", "imports_disabled", "invalid_export", "memory_limit", "output_limit", "execution_failed", "async_result", "invalid_result", "internal", "busy", "unavailable":
		return code
	default:
		return "internal"
	}
}
func validKindAndSizes(r Request) bool {
	switch r.Kind {
	case "request", "webhook", "deploy", "notification", "otel_sampling", "otel_alert", "otel_error_group":
	default:
		return false
	}
	return len(r.Source) <= 64<<10 && len(r.Input) > 0 && len(r.Input) <= 128<<10
}
func valid(r Request) bool {
	return validKindAndSizes(r) && json.Valid(r.Input)
}
func decode(body io.Reader, limit int, v any) error {
	b, err := io.ReadAll(io.LimitReader(body, int64(limit)+1))
	if err != nil || len(b) > limit {
		return errors.New("invalid message")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err = d.Decode(v); err != nil {
		return errors.New("invalid message")
	}
	for _, c := range b[d.InputOffset():] {
		if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			return errors.New("invalid message")
		}
	}
	return nil
}
func reply(w http.ResponseWriter, status int, v any) {
	// Preserve raw JSON size: HTML escaping could expand a valid 32 KiB
	// result sixfold when it is placed inside the response envelope.
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(v)
	b := buf.Bytes()
	if err != nil || len(b) > MaxResponse {
		status = http.StatusInternalServerError
		b = []byte(`{"error":"internal"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// NewHandler serves only the private protocol. A nil executor is not ready.
// The runner must also set HTTP header/read/write timeouts on its server.
func NewHandler(version string, slots int, executor Executor) http.Handler {
	if slots < 1 {
		slots = 1
	}
	if slots > 64 {
		slots = 64
	}
	admission := make(chan struct{}, slots)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hello" && r.Method == http.MethodGet {
			if executor == nil || len(version) > 128 {
				reply(w, 503, Response{Error: "unavailable"})
				return
			}
			reply(w, 200, Hello{Protocol: Protocol, Version: version})
			return
		}
		if r.URL.Path != "/execute" || r.Method != http.MethodPost {
			reply(w, 404, Response{Error: "invalid_input"})
			return
		}
		if executor == nil {
			reply(w, 503, Response{Error: "unavailable"})
			return
		}
		select {
		case admission <- struct{}{}:
			defer func() { <-admission }()
		default:
			reply(w, 503, Response{Error: "busy"})
			return
		}
		// Bound a slow peer as well as the execution callback.
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(time.Second))
		var in Request
		if decode(r.Body, MaxRequest, &in) != nil || !validKindAndSizes(in) {
			reply(w, 400, Response{Error: "invalid_input"})
			return
		}
		timeout := in.Limits.Timeout
		if timeout <= 0 || timeout > 250*time.Millisecond {
			timeout = 250 * time.Millisecond
		}
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		out, code := execute(ctx, executor, in)
		if ctx.Err() != nil {
			out = nil
			code = "timeout"
		}
		if code != "" {
			reply(w, 200, Response{Error: fixed(code)})
			return
		}
		if len(out) > MaxOutput {
			reply(w, 200, Response{Error: "output_limit"})
			return
		}
		if !json.Valid(out) {
			reply(w, 200, Response{Error: "invalid_result"})
			return
		}
		const prefix = `{"output":`
		const suffix = "}\n"
		total := len(prefix) + len(out) + len(suffix)
		if total > MaxResponse {
			reply(w, http.StatusInternalServerError, Response{Error: "internal"})
			return
		}
		var stackBuf [512]byte
		buf := stackBuf[:0]
		if cap(buf) < total {
			buf = make([]byte, 0, total)
		}
		buf = append(buf, prefix...)
		buf = append(buf, out...)
		buf = append(buf, suffix...)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(buf)
	})
}
func execute(ctx context.Context, f Executor, r Request) (out json.RawMessage, code string) {
	defer func() {
		if recover() != nil {
			out = nil
			code = "internal"
		}
	}()
	return f(ctx, r)
}

type Client struct {
	http      *http.Client
	transport *http.Transport
}

func NewClient(socket string) *Client {
	t := &http.Transport{Proxy: nil, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}, MaxIdleConns: 64, MaxIdleConnsPerHost: 64, MaxConnsPerHost: 64, IdleConnTimeout: time.Minute}
	return &Client{http: &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, transport: t}
}
func (c *Client) Close() { c.transport.CloseIdleConnections() }
func (c *Client) call(ctx context.Context, path string, in, out any) error {
	if _, ok := ctx.Deadline(); !ok {
		return &Error{Code: "invalid_limits"}
	}
	var body []byte
	var err error
	method := http.MethodGet
	if in != nil {
		body, err = json.Marshal(in)
		method = http.MethodPost
		if err != nil || len(body) > MaxRequest {
			return &Error{Code: "input_limit"}
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://plugin"+path, bytes.NewReader(body))
	if err != nil {
		return &Error{Code: "invalid_input"}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return &Error{Code: "timeout"}
		}
		return &Error{Code: "unavailable"}
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, MaxResponse))
		return &Error{Code: "unavailable"}
	}
	if decode(resp.Body, MaxResponse, out) != nil {
		return &Error{Code: "invalid_result"}
	}
	return nil
}
func (c *Client) Hello(ctx context.Context) (Hello, error) {
	var h Hello
	err := c.call(ctx, "/hello", nil, &h)
	if err == nil && (h.Protocol != Protocol || h.Version == "" || len(h.Version) > 128) {
		err = &Error{Code: "invalid_result"}
	}
	return h, err
}
func (c *Client) Execute(ctx context.Context, in Request) (json.RawMessage, error) {
	if !valid(in) {
		return nil, &Error{Code: "invalid_input"}
	}
	var out Response
	if err := c.call(ctx, "/execute", in, &out); err != nil {
		return nil, err
	}
	if out.Error != "" {
		if len(out.Output) != 0 {
			return nil, &Error{Code: "invalid_result"}
		}
		return nil, &Error{Code: fixed(out.Error)}
	}
	if len(out.Output) == 0 || len(out.Output) > MaxOutput {
		return nil, &Error{Code: "invalid_result"}
	}
	return out.Output, nil
}
