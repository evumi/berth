package agent

import (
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
)

// errNotInstance: the SSRF guard refused the backend address.
var errNotInstance = errors.New("backend_addr is not the address of a running instance on this node")

// invokeHTTP is InvokeHTTP. The only reachable targets are the published backend addresses of
// running managed containers on this node, looked up fresh from Docker, so the panel (or anyone
// who could forge a command) cannot use the agent to reach another host or port. ok=false only
// for a refused request; a response of any status, a timeout or a connection error is a result.
func (d *dispatcher) invokeHTTP(ctx context.Context, req *agentpb.InvokeHTTP) *agentpb.CommandResult {
	vals := make([]string, 0, len(req.GetHeaders()))
	for k, v := range req.GetHeaders() {
		if secretHeader(k) {
			vals = append(vals, v)
		}
	}
	red := redact.New(vals)
	if err := validateInvoke(req); err != nil {
		return fail(err, red)
	}
	containers, err := d.rt.ListManaged(ctx)
	if err != nil {
		return fail(err, red)
	}
	cid := ""
	for _, c := range containers {
		if c.GetBackendAddr() != "" && c.GetBackendAddr() == req.GetBackendAddr() && c.GetState() == "running" {
			cid = c.GetContainerId()
			break
		}
	}
	if cid == "" {
		return &agentpb.CommandResult{Error: errNotInstance.Error()}
	}
	if cs, okCS := d.rt.(health.ContainerSecrets); okCS {
		if v, err := cs.ContainerSecrets(ctx, cid); err == nil {
			red = redact.New(append(vals, v...))
		}
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_InvokeHttp{InvokeHttp: doInvoke(ctx, req, red)}}
}

func validateInvoke(req *agentpb.InvokeHTTP) error {
	if req.GetMethod() != http.MethodGet && req.GetMethod() != http.MethodPost {
		return fmt.Errorf("method %q is not allowed (GET or POST)", req.GetMethod())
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

func doInvoke(ctx context.Context, req *agentpb.InvokeHTTP, red *redact.Redactor) *agentpb.InvokeHTTPResult {
	timeout := time.Duration(req.GetTimeoutMs()) * time.Millisecond
	if timeout <= 0 {
		timeout = invokeDefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cl := &http.Client{
		Transport: &http.Transport{
			Proxy:             nil, // never through HTTP(S)_PROXY: the target is a local backend
			DialContext:       (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	start := time.Now()
	res := &agentpb.InvokeHTTPResult{}
	var body io.Reader
	if len(req.GetBody()) > 0 {
		body = strings.NewReader(string(req.GetBody()))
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
