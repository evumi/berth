package alerts

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/store"
)

func (w *world) node(n core.Node) {
	w.t.Helper()
	must(w.t, w.ms.System().UpsertNode(context.Background(), &n))
}

func (w *world) drop(node string, ago, lasted time.Duration, clean bool) {
	w.t.Helper()
	d := store.NodeDisconnect{NodeID: node, LeftAt: w.clk.since(ago), Reason: "DeadlineExceeded: missed heartbeats", Clean: clean}
	if lasted > 0 {
		d.BackAt = d.LeftAt.Add(lasted)
	}
	must(w.t, w.ms.System().AddNodeDisconnect(context.Background(), d))
}

// The Seoul node's drops lasted 52 to 57 s: shorter than the two-minute offline grace, and
// often over before the next evaluation. Each one opens an incident anyway.
func TestNodeOfflineCatchesAShortDrop(t *testing.T) {
	w := newWorld(t)
	w.clk.Add(10 * time.Minute)
	w.node(core.Node{ID: "nod_kr", Name: "seoul-1", Status: core.NodeOnline, LastSeen: w.clk.Now()})
	expect(t, w.eval())
	// It left 57 s ago and has been back for one second: no round saw it away.
	w.drop("nod_kr", 57*time.Second, 56*time.Second, false)
	got := w.eval()
	expect(t, got, "node.unreachable/firing")
	if got[0].Node != "seoul-1" || got[0].Value != 56 || got[0].Window != 30*time.Second {
		t.Fatalf("event %+v", got[0])
	}
	w.clk.Add(time.Minute)
	expect(t, w.eval()) // still inside the hold: one notice, not one per round
	w.clk.Add(90 * time.Second)
	got = w.eval()
	expect(t, got, "node.unreachable/resolved")
	if got[0].Value != 56 { // the resolved notice says how long it was away
		t.Fatalf("resolved value %v", got[0].Value)
	}
}

func TestNodeOfflineWhileAway(t *testing.T) {
	w := newWorld(t)
	w.clk.Add(10 * time.Minute)
	w.node(core.Node{ID: "nod_kr", Name: "seoul-1", Status: core.NodeOffline, LastSeen: w.clk.Now()})
	w.drop("nod_kr", 0, 0, false)
	w.clk.Add(20 * time.Second)
	expect(t, w.eval()) // 20 s: under the 30 s window
	w.clk.Add(20 * time.Second)
	got := w.eval()
	expect(t, got, "node.unreachable/firing")
	if got[0].Value != 40 {
		t.Fatalf("value %v", got[0].Value)
	}
	// Back: the row closes, the incident stays for the hold, then resolves.
	w.node(core.Node{ID: "nod_kr", Name: "seoul-1", Status: core.NodeOnline, LastSeen: w.clk.Now()})
	must(t, w.ms.System().EndNodeDisconnects(context.Background(), "nod_kr", w.clk.Now()))
	expect(t, w.eval())
	w.clk.Add(recoveryHold)
	expect(t, w.eval(), "node.unreachable/resolved")
}

func TestNodeOfflineSkips(t *testing.T) {
	now := newClock().Now()
	tests := []struct {
		name string
		node core.Node
		drop bool
	}{
		{"a drop shorter than the window", core.Node{Status: core.NodeOnline, LastSeen: now}, false},
		{"taken out of service", core.Node{Status: core.NodeOffline, LastSeen: now, OfflineState: core.NodeOfflineDone}, true},
		{"ephemeral runner", core.Node{Status: core.NodeOffline, LastSeen: now, Ephemeral: true}, true},
		{"never connected", core.Node{Status: core.NodePending}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.clk.Add(10 * time.Minute)
			tc.node.ID, tc.node.Name = "nod_x", "x"
			w.node(tc.node)
			if tc.drop {
				w.drop("nod_x", 5*time.Minute, 0, false)
			} else {
				w.drop("nod_x", 40*time.Second, 20*time.Second, false)
			}
			expect(t, w.eval())
		})
	}
}

