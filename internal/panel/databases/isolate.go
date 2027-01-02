package databases

// LinkExisting and the isolation it provisions (ARCHITECTURE "template databases"): a template
// install may bind one of a project's existing databases instead of creating a new one. The
// bound database is never deleted, never deployed and never shares its own admin credentials
// with the application:
//
//   - postgres: a dedicated database and role, created and dropped through the agent's fixed
//     provision_app_db/deprovision_app_db DatabaseControl operations (internal/agent/dbcontrol),
//     never SQL built here or sent as a string;
//   - redis: a logical database index (1-15; 0 stays the instance's own default connection)
//     none of the instance's other links already uses, with the instance's own shared password
//     (Redis authenticates the connection, not the index);
//   - libsql: not isolated. A libSQL server is one database behind one full-access token, so
//     the application shares the database and its token, exactly what an ordinary link gives.
//     Bind a libSQL database an application owns alone. D2 libSQL is not bindable: its links
//     go through the D2 gateway (PrepareDeploy), not a container host.
//
// Other kinds are rejected (templates.go's catalog validation already refuses them earlier).

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/capabilityscope"
	"github.com/evumi/berth/internal/panel/serviceaddress"
	"github.com/evumi/berth/internal/panel/store"
)

// PostgresIsolator creates and drops the dedicated database and role LinkExisting provisions
// for one application bound to an existing Postgres instance, in one environment (every
// environment the bound database runs in gets its own, since each is a separate container).
type PostgresIsolator interface {
	// Provision creates name as both the database and the role (password), only reachable as
	// itself (REVOKE ALL ... FROM PUBLIC), idempotent if it already exists. A nonempty
	// requiredPoolMode verifies serving proxies before provisioning a template binding.
	Provision(ctx context.Context, db *core.Service, envID, name, password, requiredPoolMode string) error
	// Deprovision drops name (database and role), idempotent if it does not exist. Terminates
	// the role's own connections first; never touches anything else in the instance.
	Deprovision(ctx context.Context, db *core.Service, envID, name string) error
}

// AgentSender dispatches one DatabaseControl command to the node running a container's agent.
// api.DatabaseAgent and cmd/berth-panel's agentSender both already satisfy this (it is the same
// method every other member control command uses, e.g. api.databaseMembers's "status").
type AgentSender interface {
	Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error)
}

// ControlIsolator implements PostgresIsolator with the agent's fixed provision_app_db /
// deprovision_app_db operations, sent to the database's running primary member instance. It
// never builds SQL, a shell string or sends a credential of the instance itself: name and
// password are the application's own new, dedicated role (the agent independently re-validates
// name before using it in any identifier position; see internal/agent/dbcontrol).
type ControlIsolator struct {
	Store  store.Store
	Agents AgentSender
}

func (c *ControlIsolator) Provision(ctx context.Context, db *core.Service, envID, name, password, requiredPoolMode string) error {
	if requiredPoolMode != "" {
		if err := c.checkPoolMode(ctx, db, envID, requiredPoolMode); err != nil {
			return err
		}
	}
	return c.send(ctx, db, envID, "provision_app_db", name, password)
}

func validateRequiredPoolMode(db *core.Service, requiredPoolMode string) error {
	if err := ValidatePoolMode(db.Source.DatabaseKind, requiredPoolMode); err != nil {
		return fmt.Errorf("%s: %w", err, core.ErrInvalid)
	}
	if requiredPoolMode != "" && PostgresPoolMode(db) != requiredPoolMode {
		return &LinkConflictError{Message: fmt.Sprintf("the selected PostgreSQL service must use %s pooling", requiredPoolMode)}
	}
	return nil
}

// A saved setting can precede its deployment. Verify each serving proxy before
// creating an application's isolated database, including shared preview scopes.
func (c *ControlIsolator) checkPoolMode(ctx context.Context, db *core.Service, envID, requiredPoolMode string) error {
	if err := validateRequiredPoolMode(db, requiredPoolMode); err != nil {
		return err
	}
	instances, err := c.Store.Org(db.OrgID).ServiceInstances(ctx, db.ID, envID)
	if err != nil {
		return err
	}
	found := false
	for _, in := range instances {
		if in.Member != ProxyMember || in.State != core.InstanceHealthy || in.Weight <= 0 {
			continue
		}
		found = true
		res, err := c.Agents.Send(ctx, in.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_DatabaseControl{DatabaseControl: &agentpb.DatabaseControl{
			ContainerId: in.ContainerID, InstanceId: in.ID, OrgId: db.OrgID, ServiceId: db.ID, EnvironmentId: envID,
			Kind: "postgres", Op: "proxy_config",
		}}})
		if err != nil {
			return fmt.Errorf("verify PostgreSQL pool mode: %w", err)
		}
		if !res.GetOk() || !ProxyConfigCurrent(db, res.GetDatabaseControl().GetPosition()) {
			return &LinkConflictError{Message: "deploy the PostgreSQL service's selected pool mode before binding"}
		}
	}
	if !found {
		return &LinkConflictError{Message: "PostgreSQL has no serving proxy in this environment; deploy the database before binding"}
	}
	return nil
}

