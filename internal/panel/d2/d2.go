// Package d2 manages a project's visible D2 database service and its bindings.
package d2

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilityscope"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/quota"
	"github.com/evumi/berth/internal/panel/store"
)

const Platform = core.PlatformD2

const kind = "libsql"

var (
	ErrDisabled = fmt.Errorf("the project database is not enabled: %w", core.ErrNotFound)
	ErrDeleting = fmt.Errorf("the project database is being deleted: %w", core.ErrConflict)
)

type Databases interface {
	Create(ctx context.Context, st store.Store, orgID string, svc *core.Service, opt databases.CreateOptions) error
	LinkIn(ctx context.Context, st store.Store, orgID, databaseID, serviceID, by string) error
}

type Teardown interface {
	DeleteService(ctx context.Context, orgID, id string) (*core.TeardownReport, error)
}

type Kicker interface{ Kick() }

type Manager struct {
	Store     store.Store
	Databases Databases
	Teardown  Teardown
	Deploys   Kicker
	Now       func() time.Time
	// Quota checks the org's service quota for the database about to be created (nil: none).
	Quota func(ctx context.Context, os store.OrgStore, svc *core.Service) error

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// View is the project database as the API shows it.
type View struct {
	Enabled bool `json:"enabled"`
	// Status and Environment describe the environment the request asked for (production by default).
	Status       string      `json:"status"` // disabled | provisioning | ready | failed | deleting
	Environment  string      `json:"environment"`
	Environments []EnvStatus `json:"environments"`
	Bindings     []Binding   `json:"bindings"`
	EnvKeys      []string    `json:"env_keys"`
	// OwnerServiceID is set when the database was created with that service and goes with it.
	OwnerServiceID string `json:"owner_service_id,omitempty"`
}

type EnvStatus struct {
	EnvironmentID string `json:"environment_id"`
	Name          string `json:"name"`
	Kind          string `json:"kind"`
	Status        string `json:"status"`
}

type Binding struct {
	ServiceID string `json:"service_id"`
	Name      string `json:"service_name"`
	Locked    bool   `json:"locked"`
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now().UTC()
	}
	return time.Now().UTC()
}

