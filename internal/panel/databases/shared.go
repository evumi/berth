package databases

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"sort"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilityscope"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/serviceaddress"
	"github.com/evumi/berth/internal/panel/store"
)

// Shared preview databases (ARCHITECTURE "Shared preview databases"). A database service in
// shared mode runs in production and once more in the project's preview capability scope
// (env_resources_<project>), with credentials generated for the scope. Pull request previews
// run no copy of it: their linked services reach the scope's instance through the agent's
// database gateway on their own bridge (configsrv/dbgateway.go), at
// <db>.<scope>.berth.internal:<gateway port>, which the agent maps to that gateway. A database
// without a preview_databases row keeps one instance per environment (the mode it had before);
// nothing is moved, merged or deleted when a database changes mode.

// PreviewMode is the preview mode of db: store.PreviewDatabaseShared, ...Environment, or ""
// (no row: per environment, as before shared previews existed).
func PreviewMode(ctx context.Context, os store.OrgStore, db *core.Service) (*store.PreviewDatabase, error) {
	if !IsDatabase(db) || db.Platform != "" {
		return nil, nil
	}
	p, err := os.PreviewDatabase(ctx, db.ID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil
	}
	return p, err
}

// SharedPreview reports whether db serves pull request previews from the capability scope.
func SharedPreview(ctx context.Context, os store.OrgStore, db *core.Service) (*store.PreviewDatabase, bool, error) {
	p, err := PreviewMode(ctx, os, db)
	if err != nil || p == nil {
		return nil, false, err
	}
	return p, p.Mode == store.PreviewDatabaseShared, nil
}

// prPreview reports whether env is a pull request preview (not the capability scope).
func prPreview(env *core.Environment) bool {
	return env.Kind == core.EnvPreview && !env.CapabilityScope
}

// GatewayHost is the hostname previews reach a shared database at. It names the scope, so it
// is the same in every preview and never a production hostname.
func GatewayHost(dbID, scopeID string) string { return core.ServiceHostname(dbID, scopeID) }

// SharedLinkVariables are the link variables of a shared database in a preview: the scope's
// credentials at the gateway. MongoDB connects directly: the gateway is the replica set's
// primary, and discovering the members would bypass it. prefix is "" for an ordinary link; see
// PrefixedLinkVariables for a template's bound-existing-database link.
func SharedLinkVariables(kind, prefix, host string, port int, c Credentials) map[string]string {
	u := URLAt(kind, host, port, c)
	if kind == "mongodb" {
		u += "&directConnection=true"
	}
	vals := map[string]string{kinds[kind].URLKey: u}
	if k := ReadURLKey(kind); k != "" {
		vals[k] = u // the gateway has no read route: reads take the same address
	}
	if kind == "libsql" {
		vals[LibSQLTokenKey] = c.Password
	}
	if prefix == "" {
		return vals
	}
	maps.Copy(vals, PrefixedLinkVariables(kind, prefix, host, port, c))
	if kind == "mongodb" {
		// Restore the gateway's directConnection=true suffix PrefixedLinkVariables does not
		// know about, on both the key it also set.
		vals[kinds[kind].URLKey] = u
		vals[prefix+"_URL"] = u
	}
	return vals
}

// existingCredentials reads db's credentials in env without provisioning any.
func (m *Manager) existingCredentials(ctx context.Context, os store.OrgStore, db *core.Service, envID string) (Credentials, bool, error) {
	vars, err := os.Variables(ctx, envID)
	if err != nil {
		return Credentials{}, false, err
	}
	if !hasVar(vars, db.ID, credentialKey(db.Source.DatabaseKind)) {
		return Credentials{}, false, nil
	}
	resolved, _, err := m.Secrets.Resolve(ctx, os, envID, db.ID)
	if err != nil {
		return Credentials{}, false, err
	}
	c, ok := CredentialsFromEnv(db.Source.DatabaseKind, resolved)
	return c.serviceScoped(db.Source.DatabaseKind, vars, db.ID), ok, nil
}

