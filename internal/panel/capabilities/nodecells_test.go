package capabilities

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/config"
	"github.com/evumi/berth/internal/queues"
)

// nodeIn is a node of region whose agent understands regional cells.
func nodeIn(id, region string) config.Node {
	return config.Node{ID: id, Region: region, RegionalCells: true}
}

func addrs(ms []*agentpb.DatabaseBackend) []string {
	var out []string
	for _, m := range ms {
		out = append(out, m.GetAddr())
	}
	return out
}

// The per-node KV entry: each node gets the cell of its own region, a node of an unlisted region
// the first cell of the project's order, and a preview always the home cell.
func TestEnvKVOnPicksTheNodesCell(t *testing.T) {
	ctx := context.Background()
	f := regionalFixture(t)
	f.regional(t, "nrt", "sgp")
	f.liveCell(t, "sgp", "nodeB", "100.64.0.5:31000")

	for _, tt := range []struct {
		node            config.Node
		backend, region string
	}{
		{nodeIn("x1", "nrt"), "100.64.0.9:31000", "nrt"},
		{nodeIn("x2", "sgp"), "100.64.0.5:31000", "sgp"},
		{nodeIn("x3", "fra"), "100.64.0.9:31000", "nrt"}, // no cell in fra: the first of the order
		{nodeIn("x4", ""), "100.64.0.9:31000", "nrt"},    // a node without a region label
	} {
		kv, err := f.m.EnvKVOn(ctx, "org1", "prj1", f.prod.ID, tt.node)
		if err != nil || kv == nil || kv.GetBackend() != tt.backend || kv.GetCellRegion() != tt.region ||
			kv.GetUser() != UserName(f.prod.ID) || kv.GetPrefix() != Prefix(f.prod.ID) || kv.GetPassword() == "" {
			t.Fatalf("node %+v: %+v %v, want backend %s cell %s", tt.node, kv, err, tt.backend, tt.region)
		}
		if kv.GetReadBackend() != tt.backend || !slices.Equal(addrs(kv.GetReadMembers()), []string{tt.backend}) {
			t.Fatalf("node %+v read endpoint: %q %v", tt.node, kv.GetReadBackend(), addrs(kv.GetReadMembers()))
		}
	}
	// The user and password are one per environment: every cell is reached with the same ones.
	a, _ := f.m.EnvKVOn(ctx, "org1", "prj1", f.prod.ID, nodeIn("x1", "nrt"))
	b, _ := f.m.EnvKVOn(ctx, "org1", "prj1", f.prod.ID, nodeIn("x2", "sgp"))
	if a.GetUser() != b.GetUser() || a.GetPassword() != b.GetPassword() {
		t.Fatal("the cells of one environment use different credentials")
	}
	// A preview has its ACL user in the home cell only.
	pv, err := f.m.EnvKVOn(ctx, "org1", "prj1", f.prev.ID, nodeIn("x2", "sgp"))
	if err != nil || pv.GetBackend() != "100.64.0.9:31000" || pv.GetCellRegion() != "nrt" {
		t.Fatalf("a preview on a node in sgp: %+v %v", pv, err)
	}
	// Another org's environment is not found, and an agent without cells is not this method's.
	if _, err := f.m.EnvKVOn(ctx, "org2", "prj1", f.prod.ID, nodeIn("x1", "nrt")); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("another org: %v", err)
	}
	// While the node's cell is not ready the next one in the order serves it; with none ready the
	// entry has no backend (the agent waits like for a Valkey that is not running yet).
	if err := f.st.Org("org1").SetProjectValkeyCellStatus(ctx, "prj1", "sgp", f.cell(t, "sgp").ServiceID, nil, "failed", "x", time.Now()); err != nil {
		t.Fatal(err)
	}
	if kv, _ := f.m.EnvKVOn(ctx, "org1", "prj1", f.prod.ID, nodeIn("x2", "sgp")); kv.GetBackend() != "100.64.0.9:31000" || kv.GetCellRegion() != "nrt" {
		t.Fatalf("sgp failed: %+v", kv)
	}
}

