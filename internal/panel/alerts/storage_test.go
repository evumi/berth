package alerts

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// healthyCluster is three members, all up with room on their disks.
func healthyCluster() StorageHealth {
	return StorageHealth{ProjectID: "prj_shop", Joined: 3, Live: 3, Quorum: 2, HasLeader: true, Replicas: 3, RepairKnown: true,
		ObjectBytes: 10 << 30, Amplification: 3.05,
		Members: []StorageMember{
			{ServiceID: "svc_m1", NodeID: "nod_1", NodeName: "tokyo-1", DiskFreePct: 70},
			{ServiceID: "svc_m2", NodeID: "nod_2", NodeName: "tokyo-2", DiskFreePct: 65},
			{ServiceID: "svc_m3", NodeID: "nod_3", NodeName: "tokyo-3", DiskFreePct: 60},
		}}
}

func (w *world) cluster(org string, f func(*StorageHealth)) {
	h := healthyCluster()
	if len(w.clusters[org]) > 0 {
		h = w.clusters[org][0]
		h.Members = append([]StorageMember(nil), h.Members...)
	}
	f(&h)
	w.clusters[org] = []StorageHealth{h}
}

func (w *world) incidents(org string) []store.AlertIncident {
	w.t.Helper()
	open, err := w.ms.Org(org).OpenAlertIncidents(context.Background())
	must(w.t, err)
	return open
}

func TestStorageAlertsFireAfterTheGraceAndResolveThemselves(t *testing.T) {
	for _, tc := range []struct {
		name     string
		enable   bool // the rule is off by default
		bad      func(*StorageHealth)
		good     func(*StorageHealth)
		grace    time.Duration
		fires    string
		checkEvt func(*testing.T, []string, StorageHealth)
	}{
		{name: "member offline", grace: 5 * time.Minute, fires: "storage.member_offline",
			bad:  func(h *StorageHealth) { h.Members[1].Down, h.Live = true, 2 },
			good: func(h *StorageHealth) { h.Members[1].Down, h.Live = false, 3 }},
		{name: "no majority", grace: time.Minute, fires: "storage.no_quorum",
			bad: func(h *StorageHealth) {
				h.Live, h.HasLeader = 1, false
			},
			good: func(h *StorageHealth) {
				h.Live, h.HasLeader = 3, true
			}},
		{name: "no leader", grace: 2 * time.Minute, fires: "storage.no_leader",
			bad:  func(h *StorageHealth) { h.HasLeader = false },
			good: func(h *StorageHealth) { h.HasLeader = true }},
		{name: "objects lost", grace: 10 * time.Minute, fires: "storage.repair_unrecoverable",
			bad:  func(h *StorageHealth) { h.Unrecoverable = 4 },
			good: func(h *StorageHealth) { h.Unrecoverable = 0 }},
		{name: "disk below its reserve", grace: 5 * time.Minute, fires: "storage.disk_low",
			bad:  func(h *StorageHealth) { h.Members[2].DiskFreePct = 6.5 },
			good: func(h *StorageHealth) { h.Members[2].DiskFreePct = 40 }},
		{name: "amplification", enable: true, grace: 30 * time.Minute, fires: "storage.amplification",
			bad:  func(h *StorageHealth) { h.Amplification = 5.2 },
			good: func(h *StorageHealth) { h.Amplification = 3.1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			if tc.enable {
				for _, k := range storageKinds {
					w.setRule(k, func(r *store.AlertRule) { r.Enabled = true })
				}
			}
			w.cluster(w.org, func(*StorageHealth) {})
			expect(t, w.eval()) // all well: nothing, no incident
			if n := len(w.incidents(w.org)); n != 0 {
				t.Fatalf("%d incidents for a healthy cluster", n)
			}
			w.cluster(w.org, tc.bad)
			expect(t, w.eval()) // seen, but not for the grace period yet
			w.clk.Add(tc.grace - time.Second)
			expect(t, w.eval())
			w.clk.Add(time.Second)
			got := w.eval()
			expect(t, got, tc.fires+"/firing")
			if got[0].OrgID != w.org || got[0].Project != "shop" || got[0].IncidentID == "" {
				t.Fatalf("event %+v", got[0])
			}
			if strings.HasSuffix(tc.fires, "member_offline") || strings.HasSuffix(tc.fires, "disk_low") {
				if got[0].Node != "tokyo-2" && got[0].Node != "tokyo-3" {
					t.Fatalf("a member alert must name its node: %+v", got[0])
				}
			}
			switch tc.fires {
			case "storage.no_quorum":
				if got[0].Value != 1 || got[0].Threshold != 2 {
					t.Fatalf("live %v of %v", got[0].Value, got[0].Threshold)
				}
			case "storage.repair_unrecoverable":
				if got[0].Value != 4 {
					t.Fatalf("value %v", got[0].Value)
				}
			case "storage.disk_low":
				if got[0].Value != 6.5 || got[0].Threshold != 10 {
					t.Fatalf("free %v threshold %v", got[0].Value, got[0].Threshold)
				}
			case "storage.amplification":
				if got[0].Value != 5.2 || got[0].Count != 3 {
					t.Fatalf("ratio %v copies %d", got[0].Value, got[0].Count)
				}
			}
			// Still bad: one incident, no repeat.
			w.clk.Add(10 * time.Minute)
			expect(t, w.eval())
			if len(w.incidents(w.org)) == 0 {
				t.Fatal("the incident closed while the condition holds")
			}
			w.cluster(w.org, tc.good)
			expect(t, w.eval(), tc.fires+"/resolved")
			if n := len(w.incidents(w.org)); n != 0 {
				t.Fatalf("%d incidents left open", n)
			}
			// A blip shorter than the grace never fires.
			w.cluster(w.org, tc.bad)
			expect(t, w.eval())
			w.clk.Add(tc.grace / 2)
			w.cluster(w.org, tc.good)
			expect(t, w.eval())
			w.clk.Add(tc.grace)
			expect(t, w.eval())
		})
	}
}