func (c *ControlIsolator) Deprovision(ctx context.Context, db *core.Service, envID, name string) error {
	return c.send(ctx, db, envID, "deprovision_app_db", name, "")
}

func (c *ControlIsolator) send(ctx context.Context, db *core.Service, envID, op, name, password string) error {
	os := c.Store.Org(db.OrgID)
	in, err := MemberInstance(ctx, os, db, envID, core.DBPrimary)
	if err != nil {
		return err
	}
	if in == nil {
		return &LinkConflictError{Message: fmt.Sprintf("database %s has no running primary in environment %s; deploy the database there before binding", db.Name, envID)}
	}
	res, err := c.Agents.Send(ctx, in.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_DatabaseControl{DatabaseControl: &agentpb.DatabaseControl{
		ContainerId: in.ContainerID, InstanceId: in.ID, OrgId: in.OrgID, ServiceId: in.ServiceID, EnvironmentId: in.EnvironmentID,
		Kind: "postgres", Op: op, Target: name, Position: password,
	}}})
	if err != nil {
		return err
	}
	if !res.GetOk() {
		return fmt.Errorf("%s: %s failed", db.Name, op)
	}
	return nil
}

// identifierPattern is every name identifierFor can produce, and the only shape LinkExisting
// (and internal/agent/dbcontrol's own identical, independent check) ever treats as a database
// or role identifier: it is never accepted from a client.
var identifierPattern = regexp.MustCompile(`^t_[a-z0-9_]{1,46}_[a-z0-9]{6}$`)

const identifierAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

// identifierFor derives a safe, unique Postgres database/role name for one application bound to
// a template's database: the template id (already constrained to ^[a-z0-9][a-z0-9-]{0,40}$ by
// templates.idRe) plus a random suffix, so two installs of the same template in the same
// instance never collide. It always matches identifierPattern.
func identifierFor(templateID string) string {
	base := "t_" + strings.ReplaceAll(strings.ToLower(templateID), "-", "_")
	if len(base) > 46 {
		base = base[:46]
	}
	b := make([]byte, 6)
	for i := range b {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(identifierAlphabet))))
		if err != nil {
			panic("databases: crypto/rand failed: " + err.Error())
		}
		b[i] = identifierAlphabet[n.Int64()]
	}
	name := base + "_" + string(b)
	if !identifierPattern.MatchString(name) {
		// Unreachable given templates.idRe, but never hand out a name this package itself would
		// not accept back.
		panic("databases: generated an invalid isolated identifier")
	}
	return name
}

// allocateRedisDB picks the lowest logical database index in [1, 15] none of links already
// uses (0 is reserved for the instance's own default connection; Generate("redis") always sets
// Credentials.Database to "0"). Redis ships with 16 logical databases (0-15) by default; running
// out means the instance already has 15 bound applications, a install-time failure here rather
// than a silent collision at the server.
//
// foreign maps the indexes once given to another project (store.ForeignRedisIndexes) to that
// project; their keys may still be there. project gets a clean index first, then one that was
// its own, and another project's only when the instance has nothing else left.
func allocateRedisDB(links []store.ServiceLink, foreign map[int]string, project string) (int, error) {
	used := map[int]bool{}
	for _, l := range links {
		if l.RedisDB >= 0 {
			used[l.RedisDB] = true
		}
	}
	for _, usable := range []func(owner string, recorded bool) bool{
		func(_ string, recorded bool) bool { return !recorded },
		func(owner string, _ bool) bool { return owner == project },
		func(string, bool) bool { return true },
	} {
		for i := 1; i < 16; i++ {
			if owner, recorded := foreign[i]; !used[i] && usable(owner, recorded) {
				return i, nil
			}
		}
	}
	return 0, &LinkConflictError{Message: "this Redis instance has no free database index left for another application"}
}

