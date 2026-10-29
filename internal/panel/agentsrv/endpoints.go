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
type EndpointStatus struct {
	NodeID    string   `json:"node_id"`
	Supported bool     `json:"supported"`
	Endpoints []string `json:"endpoints"`
}

// AgentEndpointStatus lists connected nodes and the endpoints each has, so an admin can see
// when every node knows the new address before switching over.
func (s *Server) AgentEndpointStatus() []EndpointStatus {
	out := []EndpointStatus{}
	for _, c := range s.reg.allConns() {
		c.epMu.Lock()
		out = append(out, EndpointStatus{NodeID: c.nodeID, Supported: c.epSupported, Endpoints: slices.Clone(c.endpoints)})
		c.epMu.Unlock()
	}
	slices.SortFunc(out, func(a, b EndpointStatus) int { return strings.Compare(a.NodeID, b.NodeID) })
	return out
}

// pushEndpoints sends the stored list to the agent when it has another one. Pushes to one
// agent run one at a time and read the list inside, so the last one always sends the latest.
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
	c.epMu.Lock()
	same := slices.Equal(c.endpoints, want) || len(c.endpoints) == 0 && len(want) == 0
	c.epMu.Unlock()
	if same {
		return
	}
	res, err := s.reg.Send(ctx, c.nodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_PanelEndpoints{PanelEndpoints: &agentpb.SetPanelEndpoints{Addrs: want}}})
	if err == nil && res.GetError() != "" {
		err = errors.New(res.GetError())
	}
	if err != nil {
		s.log.Warn("push panel endpoints", "node", c.nodeID, "err", err)
		return
	}
	c.epMu.Lock()
	c.endpoints = slices.Clone(want)
	c.epMu.Unlock()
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

func (s *Server) reissueCert(addrs []string) error {
	cert, err := s.ca.ServerCert(append(slices.Clone(s.sans), endpointSANs(addrs)...))
	if err != nil {
		return fmt.Errorf("listener certificate: %w", err)
	}
	s.cert.Store(&cert)
	return nil
}

func (s *Server) getCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return s.cert.Load(), nil
}
