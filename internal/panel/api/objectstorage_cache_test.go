package api

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/objectstorage"
	"github.com/evumi/berth/internal/panel/store"
)

// bucketCacheFake is the storage manager for bucket cache settings: a bucket whose setting the
// API reads and writes through BucketCache and SetBucketCache.
type bucketCacheFake struct {
	storageDomainsFake
	saved []core.StorageBucketCache
}

func (f *bucketCacheFake) ResolveBucket(ctx context.Context, o, p, env, id string) (*objectstorage.Bucket, error) {
	b, err := f.storageDomainsFake.ResolveBucket(ctx, o, p, env, id)
	if err != nil {
		return nil, err
	}
	c := *b
	if n := len(f.saved); n > 0 {
		c.Cache = &f.saved[n-1]
	}
	return &c, nil
}

func (f *bucketCacheFake) BucketCache(ctx context.Context, o, p, env, id string) (core.StorageBucketCache, error) {
	b, err := f.ResolveBucket(ctx, o, p, env, id)
	if err != nil {
		return core.StorageBucketCache{}, err
	}
	if b.Cache != nil {
		return *b.Cache, nil
	}
	return core.DefaultStorageBucketCache(), nil
}

func (f *bucketCacheFake) SetBucketCache(ctx context.Context, o, p, env, id string, c core.StorageBucketCache) (*objectstorage.Bucket, error) {
	b, err := f.ResolveBucket(ctx, o, p, env, id)
	if err != nil {
		return nil, err
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	f.saved = append(f.saved, c)
	b.Cache = &f.saved[len(f.saved)-1]
	return b, nil
}

type purgeFake struct {
	EdgeCacheManager
	hosts    [][]string
	prefixes []string
}

func (f *purgeFake) PurgeHosts(_ context.Context, hosts []string, prefix string) (int, error) {
	if prefix != "" && !strings.HasPrefix(prefix, "/") { // the real manager's rule
		return 0, core.ErrInvalid
	}
	f.hosts = append(f.hosts, hosts)
	f.prefixes = append(f.prefixes, prefix)
	return len(hosts), nil
}

func TestStorageBucketCacheSettingsAPI(t *testing.T) {
	f := &bucketCacheFake{}
	h := newHarness(t, func(d *Deps) { d.ObjectStorage = f })
	w := setupWorld(t, h)
	f.bucket = objectstorage.Bucket{ID: "bkt_assets", Name: "assets", EnvironmentID: w.prod, BucketSettings: objectstorage.BucketSettings{Public: true}}
	f.view = objectstorage.View{Enabled: true, ServiceID: w.svc, SourceEnvironmentID: w.prod, Buckets: []objectstorage.Bucket{f.bucket}}
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/storage/buckets/" + f.bucket.ID + "/cache"
	viewerUser := h.createUser("viewer-cache@example.com", "viewer-pass-123456")
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": viewerUser.Email, "role": "viewer"}, nil)
	viewer := h.login("viewer-cache@example.com", "viewer-pass-123456")

	var v storageBucketCacheView
	r := w.owner.must(200, "GET", base, nil, &v)
	if v.Settings != core.DefaultStorageBucketCache() || !v.Default || !v.Public {
		t.Fatalf("default %+v", v)
	}
	if r.header.Get("Cache-Control") != "no-store" {
		t.Fatal("settings must not be cached by the browser")
	}
	viewer.must(200, "GET", base, nil, &v) // reading is open to every member of the org

	// Roles: a viewer cannot change the setting or purge.
	if r := viewer.do("PUT", base, map[string]any{"mode": "off"}); r.status != 403 {
		t.Fatalf("viewer PUT: %d", r.status)
	}
	if r := viewer.do("POST", base+"/purge", nil); r.status != 403 {
		t.Fatalf("viewer purge: %d", r.status)
	}
	if len(f.saved) != 0 {
		t.Fatal("a viewer saved a setting")
	}

	before := h.routes.n
	w.owner.must(200, "PUT", base, map[string]any{"mode": "revalidate"}, &v)
	if v.Settings.Mode != "revalidate" || v.Settings.TTLSeconds != 60 || v.Settings.SWRSeconds != 300 || v.Settings.MaxObjectMB != 8 || v.Default {
		t.Fatalf("partial update must keep the other fields: %+v", v)
	}
	if h.routes.n != before+1 {
		t.Fatalf("routes pushed %d times: the setting is part of every ingress table", h.routes.n-before)
	}
	w.owner.must(200, "PUT", base, map[string]any{"ttl_seconds": 5, "swr_seconds": 0, "max_object_mb": 256, "mode": "ttl"}, &v)
	if v.Settings != (core.StorageBucketCache{Mode: "ttl", TTLSeconds: 5, SWRSeconds: 0, MaxObjectMB: 256}) {
		t.Fatalf("%+v", v)
	}
	for _, bad := range []map[string]any{
		{"mode": "forever"}, {"mode": ""}, {"ttl_seconds": -1}, {"swr_seconds": -5}, {"max_object_mb": 0}, {"max_object_mb": 257}, {"ttl_seconds": 400 * 24 * 3600},
	} {
		if r := w.owner.do("PUT", base, bad); r.status != 422 {
			t.Fatalf("%v: %d %s", bad, r.status, r.body)
		}
	}
	if len(f.saved) != 2 {
		t.Fatalf("%d settings saved, invalid ones must not be", len(f.saved))
	}

	// Another org's id, an unknown bucket and an unknown project are all "not found".
	var other core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other cache"}, &other)
	for _, m := range []string{"GET", "PUT", "POST"} {
		path := "/orgs/" + other.ID + "/projects/" + w.project + "/storage/buckets/" + f.bucket.ID + "/cache"
		if m == "POST" {
			path += "/purge"
		}
		if r := w.owner.do(m, path, map[string]any{"mode": "off"}); r.status != 404 {
			t.Fatalf("cross org %s: %d", m, r.status)
		}
	}
	missing := "/orgs/" + w.orgA + "/projects/" + w.project + "/storage/buckets/bkt_other/cache"
	for _, m := range []string{"GET", "PUT", "POST"} {
		path := missing
		if m == "POST" {
			path += "/purge"
		}
		if r := w.owner.do(m, path, map[string]any{"mode": "off"}); r.status != 404 {
			t.Fatalf("unknown bucket %s: %d", m, r.status)
		}
	}

	// Audited, with the settings and no object data.
	log, err := h.db.Org(w.orgA).AuditLog(context.Background(), 50, store.AuditCursor{})
	must(t, err)
	n := 0
	for _, e := range log {
		if e.Action == "storage.bucket.cache" {
			n++
			if e.Target != "project:"+w.project || !strings.Contains(e.Meta, `"bucket":"bkt_assets"`) || !strings.Contains(e.Meta, `"mode"`) {
				t.Fatalf("audit %+v", e)
			}
		}
	}
	if n != 2 {
		t.Fatalf("%d audit entries", n)
	}
}

func TestStorageBucketCachePurgeAPI(t *testing.T) {
	f := &bucketCacheFake{}
	pf := &purgeFake{}
	h := newHarness(t, func(d *Deps) { d.ObjectStorage = f; d.EdgeCache = pf })
	w := setupWorld(t, h)
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	f.bucket = objectstorage.Bucket{ID: "bkt_assets", Name: "assets", EnvironmentID: w.prod, BucketSettings: objectstorage.BucketSettings{Public: true}}
	f.view = objectstorage.View{Enabled: true, ServiceID: w.svc, SourceEnvironmentID: w.prod, Buckets: []objectstorage.Bucket{f.bucket, {ID: "bkt_other", Name: "other", EnvironmentID: w.prod}}}
	for _, d := range []core.Domain{
		{ID: "d1", ServiceID: w.svc, EnvironmentID: w.prod, Hostname: "Assets-A.example.test", StorageBucket: "assets"},
		{ID: "d2", ServiceID: w.svc, EnvironmentID: w.prod, Hostname: "assets-b.example.test", StorageBucket: "assets"},
		{ID: "d3", ServiceID: w.svc, EnvironmentID: w.prod, Hostname: "other.example.test", StorageBucket: "other"},
		{ID: "d4", ServiceID: w.svc, EnvironmentID: w.prod, Hostname: "s3.example.test", StorageEndpoint: true},
	} {
		must(t, os.CreateDomain(ctx, &d))
	}
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/storage/buckets/bkt_assets/cache/purge"
	var res struct {
		Accepted bool `json:"accepted"`
		Hosts    int  `json:"hosts"`
	}
	w.owner.must(202, "POST", base, map[string]string{"prefix": "/img/"}, &res)
	if !res.Accepted || res.Hosts != 2 {
		t.Fatalf("purge %+v", res)
	}
	got := map[string]bool{}
	for _, hn := range pf.hosts[0] {
		got[hn] = true
	}
	if len(got) != 2 || !got["assets-a.example.test"] || !got["assets-b.example.test"] || pf.prefixes[0] != "/img/" {
		t.Fatalf("purged %v prefix %q: only this bucket's own download domains, lower-cased", pf.hosts, pf.prefixes)
	}
	w.owner.must(202, "POST", base, nil, &res) // no body: the whole bucket
	if res.Hosts != 2 || pf.prefixes[1] != "" {
		t.Fatalf("whole-bucket purge %+v %q", res, pf.prefixes[1])
	}
	// A hostname in the body is not a thing: only the bucket's own domains are ever purged.
	w.owner.must(202, "POST", base, map[string]string{"prefix": "/x", "host": "victim.example.net"}, &res)
	for _, hs := range pf.hosts {
		for _, hn := range hs {
			if strings.Contains(hn, "victim") || hn == "other.example.test" || hn == "s3.example.test" {
				t.Fatalf("purged %q", hn)
			}
		}
	}
	if r := w.owner.do("POST", base, map[string]string{"prefix": "img/"}); r.status != 422 {
		t.Fatalf("relative prefix: %d", r.status)
	}
	log, err := os.AuditLog(ctx, 50, store.AuditCursor{})
	must(t, err)
	found := false
	for _, e := range log {
		if e.Action == "storage.bucket.cache.purge" && strings.Contains(e.Meta, `"prefix":"/img/"`) && strings.Contains(e.Meta, `"hosts":2`) {
			found = true
		}
	}
	if !found {
		t.Fatal("purge not audited")
	}
}

func TestStorageBucketCachePurgeNeedsTheEdgeCache(t *testing.T) {
	f := &bucketCacheFake{}
	h := newHarness(t, func(d *Deps) { d.ObjectStorage = f })
	w := setupWorld(t, h)
	f.bucket = objectstorage.Bucket{ID: "bkt_assets", Name: "assets", EnvironmentID: w.prod}
	f.view = objectstorage.View{Enabled: true, ServiceID: w.svc, SourceEnvironmentID: w.prod, Buckets: []objectstorage.Bucket{f.bucket}}
	if r := w.owner.do("POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/storage/buckets/bkt_assets/cache/purge", nil); r.status != 503 {
		t.Fatalf("no edge cache manager: %d", r.status)
	}
}
