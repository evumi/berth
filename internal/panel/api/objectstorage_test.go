package api

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilities"
	"github.com/evumi/berth/internal/panel/objectstorage"
	"github.com/evumi/berth/internal/panel/paneldomain"
)

func TestStorageAPIOptInAndScope(t *testing.T) {
	h := newHarness(t, func(d *Deps) {
		d.Capabilities = &capabilities.Manager{Store: d.Store, Box: d.Secrets.(capabilities.Sealer)}
		d.ObjectStorage = &objectstorage.Manager{Store: d.Store, Box: d.Secrets.(objectstorage.Sealer), Image: "example.test/vaults3@sha256:abcd", Deploys: d.Deploys, BaseDomain: "preview.example.test", EnsureDomain: func(context.Context, string, *core.Service, *core.Environment) (string, error) {
			return "s3-shop-production.acme.preview.example.test", nil
		}}
	})
	w := setupWorld(t, h)
	base := "/orgs/" + w.orgA + "/projects/" + w.project
	var v objectstorage.View
	w.owner.must(200, "GET", base+"/storage", nil, &v)
	if v.Enabled || v.ServiceID != "" {
		t.Fatalf("new project provisions storage: %+v", v)
	}
	before, _ := h.db.Org(w.orgA).Services(context.Background(), w.project)
	// Merely visiting either capability page never creates a service.
	w.owner.must(200, "GET", base+"/capabilities", nil, nil)
	after, _ := h.db.Org(w.orgA).Services(context.Background(), w.project)
	if len(after) != len(before) {
		t.Fatal("GET created service")
	}
	var other core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other"}, &other)
	for _, method := range []string{"GET", "PUT"} {
		r := w.owner.do(method, "/orgs/"+other.ID+"/projects/"+w.project+"/storage", map[string]any{"enabled": true})
		if r.status != 404 {
			t.Fatalf("cross org: %d", r.status)
		}
	}
	viewerUser := h.createUser("viewer@example.com", "viewer-pass-123456")
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": viewerUser.Email, "role": "viewer"}, nil)
	viewer := h.login("viewer@example.com", "viewer-pass-123456")
	if r := viewer.do("PUT", base+"/storage", map[string]any{"enabled": true}); r.status != 403 {
		t.Fatalf("viewer provision: %d %s", r.status, r.body)
	}
	w.owner.must(200, "PUT", base+"/capabilities/storage", map[string]any{"enabled": true}, nil)
	w.owner.must(200, "GET", base+"/storage", nil, &v)
	if !v.Enabled || v.Mode != "managed" || v.ServiceID == "" || !strings.HasPrefix(v.DefaultDomain, "s3-") {
		t.Fatalf("managed storage: %+v", v)
	}
	var cv capabilities.View
	w.owner.must(200, "GET", base+"/capabilities", nil, &cv)
	if !cv.Storage.Enabled {
		t.Fatal("capability flag not synchronized")
	}
	w.owner.must(200, "PUT", base+"/storage", map[string]any{"enabled": true}, nil)
	after, _ = h.db.Org(w.orgA).Services(context.Background(), w.project)
	if len(after) != len(before)+1 {
		t.Fatalf("enable is not idempotent: %d", len(after))
	}
	if r := w.owner.do("GET", "/orgs/"+w.orgA+"/services/"+v.ServiceID, nil); r.status != 404 {
		t.Fatalf("managed source exposed: %d", r.status)
	}
	// Storage is visible to quota accounting even when the ordinary service API hides it.
	raw, err := h.db.Org(w.orgA).Service(context.Background(), v.ServiceID)
	if err != nil {
		t.Fatal(err)
	}
	if raw.Platform != core.PlatformStorage || raw.Replicas != 1 || !raw.Stateful {
		t.Fatalf("unsafe source: %+v", raw)
	}
	if h.rec.contains("ciphertext") || h.rec.contains("secret_key") {
		t.Fatal("storage secrets leaked")
	}
}

type storageDomainsFake struct {
	ObjectStorage
	view   objectstorage.View
	bucket objectstorage.Bucket
}

