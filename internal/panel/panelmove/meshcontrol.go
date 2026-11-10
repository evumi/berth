package panelmove

import (
	"net"
	"net/netip"
	"net/url"
	"strings"
)

// Headscale, the mesh's control plane, is its own process on the old panel's machine and
// does not move: every node logs in to its address, and moving it means moving that address
// with its database and keys. What a move decides is how the new panel reaches it.

// MeshControl is how a panel is configured to reach Headscale.
type MeshControl struct {
	URL         string // --headscale-url: where the panel calls Headscale's API
	LoginServer string // --headscale-login-server: where the nodes log in ("": URL)
	// Passthrough: the control node's ingress passes the public mesh names through to
	// Headscale (--headscale-public-host, --derp-host); TLSBackend is where to
	// (--headscale-tls-backend, "": the host and port of URL).
	Passthrough bool
	TLSBackend  string
}

// How the new panel reaches Headscale after a move.
const (
	MeshNone      = "none"      // no mesh is configured
	MeshUnchanged = "unchanged" // the address is not this machine's alone: it works from the target as it is
	MeshRemote    = "remote"    // the panel's address was loopback: the target uses the nodes' login server
	// MeshStranded: the public mesh names are served by the control node's ingress, which
	// passes them to a loopback address. The ingress routes follow the panel, Headscale does
	// not: after the switch the names lead nowhere, for the nodes and for the new panel.
	MeshStranded = "stranded"
	// MeshUnmanaged: the panel's address is loopback and there is no other the target could
	// use. The mesh keeps running; the new panel cannot change it.
	MeshUnmanaged = "unmanaged"
)

// MeshPlan is what a move does about Headscale: Kind, and the API address the new panel uses
// (URL; empty when it has none).
type MeshPlan struct {
	Kind string
	URL  string
}

func loopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && (addr.IsLoopback() || addr.IsUnspecified())
}

// LoopbackURL reports whether the URL names this machine itself.
func LoopbackURL(raw string) bool { return loopbackURL(raw) }

func loopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Host != "" && loopbackHost(u.Hostname())
}

// remoteAPI reports whether the panel's API key may travel to the address: https, or http
// to a private or mesh address (the same rule as the move's own bearer).
func remoteAPI(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || loopbackHost(u.Hostname()) {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	addr, err := netip.ParseAddr(u.Hostname())
	return u.Scheme == "http" && err == nil && (addr.IsPrivate() || netip.MustParsePrefix("100.64.0.0/10").Contains(addr))
}

// Plan is what moving the panel away from Headscale's machine means for the mesh.
func (m MeshControl) Plan() MeshPlan {
	if m.URL == "" {
		return MeshPlan{Kind: MeshNone}
	}
	if m.Passthrough {
		backend := m.TLSBackend
		if backend == "" {
			if u, err := url.Parse(m.URL); err == nil {
				backend = u.Host
			}
		}
		host := backend
		if h, _, err := net.SplitHostPort(backend); err == nil {
			host = h
		}
		if loopbackHost(host) {
			return MeshPlan{Kind: MeshStranded}
		}
	}
	if !loopbackURL(m.URL) {
		return MeshPlan{Kind: MeshUnchanged, URL: m.URL}
	}
	if login := strings.TrimRight(m.LoginServer, "/"); remoteAPI(login) {
		return MeshPlan{Kind: MeshRemote, URL: login}
	}
	return MeshPlan{Kind: MeshUnmanaged}
}

// setting is a panel setting as the old panel had it: the flag, or the environment variable
// the flag defaults to.
func (b *Bundle) setting(flag, env string) string {
	if v, ok := flagValue(b.Args, flag); ok {
		return v
	}
	return b.Env[env]
}

// present reports whether a flag or its environment variable is set to something.
func (b *Bundle) present(flag, env string) bool { return b.setting(flag, env) != "" }

// MeshControl is the old panel's Headscale configuration.
func (b *Bundle) MeshControl() MeshControl {
	return MeshControl{
		URL:         b.setting("headscale-url", "BERTH_HEADSCALE_URL"),
		LoginServer: b.setting("headscale-login-server", "BERTH_HEADSCALE_LOGIN_SERVER"),
		Passthrough: b.present("headscale-public-host", "BERTH_HEADSCALE_PUBLIC_HOST") || b.present("derp-host", "BERTH_DERP_HOST"),
		TLSBackend:  b.setting("headscale-tls-backend", "BERTH_HEADSCALE_TLS_BACKEND"),
	}
}
