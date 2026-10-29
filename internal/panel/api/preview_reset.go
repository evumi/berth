package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/go-chi/chi/v5"
)

func (s *server) resetPreviewData(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	os := s.org(r)
	project := chi.URLParam(r, "project")
	kind := chi.URLParam(r, "name")
	p, err := os.Project(ctx, project)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var in struct {
		Confirm string `json:"confirm"`
		Scope   string `json:"scope"`
	}
	if err := decode(w, r, &in, 2048); err != nil {
		s.writeError(w, r, err)
		return
	}
	if p.Deleting || in.Scope != "preview" || in.Confirm != p.Name || r.URL.Query().Has("environment") {
		s.writeError(w, r, invalid("confirm", "confirm the project name and preview scope"))
		return
	}
	switch kind {
	case "kv", "queues", "alarms", "storage", "d2":
	default:
		s.writeError(w, r, core.ErrNotFound)
		return
	}
	if !s.allowDatabaseWorkbench(w, r, "query") {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Should-Retry", "false")
	if err := audit.Record(ctx, os, s.user(r).ID, "capability.preview_reset_requested", "project:"+project, map[string]any{"capability": kind, "scope": "preview"}); err != nil {
		s.writeError(w, r, err)
		return
	}
	switch kind {
	case "kv", "queues", "alarms":
		if manager, ok := s.d.Capabilities.(interface {
			ResetPreviewData(context.Context, string, string, string) error
		}); ok {
			err = manager.ResetPreviewData(ctx, os.OrgID(), project, kind)
		} else {
			err = unavailable("preview cleanup")
		}
	case "storage":
		if manager, ok := s.d.ObjectStorage.(interface {
			ResetPreviewData(context.Context, string, string) error
		}); ok {
			err = manager.ResetPreviewData(ctx, os.OrgID(), project)
		} else {
			err = unavailable("preview cleanup")
		}
	case "d2":
		err = s.resetPreviewD2(ctx, os.OrgID(), project)
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "capability.preview_reset_completed", "project:"+project, map[string]any{"capability": kind, "scope": "preview"})
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) resetPreviewD2(ctx context.Context, org, project string) error {
	if s.d.D2 == nil || s.d.DatabaseAgent == nil || s.d.P2.Databases == nil {
		return unavailable("preview database reset")
	}
	os, svc, env, err := s.d.D2.Target(ctx, org, project, "preview")
	if err != nil {
		return err
	}
	if env.Kind != core.EnvPreview || !env.CapabilityScope {
		return core.ErrConflict
	}
	inst, err := runningInstance(ctx, os, svc.ID, env.ID)
	if err != nil {
		return err
	}
	if inst == nil {
		return unavailable("running preview database")
	}
	token, err := s.d.P2.Databases.QueryToken(ctx, os, svc, env.ID, true)
	if err != nil {
		return err
	}
	req := &agentpb.DatabaseQuery{ContainerId: inst.ContainerID, InstanceId: inst.ID, OrgId: org, ServiceId: svc.ID, EnvironmentId: env.ID, Kind: "libsql", Write: true, Token: token, ResetPreview: true}
	res, err := s.d.DatabaseAgent.Send(ctx, inst.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_DatabaseQuery{DatabaseQuery: req}})
	if err != nil || !res.GetOk() || res.GetDatabaseQuery() == nil || res.GetDatabaseQuery().GetErrorCode() != "" || len(res.GetDatabaseQuery().GetJson()) == 0 {
		return &Error{Status: 503, Code: "write_outcome_unknown", Message: "Preview database reset was not confirmed. Inspect its data before retrying; the node agent must support preview reset."}
	}
	var result struct {
		PreviewReset bool   `json:"preview_reset"`
		Mode         string `json:"mode"`
	}
	if json.Unmarshal(res.GetDatabaseQuery().GetJson(), &result) != nil || !result.PreviewReset || result.Mode != "write" {
		return &Error{Status: 503, Code: "write_outcome_unknown", Message: "Preview database reset was not confirmed. Inspect its data before retrying."}
	}
	return nil
}
