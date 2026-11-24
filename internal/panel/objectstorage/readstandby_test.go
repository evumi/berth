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

	"github.com/minio/minio-go/v7"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// guardedClient is a member as the panel's clients see one: a key whose policy has no write
// action is refused writes, the way a storage service refuses them.
type guardedClient struct {
	*fakeClient
	readOnly bool
}

func denial() error {
	return minio.ErrorResponse{Code: "AccessDenied", StatusCode: http.StatusForbidden}
}

func (g guardedClient) Delete(ctx context.Context, b, k string) error {
	if g.readOnly {
		return denial()
	}
	return g.fakeClient.Delete(ctx, b, k)
}

// readFixture runs storage on node1 with two standbys (node2, node4), each with a client of its
// own, a bound application and a bucket. leaky lists the addresses whose read-only keys can
// write (a storage service that ignored the policy).
type readFixture struct {
	*fixture
	clients map[string]*fakeClient
	leaky   map[string]bool
	app     string
	bucket  string
}

func newReadFixture(t *testing.T) *readFixture {
	t.Helper()
	f := setup(t)
	ctx := context.Background()
	must(t, f.st.System().UpsertNode(ctx, &core.Node{ID: "node4", BackendIP: "100.64.0.4", Worker: true, Status: core.NodeOnline, Region: "sgp"}))
	n1, _ := f.st.System().Node(ctx, "node1")
	n1.Region = "iad"
	must(t, f.st.System().UpsertNode(ctx, n1))
	n2, _ := f.st.System().Node(ctx, "node2")
	n2.Region = "nrt"
	must(t, f.st.System().UpsertNode(ctx, n2))
	rf := &readFixture{fixture: f, leaky: map[string]bool{}, app: "app"}
	rf.clients = map[string]*fakeClient{"http://100.64.0.1:31900": f.c, "http://100.64.0.2:31901": newFake(), "http://100.64.0.4:31902": newFake()}
	rf.clients["http://100.64.0.2:31901"].tag, rf.clients["http://100.64.0.4:31902"].tag = "@2", "@4"
	f.m.Client = func(_ context.Context, c Connection) (Client, error) {
		fc, ok := rf.clients[c.Endpoint]
		if !ok {
			return nil, errors.New("no backend " + c.Endpoint)
		}
		// A key issued as read-only is refused writes unless the member is the leaky one.
		return guardedClient{fc, strings.Contains(c.AccessKey, "-ro") && !rf.leaky[c.Endpoint]}, nil
	}
	v := f.live(t)
	os := f.st.Org("org1")
	must(t, os.CreateDomain(ctx, &core.Domain{ID: "dom_s3", ServiceID: v.ServiceID, EnvironmentID: f.prod.ID, Hostname: "s3.acme.example.com", StorageEndpoint: true}))
	b, err := f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "uploads"}, "user")
	must(t, err)
	rf.bucket = b.ID
	must(t, os.CreateService(ctx, &core.Service{ID: "app", ProjectID: "project", Name: "App", Source: core.Source{Type: core.SourceImage, Image: "whoami"}}))
	must(t, os.CreateDeployment(ctx, &core.Deployment{ID: "dep_app", ServiceID: "app", EnvironmentID: f.prod.ID, Status: core.DeployLive, CreatedAt: f.m.now()}))
	_, err = f.m.Bind(ctx, "org1", "project", "", BindingInput{ServiceID: "app", Bucket: b.ID, Permission: "write"}, "user")
	must(t, err)
	return rf
}

