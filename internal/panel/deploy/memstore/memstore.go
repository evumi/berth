// Package memstore is an in-memory store.Store for orchestrator tests. It follows the same
// org-scoping rules as the real store (IDs of other orgs are core.ErrNotFound) but has no
// transactions: Tx simply runs fn against the same store.
package memstore

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

const buildLogCap = 1 << 20

type acmeToken struct {
	keyAuth string
	expires time.Time
}

// Store is safe for concurrent use.
type Store struct {
	dbImports         map[string]*store.DatabaseImport // database import history (dbimport.go)
	pitrT             *pitrTables                      // point-in-time recovery (pitr.go)
	githubTasks       map[string]*store.GitHubTask
	githubDeployments map[string]*store.GitHubDeployment
	mu                sync.Mutex

	invitations        map[string]*core.Invitation
	passwordResets     map[string]passwordReset
	users              map[string]*core.User
	sessions           map[string]sessionRow
	orgs               map[string]*core.Org
	members            map[string]map[string]core.Membership // org -> user -> m
	projectMembers     map[[3]string]core.ProjectMembership  // org, project, user
	chatIdentities     map[string]*store.ChatIdentity
	chatPairings       map[string]*store.ChatIdentityPairing
	orgKeys            map[string]*core.OrgKey
	joinTokens         map[string]*core.JoinToken // by hex hash
	nodes              map[string]*core.Node
	certs              map[string]*core.Certificate
	geoSettings        map[string]core.ServiceGeoRouting
	edgeCache          map[string]core.ServiceEdgeCache
	wafSettings        map[string]core.WAFSettings
	wafUpdate          sync.Mutex // serialises UpdateWAFSettings (mu is taken inside it)
	wafEvents          []core.WAFEvent
	wafDetections      map[string]core.WAFDetection // by ID
	wafEventKeys       []store.WAFEventKey          // oldest first
	wafGatewayKeys     []store.WAFGatewayKey        // oldest first
	wafIPBlocks        []core.WAFIPBlock            // oldest first
	scriptVersions     map[string]core.ScriptVersion
	scriptBindings     map[string]core.ScriptBinding
	scriptDecisions    map[string]core.ScriptDecision
	scriptWebhooks     map[string]core.ScriptWebhook
	scriptDeliveries   map[string]scriptDelivery
	settings           map[string][]byte
	acme               map[string]acmeToken
	analytics          analyticsTables
	metrics            []store.MetricPoint
	httpMetrics        map[string][]store.HTTPMetric
	edgeTraffic        map[edgeTrafficKey]core.EdgeTrafficBucket
	browserChecks      map[browserCheckKey]int64
	edgeRedirects      map[string][]core.EdgeRedirect // orgID -> redirects
	nodeMetrics        []store.NodeMetricPoint
	nodeDisconnects    []store.NodeDisconnect
	edgeLogs           map[string][]memoryEdgeLog
	edgeCursors        map[string]edgeCursor
	edgeLogSeq         int64
	installs           map[string]*core.GitHubInstallation
	projects           map[string]*core.Project
	envs               map[string]*core.Environment
	services           map[string]*core.Service
	variables          map[string]*core.Variable
	serviceFiles       map[string]*core.ServiceFile
	orgVariables       map[string]*core.OrgVariable
	domains            map[string]*core.Domain
	dnsRecords         []store.OwnedDNSRecord // see dns_records.go
	deployments        map[string]*core.Deployment
	events             map[string][]core.DeployEvent
	buildLogs          map[string][]byte
	instances          map[string]*core.Instance
	audit              []core.AuditEntry
	data               *dataTables                         // P2 tables (data.go), created on first use
	external           map[string]*store.ExternalAccess    // service id -> row (external.go)
	holds              map[string]*store.ExternalHold      // instance id -> external port hold (external.go)
	ingress            map[string][]string                 // service id -> multi-ingress nodes in preference order (external.go)
	publicPorts        map[string][]core.ServicePublicPort // service id -> rows (public_ports.go)
	publicPortHolds    map[string][]core.PublicPortHold    // instance id -> holds (public_ports.go)
	dbKeys             map[string]*store.DatabaseKey       // service|env -> row (dbkeys.go), created on first use
	p1                 p1Tables                            // GitHub + previews (previews.go)
	git                gitTables                           // GitLab and Gitea connections (git.go)
	shares             map[string]*core.ShareLink          // preview protection (sharelinks.go), created on first use
	volumeNodes        map[string]string                   // org|service|env -> node (pins.go), created on first use
	volumeGens         map[string]int                      // org|service|env -> generation (pins.go), created on first use
	volumeMaxGens      map[string]int                      // org|service|env -> monotonic max generation (pins.go), created on first use
	migrations         []core.ServiceMigration             // servicemigrations.go
	dbMembers          map[string][]core.DBMember          // service|env -> members by ordinal (pins.go)
	cfg                configTables                        // project config (config.go)
	flags              flagTables                          // project & platform feature flags (flags.go)
	removals           map[string]core.Removal             // durable cleanup queue (teardown.go), created on first use
	caps               capTables                           // project capabilities and Valkey (capabilities.go)
	qs                 *queueTables                        // queue definitions and environment secrets (queues.go)
	cron               cronTables                          // cron (cron.go)
	scale              scaleTables                         // autoscale events, release policies, approvals (scale.go)
	alerts             alertTables                         // alert rules, incidents, uptime monitors (alerts.go)
	platformHTTPS      *store.HTTPSConfig
	orgHTTPS           map[string]*store.HTTPSConfig  // org id -> config (https.go)
	projectHTTPS       map[string]*store.HTTPSConfig  // project id -> config (https.go)
	apiTokens          map[string]*store.APIToken     // project API tokens (apitokens.go), created on first use
	machineTokens      map[string]*store.MachineToken // CI machine tokens (ci.go), created on first use
	deployHooks        map[string]*store.DeployHook   // service deploy hooks (ci.go), created on first use
	deployTrusts       map[string]*store.DeployTrust  // GitHub deploy trusts (ci.go), created on first use
	deployGrants       map[string]*store.DeployGrant  // grants of those trusts (ci.go), created on first use
	statusPages        *statusPageTables              // public status pages & daily rollups (statuspage.go)
	objectStorage      map[string]*store.ProjectObjectStorage
	workerDrafts       map[string]*store.WorkerDocument
	workerVersions     map[string]*store.WorkerDocument
	remoteBuilds       map[string]*core.RemoteBuild  // GitHub Actions builds (remotebuilds.go), created on first use
	buildTokens        map[string]time.Time          // OIDC jti -> expiry
	regCreds           map[string]*regCred           // registry credentials
	rl                 *runtimeLogTables             // runtime logs and log drains (runtimelogs.go), created on first use
	otelDests          map[string]*otelDestRow       // OTel export destinations (otel.go), created on first use
	otelSentryKeys     map[int64]*core.OTelSentryKey // Sentry DSN keys by project_num (otel.go)
	staticBundles      map[string]*core.StaticBundle
	staticExpiredAt    map[string]time.Time
	staticStorage      map[string]*core.StaticStorageConfig
	sandboxes          map[string]*core.Sandbox
	sandboxSnapshots   map[string]*core.SandboxSnapshot
	sandboxTemplates   map[string]*core.CustomSandboxTemplate
	sandboxUsageSlices map[string]*core.SandboxUsageSlice // key: sandbox_id + "|" + unixnano
	sandboxRevokedJTIs map[string]time.Time               // jti -> expires_at
	machines           *machineTables                     // cloud compute & GH runners (machines_ghrunner.go)

	// StatusHook, when set, is called after every successful deployment status change (tests use
	// it to inject cancellations at precise points). It runs without the lock held.
	StatusHook func(id string, to core.DeployStatus)
}

type sessionRow struct {
	userID  string
	expires time.Time
}