// A single project has one cell: the entry says no cell region, and every node gets the same
// backend and a read endpoint of its members.
func TestEnvKVOnASingleProject(t *testing.T) {
	ctx := context.Background()
	f := regionalFixture(t)
	for _, r := range []string{"nrt", "sgp", ""} {
		kv, err := f.m.EnvKVOn(ctx, "org1", "prj1", f.prod.ID, nodeIn("x", r))
		if err != nil || kv.GetBackend() != "100.64.0.9:31000" || kv.GetCellRegion() != "" || kv.GetReadBackend() != "100.64.0.9:31000" {
			t.Fatalf("region %q: %+v %v", r, kv, err)
		}
	}
	// Without kv there is no entry.
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "kv", false, "shop", ""); err != nil {
		t.Fatal(err)
	}
	if kv, err := f.m.EnvKVOn(ctx, "org1", "prj1", f.prod.ID, nodeIn("x", "nrt")); kv != nil || err != nil {
		t.Fatalf("kv off: %+v %v", kv, err)
	}
}

func TestNearestMembers(t *testing.T) {
	mb := func(addr, node, region string) *agentpb.DatabaseBackend {
		return &agentpb.DatabaseBackend{Addr: addr, NodeId: node, Region: region}
	}
	ms := []*agentpb.DatabaseBackend{mb("10.0.0.9:1", "n9", "fra"), mb("10.0.0.3:1", "n3", "sgp"), mb("10.0.0.1:1", "n1", "nrt"), mb("10.0.0.2:1", "n2", "nrt"), mb("10.0.0.7:1", "n7", "")}
	order := []string{"nrt", "sgp", "fra"}
	for _, tt := range []struct {
		name string
		node config.Node
		want []string
	}{
		{"the node's own member first", nodeIn("n2", "nrt"), []string{"10.0.0.2:1", "10.0.0.1:1", "10.0.0.3:1", "10.0.0.9:1", "10.0.0.7:1"}},
		{"then its region", nodeIn("x", "nrt"), []string{"10.0.0.1:1", "10.0.0.2:1", "10.0.0.3:1", "10.0.0.9:1", "10.0.0.7:1"}},
		{"then the region order", nodeIn("x", "ams"), []string{"10.0.0.1:1", "10.0.0.2:1", "10.0.0.3:1", "10.0.0.9:1", "10.0.0.7:1"}},
		{"another region", nodeIn("x", "fra"), []string{"10.0.0.9:1", "10.0.0.1:1", "10.0.0.2:1", "10.0.0.3:1", "10.0.0.7:1"}},
	} {
		got := addrs(nearestMembers(ms, tt.node, order))
		if !slices.Equal(got, tt.want) {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
	// The input is not reordered, and a different input order gives the same result (a failover
	// that reorders members must not look like a change to the agent).
	rev := slices.Clone(ms)
	slices.Reverse(rev)
	if !slices.Equal(addrs(nearestMembers(rev, nodeIn("x", "nrt"), order)), addrs(nearestMembers(ms, nodeIn("x", "nrt"), order))) {
		t.Fatal("the ranking depends on the input order")
	}
	if ms[0].GetAddr() != "10.0.0.9:1" {
		t.Fatal("the input slice was sorted")
	}
}

// The per-node queues entry lists every ready cell in the project's order, for sends that name a
// region, and marks the home cell, where the alarms live.
func TestEnvQueuesOnListsTheCells(t *testing.T) {
	ctx := context.Background()
	f := regionalFixture(t)
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "queues", true, "", "usr_1"); err != nil {
		t.Fatal(err)
	}
	f.regional(t, "sgp", "nrt") // the order is sgp, nrt: the home cell (nrt) is second
	f.liveCell(t, "sgp", "nodeB", "100.64.0.5:31000")

	eq, err := f.m.EnvQueuesOn(ctx, "org1", "prj1", f.prod.ID, nodeIn("x", "sgp"))
	if err != nil || eq == nil {
		t.Fatal(eq, err)
	}
	if eq.GetBackend() != "100.64.0.5:31000" || eq.GetCellRegion() != "sgp" || len(eq.GetCells()) != 2 ||
		eq.GetCells()[0].GetRegion() != "sgp" || eq.GetCells()[0].GetHome() || eq.GetCells()[0].GetBackend() != "100.64.0.5:31000" ||
		eq.GetCells()[1].GetRegion() != "nrt" || !eq.GetCells()[1].GetHome() || eq.GetCells()[1].GetBackend() != "100.64.0.9:31000" {
		t.Fatalf("entry %+v", eq)
	}
	if eq.GetUser() != UserName(f.prod.ID) || len(eq.GetMessageKey()) != 32 || eq.GetSigningSecret() == "" || len(eq.GetPassword()) == 0 {
		t.Fatalf("the shared parts of the entry: %+v", eq)
	}
	// One message key and credentials for every cell: the entry carries them once.
	tokyo, _ := f.m.EnvQueuesOn(ctx, "org1", "prj1", f.prod.ID, nodeIn("y", "nrt"))
	if tokyo.GetCellRegion() != "nrt" || tokyo.GetBackend() != "100.64.0.9:31000" || string(tokyo.GetMessageKey()) != string(eq.GetMessageKey()) {
		t.Fatalf("tokyo %+v", tokyo)
	}
	// A preview sees its home cell only.
	pv, err := f.m.EnvQueuesOn(ctx, "org1", "prj1", f.prev.ID, nodeIn("x", "sgp"))
	if err != nil || pv.GetCellRegion() != "nrt" || len(pv.GetCells()) != 1 || !pv.GetCells()[0].GetHome() {
		t.Fatalf("preview %+v %v", pv, err)
	}
	// A cell that is not ready is not listed (a send naming it is refused by the agent).
	if err := f.st.Org("org1").SetProjectValkeyCellStatus(ctx, "prj1", "sgp", f.cell(t, "sgp").ServiceID, nil, "failed", "x", time.Now()); err != nil {
		t.Fatal(err)
	}
	if eq, _ := f.m.EnvQueuesOn(ctx, "org1", "prj1", f.prod.ID, nodeIn("x", "sgp")); eq.GetCellRegion() != "nrt" || len(eq.GetCells()) != 1 {
		t.Fatalf("sgp failed: %+v", eq)
	}
	// Single again: no cell list, the old entry shape.
	if _, err := f.m.SetMode(ctx, "org1", "prj1", ModeInput{Mode: core.ValkeySingle, Confirm: "shop"}, "usr_1"); err != nil {
		t.Fatal(err)
	}
	if eq, _ := f.m.EnvQueuesOn(ctx, "org1", "prj1", f.prod.ID, nodeIn("x", "sgp")); eq.GetCellRegion() != "" || len(eq.GetCells()) != 0 || eq.GetBackend() != "100.64.0.9:31000" {
		t.Fatalf("single: %+v", eq)
	}
	if _, err := f.m.EnvQueuesOn(ctx, "org2", "prj1", f.prod.ID, nodeIn("x", "nrt")); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("another org: %v", err)
	}
}

