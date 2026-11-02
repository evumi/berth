// Package handoff holds new HTTP requests while an operator moves a single-writer panel.
// It never replays an attempted upstream request or substitutes a maintenance response.
package handoff

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

const BridgeHeader = "X-Berth-Handoff-Bridge"

type Target struct {
	URL         string `json:"url"`
	DialAddress string `json:"dial_address,omitempty"`
	BridgeToken string `json:"bridge_token,omitempty"`
}

type Config struct {
	Listen         string            `json:"listen"`
	AdminSocket    string            `json:"admin_socket"`
	StateFile      string            `json:"state_file"`
	InitialTarget  string            `json:"initial_target"`
	Targets        map[string]Target `json:"targets"`
	MaxWaiting     int               `json:"max_waiting"`
	MaxWaitSeconds int               `json:"max_wait_seconds"`
	// Logger receives one redacted record per failed upstream request; nil uses slog.Default.
	Logger *slog.Logger `json:"-"`
}

type State struct {
	Target  string `json:"target"`
	Paused  bool   `json:"paused"`
	Active  int    `json:"active"`
	Waiting int    `json:"waiting"`
}

type Proxy struct {
	mu         sync.Mutex
	state      State
	changed    chan struct{}
	proxies    map[string]*httputil.ReverseProxy
	targets    map[string]Target
	transports map[string]*http.Transport
	stateFile  string
	maxWaiting int
	maxWait    time.Duration
	log        *slog.Logger
}

