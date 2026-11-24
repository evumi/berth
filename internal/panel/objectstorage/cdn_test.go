package objectstorage

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

// cdnFixture is live storage with one public bucket and one private bucket, each with a
// download domain on the storage service.
type cdnFixture struct {
	*fixture
	view            *View
	pub, priv       *Bucket
	pubDom, privDom core.Domain
}

func newCDNFixture(t *testing.T) *cdnFixture {
	t.Helper()
	f := setup(t)
	ctx := context.Background()
	v := f.live(t)
	pub, err := f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "assets"}, "user")
	must(t, err)
	pub, err = f.m.SetBucketSettings(ctx, "org1", "project", "", pub.ID, BucketSettings{Public: true, CORS: []CORSRule{}}, "user")
	must(t, err)
	priv, err := f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "secrets"}, "user")
	must(t, err)
	c := &cdnFixture{fixture: f, view: v, pub: pub, priv: priv}
	c.pubDom = core.Domain{ID: "dom_pub", ServiceID: v.ServiceID, EnvironmentID: f.prod.ID, Hostname: "cdn.example.org", StorageBucket: "assets"}
	c.privDom = core.Domain{ID: "dom_priv", ServiceID: v.ServiceID, EnvironmentID: f.prod.ID, Hostname: "vault.example.org", StorageBucket: "secrets"}
	for _, d := range []*core.Domain{&c.pubDom, &c.privDom} {
		must(t, f.st.Org("org1").CreateDomain(ctx, d))
	}
	return c
}

