package alerts

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/store"
)

func (w *world) openIncidents(org string) []store.AlertIncident {
	w.t.Helper()
	l, err := w.ms.Org(org).OpenAlertIncidents(context.Background())
	must(w.t, err)
	return l
}

func TestMeshControlDown(t *testing.T) {
	w := newWorld(t)
	down := func(ago time.Duration) {
		w.mesh = []MeshCondition{{Kind: KindMeshControlDown, Active: true, Since: w.clk.since(ago), Detail: "the health check timed out", Nodes: []string{"tokyo-1"}}}
	}
	up := func() { w.mesh = []MeshCondition{{Kind: KindMeshControlDown}} }
	up()
	expect(t, w.eval())
	down(0)
	w.clk.Add(90 * time.Second)
	expect(t, w.eval()) // under the two-minute window
	w.clk.Add(30 * time.Second)
	got := w.eval()
	expect(t, got, "mesh.control_down/firing")
	if e := got[0]; e.OrgID != w.org || e.Value != 120 || e.Window != 2*time.Minute || e.Node != "tokyo-1" || e.Detail != "the health check timed out" {
		t.Fatalf("event %+v", e)
	}
	if l := w.openIncidents(w.org); len(l) != 1 || l[0].TargetName != "Headscale" {
		t.Fatalf("incidents %+v", l)
	}
	w.clk.Add(time.Minute)
	expect(t, w.eval()) // one notice, not one per round

	// Back for a minute, down again for less than the window, back: still the same incident.
	up()
	expect(t, w.eval())
	w.clk.Add(time.Minute)
	expect(t, w.eval())
	down(10 * time.Second)
	expect(t, w.eval())
	w.clk.Add(30 * time.Second)
	up()
	expect(t, w.eval())
	w.clk.Add(recoveryHold - time.Second)
	expect(t, w.eval()) // the hold starts over with each return
	w.clk.Add(time.Second)
	got = w.eval()
	expect(t, got, "mesh.control_down/resolved")
	if got[0].Value != 180 || got[0].Detail != "" { // how long it lasted when last seen down
		t.Fatalf("resolved %+v", got[0])
	}
}

// After a panel restart the hold starts over: the new process has not seen how long it is back.
func TestMeshControlDownAcrossRestart(t *testing.T) {
	w := newWorld(t)
	w.mesh = []MeshCondition{{Kind: KindMeshControlDown, Active: true, Since: w.clk.since(5 * time.Minute)}}
	expect(t, w.eval(), "mesh.control_down/firing")
	w.m = w.manager()
	w.mesh = []MeshCondition{{Kind: KindMeshControlDown, Unknown: true}} // nothing checked yet
	expect(t, w.eval())
	w.mesh = []MeshCondition{{Kind: KindMeshControlDown}}
	expect(t, w.eval())
	w.clk.Add(recoveryHold)
	expect(t, w.eval(), "mesh.control_down/resolved")
}

func TestMeshSimpleKinds(t *testing.T) {
	for _, tc := range []struct{ kind, event string }{
		{KindMeshVersionConflict, "mesh.version_conflict"},
		{KindMeshUpgradeFailed, "mesh.upgrade_failed"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			w := newWorld(t)
			w.mesh = []MeshCondition{{Kind: tc.kind}}
			expect(t, w.eval())
			w.mesh = []MeshCondition{{Kind: tc.kind, Active: true, Since: w.clk.Now(), Detail: "why", Nodes: []string{"a", "b"}}}
			got := w.eval()
			expect(t, got, tc.event+"/firing")
			if got[0].Node != "a, b" || got[0].Detail != "why" {
				t.Fatalf("event %+v", got[0])
			}
			w.mesh[0].Active, w.mesh[0].Unknown = false, true
			w.clk.Add(time.Hour)
			expect(t, w.eval())
			w.mesh[0].Unknown = false
			expect(t, w.eval(), tc.event+"/resolved")
		})
	}
}

func TestMeshExpiry(t *testing.T) {
	for _, tc := range []struct{ kind, event, host, target string }{
		{KindMeshCertExpiring, "mesh.cert_expiring", "Mesh.example.com", "mesh.example.com"},
		{KindMeshAPIKeyExpiring, "mesh.api_key_expiring", "", "Headscale"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			w := newWorld(t)
			set := func(days float64) {
				w.mesh = []MeshCondition{{Kind: tc.kind, Active: true, DaysLeft: days, Host: tc.host}}
			}
			set(14)
			expect(t, w.eval())
			set(13.9)
			got := w.eval()
			expect(t, got, tc.event+"/firing")
			if e := got[0]; e.Days != 13 || e.Phase != "" || e.Threshold != 14 {
				t.Fatalf("event %+v", e)
			}
			if l := w.openIncidents(w.org); len(l) != 1 || l[0].TargetName != tc.target {
				t.Fatalf("incidents %+v", l)
			}
			set(89.5)
			got = w.eval()
			expect(t, got, tc.event+"/resolved")
			if got[0].Days != 89 {
				t.Fatalf("resolved %+v", got[0])
			}
			set(-1.5)
			got = w.eval()
			expect(t, got, tc.event+"/firing")
			if e := got[0]; e.Phase != notify.PhaseExpired || e.Days != 0 || e.Value != -1.5 {
				t.Fatalf("expired %+v", e)
			}
			w.mesh[0].Active = false // no expiry is known any more
			expect(t, w.eval(), tc.event+"/resolved")
			w.setRule(tc.kind, func(r *store.AlertRule) { r.Threshold = 30 })
			set(20)
			expect(t, w.eval(), tc.event+"/firing")
		})
	}
}

