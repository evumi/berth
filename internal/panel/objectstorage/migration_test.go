package objectstorage

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// The migration runs against the WP2a fake cluster for the new members and a second fake storage
// for the old source: the test plays the container engine (it starts the members the panel
// created) and the operator (writes land on the old storage while it is being copied); the code
// under test is the real Manager reconciling the project's document.

type migFixture struct {
	*clusterFixture
	old, nw, standby *fakeClient
	clock            time.Time
	oldSvc           string
	domain           *core.Domain
}

const oldEndpoint = "http://100.64.0.1:31900"
const standbyEndpoint = "http://100.64.0.5:31900"

func migSetup(t *testing.T) *migFixture {
	t.Helper()
	cf := clusterSetup(t, 3)
	ctx := context.Background()
	f := &migFixture{clusterFixture: cf, old: cf.c, nw: newFake(), standby: newFake(), clock: time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)}
	f.nw.keyTag = "-new"
	f.standby.keyTag = "-standby"
	cf.m.Now = func() time.Time { return f.clock }
	cf.m.Client = func(ctx context.Context, c Connection) (Client, error) {
		switch c.Endpoint {
		case oldEndpoint:
			return f.old, nil
		case standbyEndpoint:
			return f.standby, nil
		}
		d, err := load(ctx, cf.st.Org("org1"), "project")
		if err != nil {
			return nil, err
		}
		for _, cl := range []*clusterRecord{d.Cluster, migCluster(d), archiveCluster(d)} {
			if cl == nil {
				continue
			}
			for _, mem := range cl.Members {
				_, ip := nodeNumber(nodeIndex(mem.NodeID))
				if c.Endpoint == "http://"+ip+":31900" {
					return &fakeMember{fakeClient: f.nw, id: mem.RaftID, f: cf.cluster}, nil
				}
			}
		}
		return nil, errors.New("no storage at " + c.Endpoint)
	}
	v := cf.fixture.live(t)
	f.oldSvc = v.ServiceID
	f.domain = &core.Domain{ID: "dom1", OrgID: "org1", ServiceID: v.ServiceID, EnvironmentID: cf.prod.ID, Hostname: "s3-shop-production.acme.example.com", StorageEndpoint: true, CertStatus: "issued"}
	must(t, cf.st.Org("org1").CreateDomain(ctx, f.domain))
	return f
}

func migCluster(d *document) *clusterRecord {
	if d.Migration == nil {
		return nil
	}
	return d.Migration.Target.Cluster
}
func archiveCluster(d *document) *clusterRecord {
	if d.Archive == nil {
		return nil
	}
	return d.Archive.Setup.Cluster
}

// putOld writes an object straight to the old storage, as an application with its key would.
func (f *migFixture) put(c *fakeClient, bucket, key, body string) {
	_ = c.CreateBucket(context.Background(), bucket)
	etag := fmt.Sprintf("%x", len(body)) + "-" + body
	_ = c.Write(context.Background(), bucket, Object{Key: key, Size: int64(len(body)), ETag: etag, LastModified: f.clock, Metadata: map[string]string{}}, strings.NewReader(body))
}

// app creates a bound application. running gives it a live deployment, as a deployed one has.
func (f *migFixture) app(t *testing.T, id, bucket string, running bool) *Binding {
	t.Helper()
	ctx := context.Background()
	os := f.st.Org("org1")
	must(t, os.CreateService(ctx, &core.Service{ID: id, ProjectID: "project", Name: id, Source: core.Source{Type: core.SourceImage, Image: "whoami"}}))
	var b *Bucket
	for _, x := range f.doc(t).Buckets {
		if x.Name == bucket {
			b = &x
		}
	}
	if b == nil {
		var err error
		b, err = f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: bucket}, "user")
		must(t, err)
	}
	binding, err := f.m.Bind(ctx, "org1", "project", "", BindingInput{ServiceID: id, Bucket: b.ID, Permission: "write"}, "user")
	must(t, err)
	if running {
		must(t, os.CreateDeployment(ctx, &core.Deployment{ID: "dep_" + id, ServiceID: id, EnvironmentID: f.prod.ID, Status: core.DeployLive, CreatedAt: f.clock}))
	}
	return binding
}

func (f *migFixture) migrate(t *testing.T, nodes ...string) *View {
	t.Helper()
	if len(nodes) == 0 {
		nodes = []string{"node2", "node3", "node4"}
	}
	v, err := f.m.Migrate(context.Background(), "org1", "project", ClusterInput{Nodes: nodes}, "user")
	must(t, err)
	return v
}

// startMigration plays the engine for the members the migration created.
func (f *migFixture) startNew(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	d := f.doc(t)
	cl := migCluster(d)
	if cl == nil {
		cl = d.Cluster
	}
	if cl == nil {
		return
	}
	for _, mem := range cl.Members {
		if f.started[mem.ServiceID] {
			continue
		}
		env := f.runEnv(t, mem.ServiceID)
		_, ip := nodeNumber(nodeIndex(mem.NodeID))
		must(t, f.st.Org("org1").CreateInstance(ctx, &core.Instance{ID: "ins_" + mem.ServiceID, ServiceID: mem.ServiceID, EnvironmentID: f.prod.ID, NodeID: mem.NodeID, BackendAddr: ip + ":31900", State: core.InstanceHealthy, Weight: 100}))
		f.started[mem.ServiceID] = true
		must(t, f.cluster.Boot(env["VAULTS3_CLUSTER_NODE_ID"], env["VAULTS3_CLUSTER_BIND_ADDR"]+":"+env["VAULTS3_CLUSTER_RAFT_PORT"], env["VAULTS3_CLUSTER_BOOTSTRAP"] == "true"))
	}
}

