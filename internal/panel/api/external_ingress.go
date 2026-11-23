package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/dbingress"
	"github.com/evumi/berth/internal/panel/store"
)

// DatabaseIngress is the multi-ingress manager (dbingress.Manager): what its nodes report, and a
// nudge after a change. Nil: the routes answer 503.
type DatabaseIngress interface {
	States(serviceID string) []dbingress.NodeState
	Trigger()
}

// maxIngressNodes bounds the ingress nodes of one database.
const maxIngressNodes = 8

type ingressReq struct {
	Enabled *bool `json:"enabled"`
	// Nodes are the ingress nodes in the order DNS prefers them. Required when enabling.
	Nodes []string `json:"nodes"`
}

type ingressNodeView struct {
	NodeID string `json:"node_id"`
	Name   string `json:"name"`
	Region string `json:"region,omitempty"`
	// Host is the node's public address (what an A record or a client would use for it).
	Host string `json:"host"`
	// State: serving | listening | withheld | closed | pending | unavailable. Reason is a fixed code.
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
	// Ready: confirmed listening with its end-to-end check passing; the only nodes DNS publishes.
	Ready        bool       `json:"ready"`
	CheckedAt    *time.Time `json:"checked_at"`
	ServingSince *time.Time `json:"serving_since"`
}

type ingressView struct {
	Enabled bool              `json:"enabled"`
	Port    int               `json:"port"`
	Nodes   []ingressNodeView `json:"nodes"`
	// Available are the nodes a platform admin authorized for database ingress that the database
	// may select (its own node excluded).
	Available []ingressAvailable `json:"available"`
}

type ingressAvailable struct {
	NodeID string `json:"node_id"`
	Name   string `json:"name"`
	Region string `json:"region,omitempty"`
	Host   string `json:"host"`
}

func (s *server) ingressNodeView(n *core.Node) (name, region, host string) {
	host, _ = s.externalHost(n)
	return n.Name, n.Region, host
}

func (s *server) ingressViewOf(ctx context.Context, os store.OrgStore, svc *core.Service, a *store.ExternalAccess) (*ingressView, error) {
	v := &ingressView{Enabled: a.MultiIngress && a.Enabled, Port: a.Port, Nodes: []ingressNodeView{}, Available: []ingressAvailable{}}
	ids, err := os.ExternalIngressNodes(ctx, svc.ID)
	if err != nil {
		return nil, err
	}
	states := map[string]dbingress.NodeState{}
	if s.d.DatabaseIngress != nil {
		for _, st := range s.d.DatabaseIngress.States(svc.ID) {
			states[st.NodeID] = st
		}
	}
	for _, id := range ids {
		nv := ingressNodeView{NodeID: id, State: dbingress.StatePending}
		if n, err := s.d.Store.System().Node(ctx, id); err == nil {
			nv.Name, nv.Region, nv.Host = s.ingressNodeView(n)
		} else if !errors.Is(err, core.ErrNotFound) {
			return nil, err
		}
		if v.Enabled {
			if st, ok := states[id]; ok {
				nv.State, nv.Reason, nv.Ready = st.State, st.Reason, st.Ready
				if !st.CheckedAt.IsZero() {
					t := st.CheckedAt
					nv.CheckedAt = &t
				}
				if !st.ServingSince.IsZero() {
					t := st.ServingSince
					nv.ServingSince = &t
				}
			}
		} else {
			nv.State = "off"
		}
		v.Nodes = append(v.Nodes, nv)
	}
	all, err := s.d.Store.System().ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	for i := range all {
		n := &all[i]
		if !n.DatabaseIngress || n.ID == a.NodeID {
			continue
		}
		name, region, host := s.ingressNodeView(n)
		v.Available = append(v.Available, ingressAvailable{NodeID: n.ID, Name: name, Region: region, Host: host})
	}
	return v, nil
}

