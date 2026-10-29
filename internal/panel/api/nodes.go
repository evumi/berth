package api

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// nodeMemoryFresh is how old the newest node memory point may be to show as current.
const nodeMemoryFresh = 5 * time.Minute

// nodeMemory is one minute of a node's memory by owner (MB). Detailed false: the agent is too
// old to report a breakdown, so only total, used and panel are known.
type nodeMemory struct {
	At          time.Time `json:"at"`
	Detailed    bool      `json:"detailed"`
	TotalMB     int       `json:"total_mb"`
	UsedMB      int       `json:"used_mb"`
	WorkloadsMB int       `json:"workloads_mb"`
	BuildkitMB  int       `json:"buildkit_mb"`
	IngressMB   int       `json:"ingress_mb"`
	ProxiesMB   int       `json:"proxies_mb"`
	RegistryMB  int       `json:"registry_mb"`
	AgentMB     int       `json:"agent_mb"`
	PanelMB     int       `json:"panel_mb"`
	OtherMB     int       `json:"other_mb"`
}

func toNodeMemory(p store.NodeMetricPoint) nodeMemory {
	return nodeMemory{
		At: p.At, Detailed: p.Detailed, TotalMB: p.TotalMB, UsedMB: p.UsedMB, WorkloadsMB: p.WorkloadsMB,
		BuildkitMB: p.BuildkitMB, IngressMB: p.IngressMB, ProxiesMB: p.ProxiesMB, RegistryMB: p.RegistryMB,
		AgentMB: p.AgentMB, PanelMB: p.PanelMB,
		// other berth.system containers are too small to chart on their own
		OtherMB: p.OtherMB() + p.SystemOtherMB,
	}
}

type nodeWithMemory struct {
	core.Node
	Memory *nodeMemory `json:"memory"`
}

func (s *server) listNodes(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ns, err := s.d.Store.System().ListNodes(ctx)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	latest, err := s.d.Store.System().LatestNodeMetrics(ctx, s.now().Add(-nodeMemoryFresh))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := make([]nodeWithMemory, len(ns))
	for i, n := range ns {
		if n.Warnings == nil {
			n.Warnings = []string{} // documented as always an array
		}
		out[i] = nodeWithMemory{Node: n}
		if p, ok := latest[n.ID]; ok {
			m := toNodeMemory(p)
			out[i].Memory = &m
		}
	}
	writeJSON(w, http.StatusOK, items(out))
}

func (s *server) nodeMetrics(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := chi.URLParam(r, "node")
	if _, err := s.d.Store.System().Node(ctx, id); err != nil {
		s.writeError(w, r, err)
		return
	}
	now := s.now()
	since := now.Add(-time.Hour)
	if v := r.URL.Query().Get("since"); v != "" {
		var err error
		if since, err = time.Parse(time.RFC3339Nano, v); err != nil {
			s.writeError(w, r, invalid("since", "since must be an RFC 3339 time"))
			return
		}
	}
	if since.Before(now.Add(-metricsRetention)) {
		since = now.Add(-metricsRetention)
	}
	pts, err := s.d.Store.System().NodeMetrics(ctx, id, since)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := make([]nodeMemory, len(pts))
	for i, p := range pts {
		out[i] = toNodeMemory(p)
	}
	writeJSON(w, http.StatusOK, map[string]any{"points": out})
}

func (s *server) createJoinToken(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Ingress bool `json:"ingress"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.Nodes == nil {
		s.writeError(w, r, unavailable("node enrollment"))
		return
	}
	tok, cmd, exp, err := s.d.Nodes.CreateJoinToken(r.Context(), req.Ingress, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"token": tok, "command": cmd, "expires_at": exp.UTC()})
}

func (s *server) deleteNode(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "node")
	if _, err := s.d.Store.System().Node(r.Context(), id); err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.Nodes == nil {
		s.writeError(w, r, unavailable("node management"))
		return
	}
	if err := s.d.Nodes.RemoveNode(r.Context(), id); err != nil {
		s.writeError(w, r, err)
		return
	}
	noContent(w)
}
