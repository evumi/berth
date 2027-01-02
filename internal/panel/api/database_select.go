package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// databaseSelector is the optional part of DatabaseAgent that knows which agents understand a
// database name in DatabaseBrowse and DatabaseQuery (*agentsrv.Registry).
type databaseSelector interface{ SupportsDBSelect(nodeID string) bool }

func (s *server) agentSelectsDatabase(nodeID string) bool {
	a, ok := s.d.DatabaseAgent.(databaseSelector)
	return ok && a.SupportsDBSelect(nodeID)
}

// databaseSelectable: a libSQL server is one database.
func databaseSelectable(svc *core.Service) bool {
	switch svc.Source.DatabaseKind {
	case "postgres", "mysql", "mongodb", "redis":
		return svc.Platform == ""
	}
	return false
}

// sharedDatabaseName is what an org-shared Postgres creates for each consumer
// (databases.linkShared). One without a link was left behind by a removal that failed.
var sharedDatabaseName = regexp.MustCompile(`^t_shared_[a-z0-9]{6}$`)

// databaseAccess decides which databases of one instance the caller may open. An instance can
// serve other projects of the org (org-shared databases): each has its own database, or Redis
// index, and a role in the project that owns the instance says nothing about theirs.
type databaseAccess struct {
	s     *server
	r     *http.Request
	svc   *core.Service
	owner map[string]string // database -> project it was created for; "" = the application is gone
}

func (s *server) databaseAccess(ctx context.Context, r *http.Request, os store.OrgStore, svc *core.Service) (*databaseAccess, error) {
	links, err := os.ServiceLinks(ctx, svc.ID)
	if err != nil {
		return nil, err
	}
	a := &databaseAccess{s: s, r: r, svc: svc, owner: map[string]string{}}
	if svc.Source.DatabaseKind == "redis" {
		// Unlinking leaves the keys behind; a current link below takes precedence.
		foreign, err := os.ForeignRedisIndexes(ctx, svc.ID)
		if err != nil {
			return nil, err
		}
		for index, project := range foreign {
			a.owner[strconv.Itoa(index)] = project
		}
	}
	for _, l := range links {
		name := l.IsolatedDB
		if svc.Source.DatabaseKind == "redis" && l.RedisDB > 0 {
			name = strconv.Itoa(l.RedisDB)
		}
		if name == "" {
			continue
		}
		app, err := os.Service(ctx, l.ServiceID)
		switch {
		case errors.Is(err, core.ErrNotFound):
			a.owner[name] = ""
		case err != nil:
			return nil, err
		default:
			a.owner[name] = app.ProjectID
		}
	}
	return a, nil
}

func (a *databaseAccess) allows(name string, write bool) bool {
	project, linked := a.owner[name]
	if !linked {
		return !(a.svc.Source.DatabaseKind == "postgres" && sharedDatabaseName.MatchString(name))
	}
	if project == a.svc.ProjectID {
		return true
	}
	// Other projects are served from production only, whatever environment is being browsed.
	return project != "" && a.s.canSeeProject(a.r, project) &&
		core.CanQueryDatabase(a.s.effectiveRole(a.r, project), core.EnvProduction, write)
}

// checkDatabaseName validates the database a request names, before anything is sent to the
// node. An empty name is the instance's default database and always passes.
func (s *server) checkDatabaseName(ctx context.Context, r *http.Request, os store.OrgStore, svc *core.Service, nodeID, name string, write bool) error {
	if name == "" {
		return nil
	}
	if !databaseSelectable(svc) {
		return invalid("database", "this database engine has a single database")
	}
	if len(name) > 200 || strings.ContainsFunc(name, func(c rune) bool { return c < 0x20 || c == 0x7f }) {
		return invalid("database", "invalid database name")
	}
	if svc.Source.DatabaseKind == "redis" {
		// Only the canonical form, so "01" cannot name index 1 past the access check.
		if n, err := strconv.ParseUint(name, 10, 31); err != nil || strconv.FormatUint(n, 10) != name {
			return invalid("database", "a Redis database is a number")
		}
	}
	if svc.Source.DatabaseKind == "mongodb" && core.MongoSystemDatabase(name) {
		return invalid("database", "MongoDB's system databases cannot be opened")
	}
	access, err := s.databaseAccess(ctx, r, os, svc)
	if err != nil {
		return err
	}
	if !access.allows(name, write) {
		return notFound("database")
	}
	// An older agent ignores the name and would use the default database.
	if !s.agentSelectsDatabase(nodeID) {
		return unavailable("choosing a database; update the node agent")
	}
	return nil
}

// databaseAuditMeta records which database was opened when it was not the default one.
func databaseAuditMeta(meta map[string]any, database string) map[string]any {
	if database != "" {
		meta["database"] = database
	}
	return meta
}

type databaseListView struct {
	Databases []string `json:"databases"`
	Default   string   `json:"default"`
	// Supported is false when the node's agent is offline or too old to choose a database;
	// requests that name one are refused.
	Supported bool `json:"supported"`
	More      bool `json:"more"`
}

// listInstanceDatabases is GET /orgs/{org}/services/{service}/data/databases: the databases of
// the running instance the caller may open.
func (s *server) listInstanceDatabases(w http.ResponseWriter, r *http.Request) {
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
	if err := s.checkDatabaseQuery(r, env, false); err != nil {
		s.writeError(w, r, err)
		return
	}
	if env.Status.RemovesData() {
		s.writeError(w, r, invalid("environment", "environment has no running data"))
		return
	}
	if !databaseSelectable(svc) {
		s.writeError(w, r, invalid("", "this database engine has a single database"))
		return
	}
	if !s.allowDatabaseWorkbench(w, r, "data") {
		return
	}
	if s.d.DatabaseAgent == nil {
		s.writeError(w, r, unavailable("database browsing"))
		return
	}
	os := s.org(r)
	inst, err := s.databaseInstance(ctx, os, svc, env.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if inst == nil {
		s.writeError(w, r, unavailable("running database instance"))
		return
	}
	out := databaseListView{Databases: []string{}}
	w.Header().Set("Cache-Control", "no-store")
	if !s.agentSelectsDatabase(inst.NodeID) {
		writeJSON(w, http.StatusOK, out)
		return
	}
	access, err := s.databaseAccess(ctx, r, os, svc)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	res, err := s.d.DatabaseAgent.Send(ctx, inst.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_DatabaseBrowse{DatabaseBrowse: &agentpb.DatabaseBrowse{
		ContainerId: inst.ContainerID, InstanceId: inst.ID, OrgId: os.OrgID(), ServiceId: svc.ID, EnvironmentId: env.ID,
		Kind: svc.Source.DatabaseKind, ListDatabases: true,
	}}})
	var list struct {
		Rows    [][]string `json:"rows"`
		Default string     `json:"default"`
		More    bool       `json:"more"`
	}
	if err != nil || !res.GetOk() || json.Unmarshal(res.GetDatabaseBrowse().GetJson(), &list) != nil {
		s.writeError(w, r, unavailable("the list of databases; check the running instance"))
		return
	}
	out.Supported, out.Default, out.More = true, list.Default, list.More
	for _, row := range list.Rows {
		if len(row) == 1 && access.allows(row[0], false) {
			out.Databases = append(out.Databases, row[0])
		}
	}
	writeJSON(w, http.StatusOK, out)
}
