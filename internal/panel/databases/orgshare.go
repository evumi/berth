package databases

// Org-shared databases (ARCHITECTURE "Org-shared databases"): an owner shares a project's
// Postgres or Redis with the org's other projects, so one instance serves them all. A consumer
// is an application of another project of the same org; it reaches the database's production
// instance from its own production environment only (previews never inherit it), through the
// agents' database gateway on its bridge, like a shared preview database. Every id is loaded
// through the org's store, so a database or service of another org is "not found".
//
//   - postgres: each consumer gets its own database and role (never the instance's admin
//     credentials), created by the agent's provision_app_db operation;
//   - redis: each consumer gets its own logical database index with the instance's password
//     (Redis authenticates the connection, not the index: a namespace, not a boundary).

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"sync"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// LinkConflictError describes a user-safe binding prerequisite or variable collision.
// It must not contain credentials, agent responses or internal store errors.
type LinkConflictError struct{ Message string }

func (e *LinkConflictError) Error() string { return e.Message }
func (e *LinkConflictError) Unwrap() error { return core.ErrConflict }

// sameKindLink is another database of kind that t links to: an org-shared one of another
// project always, one of t's own project only when ownProject.
func sameKindLink(ctx context.Context, os store.OrgStore, t *core.Service, kind, exceptDB string, ownProject bool) (*core.Service, error) {
	shared, err := os.ProjectSharedLinks(ctx, t.ProjectID)
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for _, l := range shared {
		if l.ServiceID == t.ID && l.DatabaseID != exceptDB {
			ids = append(ids, l.DatabaseID)
		}
	}
	if ownProject {
		svcs, err := os.Services(ctx, t.ProjectID)
		if err != nil {
			return nil, err
		}
		for i := range svcs {
			db := &svcs[i]
			if !IsDatabase(db) || db.Deleting || db.ID == exceptDB || db.Source.DatabaseKind != kind {
				continue
			}
			ls, err := os.ServiceLinks(ctx, db.ID)
			if err != nil {
				return nil, err
			}
			for _, l := range ls {
				if l.ServiceID == t.ID {
					return db, nil
				}
			}
		}
	}
	for _, id := range ids {
		db, err := os.Service(ctx, id)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !db.Deleting && db.Source.DatabaseKind == kind {
			return db, nil
		}
	}
	return nil, nil
}

// checkLinkConflict refuses linking t to db when t already gets db's kind of variables across
// the project boundary: from an org-shared database, or (crossing = true, db itself is shared
// from another project) from any database.
func checkLinkConflict(ctx context.Context, os store.OrgStore, t, db *core.Service, crossing bool) error {
	kind := db.Source.DatabaseKind
	other, err := sameKindLink(ctx, os, t, kind, db.ID, crossing)
	if err != nil || other == nil {
		return err
	}
	from := other.Name
	if other.ProjectID != t.ProjectID {
		from += " (shared by another project)"
	}
	return &LinkConflictError{Message: fmt.Sprintf("%s already gets %s from %s; unlink it first so one database does not overwrite the other's connection variables",
		t.Name, kinds[kind].URLKey, from)}
}

// Shareable reports whether db can be shared with the org's other projects.
func Shareable(db *core.Service) bool {
	k := db.Source.DatabaseKind
	return IsDatabase(db) && db.Platform == "" && (k == "postgres" || k == "redis")
}

// Share shares the database with the org's other projects (idempotent: the port never moves).
func (m *Manager) Share(ctx context.Context, orgID, databaseID, by string) (*store.SharedDatabase, error) {
	os := m.Store.Org(orgID)
	db, err := os.Service(ctx, databaseID)
	if err != nil {
		return nil, err
	}
	if !Shareable(db) {
		return nil, fmt.Errorf("only Postgres and Redis databases can be shared with other projects: %w", core.ErrInvalid)
	}
	if db.Deleting {
		return nil, fmt.Errorf("the database is being deleted: %w", core.ErrConflict)
	}
	avoid, err := gatewayPortsInUse(ctx, m.Store.System())
	if err != nil {
		return nil, err
	}
	d := &store.SharedDatabase{ServiceID: db.ID, SharedBy: by, SharedAt: m.now(), Avoid: avoid}
	if err := os.ShareDatabase(ctx, d); err != nil {
		return nil, err
	}
	return d, nil
}

