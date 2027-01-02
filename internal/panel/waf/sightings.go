package waf

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
)

// Scan groups: the panel passes what one node saw to the others and keeps a day of it, in memory,
// for the page and for a node that restarts. The nodes judge by themselves.

const (
	maxPanelGroups      = 8192
	maxPendingSightings = 2000 // a node that does not take them
	sightingsPerPush    = 500
)

type groupKey struct{ org, project, class string }

type sighting struct {
	core.WAFSighting
	first time.Time
	nodes []string
}

type groupCaps interface {
	SupportsWAFScanGroups(nodeID string) bool
}

func (m *Manager) supportsGroups(node string) bool {
	c, ok := m.c.Agents.(groupCaps)
	return ok && c.SupportsWAFScanGroups(node)
}

// takeSightings checks what a node saw against the organization's data, and has the others told.
func (m *Manager) takeSightings(ctx context.Context, from string, rs []core.WAFSighting) {
	if len(rs) == 0 {
		return
	}
	now := m.det.now()
	known := map[[3]string]bool{}
	var pass []core.WAFSighting
	for _, r := range rs {
		if !r.Valid(now) {
			continue
		}
		k := [3]string{r.OrgID, r.ProjectID, r.EnvironmentID}
		ok, seen := known[k]
		if !seen {
			env, err := m.c.Store.Org(r.OrgID).Environment(ctx, r.EnvironmentID)
			ok = err == nil && env.ProjectID == r.ProjectID
			known[k] = ok
		}
		if ok {
			pass = append(pass, r)
		}
	}
	d := &m.det
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.groups == nil {
		d.groups = map[groupKey]map[string]sighting{}
	}
	for _, r := range pass {
		k := groupKey{r.OrgID, r.ProjectID, r.Class}
		g := d.groups[k]
		if g == nil {
			if len(d.groups) >= maxPanelGroups {
				continue
			}
			g = map[string]sighting{}
			d.groups[k] = g
		}
		s, ok := g[r.Client]
		if !ok {
			s.first = r.At
			if len(g) >= core.WAFMaxGroupClients {
				oldest := ""
				for c, o := range g {
					if oldest == "" || o.At.Before(g[oldest].At) {
						oldest = c
					}
				}
				delete(g, oldest)
			}
		}
		if s.WAFSighting = r; !slices.Contains(s.nodes, from) && len(s.nodes) < 64 {
			s.nodes = append(slices.Clone(s.nodes), from)
		}
		g[r.Client] = s
	}
	for id, nb := range d.nodes {
		if id != from && m.supportsGroups(id) {
			nb.sightings = append(nb.sightings, pass...)
			nb.sightings = nb.sightings[max(len(nb.sightings)-maxPendingSightings, 0):]
		}
	}
}

// sightings lists the last day's, and forgets what is older. The caller holds mu.
func (d *detections) sightings() (out []core.WAFSighting) {
	now := d.now()
	for k, g := range d.groups {
		for c, s := range g {
			if now.Sub(s.At) >= core.WAFGroupWindow {
				delete(g, c)
			} else if len(out) < maxPendingSightings {
				out = append(out, s.WAFSighting)
			}
		}
		if len(g) == 0 {
			delete(d.groups, k)
		}
	}
	return out
}

// pushSightings tells a node what it has not been told. The caller holds nb.send.
func (m *Manager) pushSightings(ctx context.Context, node string, nb *nodeBans) {
	for m.supportsGroups(node) {
		m.det.mu.Lock()
		epoch := nb.epoch
		rs := slices.Clone(nb.sightings[:min(len(nb.sightings), sightingsPerPush)])
		m.det.mu.Unlock()
		if len(rs) == 0 {
			return
		}
		b, err := json.Marshal(rs)
		if err == nil {
			cctx, cancel := context.WithTimeout(ctx, banPushTimeout)
			_, err = m.c.Agents.Send(cctx, node, &agentpb.PanelMessage{RequestId: ids.New("req_"), Cmd: &agentpb.PanelMessage_WafSightingsJson{WafSightingsJson: b}})
			cancel()
		}
		if err != nil {
			slog.Debug("waf: sightings did not reach a node", "node", node, "err", err)
			return // the next tick tries again
		}
		m.det.mu.Lock()
		if nb.epoch == epoch {
			// New ones may have pushed old ones out at the front meanwhile; telling one twice is
			// harmless, so drop by what was sent, not by position.
			sent := map[core.WAFSighting]bool{}
			for _, r := range rs {
				sent[r] = true
			}
			nb.sightings = slices.DeleteFunc(nb.sightings, func(r core.WAFSighting) bool { return sent[r] })
		}
		m.det.mu.Unlock()
	}
}

// ScanGroups lists a project's groups of at least two clients, the largest first.
func (m *Manager) ScanGroups(org, project string) []core.WAFScanGroup {
	d := &m.det
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	out := []core.WAFScanGroup{}
	for _, class := range core.WAFScanClasses() {
		g := core.WAFScanGroup{Class: class}
		var nodes []string
		for _, s := range d.groups[groupKey{org, project, class}] {
			if now.Sub(s.At) >= core.WAFGroupWindow {
				continue
			}
			g.Clients++
			if g.FirstAt.IsZero() || s.first.Before(g.FirstAt) {
				g.FirstAt = s.first
			}
			if s.At.After(g.LastAt) {
				g.LastAt = s.At
			}
			for _, n := range s.nodes {
				if !slices.Contains(nodes, n) {
					nodes = append(nodes, n)
				}
			}
		}
		if g.Nodes = len(nodes); g.Clients >= 2 {
			out = append(out, g)
		}
	}
	slices.SortFunc(out, func(a, b core.WAFScanGroup) int {
		if a.Clients != b.Clients {
			return b.Clients - a.Clients
		}
		return strings.Compare(a.Class, b.Class)
	})
	return out
}
