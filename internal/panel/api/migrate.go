package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy"
	"github.com/evumi/berth/internal/panel/ingress"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/go-chi/chi/v5"
)

// Backend migration (deploy/migrate.go): containers created before their node joined the mesh
// publish on 127.0.0.1 and are reachable from their own node only. The action queues a
// deployment that recreates just those instances with the live image. A stateful single-copy
// service stops once for it, so that needs confirm: true.

type migrateBackendReq struct {
	EnvironmentID string `json:"environment_id"`
	Confirm       bool   `json:"confirm"`
}

// migrateTarget is one service in one environment the action applies to.
type migrateTarget struct {
	OrgID         string          `json:"org_id"`
	ServiceID     string          `json:"service_id"`
	Service       string          `json:"service"`
	EnvironmentID string          `json:"environment_id"`
	Mode          string          `json:"mode"`
	Instances     []core.Instance `json:"instances"`
	Total         int             `json:"total"`
}

type migrateBackendResp struct {
	migrateTarget
	Deployment *core.Deployment `json:"deployment,omitempty"`
	// NeedsConfirm: nothing was queued, the service stops once during the migration; repeat
	// with confirm: true.
	NeedsConfirm bool   `json:"needs_confirm,omitempty"`
	Message      string `json:"message,omitempty"`
}

func confirmMessage(name string) string {
	return fmt.Sprintf("%s runs one copy and keeps its data in volumes, so migrating it stops the service once while the copy is recreated. Repeat with confirm: true to go ahead.", name)
}

func (s *server) planMigration(ctx context.Context, os store.OrgStore, svc *core.Service, envID string) (migrateTarget, error) {
	plan, err := deploy.PlanMigration(ctx, s.d.Store.System(), os, svc, envID)
	if err != nil {
		return migrateTarget{}, err
	}
	name := svc.Name
	if name == "" {
		name = svc.ID
	}
	insts := plan.Instances
	if insts == nil {
		insts = []core.Instance{}
	}
	return migrateTarget{OrgID: os.OrgID(), ServiceID: svc.ID, Service: name, EnvironmentID: envID, Mode: plan.Mode, Instances: insts, Total: plan.Total}, nil
}

// queueMigration queues the migrate deployment for one target.
func (s *server) queueMigration(r *http.Request, os store.OrgStore, t migrateTarget) (*core.Deployment, error) {
	ctx := r.Context()
	live, err := os.LiveDeployment(ctx, t.ServiceID, t.EnvironmentID)
	if err != nil {
		return nil, err
	}
	if live.Image == "" {
		return nil, conflict("the live deployment has no image to reuse")
	}
	// The migration recreates every target with the newest live image. While a canary is in
	// progress two deployments are live with different images, and recreating the stable
	// copies would silently move them to the canary's version: refuse until the canary is
	// promoted or rolled back.
	seen := map[string]bool{}
	for _, i := range t.Instances {
		if i.DeploymentID == "" || i.DeploymentID == live.ID || seen[i.DeploymentID] {
			continue
		}
		seen[i.DeploymentID] = true
		d, err := os.Deployment(ctx, i.DeploymentID)
		if err != nil {
			if errors.Is(err, core.ErrNotFound) {
				continue
			}
			return nil, err
		}
		if d.Image != live.Image {
			return nil, conflict(fmt.Sprintf("instance %s runs the image of deployment %s while deployment %s with another image is live too (a canary in progress); promote or roll back the canary, then migrate", i.ID, d.ID, live.ID))
		}
	}
	d := &core.Deployment{ServiceID: t.ServiceID, EnvironmentID: t.EnvironmentID, Trigger: core.TriggerMigrate, CreatedBy: s.user(r).ID,
		Image: live.Image, CommitSHA: live.CommitSHA, CommitMessage: live.CommitMessage}
	if err := s.enqueue(r, os, d); err != nil {
		return nil, err
	}
	return d, nil
}