// linkValues are the link variables db gives a linked service in env, provisioning the
// credentials they need (in the scope for a shared database in a preview).
func (m *Manager) linkValues(ctx context.Context, os store.OrgStore, sys store.SystemStore, db *core.Service, env *core.Environment) (map[string]string, error) {
	p, shared, err := SharedPreview(ctx, os, db)
	if err != nil {
		return nil, err
	}
	if shared && prPreview(env) {
		scope, err := capabilityscope.Preview(ctx, os, db.ProjectID)
		if err != nil {
			return nil, err
		}
		c, err := m.ensureCredentials(ctx, os, db, scope)
		if err != nil {
			return nil, err
		}
		return SharedLinkVariables(db.Source.DatabaseKind, "", GatewayHost(db.ID, scope.ID), p.GatewayPort, c), nil
	}
	c, err := m.ensureCredentials(ctx, os, db, env)
	if err != nil {
		return nil, err
	}
	host, err := serviceaddress.Hostname(ctx, os, sys, db.ID, env)
	if err != nil {
		return nil, err
	}
	return m.linkVars(ctx, os, db, env, host, c)
}

// gatewayPortsInUse are the gateway-range ports an external port took before the range was
// reserved (dbexternal refuses them since): Docker publishes on every address, gateways included.
func gatewayPortsInUse(ctx context.Context, sys store.SystemStore) ([]int, error) {
	return sys.ExternalPortsBetween(ctx, store.PreviewGatewayPortFirst, store.PreviewGatewayPortFirst+store.PreviewGatewayPorts-1)
}

// ensureDeployment queues a deployment of db in env (the scope, or a preview's own copy)
// unless one is live or under way, or the database is paused. It reports whether one was queued.
func (m *Manager) ensureDeployment(ctx context.Context, os store.OrgStore, db *core.Service, env *core.Environment) (bool, error) {
	if db.Paused {
		return false, nil // a paused database starts when it is resumed, never as a side effect
	}
	ds, err := os.Deployments(ctx, db.ID, env.ID, 1)
	if err != nil {
		return false, err
	}
	live, err := os.LiveDeployment(ctx, db.ID, env.ID)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return false, err
	}
	if live != nil || (len(ds) > 0 && !ds[0].Status.Terminal()) {
		return false, nil
	}
	if _, err := m.ensureCredentials(ctx, os, db, env); err != nil {
		return false, err
	}
	return true, os.CreateDeployment(ctx, &core.Deployment{ID: ids.New(ids.Deployment), ServiceID: db.ID, EnvironmentID: env.ID,
		Trigger: "manual", Status: core.DeployQueued, CreatedAt: m.now()})
}

// ModeChange is what SetPreviewMode did. Entries are "<service id>/<environment id>", never a value.
type ModeChange struct {
	Mode        string   `json:"mode"`
	Previous    string   `json:"previous"` // "" = per environment, from before shared previews
	GatewayPort int      `json:"gateway_port"`
	Rewritten   []string `json:"rewritten"`
	// Customized link variables differ from what the previous mode set; they are left alone.
	Customized []string `json:"customized"`
	// Redeploy lists the linked preview services whose variables changed (redeploy to apply).
	Redeploy []string `json:"redeploy"`
	// ScopeQueued is true when a deployment of the database in the scope was queued.
	ScopeQueued bool `json:"scope_queued"`
	// PreviewsQueued lists the pull request previews whose own copy was queued (switching
	// back to per-environment mode).
	PreviewsQueued []string `json:"previews_queued"`

	projectID string
}

