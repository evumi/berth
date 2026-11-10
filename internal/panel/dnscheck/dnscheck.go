// Package dnscheck is the one place that relates a hostname's DNS to the platform: which
// ingress nodes its answers point to, and how those nodes relate to where the service behind
// the hostname runs.
//
// Every ingress node reaches every backend over the mesh, so DNS that points to any ingress
// works. It is not always what the operator wants: a service limited to one region (or moved
// to another node) whose hostname still points to an ingress elsewhere is served across
// regions on every request. The checks that show DNS to an operator (the ingress upgrade, the
// domain DNS targets, a change of deployment regions, a service's move to another node) ask
// here, so they agree on what "points to" and "runs near" mean.
package dnscheck

import (
	"net/netip"
	"slices"
	"sort"
	"strings"

	"github.com/evumi/berth/internal/core"
)

// States of a hostname's answer against one expected address (Classify).
const (
	StateMissing      = "missing"          // no answer, or the lookup failed
	StatePointsToNode = "points_to_node"   // an answer is the expected address
	StateProxy        = "cloudflare_proxy" // every answer is a recognized proxy's address
	StateOtherTarget  = "other_target"     // answers, none of them the expected address
)

// Match is a hostname's answers split against the addresses it may have.
type Match struct {
	// Known are the answers among the expected addresses, Unknown the others, both in answer
	// order, unmapped and without duplicates.
	Known, Unknown []netip.Addr
	// Proxy: there are unknown answers and every one is a recognized proxy's address.
	Proxy bool
}

// Compare splits answers by whether they are among the expected addresses. It is the one
// comparison every DNS check uses (the ingress upgrade, a custom domain before its
// certificate, the panel and storage domains, a database's external hostname); what a check
// makes of the split (a probe, a warning, a refusal) is its own business.
func Compare(answers, expected []netip.Addr, isProxy func(netip.Addr) bool) Match {
	want := map[netip.Addr]bool{}
	for _, ip := range expected {
		want[norm(ip)] = true
	}
	m := Match{Known: []netip.Addr{}, Unknown: []netip.Addr{}}
	seen := map[netip.Addr]bool{}
	for _, ip := range answers {
		ip = norm(ip)
		if !ip.IsValid() || seen[ip] {
			continue
		}
		seen[ip] = true
		if want[ip] {
			m.Known = append(m.Known, ip)
		} else {
			m.Unknown = append(m.Unknown, ip)
		}
	}
	m.Proxy = isProxy != nil && len(m.Unknown) > 0
	for _, ip := range m.Unknown {
		m.Proxy = m.Proxy && isProxy(ip)
	}
	return m
}

func norm(ip netip.Addr) netip.Addr { return ip.Unmap().WithZone("") }

// Classify compares a hostname's answers with the one address it is expected to have. It
// returns the state and the answers as strings (unmapped, in answer order).
func Classify(answers []netip.Addr, expected string, isProxy func(netip.Addr) bool) (string, []string) {
	out := make([]string, 0, len(answers))
	for _, ip := range answers {
		out = append(out, ip.Unmap().String())
	}
	var want []netip.Addr
	if ip, err := netip.ParseAddr(expected); err == nil {
		want = []netip.Addr{ip}
	}
	m := Compare(answers, want, isProxy)
	switch {
	case len(m.Known) > 0:
		return StatePointsToNode, out
	case m.Proxy:
		return StateProxy, out
	case len(answers) > 0:
		return StateOtherTarget, out
	}
	return StateMissing, out
}

