// Package edgecache manages the edge response cache (docs/EDGE-CACHE.md): the platform
// setting, each service's switch, manual purges and the per-node status.
package edgecache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/store"
)

// SettingKey is the system setting the platform configuration lives under.
const SettingKey = "edge_cache"

// purgeWindow is how long a purge is repeated in the edge table, so an ingress node that
// missed the push that carried it (reconnecting, restarting) still runs it once.
const purgeWindow = 10 * time.Minute

// maxPrefix bounds a purge prefix.
const maxPrefix = 512

// The list the edge table carries is bounded twice. A purge of a host supersedes the older purges
// of that host it covers (same prefix, a longer one, or any when it has none), and in place of
// more than maxHostPurges a host gets one purge of everything: a site that purges page by page
// cannot push the purges of others off the list. Beyond maxPurges the oldest go first, but never
// those of the request at hand, which no node has seen yet.
const (
	maxHostPurges = 64
	maxPurges     = 2048
)

type Agents interface {
	EdgeCacheStatus(nodeID string) (agentsrv.EdgeCacheStatus, bool)
}

type Config struct {
	Store  store.Store
	Routes core.RouteRefresher // nil: settings are saved, pushed with the next refresh
	Edge   routing.EdgeSource  // the rest of the edge chain
	Agents Agents              // nil: View lists no nodes
	Now    func() time.Time
}

type Manager struct {
	c       Config
	mu      sync.Mutex
	purges  []purge
	seq     int64
	lastNow time.Time
}

type purge struct {
	id, host, prefix string
	seq              int64
	at               time.Time
}

// nowLocked returns a non-decreasing timestamp under m.mu so concurrent calls and backward
// wall-clock steps (NTP) cannot invert purge order or disable list bounds.
func (m *Manager) nowLocked() time.Time {
	now := m.c.Now()
	if !m.lastNow.IsZero() && now.Before(m.lastNow) {
		return m.lastNow
	}
	m.lastNow = now
	return now
}

// NodeStatus is one ingress node's cache as of its last heartbeat.
type NodeStatus struct {
	Node string `json:"node"`
	Name string `json:"name"`
	agentsrv.EdgeCacheStatus
}

type View struct {
	Settings core.EdgeCachePlatform `json:"settings"`
	Nodes    []NodeStatus           `json:"nodes"`
}

// ServiceView is a service's switch together with the platform state it depends on.
type ServiceView struct {
	Settings        core.ServiceEdgeCache `json:"settings"`
	PlatformEnabled bool                  `json:"platform_enabled"`
}

func New(c Config) *Manager {
	if c.Now == nil {
		c.Now = time.Now
	}
	return &Manager{c: c}
}

func (m *Manager) Settings(ctx context.Context) (core.EdgeCachePlatform, error) {
	v := core.DefaultEdgeCachePlatform()
	b, err := routing.CachedStore(ctx, m.c.Store).System().SystemSetting(ctx, SettingKey)
	if errors.Is(err, core.ErrNotFound) {
		return v, nil
	}
	if err != nil {
		return v, err
	}
	err = json.Unmarshal(b, &v)
	return v, err
}

// Put saves the platform setting and pushes it to the ingress nodes.
func (m *Manager) Put(ctx context.Context, v core.EdgeCachePlatform) error {
	if err := v.Validate(); err != nil {
		return err
	}
	b, _ := json.Marshal(v)
	if err := m.c.Store.System().PutSystemSetting(ctx, SettingKey, b); err != nil {
		return err
	}
	return m.refresh(ctx)
}

func (m *Manager) refresh(ctx context.Context) error {
	if m.c.Routes == nil {
		return nil
	}
	return m.c.Routes.RefreshRoutes(ctx)
}

// View is the platform setting and every ingress node's cache status.
func (m *Manager) View(ctx context.Context) (*View, error) {
	s, err := m.Settings(ctx)
	if err != nil {
		return nil, err
	}
	out := &View{Settings: s, Nodes: []NodeStatus{}}
	if m.c.Agents == nil {
		return out, nil
	}
	nodes, err := m.c.Store.System().ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	for _, n := range nodes {
		if !n.Ingress {
			continue
		}
		st, ok := m.c.Agents.EdgeCacheStatus(n.ID)
		if !ok {
			continue
		}
		out.Nodes = append(out.Nodes, NodeStatus{Node: n.ID, Name: n.Name, EdgeCacheStatus: st})
	}
	return out, nil
}

