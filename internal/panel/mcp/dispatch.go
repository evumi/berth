package mcp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/evumi/berth/cli/catalog"
	"github.com/evumi/berth/cli/mcpserver"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/oauth"
)

// dispatcher is the remote Doer: it hands each request to the /api/v1 handler in-process,
// carrying only the caller's Authorization header (never a cookie) and the internal
// dispatch mark that lets an MCP-audience token through.
type dispatcher struct {
	api                                        http.Handler
	bearer                                     *auth.Bearer
	authorization, remoteAddr, host, userAgent string
	forwardedFor, forwardedProto               string
	challenge                                  *challenge
}

var _ mcpserver.Doer = (*dispatcher)(nil)

func (d *dispatcher) request(ctx context.Context, r *catalog.Request, accept string) (*http.Request, error) {
	path := r.URL()
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		return nil, errors.New("path must be /api/v1-relative")
	}
	ctx = auth.WithInternalDispatch(ctx)
	if d.bearer != nil {
		ctx = auth.WithPreauthenticatedBearer(ctx, d.bearer)
	}
	if tool, _ := ctx.Value(toolKey{}).(string); tool != "" {
		call := auth.MCPCall{Tool: tool}
		if c, ok := catalog.MatchRoute(r.Method, r.Path); ok {
			call.Command = c.Name
		}
		ctx = auth.WithMCPCall(ctx, call)
	}
	var body io.Reader
	if len(r.Body) > 0 {
		body = bytes.NewReader(r.Body)
	}
	req, err := http.NewRequestWithContext(ctx, r.Method, "http://internal/api/v1"+path, body)
	if err != nil {
		return nil, errors.New("invalid request path")
	}
	req.Host = d.host
	req.RemoteAddr = d.remoteAddr
	req.RequestURI = req.URL.RequestURI()
	req.Header.Set("Authorization", d.authorization)
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", d.userAgent)
	if d.forwardedFor != "" {
		req.Header.Set("X-Forwarded-For", d.forwardedFor)
	}
	if d.forwardedProto != "" {
		req.Header.Set("X-Forwarded-Proto", d.forwardedProto)
	}
	if len(r.Body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

func (d *dispatcher) Do(ctx context.Context, r *catalog.Request) (*mcpserver.Response, error) {
	accept := "application/json"
	if r.Out == catalog.OutText {
		accept = "text/plain, application/json"
	}
	req, err := d.request(ctx, r, accept)
	if err != nil {
		return nil, err
	}
	w := &capWriter{header: http.Header{}, limit: maxResponseBytes}
	d.api.ServeHTTP(w, req)
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.over {
		return nil, errors.New("the response is larger than 4 MiB; narrow the request or use the berth CLI")
	}
	ct := w.header.Get("Content-Type")
	if w.status < 200 || w.status >= 300 {
		return nil, d.apiError(w.status, ct, w.header.Get("Retry-After"), w.buf.Bytes())
	}
	return &mcpserver.Response{Status: w.status, ContentType: ct, Body: w.buf.Bytes()}, nil
}

func (d *dispatcher) apiError(status int, ct, retry string, body []byte) error {
	if status == http.StatusForbidden && d.challenge != nil {
		if pe, ok := catalog.ParsePanelError(ct, body); ok && pe.RequiredScope != "" {
			d.challenge.missing(pe.RequiredScope)
		}
	}
	return &mcpserver.APIError{Status: status, ContentType: ct, Body: body, RetryAfter: retry}
}

func (d *dispatcher) Stream(ctx context.Context, r *catalog.Request) (mcpserver.EventReader, error) {
	ctx, cancel := context.WithCancel(ctx)
	req, err := d.request(ctx, r, "text/event-stream")
	if err != nil {
		cancel()
		return nil, err
	}
	pr, pw := io.Pipe()
	w := &streamWriter{header: http.Header{}, pw: pw, ready: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(w.done)
		defer w.finish()
		d.api.ServeHTTP(w, req)
	}()
	select {
	case <-w.ready:
	case <-ctx.Done():
		cancel()
		_ = pr.Close()
		return nil, ctx.Err()
	}
	if w.status < 200 || w.status >= 300 {
		<-w.done
		cancel()
		_ = pr.Close()
		return nil, d.apiError(w.status, w.header.Get("Content-Type"), w.header.Get("Retry-After"), w.errBody.Bytes())
	}
	return &streamReader{EventReader: mcpserver.NewSSEReader(pr), cancel: cancel, done: w.done}, nil
}

// streamReader ends the handler when the tool stops reading.
type streamReader struct {
	mcpserver.EventReader
	cancel context.CancelFunc
	done   chan struct{}
}

func (s *streamReader) Close() error {
	s.cancel()
	err := s.EventReader.Close()
	<-s.done
	return err
}

// capWriter collects a whole response up to limit bytes.
type capWriter struct {
	header http.Header
	status int
	buf    bytes.Buffer
	limit  int
	over   bool
}

func (w *capWriter) Header() http.Header { return w.header }
func (w *capWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
}
func (w *capWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.buf.Len()+len(b) > w.limit {
		w.over = true
		return 0, errors.New("response too large")
	}
	return w.buf.Write(b)
}
func (w *capWriter) Flush() {}

// streamWriter pipes a 2xx event stream to the reader; any other answer is collected.
type streamWriter struct {
	header  http.Header
	pw      *io.PipeWriter
	status  int
	once    sync.Once
	ready   chan struct{} // closed once status is known
	done    chan struct{} // closed when the handler returned
	errBody bytes.Buffer
}

func (w *streamWriter) Header() http.Header { return w.header }

func (w *streamWriter) WriteHeader(code int) {
	if w.status != 0 {
		return
	}
	w.status = code
	if code >= 200 && code < 300 {
		w.once.Do(func() { close(w.ready) })
	}
}

func (w *streamWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if w.status < 200 || w.status >= 300 {
		if w.errBody.Len()+len(b) > 64<<10 {
			return len(b), nil
		}
		return w.errBody.Write(b)
	}
	return w.pw.Write(b)
}

func (w *streamWriter) Flush() {}

func (w *streamWriter) finish() {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.once.Do(func() { close(w.ready) })
	_ = w.pw.Close()
}

// challenge records the first scope a call was refused for.
type challenge struct {
	clientID string
	have     []string
	mu       sync.Mutex
	scope    string
}

func (c *challenge) missing(scope string) {
	if !oauth.GrantableTo(c.clientID, scope) {
		return // reconnecting cannot get it; the tool error says so
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.scope == "" {
		c.scope = scope
	}
}

func (c *challenge) get() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.scope
}

// challengeWriter holds the response back until its first byte: if a call was refused for a
// missing scope by then, the client gets HTTP 403 with an insufficient_scope challenge
// (MCP authorization, step-up) instead of the tool result.
type challengeWriter struct {
	w        http.ResponseWriter
	ch       *challenge
	metadata string
	status   int
	decided  bool
	swallow  bool
}

func (c *challengeWriter) Header() http.Header { return c.w.Header() }

func (c *challengeWriter) WriteHeader(code int) {
	if c.status == 0 {
		c.status = code
	}
}

func (c *challengeWriter) decide() {
	if c.decided {
		return
	}
	c.decided = true
	if scope := c.ch.get(); scope != "" {
		c.swallow = true
		scopes := slices.Clone(c.ch.have)
		if !slices.Contains(scopes, scope) {
			scopes = append(scopes, scope)
		}
		h := c.w.Header()
		h.Del("Content-Type")
		h.Set("WWW-Authenticate", `Bearer error="insufficient_scope", scope="`+strings.Join(scopes, " ")+`", resource_metadata="`+c.metadata+`"`)
		writeJSONError(c.w, http.StatusForbidden, "insufficient_scope", "the grant lacks scope "+scope)
		return
	}
	if c.status == 0 {
		c.status = http.StatusOK
	}
	c.w.WriteHeader(c.status)
}

func (c *challengeWriter) Write(b []byte) (int, error) {
	c.decide()
	if c.swallow {
		return len(b), nil
	}
	return c.w.Write(b)
}

func (c *challengeWriter) Flush() {
	if !c.decided || c.swallow {
		return
	}
	if f, ok := c.w.(http.Flusher); ok {
		f.Flush()
	}
}

func (c *challengeWriter) finish() { c.decide() }