// standbys makes nodes the standby set with the given read nodes, brings every standby up and
// runs reconcile until they are ready.
func (rf *readFixture) standbys(t *testing.T, nodes, read []string) {
	t.Helper()
	ctx := context.Background()
	os := rf.st.Org("org1")
	_, err := rf.m.SetStandbysRead(ctx, "org1", "project", nodes, &read, "user")
	must(t, err)
	d, err := load(ctx, os, "project")
	must(t, err)
	addrs := map[string]string{"node2": "100.64.0.2:31901", "node4": "100.64.0.4:31902"}
	for _, s := range d.Standbys {
		if insts, _ := os.ServiceInstances(ctx, s.ServiceID, rf.prod.ID); len(insts) > 0 {
			continue
		}
		must(t, os.CreateInstance(ctx, &core.Instance{ID: "ins_" + s.ServiceID, ServiceID: s.ServiceID, EnvironmentID: rf.prod.ID, NodeID: s.NodeID, BackendAddr: addrs[s.NodeID], State: core.InstanceHealthy, Weight: 100}))
	}
	for range 200 {
		rf.m.reconcileProject(ctx, "org1", "project")
		v, _ := rf.m.Get(ctx, "org1", "project", "")
		ready := len(v.Standbys) == len(nodes)
		for _, s := range v.Standbys {
			ready = ready && s.Status == "ready"
		}
		if ready {
			rf.m.reconcileProject(ctx, "org1", "project") // one more pass: keys verify after seeding
			return
		}
		waitIdle(rf.m)
	}
	t.Fatal("standbys never became ready")
}

