// Package invoke makes the HTTP requests the platform sends to app instances: queue batches,
// alarms (configsrv's dispatcher) and the InvokeHTTP command (cron HTTP targets). Requests go
// straight to a container's backend binding on this node; redirects are never followed and
// a failure to connect is told apart from a failed request, so a delivery to an instance
// that is not listening does not use up an attempt.
package invoke

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"time"
)

// Limits.
const (
	DefaultTimeout = 30 * time.Second
	MaxTimeout     = 900 * time.Second
	// MaxResponse bounds what is read of a response (the queue protocol's JSON answer).
	MaxResponse = 1 << 20
	// SnippetSize is the part of a response InvokeHTTP returns.
	SnippetSize = 4 << 10
)

// Request is one request to a backend.
type Request struct {
	Backend string // host:port
	Method  string // default POST
	Path    string // starts with /
	Header  http.Header
	Body    []byte
	Timeout time.Duration
}

// Result is what came back. Status 0 means no response: Error says why ("timeout",
// "connection_failed", "connection_reset", "bad_response", ...), and Unreachable is set when
// the connection could not be opened at all.
type Result struct {
	Status      int
	Duration    time.Duration
	Error       string
	Unreachable bool
	Body        []byte // at most MaxResponse
}

// Client is safe for concurrent use.
type Client struct {
	hc *http.Client
}

// New returns a client with its own connection pool.
func New() *Client {
	tr := &http.Transport{
		Proxy:                 nil, // never through a proxy: the backend is on this node
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       60 * time.Second,
		ResponseHeaderTimeout: 0, // the request's own timeout
		DisableCompression:    true,
	}
	return &Client{hc: &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}}
}

// Do sends the request.
func (c *Client) Do(ctx context.Context, req Request) Result {
	t := req.Timeout
	if t <= 0 {
		t = DefaultTimeout
	}
	if t > MaxTimeout {
		t = MaxTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, t)
	defer cancel()
	method := req.Method
	if method == "" {
		method = http.MethodPost
	}
	path := req.Path
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	start := time.Now()
	hr, err := http.NewRequestWithContext(ctx, method, "http://"+req.Backend+path, bytes.NewReader(req.Body))
	if err != nil {
		return Result{Error: "bad_request"}
	}
	for k, v := range req.Header {
		hr.Header[k] = v
	}
	if hr.Header.Get("User-Agent") == "" {
		hr.Header.Set("User-Agent", "berth-agent")
	}
	res, err := c.hc.Do(hr)
	if err != nil {
		r := Result{Duration: time.Since(start), Error: kind(ctx, err)}
		r.Unreachable = r.Error == "connection_failed"
		return r
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, MaxResponse))
	r := Result{Status: res.StatusCode, Duration: time.Since(start), Body: body}
	if err != nil && res.StatusCode >= 200 && res.StatusCode < 300 {
		// A 2xx whose body broke off: the answer is not trustworthy, treat it as failed.
		r.Error = kind(ctx, err)
	}
	return r
}

// kind names a transport error without addresses or other details.
func kind(ctx context.Context, err error) string {
	var op *net.OpError
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
		return "timeout"
	case errors.As(err, &op) && op.Op == "dial":
		return "connection_failed"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection_failed"
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, syscall.EPIPE):
		return "connection_reset"
	}
	return "request_failed"
}
