package eastwest

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/netfwd"
	"github.com/evumi/berth/internal/agentpb"
)

// Public TCP forwarder (Phase 2 L4 TCP passthrough): listens on host ports (0.0.0.0/::) via
// the dataplane's dedicated plaintext netfwd instance, balances across healthy backend
// instances with least-connections, supports optional HAProxy PROXY protocol v2 headers, and
// filters sources in BERTH-EXTERNAL-INPUT before the listener opens.

const (
	maxPublicTCPListeners = 256
	maxPublicTCPBackends  = 64
	maxPublicTCPConns     = 100000
)

type publicTCPState struct {
	version   string
	listeners []*agentpb.PublicTCPProxyListener
	routes    []netfwd.RouteSpec
	rules     []ExternalRule
	closing   []ExternalRule
	served    map[string]bool
	withheld  []string
	// filtered is, by route key, the allowlist the kernel's rules held when the listener was
	// last applied with rules in place.
	filtered map[string]string
}

// PublicTCPForwarder reports whether this node can serve forwarded L4 TCP public ports
// (Hello.public_tcp_forwarder and Hello.public_tcp_proxy_protocol).
func (m *Manager) PublicTCPForwarder() bool { return m.publicTCPApplier() != nil }

func (m *Manager) publicTCPApplier() RouteApplier {
	if f := m.cfg.Forward; f != nil {
		return f.PublicTCP
	}
	return m.cfg.PublicTCP
}

func (m *Manager) publicTCPFile() string {
	if m.cfg.StateFile == "" {
		return ""
	}
	return m.cfg.StateFile + ".public_tcp"
}

func validatePublicTCP(req *agentpb.ApplyPublicTCPProxy) error {
	if req.GetVersion() == "" {
		return errors.New("public tcp proxy version is required")
	}
	if len(req.GetListeners()) > maxPublicTCPListeners {
		return fmt.Errorf("at most %d public tcp listeners", maxPublicTCPListeners)
	}
	ids, ports := map[string]bool{}, map[int32]bool{}
	for _, l := range req.GetListeners() {
		if l.GetId() == "" || ids[l.GetId()] {
			return errors.New("public tcp listener id is empty or duplicated")
		}
		ids[l.GetId()] = true
		if ports[l.GetPort()] {
			return fmt.Errorf("public tcp port %d is used twice", l.GetPort())
		}
		ports[l.GetPort()] = true
		if err := docker.ValidateExternalPorts([]*agentpb.ExternalPort{{
			HostPort: l.GetPort(), ContainerPort: l.GetPort(), AllowCidrs: l.GetAllowCidrs(), Protocol: "tcp",
		}}); err != nil {
			return fmt.Errorf("public tcp %s: %v", l.GetId(), err)
		}
		if l.GetMaxConns() < 0 || l.GetMaxConns() > maxPublicTCPConns {
			return fmt.Errorf("public tcp %s: max_conns %d out of range", l.GetId(), l.GetMaxConns())
		}
		if len(l.GetBackends()) > maxPublicTCPBackends || len(l.GetNearBackends()) > maxPublicTCPBackends {
			return fmt.Errorf("public tcp %s: too many backends", l.GetId())
		}
		for _, b := range slices.Concat(l.GetBackends(), l.GetNearBackends()) {
			if _, err := parseAddrPort(b); err != nil {
				return fmt.Errorf("public tcp %s: backend %q: %v", l.GetId(), b, err)
			}
		}
	}
	return nil
}

func publicTCPRoute(l *agentpb.PublicTCPProxyListener) (netfwd.RouteSpec, ExternalRule) {
	port := uint16(l.GetPort())
	spec := netfwd.RouteSpec{
		Key:                   "pubtcp|" + l.GetId() + "|" + strconv.Itoa(int(port)),
		Listen:                netip.AddrPortFrom(netip.IPv6Unspecified(), port),
		Balance:               "least_conn",
		ProxyProtocolV2:       l.GetProxyProtocol(),
		MaxConns:              int(l.GetMaxConns()),
		CloseSessionsOnRemove: true,
	}
	for _, b := range l.GetBackends() {
		ap, _ := parseAddrPort(b)
		spec.Backends = append(spec.Backends, ap)
	}
	for _, b := range l.GetNearBackends() {
		if ap, _ := parseAddrPort(b); slices.Contains(spec.Backends, ap) {
			spec.Near = append(spec.Near, ap)
		}
	}
	rule := ExternalRule{
		Host:     true,
		Protocol: "tcp",
		HostPort: port,
		Closed:   l.GetClosed(),
	}
	for _, c := range l.GetAllowCidrs() {
		if pf, err := docker.ParseAllowCIDR(c); err == nil {
			rule.Allow = append(rule.Allow, pf)
		}
	}
	if len(l.GetAllowCidrs()) > 0 && len(rule.Allow) == 0 {
		rule.Closed = true
	}
	return spec, rule
}