func (m *Manager) lock(org, project string) func() {
	m.mu.Lock()
	if m.locks == nil {
		m.locks = map[string]*sync.Mutex{}
	}
	k := org + "/" + project
	l := m.locks[k]
	if l == nil {
		l = &sync.Mutex{}
		m.locks[k] = l
	}
	m.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// scope resolves the project environment (production when envID is empty).
func (m *Manager) scope(ctx context.Context, orgID, projectID, envID string) (store.OrgStore, *core.Environment, error) {
	os := m.Store.Org(orgID)
	p, err := os.Project(ctx, projectID)
	if err != nil {
		return nil, nil, err
	}
	if p.Deleting {
		return nil, nil, core.ErrNotFound
	}
	env, err := capabilityscope.Resolve(ctx, os, projectID, envID)
	if err != nil {
		return nil, nil, err
	}
	if env.ProjectID != projectID || env.Status.RemovesData() {
		return nil, nil, core.ErrNotFound
	}
	return os, env, nil
}

func productionEnv(ctx context.Context, os store.OrgStore, projectID string) (*core.Environment, error) {
	es, err := os.Environments(ctx, projectID)
	if err != nil {
		return nil, err
	}
	for i := range es {
		if es[i].Kind == core.EnvProduction {
			return &es[i], nil
		}
	}
	return nil, core.ErrNotFound
}

func (m *Manager) find(ctx context.Context, os store.OrgStore, projectID string) (*core.Service, error) {
	svcs, err := os.Services(ctx, projectID)
	if err != nil {
		return nil, err
	}
	for i := range svcs {
		if svcs[i].Platform == Platform {
			return &svcs[i], nil
		}
	}
	return nil, nil
}

// live is the project's database when it exists and is not being deleted.
func (m *Manager) live(ctx context.Context, os store.OrgStore, projectID string) (*core.Service, error) {
	svc, err := m.find(ctx, os, projectID)
	switch {
	case err != nil:
		return nil, err
	case svc == nil:
		return nil, ErrDisabled
	case svc.Deleting:
		return nil, ErrDeleting
	}
	return svc, nil
}

func (m *Manager) spec(projectID string) (*core.Service, error) {
	s := &core.Service{
		ProjectID: projectID,
		Name:      "D2",
		Slug:      "berth-d2-" + ids.Random(8),
		Platform:  Platform,
		Source:    core.Source{Type: core.SourceDatabase, DatabaseKind: kind},
		CreatedAt: m.now(),
	}
	s.Defaults()
	if err := databases.Normalize(s); err != nil {
		return nil, err
	}
	return s, nil
}

func (m *Manager) deploy(ctx context.Context, os store.OrgStore, serviceID, envID, by string) error {
	ds, err := os.Deployments(ctx, serviceID, envID, 1)
	if err != nil {
		return err
	}
	if len(ds) > 0 && (ds[0].Status == core.DeployLive || !ds[0].Status.Terminal()) {
		return nil
	}
	return os.CreateDeployment(ctx, &core.Deployment{ID: ids.New(ids.Deployment), ServiceID: serviceID, EnvironmentID: envID,
		Trigger: "manual", Status: core.DeployQueued, CreatedBy: by, CreatedAt: m.now()})
}

// deployAll starts the production and durable shared-preview databases independently of
// application preview lifetimes.
func (m *Manager) deployAll(ctx context.Context, os store.OrgStore, db *core.Service, by string) error {
	preview, err := capabilityscope.Preview(ctx, os, db.ProjectID)
	if err != nil {
		return err
	}
	prod, err := productionEnv(ctx, os, db.ProjectID)
	if err != nil {
		return err
	}
	envs := []core.Environment{*prod, *preview}
	deployed := false
	for _, e := range envs {
		if e.Kind != core.EnvProduction && e.Status != core.EnvActive {
			continue
		}
		if err := m.deploy(ctx, os, db.ID, e.ID, by); err != nil {
			return err
		}
		deployed = deployed || e.Kind == core.EnvProduction
	}
	if !deployed {
		return fmt.Errorf("project %s has no production environment: %w", db.ProjectID, core.ErrNotFound)
	}
	return nil
}

func (m *Manager) kick() {
	if m.Deploys != nil {
		m.Deploys.Kick()
	}
}

// Enable provisions the project's database when it has none. It is idempotent.
func (m *Manager) Enable(ctx context.Context, orgID, projectID, by string) (*View, error) {
	defer m.lock(orgID, projectID)()
	os, prod, err := m.scope(ctx, orgID, projectID, "")
	if err != nil {
		return nil, err
	}
	existing, err := m.find(ctx, os, projectID)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		if existing.Deleting {
			return nil, ErrDeleting
		}
		if err := m.deployAll(ctx, os, existing, by); err != nil {
			return nil, err
		}
		return m.view(ctx, os, existing, prod)
	}
	s, err := m.spec(projectID)
	if err != nil {
		return nil, err
	}
	unlockQuota := quota.Lock(orgID)
	defer unlockQuota()
	existing, err = m.find(ctx, os, projectID)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		if existing.Deleting {
			return nil, ErrDeleting
		}
		if err := m.deployAll(ctx, os, existing, by); err != nil {
			return nil, err
		}
		return m.view(ctx, os, existing, prod)
	}
	if m.Quota != nil {
		if err := m.Quota(ctx, os, s); err != nil {
			return nil, err
		}
	}
	err = m.Store.Tx(ctx, func(tx store.Store) error {
		if err := m.Databases.Create(ctx, tx, orgID, s, databases.CreateOptions{UpdatedBy: by}); err != nil {
			return err
		}
		return m.deployAll(ctx, tx.Org(orgID), s, by)
	})
	if err != nil {
		return nil, err
	}
	m.kick()
	return m.view(ctx, os, s, prod)
}