type capableAgents struct {
	*fakeAgents
	regional map[string]bool
}

func (c capableAgents) SupportsRegionalCells(node string) bool { return c.regional[node] }

// BERTH_KV_READ_URL reaches a new container only on a node whose agent serves the read port; an
// older agent gets BERTH_KV_URL alone, and the value is never in the redact list twice.
func TestReadURLOnlyForAgentsThatServeIt(t *testing.T) {
	ctx := context.Background()
	f := regionalFixture(t)
	if err := f.st.Org("org1").CreateService(ctx, &core.Service{ID: "svc_app", ProjectID: "prj1", Slug: "app", Name: "app"}); err != nil {
		t.Fatal(err)
	}
	a := Agents{Inner: capableAgents{f.fakeAgents(), map[string]bool{"nodeNew": true}}, Manager: f.m}
	run := func(node string) *agentpb.RunContainer {
		t.Helper()
		r := &agentpb.RunContainer{InstanceId: "i-" + node, Env: map[string]string{"A": "1"},
			Labels: map[string]string{"berth.org": "org1", "berth.env": f.prod.ID, "berth.service": "svc_app"}}
		if _, err := a.Send(ctx, node, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Run{Run: r}}); err != nil {
			t.Fatal(err)
		}
		return f.agents.runs[len(f.agents.runs)-1]
	}
	got := run("nodeNew")
	read, err := url.Parse(got.GetEnv()[EnvKVReadURL])
	if err != nil {
		t.Fatal(err)
	}
	pw, _ := read.User.Password()
	kvURL, _ := url.Parse(got.GetEnv()[EnvKVURL])
	kvPW, _ := kvURL.User.Password()
	if read.Scheme != "redis" || read.Host != ReadPlaceholderHost || read.Path != "/0" || read.User.Username() != kvURL.User.Username() || pw != kvPW ||
		!got.GetKvReadGateway() || !got.GetKvGateway() {
		t.Fatalf("new agent: %+v", got)
	}
	if n := strings.Count(strings.Join(got.GetRedact(), "\x00"), pw); n < 1 {
		t.Fatal("the password is not redacted")
	}
	old := run("nodeOld")
	if _, ok := old.GetEnv()[EnvKVReadURL]; ok || old.GetKvReadGateway() || old.GetEnv()[EnvKVURL] == "" {
		t.Fatalf("an older agent: %+v", old.GetEnv())
	}
}