// New returns an empty store.
func New() *Store {
	return &Store{
		users: map[string]*core.User{}, sessions: map[string]sessionRow{}, orgs: map[string]*core.Org{},
		members: map[string]map[string]core.Membership{}, orgKeys: map[string]*core.OrgKey{},
		joinTokens: map[string]*core.JoinToken{}, nodes: map[string]*core.Node{},
		certs: map[string]*core.Certificate{}, acme: map[string]acmeToken{},
		installs: map[string]*core.GitHubInstallation{}, projects: map[string]*core.Project{},
		envs: map[string]*core.Environment{}, services: map[string]*core.Service{},
		variables: map[string]*core.Variable{}, serviceFiles: map[string]*core.ServiceFile{}, orgVariables: map[string]*core.OrgVariable{}, domains: map[string]*core.Domain{},
		deployments: map[string]*core.Deployment{}, events: map[string][]core.DeployEvent{},
		buildLogs: map[string][]byte{}, instances: map[string]*core.Instance{},
		orgHTTPS: map[string]*store.HTTPSConfig{}, projectHTTPS: map[string]*store.HTTPSConfig{},
		analytics: newAnalyticsTables(), staticExpiredAt: map[string]time.Time{},
	}
}

var _ store.Store = (*Store)(nil)

func (s *Store) Org(orgID string) store.OrgStore                          { return &orgStore{s: s, org: orgID} }
func (s *Store) System() store.SystemStore                                { return (*system)(s) }
func (s *Store) Tx(ctx context.Context, fn func(store.Store) error) error { return fn(s) }
func (s *Store) Close() error                                             { return nil }

func cp[T any](v *T) *T { c := *v; return &c }

// cpService copies a service with its own deployment region list, read as [] for Auto (as
// sqlite stores and returns it).
func cpService(sv *core.Service) *core.Service {
	c := *sv
	c.DeploymentRegions = append([]string{}, sv.DeploymentRegions...)
	if sv.Autoscale != nil {
		c.Autoscale = cp(sv.Autoscale)
	}
	if sv.ScaleToZero != nil {
		c.ScaleToZero = cp(sv.ScaleToZero)
	}
	if sv.Static != nil {
		sc := *sv.Static
		sc.BuildCommand = append([]string(nil), sv.Static.BuildCommand...)
		sc.Redirects = append([]core.StaticRedirect(nil), sv.Static.Redirects...)
		sc.Headers = append([]core.StaticHeader(nil), sv.Static.Headers...)
		c.Static = &sc
	}
	return &c
}

// view copies a stored deployment for a caller. AwaitingApproval is derived (as sqlite does in
// scanDeployment): a held deployment that moved on is no longer awaiting.
func view(d *core.Deployment) core.Deployment {
	c := *d
	c.AwaitingApproval = !d.AwaitingSince.IsZero() && d.Status == core.DeployQueued
	return c
}

func notFound(kind, id string) error { return fmt.Errorf("%s %s: %w", kind, id, core.ErrNotFound) }

// ---------- system ----------

type system Store

func (y *system) st() *Store { return (*Store)(y) }

func (y *system) CreateUser(ctx context.Context, u *core.User) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.users {
		if x.Email == u.Email {
			return core.ErrConflict
		}
	}
	s.users[u.ID] = cp(u)
	return nil
}

func (y *system) UserByID(ctx context.Context, id string) (*core.User, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	if u, ok := s.users[id]; ok {
		return cp(u), nil
	}
	return nil, notFound("user", id)
}

func (y *system) UserByEmail(ctx context.Context, email string) (*core.User, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, u := range s.users {
		if u.Email == email {
			return cp(u), nil
		}
	}
	return nil, notFound("user", email)
}

func (y *system) CountUsers(ctx context.Context) (int, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.users), nil
}

func (y *system) FirstOrgID(ctx context.Context) (string, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var first *core.Org
	for _, o := range s.orgs {
		if first == nil || o.CreatedAt.Before(first.CreatedAt) {
			first = o
		}
	}
	if first == nil {
		return "", notFound("org", "")
	}
	return first.ID, nil
}

// ListOrgs returns every organization, sorted by name then id (T7: the platform admin UI's
// organization picker, GET /platform/orgs).
func (y *system) ListOrgs(ctx context.Context) ([]core.Org, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]core.Org, 0, len(s.orgs))
	for _, o := range s.orgs {
		out = append(out, *cp(o))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (y *system) CreateSession(ctx context.Context, h []byte, userID string, exp time.Time) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[string(h)] = sessionRow{userID, exp}
	return nil
}

func (y *system) SessionUser(ctx context.Context, h []byte, now time.Time) (*core.User, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.sessions[string(h)]
	if !ok || now.After(r.expires) {
		return nil, core.ErrUnauthorized
	}
	u, ok := s.users[r.userID]
	if !ok {
		return nil, core.ErrUnauthorized
	}
	return cp(u), nil
}

func (y *system) DeleteSession(ctx context.Context, h []byte) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, string(h))
	return nil
}

func (y *system) DeleteExpiredSessions(ctx context.Context, now time.Time) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, r := range s.sessions {
		if !r.expires.After(now) {
			delete(s.sessions, k)
		}
	}
	return nil
}

func (y *system) CreateOrg(ctx context.Context, o *core.Org, ownerID string, key *core.OrgKey) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.orgs[o.ID]; ok {
		return core.ErrConflict
	}
	s.orgs[o.ID] = cp(o)
	s.members[o.ID] = map[string]core.Membership{ownerID: {OrgID: o.ID, UserID: ownerID, Role: core.RoleOwner, AccessScope: core.ScopeAllProjects, CreatedAt: time.Now()}}
	if key != nil {
		s.orgKeys[o.ID] = cp(key)
	}
	return nil
}

func (y *system) OrgsForUser(ctx context.Context, userID string) ([]core.Org, []core.Membership, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var orgs []core.Org
	var ms []core.Membership
	for id, m := range s.members {
		if mm, ok := m[userID]; ok {
			mm.Role = core.NormalizeRole(mm.Role)
			mm.AccessScope = core.NormalizeAccessScope(mm.AccessScope)
			orgs = append(orgs, *s.orgs[id])
			ms = append(ms, mm)
		}
	}
	return orgs, ms, nil
}

func (y *system) Membership(ctx context.Context, orgID, userID string) (*core.Membership, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	if m, ok := s.members[orgID][userID]; ok {
		m.Role = core.NormalizeRole(m.Role)
		m.AccessScope = core.NormalizeAccessScope(m.AccessScope)
		return &m, nil
	}
	return nil, notFound("membership", userID)
}

func (y *system) OrgKey(ctx context.Context, orgID string) (*core.OrgKey, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	if k, ok := s.orgKeys[orgID]; ok {
		return cp(k), nil
	}
	return nil, notFound("org key", orgID)
}

func (y *system) CreateJoinToken(ctx context.Context, t *core.JoinToken) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.joinTokens[fmt.Sprintf("%x", t.TokenHash)] = cp(t)
	return nil
}

func (y *system) UseJoinToken(ctx context.Context, h []byte, now time.Time) (*core.JoinToken, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.joinTokens[fmt.Sprintf("%x", h)]
	if !ok || !t.UsedAt.IsZero() || now.After(t.ExpiresAt) {
		return nil, fmt.Errorf("join token: %w", core.ErrUnauthorized)
	}
	t.UsedAt = now
	return cp(t), nil
}

func (y *system) UpsertNode(ctx context.Context, n *core.Node) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	c := cp(n)
	if cur, ok := s.nodes[n.ID]; ok {
		c.Region = cur.Region
		c.IngressPhase, c.IngressError, c.IngressBackends = cur.IngressPhase, cur.IngressError, cur.IngressBackends
		c.PublicAddress, c.Builder, c.Cordoned = cur.PublicAddress, cur.Builder, cur.Cordoned // admin-owned, as in sqlite
	}
	s.nodes[n.ID] = c
	return nil
}

