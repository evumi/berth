package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agent/health"
	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
)

// InvokeHTTP limits.
const (
	invokeMaxBody        = 1 << 20
	invokeDefaultTimeout = 30 * time.Second
	invokeMaxTimeout     = 15 * time.Minute
	invokeSnippet        = 4 << 10
	invokeDrain          = 1 << 20 // read past the snippet so the server is not cut off mid-write
	invokeCacheTTL       = 15 * time.Second
)

// errNotInstance: the SSRF guard refused the backend address.
var errNotInstance = errors.New("backend_addr is not the address of a running instance on this node")

// invokeTarget caches what a container's responses are redacted with, by backend address, so
// repeated invocations skip the engine's inspect and the redactor's compilation. It never
// vouches for the address: every connection checks its owner again.
type invokeTarget struct {
	containerID  string
	secrets      []string
	baseRedactor *redact.Redactor
	verifiedAt   time.Time
}

func (d *dispatcher) invalidateInvoke(containerID string) {
	if d == nil || containerID == "" {
		return
	}
	d.invokeMu.Lock()
	defer d.invokeMu.Unlock()
	for addr, t := range d.invokeByAddr {
		if t.containerID == containerID {
			delete(d.invokeByAddr, addr)
		}
	}
}

func (d *dispatcher) cachedInvokeTarget(addr, expectedCID string) *invokeTarget {
	d.invokeMu.Lock()
	defer d.invokeMu.Unlock()
	t := d.invokeByAddr[addr]
	if t == nil || time.Since(t.verifiedAt) >= invokeCacheTTL || (expectedCID != "" && t.containerID != expectedCID) {
		return nil
	}
	return t
}

func (d *dispatcher) storeInvokeTarget(addr string, t *invokeTarget) {
	d.invokeMu.Lock()
	defer d.invokeMu.Unlock()
	if d.invokeByAddr == nil {
		d.invokeByAddr = map[string]*invokeTarget{}
	}
	for a, old := range d.invokeByAddr { // a missed stop event must not keep secrets around
		if time.Since(old.verifiedAt) >= invokeCacheTTL {
			delete(d.invokeByAddr, a)
		}
	}
	d.invokeByAddr[addr] = t
}

// invokeHTTP is InvokeHTTP. The only reachable targets are the published backend addresses of
// running managed containers on this node, so the panel (or anyone who could forge a command)
// cannot use the agent to reach another host or port. ok=false only for a refused request;
// a response of any status, a timeout or a connection error is a result.
func (d *dispatcher) invokeHTTP(ctx context.Context, req *agentpb.InvokeHTTP) *agentpb.CommandResult {
	var vals []string
	for k, v := range req.GetHeaders() {
		if secretHeader(k) {
			vals = append(vals, v)
		}
	}
	if err := validateInvoke(req); err != nil {
		return fail(err, redact.New(vals))
	}
	if t := d.cachedInvokeTarget(req.GetBackendAddr(), req.GetExpectedContainerId()); t != nil {
		if result, owned := d.invokeOn(ctx, req, t, vals); owned {
			return result
		}
		// The address changed hands since the last call and nothing was sent: look it up afresh.
		d.invalidateInvoke(t.containerID)
	}
	t, refused := d.lookupInvokeTarget(ctx, req, vals)
	if refused != nil {
		return refused
	}
	result, _ := d.invokeOn(ctx, req, t, vals)
	return result
}

func (d *dispatcher) lookupInvokeTarget(ctx context.Context, req *agentpb.InvokeHTTP, vals []string) (*invokeTarget, *agentpb.CommandResult) {
	containers, err := d.rt.ListManaged(ctx)
	if err != nil {
		return nil, fail(err, redact.New(vals))
	}
	t := &invokeTarget{verifiedAt: time.Now()}
	for _, c := range containers {
		if invokeTargetMatches(c, req.GetBackendAddr(), req.GetExpectedContainerId()) {
			t.containerID = c.GetContainerId()
			break
		}
	}
	if t.containerID == "" {
		return nil, &agentpb.CommandResult{Error: errNotInstance.Error()}
	}
	if cs, okCS := d.rt.(health.ContainerSecrets); okCS {
		v, err := cs.ContainerSecrets(ctx, t.containerID)
		if err != nil {
			if req.GetExpectedContainerId() != "" {
				return nil, &agentpb.CommandResult{Error: "cannot load worker response redaction context"}
			}
			return t, nil // not cached: the next call tries to load them again
		}
		t.secrets, t.baseRedactor = v, redact.New(v)
	}
	d.storeInvokeTarget(req.GetBackendAddr(), t)
	return t, nil
}

// invokeOn sends the request to t's container. owned is false when the address no longer
// belongs to it; nothing was sent then.
func (d *dispatcher) invokeOn(ctx context.Context, req *agentpb.InvokeHTTP, t *invokeTarget, vals []string) (_ *agentpb.CommandResult, owned bool) {
	red := t.baseRedactor
	if len(vals) > 0 {
		red = redact.New(append(slices.Clone(vals), t.secrets...))
	}
	var lost atomic.Bool
	result := doInvoke(ctx, req, red, func(ctx context.Context) error {
		current, err := d.rt.ListManaged(ctx)
		if err == nil {
			for _, c := range current {
				if invokeTargetMatches(c, req.GetBackendAddr(), t.containerID) {
					return nil
				}
			}
			lost.Store(true)
		}
		return errNotInstance
	})
	result.ContainerId = t.containerID
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_InvokeHttp{InvokeHttp: result}}, !lost.Load()
}

