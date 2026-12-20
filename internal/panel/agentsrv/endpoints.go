package agentsrv

// Panel endpoints: extra addresses agents dial before their --panel, pushed over the stream
// (SetPanelEndpoints). Moving the panel to a new machine is then: restore the backup there
// (same CA), add its address here, wait until every node reports it, switch over. Agents keep
// --panel as the last fallback, so a wrong list never strands a node.

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

const (
	endpointsKey = "agent_endpoints"
	// meshControlKey stores the control plane's mesh address (host:port), so a restarted
	// panel serves its SAN and pushes it before the first mesh sync.
	meshControlKey = "agent_mesh_control"
	// retiredKey stores addresses of a control plane that is gone for good (the old host after
	// a panel move). Agents stop dialing them, even their own --panel address.
	retiredKey = "agent_retired_endpoints"
	// MaxRetiredEndpoints bounds the retired list; it only ever grows by moves and admins.
	MaxRetiredEndpoints = 16
	// MaxPanelEndpoints matches the agent's limit: each address is one dial in its rotation.
	MaxPanelEndpoints = 8
)

// ValidPanelEndpoints normalizes addrs (trimmed, lower-case hosts, repeats dropped) or returns
// a core.ErrInvalid error.
func ValidPanelEndpoints(addrs []string) ([]string, error) {
	return validEndpointList(addrs, MaxPanelEndpoints)
}

// ValidRetiredEndpoints is ValidPanelEndpoints with the retired list's limit.
func ValidRetiredEndpoints(addrs []string) ([]string, error) {
	return validEndpointList(addrs, MaxRetiredEndpoints)
}

func validEndpointList(addrs []string, limit int) ([]string, error) {
	out := []string{}
	for _, a := range addrs {
		a = strings.TrimSpace(a)
		host, port, err := net.SplitHostPort(a)
		if err != nil || host == "" || !shellSafe.MatchString(host) {
			return nil, fmt.Errorf("%w: %q is not host:port", core.ErrInvalid, a)
		}
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return nil, fmt.Errorf("%w: %q: port must be 1..65535", core.ErrInvalid, a)
		}
		a = net.JoinHostPort(strings.ToLower(host), port)
		if !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	if len(out) > limit {
		return nil, fmt.Errorf("%w: at most %d endpoints", core.ErrInvalid, limit)
	}
	return out, nil
}

// AgentEndpoints is the configured list (empty when unset).
func (s *Server) AgentEndpoints(ctx context.Context) ([]string, error) {
	b, err := s.st.System().SystemSetting(ctx, endpointsKey)
	if errors.Is(err, core.ErrNotFound) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("agent endpoints setting: %w", err)
	}
	return out, nil
}

// SetAgentEndpoints stores the list, adds its hosts to the listener certificate and pushes it
// to every connected agent that supports it. It returns the stored (normalized) list.
func (s *Server) SetAgentEndpoints(ctx context.Context, addrs []string) ([]string, error) {
	addrs, err := ValidPanelEndpoints(addrs)
	if err != nil {
		return nil, err
	}
	s.epMu.Lock()
	defer s.epMu.Unlock()
	// Reissue first: NewServer reissues from the stored list, so a list the certificate cannot
	// be issued for must never be stored (the panel would not start).
	if err := s.reissueCert(addrs); err != nil {
		return nil, err
	}
	// A live address cannot stay retired: the list being set wins.
	retired, err := s.AgentRetiredEndpoints(ctx)
	if err != nil {
		return nil, err
	}
	if kept := withoutAddrs(retired, addrs); len(kept) != len(retired) {
		kb, _ := json.Marshal(kept)
		if err := s.st.System().PutSystemSetting(ctx, retiredKey, kb); err != nil {
			return nil, err
		}
	}
	b, _ := json.Marshal(addrs)
	if err := s.st.System().PutSystemSetting(ctx, endpointsKey, b); err != nil {
		return nil, err
	}
	for _, c := range s.reg.endpointConns() {
		go s.pushEndpoints(c)
	}
	return addrs, nil
}

// AgentRetiredEndpoints is the stored retired list (empty when unset).
func (s *Server) AgentRetiredEndpoints(ctx context.Context) ([]string, error) {
	b, err := s.st.System().SystemSetting(ctx, retiredKey)
	if errors.Is(err, core.ErrNotFound) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := []string{}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("agent retired endpoints setting: %w", err)
	}
	return out, nil
}

