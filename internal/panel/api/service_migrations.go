package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/dnscheck"
	"github.com/go-chi/chi/v5"
)

// serviceMigrator moves one service with volumes to a chosen node (deploy.Orchestrator, the
// same object as Deps.NodeOffline).
type serviceMigrator interface {
	MigrateService(ctx context.Context, orgID, serviceID, envID, toNode, by string) (*core.ServiceMigration, error)
}

// migrationNode is a node as the migration dialog lists it. Platform admins only: tenants
// never see the platform's nodes.
type migrationNode struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Region  string `json:"region"`
	Current bool   `json:"current"` // holds the service's volumes now
	// Eligible: an online, in-service, uncordoned worker that can run the service's image.
	// Reason says why an otherwise usable worker is not: "arch_mismatch" (Arch differs from
	// the view's ImageArch; either one unknown never excludes a node).
	Eligible bool   `json:"eligible"`
	Reason   string `json:"reason"`
	Arch     string `json:"arch"`
	// DNSCrossRegion are the service's hostnames whose DNS would point to an ingress in another
	// region once the service runs on this node (dnscheck): they keep working over the mesh
	// and cross regions on every request until their records are changed. DNSRecommended
	// names the ingress nodes to point them to instead.
	DNSCrossRegion []string `json:"dns_cross_region"`
	DNSRecommended []string `json:"dns_recommended"`
}

type serviceMigrationsView struct {
	EnvironmentID string `json:"environment_id"`
	HasVolumes    bool   `json:"has_volumes"`
	VolumeNodeID  string `json:"volume_node_id"`
	// ImageArch is the architecture of the image a move starts on the destination (the live
	// deployment's), "" when unknown.
	ImageArch  string                  `json:"image_arch"`
	Nodes      []migrationNode         `json:"nodes"`
	Migrations []core.ServiceMigration `json:"migrations"`
	// RetentionHours is how long the source volumes are kept after a done migration.
	RetentionHours int `json:"retention_hours"`
}

func (s *server) migrationEnv(r *http.Request, svc *core.Service, id string) (*core.Environment, error) {
	ctx := r.Context()
	os := s.org(r)
	if id != "" {
		env, err := os.Environment(ctx, id)
		if err != nil {
			return nil, err
		}
		if env.ProjectID != svc.ProjectID || env.Status == core.EnvDeleted {
			return nil, notFound("environment")
		}
		return env, nil
	}
	envs, err := os.Environments(ctx, svc.ProjectID)
	if err != nil {
		return nil, err
	}
	for i := range envs {
		if envs[i].Kind == core.EnvProduction && envs[i].Status != core.EnvDeleted {
			return &envs[i], nil
		}
	}
	return nil, notFound("production environment")
}

// listServiceMigrations is the service's migrations in the environment (default: production),
// the node holding its volumes and the nodes it could move to.
func (s *server) listServiceMigrations(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	// The nodes are the platform's, and a move stops the service.
	if !s.isPlatformAdmin(ctx, s.user(r).ID) {
		s.writeError(w, r, forbidden("platform admin only"))
		return
	}
	env, err := s.migrationEnv(r, svc, r.URL.Query().Get("environment"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := serviceMigrationsView{EnvironmentID: env.ID, HasVolumes: len(svc.Volumes) > 0, Nodes: []migrationNode{}, Migrations: []core.ServiceMigration{}, RetentionHours: 72}
	if out.VolumeNodeID, err = os.VolumeNode(ctx, svc.ID, env.ID); err != nil {
		s.writeError(w, r, err)
		return
	}
	nodes, err := s.d.Store.System().ListNodes(ctx)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var domains []core.Domain
	if svc.Public {
		if domains, err = os.Domains(ctx, svc.ID, env.ID); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	if live, err := os.LiveDeployment(ctx, svc.ID, env.ID); err == nil && live != nil {
		out.ImageArch = live.ImageArch
	} else if err != nil && !errors.Is(err, core.ErrNotFound) {
		s.writeError(w, r, err)
		return
	}
	ingresses := dnscheck.Ingresses(nodes)
	for _, n := range nodes {
		mn := migrationNode{ID: n.ID, Name: n.Name, Region: n.Region, Arch: n.Arch, Current: n.ID == out.VolumeNodeID,
			Eligible:       n.ID != out.VolumeNodeID && n.Worker && !n.Cordoned && n.Status == core.NodeOnline && n.OfflineState == core.NodeInService,
			DNSCrossRegion: []string{}, DNSRecommended: []string{}}
		if mn.Eligible && core.ArchMismatch(out.ImageArch, n.Arch) {
			mn.Eligible, mn.Reason = false, "arch_mismatch"
		}
		// Where the service's hostnames would point from, once it runs on this node.
		for _, d := range domains {
			a := dnscheck.Assess(dnscheck.Answers(d), ingresses, dnscheck.On(n))
			if !a.CrossRegion {
				continue
			}
			mn.DNSCrossRegion = append(mn.DNSCrossRegion, d.Hostname)
			for _, ing := range a.Recommended {
				if !slices.Contains(mn.DNSRecommended, ing.Name) {
					mn.DNSRecommended = append(mn.DNSRecommended, ing.Name)
				}
			}
		}
		out.Nodes = append(out.Nodes, mn)
	}
	all, err := os.ServiceMigrations(ctx, svc.ID, 20)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	for _, m := range all {
		if m.EnvironmentID == env.ID {
			out.Migrations = append(out.Migrations, m)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// migrateService starts moving the service's volumes, and the service, to the chosen node. The
// service is stopped while its volumes are copied, so the request repeats the service's name.
func (s *server) migrateService(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	// The nodes are the platform's, and a move stops the service.
	if !s.isPlatformAdmin(ctx, s.user(r).ID) {
		s.writeError(w, r, forbidden("platform admin only"))
		return
	}
	var req struct {
		EnvironmentID string `json:"environment_id"`
		NodeID        string `json:"node_id"`
		Confirm       string `json:"confirm"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.NodeID == "" {
		s.writeError(w, r, invalid("node_id", "choose the node to move the service to"))
		return
	}
	if req.Confirm == "" || req.Confirm != svc.Name {
		s.writeError(w, r, invalid("confirm", "enter the exact service name: it is stopped while its volumes are copied"))
		return
	}
	env, err := s.migrationEnv(r, svc, req.EnvironmentID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	mig, ok := s.d.NodeOffline.(serviceMigrator)
	if !ok {
		s.writeError(w, r, unavailable("service migration"))
		return
	}
	m, err := mig.MigrateService(ctx, svc.OrgID, svc.ID, env.ID, req.NodeID, s.user(r).ID)
	if err != nil {
		// The reason names nodes and the service's own state; the caller is a platform admin.
		switch {
		case errors.Is(err, core.ErrConflict):
			err = conflict(strings.TrimSuffix(err.Error(), ": "+core.ErrConflict.Error()))
		case errors.Is(err, core.ErrInvalid):
			err = invalid("", strings.TrimSuffix(err.Error(), ": "+core.ErrInvalid.Error()))
		case errors.Is(err, core.ErrNotFound):
			err = notFound("node")
		}
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "service.migrate", "service:"+svc.ID, map[string]any{"environment_id": env.ID, "from_node": m.FromNodeID, "to_node": m.ToNodeID, "migration": m.ID})
	writeJSON(w, http.StatusAccepted, m)
}