// Unshare stops sharing; core.ErrConflict while another project's service is still linked.
func (m *Manager) Unshare(ctx context.Context, orgID, databaseID string) error {
	os := m.Store.Org(orgID)
	db, err := os.Service(ctx, databaseID)
	if err != nil {
		return err
	}
	if !IsDatabase(db) {
		return ErrNotDatabase
	}
	return os.UnshareDatabase(ctx, db.ID)
}

// productionEnv is the project's production environment.
func productionEnv(ctx context.Context, os store.OrgStore, projectID string) (*core.Environment, error) {
	envs, err := activeEnvs(ctx, os, projectID)
	if err != nil {
		return nil, err
	}
	for i := range envs {
		if envs[i].Kind == core.EnvProduction {
			return &envs[i], nil
		}
	}
	return nil, fmt.Errorf("project %s has no production environment: %w", projectID, core.ErrNotFound)
}

// linkShared links t, an application of another project, to the shared database db and writes
// its connection variables in t's production environment. An unshared database is "not found",
// like a database of another org.
//
// It runs under the database's lock so that the read of its links, the Redis index allocation,
// the Postgres provisioning and the insert are one step for this panel process; the transaction
// re-reads the links too, so a writer that does not take the lock (a template bind) cannot hand
// out the same index, and a concurrent delete of either service is seen.
func (m *Manager) linkShared(ctx context.Context, orgID string, db, t *core.Service, by string) error {
	unlock, err := m.sharedLocks.lock(ctx, db.ID)
	if err != nil {
		return err
	}
	defer unlock()
	os := m.Store.Org(orgID)
	sh, err := os.SharedDatabase(ctx, db.ID)
	if errors.Is(err, core.ErrNotFound) {
		return fmt.Errorf("service %s: %w", t.ID, core.ErrNotFound)
	}
	if err != nil {
		return err
	}
	if IsDatabase(t) {
		return fmt.Errorf("%s is a database; link applications to databases: %w", t.Name, core.ErrInvalid)
	}
	if !Shareable(db) || db.Deleting {
		return fmt.Errorf("service %s: %w", t.ID, core.ErrNotFound)
	}
	links, err := os.ServiceLinks(ctx, db.ID)
	if err != nil {
		return err
	}
	for _, l := range links {
		if l.ServiceID == t.ID {
			return nil
		}
	}
	if err := checkLinkConflict(ctx, os, t, db, true); err != nil {
		return err
	}
	src, err := productionEnv(ctx, os, db.ProjectID)
	if err != nil {
		return err
	}
	dst, err := productionEnv(ctx, os, t.ProjectID)
	if err != nil {
		return err
	}
	kind := db.Source.DatabaseKind
	host := GatewayHost(db.ID, src.ID)
	link := &store.ServiceLink{DatabaseID: db.ID, ServiceID: t.ID, CreatedAt: m.now(), RedisDB: -1}
	var c Credentials
	if kind == "postgres" {
		if m.Isolator == nil {
			return fmt.Errorf("this panel cannot create a dedicated database for the link: %w", ErrUnavailable)
		}
		name, pw := identifierFor("shared"), Password(32)
		// The agent round trip runs before the write transaction, like a template binding.
		if err := m.Isolator.Provision(ctx, db, src.ID, name, pw, ""); err != nil {
			return fmt.Errorf("create the dedicated database: %w", err)
		}
		link.IsolatedDB = name
		c = Credentials{User: name, Password: pw, Database: name}
	} else {
		// Fail fast before touching credentials; the index itself is allocated in the transaction.
		if _, err := allocateRedisDB(links, nil, t.ProjectID); err != nil {
			return err
		}
		base, err := m.ensureCredentials(ctx, os, db, src)
		if err != nil {
			return err
		}
		c = Credentials{User: base.User, Password: base.Password}
	}
	linked := false
	err = m.Store.Tx(ctx, func(st store.Store) error {
		tos := st.Org(orgID)
		for _, id := range []string{db.ID, t.ID} {
			s, err := tos.Service(ctx, id)
			if err != nil {
				return err
			}
			if s.Deleting {
				return fmt.Errorf("service %s: %w", id, core.ErrNotFound)
			}
		}
		cur, err := tos.ServiceLinks(ctx, db.ID)
		if err != nil {
			return err
		}
		for _, l := range cur {
			if l.ServiceID == t.ID {
				linked = true
				return nil
			}
		}
		if kind == "redis" {
			foreign, err := tos.ForeignRedisIndexes(ctx, db.ID)
			if err != nil {
				return err
			}
			idx, err := allocateRedisDB(cur, foreign, t.ProjectID)
			if err != nil {
				return err
			}
			link.RedisDB, c.Database = idx, strconv.Itoa(idx)
		}
		if added, err := tos.AddServiceLink(ctx, link); err != nil {
			return err
		} else if !added { // re-read above under the lock; kept as the store's own word
			linked = true
			return nil
		}
		vals := SharedLinkVariables(kind, "", host, sh.GatewayPort, c)
		if kind == "redis" {
			vals[kinds[kind].URLKey] = redisURLAt(host, sh.GatewayPort, c) // its own index
		}
		return m.setVars(ctx, tos, dst, t.ID, vals, by)
	})
	if err != nil || linked {
		// The existing link names its own database: the one created here is unused.
		if link.IsolatedDB != "" {
			if derr := m.Isolator.Deprovision(ctx, db, src.ID, link.IsolatedDB); derr != nil {
				m.log().Warn("drop dedicated database after a failed link", "service", db.ID, "err", derr)
			}
		}
		return err
	}
	if m.Push != nil {
		m.Push.EnvChanged(orgID, dst.ID)
	}
	return nil
}

