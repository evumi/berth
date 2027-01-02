package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/store"
)

func (s *server) queryDatabase(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	svc, err := s.databaseService(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	switch svc.Source.DatabaseKind {
	case "postgres", "mysql", "libsql":
	default:
		s.writeError(w, r, invalid("sql", "SQL execution is available only for PostgreSQL, MySQL and libSQL"))
		return
	}
	env, err := s.databaseEnvironment(ctx, r, svc)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.runDatabaseQuery(ctx, w, r, s.org(r), svc, env)
}

// runDatabaseQuery runs the request's SQL on the running instance of svc in env. os must be the
// store that owns svc.
func (s *server) runDatabaseQuery(ctx context.Context, w http.ResponseWriter, r *http.Request, os store.OrgStore, svc *core.Service, env *core.Environment) {
	var err error
	if env.Status.RemovesData() {
		s.writeError(w, r, invalid("environment", "environment has no running data"))
		return
	}
	var body struct {
		SQL          string `json:"sql"`
		Mode         string `json:"mode"`
		ConfirmWrite bool   `json:"confirm_write"`
		Database     string `json:"database"`
	}
	if err = requireJSON(r); err != nil {
		s.writeError(w, r, err)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&body); err != nil {
		s.writeError(w, r, invalid("", "invalid SQL request body"))
		return
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF {
		s.writeError(w, r, invalid("", "unexpected data after JSON body"))
		return
	}
	if body.Mode == "" {
		body.Mode = "read"
	}
	if body.Mode != "read" && body.Mode != "write" {
		s.writeError(w, r, invalid("mode", "mode must be read or write"))
		return
	}
	write := body.Mode == "write"
	if err := s.checkDatabaseQuery(r, env, write); err != nil {
		s.writeError(w, r, err)
		return
	}
	if write {
		if !body.ConfirmWrite {
			s.writeError(w, r, invalid("confirm_write", "explicit write confirmation is required"))
			return
		}
	}
	if err = core.ValidateDatabaseQuery(body.SQL, write); err != nil {
		s.writeError(w, r, invalid("sql", err.Error()))
		return
	}
	if !s.allowDatabaseWorkbench(w, r, "query") {
		return
	}
	if s.d.DatabaseAgent == nil {
		s.writeError(w, r, unavailable("database execution"))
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
	if err := s.checkDatabaseName(ctx, r, os, svc, inst.NodeID, body.Database, write); err != nil {
		s.writeError(w, r, err)
		return
	}
	req := &agentpb.DatabaseQuery{ContainerId: inst.ContainerID, InstanceId: inst.ID, OrgId: os.OrgID(), ServiceId: svc.ID, EnvironmentId: env.ID, Kind: svc.Source.DatabaseKind, Sql: body.SQL, Write: write, Database: body.Database}
	if req.Kind == "libsql" {
		if s.d.P2.Databases == nil {
			s.writeError(w, r, unavailable("database credentials"))
			return
		}
		req.Token, err = s.d.P2.Databases.QueryToken(ctx, os, svc, env.ID, write)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	if err = audit.Record(ctx, os, s.user(r).ID, "database.query_requested", "service:"+svc.ID, databaseAuditMeta(map[string]any{"environment_id": env.ID, "mode": body.Mode}, body.Database)); err != nil {
		s.writeError(w, r, err)
		return
	}
	res, err := s.d.DatabaseAgent.Send(ctx, inst.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_DatabaseQuery{DatabaseQuery: req}})
	// Any failure after dispatch may follow a commit. Never invite an automatic retry.
	unknown := func() {
		w.Header().Set("X-Should-Retry", "false")
		s.writeError(w, r, &Error{Status: 503, Code: "write_outcome_unknown", Message: "Write result could not be confirmed. Changes may have committed; inspect the database before retrying."})
	}
	if err != nil || !res.GetOk() || res.GetDatabaseQuery() == nil {
		if write {
			unknown()
		} else {
			s.writeError(w, r, unavailable("database execution; check the running instance and update the node agent"))
		}
		return
	}
	result := res.GetDatabaseQuery()
	if result.ErrorCode != "" {
		switch result.ErrorCode {
		case "invalid":
			// Emitted before user SQL execution starts.
			s.writeError(w, r, invalid("sql", "SQL request was rejected before execution"))
			return
		case "busy":
			// Emitted before user SQL execution starts.
			s.writeError(w, r, &Error{Status: http.StatusConflict, Code: "database_busy", Message: "Another database operation is running. This request was not executed."})
			return
		case "unavailable":
			// Emitted before user SQL execution starts.
			s.writeError(w, r, unavailable("database instance; this request was not executed"))
			return
		case "syntax_error":
			// Engine rejection; a single statement rolled back without committing.
			s.writeError(w, r, invalid("sql", "SQL syntax error."))
			return
		case "query_error":
			// Missing table/column/function; a single statement did not commit.
			s.writeError(w, r, invalid("sql", "The query references a missing table, column or function."))
			return
		case "permission_denied":
			// Engine rejection; a single statement did not commit.
			s.writeError(w, r, &Error{Status: http.StatusForbidden, Code: "database_permission", Message: "The database user does not have permission for this statement."})
			return
		case "timeout":
			// Read-only: the agent asks for timeout only when write is false.
			if !write {
				s.writeError(w, r, &Error{Status: http.StatusGatewayTimeout, Code: "query_timeout", Message: "The query timed out. Narrow it or add a limit."})
				return
			}
		case "result_too_large":
			// A read can retry safely; a write may already have committed (RETURNING).
			if !write {
				s.writeError(w, r, invalid("sql", "The result exceeds the 200 row / 512 KiB limit. Narrow the query or add a limit."))
				return
			}
		}
		if write {
			unknown()
		} else {
			s.writeError(w, r, invalid("sql", "Query failed. Check SQL syntax and permissions."))
		}
		return
	}
	var out core.DatabaseQueryResult
	if len(result.Json) > 512<<10 || json.Unmarshal(result.Json, &out) != nil || out.Columns == nil || out.Rows == nil || len(out.Rows) > core.DatabaseQueryMaxRows || out.Mode != body.Mode {
		if write {
			unknown()
		} else {
			s.writeError(w, r, unavailable("bounded database result"))
		}
		return
	}
	writeJSON(w, http.StatusOK, out)
}