// Service is a service's switch (org-scoped: another org's service is not found).
func (m *Manager) Service(ctx context.Context, orgID, serviceID string) (*ServiceView, error) {
	v, err := m.c.Store.Org(orgID).ServiceEdgeCache(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	p, err := m.Settings(ctx)
	if err != nil {
		return nil, err
	}
	return &ServiceView{Settings: *v, PlatformEnabled: p.Enabled}, nil
}

// PutService saves a service's switch and pushes it; turning the cache off also drops the
// service's entries on every node (the edge purges cache_off hosts).
func (m *Manager) PutService(ctx context.Context, orgID, serviceID string, v core.ServiceEdgeCache) error {
	if err := m.c.Store.Org(orgID).PutServiceEdgeCache(ctx, serviceID, v); err != nil {
		return err
	}
	return m.refresh(ctx)
}

// Purge records a purge for every hostname of the service (all environments), optionally
// limited to a path prefix, and pushes the routes. It returns how many hostnames it covers.
func (m *Manager) Purge(ctx context.Context, orgID, serviceID, prefix string) (int, error) {
	if err := validPrefix(prefix); err != nil {
		return 0, err
	}
	os := m.c.Store.Org(orgID)
	if _, err := os.Service(ctx, serviceID); err != nil {
		return 0, err
	}
	domains, err := os.Domains(ctx, serviceID, "")
	if err != nil {
		return 0, err
	}
	var hosts []string
	for _, d := range domains {
		if d.StorageEndpoint || d.StorageBucket != "" {
			continue
		}
		hosts = append(hosts, d.Hostname)
	}
	return m.purgeHosts(ctx, hosts, prefix)
}

// PurgeHosts records a purge of the given storage-host names (a public bucket's domains),
// optionally limited to a path prefix, and pushes the routes. The caller has resolved the
// hostnames through the org's own store; nothing here takes a hostname from a request.
func (m *Manager) PurgeHosts(ctx context.Context, hosts []string, prefix string) (int, error) {
	if err := validPrefix(prefix); err != nil {
		return 0, err
	}
	return m.purgeHosts(ctx, hosts, prefix)
}

func (m *Manager) purgeHosts(ctx context.Context, hosts []string, prefix string) (int, error) {
	m.mu.Lock()
	now := m.nowLocked()
	batchSeq := m.seq
	n := 0
	for _, h := range hosts {
		m.seq++
		p := purge{id: strconv.FormatInt(now.UnixNano(), 36) + "-" + strconv.FormatInt(m.seq, 36), host: strings.ToLower(h), prefix: prefix, seq: m.seq, at: now}
		own := 0
		kept := slices.DeleteFunc(m.purges, func(q purge) bool {
			if now.Sub(q.at) > purgeWindow || q.host == p.host && strings.HasPrefix(q.prefix, p.prefix) {
				return true
			}
			if q.host == p.host {
				own++
			}
			return false
		})
		if own >= maxHostPurges {
			p.prefix = ""
			kept = slices.DeleteFunc(kept, func(q purge) bool { return q.host == p.host })
		}
		m.purges = append(kept, p)
		n++
	}
	older := slices.IndexFunc(m.purges, func(q purge) bool { return q.seq > batchSeq })
	if older < 0 {
		older = len(m.purges)
	}
	if drop := min(len(m.purges)-maxPurges, older); drop > 0 {
		m.purges = slices.Delete(m.purges, 0, drop)
	}
	m.mu.Unlock()
	if n == 0 {
		return 0, nil
	}
	return n, m.refresh(ctx)
}

// validPrefix: a path prefix is absolute, printable and short.
func validPrefix(p string) error {
	if p == "" {
		return nil
	}
	if !strings.HasPrefix(p, "/") || len(p) > maxPrefix {
		return fmt.Errorf("purge prefix must start with / and be at most %d characters: %w", maxPrefix, core.ErrInvalid)
	}
	for _, c := range p {
		if c < 0x20 || c == 0x7f || c == '#' || c == '?' {
			return fmt.Errorf("purge prefix has an invalid character: %w", core.ErrInvalid)
		}
	}
	return nil
}

// EdgeInput adds the platform setting, each host's switch and the recent purges to the edge
// table.
func (m *Manager) EdgeInput(ctx context.Context, domains []core.Domain) (*routing.EdgeInput, error) {
	out, err := m.c.Edge.EdgeInput(ctx, domains)
	if err != nil {
		return nil, err
	}
	p, err := m.Settings(ctx)
	if err != nil {
		return nil, err
	}
	out.Cache = &p
	st := routing.CachedStore(ctx, m.c.Store)
	off := map[[2]string]bool{}
	for _, d := range domains {
		h, ok := out.Hosts[d.ID]
		if !ok {
			continue
		}
		k := [2]string{d.OrgID, d.ServiceID}
		v, seen := off[k]
		if !seen {
			s, err := st.Org(d.OrgID).ServiceEdgeCache(ctx, d.ServiceID)
			if errors.Is(err, core.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			v = s.Off
			off[k] = v
		}
		h.CacheOff = v
		out.Hosts[d.ID] = h
	}
	m.mu.Lock()
	now := m.nowLocked()
	kept := m.purges[:0]
	for _, p := range m.purges {
		if now.Sub(p.at) <= purgeWindow {
			kept = append(kept, p)
			out.Purges = append(out.Purges, routing.EdgePurge{ID: p.id, Host: p.host, Prefix: p.prefix})
		}
	}
	m.purges = kept
	m.mu.Unlock()
	return out, nil
}

var _ routing.EdgeSource = (*Manager)(nil)