// idle waits for the transfer job the last tick started.
func (f *migFixture) idle(t *testing.T) {
	t.Helper()
	for range 5000 {
		if !f.m.transferBusy("org1", "project") {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("the transfer job never finished")
}

// tick is one reconcile pass with the orchestrator finishing what was queued for members.
func (f *migFixture) tick(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	os := f.st.Org("org1")
	d := f.doc(t)
	for _, cl := range []*clusterRecord{d.Cluster, migCluster(d)} {
		if cl == nil {
			continue
		}
		for _, mem := range cl.Members {
			if deps, _ := os.Deployments(ctx, mem.ServiceID, f.prod.ID, 1); len(deps) == 1 && deps[0].Status == core.DeployQueued && f.started[mem.ServiceID] {
				must(t, os.UpdateDeploymentStatus(ctx, deps[0].ID, core.DeployQueued, core.DeployLive, "", f.m.now()))
			}
		}
	}
	f.m.reconcileProject(ctx, "org1", "project")
	f.idle(t)
	f.cluster.Settle()
}

// until ticks until cond holds.
func (f *migFixture) until(t *testing.T, what string, cond func(d *document) bool) *document {
	t.Helper()
	for range 120 {
		f.startNew(t)
		if d := f.doc(t); cond(d) {
			return d
		}
		f.tick(t)
	}
	d := f.doc(t)
	t.Fatalf("never reached %s: migration %+v archive %+v", what, d.Migration, d.Archive)
	return nil
}

func step(want string) func(d *document) bool {
	return func(d *document) bool { return d.Migration != nil && d.Migration.Step == want }
}
func switched(d *document) bool { return d.Archive != nil && d.Migration == nil }
func finished(d *document) bool {
	return d.Archive != nil && d.Archive.CatchUp == catchUpDone && len(d.Archive.Revoke) == 0 && len(d.Archive.Redeploy) == 0
}

func sameObjects(t *testing.T, a, b *fakeClient, buckets ...string) {
	t.Helper()
	for _, name := range buckets {
		if len(a.objects[name]) != len(b.objects[name]) {
			t.Fatalf("bucket %s: %d objects against %d", name, len(a.objects[name]), len(b.objects[name]))
		}
		for k, o := range a.objects[name] {
			x, ok := b.objects[name][k]
			if !ok || x.body != o.body || x.o.Size != o.o.Size {
				t.Fatalf("bucket %s key %s: %+v against %+v", name, k, o, x)
			}
		}
		if a.settings[name].Public != b.settings[name].Public || len(a.settings[name].CORS) != len(b.settings[name].CORS) {
			t.Fatalf("bucket %s settings %+v against %+v", name, a.settings[name], b.settings[name])
		}
	}
}

func (f *migFixture) seed(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	_, err := f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "uploads"}, "user")
	must(t, err)
	_, err = f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "assets"}, "user")
	must(t, err)
	_, err = f.m.PatchBucketSettings(ctx, "org1", "project", "", f.bucketID(t, "assets"), ptr(true), &[]CORSRule{{AllowedOrigins: []string{"https://x.example"}, AllowedMethods: []string{"GET"}}}, "user")
	must(t, err)
	for i := range 30 {
		f.put(f.old, "uploads", fmt.Sprintf("img/%03d.png", i), strings.Repeat("x", i+1))
	}
	for i := range 5 {
		f.put(f.old, "assets", fmt.Sprintf("css/%d.css", i), fmt.Sprintf("body{%d}", i))
	}
}

func ptr[T any](v T) *T { return &v }

func (f *migFixture) bucketID(t *testing.T, name string) string {
	t.Helper()
	for _, b := range f.doc(t).Buckets {
		if b.Name == name {
			return b.ID
		}
	}
	t.Fatalf("no bucket %s", name)
	return ""
}