// Without a majority the cluster cannot have a leader: that is one alert, not two. A leaderless
// cluster that still has its majority is the separate one.
func TestStorageNoLeaderIsNotReportedWithoutQuorum(t *testing.T) {
	w := newWorld(t)
	w.cluster(w.org, func(h *StorageHealth) {
		h.Members[0].Down, h.Members[1].Down, h.Live, h.HasLeader = true, true, 1, false
	})
	w.eval()
	w.clk.Add(10 * time.Minute)
	quorum := false
	for _, e := range w.eval() {
		quorum = quorum || e.Kind == "storage.no_quorum"
		if e.Kind == "storage.no_leader" {
			t.Fatal("no_leader fired together with no_quorum")
		}
	}
	if !quorum {
		t.Fatal("no_quorum did not fire")
	}
	// The majority is back but no leader was elected: now it is the leader alert.
	w.cluster(w.org, func(h *StorageHealth) {
		h.Members[0].Down, h.Members[1].Down, h.Live, h.HasLeader = false, false, 3, false
	})
	w.eval()
	w.clk.Add(3 * time.Minute)
	leader := false
	for _, e := range w.eval() {
		leader = leader || e.Kind == "storage.no_leader"
	}
	if !leader {
		t.Fatal("no_leader did not fire for a leaderless cluster with a majority")
	}
}

// Small clusters are mostly metadata: an inflated ratio on a few bytes is no evidence.
func TestStorageAmplificationNeedsRealData(t *testing.T) {
	w := newWorld(t)
	w.setRule(KindStorageAmplification, func(r *store.AlertRule) { r.Enabled = true })
	w.cluster(w.org, func(h *StorageHealth) { h.Amplification, h.ObjectBytes = 40, 3<<20 })
	w.eval()
	w.clk.Add(2 * time.Hour)
	expect(t, w.eval())
	// Unknown (a member has not measured yet) is no evidence either.
	w.cluster(w.org, func(h *StorageHealth) { h.Amplification, h.ObjectBytes = 0, 10<<30 })
	w.clk.Add(2 * time.Hour)
	expect(t, w.eval())
	// The threshold is a share above the copies: 3 copies and 100 % allow up to 6x.
	w.setRule(KindStorageAmplification, func(r *store.AlertRule) { r.Threshold = 100 })
	w.cluster(w.org, func(h *StorageHealth) { h.Amplification = 5.9 })
	w.eval()
	w.clk.Add(2 * time.Hour)
	expect(t, w.eval())
	w.cluster(w.org, func(h *StorageHealth) { h.Amplification = 6.1 })
	w.eval()
	w.clk.Add(2 * time.Hour)
	expect(t, w.eval(), "storage.amplification/firing")
}

// A panel restart forgets when conditions began and has nothing to say about a cluster that
// is still bad: its incident stays open and is not announced again; once it is healthy it resolves.
func TestStorageIncidentSurvivesAPanelRestart(t *testing.T) {
	w := newWorld(t)
	w.cluster(w.org, func(h *StorageHealth) { h.Members[0].Down, h.Live = true, 2 })
	w.eval()
	w.clk.Add(5 * time.Minute)
	expect(t, w.eval(), "storage.member_offline/firing")
	w.m = w.manager()
	expect(t, w.eval())
	if len(w.incidents(w.org)) != 1 {
		t.Fatal("the restart closed a true incident")
	}
	w.clk.Add(10 * time.Minute)
	expect(t, w.eval()) // past the grace again: still the same incident, no new notice
	w.cluster(w.org, func(h *StorageHealth) { h.Members[0].Down, h.Live = false, 3 })
	expect(t, w.eval(), "storage.member_offline/resolved")
}

