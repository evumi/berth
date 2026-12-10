package api

import (
	"context"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilityscope"
	"github.com/evumi/berth/internal/panel/objectstorage"
	"github.com/go-chi/chi/v5"
)

// ObjectStorage is the project storage control plane. Data requests use VaultS3's S3 API.
type ObjectStorage interface {
	Get(context.Context, string, string, string) (*objectstorage.View, error)
	Enable(context.Context, string, string, string, objectstorage.EnableInput, string) (*objectstorage.View, error)
	Disable(context.Context, string, string, string) (*objectstorage.View, error)
	AddEndpoint(context.Context, string, string, string, string) (*core.Domain, error)
	SetPrimaryEndpoint(context.Context, string, string, string, string) (*objectstorage.View, error)
	DeleteEndpoint(context.Context, string, string, string, string) error
	CreateBucket(context.Context, string, string, string, objectstorage.BucketInput, string) (*objectstorage.Bucket, error)
	PatchBucketSettings(context.Context, string, string, string, string, *bool, *[]objectstorage.CORSRule, string) (*objectstorage.Bucket, error)
	ResolveBucket(context.Context, string, string, string, string) (*objectstorage.Bucket, error)
	BucketCache(ctx context.Context, org, project, env, bucket string) (core.StorageBucketCache, error)
	SetBucketCache(ctx context.Context, org, project, env, bucket string, c core.StorageBucketCache) (*objectstorage.Bucket, error)
	ListObjects(context.Context, string, string, string, string, string, string, int) (*objectstorage.ObjectPage, error)
	Upload(context.Context, string, string, string, string, objectstorage.Object, io.Reader, bool) error
	OpenObject(context.Context, string, string, string, string, string) (objectstorage.Object, io.ReadCloser, error)
	Presign(context.Context, string, string, string, string, objectstorage.PresignInput) (*objectstorage.Presigned, error)
	DeleteObjects(context.Context, string, string, string, string, []string) error
	Bind(context.Context, string, string, string, objectstorage.BindingInput, string) (*objectstorage.Binding, error)
	Unbind(context.Context, string, string, string, string) error
	AddReplica(context.Context, string, string, string, objectstorage.ReplicaInput, string) (*objectstorage.Replica, error)
	SyncNow(context.Context, string, string, string, string) error
	RemoveReplica(context.Context, string, string, string, string, bool) error
	SetStandbysRead(ctx context.Context, org, project string, nodes []string, read *[]string, by string) (*objectstorage.View, error)
	SetCluster(ctx context.Context, org, project string, in objectstorage.ClusterInput, by string) (*objectstorage.View, error)
	RemoveMember(ctx context.Context, org, project, member, by string) (*objectstorage.View, error)
	ReplaceMember(ctx context.Context, org, project, member, node, by string) (*objectstorage.View, error)
	RepairCluster(ctx context.Context, org, project, by string) (*objectstorage.View, error)
	// Migrating single-node storage into a cluster and the archive that leaves behind.
	Migrate(ctx context.Context, org, project string, in objectstorage.ClusterInput, by string) (*objectstorage.View, error)
	CancelMigration(ctx context.Context, org, project, by string) (*objectstorage.View, error)
	RollbackArchive(ctx context.Context, org, project, confirm, by string) (*objectstorage.View, error)
	DeleteArchive(ctx context.Context, org, project, confirm, by string) (*objectstorage.View, error)
}