// SetPreviewMode switches db between shared and per-environment previews in one transaction.
// Only link variables still holding the value the previous mode set are rewritten. The
// previews' own database containers, volumes and credentials stay as they are (switching back
// reuses them); the scope's database and data stay too. Production is never touched.
func (m *Manager) SetPreviewMode(ctx context.Context, orgID, dbID, mode, by string) (*ModeChange, error) {
	if mode != store.PreviewDatabaseShared && mode != store.PreviewDatabaseEnvironment {
		return nil, fmt.Errorf("preview mode must be shared or environment: %w", core.ErrInvalid)
	}
	var out *ModeChange
	err := m.Store.Tx(ctx, func(st store.Store) error {
		os := st.Org(orgID)
		db, err := os.Service(ctx, dbID)
		if err != nil {
			return err
		}
		if !IsDatabase(db) {
			return ErrNotDatabase
		}
		if db.Platform != "" || db.Deleting {
			return fmt.Errorf("this database's previews are managed by its platform: %w", core.ErrConflict)
		}
		cur, err := PreviewMode(ctx, os, db)
		if err != nil {
			return err
		}
		prev := ""
		if cur != nil {
			prev = cur.Mode
		}
		avoid, err := gatewayPortsInUse(ctx, st.System())
		if err != nil {
			return err
		}
		p := &store.PreviewDatabase{ServiceID: db.ID, ProjectID: db.ProjectID, Mode: mode, UpdatedBy: by, UpdatedAt: m.now(), Avoid: avoid}
		if err := os.SetPreviewDatabase(ctx, p); err != nil {
			return err
		}
		out = &ModeChange{Mode: mode, Previous: prev, GatewayPort: p.GatewayPort, Rewritten: []string{}, Customized: []string{}, Redeploy: []string{}, PreviewsQueued: []string{},
			projectID: db.ProjectID}
		wasShared := prev == store.PreviewDatabaseShared
		nowShared := mode == store.PreviewDatabaseShared
		if wasShared == nowShared {
			return nil
		}
		scope, err := capabilityscope.Preview(ctx, os, db.ProjectID)
		if err != nil {
			return err
		}
		links, err := os.ServiceLinks(ctx, db.ID)
		if err != nil {
			return err
		}
		envs, err := activeEnvs(ctx, os, db.ProjectID)
		if err != nil {
			return err
		}
		kind := db.Source.DatabaseKind
		sharedCreds, err := m.ensureCredentials(ctx, os, db, scope)
		if err != nil {
			return err
		}
		sharedVals := SharedLinkVariables(kind, "", GatewayHost(db.ID, scope.ID), p.GatewayPort, sharedCreds)
		previews := 0
		for i := range envs {
			e := &envs[i]
			if !prPreview(e) || len(links) == 0 {
				continue
			}
			previews++
			// The per-environment values: the preview's own credentials, read (never generated)
			// when leaving that mode, generated on first use when returning to it. Leaving it,
			// a value naming the preview's short or legacy hostname is that mode's own.
			var froms []map[string]string
			var to map[string]string
			if nowShared {
				to = sharedVals
				c, ok, err := m.existingCredentials(ctx, os, db, e.ID)
				if err != nil {
					return err
				}
				if ok {
					for _, h := range db.ServiceHostnames(*e) {
						v, err := m.linkVars(ctx, os, db, e, h, c)
						if err != nil {
							return err
						}
						froms = append(froms, v)
					}
				}
			} else {
				froms = []map[string]string{sharedVals}
				c, err := m.ensureCredentials(ctx, os, db, e)
				if err != nil {
					return err
				}
				host, err := serviceaddress.Hostname(ctx, os, st.System(), db.ID, e)
				if err != nil {
					return err
				}
				if to, err = m.linkVars(ctx, os, db, e, host, c); err != nil {
					return err
				}
			}
			for _, l := range links {
				resolved, _, err := m.Secrets.Resolve(ctx, os, e.ID, l.ServiceID)
				if err != nil {
					return err
				}
				vars, err := os.Variables(ctx, e.ID)
				if err != nil {
					return err
				}
				vals, custom := map[string]string{}, false
				for _, key := range LinkKeys(kind, "") {
					have := hasVar(vars, l.ServiceID, key)
					switch {
					case !have:
						vals[key] = to[key]
					case slices.ContainsFunc(froms, func(f map[string]string) bool { return resolved[key] == f[key] }):
						if resolved[key] != to[key] {
							vals[key] = to[key]
						}
					case resolved[key] == to[key]:
					default:
						custom = true
					}
				}
				ref := l.ServiceID + "/" + e.ID
				if custom {
					out.Customized = append(out.Customized, ref)
					continue
				}
				if len(vals) == 0 {
					continue
				}
				if err := m.setVars(ctx, os, e, l.ServiceID, vals, by); err != nil {
					return err
				}
				out.Rewritten = append(out.Rewritten, ref)
				out.Redeploy = append(out.Redeploy, ref)
			}
		}
		if nowShared && previews > 0 {
			if out.ScopeQueued, err = m.ensureDeployment(ctx, os, db, scope); err != nil {
				return err
			}
		}
		// Back to per-environment copies: a preview opened while the database was shared has
		// none (or an old one that was stopped); queue it so the redeployed apps find it.
		for i := range envs {
			if nowShared || len(links) == 0 || !prPreview(&envs[i]) {
				continue
			}
			queued, err := m.ensureDeployment(ctx, os, db, &envs[i])
			if err != nil {
				return err
			}
			if queued {
				out.PreviewsQueued = append(out.PreviewsQueued, envs[i].ID)
			}
		}
		sort.Strings(out.Rewritten)
		sort.Strings(out.Customized)
		sort.Strings(out.Redeploy)
		sort.Strings(out.PreviewsQueued)
		return nil
	})
	if err == nil {
		// Shared: the previews get their gateway; per environment: it is removed.
		m.PushPreviews(ctx, orgID, out.projectID)
	}
	return out, err
}