func invokeTargetMatches(c *agentpb.RunningContainer, addr, containerID string) bool {
	return c.GetBackendAddr() != "" && c.GetBackendAddr() == addr && c.GetState() == "running" && (containerID == "" || c.GetContainerId() == containerID)
}

func validateInvoke(req *agentpb.InvokeHTTP) error {
	switch req.GetMethod() {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead, http.MethodOptions:
	default:
		return errors.New("method must be GET, POST, PUT, PATCH, DELETE, HEAD or OPTIONS")
	}
	p := req.GetPath()
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || len(p) > 8192 {
		return errors.New("path must start with a single /")
	}
	for _, r := range p {
		if r <= ' ' || r == 0x7f || r == '\\' || r == '#' {
			return errors.New("path must not contain spaces, control characters, '\\' or '#'")
		}
	}
	if _, _, err := net.SplitHostPort(req.GetBackendAddr()); err != nil {
		return errors.New("backend_addr must be host:port")
	}
	if len(req.GetBody()) > invokeMaxBody {
		return errors.New("body is larger than 1 MiB")
	}
	if t := req.GetTimeoutMs(); t < 0 || time.Duration(t)*time.Millisecond > invokeMaxTimeout {
		return errors.New("timeout_ms must be at most 15 minutes")
	}
	for k, v := range req.GetHeaders() {
		if strings.EqualFold(k, "Host") || strings.EqualFold(k, "Content-Length") || strings.EqualFold(k, "Transfer-Encoding") {
			return fmt.Errorf("header %q cannot be set", k)
		}
		if strings.ContainsAny(k, " \r\n:\x00") || k == "" || strings.ContainsAny(v, "\r\n\x00") {
			return errors.New("invalid header")
		}
	}
	return nil
}

func doInvoke(ctx context.Context, req *agentpb.InvokeHTTP, red *redact.Redactor, verify func(context.Context) error) *agentpb.InvokeHTTPResult {
	timeout := time.Duration(req.GetTimeoutMs()) * time.Millisecond
	if timeout <= 0 {
		timeout = invokeDefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dialer.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		// Re-check after TCP establishment and before net/http writes any request bytes:
		// a released host port may have been assigned to another tenant since the first lookup.
		if err := verify(ctx); err != nil {
			_ = conn.Close()
			return nil, err
		}
		return conn, nil
	}
	cl := &http.Client{
		Transport: &http.Transport{
			Proxy:       nil, // never through HTTP(S)_PROXY: the target is a local backend
			DialContext: dial,
			// A kept connection the app is closing fails a POST, and net/http silently sends a
			// GET again: a cron job (often a GET) must run once.
			DisableKeepAlives:      true,
			MaxResponseHeaderBytes: 64 << 10,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	start := time.Now()
	res := &agentpb.InvokeHTTPResult{}
	var body io.Reader
	if len(req.GetBody()) > 0 {
		body = bytes.NewReader(req.GetBody())
	}
	hr, err := http.NewRequestWithContext(ctx, req.GetMethod(), "http://"+req.GetBackendAddr()+req.GetPath(), body)
	if err != nil {
		res.Error = red.String(err.Error())
		return res
	}
	for k, v := range req.GetHeaders() {
		hr.Header.Set(k, v)
	}
	if hr.Header.Get("User-Agent") == "" {
		hr.Header.Set("User-Agent", "Berth")
	}
	resp, err := cl.Do(hr)
	if err != nil {
		res.DurationMs = time.Since(start).Milliseconds()
		if ctx.Err() == context.DeadlineExceeded {
			res.Error = fmt.Sprintf("no response within %s", timeout)
		} else {
			res.Error = red.String(err.Error())
		}
		return res
	}
	defer resp.Body.Close()
	// Read past the snippet by the longest secret, redact, then cut: a secret that straddles
	// the cut is still replaced whole.
	snip, _ := io.ReadAll(io.LimitReader(resp.Body, int64(invokeSnippet+red.MaxLen())))
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, invokeDrain))
	res.DurationMs = time.Since(start).Milliseconds()
	res.Status = int32(resp.StatusCode)
	res.Headers = map[string]string{}
	headerBytes := 0
	for name, values := range resp.Header {
		if len(res.Headers) >= 64 || headerBytes >= 16<<10 {
			break
		}
		if secretHeader(name) || strings.EqualFold(name, "Set-Cookie") {
			res.Headers[name] = "***"
			headerBytes += len(name) + 3
			continue
		}
		value := red.String(strings.Join(values, ", "))
		if len(value) > invokeSnippet {
			value = value[:invokeSnippet]
		}
		res.Headers[name] = value
		headerBytes += len(name) + len(value)
	}
	snip = red.Redact(snip)
	if len(snip) > invokeSnippet {
		snip = snip[:invokeSnippet]
	}
	res.BodySnippet = snip
	return res
}

// secretHeader: header values the agent redacts from the result. Only credentials: redacting
// e.g. Berth-Source: cron would mangle every "cron" in the snippet.
func secretHeader(name string) bool {
	n := strings.ToLower(name)
	if n == "authorization" || n == "proxy-authorization" || n == "cookie" {
		return true
	}
	for _, w := range []string{"secret", "token", "signature", "password", "auth", "key"} {
		if strings.Contains(n, w) {
			return true
		}
	}
	return false
}
