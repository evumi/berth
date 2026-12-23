// Package publictcp manages Phase 2 forwarded L4 TCP public ports across Berth nodes.
//
// For each service public port in "forwarded" mode, Manager collects the healthy production
// instances' backend addresses (using Instance.BackendAddr for the container's primary TCP port
// and Instance.ExtraBackends[container_port] for additional ports), computes regional near
// backends, and pushes ApplyPublicTCPProxy to each listener node's agent. Updating backends on
// an active deployment switch keeps the listener and existing client sessions intact while
// routing new connections to the new backends with least-connections balancing.
package publictcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/presence"
	"github.com/evumi/berth/internal/panel/store"
)

// Nodes is the subset of agentsrv.Registry Manager needs.
type Nodes interface {
	Connected(nodeID string) bool
	SupportsPublicTCPForwarder(nodeID string) bool
	SupportsPublicTCPProxyProtocol(nodeID string) bool
	Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error)
}

// Config tunes Manager; zero values take defaults.
type Config struct {
	Resync      time.Duration // 30s
	Debounce    time.Duration // 200ms
	PushTimeout time.Duration // 20s
	// DisconnectGrace is how long a node that dropped its agent stream keeps its backends
	// (presence.Clock, shared with the HTTP routes and the east-west proxies).
	DisconnectGrace time.Duration
	Log         *slog.Logger
}

func (c *Config) defaults() {
	if c.Resync <= 0 {
		c.Resync = 30 * time.Second
	}
	if c.Debounce <= 0 {
		c.Debounce = 200 * time.Millisecond
	}
	if c.PushTimeout <= 0 {
		c.PushTimeout = 20 * time.Second
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
}

// ListenerState reports the last observed state of one forwarded public TCP listener.
type ListenerState struct {
	ID      string
	NodeID  string
	Port    int
	State   string // "serving", "withheld", "closed", "pending", "offline", "unsupported"
	Reason  string
	Backends int
}

// Manager pushes ApplyPublicTCPProxy configurations to listener nodes.
type Manager struct {
	st      store.Store
	nodes   Nodes
	cfg     Config
	trigger chan struct{}

	pushMu sync.Mutex
	mu     sync.Mutex
	seq    int64
	sent   map[string]sentState                       // nodeID -> last pushed hash
	states map[string]map[string]ListenerState        // nodeID -> listenerID -> state
}

type sentState struct {
	hash    string
	version string
	n       int
}

// New constructs a public TCP forwarder Manager.
func New(st store.Store, nodes Nodes, cfg Config) *Manager {
	cfg.defaults()
	return &Manager{
		st:      st,
		nodes:   nodes,
		cfg:     cfg,
		trigger: make(chan struct{}, 1),
		sent:    map[string]sentState{},
		states:  map[string]map[string]ListenerState{},
	}
}

// Trigger schedules a debounced Sync.
func (m *Manager) Trigger() {
	if m == nil {
		return
	}
	select {
	case m.trigger <- struct{}{}:
	default:
	}
}

// Run runs the background sync loop until ctx is cancelled.
func (m *Manager) Run(ctx context.Context) {
	if m == nil {
		return
	}
	resync := time.NewTicker(m.cfg.Resync)
	defer resync.Stop()
	var debounce *time.Timer
	var debCh <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			if debounce != nil {
				debounce.Stop()
			}
			return
		case <-m.trigger:
			if debounce == nil {
				debounce = time.NewTimer(m.cfg.Debounce)
				debCh = debounce.C
			}
		case <-debCh:
			debounce = nil
			debCh = nil
			_ = m.Sync(ctx)
		case <-resync.C:
			_ = m.Sync(ctx)
		}
	}
}

// NodeReconnected clears cached push state for nodeID so the next Sync pushes fresh listeners.
func (m *Manager) NodeReconnected(nodeID string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	delete(m.sent, nodeID)
	m.mu.Unlock()
	m.Trigger()
}