func (m *Manager) preparePublicTCPLocked() {
	if m.publicTCPApplier() == nil {
		m.pubTCP.routes, m.pubTCP.rules, m.pubTCP.closing = nil, nil, nil
		return
	}
	routes := make([]netfwd.RouteSpec, 0, len(m.pubTCP.listeners))
	rules := make([]ExternalRule, 0, len(m.pubTCP.listeners))
	taken := map[uint16]bool{}
	for _, l := range m.pubTCP.listeners {
		spec, rule := publicTCPRoute(l)
		routes = append(routes, spec)
		rules = append(rules, rule)
		taken[rule.HostPort] = true
	}
	var closing []ExternalRule
	for _, sp := range m.pubTCP.routes {
		p := sp.Listen.Port()
		if !m.pubTCP.served[sp.Key] || taken[p] || slices.ContainsFunc(routes, func(n netfwd.RouteSpec) bool { return n.Key == sp.Key }) {
			continue
		}
		closing = append(closing, ExternalRule{Host: true, Protocol: "tcp", HostPort: p, Closed: true})
		taken[p] = true
	}
	m.pubTCP.routes, m.pubTCP.rules, m.pubTCP.closing = routes, rules, closing
}

type routeStatsProvider interface {
	Stats() []netfwd.RouteStats
}

func (m *Manager) applyPublicTCPLocked() error {
	applier := m.publicTCPApplier()
	if applier == nil {
		return nil
	}
	enforced, why, _ := m.ExternalAllowlist()
	var serve []netfwd.RouteSpec
	var withheld []string
	served := map[string]bool{}
	filtered := map[string]string{}
	for i, sp := range m.pubTCP.routes {
		r := m.pubTCP.rules[i]
		if r.Closed || len(sp.Backends) == 0 {
			continue
		}
		allow := canonicalAllowKey(r.Allow)
		// A failed rewrite changes nothing in the kernel: a listener it already filters by this
		// same list keeps serving while the rules are retried, as a database's external port
		// does, instead of closing every session on it.
		kept := m.pubTCP.served[sp.Key] && m.pubTCP.filtered[sp.Key] == allow
		if len(r.Allow) > 0 && !enforced && !kept {
			withheld = append(withheld, strconv.Itoa(int(r.HostPort)))
			continue
		}
		serve = append(serve, sp)
		served[sp.Key] = true
		if enforced || kept {
			filtered[sp.Key] = allow
		}
	}
	m.pubTCP.filtered = filtered
	m.pubTCP.withheld = withheld
	var werr error
	if len(withheld) > 0 {
		werr = fmt.Errorf("%w: public tcp port(s) %s not served: %s", ErrAllowlistNotEnforced, joinComma(withheld), why)
		if len(m.pubTCP.served) == 0 && len(serve) == 0 {
			return werr
		}
	}
	prevServed := m.pubTCP.served
	err := applier.Apply(serve)
	nextServed := prevServed
	applied := false
	if err == nil {
		nextServed = served
		applied = true
	} else if sp, ok := applier.(routeStatsProvider); ok {
		// Direct *netfwd.Forwarder: read exact active listeners.
		nextServed = map[string]bool{}
		for _, st := range sp.Stats() {
			if served[st.Key] {
				nextServed[st.Key] = true
			}
		}
		applied = true
	} else {
		// Dataplane RPC or custom RouteApplier: netfwd embeds each failing route's unique key.
		errMsg := err.Error()
		failed := map[string]bool{}
		for _, sp := range serve {
			if strings.Contains(errMsg, sp.Key) {
				failed[sp.Key] = true
			}
		}
		if len(failed) > 0 {
			nextServed = map[string]bool{}
			for k := range served {
				if !failed[k] {
					nextServed[k] = true
				}
			}
			applied = true
		}
	}
	if applied {
		m.pubTCP.served = nextServed
		removed := false
		for k := range prevServed {
			if !nextServed[k] {
				removed = true
				break
			}
		}
		if removed || len(m.pubTCP.closing) > 0 {
			m.spawn(m.reconcileLater)
		}
	}
	return errors.Join(err, werr)
}

