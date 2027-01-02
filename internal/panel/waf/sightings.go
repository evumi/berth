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
// skew is how far the node's clock is behind.
func (m *Manager) takeSightings(ctx context.Context, from string, rs []core.WAFSighting, skew time.Duration) {
	if len(rs) == 0 {
		return
	}
	now := m.det.now()
	known := map[[3]string]bool{}
	var pass []core.WAFSighting
	for _, r := range rs {
		if r.At = r.At.Add(skew).UTC(); r.At.After(now) {
			r.At = now.UTC()
		}
		if !r.Valid(now) && !r.ValidTally(now) {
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
		if r.Class == core.WAFScanTally {
			continue // only the nodes count those
		}
		k := groupKey{r.OrgID, r.ProjectID, r.Class}
		g := d.groups[k]
		if g == nil {
			if len(d.groups) >= maxPanelGroups && now.Sub(d.swept) >= time.Minute {
				d.sweepGroups()
			}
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
				if r.At.Before(g[oldest].At) {
					continue // late news of somebody who would be the first to go
				}
				delete(g, oldest)
			}
		}
		// News may overtake each other: the times only ever spread.
		if r.At.Before(s.first) {
			s.first = r.At
		}
		if !ok || r.At.After(s.At) {
			s.WAFSighting = r
		}
		if !slices.Contains(s.nodes, from) && len(s.nodes) < 64 {
			s.nodes = append(slices.Clone(s.nodes), from)
		}
		g[r.Client] = s
	}
	for id, nb := range d.nodes {
		if id != from && m.supportsGroups(id) {
			for _, r := range pass {
				// Tallies wait for their node too, but leave room for the groups.
				if r.Class != core.WAFScanTally || len(nb.sightings) < maxPendingSightings/2 {
					nb.sightings = append(nb.sightings, r)
				}
			}
			nb.sightings = nb.sightings[max(len(nb.sightings)-maxPendingSightings, 0):]
		}
	}
}

// sightings lists the last day's, and forgets what is older. The caller holds mu.
func (d *detections) sightings() (out []core.WAFSighting) {
	d.sweepGroups()
	for _, g := range d.groups {
		for _, s := range g {
			if len(out) < maxPendingSightings {
				out = append(out, s.WAFSighting)
			}
		}
	}
	return out
}

// sweepGroups forgets what is older than a day, so that it does not keep new groups out. The
// caller holds mu.
func (d *detections) sweepGroups() {
	now := d.now()
	d.swept = now
	for k, g := range d.groups {
		for c, s := range g {
			if now.Sub(s.At) >= core.WAFGroupWindow {
				delete(g, c)
			}
		}
		if len(g) == 0 {
			delete(d.groups, k)
		}
	}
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
		for err == nil && len(b) > core.WAFMaxSightingBytes && len(rs) > 1 {
			rs = rs[:len(rs)/2]
			b, err = json.Marshal(rs)
		}
		if err == nil {
			cctx, cancel := context.WithTimeout(ctx, banPushTimeout)
			var res *agentpb.CommandResult
			res, err = m.c.Agents.Send(cctx, node, &agentpb.PanelMessage{RequestId: ids.New("req_"), Cmd: &agentpb.PanelMessage_WafSightingsJson{WafSightingsJson: b}})
			cancel()
			if err == nil && !res.GetOk() {
				// It will not take them another time either; the rest still goes.
				slog.Warn("waf: a node refused sightings", "node", node, "count", len(rs), "err", res.GetError())
			}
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
