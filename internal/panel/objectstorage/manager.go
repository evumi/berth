package objectstorage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilityscope"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/quota"
	"github.com/evumi/berth/internal/panel/store"
)

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now().UTC()
	}
	return time.Now().UTC()
}
func (m *Manager) projectLock(org, project string) *sync.RWMutex {
	m.mu.Lock()
	if m.locks == nil {
		m.locks = map[string]*sync.RWMutex{}
	}
	k := org + "/" + project
	l := m.locks[k]
	if l == nil {
		l = &sync.RWMutex{}
		m.locks[k] = l
	}
	m.mu.Unlock()
	return l
}

func (m *Manager) lock(org, project string) func() {
	l := m.projectLock(org, project)
	l.Lock()
	return l.Unlock
}

func (m *Manager) rlock(org, project string) func() {
	l := m.projectLock(org, project)
	l.RLock()
	return l.RUnlock
}

func (m *Manager) scope(ctx context.Context, org, project, env string) (store.OrgStore, *core.Project, *core.Environment, error) {
	os := m.Store.Org(org)
	p, err := os.Project(ctx, project)
	if err != nil {
		return nil, nil, nil, err
	}
	if p.Deleting {
		return nil, nil, nil, core.ErrNotFound
	}
	if env == "" {
		es, e := os.Environments(ctx, project)
		if e != nil {
			return nil, nil, nil, e
		}
		for _, x := range es {
			if x.Kind == core.EnvProduction {
				env = x.ID
				break
			}
		}
	}
	e, err := capabilityscope.Resolve(ctx, os, project, env)
	if err != nil {
		return nil, nil, nil, err
	}
	if e.ProjectID != project || e.Status.RemovesData() {
		return nil, nil, nil, core.ErrNotFound
	}
	return os, p, e, nil
}
func load(ctx context.Context, os store.OrgStore, project string) (*document, error) {
	r, err := os.ObjectStorage(ctx, project)
	if errors.Is(err, core.ErrNotFound) {
		return &document{Version: 1, Status: "none"}, nil
	}
	if err != nil {
		return nil, err
	}
	var d document
	// Version 2 adds standbys and version 3 the cluster; older documents read as ones without.
	if json.Unmarshal(r.Data, &d) != nil || d.Version < 1 || d.Version > 3 {
		return nil, errors.New("invalid stored object storage configuration")
	}
	return &d, nil
}
func (m *Manager) save(ctx context.Context, os store.OrgStore, p string, d *document) error {
	// A document without a cluster stays version 2, so a panel rolled back to a release that does
	// not know clusters still reads every project that never opted in.
	d.Version = 2
	if d.Cluster != nil {
		d.Version = 3
	}
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return os.PutObjectStorage(ctx, &store.ProjectObjectStorage{ProjectID: p, Data: b, UpdatedAt: m.now()})
}
func (m *Manager) seal(ctx context.Context, org, id string, c credential) (sealed, error) {
	if m.Box == nil {
		return sealed{}, unavailable()
	}
	b, err := json.Marshal(c)
	if err != nil {
		return sealed{}, err
	}
	ct, n, err := m.Box.SealOrgSecret(ctx, org, secretPurpose, id, b)
	return sealed{ID: id, Cipher: ct, Nonce: n}, err
}
func (m *Manager) open(ctx context.Context, org string, s sealed) (credential, error) {
	if m.Box == nil {
		return credential{}, unavailable()
	}
	b, err := m.Box.OpenOrgSecret(ctx, org, secretPurpose, s.ID, s.Cipher, s.Nonce)
	if err != nil {
		return credential{}, unavailable()
	}
	var c credential
	if json.Unmarshal(b, &c) != nil || c.AccessKey == "" || c.SecretKey == "" {
		return c, unavailable()
	}
	return c, nil
}

