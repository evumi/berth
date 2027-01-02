package waf

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/envsecrets"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// Security events of applications, the panel's half (docs/WAF.md "Events from the application"):
// it gives the edge the keys, and passes what one ingress node accepted to the others. Nothing of
// an event is stored here but the counts in a detection it led to.

// eventKeys reads each project's keys once for a render.
type eventKeys struct {
	m        *Manager
	projects map[[2]string]map[string][]core.WAFEventKey
}

func (e eventKeys) of(ctx context.Context, os store.OrgStore, env *core.Environment) ([]core.WAFEventKey, error) {
	if e.m.c.Box == nil {
		return nil, nil
	}
	p := [2]string{os.OrgID(), env.ProjectID}
	byEnv, seen := e.projects[p]
	if !seen {
		keys, err := os.WAFEventKeys(ctx, env.ProjectID)
		if err != nil {
			return nil, err
		}
		byEnv = map[string][]core.WAFEventKey{}
		for _, k := range keys {
			v, err := envsecrets.OpenEventKey(ctx, e.m.c.Box, k)
			if err != nil {
				// Routes must not fail for it: events of this key are refused.
				slog.Warn("waf: open a security event key", "key", k.ID, "err", err)
				continue
			}
			byEnv[k.EnvironmentID] = append(byEnv[k.EnvironmentID], v)
		}
		e.projects[p] = byEnv
	}
	return byEnv[env.ID], nil
}

// CreateEventKey makes a key for an environment. The value is shown this once.
func (m *Manager) CreateEventKey(ctx context.Context, os store.OrgStore, envID, by string) (*store.WAFEventKey, string, error) {
	return envsecrets.NewEventKey(ctx, m.c.Box, os, envID, by)
}

const maxRelayedEvents = 1000 // waiting for one node

// eventRelay holds what waits for each node. A node has one sender at a time, so a slow one
// delays neither the others nor the detections.
type eventRelay struct {
	mu      sync.Mutex
	waiting map[string][]core.WAFAppEventReport
	busy    map[string]bool
	wg      sync.WaitGroup
}

func (r *eventRelay) add(node string, evs []core.WAFAppEventReport) (start bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.waiting == nil {
		r.waiting, r.busy = map[string][]core.WAFAppEventReport{}, map[string]bool{}
	}
	q := append(r.waiting[node], evs...)
	r.waiting[node] = q[max(len(q)-maxRelayedEvents, 0):]
	if r.busy[node] {
		return false
	}
	r.busy[node] = true
	r.wg.Add(1)
	return true
}

func (r *eventRelay) next(node string) []core.WAFAppEventReport {
	r.mu.Lock()
	defer r.mu.Unlock()
	q := r.waiting[node]
	if len(q) == 0 {
		delete(r.waiting, node)
		delete(r.busy, node)
		r.wg.Done()
		return nil
	}
	n := min(len(q), core.WAFMaxReportEvents)
	r.waiting[node] = q[n:]
	return q[:n]
}

// relayEvents passes accepted events to the other ingress nodes. Each counts an event once, so
// neither a repeat nor a lost answer matters; a node that cannot be reached misses it.
func (m *Manager) relayEvents(ctx context.Context, from string, evs []core.WAFAppEventReport) {
	if len(evs) == 0 || m.c.Agents == nil {
		return
	}
	type scope struct{ org, env string }
	known := map[scope]bool{}
	var pass []core.WAFAppEventReport
	for _, ev := range evs {
		sc := scope{ev.OrgID, ev.EnvironmentID}
		ok, seen := known[sc]
		if !seen {
			ok = m.takesEvents(ctx, ev.OrgID, ev.EnvironmentID)
			known[sc] = ok
		}
		if ok && ev.Event.Validate() == nil && len(ev.Host) <= 253 {
			pass = append(pass, ev)
		}
	}
	if len(pass) == 0 {
		return
	}
	nodes, err := m.c.Store.System().ListNodes(ctx)
	if err != nil {
		return
	}
	for _, n := range nodes {
		if n.ID == from || !n.Ingress || !m.c.Agents.Connected(n.ID) || !m.supportsDetection(n.ID) {
			continue
		}
		if m.det.events.add(n.ID, pass) {
			go m.sendEvents(ctx, n.ID)
		}
	}
}

func (m *Manager) sendEvents(ctx context.Context, node string) {
	for {
		evs := m.det.events.next(node)
		if evs == nil {
			return
		}
		b, err := json.Marshal(evs)
		if err != nil {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, banPushTimeout)
		_, err = m.c.Agents.Send(cctx, node, &agentpb.PanelMessage{RequestId: ids.New("req_"), Cmd: &agentpb.PanelMessage_WafAppEventsJson{WafAppEventsJson: b}})
		cancel()
		if err != nil {
			slog.Debug("waf: security events did not reach a node", "node", node, "err", err)
		}
	}
}

// takesEvents: the environment exists and has a key, so its application can have reported.
func (m *Manager) takesEvents(ctx context.Context, org, envID string) bool {
	if org == "" || envID == "" {
		return false
	}
	os := m.c.Store.Org(org)
	env, err := os.Environment(ctx, envID)
	if err != nil {
		return false
	}
	keys, err := os.WAFEventKeys(ctx, env.ProjectID)
	if err != nil {
		return false
	}
	for _, k := range keys {
		if k.EnvironmentID == envID {
			return true
		}
	}
	return false
}