// migrateBackend is POST /orgs/{org}/services/{service}/migrate-backend (member).
func (s *server) migrateBackend(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req migrateBackendReq
	if err := decodeOptional(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	env, err := s.envForService(ctx, os, svc, req.EnvironmentID)
	if err == nil {
		err = deployableEnv(env)
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.Deploys == nil {
		s.writeError(w, r, unavailable("the deployment orchestrator"))
		return
	}
	t, err := s.planMigration(ctx, os, svc, env.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if len(t.Instances) == 0 {
		s.writeError(w, r, conflict("nothing to migrate: every instance of this service already publishes on its node's mesh address"))
		return
	}
	if t.Mode == core.MigrateRestart && !req.Confirm {
		writeJSON(w, http.StatusConflict, migrateBackendResp{migrateTarget: t, NeedsConfirm: true, Message: confirmMessage(t.Service)})
		return
	}
	d, err := s.queueMigration(r, os, t)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "deployment.migrate_backend", "deployment:"+d.ID, map[string]any{"service_id": svc.ID, "environment_id": env.ID, "mode": t.Mode, "instances": len(t.Instances)})
	writeJSON(w, http.StatusCreated, migrateBackendResp{migrateTarget: t, Deployment: d})
}

type migrateIngressResp struct {
	// Queued: one migrate deployment per service the node could not reach.
	Queued []migrateBackendResp `json:"queued"`
	// NeedsConfirm: services that stop once for the migration, skipped without confirm: true.
	NeedsConfirm []migrateBackendResp `json:"needs_confirm"`
}

// migrateIngressBackends is POST /nodes/{node}/ingress/migrate (admin): runs the action for
// every service that blocks a hostname of the node because of a loopback-published instance.
func (s *server) migrateIngressBackends(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ctx := r.Context()
	if s.d.IngressUpgrade == nil || s.d.Deploys == nil {
		s.writeError(w, r, unavailable("ingress upgrade"))
		return
	}
	var req migrateBackendReq
	if err := decodeOptional(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	id := chi.URLParam(r, "node")
	v, err := s.d.IngressUpgrade.View(ctx, id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !v.Node.Ingress || v.Node.IngressPhase != "ready" {
		s.writeError(w, r, conflict("the node is not a ready ingress"))
		return
	}
	type key struct{ org, svc, env string }
	seen := map[key]bool{}
	var keys []key
	for _, list := range [][]ingress.Record{v.Records, v.Blocked} {
		for _, rec := range list {
			for _, b := range rec.Instances {
				k := key{b.OrgID, b.ServiceID, b.EnvironmentID}
				if b.Migrate == "" || seen[k] {
					continue
				}
				seen[k] = true
				keys = append(keys, k)
			}
		}
	}
	out := migrateIngressResp{Queued: []migrateBackendResp{}, NeedsConfirm: []migrateBackendResp{}}
	for _, k := range keys {
		os := s.d.Store.Org(k.org)
		svc, err := os.Service(ctx, k.svc)
		if err != nil {
			continue // deleted meanwhile: nothing to migrate
		}
		env, err := os.Environment(ctx, k.env)
		if err != nil || deployableEnv(env) != nil {
			continue
		}
		t, err := s.planMigration(ctx, os, svc, k.env)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if len(t.Instances) == 0 {
			continue
		}
		if t.Mode == core.MigrateRestart && !req.Confirm {
			out.NeedsConfirm = append(out.NeedsConfirm, migrateBackendResp{migrateTarget: t, NeedsConfirm: true, Message: confirmMessage(t.Service)})
			continue
		}
		d, err := s.queueMigration(r, os, t)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		out.Queued = append(out.Queued, migrateBackendResp{migrateTarget: t, Deployment: d})
	}
	s.auditPlatform(r, "platform.node.ingress_migrate", map[string]any{"node_id": id, "queued": len(out.Queued), "needs_confirm": len(out.NeedsConfirm)})
	writeJSON(w, http.StatusAccepted, out)
}
