package objectstorage

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func errStatus(err error) int {
	if e, ok := errors.AsType[*Error](err); ok {
		return e.Status
	}
	return 0
}

// standbyFixture runs a managed storage on node1 with a client per backend address.
func standbyFixture(t *testing.T) (*fixture, map[string]*fakeClient, *View) {
	t.Helper()
	f := setup(t)
	ctx := context.Background()
	must(t, f.st.System().UpsertNode(ctx, &core.Node{ID: "node3", BackendIP: "100.64.0.3", Worker: true, Status: core.NodeOffline}))
	clients := map[string]*fakeClient{"http://100.64.0.1:31900": f.c, "http://100.64.0.2:31901": newFake()}
	f.m.Client = func(_ context.Context, c Connection) (Client, error) {
		if fc, ok := clients[c.Endpoint]; ok {
			return fc, nil
		}
		return nil, errors.New("no backend " + c.Endpoint)
	}
	return f, clients, f.live(t)
}

func waitStandby(t *testing.T, f *fixture, status string) Standby {
	t.Helper()
	for range 200 {
		v, err := f.m.Get(context.Background(), "org1", "project", "")
		must(t, err)
		if len(v.Standbys) == 1 && v.Standbys[0].Status == status {
			return v.Standbys[0]
		}
		time.Sleep(10 * time.Millisecond)
	}
	v, _ := f.m.Get(context.Background(), "org1", "project", "")
	t.Fatalf("standby never %s: %+v", status, v.Standbys)
	return Standby{}
}

func TestStandbyValidation(t *testing.T) {
	f, _, _ := standbyFixture(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		nodes []string
	}{
		{"three", []string{"node2", "node3", "node4"}},
		{"duplicate", []string{"node2", "node2"}},
		{"primary", []string{"node1"}},
		{"offline", []string{"node3"}},
		{"unknown", []string{"node9"}},
	} {
		if _, err := f.m.SetStandbys(ctx, "org1", "project", tc.nodes, "user"); errStatus(err) != http.StatusUnprocessableEntity {
			t.Fatalf("%s: %v", tc.name, err)
		}
	}
	must(t, f.st.System().CreateOrg(ctx, &core.Org{ID: "org2", Slug: "other"}, "user", nil))
	if _, err := f.m.SetStandbys(ctx, "org2", "project", []string{"node2"}, "user"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("another org's project: %v", err)
	}
}

