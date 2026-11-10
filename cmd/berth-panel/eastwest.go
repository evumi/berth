package main

// ---------- east-west proxies and multi-ingress routing (owner: orchestrator) ----------

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/eastwest"
	"github.com/evumi/berth/internal/panel/panelmove"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/store"
)

type edgeFlags struct {
	headscaleHost    string
	derpHost         string
	headscaleBackend string
	// headscaleContainer names the Headscale container on the panel's machine, for a panel
	// move that takes it along.
	headscaleContainer string
}

func (e *edgeFlags) container() string {
	if e.headscaleContainer == "" {
		return panelmove.DefaultHeadscaleContainer
	}
	return e.headscaleContainer
}

func (e *edgeFlags) register() {
	flag.StringVar(&e.headscaleHost, "headscale-public-host", os.Getenv("BERTH_HEADSCALE_PUBLIC_HOST"),
		"public hostname of Headscale's control endpoint (e.g. mesh.example.com); Traefik on the control node passes TLS for it through to Headscale")
	flag.StringVar(&e.derpHost, "derp-host", os.Getenv("BERTH_DERP_HOST"),
		"public hostname of Headscale's embedded DERP (e.g. derp.example.com); TLS passthrough like --headscale-public-host")
	flag.StringVar(&e.headscaleBackend, "headscale-tls-backend", os.Getenv("BERTH_HEADSCALE_TLS_BACKEND"),
		"host:port of Headscale's TLS listener as Traefik on the control node dials it (default: host:port of --headscale-url)")
	flag.StringVar(&e.headscaleContainer, "headscale-container", os.Getenv("BERTH_HEADSCALE_CONTAINER"),
		"name of the Headscale container on the panel's machine (default "+panelmove.DefaultHeadscaleContainer+"); a panel move takes it along to the new machine")
}

// passthrough returns the SNI passthrough routes for the control node's Traefik.
func (e *edgeFlags) passthrough(headscaleURL string) ([]routing.Passthrough, error) {
	if e.headscaleHost == "" && e.derpHost == "" {
		return nil, nil
	}
	backend := e.headscaleBackend
	if backend == "" {
		u, err := url.Parse(headscaleURL)
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("--headscale-public-host/--derp-host need --headscale-tls-backend (or --headscale-url)")
		}
		backend = u.Host
		if u.Port() == "" {
			port := "443"
			if u.Scheme == "http" {
				port = "80"
			}
			backend = net.JoinHostPort(u.Hostname(), port)
		}
	}
	var ps []routing.Passthrough
	if e.headscaleHost != "" {
		ps = append(ps, routing.Passthrough{Name: "headscale", Host: e.headscaleHost, Backend: backend})
	}
	if e.derpHost != "" {
		ps = append(ps, routing.Passthrough{Name: "derp", Host: e.derpHost, Backend: backend})
	}
	return ps, routing.ValidatePassthrough(ps)
}

// panelBackends derives how Traefik reaches the panel from --http:
//
//	--http 127.0.0.1:7000  (default) every Traefik uses it: right for one ingress node, the
//	                       control node; other ingress nodes cannot reach it (warned).
//	--http <mesh IP>:7000  every ingress node uses the mesh address (the control node's
//	                       own Traefik too). The mesh ACL then opens the port to ingress nodes.
//	--http 0.0.0.0:7000    the control node uses loopback, the others the control node's
//	                       mesh IP; keep the port firewalled from the internet.
func panelBackends(httpAddr string) (local, remote string, remotePort int) {
	host, port, err := net.SplitHostPort(httpAddr)
	if err != nil {
		return "http://" + httpAddr, "", 0
	}
	ip, perr := netip.ParseAddr(host)
	switch {
	case host == "" || (perr == nil && ip.IsUnspecified()):
		p, _ := strconv.Atoi(port)
		return "http://" + net.JoinHostPort("127.0.0.1", port), "", p
	case perr == nil && ip.IsLoopback(), host == "localhost":
		return "http://" + httpAddr, "", 0
	default:
		return "http://" + httpAddr, "http://" + httpAddr, 0
	}
}

// isControlNode reports whether a node runs on the panel host: its backend IP (loopback on a
// single host, the mesh IP otherwise) is one of this host's addresses.
func isControlNode(n core.Node) bool {
	ip, err := netip.ParseAddr(n.BackendIP)
	if err != nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil && p.Addr().Unmap() == ip.Unmap() {
			return true
		}
	}
	return false
}

func newEastWest(st store.Store, srv *agentsrv.Server, disconnectGrace time.Duration, box eastwest.SecretResolver, log *slog.Logger) *eastwest.Manager {
	// Secrets: forwarder routes of replicated Redis carry the probe user's derived password.
	return eastwest.New(st, srv.Registry(), srv.Registry(), eastwest.Config{DisconnectGrace: disconnectGrace, Secrets: box, Log: log.With("component", "eastwest")})
}

func runEastWest(ctx context.Context, ew *eastwest.Manager) error { return ew.Run(ctx) }

// ---------- end east-west ----------
