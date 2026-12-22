// Package previews runs pull request preview environments (P1): it creates and updates them
// from GitHub events, deploys them, copies only the variables a project marked for previews
// (rule 7), holds fork PRs for approval (rule 7), reclaims idle preview data, and
// recreates previews only after an authenticated explicit resume.
package previews

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/gitprovider"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// Kicker wakes the orchestrator's queue (core.DeployNotifier has it).
type Kicker interface{ Kick() }

// EnvStopper stops every instance of one environment (deploy.Orchestrator).
type EnvStopper interface {
	// StopEnvironment stops the containers (sleep).
	StopEnvironment(ctx context.Context, orgID, envID string) error
	// TeardownEnvironment also removes the environment's volumes and network on every node
	// (close). setDeleted runs once those removals are queued, before anything stops.
	TeardownEnvironment(ctx context.Context, orgID, envID string, setDeleted func(context.Context) error) error
}

// Reencrypter copies a variable value server side (*secrets.Box). Values never reach this
// package in plain text.
type Reencrypter interface {
	Reencrypt(ctx context.Context, src, dst *core.Variable) error
}

// Notifier receives preview and deployment changes (github.Feedback: PR comment and commit
// statuses). It must not block.
type Notifier interface {
	PreviewChanged(orgID, envID string)
	DeploymentStatus(orgID, deploymentID string, status core.DeployStatus)
}

// Heartbeats exposes the latest agent heartbeats (agentsrv.Registry) for router traffic.
type Heartbeats interface {
	ConnectedNodes() []string
	LastHeartbeat(nodeID string) (*agentpb.Heartbeat, bool)
}

// Config tunes the manager. Zero values get the defaults noted.
type Config struct {
	// BaseDomain: generated preview names are <service>-<env>.<org>.preview.<base> (env is
	// EnvName: "pr-<n>", or "pr-<n>-<repo>" in multi-repository projects), one label below the
	// org's preview wildcard. Empty: <service>-<env>-<org>.<PublicIP>.sslip.io.
	BaseDomain string
	PublicIP   string // default 127.0.0.1
	// ProductionHostname names a service's production domain when a push deploys a service that
	// has none yet (api.GeneratedHostname). Nil: no domain is created on push.
	ProductionHostname func(serviceSlug, envName, orgSlug string) string
	DefaultIdleHours   int           // default 24
	DefaultMaxPreviews int           // default 10 (org max_previews overrides)
	SweepInterval      time.Duration // default 1 min
	// PanelURL supplies the trusted panel URL for the public preview status page.
	PanelURL func() string
	Now      func() time.Time
	Log      *slog.Logger
}

// Deps are the manager's collaborators. Store is required; the rest may be nil in tests.
type Deps struct {
	Store      store.Store
	Deploys    Kicker
	Stopper    EnvStopper
	Routes     core.RouteRefresher
	Certs      core.CertRequester
	Secrets    Reencrypter
	Notifier   Notifier
	Heartbeats Heartbeats
	// Quota re-checks the org's footprint before webhook deployments are queued, as the API
	// does for manual ones, and the preview limit before a preview is created. Nil skips the
	// deployment check and counts previews against the org's max_previews (else
	// DefaultMaxPreviews).
	Quota Quota
	// Branches resolves the branch head of services of other repositories than the pull
	// request's when they are deployed fresh into a preview. Nil: they reuse their last live
	// image, else build their configured branch.
	Branches BranchHeads
	// Config copies production's config into a new preview and drops a closed preview's.
	// Nil: no config.
	Config ConfigHooks
	// ReleaseFrozen reports whether a release freeze stops a push of commit sha from deploying
	// svc to production now; it records and announces the skipped push itself. The commit is
	// remembered as the branch head either way, so it can be deployed once the freeze ends.
	// Nil: never frozen.
	ReleaseFrozen func(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment, sha string) bool
}

// ConfigHooks is the project config manager (*config.Service).
type ConfigHooks interface {
	SnapshotPreview(ctx context.Context, orgID string, preview *core.Environment) error
	Drop(ctx context.Context, orgID, envID string) error
}

