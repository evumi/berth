package edge

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/errorpage"
)

func (s *Server) SetBans(m *agentpb.SetWAFBans) error {
	_, err := s.ApplyBans(m)
	return err
}

func (f *detFixture) apply2(m *agentpb.SetWAFBans) *agentpb.WAFBansResult {
	f.t.Helper()
	res, err := f.srv.ApplyBans(m)
	if err != nil {
		f.t.Fatal(err)
	}
	return res
}

// Two requests of one client reach two levels at once; the lower one is reported last.
func TestOlderReportDoesNotReplaceTheBan(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: enforce})
	d, h := f.srv.detect, f.srv.tab.Load().hosts[hostA.host].detect
	var states []*core.WAFDetection
	for i := range 60 {
		sig := detSignal{kind: detProbe}
		if i%2 == 1 {
			sig = detSignal{kind: detNotFound, route: 1 << (i % 64)}
		}
		d.arrive(h, ip(attacker))
		if rep := d.score(h, ip(attacker), sig); rep != nil {
			states = append(states, rep)
		}
	}
	if len(states) != 3 || states[2].Level != core.WAFLevelBan || states[0].ID != states[2].ID || states[2].Rev <= states[1].Rev || states[1].Rev <= states[0].Rev {
		t.Fatalf("%+v", states)
	}
	for _, rep := range slices.Backward(states) {
		d.report(h, rep, ip(attacker))
	}
	rs := f.reports()
	if len(rs) != 1 || rs[0].Level != core.WAFLevelBan {
		t.Fatalf("the panel would hear %+v", rs)
	}
}

func TestLateConfirmationKeepsTheNewerState(t *testing.T) {
	f := newDetFixture(t, Config{})
	put := func(rev uint32, level string) {
		f.srv.detect.reports.put(core.WAFDetection{ID: "1-wfd_a", OrgID: "org_a", Rev: rev, Level: level, UpdatedAt: f.clk.Now()}, f.clk.Now())
	}
	confirm := func(seq uint64, rev uint32) {
		f.apply2(&agentpb.SetWAFBans{Epoch: "e1", Base: seq - 1, Seq: seq, Full: seq == 1, Confirmed: []string{"1-wfd_a"}, ConfirmedRevs: []uint32{rev}})
	}
	put(1, core.WAFLevelObserve)
	f.reports()
	put(3, core.WAFLevelBan)
	f.reports() // the ban is on its way when the first answer arrives
	confirm(1, 1)
	f.clk.Advance(detResendAfter)
	if rs := f.reports(); len(rs) != 1 || rs[0].Level != core.WAFLevelBan {
		t.Fatalf("the ban is not sent again: %+v", rs)
	}
	confirm(2, 3)
	f.clk.Advance(detResendAfter)
	if rs := f.reports(); len(rs) != 0 {
		t.Fatalf("confirmed and sent again: %+v", rs)
	}
}

func TestOldFullSetChangesNothing(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: enforce})
	const other = "203.0.113.7"
	set := func(epoch string, order, base, seq uint64, full bool, bs ...*agentpb.WAFBan) *agentpb.SetWAFBans {
		m := setBans(base, seq, full, bs...)
		m.Epoch, m.EpochOrder = epoch, order
		return m
	}
	first := set("e1", 10, 0, 1, true, wireBan("d1", attacker, 600), wireBan("d2", other, 600), wireBlock("b1", "org_a", "org_a", "198.51.100.3", 600))
	f.apply2(first)
	lift := set("e1", 10, 1, 2, false, wireBan("d1", attacker, 0))
	f.apply2(lift)
	f.apply2(lift) // released twice
	f.clk.Advance(5 * time.Minute)
	if res := f.apply2(first); res.Seq != 2 {
		t.Fatalf("holds %+v", res)
	}
	if banned(f, hostA.host, attacker) {
		t.Fatal("an old full set revived a lifted ban")
	}
	// The next connection's set, and then a message of the one before.
	f.apply2(set("e2", 20, 0, 1, true, wireBan("d2", other, 300), wireBlock("b1", "org_a", "org_a", "198.51.100.3", 300)))
	res, err := f.srv.ApplyBans(first)
	if err != ErrBansOutOfSync || res.Epoch != "e2" || res.EpochOrder != 20 {
		t.Fatalf("%v, holds %+v", err, res)
	}
	if banned(f, hostA.host, attacker) {
		t.Fatal("a set from an earlier connection revived a lifted ban")
	}
	f.clk.Advance(5*time.Minute + time.Second)
	if banned(f, hostA.host, other) || f.code(hostA.host, "198.51.100.3") == 403 {
		t.Fatal("a repetition moved the end")
	}
	// A panel from before the order was known still gets through.
	if err := f.srv.SetBans(set("old", 0, 0, 1, true, wireBan("d3", attacker, 60))); err != nil || !banned(f, hostA.host, attacker) {
		t.Fatalf("an older panel's set: %v", err)
	}
}