// SetAgentRetiredEndpoints stores the retired list and pushes it to every connected agent. An
// address of the live list (or the mesh control address) cannot be retired: that is a
// core.ErrInvalid error, never a silent drop. It returns the stored (normalized) list.
func (s *Server) SetAgentRetiredEndpoints(ctx context.Context, addrs []string) ([]string, error) {
	addrs, err := ValidRetiredEndpoints(addrs)
	if err != nil {
		return nil, err
	}
	s.epMu.Lock()
	defer s.epMu.Unlock()
	live, err := s.AgentEndpoints(ctx)
	if err != nil {
		return nil, err
	}
	if s.meshAddr != "" {
		live = append(live, s.meshAddr)
	}
	for _, a := range addrs {
		if slices.ContainsFunc(live, func(l string) bool { return sameAddr(l, a) }) {
			return nil, fmt.Errorf("%w: %s is a live panel address and cannot be retired", core.ErrInvalid, a)
		}
	}
	b, _ := json.Marshal(addrs)
	if err := s.st.System().PutSystemSetting(ctx, retiredKey, b); err != nil {
		return nil, err
	}
	for _, c := range s.reg.endpointConns() {
		go s.pushEndpoints(c)
	}
	return addrs, nil
}

func sameAddr(a, b string) bool {
	x, err1 := ValidPanelEndpoints([]string{a})
	y, err2 := ValidPanelEndpoints([]string{b})
	if err1 != nil || err2 != nil {
		return a == b
	}
	return x[0] == y[0]
}

// withoutAddrs is list minus the addresses in drop (compared normalized).
func withoutAddrs(list, drop []string) []string {
	out := []string{}
	for _, a := range list {
		if !slices.ContainsFunc(drop, func(d string) bool { return sameAddr(a, d) }) {
			out = append(out, a)
		}
	}
	return out
}

// EndpointStatus is what a connected agent last reported (Supported false: an older agent).
// MeshControl is the control plane mesh address the agent has (MeshControlSupported false: an
// agent that never takes one).
type EndpointStatus struct {
	NodeID               string   `json:"node_id"`
	Supported            bool     `json:"supported"`
	Endpoints            []string `json:"endpoints"`
	MeshControlSupported bool     `json:"mesh_control_supported"`
	MeshControl          string   `json:"mesh_control"`
	// PanelEpochSupported: the agent refuses a replaced panel (epoch.go).
	PanelEpochSupported bool `json:"panel_epoch_supported"`
}

// AgentEndpointStatus lists connected nodes and the endpoints each has, so an admin can see
// when every node knows the new address before switching over.
func (s *Server) AgentEndpointStatus() []EndpointStatus {
	out := []EndpointStatus{}
	for _, c := range s.reg.allConns() {
		c.epMu.Lock()
		out = append(out, EndpointStatus{NodeID: c.nodeID, Supported: c.epSupported, Endpoints: slices.Clone(c.endpoints),
			MeshControlSupported: c.meshSupported, MeshControl: c.meshControl, PanelEpochSupported: c.epochSupported})
		c.epMu.Unlock()
	}
	slices.SortFunc(out, func(a, b EndpointStatus) int { return strings.Compare(a.NodeID, b.NodeID) })
	return out
}

// pushEndpoints sends the stored list (and the mesh control address) to the agent when it has
// another one. Pushes to one agent run one at a time and read the list inside, so the last
// one always sends the latest.
func (s *Server) pushEndpoints(c *conn) {
	if !c.epSupported {
		return
	}
	c.pushMu.Lock()
	defer c.pushMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	want, err := s.AgentEndpoints(ctx)
	if err != nil {
		s.log.Warn("load agent endpoints", "err", err)
		return
	}
	retired, err := s.AgentRetiredEndpoints(ctx)
	if err != nil {
		s.log.Warn("load agent retired endpoints", "err", err)
		return
	}
	mesh := s.MeshControlAddr()
	c.epMu.Lock()
	// c.retired is what the agent reported in Hello (or was last pushed): one that was away
	// when the list was cleared still holds the old addresses and gets the empty list.
	same := (slices.Equal(c.endpoints, want) || len(c.endpoints) == 0 && len(want) == 0) &&
		(slices.Equal(c.retired, retired) || len(c.retired) == 0 && len(retired) == 0) &&
		(!c.meshSupported || c.meshControl == mesh)
	c.epMu.Unlock()
	if same {
		return
	}
	res, err := s.reg.Send(ctx, c.nodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_PanelEndpoints{PanelEndpoints: &agentpb.SetPanelEndpoints{Addrs: want, MeshControlAddr: mesh, Retired: retired}}})
	if err == nil && res.GetError() != "" {
		err = errors.New(res.GetError())
	}
	if err != nil {
		s.log.Warn("push panel endpoints", "node", c.nodeID, "err", err)
		return
	}
	c.epMu.Lock()
	c.endpoints = slices.Clone(want)
	c.retired = slices.Clone(retired)
	c.meshControl = mesh
	c.epMu.Unlock()
}

// MeshControlAddr is the control plane's mesh address agents are told about ("" none). It is
// only ever an address the listener certificate covers.
func (s *Server) MeshControlAddr() string {
	s.epMu.Lock()
	defer s.epMu.Unlock()
	return s.meshAddr
}