func TestMigrationMovesEverythingWithoutLoss(t *testing.T) {
	f := migSetup(t)
	ctx := context.Background()
	os := f.st.Org("org1")
	f.seed(t)
	running := f.app(t, "app", "uploads", true)
	f.app(t, "app2", "assets", false) // bound, not running: it deploys with its new key whenever it starts
	if before, err := f.m.Get(ctx, "org1", "project", ""); err != nil || len(before.MigrationNodes) != 6 || before.MigrationNodes[0].ID != "node1" || before.Cluster != nil {
		t.Fatalf("nodes a migration may use: %+v %v", before.MigrationNodes, err)
	}
	oldKeys := map[string]string{}
	for _, b := range f.doc(t).Bindings {
		oldKeys[b.ID] = string(b.Secret.Cipher)
	}

	v := f.migrate(t)
	if v.Cluster == nil || v.Cluster.Operation == nil || v.Cluster.Operation.Kind != opMigrate || v.Cluster.Operation.Step != stepForming || len(v.Cluster.Members) != 3 || v.Cluster.Migration == nil || v.Cluster.Migration.Apps != 2 {
		t.Fatalf("view %+v", v.Cluster)
	}
	for _, m := range v.Cluster.Members {
		if m.Head {
			t.Fatal("the new cluster holds the domains before the switch")
		}
	}
	if v.ServiceID != f.oldSvc {
		t.Fatalf("the old source stopped serving: %s", v.ServiceID)
	}
	// While the cluster forms and fills, the old storage serves with its own keys and domains.
	f.startNew(t)
	f.until(t, "the first diff pass", step(stepDiffing))
	d := f.doc(t)
	if d.ServiceID != f.oldSvc || d.Cluster != nil || d.Migration.Objects != 35 || d.Migration.Bytes == 0 {
		t.Fatalf("after the full copy: service %s objects %d bytes %d", d.ServiceID, d.Migration.Objects, d.Migration.Bytes)
	}
	if doms, _ := os.Domains(ctx, f.oldSvc, f.prod.ID); len(doms) != 1 {
		t.Fatalf("domains moved before the switch: %+v", doms)
	}
	mv := f.view(t)
	if mv.Migration == nil || mv.Migration.Pass != 2 || mv.Migration.ObjectsCopied != 35 {
		t.Fatalf("progress %+v", mv.Migration)
	}
	// Writes while the copy runs: new objects, a changed one, a new bucket.
	f.put(f.old, "uploads", "img/new-a.png", "fresh-a")
	f.put(f.old, "uploads", "img/new-b.png", "fresh-b")
	f.put(f.old, "uploads", "img/000.png", "changed after the copy")
	_, err := f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "late"}, "user")
	must(t, err)
	f.put(f.old, "late", "a.txt", "late bucket")
	// ...and again right before the final pass.
	f.until(t, "the final pass", step(stepFinal))
	f.put(f.old, "uploads", "img/last.png", "written before the final diff")
	f.until(t, "the switch", switched)

	d = f.doc(t)
	if d.Cluster == nil || d.Migration != nil || d.Standbys != nil || d.ServiceID == f.oldSvc || d.ServiceID != d.Cluster.Members[0].ServiceID || d.Version != 3 {
		t.Fatalf("document after the switch: %+v", d)
	}
	sameObjects(t, f.old, f.nw, "uploads", "assets", "late")
	if string(f.nw.objects["uploads"]["img/000.png"].body) != "changed after the copy" || f.nw.objects["uploads"]["img/last.png"].body == "" {
		t.Fatal("writes made while copying were not picked up")
	}
	if !f.nw.settings["assets"].Public || len(f.nw.settings["assets"].CORS) != 1 {
		t.Fatalf("bucket settings: %+v", f.nw.settings["assets"])
	}
	// The domain rows follow the document to the cluster's head.
	doms, _ := os.Domains(ctx, d.ServiceID, f.prod.ID)
	if len(doms) != 1 || doms[0].ID != "dom1" {
		t.Fatalf("domains %+v", doms)
	}
	if left, _ := os.Domains(ctx, f.oldSvc, f.prod.ID); len(left) != 0 {
		t.Fatalf("the old source kept domains: %+v", left)
	}
	f.until(t, "the switch to finish", finished)
	d = f.doc(t)
	// Old keys are revoked on the old source; every binding has a new key on the cluster.
	if len(f.old.revoked) != 2 || len(f.old.grants) != 0 {
		t.Fatalf("old source: revoked %v grants %v", f.old.revoked, f.old.grants)
	}
	for _, b := range d.Bindings {
		if string(b.Secret.Cipher) == oldKeys[b.ID] || b.Status != "active" {
			t.Fatalf("binding %s kept its old key", b.ID)
		}
		if _, ok := f.nw.grants[b.ID]; !ok {
			t.Fatalf("binding %s has no key on the cluster", b.ID)
		}
		cred, err := f.m.open(ctx, "org1", b.Secret)
		must(t, err)
		if !strings.HasSuffix(cred.AccessKey, "-new") || !slices.Contains(f.old.revoked, b.ID+"-access") {
			t.Fatalf("binding %s: key %s, revoked %v", b.ID, cred.AccessKey, f.old.revoked)
		}
	}
	run := f.runEnv(t, "app")
	if !strings.HasSuffix(run["BERTH_S3_ACCESS_KEY_ID"], "-new") || run["BERTH_S3_BUCKET"] != "uploads" {
		t.Fatalf("the application gets %v", run)
	}
	// Only the application that runs is redeployed, on the version it runs.
	redeploys := func(id string) int {
		deps, _ := os.Deployments(ctx, id, f.prod.ID, 10)
		n := 0
		for _, dep := range deps {
			if dep.Trigger == "config" && dep.Image == "registry.test/app:live" {
				n++
			}
		}
		return n
	}
	if redeploys("app") != 1 || redeploys("app2") != 0 || running.ServiceID != "app" {
		t.Fatalf("redeploys: app %d, app2 %d", redeploys("app"), redeploys("app2"))
	}
	// The old storage is an archive for a week, read-only: nothing routes to it and no app key is left.
	v, err = f.m.Get(ctx, "org1", "project", "")
	must(t, err)
	if v.Archive == nil || v.Archive.Kind != "single" || v.Archive.Status != "ready" || !v.Archive.ExpiresAt.Equal(f.clock.Add(7*24*time.Hour)) || v.Cluster == nil || v.Cluster.Migration != nil || v.Cluster.Operation != nil {
		t.Fatalf("view %+v %+v", v.Archive, v.Cluster)
	}
	if routed, _ := f.m.StorageMembers(ctx); len(routed[d.ServiceID]) != 2 {
		t.Fatalf("routing pools %v", routed)
	}
	// The old source's own container keeps its administrator key.
	arun := f.runEnv(t, f.oldSvc)
	if arun["VAULTS3_ACCESS_KEY"] == "" || arun["VAULTS3_ACCESS_KEY"] == f.runEnv(t, d.ServiceID)["VAULTS3_ACCESS_KEY"] {
		t.Fatalf("archive container env %v", arun)
	}
	// Every audit record names no secret.
	entries, _ := os.AuditLog(ctx, 50, store.AuditCursor{})
	found := false
	for _, e := range entries {
		if e.Action == "storage.migrate.switched" {
			found = true
		}
		if strings.Contains(e.Meta, "secret") || strings.Contains(e.Meta, "-new") {
			t.Fatalf("audit leaks: %s", e.Meta)
		}
	}
	if !found {
		t.Fatal("no audit record of the switch")
	}
}

func TestFinalPassThatFindsMuchGoesBackToDiffing(t *testing.T) {
	f := migSetup(t)
	f.seed(t)
	f.migrate(t)
	f.until(t, "the final pass", step(stepFinal))
	for i := range convergedObjects + 5 {
		f.put(f.old, "uploads", fmt.Sprintf("burst/%d", i), "burst")
	}
	f.tick(t) // the final pass finds the burst and does not switch over
	d := f.doc(t)
	if d.Migration == nil || d.Migration.Step != stepDiffing || d.Migration.LastObjects != convergedObjects+5 {
		t.Fatalf("after a final pass with %d new objects: %+v", convergedObjects+5, d.Migration)
	}
	f.until(t, "the switch", switched)
	sameObjects(t, f.old, f.nw, "uploads", "assets")
}

func TestConverged(t *testing.T) {
	for _, tc := range []struct {
		objects, bytes int64
		want           bool
	}{
		{0, 0, true}, {convergedObjects, convergedBytes, true}, {convergedObjects + 1, 0, false}, {0, convergedBytes + 1, false},
	} {
		if got := converged(tc.objects, tc.bytes); got != tc.want {
			t.Errorf("converged(%d, %d) = %v", tc.objects, tc.bytes, got)
		}
	}
}

