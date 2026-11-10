package dnscheck

import (
	"net/netip"
	"slices"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func ips(ss ...string) []netip.Addr {
	out := []netip.Addr{}
	for _, s := range ss {
		out = append(out, netip.MustParseAddr(s))
	}
	return out
}

func TestClassify(t *testing.T) {
	proxy := func(ip netip.Addr) bool { return ip.String() == "104.16.0.1" }
	for name, tc := range map[string]struct {
		answers []netip.Addr
		want    string
	}{
		"no answer":             {nil, StateMissing},
		"the node":              {ips("203.0.113.5"), StatePointsToNode},
		"the node among others": {ips("198.51.100.9", "203.0.113.5"), StatePointsToNode},
		"mapped v4":             {ips("::ffff:203.0.113.5"), StatePointsToNode},
		"proxy only":            {ips("104.16.0.1"), StateProxy},
		"proxy and another":     {ips("104.16.0.1", "198.51.100.9"), StateOtherTarget},
		"elsewhere":             {ips("198.51.100.9"), StateOtherTarget},
	} {
		if got, addrs := Classify(tc.answers, "203.0.113.5", proxy); got != tc.want || len(addrs) != len(tc.answers) {
			t.Errorf("%s: %s %v, want %s", name, got, addrs, tc.want)
		}
	}
	if got, _ := Classify(ips("104.16.0.1"), "203.0.113.5", nil); got != StateOtherTarget {
		t.Errorf("without a proxy list nothing is a proxy: %s", got)
	}
}

var nodes = []core.Node{
	{ID: "us1", Name: "us-1", Region: "us", Ingress: true, PublicIP: "203.0.113.1"},
	{ID: "us2", Name: "us-2", Region: "us", Worker: true},
	{ID: "hk1", Name: "hk-1", Region: "hk", Ingress: true, PublicAddress: "203.0.113.2", PublicIP: "203.0.113.2"},
	{ID: "sg1", Name: "sg-1", Ingress: true, PublicAddress: "sg.example.net", PublicIP: "::ffff:203.0.113.3"},
}

func inst(node string, state core.InstanceState) core.Instance {
	return core.Instance{NodeID: node, State: state}
}

func TestIngressesAndPlacement(t *testing.T) {
	ing := Ingresses(nodes)
	if len(ing) != 3 || ing[0].NodeID != "us1" || !slices.Equal(ing[1].Addresses, []string{"203.0.113.2"}) || !slices.Equal(ing[2].Addresses, []string{"203.0.113.3"}) {
		t.Fatalf("%+v", ing)
	}
	p := PlacementOf([]core.Instance{inst("us2", core.InstanceHealthy), inst("us2", core.InstanceStarting), inst("hk1", core.InstanceDraining), inst("sg1", core.InstanceStopped)}, nodes)
	if !slices.Equal(p.Nodes, []string{"us2"}) || !slices.Equal(p.Regions, []string{"us"}) || !p.Known() {
		t.Fatalf("%+v", p)
	}
	if (Placement{}).Known() || PlacementOf(nil, nodes).Known() {
		t.Fatal("a service that runs nowhere has a known placement")
	}
	for id, want := range map[string]string{"us1": RelationRegion, "hk1": RelationRemote, "sg1": ""} {
		i := slices.IndexFunc(ing, func(x Ingress) bool { return x.NodeID == id })
		if got := Relation(ing[i], p); got != want {
			t.Errorf("%s: %s, want %s", id, got, want)
		}
		if Relation(ing[i], Placement{}) != "" {
			t.Errorf("%s: a relation to an unknown placement", id)
		}
	}
	// A region is optional. Without one on either side nothing says a node is far: it is the
	// service's own node, or not to be told.
	if Relation(ing[2], On(nodes[3])) != RelationLocal || Relation(ing[2], Placement{Nodes: []string{"x"}}) != "" || Relation(ing[1], Placement{Nodes: []string{"x"}}) != "" {
		t.Fatal("regionless node")
	}
	// Shown to an operator, "remote" needs a nearer ingress to point to: hk is far from a
	// service in us (us-1 is near), and unmarked for a service where no ingress is.
	if Advice(ing[1], ing, p) != RelationRemote || Advice(ing[0], ing, p) != RelationRegion {
		t.Fatal("advice with a nearer ingress")
	}
	eu := Placement{Nodes: []string{"eu9"}, Regions: []string{"eu"}}
	if Relation(ing[1], eu) != RelationRemote || Advice(ing[1], ing, eu) != "" {
		t.Fatal("advice without a nearer ingress")
	}
}

func TestAssess(t *testing.T) {
	ing := Ingresses(nodes)
	us := PlacementOf([]core.Instance{inst("us2", core.InstanceHealthy)}, nodes)
	names := func(xs []Ingress) []string {
		out := []string{}
		for _, x := range xs {
			out = append(out, x.Name)
		}
		return out
	}
	// Runs in us, DNS points to the hk ingress: a crossing, with the us ingress to point to.
	a := Assess([]string{"203.0.113.2"}, ing, us)
	if !a.CrossRegion || !slices.Equal(names(a.PointsTo), []string{"hk-1"}) || !slices.Equal(names(a.Recommended), []string{"us-1"}) {
		t.Fatalf("%+v", a)
	}
	// Points to the us ingress, or to both: no finding.
	for _, answers := range [][]string{{"203.0.113.1"}, {"203.0.113.2", "203.0.113.1"}, {"::ffff:203.0.113.1"}} {
		if a := Assess(answers, ing, us); a.CrossRegion {
			t.Errorf("%v: %+v", answers, a)
		}
	}
	// The service runs on an ingress node itself: that node first, then its region.
	onUS1 := PlacementOf([]core.Instance{inst("us1", core.InstanceHealthy), inst("hk1", core.InstanceHealthy)}, nodes)
	if a := Assess([]string{"203.0.113.3"}, ing, onUS1); a.CrossRegion || !slices.Equal(names(a.Recommended), []string{"us-1", "hk-1"}) {
		t.Fatalf("an ingress without a region is not far: %+v", a)
	}
	// A cluster that does not use regions: never a crossing, wherever DNS points.
	bare := []core.Node{{ID: "a", Name: "a", Ingress: true, PublicIP: "203.0.113.11"}, {ID: "b", Name: "b", Ingress: true, PublicIP: "203.0.113.12"}, {ID: "w", Name: "w", Worker: true}}
	for _, on := range []string{"a", "w"} {
		if a := Assess([]string{"203.0.113.12"}, Ingresses(bare), PlacementOf([]core.Instance{inst(on, core.InstanceHealthy)}, bare)); a.CrossRegion {
			t.Fatalf("no regions, service on %s: %+v", on, a)
		}
	}
	// One address in front of two ingress nodes (a load balancer): it points to both, and is
	// near when either is.
	lb := []core.Node{{ID: "far", Name: "far", Region: "us", Ingress: true, PublicAddress: "203.0.113.9"}, {ID: "near", Name: "near", Region: "eu", Ingress: true, PublicAddress: "203.0.113.9"},
		{ID: "eu2", Name: "eu-2", Region: "eu", Ingress: true, PublicIP: "203.0.113.8"}}
	if a := Assess([]string{"203.0.113.9"}, Ingresses(lb), On(lb[1])); a.CrossRegion || len(a.PointsTo) != 2 {
		t.Fatalf("shared address: %+v", a)
	}
	// A proxy or anything else in front: not judged, listed as unknown.
	if a := Assess([]string{"104.16.0.1"}, ing, us); a.CrossRegion || len(a.PointsTo) != 0 || !slices.Equal(a.Unknown, []string{"104.16.0.1"}) {
		t.Fatalf("%+v", a)
	}
	// Not running, or no DNS answer: nothing to say.
	if a := Assess([]string{"203.0.113.2"}, ing, Placement{}); a.CrossRegion || len(a.Recommended) != 0 {
		t.Fatalf("%+v", a)
	}
	if a := Assess(nil, ing, us); a.CrossRegion {
		t.Fatalf("%+v", a)
	}
	// No ingress near the service at all: the current DNS is as good as any, so no finding.
	far := PlacementOf([]core.Instance{inst("x9", core.InstanceHealthy)}, append(slices.Clone(nodes), core.Node{ID: "x9", Region: "eu"}))
	if a := Assess([]string{"203.0.113.2"}, ing, far); a.CrossRegion || len(a.Recommended) != 0 {
		t.Fatalf("%+v", a)
	}
}

func TestAnswers(t *testing.T) {
	d := core.Domain{DNS: &core.DomainDNS{Found: []core.DomainDNSRecord{{Type: "CNAME", Value: "t.example"}, {Type: "A", Value: "203.0.113.2"}, {Type: "AAAA", Value: "2001:db8::1"}}}}
	if got := Answers(d); !slices.Equal(got, []string{"203.0.113.2", "2001:db8::1"}) {
		t.Fatal(got)
	}
	if Answers(core.Domain{}) != nil {
		t.Fatal("no check, no answers")
	}
}

// The comparison every DNS check shares: answers split by the expected addresses, normalized
// (IPv4-mapped, zones, duplicates), with the proxy verdict over the unknown ones only.
func TestCompareAndResolve(t *testing.T) {
	ip := netip.MustParseAddr
	cf := func(a netip.Addr) bool { return a.String() == "104.16.0.1" || a.String() == "104.16.0.2" }
	m := Compare([]netip.Addr{ip("::ffff:203.0.113.1"), ip("203.0.113.1"), ip("104.16.0.1")}, []netip.Addr{ip("203.0.113.1")}, cf)
	if len(m.Known) != 1 || m.Known[0] != ip("203.0.113.1") || len(m.Unknown) != 1 || !m.Proxy {
		t.Fatalf("%+v", m)
	}
	// One unknown answer that is no proxy: not a proxy. No unknown answer, or no recognizer: not a proxy.
	if Compare([]netip.Addr{ip("104.16.0.1"), ip("198.51.100.9")}, nil, cf).Proxy ||
		Compare([]netip.Addr{ip("203.0.113.1")}, []netip.Addr{ip("203.0.113.1")}, cf).Proxy ||
		Compare([]netip.Addr{ip("104.16.0.1")}, nil, nil).Proxy {
		t.Fatal("proxy verdict")
	}
	if m := Compare(nil, []netip.Addr{ip("203.0.113.1")}, cf); m.Known == nil || m.Unknown == nil || len(m.Known)+len(m.Unknown) != 0 {
		t.Fatalf("no answers: %+v", m)
	}
	if got := Strings([]netip.Addr{ip("203.0.113.9"), ip("::ffff:203.0.113.1"), ip("203.0.113.9")}); len(got) != 2 || got[0] != "203.0.113.1" || got[1] != "203.0.113.9" {
		t.Fatalf("strings %v", got)
	}

	// A node's addresses: the literal ones, and what a name resolves to when a lookup is given.
	n := core.Node{PublicAddress: "edge.example.net", PublicIP: "203.0.113.1"}
	if got := Resolve(NodeHosts(n), nil); len(got) != 1 || got[0] != ip("203.0.113.1") {
		t.Fatalf("literals only: %v", got)
	}
	asked := ""
	got := Resolve(NodeHosts(n), func(h string) []netip.Addr {
		asked = h
		return []netip.Addr{ip("::ffff:203.0.113.2"), ip("203.0.113.1"), ip("0.0.0.0"), {}}
	})
	if asked != "edge.example.net" || len(got) != 2 || got[0] != ip("203.0.113.2") || got[1] != ip("203.0.113.1") {
		t.Fatalf("with lookup: asked %q, got %v", asked, got)
	}
	if got := Resolve([]string{"", "  "}, nil); got == nil || len(got) != 0 {
		t.Fatalf("empty hosts: %v", got)
	}
}
