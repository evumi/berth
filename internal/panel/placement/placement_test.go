package placement

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// fakeOrg is one org's slice of the store; rows of other orgs are kept apart by org id.
type fakeOrg struct {
	org     string
	envs    []core.Environment
	insts   []core.Instance
	volume  map[string]string // service/env -> node
	members []core.DBMember
	ext     map[string]*store.ExternalAccess
	stopped []core.Instance             // instances of earlier deployments (any state), for the legacy volume fallback
	live    map[string]*core.Deployment // service/env -> live deployment
}

func (f *fakeOrg) LiveDeployment(_ context.Context, svc, env string) (*core.Deployment, error) {
	if d := f.live[svc+"/"+env]; d != nil {
		return d, nil
	}
	return nil, core.ErrNotFound
}

func (f *fakeOrg) Environment(_ context.Context, id string) (*core.Environment, error) {
	for _, e := range f.envs {
		if e.ID == id && e.OrgID == f.org {
			return &e, nil
		}
	}
	return nil, core.ErrNotFound
}

func (f *fakeOrg) Environments(_ context.Context, projectID string) ([]core.Environment, error) {
	var out []core.Environment
	for _, e := range f.envs {
		if e.ProjectID == projectID && e.OrgID == f.org {
			out = append(out, e)
		}
	}
	return out, nil
}

func (f *fakeOrg) ServiceInstances(_ context.Context, svc, env string) ([]core.Instance, error) {
	var out []core.Instance
	for _, in := range f.insts {
		if in.ServiceID == svc && in.EnvironmentID == env && in.OrgID == f.org {
			out = append(out, in)
		}
	}
	return out, nil
}

func (f *fakeOrg) VolumeNode(_ context.Context, svc, env string) (string, error) {
	return f.volume[svc+"/"+env], nil
}

func (f *fakeOrg) DBMembers(_ context.Context, svc, env string) ([]core.DBMember, error) {
	var out []core.DBMember
	for _, m := range f.members {
		if m.ServiceID == svc && m.EnvironmentID == env && m.OrgID == f.org {
			out = append(out, m)
		}
	}
	return out, nil
}

func (f *fakeOrg) ExternalAccess(_ context.Context, svc string) (*store.ExternalAccess, error) {
	if a, ok := f.ext[svc]; ok && a.OrgID == f.org {
		return a, nil
	}
	return nil, core.ErrNotFound
}

// DeploymentPage and Instances serve the legacy volume fallback from stopped instances
// (deployment id = instance's DeploymentID; one deployment per instance, newest last in insts).
func (f *fakeOrg) DeploymentPage(_ context.Context, svc string, flt store.DeploymentFilter) ([]core.Deployment, error) {
	var out []core.Deployment
	for _, in := range slices.Backward(f.stopped) {
		if in.ServiceID == svc && in.OrgID == f.org && (flt.EnvironmentID == "" || in.EnvironmentID == flt.EnvironmentID) {
			out = append(out, core.Deployment{ID: in.DeploymentID, ServiceID: svc, EnvironmentID: in.EnvironmentID})
		}
	}
	return out, nil
}

func (f *fakeOrg) Instances(_ context.Context, dep string) ([]core.Instance, error) {
	var out []core.Instance
	for _, in := range f.stopped {
		if in.DeploymentID == dep && in.OrgID == f.org {
			out = append(out, in)
		}
	}
	return out, nil
}

type fakeNodes []core.Node

func (n fakeNodes) ListNodes(context.Context) ([]core.Node, error) { return n, nil }

type schedulable struct{}

func (schedulable) Schedulable(n core.Node) bool {
	return n.Worker && n.Status == core.NodeOnline && !n.Cordoned
}

