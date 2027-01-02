package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/store"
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
	env, err := s.databaseEnvironment(ctx, r, svc)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.runDatabaseBrowse(ctx, w, r, s.org(r), svc, env)
}

// runDatabaseBrowse browses the running instance of svc in env. os must be the store that owns svc.
func (s *server) runDatabaseBrowse(ctx context.Context, w http.ResponseWriter, r *http.Request, os store.OrgStore, svc *core.Service, env *core.Environment) {
	var err error
	if err = s.checkDatabaseQuery(r, env, false); err != nil {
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
		Database   string `json:"database"`
	}
	if err := decode(w, r, &body, 4096); err != nil {
		s.writeError(w, r, err)
		return
	}
	if body.Offset < 0 || body.Offset > 10000 || len(body.Collection) > 200 || len(body.Schema) > 100 || len(body.Cursor) > 20 {
		s.writeError(w, r, invalid("", "invalid browsing parameters"))
		return
	}
	if !s.allowDatabaseWorkbench(w, r, "data") {
		return
	}
	if s.d.DatabaseAgent == nil {
		s.writeError(w, r, unavailable("database browsing"))
		return
	}
	inst, err := s.databaseInstance(ctx, os, svc, env.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if inst == nil {
		s.writeError(w, r, unavailable("running database instance"))
		return
	}
	if err := s.checkDatabaseName(ctx, r, os, svc, inst.NodeID, body.Database, false); err != nil {
		s.writeError(w, r, err)
		return
	}
	req := &agentpb.DatabaseBrowse{ContainerId: inst.ContainerID, InstanceId: inst.ID, OrgId: os.OrgID(), ServiceId: svc.ID, EnvironmentId: env.ID, Kind: svc.Source.DatabaseKind, Collection: body.Collection, Schema: body.Schema, Offset: int32(body.Offset), Cursor: body.Cursor, Database: body.Database}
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
	if err := audit.Record(ctx, os, s.user(r).ID, "database.browsed", "service:"+svc.ID, databaseAuditMeta(map[string]any{"environment_id": env.ID}, body.Database)); err != nil {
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

// Database workspace traffic has its own budgets, independent of secrets reveals.
// Sliding windows are per user and operation, across all organizations/services.
type databaseWorkbenchLimiter struct {
	mu   sync.Mutex
	hits map[string][]time.Time
}

func (l *databaseWorkbenchLimiter) allow(user, operation string, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.hits == nil {
		l.hits = make(map[string][]time.Time)
	}
	limit := 60
	if operation == "data" {
		limit = 120
	}
	key := operation + ":" + user
	cut := now.Add(-time.Minute)
	hits := l.hits[key]
	i := 0
	for i < len(hits) && !hits[i].After(cut) {
		i++
	}
	hits = hits[i:]
	if len(hits) >= limit {
		l.hits[key] = hits
		return false, hits[0].Sub(cut)
	}
	l.hits[key] = append(hits, now)
	if len(l.hits) > 10000 {
		for k, h := range l.hits {
			if len(h) == 0 || !h[len(h)-1].After(cut) {
				delete(l.hits, k)
			}
		}
	}
	return true, 0
}

func (s *server) allowDatabaseWorkbench(w http.ResponseWriter, r *http.Request, operation string) bool {
	if ok, wait := s.databaseWorkbench.allow(s.user(r).ID, operation, s.now()); !ok {
		seconds := int((wait + time.Second - 1) / time.Second)
		w.Header().Set("Retry-After", strconv.Itoa(max(1, seconds)))
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many database requests; wait before retrying"})
		return false
	}
	return true
}

func (s *server) databaseEnvironment(ctx context.Context, r *http.Request, svc *core.Service) (*core.Environment, error) {
	if id := r.URL.Query().Get("environment"); id != "" {
		return s.envForService(ctx, s.org(r), svc, id)
	}
	return productionEnv(ctx, s.org(r), svc.ProjectID)
}
