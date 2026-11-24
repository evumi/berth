package capabilities

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/config"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/queues"
)

type downAgents struct{}

func (downAgents) Send(context.Context, string, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	return nil, errors.New("agent unreachable")
}

func queueDef(eq *agentpb.EnvQueues, name string) *agentpb.QueueDef {
	for _, d := range eq.GetQueues() {
		if d.GetName() == name {
			return d
		}
	}
	return nil
}

// The panel tells each agent which cells have a consumer of a queue that routes to consumers
// (QueueDef.consumer_regions, in the project's region order): a push queue's from the healthy
// instances of its consumer service, a pull queue's from the pulls seen in each cell.
func TestEnvQueuesOnListsTheCellsWithConsumers(t *testing.T) {
	ctx := context.Background()
	f := regionalFixture(t)
	f.consumerService(t, "svc_w")
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "queues", true, "", "usr_1"); err != nil {
		t.Fatal(err)
	}
	f.regional(t, "sgp", "nrt") // the order: sgp first, then the home cell nrt
	f.liveCell(t, "sgp", "nodeB", "100.64.0.5:31000")
	mk := func(name string, in QueueInput) {
		t.Helper()
		in.Name = name
		if _, err := f.m.CreateQueue(ctx, "org1", "prj1", f.prod.ID, in, "usr_1"); err != nil {
			t.Fatal(err)
		}
	}
	yes := true
	mk("emails", QueueInput{ConsumerServiceID: new("svc_w"), Path: new("/jobs"), RouteToConsumers: &yes})
	mk("plain", QueueInput{ConsumerServiceID: new("svc_w"), Path: new("/jobs")})
	mk("pulled", QueueInput{RouteToConsumers: &yes})
	regions := func(node config.Node, queue string) []string {
		t.Helper()
		eq, err := f.m.EnvQueuesOn(ctx, "org1", "prj1", f.prod.ID, node)
		if err != nil || eq == nil {
			t.Fatal(eq, err)
		}
		return queueDef(eq, queue).GetConsumerRegions()
	}
	node := nodeIn("x", "nrt")

	// The setting is off by default and is stored, shown and sent only when asked for.
	eq, _ := f.m.EnvQueuesOn(ctx, "org1", "prj1", f.prod.ID, node)
	if queueDef(eq, "plain").GetRouteToConsumers() || !queueDef(eq, "emails").GetRouteToConsumers() || !queueDef(eq, "pulled").GetRouteToConsumers() {
		t.Fatalf("flags: %+v", eq.GetQueues())
	}
	if v, _ := f.m.Queue(ctx, "org1", "prj1", f.prod.ID, "plain"); v.RouteToConsumers {
		t.Fatal("route_to_consumers defaults to on")
	}
	// No consumer anywhere: nothing listed, the agent keeps the own cell.
	if got := regions(node, "emails"); len(got) != 0 {
		t.Fatalf("no consumers: %v", got)
	}
	// A healthy consumer instance in sgp (nodeC) and a stopped one in nrt.
	inst := func(id, nodeID string, st core.InstanceState) {
		t.Helper()
		if err := f.st.Org("org1").CreateInstance(ctx, &core.Instance{ID: id, ServiceID: "svc_w", EnvironmentID: f.prod.ID, NodeID: nodeID, State: st, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	inst("i1", "nodeC", core.InstanceHealthy)
	inst("i2", "nodeA", core.InstanceStopped)
	if got := regions(node, "emails"); !slices.Equal(got, []string{"sgp"}) {
		t.Fatalf("a consumer in sgp: %v", got)
	}
	if got := regions(node, "plain"); len(got) != 0 {
		t.Fatalf("a queue that does not route lists none: %v", got)
	}
	// The same list for every node of the environment: the agent decides from its own cell.
	if got := regions(nodeIn("y", "sgp"), "emails"); !slices.Equal(got, []string{"sgp"}) {
		t.Fatalf("seen from sgp: %v", got)
	}
	// A consumer on a node of a region without a cell counts for the first cell of the order.
	inst("i3", "nodeD", core.InstanceHealthy)
	if got := regions(node, "emails"); !slices.Equal(got, []string{"sgp"}) {
		t.Fatalf("fra uses the first of the order (sgp): %v", got)
	}
	inst("i4", "nodeA", core.InstanceHealthy)
	if got := regions(node, "emails"); !slices.Equal(got, []string{"sgp", "nrt"}) {
		t.Fatalf("both cells, in the project's order: %v", got)
	}

	// A pull queue: consumers are the clients seen pulling in each cell.
	if got := regions(node, "pulled"); len(got) != 0 {
		t.Fatalf("no pull seen: %v", got)
	}
	sc := &scope{os: f.st.Org("org1"), env: f.prod}
	mark := func(region string) {
		t.Helper()
		ex, err := f.m.valkeyIn(ctx, sc, region)
		if err != nil {
			t.Fatal(err)
		}
		if err := queues.MarkPulled(ctx, ex, sc.def(&store.Queue{EnvironmentID: f.prod.ID, Name: "pulled"}), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	mark("sgp")
	if got := regions(node, "pulled"); !slices.Equal(got, []string{"sgp"}) {
		t.Fatalf("a pull seen in sgp: %v", got)
	}
	// A cell that does not answer keeps its last answer: a hiccup does not move messages.
	f.m.Agents = downAgents{}
	if got := regions(node, "pulled"); !slices.Equal(got, []string{"sgp"}) {
		t.Fatalf("an unreachable cell changed the answer: %v", got)
	}
	f.m.Agents = f.agents

	// Turning it off clears the list and the flag.
	if _, _, err := f.m.UpdateQueue(ctx, "org1", "prj1", f.prod.ID, "emails", QueueInput{RouteToConsumers: new(false)}); err != nil {
		t.Fatal(err)
	}
	if d := queueDef(mustEnvQueues(t, f, node), "emails"); d.GetRouteToConsumers() || len(d.GetConsumerRegions()) != 0 {
		t.Fatalf("off: %+v", d)
	}
	// A preview has its home cell only: nothing to route to.
	if _, err := f.m.CreateQueue(ctx, "org1", "prj1", f.prev.ID, QueueInput{Name: "emails", ConsumerServiceID: new("svc_w"), Path: new("/jobs"), RouteToConsumers: &yes}, "usr_1"); err != nil {
		t.Fatal(err)
	}
	pv, err := f.m.EnvQueuesOn(ctx, "org1", "prj1", f.prev.ID, node)
	if err != nil || len(queueDef(pv, "emails").GetConsumerRegions()) != 0 {
		t.Fatalf("preview: %+v %v", pv, err)
	}
}

// Another organization's cells, consumers and queues never take part: asking for this
// environment as another org finds nothing, and the other org's own entry has its own cells.
func TestConsumerRoutingIsPerOrganization(t *testing.T) {
	ctx := context.Background()
	f := regionalFixture(t)
	f.consumerService(t, "svc_w")
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "queues", true, "", "usr_1"); err != nil {
		t.Fatal(err)
	}
	f.regional(t, "nrt", "sgp")
	f.liveCell(t, "sgp", "nodeB", "100.64.0.5:31000")
	if _, err := f.m.CreateQueue(ctx, "org1", "prj1", f.prod.ID, QueueInput{Name: "emails", ConsumerServiceID: new("svc_w"), Path: new("/jobs"), RouteToConsumers: new(true)}, "usr_1"); err != nil {
		t.Fatal(err)
	}
	// A consumer of org2 on a node in sgp, with the same service id, is not org1's.
	svc := &core.Service{ID: "svc_w", ProjectID: "prj2", Slug: "w", Name: "w", Port: 8080}
	svc.Defaults()
	if err := f.st.Org("org2").CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	if err := f.st.Org("org2").CreateInstance(ctx, &core.Instance{ID: "i_other", ServiceID: "svc_w", EnvironmentID: f.other.ID, NodeID: "nodeC", State: core.InstanceHealthy, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	eq, err := f.m.EnvQueuesOn(ctx, "org1", "prj1", f.prod.ID, nodeIn("x", "nrt"))
	if err != nil || len(queueDef(eq, "emails").GetConsumerRegions()) != 0 {
		t.Fatalf("org2's instance counted for org1: %+v %v", eq.GetQueues(), err)
	}
	if _, err := f.m.EnvQueuesOn(ctx, "org2", "prj1", f.prod.ID, nodeIn("x", "nrt")); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("org1's environment as org2: %v", err)
	}
	if _, err := f.m.EnvQueuesOn(ctx, "org1", "prj2", f.other.ID, nodeIn("x", "nrt")); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("org2's environment as org1: %v", err)
	}
	if _, _, err := f.m.UpdateQueue(ctx, "org2", "prj1", f.prod.ID, "emails", QueueInput{RouteToConsumers: new(false)}); err == nil {
		t.Fatal("org2 changed org1's queue")
	}
}

func mustEnvQueues(t *testing.T, f *fixture, n config.Node) *agentpb.EnvQueues {
	t.Helper()
	eq, err := f.m.EnvQueuesOn(context.Background(), "org1", "prj1", f.prod.ID, n)
	if err != nil || eq == nil {
		t.Fatal(eq, err)
	}
	return eq
}