// After a panel restart every node is offline until it reconnects, with no stored drop: that
// is the panel's absence, not the node's.
func TestNodeOfflineAfterPanelRestart(t *testing.T) {
	w := newWorld(t)
	w.node(core.Node{ID: "nod_kr", Name: "seoul-1", Status: core.NodeOffline, LastSeen: w.clk.since(10 * time.Minute)})
	w.m = w.manager() // started now
	w.clk.Add(20 * time.Second)
	expect(t, w.eval())
	w.clk.Add(20 * time.Second) // it never came back
	expect(t, w.eval(), "node.unreachable/firing")
}

// A panel that stops cleanly ends every stream and records it. If it then takes a while to
// come back, every node has a stored drop longer than the window: the panel's, not theirs.
func TestNodeOfflineIgnoresDropsAcrossAPanelRestart(t *testing.T) {
	w := newWorld(t)
	w.clk.Add(10 * time.Minute)
	stopped := w.clk.Now()
	w.node(core.Node{ID: "nod_kr", Name: "seoul-1", Status: core.NodeOffline, LastSeen: stopped})
	must(t, w.ms.System().AddNodeDisconnect(context.Background(), store.NodeDisconnect{NodeID: "nod_kr", LeftAt: stopped, Reason: "Canceled: connection replaced or closed", Clean: true}))
	w.clk.Add(35 * time.Second)
	w.m = w.manager() // the panel is back after 35 s
	w.clk.Add(5 * time.Second)
	expect(t, w.eval()) // the node has not reconnected yet: 5 s of this process, not 40
	w.node(core.Node{ID: "nod_kr", Name: "seoul-1", Status: core.NodeOnline, LastSeen: w.clk.Now()})
	must(t, w.ms.System().EndNodeDisconnects(context.Background(), "nod_kr", w.clk.Now()))
	w.clk.Add(30 * time.Second)
	expect(t, w.eval()) // back after 40 s in all: a drop that began before this process
	// A node that really stays away after the restart is still reported.
	w.node(core.Node{ID: "nod_sg", Name: "sg-1", Status: core.NodeOffline, LastSeen: stopped})
	must(t, w.ms.System().AddNodeDisconnect(context.Background(), store.NodeDisconnect{NodeID: "nod_sg", LeftAt: stopped, Clean: true}))
	w.clk.Add(30 * time.Second)
	got := w.eval()
	expect(t, got, "node.unreachable/firing")
	if got[0].Node != "sg-1" {
		t.Fatalf("event %+v", got[0])
	}
}

// A link drops; the agent's fallback stream gets through the TLS handshake and the Hello, so
// the panel counts the node back, and the kernel aborts that stream ten seconds later because
// nothing reaches the agent. Then the mesh path returns. One 44 s absence, stored as 4 s + 29 s.
func TestNodeOfflineAcrossABriefReturn(t *testing.T) {
	w := newWorld(t)
	w.clk.Add(10 * time.Minute)
	w.node(core.Node{ID: "nod_kr", Name: "seoul-1", Status: core.NodeOnline, LastSeen: w.clk.Now()})
	expect(t, w.eval())
	w.drop("nod_kr", 45*time.Second, 4*time.Second, false)
	w.drop("nod_kr", 30*time.Second, 29*time.Second, false)
	got := w.eval()
	expect(t, got, "node.unreachable/firing")
	if got[0].Value != 44 {
		t.Fatalf("value %v, want 44", got[0].Value)
	}
}

// While the second drop is still on, the absence is counted from the first one.
func TestNodeOfflineWhileAwayAfterABriefReturn(t *testing.T) {
	w := newWorld(t)
	w.clk.Add(10 * time.Minute)
	w.node(core.Node{ID: "nod_kr", Name: "seoul-1", Status: core.NodeOffline, LastSeen: w.clk.Now()})
	w.drop("nod_kr", 35*time.Second, 4*time.Second, false)
	w.drop("nod_kr", 20*time.Second, 0, false)
	got := w.eval()
	expect(t, got, "node.unreachable/firing")
	if got[0].Value != 35 {
		t.Fatalf("value %v, want 35", got[0].Value)
	}
}

