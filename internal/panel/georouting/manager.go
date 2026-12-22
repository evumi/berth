// Package georouting prepares local ingress data before publishing geographic routes.
package georouting

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/store"
	"golang.org/x/sync/errgroup"
)

// sendConcurrency bounds how many nodes sync() talks to at once (G4): Put() must not queue
// behind a sync() that is serially waiting out 5-second Send timeouts one node at a time.
const sendConcurrency = 8

// routeRetryEvery is the earliest the manager asks again for a route push that failed for the
// same desired state: the refresher already retries with its own backoff in between.
const routeRetryEvery = time.Minute

// maxGeoBytes bounds the geo profiles one route push carries. Every host repeats the full
// rule list (up to 48 KiB), so enough opted-in domains would push a message past the 16 MiB
// limit of the control stream, which ends it for every ingress node. A quarter of the limit
// leaves the rest of the push its room.
const maxGeoBytes = 4 << 20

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
	// edgeProxy is unexported (not part of the API view): sync() uses it to skip sending
	// SetGeoIP to a capable node that simply has Edge turned off, so it never downloads a
	// database nothing on it will ever query (G9).
	edgeProxy bool
	// geoCity: the connected agent understands SetGeoIP.city.
	geoCity bool
}
type View struct {
	Settings        core.GeoPlatform `json:"settings"`
	State           string           `json:"state"`
	Nodes           []NodeStatus     `json:"nodes"`
	DatabaseVersion string           `json:"database_version"`
	Error           string           `json:"error,omitempty"`
	DroppedHosts    int              `json:"dropped_hosts,omitempty"`
}
type Manager struct {
	c Config
	// syncMu serializes sync() runs only; Put() never takes it (G4), so an admin save is not
	// stuck behind a sync() that is mid-RefreshRoutes or waiting out Send timeouts.
	syncMu sync.Mutex
	// putMu serializes the read-current-then-write-revision section of Put() against itself
	// (concurrent saves), independently of syncMu.
	putMu         sync.Mutex
	mu            sync.Mutex
	applied       string
	generation    uint64
	routeError    string
	attempts      map[string]time.Time
	commandErrors map[string]string
	// failStreak backs off resends to a node that keeps reporting failure: 1 minute doubling
	// to a 1 hour cap, reset on a successful Send. Kick (service toggle, ingress reconnect)
	// never clears it, so a broken download does not get hammered every time someone else's
	// unrelated save wakes sync().
	failStreak map[string]int
	// lastSig is the (enabled, revision) last attempted per node. A changed signature means
	// the admin actually asked for something new (an enable/disable flip always mints a new
	// revision; see Put) and is sent right away, bypassing backoff for the old desired state.
	lastSig map[string]desiredSig
	wake    chan struct{}

	// routeFailedKey/At: the last desired state whose route push failed, and when. The
	// refresher retries failed nodes itself with its own backoff; asking again for the same
	// state sooner would push every route to every healthy node again.
	routeFailedKey string
	routeFailedAt  time.Time
	geoDropped     int // hosts left without geo routing by the size budget, for the log
}
type desiredSig struct {
	enabled  bool
	city     bool
	revision string
}

// wantsDatabase: nodes load a database for geographic routing or for the city headers.
func wantsDatabase(p core.GeoPlatform) bool { return p.Enabled || p.City }

// nodeCity is whether this node is asked for City Lite: the platform wants it and the agent can.
func nodeCity(p core.GeoPlatform, n NodeStatus) bool { return p.City && n.geoCity }

func New(c Config) *Manager {
	return &Manager{c: c, wake: make(chan struct{}, 1), attempts: map[string]time.Time{}, commandErrors: map[string]string{}, failStreak: map[string]int{}, lastSig: map[string]desiredSig{}}
}
func (m *Manager) Settings(ctx context.Context) (core.GeoPlatform, error) {
	p := core.GeoPlatform{Rules: []core.GeoRule{}}
	b, err := routing.CachedStore(ctx, m.c.Store).System().SystemSetting(ctx, "geo_routing")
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
	m.putMu.Lock()
	defer m.putMu.Unlock()
	current, err := m.Settings(ctx)
	if err != nil {
		return err
	}
	if p.Rules == nil {
		p.Rules = []core.GeoRule{}
	}
	if err := p.Validate(); err != nil {
		return err
	}
	// Provenance of the default node: empty asks for the control node (auto); any node sent
	// is the admin's choice, the control node included (the UI shows an auto pick as empty).
	p.DefaultNodeAuto = p.DefaultNode == ""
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
	// A new activation generation (and the fleet-wide plain-routing drop that getting ready
	// again costs, G2) is only needed when the plugin's own on/off state changes, or on the
	// very first save. A pinned-database version bump forces every node to re-sync too, but
	// snapshot()/sync() already detect that independently (st.Version != pinned) without
	// needing a new revision. A rules-only or default-node-only edit reuses the current
	// revision: nodes that were already ready for this generation stay ready, and the new
	// rules go out through the ordinary RefreshRoutes/EdgeInput render, not through SetGeoIP
	// (which only ever carries enabled/version/revision, never the rules themselves). See
	// GEO-ROUTING.md for the eventual-consistency tradeoff this keeps.
	if p.Enabled != current.Enabled || current.Revision == "" {
		p.Revision = ids.New("geo")
	} else {
		p.Revision = current.Revision
	}
	b, _ := json.Marshal(p)
	if err := m.c.Store.System().PutSystemSetting(ctx, "geo_routing", b); err != nil {
		return err
	}
	m.Kick()
	return nil
}

