package edge

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/errorpage"
	"github.com/evumi/berth/internal/wafwire"
)

type responseWAF interface {
	InspectResponse(context.Context, wafwire.Response) (wafwire.Verdict, error)
	Release(context.Context, wafwire.Release)
}
type wafResponseKey struct{}
type wafResponseState struct {
	token string
	ready bool
}

var errWAFBlocked = errors.New("WAF response blocked")
var errWAFUnavailable = errors.New("WAF response inspection unavailable")

// WAF is an out-of-process inspector. Edge never imports the engine.
type WAF interface {
	Configure(context.Context, []core.WAFProfile) error
	Inspect(context.Context, wafwire.Request) (wafwire.Verdict, error)
	Event(core.WAFEvent)
}

func (s *Server) inspectWAF(w http.ResponseWriter, r *http.Request, e *hostEntry, rid string) bool {
	p := e.waf
	if p == nil || e.cfg.GetWake() {
		return true
	}
	unavailable := func() bool {
		if !p.FailClosed {
			return true
		}
		errorpage.Write(w, r, errorpage.Page{Kind: errorpage.WAFUnavailable, RequestID: rid})
		return false
	}
	if s.cfg.WAF == nil {
		return unavailable()
	}
	// Bound work before buffering bodies; exhausted inspectors cannot allocate an unbounded queue.
	select {
	case s.wafSlots <- struct{}{}:
		defer func() { <-s.wafSlots }()
	default:
		return unavailable()
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(p.TimeoutMS)*time.Millisecond)
	defer cancel()
	clientIP, trustedCF := wafClientIP(r, p.ClientIP)
	if p.ClientIP.Mode == "cloudflare" && !trustedCF {
		r.Header.Del("CF-Connecting-IP")
	}
	req := wafwire.Request{ProfileID: p.ID, RequestID: rid, Method: r.Method, URI: r.URL.RequestURI(), Protocol: r.Proto, Host: r.Host, ClientIP: clientIP, Headers: r.Header.Clone()}
	// The WAF has no reason to see gate credentials or the share token.
	clean := r.Clone(ctx)
	clean.Header = req.Headers
	stripGateCookies(clean)
	req.URI = r.URL.EscapedPath()
	query, _, _ := cutParam(r.URL.RawQuery, ShareParam)
	if query != "" {
		req.URI += "?" + query
	}
	var saved []byte
	if r.Body != nil && p.BodyLimitKB > 0 {
		// Slow clients must not hold a buffer forever. A failed deadline setup is handled safely.
		controller := http.NewResponseController(w)
		if err := controller.SetReadDeadline(time.Now().Add(time.Duration(p.TimeoutMS) * time.Millisecond)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return unavailable()
		}
		var err error
		saved, err = io.ReadAll(io.LimitReader(r.Body, int64(p.BodyLimitKB*1024)+1))
		_ = controller.SetReadDeadline(time.Time{})
		original := r.Body
		r.Body = &replayedBody{Reader: io.MultiReader(bytes.NewReader(saved), original), Closer: original}
		if err != nil {
			http.Error(w, "request body unavailable", http.StatusRequestTimeout)
			return false
		}
		req.Truncated = len(saved) > p.BodyLimitKB*1024
		req.Body = saved[:min(len(saved), p.BodyLimitKB*1024)]
	}
	state, _ := r.Context().Value(wafResponseKey{}).(*wafResponseState)
	if state != nil {
		req.Transaction = state.token
	}
	v, err := s.cfg.WAF.Inspect(ctx, req)
	if err != nil {
		return unavailable()
	}
	if state != nil {
		state.ready = true
	}
	if v.Action == "log" || v.Action == "block" {
		// Paths and parameter names may themselves carry secrets; only fixed rule IDs leave the node.
		s.cfg.WAF.Event(core.WAFEvent{At: s.cfg.Now().UTC(), RequestID: rid, OrgID: e.cfg.GetOrgId(), EnvironmentID: e.cfg.GetEnvId(), ServiceID: e.cfg.GetServiceId(), Host: e.cfg.GetHost(), Method: r.Method, ClientIP: clientIP, Action: v.Action, Matches: v.Matches})
	}
	if v.Action == "block" && p.Block {
		errorpage.Write(w, r, errorpage.Page{Kind: errorpage.WAFBlocked, RequestID: rid})
		return false
	}
	return true
}

type replayedBody struct {
	io.Reader
	io.Closer
}

