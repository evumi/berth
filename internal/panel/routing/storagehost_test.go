package routing

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"gopkg.in/yaml.v3"
)

// storageInput: a hidden storage service with the S3 endpoint domain, a public bucket's
// download domain and a private bucket's.
func storageInput() Input {
	sv := core.Service{ID: "svc_s3", Port: 9000, Public: true, Platform: core.PlatformStorage, Health: core.HealthCheck{Path: "/ready", TimeoutSeconds: 3}}
	return Input{
		Now:       now,
		Instances: []core.Instance{inst("s1", "svc_s3", "env_prod", "dep_1", "10.0.0.7:31900", 100)},
		Services:  map[string]core.Service{sv.ID: sv},
		Domains: []core.Domain{
			{ID: "dom_s3", OrgID: "org1", ServiceID: "svc_s3", EnvironmentID: "env_prod", Hostname: "s3.acme.example.com", StorageEndpoint: true},
			{ID: "dom_cdn", OrgID: "org1", ServiceID: "svc_s3", EnvironmentID: "env_prod", Hostname: "cdn.example.org", StorageBucket: "assets"},
			{ID: "dom_vault", OrgID: "org1", ServiceID: "svc_s3", EnvironmentID: "env_prod", Hostname: "vault.example.org", StorageBucket: "secrets"},
		},
		Storage: map[string]core.StorageEdgeHost{
			"dom_cdn": {Bucket: "assets", Cache: core.DefaultStorageBucketCache(), Generation: "0123456789ab"},
		},
		Edge: &EdgeInput{PanelURL: "https://berth.example.com", Hosts: map[string]EdgeHost{}, NodeRegions: map[string]string{"n1": "nrt"}},
	}
}

func routerServices(t *testing.T, yml []byte) map[string]string {
	t.Helper()
	var parsed struct {
		HTTP struct {
			Routers map[string]struct {
				Service string `yaml:"service"`
			} `yaml:"routers"`
		} `yaml:"http"`
	}
	if err := yaml.Unmarshal(yml, &parsed); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for k, r := range parsed.HTTP.Routers {
		out[k] = r.Service
	}
	return out
}

func edgeHost(ae *agentpb.ApplyEdge, host string) *agentpb.EdgeHost {
	for _, h := range ae.GetHosts() {
		if h.Host == host {
			return h
		}
	}
	return nil
}

func TestPublicBucketDomainBecomesAnEdgeStorageHost(t *testing.T) {
	out, err := Render(storageInput(), Options{NodeID: "n1"})
	if err != nil {
		t.Fatal(err)
	}
	routers := routerServices(t, out.YAML)
	if routers[DomainRouterPrefix+"dom_cdn"] != EdgeService {
		t.Fatalf("public bucket router: %q", routers[DomainRouterPrefix+"dom_cdn"])
	}
	h := edgeHost(out.Edge, "cdn.example.org")
	if h == nil {
		t.Fatalf("no edge host: %+v", out.Edge)
	}
	st := h.GetStorage()
	if st.GetBucket() != "assets" || st.GetPrefix() != "" || st.GetCache().GetMode() != "ttl" || st.GetCache().GetTtlSeconds() != 60 || st.GetCache().GetSwrSeconds() != 300 || st.GetCache().GetMaxObjectMb() != 8 {
		t.Fatalf("storage: %+v", st)
	}
	if h.GetDeployment().GetDeploymentId() != "stor-0123456789ab" {
		t.Fatalf("pseudo deployment id %q", h.GetDeployment().GetDeploymentId())
	}
	if len(h.Backends) != 1 || h.Backends[0].Url != "http://10.0.0.7:31900" || h.Backends[0].Weight != 100 || h.Backends[0].NodeId != "" && h.Backends[0].NodeId != "n1" {
		t.Fatalf("backends %+v", h.Backends)
	}
	if h.HealthPath != "/ready" || h.HealthTimeoutSeconds != 3 {
		t.Fatalf("health %q %d", h.HealthPath, h.HealthTimeoutSeconds)
	}
	if h.Protected || h.Toolbar || h.ForwardUser || h.CacheOff || h.Wake || len(h.WafProfileJson) > 0 || len(h.ScriptProfileJson) > 0 || len(h.GeoProfileJson) > 0 || h.Analytics != nil {
		t.Fatalf("a storage host carries edge controls: %+v", h)
	}
	// The S3 endpoint is not a download domain: it keeps its direct Traefik route.
	if routers[DomainRouterPrefix+"dom_s3"] == EdgeService || routers[DomainRouterPrefix+"dom_s3"] == "" {
		t.Fatalf("endpoint router: %q", routers[DomainRouterPrefix+"dom_s3"])
	}
	if edgeHost(out.Edge, "s3.acme.example.com") != nil {
		t.Fatal("the S3 endpoint went through the edge")
	}
	// The private bucket's domain is not rendered as an edge host: the panel's proxy answers
	// it (404 while the bucket is private).
	if routers[DomainRouterPrefix+"dom_vault"] != panelService || edgeHost(out.Edge, "vault.example.org") != nil {
		t.Fatalf("private bucket: router %q, edge host %v", routers[DomainRouterPrefix+"dom_vault"], edgeHost(out.Edge, "vault.example.org"))
	}
}