// States returns the latest observed listener states keyed by listener ID (ServicePublicPort.ID).
func (m *Manager) States() map[string]ListenerState {
	out := map[string]ListenerState{}
	if m == nil {
		return out
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, perNode := range m.states {
		for id, st := range perNode {
			out[id] = st
		}
	}
	return out
}

// Sync computes forwarded public TCP listeners across all orgs and pushes updates to nodes.
func (m *Manager) Sync(ctx context.Context) error {
	if m == nil || m.nodes == nil {
		return nil
	}
	m.pushMu.Lock()
	defer m.pushMu.Unlock()

	byNode, err := m.compute(ctx)
	if err != nil {
		m.cfg.Log.Warn("public tcp compute failed", "err", err)
		return err
	}

	// Include any node that previously received listeners, plus any online connected node
	// supporting PublicTCPForwarder that has not yet been synced since panel startup or
	// reconnect (so an empty ApplyPublicTCPProxy clears stale persisted agent state).
	nodes, err := m.st.System().ListNodes(ctx)
	if err != nil {
		m.cfg.Log.Warn("public tcp list nodes failed", "err", err)
		return err
	}
	nodeSet := map[string]bool{}
	for nid := range byNode {
		nodeSet[nid] = true
	}
	m.mu.Lock()
	for nid, s := range m.sent {
		if s.n > 0 {
			nodeSet[nid] = true
		}
	}
	for _, n := range nodes {
		if n.Status != core.NodeOnline {
			continue
		}
		if _, synced := m.sent[n.ID]; !synced && m.nodes.Connected(n.ID) && m.nodes.SupportsPublicTCPForwarder(n.ID) {
			nodeSet[n.ID] = true
		}
	}
	m.mu.Unlock()

	nodeIDs := make([]string, 0, len(nodeSet))
	for nid := range nodeSet {
		nodeIDs = append(nodeIDs, nid)
	}
	sort.Strings(nodeIDs)

	var firstErr error
	for _, nid := range nodeIDs {
		listeners := byNode[nid]
		if err := m.pushNode(ctx, nid, listeners); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// compute builds the desired PublicTCPProxyListener list per listener node ID.
func (m *Manager) compute(ctx context.Context) (map[string][]*agentpb.PublicTCPProxyListener, error) {
	allPorts, err := m.st.System().AllServicePublicPorts(ctx)
	if err != nil {
		return nil, err
	}
	// Group all ports by service so FirstTCPContainerPort matches deploy/run.go exactly.
	bySvcAll := map[string][]core.ServicePublicPort{}
	var forwarded []core.ServicePublicPort
	for _, p := range allPorts {
		bySvcAll[p.ServiceID] = append(bySvcAll[p.ServiceID], p)
		if p.Mode == core.PublicPortForwarded && p.Protocol == core.PublicPortTCP && p.HostPort > 0 && p.ListenerNodeID != "" {
			forwarded = append(forwarded, p)
		}
	}
	if len(forwarded) == 0 {
		return map[string][]*agentpb.PublicTCPProxyListener{}, nil
	}

	nodes, err := m.st.System().ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	nodeRegion := map[string]string{}
	// A dropped control stream does not stop the node's containers. Withdrawing their backends
	// at once would close every client session on a listener left with none.
	clock := presence.Clock{Grace: m.cfg.DisconnectGrace}
	nodeServing := map[string]bool{}
	for _, n := range nodes {
		nodeRegion[n.ID] = n.Region
		nodeServing[n.ID] = clock.Serving(n)
	}

	live, err := m.st.System().AllLiveInstances(ctx)
	if err != nil {
		return nil, err
	}
	instBySvc := map[string][]core.Instance{}
	for _, inst := range live {
		if inst.State == core.InstanceHealthy && inst.Weight > 0 && nodeServing[inst.NodeID] {
			instBySvc[inst.ServiceID] = append(instBySvc[inst.ServiceID], inst)
		}
	}

	// Cache service lookup and production environment ID per service.
	type svcMeta struct {
		svc         *core.Service
		prodEnvID   string
		primaryPort int
	}
	metaCache := map[string]*svcMeta{}
	prodEnvByProj := map[string]string{}

	getMeta := func(orgID, svcID string) *svcMeta {
		if mc, ok := metaCache[svcID]; ok {
			return mc
		}
		os := m.st.Org(orgID)
		sv, err := os.Service(ctx, svcID)
		if err != nil || sv == nil {
			metaCache[svcID] = nil
			return nil
		}
		prodID, ok := prodEnvByProj[sv.ProjectID]
		if !ok {
			envs, err := os.Environments(ctx, sv.ProjectID)
			if err == nil {
				for _, e := range envs {
					if e.Kind == core.EnvProduction {
						prodID = e.ID
						break
					}
				}
			}
			prodEnvByProj[sv.ProjectID] = prodID
		}
		primaryPort := sv.Port
		if primaryPort <= 0 {
			primaryPort = dbexternal.FirstTCPContainerPort(bySvcAll[svcID])
		}
		mc := &svcMeta{svc: sv, prodEnvID: prodID, primaryPort: primaryPort}
		metaCache[svcID] = mc
		return mc
	}

	out := map[string][]*agentpb.PublicTCPProxyListener{}
	for _, p := range forwarded {
		mc := getMeta(p.OrgID, p.ServiceID)
		if mc == nil || mc.prodEnvID == "" {
			continue
		}
		var backends, near []string
		listenerRegion := nodeRegion[p.ListenerNodeID]
		closed := mc.svc.Paused || mc.svc.Deleting
		if !closed {
			for _, inst := range instBySvc[p.ServiceID] {
				if inst.EnvironmentID != mc.prodEnvID {
					continue
				}
				var addr string
				if inst.ExtraBackends != nil {
					addr = inst.ExtraBackends[p.ContainerPort]
				}
				if addr == "" && p.ContainerPort == mc.primaryPort && inst.BackendAddr != "" {
					// For services without a fixed svc.Port, BackendAddr was bound to whichever
					// TCP port was primary when inst was created. Avoid misrouting a newly
					// added/changed primary port to a pre-existing container before redeploy swaps.
					if mc.svc.Port > 0 || p.CreatedAt.IsZero() || inst.CreatedAt.IsZero() || !p.CreatedAt.After(inst.CreatedAt) {
						addr = inst.BackendAddr
					}
				}
				if addr == "" || slices.Contains(backends, addr) {
					continue
				}
				backends = append(backends, addr)
				if inst.NodeID == p.ListenerNodeID || (listenerRegion != "" && nodeRegion[inst.NodeID] == listenerRegion) {
					near = append(near, addr)
				}
			}
		}
		sort.Strings(backends)
		sort.Strings(near)
		out[p.ListenerNodeID] = append(out[p.ListenerNodeID], &agentpb.PublicTCPProxyListener{
			Id:            p.ID,
			Port:          int32(p.HostPort),
			Backends:      backends,
			NearBackends:  near,
			AllowCidrs:    append([]string(nil), p.AllowCIDRs...),
			ProxyProtocol: p.ProxyProtocol,
			Closed:        closed,
		})
	}
	for nid := range out {
		sort.Slice(out[nid], func(i, j int) bool {
			if out[nid][i].Port != out[nid][j].Port {
				return out[nid][i].Port < out[nid][j].Port
			}
			return out[nid][i].Id < out[nid][j].Id
		})
	}
	return out, nil
}

func (m *Manager) pushNode(ctx context.Context, nodeID string, listeners []*agentpb.PublicTCPProxyListener) error {
	recordFallback := func(state, reason string) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if len(listeners) == 0 {
			delete(m.states, nodeID)
			return
		}
		per := make(map[string]ListenerState, len(listeners))
		for _, l := range listeners {
			per[l.GetId()] = ListenerState{
				ID:       l.GetId(),
				NodeID:   nodeID,
				Port:     int(l.GetPort()),
				State:    state,
				Reason:   reason,
				Backends: len(l.GetBackends()),
			}
		}
		m.states[nodeID] = per
	}

	if !m.nodes.Connected(nodeID) {
		recordFallback("offline", "agent_offline")
		return nil
	}
	if !m.nodes.SupportsPublicTCPForwarder(nodeID) {
		recordFallback("unsupported", "agent_too_old")
		return nil
	}

	// Filter out only proxy_protocol listeners on nodes lacking PROXY v2 support so other
	// tenants' compatible listeners on the same node continue to be pushed and served.
	var push []*agentpb.PublicTCPProxyListener
	var unsupported []ListenerState
	if !m.nodes.SupportsPublicTCPProxyProtocol(nodeID) {
		for _, l := range listeners {
			if l.GetProxyProtocol() {
				unsupported = append(unsupported, ListenerState{
					ID:       l.GetId(),
					NodeID:   nodeID,
					Port:     int(l.GetPort()),
					State:    "unsupported",
					Reason:   "proxy_protocol_unsupported",
					Backends: len(l.GetBackends()),
				})
				continue
			}
			push = append(push, l)
		}
	} else {
		push = listeners
	}

	h := hashListeners(push)
	m.mu.Lock()
	prev, had := m.sent[nodeID]
	if had && prev.hash == h {
		m.mergeUnsupportedLocked(nodeID, push, unsupported)
		m.mu.Unlock()
		return nil
	}
	m.seq++
	ver := fmt.Sprintf("%d-%06d", time.Now().Unix(), m.seq)
	m.mu.Unlock()

	pctx, cancel := context.WithTimeout(ctx, m.cfg.PushTimeout)
	defer cancel()
	res, err := m.nodes.Send(pctx, nodeID, &agentpb.PanelMessage{
		Cmd: &agentpb.PanelMessage_PublicTcpProxy{
			PublicTcpProxy: &agentpb.ApplyPublicTCPProxy{
				Version:   ver,
				Listeners: push,
			},
		},
	})
	if err != nil {
		m.cfg.Log.Warn("public tcp proxy push failed", "node", nodeID, "err", err)
		return err
	}
	if !res.GetOk() {
		m.cfg.Log.Warn("public tcp proxy rejected", "node", nodeID, "err", res.GetError())
		if st := res.GetPublicTcpProxy(); st != nil {
			m.recordStatus(nodeID, push, st, unsupported)
		}
		return fmt.Errorf("node %s: %s", nodeID, res.GetError())
	}

	m.mu.Lock()
	m.sent[nodeID] = sentState{hash: h, version: ver, n: len(push)}
	m.mu.Unlock()
	if st := res.GetPublicTcpProxy(); st != nil {
		m.recordStatus(nodeID, push, st, unsupported)
	} else {
		m.recordServingAndUnsupported(nodeID, push, unsupported)
	}
	return nil
}

func (m *Manager) mergeUnsupportedLocked(nodeID string, pushed []*agentpb.PublicTCPProxyListener, unsupported []ListenerState) {
	if len(pushed) == 0 && len(unsupported) == 0 {
		delete(m.states, nodeID)
		return
	}
	prev := m.states[nodeID]
	per := make(map[string]ListenerState, len(pushed)+len(unsupported))
	for _, l := range pushed {
		if st, ok := prev[l.GetId()]; ok {
			per[l.GetId()] = st
		}
	}
	for _, u := range unsupported {
		per[u.ID] = u
	}
	if len(per) == 0 {
		delete(m.states, nodeID)
		return
	}
	m.states[nodeID] = per
}

func (m *Manager) recordServingAndUnsupported(nodeID string, pushed []*agentpb.PublicTCPProxyListener, unsupported []ListenerState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(pushed) == 0 && len(unsupported) == 0 {
		delete(m.states, nodeID)
		return
	}
	per := make(map[string]ListenerState, len(pushed)+len(unsupported))
	for _, l := range pushed {
		per[l.GetId()] = ListenerState{
			ID:       l.GetId(),
			NodeID:   nodeID,
			Port:     int(l.GetPort()),
			State:    "serving",
			Backends: len(l.GetBackends()),
		}
	}
	for _, u := range unsupported {
		per[u.ID] = u
	}
	m.states[nodeID] = per
}

func (m *Manager) recordStatus(nodeID string, listeners []*agentpb.PublicTCPProxyListener, st *agentpb.PublicTCPProxyStatus, unsupported []ListenerState) {
	bCount := map[string]int{}
	for _, l := range listeners {
		bCount[l.GetId()] = len(l.GetBackends())
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(st.GetListeners()) == 0 && len(unsupported) == 0 {
		delete(m.states, nodeID)
		return
	}
	per := make(map[string]ListenerState, len(st.GetListeners())+len(unsupported))
	for _, l := range st.GetListeners() {
		per[l.GetId()] = ListenerState{
			ID:       l.GetId(),
			NodeID:   nodeID,
			Port:     int(l.GetPort()),
			State:    l.GetState(),
			Reason:   l.GetReason(),
			Backends: bCount[l.GetId()],
		}
	}
	for _, u := range unsupported {
		per[u.ID] = u
	}
	m.states[nodeID] = per
}

func hashListeners(ls []*agentpb.PublicTCPProxyListener) string {
	b, _ := proto.MarshalOptions{Deterministic: true}.Marshal(&agentpb.ApplyPublicTCPProxy{Listeners: ls})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