func TestFailureBeforeTheSwitchLeavesTheOldStorageServing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		inject func(f *migFixture)
		clear  func(f *migFixture)
		// at is the step the failure is injected at
		at string
	}{
		{"copy fails", func(f *migFixture) { f.nw.writeErr = errors.New("disk full") }, func(f *migFixture) { f.nw.writeErr = nil }, stepCopying},
		{"keys cannot be issued", func(f *migFixture) { f.nw.grantErr = errors.New("iam down") }, func(f *migFixture) { f.nw.grantErr = nil }, stepFinal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := migSetup(t)
			ctx := context.Background()
			f.seed(t)
			f.app(t, "app", "uploads", true)
			before := f.doc(t)
			secrets := map[string]string{}
			for _, b := range before.Bindings {
				secrets[b.ID] = string(b.Secret.Cipher)
			}
			f.migrate(t)
			f.startNew(t)
			if tc.at != stepCopying {
				f.until(t, tc.at, step(tc.at))
			}
			tc.inject(f)
			f.until(t, "a failed migration", func(d *document) bool { return d.Migration != nil && d.Migration.Failed })
			d := f.doc(t)
			if d.Migration.Error == "" || strings.Contains(d.Migration.Error, "disk full") || strings.Contains(d.Migration.Error, "iam down") {
				t.Fatalf("error text %q", d.Migration.Error)
			}
			// The old storage serves as before: same service, keys, domains, nothing revoked or restarted.
			if d.ServiceID != f.oldSvc || d.Cluster != nil || d.Archive != nil || len(f.old.revoked) != 0 {
				t.Fatalf("old storage touched: service %s archive %v revoked %v", d.ServiceID, d.Archive, f.old.revoked)
			}
			for _, b := range d.Bindings {
				if string(b.Secret.Cipher) != secrets[b.ID] {
					t.Fatal("a binding key changed")
				}
			}
			if doms, _ := f.st.Org("org1").Domains(ctx, f.oldSvc, f.prod.ID); len(doms) != 1 {
				t.Fatalf("domains %+v", doms)
			}
			if deps, _ := f.st.Org("org1").Deployments(ctx, "app", f.prod.ID, 10); len(deps) != 1 {
				t.Fatalf("the application was redeployed: %d deployments", len(deps))
			}
			if v := f.view(t); !v.Migration.Failed || v.Operation == nil || v.Operation.Error == "" {
				t.Fatalf("view %+v", v)
			}
			// A failed migration waits for the owner: ticks change nothing.
			f.tick(t)
			if f.doc(t).Migration.Attempts != d.Migration.Attempts {
				t.Fatal("a failed migration kept going")
			}
			// Retry (the same call, no input) continues once the cause is gone.
			tc.clear(f)
			_, err := f.m.Migrate(ctx, "org1", "project", ClusterInput{}, "user")
			must(t, err)
			if f.doc(t).Migration.Failed {
				t.Fatal("retry left the migration failed")
			}
			f.until(t, "the switch", switched)
			sameObjects(t, f.old, f.nw, "uploads", "assets")
		})
	}
}

func TestMemberThatDoesNotStartFailsTheMigrationAndRetryRedeploysIt(t *testing.T) {
	f := migSetup(t)
	ctx := context.Background()
	f.migrate(t)
	os := f.st.Org("org1")
	bad := migCluster(f.doc(t)).Members[1].ServiceID
	deps, _ := os.Deployments(ctx, bad, f.prod.ID, 1)
	must(t, os.UpdateDeploymentStatus(ctx, deps[0].ID, core.DeployQueued, core.DeployFailed, "boom", f.m.now()))
	f.tick(t)
	d := f.doc(t)
	if !d.Migration.Failed || migCluster(d).Members[1].Status != memberFailed || d.ServiceID != f.oldSvc {
		t.Fatalf("migration %+v", d.Migration)
	}
	_, err := f.m.Migrate(ctx, "org1", "project", ClusterInput{}, "user")
	must(t, err)
	d = f.doc(t)
	if d.Migration.Failed || migCluster(d).Members[1].Status != memberProvisioning {
		t.Fatalf("after retry %+v", migCluster(d).Members[1])
	}
	deps, _ = os.Deployments(ctx, bad, f.prod.ID, 3)
	if !slices.ContainsFunc(deps, func(x core.Deployment) bool { return x.Status == core.DeployQueued && x.Trigger == "config" }) {
		t.Fatalf("the member was not deployed again: %+v", deps)
	}
}

func TestCancelDeletesTheNewMembersAndKeepsTheOldStorage(t *testing.T) {
	f := migSetup(t)
	ctx := context.Background()
	f.seed(t)
	f.app(t, "app", "uploads", true)
	f.migrate(t)
	f.startNew(t)
	f.until(t, "the first diff pass", step(stepDiffing))
	members := migCluster(f.doc(t)).Members
	v, err := f.m.CancelMigration(ctx, "org1", "project", "user")
	must(t, err)
	if v.Cluster != nil || v.ServiceID != f.oldSvc {
		t.Fatalf("view %+v", v.Cluster)
	}
	for _, mem := range members {
		if !slices.Contains(f.td.calls, mem.ServiceID) {
			t.Fatalf("member %s not deleted (%v)", mem.ServiceID, f.td.calls)
		}
		if _, err := f.st.Org("org1").Service(ctx, mem.ServiceID); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("member service still there: %v", err)
		}
	}
	d := f.doc(t)
	if d.Migration != nil || d.ServiceID != f.oldSvc || len(f.old.revoked) != 0 {
		t.Fatalf("document %+v", d)
	}
	f.tick(t)
	if f.doc(t).Migration != nil {
		t.Fatal("a cancelled migration came back")
	}
	if _, err = f.m.CancelMigration(ctx, "org1", "project", "user"); errStatus(err) != http.StatusConflict {
		t.Fatalf("second cancel: %v", err)
	}
	// A new migration can follow.
	f.started = map[string]bool{}
	f.migrate(t, "node4", "node5", "node3")
}

