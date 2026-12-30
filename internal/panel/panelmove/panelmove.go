// Package panelmove moves the panel to another node of the platform, one step at a time, with
// the state kept so a restart of either panel continues where it was.
//
// The old panel prepares: it tells every node the new panel's address, tells the ingress
// relays its HTTP origin, and offers the target a preparatory snapshot to start a standby
// from. The switch retires the old panel (disaster.Retire), which then only serves its final
// snapshot to the target. The target restores it, which starts a new panel epoch, and runs.
// Nothing here copies data while a panel writes: the final snapshot is taken by the retired
// panel, after its writing process ended.
package panelmove

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/disaster"
	"github.com/evumi/berth/internal/panel/maintenance"
)

// SettingKey is the system setting holding the move (a State). It travels in the snapshots,
// so the new panel knows it is the destination of one.
const SettingKey = "panel_move"

const (
	// PathPrefix is where both the running and the retired old panel serve the snapshots.
	PathPrefix = "/api/v1/panel-move/"

	sidecarFile = "panel-move.json" // what the retired panel needs to serve; never in a backup
	keyFile     = "panel-move.key"  // the snapshots' encryption key; never in a backup
	archiveDir  = "panel-move"
)

// Phases of a move, in order.
const (
	PhasePrepared  = "prepared"  // addresses pushed, the target may start a standby
	PhaseSwitching = "switching" // the old panel is retired and serves its final snapshot
	PhasePromoted  = "promoted"  // this panel is the restored one, running
)