func (y *system) UpdateNodeIfSerial(ctx context.Context, n *core.Node, serial string) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.nodes[n.ID]
	if !ok {
		return notFound("node", n.ID)
	}
	if cur.CertSerial != serial {
		return fmt.Errorf("node %s: certificate changed: %w", n.ID, core.ErrConflict)
	}
	c := cp(n)
	c.Region = cur.Region
	c.IngressPhase, c.IngressError, c.IngressBackends = cur.IngressPhase, cur.IngressError, cur.IngressBackends
	c.Ingress = cur.Ingress
	c.CreatedAt, c.PublicAddress = cur.CreatedAt, cur.PublicAddress
	c.Worker, c.Builder, c.Cordoned = cur.Worker, cur.Builder, cur.Cordoned
	s.nodes[n.ID] = c
	return nil
}

func (y *system) Node(ctx context.Context, id string) (*core.Node, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	if n, ok := s.nodes[id]; ok {
		return cp(n), nil
	}
	return nil, notFound("node", id)
}

func (y *system) ListNodes(ctx context.Context) ([]core.Node, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]core.Node, 0, len(s.nodes))
	for _, n := range s.nodes {
		out = append(out, *n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (y *system) SetNodeStatus(ctx context.Context, id string, st core.NodeStatus, seen time.Time) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.nodes[id]
	if !ok {
		return notFound("node", id)
	}
	n.Status, n.LastSeen = st, seen
	return nil
}

func (y *system) SetNodePublicAddress(ctx context.Context, id, addr string) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.nodes[id]
	if !ok {
		return notFound("node", id)
	}
	n.PublicAddress = addr
	return nil
}

func (y *system) SetNodeScheduling(ctx context.Context, id string, sc store.NodeScheduling) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.nodes[id]
	if !ok {
		return notFound("node", id)
	}
	n.Worker, n.Builder, n.Cordoned = sc.Worker, sc.Builder, sc.Cordoned
	return nil
}

// SetNodeOffline stores the admin's out-of-service state of a node.
func (y *system) SetNodeDatabaseIngress(ctx context.Context, id string, on bool) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.nodes[id]
	if !ok {
		return notFound("node", id)
	}
	n.DatabaseIngress = on
	return nil
}

func (y *system) SetNodeOffline(ctx context.Context, id string, state core.NodeOfflineState, errMsg string, at *time.Time) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.nodes[id]
	if !ok {
		return notFound("node", id)
	}
	n.OfflineState, n.OfflineError = state, errMsg
	if at == nil {
		n.OfflineAt = nil
	} else {
		t := *at
		n.OfflineAt = &t
	}
	return nil
}

// DeleteNode removes a node row.
func (y *system) DeleteNode(ctx context.Context, id string) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.nodes, id)
	delete(s.edgeLogs, id)
	delete(s.edgeCursors, id)
	s.nodeMetrics = slices.DeleteFunc(s.nodeMetrics, func(p store.NodeMetricPoint) bool { return p.NodeID == id })
	s.nodeDisconnects = slices.DeleteFunc(s.nodeDisconnects, func(d store.NodeDisconnect) bool { return d.NodeID == id })
	for k, r := range s.removals {
		if r.NodeID == id {
			delete(s.removals, k)
		}
	}
	for _, a := range s.externalRows() {
		if a.NodeID == id {
			a.NodeID = "" // unpinned, as in sqlite
		}
	}
	for svc, ns := range s.ingress {
		s.ingress[svc] = slices.DeleteFunc(slices.Clone(ns), func(n string) bool { return n == id })
	}
	for svc, ps := range s.publicPorts {
		for i := range ps {
			if ps[i].ListenerNodeID == id {
				ps[i].ListenerNodeID = ""
			}
		}
		s.publicPorts[svc] = ps
	}
	// Mirror sqlite's clearGeoDefaultNode: a stale default_node 404s the next platform save.
	if b, ok := s.settings["geo_routing"]; ok {
		var p core.GeoPlatform
		if json.Unmarshal(b, &p) == nil && p.DefaultNode == id {
			p.DefaultNode = ""
			if nb, err := json.Marshal(p); err == nil {
				s.settings["geo_routing"] = nb
			}
		}
	}
	return nil
}

func (y *system) UpsertCertificate(ctx context.Context, c *core.Certificate) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	c2 := cp(c)
	c2.Domains = append([]string(nil), c.Domains...)
	s.certs[c.ID] = c2
	return nil
}

func (y *system) Certificates(ctx context.Context) ([]core.Certificate, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]core.Certificate, 0, len(s.certs))
	for _, c := range s.certs {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (y *system) CertificatesMeta(ctx context.Context) ([]core.Certificate, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]core.Certificate, 0, len(s.certs))
	for _, c := range s.certs {
		v := *c
		v.KeyCipher = nil
		v.KeyNonce = nil
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (y *system) UserProjectMembershipsAll(ctx context.Context, userID string) ([]core.ProjectMembership, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []core.ProjectMembership{}
	for k, pm := range s.projectMembers {
		if k[2] == userID {
			if p, ok := s.projects[k[1]]; !ok || p.OrgID != k[0] {
				continue
			}
			pm.Role = core.NormalizeRole(pm.Role)
			out = append(out, pm)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].OrgID != out[j].OrgID {
			return out[i].OrgID < out[j].OrgID
		}
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ProjectID < out[j].ProjectID
	})
	return out, nil
}

func (y *system) SystemSetting(ctx context.Context, key string) ([]byte, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.settings[key]
	if !ok {
		return nil, core.ErrNotFound
	}
	return append([]byte(nil), v...), nil
}

func (y *system) PutSystemSetting(ctx context.Context, key string, value []byte) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.settings == nil {
		s.settings = map[string][]byte{}
	}
	s.settings[key] = append([]byte(nil), value...)
	return nil
}

func (y *system) DeleteSystemSetting(ctx context.Context, key string) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.settings, key)
	return nil
}

func (y *system) PutACMEToken(ctx context.Context, token, keyAuth string, exp time.Time) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.acme[token] = acmeToken{keyAuth, exp}
	return nil
}

func (y *system) ACMEToken(ctx context.Context, token string, now time.Time) (string, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.acme[token]
	if !ok || now.After(t.expires) {
		return "", notFound("acme token", token)
	}
	return t.keyAuth, nil
}

func (y *system) QueuedDeployments(ctx context.Context, limit int) ([][2]string, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var ds []*core.Deployment
	for _, d := range s.deployments {
		if d.Status == core.DeployQueued && d.AwaitingSince.IsZero() {
			ds = append(ds, d)
		}
	}
	sort.Slice(ds, func(i, j int) bool { return ds[i].CreatedAt.Before(ds[j].CreatedAt) })
	var out [][2]string
	for _, d := range ds {
		if limit > 0 && len(out) >= limit {
			break
		}
		out = append(out, [2]string{d.OrgID, d.ID})
	}
	return out, nil
}

func (y *system) ActiveDeployments(ctx context.Context) ([][2]string, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out [][2]string
	for _, d := range s.deployments {
		switch d.Status {
		case core.DeployDispatching, core.DeployWaitingRunner, core.DeployArtifactReady, core.DeployBuilding, core.DeployStaging, core.DeployStarting, core.DeployHealthy, core.DeploySwitching:
			out = append(out, [2]string{d.OrgID, d.ID})
		}
	}
	return out, nil
}

// active mirrors the SQLite store: "live" means starting, healthy or draining.
func active(i *core.Instance) bool {
	return i.State == core.InstanceStarting || i.State == core.InstanceHealthy || i.State == core.InstanceDraining
}

