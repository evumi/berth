// Package panelurl holds the panel's effective public URL (ARCHITECTURE §6 "Panel domain").
//
// The URL used to be a startup string (--panel-url). A platform admin can now bind a domain
// from the UI and switch the panel to it, so every consumer that builds a panel link at runtime
// (cookies, origin checks, the gate, the edge table, install.sh and join commands, GitHub
// links, config URLs) reads it from one Provider, which is updated atomically and tells
// subscribers when it changes. The agents' gRPC address is not a panel URL and never changes
// here.
package panelurl

import (
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
)

// State is what the effective URL is derived from.
type State struct {
	// Bootstrap is --panel-url as given ("" when unset).
	Bootstrap string
	// Local is the URL of the panel's own listener (http://<--http>), used when nothing
	// public is configured.
	Local string
	// Active is the domain the panel was switched to (https://Active), "" for none.
	Active string
	// Pending is a configured domain the panel has not switched to yet (its router and
	// certificate exist so it can be checked before the switch); "" or equal to Active when
	// nothing is pending.
	Pending string
	// HTTPSOnly redirects plain-http and IP access to https://Active (except loopback).
	HTTPSOnly bool
}

// Provider is safe for concurrent use. The zero value is not usable; call New.
type Provider struct {
	st   atomic.Pointer[State]
	mu   sync.Mutex
	subs []func()
}

// New returns a Provider for s.
func New(s State) *Provider {
	p := &Provider{}
	s = normalize(s)
	p.st.Store(&s)
	return p
}

// Static is a Provider that never changes (tests, tools).
func Static(u string) *Provider { return New(State{Bootstrap: u}) }

func normalize(s State) State {
	s.Bootstrap = strings.TrimRight(strings.TrimSpace(s.Bootstrap), "/")
	s.Local = strings.TrimRight(strings.TrimSpace(s.Local), "/")
	s.Active = host(s.Active)
	s.Pending = host(s.Pending)
	if s.Pending == s.Active {
		s.Pending = ""
	}
	return s
}

func host(h string) string { return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".") }

// State returns the current state.
func (p *Provider) State() State { return *p.st.Load() }

// Set replaces the state and notifies subscribers when anything changed.
func (p *Provider) Set(s State) {
	s = normalize(s)
	old := p.st.Swap(&s)
	if old != nil && *old == s {
		return
	}
	p.mu.Lock()
	subs := append([]func(){}, p.subs...)
	p.mu.Unlock()
	for _, f := range subs {
		f()
	}
}

// Subscribe calls f after every change. f must not block for long (it runs on the caller of
// Set); kick a goroutine or a channel for real work.
func (p *Provider) Subscribe(f func()) {
	p.mu.Lock()
	p.subs = append(p.subs, f)
	p.mu.Unlock()
}

// URL is the effective panel URL: https://<active domain>, else --panel-url, else the
// listener's URL. Never "" when Local is set.
func (p *Provider) URL() string {
	s := p.st.Load()
	switch {
	case s.Active != "":
		return "https://" + s.Active
	case s.Bootstrap != "":
		return s.Bootstrap
	}
	return s.Local
}

// Public is the panel URL for links that leave the machine (GitHub statuses and comments):
// the active domain or --panel-url, "" when neither is set.
func (p *Provider) Public() string {
	s := p.st.Load()
	if s.Active != "" {
		return "https://" + s.Active
	}
	return s.Bootstrap
}

// Host is the hostname of URL() ("" when it has none).
func (p *Provider) Host() string { return hostOf(p.URL()) }

// Hosts are the hostnames the panel serves through Traefik (routers, certificates, names no
// tenant may take): the --panel-url host, the active domain and a pending one. IP literals are
// left out (Traefik Host rules and ACME need names).
func (p *Provider) Hosts() []string {
	s := p.st.Load()
	var out []string
	add := func(h string) {
		h = host(h)
		if h == "" {
			return
		}
		if _, err := netip.ParseAddr(h); err == nil {
			return
		}
		for _, o := range out {
			if o == h {
				return
			}
		}
		out = append(out, h)
	}
	add(hostOf(s.Bootstrap))
	add(s.Active)
	add(s.Pending)
	return out
}