var nodes = fakeNodes{
	{ID: "nod_hk1", Name: "hk-1", Region: "hk", Worker: true, Status: core.NodeOnline},
	{ID: "nod_hk2", Name: "hk-2", Region: "hk", Worker: true, Status: core.NodeOnline},
	{ID: "nod_sg1", Name: "sg-1", Region: "sg", Worker: true, Status: core.NodeOnline},
	{ID: "nod_us1", Name: "us-1", Region: "us-west", Worker: true, Status: core.NodeOnline},
	{ID: "nod_eu1", Name: "eu-1", Region: "eu", Worker: true, Status: core.NodeOffline},
	{ID: "nod_bare", Name: "bare", Worker: true, Status: core.NodeOnline},
}

const org = "org_a"

func baseOrg() *fakeOrg {
	return &fakeOrg{org: org,
		envs: []core.Environment{
			{ID: "env_prod", OrgID: org, ProjectID: "prj", Kind: core.EnvProduction, Name: "production"},
			{ID: "env_pr", OrgID: org, ProjectID: "prj", Kind: core.EnvPreview, Name: "pr-1"},
			{ID: "env_gone", OrgID: org, ProjectID: "prj", Kind: core.EnvPreview, Name: "pr-0", Status: core.EnvDeleted},
		},
		volume: map[string]string{}, ext: map[string]*store.ExternalAccess{}}
}

func inst(id, env, node string, member int, st core.InstanceState) core.Instance {
	return core.Instance{ID: id, OrgID: org, ServiceID: "svc", EnvironmentID: env, NodeID: node, Member: member, State: st}
}

func web(replicas int) *core.Service {
	return &core.Service{ID: "svc", OrgID: org, ProjectID: "prj", Replicas: replicas, Source: core.Source{Type: core.SourceImage, Image: "x"}}
}

func stateful() *core.Service {
	s := web(1)
	s.Stateful, s.Volumes = true, []core.Volume{{Name: "data", MountPath: "/data"}}
	return s
}

func db(kind string, replicas int) *core.Service {
	s := web(replicas)
	s.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: kind}
	s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
	return s
}

func codes(ws []Warning) string {
	var out []string
	for _, w := range ws {
		out = append(out, w.Code)
	}
	return strings.Join(out, ",")
}

