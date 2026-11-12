package api

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// listServicesPerPair is the listing as it was built before the project-wide reads: one
// envSummary per service and environment.
func listServicesPerPair(t *testing.T, s *server, os store.OrgStore, projectID string) []byte {
	t.Helper()
	ctx := context.Background()
	svcs, err := os.Services(ctx, projectID)
	if err != nil {
		t.Fatal(err)
	}
	envs, err := os.Environments(ctx, projectID)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]serviceView, 0, len(svcs))
	for _, svc := range svcs {
		v := serviceView{Service: svc, D2: svc.Platform == core.PlatformD2, Environments: []envStatus{}}
		v.DeploymentRegions = nonNil(v.DeploymentRegions)
		for _, e := range envs {
			if e.Status == core.EnvDeleted {
				continue
			}
			st, err := s.envSummary(ctx, os, &svc, &e)
			if err != nil {
				t.Fatal(err)
			}
			v.Environments = append(v.Environments, st)
		}
		out = append(out, v)
	}
	var b bytes.Buffer
	if err := json.NewEncoder(&b).Encode(items(out)); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// pairReads counts the per-pair reads envSummary makes, which the listing must not make.
type pairReads struct {
	store.OrgStore
	n int
}

func (p *pairReads) Service(ctx context.Context, id string) (*core.Service, error) {
	p.n++
	return p.OrgStore.Service(ctx, id)
}
func (p *pairReads) Deployments(ctx context.Context, svc, env string, limit int) ([]core.Deployment, error) {
	p.n++
	return p.OrgStore.Deployments(ctx, svc, env, limit)
}
func (p *pairReads) LiveDeployment(ctx context.Context, svc, env string) (*core.Deployment, error) {
	p.n++
	return p.OrgStore.LiveDeployment(ctx, svc, env)
}
func (p *pairReads) Instances(ctx context.Context, dep string) ([]core.Instance, error) {
	p.n++
	return p.OrgStore.Instances(ctx, dep)
}
func (p *pairReads) ServiceInstances(ctx context.Context, svc, env string) ([]core.Instance, error) {
	p.n++
	return p.OrgStore.ServiceInstances(ctx, svc, env)
}
func (p *pairReads) Domains(ctx context.Context, svc, env string) ([]core.Domain, error) {
	p.n++
	return p.OrgStore.Domains(ctx, svc, env)
}

type nodeReads struct {
	store.SystemStore
	n int
}

func (r *nodeReads) ListNodes(ctx context.Context) ([]core.Node, error) {
	r.n++
	return r.SystemStore.ListNodes(ctx)
}