func TestAbsencesJoinOnlyBriefReturnsBeforeADrop(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	row := func(left, back time.Duration, clean bool) store.NodeDisconnect {
		d := store.NodeDisconnect{NodeID: "n", LeftAt: t0.Add(left), Clean: clean}
		if back > 0 {
			d.BackAt = t0.Add(back)
		}
		return d
	}
	s := time.Second
	for _, tc := range []struct {
		name string
		rows []store.NodeDisconnect
		want [][2]time.Duration // left, back (0: still away)
	}{
		{"brief return, then a drop", []store.NodeDisconnect{row(0, 4*s, false), row(15*s, 44*s, false)}, [][2]time.Duration{{0, 44 * s}}},
		{"rows out of order", []store.NodeDisconnect{row(15*s, 44*s, false), row(0, 4*s, false)}, [][2]time.Duration{{0, 44 * s}}},
		{"still away after a brief return", []store.NodeDisconnect{row(0, 4*s, false), row(15*s, 0, false)}, [][2]time.Duration{{0, 0}}},
		{"back for a minute", []store.NodeDisconnect{row(0, 4*s, false), row(64*s, 90*s, false)}, [][2]time.Duration{{0, 4 * s}, {64 * s, 90 * s}}},
		{"an orderly restart after a brief return", []store.NodeDisconnect{row(0, 4*s, false), row(15*s, 20*s, true)}, [][2]time.Duration{{0, 4 * s}, {15 * s, 20 * s}}},
		{"three in a row", []store.NodeDisconnect{row(0, 5*s, false), row(20*s, 30*s, false), row(50*s, 55*s, false)}, [][2]time.Duration{{0, 55 * s}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := absences(tc.rows)
			if len(got) != len(tc.want) {
				t.Fatalf("got %d periods %+v, want %d", len(got), got, len(tc.want))
			}
			for i, g := range got {
				wantBack := time.Time{}
				if tc.want[i][1] > 0 {
					wantBack = t0.Add(tc.want[i][1])
				}
				if !g.LeftAt.Equal(t0.Add(tc.want[i][0])) || !g.BackAt.Equal(wantBack) {
					t.Fatalf("period %d %v..%v, want %v..%v", i, g.LeftAt, g.BackAt, t0.Add(tc.want[i][0]), wantBack)
				}
			}
		})
	}
}

func TestNodeFlapping(t *testing.T) {
	w := newWorld(t)
	w.clk.Add(48 * time.Hour)
	w.node(core.Node{ID: "nod_kr", Name: "seoul-1", Status: core.NodeOnline, LastSeen: w.clk.Now()})
	w.setRule(KindNodeOffline, func(r *store.AlertRule) { r.Enabled = false })
	w.drop("nod_kr", 30*time.Hour, 55*time.Second, false) // outside the 24 h window
	w.drop("nod_kr", 20*time.Hour, 52*time.Second, false)
	w.drop("nod_kr", 9*time.Hour, 57*time.Second, false)
	w.drop("nod_kr", 3*time.Hour, 5*time.Second, true) // an agent update: not a link drop
	expect(t, w.eval())
	w.drop("nod_kr", 10*time.Minute, 54*time.Second, false)
	got := w.eval()
	expect(t, got, "node.flapping/firing")
	if got[0].Node != "seoul-1" || got[0].Count != 3 || got[0].Threshold != 3 || got[0].Window != 24*time.Hour {
		t.Fatalf("event %+v", got[0])
	}
	w.clk.Add(11 * time.Hour) // the oldest counted drop leaves the window
	expect(t, w.eval(), "node.flapping/resolved")
}

func TestNodeLinkRulesOnlyForPlatformOrg(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.eval()
	for _, kind := range []string{KindNodeOffline, KindNodeFlapping} {
		rules, err := w.m.Rules(ctx, w.other)
		must(t, err)
		for _, r := range rules {
			if r.Kind == kind {
				t.Fatalf("tenant org has %s", kind)
			}
		}
		if r := w.rule(kind); !r.Enabled || !r.Builtin {
			t.Fatalf("platform default %+v", r)
		}
	}
}