// Strings are the addresses as text: unmapped, sorted, without duplicates.
func Strings(addrs []netip.Addr) []string {
	out := make([]string, 0, len(addrs))
	for _, ip := range addrs {
		if s := ip.Unmap().String(); ip.IsValid() && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// NodeHosts are the public addresses a node is known by, as configured: the admin's override
// (an IP or a DNS name) and the IP its agent detected.
func NodeHosts(n core.Node) []string { return []string{n.PublicAddress, n.PublicIP} }

// Resolve turns configured hosts into addresses: an IP literal is itself, a name is what
// lookup answers (nil: names are skipped). Unmapped, without duplicates, in host order;
// invalid and unspecified addresses are dropped.
func Resolve(hosts []string, lookup func(host string) []netip.Addr) []netip.Addr {
	out := []netip.Addr{}
	for _, h := range hosts {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		var ips []netip.Addr
		if ip, err := netip.ParseAddr(h); err == nil {
			ips = []netip.Addr{ip}
		} else if lookup != nil {
			ips = lookup(h)
		}
		for _, ip := range ips {
			if ip = norm(ip); ip.IsValid() && !ip.IsUnspecified() && !slices.Contains(out, ip) {
				out = append(out, ip)
			}
		}
	}
	return out
}

// Ingress is an ingress node as DNS sees it: its public addresses.
type Ingress struct {
	NodeID    string   `json:"node_id"`
	Name      string   `json:"name"`
	Region    string   `json:"region"`
	Addresses []string `json:"addresses"`
}

// Ingresses lists the ingress nodes with the literal public addresses a DNS record can hold:
// the configured public address when it is an IP, and the detected public IP. A node in any
// state is listed (an offline ingress is still in DNS and comes back). A public address that
// is a DNS name is not resolved here: a hostname that points to such a node is not judged.
func Ingresses(nodes []core.Node) []Ingress {
	out := []Ingress{}
	for _, n := range nodes {
		if !n.Ingress {
			continue
		}
		ing := Ingress{NodeID: n.ID, Name: n.Name, Region: n.Region, Addresses: []string{}}
		if ing.Name == "" {
			ing.Name = n.ID
		}
		for _, ip := range Resolve(NodeHosts(n), nil) {
			ing.Addresses = append(ing.Addresses, ip.String())
		}
		out = append(out, ing)
	}
	return out
}

// Placement is where a service runs in one environment: the nodes with a serving instance and
// their regions. The zero value means "not running, or not known": nothing is judged then.
type Placement struct {
	Nodes   []string `json:"nodes"`
	Regions []string `json:"regions"`
}

// Known reports whether the service runs, or is to run, anywhere.
func (p Placement) Known() bool { return len(p.Nodes) > 0 || len(p.Regions) > 0 }

// PlacementOf is where the instances serve: starting and healthy ones (a draining instance is
// on its way out). Nodes without a region contribute no region.
func PlacementOf(instances []core.Instance, nodes []core.Node) Placement {
	region := map[string]string{}
	for _, n := range nodes {
		region[n.ID] = n.Region
	}
	p := Placement{Nodes: []string{}, Regions: []string{}}
	for _, i := range instances {
		if i.State != core.InstanceHealthy && i.State != core.InstanceStarting {
			continue
		}
		if !slices.Contains(p.Nodes, i.NodeID) {
			p.Nodes = append(p.Nodes, i.NodeID)
		}
		if r := region[i.NodeID]; r != "" && !slices.Contains(p.Regions, r) {
			p.Regions = append(p.Regions, r)
		}
	}
	sort.Strings(p.Nodes)
	sort.Strings(p.Regions)
	return p
}

// On is a placement on one node (where a service is about to move).
func On(n core.Node) Placement {
	p := Placement{Nodes: []string{n.ID}, Regions: []string{}}
	if n.Region != "" {
		p.Regions = []string{n.Region}
	}
	return p
}

// How an ingress node relates to where a service runs.
const (
	RelationLocal  = "local"  // the service runs on the ingress node itself
	RelationRegion = "region" // the service runs in the ingress node's region
	RelationRemote = "remote" // the service runs only elsewhere: every request crosses regions
)

// Relation is how the ingress relates to the placement, "" when that cannot be told: the
// placement is not known, or regions are not in use on either side (a region is optional on a
// node; without one nothing says the node is far).
func Relation(ing Ingress, p Placement) string {
	switch {
	case !p.Known():
		return ""
	case slices.Contains(p.Nodes, ing.NodeID):
		return RelationLocal
	case ing.Region == "" || len(p.Regions) == 0:
		return ""
	case slices.Contains(p.Regions, ing.Region):
		return RelationRegion
	}
	return RelationRemote
}

// Advice is Relation as shown to an operator: "remote" only when one of the ingress nodes is
// near the service. With nothing nearer to point to, a far ingress is as good as any and is
// not marked.
func Advice(ing Ingress, all []Ingress, p Placement) string {
	r := Relation(ing, p)
	if r != RelationRemote {
		return r
	}
	for _, x := range all {
		if rel := Relation(x, p); rel == RelationLocal || rel == RelationRegion {
			return RelationRemote
		}
	}
	return ""
}

// Assessment is what a hostname's DNS means for a service's placement.
type Assessment struct {
	// PointsTo are the ingress nodes among the answers, Unknown the answers that are no ingress
	// node's address (a proxy, a load balancer, something else): they are not judged.
	PointsTo []Ingress `json:"points_to"`
	Unknown  []string  `json:"unknown"`
	// CrossRegion: the hostname points to ingress nodes and none of them is where, or in the
	// region where, the service runs. It works (over the mesh) and costs a region crossing on
	// every request.
	CrossRegion bool `json:"cross_region"`
	// Recommended are the ingress nodes to point the hostname to, nearest first: the nodes
	// that run the service, then those in its regions. Empty when no ingress is near (the
	// current DNS is then as good as any) or the placement is not known.
	Recommended []Ingress `json:"recommended"`
}

// Assess relates a hostname's answers to the ingress nodes and to where its service runs.
func Assess(answers []string, ingresses []Ingress, p Placement) Assessment {
	a := Assessment{PointsTo: []Ingress{}, Unknown: []string{}, Recommended: []Ingress{}}
	near := false
	for _, addr := range answers {
		if ip, err := netip.ParseAddr(addr); err == nil {
			addr = ip.Unmap().String()
		}
		// An address may be several ingress nodes' (one load balancer in front of them): it
		// points to all of them, and is near when any of them is.
		found := false
		for _, ing := range ingresses {
			if !slices.Contains(ing.Addresses, addr) {
				continue
			}
			found = true
			if !slices.ContainsFunc(a.PointsTo, func(x Ingress) bool { return x.NodeID == ing.NodeID }) {
				a.PointsTo = append(a.PointsTo, ing)
			}
			// Not remote: near, or not to be told (no regions in use): no finding either way.
			if Relation(ing, p) != RelationRemote {
				near = true
			}
		}
		if !found && !slices.Contains(a.Unknown, addr) {
			a.Unknown = append(a.Unknown, addr)
		}
	}
	for _, rel := range []string{RelationLocal, RelationRegion} {
		for _, ing := range ingresses {
			if Relation(ing, p) == rel {
				a.Recommended = append(a.Recommended, ing)
			}
		}
	}
	// With nothing near to point to instead, a crossing is not a finding the operator can act on.
	a.CrossRegion = p.Known() && len(a.PointsTo) > 0 && !near && len(a.Recommended) > 0
	return a
}

// Answers are the A/AAAA values of a domain's last DNS check.
func Answers(d core.Domain) []string {
	if d.DNS == nil {
		return nil
	}
	out := []string{}
	for _, r := range d.DNS.Found {
		if r.Type == "A" || r.Type == "AAAA" {
			out = append(out, r.Value)
		}
	}
	return out
}
