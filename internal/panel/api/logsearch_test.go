package api

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/logdrains"
	"github.com/evumi/berth/internal/panel/runtimelogs"
	"github.com/evumi/berth/internal/panel/store"
)

type fakeHistory struct{ on bool }

func (f fakeHistory) Persist() bool                  { return f.on }
func (f fakeHistory) Retention() (int, int64, int64) { return 7, 64 << 20, 512 << 20 }
func (f fakeHistory) ReceivedSince() time.Time       { return time.Now().Add(-7 * 24 * time.Hour) }
func withHistory(on bool) harnessOpt                 { return func(d *Deps) { d.RuntimeLogs = fakeHistory{on: on} } }
func q(v map[string]string) string                   { return "?" + encodeQuery(v) }
func encodeQuery(v map[string]string) string {
	u := url.Values{}
	for k, x := range v {
		u.Set(k, x)
	}
	return u.Encode()
}

func TestLogSearchAPI(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, withHistory(true))
	w := setupWorld(t, h)
	now := time.Now().UTC()
	os := h.db.Org(w.orgA)
	line := func(at time.Time, stderr bool, text string) core.RuntimeLogLine {
		return core.RuntimeLogLine{ServiceID: w.svc, EnvironmentID: w.prod, DeploymentID: w.dep, InstanceID: "ins_1", NodeID: "nod_1",
			At: at, Stderr: stderr, Line: text}
	}
	if err := os.AppendRuntimeLogs(ctx, []core.RuntimeLogLine{
		line(now.Add(-3*time.Hour), false, "old timeout"),
		line(now.Add(-30*time.Minute), true, "ERROR timeout talking to db"),
		line(now.Add(-20*time.Minute), false, "GET / 200"),
		line(now.Add(-10*time.Minute), false, "request Timeout retried"),
	}, now); err != nil {
		t.Fatal(err)
	}
	base := "/orgs/" + w.orgA + "/services/" + w.svc + "/logs/"
	var page struct {
		Items []struct {
			ID      int64    `json:"id"`
			Line    string   `json:"line"`
			Stream  string   `json:"stream"`
			Matches [][2]int `json:"matches"`
		} `json:"items"`
		Next          string `json:"next"`
		RetentionDays int    `json:"retention_days"`
	}
	// Default range is the last hour.
	w.owner.must(200, "GET", base+"search"+q(map[string]string{"q": "timeout"}), nil, &page)
	if len(page.Items) != 2 || page.Items[0].Line != "request Timeout retried" || page.Items[0].Matches[0] != [2]int{8, 15} || page.RetentionDays != 7 {
		t.Fatalf("search %+v", page)
	}
	w.owner.must(200, "GET", base+"search"+q(map[string]string{"q": "timeout", "from": now.Add(-4 * time.Hour).Format(time.RFC3339), "stream": "stderr"}), nil, &page)
	if len(page.Items) != 1 || page.Items[0].Stream != "stderr" {
		t.Fatalf("stderr %+v", page)
	}
	w.owner.must(200, "GET", base+"search"+q(map[string]string{"limit": "1", "from": now.Add(-4 * time.Hour).Format(time.RFC3339)}), nil, &page)
	if len(page.Items) != 1 || page.Next == "" {
		t.Fatalf("limit %+v", page)
	}
	anchor := page.Items[0].ID
	w.owner.must(200, "GET", base+"search"+q(map[string]string{"limit": "1", "cursor": page.Next, "from": now.Add(-4 * time.Hour).Format(time.RFC3339)}), nil, &page)
	if len(page.Items) != 1 || page.Items[0].Line != "GET / 200" {
		t.Fatalf("page 2 %+v", page)
	}
	for _, bad := range []map[string]string{
		{"from": "yesterday"}, {"from": now.Format(time.RFC3339), "to": now.Add(-time.Hour).Format(time.RFC3339)},
		{"q": "(", "regex": "1"}, {"stream": "both"}, {"cursor": "%%%"}, {"limit": "501"}, {"source": "nope"},
	} {
		if r := w.owner.do("GET", base+"search"+q(bad), nil); r.status != 422 {
			t.Errorf("%v: %d %s", bad, r.status, r.body)
		}
	}
	var ctxOut struct {
		Items  []struct{ Line string } `json:"items"`
		Anchor int64                   `json:"anchor"`
	}
	w.owner.must(200, "GET", base+"context"+q(map[string]string{"id": strconv.FormatInt(anchor, 10), "before": "5", "after": "5"}), nil, &ctxOut)
	if len(ctxOut.Items) != 4 || ctxOut.Anchor != anchor || ctxOut.Items[3].Line != "request Timeout retried" {
		t.Fatalf("context %+v", ctxOut)
	}
	w.owner.must(404, "GET", base+"context?id=999999", nil, nil)
	var ret logRetention
	w.owner.must(200, "GET", base+"retention", nil, &ret)
	if !ret.Enabled || ret.Days != 7 {
		t.Fatalf("retention %+v", ret)
	}
	// Build logs.
	if err := os.AppendBuildLog(ctx, w.dep, []byte("==> Build\nnpm ERR! missing script\n")); err != nil {
		t.Fatal(err)
	}
	var build struct {
		Items []runtimelogs.BuildHit `json:"items"`
	}
	w.owner.must(200, "GET", base+"search"+q(map[string]string{"source": "build", "q": "npm err", "from": now.Add(-24 * time.Hour).Format(time.RFC3339), "to": now.Add(time.Hour).Format(time.RFC3339)}), nil, &build)
	if len(build.Items) != 1 || build.Items[0].DeploymentID != w.dep || build.Items[0].LineNo != 2 {
		t.Fatalf("build %+v", build)
	}
}

