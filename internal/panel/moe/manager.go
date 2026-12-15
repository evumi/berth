// Package moe coordinates the optional agent-isolated JavaScript executor.
package moe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/moehooks"
	"github.com/evumi/berth/internal/moewire"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/updates"
	"github.com/evumi/berth/internal/selfupdate"
)

type Agents interface {
	Connected(string) bool
	Send(context.Context, string, *agentpb.PanelMessage) (*agentpb.CommandResult, error)
	LastHeartbeat(string) (*agentpb.Heartbeat, bool)
}
type Config struct {
	Store                        store.Store
	Agents                       Agents
	Routes                       core.RouteRefresher
	Edge                         routing.EdgeSource
	Version, DataDir, ReleaseURL string
	PanelURL                     func() string
	HTTP                         *http.Client
	PublicKey                    string
}
type Settings struct {
	Enabled  bool  `json:"enabled"`
	CPU      int32 `json:"cpu"`
	MemoryMB int32 `json:"memory_mb"`
}
type NodeStatus struct {
	Node string `json:"node"`
	core.WAFPluginStatus
}
type View struct {
	Settings Settings     `json:"settings"`
	Nodes    []NodeStatus `json:"nodes"`
}
type Manager struct {
	c          Config
	mu         sync.Mutex
	installed  map[string]string
	nodeErrors map[string]string
	wake       chan struct{}
	slots      chan struct{}
}