// linkExistingHosts is the "where does a bound database's link live" computation LinkExisting,
// PrepareLinkExistingPostgres and CommitLinkExistingPostgres all share: every active
// environment (envs), and where credentials actually live (hosts) - the capability scope plus
// every non-preview environment for a shared preview database, envs unchanged otherwise.
func linkExistingHosts(ctx context.Context, os store.OrgStore, db *core.Service) (envs, hosts []core.Environment, preview *store.PreviewDatabase, shared bool, scope *core.Environment, err error) {
	envs, err = activeEnvs(ctx, os, db.ProjectID)
	if err != nil {
		return nil, nil, nil, false, nil, err
	}
	preview, shared, err = SharedPreview(ctx, os, db)
	if err != nil {
		return nil, nil, nil, false, nil, err
	}
	hosts = envs
	if shared {
		if scope, err = capabilityscope.Preview(ctx, os, db.ProjectID); err != nil {
			return nil, nil, nil, false, nil, err
		}
		hosts = nil
		needsPreview := false
		for _, e := range envs {
			if prPreview(&e) {
				needsPreview = true
			} else {
				hosts = append(hosts, e)
			}
		}
		// The scope exists even in production-only projects. Its database is started
		// lazily for real previews, so an unused scope must not block production binds.
		if needsPreview {
			hosts = append([]core.Environment{*scope}, hosts...)
		}
	}
	return envs, hosts, preview, shared, scope, nil
}

// linkExistingVars writes serviceID's bound-database variables in every active environment
// (envs), given the credential each host in hosts resolved to (creds, keyed by environment id).
// Shared by LinkExisting's redis path and CommitLinkExistingPostgres.
func (m *Manager) linkExistingVars(ctx context.Context, st store.Store, os store.OrgStore, db *core.Service, kind, prefix string, envs []core.Environment, shared bool, scope *core.Environment, preview *store.PreviewDatabase, creds map[string]Credentials, serviceID, by string) error {
	for _, e := range envs {
		var vals map[string]string
		if shared && prPreview(&e) {
			if preview == nil {
				return errors.New("shared preview database has no gateway port")
			}
			vals = PrefixedLinkVariables(kind, prefix, GatewayHost(db.ID, scope.ID), preview.GatewayPort, creds[scope.ID])
		} else {
			host, err := serviceaddress.Hostname(ctx, os, st.System(), db.ID, &e)
			if err != nil {
				return err
			}
			vals = PrefixedLinkVariables(kind, prefix, host, kinds[kind].Port, creds[e.ID])
		}
		if err := m.setVars(ctx, os, &e, serviceID, vals, by); err != nil {
			return err
		}
	}
	return nil
}

// Bindable reports whether a template may bind an existing database of kind instead of creating
// one (Database.Bind "existing" or "either").
func Bindable(kind string) bool { return kind == "postgres" || kind == "redis" || kind == "libsql" }