func (s *server) storageRoutes(r chi.Router) {
	arch := s.requireArch
	base := "/projects/{project}/storage"
	r.Get(base, s.getStorage)
	r.With(arch).Put(base, s.putStorage)
	r.With(arch).Post(base+"/buckets", s.createStorageBucket)
	r.With(arch).Patch(base+"/buckets/{bucket}", s.patchStorageBucket)
	// CDN: the cache setting of a public bucket's download domains, and the purge of what the
	// ingress nodes cached for them (docs/EDGE-CACHE.md "Storage hosts").
	r.Get(base+"/buckets/{bucket}/cache", s.getStorageBucketCache)
	r.With(arch).Put(base+"/buckets/{bucket}/cache", s.putStorageBucketCache)
	r.With(arch).Post(base+"/buckets/{bucket}/cache/purge", s.purgeStorageBucketCache)
	r.Get(base+"/buckets/{bucket}/objects", s.listStorageObjects)
	r.With(arch).Put(base+"/buckets/{bucket}/objects/content", s.uploadStorageObject)
	r.With(arch).Get(base+"/buckets/{bucket}/objects/content", s.downloadStorageObject)
	// A signed URL grants data access outside the panel session; viewers cannot mint one.
	r.With(arch).Post(base+"/buckets/{bucket}/presign", s.presignStorageObject)
	r.With(arch).Post(base+"/buckets/{bucket}/objects/delete", s.deleteStorageObjects)
	r.With(arch).Post(base+"/bindings", s.bindStorage)
	r.With(arch).Delete(base+"/bindings/{binding}", s.unbindStorage)
	r.With(arch).Post(base+"/replicas", s.addStorageReplica)
	r.With(arch).Post(base+"/replicas/{replica}/sync", s.syncStorageReplica)
	r.With(arch).Delete(base+"/replicas/{replica}", s.removeStorageReplica)
	r.Get(base+"/domains", s.listStorageDomains)
	r.With(arch).Post(base+"/domains", s.createStorageDomain)
	r.With(arch).Delete(base+"/domains/{domain}", s.deleteStorageDomain)
	r.With(arch).Post(base+"/domains/{domain}/dns-check", s.checkStorageDomainDNS)
	r.With(arch).Put(base+"/endpoint", s.setStorageEndpoint)
	// Standbys add services on other nodes and restart the primary: owners decide.
	r.With(s.mw.RequireRole(core.RoleOwner)).Put(base+"/standbys", s.putStorageStandbys)
	// A storage cluster (docs/proposals/multi-node-object-storage.md): members and operations are
	// project work like the rest of storage, so members decide. Every call is audited without keys.
	r.With(arch).Put(base+"/cluster", s.putStorageCluster)
	r.With(arch).Post(base+"/cluster/members/{member}/remove", s.removeStorageClusterMember)
	r.With(arch).Post(base+"/cluster/members/{member}/replace", s.replaceStorageClusterMember)
	r.With(arch).Post(base+"/cluster/repair", s.repairStorageCluster)
	// Moving single-node storage into a cluster restarts the bound applications and ends their
	// signed URLs, and the archive it leaves holds the old data: owners decide.
	owner := s.mw.RequireRole(core.RoleOwner)
	r.With(owner).Post(base+"/cluster/migrate", s.migrateStorage)
	r.With(owner).Post(base+"/cluster/migrate/cancel", s.cancelStorageMigration)
	r.With(owner).Post(base+"/archive/rollback", s.rollbackStorageArchive)
	r.With(owner).Delete(base+"/archive", s.deleteStorageArchive)
}
func (s *server) storageScope(w http.ResponseWriter, r *http.Request) (org, project, env string, ok bool) {
	org = s.org(r).OrgID()
	project = chi.URLParam(r, "project")
	env = r.URL.Query().Get("environment")
	p, err := s.org(r).Project(r.Context(), project)
	if err == nil && p.Deleting {
		err = core.ErrNotFound
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.ObjectStorage == nil {
		s.writeError(w, r, unavailable("object storage"))
		return
	}
	if env != "" {
		e, err := capabilityscope.Resolve(r.Context(), s.org(r), project, env)
		if err == nil && (e.ProjectID != project || e.Status.RemovesData()) {
			err = core.ErrNotFound
		}
		if err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	ok = true
	return
}
func (s *server) storageResult(w http.ResponseWriter, r *http.Request, status int, v any, err error) {
	if err != nil {
		s.writeError(w, r, quotaError(err))
		return
	}
	if status == http.StatusNoContent {
		noContent(w)
		return
	}
	writeJSON(w, status, v)
}
func (s *server) storageAudit(r *http.Request, action string, meta map[string]any) {
	s.audit(r, s.org(r), "storage."+action, "project:"+chi.URLParam(r, "project"), meta)
}
func (s *server) getStorage(w http.ResponseWriter, r *http.Request) {
	o, p, e, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	v, err := s.d.ObjectStorage.Get(r.Context(), o, p, e)
	s.storageResult(w, r, 200, v, err)
}
func (s *server) putStorage(w http.ResponseWriter, r *http.Request) {
	o, p, e, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	var in struct {
		Enabled *bool `json:"enabled"`
		objectstorage.EnableInput
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if in.Enabled == nil {
		s.writeError(w, r, invalid("enabled", "enabled is required"))
		return
	}
	var v *objectstorage.View
	var err error
	if *in.Enabled {
		v, err = s.d.ObjectStorage.Enable(r.Context(), o, p, e, in.EnableInput, s.user(r).ID)
	} else {
		v, err = s.d.ObjectStorage.Disable(r.Context(), o, p, e)
	}
	if err == nil {
		s.storageAudit(r, "configure", map[string]any{"enabled": *in.Enabled, "mode": v.Mode})
		s.routesChanged(r.Context())
	}
	s.storageResult(w, r, 200, v, err)
}
func (s *server) createStorageBucket(w http.ResponseWriter, r *http.Request) {
	o, p, e, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	var in objectstorage.BucketInput
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	v, err := s.d.ObjectStorage.CreateBucket(r.Context(), o, p, e, in, s.user(r).ID)
	if err == nil {
		s.storageAudit(r, "bucket.create", map[string]any{"bucket": v.ID})
	}
	s.storageResult(w, r, 201, v, err)
}
func (s *server) patchStorageBucket(w http.ResponseWriter, r *http.Request) {
	o, p, e, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "bucket")
	var in struct {
		Public *bool                     `json:"public"`
		CORS   *[]objectstorage.CORSRule `json:"cors"`
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	v, err := s.d.ObjectStorage.PatchBucketSettings(r.Context(), o, p, e, id, in.Public, in.CORS, s.user(r).ID)
	if err == nil {
		s.storageAudit(r, "bucket.settings", map[string]any{"bucket": id, "public": v.Public})
		s.routesChanged(r.Context())
	}
	s.storageResult(w, r, 200, v, err)
}
func (s *server) listStorageObjects(w http.ResponseWriter, r *http.Request) {
	o, p, e, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	limit, err := queryInt(r, "limit", 100, 1, 1000)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	q := r.URL.Query()
	v, err := s.d.ObjectStorage.ListObjects(r.Context(), o, p, e, chi.URLParam(r, "bucket"), q.Get("prefix"), q.Get("cursor"), limit)
	s.storageResult(w, r, 200, v, err)
}
func (s *server) presignStorageObject(w http.ResponseWriter, r *http.Request) {
	o, p, e, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	var in objectstorage.PresignInput
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	v, err := s.d.ObjectStorage.Presign(r.Context(), o, p, e, chi.URLParam(r, "bucket"), in)
	s.storageResult(w, r, 200, v, err)
}
func (s *server) deleteStorageObjects(w http.ResponseWriter, r *http.Request) {
	o, p, e, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	var in struct {
		Keys []string `json:"keys"`
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	err := s.d.ObjectStorage.DeleteObjects(r.Context(), o, p, e, chi.URLParam(r, "bucket"), in.Keys)
	if err == nil {
		s.storageAudit(r, "objects.delete", map[string]any{"bucket": chi.URLParam(r, "bucket"), "count": len(in.Keys)})
	}
	s.storageResult(w, r, 204, nil, err)
}
func (s *server) bindStorage(w http.ResponseWriter, r *http.Request) {
	o, p, e, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	var in objectstorage.BindingInput
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	v, err := s.d.ObjectStorage.Bind(r.Context(), o, p, e, in, s.user(r).ID)
	if err == nil {
		s.storageAudit(r, "binding.create", map[string]any{"service_id": in.ServiceID, "bucket": in.Bucket, "permission": in.Permission})
	}
	s.storageResult(w, r, 201, v, err)
}
func (s *server) unbindStorage(w http.ResponseWriter, r *http.Request) {
	o, p, e, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "binding")
	err := s.d.ObjectStorage.Unbind(r.Context(), o, p, e, id)
	if err == nil {
		s.storageAudit(r, "binding.delete", map[string]any{"binding": id})
	}
	s.storageResult(w, r, 204, nil, err)
}
func (s *server) addStorageReplica(w http.ResponseWriter, r *http.Request) {
	o, p, e, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	var in objectstorage.ReplicaInput
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	v, err := s.d.ObjectStorage.AddReplica(r.Context(), o, p, e, in, s.user(r).ID)
	if err == nil {
		s.storageAudit(r, "replica.create", map[string]any{"id": v.ID, "mode": v.Mode})
	}
	s.storageResult(w, r, 201, v, err)
}
func (s *server) syncStorageReplica(w http.ResponseWriter, r *http.Request) {
	o, p, e, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "replica")
	err := s.d.ObjectStorage.SyncNow(r.Context(), o, p, e, id)
	if err == nil {
		s.storageAudit(r, "replica.sync", map[string]any{"id": id})
	}
	s.storageResult(w, r, 204, nil, err)
}
func (s *server) removeStorageReplica(w http.ResponseWriter, r *http.Request) {
	o, p, e, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "replica")
	err := s.d.ObjectStorage.RemoveReplica(r.Context(), o, p, e, id, false)
	if err == nil {
		s.storageAudit(r, "replica.delete", map[string]any{"id": id})
	}
	s.storageResult(w, r, 204, nil, err)
}

// Domain operations use the raw org-scoped store only after resolving project/storage scope.
// Managed services stay absent from the ordinary service CRUD API.
func (s *server) storageDomains(r *http.Request, o, p, e string) ([]core.Domain, *objectstorage.View, error) {
	v, err := s.d.ObjectStorage.Get(r.Context(), o, p, e)
	if err != nil {
		return nil, nil, err
	}
	out := []core.Domain{}
	if v.ServiceID == "" {
		return out, v, nil
	}
	ds, err := s.storageStore.Org(o).Domains(r.Context(), v.ServiceID, v.SourceEnvironmentID)
	if err != nil {
		return nil, nil, err
	}
	names := map[string]bool{}
	for _, b := range v.Buckets {
		names[b.Name] = true
	}
	for _, d := range ds {
		if d.StorageEndpoint || d.StorageBucket != "" && names[d.StorageBucket] {
			out = append(out, d)
		}
	}
	return out, v, nil
}
func (s *server) listStorageDomains(w http.ResponseWriter, r *http.Request) {
	o, p, e, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	ds, view, err := s.storageDomains(r, o, p, e)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	certificates, err := s.d.Store.System().Certificates(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	type storageDomainView struct {
		domainView
		IsPrimary bool `json:"is_primary"`
		IsDefault bool `json:"is_default"`
	}
	out := []storageDomainView{}
	for _, domain := range domainViews(ds, certificates, p, s.now()) {
		out = append(out, storageDomainView{domain, domain.StorageEndpoint && domain.Hostname == view.PrimaryDomain, domain.StorageEndpoint && domain.Hostname == view.DefaultDomain})
	}
	s.storageResult(w, r, 200, items(out), nil)
}
func (s *server) createStorageDomain(w http.ResponseWriter, r *http.Request) {
	o, p, e, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	if s.demoRestricted(r) {
		s.writeError(w, r, forbidden("custom domains are disabled in demo mode"))
		return
	}
	var in struct {
		Hostname string `json:"hostname"`
		Bucket   string `json:"bucket"`
		Kind     string `json:"kind"`
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(in.Hostname)), ".")
	if !validHostname(host) || s.reservedHost(host) || s.platformHost(host) {
		s.writeError(w, r, invalid("hostname", "Use your own fully qualified hostname outside the platform domain."))
		return
	}
	exists, err := s.d.Store.System().StatusPageCustomDomainExists(r.Context(), host)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if exists {
		s.writeError(w, r, &Error{Status: http.StatusConflict, Code: codeConflict, Message: "this hostname is already in use", Field: "hostname"})
		return
	}
	if in.Kind == "endpoint" {
		if in.Bucket != "" {
			s.writeError(w, r, invalid("bucket", "An S3 API endpoint cannot target a public download bucket."))
			return
		}
		domain, err := s.d.ObjectStorage.AddEndpoint(r.Context(), o, p, e, host)
		if err == nil {
			s.routesChanged(r.Context())
			s.storageAudit(r, "endpoint.create", map[string]any{"hostname": host})
		}
		s.storageResult(w, r, 201, domain, err)
		return
	}
	if in.Kind != "" && in.Kind != "bucket" {
		s.writeError(w, r, invalid("kind", "Choose endpoint or bucket."))
		return
	}
	b, err := s.d.ObjectStorage.ResolveBucket(r.Context(), o, p, e, in.Bucket)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !b.Public {
		s.writeError(w, r, invalid("bucket", "Enable public reads before adding a public bucket domain."))
		return
	}
	v, err := s.d.ObjectStorage.Get(r.Context(), o, p, e)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	d := &core.Domain{ServiceID: v.ServiceID, EnvironmentID: v.SourceEnvironmentID, Hostname: host, StorageBucket: b.Name}
	err = s.storageStore.Org(o).CreateDomain(r.Context(), d)
	if err == nil {
		s.routesChanged(r.Context())
		s.storageAudit(r, "domain.create", map[string]any{"hostname": host, "bucket": b.ID})
	}
	s.storageResult(w, r, 201, d, err)
}
func (s *server) deleteStorageDomain(w http.ResponseWriter, r *http.Request) {
	o, p, e, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	ds, _, err := s.storageDomains(r, o, p, e)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	id := chi.URLParam(r, "domain")
	for _, d := range ds {
		if d.ID != id {
			continue
		}
		if d.StorageEndpoint {
			if !d.StorageCustom {
				s.writeError(w, r, invalid("domain", "Managed storage endpoints cannot be removed."))
				return
			}
			err = s.d.ObjectStorage.DeleteEndpoint(r.Context(), o, p, e, id)
			if err == nil {
				s.routesChanged(r.Context())
				s.storageAudit(r, "endpoint.delete", map[string]any{"id": id})
			}
			s.storageResult(w, r, 204, nil, err)
			return
		}
		err = s.storageStore.Org(o).DeleteDomain(r.Context(), id)
		if err == nil {
			s.routesChanged(r.Context())
			s.storageAudit(r, "domain.delete", map[string]any{"id": id})
		}
		s.storageResult(w, r, 204, nil, err)
		return
	}
	s.writeError(w, r, core.ErrNotFound)
}

func (s *server) setStorageEndpoint(w http.ResponseWriter, r *http.Request) {
	o, p, e, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	var in struct {
		DomainID string `json:"domain_id"`
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if in.DomainID == "" {
		s.writeError(w, r, invalid("domain_id", "Choose an S3 API endpoint."))
		return
	}
	v, err := s.d.ObjectStorage.SetPrimaryEndpoint(r.Context(), o, p, e, in.DomainID)
	if err == nil {
		s.storageAudit(r, "endpoint.select", map[string]any{"id": in.DomainID})
	}
	s.storageResult(w, r, 200, v, err)
}

func (s *server) checkStorageDomainDNS(w http.ResponseWriter, r *http.Request) {
	o, p, e, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	domains, _, err := s.storageDomains(r, o, p, e)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	for _, domain := range domains {
		if domain.ID != chi.URLParam(r, "domain") {
			continue
		}
		if s.d.PanelDomain == nil {
			s.writeError(w, r, unavailable("domain DNS checks"))
			return
		}
		if ok, _ := s.reveals.allow("storage-dns:"+s.user(r).ID, s.now()); !ok {
			s.writeError(w, r, &Error{Status: 429, Code: codeRateLimited, Message: "too many DNS checks"})
			return
		}
		result, err := s.d.PanelDomain.CheckDNS(r.Context(), domain.Hostname)
		if err == nil {
			// The certificate gate has its own checker and backoff (up to an hour): restart it
			// too, or the certificate keeps waiting after the user fixed DNS and checked.
			if m, ok := s.dnsManager(); ok {
				ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
				_, _ = m.RefreshDomainDNS(ctx, domain)
				cancel()
			}
		}
		s.storageResult(w, r, 200, result, err)
		return
	}
	s.writeError(w, r, core.ErrNotFound)
}

func (s *server) putStorageStandbys(w http.ResponseWriter, r *http.Request) {
	o, p, _, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	var in struct {
		Nodes *[]string `json:"nodes"`
		// ReadNodes are the standby nodes that serve reads; absent leaves every role as it is.
		ReadNodes *[]string `json:"read_nodes"`
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if in.Nodes == nil {
		s.writeError(w, r, invalid("nodes", "nodes is required"))
		return
	}
	v, err := s.d.ObjectStorage.SetStandbysRead(r.Context(), o, p, *in.Nodes, in.ReadNodes, s.user(r).ID)
	if err == nil {
		meta := map[string]any{"nodes": *in.Nodes}
		if in.ReadNodes != nil {
			meta["read_nodes"] = *in.ReadNodes
		}
		s.storageAudit(r, "standbys", meta)
	}
	s.storageResult(w, r, 200, v, err)
}

func (s *server) putStorageCluster(w http.ResponseWriter, r *http.Request) {
	o, p, _, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	var in struct {
		Nodes        *[]string `json:"nodes"`
		Replicas     int       `json:"replicas"`
		AllowStretch bool      `json:"allow_stretch"`
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if in.Nodes == nil {
		s.writeError(w, r, invalid("nodes", "nodes is required"))
		return
	}
	v, err := s.d.ObjectStorage.SetCluster(r.Context(), o, p, objectstorage.ClusterInput{Nodes: *in.Nodes, Replicas: in.Replicas, AllowStretch: in.AllowStretch}, s.user(r).ID)
	if err == nil {
		s.storageAudit(r, "cluster", map[string]any{"nodes": *in.Nodes, "replicas": in.Replicas, "allow_stretch": in.AllowStretch})
	}
	s.storageResult(w, r, 200, v, err)
}

func (s *server) removeStorageClusterMember(w http.ResponseWriter, r *http.Request) {
	o, p, _, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	member := chi.URLParam(r, "member")
	v, err := s.d.ObjectStorage.RemoveMember(r.Context(), o, p, member, s.user(r).ID)
	if err == nil {
		s.storageAudit(r, "cluster.remove", map[string]any{"member": member})
	}
	s.storageResult(w, r, 200, v, err)
}

func (s *server) replaceStorageClusterMember(w http.ResponseWriter, r *http.Request) {
	o, p, _, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	var in struct {
		NodeID string `json:"node_id"`
	}
	if r.ContentLength != 0 {
		if err := decode(w, r, &in, defaultBodyLimit); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	member := chi.URLParam(r, "member")
	v, err := s.d.ObjectStorage.ReplaceMember(r.Context(), o, p, member, in.NodeID, s.user(r).ID)
	if err == nil {
		s.storageAudit(r, "cluster.replace", map[string]any{"member": member, "node_id": in.NodeID})
	}
	s.storageResult(w, r, 200, v, err)
}

func (s *server) repairStorageCluster(w http.ResponseWriter, r *http.Request) {
	o, p, _, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	v, err := s.d.ObjectStorage.RepairCluster(r.Context(), o, p, s.user(r).ID)
	if err == nil {
		s.storageAudit(r, "cluster.repair", nil)
	}
	s.storageResult(w, r, 200, v, err)
}

// migrateStorage starts the migration of single-node storage into a cluster, or retries one that
// failed (then the body may be empty).
func (s *server) migrateStorage(w http.ResponseWriter, r *http.Request) {
	o, p, _, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	var in struct {
		Nodes        []string `json:"nodes"`
		Replicas     int      `json:"replicas"`
		AllowStretch bool     `json:"allow_stretch"`
	}
	if err := decodeOptional(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	v, err := s.d.ObjectStorage.Migrate(r.Context(), o, p, objectstorage.ClusterInput{Nodes: in.Nodes, Replicas: in.Replicas, AllowStretch: in.AllowStretch}, s.user(r).ID)
	if err == nil {
		if len(in.Nodes) == 0 {
			s.storageAudit(r, "migrate.retry", nil)
		} else {
			s.storageAudit(r, "migrate", map[string]any{"nodes": in.Nodes, "replicas": in.Replicas, "allow_stretch": in.AllowStretch})
		}
	}
	s.storageResult(w, r, 200, v, err)
}

func (s *server) cancelStorageMigration(w http.ResponseWriter, r *http.Request) {
	o, p, _, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	v, err := s.d.ObjectStorage.CancelMigration(r.Context(), o, p, s.user(r).ID)
	if err == nil {
		s.storageAudit(r, "migrate.cancel", nil)
	}
	s.storageResult(w, r, 200, v, err)
}

// confirmation reads the typed project name from the body (or ?confirm=, for a DELETE).
func confirmation(w http.ResponseWriter, r *http.Request) (string, error) {
	var in struct {
		Confirm string `json:"confirm"`
	}
	if err := decodeOptional(w, r, &in, defaultBodyLimit); err != nil {
		return "", err
	}
	if in.Confirm == "" {
		in.Confirm = r.URL.Query().Get("confirm")
	}
	return in.Confirm, nil
}

func (s *server) rollbackStorageArchive(w http.ResponseWriter, r *http.Request) {
	o, p, _, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	confirm, err := confirmation(w, r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	v, err := s.d.ObjectStorage.RollbackArchive(r.Context(), o, p, confirm, s.user(r).ID)
	if err == nil {
		s.storageAudit(r, "archive.rollback", nil)
	}
	s.storageResult(w, r, 200, v, err)
}

func (s *server) deleteStorageArchive(w http.ResponseWriter, r *http.Request) {
	o, p, _, ok := s.storageScope(w, r)
	if !ok {
		return
	}
	confirm, err := confirmation(w, r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	v, err := s.d.ObjectStorage.DeleteArchive(r.Context(), o, p, confirm, s.user(r).ID)
	if err == nil {
		s.storageAudit(r, "archive.delete", nil)
	}
	s.storageResult(w, r, 200, v, err)
}