func TestStandbySeedFailoverAndReturn(t *testing.T) {
	f, clients, v := standbyFixture(t)
	ctx := context.Background()
	os := f.st.Org("org1")
	primaryID := v.ServiceID
	must(t, os.CreateDomain(ctx, &core.Domain{ID: "dom_s3", ServiceID: primaryID, EnvironmentID: f.prod.ID, Hostname: "s3.acme.example.com", StorageEndpoint: true}))
	b, err := f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "uploads"}, "user")
	must(t, err)
	app := &core.Service{ID: "app", ProjectID: "project", Name: "App", Source: core.Source{Type: core.SourceImage, Image: "whoami"}}
	must(t, os.CreateService(ctx, app))
	must(t, os.CreateDeployment(ctx, &core.Deployment{ID: "dep_app", ServiceID: "app", EnvironmentID: f.prod.ID, Status: core.DeployLive, CreatedAt: time.Now()}))
	_, err = f.m.Bind(ctx, "org1", "project", "", BindingInput{ServiceID: "app", Bucket: b.ID, Permission: "write"}, "user")
	must(t, err)
	must(t, f.c.Write(ctx, "uploads", Object{Key: "a.txt", Size: 1, ETag: "e1"}, strings.NewReader("a")))

	view, err := f.m.SetStandbys(ctx, "org1", "project", []string{"node2"}, "user")
	must(t, err)
	if len(view.Standbys) != 1 || view.Standbys[0].NodeID != "node2" || view.Standbys[0].Status != "provisioning" {
		t.Fatalf("standbys %+v", view.Standbys)
	}
	d, err := load(ctx, os, "project")
	must(t, err)
	standbyID := d.Standbys[0].ServiceID
	standby, err := os.Service(ctx, standbyID)
	must(t, err)
	if standby.Public || standby.Platform != Platform || !slices.Equal(standby.Command, MemberCommand()) {
		t.Fatalf("standby spec %+v", standby)
	}
	if pin, _ := os.VolumeNode(ctx, standbyID, f.prod.ID); pin != "node2" {
		t.Fatalf("standby pinned to %q", pin)
	}
	primary, err := os.Service(ctx, primaryID)
	must(t, err)
	if !slices.Equal(primary.Command, MemberCommand()) {
		t.Fatalf("primary command %v", primary.Command)
	}
	if deps, _ := os.Deployments(ctx, primaryID, f.prod.ID, 1); len(deps) != 1 || deps[0].Status != core.DeployQueued || deps[0].Trigger != "config" {
		t.Fatalf("primary redeploy %+v", deps)
	}

	// Only the primary pushes; each member runs with its own administrator key.
	labels := func(service string) *agentpb.RunContainer {
		return &agentpb.RunContainer{Labels: map[string]string{"berth.org": "org1", "berth.service": service, "berth.env": f.prod.ID, "berth.project": "project"}}
	}
	pr, err := f.m.PrepareRun(ctx, labels(primaryID))
	must(t, err)
	sr, err := f.m.PrepareRun(ctx, labels(standbyID))
	must(t, err)
	if pr.Env["BERTH_S3_PEER_0_URL"] != "http://"+standby.Slug+":9000" || pr.Env["BERTH_S3_PEER_0_SK"] != sr.Env["VAULTS3_SECRET_KEY"] || !slices.Contains(pr.Redact, pr.Env["BERTH_S3_PEER_0_SK"]) {
		t.Fatalf("primary peers %v", pr.Env)
	}
	if sr.Env["BERTH_S3_PEER_0_URL"] != "" || sr.Env["VAULTS3_SECRET_KEY"] == pr.Env["VAULTS3_SECRET_KEY"] {
		t.Fatal("a standby must not push and has its own key")
	}
	if strings.Contains(strings.Join(pr.Command, " "), pr.Env["BERTH_S3_PEER_0_AK"]) {
		t.Fatal("keys must reach the start script through the environment only")
	}

	// Seeding: buckets, settings, keys and objects reach the standby.
	must(t, os.CreateInstance(ctx, &core.Instance{ID: "ins_standby", ServiceID: standbyID, EnvironmentID: f.prod.ID, NodeID: "node2", BackendAddr: "100.64.0.2:31901", State: core.InstanceHealthy, Weight: 100}))
	f.m.reconcileProject(ctx, "org1", "project")
	waitStandby(t, f, "ready")
	sc := clients["http://100.64.0.2:31901"]
	if _, err := sc.Stat(ctx, "uploads", "a.txt"); err != nil {
		t.Fatalf("object not seeded: %v", err)
	}
	d, _ = load(ctx, os, "project")
	if _, ok := d.Bindings[0].Members[standbyID]; !ok || sc.grants[d.Bindings[0].User] == "" {
		t.Fatal("the binding has no key on the standby")
	}
	primarySecret := d.Bindings[0].Secret.ID

	// No failover while the primary's node is online.
	must(t, f.m.NodeOffline(ctx, "node1"))
	if d, _ = load(ctx, os, "project"); d.ServiceID != primaryID {
		t.Fatal("failed over from an online node")
	}

	n, _ := f.st.System().Node(ctx, "node1")
	n.Status = core.NodeOffline
	must(t, f.st.System().UpsertNode(ctx, n))
	must(t, f.m.NodeOffline(ctx, "node1"))
	must(t, f.m.NodeOffline(ctx, "node1")) // idempotent
	d, _ = load(ctx, os, "project")
	if d.ServiceID != standbyID || len(d.Standbys) != 1 || d.Standbys[0].ServiceID != primaryID || d.Standbys[0].Status != "offline" {
		t.Fatalf("after failover %+v", d)
	}
	if rs := d.Standbys[0].RecoverSince; rs == nil || !rs.Before(time.Now().Add(-recoverMargin+time.Minute)) {
		t.Fatalf("copy-back is not bounded to writes near the loss: %v", rs)
	}
	if d.Bindings[0].Secret.ID == primarySecret || d.Bindings[0].Members[primaryID].ID != primarySecret {
		t.Fatal("binding keys were not swapped")
	}
	if ds, _ := os.Domains(ctx, standbyID, f.prod.ID); len(ds) != 1 || ds[0].ID != "dom_s3" {
		t.Fatalf("domains %+v", ds)
	}
	if deps, _ := os.Deployments(ctx, "app", f.prod.ID, 1); len(deps) != 1 || deps[0].Status != core.DeployQueued || deps[0].Image != "registry.test/app:live" || deps[0].CommitSHA != "live-commit" {
		t.Fatalf("bound application not redeployed: %+v", deps)
	}
	if deps, _ := os.Deployments(ctx, standbyID, f.prod.ID, 1); len(deps) != 1 || deps[0].Status != core.DeployQueued {
		t.Fatalf("new primary not redeployed: %+v", deps)
	}
	np, err := f.m.PrepareRun(ctx, labels(standbyID))
	must(t, err)
	if np.Env["VAULTS3_SECRET_KEY"] != sr.Env["VAULTS3_SECRET_KEY"] || np.Env["BERTH_S3_PEER_0_URL"] != "" {
		t.Fatalf("new primary must keep its key and skip the offline peer: %v", np.Env)
	}
	got, err := f.m.Get(ctx, "org1", "project", "")
	must(t, err)
	if got.LastFailover == nil || got.LastFailover.FromNode != "node1" || got.LastFailover.ToNode != "node2" {
		t.Fatalf("view %+v", got.LastFailover)
	}
	entries, _ := os.AuditLog(ctx, 50, store.AuditCursor{})
	if !slices.ContainsFunc(entries, func(e core.AuditEntry) bool {
		return e.Action == "storage.failover" && strings.Contains(e.Meta, `"to_node":"node2"`)
	}) {
		t.Fatal("no failover audit entry")
	}

	// The node returns: the former primary restarts as a standby.
	n.Status = core.NodeOnline
	must(t, f.st.System().UpsertNode(ctx, n))
	f.m.NodeReturned(ctx, "node1")
	if d, _ = load(ctx, os, "project"); d.Standbys[0].Status != "recovering" {
		t.Fatalf("returned %+v", d.Standbys[0])
	}
}

func TestStandbyDocumentV1Upgrades(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.live(t)
	os := f.st.Org("org1")
	row, err := os.ObjectStorage(ctx, "project")
	must(t, err)
	var raw map[string]any
	must(t, json.Unmarshal(row.Data, &raw))
	raw["version"] = 1
	row.Data, _ = json.Marshal(raw)
	must(t, os.PutObjectStorage(ctx, row))
	v, err := f.m.Get(ctx, "org1", "project", "")
	must(t, err)
	if v.Standbys == nil || len(v.Standbys) != 0 {
		t.Fatalf("standbys %+v", v.Standbys)
	}
	f.m.reconcileProject(ctx, "org1", "project")
	d, err := load(ctx, os, "project")
	if err != nil || d.Version != 2 {
		t.Fatalf("version %v %v", d, err)
	}
}