func TestEdgeStorageHostFallsBackToThePanelProxy(t *testing.T) {
	for _, tt := range []struct {
		name string
		opt  Options
		mod  func(*Input)
	}{
		{"agent without edge_storage", Options{NodeID: "n1", NoEdgeStorage: true}, nil},
		{"no running edge proxy", Options{NodeID: "n1", NoEdge: true}, nil},
		{"bucket not public", Options{NodeID: "n1"}, func(in *Input) { in.Storage = nil }},
		{"no storage source answer for the domain", Options{NodeID: "n1"}, func(in *Input) { in.Storage = map[string]core.StorageEdgeHost{"other": {Bucket: "assets"}} }},
		{"domain names another bucket", Options{NodeID: "n1"}, func(in *Input) {
			in.Storage = map[string]core.StorageEdgeHost{"dom_cdn": {Bucket: "secrets", Cache: core.DefaultStorageBucketCache(), Generation: "x"}}
		}},
		{"no backend reachable from the node", Options{NodeID: "n2"}, func(in *Input) { in.Instances[0].BackendAddr = "127.0.0.1:31900"; in.Instances[0].NodeID = "n1" }},
		{"no healthy instance", Options{NodeID: "n1"}, func(in *Input) { in.Instances[0].State = core.InstanceFailed }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := storageInput()
			if tt.mod != nil {
				tt.mod(&in)
			}
			out, err := Render(in, tt.opt)
			if err != nil {
				t.Fatal(err)
			}
			if got := routerServices(t, out.YAML)[DomainRouterPrefix+"dom_cdn"]; got != panelService {
				t.Fatalf("router %q, want the panel's proxy", got)
			}
			if out.Edge != nil && edgeHost(out.Edge, "cdn.example.org") != nil {
				t.Fatal("edge host rendered")
			}
		})
	}
}

