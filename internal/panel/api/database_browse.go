package api

import (
	"context"
	"encoding/json"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/panel/audit"
	"net/http"
	"time"
)

type DatabaseAgent interface {
	Send(context.Context, string, *agentpb.PanelMessage) (*agentpb.CommandResult, error)
}

func (s *server) browseDatabase(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	svc, err := s.databaseService(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	env, err := s.envForService(ctx, os, svc, r.URL.Query().Get("environment"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if env.Status.RemovesData() {
		s.writeError(w, r, invalid("environment", "environment has no running data"))
		return
	}
	var body struct {
		Collection string `json:"collection"`
		Schema     string `json:"schema"`
		Offset     int    `json:"offset"`
		Cursor     string `json:"cursor"`
	}
	if err := decode(w, r, &body, 4096); err != nil {
		s.writeError(w, r, err)
		return
	}
	if body.Offset < 0 || body.Offset > 10000 || len(body.Collection) > 200 || len(body.Schema) > 100 || len(body.Cursor) > 20 {
		s.writeError(w, r, invalid("", "invalid browsing parameters"))
		return
	}
	if ok, _ := s.reveals.allow("data:"+s.user(r).ID, s.now()); !ok {
		s.writeError(w, r, &Error{Status: 429, Code: codeRateLimited, Message: "too many data requests"})
		return
	}
	if s.d.DatabaseAgent == nil {
		s.writeError(w, r, unavailable("database browsing"))
		return
	}
	inst, err := runningInstance(ctx, os, svc.ID, env.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if inst == nil {
		s.writeError(w, r, unavailable("running database instance"))
		return
	}
	req := &agentpb.DatabaseBrowse{ContainerId: inst.ContainerID, InstanceId: inst.ID, OrgId: os.OrgID(), ServiceId: svc.ID, EnvironmentId: env.ID, Kind: svc.Source.DatabaseKind, Collection: body.Collection, Schema: body.Schema, Offset: int32(body.Offset), Cursor: body.Cursor}
	if req.Kind == "libsql" {
		if s.d.P2.Databases == nil {
			s.writeError(w, r, unavailable("database credentials"))
			return
		}
		token, err := s.d.P2.Databases.BrowseToken(ctx, os, svc, env.ID)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		req.Token = token
	}
	if err := audit.Record(ctx, os, s.user(r).ID, "database.browsed", "service:"+svc.ID, map[string]any{"environment_id": env.ID}); err != nil {
		s.writeError(w, r, err)
		return
	}
	res, err := s.d.DatabaseAgent.Send(ctx, inst.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_DatabaseBrowse{DatabaseBrowse: req}})
	if err != nil || !res.GetOk() {
		s.writeError(w, r, unavailable("database browsing; check the running instance and update the node agent"))
		return
	}
	raw := res.GetDatabaseBrowse().GetJson()
	if len(raw) > 512<<10 || !json.Valid(raw) {
		s.writeError(w, r, unavailable("bounded database result"))
		return
	}
	writeJSON(w, http.StatusOK, json.RawMessage(raw))
}