// LinkExisting binds serviceID to databaseID, a database the caller selected (never one this
// call creates): postgres gets a dedicated database and role (never the instance's own admin
// credentials); redis gets an allocated database index with the instance's own shared password;
// libsql shares the whole database and its token.
// templateID names the Postgres identifier (identifierFor); prefix is the template's env_prefix
// for this database (ARCHITECTURE "template databases"). The caller (templates.Installer) has
// already checked that databaseID is a database of the right kind in the same org and project;
// this re-checks kind support and ownership itself too (defense in depth, and so a direct,
// non-template caller gets the same guarantees).
//
// This is a convenience for a caller that is not itself splitting its own write transaction
// around the bind: redis makes no agent call, so it stays entirely inline, but postgres is
// just PrepareLinkExistingPostgres + CommitLinkExistingPostgres + (on failure)
// RollbackLinkExistingPostgres, run back to back. templates.Installer.Install calls those three
// directly instead, with the Prepare step (the slow one: an agent round trip, up to ~45s per
// environment, through Isolator.Provision) run before its own write transaction even starts -
// see that file for why.
func (m *Manager) LinkExisting(ctx context.Context, st store.Store, orgID, databaseID, serviceID, templateID, prefix, by string) error {
	os := st.Org(orgID)
	db, err := os.Service(ctx, databaseID)
	if err != nil {
		return err
	}
	if !IsDatabase(db) {
		return ErrNotDatabase
	}
	kind := db.Source.DatabaseKind
	if !Bindable(kind) {
		return fmt.Errorf("binding an existing %s database is not supported: %w", kind, core.ErrInvalid)
	}
	if db.Platform == core.PlatformD2 {
		return fmt.Errorf("binding an existing D2 database is not supported: %w", core.ErrInvalid)
	}
	if kind == "postgres" {
		p, err := m.PrepareLinkExistingPostgres(ctx, st, orgID, databaseID, templateID, "")
		if err != nil {
			return err
		}
		if err := m.CommitLinkExistingPostgres(ctx, st, orgID, p, serviceID, prefix, by); err != nil {
			m.RollbackLinkExistingPostgres(ctx, st, orgID, p, by)
			return err
		}
		return nil
	}
	t, err := os.Service(ctx, serviceID)
	if err != nil {
		return err
	}
	if t.ProjectID != db.ProjectID {
		return fmt.Errorf("service %s: %w", serviceID, core.ErrNotFound)
	}
	if IsDatabase(t) {
		return fmt.Errorf("%s is a database; link applications to databases: %w", t.Name, core.ErrInvalid)
	}
	if err := checkLinkConflict(ctx, os, t, db, false); err != nil {
		return err
	}
	link := &store.ServiceLink{DatabaseID: db.ID, ServiceID: t.ID, CreatedAt: m.now(), EnvPrefix: prefix, RedisDB: -1}
	envs, hosts, preview, shared, scope, err := linkExistingHosts(ctx, os, db)
	if err != nil {
		return err
	}
	existing, err := os.ServiceLinks(ctx, db.ID)
	if err != nil {
		return err
	}
	if kind == "redis" {
		foreign, err := os.ForeignRedisIndexes(ctx, db.ID)
		if err != nil {
			return err
		}
		if link.RedisDB, err = allocateRedisDB(existing, foreign, t.ProjectID); err != nil {
			return err
		}
	}
	if added, err := os.AddServiceLink(ctx, link); err != nil {
		return err
	} else if !added {
		// The kept row has its own Redis index: variables for this one would point elsewhere.
		return fmt.Errorf("%s is already linked to %s: %w", t.Name, db.Name, core.ErrConflict)
	}
	creds := map[string]Credentials{}
	for _, e := range hosts {
		base, err := m.ensureCredentials(ctx, os, db, &e)
		if err != nil {
			return err
		}
		if kind == "redis" {
			base = Credentials{User: base.User, Password: base.Password, Database: strconv.Itoa(link.RedisDB)}
		}
		creds[e.ID] = base
	}
	return m.linkExistingVars(ctx, st, os, db, kind, prefix, envs, shared, scope, preview, creds, t.ID, by)
}

// PreparedPostgresLink is the agent-contacted half of binding an existing Postgres database:
// its own dedicated database and role, already created and reachable, before anything is
// written to the store. Produced by PrepareLinkExistingPostgres; consumed by
// CommitLinkExistingPostgres inside the caller's write transaction, or discarded via
// RollbackLinkExistingPostgres if that transaction then fails.
type PreparedPostgresLink struct {
	db       *core.Service
	name     string
	password string
	envIDs   []string // environments Provision succeeded on, in order (for Rollback)
}

// rollbackTimeout bounds undoing a failed bind, which outlives the request that asked for it.
const rollbackTimeout = 2 * time.Minute