func TestMigrateRefusals(t *testing.T) {
	ctx := context.Background()
	nodes := ClusterInput{Nodes: []string{"node2", "node3", "node4"}}
	for _, tc := range []struct {
		name   string
		setup  func(t *testing.T, f *migFixture)
		in     ClusterInput
		status int
		field  string
	}{
		{"two nodes", nil, ClusterInput{Nodes: []string{"node2", "node3"}}, 422, "nodes"},
		{"four nodes", nil, ClusterInput{Nodes: []string{"node2", "node3", "node4", "node5"}}, 422, "nodes"},
		{"duplicate node", nil, ClusterInput{Nodes: []string{"node2", "node3", "node3"}}, 422, "nodes"},
		{"offline node", func(t *testing.T, f *migFixture) {
			must(t, f.st.System().UpsertNode(ctx, &core.Node{ID: "node9", BackendIP: "100.64.0.9", Worker: true, Status: core.NodeOffline}))
		}, ClusterInput{Nodes: []string{"node2", "node3", "node9"}}, 422, "nodes"},
		{"copies", nil, ClusterInput{Nodes: nodes.Nodes, Replicas: 4}, 422, "replicas"},
		{"regions", nil, ClusterInput{Nodes: []string{"node2", "node3", "node6"}}, 422, "allow_stretch"},
		{"old source does not answer", func(t *testing.T, f *migFixture) { f.old.verifyErr = errors.New("down") }, nodes, 409, ""},
		{"attached storage", func(t *testing.T, f *migFixture) {
			d := f.doc(t)
			d.Mode = "attached"
			must(t, f.m.save(ctx, f.st.Org("org1"), "project", d))
		}, nodes, 409, ""},
		{"owned by a service", func(t *testing.T, f *migFixture) {
			d := f.doc(t)
			d.OwnerServiceID = "owner"
			must(t, f.m.save(ctx, f.st.Org("org1"), "project", d))
		}, nodes, 409, ""},
		{"an archive is kept", func(t *testing.T, f *migFixture) {
			d := f.doc(t)
			d.Archive = &archiveRecord{ExpiresAt: f.clock.Add(time.Hour)}
			must(t, f.m.save(ctx, f.st.Org("org1"), "project", d))
		}, nodes, 409, ""},
		{"already a cluster", func(t *testing.T, f *migFixture) {
			d := f.doc(t)
			d.Cluster = &clusterRecord{}
			must(t, f.m.save(ctx, f.st.Org("org1"), "project", d))
		}, nodes, 409, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := migSetup(t)
			if tc.setup != nil {
				tc.setup(t, f)
			}
			_, err := f.m.Migrate(ctx, "org1", "project", tc.in, "user")
			e, ok := errors.AsType[*Error](err)
			if !ok || e.Status != tc.status || e.Field != tc.field {
				t.Fatalf("%v", err)
			}
			if svcs, _ := f.st.Org("org1").Services(ctx, "project"); len(svcs) != 1 {
				t.Fatalf("a refused request left %d services", len(svcs))
			}
		})
	}
	t.Run("no storage", func(t *testing.T) {
		f := setup(t)
		if _, err := f.m.Migrate(ctx, "org1", "project", nodes, "user"); errStatus(err) != http.StatusConflict {
			t.Fatalf("%v", err)
		}
	})
	t.Run("one migration at a time, and nothing else changes the storage meanwhile", func(t *testing.T) {
		f := migSetup(t)
		f.migrate(t)
		if _, err := f.m.Migrate(ctx, "org1", "project", nodes, "user"); errStatus(err) != http.StatusConflict {
			t.Fatalf("second migrate: %v", err)
		}
		if _, err := f.m.SetStandbys(ctx, "org1", "project", []string{"node5"}, "user"); errStatus(err) != http.StatusConflict {
			t.Fatalf("standbys: %v", err)
		}
		if _, err := f.m.Disable(ctx, "org1", "project", ""); errStatus(err) != http.StatusConflict {
			t.Fatalf("disable: %v", err)
		}
		if _, err := f.m.SetCluster(ctx, "org1", "project", nodes, "user"); errStatus(err) != http.StatusConflict {
			t.Fatalf("set cluster: %v", err)
		}
		if _, err := f.m.RepairCluster(ctx, "org1", "project", "user"); errStatus(err) != http.StatusConflict {
			t.Fatalf("repair: %v", err)
		}
	})
}

func TestMigrationOfStorageWithStandbys(t *testing.T) {
	f := migSetup(t)
	ctx := context.Background()
	os := f.st.Org("org1")
	f.seed(t)
	f.app(t, "app", "uploads", true)
	_, err := f.m.SetStandbys(ctx, "org1", "project", []string{"node5"}, "user")
	must(t, err)
	sb := f.doc(t).Standbys[0]
	must(t, os.CreateInstance(ctx, &core.Instance{ID: "ins_sb", ServiceID: sb.ServiceID, EnvironmentID: f.prod.ID, NodeID: "node5", BackendAddr: "100.64.0.5:31900", State: core.InstanceHealthy, Weight: 100}))
	f.tick(t) // the standby gets the bucket settings and the binding keys
	f.tick(t)
	if len(f.standby.grants) != 1 {
		t.Fatalf("standby grants %v", f.standby.grants)
	}
	f.migrate(t)
	f.until(t, "the switch", switched)
	f.until(t, "the switch to finish", finished)
	d := f.doc(t)
	if d.Standbys != nil || len(d.Archive.Setup.Standbys) != 1 || d.Archive.Setup.kind() != "single" {
		t.Fatalf("standbys: serving %v archive %+v", d.Standbys, d.Archive.Setup)
	}
	// The standby's key is revoked with the primary's, and its container still starts with its own key.
	if len(f.standby.revoked) != 1 || len(f.standby.grants) != 0 {
		t.Fatalf("standby revoked %v grants %v", f.standby.revoked, f.standby.grants)
	}
	if env := f.runEnv(t, sb.ServiceID); env["VAULTS3_ACCESS_KEY"] == "" {
		t.Fatalf("standby env %v", env)
	}
	if env := f.runEnv(t, f.oldSvc); env["BERTH_S3_PEER_0_URL"] == "" {
		t.Fatalf("the archived primary lost its peer: %v", env)
	}
	v := f.view(t)
	_ = v
	got, err := f.m.Get(ctx, "org1", "project", "")
	must(t, err)
	if got.Archive.Standbys != 1 || len(got.Standbys) != 0 {
		t.Fatalf("view archive %+v standbys %+v", got.Archive, got.Standbys)
	}
}

func (f *migFixture) view(t *testing.T) *ClusterView {
	t.Helper()
	v, err := f.m.Get(context.Background(), "org1", "project", "")
	must(t, err)
	if v.Cluster == nil {
		t.Fatal("no cluster in the view")
	}
	return v.Cluster
}