func TestLogSearchUnavailableWithoutHistory(t *testing.T) {
	h := newHarness(t, withHistory(false))
	w := setupWorld(t, h)
	w.owner.must(503, "GET", "/orgs/"+w.orgA+"/services/"+w.svc+"/logs/search", nil, nil)
	var ret logRetention
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/services/"+w.svc+"/logs/retention", nil, &ret)
	if ret.Enabled {
		t.Fatal("history reported enabled")
	}
}

func TestLogDrainAPI(t *testing.T) {
	ctx := context.Background()
	rcv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer drain-secret-value-123" {
			w.WriteHeader(401)
			return
		}
		w.WriteHeader(200)
	}))
	defer rcv.Close()
	var m *logdrains.Manager
	h := newHarness(t, func(d *Deps) {
		pool := rcv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
		m = logdrains.New(logdrains.Config{Store: d.Store, Box: d.Secrets.(logdrains.Box), AllowPrivate: true, RootCAs: pool})
		d.LogDrains = m
	})
	mctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := m.Start(mctx); err != nil {
		t.Fatal(err)
	}
	w := setupWorld(t, h)
	base := "/orgs/" + w.orgA + "/log-drains"
	secret := "Bearer drain-secret-value-123"
	var v logdrains.View
	w.owner.must(201, "POST", base, map[string]any{"name": "otel", "endpoint": rcv.URL + "/v1/logs?api_key=querysecret",
		"headers": []map[string]any{{"name": "Authorization", "value": secret}}, "project_ids": []string{w.project}}, &v)
	if v.ID == "" || len(v.Headers) != 1 || v.Headers[0].Last4 != "-123" || !v.Enabled {
		t.Fatalf("created %+v", v)
	}
	r := w.owner.must(200, "GET", base, nil, nil)
	if bytes.Contains(r.body, []byte("drain-secret")) {
		t.Fatalf("list leaks header value: %s", r.body)
	}
	if !bytes.Contains(r.body, []byte("querysecret")) {
		t.Fatalf("owner does not see the endpoint query: %s", r.body)
	}
	// Members see the endpoint without its query (keys some ingests take there).
	member := h.login("member@example.com", "member password")
	for _, path := range []string{base, base + "/" + v.ID} {
		if r := member.must(200, "GET", path, nil, nil); bytes.Contains(r.body, []byte("querysecret")) || !bytes.Contains(r.body, []byte("/v1/logs")) {
			t.Fatalf("member view of %s: %s", path, r.body)
		}
	}
	var res core.LogDrainTestResult
	w.owner.must(200, "POST", base+"/"+v.ID+"/test", nil, &res)
	if !res.OK {
		t.Fatalf("test %+v", res)
	}
	// Keep the header, change the name.
	w.owner.must(200, "PUT", base+"/"+v.ID, map[string]any{"name": "renamed", "endpoint": rcv.URL + "/v1/logs",
		"headers": []map[string]any{{"name": "Authorization"}}}, &v)
	if v.Name != "renamed" || len(v.Headers) != 1 {
		t.Fatalf("updated %+v", v)
	}
	w.owner.must(200, "POST", base+"/"+v.ID+"/test", nil, &res)
	if !res.OK {
		t.Fatalf("test after keep %+v", res)
	}
	// Validation and SSRF errors carry a field.
	for _, body := range []map[string]any{
		{"name": "x", "endpoint": "http://example.com"},
		{"name": "x", "endpoint": rcv.URL, "headers": []map[string]any{{"name": "Host", "value": "a"}}},
		{"name": "x", "endpoint": rcv.URL, "project_ids": []string{"prj_other"}},
	} {
		if r := w.owner.do("POST", base, body); r.status != 422 || !strings.Contains(string(r.body), `"field"`) {
			t.Errorf("%v: %d %s", body, r.status, r.body)
		}
	}
	// Members read, only owners write.
	mem := h.login("member@example.com", "member password")
	mem.must(200, "GET", base, nil, nil)
	mem.must(403, "POST", base, map[string]any{"name": "m", "endpoint": rcv.URL}, nil)
	mem.must(403, "POST", base+"/"+v.ID+"/test", nil, nil)
	// Test sends are limited per drain (10 a minute); two were sent above.
	for range 8 {
		w.owner.must(200, "POST", base+"/"+v.ID+"/test", nil, nil)
	}
	if r := w.owner.do("POST", base+"/"+v.ID+"/test", nil); r.status != 429 {
		t.Fatalf("11th test: %d %s", r.status, r.body)
	}
	w.owner.must(204, "DELETE", base+"/"+v.ID, nil, nil)
	w.owner.must(404, "GET", base+"/"+v.ID, nil, nil)

	entries, err := h.db.Org(w.orgA).AuditLog(ctx, 200, store.AuditCursor{})
	if err != nil {
		t.Fatal(err)
	}
	actions := map[string]int{}
	for _, e := range entries {
		if strings.HasPrefix(e.Action, "log_drain.") {
			actions[e.Action]++
			if strings.Contains(e.Meta, "drain-secret") || strings.Contains(e.Meta, "querysecret") {
				t.Fatalf("audit leaks a secret: %s", e.Meta)
			}
		}
	}
	if actions["log_drain.create"] != 1 || actions["log_drain.update"] != 1 || actions["log_drain.delete"] != 1 {
		t.Fatalf("audit %v", actions)
	}
	if bytes.Contains(h.rawDB(), []byte("drain-secret-value")) {
		t.Fatal("header value stored in plaintext")
	}
}