// The ingress in another region lost the mesh link to the service's node: the container is
// healthy where it runs, and visitors through that ingress get the 503 page.
func TestEdgeNoBackend(t *testing.T) {
	w := newWorld(t)
	w.clk.Add(10 * time.Minute)
	out := func(since, lasted time.Duration, responses int64) EdgeOutage {
		o := EdgeOutage{NodeID: "nod_us", NodeName: "us-west-1", ServiceID: w.service, EnvironmentID: w.prod,
			Host: "evumi.example.com", Since: w.clk.since(since), Responses: responses}
		if lasted > 0 {
			o.Until = o.Since.Add(lasted)
		}
		return o
	}
	expect(t, w.eval())
	w.clk.Add(30 * time.Second)
	w.edge = []EdgeOutage{out(20*time.Second, 0, 3)}
	expect(t, w.eval()) // 20 s: under the 30 s window
	w.clk.Add(20 * time.Second)
	w.edge = []EdgeOutage{out(40*time.Second, 0, 24)}
	got := w.eval()
	expect(t, got, "service.edge_no_backend/firing")
	if e := got[0]; e.Node != "us-west-1" || e.Hostname != "evumi.example.com" || e.Count != 24 || e.Value != 40 || e.Service != "web" {
		t.Fatalf("event %+v", e)
	}
	// Reachable again: held, then resolved.
	w.clk.Add(30 * time.Second)
	w.edge = []EdgeOutage{out(70*time.Second, 50*time.Second, 31)}
	expect(t, w.eval())
	for range 3 { // the evaluator looks every half minute; the hold is two
		w.clk.Add(30 * time.Second)
		expect(t, w.eval())
	}
	w.clk.Add(30 * time.Second)
	w.edge = []EdgeOutage{out(70*time.Second+recoveryHold, 50*time.Second, 31)}
	got = w.eval()
	expect(t, got, "service.edge_no_backend/resolved")
	if e := got[0]; e.Node != "us-west-1" || e.Hostname != "evumi.example.com" || e.Value != 50 || e.Count != 31 {
		t.Fatalf("resolved event %+v", e)
	}
	// The agent has forgotten the outage by the time it resolves: the length is kept.
	w.clk.Add(40 * time.Second)
	w.edge = []EdgeOutage{out(40*time.Second, 0, 1)}
	expect(t, w.eval(), "service.edge_no_backend/firing")
	w.edge = nil
	got = w.eval()
	expect(t, got, "service.edge_no_backend/resolved")
	if got[0].Value != 40 {
		t.Fatalf("resolved value %v", got[0].Value)
	}
}

// Which ingress nodes it was, the hostname and why are kept with the incident: the notice says
// so once and is gone, and the question a day later is which link it was. Nodes add up over
// the incident's life, so one that recovered first is still listed.
func TestEdgeNoBackendIncidentKeepsTheIngressNodes(t *testing.T) {
	w := newWorld(t)
	w.clk.Add(10 * time.Minute)
	expect(t, w.eval())
	w.clk.Add(time.Minute)
	out := func(node, name, reason string, lasted time.Duration, responses int64) EdgeOutage {
		o := EdgeOutage{NodeID: node, NodeName: name, ServiceID: w.service, EnvironmentID: w.prod, Host: "evumi.example.com",
			Since: w.clk.since(40 * time.Second), Responses: responses, Reason: reason}
		if lasted > 0 {
			o.Until = o.Since.Add(lasted)
		}
		return o
	}
	w.edge = []EdgeOutage{out("nod_us", "us-west-1", "connect", 0, 4)}
	expect(t, w.eval(), "service.edge_no_backend/firing")
	detail := func() store.AlertIncidentDetail {
		t.Helper()
		l, err := w.m.Incidents(context.Background(), w.org, "", 10, time.Time{}, "")
		must(t, err)
		if len(l) != 1 || l[0].Kind != KindEdgeNoBackend || l[0].Detail == nil {
			t.Fatalf("incidents %+v", l)
		}
		return *l[0].Detail
	}
	if d := detail(); len(d.IngressNodes) != 1 || d.IngressNodes[0] != (store.AlertIncidentNode{ID: "nod_us", Name: "us-west-1", Responses: 4}) ||
		d.Host != "evumi.example.com" || d.Reason != "connect" || d.Responses != 4 {
		t.Fatalf("detail %+v", d)
	}
	// A second ingress loses the service too, then the first one recovers.
	w.clk.Add(30 * time.Second)
	w.edge = []EdgeOutage{
		{NodeID: "nod_us", NodeName: "us-west-1", ServiceID: w.service, EnvironmentID: w.prod, Host: "evumi.example.com",
			Since: w.clk.since(70 * time.Second), Until: w.clk.since(10 * time.Second), Responses: 9, Reason: "connect"},
		{NodeID: "nod_sg", NodeName: "sg-1", ServiceID: w.service, EnvironmentID: w.prod, Host: "evumi.example.com",
			Since: w.clk.since(35 * time.Second), Responses: 2, Reason: "connect"},
	}
	expect(t, w.eval())
	w.clk.Add(recoveryHold + time.Minute)
	w.edge = nil
	expect(t, w.eval(), "service.edge_no_backend/resolved")
	d := detail()
	if len(d.IngressNodes) != 2 || d.IngressNodes[0].ID != "nod_sg" || d.IngressNodes[1].ID != "nod_us" ||
		d.IngressNodes[0].Responses != 2 || d.IngressNodes[1].Responses != 9 || d.Responses != 11 {
		t.Fatalf("detail after both %+v", d)
	}
}