func TestMeshCertHosts(t *testing.T) {
	w := newWorld(t)
	cert := func(host string, days float64) MeshCondition {
		return MeshCondition{Kind: KindMeshCertExpiring, Host: host, Active: true, DaysLeft: days}
	}
	w.mesh = []MeshCondition{cert("mesh.example.com", 5), cert("derp.example.com", 40)}
	got := w.eval()
	expect(t, got, "mesh.cert_expiring/firing")
	if got[0].Hostname != "mesh.example.com" {
		t.Fatalf("event %+v", got[0])
	}
	w.mesh[1].DaysLeft = 2
	got = w.eval()
	expect(t, got, "mesh.cert_expiring/firing")
	if got[0].Hostname != "derp.example.com" {
		t.Fatalf("event %+v", got[0])
	}
	// Before the first check not even the hosts are known: both stay.
	w.mesh = []MeshCondition{{Kind: KindMeshCertExpiring, Unknown: true}}
	expect(t, w.eval())
	if l := w.openIncidents(w.org); len(l) != 2 {
		t.Fatalf("incidents %+v", l)
	}
	// A host that is gone closes its incident; the other one goes on.
	w.mesh = []MeshCondition{cert("mesh.example.com", 5)}
	got = w.eval()
	expect(t, got, "mesh.cert_expiring/closed")
	if got[0].Hostname != "derp.example.com" {
		t.Fatalf("closed %+v", got[0])
	}
	if l := w.openIncidents(w.org); len(l) != 1 || l[0].TargetName != "mesh.example.com" {
		t.Fatalf("incidents %+v", l)
	}
}

// Without a source nothing is known; with one, its list is taken literally.
func TestMeshSourceMissingOrEmpty(t *testing.T) {
	w := newWorld(t)
	w.mesh = []MeshCondition{{Kind: KindMeshUpgradeFailed, Active: true}, {Kind: KindMeshCertExpiring, Host: "mesh.example.com", Active: true, DaysLeft: 1}}
	expect(t, w.eval(), "mesh.upgrade_failed/firing", "mesh.cert_expiring/firing")
	src := w.m.cfg.Mesh
	w.m.cfg.Mesh = nil
	expect(t, w.eval())
	if l := w.openIncidents(w.org); len(l) != 2 {
		t.Fatalf("incidents %+v", l)
	}
	w.m.cfg.Mesh = src
	w.mesh = nil
	w.eval()
	if l := w.openIncidents(w.org); len(l) != 0 {
		t.Fatalf("incidents %+v", l)
	}
}

func TestMeshRules(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.mesh = []MeshCondition{{Kind: KindMeshVersionConflict, Active: true}}
	expect(t, w.eval(), "mesh.version_conflict/firing")
	if l := w.openIncidents(w.other); len(l) != 0 {
		t.Fatalf("the tenant org has %+v", l)
	}
	for _, k := range KindInfos(false) {
		if slices.Contains(meshKinds, k.Kind) {
			t.Errorf("%s is offered to a tenant org", k.Kind)
		}
	}
	for _, k := range KindInfos(true) {
		if !slices.Contains(meshKinds, k.Kind) {
			continue
		}
		if !k.DefaultEnabled || k.Scopable || !notify.ValidKind(k.Event) {
			t.Errorf("%+v", k)
		}
		if meshExpiry(k.Kind) && (k.Threshold == nil || k.Threshold.Unit != "days" || !k.Threshold.Integer || k.Threshold.Default != 14 || k.Threshold.Max != 60) {
			t.Errorf("%s threshold %+v", k.Kind, k.Threshold)
		}
	}
	for _, tc := range []struct {
		days float64
		ok   bool
	}{{1, true}, {60, true}, {0, false}, {61, false}, {2.5, false}} {
		_, err := w.m.UpdateRule(ctx, w.org, w.rule(KindMeshCertExpiring).ID, RuleInput{Threshold: &tc.days})
		if (err == nil) != tc.ok || err != nil && !errors.Is(err, core.ErrInvalid) {
			t.Errorf("threshold %v: %v", tc.days, err)
		}
	}

	// Turning the rule off closes the incident.
	w.setRule(KindMeshVersionConflict, func(r *store.AlertRule) { r.Enabled = false })
	expect(t, w.eval(), "mesh.version_conflict/closed")
}

// An org whose rules were created before these kinds existed gets them once; a changed rule stays.
func TestMeshRulesOnExistingOrg(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	os := w.ms.Org(w.org)
	for _, k := range meshKinds {
		must(t, os.DeleteAlertRule(ctx, w.rule(k).ID))
	}
	w.m = w.manager()
	w.eval()
	w.setRule(KindMeshCertExpiring, func(r *store.AlertRule) { r.Threshold, r.Enabled = 7, false })
	w.m = w.manager()
	w.eval()
	rules, err := os.AlertRules(ctx)
	must(t, err)
	n := 0
	for _, r := range rules {
		if slices.Contains(meshKinds, r.Kind) {
			n++
		}
	}
	if r := w.rule(KindMeshCertExpiring); n != len(meshKinds) || r.Threshold != 7 || r.Enabled {
		t.Fatalf("%d mesh rules, %+v", n, r)
	}
}