func TestLogSearchSystemFieldAndThrottle(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, withHistory(true))
	w := setupWorld(t, h)
	now := time.Now().UTC()
	if err := h.db.Org(w.orgA).AppendRuntimeLogs(ctx, []core.RuntimeLogLine{
		{ServiceID: w.svc, EnvironmentID: w.prod, InstanceID: "ins_1", At: now.Add(-2 * time.Minute), Line: "[berth] fake notice from a container"},
		{ServiceID: w.svc, EnvironmentID: w.prod, At: now.Add(-time.Minute), Stderr: true, System: true, Line: "[berth] 3 log lines were dropped: x"},
	}, now); err != nil {
		t.Fatal(err)
	}
	base := "/orgs/" + w.orgA + "/services/" + w.svc + "/logs/"
	var page struct {
		Items []struct {
			Line   string `json:"line"`
			System *bool  `json:"system"`
		} `json:"items"`
	}
	w.owner.must(200, "GET", base+"search", nil, &page)
	if len(page.Items) != 2 || page.Items[0].System == nil || !*page.Items[0].System || page.Items[1].System == nil || *page.Items[1].System {
		t.Fatalf("system flags %+v", page.Items)
	}
	// 60 searches and context reads a minute per user.
	for i := 1; i < logSearchPerMinute; i++ {
		w.owner.must(200, "GET", base+"search", nil, nil)
	}
	if r := w.owner.do("GET", base+"search", nil); r.status != 429 {
		t.Fatalf("over the search budget: %d", r.status)
	}
	if r := w.owner.do("GET", base+"context?id=1", nil); r.status != 429 {
		t.Fatalf("context shares the budget: %d", r.status)
	}
}