func TestRollbackRestoresTheOldSource(t *testing.T) {
	f := migSetup(t)
	ctx := context.Background()
	os := f.st.Org("org1")
	f.seed(t)
	f.app(t, "app", "uploads", true)
	f.migrate(t)
	f.until(t, "the switch", switched)
	f.until(t, "the switch to finish", finished)
	clusterHead := f.doc(t).ServiceID
	// The cluster serves for a while: an object is added, one changed, a bucket created.
	f.put(f.nw, "uploads", "img/after-switch.png", "written on the cluster")
	f.put(f.nw, "uploads", "img/001.png", "rewritten on the cluster")
	f.put(f.nw, "fresh", "n.txt", "new bucket on the cluster")
	must(t, f.m.save(ctx, os, "project", func() *document {
		d := f.doc(t)
		d.Buckets = append(d.Buckets, Bucket{ID: "bkt_fresh", Name: "fresh", EnvironmentID: f.prod.ID})
		return d
	}()))
	oldRevoked := len(f.old.revoked)
	deps, _ := os.Deployments(ctx, "app", f.prod.ID, 10)
	for _, dep := range deps { // the application finished its restart
		if dep.Status == core.DeployQueued {
			must(t, os.UpdateDeploymentStatus(ctx, dep.ID, core.DeployQueued, core.DeployLive, "", f.m.now()))
		}
	}

	for _, tc := range []struct {
		name, confirm string
		status        int
	}{{"no confirmation", "", 422}, {"wrong name", "shop", 422}} {
		if _, err := f.m.RollbackArchive(ctx, "org1", "project", tc.confirm, "user"); errStatus(err) != tc.status {
			t.Fatalf("%s: %v", tc.name, err)
		}
	}
	if f.doc(t).Archive.Rollback != nil {
		t.Fatal("an unconfirmed rollback started")
	}
	v, err := f.m.RollbackArchive(ctx, "org1", "project", "Shop", "user")
	must(t, err)
	if v.Archive == nil || v.Archive.Status != "rolling_back" || v.Archive.Rollback == nil || v.Archive.Rollback.Step != stepCopying {
		t.Fatalf("view %+v", v.Archive)
	}
	if _, err = f.m.RollbackArchive(ctx, "org1", "project", "Shop", "user"); errStatus(err) != http.StatusConflict {
		t.Fatalf("second rollback: %v", err)
	}
	// Writes on the cluster while the copy back runs are picked up by its diff passes.
	f.tick(t)
	f.put(f.nw, "uploads", "img/during-rollback.png", "written during the rollback")
	for range 40 {
		if d := f.doc(t); d.Cluster == nil {
			break
		}
		f.tick(t)
	}
	d := f.doc(t)
	if d.Cluster != nil || d.ServiceID != f.oldSvc || d.Archive == nil || d.Archive.Setup.kind() != "cluster" || d.Archive.Setup.ServiceID != clusterHead || d.Version != 2 {
		t.Fatalf("after the rollback: service %s cluster %v archive %+v", d.ServiceID, d.Cluster, d.Archive)
	}
	for _, key := range []string{"img/after-switch.png", "img/001.png", "img/during-rollback.png"} {
		if f.old.objects["uploads"][key].body != f.nw.objects["uploads"][key].body {
			t.Fatalf("%s was not copied back: %q", key, f.old.objects["uploads"][key].body)
		}
	}
	if f.old.objects["fresh"]["n.txt"].body == "" {
		t.Fatal("the bucket made on the cluster was not copied back")
	}
	if doms, _ := os.Domains(ctx, f.oldSvc, f.prod.ID); len(doms) != 1 {
		t.Fatalf("domains %+v", doms)
	}
	// Keys: new ones on the old source, the cluster's revoked, the application restarted.
	f.until(t, "the rollback to finish", finished)
	if _, ok := f.old.grants[d.Bindings[0].ID]; !ok || len(f.nw.grants) != 0 || len(f.old.revoked) != oldRevoked {
		t.Fatalf("grants: old %v new %v", f.old.grants, f.nw.grants)
	}
	cred, err := f.m.open(ctx, "org1", d.Bindings[0].Secret)
	must(t, err)
	if strings.HasSuffix(cred.AccessKey, "-new") {
		t.Fatalf("the binding still has the cluster's key: %s", cred.AccessKey)
	}
	deps, _ = os.Deployments(ctx, "app", f.prod.ID, 10)
	restarts := 0
	for _, dep := range deps {
		if dep.Trigger == "config" {
			restarts++
		}
	}
	if restarts != 2 {
		t.Fatalf("the application restarted %d times", restarts)
	}
	got, err := f.m.Get(ctx, "org1", "project", "")
	must(t, err)
	if got.Cluster != nil || got.Archive == nil || got.Archive.Kind != "cluster" || got.Archive.Members != 3 {
		t.Fatalf("view %+v %+v", got.Cluster, got.Archive)
	}
	// The old source serves again and can be migrated again once the archive is deleted.
	if _, err = f.m.Migrate(ctx, "org1", "project", ClusterInput{Nodes: []string{"node2", "node3", "node4"}}, "user"); errStatus(err) != http.StatusConflict {
		t.Fatalf("migrate with an archive: %v", err)
	}
}