func (c *cdnFixture) hosts(t *testing.T, ds ...core.Domain) map[string]core.StorageEdgeHost {
	t.Helper()
	if len(ds) == 0 {
		var err error
		if ds, err = c.st.System().AllDomains(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	out, err := c.m.StorageHosts(context.Background(), ds)
	must(t, err)
	return out
}

func TestStorageHostsListOnlyPublicBuckets(t *testing.T) {
	c := newCDNFixture(t)
	ctx := context.Background()
	hs := c.hosts(t)
	h, ok := hs[c.pubDom.ID]
	if !ok || h.Bucket != "assets" || h.Cache != core.DefaultStorageBucketCache() || h.Generation == "" || h.Prefix != "" {
		t.Fatalf("public bucket host: %+v ok=%v", h, ok)
	}
	if _, ok := hs[c.privDom.ID]; ok || len(hs) != 1 {
		t.Fatalf("a private bucket became an edge storage host: %+v", hs)
	}
	// Turning it private removes the host at once (the caller then pushes routes).
	_, err := c.m.SetBucketSettings(ctx, "org1", "project", "", c.pub.ID, BucketSettings{Public: false, CORS: []CORSRule{}}, "user")
	must(t, err)
	if hs = c.hosts(t); len(hs) != 0 {
		t.Fatalf("private bucket still listed: %+v", hs)
	}
	// Public again: the same generation as before (it is a function of the configuration).
	_, err = c.m.SetBucketSettings(ctx, "org1", "project", "", c.pub.ID, BucketSettings{Public: true, CORS: []CORSRule{}}, "user")
	must(t, err)
	if again := c.hosts(t)[c.pubDom.ID]; again.Generation != h.Generation {
		t.Fatalf("generation %s then %s for one configuration", h.Generation, again.Generation)
	}
	// Disabled storage serves no bucket.
	_, err = c.m.Disable(ctx, "org1", "project", "")
	must(t, err)
	if hs = c.hosts(t); len(hs) != 0 {
		t.Fatalf("disabled storage still lists hosts: %+v", hs)
	}
}

func TestStorageHostGenerationFollowsTheConfigurationNotTheMembers(t *testing.T) {
	c := newCDNFixture(t)
	ctx := context.Background()
	base := c.hosts(t)[c.pubDom.ID].Generation
	// A member change: standbys added, then the service redeployed on another instance.
	_, err := c.m.SetStandbys(ctx, "org1", "project", []string{"node2"}, "user")
	must(t, err)
	must(t, c.st.Org("org1").CreateInstance(ctx, &core.Instance{ID: "instance2", ServiceID: c.view.ServiceID, EnvironmentID: c.prod.ID, NodeID: "node2", BackendAddr: "100.64.0.2:31901", State: core.InstanceHealthy, Weight: 100}))
	if g := c.hosts(t)[c.pubDom.ID].Generation; g != base {
		t.Fatalf("generation changed with the members: %s -> %s", base, g)
	}
	// The cache setting, the CORS rules and the visibility are the configuration.
	seen := map[string]string{base: "initial"}
	step := func(name string, f func()) {
		t.Helper()
		f()
		g := c.hosts(t)[c.pubDom.ID].Generation
		if prev, dup := seen[g]; dup {
			t.Fatalf("%s: generation %s equals the one after %q", name, g, prev)
		}
		seen[g] = name
	}
	step("ttl", func() {
		_, err := c.m.SetBucketCache(ctx, "org1", "project", "", c.pub.ID, core.StorageBucketCache{Mode: "ttl", TTLSeconds: 5, SWRSeconds: 1, MaxObjectMB: 8})
		must(t, err)
	})
	step("mode", func() {
		_, err := c.m.SetBucketCache(ctx, "org1", "project", "", c.pub.ID, core.StorageBucketCache{Mode: "revalidate", TTLSeconds: 5, SWRSeconds: 1, MaxObjectMB: 8})
		must(t, err)
	})
	step("max object", func() {
		_, err := c.m.SetBucketCache(ctx, "org1", "project", "", c.pub.ID, core.StorageBucketCache{Mode: "revalidate", TTLSeconds: 5, SWRSeconds: 1, MaxObjectMB: 64})
		must(t, err)
	})
	step("cors", func() {
		_, err := c.m.SetBucketSettings(ctx, "org1", "project", "", c.pub.ID, BucketSettings{Public: true, CORS: []CORSRule{{AllowedOrigins: []string{"*"}, AllowedMethods: []string{"GET"}}}}, "user")
		must(t, err)
	})
}

func TestBucketCacheSettingsStoredCompatibly(t *testing.T) {
	c := newCDNFixture(t)
	ctx := context.Background()
	got, err := c.m.BucketCache(ctx, "org1", "project", "", c.pub.ID)
	must(t, err)
	if got != core.DefaultStorageBucketCache() || got.Mode != "ttl" || got.TTLSeconds != 60 || got.SWRSeconds != 300 || got.MaxObjectMB != 8 {
		t.Fatalf("default: %+v", got)
	}
	want := core.StorageBucketCache{Mode: "revalidate", TTLSeconds: 0, SWRSeconds: 0, MaxObjectMB: 32}
	b, err := c.m.SetBucketCache(ctx, "org1", "project", "", c.pub.ID, want)
	must(t, err)
	if b.Cache == nil || *b.Cache != want {
		t.Fatalf("saved %+v", b.Cache)
	}
	if got, err = c.m.BucketCache(ctx, "org1", "project", "", c.pub.ID); err != nil || got != want {
		t.Fatalf("read back %+v %v", got, err)
	}
	// The setting rides in the existing document: same version, a field older readers skip,
	// and a bucket that never saved one has no field at all.
	r, err := c.st.Org("org1").ObjectStorage(ctx, "project")
	must(t, err)
	var raw struct {
		Version int `json:"version"`
		Buckets []struct {
			Name  string          `json:"name"`
			Cache json.RawMessage `json:"cache"`
		} `json:"buckets"`
	}
	must(t, json.Unmarshal(r.Data, &raw))
	if raw.Version != 2 || len(raw.Buckets) != 2 {
		t.Fatalf("document version %d with %d buckets", raw.Version, len(raw.Buckets))
	}
	for _, b := range raw.Buckets {
		if (b.Name == "assets") != (len(b.Cache) > 0) {
			t.Fatalf("bucket %s cache field %q", b.Name, b.Cache)
		}
	}
	// A saved setting survives other settings changes.
	_, err = c.m.SetBucketSettings(ctx, "org1", "project", "", c.pub.ID, BucketSettings{Public: true, CORS: []CORSRule{}}, "user")
	must(t, err)
	if got, _ = c.m.BucketCache(ctx, "org1", "project", "", c.pub.ID); got != want {
		t.Fatalf("settings change lost the cache setting: %+v", got)
	}
	if h := c.hosts(t)[c.pubDom.ID]; h.Cache != want {
		t.Fatalf("host carries %+v", h.Cache)
	}
}

func TestBucketCacheValidation(t *testing.T) {
	c := newCDNFixture(t)
	ctx := context.Background()
	ok := core.StorageBucketCache{Mode: "ttl", TTLSeconds: 60, SWRSeconds: 300, MaxObjectMB: 8}
	tests := []struct {
		name string
		mod  func(*core.StorageBucketCache)
		ok   bool
	}{
		{"valid", func(*core.StorageBucketCache) {}, true},
		{"off", func(c *core.StorageBucketCache) { c.Mode = "off" }, true},
		{"revalidate", func(c *core.StorageBucketCache) { c.Mode = "revalidate" }, true},
		{"empty mode", func(c *core.StorageBucketCache) { c.Mode = "" }, false},
		{"unknown mode", func(c *core.StorageBucketCache) { c.Mode = "forever" }, false},
		{"negative ttl", func(c *core.StorageBucketCache) { c.TTLSeconds = -1 }, false},
		{"ttl over a year", func(c *core.StorageBucketCache) { c.TTLSeconds = 365*24*3600 + 1 }, false},
		{"negative swr", func(c *core.StorageBucketCache) { c.SWRSeconds = -1 }, false},
		{"zero object limit", func(c *core.StorageBucketCache) { c.MaxObjectMB = 0 }, false},
		{"object limit 256", func(c *core.StorageBucketCache) { c.MaxObjectMB = 256 }, true},
		{"object limit 257", func(c *core.StorageBucketCache) { c.MaxObjectMB = 257 }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := ok
			tt.mod(&v)
			_, err := c.m.SetBucketCache(ctx, "org1", "project", "", c.pub.ID, v)
			var e *Error
			if tt.ok && err != nil || !tt.ok && !(errors.As(err, &e) && e.Status == 422) {
				t.Fatalf("err=%v", err)
			}
		})
	}
}

// Another org's id is "not found", whichever way it arrives.
func TestStorageHostsAndCacheAreOrgScoped(t *testing.T) {
	c := newCDNFixture(t)
	ctx := context.Background()
	must(t, c.st.System().CreateOrg(ctx, &core.Org{ID: "org2", Slug: "other"}, "other", nil))
	if _, err := c.m.BucketCache(ctx, "org2", "project", "", c.pub.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("read cache setting of another org's bucket: %v", err)
	}
	if _, err := c.m.SetBucketCache(ctx, "org2", "project", "", c.pub.ID, core.DefaultStorageBucketCache()); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("write cache setting of another org's bucket: %v", err)
	}
	// A domain row that names another org's storage service and bucket resolves to nothing,
	// and so does a domain of this org that names a service of another org.
	hostile := []core.Domain{
		{ID: "d_x", OrgID: "org2", ServiceID: c.view.ServiceID, EnvironmentID: c.prod.ID, Hostname: "evil.example.net", StorageBucket: "assets"},
		{ID: "d_y", OrgID: "org1", ServiceID: "svc_missing", EnvironmentID: c.prod.ID, Hostname: "ghost.example.net", StorageBucket: "assets"},
		{ID: "d_z", OrgID: "org1", ServiceID: c.view.ServiceID, EnvironmentID: "env_missing", Hostname: "noenv.example.net", StorageBucket: "assets"},
		{ID: "d_w", OrgID: "", ServiceID: c.view.ServiceID, EnvironmentID: c.prod.ID, Hostname: "noorg.example.net", StorageBucket: "assets"},
	}
	if hs := c.hosts(t, hostile...); len(hs) != 0 {
		t.Fatalf("hostile domains resolved: %+v", hs)
	}
	// A second org's own bucket with the same name is a different bucket entirely.
	must(t, c.st.System().CreateOrg(ctx, &core.Org{ID: "org3", Slug: "third"}, "third", nil))
	if hs := c.hosts(t, core.Domain{ID: "d_q", OrgID: "org3", ServiceID: c.view.ServiceID, EnvironmentID: c.prod.ID, Hostname: "q.example.net", StorageBucket: "assets"}); len(hs) != 0 {
		t.Fatalf("another org read this org's bucket: %+v", hs)
	}
}

// Route rendering calls StorageHosts while a failover (which holds the project's lock) waits
// for the render: it must never wait for that lock.
func TestStorageHostsDoNotTakeTheProjectLock(t *testing.T) {
	c := newCDNFixture(t)
	all, err := c.st.System().AllDomains(context.Background())
	must(t, err)
	unlock := c.m.lock("org1", "project")
	defer unlock()
	done := make(chan map[string]core.StorageEdgeHost, 1)
	go func() {
		hs, _ := c.m.StorageHosts(context.Background(), all)
		done <- hs
	}()
	select {
	case hs := <-done:
		if len(hs) != 1 {
			t.Fatalf("%+v", hs)
		}
	case <-timeAfter():
		t.Fatal("StorageHosts waited for the project lock")
	}
}

func timeAfter() <-chan time.Time { return time.After(3 * time.Second) }