// AllLiveInstances returns every active instance, whatever its deployment's status.
func (y *system) AllLiveInstances(ctx context.Context) ([]core.Instance, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []core.Instance
	for _, i := range s.instances {
		if active(i) {
			out = append(out, *i)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, nil
}

func (y *system) AllDomains(ctx context.Context) ([]core.Domain, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []core.Domain
	for _, d := range s.domains {
		out = append(out, *d)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, nil
}

func (y *system) PutMetrics(ctx context.Context, pts []store.MetricPoint) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.metrics = append(s.metrics, pts...)
	return nil
}

func (y *system) PruneMetrics(ctx context.Context, before time.Time) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.metrics[:0]
	for _, p := range s.metrics {
		if !p.At.Before(before) {
			kept = append(kept, p)
		}
	}
	s.metrics = kept
	s.nodeMetrics = slices.DeleteFunc(s.nodeMetrics, func(p store.NodeMetricPoint) bool { return p.At.Before(before) })
	for org, ps := range s.httpMetrics {
		s.httpMetrics[org] = slices.DeleteFunc(ps, func(p store.HTTPMetric) bool { return p.At.Before(before) })
	}
	return nil
}

func (y *system) PutNodeMetrics(ctx context.Context, pts []store.NodeMetricPoint) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	type key struct {
		node string
		at   int64
	}
	put := make(map[key]bool, len(pts))
	for _, p := range pts {
		put[key{p.NodeID, p.At.UnixNano()}] = true
	}
	s.nodeMetrics = slices.DeleteFunc(s.nodeMetrics, func(q store.NodeMetricPoint) bool { return put[key{q.NodeID, q.At.UnixNano()}] })
	for _, p := range pts {
		if s.nodes[p.NodeID] != nil { // dropped for a node deleted since
			s.nodeMetrics = append(s.nodeMetrics, p)
		}
	}
	return nil
}

func (y *system) NodeMetrics(ctx context.Context, nodeID string, since time.Time) ([]store.NodeMetricPoint, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.NodeMetricPoint
	for _, p := range s.nodeMetrics {
		if p.NodeID == nodeID && !p.At.Before(since) {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].At.Before(out[b].At) })
	return out, nil
}

func (y *system) LatestNodeMetrics(ctx context.Context, since time.Time) (map[string]store.NodeMetricPoint, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]store.NodeMetricPoint{}
	for _, p := range s.nodeMetrics {
		if q, ok := out[p.NodeID]; !p.At.Before(since) && (!ok || p.At.After(q.At)) {
			out[p.NodeID] = p
		}
	}
	return out, nil
}

func (y *system) InstallationByGitHubID(ctx context.Context, id int64) (*core.GitHubInstallation, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, i := range s.installs {
		if i.InstallationID == id {
			return cp(i), nil
		}
	}
	return nil, notFound("installation", fmt.Sprint(id))
}

// AllMetrics returns every stored metric point (test helper).
func (s *Store) AllMetrics() []store.MetricPoint {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]store.MetricPoint(nil), s.metrics...)
}

// ---------- org ----------

type orgStore struct {
	s   *Store
	org string
}

func (o *orgStore) OrgID() string { return o.org }

func (o *orgStore) lock() func() { o.s.mu.Lock(); return o.s.mu.Unlock }

func (o *orgStore) Get(ctx context.Context) (*core.Org, error) {
	defer o.lock()()
	if x, ok := o.s.orgs[o.org]; ok {
		return cp(x), nil
	}
	return nil, notFound("org", o.org)
}

func (o *orgStore) UpdateQuotas(ctx context.Context, org *core.Org) error {
	defer o.lock()()
	x, ok := o.s.orgs[o.org]
	if !ok {
		return notFound("org", o.org)
	}
	x.MaxServices, x.MaxMemoryMB, x.MaxCPUMilli, x.MaxPreviews, x.MaxStaticSites, x.MaxStaticMB, x.MaxPublicPorts = org.MaxServices, org.MaxMemoryMB, org.MaxCPUMilli, org.MaxPreviews, org.MaxStaticSites, org.MaxStaticMB, org.MaxPublicPorts
	x.MaxSandboxes, x.MaxSandboxCPUMilli, x.MaxSandboxMemoryMB, x.MaxPausedSandboxes, x.MaxSandboxStorageGB = org.MaxSandboxes, org.MaxSandboxCPUMilli, org.MaxSandboxMemoryMB, org.MaxPausedSandboxes, org.MaxSandboxStorageGB
	x.Name, x.TerminalForMembers = org.Name, org.TerminalForMembers
	return nil
}

func (o *orgStore) UpdateOrg(ctx context.Context, u store.OrgUpdate) error {
	defer o.lock()()
	x, ok := o.s.orgs[o.org]
	if !ok {
		return notFound("org", o.org)
	}
	set := func(dst *int, v *int) {
		if v != nil {
			*dst = *v
		}
	}
	set(&x.MaxStaticSites, u.MaxStaticSites)
	set(&x.MaxStaticMB, u.MaxStaticMB)
	if u.Name != nil {
		x.Name = *u.Name
	}
	set(&x.MaxServices, u.MaxServices)
	set(&x.MaxMemoryMB, u.MaxMemoryMB)
	set(&x.MaxCPUMilli, u.MaxCPUMilli)
	set(&x.MaxPreviews, u.MaxPreviews)
	set(&x.MaxPublicPorts, u.MaxPublicPorts)
	set(&x.MaxSandboxes, u.MaxSandboxes)
	set(&x.MaxSandboxCPUMilli, u.MaxSandboxCPUMilli)
	set(&x.MaxSandboxMemoryMB, u.MaxSandboxMemoryMB)
	set(&x.MaxPausedSandboxes, u.MaxPausedSandboxes)
	set(&x.MaxSandboxStorageGB, u.MaxSandboxStorageGB)
	if u.TerminalForMembers != nil {
		x.TerminalForMembers = *u.TerminalForMembers
	}
	if u.DemoSandboxExempt != nil {
		x.DemoSandboxExempt = *u.DemoSandboxExempt
	}
	return nil
}

func (o *orgStore) Members(ctx context.Context) ([]core.Membership, []core.User, error) {
	defer o.lock()()
	var ms []core.Membership
	var us []core.User
	for uid, m := range o.s.members[o.org] {
		m.Role = core.NormalizeRole(m.Role)
		m.AccessScope = core.NormalizeAccessScope(m.AccessScope)
		ms = append(ms, m)
		if u, ok := o.s.users[uid]; ok {
			us = append(us, *u)
		}
	}
	return ms, us, nil
}

func (o *orgStore) AddMember(ctx context.Context, userID string, role core.Role) error {
	return o.AddMemberWithScope(ctx, userID, role, core.ScopeAllProjects)
}

func (o *orgStore) AddMemberWithScope(ctx context.Context, userID string, role core.Role, scope core.AccessScope) error {
	defer o.lock()()
	role = core.NormalizeRole(role)
	scope = core.NormalizeAccessScope(scope)
	if !core.ValidOrgRole(role) || !core.ValidAccessScope(scope) {
		return fmt.Errorf("member role/scope: %w", core.ErrInvalid)
	}
	if role == core.RoleOwner && scope != core.ScopeAllProjects {
		return fmt.Errorf("owner must have all_projects scope: %w", core.ErrInvalid)
	}
	if o.s.members[o.org] == nil {
		o.s.members[o.org] = map[string]core.Membership{}
	}
	o.s.members[o.org][userID] = core.Membership{OrgID: o.org, UserID: userID, Role: role, AccessScope: scope, CreatedAt: time.Now()}
	return nil
}

func (o *orgStore) SetMemberRole(ctx context.Context, userID string, role core.Role) error {
	defer o.lock()()
	role = core.NormalizeRole(role)
	if !core.ValidOrgRole(role) {
		return fmt.Errorf("member role: %w", core.ErrInvalid)
	}
	m, ok := o.s.members[o.org][userID]
	if !ok {
		return notFound("member", userID)
	}
	m.Role = role
	if role == core.RoleOwner {
		m.AccessScope = core.ScopeAllProjects
	}
	o.s.members[o.org][userID] = m
	return nil
}

func (o *orgStore) UpdateMember(ctx context.Context, userID string, role core.Role, scope core.AccessScope) error {
	defer o.lock()()
	role = core.NormalizeRole(role)
	scope = core.NormalizeAccessScope(scope)
	if !core.ValidOrgRole(role) || !core.ValidAccessScope(scope) {
		return fmt.Errorf("member role/scope: %w", core.ErrInvalid)
	}
	if role == core.RoleOwner && scope != core.ScopeAllProjects {
		return fmt.Errorf("owner must have all_projects scope: %w", core.ErrInvalid)
	}
	m, ok := o.s.members[o.org][userID]
	if !ok {
		return notFound("member", userID)
	}
	m.Role = role
	m.AccessScope = scope
	o.s.members[o.org][userID] = m
	return nil
}