func TestArchiveExpiresAndIsDeletedOnConfirmation(t *testing.T) {
	setupMigrated := func(t *testing.T) *migFixture {
		f := migSetup(t)
		f.seed(t)
		f.app(t, "app", "uploads", true)
		f.migrate(t)
		f.until(t, "the switch", switched)
		f.until(t, "the switch to finish", finished)
		return f
	}
	ctx := context.Background()
	t.Run("expires after seven days", func(t *testing.T) {
		f := setupMigrated(t)
		archived := f.doc(t).Archive.Setup.services()
		f.clock = f.clock.Add(7*24*time.Hour - time.Minute)
		f.tick(t)
		if f.doc(t).Archive == nil {
			t.Fatal("the archive expired early")
		}
		f.clock = f.clock.Add(2 * time.Minute)
		f.tick(t)
		d := f.doc(t)
		if d.Archive != nil || d.Cluster == nil {
			t.Fatalf("archive %+v", d.Archive)
		}
		for _, id := range archived {
			if !slices.Contains(f.td.calls, id) {
				t.Fatalf("archived service %s was not deleted (%v)", id, f.td.calls)
			}
		}
		if v, _ := f.m.Get(ctx, "org1", "project", ""); v.Archive != nil {
			t.Fatal("the view still shows an archive")
		}
	})
	t.Run("deleted early by typing the project name", func(t *testing.T) {
		f := setupMigrated(t)
		archived := f.doc(t).Archive.Setup.services()
		for _, confirm := range []string{"", "shop", "Shop "} {
			if _, err := f.m.DeleteArchive(ctx, "org1", "project", confirm, "user"); errStatus(err) != http.StatusUnprocessableEntity {
				t.Fatalf("confirm %q: %v", confirm, err)
			}
		}
		if f.doc(t).Archive == nil {
			t.Fatal("deleted without confirmation")
		}
		v, err := f.m.DeleteArchive(ctx, "org1", "project", "Shop", "user")
		must(t, err)
		if v.Archive != nil || f.doc(t).Archive != nil {
			t.Fatal("archive still there")
		}
		for _, id := range archived {
			if _, err := f.st.Org("org1").Service(ctx, id); !errors.Is(err, core.ErrNotFound) {
				t.Fatalf("service %s still exists", id)
			}
		}
		if _, err := f.m.DeleteArchive(ctx, "org1", "project", "Shop", "user"); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("second delete: %v", err)
		}
		if _, err := f.m.RollbackArchive(ctx, "org1", "project", "Shop", "user"); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("rollback without an archive: %v", err)
		}
		// The cluster is untouched.
		if f.doc(t).Cluster == nil || len(f.nw.grants) != 1 {
			t.Fatal("the cluster changed")
		}
	})
	t.Run("a failed teardown keeps the archive", func(t *testing.T) {
		f := setupMigrated(t)
		f.td.fail = true
		if _, err := f.m.DeleteArchive(ctx, "org1", "project", "Shop", "user"); err == nil {
			t.Fatal("delete succeeded")
		}
		if f.doc(t).Archive == nil {
			t.Fatal("the archive was forgotten")
		}
		f.td.fail = false
		if _, err := f.m.DeleteArchive(ctx, "org1", "project", "Shop", "user"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("rollback is refused while the switch is finishing", func(t *testing.T) {
		f := migSetup(t)
		f.seed(t)
		f.migrate(t)
		f.until(t, "the switch", switched)
		d := f.doc(t)
		d.Archive.CatchUp = catchUpPending
		d.Archive.Revoke = append(d.Archive.Revoke, revokeRef{})
		must(t, f.m.save(ctx, f.st.Org("org1"), "project", d))
		if _, err := f.m.RollbackArchive(ctx, "org1", "project", "Shop", "user"); errStatus(err) != http.StatusConflict {
			t.Fatalf("%v", err)
		}
	})
}

func TestCatchUpCopiesWhatTheOldStorageAcceptedLast(t *testing.T) {
	// A write that reached the old source after the final pass (before its keys were revoked) is
	// copied to the cluster afterwards; an object the cluster wrote itself since is never overwritten.
	f := migSetup(t)
	f.seed(t)
	f.migrate(t)
	f.until(t, "the final pass", step(stepFinal))
	f.until(t, "the switch", switched)
	f.put(f.old, "uploads", "img/straggler.png", "late write")
	f.put(f.old, "uploads", "img/002.png", "old rewrote a copied object") // an object the cluster holds as a copy
	f.put(f.nw, "uploads", "img/003.png", "the cluster's own newer write")
	d := f.doc(t)
	d.Archive.CatchUp = catchUpPending
	must(t, f.m.save(context.Background(), f.st.Org("org1"), "project", d))
	f.until(t, "the catch-up", finished)
	if f.nw.objects["uploads"]["img/straggler.png"].body != "late write" || f.nw.objects["uploads"]["img/002.png"].body != "old rewrote a copied object" {
		t.Fatal("the late writes were not copied")
	}
	if f.nw.objects["uploads"]["img/003.png"].body != "the cluster's own newer write" {
		t.Fatalf("the catch-up overwrote a newer object: %q", f.nw.objects["uploads"]["img/003.png"].body)
	}
}

// An upload through the panel uses the administrator's key, which a switch does not revoke. One
// that began before the switch still goes to the old storage and must reach the new one.
func TestCatchUpWaitsForPanelUploads(t *testing.T) {
	f := migSetup(t)
	f.seed(t)
	bucket := f.bucketID(t, "uploads")
	f.migrate(t)
	f.until(t, "the final pass", step(stepFinal))
	ctx, slow, sent := context.Background(), newSlowBody(), make(chan error, 1)
	go func() {
		sent <- f.m.Upload(ctx, "org1", "project", "", bucket, Object{Key: "report.pdf", Metadata: map[string]string{}}, slow, false)
	}()
	<-slow.started
	f.until(t, "the switch", switched)
	f.clock = f.clock.Add(time.Minute)
	later, laterSent := newSlowBody(), make(chan error, 1) // to the new storage: nothing waits for it
	go func() {
		laterSent <- f.m.Upload(ctx, "org1", "project", "", bucket, Object{Key: "later.pdf", Metadata: map[string]string{}}, later, false)
	}()
	<-later.started
	for range 5 {
		f.tick(t)
	}
	if d := f.doc(t); d.Archive.CatchUp != catchUpPending {
		t.Fatal("the last copy did not wait for the upload")
	}
	close(slow.finish)
	must(t, <-sent)
	f.until(t, "the catch-up", finished)
	if _, ok := f.nw.objects["uploads"]["report.pdf"]; !ok {
		t.Fatal("the uploaded file is missing from the storage in use")
	}
	close(later.finish)
	must(t, <-laterSent)
	if _, ok := f.nw.objects["uploads"]["later.pdf"]; !ok {
		t.Fatal("the later file went to the old storage")
	}
}

// An NTP backward clock jump before the storage switch must not cause catch-up to treat an
// in-flight upload to the old storage as having started after the switch, nor let archive
// expiry drop the archived storage while an upload targeting it is still running.
func TestCatchUpWaitsForPanelUploadsAcrossNTPBackwardStep(t *testing.T) {
	f := migSetup(t)
	f.seed(t)
	bucket := f.bucketID(t, "uploads")
	f.migrate(t)
	f.until(t, "the final pass", step(stepFinal))

	ctx := context.Background()
	slow, sent := newSlowBody(), make(chan error, 1)
	go func() {
		sent <- f.m.Upload(ctx, "org1", "project", "", bucket, Object{Key: "ntp-report.pdf", Metadata: map[string]string{}}, slow, false)
	}()
	<-slow.started

	// Step the wall clock backward BEFORE the switch so a.Since is earlier than the upload's start.
	f.clock = f.clock.Add(-30 * time.Minute)
	f.until(t, "the switch", switched)

	// An upload started after the switch targets the new cluster and must not block catch-up.
	later, laterSent := newSlowBody(), make(chan error, 1)
	go func() {
		laterSent <- f.m.Upload(ctx, "org1", "project", "", bucket, Object{Key: "ntp-after.pdf", Metadata: map[string]string{}}, later, false)
	}()
	<-later.started

	for range 5 {
		f.tick(t)
	}
	if d := f.doc(t); d.Archive == nil || d.Archive.CatchUp != catchUpPending {
		t.Fatalf("catch-up completed early after NTP backward step: %+v", d.Archive)
	}

	// Jumping past ExpiresAt while an upload to the archived storage is still in flight must not
	// drop the archive out from under the upload.
	beforeExpiry := f.clock
	f.clock = f.doc(t).Archive.ExpiresAt.Add(time.Hour)
	f.tick(t)
	if d := f.doc(t); d.Archive == nil {
		t.Fatal("archive expired while an upload targeting it was still in flight")
	}
	f.clock = beforeExpiry

	close(slow.finish)
	must(t, <-sent)
	f.until(t, "the catch-up", finished)
	if _, ok := f.nw.objects["uploads"]["ntp-report.pdf"]; !ok {
		t.Fatal("the pre-switch upload is missing from the new cluster after NTP backward step")
	}

	close(later.finish)
	must(t, <-laterSent)
	if _, ok := f.nw.objects["uploads"]["ntp-after.pdf"]; !ok {
		t.Fatal("the post-switch upload did not land on the new cluster")
	}
}

func TestCrossTenantMigrationCalls(t *testing.T) {
	f := migSetup(t)
	ctx := context.Background()
	f.seed(t)
	f.migrate(t)
	must(t, f.st.System().CreateOrg(ctx, &core.Org{ID: "org2", Slug: "other"}, "user", nil))
	// Another organization cannot see, change or stop this project's migration, archive or members.
	for name, call := range map[string]func() error{
		"migrate": func() error {
			_, err := f.m.Migrate(ctx, "org2", "project", ClusterInput{Nodes: []string{"node2", "node3", "node4"}}, "user")
			return err
		},
		"cancel":         func() error { _, err := f.m.CancelMigration(ctx, "org2", "project", "user"); return err },
		"rollback":       func() error { _, err := f.m.RollbackArchive(ctx, "org2", "project", "Shop", "user"); return err },
		"delete archive": func() error { _, err := f.m.DeleteArchive(ctx, "org2", "project", "Shop", "user"); return err },
		"view":           func() error { _, err := f.m.Get(ctx, "org2", "project", ""); return err },
	} {
		if err := call(); !errors.Is(err, core.ErrNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A project of the other organization with its own storage is separate state.
	_, err := f.st.Org("org2").CreateProject(ctx, &core.Project{ID: "theirs", Name: "Theirs", Slug: "theirs"})
	must(t, err)
	if _, err = f.m.CancelMigration(ctx, "org2", "theirs", "user"); errStatus(err) != http.StatusConflict {
		t.Fatalf("their cancel: %v", err)
	}
	if _, err = f.m.CancelMigration(ctx, "org1", "theirs", "user"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("our cancel of their project: %v", err)
	}
	if f.doc(t).Migration == nil {
		t.Fatal("the migration of org1 was affected")
	}
	// A service of the other organization is never a member or an application of this migration.
	must(t, f.st.Org("org2").CreateService(ctx, &core.Service{ID: "svc_theirs", ProjectID: "theirs", Name: "x", Source: core.Source{Type: core.SourceImage, Image: "x"}}))
	if _, err = f.m.Bind(ctx, "org1", "project", "", BindingInput{ServiceID: "svc_theirs", Bucket: f.bucketID(t, "uploads"), Permission: "read"}, "user"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("binding another org's service: %v", err)
	}
}

func TestStoreProgressWritesTheRunningPass(t *testing.T) {
	f := migSetup(t)
	f.seed(t)
	f.migrate(t)
	f.until(t, "copying", step(stepCopying))
	d := f.doc(t)
	var st passStats
	st.copied.Store(7)
	st.copiedBytes.Store(70)
	st.scanned.Store(9)
	st.scannedBytes.Store(90)
	f.m.storeProgress("org1", "project", kindMigrate, d.Migration.ID, d.Migration.Pass, d.Migration.Step, &st)
	mv := f.view(t).Migration
	if mv.PassObjectsCopied != 7 || mv.PassBytesCopied != 70 || mv.ObjectsScanned != 9 || mv.BytesScanned != 90 {
		t.Fatalf("progress %+v", mv)
	}
	// Progress of another pass or transfer is ignored.
	f.m.storeProgress("org1", "project", kindMigrate, "other", d.Migration.Pass, d.Migration.Step, &passStats{})
	if f.view(t).Migration.PassObjectsCopied != 7 {
		t.Fatal("a stale pass wrote progress")
	}
}

func TestMirrorModes(t *testing.T) {
	old := Object{Size: 3, ETag: "e1", LastModified: time.Unix(100, 0)}
	copyOf := Object{Size: 3, ETag: "e0", Metadata: map[string]string{"berth-source-etag": "e1", "berth-source-modified": old.LastModified.UTC().Format(time.RFC3339Nano)}}
	for _, tc := range []struct {
		name     string
		mode     int
		existing Object
		found    bool
		src      Object
		want     bool
	}{
		{"missing, any mode", mirrorMissing, Object{}, false, old, true},
		{"present is kept by missing", mirrorMissing, Object{Size: 9, ETag: "x"}, true, old, false},
		{"differ copies a different version", mirrorDiffer, Object{Size: 9, ETag: "x"}, true, old, true},
		{"differ skips the same version", mirrorDiffer, Object{Size: 3, ETag: "e1"}, true, old, false},
		{"differ skips a copy of the current version", mirrorDiffer, copyOf, true, old, false},
		{"differ, reverse: the source is a copy of the target's version", mirrorDiffer, Object{Size: 3, ETag: "e1"}, true, Object{Size: 3, ETag: "e0", Metadata: map[string]string{"berth-source-etag": "e1"}}, false},
		{"stale copies a copy of an older version", mirrorStale, copyOf, true, Object{Size: 4, ETag: "e2", LastModified: time.Unix(200, 0)}, true},
		{"stale keeps a copy that is current", mirrorStale, copyOf, true, old, false},
		{"stale keeps what the target wrote itself", mirrorStale, Object{Size: 9, ETag: "x"}, true, old, false},
	} {
		if got := needsCopy(tc.mode, tc.existing, tc.found, tc.src); got != tc.want {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
}
