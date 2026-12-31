package api

import (
	"cmp"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// Release state (last_failure) and runtime state (runtime_status, instances) are reported
// apart, and the listing answers what envSummary answers.
func TestServiceSummaryRuntimeAndReleaseState(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	prod, err := os.Environment(ctx, w.prod)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
	failedAt := t0.Add(time.Hour)
	longReason := strings.Repeat("é", maxFailureReason+20)

	// instance of the old (live) or newer (failed) deployment
	type inst struct {
		node   string // empty: a node that serves
		member int
		newer  bool
		state  core.InstanceState
		reason string
		weight int
	}
	healthy := func(member int) inst { return inst{member: member, state: core.InstanceHealthy, weight: 100} }
	proxy := healthy(databases.ProxyMember)
	down := func(member int) inst { return inst{member: member, state: core.InstanceFailed} }
	on := func(node string, i inst) inst { i.node = node; return i }
	for _, n := range []core.Node{
		{ID: "nod_1", Name: "one", Status: core.NodeOnline},
		{ID: "nod_lost", Name: "lost", Status: core.NodeOffline, LastSeen: time.Now().Add(-24 * time.Hour)},
		{ID: "nod_back", Name: "back", Status: core.NodeOffline, LastSeen: time.Now()},
	} {
		if err := h.db.System().UpsertNode(ctx, &n); err != nil {
			t.Fatal(err)
		}
	}
	two := []core.DBRole{core.DBPrimary, core.DBReplica}

	cases := []struct {
		name      string
		kind      string // database kind; empty: a web service
		replicas  int
		members   []core.DBRole
		instances []inst
		failed    bool // a newer deployment failed
		noLive    bool
		worker    bool // no port
		pending   bool // the outcome of a promotion is not known
		wantCount int
		want      string // runtime_status
	}{
		{name: "failed deploy, old instance serves", instances: []inst{healthy(0)}, failed: true, wantCount: 1},
		{name: "failed deploy, instance unhealthy", instances: []inst{{state: core.InstanceHealthy, reason: "probe failing", weight: 0}}, failed: true, want: "unhealthy"},
		{name: "failed first deploy", failed: true, noLive: true},
		{name: "healthy deploy", instances: []inst{healthy(0)}, wantCount: 1},
		{name: "cluster, dead primary beside healthy proxy", kind: "postgres", replicas: 2, members: two,
			instances: []inst{down(0), healthy(1), proxy}, wantCount: 1, want: "unhealthy"},
		{name: "cluster, primary with health reason", kind: "postgres", members: two[:1],
			instances: []inst{{state: core.InstanceHealthy, reason: "stopped", weight: 100}, proxy}, want: "unhealthy"},
		{name: "cluster, primary of the failed deployment", kind: "postgres", replicas: 2, members: two,
			instances: []inst{{member: 0, newer: true, state: core.InstanceHealthy, weight: 100}, healthy(1), proxy}, failed: true, wantCount: 2},
		{name: "cluster, primary older than the live deployment", kind: "mysql", members: two[:1],
			instances: []inst{healthy(0), {member: databases.ProxyMember, newer: true, state: core.InstanceHealthy, weight: 100}}, wantCount: 1},
		{name: "cluster, no proxy", kind: "postgres", members: two[:1], instances: []inst{healthy(0)}, wantCount: 1, want: "unhealthy"},
		{name: "cluster, replica down", kind: "redis", replicas: 2, members: two,
			instances: []inst{healthy(0), proxy}, failed: true, wantCount: 1, want: "degraded"},
		{name: "cluster, no recorded primary", kind: "redis", members: two[1:], instances: []inst{healthy(0), proxy}, wantCount: 1, want: "unhealthy"},
		{name: "cluster, promotion pending", kind: "postgres", replicas: 2, members: two,
			instances: []inst{healthy(0), healthy(1), proxy}, failed: true, pending: true, wantCount: 2, want: "unhealthy"},
		{name: "failed deploy, node lost", instances: []inst{on("nod_lost", healthy(0))}, failed: true, want: "unhealthy"},
		{name: "failed deploy, node reconnecting", instances: []inst{on("nod_back", healthy(0))}, failed: true, wantCount: 1},
		{name: "failed deploy, background service on a lost node", worker: true, instances: []inst{on("nod_lost", healthy(0))}, failed: true, want: "unhealthy"},
		{name: "one of two nodes lost", replicas: 2, instances: []inst{healthy(0), on("nod_lost", healthy(0))}, wantCount: 1, want: "degraded"},
		{name: "cluster, node of the primary lost", kind: "postgres", replicas: 2, members: two,
			instances: []inst{on("nod_lost", healthy(0)), healthy(1), proxy}, failed: true, wantCount: 1, want: "unhealthy"},
		{name: "redis reached through the forwarders", kind: "redis", members: two[:1], instances: []inst{healthy(0)}, wantCount: 1},
		{name: "cluster without proxies by design", kind: "mongodb", members: two[:1], instances: []inst{healthy(0)}, wantCount: 1},
		{name: "single copy without member rows", kind: "postgres", instances: []inst{healthy(0)}, wantCount: 1},
	}

	ids := make([]string, len(cases))
	failures := make([]string, len(cases))
	for i, tc := range cases {
		svc := &core.Service{ProjectID: w.project, Slug: "s" + string(rune('a'+i)), Name: tc.name, Port: 5432,
			Replicas: max(tc.replicas, 1), Source: core.Source{Type: core.SourceImage, Image: "x:1"}}
		if tc.worker {
			svc.Port = 0
		}
		if tc.kind != "" {
			svc.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: tc.kind}
		}
		svc.Defaults()
		svc.Replicas = max(tc.replicas, 1)
		if err := os.CreateService(ctx, svc); err != nil {
			t.Fatal(err)
		}
		ids[i] = svc.ID
		dep := func(st core.DeployStatus, at time.Time, reason string) *core.Deployment {
			d := &core.Deployment{ServiceID: svc.ID, EnvironmentID: prod.ID, Status: st, Trigger: "manual", Image: "img",
				CreatedAt: at, FinishedAt: at, Error: reason}
			if err := os.CreateDeployment(ctx, d); err != nil {
				t.Fatal(err)
			}
			return d
		}
		var live, newer *core.Deployment
		if !tc.noLive {
			live = dep(core.DeployLive, t0, "")
		}
		newer = live
		if tc.failed {
			newer = dep(core.DeployFailed, failedAt, longReason)
			failures[i] = newer.ID
		}
		for ord, role := range tc.members {
			if err := os.PutDBMember(ctx, &core.DBMember{ServiceID: svc.ID, EnvironmentID: prod.ID, Ordinal: ord, NodeID: "nod_1", Role: role, PromotionPending: tc.pending && role == core.DBReplica}); err != nil {
				t.Fatal(err)
			}
		}
		for _, in := range tc.instances {
			d := live
			if in.newer {
				d = newer
			}
			v := &core.Instance{DeploymentID: d.ID, NodeID: cmp.Or(in.node, "nod_1"), State: in.state, Weight: in.weight, Member: in.member, DNSCode: prod.DNSCode}
			if err := os.CreateInstance(ctx, v); err != nil {
				t.Fatal(err)
			}
			if in.reason != "" {
				if err := os.SetInstanceHealthReason(ctx, v.ID, in.reason); err != nil {
					t.Fatal(err)
				}
			}
		}
	}

	var listed list[serviceView]
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/projects/"+w.project+"/services", nil, &listed)
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, err := os.Service(ctx, ids[i])
			if err != nil {
				t.Fatal(err)
			}
			st, err := h.s.envSummary(ctx, os, svc, prod)
			if err != nil {
				t.Fatal(err)
			}
			if st.Instances != tc.wantCount || st.RuntimeStatus != tc.want {
				t.Fatalf("instances %d runtime %q, want %d %q", st.Instances, st.RuntimeStatus, tc.wantCount, tc.want)
			}
			if !tc.failed {
				if st.LastFailure != nil {
					t.Fatalf("last_failure %+v", st.LastFailure)
				}
			} else if f := st.LastFailure; f == nil || f.DeploymentID != failures[i] || !f.At.Equal(failedAt) ||
				utf8.RuneCountInString(f.Reason) != maxFailureReason+1 || !utf8.ValidString(f.Reason) {
				t.Fatalf("last_failure %+v", f)
			}
			one, _ := json.Marshal(st)
			var bulk []byte
			for _, v := range listed.Items {
				if v.ID != ids[i] {
					continue
				}
				for _, e := range v.Environments {
					if e.EnvironmentID == prod.ID {
						bulk, _ = json.Marshal(e)
					}
				}
			}
			if string(one) != string(bulk) {
				t.Fatalf("listing differs from envSummary\ngot:  %s\nwant: %s", bulk, one)
			}
		})
	}
}