// An ingress whose outage is not what the incident is about is not in its record: one that had
// no backend while the service itself was down (a deployment swapping containers), still
// reported for ten minutes, beside the one that lost its link afterwards.
func TestEdgeNoBackendIncidentLeavesOutOtherOutages(t *testing.T) {
	w := newWorld(t)
	w.clk.Add(10 * time.Minute)
	expect(t, w.eval())
	// The service goes down and comes back; both ingress nodes were without a backend meanwhile.
	w.unhealthy[w.inst.ID] = w.clk.Now()
	w.clk.Add(time.Minute)
	expect(t, w.eval())
	w.clk.Add(time.Minute)
	delete(w.unhealthy, w.inst.ID)
	swap := func(node, name string) EdgeOutage {
		return EdgeOutage{NodeID: node, NodeName: name, ServiceID: w.service, EnvironmentID: w.prod, Host: "swap.example.com",
			Since: w.clk.since(110 * time.Second), Until: w.clk.since(20 * time.Second), Responses: 50, Reason: "status"}
	}
	w.edge = []EdgeOutage{swap("nod_us", "us-west-1"), swap("nod_sg", "sg-1")}
	expect(t, w.eval())
	// Later only one ingress loses its link.
	for range 5 { // the evaluator keeps looking every half minute
		w.clk.Add(30 * time.Second)
		expect(t, w.eval())
	}
	w.clk.Add(30 * time.Second)
	w.edge = append(w.edge, EdgeOutage{NodeID: "nod_sg", NodeName: "sg-1", ServiceID: w.service, EnvironmentID: w.prod, Host: "evumi.example.com",
		Since: w.clk.since(40 * time.Second), Responses: 3, Reason: "connect"})
	expect(t, w.eval(), "service.edge_no_backend/firing")
	l, err := w.m.Incidents(context.Background(), w.org, "", 10, time.Time{}, "")
	must(t, err)
	if len(l) != 1 || l[0].Detail == nil {
		t.Fatalf("incidents %+v", l)
	}
	if d := *l[0].Detail; len(d.IngressNodes) != 1 || d.IngressNodes[0] != (store.AlertIncidentNode{ID: "nod_sg", Name: "sg-1", Responses: 3}) ||
		d.Host != "evumi.example.com" || d.Reason != "connect" || d.Responses != 3 {
		t.Fatalf("detail %+v", d)
	}
}

