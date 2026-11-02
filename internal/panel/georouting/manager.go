// Package georouting prepares local ingress data before publishing geographic routes.
package georouting

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/store"
)

type Agents interface {
	Connected(string) bool
	Capabilities(string) agentsrv.Capabilities
	GeoStatus(string) ([]byte, bool)
	Send(context.Context, string, *agentpb.PanelMessage) (*agentpb.CommandResult, error)
}
type ClientIPs interface {
	ClientIP(context.Context) (core.WAFClientIP, error)
	RefreshClientIP(context.Context)
}
type Config struct {
	Store     store.Store
	Agents    Agents
	Routes    core.RouteRefresher
	Edge      routing.EdgeSource
	IPs       ClientIPs
	IsControl func(core.Node) bool
}
type NodeStatus struct {
	Node   string `json:"node"`
	Name   string `json:"name"`
	Region string `json:"region"`
	core.GeoStatus
}
type View struct {
	Settings        core.GeoPlatform `json:"settings"`
	State           string           `json:"state"`
	Nodes           []NodeStatus     `json:"nodes"`
	DatabaseVersion string           `json:"database_version"`
	Error           string           `json:"error,omitempty"`
}
type Manager struct {
	c             Config
	syncMu        sync.Mutex
	mu            sync.Mutex
	applied       string
	generation    uint64
	routeError    string
	attempts      map[string]time.Time
	commandErrors map[string]string
	wake          chan struct{}
}