// The panel names the end, so a set that took long to arrive does not move it, also after a restart.
func TestSameEndIsNotExtended(t *testing.T) {
	file := filepath.Join(t.TempDir(), "edge.json")
	f := newDetFixture(t, Config{StateFile: file}, detHost{rateHost: hostA, project: "prj_a", policy: enforce})
	named := func(b *agentpb.WAFBan, end int64) *agentpb.WAFBan { b.EndUnixMs = end; return b }
	send := func(seq uint64, ttl uint32, end int64) {
		f.apply2(setBans(seq-1, seq, true, named(wireBan("d1", attacker, ttl), end), named(wireBlock("b1", "org_a", "org_a", "198.51.100.3", ttl), end)))
	}
	both := func(want bool, when string) {
		t.Helper()
		if banned(f, hostA.host, attacker) != want || (f.code(hostA.host, "198.51.100.3") == 403) != want {
			t.Fatalf("%s: want banned %v", when, want)
		}
	}
	send(1, 60, 1000)
	f.clk.Advance(50 * time.Second)
	f.srv = New(Config{StateFile: file, Now: f.clk.Now, Transport: handlerTransport{apiApp}})
	send(1, 60, 1000)
	f.clk.Advance(11 * time.Second)
	both(false, "after its end")
	send(2, 60, 1000)
	send(3, 60, 2000)
	f.clk.Advance(30 * time.Second)
	both(true, "with a later end")
	send(4, 10, 1500)
	f.clk.Advance(11 * time.Second)
	both(false, "shortened")
}

func TestResultSaysWhatIsMissing(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "edge.json")
	f := newDetFixture(t, Config{StateFile: file}, detHost{rateHost: hostA, project: "prj_a", policy: enforce})
	var bs []*agentpb.WAFBan
	for i := range core.WAFMaxOrgBans + 7 {
		bs = append(bs, wireBan(fmt.Sprint("d", i), fmt.Sprintf("11.0.%d.%d", i>>8, i&255), 600))
	}
	bs = append(bs, wireBan("bad", "nobody", 600))
	if res := f.apply2(setBans(0, 1, true, bs...)); res.Refused != 8 || !res.Persisted || res.Seq != 1 || res.Epoch != "e1" {
		t.Fatalf("%+v", res)
	}
	// What people block has its own room.
	if res := f.apply2(setBans(1, 2, false, wireBlock("b1", "org_a", "org_a", "198.51.100.3", 0))); res.Refused != 0 || f.code(hostA.host, "198.51.100.3") != 403 {
		t.Fatalf("a full ban table kept a person's block out: %+v", res)
	}
	// A directory where the file should be: writing fails, also for root.
	if err := os.Remove(file + ".bans"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(file+".bans", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	m := setBans(2, 3, false, wireBan("d0", "11.0.0.0", 0))
	if res := f.apply2(m); res.Persisted {
		t.Fatalf("not on disk, and the node says it is: %+v", res)
	}
	if err := os.RemoveAll(file + ".bans"); err != nil {
		t.Fatal(err)
	}
	if res := f.apply2(m); !res.Persisted {
		t.Fatalf("a repeated message does not save what is missing: %+v", res)
	}
}

func TestFullBlockTableSaysSo(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a"})
	var bs []*agentpb.WAFBan
	for i := range core.WAFMaxNodeBlocks + 3 {
		bs = append(bs, wireBlock(fmt.Sprint("b", i), "org_a", "org_a", fmt.Sprintf("11.%d.%d.%d", i>>16, i>>8&255, i&255), 0))
	}
	if res := f.apply2(setBans(0, 1, true, bs...)); res.Refused != 3 {
		t.Fatalf("%d refused, want 3", res.Refused)
	}
	if f.code(hostA.host, "11.0.0.0") != 403 || f.code(hostA.host, "11.0.1.0") != 403 {
		t.Fatal("the first entries are not in force")
	}
}

// Only the platform and the organization close an address that a project trusts.
func TestAllowListOpensOnlyTheProjectsOwnBlocks(t *testing.T) {
	for scope, blocked := range map[string]bool{core.WAFBlockPlatformID: true, "org_a": true, "prj_a": false, "env_a": false} {
		f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: func(p *core.WAFDetectionPolicy) { p.AllowIPs = []string{attacker} }})
		org := "org_a"
		if scope == core.WAFBlockPlatformID {
			org = scope
		}
		f.block(1, wireBlock("b", scope, org, attacker, 0))
		if got := f.code(hostA.host, attacker) == 403; got != blocked {
			t.Errorf("%s: blocked %v, want %v", scope, got, blocked)
		}
	}
}