// Origins are the browser origins (scheme://host[:port]) the panel accepts as its own in
// origin checks: the --panel-url origin, the active domain and a pending one. Old and new are
// both accepted during a switch, so a session open on the old address keeps working.
func (p *Provider) Origins() []string {
	s := p.st.Load()
	var out []string
	if o := originOf(s.Bootstrap); o != "" {
		out = append(out, o)
	}
	for _, h := range []string{s.Active, s.Pending} {
		if h != "" {
			out = append(out, "https://"+h)
		}
	}
	return out
}

// SecureHost reports whether a request for Host header h reaches the panel over TLS: h is a
// panel hostname without an explicit port (Traefik's websecure on 443) and the panel URL for
// it is https. Plain-http access by IP or host:port (the recovery path) gets cookies without
// the Secure flag, which browsers would otherwise drop.
func (p *Provider) SecureHost(h string) bool {
	name, port := splitHost(h)
	if port != "" && port != "443" {
		return false
	}
	s := p.st.Load()
	if name == "" {
		return false
	}
	if name == s.Active || (name == s.Pending && s.Pending != "") {
		return true
	}
	u, err := url.Parse(s.Bootstrap)
	return err == nil && u.Scheme == "https" && host(u.Hostname()) == name
}

// HTTPSOnly reports the "only through the domain" option and the domain it redirects to.
func (p *Provider) HTTPSOnly() (domain string, on bool) {
	s := p.st.Load()
	return s.Active, s.HTTPSOnly && s.Active != ""
}

func hostOf(u string) string {
	pu, err := url.Parse(u)
	if err != nil || u == "" {
		return ""
	}
	return host(pu.Hostname())
}

func originOf(u string) string {
	pu, err := url.Parse(u)
	if err != nil || u == "" || pu.Host == "" {
		return ""
	}
	return pu.Scheme + "://" + strings.ToLower(pu.Host)
}

// splitHost splits a Host header into a lowercase name and a port ("" when absent).
func splitHost(h string) (string, string) {
	h = strings.TrimSpace(h)
	if n, p, err := net.SplitHostPort(h); err == nil {
		return host(n), p
	}
	return host(strings.Trim(h, "[]")), ""
}

// HSTSHeader is sent on the panel domain while "HTTPS only" is on. No includeSubDomains: the
// names under the panel domain may be tenants' and are not the panel's to pin.
const HSTSHeader = "max-age=31536000"

// Middleware applies the "only through the domain" option: requests that reach the panel
// directly by IP address, by the --panel-url host, or by the domain with an explicit port
// (the listener, not Traefik's 443) are redirected (308) to https://<domain> with the same
// path. Loopback names (localhost, 127.0.0.0/8, ::1) are never redirected: they are the
// recovery path over an SSH tunnel. Hostnames of tenants (the wake page) pass untouched, as do
// paths exempt returns true for (ACME challenges, webhooks, the config endpoint apps poll).
// HSTS is added only on https requests for the domain itself.
func (p *Provider) Middleware(next http.Handler, exempt func(*http.Request) bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		domain, on := p.HTTPSOnly()
		if !on {
			next.ServeHTTP(w, r)
			return
		}
		name, port := splitHost(r.Host)
		if name == domain && port == "" {
			if strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
				w.Header().Set("Strict-Transport-Security", HSTSHeader)
			}
			next.ServeHTTP(w, r)
			return
		}
		if loopbackName(name) || (exempt != nil && exempt(r)) || !p.panelAddress(name, port) {
			next.ServeHTTP(w, r)
			return
		}
		http.Redirect(w, r, "https://"+domain+r.URL.RequestURI(), http.StatusPermanentRedirect)
	})
}

// panelAddress reports a Host that addresses the panel itself other than through the domain.
func (p *Provider) panelAddress(name, port string) bool {
	s := p.st.Load()
	if _, err := netip.ParseAddr(name); err == nil {
		return true
	}
	if name == s.Active && port != "" {
		return true
	}
	return name != "" && name == hostOf(s.Bootstrap)
}

func loopbackName(name string) bool {
	if name == "localhost" || strings.HasSuffix(name, ".localhost") {
		return true
	}
	ip, err := netip.ParseAddr(name)
	return err == nil && ip.Unmap().IsLoopback()
}