func (f *storageDomainsFake) Get(context.Context, string, string, string) (*objectstorage.View, error) {
	return &f.view, nil
}
func (f *storageDomainsFake) ResolveBucket(_ context.Context, _, _, env, id string) (*objectstorage.Bucket, error) {
	if id != f.bucket.ID || env != "" && env != f.bucket.EnvironmentID {
		return nil, core.ErrNotFound
	}
	return &f.bucket, nil
}
func TestStorageDomainsAreBucketScoped(t *testing.T) {
	f := &storageDomainsFake{}
	h := newHarness(t, func(d *Deps) { d.ObjectStorage = f })
	w := setupWorld(t, h)
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	// Reuse the ordinary service to exercise attachment without exposing unrelated domains.
	f.bucket = objectstorage.Bucket{ID: "bkt_assets", Name: "assets", EnvironmentID: w.prod, BucketSettings: objectstorage.BucketSettings{Public: true}}
	f.view = objectstorage.View{Enabled: true, ServiceID: w.svc, SourceEnvironmentID: w.prod, Buckets: []objectstorage.Bucket{f.bucket}}
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/storage"
	ep := &core.Domain{ServiceID: w.svc, EnvironmentID: w.prod, Hostname: "s3-shop.example.test", StorageEndpoint: true}
	if err := os.CreateDomain(ctx, ep); err != nil {
		t.Fatal(err)
	}
	var d core.Domain
	w.owner.must(201, "POST", base+"/domains", map[string]string{"hostname": "assets.example.test", "bucket": f.bucket.ID}, &d)
	if d.StorageBucket != "assets" || d.EnvironmentID != w.prod {
		t.Fatalf("wrong bucket target: %+v", d)
	}
	var list struct {
		Items []core.Domain `json:"items"`
	}
	w.owner.must(200, "GET", base+"/domains", nil, &list)
	if len(list.Items) != 2 {
		t.Fatalf("unrelated app domain leaked: %+v", list.Items)
	}
	if r := w.owner.do("POST", base+"/domains?environment="+w.preview, map[string]string{"hostname": "preview.example.test", "bucket": f.bucket.ID}); r.status != 404 {
		t.Fatalf("cross-environment bucket: %d", r.status)
	}
	if r := w.owner.do("DELETE", base+"/domains/"+ep.ID, nil); r.status != 422 {
		t.Fatalf("default endpoint removed: %d", r.status)
	}
	if r := w.owner.do("DELETE", "/orgs/"+w.orgA+"/domains/"+ep.ID, nil); r.status != 404 {
		t.Fatalf("default endpoint removed via generic API: %d", r.status)
	}
	w.owner.must(204, "DELETE", base+"/domains/"+d.ID, nil, nil)
}