func (o *orgStore) RemoveMember(ctx context.Context, userID string) error {
	defer o.lock()()
	delete(o.s.members[o.org], userID)
	for k := range o.s.projectMembers {
		if k[0] == o.org && k[2] == userID {
			delete(o.s.projectMembers, k)
		}
	}
	return nil
}

func (o *orgStore) CreateProject(ctx context.Context, p *core.Project) (*core.Environment, error) {
	defer o.lock()()
	p2 := cp(p)
	p2.OrgID = o.org
	o.s.projects[p.ID] = p2
	env := &core.Environment{ID: "env_" + p.ID, OrgID: o.org, ProjectID: p.ID, Kind: core.EnvProduction, Name: "production", Status: core.EnvActive, CreatedAt: time.Now()}
	o.s.envs[env.ID] = env
	return cp(env), nil
}

func (o *orgStore) Project(ctx context.Context, id string) (*core.Project, error) {
	defer o.lock()()
	if p, ok := o.s.projects[id]; ok && p.OrgID == o.org {
		return cp(p), nil
	}
	return nil, notFound("project", id)
}

func (o *orgStore) Projects(ctx context.Context) ([]core.Project, error) {
	defer o.lock()()
	var out []core.Project
	for _, p := range o.s.projects {
		if p.OrgID == o.org {
			out = append(out, *p)
		}
	}
	return out, nil
}

func (o *orgStore) UpdateProject(ctx context.Context, p *core.Project) error {
	defer o.lock()()
	x, ok := o.s.projects[p.ID]
	if !ok || x.OrgID != o.org {
		return notFound("project", p.ID)
	}
	p2 := cp(p)
	p2.OrgID = o.org
	p2.DemoProtected = x.DemoProtected // written by SetProjectDemoProtected only
	p2.Deleting = x.Deleting
	o.s.projects[p.ID] = p2
	return nil
}

func (o *orgStore) SetProjectDemoProtected(ctx context.Context, id string, protected bool) error {
	defer o.lock()()
	x, ok := o.s.projects[id]
	if !ok || x.OrgID != o.org {
		return notFound("project", id)
	}
	x.DemoProtected = protected
	return nil
}

func (o *orgStore) DeleteProject(ctx context.Context, id string) error {
	defer o.lock()()
	if x, ok := o.s.projects[id]; !ok || x.OrgID != o.org {
		return notFound("project", id)
	}
	for sid, sv := range o.s.services {
		if sv.OrgID == o.org && sv.ProjectID == id {
			o.s.cascadeServiceLocked(sid)
		}
	}
	for eid, e := range o.s.envs {
		if e.OrgID != o.org || e.ProjectID != id {
			continue
		}
		delete(o.s.envs, eid)
		for k, v := range o.s.variables {
			if v.EnvironmentID == eid {
				delete(o.s.variables, k)
			}
		}
		for k, f := range o.s.serviceFiles {
			if f.EnvironmentID == eid {
				delete(o.s.serviceFiles, k)
			}
		}
		for k, l := range o.s.shares {
			if l.EnvironmentID == eid {
				delete(o.s.shares, k)
			}
		}
		if o.s.p1.links != nil {
			delete(o.s.p1.links, eid)
		}
	}
	o.s.caps.dropProject(id)
	delete(o.s.scale.policies, o.org+"|"+id)
	delete(o.s.objectStorage, id)
	delete(o.s.projects, id)
	return nil
}

func (o *orgStore) CreateEnvironment(ctx context.Context, e *core.Environment) error {
	defer o.lock()()
	if p, ok := o.s.projects[e.ProjectID]; ok && p.Deleting {
		return fmt.Errorf("project %s is being deleted: %w", e.ProjectID, core.ErrNotFound)
	}
	for _, x := range o.s.envs {
		if x.ProjectID != e.ProjectID || x.ID == e.ID {
			continue
		}
		// As SQLite: names are unique per project, and so is a preview's (repository, PR).
		if x.Name == e.Name || (e.Kind == core.EnvPreview && x.Kind == core.EnvPreview && e.PRRepoID != 0 &&
			x.PRRepo() == e.PRRepo() && x.PRNumber == e.PRNumber) {
			return core.ErrConflict
		}
	}
	e2 := cp(e)
	e2.OrgID = o.org
	o.s.envs[e.ID] = e2
	return nil
}

func (o *orgStore) Environment(ctx context.Context, id string) (*core.Environment, error) {
	defer o.lock()()
	if e, ok := o.s.envs[id]; ok && e.OrgID == o.org {
		return cp(e), nil
	}
	return nil, notFound("environment", id)
}

