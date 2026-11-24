package routing

import (
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// clusterInput is a storage cluster of three members on nodes n1 (nrt), n2 (nrt) and n3 (sgp),
// the head being s1, with the storage endpoint domain on the head.
func clusterInput() Input {
	svc := func(id string) core.Service {
		return core.Service{ID: id, OrgID: "org1", ProjectID: "p1", Platform: core.PlatformStorage, Port: 9000, Public: id == "s1", Health: core.HealthCheck{Path: "/ready"}}
	}
	member := func(id, svcID, node, addr string) core.Instance {
		i := inst(id, svcID, "env", "dep-"+svcID, addr, 100)
		i.NodeID = node
		return i
	}
	return Input{Now: now,
		Services: map[string]core.Service{"s1": svc("s1"), "s2": svc("s2"), "s3": svc("s3")},
		Instances: []core.Instance{
			member("i1", "s1", "n1", "100.64.0.1:31000"),
			member("i2", "s2", "n2", "100.64.0.2:31000"),
			member("i3", "s3", "n3", "100.64.0.3:31000"),
		},
		Domains:        []core.Domain{{ID: "s3d", OrgID: "org1", ServiceID: "s1", EnvironmentID: "env", Hostname: "s3.example.com", StorageEndpoint: true}},
		StorageMembers: map[string][]string{"s1": {"s2", "s3"}},
		NodeRegions:    map[string]string{"n1": "nrt", "n2": "nrt", "n3": "sgp"},
	}
}

func servers(s service) []string {
	var out []string
	if s.LoadBalancer != nil {
		for _, x := range s.LoadBalancer.Servers {
			out = append(out, x.URL)
		}
	}
	sort.Strings(out)
	return out
}

func TestStorageClusterPoolsMembersBehindTheHead(t *testing.T) {
	in := clusterInput()
	in.NodeRegions = nil // no regions anywhere: one flat pool
	d := renderDoc(t, in, Options{NodeID: "n1"})
	name := ServiceName("s1", "env")
	if got := d.HTTP.Routers[DomainRouterPrefix+"s3d"].Service; got != name {
		t.Fatalf("the endpoint routes to %q", got)
	}
	want := []string{"http://100.64.0.1:31000", "http://100.64.0.2:31000", "http://100.64.0.3:31000"}
	if got := servers(d.HTTP.Services[name]); !slices.Equal(got, want) {
		t.Fatalf("pool %v, want %v", got, want)
	}
	if d.HTTP.Services[name].LoadBalancer.HealthCheck == nil || d.HTTP.Services[name].LoadBalancer.HealthCheck.Path != "/ready" {
		t.Fatalf("the pool is not health checked: %+v", d.HTTP.Services[name].LoadBalancer)
	}
	// Members have no router or service of their own.
	for k := range d.HTTP.Services {
		if strings.Contains(k, "s2") || strings.Contains(k, "s3-") {
			t.Fatalf("a member got its own service %s", k)
		}
	}
	r, err := Render(in, Options{NodeID: "n1"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(r.ExpectServices, name) {
		t.Fatalf("the pool is not confirmed: %v", r.ExpectServices)
	}
}

func TestStorageClusterWeightsByIngressRegion(t *testing.T) {
	in := clusterInput()
	name := ServiceName("s1", "env")
	// An ingress node in nrt prefers the two nrt members; sgp's member gets the small share.
	d := renderDoc(t, in, Options{NodeID: "n1"})
	root := d.HTTP.Services[name]
	if root.Weighted == nil || root.Weighted.HealthCheck == nil {
		t.Fatalf("not a weighted service with health propagation: %+v", root)
	}
	shares := map[string]int{}
	for _, c := range root.Weighted.Services {
		shares[c.Name] = c.Weight
	}
	if shares[name+"-near"] != storageNearWeight || shares[name+"-far"] != storageFarWeight || storageNearWeight <= storageFarWeight {
		t.Fatalf("weights %v", shares)
	}
	if got := servers(d.HTTP.Services[name+"-near"]); !slices.Equal(got, []string{"http://100.64.0.1:31000", "http://100.64.0.2:31000"}) {
		t.Fatalf("near %v", got)
	}
	if got := servers(d.HTTP.Services[name+"-far"]); !slices.Equal(got, []string{"http://100.64.0.3:31000"}) {
		t.Fatalf("far %v", got)
	}
	for _, child := range []string{name + "-near", name + "-far"} {
		if d.HTTP.Services[child].LoadBalancer.HealthCheck == nil {
			t.Fatalf("%s is not health checked", child)
		}
	}
	// From sgp the roles swap.
	d = renderDoc(t, in, Options{NodeID: "n3"})
	if got := servers(d.HTTP.Services[name+"-near"]); !slices.Equal(got, []string{"http://100.64.0.3:31000"}) {
		t.Fatalf("sgp near %v", got)
	}
	if got := servers(d.HTTP.Services[name+"-far"]); len(got) != 2 {
		t.Fatalf("sgp far %v", got)
	}
	// An ingress node without a region, or one whose region holds no member, uses one flat pool.
	for _, node := range []string{"n9", ""} {
		d = renderDoc(t, in, Options{NodeID: node})
		if s := d.HTTP.Services[name]; s.Weighted != nil || len(servers(s)) != 3 {
			t.Fatalf("node %q: %+v", node, s)
		}
	}
	in.NodeRegions["n9"] = "ewr"
	d = renderDoc(t, in, Options{NodeID: "n9"})
	if s := d.HTTP.Services[name]; s.Weighted != nil || len(servers(s)) != 3 {
		t.Fatalf("a region without members: %+v", s)
	}
}

func TestStorageClusterWithMembersDown(t *testing.T) {
	name := ServiceName("s1", "env")
	// The head and one member are unhealthy: the pool shrinks to the healthy member, wherever it is.
	in := clusterInput()
	in.Instances[0].State = core.InstanceFailed
	in.Instances[1].State = core.InstanceStarting
	d := renderDoc(t, in, Options{NodeID: "n1"})
	if s := d.HTTP.Services[name]; s.Weighted != nil || !slices.Equal(servers(s), []string{"http://100.64.0.3:31000"}) {
		t.Fatalf("pool %+v", s)
	}
	if _, ok := d.HTTP.Routers[DomainRouterPrefix+"s3d"]; !ok {
		t.Fatal("the endpoint lost its router while a member is healthy")
	}
	// With the whole nrt region down the nrt ingress still serves from sgp.
	in = clusterInput()
	in.Instances[0].Weight, in.Instances[1].Weight = 0, 0
	d = renderDoc(t, in, Options{NodeID: "n1"})
	if s := d.HTTP.Services[name]; s.Weighted != nil || !slices.Equal(servers(s), []string{"http://100.64.0.3:31000"}) {
		t.Fatalf("pool %+v", s)
	}
	// Nothing healthy: no service, the endpoint answers with the not-ready page, like any service.
	in = clusterInput()
	for i := range in.Instances {
		in.Instances[i].State = core.InstanceFailed
	}
	d = renderDoc(t, in, Options{NodeID: "n1"})
	if _, ok := d.HTTP.Services[name]; ok {
		t.Fatal("a service without a healthy backend")
	}
	if r, ok := d.HTTP.Routers[NotReadyRouterPrefix+"s3d"]; !ok || r.Service == name {
		t.Fatalf("routers %v", d.HTTP.Routers)
	}
	// The head down alone keeps the endpoint alive through the members.
	in = clusterInput()
	in.Instances = in.Instances[1:]
	d = renderDoc(t, in, Options{NodeID: "n2"})
	if got := append(servers(d.HTTP.Services[name+"-near"]), servers(d.HTTP.Services[name+"-far"])...); len(got) != 2 {
		t.Fatalf("pool %v", got)
	}
}

func TestStorageClusterLeavesOtherStoragesAlone(t *testing.T) {
	// Without a member map a project's storage routes exactly as before: its own instance only,
	// and a member is not routed under its own name (it is not public).
	in := clusterInput()
	in.StorageMembers = nil
	d := renderDoc(t, in, Options{NodeID: "n1"})
	name := ServiceName("s1", "env")
	if got := servers(d.HTTP.Services[name]); !slices.Equal(got, []string{"http://100.64.0.1:31000"}) {
		t.Fatalf("pool %v", got)
	}
	if d.HTTP.Services[name].Weighted != nil {
		t.Fatal("a single backend got a weighted service")
	}
	// A single-node storage is untouched by someone else's cluster.
	in = clusterInput()
	in.Services["solo"] = core.Service{ID: "solo", OrgID: "org1", ProjectID: "p2", Platform: core.PlatformStorage, Port: 9000, Public: true}
	in.Instances = append(in.Instances, inst("i9", "solo", "env2", "dep-solo", "100.64.0.9:31000", 100))
	in.Domains = append(in.Domains, core.Domain{ID: "solod", OrgID: "org1", ServiceID: "solo", EnvironmentID: "env2", Hostname: "s3.solo.example.com", StorageEndpoint: true})
	d = renderDoc(t, in, Options{NodeID: "n1"})
	if got := servers(d.HTTP.Services[ServiceName("solo", "env2")]); !slices.Equal(got, []string{"http://100.64.0.9:31000"}) {
		t.Fatalf("solo %v", got)
	}
}

// A wrong member map never pools another tenant's backends or a service that is no storage.
func TestStorageClusterMembersAreCheckedByTheRenderer(t *testing.T) {
	name := ServiceName("s1", "env")
	for what, mutate := range map[string]func(*Input){
		"another organization": func(in *Input) {
			s := in.Services["s2"]
			s.OrgID = "org2"
			in.Services["s2"] = s
		},
		"another project": func(in *Input) {
			s := in.Services["s2"]
			s.ProjectID = "p2"
			in.Services["s2"] = s
		},
		"not storage": func(in *Input) {
			s := in.Services["s2"]
			s.Platform = ""
			in.Services["s2"] = s
		},
		"instance of another organization": func(in *Input) { in.Instances[1].OrgID = "org2" },
		"head is not storage": func(in *Input) {
			s := in.Services["s1"]
			s.Platform = ""
			in.Services["s1"] = s
		},
	} {
		in := clusterInput()
		in.NodeRegions = nil
		mutate(&in)
		d := renderDoc(t, in, Options{NodeID: "n1"})
		for _, u := range servers(d.HTTP.Services[name]) {
			if u == "http://100.64.0.2:31000" {
				t.Errorf("%s: pooled %s", what, u)
			}
		}
	}
}

// Public bucket domains are served by the edge: the cluster's members are its backends too.
func TestStorageClusterBucketDomainBackends(t *testing.T) {
	in := clusterInput()
	in.Domains = append(in.Domains, core.Domain{ID: "cdn", OrgID: "org1", ServiceID: "s1", EnvironmentID: "env", Hostname: "cdn.example.com", StorageBucket: "assets"})
	in.Storage = map[string]core.StorageEdgeHost{"cdn": {Bucket: "assets", Generation: "g1", Cache: core.StorageBucketCache{Mode: "ttl", TTLSeconds: 60}}}
	r, err := Render(in, Options{NodeID: "n1"})
	if err != nil {
		t.Fatal(err)
	}
	if r.Edge == nil || len(r.Edge.Hosts) != 1 {
		t.Fatalf("edge %+v", r.Edge)
	}
	var urls []string
	regions := map[string]string{}
	for _, b := range r.Edge.Hosts[0].Backends {
		urls = append(urls, b.Url)
		regions[b.Url] = b.Region
	}
	sort.Strings(urls)
	if !slices.Equal(urls, []string{"http://100.64.0.1:31000", "http://100.64.0.2:31000", "http://100.64.0.3:31000"}) {
		t.Fatalf("edge backends %v", urls)
	}
	if regions["http://100.64.0.3:31000"] != "sgp" || regions["http://100.64.0.1:31000"] != "nrt" {
		t.Fatalf("regions %v", regions)
	}
}