func TestStorageCustomAPIEndpoints(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, func(d *Deps) {
		st := d.Store
		d.ObjectStorage = &objectstorage.Manager{Store: st, Box: d.Secrets.(objectstorage.Sealer), Image: "example.test/vaults3@sha256:abcd", Deploys: d.Deploys,
			EnsureDomain: func(ctx context.Context, org string, svc *core.Service, env *core.Environment) (string, error) {
				const host = "s3.acme-inc.berth.test"
				ds, err := st.Org(org).Domains(ctx, svc.ID, env.ID)
				if err != nil {
					return "", err
				}
				for _, domain := range ds {
					if domain.Hostname == host {
						return host, nil
					}
				}
				return host, st.Org(org).CreateDomain(ctx, &core.Domain{ServiceID: svc.ID, EnvironmentID: env.ID, Hostname: host, StorageEndpoint: true})
			}}
		d.PanelDomain = paneldomain.New(paneldomain.Config{Store: st.System(), PublicIP: "203.0.113.7", Resolver: mapResolver{"files.example.org": {"203.0.113.7"}}})
	})
	w := setupWorld(t, h)
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/storage"
	var view objectstorage.View
	w.owner.must(200, "PUT", base, map[string]any{"enabled": true}, &view)
	for _, body := range []map[string]string{
		{"kind": "endpoint", "hostname": "tenant.berth.test"},
		{"kind": "endpoint", "hostname": "files.example.org", "bucket": "unexpected"},
		{"kind": "unknown", "hostname": "files.example.org"},
	} {
		w.owner.must(422, "POST", base+"/domains", body, nil)
	}
	var domain core.Domain
	w.owner.must(201, "POST", base+"/domains", map[string]string{"kind": "endpoint", "hostname": "Files.Example.Org."}, &domain)
	if !domain.StorageEndpoint || !domain.StorageCustom || domain.StorageBucket != "" || domain.EnvironmentID != w.prod || domain.Hostname != "files.example.org" {
		t.Fatalf("custom endpoint became a bucket download route: %+v", domain)
	}
	w.owner.must(409, "POST", base+"/domains", map[string]string{"kind": "endpoint", "hostname": domain.Hostname}, nil)
	w.owner.must(409, "PUT", base+"/endpoint", map[string]string{"domain_id": domain.ID}, nil)
	// The certificate gate's verifier has its own backoff: the storage DNS check restarts it.
	cm, chk, _ := fakeDNSManager(h)
	prevCerts := h.s.d.Certs
	h.s.d.Certs = cm
	chk.answer(core.DomainDNS{Status: core.DomainDNSValid, Verification: "direct", Message: "Reaches Berth."})
	var dns paneldomain.DNSResult
	w.owner.must(200, "POST", base+"/domains/"+domain.ID+"/dns-check", nil, &dns)
	if dns.Status != "ok" || dns.Domain != domain.Hostname {
		t.Fatalf("wrong DNS result: %+v", dns)
	}
	if chk.count() != 1 || cm.DomainDNSState(domain) == nil || cm.DomainDNSState(domain).Status != core.DomainDNSValid {
		t.Fatalf("the certificate gate was not re-checked: %d checks, state %+v", chk.count(), cm.DomainDNSState(domain))
	}
	h.s.d.Certs = prevCerts
	w.owner.must(404, "POST", base+"/domains/"+w.domain+"/dns-check", nil, nil)
	domain.CertStatus = "issued"
	must(t, h.db.Org(w.orgA).UpdateDomain(ctx, &domain))
	must(t, h.db.System().UpsertCertificate(ctx, &core.Certificate{ID: "crt_custom_s3", OrgID: w.orgA, ProjectID: w.project,
		Domains: []string{domain.Hostname}, CertPEM: []byte("certificate"), KeyCipher: []byte{1}, KeyNonce: []byte{1},
		NotAfter: time.Now().Add(time.Hour), RenewAfter: time.Now().Add(30 * time.Minute), DNSManaged: true}))
	w.owner.must(200, "PUT", base+"/endpoint", map[string]string{"domain_id": domain.ID}, &view)
	if view.PrimaryDomain != domain.Hostname || view.Endpoint != "https://"+domain.Hostname || view.DefaultDomain == domain.Hostname {
		t.Fatalf("custom selection overwrote default: %+v", view)
	}
	var list struct {
		Items []struct {
			core.Domain
			IsPrimary bool `json:"is_primary"`
			IsDefault bool `json:"is_default"`
		} `json:"items"`
	}
	w.owner.must(200, "GET", base+"/domains", nil, &list)
	primary, defaults := 0, 0
	for _, item := range list.Items {
		if item.IsPrimary {
			primary++
			if item.ID != domain.ID || item.IsDefault {
				t.Fatalf("wrong primary flags: %+v", item)
			}
		}
		if item.IsDefault {
			defaults++
		}
	}
	if primary != 1 || defaults != 1 {
		t.Fatalf("missing endpoint flags: %+v", list)
	}
	w.owner.must(422, "DELETE", base+"/domains/"+domain.ID, nil, nil)
	var alias core.Domain
	w.owner.must(201, "POST", base+"/domains", map[string]string{"kind": "endpoint", "hostname": "alias.example.org"}, &alias)
	w.owner.must(204, "DELETE", base+"/domains/"+alias.ID, nil, nil)
	var other core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other"}, &other)
	otherBase := "/orgs/" + other.ID + "/projects/" + w.project + "/storage"
	w.owner.must(404, "POST", otherBase+"/domains/"+domain.ID+"/dns-check", nil, nil)
	w.owner.must(404, "PUT", otherBase+"/endpoint", map[string]string{"domain_id": domain.ID}, nil)
	viewerUser := h.createUser("storage-viewer@example.com", "storage-viewer-pass-123456")
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": viewerUser.Email, "role": "viewer"}, nil)
	viewer := h.login(viewerUser.Email, "storage-viewer-pass-123456")
	viewer.must(403, "POST", base+"/domains", map[string]string{"kind": "endpoint", "hostname": "viewer.example.org"}, nil)
	viewer.must(403, "PUT", base+"/endpoint", map[string]string{"domain_id": domain.ID}, nil)
	viewer.must(403, "POST", base+"/domains/"+domain.ID+"/dns-check", nil, nil)
}