// MeshControlConfigured reports whether a mesh is configured at all. With one and no address
// the panel host itself is not a mesh member, so control streams stay on the public entrance.
func (s *Server) MeshControlConfigured() bool {
	s.epMu.Lock()
	defer s.epMu.Unlock()
	return s.meshSrc != nil
}

func (s *Server) storedMeshControl(ctx context.Context) (string, error) {
	b, err := s.st.System().SystemSetting(ctx, meshControlKey)
	if errors.Is(err, core.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	addr := string(b)
	if _, err := ValidPanelEndpoints([]string{addr}); err != nil {
		return "", fmt.Errorf("mesh control setting: %w", err)
	}
	return addr, nil
}

// RefreshMeshControl reads the mesh manager's control address and, when it changed, covers it
// with the listener certificate, stores it and pushes it to every agent that takes one. The
// certificate comes first: an address agents cannot verify is never announced. "" from the
// source means "not known yet" and keeps the stored address; no source clears it. Run calls
// it every 15 s.
func (s *Server) RefreshMeshControl(ctx context.Context) {
	s.epMu.Lock()
	want := ""
	if s.meshSrc != nil {
		if want = s.meshSrc(); want == "" {
			s.epMu.Unlock()
			return
		}
		if _, err := ValidPanelEndpoints([]string{want}); err != nil {
			s.epMu.Unlock()
			s.log.Warn("mesh control address ignored", "addr", want, "err", err)
			return
		}
	}
	if want == s.meshAddr {
		s.epMu.Unlock()
		return
	}
	eps, err := s.AgentEndpoints(ctx)
	if err != nil {
		s.epMu.Unlock()
		s.log.Warn("load agent endpoints", "err", err)
		return
	}
	prev := s.meshAddr
	s.meshAddr = want
	if err := s.reissueCert(eps); err != nil {
		s.meshAddr = prev
		s.epMu.Unlock()
		s.log.Warn("mesh control address: listener certificate", "addr", want, "err", err)
		return
	}
	if err := s.st.System().PutSystemSetting(ctx, meshControlKey, []byte(want)); err != nil {
		s.epMu.Unlock()
		s.log.Warn("store mesh control address", "err", err)
		return
	}
	s.epMu.Unlock()
	s.log.Info("control plane mesh address changed; agents are told", "addr", want, "was", prev)
	for _, c := range s.reg.endpointConns() {
		go s.pushEndpoints(c)
	}
}

// endpointSANs are the hosts of the configured endpoints, for the listener certificate.
func endpointSANs(addrs []string) []string {
	var out []string
	for _, a := range addrs {
		if h, _, err := net.SplitHostPort(a); err == nil {
			out = append(out, h)
		}
	}
	return out
}

// IngressPort is the port of an agent endpoint that is served through the ingress.
const IngressPort = "443"

// IngressHosts are the hostnames among addrs that agents reach through the ingress: entries
// with a DNS name and port 443. The ingress nodes pass TLS for such a name through to the
// panel's gRPC listener (routing.Options.AgentPassthrough), so the control stream has a path
// that needs neither the mesh nor the gRPC port: on a link that dropped UDP and port 7001 for
// a minute at a time, an established connection on 443 kept working. An IP on 443 is not one:
// without a name there is no SNI to route by.
func IngressHosts(addrs []string) []string {
	var out []string
	for _, a := range addrs {
		host, port, err := net.SplitHostPort(a)
		if err != nil || port != IngressPort {
			continue
		}
		if _, err := netip.ParseAddr(host); err == nil {
			continue
		}
		if host = strings.ToLower(strings.TrimSuffix(host, ".")); host != "" && !slices.Contains(out, host) {
			out = append(out, host)
		}
	}
	return out
}

// IngressHosts are the ingress hostnames of the stored endpoint list, as of the last time it
// was set or loaded. It reads no store: the router asks at every render.
func (s *Server) IngressHosts() []string {
	if p := s.ingressHosts.Load(); p != nil {
		return slices.Clone(*p)
	}
	return nil
}

// reissueCert covers the configured names, the endpoint hosts and the mesh control host.
// Callers hold epMu (or are NewServer).
func (s *Server) reissueCert(addrs []string) error {
	sans := append(slices.Clone(s.sans), endpointSANs(addrs)...)
	if s.meshAddr != "" {
		sans = append(sans, endpointSANs([]string{s.meshAddr})...)
	}
	cert, err := s.ca.ServerCert(sans)
	if err != nil {
		return fmt.Errorf("listener certificate: %w", err)
	}
	s.cert.Store(&cert)
	hosts := IngressHosts(addrs)
	s.ingressHosts.Store(&hosts)
	return nil
}

func (s *Server) getCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return s.cert.Load(), nil
}