func New(c Config) (*Proxy, error) {
	if c.MaxWaiting <= 0 {
		c.MaxWaiting = 1024
	}
	if c.MaxWaitSeconds <= 0 {
		c.MaxWaitSeconds = 90
	}
	p := &Proxy{state: State{Target: c.InitialTarget}, changed: make(chan struct{}), proxies: map[string]*httputil.ReverseProxy{}, targets: c.Targets, transports: map[string]*http.Transport{}, stateFile: c.StateFile, maxWaiting: c.MaxWaiting, maxWait: time.Duration(c.MaxWaitSeconds) * time.Second, log: c.Logger}
	if p.log == nil {
		p.log = slog.Default()
	}
	for name, t := range c.Targets {
		u, err := url.Parse(t.URL)
		if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
			return nil, errors.New("target must be an HTTP origin without credentials or a path")
		}
		if u.Scheme != "https" {
			ip := net.ParseIP(u.Hostname())
			if u.Scheme != "http" || ip == nil || !ip.IsLoopback() {
				return nil, errors.New("plaintext targets must use a loopback IP")
			}
		}
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.Proxy = nil
		// The standard transport can retry idempotent requests on reused connections.
		// Even a caller-marked idempotent write must remain single-attempt during handoff.
		tr.DisableKeepAlives = true
		tr.ResponseHeaderTimeout = 60 * time.Second
		if t.DialAddress != "" {
			if u.Scheme != "https" {
				return nil, errors.New("pinned remote addresses require HTTPS")
			}
			h, _, err := net.SplitHostPort(t.DialAddress)
			if err != nil || net.ParseIP(h) == nil {
				return nil, errors.New("dial address must be an IP and port")
			}
			d := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
			tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				return d.DialContext(ctx, network, t.DialAddress)
			}
		}
		rp := &httputil.ReverseProxy{Transport: tr, FlushInterval: -1, Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(u)
			r.Out.Host = r.In.Host
			// The listener is loopback-only and receives requests from the local ingress.
			for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
				r.Out.Header.Del(h)
				if v := r.In.Header.Get(h); v != "" {
					r.Out.Header.Set(h, v)
				}
			}
			r.Out.Header.Del(BridgeHeader)
			if t.BridgeToken != "" {
				r.Out.Header.Set(BridgeHeader, t.BridgeToken)
			}
		}, ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			p.upstreamFailed(r, name, u.Host, t.DialAddress, err)
			http.Error(w, "panel upstream unavailable; request was not replayed", http.StatusBadGateway)
		}}
		p.proxies[name] = rp
		p.transports[name] = tr
	}
	if c.StateFile != "" {
		b, err := os.ReadFile(c.StateFile)
		if err == nil {
			if err = json.Unmarshal(b, &p.state); err != nil {
				return nil, errors.New("invalid persisted handoff state")
			}
			p.state.Active = 0
			p.state.Waiting = 0
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	if p.proxies[p.state.Target] == nil {
		return nil, errors.New("initial or persisted target is not configured")
	}
	return p, nil
}

func (p *Proxy) Snapshot() State { p.mu.Lock(); defer p.mu.Unlock(); return p.state }

func (p *Proxy) persist(s State) error {
	if p.stateFile == "" {
		return nil
	}
	b, _ := json.Marshal(State{Target: s.Target, Paused: s.Paused})
	f, err := os.CreateTemp(filepath.Dir(p.stateFile), ".handoff-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	cerr := f.Close()
	if err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(name, p.stateFile); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(p.stateFile))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func (p *Proxy) Pause() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.state
	s.Paused = true
	if err := p.persist(s); err != nil {
		return err
	}
	p.state.Paused = true
	return nil
}

// Resume requires an explicit ready target and a drained predecessor. Probing the target
// does not authorize a switch: the operator must first stop the old SQLite writer.
func (p *Proxy) Resume(ctx context.Context, target string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.state.Paused || p.state.Active != 0 {
		return errors.New("pause and drain active requests before resuming")
	}
	t, ok := p.targets[target]
	if !ok {
		return errors.New("target is not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.URL+"/api/v1/setup", nil)
	if err != nil {
		return err
	}
	if t.BridgeToken != "" {
		req.Header.Set(BridgeHeader, t.BridgeToken)
	}
	res, err := p.transports[target].RoundTrip(req)
	if err != nil {
		return errors.New("target readiness probe failed")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("target readiness returned HTTP %d", res.StatusCode)
	}
	s := p.state
	s.Paused = false
	s.Target = target
	if err := p.persist(s); err != nil {
		return err
	}
	p.state.Target = target
	p.state.Paused = false
	close(p.changed)
	p.changed = make(chan struct{})
	return nil
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	if p.state.Paused {
		if p.state.Waiting >= p.maxWaiting {
			p.mu.Unlock()
			http.Error(w, "handoff queue full", http.StatusServiceUnavailable)
			return
		}
		p.state.Waiting++
		timer := time.NewTimer(p.maxWait)
		for p.state.Paused {
			ch := p.changed
			p.mu.Unlock()
			select {
			case <-r.Context().Done():
				p.mu.Lock()
				p.state.Waiting--
				p.mu.Unlock()
				timer.Stop()
				return
			case <-timer.C:
				p.mu.Lock()
				p.state.Waiting--
				p.mu.Unlock()
				http.Error(w, "handoff wait budget exceeded", http.StatusGatewayTimeout)
				return
			case <-ch:
			}
			p.mu.Lock()
		}
		timer.Stop()
		p.state.Waiting--
	}
	rp := p.proxies[p.state.Target]
	p.state.Active++
	p.mu.Unlock()
	defer func() { p.mu.Lock(); p.state.Active--; p.mu.Unlock() }()
	rp.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), sentAtKey{}, time.Now())))
}

type sentAtKey struct{}

// upstreamFailed records why a forwarded request got a 502, so an operator can tell a dial
// timeout on the mesh from a TLS failure or a reset mid-response. The record names the
// configured target and the method only: no path, query, headers, body or raw error text,
// which may carry tokens.
func (p *Proxy) upstreamFailed(r *http.Request, target, host, dial string, err error) {
	attrs := []any{"target", target, "upstream", host, "class", classifyUpstream(err), "method", r.Method}
	if dial != "" {
		attrs = append(attrs, "dial_address", dial)
	}
	if at, ok := r.Context().Value(sentAtKey{}).(time.Time); ok {
		attrs = append(attrs, "elapsed_ms", time.Since(at).Milliseconds())
	}
	p.log.Warn("handoff upstream request failed; not replayed", attrs...)
}