func (o *orgStore) Environments(ctx context.Context, projectID string) ([]core.Environment, error) {
	defer o.lock()()
	var out []core.Environment
	for _, e := range o.s.envs {
		if e.OrgID == o.org && e.ProjectID == projectID {
			out = append(out, *e)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, nil
}

func (o *orgStore) OrgEnvironments(ctx context.Context) ([]core.Environment, error) {
	defer o.lock()()
	var out []core.Environment
	for _, e := range o.s.envs {
		if e.OrgID == o.org {
			out = append(out, *e)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, nil
}

func (o *orgStore) EnvironmentForPR(ctx context.Context, projectID string, repo core.RepoRef, pr int) (*core.Environment, error) {
	defer o.lock()()
	for _, e := range o.s.envs {
		if e.OrgID == o.org && e.ProjectID == projectID && e.Kind == core.EnvPreview && e.PRRepo() == repo && e.PRNumber == pr {
			return cp(e), nil
		}
	}
	return nil, notFound("environment", fmt.Sprint(pr))
}

func (o *orgStore) UpdateEnvironment(ctx context.Context, e *core.Environment) error {
	defer o.lock()()
	if x, ok := o.s.envs[e.ID]; !ok || x.OrgID != o.org {
		return notFound("environment", e.ID)
	}
	e2 := cp(e)
	e2.OrgID = o.org
	o.s.envs[e.ID] = e2
	return nil
}

func (o *orgStore) UpdateEnvironmentLastActive(ctx context.Context, id string, at time.Time) error {
	defer o.lock()()
	x, ok := o.s.envs[id]
	if !ok || x.OrgID != o.org {
		return notFound("environment", id)
	}
	if at.After(x.LastActive) {
		e2 := cp(x)
		e2.LastActive = at
		o.s.envs[id] = e2
	}
	return nil
}

func (o *orgStore) UpdateEnvironmentStatus(ctx context.Context, id string, from, to core.EnvStatus, ifHead string, lastActive time.Time) error {
	defer o.lock()()
	x, ok := o.s.envs[id]
	if !ok || x.OrgID != o.org {
		return notFound("environment", id)
	}
	if x.Status != from || ifHead != "" && x.HeadSHA != ifHead {
		return fmt.Errorf("environment %s is %s, not %s: %w", id, x.Status, from, core.ErrConflict)
	}
	e2 := cp(x)
	e2.Status = to
	if !lastActive.IsZero() {
		e2.LastActive = lastActive
	}
	o.s.envs[id] = e2
	return nil
}

func (o *orgStore) CreateService(ctx context.Context, sv *core.Service) error {
	defer o.lock()()
	if sv.ID == "" {
		slug := ""
		if org := o.s.orgs[o.org]; org != nil {
			slug = org.Slug
		}
		sv.ID = ids.NewService(slug)
	}
	if p, ok := o.s.projects[sv.ProjectID]; ok && p.Deleting {
		return fmt.Errorf("project %s is being deleted: %w", sv.ProjectID, core.ErrNotFound)
	}
	sv.CreatedDatabaseKind = ""
	if sv.Source.Type == core.SourceDatabase {
		sv.CreatedDatabaseKind = sv.Source.DatabaseKind
	}
	s2 := cpService(sv)
	s2.OrgID = o.org
	o.s.services[sv.ID] = s2
	return nil
}

func (o *orgStore) Service(ctx context.Context, id string) (*core.Service, error) {
	defer o.lock()()
	if sv, ok := o.s.services[id]; ok && sv.OrgID == o.org {
		return cpService(sv), nil
	}
	return nil, notFound("service", id)
}

func (o *orgStore) Services(ctx context.Context, projectID string) ([]core.Service, error) {
	defer o.lock()()
	var out []core.Service
	for _, sv := range o.s.services {
		if sv.OrgID == o.org && sv.ProjectID == projectID {
			out = append(out, *cpService(sv))
		}
	}
	return out, nil
}

func (o *orgStore) OrgServices(ctx context.Context) ([]core.Service, error) {
	defer o.lock()()
	var out []core.Service
	for _, sv := range o.s.services {
		if sv.OrgID == o.org {
			out = append(out, *cpService(sv))
		}
	}
	return out, nil
}

func (o *orgStore) UpdateService(ctx context.Context, sv *core.Service) error {
	defer o.lock()()
	x, ok := o.s.services[sv.ID]
	if !ok || x.OrgID != o.org {
		return notFound("service", sv.ID)
	}
	s2 := cpService(sv)
	s2.OrgID = o.org
	s2.CreatedDatabaseKind = x.CreatedDatabaseKind // set on insert only, as in sqlite
	s2.Platform = x.Platform
	s2.OwnerServiceID = x.OwnerServiceID
	s2.Paused, s2.PausedAt = x.Paused, x.PausedAt // written by SetServicePaused only
	s2.Sleeping, s2.SleepingAt = x.Sleeping, x.SleepingAt
	s2.LastActiveAt = x.LastActiveAt
	if sv.Kind != core.ServiceKindStatic || sv.Static == nil || sv.Static.ExpiresAt == nil || !sv.Static.ExpiresAt.Equal(o.s.staticExpiredAt[sv.ID]) {
		delete(o.s.staticExpiredAt, sv.ID)
	}
	o.s.services[sv.ID] = s2
	return nil
}

func (o *orgStore) DeleteService(ctx context.Context, id string) error {
	defer o.lock()()
	if x, ok := o.s.services[id]; !ok || x.OrgID != o.org {
		return notFound("service", id)
	}
	o.s.cascadeServiceLocked(id)
	return nil
}

func (o *orgStore) CountServices(ctx context.Context) (int, error) {
	defer o.lock()()
	n := 0
	for _, sv := range o.s.services {
		if sv.OrgID == o.org {
			n++
		}
	}
	return n, nil
}

func (o *orgStore) SetVariable(ctx context.Context, v *core.Variable) error {
	defer o.lock()()
	for id, x := range o.s.variables {
		if x.OrgID == o.org && x.EnvironmentID == v.EnvironmentID && x.ServiceID == v.ServiceID && x.Key == v.Key {
			delete(o.s.variables, id)
		}
	}
	v2 := cp(v)
	v2.OrgID = o.org
	o.s.variables[v.ID] = v2
	return nil
}

func (o *orgStore) Variables(ctx context.Context, envID string) ([]core.Variable, error) {
	defer o.lock()()
	var out []core.Variable
	for _, v := range o.s.variables {
		if v.OrgID == o.org && v.EnvironmentID == envID {
			out = append(out, *v)
		}
	}
	return out, nil
}

func (o *orgStore) Variable(ctx context.Context, id string) (*core.Variable, error) {
	defer o.lock()()
	if v, ok := o.s.variables[id]; ok && v.OrgID == o.org {
		return cp(v), nil
	}
	return nil, notFound("variable", id)
}

func (o *orgStore) DeleteVariable(ctx context.Context, id string) error {
	defer o.lock()()
	if x, ok := o.s.variables[id]; !ok || x.OrgID != o.org {
		return notFound("variable", id)
	}
	delete(o.s.variables, id)
	return nil
}

func (o *orgStore) SetServiceFile(ctx context.Context, f *core.ServiceFile) error {
	defer o.lock()()
	if err := core.ValidateServiceFile(f.Path, f.Mode, f.UID, f.GID, f.Size); err != nil {
		return fmt.Errorf("service file: %v: %w", err, core.ErrInvalid)
	}
	env, ok := o.s.envs[f.EnvironmentID]
	if !ok || env.OrgID != o.org {
		return notFound("environment", f.EnvironmentID)
	}
	svc, ok := o.s.services[f.ServiceID]
	if !ok || svc.OrgID != o.org || svc.ProjectID != env.ProjectID {
		return notFound("service", f.ServiceID)
	}
	var existingID string
	set := []core.ServiceFile{*f}
	for id, x := range o.s.serviceFiles {
		if x.OrgID != o.org || x.EnvironmentID != f.EnvironmentID || x.ServiceID != f.ServiceID {
			continue
		}
		if x.Path == f.Path {
			existingID = id
			continue
		}
		set = append(set, *x)
	}
	if err := core.ValidateServiceFileSet(set); err != nil {
		return fmt.Errorf("service file: %v: %w", err, core.ErrInvalid)
	}
	f2 := cp(f)
	f2.OrgID, f2.ProjectID = o.org, env.ProjectID
	if existingID != "" {
		f2.ID = existingID
	} else {
		f2.ID = fmt.Sprintf("sfl_%d", len(o.s.serviceFiles)+1)
		for o.s.serviceFiles[f2.ID] != nil {
			f2.ID += "x"
		}
	}
	o.s.serviceFiles[f2.ID] = f2
	f.ID, f.OrgID, f.ProjectID = f2.ID, f2.OrgID, f2.ProjectID
	return nil
}

func (o *orgStore) ServiceFile(ctx context.Context, id string) (*core.ServiceFile, error) {
	defer o.lock()()
	if f, ok := o.s.serviceFiles[id]; ok && f.OrgID == o.org {
		return cp(f), nil
	}
	return nil, notFound("service file", id)
}

func (o *orgStore) ServiceFiles(ctx context.Context, envID, serviceID string) ([]core.ServiceFile, error) {
	defer o.lock()()
	var out []core.ServiceFile
	for _, f := range o.s.serviceFiles {
		if f.OrgID == o.org && f.EnvironmentID == envID && f.ServiceID == serviceID {
			out = append(out, *f)
		}
	}
	slices.SortFunc(out, func(a, b core.ServiceFile) int { return cmp.Compare(a.Path, b.Path) })
	return out, nil
}

func (o *orgStore) DeleteServiceFile(ctx context.Context, id string) error {
	defer o.lock()()
	if x, ok := o.s.serviceFiles[id]; !ok || x.OrgID != o.org {
		return notFound("service file", id)
	}
	delete(o.s.serviceFiles, id)
	return nil
}

func (o *orgStore) SetOrgVariable(ctx context.Context, v *core.OrgVariable) error {
	defer o.lock()()
	for id, x := range o.s.orgVariables {
		if x.OrgID == o.org && x.Key == v.Key {
			v.ID = id
		}
	}
	if v.ID == "" {
		v.ID = "ovr_" + v.Key
	}
	v.OrgID = o.org
	o.s.orgVariables[v.ID] = cp(v)
	return nil
}

func (o *orgStore) OrgVariable(ctx context.Context, id string) (*core.OrgVariable, error) {
	defer o.lock()()
	if x, ok := o.s.orgVariables[id]; ok && x.OrgID == o.org {
		return cp(x), nil
	}
	return nil, notFound("org variable", id)
}

func (o *orgStore) OrgVariables(ctx context.Context) ([]core.OrgVariable, error) {
	defer o.lock()()
	var out []core.OrgVariable
	for _, v := range o.s.orgVariables {
		if v.OrgID == o.org {
			out = append(out, *v)
		}
	}
	return out, nil
}

func (o *orgStore) DeleteOrgVariable(ctx context.Context, id string) error {
	defer o.lock()()
	if x, ok := o.s.orgVariables[id]; !ok || x.OrgID != o.org {
		return notFound("org variable", id)
	}
	delete(o.s.orgVariables, id)
	return nil
}

func (o *orgStore) CreateDomain(ctx context.Context, d *core.Domain) error {
	defer o.lock()()
	for _, x := range o.s.domains {
		if x.Hostname == d.Hostname {
			return core.ErrConflict
		}
		// Like the SQLite unique index: one generated domain per (service, environment).
		if d.Generated && x.Generated && x.ServiceID == d.ServiceID && x.EnvironmentID == d.EnvironmentID {
			return core.ErrConflict
		}
	}
	d2 := cpDomain(d)
	d2.OrgID = o.org
	o.s.domains[d.ID] = d2
	return nil
}

func (o *orgStore) Domain(ctx context.Context, id string) (*core.Domain, error) {
	defer o.lock()()
	d, ok := o.s.domains[id]
	if !ok || d.OrgID != o.org {
		return nil, notFound("domain", id)
	}
	return cpDomain(d), nil
}

func (o *orgStore) Domains(ctx context.Context, serviceID, envID string) ([]core.Domain, error) {
	defer o.lock()()
	var out []core.Domain
	for _, d := range o.s.domains {
		if d.OrgID == o.org && (serviceID == "" || d.ServiceID == serviceID) && (envID == "" || d.EnvironmentID == envID) {
			out = append(out, *d)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Hostname < out[b].Hostname })
	return out, nil
}

func (o *orgStore) UpdateDomain(ctx context.Context, d *core.Domain) error {
	defer o.lock()()
	x, ok := o.s.domains[d.ID]
	if !ok || x.OrgID != o.org {
		return notFound("domain", d.ID)
	}
	d2 := cpDomain(d)
	d2.OrgID = o.org
	d2.DNS = x.DNS         // as sqlite: only UpdateDomainDNS writes the DNS state
	d2.DNSAuto = x.DNSAuto // and only UpdateDomainDNSAuto this one
	o.s.domains[d.ID] = d2
	return nil
}

// UpdateDomainDNS stores the verifier's DNS state of one domain (certs.domainDNSWriter).
func (o *orgStore) UpdateDomainDNS(ctx context.Context, id string, st *core.DomainDNS) error {
	defer o.lock()()
	x, ok := o.s.domains[id]
	if !ok || x.OrgID != o.org {
		return notFound("domain", id)
	}
	d2 := cp(x)
	if st != nil {
		c := *st
		d2.DNS = &c
	} else {
		d2.DNS = nil
	}
	o.s.domains[id] = d2
	return nil
}

func (o *orgStore) DeleteDomain(ctx context.Context, id string) error {
	defer o.lock()()
	if x, ok := o.s.domains[id]; !ok || x.OrgID != o.org {
		return notFound("domain", id)
	}
	delete(o.s.domains, id)
	return nil
}

func (o *orgStore) CreateDeployment(ctx context.Context, d *core.Deployment) error {
	defer o.lock()()
	if sv, ok := o.s.services[d.ServiceID]; !ok || sv.OrgID != o.org {
		return notFound("service", d.ServiceID) // as sqlite (foreign key)
	} else if sv.Deleting {
		return fmt.Errorf("service %s is being deleted: %w", d.ServiceID, core.ErrNotFound)
	} else if sv.Paused {
		return fmt.Errorf("service %s: %w", d.ServiceID, core.ErrServicePaused)
	}
	if svc := o.s.services[d.ServiceID]; svc.Source.WorkerApp() {
		if d.CommitSHA == "" && d.Trigger != "manual" {
			// Same outcomes as the sqlite store: no live deployment is not found, a live one
			// without a commit is a conflict.
			found := false
			for _, live := range o.s.deployments {
				if live.OrgID == o.org && live.ServiceID == svc.ID && live.EnvironmentID == d.EnvironmentID && live.Status == core.DeployLive {
					d.CommitSHA, found = live.CommitSHA, true
					break
				}
			}
			if !found {
				return fmt.Errorf("Git Worker has no live deployment to restart: %w", core.ErrNotFound)
			}
			if d.CommitSHA == "" {
				return fmt.Errorf("Git Worker has no live commit to restart: %w", core.ErrConflict)
			}
		}
	} else if svc.Source.Type == core.SourceWorker {
		if d.CommitSHA == "" {
			for _, live := range o.s.deployments {
				if live.OrgID == o.org && live.ServiceID == svc.ID && live.EnvironmentID == d.EnvironmentID && live.Status == core.DeployLive {
					d.CommitSHA = live.CommitSHA
					break
				}
			}
			if d.CommitSHA == "" {
				return core.ErrInvalid
			}
		}
		doc := o.s.workerVersions[svc.ProjectID+"/"+d.CommitSHA]
		if doc == nil || doc.OrgID != o.org || doc.ServiceID != svc.ID {
			return core.ErrNotFound
		}
	}
	d.BuildExecutor = o.s.services[d.ServiceID].ExecutorFor(d)
	d2 := cp(d)
	d2.OrgID = o.org
	if d2.CreatedAt.IsZero() {
		d2.CreatedAt = time.Now()
	}
	o.s.deployments[d.ID] = d2
	return nil
}

func (o *orgStore) Deployment(ctx context.Context, id string) (*core.Deployment, error) {
	defer o.lock()()
	if d, ok := o.s.deployments[id]; ok && d.OrgID == o.org {
		v := view(d)
		return &v, nil
	}
	return nil, notFound("deployment", id)
}

func (o *orgStore) Deployments(ctx context.Context, serviceID, envID string, limit int) ([]core.Deployment, error) {
	defer o.lock()()
	var out []core.Deployment
	for _, d := range o.s.deployments {
		if d.OrgID == o.org && d.ServiceID == serviceID && (envID == "" || d.EnvironmentID == envID) {
			out = append(out, view(d))
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].CreatedAt.After(out[b].CreatedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (o *orgStore) UpdateDeploymentStatus(ctx context.Context, id string, from, to core.DeployStatus, errMsg string, at time.Time) error {
	o.s.mu.Lock()
	d, ok := o.s.deployments[id]
	if !ok || d.OrgID != o.org {
		o.s.mu.Unlock()
		return notFound("deployment", id)
	}
	if d.Status != from {
		o.s.mu.Unlock()
		return fmt.Errorf("deployment %s is %s, not %s: %w", id, d.Status, from, core.ErrConflict)
	}
	d.Status = to
	if errMsg != "" {
		d.Error = errMsg
	}
	if d.StartedAt.IsZero() && from == core.DeployQueued {
		d.StartedAt = at
	}
	if to.Terminal() && from != core.DeployLive {
		d.FinishedAt = at
	}
	hook := o.s.StatusHook
	o.s.mu.Unlock()
	if hook != nil {
		hook(id, to)
	}
	return nil
}

func (o *orgStore) SetDeploymentImage(ctx context.Context, id, image, sha, msg string) error {
	defer o.lock()()
	d, ok := o.s.deployments[id]
	if !ok || d.OrgID != o.org {
		return notFound("deployment", id)
	}
	d.Image, d.CommitSHA, d.CommitMessage = image, sha, msg
	return nil
}

func (o *orgStore) SetDeploymentArch(ctx context.Context, id, arch string) error {
	defer o.lock()()
	d, ok := o.s.deployments[id]
	if !ok || d.OrgID != o.org {
		return notFound("deployment", id)
	}
	d.ImageArch = arch
	return nil
}

func (o *orgStore) SetDeploymentWriter(ctx context.Context, id, writer string) error {
	defer o.lock()()
	d, ok := o.s.deployments[id]
	if !ok || d.OrgID != o.org {
		return notFound("deployment", id)
	}
	d.Writer = writer
	return nil
}

func (o *orgStore) LiveDeployment(ctx context.Context, serviceID, envID string) (*core.Deployment, error) {
	defer o.lock()()
	var best *core.Deployment
	for _, d := range o.s.deployments {
		if d.OrgID == o.org && d.ServiceID == serviceID && d.EnvironmentID == envID && d.Status == core.DeployLive {
			if best == nil || d.CreatedAt.After(best.CreatedAt) {
				best = d
			}
		}
	}
	if best == nil {
		return nil, notFound("live deployment", serviceID)
	}
	v := view(best)
	return &v, nil
}

func (o *orgStore) AddDeployEvent(ctx context.Context, e *core.DeployEvent) error {
	defer o.lock()()
	d, ok := o.s.deployments[e.DeploymentID]
	if !ok || d.OrgID != o.org {
		return notFound("deployment", e.DeploymentID)
	}
	if d.LogsPruned {
		return nil
	}
	o.s.events[e.DeploymentID] = append(o.s.events[e.DeploymentID], *e)
	return nil
}

func (o *orgStore) DeployEvents(ctx context.Context, id string) ([]core.DeployEvent, error) {
	defer o.lock()()
	d, ok := o.s.deployments[id]
	if !ok || d.OrgID != o.org {
		return nil, notFound("deployment", id)
	}
	return append([]core.DeployEvent(nil), o.s.events[id]...), nil
}

func (o *orgStore) AppendBuildLog(ctx context.Context, id string, chunk []byte) error {
	defer o.lock()()
	d, ok := o.s.deployments[id]
	if !ok || d.OrgID != o.org {
		return notFound("deployment", id)
	}
	if d.LogsPruned {
		return nil
	}
	b := append(o.s.buildLogs[id], chunk...)
	if len(b) > buildLogCap {
		b = bytes.Clone(b[len(b)-buildLogCap:])
	}
	o.s.buildLogs[id] = b
	return nil
}

func (o *orgStore) BuildLog(ctx context.Context, id string) ([]byte, error) {
	defer o.lock()()
	d, ok := o.s.deployments[id]
	if !ok || d.OrgID != o.org {
		return nil, notFound("deployment", id)
	}
	return bytes.Clone(o.s.buildLogs[id]), nil
}

func (o *orgStore) CreateInstance(ctx context.Context, i *core.Instance) error {
	defer o.lock()()
	i2 := cp(i)
	i2.OrgID = o.org
	if i2.CreatedAt.IsZero() {
		i2.CreatedAt = time.Now()
	}
	o.s.instances[i.ID] = i2
	return nil
}

func (o *orgStore) UpdateInstance(ctx context.Context, i *core.Instance) error {
	defer o.lock()()
	x, ok := o.s.instances[i.ID]
	if !ok || x.OrgID != o.org {
		return notFound("instance", i.ID)
	}
	i2 := cp(i)
	i2.OrgID = o.org
	o.s.instances[i.ID] = i2
	return nil
}

func (o *orgStore) UpdateInstanceAddr(ctx context.Context, id, containerID, backendAddr string) error {
	defer o.lock()()
	x, ok := o.s.instances[id]
	if !ok || x.OrgID != o.org {
		return notFound("instance", id)
	}
	i2 := cp(x)
	if containerID != "" {
		i2.ContainerID = containerID
	}
	i2.BackendAddr = backendAddr
	o.s.instances[id] = i2
	return nil
}

func (o *orgStore) UpdateInstanceExtraBackends(ctx context.Context, id string, addrs map[int]string) error {
	defer o.lock()()
	x, ok := o.s.instances[id]
	if !ok || x.OrgID != o.org {
		return notFound("instance", id)
	}
	i2 := cp(x)
	i2.ExtraBackends = maps.Clone(addrs)
	o.s.instances[id] = i2
	return nil
}

func (o *orgStore) SetInstanceHealthReason(ctx context.Context, id, reason string) error {
	defer o.lock()()
	x, ok := o.s.instances[id]
	if !ok || x.OrgID != o.org {
		return notFound("instance", id)
	}
	i2 := cp(x)
	i2.HealthReason = reason
	o.s.instances[id] = i2
	return nil
}

func (o *orgStore) UpdateInstanceRouting(ctx context.Context, id string, from, to core.InstanceState, weight int) error {
	defer o.lock()()
	x, ok := o.s.instances[id]
	if !ok || x.OrgID != o.org {
		return notFound("instance", id)
	}
	if from != "" && x.State != from {
		return fmt.Errorf("instance %s is %s, not %s: %w", id, x.State, from, core.ErrConflict)
	}
	i2 := cp(x)
	i2.State, i2.Weight = to, weight
	o.s.instances[id] = i2
	return nil
}

func (o *orgStore) UpdateInstanceIfState(ctx context.Context, i *core.Instance, from core.InstanceState) error {
	defer o.lock()()
	x, ok := o.s.instances[i.ID]
	if !ok || x.OrgID != o.org {
		return notFound("instance", i.ID)
	}
	if x.State != from {
		return fmt.Errorf("instance %s is %s, not %s: %w", i.ID, x.State, from, core.ErrConflict)
	}
	i2 := cp(i)
	i2.OrgID = o.org
	o.s.instances[i.ID] = i2
	return nil
}

func (o *orgStore) Instances(ctx context.Context, depID string) ([]core.Instance, error) {
	defer o.lock()()
	var out []core.Instance
	for _, i := range o.s.instances {
		if i.OrgID == o.org && i.DeploymentID == depID {
			out = append(out, *i)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, nil
}

func (o *orgStore) Instance(ctx context.Context, id string) (*core.Instance, error) {
	defer o.lock()()
	if i, ok := o.s.instances[id]; ok && i.OrgID == o.org {
		c := *i
		return &c, nil
	}
	return nil, notFound("instance", id)
}

func (o *orgStore) ServiceInstances(ctx context.Context, serviceID, envID string) ([]core.Instance, error) {
	defer o.lock()()
	var out []core.Instance
	for _, i := range o.s.instances {
		if i.OrgID == o.org && i.ServiceID == serviceID && i.EnvironmentID == envID && active(i) {
			out = append(out, *i)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, nil
}

func (o *orgStore) Metrics(ctx context.Context, ids []string, since time.Time) ([]store.MetricPoint, error) {
	defer o.lock()()
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	var out []store.MetricPoint
	for _, p := range o.s.metrics {
		if p.OrgID == o.org && want[p.InstanceID] && !p.At.Before(since) {
			out = append(out, p)
		}
	}
	return out, nil
}

func (o *orgStore) Audit(ctx context.Context, e *core.AuditEntry) error {
	defer o.lock()()
	e2 := *e
	e2.OrgID = o.org
	o.s.audit = append(o.s.audit, e2)
	return nil
}

func (o *orgStore) AuditLog(ctx context.Context, limit int, before store.AuditCursor) ([]core.AuditEntry, error) {
	defer o.lock()()
	var out []core.AuditEntry
	seen := false // same-time entries inserted before the cursor entry come after it (newest first)
	for _, e := range o.s.audit {
		if e.OrgID == o.org && before.ID != "" && e.ID == before.ID {
			seen = true
			continue
		}
		if e.OrgID == o.org && (before.At.IsZero() || e.At.Before(before.At) || (e.At.Equal(before.At) && before.ID != "" && !seen)) {
			out = append(out, e)
		}
	}
	return out, nil
}

func (o *orgStore) AddInstallation(ctx context.Context, inst *core.GitHubInstallation) error {
	defer o.lock()()
	i2 := cp(inst)
	i2.OrgID = o.org
	o.s.installs[inst.ID] = i2
	return nil
}

func (o *orgStore) Installations(ctx context.Context) ([]core.GitHubInstallation, error) {
	defer o.lock()()
	var out []core.GitHubInstallation
	for _, i := range o.s.installs {
		if i.OrgID == o.org {
			out = append(out, *i)
		}
	}
	return out, nil
}

func (o *orgStore) ServicesByRepo(ctx context.Context, repo core.RepoRef) ([]core.Service, error) {
	defer o.lock()()
	var out []core.Service
	for _, sv := range o.s.services {
		if sv.OrgID == o.org && sv.Source.Repo() == repo {
			out = append(out, *cpService(sv))
		}
	}
	return out, nil
}

func (y *system) SetNodeRegion(ctx context.Context, id, region string) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.nodes[id]
	if !ok {
		return notFound("node", id)
	}
	n.Region = region
	return nil
}