func TestUnsureGatewayStillMeetsBans(t *testing.T) {
	const visitor = "203.0.113.90"
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: enforce, mod: gatewayMod})
	n := 0
	send := func(path string) int {
		n++
		return f.send(call{host: hostA.host, client: attacker, path: path, hdr: map[string]string{core.WAFGatewayHeader: f.sign(fmt.Sprintf("nonce-%012d", n), visitor, "GET", hostA.host, path)}}).Code
	}
	if c := send("/v1/models"); c != 200 || gatewayResult(f) != "verified" {
		t.Fatalf("before: %d", c)
	}
	f.srv.gateways.mu.Lock()
	for _, k := range []map[string]int{f.srv.gateways.curKeys} {
		for id := range k {
			k[id] = gatewayNonceKeyMax
		}
	}
	f.srv.gateways.mu.Unlock()
	for range 30 {
		if c := send("/.env"); c != 404 {
			t.Fatalf("judged on a request that may be a copy: %d", c)
		}
	}
	if gatewayResult(f) != "full" || f.srv.detect.tracked() != 0 {
		t.Fatal("the nonce table is not full, or the visitor was judged")
	}
	f.apply2(setBans(0, 1, true, wireBan("d1", visitor, 60)))
	if c := send("/v1/models"); c != 403 {
		t.Errorf("a banned visitor behind a full gateway: %d", c)
	}
	f.apply2(setBans(1, 2, false, wireBan("d1", visitor, 0), wireBlock("b1", "env_a", "org_a", visitor, 0)))
	if c := send("/v1/models"); c != 403 {
		t.Errorf("a blocked visitor behind a full gateway: %d", c)
	}
}

func TestRefusalIsTheErrorPage(t *testing.T) {
	for _, p := range []*refusalPage{&pageBlocked, &pageRateLimited} {
		for _, accept := range []string{"", "*/*", "application/json", "Application/JSON; q=1", "text/html", "application/json, text/html", "image/png"} {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.Header.Set("Accept", accept)
			got, want := httptest.NewRecorder(), httptest.NewRecorder()
			rid := fastRequestID()
			refuse(got, r, p, rid)
			errorpage.Write(want, r, errorpage.Page{Kind: p.kind, RequestID: rid})
			if got.Code != want.Code || got.Body.String() != want.Body.String() || fmt.Sprint(got.Header()) != fmt.Sprint(want.Header()) {
				t.Errorf("%s, %q: %d %v\n%s", p.kind.Code, accept, got.Code, got.Header(), got.Body)
			}
		}
	}
}

// A panel that does not number its lists by epoch order may use a number again for a list that
// differs, after it lost an answer. Its full list still counts.
func TestOlderPanelRepeatsANumber(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: enforce})
	f.block(1, wireBlock("a", "env_a", "org_a", attacker, 0))
	f.block(1, wireBlock("b", "env_a", "org_a", "203.0.113.67", 0))
	if f.code(hostA.host, attacker) != 200 || f.code(hostA.host, "203.0.113.67") != 403 {
		t.Fatal("the second list was ignored")
	}
}
