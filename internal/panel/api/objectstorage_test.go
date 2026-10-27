package api

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilities"
	"github.com/evumi/berth/internal/panel/objectstorage"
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