func TestStorageStandbysAPI(t *testing.T) {
	h := newHarness(t, func(d *Deps) {
		d.Capabilities = &capabilities.Manager{Store: d.Store, Box: d.Secrets.(capabilities.Sealer)}
		d.ObjectStorage = &objectstorage.Manager{Store: d.Store, Box: d.Secrets.(objectstorage.Sealer), Image: "example.test/vaults3@sha256:abcd", Deploys: d.Deploys, BaseDomain: "preview.example.test", EnsureDomain: func(context.Context, string, *core.Service, *core.Environment) (string, error) {
			return "s3-shop-production.acme.preview.example.test", nil
		}}
	})
	w := setupWorld(t, h)
	base := "/orgs/" + w.orgA + "/projects/" + w.project
	w.owner.must(200, "PUT", base+"/capabilities/storage", map[string]any{"enabled": true}, nil)
	standbys := base + "/storage/standbys"
	if r := h.login("member@example.com", "member password").do("PUT", standbys, map[string]any{"nodes": []string{}}); r.status != 403 {
		t.Fatalf("member: %d", r.status)
	}
	if r := w.owner.do("PUT", standbys, map[string]any{}); r.status != 422 || r.errCode() != "invalid" {
		t.Fatalf("no nodes: %d %s", r.status, r.body)
	}
	if r := w.owner.do("PUT", standbys, map[string]any{"nodes": []string{"node_nope"}}); r.status != 422 {
		t.Fatalf("unknown node: %d %s", r.status, r.body)
	}
	if r := w.owner.do("PUT", standbys, map[string]any{"nodes": []string{"a", "b", "c"}}); r.status != 422 {
		t.Fatalf("three nodes: %d %s", r.status, r.body)
	}
	// The read role is the owner's too, and names standby nodes only.
	if r := h.login("member@example.com", "member password").do("PUT", standbys, map[string]any{"nodes": []string{}, "read_nodes": []string{}}); r.status != 403 {
		t.Fatalf("member sets a read role: %d", r.status)
	}
	if r := w.owner.do("PUT", standbys, map[string]any{"nodes": []string{}, "read_nodes": []string{"node_a"}}); r.status != 422 || r.errCode() != "invalid" {
		t.Fatalf("read node that is no standby: %d %s", r.status, r.body)
	}
	var other core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other"}, &other)
	if r := w.owner.do("PUT", "/orgs/"+other.ID+"/projects/"+w.project+"/storage/standbys", map[string]any{"nodes": []string{}, "read_nodes": []string{}}); r.status != 404 {
		t.Fatalf("cross org: %d", r.status)
	}
	var v objectstorage.View
	w.owner.must(200, "PUT", standbys, map[string]any{"nodes": []string{}}, &v)
	if v.Standbys == nil || len(v.Standbys) != 0 {
		t.Fatalf("standbys %+v", v.Standbys)
	}
	var entries list[core.AuditEntry]
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/audit", nil, &entries)
	if !slices.ContainsFunc(entries.Items, func(e core.AuditEntry) bool { return e.Action == "storage.standbys" }) {
		t.Fatal("no standbys audit entry")
	}
}
