package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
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

type invokeVerifyKey struct{}

// invokeTarget caches a verified running container's secrets, base redactor, and keep-alive
// HTTP transport keyed by backendAddr so repeated InvokeHTTP / InvokeWorkerHTTP calls avoid
// repeated ListManaged + ContainerSecrets + DFA compile + TCP handshake overhead.
type invokeTarget struct {
	containerID  string
	backendAddr  string
	secrets      []string
	baseRedactor *redact.Redactor
	transport    *http.Transport
	verifiedAt   time.Time
}

func (d *dispatcher) invalidateInvoke(containerID string) {
	if d == nil || containerID == "" {
		return
	}
	var closed []*http.Transport
	d.invokeMu.Lock()
	for addr, t := range d.invokeByAddr {
		if t.containerID == containerID {
			delete(d.invokeByAddr, addr)
			if t.transport != nil {
				closed = append(closed, t.transport)
			}
		}
	}
	d.invokeMu.Unlock()
	for _, tr := range closed {
		tr.CloseIdleConnections()
	}
}

func (d *dispatcher) evictInvokeAddr(addr, containerID string) {
	if d == nil || addr == "" {
		return
	}
	var tr *http.Transport
	d.invokeMu.Lock()
	if cur := d.invokeByAddr[addr]; cur != nil && (containerID == "" || cur.containerID == containerID) {
		delete(d.invokeByAddr, addr)
		tr = cur.transport
	}
	d.invokeMu.Unlock()
	if tr != nil {
		tr.CloseIdleConnections()
	}
}

func newInvokeTransport() *http.Transport {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Transport{
		Proxy: nil, // never through HTTP(S)_PROXY: the target is a local backend
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			// Re-check after TCP establishment and before net/http writes any request bytes:
			// a released host port may have been assigned to another tenant since the first lookup.
			if verify, _ := ctx.Value(invokeVerifyKey{}).(func(context.Context) error); verify != nil {
				if err := verify(ctx); err != nil {
					_ = conn.Close()
					return nil, err
				}
			}
			return conn, nil
		},
		MaxIdleConns:           16,
		MaxIdleConnsPerHost:    16,
		IdleConnTimeout:        30 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
	}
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
	reqRed := func() *redact.Redactor {
		if len(vals) == 0 {
			return nil
		}
		return redact.New(vals)
	}
	if err := validateInvoke(req); err != nil {
		return fail(err, reqRed())
	}

	addr := req.GetBackendAddr()
	expectedCID := req.GetExpectedContainerId()
	now := time.Now()

	var target *invokeTarget
	d.invokeMu.Lock()
	if cur := d.invokeByAddr[addr]; cur != nil && now.Sub(cur.verifiedAt) < invokeCacheTTL {
		if expectedCID == "" || cur.containerID == expectedCID {
			target = cur
		}
	}
	d.invokeMu.Unlock()

	if target == nil {
		containers, err := d.rt.ListManaged(ctx)
		if err != nil {
			return fail(err, reqRed())
		}
		cid := ""
		for _, c := range containers {
			if invokeTargetMatches(c, req) {
				cid = c.GetContainerId()
				break
			}
		}
		if cid == "" {
			d.evictInvokeAddr(addr, "")
			return &agentpb.CommandResult{Error: errNotInstance.Error()}
		}
		var containerSecrets []string
		if cs, okCS := d.rt.(health.ContainerSecrets); okCS {
			if v, err := cs.ContainerSecrets(ctx, cid); err == nil {
				containerSecrets = v
			} else if expectedCID != "" {
				return &agentpb.CommandResult{Error: "cannot load worker response redaction context"}
			}
		}
		var baseRed *redact.Redactor
		if len(containerSecrets) > 0 {
			baseRed = redact.New(containerSecrets)
		}
		fresh := &invokeTarget{
			containerID:  cid,
			backendAddr:  addr,
			secrets:      containerSecrets,
			baseRedactor: baseRed,
			verifiedAt:   now,
		}
		var oldTr *http.Transport
		d.invokeMu.Lock()
		if d.invokeByAddr == nil {
			d.invokeByAddr = map[string]*invokeTarget{}
		}
		if prev := d.invokeByAddr[addr]; prev != nil {
			if prev.containerID == cid && prev.transport != nil {
				fresh.transport = prev.transport
			} else if prev.transport != nil {
				oldTr = prev.transport
			}
		}
		if fresh.transport == nil {
			fresh.transport = newInvokeTransport()
		}
		d.invokeByAddr[addr] = fresh
		d.invokeMu.Unlock()
		if oldTr != nil {
			oldTr.CloseIdleConnections()
		}
		target = fresh
	}

	var red *redact.Redactor
	if len(vals) == 0 {
		red = target.baseRedactor
	} else if len(target.secrets) == 0 {
		red = redact.New(vals)
	} else {
		merged := make([]string, 0, len(vals)+len(target.secrets))
		merged = append(merged, vals...)
		merged = append(merged, target.secrets...)
		red = redact.New(merged)
	}

	var verify func(context.Context) error
	if expectedCID != "" {
		verify = func(ctx context.Context) error {
			current, err := d.rt.ListManaged(ctx)
			if err != nil {
				return errNotInstance
			}
			for _, c := range current {
				if invokeTargetMatches(c, req) {
					return nil
				}
			}
			return errNotInstance
		}
	}

	result, hadTransportErr := doInvokeWithTransport(ctx, req, red, target.transport, verify)
	if hadTransportErr {
		d.evictInvokeAddr(addr, target.containerID)
	}
	result.ContainerId = target.containerID
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_InvokeHttp{InvokeHttp: result}}
}

func invokeTargetMatches(c *agentpb.RunningContainer, req *agentpb.InvokeHTTP) bool {
	return c.GetBackendAddr() != "" && c.GetBackendAddr() == req.GetBackendAddr() && c.GetState() == "running" && (req.GetExpectedContainerId() == "" || c.GetContainerId() == req.GetExpectedContainerId())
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
	tr := newInvokeTransport()
	defer tr.CloseIdleConnections()
	res, _ := doInvokeWithTransport(ctx, req, red, tr, verify)
	return res
}

func doInvokeWithTransport(ctx context.Context, req *agentpb.InvokeHTTP, red *redact.Redactor, tr *http.Transport, verify func(context.Context) error) (*agentpb.InvokeHTTPResult, bool) {
	timeout := time.Duration(req.GetTimeoutMs()) * time.Millisecond
	if timeout <= 0 {
		timeout = invokeDefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if verify != nil {
		ctx = context.WithValue(ctx, invokeVerifyKey{}, verify)
	}
	cl := &http.Client{
		Transport:     tr,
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
		return res, false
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
		return res, true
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
	return res, false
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