// PrepareLinkExistingPostgres validates databaseID (a Postgres database owned by orgID) and
// provisions its dedicated, isolated database/role on every environment the binding will need
// it in. This is the slow half of binding an existing Postgres database: Isolator.Provision is
// an agent round trip, up to ~45s per environment. Running it here, before any store write
// transaction, instead of inside one (the previous behavior) keeps the single sqlite writer
// free for that whole duration. st need not be, and for templates.Installer.Install's own
// multi-step transaction must not be, inside a transaction already. requiredPoolMode is
// the template requirement; empty accepts either mode without checking proxy configuration.
func (m *Manager) PrepareLinkExistingPostgres(ctx context.Context, st store.Store, orgID, databaseID, templateID, requiredPoolMode string) (*PreparedPostgresLink, error) {
	if m.Isolator == nil {
		return nil, fmt.Errorf("this panel cannot isolate a bound Postgres database: %w", ErrUnavailable)
	}
	os := st.Org(orgID)
	db, err := os.Service(ctx, databaseID)
	if err != nil {
		return nil, err
	}
	if !IsDatabase(db) || db.Source.DatabaseKind != "postgres" {
		return nil, fmt.Errorf("binding an existing %s database is not supported: %w", db.Source.DatabaseKind, core.ErrInvalid)
	}
	if err := validateRequiredPoolMode(db, requiredPoolMode); err != nil {
		return nil, err
	}
	_, hosts, _, _, _, err := linkExistingHosts(ctx, os, db)
	if err != nil {
		return nil, err
	}
	p := &PreparedPostgresLink{db: db, name: identifierFor(templateID), password: Password(32)}
	for _, e := range hosts {
		if err := m.Isolator.Provision(ctx, db, e.ID, p.name, p.password, requiredPoolMode); err != nil {
			// Undo whatever succeeded before this host failed, then report the failure - never
			// leave a partially provisioned link for the caller to discover was ever attempted.
			// The failed host is undone too: a lost answer or a timeout may have left its
			// database and role behind. After a conflict nothing was sent to it.
			var conflict *LinkConflictError
			if !errors.As(err, &conflict) {
				p.envIDs = append(p.envIDs, e.ID)
			}
			rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
			defer cancel()
			m.RollbackLinkExistingPostgres(rbCtx, st, orgID, p, "")
			return nil, err
		}
		p.envIDs = append(p.envIDs, e.ID)
	}
	return p, nil
}

// CommitLinkExistingPostgres writes serviceID's ServiceLink and bound-database variables for a
// Postgres bind whose provisioning (PrepareLinkExistingPostgres) already succeeded. Every write
// here is ordinary store I/O - no agent call - so it is safe to run inside a write transaction.
func (m *Manager) CommitLinkExistingPostgres(ctx context.Context, st store.Store, orgID string, p *PreparedPostgresLink, serviceID, prefix, by string) error {
	os := st.Org(orgID)
	t, err := os.Service(ctx, serviceID)
	if err != nil {
		return err
	}
	if t.ProjectID != p.db.ProjectID {
		return fmt.Errorf("service %s: %w", serviceID, core.ErrNotFound)
	}
	if IsDatabase(t) {
		return fmt.Errorf("%s is a database; link applications to databases: %w", t.Name, core.ErrInvalid)
	}
	if err := checkLinkConflict(ctx, os, t, p.db, false); err != nil {
		return err
	}
	link := &store.ServiceLink{DatabaseID: p.db.ID, ServiceID: t.ID, CreatedAt: m.now(), EnvPrefix: prefix, RedisDB: -1, IsolatedDB: p.name}
	envs, hosts, preview, shared, scope, err := linkExistingHosts(ctx, os, p.db)
	if err != nil {
		return err
	}
	if added, err := os.AddServiceLink(ctx, link); err != nil {
		return err
	} else if !added {
		// The kept row names its own database: the caller's rollback drops the one prepared here.
		return fmt.Errorf("%s is already linked to %s: %w", t.Name, p.db.Name, core.ErrConflict)
	}
	creds := map[string]Credentials{}
	for _, e := range hosts {
		creds[e.ID] = Credentials{User: p.name, Password: p.password, Database: p.name}
	}
	return m.linkExistingVars(ctx, st, os, p.db, "postgres", prefix, envs, shared, scope, preview, creds, t.ID, by)
}

// RollbackLinkExistingPostgres deprovisions everything PrepareLinkExistingPostgres (or a later
// failed CommitLinkExistingPostgres) actually provisioned. Best effort: a failure to
// deprovision is logged and recorded as an audit event rather than returned - the caller
// already has the real error (why the bind failed) to report, and an orphaned isolated database
// is a cleanup problem, not a reason to mask that error. by may be "" (e.g. called from inside
// PrepareLinkExistingPostgres itself, before an actor is known to have done anything yet).
func (m *Manager) RollbackLinkExistingPostgres(ctx context.Context, st store.Store, orgID string, p *PreparedPostgresLink, by string) {
	if p == nil {
		return
	}
	for _, envID := range p.envIDs {
		if err := m.Isolator.Deprovision(ctx, p.db, envID, p.name); err != nil {
			m.log().Error("roll back an orphaned isolated Postgres database after a failed bind",
				"db", p.db.ID, "environment", envID, "name", p.name, "err", err)
			if aerr := audit.Record(ctx, st.Org(orgID), by, "databases.link_rollback_failed", audit.Target("service", p.db.ID),
				map[string]any{"environment_id": envID}); aerr != nil {
				m.log().Error("record the rollback failure", "db", p.db.ID, "environment", envID, "err", aerr)
			}
		}
	}
}