// The link drops twice within ten minutes. The ingress still reports the first outage while
// the second fires: the second incident must carry its own length, hostname and 503 count,
// not the first one's.
func TestEdgeNoBackendLeavesOutAnEarlierIncidentsOutage(t *testing.T) {
	w := newWorld(t)
	w.clk.Add(10 * time.Minute)
	expect(t, w.eval())
	t0 := w.clk.Now()
	round := func(edge ...EdgeOutage) []notify.Event { // the evaluator looks every 30 s
		w.clk.Add(30 * time.Second)
		w.edge = edge
		return w.eval()
	}
	round()
	round()
	first := EdgeOutage{NodeID: "nod_us", NodeName: "us-west-1", ServiceID: w.service, EnvironmentID: w.prod,
		Host: "old.example.com", Since: t0.Add(30 * time.Second), Until: t0.Add(72 * time.Second), Responses: 7, Reason: "connect"}
	got := round(first)
	expect(t, got, "service.edge_no_backend/firing")
	if got[0].Value != 42 || got[0].Hostname != "old.example.com" || got[0].Count != 7 {
		t.Fatalf("first incident %+v", got[0])
	}
	resolved := false
	for w.clk.Now().Before(t0.Add(510 * time.Second)) {
		for _, e := range round(first) {
			resolved = resolved || e.State == "resolved"
			if e.State == "resolved" && (e.Value != 42 || e.Hostname != "old.example.com") {
				t.Fatalf("first incident resolved %+v", e)
			}
		}
	}
	if !resolved {
		t.Fatal("the first incident never resolved")
	}
	w.clk.Add(30 * time.Second)
	second := EdgeOutage{NodeID: "nod_us", NodeName: "us-west-1", ServiceID: w.service, EnvironmentID: w.prod,
		Host: "new.example.com", Since: w.clk.since(35 * time.Second), Reason: "connect"}
	w.edge = []EdgeOutage{second, first} // the first ended 468 s ago, still reported
	got = w.eval()
	expect(t, got, "service.edge_no_backend/firing")
	if got[0].Value != 35 || got[0].Hostname != "new.example.com" || got[0].Count != 0 {
		t.Fatalf("second incident %+v", got[0])
	}
	l, err := w.m.Incidents(context.Background(), w.org, "firing", 10, time.Time{}, "")
	must(t, err)
	if len(l) != 1 || l[0].Value != 35 || l[0].Detail == nil || l[0].Detail.Host != "new.example.com" || l[0].Detail.Responses != 0 {
		t.Fatalf("incidents %+v", l)
	}
	// Back again: the resolved notice still says how long the second one lasted.
	second.Until = second.Since.Add(50 * time.Second)
	for w.clk.Now().Before(second.Until.Add(recoveryHold + time.Minute)) {
		for _, e := range round(second, first) {
			if e.State == "resolved" && (e.Value != 50 || e.Hostname != "new.example.com") {
				t.Fatalf("second incident resolved %+v", e)
			}
		}
	}
}

func TestEdgeNoBackendCaughtAfterItEnded(t *testing.T) {
	w := newWorld(t)
	w.clk.Add(10 * time.Minute)
	expect(t, w.eval())
	w.clk.Add(time.Minute) // the whole outage fell between two rounds
	since := w.clk.since(55 * time.Second)
	w.edge = []EdgeOutage{{NodeID: "nod_us", ServiceID: w.service, EnvironmentID: w.prod, Host: "h", Since: since, Until: since.Add(50 * time.Second), Responses: 24}}
	got := w.eval()
	expect(t, got, "service.edge_no_backend/firing")
	if got[0].Node != "nod_us" || got[0].Value != 50 {
		t.Fatalf("event %+v", got[0])
	}
}

