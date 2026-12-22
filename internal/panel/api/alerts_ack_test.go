package api

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/alerts"
	"github.com/evumi/berth/internal/panel/store"
)

func TestAcknowledgeAlertIncidentAPI(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	o := "/orgs/" + w.orgA
	os := h.db.Org(w.orgA)
	start := time.Now().UTC().Add(-time.Hour)
	put := func(id, key string, f func(*store.AlertIncident)) string {
		t.Helper()
		i := &store.AlertIncident{ID: id, RuleID: "alr_1", Kind: alerts.KindNodeFlapping, TargetKey: key, TargetName: key, NodeID: key,
			State: store.IncidentFiring, StartedAt: start, Value: 14, Threshold: 3, EvidenceAt: start}
		if f != nil {
			f(i)
		}
		must(t, os.PutAlertIncident(ctx, i))
		return o + "/alerts/incidents/" + id + "/acknowledge"
	}
	node := put("inc_node", "node-a", nil)
	put("inc_other", "node-b", nil)
	ended := put("inc_ended", "node-c", func(i *store.AlertIncident) { i.State, i.ResolvedAt = store.IncidentResolved, time.Now() })
	service := put("inc_svc", "svc", func(i *store.AlertIncident) {
		i.Kind, i.NodeID, i.ProjectID, i.ServiceID = alerts.KindCrashLoop, "", w.project, w.svc
	})
	list1 := func(c *client, state string) []alerts.Incident {
		t.Helper()
		var l list[alerts.Incident]
		c.must(200, "GET", o+"/alerts/incidents?state="+state, nil, &l)
		return l.Items
	}

	// Who may not: anonymous, another org's owner, a viewer, a member limited to projects.
	if r := h.client().do("POST", node, nil); r.status != 401 {
		t.Fatalf("anonymous: %d", r.status)
	}
	outsider := h.createUser("outsider@example.com", "outsider pass")
	must(t, h.db.System().CreateOrg(ctx, &core.Org{ID: "org_other", Slug: "other", Name: "Other"}, outsider.ID, &core.OrgKey{WrappedDEK: []byte("k"), KEKVersion: 1}))
	other := h.login("outsider@example.com", "outsider pass")
	if r := other.do("POST", node, nil); r.status != 404 {
		t.Fatalf("not a member: %d %s", r.status, r.body)
	}
	if r := other.do("POST", "/orgs/org_other/alerts/incidents/inc_node/acknowledge", nil); r.status != 404 {
		t.Fatalf("incident of another org: %d %s", r.status, r.body)
	}
	h.createUser("ackviewer@example.com", "viewer pass")
	w.owner.must(201, "POST", o+"/members", map[string]any{"email": "ackviewer@example.com", "role": "viewer"}, nil)
	if r := h.login("ackviewer@example.com", "viewer pass").do("POST", node, nil); r.status != 403 {
		t.Fatalf("viewer: %d %s", r.status, r.body)
	}
	limited := h.createUser("acklimited@example.com", "limited pass")
	w.owner.must(201, "POST", o+"/members", map[string]any{"email": limited.Email, "role": "qa", "access_scope": "selected_projects"}, nil)
	scoped := h.login(limited.Email, "limited pass")
	for _, path := range []string{node, service} {
		if r := scoped.do("POST", path, nil); r.status != 404 {
			t.Fatalf("hidden incident %s: %d %s", path, r.status, r.body)
		}
	}
	if n := len(list1(w.owner, "firing")); n != 3 {
		t.Fatalf("%d firing after refused requests", n)
	}

	// Within a granted project the limited member may.
	w.owner.must(200, "PUT", o+"/projects/"+w.project+"/members/"+limited.ID, map[string]any{"role": "qa"}, nil)
	scoped.must(200, "POST", service, map[string]any{}, nil)
	if r := scoped.do("POST", node, nil); r.status != 404 {
		t.Fatalf("node incident for a limited member: %d", r.status)
	}

	for _, at := range []string{"yesterday", "0001-01-01T00:00:00Z", "1000-01-01T00:00:00Z", "1970-01-01T00:00:00Z", "9000-01-01T00:00:00Z"} {
		if r := w.owner.do("POST", node, map[string]any{"evidence_at": at}); r.status != 422 {
			t.Fatalf("evidence_at %s: %d %s", at, r.status, r.body)
		}
	}
	seen := list1(w.owner, "firing")
	var got alerts.Incident
	for _, i := range seen {
		if i.ID == "inc_node" {
			w.owner.must(200, "POST", node, map[string]any{"evidence_at": i.EvidenceAt}, &got)
		}
	}
	if got.State != "acknowledged" || got.ResolvedAt != nil || got.Value != 14 || got.Acknowledgement == nil || got.Acknowledgement.UserName != "Owner" || got.Acknowledgement.At.IsZero() {
		t.Fatalf("acknowledged %+v", got)
	}
	var again alerts.Incident
	h.login("member@example.com", "member password").must(200, "POST", node, nil, &again)
	if again.Acknowledgement.UserID != got.Acknowledgement.UserID || !again.Acknowledgement.At.Equal(got.Acknowledgement.At) {
		t.Fatalf("a repeat replaced the acknowledgement: %+v", again.Acknowledgement)
	}
	if r := w.owner.do("POST", ended, nil); r.status != 409 || r.errCode() != "conflict" {
		t.Fatalf("ended incident: %d %s", r.status, r.body)
	}
	if r := w.owner.do("POST", o+"/alerts/incidents/inc_missing/acknowledge", nil); r.status != 404 {
		t.Fatalf("missing incident: %d", r.status)
	}

	if l := list1(w.owner, "firing"); len(l) != 1 || l[0].ID != "inc_other" {
		t.Fatalf("firing %+v", l)
	}
	if l := list1(w.owner, "acknowledged"); len(l) != 2 {
		t.Fatalf("acknowledged %+v", l)
	}
	if l := list1(w.owner, ""); len(l) != 4 {
		t.Fatalf("all %+v", l)
	}

	// One audit entry per acknowledgement, none for repeats and refusals.
	var log list[core.AuditEntry]
	w.owner.must(200, "GET", o+"/audit", nil, &log)
	targets := map[string]int{}
	for _, e := range log.Items {
		if e.Action == "alerts.incident_acknowledge" {
			targets[e.Target]++
			var meta struct {
				Observed float64 `json:"observed"`
				Node     string  `json:"node"`
			}
			must(t, json.Unmarshal([]byte(e.Meta), &meta))
			if e.Target == "alert_incident:inc_node" && (e.ActorID == "" || meta.Observed != 14 || meta.Node != "node-a") {
				t.Fatalf("audit entry %+v %s", e, e.Meta)
			}
		}
	}
	if len(targets) != 2 || targets["alert_incident:inc_node"] != 1 || targets["alert_incident:inc_svc"] != 1 {
		t.Fatalf("audit %v", targets)
	}
}
