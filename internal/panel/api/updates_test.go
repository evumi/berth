package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/updates"
)

func TestUpdatesRoutes(t *testing.T) {
	h, w, _ := p2Harness(t)
	// The public manifest answers that the panel is current.
	npm := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"schema":1,"tag_name":"v0.0.1","prerelease":false,"assets":[]}`))
	}))
	defer npm.Close()
	mgr := updates.New(updates.Config{Version: "v0.0.1", DataDir: t.TempDir(), ReleaseURL: npm.URL, HTTP: npm.Client()},
		updates.Deps{Store: h.db, Nodes: h.db.System(),
			Audit: func(ctx context.Context, actor, action, target string, meta map[string]any) {
				orgID, _ := h.db.System().FirstOrgID(ctx)
				must(t, audit.Record(ctx, h.db.Org(orgID), actor, action, target, meta))
			}})

	c := w.owner
	member := h.login("member@example.com", "member password")
	// Not configured: 503 for admins.
	c.must(503, "GET", "/updates", nil, nil)
	h.s.d.Updates = mgr

	// Platform admins only: a member of the platform org gets 403 on every route.
	for _, r := range []struct{ method, path string }{
		{"GET", "/updates"}, {"POST", "/updates/check"}, {"PATCH", "/updates/settings"},
		{"POST", "/updates/upgrade"}, {"POST", "/updates/agents"},
	} {
		if got := member.do(r.method, r.path, map[string]any{}); got.status != 403 {
			t.Errorf("member %s %s = %d", r.method, r.path, got.status)
		}
	}

	var st updates.Status
	c.must(200, "GET", "/updates", nil, &st)
	if st.Current != "v0.0.1" || st.Settings.ReleaseURL != npm.URL || st.Nodes == nil {
		t.Fatalf("%+v", st)
	}
	c.must(200, "POST", "/updates/check", nil, &st)
	if st.Latest != "v0.0.1" || st.Available {
		t.Fatalf("check %+v", st)
	}

	for _, route := range []struct{ method, path string }{{"PUT", "/updates/token"}, {"DELETE", "/updates/token"}, {"GET", "/updates/github-installations"}} {
		c.must(404, route.method, route.path, nil, nil)
	}
	c.must(422, "PATCH", "/updates/settings", map[string]any{"app_installation_id": 42}, nil)
	resp := c.do("PATCH", "/updates/settings", map[string]any{"window_end": "5am"})
	if resp.status != 422 || !strings.Contains(string(resp.body), `"field":"window_end"`) {
		t.Fatalf("%d %s", resp.status, resp.body)
	}
	c.must(200, "PATCH", "/updates/settings", map[string]any{"auto_upgrade": true, "window_start": "02:00"}, &st)
	if !st.Settings.AutoUpgrade || st.Settings.WindowStart != "02:00" || st.Settings.WindowEnd != "05:00" {
		t.Fatalf("%+v", st.Settings)
	}
	// Nothing to upgrade to.
	c.must(409, "POST", "/updates/upgrade", map[string]any{"version": "v0.0.2"}, nil)
	c.must(422, "POST", "/updates/upgrade", map[string]any{}, nil)
	c.must(422, "POST", "/updates/agents", map[string]any{"node_ids": []string{"nod_nope"}}, nil)
}

func TestUpdatesAudited(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	mgr := updates.New(updates.Config{Version: "v0.0.1", DataDir: t.TempDir(), ReleaseURL: "https://127.0.0.1:1"},
		updates.Deps{Store: h.db, Nodes: h.db.System(),
			Audit: func(ctx context.Context, actor, action, target string, meta map[string]any) {
				orgID, _ := h.db.System().FirstOrgID(ctx)
				must(t, audit.Record(ctx, h.db.Org(orgID), actor, action, target, meta))
			}})
	h.s.d.Updates = mgr
	w.owner.must(200, "PATCH", "/updates/settings", map[string]any{"prerelease": true}, nil)
	entries, err := h.db.Org(w.orgA).AuditLog(ctx, 50, store.AuditCursor{})
	must(t, err)
	got := map[string]bool{}
	for _, e := range entries {
		got[e.Action] = true
		if strings.Contains(fmt.Sprintf("%+v", e), "ghp_abcdefghij") {
			t.Fatal("token in the audit log")
		}
	}
	if !got["update.settings"] {
		t.Fatalf("audit %v", got)
	}
}
