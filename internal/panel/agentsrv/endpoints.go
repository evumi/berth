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
	// MaxPanelEndpoints matches the agent's limit: each address is one dial in its rotation.
	MaxPanelEndpoints = 8
)

// ValidPanelEndpoints normalizes addrs (trimmed, lower-case hosts, repeats dropped) or returns
// a core.ErrInvalid error.
func ValidPanelEndpoints(addrs []string) ([]string, error) {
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
	if len(out) > MaxPanelEndpoints {
		return nil, fmt.Errorf("%w: at most %d endpoints", core.ErrInvalid, MaxPanelEndpoints)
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
	b, _ := json.Marshal(addrs)
	if err := s.st.System().PutSystemSetting(ctx, endpointsKey, b); err != nil {
		return nil, err
	}
	for _, c := range s.reg.endpointConns() {
		go s.pushEndpoints(c)
	}
	return addrs, nil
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
	mesh := s.MeshControlAddr()
	c.epMu.Lock()
	same := (slices.Equal(c.endpoints, want) || len(c.endpoints) == 0 && len(want) == 0) &&
		(!c.meshSupported || c.meshControl == mesh)
	c.epMu.Unlock()
	if same {
		return
	}
	res, err := s.reg.Send(ctx, c.nodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_PanelEndpoints{PanelEndpoints: &agentpb.SetPanelEndpoints{Addrs: want, MeshControlAddr: mesh}}})
	if err == nil && res.GetError() != "" {
		err = errors.New(res.GetError())
	}
	if err != nil {
		s.log.Warn("push panel endpoints", "node", c.nodeID, "err", err)
		return
	}
	c.epMu.Lock()
	c.endpoints = slices.Clone(want)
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
	return nil
}

func (s *Server) getCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return s.cert.Load(), nil
}