// The service itself went down and came back (a crash and its restart, a deployment swapping
// containers): every ingress lost its backends too, and that is not this rule's news. The
// ended outage is still inside the hold when the service is healthy again.
func TestEdgeNoBackendIgnoresTheServicesOwnOutage(t *testing.T) {
	w := newWorld(t)
	w.clk.Add(10 * time.Minute)
	expect(t, w.eval())
	start := w.clk.Now().Add(5 * time.Second)
	out := func(until time.Duration) []EdgeOutage {
		o := EdgeOutage{NodeID: "nod_us", ServiceID: w.service, EnvironmentID: w.prod, Host: "h", Since: start, Responses: 9}
		if until > 0 {
			o.Until = start.Add(until)
		}
		return []EdgeOutage{o}
	}
	edge := func() []string {
		var got []string
		for _, e := range w.eval() {
			if e.Kind == Event(KindEdgeNoBackend) {
				got = append(got, e.State)
			}
		}
		return got
	}
	w.clk.Add(30 * time.Second) // 25 s in: the panel's own check has caught up
	w.unhealthy[w.inst.ID] = w.clk.since(10 * time.Second)
	w.edge = out(0)
	if got := edge(); len(got) != 0 {
		t.Fatalf("fired while the service is down itself: %v", got)
	}
	for range 4 { // restarted after 135 s; healthy again, the ended outage inside the hold
		w.clk.Add(30 * time.Second)
		if w.clk.Now().Sub(start) > 135*time.Second {
			delete(w.unhealthy, w.inst.ID)
			w.edge = out(135 * time.Second)
		}
		if got := edge(); len(got) != 0 {
			t.Fatalf("fired for the service's own outage: %v", got)
		}
	}
	// The ingress loses the backend again while the service stays healthy: that one counts.
	w.clk.Add(30 * time.Second)
	lost := w.clk.since(40 * time.Second)
	w.edge = append(out(135*time.Second), EdgeOutage{NodeID: "nod_us", ServiceID: w.service, EnvironmentID: w.prod, Host: "h", Since: lost})
	if got := edge(); len(got) != 1 || got[0] != "firing" {
		t.Fatalf("a later outage with the service healthy: %v", got)
	}
}

// The link is down for a long time and the service is restarted in the middle. The incident
// neither resolves (the ingress still cannot reach it) nor goes quiet for good: the outage
// counts again once the service has been healthy for the window.
func TestEdgeNoBackendSurvivesARestartOfTheService(t *testing.T) {
	w := newWorld(t)
	w.clk.Add(10 * time.Minute)
	expect(t, w.eval())
	since := w.clk.Now()
	w.edge = []EdgeOutage{{NodeID: "nod_us", NodeName: "us-west-1", ServiceID: w.service, EnvironmentID: w.prod, Host: "h", Since: since}}
	w.clk.Add(40 * time.Second)
	expect(t, w.eval(), "service.edge_no_backend/firing")
	w.clk.Add(30 * time.Second)
	w.unhealthy[w.inst.ID] = w.clk.Now() // the operator restarts it
	expect(t, w.eval())
	w.clk.Add(30 * time.Second)
	delete(w.unhealthy, w.inst.ID)
	expect(t, w.eval()) // healthy again, the ingress still cut off: nothing to say yet
	w.clk.Add(30 * time.Second)
	expect(t, w.eval()) // still firing, no second notice
	open, err := w.ms.Org(w.org).OpenAlertIncidents(context.Background())
	must(t, err)
	if len(open) != 1 || open[0].Kind != KindEdgeNoBackend {
		t.Fatalf("open incidents %+v", open)
	}
	// The link comes back: resolved, with the node and the host.
	w.clk.Add(30 * time.Second)
	w.edge[0].Until = w.clk.Now()
	expect(t, w.eval())
	for range 4 {
		w.clk.Add(30 * time.Second)
		if got := w.eval(); len(got) == 1 {
			if e := got[0]; e.State != "resolved" || e.Node != "us-west-1" || e.Hostname != "h" {
				t.Fatalf("resolved event %+v", e)
			}
			return
		}
	}
	t.Fatal("never resolved")
}

