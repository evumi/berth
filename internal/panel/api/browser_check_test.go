package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

// checkManager has an old ingress node for the graded check.
type checkManager struct {
	fakeDetector
	old []string
}

func (m *checkManager) EdgeCheckV2Unsupported(context.Context) ([]string, error) { return m.old, nil }

func TestBrowserCheckSettings(t *testing.T) {
	h, w, _ := p2Harness(t)
	m := &checkManager{}
	h.s.d.WAF = m
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/waf"
	type view struct {
		Settings core.WAFSettings `json:"settings"`
		Pow      string           `json:"pow_warning"`
		Adaptive string           `json:"adaptive_warning"`
	}
	put := func(env string, am, detection map[string]any) map[string]any {
		e := map[string]any{}
		if am != nil {
			e["attack_mode"] = am
		}
		if detection != nil {
			e["detection"] = detection
		}
		return map[string]any{env: e}
	}
	on, off := map[string]any{"adaptive": "on"}, map[string]any{"mode": "off"}
	var v view
	w.owner.must(200, "PUT", base, put("production", map[string]any{"adaptive": "on", "difficulty": 19}, nil), &v)
	// Absent fields keep what was saved.
	w.owner.must(200, "PUT", base, put("production", map[string]any{"ttl_minutes": 60}, nil), &v)
	if a := v.Settings.Production.AttackMode; a.Adaptive != "on" || a.Difficulty != 19 || a.TTLMinutes != 60 || v.Pow != "" || v.Adaptive != "" {
		t.Fatalf("merged = %+v %q %q", a, v.Pow, v.Adaptive)
	}
	m.old = []string{"n2", "n3"}
	v = view{}
	w.owner.must(200, "GET", base, nil, &v)
	if v.Settings.Production.AttackMode.Adaptive != "on" || !strings.Contains(v.Pow, "2 ingress node") {
		t.Fatalf("held back without a word: %q", v.Pow)
	}
	// Turning detection off is not refused and says what follows; other settings stay savable.
	v = view{}
	w.owner.must(200, "PUT", base, put("production", nil, off), &v)
	if !strings.Contains(v.Adaptive, "off for production") {
		t.Fatalf("adaptive_warning = %q", v.Adaptive)
	}
	w.owner.must(200, "PUT", base, put("production", map[string]any{"adaptive": "on", "difficulty": 20}, nil), nil)
	// Turning it on without detection is refused, also in the request that turns detection off.
	w.owner.must(200, "PUT", base, put("previews", nil, off), nil)
	for _, body := range []map[string]any{put("previews", on, nil), put("previews", on, off)} {
		if r := w.owner.do("PUT", base, body); r.status != 422 || !strings.Contains(string(r.body), "attack_mode.adaptive") {
			t.Errorf("%v: %d %s", body, r.status, r.body)
		}
	}
	if r := w.owner.do("PUT", base, put("previews", map[string]any{"adaptive": "sometimes"}, nil)); r.status != 422 {
		t.Errorf("unknown adaptive: %d %s", r.status, r.body)
	}
	v = view{}
	w.owner.must(200, "PUT", base, put("production", map[string]any{"adaptive": "off"}, nil), &v)
	if a := v.Settings.Production.AttackMode; a.Adaptive != "" || a.Difficulty != 20 {
		t.Fatalf("off = %+v", a)
	}
}

func TestBrowserCheckRead(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.WAF = &fakeDetector{}
	// Held still, and close enough to the real time for the sessions to stay valid.
	now := time.Now().UTC().Truncate(time.Hour).Add(30 * time.Minute)
	h.s.d.Clock = func() time.Time { return now }
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/waf/browser-check"
	os := h.db.Org(w.orgA)
	envs, err := os.Environments(context.Background(), w.project)
	if err != nil {
		t.Fatal(err)
	}
	var prod string
	for _, e := range envs {
		if e.Kind == core.EnvProduction {
			prod = e.ID
		}
	}
	add := func(ago time.Duration, kind string, n int64) {
		t.Helper()
		err := os.AddBrowserCheckCounts(context.Background(), []core.BrowserCheckCount{{EnvironmentID: prod, Hour: now.Add(-ago), Kind: kind, Count: n}})
		if err != nil {
			t.Fatal(err)
		}
	}
	var v browserCheckView
	w.owner.must(200, "GET", base, nil, &v)
	if v.Range != "7d" || v.Env != "production" || v.Mode != "off" || v.Since != nil || len(v.Items) != 7 || v.Last7d.ObservedDays != 0 || v.Total[core.CheckPages] != 0 || len(v.Total) != len(core.CheckKinds()) {
		t.Fatalf("empty = %+v", v)
	}
	add(0, core.CheckPages, 1)
	add(23*time.Hour, core.CheckPages, 2)
	add(24*time.Hour, core.CheckPages, 4)
	add(5*24*time.Hour, core.CheckPages, 8)
	add(20*24*time.Hour, core.CheckPages, 16)
	add(40*24*time.Hour, core.CheckPages, 32)
	// Only whole days of the last two weeks on which "observe" ran count as observed.
	for _, days := range []int{0, 1, 2, 9, 20} {
		add(time.Duration(days)*24*time.Hour, core.CheckObserved, 1)
	}
	for _, tt := range []struct {
		name  string
		query string
		items int
		total int64
		last  time.Time
	}{
		{"by hour", "?range=24h", 24, 3, now.Truncate(time.Hour)},
		{"a week by day", "?range=7d", 7, 15, now.Truncate(24 * time.Hour)},
		{"a month by day", "?env=production&range=30d", 30, 31, now.Truncate(24 * time.Hour)},
		{"previews", "?env=previews&range=30d", 30, 0, now.Truncate(24 * time.Hour)},
	} {
		v = browserCheckView{}
		w.owner.must(200, "GET", base+tt.query, nil, &v)
		var sum int64
		for _, i := range v.Items {
			sum += i.Counts[core.CheckPages]
		}
		if len(v.Items) != tt.items || sum != tt.total || v.Total[core.CheckPages] != tt.total || !v.Items[len(v.Items)-1].At.Equal(tt.last) {
			t.Errorf("%s: %d items, sum %d, total %d, last %v", tt.name, len(v.Items), sum, v.Total[core.CheckPages], v.Items[len(v.Items)-1].At)
		}
		if tt.name != "previews" && (v.Last7d.Total[core.CheckPages] != 15 || v.Last7d.ObservedDays != 3) {
			t.Errorf("%s: last7d = %+v", tt.name, v.Last7d)
		}
	}
	for _, q := range []string{"?range=90d", "?env=staging"} {
		if r := w.owner.do("GET", base+q, nil); r.status != 422 {
			t.Errorf("%s: %d", q, r.status)
		}
	}
	// Viewers read it; another org's project is not found.
	w.owner.must(200, "PATCH", "/orgs/"+w.orgA+"/members/"+w.member, map[string]string{"role": "viewer"}, nil)
	h.login("member@example.com", "member password").must(200, "GET", base, nil, nil)
	h.createUser("b@example.com", "b password!")
	b := h.login("b@example.com", "b password!")
	var orgB core.Org
	b.must(201, "POST", "/orgs", map[string]string{"name": "Bravo"}, &orgB)
	for _, org := range []string{orgB.ID, w.orgA} {
		if r := b.do("GET", "/orgs/"+org+"/projects/"+w.project+"/waf/browser-check", nil); r.status != 404 {
			t.Errorf("other org: %d %s", r.status, r.body)
		}
	}
}