// orgSharedDatabases are the gateway entries of a production environment for the shared
// databases of the org's other projects its services link to. Backends are the database's
// production instances (its proxies, else its primary).
func (m *Manager) orgSharedDatabases(ctx context.Context, os store.OrgStore, env *core.Environment) ([]*agentpb.EnvDatabase, error) {
	if env.Kind != core.EnvProduction || env.CapabilityScope || env.Status.RemovesData() {
		return nil, nil
	}
	links, err := os.ProjectSharedLinks(ctx, env.ProjectID)
	if err != nil || len(links) == 0 {
		return nil, err
	}
	var out []*agentpb.EnvDatabase
	seen := map[string]bool{}
	for _, l := range links {
		if seen[l.DatabaseID] {
			continue
		}
		seen[l.DatabaseID] = true
		db, err := os.Service(ctx, l.DatabaseID)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !Shareable(db) || db.Deleting || db.ProjectID == env.ProjectID {
			continue
		}
		sh, err := os.SharedDatabase(ctx, db.ID)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		src, err := productionEnv(ctx, os, db.ProjectID)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		e, err := m.gatewayEntry(ctx, os, db, src.ID, sh.GatewayPort)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GetPort() < out[j].GetPort() })
	return out, nil
}

// pushConsumers re-pushes the production environments of the projects that link to db from
// outside its own project (its backends, links or share changed).
func (m *Manager) pushConsumers(ctx context.Context, orgID string, db *core.Service) {
	if m.Push == nil {
		return
	}
	os := m.Store.Org(orgID)
	links, err := os.ServiceLinks(ctx, db.ID)
	if err != nil {
		return
	}
	projects := map[string]bool{}
	for _, l := range links {
		if t, err := os.Service(ctx, l.ServiceID); err == nil && t.ProjectID != db.ProjectID {
			projects[t.ProjectID] = true
		}
	}
	for p := range projects {
		if e, err := productionEnv(ctx, os, p); err == nil {
			m.Push.EnvChanged(orgID, e.ID)
		}
	}
}