// fakeAgents is the fixture's agents (the helper above takes the embedded pointer).
func (f *fixture) fakeAgents() *fakeAgents { return f.agents }

// Where a push queue's consumer runs decides which cells have a receiver; the view says so and
// warns about the cells that have none, by the cell each consumer's node uses.
func TestQueueConsumerPresencePerCell(t *testing.T) {
	ctx := context.Background()
	f := regionalFixture(t)
	f.consumerService(t, "svc_w")
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "queues", true, "", "usr_1"); err != nil {
		t.Fatal(err)
	}
	f.regional(t, "nrt", "sgp")
	f.liveCell(t, "sgp", "nodeB", "100.64.0.5:31000")
	if _, err := f.m.CreateQueue(ctx, "org1", "prj1", f.prod.ID, QueueInput{Name: "emails", ConsumerServiceID: new("svc_w"), Path: new("/jobs")}, "usr_1"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.CreateQueue(ctx, "org1", "prj1", f.prod.ID, QueueInput{Name: "pulled"}, "usr_1"); err != nil {
		t.Fatal(err)
	}
	instance := func(id, node string, state core.InstanceState) {
		t.Helper()
		if err := f.st.Org("org1").CreateInstance(ctx, &core.Instance{ID: id, ServiceID: "svc_w", EnvironmentID: f.prod.ID, NodeID: node, State: state, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	has := func(q *QueueView) map[string]string {
		out := map[string]string{}
		for _, c := range q.Cells {
			v := "n/a"
			if c.HasConsumer != nil {
				v = map[bool]string{true: "yes", false: "no"}[*c.HasConsumer]
			}
			out[c.Region] = v
		}
		return out
	}
	q, err := f.m.Queue(ctx, "org1", "prj1", f.prod.ID, "emails")
	if err != nil {
		t.Fatal(err)
	}
	if got := has(q); got["nrt"] != "no" || got["sgp"] != "no" || len(q.Warnings) != 2 || !q.Cells[0].Home || q.Cells[0].Region != "nrt" || q.Cells[1].Region != "sgp" {
		t.Fatalf("no consumer anywhere: %v %v", got, q.Warnings)
	}
	instance("i1", "nodeA", core.InstanceHealthy) // nrt
	instance("i2", "nodeB", core.InstanceStopped) // sgp, not running
	q, _ = f.m.Queue(ctx, "org1", "prj1", f.prod.ID, "emails")
	if got := has(q); got["nrt"] != "yes" || got["sgp"] != "no" || len(q.Warnings) != 1 || !strings.Contains(q.Warnings[0], "sgp") {
		t.Fatalf("a consumer in nrt only: %v %v", got, q.Warnings)
	}
	instance("i3", "nodeD", core.InstanceHealthy) // fra has no cell: that node uses the first of the order, nrt
	q, _ = f.m.Queue(ctx, "org1", "prj1", f.prod.ID, "emails")
	if got := has(q); got["sgp"] != "no" {
		t.Fatalf("a consumer in fra counts for the nrt cell: %v", got)
	}
	instance("i4", "nodeC", core.InstanceHealthy) // sgp
	q, _ = f.m.Queue(ctx, "org1", "prj1", f.prod.ID, "emails")
	if got := has(q); got["nrt"] != "yes" || got["sgp"] != "yes" || len(q.Warnings) != 0 {
		t.Fatalf("a consumer in both: %v %v", got, q.Warnings)
	}
	// A pull queue has no consumer to place, and the list carries the cells too.
	p, _ := f.m.Queue(ctx, "org1", "prj1", f.prod.ID, "pulled")
	if got := has(p); got["nrt"] != "n/a" || got["sgp"] != "n/a" || len(p.Warnings) != 0 {
		t.Fatalf("pull queue: %v %v", got, p.Warnings)
	}
	l, err := f.m.Queues(ctx, "org1", "prj1", f.prod.ID)
	if err != nil || len(l) != 2 || len(l[0].Cells) != 2 {
		t.Fatalf("list %+v %v", l, err)
	}
	// A region the project has no cell in is not found; a preview has the home cell only.
	if _, err := f.m.QueueIn(ctx, "org1", "prj1", f.prod.ID, "emails", "fra"); status(err) != 404 {
		t.Fatalf("unknown cell: %v", err)
	}
	if _, err := f.m.QueueIn(ctx, "org2", "prj1", f.prod.ID, "emails", "sgp"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("another org: %v", err)
	}
	if _, err := f.m.CreateQueue(ctx, "org1", "prj1", f.prev.ID, QueueInput{Name: "emails"}, "usr_1"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.SendMessageIn(ctx, "org1", "prj1", f.prev.ID, "emails", "sgp", queues.MessageInput{Body: json.RawMessage(`1`)}); status(err) != 422 {
		t.Fatalf("a test message to a preview in a regional cell: %v", err)
	}
	// A single project shows no cells and no warnings.
	if _, err := f.m.SetMode(ctx, "org1", "prj1", ModeInput{Mode: core.ValkeySingle, Confirm: "shop"}, "usr_1"); err != nil {
		t.Fatal(err)
	}
	s, _ := f.m.Queue(ctx, "org1", "prj1", f.prod.ID, "emails")
	if len(s.Cells) != 0 || len(s.Warnings) != 0 {
		t.Fatalf("single: %+v", s)
	}
}

// routedAgents runs ValkeyExec in the real Valkey of each node (a cell per node).
type routedAgents struct{ addrs map[string]string }

func (r routedAgents) Send(ctx context.Context, node string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	return realAgents{r.addrs[node]}.Send(ctx, node, cmd)
}

// The management side of a regional project against two real Valkeys (BERTH_TEST_VALKEY and
// BERTH_TEST_VALKEY_B): a test message goes to the cell the region names, stats and message
// lookups are per cell, deleting a queue empties every cell.
func TestQueueManagementPerCellValkey(t *testing.T) {
	a, b := os.Getenv("BERTH_TEST_VALKEY"), os.Getenv("BERTH_TEST_VALKEY_B")
	if a == "" || b == "" {
		t.Skip("BERTH_TEST_VALKEY and BERTH_TEST_VALKEY_B not set")
	}
	ctx := context.Background()
	f := regionalFixture(t)
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "queues", true, "", "usr_1"); err != nil {
		t.Fatal(err)
	}
	f.regional(t, "nrt", "sgp")
	f.liveCell(t, "sgp", "nodeB", "100.64.0.5:31000")
	f.m.Agents = routedAgents{map[string]string{"nodeA": a, "nodeB": b}}
	env := f.prod.ID
	wipe := func() {
		for _, addr := range []string{a, b} {
			_ = queues.DeleteEnvData(context.Background(), adminExec{&Manager{Agents: realAgents{addr}}, &target{nodeID: "x"}}, env)
		}
	}
	wipe()
	t.Cleanup(wipe)
	if _, err := f.m.CreateQueue(ctx, "org1", "prj1", env, QueueInput{Name: "jobs", MaxAttempts: new(1)}, "usr_1"); err != nil {
		t.Fatal(err)
	}
	body := func(s string) queues.MessageInput {
		return queues.MessageInput{Body: json.RawMessage(s), ContentType: "text"}
	}
	home, err := f.m.SendMessageIn(ctx, "org1", "prj1", env, "jobs", "", body(`"home"`))
	if err != nil || home.Region != "nrt" {
		t.Fatalf("send to home %+v %v", home, err)
	}
	far, err := f.m.SendMessageIn(ctx, "org1", "prj1", env, "jobs", "sgp", body(`"far"`))
	if err != nil || far.Region != "sgp" {
		t.Fatalf("send to sgp %+v %v", far, err)
	}
	// The same dedup id in both cells stores twice.
	dd := queues.MessageInput{Body: json.RawMessage(`"d"`), ContentType: "text", DedupID: "once"}
	for _, region := range []string{"", "sgp"} {
		if r, err := f.m.SendMessageIn(ctx, "org1", "prj1", env, "jobs", region, dd); err != nil || r.Deduplicated {
			t.Fatalf("dedup in %q: %+v %v", region, r, err)
		}
	}
	q, err := f.m.Queue(ctx, "org1", "prj1", env, "jobs")
	if err != nil || q.Region != "nrt" || q.Stats == nil || q.Stats.Ready != 2 || len(q.Cells) != 2 || q.Cells[0].Stats == nil || q.Cells[0].Stats.Ready != 2 ||
		q.Cells[1].Stats == nil || q.Cells[1].Stats.Ready != 2 {
		t.Fatalf("queue %+v %v", q, err)
	}
	// ?region=sgp: the same queue seen in the other cell; the message ids are per cell.
	qs, err := f.m.QueueIn(ctx, "org1", "prj1", env, "jobs", "sgp")
	if err != nil || qs.Region != "sgp" || qs.Stats == nil || qs.Stats.Ready != 2 {
		t.Fatalf("queue in sgp %+v %v", qs, err)
	}
	if m, err := f.m.MessageIn(ctx, "org1", "prj1", env, "jobs", far.ID, "sgp"); err != nil || string(m.Body) != `"far"` {
		t.Fatalf("message in sgp %+v %v", m, err)
	}
	if _, err := f.m.MessageIn(ctx, "org1", "prj1", env, "jobs", far.ID, ""); status(err) != 404 {
		t.Fatalf("a message of another cell found in home: %v", err)
	}
	// Dead-letter in sgp, replay and purge there; the home cell is untouched.
	d := queues.Def{Env: env, Name: "jobs", Namespace: Prefix(env), MaxAttempts: 1}
	sc, err := f.m.scope(ctx, "org1", "prj1", env, core.CapabilityQueues)
	if err != nil {
		t.Fatal(err)
	}
	ex, err := f.m.valkeyIn(ctx, sc, "sgp")
	if err != nil {
		t.Fatal(err)
	}
	d.Namespace = sc.namespace
	cl, _ := queues.Claim(ctx, ex, d, time.Now(), 10, time.Minute, 0, 0, "n")
	if len(cl) != 2 {
		t.Fatalf("claimed %d in sgp", len(cl))
	}
	for _, c := range cl {
		_, _, _ = queues.Fail(ctx, ex, d, time.Now(), queues.Outcome{Result: "failed", Status: 500}, -1, c.Lease())
	}
	if dl, _, err := f.m.DeadLettersIn(ctx, "org1", "prj1", env, "jobs", "sgp", "", 10); err != nil || len(dl) != 2 {
		t.Fatalf("dlq sgp %+v %v", dl, err)
	}
	if dl, _, err := f.m.DeadLetters(ctx, "org1", "prj1", env, "jobs", "", 10); err != nil || len(dl) != 0 {
		t.Fatalf("dlq home %+v %v", dl, err)
	}
	if n, err := f.m.ReplayIn(ctx, "org1", "prj1", env, "jobs", "sgp", nil, true); err != nil || n != 2 {
		t.Fatalf("replay %d %v", n, err)
	}
	if n, err := f.m.PurgeIn(ctx, "org1", "prj1", env, "jobs", "nrt", nil, true); err != nil || n != 0 {
		t.Fatalf("purge in home %d %v", n, err)
	}
	// Deleting the queue removes its messages from every cell.
	if err := f.m.DeleteQueue(ctx, "org1", "prj1", env, "jobs"); err != nil {
		t.Fatal(err)
	}
	for region, addr := range map[string]string{"nrt": a, "sgp": b} {
		c, err := valkeyDialDo(ctx, addr, "EXISTS", d.Base()+"ready")
		if err != nil || c != 0 {
			t.Fatalf("%s still has the queue's keys: %d %v", region, c, err)
		}
	}
}

func valkeyDialDo(ctx context.Context, addr string, args ...string) (int64, error) {
	r, err := realAgents{addr}.Send(ctx, "", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Valkey{Valkey: &agentpb.ValkeyExec{
		Commands: []*agentpb.ValkeyCommand{{Args: byteArgs(args)}}}}})
	if err != nil {
		return 0, err
	}
	return r.GetValkey().GetReplies()[0].GetInt(), nil
}

func byteArgs(a []string) [][]byte {
	var out [][]byte
	for _, s := range a {
		out = append(out, []byte(s))
	}
	return out
}

// The production chain wraps the registry several times, so the manager is told which nodes
// serve the read port: that answer, not the wrapper's, decides.
func TestReadURLUsesTheManagersAnswerThroughWrappers(t *testing.T) {
	ctx := context.Background()
	f := regionalFixture(t)
	if err := f.st.Org("org1").CreateService(ctx, &core.Service{ID: "svc_app", ProjectID: "prj1", Slug: "app", Name: "app"}); err != nil {
		t.Fatal(err)
	}
	f.m.RegionalCells = func(node string) bool { return node == "nodeNew" }
	a := Agents{Inner: f.agents, Manager: f.m} // an Inner that cannot say, like a wrapper in the chain
	for node, want := range map[string]bool{"nodeNew": true, "nodeOld": false} {
		r := &agentpb.RunContainer{InstanceId: "i-" + node, Labels: map[string]string{"berth.org": "org1", "berth.env": f.prod.ID, "berth.service": "svc_app"}}
		if _, err := a.Send(ctx, node, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Run{Run: r}}); err != nil {
			t.Fatal(err)
		}
		got := f.agents.runs[len(f.agents.runs)-1]
		if _, ok := got.GetEnv()[EnvKVReadURL]; ok != want || got.GetKvReadGateway() != want {
			t.Fatalf("%s: read URL %v, want %v", node, ok, want)
		}
	}
}
