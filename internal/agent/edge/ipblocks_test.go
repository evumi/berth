package edge

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

func wireBlock(id, scope, org, client string, ttl uint32) *agentpb.WAFBan {
	return &agentpb.WAFBan{Id: id, ScopeId: scope, OrgId: org, Client: client, TtlSeconds: ttl, Permanent: ttl == 0, Block: true}
}

func (f *detFixture) block(seq uint64, bs ...*agentpb.WAFBan) {
	f.t.Helper()
	if err := f.srv.SetBans(setBans(seq-1, seq, seq == 1, bs...)); err != nil {
		f.t.Fatal(err)
	}
}

func (f *detFixture) code(host, client string) int {
	return f.send(call{host: host, client: client, path: "/v1/models"}).Code
}

func TestIPBlocks(t *testing.T) {
	mode := func(m string, allow ...string) func(*core.WAFDetectionPolicy) {
		return func(p *core.WAFDetectionPolicy) { p.Mode, p.AllowIPs = m, allow }
	}
	for _, tt := range []struct {
		name    string
		block   *agentpb.WAFBan
		policy  func(*core.WAFDetectionPolicy)
		client  string
		blocked bool
		other   bool // on the other organization's host
	}{
		{"environment", wireBlock("b", "env_a", "org_a", attacker, 60), mode(core.WAFDetectObserve), attacker, true, false},
		{"detection off", wireBlock("b", "env_a", "org_a", attacker, 60), mode(core.WAFDetectOff), attacker, true, false},
		{"project", wireBlock("b", "prj_a", "org_a", attacker, 60), mode(core.WAFDetectOff), attacker, true, false},
		{"organization", wireBlock("b", "org_a", "org_a", attacker, 0), mode(core.WAFDetectOff), attacker, true, false},
		{"platform", wireBlock("b", "*", "*", attacker, 0), mode(core.WAFDetectObserve), attacker, true, true},
		{"somebody else", wireBlock("b", "env_a", "org_a", attacker, 60), mode(core.WAFDetectObserve), "203.0.113.67", false, false},
		{"range", wireBlock("b", "env_a", "org_a", "203.0.113.0/24", 60), mode(core.WAFDetectObserve), "203.0.113.250", true, false},
		{"allow list in a range", wireBlock("b", "env_a", "org_a", "203.0.113.0/24", 60), mode(core.WAFDetectObserve, "203.0.113.9"), "203.0.113.9", false, false},
		{"the platform passes over an allow list", wireBlock("b", "*", "*", "203.0.113.0/24", 60), mode(core.WAFDetectObserve, "203.0.113.9"), "203.0.113.9", true, true},
		{"IPv6 address", wireBlock("b", "env_a", "org_a", "2001:db8::7", 60), mode(core.WAFDetectObserve), "2001:db8::7", true, false},
		{"IPv6 neighbour", wireBlock("b", "env_a", "org_a", "2001:db8::7", 60), mode(core.WAFDetectObserve), "2001:db8::8", false, false},
		{"IPv6 network", wireBlock("b", "env_a", "org_a", "2001:db8::/64", 60), mode(core.WAFDetectObserve), "2001:db8::1:2:3", true, false},
		{"scope of another organization", wireBlock("b", "env_a", "org_b", attacker, 60), mode(core.WAFDetectObserve), attacker, false, false},
		{"Cloudflare's own address", wireBlock("b", "env_a", "org_a", "173.245.48.0/20", 60), mode(core.WAFDetectObserve), "173.245.48.9", false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: tt.policy}, detHost{rateHost: hostB, project: "prj_b"})
			if got := f.code(hostA.host, tt.client); got != 200 {
				t.Fatalf("before the block: %d", got)
			}
			f.block(1, tt.block)
			if got := f.code(hostA.host, tt.client) == 403; got != tt.blocked {
				t.Errorf("blocked = %v, want %v", got, tt.blocked)
			}
			if got := f.code(hostB.host, tt.client) == 403; got != tt.other {
				t.Errorf("blocked at another organization = %v, want %v", got, tt.other)
			}
		})
	}
}

// A visitor can neither borrow somebody else's address nor shed a blocked one.
func TestIPBlockAndForgedHeaders(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a"})
	f.block(1, wireBlock("b", "env_a", "org_a", attacker, 60))
	for _, h := range []string{"X-Forwarded-For", "CF-Connecting-IP", "X-Real-IP", "Forwarded"} {
		if w := f.send(call{host: hostA.host, client: attacker, path: "/v1/models", hdr: map[string]string{h: "198.51.100.1"}}); w.Code != 403 {
			t.Errorf("%s got a blocked client in: %d", h, w.Code)
		}
		if w := f.send(call{host: hostA.host, client: "198.51.100.1", path: "/v1/models", hdr: map[string]string{h: attacker}}); w.Code != 200 {
			t.Errorf("%s blocked somebody else: %d", h, w.Code)
		}
	}
}