// Disable removes the bindings (and their variables), then tears the database down. Retrying
// after a failed teardown is safe: a service stuck in deleting is found and torn down again.
func (m *Manager) Disable(ctx context.Context, orgID, projectID string) error {
	defer m.lock(orgID, projectID)()
	os, _, err := m.scope(ctx, orgID, projectID, "")
	if err != nil {
		return err
	}
	existing, err := m.find(ctx, os, projectID)
	if err != nil || existing == nil {
		return err
	}
	// A database created with a service lives and dies with it.
	if existing.OwnerServiceID != "" {
		return core.ErrConflict
	}
	linksForDisable, err := os.ServiceLinks(ctx, existing.ID)
	if err != nil {
		return err
	}
	if len(linksForDisable) > 0 {
		svcs, err := os.Services(ctx, projectID)
		if err != nil {
			return err
		}
		byID := make(map[string]*core.Service, len(svcs))
		for i := range svcs {
			byID[svcs[i].ID] = &svcs[i]
		}
		for _, l := range linksForDisable {
			s := byID[l.ServiceID]
			if s == nil {
				s, err = os.Service(ctx, l.ServiceID)
				if err != nil {
					return err
				}
			}
			if s.Source.Type == core.SourceWorker {
				return core.ErrConflict
			}
		}
	}
	if m.Teardown == nil {
		return errors.New("d2: no teardown configured")
	}
	// Attach runs under the quota lock only: the tombstone goes on first so it cannot link a
	// service between reading the links and the delete.
	unlockQuota := quota.Lock(orgID)
	err = os.MarkServiceDeleting(ctx, existing.ID)
	var links []store.ServiceLink
	if err == nil {
		links, err = os.ServiceLinks(ctx, existing.ID)
	}
	unlockQuota()
	if err != nil {
		return err
	}
	err = m.Store.Tx(ctx, func(tx store.Store) error {
		for _, l := range links {
			if err := m.unbindIn(ctx, tx.Org(orgID), existing, l.ServiceID); err != nil && !errors.Is(err, core.ErrNotFound) {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	_, err = m.Teardown.DeleteService(ctx, orgID, existing.ID)
	return err
}

// Bind links serviceID to the project's database. Binding twice is a no-op.
func (m *Manager) Bind(ctx context.Context, orgID, projectID, serviceID, by string) error {
	defer m.lock(orgID, projectID)()
	os, _, err := m.scope(ctx, orgID, projectID, "")
	if err != nil {
		return err
	}
	db, err := m.live(ctx, os, projectID)
	if err != nil {
		return err
	}
	target, err := os.Service(ctx, serviceID)
	if err != nil {
		return err
	}
	if target.ProjectID != projectID || target.Platform != "" || target.Deleting {
		return fmt.Errorf("service %s: %w", serviceID, core.ErrNotFound)
	}
	if databases.IsDatabase(target) {
		return fmt.Errorf("%s is a database; bind applications: %w", target.Name, core.ErrInvalid)
	}
	links, err := os.ServiceLinks(ctx, db.ID)
	if err != nil {
		return err
	}
	if linked(links, serviceID) {
		return nil
	}
	return m.Store.Tx(ctx, func(tx store.Store) error {
		return m.Databases.LinkIn(ctx, tx, orgID, db.ID, serviceID, by)
	})
}

// Unbind removes the link to serviceID and the variables the database gave it, except keys
// another linked database still supplies.
func (m *Manager) Unbind(ctx context.Context, orgID, projectID, serviceID string) error {
	defer m.lock(orgID, projectID)()
	os, _, err := m.scope(ctx, orgID, projectID, "")
	if err != nil {
		return err
	}
	db, err := m.live(ctx, os, projectID)
	if err != nil {
		return err
	}
	target, err := os.Service(ctx, serviceID)
	if err != nil {
		return err
	}
	if db.OwnerServiceID == serviceID || target.Source.Type == core.SourceWorker {
		return core.ErrConflict
	}
	return m.Store.Tx(ctx, func(tx store.Store) error {
		return m.unbindIn(ctx, tx.Org(orgID), db, serviceID)
	})
}

func (m *Manager) unbindIn(ctx context.Context, os store.OrgStore, db *core.Service, serviceID string) error {
	if err := os.DeleteServiceLink(ctx, db.ID, serviceID); err != nil {
		return err
	}
	keep, err := m.keptKeys(ctx, os, db, serviceID)
	if err != nil {
		return err
	}
	envs, err := os.Environments(ctx, db.ProjectID)
	if err != nil {
		return err
	}
	keys := databases.LinkKeys(kind, "")
	for _, e := range envs {
		vars, err := os.Variables(ctx, e.ID)
		if err != nil {
			return err
		}
		for _, v := range vars {
			if v.ServiceID != serviceID || !slices.Contains(keys, v.Key) || keep[v.Key] {
				continue
			}
			if err := os.DeleteVariable(ctx, v.ID); err != nil && !errors.Is(err, core.ErrNotFound) {
				return err
			}
		}
	}
	return nil
}

// keptKeys are the link keys that another live database of the project still gives serviceID.
func (m *Manager) keptKeys(ctx context.Context, os store.OrgStore, db *core.Service, serviceID string) (map[string]bool, error) {
	svcs, err := os.Services(ctx, db.ProjectID)
	if err != nil {
		return nil, err
	}
	keep := map[string]bool{}
	for i := range svcs {
		o := &svcs[i]
		if o.ID == db.ID || o.Deleting || !databases.IsDatabase(o) {
			continue
		}
		links, err := os.ServiceLinks(ctx, o.ID)
		if err != nil {
			return nil, err
		}
		if !linked(links, serviceID) {
			continue
		}
		for _, k := range databases.LinkKeys(o.Source.DatabaseKind, "") {
			keep[k] = true
		}
	}
	return keep, nil
}

// Attach binds serviceID to the project's database inside st, provisioning the database (with
// its first production deployment) when the project has none. The caller commits st and then
// kicks its deploy queue. The manager lock is not taken, because the caller may hold a
// transaction; a concurrent Enable can still race an Attach.
func (m *Manager) Attach(ctx context.Context, st store.Store, orgID, projectID, serviceID, by string) (string, error) {
	os := st.Org(orgID)
	p, err := os.Project(ctx, projectID)
	if err != nil {
		return "", err
	}
	if p.Deleting {
		return "", core.ErrNotFound
	}
	target, err := os.Service(ctx, serviceID)
	if err != nil {
		return "", err
	}
	if target.ProjectID != projectID || target.Platform != "" || target.Deleting {
		return "", fmt.Errorf("service %s: %w", serviceID, core.ErrNotFound)
	}
	if databases.IsDatabase(target) {
		return "", fmt.Errorf("%s is a database; bind applications: %w", target.Name, core.ErrInvalid)
	}
	db, err := m.find(ctx, os, projectID)
	if err != nil {
		return "", err
	}
	if db == nil {
		s, err := m.spec(projectID)
		if err != nil {
			return "", err
		}
		if m.Quota != nil {
			if err := m.Quota(ctx, os, s); err != nil {
				return "", err
			}
		}
		if err := m.Databases.Create(ctx, st, orgID, s, databases.CreateOptions{LinkTo: []string{serviceID}, UpdatedBy: by}); err != nil {
			return "", err
		}
		if err := m.deployAll(ctx, os, s, by); err != nil {
			return "", err
		}
		return s.ID, nil
	}
	if db.Deleting {
		return "", ErrDeleting
	}
	links, err := os.ServiceLinks(ctx, db.ID)
	if err != nil {
		return "", err
	}
	if linked(links, serviceID) {
		return db.ID, nil
	}
	return db.ID, m.Databases.LinkIn(ctx, st, orgID, db.ID, serviceID, by)
}

// Enabled reports whether the project has a live database.
func (m *Manager) Enabled(ctx context.Context, orgID, projectID string) (bool, error) {
	os := m.Store.Org(orgID)
	svc, err := m.find(ctx, os, projectID)
	return svc != nil && !svc.Deleting, err
}

// Target resolves the store, the live database and the environment a query or browse runs in.
// os is the raw store, so the caller must have checked the caller's membership.
func (m *Manager) Target(ctx context.Context, orgID, projectID, envID string) (store.OrgStore, *core.Service, *core.Environment, error) {
	os, env, err := m.scope(ctx, orgID, projectID, envID)
	if err != nil {
		return nil, nil, nil, err
	}
	svc, err := m.live(ctx, os, projectID)
	if err != nil {
		return nil, nil, nil, err
	}
	return os, svc, env, nil
}

// Get returns the project's database status.
func (m *Manager) Get(ctx context.Context, orgID, projectID, envID string) (*View, error) {
	os, env, err := m.scope(ctx, orgID, projectID, envID)
	if err != nil {
		return nil, err
	}
	svc, err := m.find(ctx, os, projectID)
	if err != nil {
		return nil, err
	}
	if svc == nil {
		return &View{Status: "disabled", Environment: env.ID, Environments: []EnvStatus{}, Bindings: []Binding{}, EnvKeys: databases.LinkKeys(kind, "")}, nil
	}
	return m.view(ctx, os, svc, env)
}

func (m *Manager) view(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment) (*View, error) {
	v := &View{Enabled: !svc.Deleting, Status: "provisioning", Environment: env.ID, Environments: []EnvStatus{}, Bindings: []Binding{}, EnvKeys: databases.LinkKeys(kind, ""), OwnerServiceID: svc.OwnerServiceID}
	envs, err := os.Environments(ctx, svc.ProjectID)
	if err != nil {
		return nil, err
	}
	for _, e := range envs {
		if e.Status == core.EnvDeleted || (e.Kind == core.EnvPreview && !e.CapabilityScope) {
			continue
		}
		ds, err := os.Deployments(ctx, svc.ID, e.ID, 5)
		if err != nil {
			return nil, err
		}
		st := deployState(ds)
		v.Environments = append(v.Environments, EnvStatus{EnvironmentID: e.ID, Name: e.Name, Kind: string(e.Kind), Status: st})
		if e.ID == env.ID {
			v.Status = st
		}
	}
	if svc.Deleting {
		v.Status = "deleting"
	}
	links, err := os.ServiceLinks(ctx, svc.ID)
	if err != nil {
		return nil, err
	}
	if len(links) > 0 {
		svcs, err := os.Services(ctx, svc.ProjectID)
		if err != nil {
			return nil, err
		}
		byID := make(map[string]*core.Service, len(svcs))
		for i := range svcs {
			byID[svcs[i].ID] = &svcs[i]
		}
		for _, l := range links {
			t := byID[l.ServiceID]
			if t == nil {
				t, err = os.Service(ctx, l.ServiceID)
				if errors.Is(err, core.ErrNotFound) {
					continue
				}
				if err != nil {
					return nil, err
				}
			}
			v.Bindings = append(v.Bindings, Binding{ServiceID: t.ID, Name: t.Name, Locked: svc.OwnerServiceID == t.ID || t.Source.Type == core.SourceWorker})
		}
	}
	sort.Slice(v.Bindings, func(i, j int) bool {
		if v.Bindings[i].Name != v.Bindings[j].Name {
			return v.Bindings[i].Name < v.Bindings[j].Name
		}
		return v.Bindings[i].ServiceID < v.Bindings[j].ServiceID
	})
	return v, nil
}

// deployState reads newest-first deployments: a failed newest deployment is failed, a live
// deployment anywhere in the window is ready (a redeploy in flight does not hide it), and
// anything else is still provisioning.
func deployState(ds []core.Deployment) string {
	if len(ds) == 0 {
		return "provisioning"
	}
	if ds[0].Status == core.DeployFailed {
		return "failed"
	}
	for _, d := range ds {
		if d.Status == core.DeployLive {
			return "ready"
		}
	}
	return "provisioning"
}

func linked(links []store.ServiceLink, serviceID string) bool {
	return slices.ContainsFunc(links, func(l store.ServiceLink) bool { return l.ServiceID == serviceID })
}