// EnvDatabases are the database gateway entries of a pull request preview: one per shared
// database of its project that has linked services. A production environment gets one per
// org-shared database of another project its services link to (orgshare.go). The scope and
// every other environment get none, so their bridges have no gateway to connect to. Backends are the
// scope's proxy instances, else its primary; never a read-only replica.
func (m *Manager) EnvDatabases(ctx context.Context, orgID, projectID, envID string) ([]*agentpb.EnvDatabase, error) {
	os := m.Store.Org(orgID)
	env, err := os.Environment(ctx, envID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if env.ProjectID != projectID || env.Status.RemovesData() {
		return nil, nil
	}
	if !prPreview(env) {
		return m.orgSharedDatabases(ctx, os, env)
	}
	pds, err := os.PreviewDatabases(ctx, projectID)
	if err != nil || len(pds) == 0 {
		return nil, err
	}
	scope, err := os.Environment(ctx, "env_resources_"+projectID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !scope.CapabilityScope || scope.ProjectID != projectID {
		return nil, nil
	}
	var out []*agentpb.EnvDatabase
	for _, p := range pds {
		if p.Mode != store.PreviewDatabaseShared {
			continue
		}
		db, err := os.Service(ctx, p.ServiceID)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !IsDatabase(db) || db.Platform != "" || db.Deleting || db.ProjectID != projectID {
			continue
		}
		links, err := os.ServiceLinks(ctx, db.ID)
		if err != nil {
			return nil, err
		}
		if len(links) == 0 {
			continue
		}
		e, err := m.gatewayEntry(ctx, os, db, scope.ID, p.GatewayPort)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GetPort() < out[j].GetPort() })
	return out, nil
}

// gatewayEntry is db's gateway entry for its copy in envID on port. A replicated Redis without
// a live proxy (the agents' forwarders carry it, ARCHITECTURE §11 "Agent forwarder") lists every
// member in redis_members, the recorded primary first, with the probe credentials the gateway
// follows the master with; backends keep the recorded primary only, so an agent that predates
// redis_members (or redis_probe) never dials a replica.
func (m *Manager) gatewayEntry(ctx context.Context, os store.OrgStore, db *core.Service, envID string, port int) (*agentpb.EnvDatabase, error) {
	backends, err := GatewayBackends(ctx, os, db, envID)
	if err != nil {
		return nil, err
	}
	e := &agentpb.EnvDatabase{ServiceId: db.ID, Port: int32(port), ResourceEnvironmentId: envID, Backends: backends,
		WritablePrimaryOnly: db.Source.DatabaseKind == "mongodb"}
	if !IsCluster(db) || db.Source.DatabaseKind != "redis" {
		return e, nil
	}
	members, err := redisForwarderBackends(ctx, os, db, envID)
	if err != nil || len(members) == 0 {
		return e, err
	}
	c, ok, err := m.existingCredentials(ctx, os, db, envID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return e, nil // without the probe the gateway could reach a replica: keep the primary only
	}
	if db.Platform != core.PlatformValkey {
		vars, err := os.Variables(ctx, envID)
		if err != nil {
			return nil, err
		}
		insts, err := os.ServiceInstances(ctx, db.ID, envID)
		if err != nil {
			return nil, err
		}
		if !ProbePasswordDeployed(vars, insts, db.ID) {
			return e, nil // a probe with a password the members do not use: keep the primary only
		}
	}
	e.RedisMembers = members
	e.RedisProbe = &agentpb.RedisProbe{User: core.RedisProbeUser, Password: core.RedisProbePassword(c.Password)}
	return e, nil
}

// redisForwarderBackends lists a replicated Redis's routable members, the recorded primary
// first, when it has no routable proxy (forwarder mode); nil otherwise.
func redisForwarderBackends(ctx context.Context, os store.OrgStore, db *core.Service, envID string) ([]*agentpb.DatabaseBackend, error) {
	insts, err := os.ServiceInstances(ctx, db.ID, envID)
	if err != nil {
		return nil, err
	}
	var members []core.Instance
	for _, in := range insts {
		if in.State != core.InstanceHealthy || in.Weight <= 0 || in.NodeID == "" {
			continue
		}
		if in.Member == ProxyMember {
			return nil, nil
		}
		ap, err := netip.ParseAddrPort(in.BackendAddr)
		if err != nil || ap.Port() == 0 || ap.Addr().IsUnspecified() || ap.Addr().IsMulticast() {
			continue
		}
		members = append(members, in)
	}
	ms, err := os.DBMembers(ctx, db.ID, envID)
	if err != nil {
		return nil, err
	}
	if len(ms) == 0 {
		return nil, nil // not yet a cluster: GatewayBackends' single copy
	}
	recorded := -1
	for _, mb := range ms {
		if mb.Role == core.DBPrimary {
			recorded = mb.Ordinal
		}
	}
	sort.SliceStable(members, func(i, j int) bool {
		a, b := members[i], members[j]
		if (a.Member == recorded) != (b.Member == recorded) {
			return a.Member == recorded
		}
		if a.Member != b.Member {
			return a.Member < b.Member
		}
		return a.BackendAddr < b.BackendAddr
	})
	out := make([]*agentpb.DatabaseBackend, 0, len(members))
	for _, in := range members {
		out = append(out, &agentpb.DatabaseBackend{Addr: in.BackendAddr, NodeId: in.NodeID})
	}
	return out, nil
}

// GatewayBackends are the instances of db in envID a gateway may forward to, in order: the
// proxy instances of a clustered database that has them (they follow the primary), else the
// primary member, else (a single-copy database) its routable instances. MongoDB: every member,
// the agent picks the writable primary itself.
func GatewayBackends(ctx context.Context, os store.OrgStore, db *core.Service, envID string) ([]*agentpb.DatabaseBackend, error) {
	insts, err := os.ServiceInstances(ctx, db.ID, envID)
	if err != nil {
		return nil, err
	}
	var routable []core.Instance
	for _, in := range insts {
		if in.State != core.InstanceHealthy || in.Weight <= 0 || in.NodeID == "" {
			continue
		}
		ap, err := netip.ParseAddrPort(in.BackendAddr)
		if err != nil || ap.Port() == 0 || ap.Addr().IsUnspecified() || ap.Addr().IsMulticast() {
			continue
		}
		routable = append(routable, in)
	}
	sort.SliceStable(routable, func(i, j int) bool {
		if routable[i].NodeID != routable[j].NodeID {
			return routable[i].NodeID < routable[j].NodeID
		}
		return routable[i].BackendAddr < routable[j].BackendAddr
	})
	pick := func(keep func(core.Instance) bool) []*agentpb.DatabaseBackend {
		var out []*agentpb.DatabaseBackend
		for _, in := range routable {
			if keep(in) {
				out = append(out, &agentpb.DatabaseBackend{Addr: in.BackendAddr, NodeId: in.NodeID})
			}
		}
		return out
	}
	if db.Source.DatabaseKind == "mongodb" {
		// MongoDB elects a new primary without the panel: every member is a backend and the
		// agent forwards only to the one reporting itself the writable primary
		// (EnvDatabase.writable_primary_only). The recorded primary goes first.
		ms, err := os.DBMembers(ctx, db.ID, envID)
		if err != nil {
			return nil, err
		}
		recorded := -1
		for _, mb := range ms {
			if mb.Role == core.DBPrimary && !mb.PromotionPending {
				recorded = mb.Ordinal
			}
		}
		first := pick(func(in core.Instance) bool { return in.Member != ProxyMember && in.Member == recorded })
		return append(first, pick(func(in core.Instance) bool { return in.Member != ProxyMember && in.Member != recorded })...), nil
	}
	if !IsCluster(db) {
		return pick(func(core.Instance) bool { return true }), nil
	}
	if UsesProxy(db.Source.DatabaseKind) {
		if out := pick(func(in core.Instance) bool { return in.Member == ProxyMember }); len(out) > 0 {
			return out, nil
		}
	}
	ms, err := os.DBMembers(ctx, db.ID, envID)
	if err != nil {
		return nil, err
	}
	primary := []int{}
	for _, mb := range ms {
		if mb.Role == core.DBPrimary && !mb.PromotionPending {
			primary = append(primary, mb.Ordinal)
		}
	}
	if len(ms) == 0 {
		primary = []int{0} // not yet a cluster: the single copy is member 0
	}
	if len(primary) != 1 {
		return nil, nil // no primary, or two during a switchover: wait rather than risk a replica
	}
	return pick(func(in core.Instance) bool { return in.Member != ProxyMember && slices.Contains(primary, in.Member) }), nil
}

// EnvDatabaseHosts are the hostnames a container in envID maps to its bridge's database
// gateway (RunContainer.database_hosts): those of EnvDatabases, nothing for other environments.
func (m *Manager) EnvDatabaseHosts(ctx context.Context, orgID, envID string) ([]string, error) {
	env, err := m.Store.Org(orgID).Environment(ctx, envID)
	if err != nil {
		return nil, err
	}
	dbs, err := m.EnvDatabases(ctx, orgID, env.ProjectID, env.ID)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(dbs))
	for _, d := range dbs {
		out = append(out, GatewayHost(d.GetServiceId(), d.GetResourceEnvironmentId()))
	}
	return out, nil
}