func New(c Config) *Manager {
	if c.HTTP == nil {
		c.HTTP = updates.NewHTTPClient(30 * time.Second)
	}
	if c.ReleaseURL == "" {
		c.ReleaseURL = updates.DefaultReleaseURL
	}
	if c.PublicKey == "" {
		c.PublicKey = updates.ReleasePublicKey
	}
	return &Manager{c: c, installed: map[string]string{}, nodeErrors: map[string]string{}, wake: make(chan struct{}, 1), slots: make(chan struct{}, 32)}
}
func (m *Manager) Settings(ctx context.Context) (Settings, error) {
	v := Settings{CPU: 1, MemoryMB: 128}
	b, err := routing.CachedStore(ctx, m.c.Store).System().SystemSetting(ctx, "moe")
	if errors.Is(err, core.ErrNotFound) {
		return v, nil
	}
	if err != nil {
		return v, err
	}
	err = json.Unmarshal(b, &v)
	return v, err
}
func (m *Manager) Put(ctx context.Context, v Settings) error {
	if v.CPU < 1 || v.CPU > 8 || v.MemoryMB < 64 || v.MemoryMB > 1024 {
		return core.ErrInvalid
	}
	b, _ := json.Marshal(v)
	if err := m.c.Store.System().PutSystemSetting(ctx, "moe", b); err != nil {
		return err
	}
	m.Kick()
	if m.c.Routes != nil {
		return m.c.Routes.RefreshRoutes(ctx)
	}
	return nil
}
func (m *Manager) Kick() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}
func (m *Manager) OnHello(node string) {
	m.mu.Lock()
	delete(m.installed, node)
	delete(m.nodeErrors, node)
	m.mu.Unlock()
	m.Kick()
}
func (m *Manager) View(ctx context.Context) (*View, error) {
	p, err := m.Settings(ctx)
	if err != nil {
		return nil, err
	}
	out := &View{Settings: p, Nodes: []NodeStatus{}}
	nodes, err := m.c.Store.System().ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	for _, n := range nodes {
		// A node still being promoted (PreparingIngress) is already reconciled by sync below,
		// including its node errors; leaving it out here hid those errors from the operator
		// until the promotion either succeeded or the readiness wait timed out.
		if !n.Ingress && !n.PreparingIngress() {
			continue
		}
		s := core.WAFPluginStatus{State: "offline"}
		if m.c.Agents != nil && m.c.Agents.Connected(n.ID) {
			s.State = "pending"
			if hb, ok := m.c.Agents.LastHeartbeat(n.ID); ok {
				_ = json.Unmarshal(hb.MoeStatusJson, &s)
			}
		}
		m.mu.Lock()
		if msg := m.nodeErrors[n.ID]; msg != "" && p.Enabled {
			s.State, s.Error = "failed", msg
		}
		m.mu.Unlock()
		out.Nodes = append(out.Nodes, NodeStatus{Node: n.ID, WAFPluginStatus: s})
	}
	return out, nil
}
func (m *Manager) Run(ctx context.Context) {
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	m.Kick()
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
func (m *Manager) nodeError(node, message string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nodeErrors[node] = message
}

// NodeError returns the last JavaScript plugin reconciliation failure recorded for a node
// (sync), or "" if none. The ingress manager surfaces this into a promoting node's phase
// message so a disqualifying problem does not just time out with a generic "did not become
// ready" error.
func (m *Manager) NodeError(node string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.nodeErrors[node]
}
func (m *Manager) sync(ctx context.Context) {
	p, err := m.Settings(ctx)
	if err != nil {
		return
	}
	nodes, err := m.c.Store.System().ListNodes(ctx)
	if err != nil {
		return
	}
	for _, n := range nodes {
		if (!n.Ingress && !n.PreparingIngress()) || m.c.Agents == nil || !m.c.Agents.Connected(n.ID) {
			continue
		}
		want := fmt.Sprintf("%t:%s:%d:%d", p.Enabled, n.Version, p.CPU, p.MemoryMB)
		m.mu.Lock()
		same := m.installed[n.ID] == want
		m.mu.Unlock()
		if same {
			continue
		}
		d := &agentpb.SetMoePlugin{Enabled: p.Enabled, Version: n.Version, CpuLimit: p.CPU, MemoryLimitMb: p.MemoryMB}
		if p.Enabled {
			if n.Version != m.c.Version || !selfupdate.IsRelease(n.Version) || (n.Arch != "amd64" && n.Arch != "arm64") {
				m.nodeError(n.ID, "JavaScript requires a matching released agent on amd64 or arm64")
				continue
			}
			sum, err := m.stage(ctx, n.Version, n.Arch)
			if err != nil {
				m.nodeError(n.ID, "JavaScript artifact staging failed; check the release source and signed artifacts")
				continue
			}
			d.Sha256 = sum
			d.Url = strings.TrimRight(m.c.PanelURL(), "/") + "/downloads/moe/" + n.Version + "/berth-moe-linux-" + n.Arch
		}
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		res, err := m.c.Agents.Send(cctx, n.ID, &agentpb.PanelMessage{RequestId: ids.New("req_"), Cmd: &agentpb.PanelMessage_MoePlugin{MoePlugin: d}})
		cancel()
		if err != nil || !res.GetOk() {
			m.nodeError(n.ID, "JavaScript installation command failed")
			continue
		}
		m.mu.Lock()
		m.installed[n.ID] = want
		delete(m.nodeErrors, n.ID)
		m.mu.Unlock()
	}
}
func (m *Manager) Execute(ctx context.Context, kind, source string, input json.RawMessage) (json.RawMessage, error) {
	p, err := m.Settings(ctx)
	if err != nil || !p.Enabled || m.c.Agents == nil {
		return nil, &moehooks.Error{Code: "unavailable"}
	}
	select {
	case m.slots <- struct{}{}:
		defer func() { <-m.slots }()
	default:
		return nil, &moehooks.Error{Code: "busy"}
	}
	nodes, err := m.c.Store.System().ListNodes(ctx)
	if err != nil {
		return nil, &moehooks.Error{Code: "unavailable"}
	}
	for _, n := range nodes {
		if !n.Ingress || n.Version != m.c.Version || !m.c.Agents.Connected(n.ID) {
			continue
		}
		hb, ok := m.c.Agents.LastHeartbeat(n.ID)
		if !ok {
			continue
		}
		var s core.WAFPluginStatus
		if json.Unmarshal(hb.MoeStatusJson, &s) != nil || s.State != "running" || !s.Isolated || s.Version != m.c.Version {
			continue
		}
		b, err := json.Marshal(moewire.Request{Kind: kind, Source: source, Input: input})
		if err != nil || len(b) > moewire.MaxRequest {
			return nil, &moehooks.Error{Code: "invalid_input"}
		}
		cctx, cancel := context.WithTimeout(ctx, time.Second)
		res, err := m.c.Agents.Send(cctx, n.ID, &agentpb.PanelMessage{RequestId: ids.New("req_"), Cmd: &agentpb.PanelMessage_ExecuteMoe{ExecuteMoe: &agentpb.ExecuteMoe{RequestJson: b}}})
		cancel()
		if err != nil || !res.GetOk() || res.GetMoe() == nil {
			return nil, &moehooks.Error{Code: "unavailable"}
		}
		if res.GetMoe().ErrorCode != "" {
			return nil, &moehooks.Error{Code: "execution_failed"}
		}
		out := res.GetMoe().OutputJson
		if len(out) > moewire.MaxOutput || !json.Valid(out) {
			return nil, &moehooks.Error{Code: "invalid_result"}
		}
		return out, nil
	}
	return nil, &moehooks.Error{Code: "unavailable"}
}
func (m *Manager) Binding(ctx context.Context, os store.OrgStore, project, kind string) (*core.ScriptVersion, *core.ScriptBinding, error) {
	bs, err := os.ScriptBindings(ctx, project)
	if err != nil {
		return nil, nil, err
	}
	for _, b := range bs {
		if b.Kind == kind && b.VersionID != "" {
			v, err := os.ScriptVersion(ctx, b.VersionID)
			if err != nil {
				return nil, nil, err
			}
			if v.Kind != kind || v.ProjectID != project {
				return nil, nil, core.ErrNotFound
			}
			return v, &b, nil
		}
	}
	return nil, nil, nil
}
func (m *Manager) Admit(ctx context.Context, os store.OrgStore, d *core.Deployment, s *core.Service, e *core.Environment) error {
	if s.Platform != "" {
		return nil
	}
	if decision, err := os.ScriptDecision(ctx, d.ID); err == nil {
		if !decision.Allow {
			return errors.New("deployment policy denied")
		}
		return nil
	} else if !errors.Is(err, core.ErrNotFound) {
		return errors.New("deployment policy unavailable")
	}
	v, _, err := m.Binding(ctx, os, s.ProjectID, "deploy")
	if err != nil {
		return errors.New("deployment policy unavailable")
	}
	if v == nil {
		return nil
	}
	op := d.Trigger
	if op == "manual" && d.Image != "" {
		op = "redeploy"
	}
	result, runErr := (moehooks.Runner{Execute: m.Execute}).Deploy(ctx, v.Source, moehooks.DeployInput{Operation: op, ServiceID: s.ID, EnvironmentID: e.ID, EnvironmentKind: string(e.Kind), Commit: d.CommitSHA, ActorID: d.CreatedBy, FromFork: e.FromFork})
	reason := result.Reason
	if runErr != nil {
		result.Allow = false
		reason = "execution_failed"
	}
	if err := os.PutScriptDecision(ctx, core.ScriptDecision{DeploymentID: d.ID, VersionID: v.ID, Allow: result.Allow, Reason: reason, At: time.Now().UTC()}); err != nil {
		return errors.New("deployment policy unavailable")
	}
	if !result.Allow {
		return errors.New("deployment policy denied")
	}
	return nil
}
func (m *Manager) EdgeInput(ctx context.Context, domains []core.Domain) (*routing.EdgeInput, error) {
	out, err := m.c.Edge.EdgeInput(ctx, domains)
	if err != nil {
		return nil, err
	}
	p, err := m.Settings(ctx)
	if err != nil {
		return nil, err
	}
	if !p.Enabled {
		return out, nil
	}
	st := routing.CachedStore(ctx, m.c.Store)
	type scriptPair struct {
		v *core.ScriptVersion
		b *core.ScriptBinding
	}
	envs := map[[2]string]*core.Environment{}
	bindings := map[[2]string]scriptPair{}
	for _, d := range domains {
		if d.StorageEndpoint || d.StorageBucket != "" {
			continue
		}
		os := st.Org(d.OrgID)
		ek := [2]string{d.OrgID, d.EnvironmentID}
		env, seenEnv := envs[ek]
		if !seenEnv {
			env, err = os.Environment(ctx, d.EnvironmentID)
			if err != nil {
				return nil, err
			}
			envs[ek] = env
		}
		pk := [2]string{d.OrgID, env.ProjectID}
		sp, seenBind := bindings[pk]
		if !seenBind {
			v, b, err := m.Binding(ctx, os, env.ProjectID, "request")
			if err != nil {
				return nil, err
			}
			sp = scriptPair{v: v, b: b}
			bindings[pk] = sp
		}
		if sp.v == nil {
			continue
		}
		h := out.Hosts[d.ID]
		h.Script = &core.ScriptProfile{VersionID: sp.v.ID, Source: sp.v.Source, SHA256: sp.v.SHA256, FailClosed: sp.b.FailClosed}
		out.Hosts[d.ID] = h
	}
	return out, nil
}