func joinComma(ss []string) string {
	out := ""
	for i, s := range ss {
		if i > 0 {
			out += ", "
		}
		out += s
	}
	return out
}

// ApplyPublicTCPProxy replaces the node's forwarded L4 TCP public port listeners and returns
// their status. Stale versions are ignored and return the currently applied status.
func (m *Manager) ApplyPublicTCPProxy(ctx context.Context, req *agentpb.ApplyPublicTCPProxy) (*agentpb.PublicTCPProxyStatus, error) {
	if !m.PublicTCPForwarder() {
		return nil, errors.New("public tcp forwarder is not available on this node")
	}
	if err := validatePublicTCP(req); err != nil {
		return nil, err
	}
	m.mu.Lock()
	if m.pubTCP.version != "" && versionLess(req.GetVersion(), m.pubTCP.version) {
		st := m.publicTCPStatusLocked()
		m.mu.Unlock()
		return st, nil
	}
	m.pubTCP.version, m.pubTCP.listeners = req.GetVersion(), req.GetListeners()
	saveErr := m.savePublicTCPLocked()
	err := m.reconcileLocked(ctx)
	st := m.publicTCPStatusLocked()
	m.mu.Unlock()
	if saveErr != nil {
		m.cfg.Log.Warn("public tcp state file", "err", saveErr)
	}
	return st, err
}

// PublicTCPStatus returns the latest listener statuses.
func (m *Manager) PublicTCPStatus() *agentpb.PublicTCPProxyStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.publicTCPStatusLocked()
}

func (m *Manager) publicTCPStatusLocked() *agentpb.PublicTCPProxyStatus {
	out := &agentpb.PublicTCPProxyStatus{Version: m.pubTCP.version}
	withheld := map[string]bool{}
	for _, p := range m.pubTCP.withheld {
		withheld[p] = true
	}
	for _, l := range m.pubTCP.listeners {
		st := &agentpb.PublicTCPProxyListenerStatus{Id: l.GetId(), Port: l.GetPort()}
		spec, rule := publicTCPRoute(l)
		switch {
		case rule.Closed:
			st.State = IngressClosed
		case len(spec.Backends) == 0:
			st.State, st.Reason = IngressWithheld, "no_backends"
		case withheld[strconv.Itoa(int(l.GetPort()))]:
			st.State, st.Reason = IngressWithheld, "allowlist_not_enforced"
		case !m.pubTCP.served[spec.Key]:
			st.State, st.Reason = IngressWithheld, "listen_failed"
		default:
			st.State = IngressServing
		}
		out.Listeners = append(out.Listeners, st)
	}
	return out
}

func (m *Manager) savePublicTCPLocked() error {
	f := m.publicTCPFile()
	if f == "" {
		return nil
	}
	req := &agentpb.ApplyPublicTCPProxy{Version: m.pubTCP.version, Listeners: m.pubTCP.listeners}
	b, err := protojson.Marshal(req)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
		return err
	}
	tmp := f + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, f)
}

func (m *Manager) loadPublicTCPLocked() {
	f := m.publicTCPFile()
	if f == "" {
		return
	}
	b, err := os.ReadFile(f)
	if err != nil {
		return
	}
	var req agentpb.ApplyPublicTCPProxy
	if err := protojson.Unmarshal(b, &req); err != nil || validatePublicTCP(&req) != nil {
		m.cfg.Log.Warn("ignoring an unreadable public tcp state file", "file", f)
		return
	}
	m.pubTCP.version, m.pubTCP.listeners = req.GetVersion(), req.GetListeners()
}