func wafClientIP(r *http.Request, c core.WAFClientIP) (string, bool) {
	remote, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		remote = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(remote)
	if err != nil {
		return "", false
	}
	peer = peer.Unmap()
	// Only the node-local Traefik may supply the chain. Never trust an external caller of edge.
	if !peer.IsLoopback() {
		return peer.String(), false
	}
	chain := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
	if len(chain) > 0 {
		if a, e := netip.ParseAddr(strings.TrimSpace(chain[len(chain)-1])); e == nil {
			peer = a.Unmap()
		} else {
			return peer.String(), false
		}
	}
	trusted := func(a netip.Addr) bool {
		for _, s := range c.TrustedCIDRs {
			p, e := netip.ParsePrefix(s)
			if e == nil && p.Contains(a) {
				return true
			}
		}
		return false
	}
	if c.Mode == "direct" || !trusted(peer) {
		return peer.String(), false
	}
	header := c.Header
	if c.Mode == "cloudflare" {
		header = "CF-Connecting-IP"
	}
	value := r.Header.Get(header)
	if header == "X-Forwarded-For" {
		for i := len(chain) - 1; i >= 0; i-- {
			a, e := netip.ParseAddr(strings.TrimSpace(chain[i]))
			if e != nil {
				return peer.String(), false
			}
			a = a.Unmap()
			if !trusted(a) {
				return a.String(), false
			}
		}
		return peer.String(), false
	}
	if len(r.Header.Values(header)) != 1 {
		return peer.String(), false
	}
	if a, e := netip.ParseAddr(strings.TrimSpace(value)); e == nil {
		return a.Unmap().String(), c.Mode == "cloudflare"
	}
	return peer.String(), false
}
func decodeWAF(b []byte) (*core.WAFProfile, error) {
	if len(b) == 0 {
		return nil, nil
	}
	if len(b) > 64<<10 {
		return nil, errors.New("WAF profile too large")
	}
	var p core.WAFProfile
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, errors.New("invalid WAF profile")
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return &p, nil
}

// The lifetime follows the upstream request; a ten-minute engine lease is a crash cleanup bound.
func (s *Server) prepareWAFResponse(r *http.Request, e *hostEntry) (*http.Request, func()) {
	p := e.waf
	if p == nil || !p.ResponseHeaders || e.cfg.GetWake() {
		return r, func() {}
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return r, func() {}
	}
	state := &wafResponseState{token: hex.EncodeToString(b)}
	r = r.WithContext(context.WithValue(r.Context(), wafResponseKey{}, state))
	return r, func() {
		if inspector, ok := s.cfg.WAF.(responseWAF); ok {
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(p.TimeoutMS)*time.Millisecond)
			defer cancel()
			inspector.Release(ctx, wafwire.Release{Transaction: state.token, ProfileID: p.ID})
		}
	}
}
func (s *Server) inspectWAFResponse(r *http.Request, resp *http.Response, e *hostEntry, rid string) error {
	p := e.waf
	if p == nil || !p.ResponseHeaders || e.cfg.GetWake() || resp.StatusCode == 101 {
		return nil
	}
	unavailable := func() error {
		if p.FailClosed {
			return errWAFUnavailable
		}
		return nil
	}
	state, _ := r.Context().Value(wafResponseKey{}).(*wafResponseState)
	inspector, ok := s.cfg.WAF.(responseWAF)
	if !ok || state == nil || !state.ready {
		return unavailable()
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(p.TimeoutMS)*time.Millisecond)
	defer cancel()
	v, err := inspector.InspectResponse(ctx, wafwire.Response{Transaction: state.token, ProfileID: p.ID, Status: resp.StatusCode, Protocol: resp.Proto, Headers: resp.Header.Clone()})
	if err != nil {
		return unavailable()
	}
	if v.Action == "log" || v.Action == "block" {
		ip, _ := wafClientIP(r, p.ClientIP)
		s.cfg.WAF.Event(core.WAFEvent{At: s.cfg.Now().UTC(), RequestID: rid, OrgID: e.cfg.GetOrgId(), EnvironmentID: e.cfg.GetEnvId(), ServiceID: e.cfg.GetServiceId(), Host: e.cfg.GetHost(), Method: r.Method, ClientIP: ip, Action: v.Action, Matches: v.Matches})
	}
	if v.Action == "block" && p.Block {
		return errWAFBlocked
	}
	return nil
}