// snapshotConfig gives a new preview production's current config document. A preview that has
// one already keeps it; a failure only costs the preview its copy, so it is logged.
func (m *Manager) snapshotConfig(ctx context.Context, os store.OrgStore, env *core.Environment) {
	if m.d.Config == nil {
		return
	}
	if err := m.d.Config.SnapshotPreview(ctx, os.OrgID(), env); err != nil {
		m.log.Warn("copy production config into the preview", "environment", env.ID, "err", err)
	}
}

// dropConfig deletes a closed preview's config document, versions and token.
func (m *Manager) dropConfig(ctx context.Context, os store.OrgStore, env *core.Environment) {
	if m.d.Config == nil {
		return
	}
	if err := m.d.Config.Drop(ctx, os.OrgID(), env.ID); err != nil {
		m.log.Warn("delete the closed preview's config", "environment", env.ID, "err", err)
	}
}

// Quota is quota.Checker's deployment and preview checks.
type Quota interface {
	CheckDeployment(ctx context.Context, os store.OrgStore, svc *core.Service) error
	CheckPreview(ctx context.Context, os store.OrgStore) error
}

// RefusalNotifier is implemented by a Notifier that can tell a pull request its preview was
// not created (github.Feedback posts one PR comment).
type RefusalNotifier interface {
	PreviewRefused(orgID string, ev gitprovider.PullRequestEvent, msg string)
}

// pushActor names who queued a deployment for a webhook event: "github" for the GitHub App,
// "git" for a GitLab or Gitea connection.
func pushActor(connectionID string) string {
	if connectionID != "" {
		return "git"
	}
	return "github"
}

type refLock struct {
	mu   sync.Mutex
	refs int
}

// Manager implements github.EventHandler and the preview parts of the API.
type Manager struct {
	cfg Config
	d   Deps
	log *slog.Logger

	mu       sync.Mutex
	counters map[string]int64 // node|router -> last cumulative request count
	hosts    hostCache
	// previewLocks: org id -> lock held from the preview limit check to the creation it allows
	previewLocks   map[string]*sync.Mutex
	lifecycleLocks map[string]*sync.Mutex
	pushLocks      map[string]*refLock // org and repository
}