// SharedConsumer is a service of another project linked to a shared database.
type SharedConsumer struct {
	ServiceID   string `json:"service_id"`
	ServiceName string `json:"service_name"`
	ProjectID   string `json:"project_id"`
	ProjectName string `json:"project_name"`
}

// SharedConsumers lists the services of other projects linked to db.
func SharedConsumers(ctx context.Context, os store.OrgStore, db *core.Service) ([]SharedConsumer, error) {
	links, err := os.ServiceLinks(ctx, db.ID)
	if err != nil {
		return nil, err
	}
	out := []SharedConsumer{}
	for _, l := range links {
		t, err := os.Service(ctx, l.ServiceID)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if t.ProjectID == db.ProjectID {
			continue
		}
		c := SharedConsumer{ServiceID: t.ID, ServiceName: t.Name, ProjectID: t.ProjectID}
		if p, err := os.Project(ctx, t.ProjectID); err == nil {
			c.ProjectName = p.Name
		}
		out = append(out, c)
	}
	return out, nil
}

// linkKeysOf are the variable keys serviceID still gets from databases other than exceptDB:
// those of its own project and the org-shared ones it links to.
func linkKeysOf(ctx context.Context, os store.OrgStore, projectID, serviceID, exceptDB string) (map[string]bool, error) {
	keep := map[string]bool{}
	svcs, err := os.Services(ctx, projectID)
	if err != nil {
		return nil, err
	}
	kinds := map[string]string{}
	for i := range svcs {
		if IsDatabase(&svcs[i]) && !svcs[i].Deleting && svcs[i].ID != exceptDB {
			kinds[svcs[i].ID] = svcs[i].Source.DatabaseKind
		}
	}
	shared, err := os.ProjectSharedLinks(ctx, projectID)
	if err != nil {
		return nil, err
	}
	links := shared
	for id := range kinds {
		ls, err := os.ServiceLinks(ctx, id)
		if err != nil {
			return nil, err
		}
		links = append(links, ls...)
	}
	for _, l := range links {
		if l.ServiceID != serviceID || l.DatabaseID == exceptDB {
			continue
		}
		kind, ok := kinds[l.DatabaseID]
		if !ok {
			db, err := os.Service(ctx, l.DatabaseID)
			if err != nil || db.Deleting {
				continue
			}
			kind = db.Source.DatabaseKind
		}
		for _, k := range LinkKeys(kind, l.EnvPrefix) {
			keep[k] = true
		}
	}
	return keep, nil
}

// dropConsumers runs when an org-shared database is deleted: the services of other projects
// lose its link and its variables in their production environment (a key another database
// still sets is kept), and their gateway entry. It returns "<service>/<environment>/<key>".
func (m *Manager) dropConsumers(ctx context.Context, os store.OrgStore, db *core.Service) ([]string, error) {
	links, err := os.ServiceLinks(ctx, db.ID)
	if err != nil {
		return nil, err
	}
	var removed []string
	var errs []error
	for _, l := range links {
		t, err := os.Service(ctx, l.ServiceID)
		if err != nil || t.ProjectID == db.ProjectID {
			continue
		}
		env, gone, err := dropLinkVars(ctx, os, db, t, l.EnvPrefix)
		removed = append(removed, gone...)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := os.DeleteServiceLink(ctx, db.ID, t.ID); err != nil && !errors.Is(err, core.ErrNotFound) {
			errs = append(errs, err)
			continue
		}
		if env != nil && m.Push != nil {
			m.Push.EnvChanged(os.OrgID(), env.ID)
		}
	}
	sort.Strings(removed)
	return removed, errors.Join(errs...)
}