func (m *Manager) hostname(ctx context.Context, os store.OrgStore, p *core.Project, e *core.Environment) string {
	o, err := os.Get(ctx)
	if err != nil {
		return ""
	}
	trim := func(s string) string {
		if len(s) > 63 {
			s = s[:63]
		}
		return strings.Trim(s, "-")
	}
	if m.BaseDomain != "" {
		return "s3." + trim(o.Slug) + "." + strings.ToLower(m.BaseDomain)
	}
	if m.PublicIP == "" {
		return ""
	}
	return trim("s3-"+o.Slug) + "." + m.PublicIP + ".sslip.io"
}
func (m *Manager) view(ctx context.Context, os store.OrgStore, p *core.Project, e *core.Environment, d *document) (*View, error) {
	v := &View{OwnerServiceID: d.OwnerServiceID, Enabled: d.Enabled, Ownership: d.Mode, Mode: d.Mode, Status: d.Status, Error: d.Error, ServiceID: d.ServiceID, SourceEnvironmentID: d.SourceEnvironmentID, Region: Region, ForcePathStyle: true, Buckets: []Bucket{}, Bindings: []Binding{}, Replicas: []Replica{}, Candidates: []Candidate{}}
	v.DefaultDomain = d.DefaultDomain
	if v.DefaultDomain == "" {
		if source, err := os.Environment(ctx, d.SourceEnvironmentID); err == nil {
			v.DefaultDomain = m.hostname(ctx, os, p, source)
		}
	}
	v.NodeID, _ = os.VolumeNode(ctx, d.ServiceID, d.SourceEnvironmentID)
	if v.NodeID == "" {
		instances, _ := os.ServiceInstances(ctx, d.ServiceID, d.SourceEnvironmentID)
		for _, i := range instances {
			if i.State == core.InstanceHealthy {
				v.NodeID = i.NodeID
				break
			}
		}
	}
	primary, err := m.endpointHost(ctx, os, d)
	if err != nil {
		return nil, err
	}
	v.PrimaryDomain = primary
	if v.PrimaryDomain != "" {
		v.Endpoint = "https://" + v.PrimaryDomain
	}
	v.ReplicaNodes = []ReplicaNode{}
	nodes, err := m.Store.System().ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	for _, n := range nodes {
		if n.ID == v.NodeID {
			v.NodeName = n.Name
		}
		if n.Worker && n.Status == core.NodeOnline && n.ID != v.NodeID {
			v.ReplicaNodes = append(v.ReplicaNodes, ReplicaNode{ID: n.ID, Name: n.Name})
		}
	}
	sort.Slice(v.ReplicaNodes, func(i, j int) bool { return v.ReplicaNodes[i].Name < v.ReplicaNodes[j].Name })
	v.MigrationNodes = []MigrationNode{}
	if d.Cluster == nil && d.Migration == nil && d.ServiceID != "" {
		for _, n := range nodes {
			if n.Worker && n.Status == core.NodeOnline && !n.Cordoned && n.OfflineState == core.NodeInService {
				v.MigrationNodes = append(v.MigrationNodes, MigrationNode{ID: n.ID, Name: n.Name, Region: n.Region})
			}
		}
		sort.Slice(v.MigrationNodes, func(i, j int) bool { return v.MigrationNodes[i].Name < v.MigrationNodes[j].Name })
	}
	for _, b := range d.Buckets {
		if b.EnvironmentID == e.ID && !b.Retired {
			v.Buckets = append(v.Buckets, b)
		}
	}
	for _, b := range d.Bindings {
		if b.EnvironmentID == e.ID && b.Status == "active" {
			v.Bindings = append(v.Bindings, b.Binding)
		}
	}
	for _, r := range d.Replicas {
		if r.EnvironmentID == e.ID && !r.Retired {
			v.Replicas = append(v.Replicas, r.Replica)
		}
	}
	v.Standbys = m.standbyViews(ctx, d)
	v.LastFailover = d.LastFailover
	if d.Cluster != nil {
		v.Cluster = m.clusterView(ctx, os, p.ID, d)
	} else if d.Migration != nil {
		v.Cluster = m.migrationView(ctx, os, p.ID, d)
	}
	if d.Archive != nil {
		v.Archive = m.archiveView(ctx, os, d)
	}
	v.EdgeHosts = m.edgeHosts(ctx, os, p.ID, d)
	svcs, err := os.Services(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	for _, s := range svcs {
		if s.Platform == "" && strings.Contains(strings.ToLower(s.Source.Image), "vaults3") {
			v.Candidates = append(v.Candidates, Candidate{ServiceID: s.ID, Name: s.Name, Image: s.Source.Image})
		}
	}
	return v, nil
}
func (m *Manager) Get(ctx context.Context, org, project, env string) (*View, error) {
	unlock := m.rlock(org, project)
	defer unlock()
	os, p, e, err := m.scope(ctx, org, project, env)
	if err != nil {
		return nil, err
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		return nil, err
	}
	return m.view(ctx, os, p, e, d)
}

func (m *Manager) Enable(ctx context.Context, org, project, env string, in EnableInput, by string) (*View, error) {
	unlock := m.lock(org, project)
	defer unlock()
	os, p, e, err := m.scope(ctx, org, project, env)
	if err != nil {
		return nil, err
	}
	if err := validateOwner(ctx, os, project, in.OwnerServiceID); err != nil {
		return nil, err
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		return nil, err
	}
	if d.ServiceID != "" {
		if err := validateOwner(ctx, os, project, d.OwnerServiceID); err != nil {
			return nil, err
		}
		if in.Mode != "" && in.Mode != d.Mode {
			return nil, invalid("mode", "Re-enable this project's existing storage using its original ownership mode.")
		}
		if in.ServiceID != "" && in.ServiceID != d.ServiceID {
			return nil, invalid("service_id", "Unlink the existing storage before selecting another service.")
		}
		if _, err := os.Service(ctx, d.ServiceID); err != nil {
			return nil, err
		}
		if d.Mode == "attached" && (in.AccessKey != "" || in.SecretKey != "") {
			if in.AccessKey == "" || in.SecretKey == "" {
				return nil, invalid("secret_key", "Provide both administrator credentials.")
			}
			updated := *d
			updated.Admin, err = m.seal(ctx, org, project+"/admin", credential{in.AccessKey, in.SecretKey})
			if err != nil {
				return nil, err
			}
			c, err := m.primary(ctx, os, &updated)
			if err != nil {
				return nil, err
			}
			if err = c.Verify(ctx); err != nil {
				return nil, upstreamError(err)
			}
			d.Admin = updated.Admin
		}
		d.Enabled = true
		if d.Status == "disabled" {
			d.Status = "provisioning"
		}
		if err = m.saveCapability(ctx, org, p.ID, d); err != nil {
			return nil, err
		}
		if d.Mode == "managed" {
			deps, err := os.Deployments(ctx, d.ServiceID, d.SourceEnvironmentID, 1)
			if err != nil {
				return nil, err
			}
			if len(deps) > 0 && deps[0].Status == core.DeployFailed {
				dep := &core.Deployment{ID: ids.New(ids.Deployment), ServiceID: d.ServiceID, EnvironmentID: d.SourceEnvironmentID, Trigger: "manual", Status: core.DeployQueued, CreatedBy: by, CreatedAt: m.now()}
				if err = os.CreateDeployment(ctx, dep); err != nil {
					return nil, err
				}
				d.Status = "provisioning"
				d.Error = ""
				if err = m.save(ctx, os, p.ID, d); err != nil {
					return nil, err
				}
				if m.Deploys != nil {
					m.Deploys.Kick()
				}
			}
		}
		if err = m.ensureDomain(ctx, org, os, p, e, d); err != nil {
			return nil, err
		}
		return m.view(ctx, os, p, e, d)
	}
	if in.Mode == "" {
		in.Mode = "managed"
	}
	if in.Mode != "managed" && in.Mode != "attached" {
		return nil, invalid("mode", "Choose managed or attached storage.")
	}
	if in.Mode == "attached" {
		_, _, prod, err := m.scope(ctx, org, project, "")
		if err != nil {
			return nil, err
		}
		s, err := os.Service(ctx, in.ServiceID)
		if err != nil {
			return nil, err
		}
		if s.ProjectID != project || s.Platform != "" {
			return nil, core.ErrNotFound
		}
		if s.Port <= 0 {
			return nil, invalid("service_id", "The storage service needs an HTTP port.")
		}
		if in.AccessKey == "" || in.SecretKey == "" {
			return nil, invalid("secret_key", "Administrator credentials are required to verify this instance.")
		}
		d = &document{Version: 1, Enabled: true, Mode: in.Mode, ServiceID: s.ID, SourceEnvironmentID: prod.ID, Status: "ready"}
		d.Admin, err = m.seal(ctx, org, project+"/admin", credential{in.AccessKey, in.SecretKey})
		if err != nil {
			return nil, err
		}
		c, err := m.primary(ctx, os, d)
		if err != nil {
			return nil, err
		}
		if err = c.Verify(ctx); err != nil {
			return nil, upstreamError(err)
		}
		names, err := c.Buckets(ctx)
		if err != nil {
			return nil, upstreamError(err)
		}
		for _, name := range names {
			settings, err := c.ReadSettings(ctx, name)
			if err != nil {
				return nil, upstreamError(err)
			}
			d.Buckets = append(d.Buckets, Bucket{ID: ids.New("bkt"), Name: name, EnvironmentID: prod.ID, CreatedAt: m.now(), BucketSettings: settings})
		}
		if err = m.saveCapability(ctx, org, p.ID, d); err != nil {
			return nil, err
		}
	} else {
		// A managed source always lives in production. Previews receive scoped buckets and
		// credentials rather than a cloned source or the production administrator secret.
		_, _, prod, err := m.scope(ctx, org, project, "")
		if err != nil {
			return nil, err
		}
		d = &document{OwnerServiceID: in.OwnerServiceID, Version: 1, Enabled: true, Mode: in.Mode, SourceEnvironmentID: prod.ID, Status: "provisioning"}
		d.Admin, err = m.seal(ctx, org, project+"/admin", credential{"berth-" + ids.Random(20), ids.Random(48)})
		if err != nil {
			return nil, err
		}
		organization, err := os.Get(ctx)
		if err != nil {
			return nil, err
		}
		s := m.serviceSpec(project, "S3 object storage", organization.Slug)
		d.ServiceID = s.ID
		if err = m.createManaged(ctx, org, project, prod.ID, in.NodeID, by, s, d); err != nil {
			return nil, err
		}
	}
	if err = m.ensureDomain(ctx, org, os, p, e, d); err != nil {
		return nil, err
	}
	return m.view(ctx, os, p, e, d)
}

func (m *Manager) ensureDomain(ctx context.Context, org string, os store.OrgStore, p *core.Project, e *core.Environment, d *document) error {
	if m.EnsureDomain == nil {
		return nil
	}
	s, err := os.Service(ctx, d.ServiceID)
	if err != nil {
		return err
	}
	source, err := os.Environment(ctx, d.SourceEnvironmentID)
	if err != nil {
		return err
	}
	hostname, err := m.EnsureDomain(ctx, org, s, source)
	if err != nil {
		return err
	}
	// Keep existing clients on the previous address until the new certificate is deployed.
	prevPrimary, prevDefault := d.PrimaryDomain, d.DefaultDomain
	if d.PrimaryDomain == "" {
		d.PrimaryDomain = d.DefaultDomain
		if d.PrimaryDomain == "" {
			d.PrimaryDomain = hostname
		}
	}
	d.DefaultDomain = hostname
	if d.PrimaryDomain == prevPrimary && d.DefaultDomain == prevDefault {
		return nil
	}
	return m.save(ctx, os, p.ID, d)
}
func (m *Manager) serviceSpec(project, name, orgSlug string) *core.Service {
	s := &core.Service{ID: ids.NewService(orgSlug), ProjectID: project, Name: name, Slug: "berth-s3-" + ids.Random(8), Source: core.Source{Type: core.SourceImage, Image: m.Image}, Port: 9000, Public: true, Replicas: 1, Stateful: true, Strategy: core.StrategyRecreate, Platform: Platform, Resources: core.Resources{CPUMilli: 500, MemoryMB: 512}, Volumes: []core.Volume{{Name: "data", MountPath: "/data"}, {Name: "metadata", MountPath: "/metadata"}}, Health: core.HealthCheck{Path: "/ready", StartTimeoutSecs: 120}, StopGrace: 35, CreatedAt: m.now()}
	s.Defaults()
	return s
}
func (m *Manager) createManaged(ctx context.Context, org, project, env, node, by string, s *core.Service, d *document) error {
	quotaUnlock := quota.Lock(org)
	defer quotaUnlock()
	if m.Image == "" {
		return unavailable()
	}
	if node != "" {
		n, err := m.Store.System().Node(ctx, node)
		if err != nil {
			return err
		}
		if !n.Worker || n.Status != core.NodeOnline {
			return invalid("node_id", "Choose an online worker node.")
		}
	}
	if m.Quota != nil {
		if err := m.Quota(ctx, org, s); err != nil {
			return err
		}
	}
	err := m.Store.Tx(ctx, func(tx store.Store) error {
		os := tx.Org(org)
		if err := os.CreateService(ctx, s); err != nil {
			return err
		}
		if node != "" {
			if err := os.SetVolumeNode(ctx, s.ID, env, node); err != nil {
				return err
			}
		}
		dep := &core.Deployment{ID: ids.New(ids.Deployment), ServiceID: s.ID, EnvironmentID: env, Trigger: "manual", Status: core.DeployQueued, CreatedBy: by, CreatedAt: m.now()}
		if err := os.CreateDeployment(ctx, dep); err != nil {
			return err
		}
		if err := os.SetProjectCapability(ctx, project, core.CapabilityStorage, d.Enabled, by, m.now()); err != nil {
			return err
		}
		return m.save(ctx, os, project, d)
	})
	if err == nil && m.Deploys != nil {
		m.Deploys.Kick()
	}
	return err
}

// Disable preserves sources, volumes and object data. Revocation is persisted one key at a
// time so an interrupted request can safely resume; no new source is ever provisioned here.
func (m *Manager) Disable(ctx context.Context, org, project, env string) (*View, error) {
	unlock := m.lock(org, project)
	defer unlock()
	os, p, e, err := m.scope(ctx, org, project, env)
	if err != nil {
		return nil, err
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		return nil, err
	}
	if d.OwnerServiceID != "" {
		return nil, core.ErrConflict
	}
	if d.ServiceID == "" {
		return m.view(ctx, os, p, e, d)
	}
	if d.Migration != nil {
		return nil, conflict("A migration of this storage is running. Cancel it before disabling storage.")
	}
	if m.hasProjectUpload(org, project) {
		return nil, conflict("An object upload is in progress. Wait for it to finish before disabling storage.")
	}
	if err := m.checkStaticNotBound(ctx, os, org, project); err != nil {
		return nil, err
	}
	m.mu.Lock()
	for key, cancel := range m.cancels {
		if strings.HasPrefix(key, org+"/"+project+"/") {
			cancel()
		}
	}
	m.mu.Unlock()
	var c Client
	needsSource := false
	for _, b := range d.Bindings {
		needsSource = needsSource || b.Status != "revoked"
	}
	for _, b := range d.Buckets {
		needsSource = needsSource || b.Public
	}
	if needsSource {
		c, err = m.primary(ctx, os, d)
		if err != nil {
			return nil, err
		}
	}
	for i := range d.Bindings {
		b := &d.Bindings[i]
		if b.Status == "revoked" {
			continue
		}
		if err = m.revokeBinding(ctx, org, c, b); err != nil {
			return nil, err
		}
		b.Status = "revoked"
		if err = m.save(ctx, os, p.ID, d); err != nil {
			return nil, err
		}
	}
	// Standby keys are revoked best effort; reconcile retries what an unreachable standby kept.
	m.revokeMembers(ctx, os, d)
	for i := range d.Buckets {
		b := &d.Buckets[i]
		if !b.Public {
			continue
		}
		settings := b.BucketSettings
		settings.Public = false
		if err = c.Settings(ctx, b.Name, settings); err != nil {
			return nil, upstreamError(err)
		}
		b.Public = false
		if err = m.save(ctx, os, p.ID, d); err != nil {
			return nil, err
		}
	}
	d.Enabled = false
	d.Status = "disabled"
	d.Error = ""
	if err = m.saveCapability(ctx, org, p.ID, d); err != nil {
		return nil, err
	}
	return m.view(ctx, os, p, e, d)
}
func enabled(d *document) error {
	if !d.Enabled {
		return &Error{http.StatusNotFound, "capability_disabled", "Object storage is disabled.", ""}
	}
	return nil
}
func upstreamError(err error) error {
	if err == nil {
		return nil
	}
	if e, ok := errors.AsType[*Error](err); ok {
		return e
	}
	return &Error{http.StatusBadGateway, "storage_unavailable", "The object storage request failed. Check the service and its credentials.", ""}
}

// ResolveBucket is the routing/API seam. It never returns credentials or cross-environment
// bucket records, even though all environments can share a storage process.
func (m *Manager) ResolveBucket(ctx context.Context, org, project, env, id string) (*Bucket, error) {
	unlock := m.rlock(org, project)
	defer unlock()
	os, _, e, err := m.scope(ctx, org, project, env)
	if err != nil {
		return nil, err
	}
	d, err := load(ctx, os, project)
	if err != nil {
		return nil, err
	}
	if err = enabled(d); err != nil {
		return nil, err
	}
	return bucket(d, e.ID, id)
}
func bucket(d *document, env, id string) (*Bucket, error) {
	for i := range d.Buckets {
		if d.Buckets[i].ID == id && d.Buckets[i].EnvironmentID == env && !d.Buckets[i].Retired {
			return &d.Buckets[i], nil
		}
	}
	return nil, fmt.Errorf("bucket: %w", core.ErrNotFound)
}

func (m *Manager) saveCapability(ctx context.Context, org, project string, d *document) error {
	return m.Store.Tx(ctx, func(tx store.Store) error {
		os := tx.Org(org)
		if err := os.SetProjectCapability(ctx, project, core.CapabilityStorage, d.Enabled, "", m.now()); err != nil {
			return err
		}
		return m.save(ctx, os, project, d)
	})
}