// State is the move as both panels and the node page see it.
type State struct {
	ID             string `json:"id"`
	TargetNodeID   string `json:"target_node_id"`
	TargetNodeName string `json:"target_node_name"`
	// GRPCEndpoint is the new panel's agent address, added to the nodes' endpoint lists;
	// HTTPBackend its HTTP origin, added to the ingress relays' backends.
	GRPCEndpoint string `json:"grpc_endpoint"`
	HTTPBackend  string `json:"http_backend"`
	// GRPCPublicEndpoint is the new panel's agent address on its public IP ("" when the target
	// has none), listed after the mesh one. The control stream runs over the mesh and falls
	// back to a public address when the mesh path is down; without this the only public
	// address a node has after a move is the old machine's, so every mesh blip takes the node
	// offline until the mesh is back.
	GRPCPublicEndpoint string `json:"grpc_public_endpoint,omitempty"`
	// AuthHash is the hex SHA-256 of the bearer the target presents for the snapshots.
	AuthHash  string    `json:"auth_hash"`
	Phase     string    `json:"phase"`
	CreatedBy string    `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
	// SourceEpoch is the old panel's epoch: a panel with a higher one that reads this state is
	// the restored destination.
	SourceEpoch uint64 `json:"source_epoch"`
	// TargetPublicIP is the target node's public address, for the new panel's --public-ip.
	TargetPublicIP string    `json:"target_public_ip"`
	SwitchedAt     time.Time `json:"switched_at"`
	PromotedAt     time.Time `json:"promoted_at"`
	// SourceHosts are the old machine's own IP addresses (public and mesh) as the old panel
	// knew them when the move began. Complete retires the agent endpoints on them: nothing
	// answers there for good, and DNS names are not listed because they follow the panel.
	SourceHosts []string `json:"source_hosts,omitempty"`
	// Retiring are the old machine's listed addresses while Complete takes them off the live list
	// and puts them on the retired one: in between only this knows them.
	Retiring []string `json:"retiring,omitempty"`
	// What the lists were before the move, restored when it is cancelled.
	PreviousEndpoints []string `json:"previous_endpoints"`
	PreviousBackends  []string `json:"previous_backends"`
	// Headscale is the container of the Headscale this move takes along ("": Headscale is not
	// moved). HeadscaleStopped: the switch stopped it on the old machine (or was about to); a
	// move that is given up afterwards starts it there again.
	Headscale        string `json:"headscale,omitempty"`
	HeadscaleStopped bool   `json:"headscale_stopped,omitempty"`
}

// MeshProbe is whether the target reaches Headscale at the address its panel will use.
type MeshProbe struct {
	URL   string `json:"url"`
	Error string `json:"error,omitempty"`
}

// NodeStatus is one node's readiness for the switch.
type NodeStatus struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Connected bool   `json:"connected"`
	// KnowsNewPanel: the node saved an endpoint list holding the new panel's address. A node
	// that does not would only dial the old panel after the switch.
	KnowsNewPanel bool `json:"knows_new_panel"`
	// EndpointsSupported is false for an agent too old to take the list, EpochSupported for
	// one that would follow the old panel again if it came back: upgrade it first.
	EndpointsSupported bool `json:"endpoints_supported"`
	EpochSupported     bool `json:"epoch_supported"`
}

// Status is the move with what the switch waits for.
type Status struct {
	Move *State `json:"move"`
	// This panel's part: "source" (it prepares and will retire) or "destination".
	Role  string       `json:"role,omitempty"`
	Nodes []NodeStatus `json:"nodes"`
	// Standby is the target's panel as probed at HTTPBackend: "standby" (restored and waiting),
	// "unreachable", or what it answered.
	Standby string `json:"standby,omitempty"`
	// TargetStep is how far the target node's own work is ("config", "standby", "waiting",
	// "restore", "active", "failed"), TargetError why it failed; empty when it cannot be asked.
	TargetStep  string `json:"target_step,omitempty"`
	TargetError string `json:"target_error,omitempty"`
	// Registry is the copy of the panel's image registry to the target, as the target reports
	// it (nil: this panel runs no registry, or the target has not said yet).
	Registry *RegistryProgress `json:"registry,omitempty"`
	// Headscale is the target's side of taking Headscale along (nil: it is not moved, or the
	// target has not said yet).
	Headscale *HeadscaleProgress `json:"headscale,omitempty"`
	// HeadscaleDown says that a switch that did not happen left Headscale stopped on this
	// machine and that the panel is starting it again ("": it is not so). The mesh has no
	// control plane meanwhile: more than a reason not to switch.
	HeadscaleDown string `json:"headscale_down,omitempty"`
	// Blockers are why the switch would be refused now (empty: ready).
	Blockers []string `json:"blockers"`
	// Warnings do not block the switch: what the admin must know or do around it.
	Warnings []string `json:"warnings"`
}

type settings interface {
	SystemSetting(ctx context.Context, key string) ([]byte, error)
	PutSystemSetting(ctx context.Context, key string, value []byte) error
	DeleteSystemSetting(ctx context.Context, key string) error
}

// Endpoints is the nodes' panel endpoint list (agentsrv.Server).
type Endpoints interface {
	AgentEndpoints(ctx context.Context) ([]string, error)
	SetAgentEndpoints(ctx context.Context, addrs []string) ([]string, error)
	AgentEndpointStatus() []agentsrv.EndpointStatus
}

// RetiredEndpoints is the list of control plane addresses agents must stop dialing
// (agentsrv.Server). An Endpoints without it leaves the old addresses in place.
type RetiredEndpoints interface {
	AgentRetiredEndpoints(ctx context.Context) ([]string, error)
	SetAgentRetiredEndpoints(ctx context.Context, addrs []string) ([]string, error)
}

// Backends is the ingress relays' panel origin list (routing.Refresher).
type Backends interface {
	PanelBackends(ctx context.Context) ([]string, error)
	SetPanelBackends(ctx context.Context, origins []string) ([]string, error)
}

// AgentSender sends one command to a node's agent (agentsrv.Registry).
type AgentSender interface {
	Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error)
}

// HeadscaleMover takes the Headscale that runs next to the old panel along. The work is done
// on the old machine by its agent, as root (cmd/berth-panel move-headscale).
type HeadscaleMover interface {
	// Describe is the Headscale on this panel's machine, and whether a move can take it.
	Describe(ctx context.Context) (*HeadscaleDescription, error)
	// CheckTarget is why the node could not serve this Headscale (nil: it can).
	CheckTarget(ctx context.Context, target core.Node) error
	// Image saves the container's image and description where the target fetches them.
	// The target is the node Headscale moves to.
	Image(ctx context.Context, target core.Node) (*HeadscaleInfo, error)
	// Stop stops Headscale for good and seals its data for the target. A Stop that fails
	// leaves it running.
	Stop(ctx context.Context) error
	// Start undoes Stop; without a stopped Headscale it does nothing.
	Start(ctx context.Context) error
}

// Config wires a Manager.
type Config struct {
	DataDir string
	// Unsupported, when set, is why Start refuses (the panel's state is not a berth.db file the
	// snapshots can carry, as with PostgreSQL).
	Unsupported string
	Version     string
	// Epoch is this panel's epoch (disaster.Epoch).
	Epoch     uint64
	Settings  settings
	Nodes     func(ctx context.Context) ([]core.Node, error)
	Connected func(nodeID string) bool
	// IsControlNode reports whether the node is this panel's own machine.
	IsControlNode func(core.Node) bool
	Endpoints     Endpoints
	Backends      Backends
	// GRPCPort and HTTPPort are the ports the new panel listens on (this panel's own).
	GRPCPort, HTTPPort int
	// Arch is this panel's architecture ("" skips the check): the target runs this program.
	Arch string
	// Agents sends the target's agent its part (nil: the admin runs move-in by hand).
	// MoveInSupported reports whether a node's agent can do it.
	Agents          AgentSender
	MoveInSupported func(nodeID string) bool
	// SourceURLs are this panel's base URLs as the target reaches them, best first: its mesh
	// address (which still answers after the switch, when ingress relays have no ready panel),
	// then its public URL. BinarySHA256 is the hex digest of this panel's program.
	SourceURLs   func() []string
	BinarySHA256 func() (string, error)
	// Warnings are what the new panel will not have after the move (this panel's own setup).
	Warnings func(ctx context.Context, s *State) []string
	// MoveBlockers are reasons of this panel's own setup not to switch (the mesh's control
	// plane would be cut off): shown before a move is started (s nil), and they refuse the
	// switch.
	MoveBlockers func(ctx context.Context, s *State) []string
	// AfterMove is what the new panel still waits for after a move (where the mesh's names
	// point): shown on the destination until the move is finished.
	AfterMove func(ctx context.Context, s *State) []string
	// Headscale takes the Headscale next to this panel along (nil: Headscale is not moved).
	Headscale HeadscaleMover
	// Maintenance is held while a move is prepared and while it switches (nil: nothing else to
	// exclude). In between the stored move itself keeps other work out (Active).
	Maintenance *maintenance.Lock
	// RecoverEvery is the pause between attempts to start a Headscale a failed switch left
	// stopped (default 5 s; negative: no attempts in the background); Log is told why an
	// attempt failed.
	RecoverEvery time.Duration
	Log          func(msg string, err error)
	// Prefetch warms what MoveBlockers and Warnings look up over the network (DNS), before
	// the switch takes the manager's lock.
	Prefetch func(ctx context.Context)
	// Registry is this panel's image registry (nil func or nil result: none, or its address is
	// not known yet). Its images are copied to the target's registry.
	Registry func() *RegistryInfo
	Now      func() time.Time
	// Probe asks the target's panel for its readiness body (tests). Default: an HTTP GET.
	Probe func(ctx context.Context, origin string) string
}

// Manager runs the old panel's side of a move and the new panel's view of it.
type Manager struct {
	cfg Config
	// The background recovery of a Headscale a failed switch left stopped (KeepRecovering).
	bgMu       sync.Mutex
	bg         context.Context
	recovering bool
	// mu serializes Start, Switch, Cancel, Complete and Promote: a cancel between a switch's
	// stored state and its retirement would delete the key a retired panel needs.
	mu sync.Mutex
}

func New(cfg Config) *Manager {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Probe == nil {
		cfg.Probe = probe
	}
	return &Manager{cfg: cfg}
}

// Token derivations: the admin copies one token to the target; the bearer that fetches the
// snapshots and the key that decrypts them both come from it, and neither gives the other.
func tokenAuth(token string) string {
	sum := sha256.Sum256([]byte("berth-panel-move-auth\n" + token))
	return hex.EncodeToString(sum[:])
}

// TokenKey is the snapshots' encryption key for a token (the target derives the same).
func TokenKey(token string) []byte {
	sum := sha256.Sum256([]byte("berth-panel-move-key\n" + token))
	return sum[:]
}

// TokenBearer is what the target sends as Authorization: Bearer.
func TokenBearer(token string) string { return tokenAuth(token) }

func hashHex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func (m *Manager) load(ctx context.Context) (*State, error) {
	b, err := m.cfg.Settings.SystemSetting(ctx, SettingKey)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var s State
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("panel move state: %w", err)
	}
	return &s, nil
}

func (m *Manager) save(ctx context.Context, s *State) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return m.cfg.Settings.PutSystemSetting(ctx, SettingKey, b)
}

// role is this panel's part in the stored move.
func (m *Manager) role(s *State) string {
	if m.cfg.Epoch > s.SourceEpoch {
		return "destination"
	}
	return "source"
}

// Start prepares a move to the node: the nodes learn the new panel's address, the relays its
// origin, and a preparatory snapshot waits for the target. It returns the token the target
// needs, shown once. Errors: core.ErrNotFound for an unknown node, core.ErrConflict when a move
// exists or the node cannot be a panel.
func (m *Manager) Start(ctx context.Context, nodeID, by string) (*State, string, error) {
	if m.cfg.Unsupported != "" {
		return nil, "", fmt.Errorf("%s: %w", m.cfg.Unsupported, core.ErrConflict)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	release, err := m.cfg.Maintenance.Acquire(maintenance.PanelMove)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %w", err, core.ErrConflict)
	}
	defer release()
	if cur, err := m.load(ctx); err != nil {
		return nil, "", err
	} else if cur != nil {
		return nil, "", fmt.Errorf("a panel move to node %s is already %s: %w", cur.TargetNodeName, cur.Phase, core.ErrConflict)
	}
	nodes, err := m.cfg.Nodes(ctx)
	if err != nil {
		return nil, "", err
	}
	var target *core.Node
	for i := range nodes {
		if nodes[i].ID == nodeID {
			target = &nodes[i]
		}
	}
	if target == nil {
		return nil, "", fmt.Errorf("node %s: %w", nodeID, core.ErrNotFound)
	}
	name := target.Name
	if name == "" {
		name = target.ID
	}
	switch addr, perr := netip.ParseAddr(target.BackendIP); {
	case m.cfg.IsControlNode != nil && m.cfg.IsControlNode(*target):
		return nil, "", fmt.Errorf("node %s is the machine this panel runs on: %w", name, core.ErrConflict)
	case target.Status != core.NodeOnline || !m.cfg.Connected(target.ID) || target.OfflineState != core.NodeInService:
		return nil, "", fmt.Errorf("node %s is not online and in service: %w", name, core.ErrConflict)
	case m.cfg.Arch != "" && target.Arch != "" && target.Arch != m.cfg.Arch:
		return nil, "", fmt.Errorf("node %s is %s and this panel's program is %s; the target fetches the panel program from this panel, so it must be the same architecture: %w", name, target.Arch, m.cfg.Arch, core.ErrConflict)
	case m.cfg.Agents != nil && m.cfg.MoveInSupported != nil && !m.cfg.MoveInSupported(target.ID):
		return nil, "", fmt.Errorf("node %s runs an agent too old to take the panel; upgrade it: %w", name, core.ErrConflict)
	case perr != nil || addr.IsLoopback() || addr.IsUnspecified():
		// The other nodes and the ingress relays reach the new panel at this address.
		return nil, "", fmt.Errorf("node %s has no mesh address the other nodes can reach: %w", name, core.ErrConflict)
	}
	// Headscale goes with the panel when it runs next to it in a form a move can run again
	// on the target. Otherwise it stays, and the checks before the switch say so.
	carry := false
	if m.cfg.Headscale != nil {
		if d, err := m.cfg.Headscale.Describe(ctx); err == nil && d.Movable() {
			if err := m.cfg.Headscale.CheckTarget(ctx, *target); err != nil {
				return nil, "", fmt.Errorf("node %s cannot take Headscale: %w: %w", name, err, core.ErrConflict)
			}
			carry = true
		}
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, "", err
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	id := make([]byte, 8)
	_, _ = rand.Read(id)
	s := &State{
		ID: "pmv_" + hex.EncodeToString(id), TargetNodeID: target.ID, TargetNodeName: name,
		GRPCEndpoint:   net.JoinHostPort(target.BackendIP, strconv.Itoa(m.cfg.GRPCPort)),
		HTTPBackend:    "http://" + net.JoinHostPort(target.BackendIP, strconv.Itoa(m.cfg.HTTPPort)),
		TargetPublicIP: target.PublicIP,
		AuthHash:       hashHex(tokenAuth(token)), Phase: PhasePrepared, CreatedBy: by, CreatedAt: m.cfg.Now().UTC(), SourceEpoch: m.cfg.Epoch,
	}
	if s.PreviousEndpoints, err = m.cfg.Endpoints.AgentEndpoints(ctx); err != nil {
		return nil, "", err
	}
	s.SourceHosts = m.sourceHosts(ctx, target)
	if a, err := netip.ParseAddr(target.PublicIP); err == nil && a.IsGlobalUnicast() && !a.IsPrivate() && a.Unmap().String() != target.BackendIP {
		s.GRPCPublicEndpoint = net.JoinHostPort(a.Unmap().String(), strconv.Itoa(m.cfg.GRPCPort))
	}
	if s.PreviousBackends, err = m.cfg.Backends.PanelBackends(ctx); err != nil {
		return nil, "", err
	}
	// The key and the snapshot before any list changes: a failure here changes nothing.
	if err := os.WriteFile(filepath.Join(m.cfg.DataDir, keyFile), TokenKey(token), 0o600); err != nil {
		return nil, "", err
	}
	if err := m.snapshot(ctx, "prep"); err != nil {
		m.removeFiles()
		return nil, "", fmt.Errorf("preparatory snapshot: %w", err)
	}
	if carry {
		// The image and how the container runs, next to the snapshot: the target loads the
		// image before the switch, so the switch only waits for Headscale's data.
		info, err := m.cfg.Headscale.Image(ctx, *target)
		if err != nil {
			m.removeFiles()
			return nil, "", fmt.Errorf("save Headscale's image for node %s: %w", name, err)
		}
		s.Headscale = info.Container
	}
	// Before the sidecar: once a move can be fetched, its registry can be too.
	if m.cfg.Registry != nil {
		if info := m.cfg.Registry(); info != nil && info.Addr != "" {
			if err := writeRegistryInfo(m.cfg.DataDir, info); err != nil {
				m.removeFiles()
				return nil, "", err
			}
		}
	}
	if err := m.writeSidecar(s); err != nil {
		m.removeFiles()
		return nil, "", err
	}
	if err := m.save(ctx, s); err != nil {
		m.removeFiles()
		return nil, "", err
	}
	undo := func(cause error) (*State, string, error) {
		_ = m.cancel(context.WithoutCancel(ctx))
		return nil, "", cause
	}
	if _, err := m.cfg.Endpoints.SetAgentEndpoints(ctx, s.endpointsWithNewPanel()); err != nil {
		return undo(fmt.Errorf("tell the nodes the new panel address: %w", err))
	}
	if _, err := m.cfg.Backends.SetPanelBackends(ctx, appendNew(s.PreviousBackends, s.HTTPBackend)); err != nil {
		return undo(fmt.Errorf("tell the ingress relays the new panel origin: %w", err))
	}
	// The target's agent does the rest on its node: the token travels on the agent stream
	// (mTLS) and nowhere else.
	if m.cfg.Agents != nil {
		sum, err := m.cfg.BinarySHA256()
		if err != nil {
			return undo(fmt.Errorf("read this panel's program: %w", err))
		}
		res, err := m.cfg.Agents.Send(ctx, target.ID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_PanelMoveIn{
			PanelMoveIn: &agentpb.PanelMoveIn{From: m.cfg.SourceURLs(), Token: token, BinarySha256: sum}}})
		if err == nil && !res.GetOk() {
			err = errors.New(res.GetError())
		}
		if err != nil {
			return undo(fmt.Errorf("node %s could not start taking the panel: %w", name, err))
		}
	}
	return s, token, nil
}

// endpointsWithNewPanel is the list the nodes get for the move: what they had, the new panel's
// mesh address, and its public one while the list has room (the mesh address is the one the
// switch waits for, so it is never the one left out).
func (s *State) endpointsWithNewPanel() []string {
	list := appendNew(s.PreviousEndpoints, s.GRPCEndpoint)
	if s.GRPCPublicEndpoint != "" && len(list) < agentsrv.MaxPanelEndpoints {
		list = appendNew(list, s.GRPCPublicEndpoint)
	}
	return list
}

func appendNew(list []string, v string) []string {
	if slices.Contains(list, v) {
		return slices.Clone(list)
	}
	return append(slices.Clone(list), v)
}

// Status is the move and what the switch waits for (Move nil: none).
func (m *Manager) Status(ctx context.Context) (*Status, error) {
	if m.cfg.Prefetch != nil {
		m.cfg.Prefetch(ctx)
	}
	return m.status(ctx)
}

// status is Status without the lookups over the network: what they found is remembered, and
// the switch, which holds the manager's lock, reads only that.
func (m *Manager) status(ctx context.Context) (*Status, error) {
	s, err := m.load(ctx)
	if err != nil {
		return nil, err
	}
	out := &Status{Move: s, Nodes: []NodeStatus{}, Blockers: []string{}, Warnings: []string{}}
	if m.cfg.Warnings != nil && (s == nil || m.role(s) == "source") {
		out.Warnings = append(out.Warnings, m.cfg.Warnings(ctx, s)...)
	}
	if m.cfg.Unsupported != "" && s == nil {
		// Shown before the admin picks a target, not only as Start's refusal.
		out.Blockers = append(out.Blockers, m.cfg.Unsupported)
	}
	if m.cfg.MoveBlockers != nil && (s == nil || (m.role(s) == "source" && s.Phase == PhasePrepared)) {
		out.Blockers = append(out.Blockers, m.cfg.MoveBlockers(ctx, s)...)
	}
	if s == nil {
		return out, nil
	}
	out.Role = m.role(s)
	// Only while the panel is the one bringing it back: after a switch that was undone by hand
	// (retire --undo) the record still says "stopped" although Headscale runs again, and the
	// alarm would be false.
	if retired, _ := disaster.Retired(m.cfg.DataDir); out.Role == "source" && s.HeadscaleStopped && retired == nil && s.Phase == PhasePrepared {
		out.HeadscaleDown = "Headscale (container " + s.Headscale + ") was stopped on this machine for a switch that did not happen, and it could not be started again yet. The mesh has no control plane until it runs: nodes keep the connections they have, none can join or rejoin. The panel tries again every few seconds (it needs this machine's agent to be connected); if this stays, start it on this machine by hand: docker start " + s.Headscale + ", then cancel the move, which gives it its restart policy back."
		if s.Phase == PhasePrepared {
			out.Blockers = append(out.Blockers, "Headscale is stopped on this machine and is being started again")
		}
	}
	nodes, err := m.cfg.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	known := map[string]agentsrv.EndpointStatus{}
	for _, st := range m.cfg.Endpoints.AgentEndpointStatus() {
		known[st.NodeID] = st
	}
	for _, n := range nodes {
		if n.OfflineState == core.NodeOfflineDone {
			continue // taken out of service on purpose: it runs nothing to lose
		}
		st, connected := known[n.ID]
		ns := NodeStatus{ID: n.ID, Name: n.Name, Connected: connected && m.cfg.Connected(n.ID),
			EndpointsSupported: st.Supported, EpochSupported: st.PanelEpochSupported, KnowsNewPanel: slices.Contains(st.Endpoints, s.GRPCEndpoint)}
		out.Nodes = append(out.Nodes, ns)
		if out.Role != "source" || s.Phase != PhasePrepared {
			continue
		}
		label := n.Name
		if label == "" {
			label = n.ID
		}
		switch {
		case !ns.Connected:
			out.Blockers = append(out.Blockers, fmt.Sprintf("node %s is not connected, so it cannot learn the new panel's address", label))
		case !ns.EndpointsSupported || !ns.EpochSupported:
			out.Blockers = append(out.Blockers, fmt.Sprintf("node %s runs an agent too old to follow a moved panel; upgrade it", label))
		case !ns.KnowsNewPanel:
			out.Blockers = append(out.Blockers, fmt.Sprintf("node %s has not saved the new panel's address yet", label))
		}
	}
	if out.Role == "source" && s.Phase == PhasePrepared && s.Headscale != "" {
		// Headscale's embedded DERP stops with it. A machine that reaches the mesh only
		// through that relay loses the other one at the switch: the target could not fetch
		// the final snapshot and Headscale's data from this panel's mesh address.
		for _, n := range nodes {
			if n.MeshRelayed && (n.ID == s.TargetNodeID || (m.cfg.IsControlNode != nil && m.cfg.IsControlNode(n))) {
				label := n.Name
				if label == "" {
					label = n.ID
				}
				out.Blockers = append(out.Blockers, fmt.Sprintf("node %s reaches the mesh only through Headscale's DERP relay, which stops with Headscale at the switch: the destination could not fetch the final snapshot from this machine. Give it a direct path first (UDP 41641; the node page says when it is no longer relayed)", label))
			}
		}
	}
	if out.Role == "source" && s.Phase == PhaseSwitching && m.cfg.Agents != nil && m.cfg.Connected(s.TargetNodeID) {
		// A switch that was given up (the retirement was undone): what the target got to,
		// and why it stopped, is what the admin needs before cancelling.
		actx, cancel := context.WithTimeout(ctx, 3*time.Second)
		res, err := m.cfg.Agents.Send(actx, s.TargetNodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_PanelMoveStatus{PanelMoveStatus: &agentpb.PanelMoveStatus{}}})
		cancel()
		var st struct {
			Step      string             `json:"step"`
			Error     string             `json:"error"`
			Headscale *HeadscaleProgress `json:"headscale"`
		}
		if err == nil && res.GetOk() && json.Unmarshal(res.GetPanelMoveJson(), &st) == nil {
			out.TargetStep, out.TargetError, out.Headscale = st.Step, st.Error, st.Headscale
			if st.Step == "failed" {
				out.Warnings = append(out.Warnings, fmt.Sprintf("Node %s did not take the panel over: %s. Cancelling the move removes what it put on that node.", s.TargetNodeName, st.Error))
			}
		}
	}
	if out.Role == "source" && s.Phase == PhasePrepared && m.cfg.Agents != nil && m.cfg.Connected(s.TargetNodeID) {
		actx, cancel := context.WithTimeout(ctx, 3*time.Second)
		res, err := m.cfg.Agents.Send(actx, s.TargetNodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_PanelMoveStatus{PanelMoveStatus: &agentpb.PanelMoveStatus{}}})
		cancel()
		var st struct {
			Step      string             `json:"step"`
			Error     string             `json:"error"`
			Running   *bool              `json:"running"`
			Registry  *RegistryProgress  `json:"registry"`
			Mesh      *MeshProbe         `json:"mesh"`
			Headscale *HeadscaleProgress `json:"headscale"`
		}
		if err == nil && res.GetOk() && json.Unmarshal(res.GetPanelMoveJson(), &st) == nil {
			out.TargetStep, out.TargetError = st.Step, st.Error
			out.Registry, out.Headscale = st.Registry, st.Headscale
			// Headscale's image is loaded on the target before the switch: the switch stops
			// Headscale here, and must not find out then that it cannot run there.
			if s.Headscale != "" && st.Step != "failed" {
				switch {
				case st.Headscale == nil && st.Step == "waiting":
					out.Blockers = append(out.Blockers, fmt.Sprintf("node %s has not prepared Headscale", s.TargetNodeName))
				case st.Headscale != nil && st.Headscale.State == "failed":
					out.Blockers = append(out.Blockers, fmt.Sprintf("node %s cannot run Headscale: %s", s.TargetNodeName, st.Headscale.Error))
				case st.Headscale != nil && st.Headscale.State != "ready":
					out.Blockers = append(out.Blockers, fmt.Sprintf("node %s is still loading Headscale's image", s.TargetNodeName))
				}
			}
			if st.Mesh != nil && st.Mesh.Error != "" {
				out.Blockers = append(out.Blockers, fmt.Sprintf("node %s cannot reach Headscale at %s (%s): the new panel could not manage the mesh from there", s.TargetNodeName, st.Mesh.URL, st.Mesh.Error))
			}
			// The images are copied before the switch, so the switch only waits for what was
			// built since. A target that never reports a copy runs a panel program without it.
			if readRegistryInfo(m.cfg.DataDir) != nil && st.Step != "failed" {
				switch {
				case st.Registry == nil && st.Step == "waiting":
					out.Blockers = append(out.Blockers, fmt.Sprintf("node %s has not started copying the image registry", s.TargetNodeName))
				case st.Registry != nil && st.Registry.State == "failed":
					out.Blockers = append(out.Blockers, fmt.Sprintf("the image registry could not be copied to node %s (it keeps trying): %s", s.TargetNodeName, st.Registry.Error))
				case st.Registry != nil && st.Registry.State != "done":
					out.Blockers = append(out.Blockers, fmt.Sprintf("the image registry is still being copied to node %s", s.TargetNodeName))
				}
			}
			switch {
			case st.Step == "failed":
				out.Blockers = append(out.Blockers, fmt.Sprintf("node %s could not prepare the panel: %s", s.TargetNodeName, st.Error))
			case st.Running != nil && !*st.Running:
				// Its standby may still answer, but nothing there waits for the final snapshot
				// any more (the node restarted, the unit was stopped): a switch now would
				// retire this panel with no panel to follow it.
				out.TargetStep, out.TargetError = "failed", "the node is no longer waiting for the switch"
				out.Blockers = append(out.Blockers, fmt.Sprintf("node %s is no longer waiting for the switch (it restarted or its move-in was stopped); cancel the move and prepare it again", s.TargetNodeName))
			}
		}
	}
	if out.Role == "destination" && s.Phase == PhasePromoted && m.cfg.Agents != nil && m.cfg.Connected(s.TargetNodeID) {
		// The images built between the preparation and the switch arrive after this panel
		// started; until then a deployment of one of them cannot be pulled.
		actx, cancel := context.WithTimeout(ctx, 3*time.Second)
		res, err := m.cfg.Agents.Send(actx, s.TargetNodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_PanelMoveStatus{PanelMoveStatus: &agentpb.PanelMoveStatus{}}})
		cancel()
		var st struct {
			Registry *RegistryProgress `json:"registry"`
		}
		if err == nil && res.GetOk() && json.Unmarshal(res.GetPanelMoveJson(), &st) == nil && st.Registry != nil {
			out.Registry = st.Registry
			switch st.Registry.State {
			case "done":
			case "failed":
				out.Warnings = append(out.Warnings, "Not every image of the old panel's registry was copied here ("+st.Registry.Error+"). A service whose image is missing must be built again before it can be rolled back, scaled or started on another node.")
			default:
				out.Warnings = append(out.Warnings, "The images built just before the switch are still being copied from the old panel's registry.")
			}
		}
	}
	if out.Role == "destination" && s.Phase == PhasePromoted && m.cfg.AfterMove != nil {
		out.Warnings = append(out.Warnings, m.cfg.AfterMove(ctx, s)...)
	}
	if out.Role == "source" && s.Phase == PhasePrepared {
		out.Standby = m.cfg.Probe(ctx, s.HTTPBackend)
		if out.Standby != "standby" {
			out.Blockers = append(out.Blockers, fmt.Sprintf("the standby panel on node %s is not ready (%s); run the prepare command there first", s.TargetNodeName, out.Standby))
		}
	}
	return out, nil
}

// Cancel gives up a move that has not switched: the lists go back and the snapshot is removed.
func (m *Manager) Cancel(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cancel(ctx)
}

func (m *Manager) cancel(ctx context.Context) error {
	s, err := m.load(ctx)
	if err != nil || s == nil {
		return err
	}
	// A switch that never retired this panel (it failed half way), or whose retirement was
	// undone because the new panel never started, is this running panel's to give up: it is
	// serving, so it was not replaced.
	if retired, _ := disaster.Retired(m.cfg.DataDir); m.role(s) != "source" || retired != nil || (s.Phase != PhasePrepared && s.Phase != PhaseSwitching) {
		return fmt.Errorf("the panel move already switched; it cannot be cancelled: %w", core.ErrConflict)
	}
	// Before anything is undone here.
	// A target that cannot be reached keeps a standby that never gets a final snapshot. One
	// that answers that the panel already moved to it is the panel now: nothing is cancelled.
	// removed: the target's agent said that nothing of this move's Headscale is left there.
	removed := false
	if m.cfg.Agents != nil && m.cfg.Connected(s.TargetNodeID) {
		cctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		res, err := m.cfg.Agents.Send(cctx, s.TargetNodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_PanelMoveIn{PanelMoveIn: &agentpb.PanelMoveIn{Cancel: true}}})
		cancel()
		if err == nil && !res.GetOk() {
			return fmt.Errorf("node %s refused to cancel: %s: %w", s.TargetNodeName, res.GetError(), core.ErrConflict)
		}
		var ack struct {
			HeadscaleRemoved bool `json:"headscale_removed"`
		}
		removed = err == nil && json.Unmarshal(res.GetPanelMoveJson(), &ack) == nil && ack.HeadscaleRemoved
	}
	if err := m.restoreHeadscale(ctx, s, removed); err != nil {
		return err
	}
	// A list that cannot be read is a failure too: the move is the only record of what to undo.
	cur, first := m.cfg.Endpoints.AgentEndpoints(ctx)
	if first == nil && (slices.Contains(cur, s.GRPCEndpoint) || slices.Contains(cur, s.GRPCPublicEndpoint)) {
		_, first = m.cfg.Endpoints.SetAgentEndpoints(ctx, without(without(cur, s.GRPCEndpoint, s.PreviousEndpoints), s.GRPCPublicEndpoint, s.PreviousEndpoints))
	}
	cur, err = m.cfg.Backends.PanelBackends(ctx)
	if err == nil && slices.Contains(cur, s.HTTPBackend) {
		_, err = m.cfg.Backends.SetPanelBackends(ctx, without(cur, s.HTTPBackend, s.PreviousBackends))
	}
	if first == nil {
		first = err
	}
	if first != nil {
		return fmt.Errorf("restore the address lists: %w", first)
	}
	m.removeFiles()
	return m.cfg.Settings.DeleteSystemSetting(ctx, SettingKey)
}

// restoreHeadscale makes sure the Headscale this move takes along runs on this machine again
// when the move is given up. What the container does decides, not only the state: a stop
// whose answer never arrived left it stopped too. It is started only when the target cannot
// run its copy: the target gets Headscale's data only with the final snapshot, so before
// that exists nothing can be there; after it, the target's agent must have said that it
// removed its copy (removed). Two Headscales never serve one mesh.
func (m *Manager) restoreHeadscale(ctx context.Context, s *State, removed bool) error {
	if s.Headscale == "" || m.cfg.Headscale == nil {
		return nil
	}
	d, err := m.cfg.Headscale.Describe(ctx)
	if err != nil || d == nil {
		if !s.HeadscaleStopped {
			return nil // nothing says it was stopped, and it cannot be asked
		}
		return fmt.Errorf("Headscale was stopped on this machine and cannot be looked at (%v): %w", err, core.ErrConflict)
	}
	if d.Found && d.Running && (s.HeadscaleStopped || d.StoppedByMove) {
		// It runs (the operator started it by hand), but the stop cleared its restart policy
		// and the record of how it ran is about to be deleted with the move: put the policy
		// back, or the next reboot leaves the mesh without a control plane.
		if err := m.cfg.Headscale.Start(ctx); err != nil {
			return fmt.Errorf("give Headscale on this machine its restart policy back: %w", err)
		}
	}
	if !d.Found || d.Running {
		if s.HeadscaleStopped {
			s.HeadscaleStopped = false
			return m.save(ctx, s)
		}
		return nil
	}
	if _, err := os.Stat(archivePath(m.cfg.DataDir, "final")); err == nil && !removed {
		return fmt.Errorf("Headscale is stopped on this machine, and node %s may run its copy (it could not be asked to remove it: not connected, or its agent is too old). Remove container %s on that node, start it on this machine (docker start %s), then cancel again: %w",
			s.TargetNodeName, s.Headscale, s.Headscale, core.ErrConflict)
	}
	if err := m.cfg.Headscale.Start(ctx); err != nil {
		return fmt.Errorf("start Headscale on this machine again: %w", err)
	}
	if s.HeadscaleStopped {
		s.HeadscaleStopped = false
		return m.save(ctx, s)
	}
	return nil
}

// RecoverSwitch starts the Headscale a switch stopped and left stopped on a panel that still
// serves: the panel died between the stop and its retirement (the state says "switching"),
// or the switch failed and the start that should have undone the stop failed too, because
// this machine's agent was away for a moment (the state says "prepared" with Headscale
// stopped). Headscale is started here again and the move is prepared again. It reports
// pending while that could not be done, and is asked again (KeepRecovering). A retirement
// that was undone is not this: the target may run Headscale by then, and giving the move up
// is the admin's (cancel).
func (m *Manager) RecoverSwitch(ctx context.Context) (pending bool, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.load(ctx)
	if err != nil || s == nil || m.role(s) != "source" || s.Headscale == "" || m.cfg.Headscale == nil {
		return false, err
	}
	interrupted := s.Phase == PhaseSwitching
	if !interrupted && !(s.Phase == PhasePrepared && s.HeadscaleStopped) {
		return false, nil
	}
	if retired, _ := disaster.Retired(m.cfg.DataDir); retired != nil {
		return false, nil
	}
	if _, err := os.Stat(archivePath(m.cfg.DataDir, "final")); err == nil {
		return false, nil
	}
	if err := m.cfg.Headscale.Start(ctx); err != nil {
		return true, fmt.Errorf("start Headscale again after a switch that did not happen: %w", err)
	}
	s.Phase, s.SwitchedAt, s.HeadscaleStopped = PhasePrepared, time.Time{}, false
	if err := m.save(ctx, s); err != nil {
		return true, err
	}
	return false, m.writeSidecar(s)
}

// KeepRecovering asks RecoverSwitch until nothing is pending, in the background. The panel
// calls it when it starts; a switch whose rollback could not start Headscale calls it again.
// One loop runs at a time.
func (m *Manager) KeepRecovering(ctx context.Context) {
	if m.cfg.RecoverEvery < 0 {
		return // tests that drive RecoverSwitch themselves
	}
	m.bgMu.Lock()
	if ctx == nil {
		ctx = m.bg
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.bg = ctx
	if m.recovering {
		m.bgMu.Unlock()
		return
	}
	m.recovering = true
	m.bgMu.Unlock()
	go func() {
		defer func() {
			m.bgMu.Lock()
			m.recovering = false
			m.bgMu.Unlock()
		}()
		for {
			pending, err := m.RecoverSwitch(ctx)
			if err != nil && m.cfg.Log != nil {
				m.cfg.Log("panel move: start Headscale again", err)
			}
			if !pending && err == nil {
				return
			}
			every := m.cfg.RecoverEvery
			if every <= 0 {
				every = 5 * time.Second
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(every):
			}
		}
	}()
}

// without drops v from cur unless the list held it before the move.
func without(cur []string, v string, before []string) []string {
	if slices.Contains(before, v) {
		return cur
	}
	return slices.DeleteFunc(slices.Clone(cur), func(x string) bool { return x == v })
}

// Switch retires this panel in favour of the standby: the point of no return for the old
// machine. Unless force, it is refused while a node would lose the panel or the standby is not
// waiting. After it returns the process stops within seconds and comes back retired, serving
// only the final snapshot.
func (m *Manager) Switch(ctx context.Context, force bool) (*State, error) {
	if m.cfg.Prefetch != nil {
		m.cfg.Prefetch(ctx) // never a DNS lookup while the lock is held
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	st, err := m.status(ctx)
	if err != nil {
		return nil, err
	}
	s := st.Move
	if s == nil {
		return nil, fmt.Errorf("no panel move is prepared: %w", core.ErrNotFound)
	}
	if st.Role != "source" || s.Phase != PhasePrepared {
		return nil, fmt.Errorf("the panel move already switched: %w", core.ErrConflict)
	}
	if len(st.Blockers) > 0 && !force {
		return nil, fmt.Errorf("%s: %w", strings.Join(st.Blockers, "; "), core.ErrConflict)
	}
	carried := s.Headscale != "" && m.cfg.Headscale != nil
	if s.Headscale != "" && !carried {
		return nil, fmt.Errorf("this move takes Headscale along, and this panel can no longer move it: %w", core.ErrConflict)
	}
	release, err := m.cfg.Maintenance.Acquire(maintenance.PanelMove)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", err, core.ErrConflict)
	}
	s.Phase, s.SwitchedAt, s.HeadscaleStopped = PhaseSwitching, m.cfg.Now().UTC(), carried
	// The state first: the final snapshot must carry "switching", so the restored panel
	// knows it is the destination.
	if err := m.save(ctx, s); err != nil {
		release()
		return nil, err
	}
	// A failure from here on leaves this panel running: put the move back to prepared, or it
	// would be neither switchable nor cancellable. Headscale runs here again first; if it
	// cannot be started the state keeps saying so, and a cancel tries again.
	back := func(cause error) (*State, error) {
		defer release()
		if s.HeadscaleStopped {
			if err := m.cfg.Headscale.Start(context.WithoutCancel(ctx)); err != nil {
				cause = fmt.Errorf("%w; Headscale could not be started on this machine again (%v): the panel keeps trying", cause, err)
				// Usually this machine's agent was away for a moment: tried again until it works.
				defer m.KeepRecovering(nil)
			} else {
				s.HeadscaleStopped = false
			}
		}
		s.Phase, s.SwitchedAt = PhasePrepared, time.Time{}
		_ = m.save(context.WithoutCancel(ctx), s)
		_ = m.writeSidecar(s)
		return nil, cause
	}
	if err := m.writeSidecar(s); err != nil {
		return back(err)
	}
	// Headscale stops before this panel does: its data is copied only after it stopped
	// writing, and the target starts its copy only from that. The old one never serves again
	// unless the move is given up.
	// Not under the request's context: a browser or proxy that gives up while Docker stops
	// the container must not turn the stop into "failed" while it still runs.
	if carried {
		if err := m.cfg.Headscale.Stop(context.WithoutCancel(ctx)); err != nil {
			return back(fmt.Errorf("stop Headscale and copy its data: %w", err))
		}
	}
	if err := disaster.Retire(m.cfg.DataDir, disaster.Retirement{At: s.SwitchedAt,
		Reason: fmt.Sprintf("the panel moved to node %s (move %s)", s.TargetNodeName, s.ID)}); err != nil {
		return back(fmt.Errorf("retire this panel: %w", err))
	}
	// The lock is kept: this process ends within seconds and must not begin anything else.
	return s, nil
}

// Promote runs once at the start of a panel: one that was restored from a move's final
// snapshot records that it took over. It reports whether this panel is such a destination.
func (m *Manager) Promote(ctx context.Context) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.load(ctx)
	if err != nil || s == nil || m.role(s) != "destination" {
		return false, err
	}
	if s.Phase == PhasePromoted {
		return true, nil
	}
	if s.Phase != PhaseSwitching {
		// Restored from the preparatory snapshot and started without --standby: this is not
		// the move's final data. The epoch still fences the old panel; say what happened.
		return true, m.cfg.Settings.DeleteSystemSetting(ctx, SettingKey)
	}
	s.Phase, s.PromotedAt = PhasePromoted, m.cfg.Now().UTC()
	return true, m.save(ctx, s)
}

// Complete closes a promoted move once the admin has checked DNS and the nodes.
func (m *Manager) Complete(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.load(ctx)
	if err != nil || s == nil {
		return err
	}
	if s.Phase != PhasePromoted {
		return fmt.Errorf("the panel move has not been promoted on this panel: %w", core.ErrConflict)
	}
	// Before the state goes: it is the only record of where the old panel was.
	if err := m.retireSource(ctx, s); err != nil {
		return fmt.Errorf("retire the old panel's agent addresses: %w", err)
	}
	return m.cfg.Settings.DeleteSystemSetting(ctx, SettingKey)
}

// sourceHosts are the IP addresses of the machine this panel runs on, without the target's.
func (m *Manager) sourceHosts(ctx context.Context, target *core.Node) []string {
	if m.cfg.IsControlNode == nil || m.cfg.Nodes == nil {
		return nil
	}
	nodes, err := m.cfg.Nodes(ctx)
	if err != nil {
		return nil
	}
	var out []string
	for _, n := range nodes {
		if !m.cfg.IsControlNode(n) {
			continue
		}
		for _, h := range []string{n.PublicIP, n.BackendIP, n.PublicAddress} {
			a, err := netip.ParseAddr(h)
			if err != nil || a.IsLoopback() || a.IsUnspecified() {
				continue // a name follows the panel; loopback is every machine's own
			}
			if h := a.Unmap().String(); h != target.PublicIP && h != target.BackendIP && !slices.Contains(out, h) {
				out = append(out, h)
			}
		}
	}
	return out
}

// retireSource takes the old machine's addresses out of the agents' dial lists once the move
// is closed: listed endpoints on its IPs leave the live list, and they, with the address a
// node's own --panel flag most likely still names (the old public IP and this port), go on
// the retired list. Without this every agent keeps the dead address as a candidate forever
// (2026-11-26 move: a worker still probed the old panel on each reconnect a month later).
// The live list is never emptied: with nothing else to dial, it is left as it is.
func (m *Manager) retireSource(ctx context.Context, s *State) error {
	ret, ok := m.cfg.Endpoints.(RetiredEndpoints)
	if !ok || len(s.SourceHosts) == 0 {
		return nil
	}
	newHost, _, _ := net.SplitHostPort(s.GRPCEndpoint)
	old := func(addr string) bool {
		h, _, err := net.SplitHostPort(addr)
		return err == nil && h != newHost && h != s.TargetPublicIP && slices.Contains(s.SourceHosts, h)
	}
	live, err := m.cfg.Endpoints.AgentEndpoints(ctx)
	if err != nil {
		return err
	}
	keep := slices.DeleteFunc(slices.Clone(live), old)
	if len(keep) == 0 {
		return nil
	}
	retired, err := ret.AgentRetiredEndpoints(ctx)
	if err != nil {
		return err
	}
	retired = slices.Clone(retired)
	add := func(addr string) {
		if old(addr) && !slices.Contains(retired, addr) && !slices.Contains(keep, addr) {
			retired = append(retired, addr)
		}
	}
	for _, a := range slices.Concat(live, s.Retiring) {
		add(a)
	}
	for _, h := range s.SourceHosts {
		add(net.JoinHostPort(h, strconv.Itoa(m.cfg.GRPCPort)))
	}
	if len(keep) != len(live) {
		s.Retiring = slices.DeleteFunc(slices.Clone(live), func(a string) bool { return !old(a) })
		if err := m.save(ctx, s); err != nil {
			return err
		}
		if _, err := m.cfg.Endpoints.SetAgentEndpoints(ctx, keep); err != nil {
			return err
		}
	}
	_, err = ret.SetAgentRetiredEndpoints(ctx, retired)
	return err
}

// ---------- snapshots and the files the retired panel serves from ----------

type sidecar struct {
	ID       string `json:"id"`
	AuthHash string `json:"auth_hash"`
	Phase    string `json:"phase"`
	// For the configuration bundle: the target as this panel knows it.
	TargetMeshIP   string `json:"target_mesh_ip"`
	TargetPublicIP string `json:"target_public_ip"`
	GRPCEndpoint   string `json:"grpc_endpoint"`
	// SourceURLs are this panel's addresses the target fetches from; the retired panel
	// listens on the mesh one when its --http is loopback.
	SourceURLs []string `json:"source_urls"`
}

func (m *Manager) writeSidecar(s *State) error {
	host, _, _ := net.SplitHostPort(s.GRPCEndpoint)
	return writeSidecar(m.cfg.DataDir, sidecar{ID: s.ID, AuthHash: s.AuthHash, Phase: s.Phase,
		TargetMeshIP: host, TargetPublicIP: s.TargetPublicIP, GRPCEndpoint: s.GRPCEndpoint, SourceURLs: m.sourceURLs()})
}

func writeSidecar(dataDir string, sc sidecar) error {
	b, err := json.Marshal(sc)
	if err != nil {
		return err
	}
	path := filepath.Join(dataDir, sidecarFile)
	if err := os.WriteFile(path+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func readSidecar(dataDir string) (*sidecar, error) {
	b, err := os.ReadFile(filepath.Join(dataDir, sidecarFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var sc sidecar
	if err := json.Unmarshal(b, &sc); err != nil {
		return nil, err
	}
	return &sc, nil
}

func archivePath(dataDir, stage string) string {
	return filepath.Join(dataDir, archiveDir, stage+".bdr")
}

func (m *Manager) snapshot(ctx context.Context, stage string) error {
	return Snapshot(ctx, m.cfg.DataDir, stage, m.cfg.Version)
}

// Snapshot writes the stage's ("prep", "final") encrypted snapshot of the data directory,
// replacing an earlier one.
func Snapshot(ctx context.Context, dataDir, stage, version string) error {
	key, err := os.ReadFile(filepath.Join(dataDir, keyFile))
	if err != nil {
		return err
	}
	defer clear(key)
	if err := os.MkdirAll(filepath.Join(dataDir, archiveDir), 0o700); err != nil {
		return err
	}
	out := archivePath(dataDir, stage)
	tmp := out + ".tmp"
	_ = os.Remove(tmp)
	opts := disaster.CreateOptions{IncludeHotTelemetry: stage == "final"}
	if _, err := disaster.CreateWithOptions(ctx, dataDir, tmp, key, version, opts); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, out)
}

func (m *Manager) removeFiles() {
	_ = os.Remove(filepath.Join(m.cfg.DataDir, keyFile))
	_ = os.Remove(filepath.Join(m.cfg.DataDir, sidecarFile))
	_ = os.Remove(filepath.Join(m.cfg.DataDir, registryFile))
	_ = os.RemoveAll(filepath.Join(m.cfg.DataDir, archiveDir))
}

// FinalizeRetired is the retired old panel's work: once, take the final snapshot of the data
// its writing process left. It holds the directory's lock meanwhile, so no panel starts on it.
// It reports whether this directory was retired by a move.
func FinalizeRetired(ctx context.Context, dataDir, version string) (bool, error) {
	sc, err := readSidecar(dataDir)
	if err != nil || sc == nil || sc.Phase != PhaseSwitching {
		return false, err
	}
	if _, err := os.Stat(archivePath(dataDir, "final")); err == nil {
		return true, nil
	}
	unlock, err := disaster.WaitLock(ctx, dataDir, 2*time.Minute)
	if err != nil {
		return true, err
	}
	defer unlock()
	return true, Snapshot(ctx, dataDir, "final", version)
}

// Handler serves the snapshots to the target, from the running old panel (prep) and from the
// retired one (final). The bearer is checked against the stored hash in constant time; without
// a move every path is 404.
//
// With rt (the running old panel) it also serves the panel program ("binary") and the sealed
// configuration ("config") the target sets itself up with; the retired panel has neither left
// to give, and the target fetched both before the switch.
func Handler(dataDir string, rt *Runtime) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		stage := strings.TrimPrefix(r.URL.Path, PathPrefix)
		extra := rt != nil && (stage == "binary" || stage == "config")
		// The registry's API, read-only: also from the retired panel, for what was built
		// between the preparation and the switch.
		registryPath, isRegistry := strings.CutPrefix(stage, "registry")
		isRegistry = isRegistry && strings.HasPrefix(registryPath, "/")
		archiveRest, isArchive := strings.CutPrefix(stage, "archive")
		isArchive = isArchive && strings.HasPrefix(archiveRest, "/")
		if stage == "headscale-done" && r.Method == http.MethodPost {
			// The target runs Headscale and its panel: what this retired panel kept for it
			// is deleted. Only after the switch, and only once the final snapshot exists
			// (it is what the key was needed for last).
			sc, err := readSidecar(dataDir)
			if err != nil || sc == nil || !bearerOK(r, sc) {
				http.NotFound(w, r)
				return
			}
			if _, err := os.Stat(archivePath(dataDir, "final")); err != nil || sc.Phase != PhaseSwitching || rt != nil {
				http.Error(w, "the panel has not switched yet", http.StatusConflict)
				return
			}
			for _, which := range []string{"final", "image", "probe"} {
				_ = os.Remove(HeadscaleFile(dataDir, which))
			}
			_ = os.Remove(filepath.Join(dataDir, keyFile))
			w.WriteHeader(http.StatusNoContent)
			return
		}
		headscale := stage == "headscale" || stage == "headscale-image"
		if (r.Method != http.MethodGet && !((isRegistry || isArchive) && r.Method == http.MethodHead)) || (stage != "prep" && stage != "final" && !extra && !isRegistry && !isArchive && !headscale) {
			http.NotFound(w, r)
			return
		}
		sc, err := readSidecar(dataDir)
		if err != nil || sc == nil || !bearerOK(r, sc) {
			http.NotFound(w, r)
			return
		}
		if isRegistry {
			serveRegistry(w, r, dataDir, registryPath)
			return
		}
		if isArchive {
			serveArchive(w, r, dataDir, archiveRest)
			return
		}
		if stage == "binary" {
			w.Header().Set("Content-Type", "application/octet-stream")
			http.ServeFile(w, r, rt.Exe)
			return
		}
		if stage == "config" {
			key, err := os.ReadFile(filepath.Join(dataDir, keyFile))
			if err != nil {
				http.Error(w, "configuration unavailable", http.StatusInternalServerError)
				return
			}
			defer clear(key)
			b, err := rt.bundle(sc)
			if err == nil {
				b.Registry = readRegistryInfo(dataDir)
				b.Headscale = ReadHeadscaleInfo(dataDir)
				var sealed []byte
				if sealed, err = sealBundle(b, key); err == nil {
					w.Header().Set("Content-Type", "application/octet-stream")
					_, _ = w.Write(sealed)
					return
				}
			}
			http.Error(w, "configuration unavailable", http.StatusInternalServerError)
			return
		}
		path := archivePath(dataDir, stage)
		if headscale {
			// A move that does not take Headscale along has neither.
			if ReadHeadscaleInfo(dataDir) == nil {
				http.NotFound(w, r)
				return
			}
			path = HeadscaleFile(dataDir, map[string]string{"headscale": "final", "headscale-image": "image"}[stage])
		}
		// Headscale's data is what it left when the switch stopped it: never before.
		if (stage == "final" || stage == "headscale") && sc.Phase != PhaseSwitching {
			http.Error(w, "the panel has not switched yet", http.StatusConflict)
			return
		}
		f, err := os.Open(path)
		if errors.Is(err, os.ErrNotExist) {
			w.Header().Set("Retry-After", "2")
			http.Error(w, "the snapshot is not ready yet", http.StatusServiceUnavailable)
			return
		}
		if err != nil {
			http.Error(w, "snapshot unavailable", http.StatusInternalServerError)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, r, "", time.Time{}, f)
	})
}

func probe(ctx context.Context, origin string) string {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/api/v1/healthz", nil)
	if err != nil {
		return "unreachable"
	}
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		return "unreachable"
	}
	defer resp.Body.Close()
	b := make([]byte, 32)
	n, _ := resp.Body.Read(b)
	body := strings.TrimSpace(string(b[:n]))
	if body == "" || strings.ContainsAny(body, "<{\n") {
		return fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return body
}

func (m *Manager) sourceURLs() []string {
	if m.cfg.SourceURLs == nil {
		return nil
	}
	return m.cfg.SourceURLs()
}

// MeshListen is the address ("ip:port") the move's snapshots must also be served on: this
// panel's mesh address, when a move exists and names one. The panel's own listener may be
// loopback only, and after the switch the ingress relays no longer forward to it.
func MeshListen(dataDir string) string {
	sc, err := readSidecar(dataDir)
	if err != nil || sc == nil {
		return ""
	}
	for _, u := range sc.SourceURLs {
		if rest, ok := strings.CutPrefix(u, "http://"); ok {
			if host, _, err := net.SplitHostPort(rest); err == nil {
				if addr, err := netip.ParseAddr(host); err == nil && !addr.IsLoopback() {
					return rest
				}
			}
		}
	}
	return ""
}

// WriteSidecarForTest writes the files a prepared move leaves in the data directory, for
// tests of the target's side that do not run a whole Manager.
func WriteSidecarForTest(dataDir, id, token, phase string) error {
	return writeSidecar(dataDir, sidecar{ID: id, AuthHash: hashHex(tokenAuth(token)), Phase: phase})
}

// Active reports whether a move is prepared or under way (not one this panel already took
// over from). An error counts as one.
func (m *Manager) Active(ctx context.Context) bool {
	s, err := m.load(ctx)
	return err != nil || (s != nil && s.Phase != PhasePromoted)
}
