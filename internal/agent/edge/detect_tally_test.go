package edge

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

// An office behind one address: twenty people, expired sessions, missing pages, two webhooks that
// look like an attack. Measured at 111 points, and once a ban.
func TestSharedAddressIsNotBanned(t *testing.T) {
	for name, mod := range map[string]func(*core.WAFDetectionPolicy){"defaults": enforce, "a group": func(p *core.WAFDetectionPolicy) { enforce(p); p.GroupClients = 2 }} {
		f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: mod})
		d, h := f.srv.detect, f.srv.tab.Load().hosts[hostA.host].detect
		at := func(sig detSignal) {
			if sig.kind != detApp {
				if limited, _ := d.arrive(h, ip(attacker)); limited {
					return // it never got to what makes the signal
				}
			}
			if rep := d.score(h, ip(attacker), sig); rep != nil {
				d.report(h, rep, ip(attacker))
			}
		}
		route := 0
		next := func() uint64 { route++; return 1 << (route % 23) }
		for range 2 {
			at(detSignal{kind: detCRS, group: true})
		}
		for range 20 {
			at(detSignal{kind: detAuth, route: next()})
		}
		for range 11 {
			at(detSignal{kind: detNotFound, route: next()})
		}
		for range 20 {
			at(detSignal{kind: detRateLimited})
			at(detSignal{kind: detApp, units: 100, types: 1})
		}
		if banned(f, hostA.host, attacker) {
			t.Errorf("%s: banned for two look-alikes and ordinary failures", name)
		}
		for i := range 60 { // two applications whose ordinary messages a rule takes for SQL
			f.clk.Advance(5 * time.Second)
			at(detSignal{kind: detCRS, target: 1 << (i % 2)})
			d.arrive(h, ip(attacker))
			d.arrive(h, ip(attacker))
		}
		if banned(f, hostA.host, attacker) {
			t.Errorf("%s: banned for the same look-alikes again and again", name)
		}
		if limited, _ := d.arrive(h, ip(attacker)); limited {
			t.Errorf("%s: everybody is slowed down for them", name)
		}
		f.clk.Advance(time.Minute)
		at(detSignal{kind: detCRS, target: 1 << 2})
		if !banned(f, hostA.host, attacker) {
			t.Errorf("%s: somebody scans from there, and there is no ban", name)
		}
	}
}

// nodes are edges that hear of each other through a panel that passes everything on.
type nodes []*detFixture

func newNodes(t *testing.T, n int, hosts ...detHost) nodes {
	clk := newFakeClock()
	var out nodes
	for range n {
		f := &detFixture{t: t, clk: clk, srv: New(Config{Now: clk.Now, Transport: handlerTransport{apiApp}})}
		f.apply(hosts...)
		out = append(out, f)
	}
	return out
}

// exchange is a minute's upkeep and the reports after it; times: how often the panel repeats itself.
func (ns nodes) exchange(times int) (told int) {
	for i, f := range ns {
		f.srv.detect.sweep()
		r := f.srv.DetectionReport()
		if r == nil || len(r.Sightings) == 0 {
			continue
		}
		b, _ := json.Marshal(r.Sightings)
		told += len(r.Sightings)
		for j, other := range ns {
			for range times {
				if i != j {
					if err := other.srv.ApplySightings(b); err != nil {
						f.t.Fatal(err)
					}
				}
			}
		}
	}
	return told
}

func (ns nodes) anyBan(host string) bool {
	for _, f := range ns {
		if banned(f, host, attacker) {
			return true
		}
	}
	return false
}

// scan sends a little to one node after the other until one of them bans the client.
func scan(ns nodes, rounds int, talk bool, host string) bool {
	for i := range rounds {
		f := ns[i%len(ns)]
		f.send(call{host: host, client: attacker, path: "/.env"})
		f.send(call{host: host, client: attacker, path: fmt.Sprintf("/v1/plugins/p%c/x%c", 'a'+i%26, 'a'+i/26)})
		f.clk.Advance(3 * time.Minute)
		if talk {
			ns.exchange(2)
		}
		if ns.anyBan(host) {
			return true
		}
	}
	return false
}

func TestScanSpreadOverNodesAddsUp(t *testing.T) {
	a := detHost{rateHost: hostA, project: "prj_a", policy: enforce}
	const rounds = 18 // six on each of three nodes: none reaches a ban by itself
	if scan(newNodes(t, 3, a), rounds, false, hostA.host) {
		t.Fatal("the scan is not spread enough to prove anything")
	}
	if !scan(newNodes(t, 3, a), rounds, true, hostA.host) {
		t.Fatal("what three nodes saw does not add up")
	}
}

// A repeated tally counts once, and one that fails to leave is not lost or out of turn.
func TestTallyCountsOnce(t *testing.T) {
	ns := newNodes(t, 2, detHost{rateHost: hostA, project: "prj_a", policy: enforce})
	for range 3 {
		ns[0].send(call{host: hostA.host, client: attacker, path: "/.env"})
	}
	ns[0].srv.detect.sweep()
	ns[0].srv.ReturnDetectionReport(ns[0].srv.DetectionReport())
	ns[0].send(call{host: hostA.host, client: attacker, path: "/.env"})
	ns.exchange(5)
	d, h := ns[1].srv.detect, ns[1].srv.tab.Load().hosts[hostA.host].detect
	k := detKey{h.scope, ip(attacker)}
	rec := d.shard(k).records[k]
	if rec == nil {
		t.Fatal("the other node heard nothing")
	}
	if b := rec.dayAt(minuteOf(ns[1].clk.Now())); b.counts[detProbe] != 4 || b.refused != 4 || b.requests != 4 {
		t.Fatalf("%+v", b)
	}
	if n := ns.exchange(1); n != 0 {
		t.Fatalf("%d tallies without news; what was heard is passed on, or repeated", n)
	}
	if rs := ns[1].reports(); len(rs) != 0 {
		t.Fatalf("judged on hearsay alone: %+v", rs)
	}
}