func TestIPBlockLife(t *testing.T) {
	file := filepath.Join(t.TempDir(), "edge.json")
	h := detHost{rateHost: hostA, project: "prj_a", policy: func(p *core.WAFDetectionPolicy) { p.ExemptPaths = []string{"/v1/"} }}
	f := newDetFixture(t, Config{StateFile: file}, h)
	f.block(1, wireBlock("b1", "env_a", "org_a", attacker, 900), wireBlock("b2", "env_a", "org_a", "203.0.113.67", 0))
	w := f.send(call{host: hostA.host, client: attacker, path: "/v1/models"})
	if w.Code != 403 || w.Header().Get("Retry-After") != "900" {
		t.Fatalf("%d, Retry-After %q: an exempt path is no way around a block", w.Code, w.Header().Get("Retry-After"))
	}
	if w := f.send(call{host: hostA.host, client: "203.0.113.67", path: "/v1/models"}); w.Code != 403 || w.Header().Get("Retry-After") != "" {
		t.Fatalf("permanent: %d, Retry-After %q", w.Code, w.Header().Get("Retry-After"))
	}
	hits := map[string]int64{}
	for _, x := range f.srv.DetectionReport().Hits {
		hits[x.ID] = x.Count
	}
	if hits["b1"] != 1 || hits["b2"] != 1 {
		t.Fatalf("hits = %v", hits)
	}

	// A restarted agent enforces them before it reaches the panel.
	f2 := newDetFixture(t, Config{StateFile: file}, h)
	if f2.code(hostA.host, attacker) != 403 || f2.code(hostA.host, "203.0.113.67") != 403 {
		t.Fatal("a restart opened the door")
	}
	// The end comes by the node's own clock.
	f2.clk.Advance(901 * time.Second)
	if f2.code(hostA.host, attacker) != 200 || f2.code(hostA.host, "203.0.113.67") != 403 {
		t.Fatal("the temporary one must end and the permanent one must not")
	}
	// The panel's full set no longer has it; an update of it is repeated.
	for range 2 {
		f2.block(1)
	}
	if f2.code(hostA.host, "203.0.113.67") != 200 || f2.srv.detect.bans.blocks.n.Load() != 0 {
		t.Fatal("still blocked after it was lifted")
	}
}

func TestIPBlockLiftNamesItsEntry(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a"})
	f.block(1, wireBlock("new", "env_a", "org_a", attacker, 60))
	old := wireBlock("old", "env_a", "org_a", attacker, 1)
	old.TtlSeconds = 0
	f.block(2, old)
	if f.code(hostA.host, attacker) != 403 {
		t.Fatal("lifting an older entry lifted the new one")
	}
}

func BenchmarkIPBlockMiss(b *testing.B) {
	var t banTable
	t.init()
	for i := range 2000 {
		p, _ := core.ParseWAFBlock("203.0." + string(rune('0'+i%10)) + ".0/24")
		t.setBlock(blockKey{"env_a", p}, "org_a", "b", time.Time{}, 0)
	}
	p, _ := core.ParseWAFBlock("198.51.100.1")
	t.setBlock(blockKey{"env_a", p}, "org_a", "c", time.Time{}, 0)
	g := &hostGuard{org: "org_a", project: "prj_a", env: "env_a"}
	a, now := p.Addr().Next(), time.Now()
	b.ReportAllocs()
	for b.Loop() {
		t.checkBlock(g, a, now)
	}
}

// A block acts before the WAF and the cache, and needs neither: the CRS mode, a plugin that is
// down and an answer that is stored already make no difference. A host that comes later, or that
// did not pass the edge before, meets the list with its first request.
func TestIPBlockWithEveryWAFMode(t *testing.T) {
	profile := func(mode string) []byte {
		if mode == "" {
			return nil
		}
		p, s := core.DefaultWAFPlatform(), core.DefaultWAFSettings()
		p.Enabled, s.Production.Enabled, s.Production.Mode = true, true, mode
		b, _ := json.Marshal(core.EffectiveWAF(p, s, core.EnvProduction, nil))
		return b
	}
	for _, mode := range []string{"", "log", "block"} {
		for _, down := range []bool{false, true} {
			t.Run(fmt.Sprintf("mode %q, plugin down %v", mode, down), func(t *testing.T) {
				app := publicApp("public, max-age=600")
				cfg := Config{Transport: handlerTransport{app}, CacheDir: filepath.Join(t.TempDir(), "cache")}
				if !down {
					cfg.WAF = &fakeWAF{action: "allow"}
				}
				f := newDetFixture(t, cfg)
				f.block(1, wireBlock("b", "prj_a", "org_a", attacker, 0))
				f.apply(detHost{rateHost: hostA, project: "prj_a", mod: func(h *agentpb.EdgeHost) {
					h.Deployment = &agentpb.EdgeDeployment{DeploymentId: "dep_1"}
					h.WafProfileJson = profile(mode)
				}})
				get := func(client string) *httptest.ResponseRecorder {
					return f.send(call{host: hostA.host, client: client, path: "/a.txt"})
				}
				if w := get(attacker); w.Code != 403 || app.count.Load() != 0 {
					t.Fatalf("first request: %d, %d reached the application", w.Code, app.count.Load())
				}
				if w := get("198.51.100.9"); w.Code != 200 {
					t.Fatalf("another visitor: %d", w.Code)
				}
				(&fixture{t: t, edge: f.srv}).settle()
				if w := get("198.51.100.9"); w.Header().Get(CacheHeader) != "HIT" {
					t.Fatalf("not from the cache: %q", w.Header().Get(CacheHeader))
				}
				if w := get(attacker); w.Code != 403 {
					t.Fatalf("a stored answer: %d", w.Code)
				}
			})
		}
	}
}