func TestStorageUnknownKeepsIncidents(t *testing.T) {
	w := newWorld(t)
	w.cluster(w.org, func(h *StorageHealth) { h.HasLeader = false })
	w.eval()
	w.clk.Add(3 * time.Minute)
	expect(t, w.eval(), "storage.no_leader/firing")
	// A stale sample (the storage manager stopped refreshing) neither resolves nor repeats.
	w.cluster(w.org, func(h *StorageHealth) { h.HasLeader, h.Stale = true, true })
	w.clk.Add(time.Hour)
	expect(t, w.eval())
	if len(w.incidents(w.org)) != 1 {
		t.Fatal("a stale sample closed the incident")
	}
	// A cluster that is being formed is not judged.
	w.cluster(w.org, func(h *StorageHealth) { h.Stale, h.Forming = false, true })
	expect(t, w.eval())
	// Before the storage manager completed a pass, the absence of the cluster says nothing...
	w.clusters[w.org] = nil
	w.storageReady = false
	expect(t, w.eval())
	if len(w.incidents(w.org)) != 1 {
		t.Fatal("an unreported cluster closed the incident before the first pass")
	}
	// ...afterwards it means the cluster is gone: the incident is closed, with the card-only notice.
	w.storageReady = true
	got := w.eval()
	expect(t, got, "storage.no_leader/closed")
	if got[0].Project != "shop" || len(w.incidents(w.org)) != 0 {
		t.Fatalf("%+v", got)
	}
}

func TestStorageRuleDisabledClosesTheIncident(t *testing.T) {
	w := newWorld(t)
	w.cluster(w.org, func(h *StorageHealth) { h.Unrecoverable = 2 })
	w.eval()
	w.clk.Add(10 * time.Minute)
	expect(t, w.eval(), "storage.repair_unrecoverable/firing")
	w.setRule(KindStorageRepair, func(r *store.AlertRule) { r.Enabled = false })
	expect(t, w.eval(), "storage.repair_unrecoverable/closed")
	// A threshold or grace outside the bounds is refused.
	for _, in := range []RuleInput{{Threshold: ptr(60.0)}, {Threshold: ptr(0.5)}} {
		r := w.rule(KindStorageDisk)
		if _, err := w.m.UpdateRule(context.Background(), w.org, r.ID, in); err == nil {
			t.Fatalf("threshold %v accepted", *in.Threshold)
		}
	}
	r := w.rule(KindStorageMemberOffline)
	if _, err := w.m.UpdateRule(context.Background(), w.org, r.ID, RuleInput{Threshold: ptr(5.0)}); err == nil {
		t.Fatal("a threshold on a kind without one")
	}
	if _, err := w.m.CreateRule(context.Background(), w.org, RuleInput{Kind: KindStorageDisk, ProjectID: w.project}); err == nil {
		t.Fatal("storage rules are org-wide only")
	}
}

// One org's clusters, incidents and notices never mix with another's, and each org judges its own
// cluster by its own rules.
func TestStorageAlertsAreOrgScoped(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	must(t, w.m.ensure(ctx, w.other))
	// The other org has a cluster with the same project ID shape and a broken disk; this org's is fine.
	w.cluster(w.org, func(*StorageHealth) {})
	w.cluster(w.other, func(h *StorageHealth) { h.ProjectID, h.Members[0].DiskFreePct = "prj_theirs", 2 })
	_, err := w.ms.Org(w.other).CreateProject(ctx, &core.Project{ID: "prj_theirs", Name: "theirs", Slug: "theirs"})
	must(t, err)
	w.eval()
	w.clk.Add(10 * time.Minute)
	got := w.eval()
	expect(t, got, "storage.disk_low/firing")
	if got[0].OrgID != w.other {
		t.Fatalf("the alert was sent for %s", got[0].OrgID)
	}
	if n := len(w.incidents(w.org)); n != 0 {
		t.Fatalf("org 1 has %d incidents about org 2's cluster", n)
	}
	if n := len(w.incidents(w.other)); n != 1 {
		t.Fatalf("org 2 has %d incidents", n)
	}
	// Org 1's rule being off does not silence org 2.
	w.setRule(KindStorageDisk, func(r *store.AlertRule) { r.Enabled = false })
	w.cluster(w.other, func(h *StorageHealth) { h.Members[0].DiskFreePct = 1 })
	expect(t, w.eval())
	if n := len(w.incidents(w.other)); n != 1 {
		t.Fatalf("org 2 has %d incidents", n)
	}
	// Org 1 cannot see org 2's incident through its own list.
	list, err := w.m.Incidents(ctx, w.org, "", 50, time.Time{}, "")
	must(t, err)
	for _, i := range list {
		if i.Kind == KindStorageDisk {
			t.Fatalf("org 1 lists %+v", i)
		}
	}
}