func New(c Config) *Manager {
	return &Manager{c: c, wake: make(chan struct{}, 1), attempts: map[string]time.Time{}, commandErrors: map[string]string{}}
}
func (m *Manager) Settings(ctx context.Context) (core.GeoPlatform, error) {
	p := core.GeoPlatform{Rules: []core.GeoRule{}}
	b, err := m.c.Store.System().SystemSetting(ctx, "geo_routing")
	if errors.Is(err, core.ErrNotFound) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	err = json.Unmarshal(b, &p)
	if p.Rules == nil {
		p.Rules = []core.GeoRule{}
	}
	return p, err
}
func (m *Manager) Put(ctx context.Context, p core.GeoPlatform) error {
	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	p.Revision = ids.New("geo")
	if p.Rules == nil {
		p.Rules = []core.GeoRule{}
	}
	if err := p.Validate(); err != nil {
		return err
	}
	if p.Enabled && p.DefaultNode == "" {
		ns, err := m.c.Store.System().ListNodes(ctx)
		if err != nil {
			return err
		}
		for _, n := range ns {
			if m.c.IsControl != nil && m.c.IsControl(n) {
				p.DefaultNode = n.ID
				break
			}
		}
		if p.DefaultNode == "" {
			return core.ErrInvalid
		}
	}
	if p.DefaultNode != "" {
		if _, err := m.c.Store.System().Node(ctx, p.DefaultNode); err != nil {
			return err
		}
	}
	b, _ := json.Marshal(p)
	if err := m.c.Store.System().PutSystemSetting(ctx, "geo_routing", b); err != nil {
		return err
	}
	m.Kick()
	return nil
}
func (m *Manager) Kick() {
	m.mu.Lock()
	m.applied = ""
	m.generation++
	m.attempts = map[string]time.Time{}
	m.commandErrors = map[string]string{}
	m.mu.Unlock()
	select {
	case m.wake <- struct{}{}:
	default:
	}
}
func (m *Manager) snapshot(ctx context.Context) (*View, bool, string, error) {
	p, err := m.Settings(ctx)
	if err != nil {
		return nil, false, "", err
	}
	ns, err := m.c.Store.System().ListNodes(ctx)
	if err != nil {
		return nil, false, "", err
	}
	v := &View{Settings: p, State: "disabled", Nodes: []NodeStatus{}, DatabaseVersion: core.GeoDatabaseVersion}
	ready := p.Enabled
	for _, n := range ns {
		if !n.Ingress || n.OfflineState != core.NodeInService {
			continue
		}
		st := core.GeoStatus{State: "offline"}
		if m.c.Agents != nil && m.c.Agents.Connected(n.ID) {
			st.State = "agent_too_old"
			if m.c.Agents.Capabilities(n.ID).GeoRouting && n.EdgeProxy {
				st.State = "pending"
				if data, ok := m.c.Agents.GeoStatus(n.ID); ok && len(data) < 4096 {
					var reported core.GeoStatus
					if json.Unmarshal(data, &reported) == nil {
						st = reported
					}
				}
			}
		}
		if st.State != "ready" || st.Version != core.GeoDatabaseVersion || st.Revision != p.Revision {
			m.mu.Lock()
			why := m.commandErrors[n.ID]
			m.mu.Unlock()
			if why != "" && st.State != "offline" && st.State != "agent_too_old" {
				st.State = "failed"
				st.Error = why
			}
			ready = false
		}
		v.Nodes = append(v.Nodes, NodeStatus{Node: n.ID, Name: n.Name, Region: n.Region, GeoStatus: st})
	}
	ready = ready && len(v.Nodes) > 0
	// Include all worker regions so changing a backend's region invalidates activation too.
	type nodeRegion struct{ ID, Region string }
	var regions []nodeRegion
	for _, n := range ns {
		regions = append(regions, nodeRegion{n.ID, n.Region})
	}
	b, _ := json.Marshal(struct {
		Settings core.GeoPlatform
		Nodes    []NodeStatus
		Regions  []nodeRegion
		Ready    bool
	}{p, v.Nodes, regions, ready})
	hash := sha256.Sum256(b)
	key := hex.EncodeToString(hash[:])
	m.mu.Lock()
	applied, why := m.applied, m.routeError
	m.mu.Unlock()
	if p.Enabled {
		v.State = "preparing"
		if ready {
			v.State = "activating"
			if applied == key {
				v.State = "active"
			}
		}
		for _, n := range v.Nodes {
			if n.State == "failed" || n.State == "agent_too_old" {
				v.State = "failed"
			}
		}
	} else {
		for _, n := range v.Nodes {
			if n.State == "ready" || n.State == "downloading" || n.State == "verifying" {
				v.State = "disabling"
			}
		}
	}
	v.Error = why
	return v, ready, key, nil
}
func (m *Manager) View(ctx context.Context) (*View, error) {
	v, _, _, e := m.snapshot(ctx)
	return v, e
}
func (m *Manager) Run(ctx context.Context) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	m.sync(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-m.wake:
		}
		m.sync(ctx)
	}
}
func (m *Manager) sync(ctx context.Context) {
	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	m.mu.Lock()
	generation := m.generation
	m.mu.Unlock()
	v, _, key, err := m.snapshot(ctx)
	if err != nil {
		return
	}
	m.mu.Lock()
	current := map[string]bool{}
	for _, n := range v.Nodes {
		current[n.Node] = true
	}
	for id := range m.attempts {
		if !current[id] {
			delete(m.attempts, id)
			delete(m.commandErrors, id)
		}
	}
	m.mu.Unlock()
	if v.Settings.Enabled && m.c.IPs != nil {
		m.c.IPs.RefreshClientIP(ctx)
	}
	// Remove geographic routes before unloading readers. Edge still has safe fallback
	// when a node restarts or becomes unavailable between heartbeat and route delivery.
	m.mu.Lock()
	needs := m.applied != key
	m.mu.Unlock()
	if needs && m.c.Routes != nil {
		err = m.c.Routes.RefreshRoutes(ctx)
		m.mu.Lock()
		if err == nil {
			// Service policies are read during rendering, outside the snapshot hash.
			// A concurrent edit must remain dirty after this older refresh completes.
			if m.generation == generation {
				m.applied = key
			}
			m.routeError = ""
		} else {
			m.routeError = "Some ingress nodes have not confirmed the routing configuration"
		}
		m.mu.Unlock()
		if err != nil && !v.Settings.Enabled {
			return
		}
	}
	if m.c.Agents == nil {
		return
	}
	for _, n := range v.Nodes {
		if !m.c.Agents.Connected(n.Node) || !m.c.Agents.Capabilities(n.Node).GeoRouting {
			continue
		}
		if v.Settings.Enabled && n.State == "ready" && n.Version == core.GeoDatabaseVersion && n.Revision == v.Settings.Revision || !v.Settings.Enabled && n.State == "disabled" {
			continue
		}
		m.mu.Lock()
		last := m.attempts[n.Node]
		m.mu.Unlock()
		if time.Since(last) < time.Minute {
			continue
		}
		m.mu.Lock()
		m.attempts[n.Node] = time.Now()
		m.mu.Unlock()
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		res, sendErr := m.c.Agents.Send(cctx, n.Node, &agentpb.PanelMessage{RequestId: ids.New("cmd"), Cmd: &agentpb.PanelMessage_GeoIp{GeoIp: &agentpb.SetGeoIP{Enabled: v.Settings.Enabled, Version: core.GeoDatabaseVersion, Revision: v.Settings.Revision}}})
		cancel()
		m.mu.Lock()
		delete(m.commandErrors, n.Node)
		if sendErr != nil || !res.GetOk() {
			m.commandErrors[n.Node] = "Agent could not apply GeoIP settings; check its version, connectivity and data directory permissions"
		}
		m.mu.Unlock()
	}
}
func (m *Manager) EdgeInput(ctx context.Context, ds []core.Domain) (*routing.EdgeInput, error) {
	out, err := m.c.Edge.EdgeInput(ctx, ds)
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = &routing.EdgeInput{Hosts: map[string]routing.EdgeHost{}}
	}
	if out.Hosts == nil {
		out.Hosts = map[string]routing.EdgeHost{}
	}
	v, ready, _, err := m.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	if !ready {
		return out, nil
	}
	ip, err := m.c.IPs.ClientIP(ctx)
	if err != nil {
		return nil, err
	}
	ns, err := m.c.Store.System().ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	out.NodeRegions = map[string]string{}
	for _, n := range ns {
		out.NodeRegions[n.ID] = n.Region
	}
	for _, d := range ds {
		if d.StorageEndpoint || d.StorageBucket != "" {
			continue
		}
		os := m.c.Store.Org(d.OrgID)
		svc, err := os.Service(ctx, d.ServiceID)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if svc.Platform != "" || !svc.Public || svc.Source.Type == core.SourceDatabase || svc.Port == 0 || svc.Stateful || len(svc.Volumes) > 0 {
			continue
		}
		env, err := os.Environment(ctx, d.EnvironmentID)
		if err != nil {
			return nil, err
		}
		if env.ProjectID != svc.ProjectID || env.Status == core.EnvDeleted {
			continue
		}
		policy, err := os.ServiceGeoRouting(ctx, svc.ID)
		if err != nil {
			return nil, err
		}
		enabled := policy.Previews
		if env.Kind == core.EnvProduction {
			enabled = policy.Production
		}
		if !enabled {
			continue
		}
		h := out.Hosts[d.ID]
		h.Geo = &core.GeoProfile{DefaultNode: v.Settings.DefaultNode, Rules: v.Settings.Rules, ClientIP: ip}
		out.Hosts[d.ID] = h
	}
	return out, nil
}
