package edge

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

// highest sends n calls, one every gap, and returns the highest level each client reached.
func (f *detFixture) highest(n int, gap time.Duration, next func(i int) call) map[string]string {
	out := map[string]string{}
	for i := range n {
		c := next(i)
		f.send(c)
		for _, d := range f.reports() {
			if core.WAFLevelRank(d.Level) > core.WAFLevelRank(out[d.Client]) {
				out[d.Client] = d.Level
				f.t.Logf("%s: %s at request %d, score %d over %d min", d.Client, d.Level, i, d.Score, d.WindowMinutes)
			}
			f.srv.confirm([]string{d.ID})
		}
		f.clk.Advance(gap)
	}
	return out
}

// Two or three requests an hour: nothing within an hour says anything, a day does.
func TestScanOverADay(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: enforce})
	if got := f.highest(72, 20*time.Minute, slowScan); got[attacker] != core.WAFLevelBan {
		t.Fatalf("a scan over a day reached %q", got[attacker])
	}
	// It starts afresh once the day is over.
	f = newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: enforce})
	if got := f.highest(40, 7*time.Hour, slowScan); got[attacker] != "" {
		t.Fatalf("three requests a day reached %q", got[attacker])
	}
}

// An office: many people, many requests, the usual errors, and one of them opens a few paths
// scanners like.
func TestOfficeOverADay(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: enforce})
	office := "198.51.100.20"
	got := f.highest(1440, time.Minute, func(i int) call {
		c := call{host: hostA.host, client: office, path: "/v1/models"}
		switch {
		case i%300 == 7:
			c.path = "/wp-login.php"
		case i%5 == 0:
			c.path = fmt.Sprintf("/v1/orgs/%d/invitations", 1000+i)
		case i%7 == 0:
			c.path = fmt.Sprintf("/old/page-%c", 'a'+i%26)
		}
		return c
	})
	if l := got[office]; l == core.WAFLevelBan || l == core.WAFLevelLimit {
		t.Fatalf("the office reached %q", l)
	}
}

func TestScanGroups(t *testing.T) {
	policy := func(p *core.WAFDetectionPolicy) { p.Mode = core.WAFDetectEnforce }
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: policy}, detHost{rateHost: hostB, project: "prj_b", policy: policy})
	// Ten addresses, two requests each: a group, and nobody of it is refused anything.
	group := f.highest(20, 30*time.Minute, func(i int) call {
		return call{host: hostA.host, client: fmt.Sprintf("203.0.113.%d", 100+i%10), path: []string{"/.env", "/.git/config"}[i/10]}
	})
	for c, l := range group {
		if l != core.WAFLevelObserve {
			t.Errorf("%s reached %q only for being one of many", c, l)
		}
	}
	three := func(host, client, p string) int {
		for range 3 {
			f.send(call{host: host, client: client, path: p})
		}
		score := 0
		for _, d := range f.reports() {
			if d.Client == client {
				score = d.Score
			}
			f.srv.confirm([]string{d.ID})
		}
		return score
	}
	// The eleventh is noticed after three probes; alone it would take four.
	if s := three(hostA.host, "203.0.113.200", "/.env"); s != 31 && s != 39 {
		t.Errorf("one of a group: score %d", s)
	}
	for name, got := range map[string]int{
		"another project": three(hostB.host, "203.0.113.201", "/.env"),
		"another target":  three(hostA.host, "203.0.113.202", "/wp-login.php"),
		"ordinary errors": three(hostA.host, "203.0.113.203", "/nope"),
	} {
		if got != 0 {
			t.Errorf("%s: score %d", name, got)
		}
	}
	f.clk.Advance(25 * time.Hour)
	f.srv.detect.sweep()
	if s := three(hostA.host, "203.0.113.204", "/.env"); s != 0 {
		t.Errorf("a day later: score %d", s)
	}
}

func TestSightings(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a"})
	now := f.clk.Now()
	s := func(mod func(*core.WAFSighting)) core.WAFSighting {
		r := core.WAFSighting{OrgID: "org_a", ProjectID: "prj_a", EnvironmentID: "env_a", Host: hostA.host, Class: core.WAFScanFiles, Client: "203.0.113.5", At: now}
		mod(&r)
		return r
	}
	b, _ := json.Marshal([]core.WAFSighting{s(func(*core.WAFSighting) {}), s(func(*core.WAFSighting) {}),
		s(func(r *core.WAFSighting) { r.OrgID = "org_b" }), s(func(r *core.WAFSighting) { r.ProjectID = "prj_b" }),
		s(func(r *core.WAFSighting) { r.Client = "10.0.0.1" }), s(func(r *core.WAFSighting) { r.Client = "203.0.113.0/24" }),
		s(func(r *core.WAFSighting) { r.Class = "other" }), s(func(r *core.WAFSighting) { r.At = now.Add(-25 * time.Hour) }),
		s(func(r *core.WAFSighting) { r.Client = "2001:db8:5::/64" })})
	if err := f.srv.ApplySightings(b); err != nil {
		t.Fatal(err)
	}
	g := f.srv.detect.groups.groups
	if len(g) != 1 || len(g[groupKey{"org_a", "prj_a", core.WAFScanFiles}]) != 2 {
		t.Fatalf("%+v", g)
	}
	// What was heard is not told again, and a client is told once.
	for range 3 {
		f.send(call{host: hostA.host, client: "203.0.113.5", path: "/.env"})
		f.send(call{host: hostA.host, client: "203.0.113.6", path: "/.env"})
	}
	if r := f.srv.DetectionReport(); len(r.Sightings) != 1 || r.Sightings[0].Client != "203.0.113.6" {
		t.Fatalf("%+v", r.Sightings)
	}
	if f.srv.ApplySightings([]byte("{")) == nil {
		t.Error("no error for a broken list")
	}
	big := make([]core.WAFSighting, 0, 200)
	for i := range 200 {
		big = append(big, s(func(r *core.WAFSighting) { r.Client = fmt.Sprintf("203.0.113.%d", i) }))
	}
	b, _ = json.Marshal(big)
	if err := f.srv.ApplySightings(b); err != nil || len(g[groupKey{"org_a", "prj_a", core.WAFScanFiles}]) != core.WAFMaxGroupClients {
		t.Fatalf("%v, %d clients", err, len(g[groupKey{"org_a", "prj_a", core.WAFScanFiles}]))
	}
}

func TestScanClasses(t *testing.T) {
	for p, want := range map[string]string{"/.env": core.WAFScanFiles, "/a/../etc/passwd": core.WAFScanFiles, "/dump.sql": core.WAFScanFiles, "/.git/config": core.WAFScanFiles,
		"/wp-config.php": core.WAFScanFiles, "/wp-login.php": core.WAFScanPanels, "/phpmyadmin/": core.WAFScanPanels, "/actuator/env": core.WAFScanPanels} {
		if got := probeClass(p, p); got != want {
			t.Errorf("%s = %s, want %s", p, got, want)
		}
	}
	for rule, want := range map[int]string{930130: core.WAFScanFiles, 931100: core.WAFScanSSRF, 942100: core.WAFScanInjection} {
		if got := crsClass(rule); got != want || !detectedCRS(rule) {
			t.Errorf("%d = %s, want %s", rule, got, want)
		}
	}
}