// Kick wakes sync() to re-evaluate readiness (a service's geo opt-in changed, or an ingress
// reconnected). It never resets attempts/commandErrors/failStreak: those track each node's own
// retry schedule, and a routing-table change is not evidence that a stuck download will now
// succeed. Without this, any org member toggling a service's geo switch restarted every
// non-ready node's backoff from zero (G1).
func (m *Manager) Kick() {
	m.mu.Lock()
	m.applied = ""
	// A new service toggle or setting change keeps the same snapshot key when GeoPlatform and
	// node readiness did not change; clear route failure backoff so it pushes right away.
	m.routeFailedKey = ""
	m.routeFailedAt = time.Time{}
	m.generation++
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
	ns, err := routing.CachedStore(ctx, m.c.Store).System().ListNodes(ctx)
	if err != nil {
		return nil, false, "", err
	}
	v := &View{Settings: p, State: "disabled", Nodes: []NodeStatus{}, DatabaseVersion: core.GeoDatabaseVersion}
	ready := p.Enabled
	defaultNodeExists := p.DefaultNode == ""
	for _, n := range ns {
		if n.ID == p.DefaultNode {
			defaultNodeExists = true
		}
	}
	for _, n := range ns {
		if !n.Ingress || n.OfflineState != core.NodeInService {
			continue
		}
		st := core.GeoStatus{State: "offline"}
		geoCity := false
		if m.c.Agents != nil && m.c.Agents.Connected(n.ID) {
			geoCity = m.c.Agents.Capabilities(n.ID).GeoCity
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
		v.Nodes = append(v.Nodes, NodeStatus{Node: n.ID, Name: n.Name, Region: n.Region, GeoStatus: st, edgeProxy: n.EdgeProxy, geoCity: geoCity})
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
	applied, why, dropped := m.applied, m.routeError, m.geoDropped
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
		if dropped > 0 {
			v.DroppedHosts = dropped
			if v.State == "active" {
				v.State = "degraded"
			}
		}
	} else if !wantsDatabase(p) {
		for _, n := range v.Nodes {
			if n.State == "ready" || n.State == "downloading" || n.State == "verifying" {
				v.State = "disabling"
			}
		}
	}
	v.Error = why
	// Put clears a deleted node from default_node on its own next save (store.DeleteNode), but
	// an older stored setting (or a store that predates that cleanup) can still point at one
	// that no longer exists. Surface it instead of silently selecting nothing (G7).
	if v.Error == "" && !defaultNodeExists {
		v.Error = "The saved default fallback node no longer exists; choose another node and save"
	}
	if v.Error == "" && p.Enabled && dropped > 0 {
		v.Error = fmt.Sprintf("%d opted-in domain(s) exceeded the route push geo profile budget and are served without geographic routing", dropped)
	}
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
			delete(m.failStreak, id)
			delete(m.lastSig, id)
		}
	}
	m.mu.Unlock()
	if v.Settings.Enabled && m.c.IPs != nil {
		m.c.IPs.RefreshClientIP(ctx)
	}
	// Remove geographic routes before unloading readers. Edge still has safe fallback
	// when a node restarts or becomes unavailable between heartbeat and route delivery.
	m.mu.Lock()
	unconfirmed := m.applied != key && m.c.Routes != nil
	due := unconfirmed && !(m.routeFailedKey == key && time.Since(m.routeFailedAt) < routeRetryEvery)
	m.mu.Unlock()
	if due {
		err = m.c.Routes.RefreshRoutes(ctx)
		unconfirmed = err != nil
		m.mu.Lock()
		if err == nil {
			// Service policies are read during rendering, outside the snapshot hash.
			// A concurrent edit must remain dirty after this older refresh completes.
			if m.generation == generation {
				m.applied = key
			}
			m.routeError = ""
			m.routeFailedKey = ""
		} else {
			m.routeError = "Some ingress nodes have not confirmed the routing configuration"
			m.routeFailedKey, m.routeFailedAt = key, time.Now()
		}
		m.mu.Unlock()
	}
	// With no database wanted all that is left is unloading them, which waits for the routes: some
	// node may still hold geographic ones.
	if unconfirmed && !wantsDatabase(v.Settings) {
		return
	}
	if m.c.Agents == nil {
		return
	}
	// Nodes are sent to concurrently (bounded) instead of one at a time (G4): a serial loop
	// here, each iteration waiting out up to a 5-second Send timeout, is what used to make
	// Put() (which no longer shares a lock with sync() at all) and every other sync() caller
	// wait on a slow or unreachable node before the rest of the fleet got its command.
	eg := &errgroup.Group{}
	eg.SetLimit(sendConcurrency)
	for _, n := range v.Nodes {
		if !m.c.Agents.Connected(n.Node) || !m.c.Agents.Capabilities(n.Node).GeoRouting {
			continue
		}
		if !n.edgeProxy {
			// Edge is off on this node: nothing on it will ever query the database, so it
			// never needs to download one (G9). snapshot() already keeps such a node out of
			// "ready" (it requires Capabilities(...).GeoRouting && EdgeProxy), so this only
			// stops the wasted download, not the readiness report.
			continue
		}
		city := nodeCity(v.Settings, n)
		// want: the node loads some database. The country one follows geographic routing alone
		// (it also decides whether X-Berth-Client-Country is set); City Lite follows the city
		// setting and is loaded in addition, so the city setting never changes the country.
		want := v.Settings.Enabled || city
		if want && n.State == "ready" && n.Version == core.GeoDatabaseVersion && n.Revision == v.Settings.Revision && n.City == city || !want && n.State == "disabled" {
			m.mu.Lock()
			delete(m.failStreak, n.Node)
			m.mu.Unlock()
			continue
		}
		sig := desiredSig{v.Settings.Enabled, city, v.Settings.Revision}
		m.mu.Lock()
		last := m.attempts[n.Node]
		streak := m.failStreak[n.Node]
		changed := m.lastSig[n.Node] != sig
		m.mu.Unlock()
		// A flat 1-minute resend is the baseline throttle for retrying the same desired state;
		// a node stuck reporting failure backs off further (1 min doubling to a 1 hour cap,
		// matching the agent's own retry schedule) so neither side hammers the other while a
		// broken download stays broken (G1). An actual admin change (enable/disable flips
		// mint a new revision, see Put) is a new desired state, not a retry, and goes out
		// right away regardless of the old state's backoff.
		if !changed {
			wait := time.Minute
			for i := 1; i < streak && wait < time.Hour; i++ {
				wait *= 2
			}
			if wait > time.Hour {
				wait = time.Hour
			}
			if time.Since(last) < wait {
				continue
			}
		}
		m.mu.Lock()
		m.attempts[n.Node] = time.Now()
		m.lastSig[n.Node] = sig
		if changed {
			m.failStreak[n.Node] = 0
		}
		m.mu.Unlock()
		eg.Go(func() error {
			cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			res, sendErr := m.c.Agents.Send(cctx, n.Node, &agentpb.PanelMessage{RequestId: ids.New("cmd"), Cmd: &agentpb.PanelMessage_GeoIp{GeoIp: &agentpb.SetGeoIP{Enabled: v.Settings.Enabled, City: city, Version: core.GeoDatabaseVersion, Revision: v.Settings.Revision}}})
			cancel()
			m.mu.Lock()
			delete(m.commandErrors, n.Node)
			switch {
			case sendErr != nil:
				m.failStreak[n.Node]++
				m.commandErrors[n.Node] = "Agent could not apply GeoIP settings; check its version, connectivity and data directory permissions"
			case !res.GetOk():
				m.failStreak[n.Node]++
				// Keep the agent's own classified reason (e.g. a 404 vs. a checksum mismatch,
				// see geoplugin.classifyLoadError) instead of one fixed message for every
				// failure (G3).
				if msg := res.GetError(); msg != "" {
					m.commandErrors[n.Node] = msg
				} else {
					m.commandErrors[n.Node] = "Agent could not apply GeoIP settings; check its version, connectivity and data directory permissions"
				}
			default:
				delete(m.failStreak, n.Node)
			}
			m.mu.Unlock()
			// Never propagate a per-node failure as the group's error: one unreachable node
			// must not cancel the context for the others still in flight.
			return nil
		})
	}
	_ = eg.Wait()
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
		m.warnGeoDropped(0, 0, 0)
		return out, nil
	}
	ip, err := m.c.IPs.ClientIP(ctx)
	if err != nil {
		return nil, err
	}
	st := routing.CachedStore(ctx, m.c.Store)
	ns, err := st.System().ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	out.NodeRegions = map[string]string{}
	for _, n := range ns {
		out.NodeRegions[n.ID] = n.Region
	}
	svcs := map[[2]string]*core.Service{}
	envs := map[[2]string]*core.Environment{}
	policies := map[[2]string]*core.ServiceGeoRouting{}
	type geoHostRef struct {
		id        string
		createdAt time.Time
	}
	var geoHosts []geoHostRef
	for _, d := range ds {
		if d.StorageEndpoint || d.StorageBucket != "" {
			continue
		}
		os := st.Org(d.OrgID)
		sk := [2]string{d.OrgID, d.ServiceID}
		svc, seenSvc := svcs[sk]
		if !seenSvc {
			svc, err = os.Service(ctx, d.ServiceID)
			if errors.Is(err, core.ErrNotFound) {
				svcs[sk] = nil
				continue
			}
			if err != nil {
				return nil, err
			}
			svcs[sk] = svc
		}
		if svc == nil || svc.Platform != "" || !svc.Public || svc.Source.Type == core.SourceDatabase || svc.Port == 0 || svc.Stateful || len(svc.Volumes) > 0 {
			continue
		}
		ek := [2]string{d.OrgID, d.EnvironmentID}
		env, seenEnv := envs[ek]
		if !seenEnv {
			env, err = os.Environment(ctx, d.EnvironmentID)
			if err != nil && !errors.Is(err, core.ErrNotFound) {
				return nil, err
			}
			if err != nil {
				env = nil // deleted meanwhile: skip the domain, never fail another tenant's render
			}
			envs[ek] = env
		}
		if env == nil || env.ProjectID != svc.ProjectID || env.Status == core.EnvDeleted {
			continue
		}
		policy, seenPolicy := policies[sk]
		if !seenPolicy {
			policy, err = os.ServiceGeoRouting(ctx, svc.ID)
			if err != nil && !errors.Is(err, core.ErrNotFound) {
				return nil, err
			}
			policies[sk] = policy // nil when the service was deleted meanwhile
		}
		if policy == nil {
			continue
		}
		enabled := policy.Previews
		if env.Kind == core.EnvProduction {
			enabled = policy.Production
		}
		if !enabled {
			continue
		}
		geoHosts = append(geoHosts, geoHostRef{id: d.ID, createdAt: d.CreatedAt})
	}
	profile := &core.GeoProfile{DefaultNode: v.Settings.DefaultNode, DefaultNodeAuto: v.Settings.DefaultNodeAuto, Rules: v.Settings.Rules, ClientIP: ip}
	b, _ := json.Marshal(profile)
	// Hosts beyond the budget are served without geo routing. Order oldest domains first
	// (CreatedAt ascending, ID as tie-breaker) so adding a new domain with a random dom_ ID
	// never evicts an existing domain from geo routing.
	if limit := maxGeoBytes / max(len(b), 1); len(geoHosts) > limit {
		slices.SortFunc(geoHosts, func(a, b geoHostRef) int {
			if !a.createdAt.Equal(b.createdAt) {
				if a.createdAt.Before(b.createdAt) {
					return -1
				}
				return 1
			}
			return strings.Compare(a.id, b.id)
		})
		m.warnGeoDropped(len(geoHosts)-limit, limit, len(b))
		geoHosts = geoHosts[:limit]
	} else {
		m.warnGeoDropped(0, limit, len(b))
	}
	for _, ref := range geoHosts {
		h := out.Hosts[ref.id]
		h.Geo = profile
		out.Hosts[ref.id] = h
	}
	return out, nil
}

// warnGeoDropped logs when the number of hosts left without geo routing changes.
func (m *Manager) warnGeoDropped(dropped, limit, profileBytes int) {
	m.mu.Lock()
	changed := m.geoDropped != dropped
	m.geoDropped = dropped
	m.mu.Unlock()
	if changed && dropped > 0 {
		slog.Warn("geo routing: too many domains opted in for one route push; the rest are served without it",
			"served", limit, "without", dropped, "profile_bytes", profileBytes, "budget_bytes", maxGeoBytes)
	}
}
