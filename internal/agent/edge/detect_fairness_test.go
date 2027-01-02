package edge

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// A bucket's domain has no firewall, but a blocked address is blocked there too, with the scope
// and the allow list of its project.
func TestBlockListCoversStorageHosts(t *testing.T) {
	bucket := func(h *agentpb.EdgeHost) { h.Storage = &agentpb.EdgeStorage{Bucket: "media"} }
	f := newDetFixture(t, Config{Transport: handlerTransport{newStorageApp()}},
		detHost{rateHost: hostA, project: "prj_a", mod: bucket, policy: func(p *core.WAFDetectionPolicy) { p.AllowIPs = []string{"198.51.100.77"} }})
	get := func(client string) int { return f.send(call{host: hostA.host, client: client, path: "/a.png"}).Code }
	if c := get(attacker); c == http.StatusForbidden {
		t.Fatalf("before: %d", c)
	}
	f.block(1, wireBlock("b", "prj_a", "org_a", attacker, 0), wireBlock("c", "prj_a", "org_a", "198.51.100.77", 0))
	if c := get(attacker); c != http.StatusForbidden {
		t.Errorf("blocked client: %d", c)
	}
	if c := get("198.51.100.77"); c == http.StatusForbidden {
		t.Error("the allow list does not hold")
	}
}

// Forms of a PHP site that answer 4xx, and its missing pages, are its visitors' business.
func TestOrdinaryRefusalsOfScriptsAreNotProbes(t *testing.T) {
	for _, st := range []int{400, 401, 403, 404, 422} {
		t.Run(fmt.Sprint(st), func(t *testing.T) {
			app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					w.WriteHeader(st)
				}
			})
			f := newDetFixture(t, Config{Transport: handlerTransport{app}}, detHost{rateHost: hostA, project: "prj_a", policy: enforce})
			for range 20 {
				for range 5 {
					if c := f.send(call{host: hostA.host, client: attacker, path: "/index.php"}).Code; c != 200 {
						t.Fatalf("a page view got %d", c)
					}
				}
				f.send(call{host: hostA.host, client: attacker, path: "/contact.php", method: "POST"})
				f.clk.Advance(20 * time.Second)
			}
			for _, d := range f.reports() {
				for _, s := range d.Signals {
					if s.Kind == "probe" {
						t.Fatalf("%+v", d)
					}
				}
			}
		})
	}
	for _, c := range []struct {
		path     string
		status   int
		scripted bool
		want     bool
	}{
		{"/wp-login.php", 404, false, false}, {"/wp-login.php", 403, false, true}, {"/old.php", 404, true, true},
		{"/.env", 403, true, false}, {"/.git/config", 404, true, false}, {"/wp-config.php.bak", 404, true, false}, {"/a/../../etc/passwd", 400, true, false}, {"/actuator/env", 404, true, false},
	} {
		if got := ordinaryHere(c.path, strings.ToLower(c.path), c.status, c.scripted); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
}

// Clients that reached a level do not hold their places for a day against everybody else.
func TestFloodOfLevelledClientsDoesNotBlindTheNode(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostB, project: "prj_b", policy: enforce}, detHost{rateHost: hostA, project: "prj_a"})
	for i := range 5200 {
		for range 4 {
			f.send(call{host: hostB.host, client: fmt.Sprintf("2001:db8:1:%x::1", i), path: "/.env"})
		}
	}
	n := 0
	for i := range 50 {
		c := fmt.Sprintf("198.51.100.%d", i+1)
		burst(f, hostB.host, c, nil)
		if banned(f, hostB.host, c) {
			n++
		}
	}
	if n != 50 {
		t.Errorf("%d of 50 later scanners banned, %d records", n, f.srv.detect.tracked())
	}
}

func TestClockSetBackKeepsTheRecords(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: enforce})
	for range 3 {
		f.send(call{host: hostA.host, client: attacker, path: "/.env"})
	}
	f.clk.Advance(-61 * time.Second)
	f.srv.detect.sweep()
	if n := f.srv.detect.tracked(); n != 1 {
		t.Errorf("%d records", n)
	}
}

// A group that is full has nothing to tell the panel.
func TestFullGroupIsQuiet(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a"})
	total := 0
	for i := range 3 * (core.WAFMaxGroupClients + 20) {
		f.send(call{host: hostA.host, client: fmt.Sprintf("198.51.%d.%d", i%(core.WAFMaxGroupClients+20)/200, i%(core.WAFMaxGroupClients+20)%200+1), path: "/.env"})
		if r := f.srv.DetectionReport(); r != nil {
			total += len(r.Sightings)
		}
	}
	if total > core.WAFMaxGroupClients {
		t.Errorf("%d sightings", total)
	}
}

func TestNewerPolicyIsReadNotRefused(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: enforce, mod: func(h *agentpb.EdgeHost) {
		h.WafDetectionJson = []byte(strings.Replace(string(h.WafDetectionJson), "{", `{"weights":{"from_the_future":9},"app_events_off":["teleport"],`, 1))
	}})
	burst(f, hostA.host, attacker, nil)
	if !banned(f, hostA.host, attacker) {
		t.Error("an unknown weight turned detection off")
	}
}

// Requests reach the nonces a little out of order; at a rotation that must not forget any.
func TestNoncesSurviveAnOutOfOrderRotation(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	var n gatewayNonces
	n.init(now)
	turn := now.Add(2 * core.WAFGatewayTolerance)
	n.claim("k", "a", turn.Add(-time.Second))
	n.claim("k", "b", turn.Add(time.Microsecond))
	n.claim("k", "c", turn)
	if got := n.claim("k", "a", turn.Add(time.Second)); got != gatewayReplayed {
		t.Errorf("a used nonce: %d", got)
	}
}

// Without room for its nonce a signed request still comes from the visitor it names, who is not
// judged for it: whoever sends it again should not get them banned.
func TestSignedRequestWithoutRoomForItsNonce(t *testing.T) {
	app := &seen{}
	f := newDetFixture(t, Config{Transport: handlerTransport{app}}, detHost{rateHost: hostA, project: "prj_a", mod: gatewayMod, policy: enforce})
	f.clk.Advance(time.Minute)
	f.srv.gateways.mu.Lock()
	f.srv.gateways.perKey[gwKey.ID] = gatewayNonceKeyMax
	f.srv.gateways.mu.Unlock()
	for i := range 30 {
		h := f.sign(fmt.Sprintf("nonce-%016d", i), guest, "GET", hostA.host, "/.env")
		f.send(call{host: hostA.host, path: "/.env", client: cfPeer, hdr: map[string]string{core.WAFGatewayHeader: h}})
		if app.ip != guest {
			t.Fatalf("the visitor became %q", app.ip)
		}
	}
	if n := f.srv.detect.tracked(); n != 0 {
		t.Errorf("%d clients judged", n)
	}
}