func TestEdgeStorageHostWithoutAnyOtherEdgeTable(t *testing.T) {
	in := storageInput()
	in.Edge = nil // no gate: storage hosts alone still make a table
	out, err := Render(in, Options{NodeID: "n1"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Edge == nil || edgeHost(out.Edge, "cdn.example.org") == nil {
		t.Fatalf("edge table %+v", out.Edge)
	}
	if routerServices(t, out.YAML)[DomainRouterPrefix+"dom_cdn"] != EdgeService {
		t.Fatal("not routed through the edge")
	}
	// And a project with a download domain but no S3 endpoint domain of its own.
	in = storageInput()
	in.Domains = in.Domains[1:]
	out, err = Render(in, Options{NodeID: "n1"})
	if err != nil {
		t.Fatal(err)
	}
	if edgeHost(out.Edge, "cdn.example.org") == nil {
		t.Fatal("no edge host without an endpoint domain")
	}
}

// The cache key's generation follows the bucket's configuration only: a member upgrade, a
// move to another node or a new deployment id changes routes but not the pseudo deployment.
func TestEdgeStorageHostIdIsStableAcrossMemberChanges(t *testing.T) {
	id := func(in Input) string {
		t.Helper()
		out, err := Render(in, Options{NodeID: "n1"})
		if err != nil {
			t.Fatal(err)
		}
		return edgeHost(out.Edge, "cdn.example.org").GetDeployment().GetDeploymentId()
	}
	base := id(storageInput())
	moved := storageInput()
	moved.Instances = []core.Instance{inst("s9", "svc_s3", "env_prod", "dep_9", "10.0.0.9:31999", 100)}
	moved.Instances[0].NodeID = "n3"
	grown := storageInput()
	grown.Instances = append(grown.Instances, inst("s2", "svc_s3", "env_prod", "dep_2", "10.0.0.8:31901", 100))
	if id(moved) != base || id(grown) != base {
		t.Fatalf("ids %s %s %s", base, id(moved), id(grown))
	}
	regen := storageInput()
	regen.Storage = map[string]core.StorageEdgeHost{"dom_cdn": {Bucket: "assets", Cache: core.DefaultStorageBucketCache(), Generation: "ffffffffffff"}}
	if id(regen) == base {
		t.Fatal("a new generation kept the old id")
	}
	// The routes do change when members do, so ingress nodes still get the new backends.
	a, _ := Render(storageInput(), Options{NodeID: "n1"})
	b, _ := Render(moved, Options{NodeID: "n1"})
	if a.Hash == b.Hash {
		t.Fatal("moving the member did not change the table")
	}
}

func TestEdgeStorageHostCarriesTheBucketCache(t *testing.T) {
	in := storageInput()
	in.Storage["dom_cdn"] = core.StorageEdgeHost{Bucket: "assets", Prefix: "site/", Generation: "g",
		Cache: core.StorageBucketCache{Mode: core.StorageCacheRevalidate, TTLSeconds: 5, SWRSeconds: 6, MaxObjectMB: 64}}
	out, err := Render(in, Options{NodeID: "n1"})
	if err != nil {
		t.Fatal(err)
	}
	st := edgeHost(out.Edge, "cdn.example.org").GetStorage()
	if st.GetPrefix() != "site/" || st.GetCache().GetMode() != "revalidate" || st.GetCache().GetTtlSeconds() != 5 || st.GetCache().GetSwrSeconds() != 6 || st.GetCache().GetMaxObjectMb() != 64 {
		t.Fatalf("%+v", st)
	}
}

func TestEdgeStoragePurgesTravelWithTheTable(t *testing.T) {
	in := storageInput()
	in.Edge.Purges = []EdgePurge{{ID: "p1", Host: "CDN.example.org", Prefix: "/img/"}}
	out, err := Render(in, Options{NodeID: "n1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Edge.Purge) != 1 || out.Edge.Purge[0].Host != "cdn.example.org" || out.Edge.Purge[0].Prefix != "/img/" {
		t.Fatalf("purges %+v", out.Edge.Purge)
	}
}

// A refresher serves old and new agents at once: each node's table follows its own Hello.
type storageCaps struct{ edgeStorage map[string]bool }

func (c storageCaps) PanelRelay(string) bool       { return false }
func (c storageCaps) EdgeStorage(node string) bool { return c.edgeStorage[node] }

type storageSrc struct {
	hosts map[string]core.StorageEdgeHost
}

func (s storageSrc) StorageHosts(_ context.Context, domains []core.Domain) (map[string]core.StorageEdgeHost, error) {
	out := map[string]core.StorageEdgeHost{}
	for _, d := range domains {
		if h, ok := s.hosts[d.ID]; ok && d.StorageBucket == h.Bucket {
			out[d.ID] = h
		}
	}
	return out, nil
}

func TestRefresherMixedAgentsForPublicBuckets(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	os := st.Org("org1")
	_ = os.CreateService(ctx, &core.Service{ID: "svc_s3", Port: 9000, Public: true, Platform: core.PlatformStorage, Health: core.HealthCheck{Path: "/ready"}})
	_ = os.CreateInstance(ctx, &core.Instance{ID: "s1", ServiceID: "svc_s3", EnvironmentID: "env1", BackendAddr: "10.0.0.7:31900", Weight: 100, State: core.InstanceHealthy})
	_ = os.CreateDomain(ctx, &core.Domain{ID: "d_cdn", ServiceID: "svc_s3", EnvironmentID: "env1", Hostname: "cdn.example.org", StorageBucket: "assets"})
	fs := &fakeSender{got: map[string][]*agentpb.ApplyRoutes{}, fail: map[string]string{}, unconf: map[string]bool{}}
	r := NewRefresher(st, fs, ingress{{ID: "new", EdgeProxy: true}, {ID: "old", EdgeProxy: true}}, kek{}, Options{}, nil)
	r.SetRelayCaps(storageCaps{edgeStorage: map[string]bool{"new": true}})
	r.SetStorage(storageSrc{hosts: map[string]core.StorageEdgeHost{"d_cdn": {Bucket: "assets", Cache: core.DefaultStorageBucketCache(), Generation: "gen1"}}})
	if err := r.RefreshRoutes(ctx); err != nil {
		t.Fatal(err)
	}
	newMsg, oldMsg := fs.got["new"][0], fs.got["old"][0]
	if h := edgeHost(newMsg.Edge, "cdn.example.org"); h == nil || h.GetStorage().GetBucket() != "assets" {
		t.Fatalf("capable node: %+v", newMsg.Edge)
	}
	if !strings.Contains(string(newMsg.TraefikYaml), EdgeService) {
		t.Fatal("capable node's router does not go through the edge")
	}
	if oldMsg.Edge != nil && edgeHost(oldMsg.Edge, "cdn.example.org") != nil {
		t.Fatal("an agent without edge_storage was sent a storage host")
	}
	if got := routerServices(t, oldMsg.TraefikYaml)[DomainRouterPrefix+"d_cdn"]; got != panelService {
		t.Fatalf("old agent's route %q", got)
	}
	// The bucket turns private: the next push drops the host everywhere.
	r.SetStorage(storageSrc{})
	if err := r.RefreshRoutes(ctx); err != nil {
		t.Fatal(err)
	}
	last := fs.got["new"][len(fs.got["new"])-1]
	if last.Edge != nil && edgeHost(last.Edge, "cdn.example.org") != nil {
		t.Fatalf("a private bucket stayed on the edge: %+v", last.Edge)
	}
	if got := routerServices(t, last.TraefikYaml)[DomainRouterPrefix+"d_cdn"]; got != panelService {
		t.Fatalf("router after turning private: %q", got)
	}
}

func TestRefresherEdgeStorageCapabilityDefaultsToNo(t *testing.T) {
	r := &Refresher{}
	if r.edgeStorage("n") {
		t.Fatal("no capability source")
	}
	r.SetRelayCaps(relayOnly{})
	if r.edgeStorage("n") {
		t.Fatal("a source that cannot answer counts as no")
	}
	r.SetRelayCaps(storageCaps{edgeStorage: map[string]bool{"n": true}})
	if !r.edgeStorage("n") || r.edgeStorage("m") {
		t.Fatal("per node")
	}
}

type relayOnly struct{}

func (relayOnly) PanelRelay(string) bool { return false }

// The bucket's edge host carries its project, for the IP block list.
func TestStorageHostCarriesItsGuard(t *testing.T) {
	in := storageInput()
	in.Edge.Guards = map[string]*core.WAFDetectionProfile{"dom_cdn": {ProjectID: "prj_1"}}
	out, err := Render(in, Options{NodeID: "n1"})
	if err != nil {
		t.Fatal(err)
	}
	if h := edgeHost(out.Edge, "cdn.example.org"); h == nil || !strings.Contains(string(h.WafDetectionJson), `"project_id":"prj_1"`) {
		t.Fatalf("%+v", h)
	}
}