func (s *server) getExternalIngress(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	svc, err := s.databaseService(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	a, err := s.externalAccessOf(ctx, os, svc.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	v, err := s.ingressViewOf(ctx, os, svc, a)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// putExternalIngress switches the optional multi-ingress mode of a database on or off and sets
// its ingress nodes (ARCHITECTURE §14 "Multi-ingress"). It never touches the database's
// container, members or volumes: no redeploy is queued.
func (s *server) putExternalIngress(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	svc, err := s.databaseService(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req ingressReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Enabled == nil {
		s.writeError(w, r, invalid("enabled", "enabled is required"))
		return
	}
	os := s.org(r)
	old, err := os.ExternalAccess(ctx, svc.ID)
	if errors.Is(err, core.ErrNotFound) {
		s.writeError(w, r, conflict("enable external access with the platform certificate first"))
		return
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	a := *old
	a.MultiIngress = *req.Enabled
	a.UpdatedBy, a.UpdatedAt = s.user(r).ID, s.now()
	nodes := req.Nodes
	resp := struct {
		Ingress  *ingressView `json:"ingress"`
		Warnings []hint       `json:"warnings"`
	}{Warnings: []hint{}}
	if *req.Enabled {
		kind := svc.Source.DatabaseKind
		if kind != "postgres" && kind != "redis" {
			s.writeError(w, r, invalid("enabled", "multi-ingress is available for PostgreSQL and Redis databases"))
			return
		}
		if !old.Enabled || old.Port <= 0 || old.TLSIssuer != tlsIssuerPlatform || !old.TLS {
			s.writeError(w, r, conflict("multi-ingress needs external access enabled with the platform certificate (tls_issuer \"platform\")"))
			return
		}
		if len(nodes) == 0 {
			s.writeError(w, r, invalid("nodes", "choose at least one ingress node"))
			return
		}
		if len(nodes) > maxIngressNodes {
			s.writeError(w, r, invalid("nodes", "at most 8 ingress nodes"))
			return
		}
		seen := map[string]bool{}
		for _, id := range nodes {
			if seen[id] {
				s.writeError(w, r, invalid("nodes", "a node is listed twice"))
				return
			}
			seen[id] = true
			n, err := s.d.Store.System().Node(ctx, id)
			if err != nil {
				// An unknown node is "not found", whoever asks.
				s.writeError(w, r, invalid("nodes", "unknown ingress node"))
				return
			}
			if !n.DatabaseIngress {
				s.writeError(w, r, invalid("nodes", "node "+n.Name+" is not authorized for database ingress: a platform admin enables it on the node"))
				return
			}
			if id == old.NodeID {
				s.writeError(w, r, invalid("nodes", "node "+n.Name+" already serves the database's external port; choose other nodes"))
				return
			}
			if len(old.AllowCIDRs) > 0 && !n.ExternalAllowlist {
				s.writeError(w, r, conflict("node "+n.Name+" cannot enforce the allowlist; the change was refused"))
				return
			}
		}
	} else {
		nodes = nil // the saved list stays for the next time
	}
	err = s.d.Store.Tx(ctx, func(tx store.Store) error {
		tos := tx.Org(os.OrgID())
		if err := tos.SetExternalAccess(ctx, &a); err != nil {
			return err
		}
		if nodes != nil {
			return tos.SetExternalIngressNodes(ctx, svc.ID, nodes)
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, core.ErrConflict) {
			// The port is taken on one of the nodes; nothing says by whom.
			s.writeError(w, r, conflict("the database's external port "+strconv.Itoa(old.Port)+" is already used on one of the selected nodes; change the port in the connection settings first"))
			return
		}
		s.writeError(w, r, err)
		return
	}
	if s.d.DatabaseIngress != nil {
		s.d.DatabaseIngress.Trigger()
	} else {
		resp.Warnings = append(resp.Warnings, hint{"ingress_unavailable", "The multi-ingress manager is not attached: no listener is configured."})
	}
	if *req.Enabled && dbexternal.OpenToAll(a.AllowCIDRs) {
		resp.Warnings = append(resp.Warnings, hint{"open_to_all", "Every IP address may connect: add allowed IP ranges."})
	}
	if *req.Enabled {
		resp.Warnings = append(resp.Warnings, hint{"dns_follows_ready", "DNS points at the first selected node that is confirmed listening; until one is, it stays on the database's own node."})
	}
	s.audit(r, os, "database.external_ingress", "service:"+svc.ID, map[string]any{"enabled": *req.Enabled, "nodes": nodes})
	cur, err := os.ExternalAccess(ctx, svc.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if resp.Ingress, err = s.ingressViewOf(ctx, os, svc, cur); err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *server) externalIngressRoutes(r chi.Router) {
	r.With(s.mw.RequireRole(core.RoleMember)).Get("/services/{service}/external-access/ingress", s.getExternalIngress)
	r.With(s.mw.RequireRole(core.RoleMember)).Put("/services/{service}/external-access/ingress", s.putExternalIngress)
}