func waitIdle(m *Manager) {
	for range 200 {
		m.mu.Lock()
		n := len(m.syncing)
		m.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (rf *readFixture) doc(t *testing.T) *document {
	t.Helper()
	d, err := load(context.Background(), rf.st.Org("org1"), "project")
	must(t, err)
	return d
}

func (rf *readFixture) standbyID(t *testing.T, node string) string {
	t.Helper()
	for _, s := range rf.doc(t).Standbys {
		if s.NodeID == node {
			return s.ServiceID
		}
	}
	t.Fatalf("no standby on %s", node)
	return ""
}

func (rf *readFixture) run(t *testing.T) *agentpb.RunContainer {
	t.Helper()
	r, err := rf.m.PrepareRun(context.Background(), &agentpb.RunContainer{Labels: map[string]string{"berth.org": "org1", "berth.service": "app", "berth.env": rf.prod.ID, "berth.project": "project"}})
	must(t, err)
	if r == nil {
		t.Fatal("no variables for the application")
	}
	return r
}

func (rf *readFixture) members(t *testing.T) (write, read []string) {
	t.Helper()
	ms, bound, err := rf.m.EnvStorageMembers(context.Background(), "org1", "project", rf.prod.ID)
	must(t, err)
	if !bound {
		t.Fatal("the environment has no binding")
	}
	for _, m := range ms {
		if m.GetReadOnly() {
			read = append(read, m.GetNodeId())
		} else {
			write = append(write, m.GetNodeId())
		}
	}
	return write, read
}

func TestReadStandbyKeysAreReadOnlyAndVerified(t *testing.T) {
	rf := newReadFixture(t)
	ctx := context.Background()
	rf.standbys(t, []string{"node2", "node4"}, []string{"node2"})
	d := rf.doc(t)
	r := d.Bindings[0]
	s2 := rf.standbyID(t, "node2")
	s4 := rf.standbyID(t, "node4")

	// The read standby holds a separate read-only key, verified; the other standby holds none.
	if _, ok := r.ReadMembers[s2]; !ok || r.ReadKey == nil || !r.readVerified(s2) || !r.readVerified(d.ServiceID) {
		t.Fatalf("read keys: %+v", r)
	}
	if _, ok := r.ReadMembers[s4]; ok || rf.clients["http://100.64.0.4:31902"].grants[readUser(&r)] != "" {
		t.Fatal("a standby that does not read was given a read key")
	}
	for name, c := range map[string]*fakeClient{"primary": rf.c, "standby": rf.clients["http://100.64.0.2:31901"]} {
		policy := c.grants[readUser(&r)]
		if policy == "" || strings.Contains(policy, "PutObject") || strings.Contains(policy, "DeleteObject") || !strings.Contains(policy, "s3:GetObject") {
			t.Fatalf("%s read policy: %q", name, policy)
		}
	}
	// The read key is not the write key, and both live next to each other on the primary.
	if rf.c.grants[r.User] == "" || !strings.Contains(rf.c.grants[r.User], "PutObject") {
		t.Fatalf("the application key lost its write right: %q", rf.c.grants[r.User])
	}

	// The view and the API carry the role and where it stands, never a key.
	v, err := rf.m.Get(ctx, "org1", "project", "")
	must(t, err)
	got := map[string]Standby{}
	for _, s := range v.Standbys {
		got[s.NodeID] = s
	}
	if !got["node2"].Read || got["node2"].ReadStatus != "ready" || got["node4"].Read || got["node4"].ReadStatus != "" {
		t.Fatalf("standby views: %+v", got)
	}
	raw, _ := json.Marshal(v)
	for _, secret := range []string{"-access", "-secret", "AccessKey", "SecretKey", "cipher"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("the view carries %q: %s", secret, raw)
		}
	}
	row, _ := rf.st.Org("org1").ObjectStorage(ctx, "project")
	for _, c := range []credential{{r.User + "-access", r.User + "-secret"}, {readUser(&r) + "-access", readUser(&r) + "-secret"}} {
		if strings.Contains(string(row.Data), c.SecretKey) || strings.Contains(string(row.Data), c.AccessKey) {
			t.Fatal("a key is persisted in plaintext")
		}
	}

	// Applications deployed now get the read credentials, redacted, with the public endpoint
	// (the node's agent swaps in the gateway) and a key that differs from the write key.
	run := rf.run(t)
	if run.Env[core.EnvS3ReadAccessKeyID] != readUser(&r)+"-access" || run.Env[core.EnvS3ReadAccessKeyID] == run.Env["BERTH_S3_ACCESS_KEY_ID"] ||
		run.Env[core.EnvS3ReadEndpoint] != run.Env["BERTH_S3_ENDPOINT"] {
		t.Fatalf("variables: %v", run.Env)
	}
	if !slices.Contains(run.Redact, run.Env[core.EnvS3ReadSecretAccessKey]) || !slices.Contains(run.Redact, run.Env[core.EnvS3ReadAccessKeyID]) {
		t.Fatal("the read credentials are not redacted")
	}
	rf.m.S3Gateway = func(string) bool { return true }
	rf.m.S3Keys = func(n string) bool { return n == "node-new" }
	if e := rf.m.withInternalEndpoint("node-old", run).Env; e[core.EnvS3ReadEndpoint] != run.Env["BERTH_S3_ENDPOINT"] || e[core.EnvS3InternalEndpoint] == "" {
		t.Fatalf("a gateway without the read port got its address: %v", e)
	}
	if e := rf.m.withInternalEndpoint("node-new", run).Env; e[core.EnvS3ReadEndpoint] != core.S3ReadInternalEndpoint() {
		t.Fatalf("read endpoint on the gateway: %v", e)
	}

	// The gateways: the read standby is a read-only member, the write port's member is the primary.
	write, read := rf.members(t)
	if !slices.Equal(write, []string{"node1"}) || !slices.Equal(read, []string{"node2"}) {
		t.Fatalf("members write=%v read=%v", write, read)
	}
	bs, port, err := rf.m.EnvStorageKeys(ctx, "org1", "project", rf.prod.ID)
	must(t, err)
	if port != core.S3ReadGatewayPort || len(bs) != 1 {
		t.Fatalf("keys: port %d bindings %d", port, len(bs))
	}
	type k struct {
		service string
		ro      bool
	}
	have := map[k]string{}
	for _, key := range bs[0].GetKeys() {
		have[k{key.GetServiceId(), key.GetReadOnly()}] = key.GetAccessKey()
	}
	if have[k{d.ServiceID, false}] != r.User+"-access" || have[k{d.ServiceID, true}] != readUser(&r)+"-access" || have[k{s2, true}] != readUser(&r)+"@2-access" || len(have) != 3 {
		t.Fatalf("gateway keys: %v", have)
	}
	if bs[0].Keys[0].GetReadOnly() {
		t.Fatal("the application's own key comes first")
	}
}

func TestReadKeyThatCanWriteIsNeverServed(t *testing.T) {
	rf := newReadFixture(t)
	ctx := context.Background()
	rf.leaky["http://100.64.0.2:31901"] = true
	_, err := rf.m.SetStandbysRead(ctx, "org1", "project", []string{"node2"}, &[]string{"node2"}, "user")
	must(t, err)
	d := rf.doc(t)
	must(t, rf.st.Org("org1").CreateInstance(ctx, &core.Instance{ID: "ins_s", ServiceID: d.Standbys[0].ServiceID, EnvironmentID: rf.prod.ID, NodeID: "node2", BackendAddr: "100.64.0.2:31901", State: core.InstanceHealthy, Weight: 100}))
	for range 50 {
		rf.m.reconcileProject(ctx, "org1", "project")
		waitIdle(rf.m)
	}
	v, _ := rf.m.Get(ctx, "org1", "project", "")
	s := v.Standbys[0]
	if s.Status != "ready" || s.ReadStatus != "failed" || s.ReadError == "" || strings.Contains(s.ReadError, "-access") {
		t.Fatalf("standby %+v", s)
	}
	if _, read := rf.members(t); len(read) != 0 {
		t.Fatalf("a standby whose read key can write serves reads: %v", read)
	}
	bs, _, err := rf.m.EnvStorageKeys(ctx, "org1", "project", rf.prod.ID)
	must(t, err)
	for _, key := range bs[0].GetKeys() {
		if key.GetServiceId() == d.Standbys[0].ServiceID {
			t.Fatal("the gateway was given the key that can write")
		}
	}
}

func TestReadRoleOffRevokesStandbyKeysButKeepsThePrimaryKey(t *testing.T) {
	rf := newReadFixture(t)
	ctx := context.Background()
	rf.standbys(t, []string{"node2"}, []string{"node2"})
	d := rf.doc(t)
	user := readUser(&d.Bindings[0])
	sc := rf.clients["http://100.64.0.2:31901"]
	if sc.grants[user] == "" {
		t.Fatal("no read key on the standby")
	}
	_, err := rf.m.SetStandbysRead(ctx, "org1", "project", []string{"node2"}, &[]string{}, "user")
	must(t, err)
	rf.m.reconcileProject(ctx, "org1", "project")
	waitIdle(rf.m)
	d = rf.doc(t)
	if sc.grants[user] != "" || len(d.Bindings[0].ReadMembers) != 0 || d.Standbys[0].Read {
		t.Fatalf("the standby kept its read key: %+v", d.Bindings[0].ReadMembers)
	}
	// Applications that were deployed with the read credentials keep working: the primary serves.
	if d.Bindings[0].ReadKey == nil || rf.c.grants[user] == "" {
		t.Fatal("the primary's read key was revoked with the role")
	}
	if _, read := rf.members(t); len(read) != 0 {
		t.Fatalf("read members %v", read)
	}
	// Omitting read_nodes leaves roles alone.
	_, err = rf.m.SetStandbysRead(ctx, "org1", "project", []string{"node2"}, &[]string{"node2"}, "user")
	must(t, err)
	if _, err = rf.m.SetStandbys(ctx, "org1", "project", []string{"node2"}, "user"); err != nil || !rf.doc(t).Standbys[0].Read {
		t.Fatalf("SetStandbys changed the role: %v", err)
	}
}

func TestReadRoleValidationAndTenancy(t *testing.T) {
	rf := newReadFixture(t)
	ctx := context.Background()
	for name, read := range map[string][]string{"not a standby": {"node4"}, "primary": {"node1"}, "unknown": {"nope"}} {
		if _, err := rf.m.SetStandbysRead(ctx, "org1", "project", []string{"node2"}, &[]string{read[0]}, "user"); errStatus(err) != http.StatusUnprocessableEntity {
			t.Fatalf("%s: %v", name, err)
		}
	}
	must(t, rf.st.System().CreateOrg(ctx, &core.Org{ID: "org2", Slug: "other"}, "user", nil))
	if _, err := rf.m.SetStandbysRead(ctx, "org2", "project", []string{"node2"}, &[]string{"node2"}, "user"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("another org's project: %v", err)
	}
	// The gateway's keys and members of another organization's environment do not exist.
	if _, _, err := rf.m.EnvStorageKeys(ctx, "org2", "project", rf.prod.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("keys across tenants: %v", err)
	}
	if _, _, err := rf.m.EnvStorageMembers(ctx, "org2", "project", rf.prod.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("members across tenants: %v", err)
	}
	// A project id from the wrong project is not found either.
	if _, _, err := rf.m.EnvStorageKeys(ctx, "org1", "other-project", rf.prod.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("keys with a foreign project: %v", err)
	}
}

// A binding made while a read standby exists starts with its read key; unbinding takes every
// read key off every member.
func TestReadKeysFollowTheBinding(t *testing.T) {
	rf := newReadFixture(t)
	ctx := context.Background()
	rf.standbys(t, []string{"node2"}, []string{"node2"})
	os := rf.st.Org("org1")
	must(t, os.CreateService(ctx, &core.Service{ID: "app2", ProjectID: "project", Name: "App 2", Source: core.Source{Type: core.SourceImage, Image: "whoami"}}))
	b2, err := rf.m.Bind(ctx, "org1", "project", "", BindingInput{ServiceID: "app2", Bucket: rf.bucket, Permission: "read"}, "user")
	must(t, err)
	d := rf.doc(t)
	var r2 *bindingRecord
	for i := range d.Bindings {
		if d.Bindings[i].ID == b2.ID {
			r2 = &d.Bindings[i]
		}
	}
	if r2 == nil || r2.ReadKey == nil || !r2.readVerified(d.ServiceID) {
		t.Fatalf("a binding made with a read standby around has no verified read key: %+v", r2)
	}
	// The standby's key comes with the next pass, and the application's variables then name both.
	rf.m.reconcileProject(ctx, "org1", "project")
	waitIdle(rf.m)
	sc := rf.clients["http://100.64.0.2:31901"]
	if sc.grants[readUser(rf.docBinding(t, b2.ID))] == "" {
		t.Fatal("no read key on the standby for the new binding")
	}
	// Unbind: gone from the primary at once, from the standby on the next pass.
	must(t, rf.m.Unbind(ctx, "org1", "project", "", b2.ID))
	user := readUser(rf.docBinding(t, b2.ID))
	if rf.c.grants[user] != "" || rf.c.grants[strings.TrimSuffix(user, readSuffix)] != "" {
		t.Fatalf("the primary kept a key: %v", rf.c.grants)
	}
	rf.m.reconcileProject(ctx, "org1", "project")
	if sc.grants[user] != "" || sc.grants[strings.TrimSuffix(user, readSuffix)] != "" {
		t.Fatalf("the standby kept a key: %v", sc.grants)
	}
	if bs, _, _ := rf.m.EnvStorageKeys(ctx, "org1", "project", rf.prod.ID); len(bs) != 1 {
		t.Fatalf("a revoked binding is still given to the gateways: %d", len(bs))
	}
}

func (rf *readFixture) docBinding(t *testing.T, id string) *bindingRecord {
	t.Helper()
	d := rf.doc(t)
	for i := range d.Bindings {
		if d.Bindings[i].ID == id {
			return &d.Bindings[i]
		}
	}
	t.Fatalf("no binding %s", id)
	return nil
}

// After the primary's node is lost: the standby that takes over becomes the write member, the
// other read standby stays the read member, the read variables carry the new primary's read key,
// and the gateways are told the old keys so that applications deployed before keep working.
func TestReadEndpointsAreRecomputedAfterPromotion(t *testing.T) {
	rf := newReadFixture(t)
	ctx := context.Background()
	rf.standbys(t, []string{"node2", "node4"}, []string{"node2", "node4"})
	before := rf.doc(t)
	oldPrimary, oldRO := before.ServiceID, before.Bindings[0].ReadKey.ID
	oldRun := rf.run(t)
	oldReadKey := oldRun.Env[core.EnvS3ReadAccessKeyID]
	if w, r := rf.members(t); !slices.Equal(w, []string{"node1"}) || len(r) != 2 {
		t.Fatalf("before: write %v read %v", w, r)
	}

	n, _ := rf.st.System().Node(ctx, "node1")
	n.Status = core.NodeOffline
	must(t, rf.st.System().UpsertNode(ctx, n))
	must(t, rf.m.NodeOffline(ctx, "node1"))
	d := rf.doc(t)
	if d.ServiceID == oldPrimary {
		t.Fatal("no failover")
	}
	promoted := d.ServiceID
	var newNode string
	for _, s := range before.Standbys {
		if s.ServiceID == promoted {
			newNode = s.NodeID
		}
	}
	w, r := rf.members(t)
	// The old primary's instance is on an offline node; the surviving read standby is the only
	// read member and the promoted one is not.
	if slices.Contains(r, newNode) || len(r) != 1 || slices.Contains(w, "node1") {
		t.Fatalf("after promotion: write %v read %v (promoted %s)", w, r, newNode)
	}
	// The promoted standby is the write member now, and no longer a read one.
	if w, r = rf.members(t); len(w) != 1 || w[0] != newNode || len(r) != 1 || r[0] == newNode {
		t.Fatalf("after: write %v read %v", w, r)
	}

	// The new primary's read key is the application's read key from now on.
	rb := d.Bindings[0]
	if rb.ReadKey == nil || rb.ReadKey.ID == oldRO || !rb.readVerified(promoted) {
		t.Fatalf("read key after failover: %+v", rb.ReadKey)
	}
	if _, ok := rb.ReadMembers[oldPrimary]; !ok || !slices.Contains(rb.Former, oldPrimary) {
		t.Fatalf("the old primary's keys are not kept for the gateways: %+v %v", rb.ReadMembers, rb.Former)
	}
	newRun := rf.run(t)
	if newRun.Env[core.EnvS3ReadAccessKeyID] == oldReadKey || newRun.Env[core.EnvS3ReadAccessKeyID] == "" {
		t.Fatalf("read credentials after failover: %v", newRun.Env[core.EnvS3ReadAccessKeyID])
	}

	// WP4c: the gateways hold the old and the new application key, each for its service, so an
	// application deployed before the failover is signed for the new primary.
	bs, port, err := rf.m.EnvStorageKeys(ctx, "org1", "project", rf.prod.ID)
	must(t, err)
	if port != core.S3ReadGatewayPort || len(bs) != 1 {
		t.Fatalf("keys: %d %d", port, len(bs))
	}
	type k struct {
		service string
		ro      bool
	}
	have := map[k]string{}
	for _, key := range bs[0].GetKeys() {
		have[k{key.GetServiceId(), key.GetReadOnly()}] = key.GetAccessKey()
	}
	if have[k{promoted, false}] == "" || have[k{oldPrimary, false}] == "" {
		t.Fatalf("keys after failover: %v", have)
	}
	if have[k{promoted, false}] == have[k{oldPrimary, false}] {
		t.Fatal("the old and the new application key are the same")
	}
	if have[k{promoted, true}] == "" || have[k{oldPrimary, true}] == "" {
		t.Fatalf("read keys after failover: %v", have)
	}
	// The old primary does not return as a read standby, and its keys survive until it goes.
	if rf.doc(t).Standbys[len(rf.doc(t).Standbys)-1].Read {
		t.Fatal("a former primary came back as a read standby")
	}
	rf.m.reconcileProject(ctx, "org1", "project")
	if !slices.Contains(rf.doc(t).Bindings[0].Former, oldPrimary) {
		t.Fatal("the former primary's keys were dropped while it is still a standby")
	}
}

func TestReadKeysNeverReachLogsOrErrors(t *testing.T) {
	rf := newReadFixture(t)
	rf.standbys(t, []string{"node2"}, []string{"node2"})
	d := rf.doc(t)
	r := d.Bindings[0]
	secrets := []string{r.User + "-secret", readUser(&r) + "-secret"}
	// Errors the panel returns for a broken key are fixed texts.
	for _, id := range []string{d.Standbys[0].ServiceID} {
		key := r.ReadMembers[id]
		key.Cipher = []byte("garbage")
		if err := rf.m.verifyReadKey(context.Background(), rf.st.Org("org1"), d, &r, id, key); err == nil {
			t.Fatal("a key that does not open verified")
		} else {
			for _, s := range secrets {
				if strings.Contains(err.Error(), s) {
					t.Fatalf("error carries a secret: %v", err)
				}
			}
		}
	}
	bs, _, err := rf.m.EnvStorageKeys(context.Background(), "org1", "project", rf.prod.ID)
	must(t, err)
	// The panel's own debug string of the keys (what a stray log of them would print) carries
	// secrets only inside the agent message: the document never does.
	raw, _ := json.Marshal(rf.doc(t))
	for _, s := range secrets {
		if strings.Contains(string(raw), s) {
			t.Fatal("document has plaintext")
		}
	}
	if len(bs) != 1 {
		t.Fatal(len(bs))
	}
}

// The stored document stays version 2 (3 for clusters): a panel rolled back reads it, and a
// document written before read standbys loads with none.
func TestReadStandbyDocumentStaysCompatible(t *testing.T) {
	rf := newReadFixture(t)
	ctx := context.Background()
	rf.standbys(t, []string{"node2"}, []string{"node2"})
	row, err := rf.st.Org("org1").ObjectStorage(ctx, "project")
	must(t, err)
	var raw map[string]any
	must(t, json.Unmarshal(row.Data, &raw))
	if raw["version"] != float64(2) {
		t.Fatalf("version %v", raw["version"])
	}
	// Strip every field of this change: it must load, serve and list no read standby.
	var old document
	must(t, json.Unmarshal(row.Data, &old))
	for i := range old.Standbys {
		old.Standbys[i].Read, old.Standbys[i].ReadError = false, ""
	}
	for i := range old.Bindings {
		old.Bindings[i].ReadKey, old.Bindings[i].ReadMembers, old.Bindings[i].ReadOK, old.Bindings[i].Former = nil, nil, nil, nil
	}
	row.Data, _ = json.Marshal(old)
	must(t, rf.st.Org("org1").PutObjectStorage(ctx, row))
	v, err := rf.m.Get(ctx, "org1", "project", "")
	must(t, err)
	if len(v.Standbys) != 1 || v.Standbys[0].Read || v.Standbys[0].ReadStatus != "" {
		t.Fatalf("%+v", v.Standbys)
	}
	if _, read := rf.members(t); len(read) != 0 {
		t.Fatal(read)
	}
	if bs, port, _ := rf.m.EnvStorageKeys(ctx, "org1", "project", rf.prod.ID); len(bs) != 0 || port != 0 {
		t.Fatalf("keys for a project without read standbys: %d %d", len(bs), port)
	}
}