// What a client does in a preview is nothing to production, and nothing to another organization.
func TestTallyStaysInItsEnvironment(t *testing.T) {
	prod := rateHost{"a.example", "org_a", "env_prod", "svc_a"}
	preview := rateHost{"pr-1.example", "org_a", "env_pr1", "svc_a"}
	ns := newNodes(t, 2, detHost{rateHost: prod, project: "prj_a", policy: enforce}, detHost{rateHost: preview, project: "prj_a", policy: enforce}, detHost{rateHost: hostB, project: "prj_b", policy: enforce})
	if !scan(ns, 20, true, preview.host) {
		t.Fatal("the preview's scan is not banned there")
	}
	for range 2 {
		for _, f := range ns {
			f.send(call{host: prod.host, client: attacker, path: "/.env"})
		}
	}
	if ns.anyBan(prod.host) || ns.anyBan(hostB.host) {
		t.Fatal("a preview's scan banned the client elsewhere")
	}
	// Claiming another environment or organization for a host changes nothing.
	d := ns[1].srv.detect
	before := d.tracked()
	for i, mod := range []func(*core.WAFSighting){func(s *core.WAFSighting) { s.EnvironmentID = preview.env }, func(s *core.WAFSighting) { s.OrgID = "org_b" }, func(s *core.WAFSighting) { s.Tally.Counts = map[string]int{core.WAFSignalApp: 5} }} {
		s := core.WAFSighting{OrgID: "org_a", ProjectID: "prj_a", EnvironmentID: prod.env, Host: prod.host, Class: core.WAFScanTally, Client: "198.51.100.4/32", At: ns[1].clk.Now(),
			Tally: &core.WAFTally{Source: "x", Seq: uint64(i) + 1, Requests: 9, Refused: 9, Counts: map[string]int{core.WAFSignalProbe: 9}}}
		mod(&s)
		b, _ := json.Marshal([]core.WAFSighting{s})
		if err := ns[1].srv.ApplySightings(b); err != nil || d.tracked() != before {
			t.Errorf("case %d: %v, %d records, were %d", i, err, d.tracked(), before)
		}
	}
}

func TestTalliesAreBounded(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a"})
	n := maxWaitingTallies + 300
	for i := range n {
		f.send(call{host: hostA.host, client: fmt.Sprintf("198.51.%d.%d", i/200, i%200+1), path: "/.env"})
	}
	told := 0
	for range 4 { // nothing is lost: it waits in the records
		f.srv.detect.sweep()
		if w := len(f.srv.detect.tallies.waiting); w > maxWaitingTallies {
			t.Fatalf("%d wait", w)
		}
		for r := f.srv.DetectionReport(); r != nil && len(r.Sightings) > 0; r = f.srv.DetectionReport() {
			for _, s := range r.Sightings {
				if s.Class == core.WAFScanTally {
					told++
				}
			}
		}
	}
	if told != n {
		t.Fatalf("%d of %d clients told", told, n)
	}
}

// wildApp answers anything under /search/, and serves no script anywhere else.
var wildApp = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, "/search/") {
		w.WriteHeader(http.StatusNotFound)
	}
})

func TestOneAnswerDoesNotHideProbes(t *testing.T) {
	f := newDetFixture(t, Config{Transport: handlerTransport{wildApp}}, detHost{rateHost: hostA, project: "prj_a"})
	probes := func(client string) int {
		f.srv.DetectionReport()
		before := f.srv.detect.signals[detProbe].Load()
		f.send(call{host: hostA.host, client: client, path: "/wp-login.php"})
		return int(f.srv.detect.signals[detProbe].Load() - before)
	}
	for range 10 {
		f.send(call{host: hostA.host, client: attacker, path: "/search/x.php"})
	}
	if probes(attacker) != 1 || probes("198.51.100.5") != 1 {
		t.Fatal("one wildcard route hides the probes of every client")
	}
}

// A site that serves scripts to its visitors is one for a day, for all of them.
func TestScriptSiteIsKnownForADay(t *testing.T) {
	site := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old.php" {
			w.WriteHeader(http.StatusNotFound)
		}
	})
	f := newDetFixture(t, Config{Transport: handlerTransport{site}}, detHost{rateHost: hostA, project: "prj_a"})
	probe := func() bool {
		before := f.srv.detect.signals[detProbe].Load()
		f.send(call{host: hostA.host, client: "198.51.100.200", path: "/old.php"})
		return f.srv.detect.signals[detProbe].Load() > before
	}
	visit := func() {
		for i, p := range []string{"/index.php", "/contact.php", "/wp-content/a.css"} {
			f.send(call{host: hostA.host, client: fmt.Sprintf("198.51.100.%d", i+1), path: p})
		}
	}
	if !probe() {
		t.Fatal("nothing is known of the site yet")
	}
	visit()
	if probe() {
		t.Fatal("a missing page of a site with scripts counts as a probe")
	}
	f.clk.Advance(13 * time.Hour)
	visit()
	f.clk.Advance(13 * time.Hour)
	if probe() {
		t.Fatal("visitors do not keep it known")
	}
	f.clk.Advance(25 * time.Hour)
	if !probe() {
		t.Fatal("it is known for good")
	}
}