// dropLinkVars deletes the variables the org-shared link of t to db set in t's production
// environment; a key another of t's links still sets is kept. It returns that environment (nil
// when t's project has none) and "<service>/<environment>/<key>" for each variable removed.
func dropLinkVars(ctx context.Context, os store.OrgStore, db, t *core.Service, prefix string) (*core.Environment, []string, error) {
	env, err := productionEnv(ctx, os, t.ProjectID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	keep, err := linkKeysOf(ctx, os, t.ProjectID, t.ID, db.ID)
	if err != nil {
		return env, nil, err
	}
	vars, err := os.Variables(ctx, env.ID)
	if err != nil {
		return env, nil, err
	}
	keys := LinkKeys(db.Source.DatabaseKind, prefix)
	var removed []string
	var errs []error
	for _, v := range vars {
		if v.ServiceID != t.ID || !slices.Contains(keys, v.Key) || keep[v.Key] {
			continue
		}
		if err := os.DeleteVariable(ctx, v.ID); err != nil && !errors.Is(err, core.ErrNotFound) {
			errs = append(errs, err)
			continue
		}
		removed = append(removed, t.ID+"/"+env.ID+"/"+v.Key)
	}
	return env, removed, errors.Join(errs...)
}

// unlinkShared removes t's link to the org-shared database db and the connection variables it
// set, so a later link of the same kind never mixes with a dead address. A dedicated Postgres
// database keeps its data.
func (m *Manager) unlinkShared(ctx context.Context, os store.OrgStore, db, t *core.Service) error {
	unlock, err := m.sharedLocks.lock(ctx, db.ID)
	if err != nil {
		return err
	}
	defer unlock()
	links, err := os.ServiceLinks(ctx, db.ID)
	if err != nil {
		return err
	}
	prefix, found := "", false
	for _, l := range links {
		if l.ServiceID == t.ID {
			prefix, found = l.EnvPrefix, true
		}
	}
	if !found {
		return fmt.Errorf("link %s: %w", t.ID, core.ErrNotFound)
	}
	env, _, verr := dropLinkVars(ctx, os, db, t, prefix)
	if err := os.DeleteServiceLink(ctx, db.ID, t.ID); err != nil {
		return err
	}
	if env != nil && m.Push != nil {
		m.Push.EnvChanged(os.OrgID(), env.ID)
	}
	return verr
}

// restoreShared gives svc, before a deployment in its production environment, the connection
// variables of the org-shared databases it links to that it lacks. Redis is recomputed from the
// instance's credentials; a dedicated Postgres role's password exists only in the variable, so a
// deleted one cannot come back (the link must be made again) and is reported.
func (m *Manager) restoreShared(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment) error {
	if env.Kind != core.EnvProduction || env.CapabilityScope {
		return nil
	}
	links, err := os.ProjectSharedLinks(ctx, svc.ProjectID)
	if err != nil {
		return err
	}
	var vars []core.Variable
	for _, l := range links {
		if l.ServiceID != svc.ID {
			continue
		}
		db, err := os.Service(ctx, l.DatabaseID)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if db.Deleting || !Shareable(db) {
			continue
		}
		if vars == nil {
			if vars, err = os.Variables(ctx, env.ID); err != nil {
				return err
			}
		}
		kind := db.Source.DatabaseKind
		key := kinds[kind].URLKey
		if hasVar(vars, svc.ID, key) {
			continue
		}
		if kind != "redis" {
			m.log().Warn("an org-shared Postgres link lost its connection variable; link it again", "service", svc.ID, "database", db.ID, "key", key)
			continue
		}
		sh, err := os.SharedDatabase(ctx, db.ID)
		if err != nil {
			return err
		}
		src, err := productionEnv(ctx, os, db.ProjectID)
		if err != nil {
			return err
		}
		base, err := m.ensureCredentials(ctx, os, db, src)
		if err != nil {
			return err
		}
		c := Credentials{User: base.User, Password: base.Password, Database: strconv.Itoa(l.RedisDB)}
		vals := map[string]string{key: redisURLAt(GatewayHost(db.ID, src.ID), sh.GatewayPort, c)}
		if err := m.setVars(ctx, os, env, svc.ID, vals, ""); err != nil {
			return err
		}
	}
	return nil
}

// unbindShared runs when svc, an application, is deleted: its links to org-shared databases of
// other projects go, and so do the dedicated Postgres databases created for them.
func (m *Manager) unbindShared(ctx context.Context, os store.OrgStore, svc *core.Service) ([]string, error) {
	links, err := os.ProjectSharedLinks(ctx, svc.ProjectID)
	if err != nil {
		return nil, err
	}
	var removed []string
	var errs []error
	pushed := false
	for _, l := range links {
		if l.ServiceID != svc.ID {
			continue
		}
		db, err := os.Service(ctx, l.DatabaseID)
		if err != nil {
			continue
		}
		if l.IsolatedDB != "" {
			src, err := productionEnv(ctx, os, db.ProjectID)
			switch {
			case err != nil:
				errs = append(errs, err)
			case m.Isolator == nil:
				errs = append(errs, fmt.Errorf("%s: cannot drop dedicated database %s: %w", db.Name, l.IsolatedDB, ErrUnavailable))
			default:
				if err := m.Isolator.Deprovision(ctx, db, src.ID, l.IsolatedDB); err != nil {
					errs = append(errs, fmt.Errorf("%s: drop dedicated database %s: %w", db.Name, l.IsolatedDB, err))
				} else {
					removed = append(removed, db.ID+"/"+src.ID+"/isolated:"+l.IsolatedDB)
				}
			}
		}
		if err := os.DeleteServiceLink(ctx, db.ID, svc.ID); err != nil && !errors.Is(err, core.ErrNotFound) {
			errs = append(errs, err)
		}
		pushed = true
	}
	if pushed && m.Push != nil {
		if e, err := productionEnv(ctx, os, svc.ProjectID); err == nil {
			m.Push.EnvChanged(os.OrgID(), e.ID)
		}
	}
	return removed, errors.Join(errs...)
}

// SharedInUse reports whether a service of another project links to one of the project's
// databases (or, with databaseID set, to that one): it must be unlinked before the database or
// its project is deleted.
func SharedInUse(ctx context.Context, os store.OrgStore, projectID, databaseID string) (bool, error) {
	shared, err := os.SharedDatabases(ctx)
	if err != nil {
		return false, err
	}
	for _, d := range shared {
		if d.ProjectID != projectID || databaseID != "" && d.ServiceID != databaseID {
			continue
		}
		db, err := os.Service(ctx, d.ServiceID)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		c, err := SharedConsumers(ctx, os, db)
		if err != nil {
			return false, err
		}
		if len(c) > 0 {
			return true, nil
		}
	}
	return false, nil
}

// keyedLocks is a set of context-aware mutexes by key. An entry lives only while someone holds
// or waits for it, so the map does not grow with every database ever linked. The panel is a
// single process (one SQLite writer), so an in-process lock is enough.
type keyedLocks struct {
	mu sync.Mutex
	m  map[string]*keyedLock
}

type keyedLock struct {
	ch    chan struct{} // holds a token while locked
	users int           // holders and waiters
}

// lock waits for key (or ctx) and returns its unlock.
func (k *keyedLocks) lock(ctx context.Context, key string) (func(), error) {
	k.mu.Lock()
	if k.m == nil {
		k.m = map[string]*keyedLock{}
	}
	l := k.m[key]
	if l == nil {
		l = &keyedLock{ch: make(chan struct{}, 1)}
		k.m[key] = l
	}
	l.users++
	k.mu.Unlock()
	release := func() {
		k.mu.Lock()
		if l.users--; l.users == 0 {
			delete(k.m, key)
		}
		k.mu.Unlock()
	}
	select {
	case l.ch <- struct{}{}:
		return func() { <-l.ch; release() }, nil
	case <-ctx.Done():
		release()
		return nil, ctx.Err()
	}
}