func TestEvaluate(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		svc       *core.Service
		regions   []string
		setup     func(f *fakeOrg)
		want      Requirement
		conflicts []string // kind@node
		warnings  string
	}{
		{name: "auto ignores everything", svc: stateful(), regions: nil,
			setup: func(f *fakeOrg) { f.volume["svc/env_prod"] = "nod_hk1" }, want: None},
		{name: "stateless inside", svc: web(2), regions: []string{"hk", "sg"},
			setup: func(f *fakeOrg) {
				f.insts = append(f.insts, inst("i1", "env_prod", "nod_hk1", 0, core.InstanceHealthy), inst("i2", "env_prod", "nod_sg1", 0, core.InstanceHealthy))
			}, want: None},
		{name: "stateless outside redeploys", svc: web(1), regions: []string{"us-west"},
			setup: func(f *fakeOrg) {
				f.insts = append(f.insts, inst("i1", "env_prod", "nod_hk1", 0, core.InstanceHealthy))
			},
			want: Redeploy},
		{name: "outside in a preview counts", svc: web(1), regions: []string{"hk"},
			setup: func(f *fakeOrg) { f.insts = append(f.insts, inst("i1", "env_pr", "nod_sg1", 0, core.InstanceDraining)) },
			want:  Redeploy},
		{name: "deleted environment and stopped instances ignored", svc: web(1), regions: []string{"hk"},
			setup: func(f *fakeOrg) {
				f.insts = append(f.insts, inst("i1", "env_gone", "nod_sg1", 0, core.InstanceHealthy), inst("i2", "env_prod", "nod_sg1", 0, core.InstanceStopped))
			}, want: None},
		{name: "regionless node is outside", svc: web(1), regions: []string{"hk"},
			setup: func(f *fakeOrg) {
				f.insts = append(f.insts, inst("i1", "env_prod", "nod_bare", 0, core.InstanceHealthy))
			},
			want: Redeploy},
		{name: "recorded volume outside", svc: stateful(), regions: []string{"us-west"},
			setup: func(f *fakeOrg) {
				f.volume["svc/env_prod"] = "nod_hk1"
				f.insts = append(f.insts, inst("i1", "env_prod", "nod_hk1", 0, core.InstanceHealthy))
			}, want: DataMigrationRequired, conflicts: []string{"volume@hk-1"}},
		{name: "volume of live instance when none recorded", svc: stateful(), regions: []string{"us-west"},
			setup: func(f *fakeOrg) { f.insts = append(f.insts, inst("i1", "env_pr", "nod_sg1", 0, core.InstanceHealthy)) },
			want:  DataMigrationRequired, conflicts: []string{"volume@sg-1"}},
		{name: "volume inside, two regions warns", svc: stateful(), regions: []string{"hk", "sg"},
			setup: func(f *fakeOrg) { f.volume["svc/env_prod"] = "nod_hk1" }, want: None,
			warnings: "volume_single_region,replicas_below_regions"},
		{name: "volume on a removed node is no conflict", svc: stateful(), regions: []string{"hk"},
			setup: func(f *fakeOrg) { f.volume["svc/env_prod"] = "nod_removed" }, want: None},
		{name: "external access outside", svc: db("mongodb", 1), regions: []string{"hk"},
			setup: func(f *fakeOrg) {
				f.ext["svc"] = &store.ExternalAccess{OrgID: org, ServiceID: "svc", Enabled: true, NodeID: "nod_sg1"}
			}, want: DataMigrationRequired, conflicts: []string{"external_access@sg-1"}},
		{name: "disabled external access ignored", svc: db("postgres", 1), regions: []string{"hk"},
			setup: func(f *fakeOrg) {
				f.ext["svc"] = &store.ExternalAccess{OrgID: org, ServiceID: "svc", Enabled: false, NodeID: "nod_sg1"}
			}, want: None},
		{name: "postgres members move by replication", svc: db("postgres", 2), regions: []string{"us-west"},
			setup: func(f *fakeOrg) {
				f.members = []core.DBMember{{OrgID: org, ServiceID: "svc", EnvironmentID: "env_prod", Ordinal: 0, NodeID: "nod_hk1", Role: core.DBPrimary},
					{OrgID: org, ServiceID: "svc", EnvironmentID: "env_prod", Ordinal: 1, NodeID: "nod_us1", Role: core.DBReplica}}
				f.insts = append(f.insts, inst("m0", "env_prod", "nod_hk1", 0, core.InstanceHealthy), inst("p", "env_prod", "nod_sg1", databases.ProxyMember, core.InstanceHealthy))
			}, want: Replication},
		{name: "replication member limit", svc: db("redis", 3), regions: []string{"us-west"},
			setup: func(f *fakeOrg) {
				for i, n := range []string{"nod_hk1", "nod_hk2", "nod_sg1"} {
					f.members = append(f.members, core.DBMember{OrgID: org, ServiceID: "svc", EnvironmentID: "env_prod", Ordinal: i, NodeID: n, Role: core.DBReplica})
				}
			}, want: Replication, warnings: "replication_member_limit"},
		{name: "libsql members move by replication", svc: func() *core.Service {
			s := db("libsql", 3)
			s.Platform = core.PlatformD2
			return s
		}(), regions: []string{"us-west"},
			setup: func(f *fakeOrg) {
				for i, n := range []string{"nod_hk1", "nod_sg1", "nod_us1"} {
					f.members = append(f.members, core.DBMember{OrgID: org, ServiceID: "svc", EnvironmentID: "env_prod", Ordinal: i, NodeID: n, Role: core.DBReplica})
				}
			}, want: Replication},
		{name: "mongodb members move by replication", svc: db("mongodb", 3), regions: []string{"hk"},
			setup: func(f *fakeOrg) {
				for i, n := range []string{"nod_hk1", "nod_sg1", "nod_us1"} {
					f.members = append(f.members, core.DBMember{OrgID: org, ServiceID: "svc", EnvironmentID: "env_prod", Ordinal: i, NodeID: n, Role: core.DBReplica})
				}
			}, want: Replication},
		{name: "cluster not deployed as members uses member 0's node", svc: db("mysql", 1), regions: []string{"hk"},
			setup: func(f *fakeOrg) {
				f.insts = append(f.insts, inst("m0", "env_prod", "nod_sg1", 0, core.InstanceHealthy))
			},
			want: Replication},
		{name: "single postgres copy not running: its volume needs migration", svc: db("postgres", 1), regions: []string{"hk"},
			setup: func(f *fakeOrg) { f.volume["svc/env_prod"] = "nod_sg1" }, want: DataMigrationRequired, conflicts: []string{"volume@sg-1"}},
		{name: "single postgres copy not running, unrecorded pin from its last copy", svc: db("postgres", 1), regions: []string{"hk"},
			setup: func(f *fakeOrg) {
				in := inst("old", "env_prod", "nod_sg1", 0, core.InstanceStopped)
				in.DeploymentID, in.ContainerID = "dep_old", "ctr"
				f.stopped = append(f.stopped, in)
			}, want: DataMigrationRequired, conflicts: []string{"volume@sg-1"}},
		{name: "sleeping stateful service: unrecorded pin from its last copy", svc: stateful(), regions: []string{"hk"},
			setup: func(f *fakeOrg) {
				failed := inst("newest", "env_prod", "nod_hk1", 0, core.InstanceFailed)
				failed.DeploymentID, failed.ContainerID = "dep_new", "ctr2"
				old := inst("old", "env_prod", "nod_sg1", 0, core.InstanceStopped)
				old.DeploymentID, old.ContainerID = "dep_old", "ctr"
				f.stopped = append(f.stopped, old, failed)
			}, want: DataMigrationRequired, conflicts: []string{"volume@sg-1"}},
		{name: "single mongodb copy outside moves by replication", svc: db("mongodb", 1), regions: []string{"hk"},
			setup: func(f *fakeOrg) {
				f.insts = append(f.insts, inst("m0", "env_prod", "nod_sg1", 0, core.InstanceHealthy))
			},
			want: Replication},
		{name: "one-member valkey is a volume", svc: func() *core.Service {
			s := db("redis", 1)
			s.Platform = core.PlatformValkey
			return s
		}(), regions: []string{"hk"},
			setup: func(f *fakeOrg) { f.volume["svc/env_prod"] = "nod_sg1" }, want: DataMigrationRequired, conflicts: []string{"volume@sg-1"}},
		{name: "unschedulable region warns", svc: web(2), regions: []string{"eu", "hk"}, want: None, warnings: "region_unschedulable"},
		{name: "fewer replicas than regions", svc: web(1), regions: []string{"hk", "sg"}, want: None, warnings: "replicas_below_regions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := baseOrg()
			if tc.setup != nil {
				tc.setup(f)
			}
			p, err := Evaluate(ctx, Deps{Store: f, Nodes: nodes, Scheduler: schedulable{}}, tc.svc, tc.regions, "")
			if err != nil {
				t.Fatal(err)
			}
			if p.Requirement != tc.want {
				t.Fatalf("requirement %s, want %s (%+v)", p.Requirement, tc.want, p.Conflicts)
			}
			var got []string
			for _, c := range p.Conflicts {
				got = append(got, c.Kind+"@"+c.NodeName)
				if c.EnvironmentName == "" || c.Message == "" || c.Region == "" {
					t.Errorf("incomplete conflict %+v", c)
				}
			}
			if strings.Join(got, ",") != strings.Join(tc.conflicts, ",") {
				t.Fatalf("conflicts %v, want %v", got, tc.conflicts)
			}
			if codes(p.Warnings) != tc.warnings {
				t.Fatalf("warnings %q, want %q", codes(p.Warnings), tc.warnings)
			}
			if (p.Requirement == DataMigrationRequired) != (p.Refuse() != nil) {
				t.Fatal("Refuse disagrees with the requirement")
			}
		})
	}
}

