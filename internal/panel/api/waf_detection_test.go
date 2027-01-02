package api

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/waf"
)

// fakeDetector is a platform with the WAF off, one node that runs detection and one too old to.
type fakeDetector struct {
	fakeWAFManager
	kicks int
}

func (*fakeDetector) ScanGroups(string, string) []core.WAFScanGroup {
	return []core.WAFScanGroup{{Class: core.WAFScanSSRF, Clients: 6, Nodes: 2}}
}
func (*fakeDetector) DetectionNodes(context.Context) ([]waf.DetectionNode, error) {
	return []waf.DetectionNode{{Node: "n1", State: waf.DetectionOK}, {Node: "n2", State: waf.DetectionUnsupported}}, nil
}
func (*fakeDetector) DetectionUnsupported(context.Context) ([]string, error) {
	return []string{"n2"}, nil
}
func (f *fakeDetector) KickDetections() { f.kicks++ }
func (*fakeDetector) ReleaseBan(ctx context.Context, os store.OrgStore, id, by string) (*core.WAFDetection, []string, error) {
	d, err := os.ReleaseWAFDetection(ctx, id, by, time.Now())
	return d, nil, err
}

func TestWAFDetectionSettings(t *testing.T) {
	h, w, _ := p2Harness(t)
	f := &fakeDetector{}
	h.s.d.WAF = f
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/waf"
	type view struct {
		Settings core.WAFSettings `json:"settings"`
		Warning  string           `json:"detection_warning"`
	}
	var v view
	w.owner.must(200, "GET", base, nil, &v)
	if v.Settings.Production.Detection == nil || v.Settings.Production.Detection.Mode != core.WAFDetectObserve || v.Settings.Previews.Detection.BanScore != 100 {
		t.Fatalf("the default must be observe: %+v", v.Settings.Production.Detection)
	}
	if !strings.Contains(v.Warning, "1 ingress node") {
		t.Fatalf("an old agent is not mentioned: %q", v.Warning)
	}
	put := func(d map[string]any) map[string]any {
		return map[string]any{"production": map[string]any{"detection": d}}
	}
	// The platform WAF is off here: detection does not need it. Absent fields keep their value.
	w.owner.must(200, "PUT", base, put(map[string]any{"mode": "enforce", "weights": map[string]int{"auth": 3}, "allow_ips": []string{"198.51.100.7"}}), nil)
	v = view{}
	w.owner.must(200, "PUT", base, put(map[string]any{"ban_minutes": 20}), &v)
	p := v.Settings.Production.Detection
	if p.Mode != core.WAFDetectEnforce || p.BanMinutes != 20 || p.Weights["auth"] != 3 || p.Weights["probe"] != 8 || len(p.AllowIPs) != 1 || v.Settings.Previews.Detection.Mode != core.WAFDetectObserve || v.Settings.Production.Enabled {
		t.Fatalf("merged = %+v", p)
	}
	if f.kicks != 2 {
		t.Errorf("the bans in force were reviewed %d times, want 2", f.kicks)
	}
	for name, d := range map[string]map[string]any{
		"ban_score": {"ban_score": 50}, "mode": {"mode": "always"}, "weights": {"weights": map[string]int{"user_agent": 5}},
		"allow_ips": {"allow_ips": []string{"0.0.0.0/0"}}, "exempt_paths": {"exempt_paths": []string{"/"}}, "max_ban_minutes": {"max_ban_minutes": 100000}, "group_clients": {"group_clients": 1},
	} {
		if r := w.owner.do("PUT", base, put(d)); r.status != 422 || !strings.Contains(string(r.body), "detection."+name) {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
	var s view
	w.owner.must(200, "PUT", base, map[string]any{"production": map[string]any{"ssrf": "block"}}, &s)
	if s.Settings.Production.SSRF != core.WAFSSRFBlock || s.Settings.Previews.SSRF != "" || s.Settings.Production.Detection.BanMinutes != 20 {
		t.Errorf("ssrf = %+v", s.Settings)
	}
	if r := w.owner.do("PUT", base, map[string]any{"production": map[string]any{"ssrf": "deny"}}); r.status != 422 {
		t.Errorf("an unknown ssrf mode: %d", r.status)
	}
	// Turning the engine on still needs the platform.
	if r := w.owner.do("PUT", base, map[string]any{"production": map[string]any{"enabled": true}}); r.status != 409 {
		t.Errorf("enabling the WAF with the platform off: %d", r.status)
	}
	// A project whose WAF was on when the platform's was turned off can still set what needs no engine.
	if _, err := h.db.Org(w.orgA).UpdateWAFSettings(context.Background(), w.project, func(c *core.WAFSettings) error { c.Production.Enabled = true; return nil }); err != nil {
		t.Fatal(err)
	}
	check := map[string]any{"production": map[string]any{"attack_mode": map[string]any{"enabled": true}}}
	w.owner.must(200, "PUT", base, check, &s)
	if am := s.Settings.Production.AttackMode; am == nil || !am.Enabled || am.Difficulty != core.AttackModeDefaultDifficulty {
		t.Errorf("attack_mode = %+v", am)
	}
	if r := w.owner.do("PUT", base, map[string]any{"production": map[string]any{"paranoia": 2}}); r.status != 409 {
		t.Errorf("an engine setting with the platform off: %d", r.status)
	}
	org := put(map[string]any{"ban_scope": "organization"})
	w.owner.must(200, "PUT", base, org, nil)
}

func TestApplyDetectionNeedsAnOwnerForTheOrganization(t *testing.T) {
	org := core.DefaultWAFSettings()
	org.Previews.Detection = &core.WAFDetectionPolicy{BanScope: core.WAFBanOrganization}
	for _, c := range []struct {
		name string
		cur  core.WAFSettings
		role core.Role
		ok   bool
	}{{"member", core.DefaultWAFSettings(), core.RoleMember, false}, {"owner", core.DefaultWAFSettings(), core.RoleOwner, true}, {"member keeps what an owner set", org, core.RoleMember, true}} {
		next := org
		if err := applyDetection(c.cur, &next, c.role); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

func TestWAFDetectionListAndRelease(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.WAF = &fakeDetector{}
	ctx := context.Background()
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/waf/detections"
	os := h.db.Org(w.orgA)
	until := time.Now().Add(time.Hour)
	ban := func(id, scope, scopeID string) {
		if err := os.PutWAFDetection(ctx, core.WAFDetection{ID: id, OrgID: w.orgA, ProjectID: w.project, EnvironmentID: w.prod, ServiceID: w.svc, Host: "shop.example.com", Nodes: []string{"n1"},
			Client: "203.0.113.66", Level: core.WAFLevelBan, Scope: scope, ScopeID: scopeID, Score: 110, Signals: []core.WAFDetectionSignal{{Kind: "probe", Count: 5, Points: 40}},
			Strike: 1, StartedAt: time.Now(), UpdatedAt: time.Now(), ExpiresAt: &until}); err != nil {
			t.Fatal(err)
		}
	}
	ban("1", core.WAFBanEnvironment, w.prod)
	ban("2", core.WAFBanOrganization, w.orgA)
	var other struct {
		Project core.Project `json:"project"`
	}
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects", map[string]string{"name": "Other"}, &other)
	otherBase := "/orgs/" + w.orgA + "/projects/" + other.Project.ID + "/waf/detections"
	type page struct {
		Items []detectionView     `json:"items"`
		Next  string              `json:"next_before"`
		Nodes []waf.DetectionNode `json:"nodes"`
	}
	var p page
	w.owner.must(200, "GET", base+"?active=1&limit=1&env="+w.prod, nil, &p)
	if len(p.Items) != 1 || p.Items[0].ID != "2" || p.Next != "2" || p.Items[0].Foreign || len(p.Nodes) != 2 || p.Nodes[1].State != "unsupported" {
		t.Fatalf("%+v", p)
	}
	// The other project sees the organization's ban, and nothing of where it started.
	r := w.owner.must(200, "GET", otherBase, nil, nil)
	if s := string(r.body); !strings.Contains(s, `"foreign":true`) || strings.Contains(s, w.project) || strings.Contains(s, "shop.example.com") || strings.Contains(s, `"id":"1"`) {
		t.Fatalf("%s", s)
	}
	for _, q := range []string{"?limit=0", "?level=high"} {
		if r := w.owner.do("GET", base+q, nil); r.status != 422 {
			t.Errorf("%s: %d", q, r.status)
		}
	}
	w.owner.must(404, "POST", otherBase+"/1/release", nil, nil)
	w.owner.must(404, "POST", base+"/nope/release", nil, nil)
	var d detectionView
	w.owner.must(200, "POST", base+"/1/release", nil, &d)
	if d.ReleasedAt == nil || d.ReleasedBy == "" {
		t.Fatalf("%+v", d)
	}
	w.owner.must(409, "POST", base+"/1/release", nil, nil)
	w.owner.must(200, "POST", otherBase+"/2/release", nil, nil)
}

type keyMaker struct{ fakeDetector }

func (*keyMaker) CreateEventKey(ctx context.Context, os store.OrgStore, envID, by string) (*store.WAFEventKey, string, error) {
	k := &store.WAFEventKey{ID: "wek_" + strconv.FormatInt(time.Now().UnixNano(), 36), EnvironmentID: envID, Cipher: []byte("sealed"), Nonce: []byte("n"), CreatedBy: by}
	return k, k.ID + ".the-secret", os.CreateWAFEventKey(ctx, k)
}

// The value is told once, when the key is made; environments of other projects are not found.
func TestWAFEventKeys(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.WAF = &keyMaker{}
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/waf/event-keys"
	in := map[string]string{"environment_id": w.prod}
	var k eventKeyView
	r := w.owner.must(201, "POST", base, in, &k)
	if !strings.HasSuffix(k.Key, ".the-secret") || k.EnvironmentID != w.prod || r.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("%+v %v", k, r.header)
	}
	if s := string(w.owner.must(200, "GET", base, nil, nil).body); !strings.Contains(s, k.ID) || strings.Contains(s, "the-secret") || strings.Contains(s, "sealed") {
		t.Fatal(s)
	}
	w.owner.must(201, "POST", base, in, nil)
	w.owner.must(409, "POST", base, in, nil)
	var other struct {
		Project core.Project `json:"project"`
	}
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects", map[string]string{"name": "Other"}, &other)
	otherBase := "/orgs/" + w.orgA + "/projects/" + other.Project.ID + "/waf/event-keys"
	w.owner.must(404, "POST", otherBase, in, nil)
	w.owner.must(404, "DELETE", otherBase+"/"+k.ID, nil, nil)
	w.owner.must(204, "DELETE", base+"/"+k.ID, nil, nil)
	w.owner.must(404, "DELETE", base+"/"+k.ID, nil, nil)
	log, err := h.db.Org(w.orgA).AuditLog(context.Background(), 50, store.AuditCursor{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(log)
	if s := string(b); !strings.Contains(s, "event_key_create") || !strings.Contains(s, "event_key_delete") || strings.Contains(s, "the-secret") {
		t.Fatal(s)
	}
}