// EnvPusher re-pushes an environment's config (config.Syncer).
type EnvPusher interface{ EnvChanged(orgID, envID string) }

// PushPreviews re-pushes the gateway entries of the project's pull request previews: a shared
// database got a new backend, was linked, unlinked or changed mode.
func (m *Manager) PushPreviews(ctx context.Context, orgID, projectID string) {
	if m.Push == nil {
		return
	}
	envs, err := activeEnvs(ctx, m.Store.Org(orgID), projectID)
	if err != nil {
		return
	}
	for i := range envs {
		if prPreview(&envs[i]) {
			m.Push.EnvChanged(orgID, envs[i].ID)
		}
	}
}

// BackendsChanged re-pushes the gateways that reach db's copy in env when its entry point
// changed outside a finished deployment (deploy.Hooks.DatabaseBackendsChanged: forwarder mode
// drained its proxies).
func (m *Manager) BackendsChanged(orgID string, svc core.Service, env core.Environment) {
	m.DeploymentFinished(orgID, core.Deployment{}, svc, env, core.DeployLive, "")
}

// DeploymentFinished re-pushes the previews' gateways when a shared database's deployment in
// the scope ends (its backends changed), and the consumers' gateways when an org-shared
// database's production deployment ends, and every environment of the project when a D2
// deployment ends. Wire it into deploy.Hooks.Finished.
func (m *Manager) DeploymentFinished(orgID string, d core.Deployment, svc core.Service, env core.Environment, status core.DeployStatus, msg string) {
	if m.Push == nil || !IsDatabase(&svc) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if svc.Platform == core.PlatformD2 {
		// Workers reach D2 at one backend address (the primary's); a deployment moves it
		// (new published port, switchover, a failover's restart). Without a push every node
		// keeps the old address until the next full sync, a minute of failed queries.
		envs, err := activeEnvs(ctx, m.Store.Org(orgID), svc.ProjectID)
		if err != nil {
			return
		}
		for i := range envs {
			m.Push.EnvChanged(orgID, envs[i].ID)
		}
		return
	}
	if svc.Platform != "" {
		return
	}
	if env.Kind == core.EnvProduction && !env.CapabilityScope {
		if _, err := m.Store.Org(orgID).SharedDatabase(ctx, svc.ID); err == nil {
			m.pushConsumers(ctx, orgID, &svc)
		}
		return
	}
	if !env.CapabilityScope {
		return
	}
	m.PushPreviews(ctx, orgID, svc.ProjectID)
}