// The listing reads the project once, yet answers byte for byte what one envSummary per pair
// answered: latest and live deployments (ties included), instance states and weights,
// replicas, custom over generated domains, deleted environments and every hostname choice.
func TestListServicesMatchesPerPairSummaries(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	// After the world's own deployments, so a newer failure is the latest.
	t0 := time.Now().UTC().Truncate(time.Second).Add(time.Hour)

	var envs []*core.Environment
	for i, name := range []string{"pr-2", "pr-3", "pr-gone"} {
		e := &core.Environment{ProjectID: w.project, Kind: core.EnvPreview, Name: name, PRNumber: 2 + i}
		if err := os.CreateEnvironment(ctx, e); err != nil {
			t.Fatal(err)
		}
		envs = append(envs, e)
	}
	if err := os.UpdateEnvironmentStatus(ctx, envs[2].ID, core.EnvActive, core.EnvDeleted, "", t0); err != nil {
		t.Fatal(err)
	}
	prod, err := os.Environment(ctx, w.prod)
	if err != nil {
		t.Fatal(err)
	}
	pr1, err := os.Environment(ctx, w.preview)
	if err != nil {
		t.Fatal(err)
	}
	pr2 := envs[0]
	if pr2, err = os.Environment(ctx, pr2.ID); err != nil {
		t.Fatal(err)
	}
	api := &core.Service{ProjectID: w.project, Slug: "api", Name: "api", Port: 9000, Replicas: 3,
		Source: core.Source{Type: core.SourceImage, Image: "api:1"}}
	api.Defaults()
	if err := os.CreateService(ctx, api); err != nil {
		t.Fatal(err)
	}
	if api, err = os.Service(ctx, api.ID); err != nil || api.DNSLabel == "" {
		t.Fatalf("api %+v: %v", api, err)
	}
	worker := &core.Service{ProjectID: w.project, Slug: "worker", Name: "worker", Source: core.Source{Type: core.SourceImage, Image: "w:1"}}
	worker.Defaults()
	if err := os.CreateService(ctx, worker); err != nil {
		t.Fatal(err)
	}
	// A service of another project of the org must not leak into this listing.
	other := &core.Project{Slug: "other", Name: "Other"}
	otherEnv, err := os.CreateProject(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	otherSvc := &core.Service{ProjectID: other.ID, Slug: "o", Name: "o", Port: 80, Source: core.Source{Type: core.SourceImage, Image: "o:1"}}
	otherSvc.Defaults()
	if err := os.CreateService(ctx, otherSvc); err != nil {
		t.Fatal(err)
	}

	dep := func(svc, env string, st core.DeployStatus, at, finished time.Time) *core.Deployment {
		t.Helper()
		d := &core.Deployment{ServiceID: svc, EnvironmentID: env, Status: st, Trigger: "manual", Image: "img", CreatedAt: at, FinishedAt: finished}
		if err := os.CreateDeployment(ctx, d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	ins := func(d *core.Deployment, st core.InstanceState, weight int, env *core.Environment, label string) {
		t.Helper()
		if err := os.CreateInstance(ctx, &core.Instance{DeploymentID: d.ID, NodeID: "nod_1", State: st, Weight: weight,
			DNSCode: env.DNSCode, ServiceDNSLabel: label}); err != nil {
			t.Fatal(err)
		}
	}
	dom := func(svc, env, host string, generated bool, at time.Time) {
		t.Helper()
		if err := os.CreateDomain(ctx, &core.Domain{ServiceID: svc, EnvironmentID: env, Hostname: host, Generated: generated, CreatedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	// web: live in prod (healthy, withdrawn, draining, stopped) with a newer failure; live
	// with only a starting instance in pr-1 (two lives in the same second: the later insert).
	webLive := dep(w.svc, prod.ID, core.DeployLive, t0, t0.Add(time.Minute))
	ins(webLive, core.InstanceHealthy, 100, prod, "")
	ins(webLive, core.InstanceHealthy, 0, prod, "")
	ins(webLive, core.InstanceDraining, 100, prod, "")
	ins(webLive, core.InstanceStopped, 100, prod, "")
	dep(w.svc, prod.ID, core.DeployFailed, t0.Add(time.Hour), t0.Add(time.Hour+time.Second))
	dep(w.svc, pr1.ID, core.DeployLive, t0, time.Time{})
	ins(dep(w.svc, pr1.ID, core.DeployLive, t0, time.Time{}), core.InstanceStarting, 0, pr1, "")
	dom(w.svc, pr1.ID, "web-pr1.berth.test", true, t0)
	// api: two of three replicas healthy in prod with the service's label (degraded); one
	// healthy instance in pr-2 with a stale DNS code; a generated domain before a custom one.
	apiLive := dep(api.ID, prod.ID, core.DeployLive, t0, t0.Add(time.Second))
	ins(apiLive, core.InstanceHealthy, 50, prod, api.DNSLabel)
	ins(apiLive, core.InstanceHealthy, 50, prod, api.DNSLabel)
	dom(api.ID, prod.ID, "api.berth.test", true, t0)
	dom(api.ID, prod.ID, "api.example.com", false, t0.Add(time.Second))
	dom(api.ID, prod.ID, "api2.example.com", false, t0.Add(2*time.Second))
	stale := *pr2
	stale.DNSCode = "zzz999"
	ins(dep(api.ID, pr2.ID, core.DeployLive, t0, t0), core.InstanceHealthy, 1, &stale, api.DNSLabel)
	dep(api.ID, pr1.ID, core.DeployBuilding, t0.Add(2*time.Hour), time.Time{})
	// worker (no port): a live deployment without instances in prod, nothing elsewhere.
	dep(worker.ID, prod.ID, core.DeployLive, t0, t0)
	ins(dep(otherSvc.ID, otherEnv.ID, core.DeployLive, t0, t0), core.InstanceHealthy, 1, otherEnv, "")
	dom(otherSvc.ID, otherEnv.ID, "other.example.com", false, t0)

	path := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"
	for _, tc := range []struct {
		name  string
		nodes []core.Node
	}{
		{"no nodes", nil},
		{"short names everywhere", []core.Node{{ID: "nod_1", ShortEnvironmentDNS: true, ShortServiceDNS: true}}},
		{"service names not ready", []core.Node{{ID: "nod_1", ShortEnvironmentDNS: true, ShortServiceDNS: true}, {ID: "nod_2", ShortEnvironmentDNS: true}}},
		{"legacy node", []core.Node{{ID: "nod_1", ShortEnvironmentDNS: true, ShortServiceDNS: true}, {ID: "nod_3"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for i := range tc.nodes {
				if err := h.db.System().UpsertNode(ctx, &tc.nodes[i]); err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(func() {
				for _, n := range tc.nodes {
					_ = h.db.System().DeleteNode(ctx, n.ID)
				}
			})
			want := listServicesPerPair(t, h.s, os, w.project)
			got := w.owner.must(200, "GET", path, nil, nil).body
			if !bytes.Equal(got, want) {
				t.Fatalf("listing differs from per-pair summaries\ngot:  %s\nwant: %s", got, want)
			}
			var l list[serviceView]
			if err := json.Unmarshal(got, &l); err != nil || len(l.Items) != 4 || len(l.Items[0].Environments) != 4 {
				t.Fatalf("listing %s: %v", got, err)
			}

			// Reads stay per project: no per-pair store call, the node list at most once.
			pr := &pairReads{OrgStore: os}
			nr := &nodeReads{SystemStore: h.db.System()}
			ps, err := loadProjectSummaries(ctx, pr, nr, w.project)
			if err != nil {
				t.Fatal(err)
			}
			for _, svc := range l.Items {
				for _, e := range []*core.Environment{prod, pr1, pr2} {
					if _, err := ps.summary(ctx, &svc.Service, e); err != nil {
						t.Fatal(err)
					}
				}
			}
			if pr.n != 0 || nr.n > 1 {
				t.Fatalf("per-pair reads %d, node list reads %d", pr.n, nr.n)
			}
		})
	}
}