// New returns a Manager.
func New(cfg Config, d Deps) *Manager {
	if cfg.PublicIP == "" {
		cfg.PublicIP = "127.0.0.1"
	}
	if cfg.DefaultIdleHours <= 0 {
		cfg.DefaultIdleHours = 24
	}
	if cfg.DefaultMaxPreviews <= 0 {
		cfg.DefaultMaxPreviews = 10
	}
	if cfg.SweepInterval <= 0 {
		cfg.SweepInterval = time.Minute
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	cfg.BaseDomain = strings.ToLower(strings.TrimSuffix(cfg.BaseDomain, "."))
	return &Manager{cfg: cfg, d: d, log: cfg.Log, counters: map[string]int64{}}
}

// PinDeployment is PinDeployment with the manager's branch resolver (manual API deployments).
func (m *Manager) PinDeployment(ctx context.Context, os store.OrgStore, env *core.Environment, svc *core.Service, d *core.Deployment) (string, error) {
	return PinDeployment(ctx, os, env, svc, d, m.d.Branches)
}

// SetNotifier installs the feedback receiver (wired after construction).
func (m *Manager) SetNotifier(n Notifier) { m.d.Notifier = n }

func (m *Manager) now() time.Time { return m.cfg.Now().UTC() }

// ---------- hostnames ----------

func label(s string) string {
	s = strings.ToLower(s)
	if len(s) > 63 {
		s = s[:63]
	}
	return strings.Trim(s, "-")
}

// Hostname is the generated name of a service in a preview environment (envName from EnvName).
func Hostname(serviceSlug, envName, orgSlug, baseDomain, publicIP string) string {
	if baseDomain != "" {
		return label(serviceSlug+"-"+envName) + "." + label(orgSlug) + ".preview." + strings.ToLower(baseDomain)
	}
	return label(serviceSlug+"-"+envName+"-"+orgSlug) + "." + publicIP + ".sslip.io"
}

// ensureDomain gives a public service with a port its generated hostname in env. Reports
// whether a domain was created.
func (m *Manager) ensureDomain(ctx context.Context, os store.OrgStore, org *core.Org, svc *core.Service, env *core.Environment) (bool, error) {
	if !svc.Public || (svc.Port == 0 && svc.Kind != core.ServiceKindStatic) {
		return false, nil
	}
	ds, err := os.Domains(ctx, svc.ID, env.ID)
	if err != nil {
		return false, err
	}
	for _, d := range ds {
		if d.Generated {
			return false, nil
		}
	}
	var host string
	switch {
	case env.Kind == core.EnvPreview:
		host = Hostname(svc.Slug, env.Name, org.Slug, m.cfg.BaseDomain, m.cfg.PublicIP)
	case m.cfg.ProductionHostname != nil:
		host = m.cfg.ProductionHostname(svc.Slug, env.Name, org.Slug)
	default:
		return false, nil
	}
	for attempt := range 3 {
		h := host
		if attempt > 0 {
			// Another org's slug combination can collide; disambiguate the first label.
			first, rest, _ := strings.Cut(host, ".")
			if len(first) > 58 {
				first = first[:58]
			}
			h = strings.TrimRight(first, "-") + "-" + ids.Random(4) + "." + rest
		}
		err = os.CreateDomain(ctx, &core.Domain{ServiceID: svc.ID, EnvironmentID: env.ID, Hostname: h, Generated: true, CertStatus: "pending"})
		if errors.Is(err, core.ErrConflict) {
			// One generated domain per (service, environment): a concurrent caller made it.
			if cur, lerr := os.Domains(ctx, svc.ID, env.ID); lerr == nil && slices.ContainsFunc(cur, func(d core.Domain) bool { return d.Generated }) {
				return false, nil
			}
			continue
		}
		return err == nil, err
	}
	return false, err
}

// ---------- deployments ----------

// enqueue stores d as queued, cancels older queued deployments of the same service and
// environment (one active deployment per pair, as the API does) and records an event.
func (m *Manager) enqueue(ctx context.Context, os store.OrgStore, d *core.Deployment, msg string) error {
	if m.d.Quota != nil {
		svc, err := os.Service(ctx, d.ServiceID)
		if err != nil {
			return err
		}
		if err := m.d.Quota.CheckDeployment(ctx, os, svc); err != nil {
			return err
		}
	}
	d.Status, d.CreatedAt = core.DeployQueued, m.now()
	err := m.d.Store.Tx(ctx, func(st store.Store) error {
		tos := st.Org(os.OrgID())
		older, err := tos.Deployments(ctx, d.ServiceID, d.EnvironmentID, 20)
		if err != nil {
			return err
		}
		if err := tos.CreateDeployment(ctx, d); err != nil {
			return err
		}
		for _, o := range older {
			if o.Status != core.DeployQueued {
				continue
			}
			err := tos.UpdateDeploymentStatus(ctx, o.ID, core.DeployQueued, core.DeployCancelled, "superseded by "+d.ID, m.now())
			if err != nil && !errors.Is(err, core.ErrConflict) {
				return err
			}
			if err == nil {
				if err := tos.AddDeployEvent(ctx, &core.DeployEvent{DeploymentID: o.ID, At: m.now(), Status: core.DeployCancelled, Message: "Cancelled: a newer deployment was queued"}); err != nil {
					return err
				}
			}
		}
		return tos.AddDeployEvent(ctx, &core.DeployEvent{DeploymentID: d.ID, At: m.now(), Status: core.DeployQueued, Message: msg})
	})
	if err != nil {
		return err
	}
	if m.d.Notifier != nil {
		m.d.Notifier.DeploymentStatus(os.OrgID(), d.ID, core.DeployQueued)
	}
	return nil
}

func (m *Manager) kick() {
	if m.d.Deploys != nil {
		m.d.Deploys.Kick()
	}
}

func (m *Manager) routesChanged(ctx context.Context) {
	m.hosts.invalidate()
	if m.d.Routes != nil {
		if err := m.d.Routes.RefreshRoutes(ctx); err != nil {
			m.log.Warn("refresh routes", "err", err)
		}
	}
	if m.d.Certs != nil {
		m.d.Certs.DomainsChanged()
	}
}

func (m *Manager) notify(orgID, envID string) {
	if m.d.Notifier != nil {
		m.d.Notifier.PreviewChanged(orgID, envID)
	}
}

func shortSHA(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

// deployPreview queues deployments for a preview environment. With rebuild, services built
// from the pull request's repository deploy its head commit. Every other service is started
// only when nothing of it runs in the environment: from the image of its last live deployment
// when there is one (waking, reopening), else with a fresh deployment, so the preview is
// complete. Returns the number of deployments queued.
func (m *Manager) deployPreview(ctx context.Context, os store.OrgStore, env *core.Environment, repo core.RepoRef, rebuild bool, createdBy string) (int, error) {
	org, err := os.Get(ctx)
	if err != nil {
		return 0, err
	}
	svcs, err := os.Services(ctx, env.ProjectID)
	if err != nil {
		return 0, err
	}
	if repo.IsZero() {
		repo = PRRepo(ctx, os, env)
	}
	n, domains := 0, false
	for i := range svcs {
		queued, created, err := m.deployPreviewService(ctx, os, org, env, &svcs[i], repo, rebuild, createdBy)
		if err != nil {
			return n, err
		}
		domains = domains || created
		if queued {
			n++
		}
	}
	if domains {
		m.routesChanged(ctx)
	}
	if n > 0 {
		m.kick()
	}
	return n, nil
}

// deployPreviewService is deployPreview for one service: queued reports a deployment was
// queued, domain that the service got its generated domain (the caller refreshes the routes
// and kicks the queue).
func (m *Manager) deployPreviewService(ctx context.Context, os store.OrgStore, org *core.Org, env *core.Environment, svc *core.Service, repo core.RepoRef, rebuild bool, createdBy string) (queued, domain bool, err error) {
	if svc.Platform != "" {
		return false, false, nil // Platform resources have an independent capability lifecycle
	}
	if svc.Paused {
		return false, false, nil // paused in every environment; ServiceResumed starts it here
	}
	if _, shared, err := databases.SharedPreview(ctx, os, svc); err != nil {
		return false, false, err
	} else if shared {
		return false, false, nil // runs once in the project's preview resource scope, reached through the gateway
	}
	ofPR := OfPR(svc, repo)
	d := &core.Deployment{ServiceID: svc.ID, EnvironmentID: env.ID, Trigger: "pr", CreatedBy: createdBy}
	msg := "Deployment queued for pull request #" + strconv.Itoa(env.PRNumber)
	if !(rebuild && ofPR) {
		busy, err := running(ctx, os, svc.ID, env.ID)
		if err != nil {
			return false, false, err
		}
		if busy {
			return false, false, nil
		}
		src, err := lastImage(ctx, os, svc.ID, env.ID)
		if err != nil {
			return false, false, err
		}
		// Workers are published explicitly. A Git preview may only restore a
		// Worker already published in this environment, never publish its draft.
		if src == nil && (svc.Source.Type == core.SourceWorker || (env.PRNumber == 0 && repo.IsZero() && env.HeadSHA == "")) {
			return false, false, nil
		}
		if src != nil {
			d.Trigger, d.RollbackOf, d.CommitSHA, d.CommitMessage = "wake", src.ID, src.CommitSHA, src.CommitMessage
			msg = "Starting the preview again from the image of deployment " + src.ID
		}
	}
	note, err := PinDeployment(ctx, os, env, svc, d, m.d.Branches)
	if err != nil {
		return false, false, fmt.Errorf("%s: %w", svc.Slug, err)
	}
	msg += note
	domain, err = m.ensureDomain(ctx, os, org, svc, env)
	if err != nil {
		return false, false, fmt.Errorf("domain for %s: %w", svc.Slug, err)
	}
	if err := m.enqueue(ctx, os, d, msg+"."); err != nil {
		return false, domain, err
	}
	return true, domain, nil
}

// running reports whether a service has instances up, or a deployment on its way, in env.
func running(ctx context.Context, os store.OrgStore, serviceID, envID string) (bool, error) {
	insts, err := os.ServiceInstances(ctx, serviceID, envID)
	if err != nil {
		return false, err
	}
	for _, i := range insts {
		if i.State == core.InstanceHealthy || i.State == core.InstanceStarting {
			return true, nil
		}
	}
	ds, err := os.Deployments(ctx, serviceID, envID, 1)
	if err != nil {
		return false, err
	}
	return len(ds) > 0 && !ds[0].Status.Terminal(), nil
}

// lastImage is the newest deployment of a service in env that went live with an image.
func lastImage(ctx context.Context, os store.OrgStore, serviceID, envID string) (*core.Deployment, error) {
	ds, err := os.Deployments(ctx, serviceID, envID, 50)
	if err != nil {
		return nil, err
	}
	for i := range ds {
		if ds[i].Image != "" && (ds[i].Status == core.DeployLive || ds[i].Status == core.DeploySuperseded) {
			return &ds[i], nil
		}
	}
	return nil, nil
}

// copyVariables copies the project's preview_copy_keys from production into env, server side.
// Keys the preview already has are left alone. Nothing else is ever copied (rule 7).
func (m *Manager) copyVariables(ctx context.Context, os store.OrgStore, env *core.Environment) error {
	m.snapshotConfig(ctx, os, env) // project config travels with the variables (fork: once approved)
	keys, err := os.PreviewCopyKeys(ctx, env.ProjectID)
	if err != nil || len(keys) == 0 {
		return err
	}
	if m.d.Secrets == nil {
		return errors.New("cannot copy variables: secrets are not available")
	}
	want := map[string]bool{}
	for _, k := range keys {
		want[k] = true
	}
	envs, err := os.Environments(ctx, env.ProjectID)
	if err != nil {
		return err
	}
	var prod *core.Environment
	for i := range envs {
		if envs[i].Kind == core.EnvProduction {
			prod = &envs[i]
		}
	}
	if prod == nil {
		return nil
	}
	src, err := os.Variables(ctx, prod.ID)
	if err != nil {
		return err
	}
	have, err := os.Variables(ctx, env.ID)
	if err != nil {
		return err
	}
	exists := map[string]bool{}
	for _, v := range have {
		exists[v.ServiceID+"|"+v.Key] = true
	}
	return m.d.Store.Tx(ctx, func(st store.Store) error {
		tos := st.Org(os.OrgID())
		for i := range src {
			v := &src[i]
			if !want[v.Key] || exists[v.ServiceID+"|"+v.Key] {
				continue
			}
			dst := &core.Variable{OrgID: os.OrgID(), ProjectID: env.ProjectID, EnvironmentID: env.ID, ServiceID: v.ServiceID,
				Key: v.Key, BuildTime: v.BuildTime, UpdatedBy: "preview-copy", UpdatedAt: m.now()}
			if err := m.d.Secrets.Reencrypt(ctx, v, dst); err != nil {
				return err
			}
			if err := tos.SetVariable(ctx, dst); err != nil {
				return err
			}
		}
		return nil
	})
}

// lockLifecycle serializes destructive cleanup with resume/webhook changes in a project.
// Release may be called early before quota eviction, then again by defer.
func (m *Manager) lockLifecycle(project string) func() {
	m.mu.Lock()
	if m.lifecycleLocks == nil {
		m.lifecycleLocks = map[string]*sync.Mutex{}
	}
	l := m.lifecycleLocks[project]
	if l == nil {
		l = &sync.Mutex{}
		m.lifecycleLocks[project] = l
	}
	m.mu.Unlock()
	l.Lock()
	var once sync.Once
	return func() { once.Do(l.Unlock) }
}

// lockPush serializes the pushes of one repository. Release may be called early, then again
// by defer. Entries are evicted once the last holder/waiter unlocks so arbitrary repo IDs
// cannot grow pushLocks without bound.
func (m *Manager) lockPush(orgID string, repo core.RepoRef) func() {
	key := orgID + "|" + repo.Connection + "|" + strconv.FormatInt(repo.ID, 10)
	m.mu.Lock()
	if m.pushLocks == nil {
		m.pushLocks = map[string]*refLock{}
	}
	l := m.pushLocks[key]
	if l == nil {
		l = &refLock{}
		m.pushLocks[key] = l
	}
	l.refs++
	m.mu.Unlock()
	l.mu.Lock()
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			l.refs--
			if l.refs == 0 {
				delete(m.pushLocks, key)
			}
			m.mu.Unlock()
			l.mu.Unlock()
		})
	}
}