func TestPlanShape(t *testing.T) {
	ctx := context.Background()
	f := baseOrg()
	svc := db("postgres", 2)
	f.members = []core.DBMember{{OrgID: org, ServiceID: "svc", EnvironmentID: "env_prod", Ordinal: 0, NodeID: "nod_hk1", Role: core.DBPrimary},
		{OrgID: org, ServiceID: "svc", EnvironmentID: "env_prod", Ordinal: 1, NodeID: "nod_sg1", Role: core.DBReplica}}
	f.insts = []core.Instance{inst("m1", "env_prod", "nod_sg1", 1, core.InstanceHealthy), inst("m0", "env_prod", "nod_hk1", 0, core.InstanceHealthy),
		inst("px", "env_prod", "nod_bare", databases.ProxyMember, core.InstanceStarting), inst("pr", "env_pr", "nod_us1", 0, core.InstanceHealthy)}
	p, err := Evaluate(ctx, Deps{Store: f, Nodes: nodes, Scheduler: schedulable{}}, svc, []string{"us-west", "hk"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if p.EnvironmentID != "env_prod" || p.Mode != "selected" || p.Replicas != 2 || p.Requirement != Replication || p.Volume != nil {
		t.Fatalf("plan %+v", p)
	}
	var regions []string
	for _, r := range p.Regions {
		regions = append(regions, fmt.Sprintf("%s:%v:%v:%d", r.Region, r.Selected, r.Available, r.Instances))
	}
	if got := strings.Join(regions, " "); got != "us-west:true:true:0 hk:true:true:1 :false:false:1 sg:false:true:1" {
		t.Fatalf("regions %s", got)
	}
	var insts []string
	for _, in := range p.Instances {
		m := "-"
		if in.Member != nil {
			m = fmt.Sprint(*in.Member)
		}
		insts = append(insts, fmt.Sprintf("%s:%s:%s:%v:%s:%s", in.ID, in.NodeName, in.Region, in.InSelection, m, in.Role))
	}
	if got := strings.Join(insts, " "); got != "px:bare::false:-:proxy m0:hk-1:hk:true:0:primary m1:sg-1:sg:false:1:replica" {
		t.Fatalf("instances %s", got)
	}
	b, _ := json.Marshal(p)
	for _, s := range []string{`"conflicts":[]`, `"warnings":[]`, `"volume":null`, `"deployment_regions":["us-west","hk"]`} {
		if !strings.Contains(string(b), s) {
			t.Errorf("json lacks %s: %s", s, b)
		}
	}
	if strings.Contains(string(b), "nod_") {
		t.Errorf("node ids leaked: %s", b)
	}

	// Auto: arrays, not null; a preview environment by id.
	p, err = Evaluate(ctx, Deps{Store: f, Nodes: nodes, Scheduler: schedulable{}}, web(1), nil, "env_pr")
	if err != nil {
		t.Fatal(err)
	}
	b, _ = json.Marshal(p)
	if p.Mode != "auto" || !strings.Contains(string(b), `"deployment_regions":[]`) || p.EnvironmentID != "env_pr" {
		t.Fatalf("auto plan %s", b)
	}

	// Stateful volume view.
	f.volume["svc/env_prod"] = "nod_hk1"
	p, err = Evaluate(ctx, Deps{Store: f, Nodes: nodes, Scheduler: schedulable{}}, stateful(), []string{"hk"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if p.Volume == nil || *p.Volume != (VolumeView{NodeName: "hk-1", Region: "hk", InSelection: true}) {
		t.Fatalf("volume %+v", p.Volume)
	}
}

func TestEvaluateCrossOrg(t *testing.T) {
	ctx := context.Background()
	a := baseOrg()
	// org B's view of the same store: it sees none of A's rows.
	b := &fakeOrg{org: "org_b", envs: a.envs, insts: a.insts, volume: map[string]string{}, ext: map[string]*store.ExternalAccess{}}
	b.envs = append(b.envs, core.Environment{ID: "env_b", OrgID: "org_b", ProjectID: "prj_b", Kind: core.EnvProduction, Name: "production"})
	deps := Deps{Store: b, Nodes: nodes, Scheduler: schedulable{}}
	svcB := &core.Service{ID: "svc_b", OrgID: "org_b", ProjectID: "prj_b", Replicas: 1}
	// A's environment id is not found for B.
	if _, err := Evaluate(ctx, deps, svcB, nil, "env_prod"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("A's environment: %v", err)
	}
	// A's service (as if its id reached B's evaluator) has no environments, instances or pins for B.
	a.insts = append(a.insts, inst("i1", "env_prod", "nod_hk1", 0, core.InstanceHealthy))
	b.insts = a.insts
	if _, err := Evaluate(ctx, deps, web(1), []string{"sg"}, ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("A's project through B: %v", err)
	}
	// An environment of another project of the same org is not found either.
	a.envs = append(a.envs, core.Environment{ID: "env_other", OrgID: org, ProjectID: "prj2", Kind: core.EnvProduction})
	if _, err := Evaluate(ctx, Deps{Store: a, Nodes: nodes, Scheduler: schedulable{}}, web(1), nil, "env_other"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("other project: %v", err)
	}
	p, err := Evaluate(ctx, deps, svcB, []string{"sg"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Instances) != 0 || p.Requirement != None {
		t.Fatalf("B sees A's instances: %+v", p)
	}
}

// A service limited to (or running in) one region whose hostname points to an ingress in
// another region works over the mesh and crosses regions on every request. The plan says so,
// for the saved list and for a list being checked before it is saved.
func TestDNSFindings(t *testing.T) {
	ctx := context.Background()
	ingress := fakeNodes{
		{ID: "nod_hk1", Name: "hk-1", Region: "hk", Worker: true, Ingress: true, PublicIP: "203.0.113.2", Status: core.NodeOnline},
		{ID: "nod_us1", Name: "us-1", Region: "us-west", Worker: true, Ingress: true, PublicIP: "203.0.113.1", Status: core.NodeOnline},
		{ID: "nod_us2", Name: "us-2", Region: "us-west", Worker: true, Status: core.NodeOnline},
	}
	found := func(addr string) *core.DomainDNS {
		return &core.DomainDNS{Status: core.DomainDNSValid, Found: []core.DomainDNSRecord{{Type: "A", Value: addr}}}
	}
	domains := []core.Domain{
		{Hostname: "app.example.com", DNS: found("203.0.113.2")},   // points to the hk ingress
		{Hostname: "www.example.com", DNS: found("203.0.113.1")},   // points to the us ingress
		{Hostname: "cdn.example.com", DNS: found("198.51.100.77")}, // a proxy in front: not judged
		{Hostname: "new.example.com"},                              // never checked
	}
	f := baseOrg()
	f.insts = []core.Instance{inst("i1", "env_prod", "nod_us2", 0, core.InstanceHealthy)}
	svc := web(1)
	svc.Public = true
	deps := Deps{Store: f, Nodes: ingress, Scheduler: schedulable{}, Domains: func(_ context.Context, s, e string) ([]core.Domain, error) {
		if s != "svc" || e != "env_prod" {
			t.Fatalf("domains asked for %s/%s", s, e)
		}
		return domains, nil
	}}

	// Auto: it runs in us-west; the hostname that points to hk is the finding.
	p, err := Evaluate(ctx, deps, svc, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.DNS) != 1 || p.DNS[0].Host != "app.example.com" || p.DNS[0].PointsTo[0] != "hk-1 (hk)" || p.DNS[0].Recommended[0] != "us-1 (us-west)" || codes(p.Warnings) != WarnDNSCrossRegion {
		t.Fatalf("%+v %s", p.DNS, codes(p.Warnings))
	}
	// A list being checked before it is saved: moving the service to hk turns it around.
	p, err = Evaluate(ctx, deps, svc, []string{"hk"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.DNS) != 1 || p.DNS[0].Host != "www.example.com" || p.DNS[0].Recommended[0] != "hk-1 (hk)" || !strings.Contains(codes(p.Warnings), WarnDNSCrossRegion) {
		t.Fatalf("for a list that moves it to hk: %+v %s", p.DNS, codes(p.Warnings))
	}
	// Both regions selected: nothing crosses.
	if p, _ = Evaluate(ctx, deps, svc, []string{"hk", "us-west"}, ""); len(p.DNS) != 0 || strings.Contains(codes(p.Warnings), WarnDNSCrossRegion) {
		t.Fatalf("%+v", p.DNS)
	}
	// Not public, not running, or no domain source: no finding, and the field is an array.
	private := web(1)
	if p, _ = Evaluate(ctx, deps, private, nil, ""); len(p.DNS) != 0 {
		t.Fatalf("private service: %+v", p.DNS)
	}
	f.insts = nil
	if p, _ = Evaluate(ctx, deps, svc, nil, ""); len(p.DNS) != 0 {
		t.Fatalf("not running: %+v", p.DNS)
	}
	p, _ = Evaluate(ctx, Deps{Store: f, Nodes: ingress, Scheduler: schedulable{}}, svc, nil, "")
	if b, _ := json.Marshal(p); !strings.Contains(string(b), `"dns":[]`) {
		t.Fatalf("dns is not an array: %s", b)
	}
}

// A redeploy without a build reuses the live image, so a selected region whose workers all
// have another architecture is flagged. Unknown on either side flags nothing.
func TestEvaluateFlagsRegionsThatCannotRunTheImage(t *testing.T) {
	ctx := context.Background()
	archNodes := fakeNodes{
		{ID: "nod_hk1", Name: "hk-1", Region: "hk", Worker: true, Status: core.NodeOnline, Arch: "arm64"},
		{ID: "nod_hk2", Name: "hk-2", Region: "hk", Worker: true, Status: core.NodeOnline, Arch: "arm64"},
		{ID: "nod_sg1", Name: "sg-1", Region: "sg", Worker: true, Status: core.NodeOnline, Arch: "arm64"},
		{ID: "nod_sg2", Name: "sg-2", Region: "sg", Worker: true, Status: core.NodeOnline, Arch: "amd64"},
		{ID: "nod_us1", Name: "us-1", Region: "us-west", Worker: true, Status: core.NodeOnline}, // older agent
		{ID: "nod_eu1", Name: "eu-1", Region: "eu", Worker: true, Status: core.NodeOnline, Arch: "amd64", Cordoned: true},
		{ID: "nod_eu2", Name: "eu-2", Region: "eu", Worker: true, Status: core.NodeOnline, Arch: "arm64"},
	}
	eval := func(imageArch string) *Plan {
		t.Helper()
		f := baseOrg()
		f.live = map[string]*core.Deployment{"svc/env_prod": {ID: "dep", ServiceID: "svc", EnvironmentID: "env_prod", Image: "registry.example/app:1", ImageArch: imageArch}}
		p, err := Evaluate(ctx, Deps{Store: f, Nodes: archNodes, Scheduler: schedulable{}}, web(1), []string{"hk", "sg", "us-west", "eu"}, "")
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	flagged := func(p *Plan) string {
		var out []string
		for _, r := range p.Regions {
			if r.ArchMismatch {
				out = append(out, r.Region)
			}
		}
		return strings.Join(out, ",")
	}
	warned := func(p *Plan) int {
		n := 0
		for _, w := range p.Warnings {
			if w.Code == WarnRegionArchMismatch {
				n++
			}
		}
		return n
	}
	// hk: only arm64. sg: one amd64 worker. us-west: unknown. eu: its amd64 worker is cordoned.
	p := eval("amd64")
	if p.ImageArch != "amd64" || flagged(p) != "hk,eu" || warned(p) != 2 {
		t.Fatalf("amd64 image: arch %q flagged %q warnings %+v", p.ImageArch, flagged(p), p.Warnings)
	}
	for _, r := range p.Regions {
		if !r.Available {
			t.Fatalf("a region with schedulable workers stays available: %+v", r)
		}
	}
	// The image's architecture is unknown: no region is flagged.
	if p := eval(""); flagged(p) != "" || warned(p) != 0 {
		t.Fatalf("unknown image arch: flagged %q warnings %+v", flagged(p), p.Warnings)
	}
}