// classifyUpstream names the failure stage of a proxied request without echoing the error,
// whose text can contain the request URL.
func classifyUpstream(err error) string {
	var (
		op      *net.OpError
		verify  *tls.CertificateVerificationError
		record  tls.RecordHeaderError
		alert   tls.AlertError
		timeout interface{ Timeout() bool }
	)
	switch {
	case err == nil:
		return "none"
	case errors.Is(err, context.Canceled):
		return "client_canceled"
	case errors.As(err, &op) && op.Op == "dial":
		switch {
		case op.Timeout():
			return "dial_timeout"
		case errors.Is(err, syscall.ECONNREFUSED):
			return "dial_refused"
		case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
			return "dial_unreachable"
		}
		return "dial_error"
	case errors.As(err, &verify), errors.As(err, &record), errors.As(err, &alert):
		return "tls_error"
	case err.Error() == "net/http: TLS handshake timeout":
		return "tls_handshake_timeout"
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		return "connection_reset"
	// An early upstream close can race the request writer; Linux's readfrom path
	// then wraps net.ErrClosed instead of returning EOF or a connection reset.
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, net.ErrClosed):
		return "upstream_closed"
	case err.Error() == "net/http: timeout awaiting response headers":
		return "response_header_timeout"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &timeout) && timeout.Timeout():
		return "timeout"
	}
	return "other"
}

// Admin is served only on a mode-0600 Unix socket, never on the ingress listener.
func (p *Proxy) Admin() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(p.Snapshot())
	})
	m.HandleFunc("POST /pause", func(w http.ResponseWriter, r *http.Request) {
		if err := p.Pause(); err != nil {
			http.Error(w, "cannot persist pause", 500)
			return
		}
		json.NewEncoder(w).Encode(p.Snapshot())
	})
	m.HandleFunc("POST /resume", func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Target string `json:"target"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&b) != nil {
			http.Error(w, "invalid request", 400)
			return
		}
		if err := p.Resume(r.Context(), b.Target); err != nil {
			http.Error(w, err.Error(), 409)
			return
		}
		json.NewEncoder(w).Encode(p.Snapshot())
	})
	return m
}

func Serve(ctx context.Context, c Config) error {
	h, _, err := net.SplitHostPort(c.Listen)
	if err != nil || !net.ParseIP(h).IsLoopback() {
		return errors.New("ingress listener must bind a loopback IP")
	}
	p, err := New(c)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(c.AdminSocket) {
		return errors.New("admin socket must be an absolute path")
	}
	parent, err := os.Stat(filepath.Dir(c.AdminSocket))
	if err != nil {
		return err
	}
	if !parent.IsDir() || parent.Mode().Perm()&0077 != 0 {
		return errors.New("admin socket directory must be private (mode 0700)")
	}
	l, err := net.Listen("tcp", c.Listen)
	if err != nil {
		return err
	}
	defer l.Close()
	// Claim the ingress port before removing an orphaned control socket. A killed helper
	// leaves the pathname behind; a live helper must never lose its control endpoint.
	if info, statErr := os.Lstat(c.AdminSocket); statErr == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return errors.New("admin socket path is not a socket")
		}
		conn, dialErr := net.DialTimeout("unix", c.AdminSocket, time.Second)
		if dialErr == nil {
			conn.Close()
			return errors.New("admin socket is already in use")
		}
		if !errors.Is(dialErr, syscall.ECONNREFUSED) {
			return errors.New("cannot verify stale admin socket")
		}
		if err = os.Remove(c.AdminSocket); err != nil {
			return err
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	u, err := net.Listen("unix", c.AdminSocket)
	if err != nil {
		return err
	}
	defer u.Close()
	if err = os.Chmod(c.AdminSocket, 0600); err != nil {
		return err
	}
	s := &http.Server{Handler: p, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second}
	a := &http.Server{Handler: p.Admin(), ReadHeaderTimeout: 5 * time.Second}
	done := make(chan error, 2)
	go func() { done <- s.Serve(l) }()
	go func() { done <- a.Serve(u) }()
	select {
	case err = <-done:
	case <-ctx.Done():
		err = ctx.Err()
	}
	s.Close()
	a.Close()
	return err
}