// The ingress that cannot reach the service loses its own connection to the panel, as it
// would when the same link carries both. Its silence is not a recovery.
func TestEdgeNoBackendKeptWhileTheReporterIsAway(t *testing.T) {
	w := newWorld(t)
	w.clk.Add(10 * time.Minute)
	expect(t, w.eval())
	out := EdgeOutage{NodeID: "nod_us", NodeName: "us-west-1", ServiceID: w.service, EnvironmentID: w.prod, Host: "h", Since: w.clk.Now()}
	w.edge, w.reporting = []EdgeOutage{out}, map[string]bool{"nod_us": true, "nod_sg": true}
	w.clk.Add(40 * time.Second)
	expect(t, w.eval(), "service.edge_no_backend/firing")
	w.edge, w.reporting = nil, map[string]bool{"nod_sg": true}
	for range 3 {
		w.clk.Add(30 * time.Second)
		expect(t, w.eval())
	}
	// It is back and says the outage goes on: the same incident.
	w.edge, w.reporting = []EdgeOutage{out}, map[string]bool{"nod_us": true, "nod_sg": true}
	w.clk.Add(30 * time.Second)
	expect(t, w.eval())
	// Back with nothing to report (the agent restarted and the backend is reachable): resolved.
	w.edge = nil
	w.clk.Add(30 * time.Second)
	expect(t, w.eval(), "service.edge_no_backend/resolved")
}

// An outage that spans a panel restart is not explained away: the new process has seen nothing.
func TestEdgeNoBackendAcrossPanelRestart(t *testing.T) {
	w := newWorld(t)
	w.clk.Add(10 * time.Minute)
	w.edge = []EdgeOutage{{NodeID: "nod_us", ServiceID: w.service, EnvironmentID: w.prod, Host: "h", Since: w.clk.since(5 * time.Minute)}}
	w.m = w.manager()
	w.clk.Add(30 * time.Second)
	expect(t, w.eval(), "service.edge_no_backend/firing")
}

func TestEdgeNoBackendSkips(t *testing.T) {
	tests := []struct {
		name string
		prep func(w *world, o *EdgeOutage)
	}{
		{"shorter than the window", func(w *world, o *EdgeOutage) { o.Since = w.clk.since(10 * time.Second) }},
		{"ended long ago", func(w *world, o *EdgeOutage) {
			o.Since = w.clk.since(10 * time.Minute)
			o.Until = o.Since.Add(time.Minute)
		}},
		{"another service", func(_ *world, o *EdgeOutage) { o.ServiceID = "svc_other" }},
		// A restart or a stop-first deploy: the panel knows, and the other rules speak.
		{"the service is unhealthy itself", func(w *world, _ *EdgeOutage) { w.unhealthy[w.inst.ID] = w.clk.since(time.Minute) }},
		{"rule off", func(w *world, _ *EdgeOutage) {
			w.setRule(KindEdgeNoBackend, func(r *store.AlertRule) { r.Enabled = false })
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.clk.Add(10 * time.Minute)
			w.eval()
			w.clk.Add(80 * time.Second)
			o := EdgeOutage{NodeID: "nod_us", ServiceID: w.service, EnvironmentID: w.prod, Host: "h", Since: w.clk.since(time.Minute)}
			tc.prep(w, &o)
			w.edge = []EdgeOutage{o}
			for _, e := range w.eval() {
				if e.Kind == Event(KindEdgeNoBackend) {
					t.Fatalf("fired: %+v", e)
				}
			}
		})
	}
}

func TestSubMinuteWindows(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	tests := []struct {
		kind   string
		window int
		ok     bool
	}{
		{KindEdgeNoBackend, 45, true},
		{KindEdgeNoBackend, 40, false}, // not a multiple of 15
		{KindEdgeNoBackend, 0, false},
		{KindHealthCheck, 90, false}, // the other kinds stay whole minutes
		{KindHealthCheck, 120, true},
	}
	for _, tc := range tests {
		_, err := w.m.UpdateRule(ctx, w.org, w.rule(tc.kind).ID, RuleInput{WindowSeconds: &tc.window})
		var ie *InputError
		if tc.ok && err != nil || !tc.ok && (!errors.As(err, &ie) || ie.Field != "window_seconds") {
			t.Errorf("%s window %d: %v", tc.kind, tc.window, err)
		}
	}
	for _, k := range KindInfos(true) {
		if (k.Kind == KindNodeOffline || k.Kind == KindEdgeNoBackend) != (k.Window != nil && k.Window.Step == 15) {
			t.Errorf("%s window bounds %+v", k.Kind, k.Window)
		}
	}
}
