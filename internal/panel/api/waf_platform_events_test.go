package api

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

type platformWAFEventsView struct {
	Items []struct {
		core.WAFEvent
		OrgName         string `json:"org_name"`
		ProjectName     string `json:"project_name"`
		ServiceName     string `json:"service_name"`
		EnvironmentName string `json:"environment_name"`
	} `json:"items"`
	Next string `json:"next"`
}

func (v platformWAFEventsView) ids() []string {
	out := []string{}
	for _, e := range v.Items {
		out = append(out, e.ID)
	}
	return out
}

// seedWAFEvent stores one event the way ingestEvents would: an ID that starts with the time.
func seedWAFEvent(t *testing.T, h *harness, org, project, env, svc string, at time.Time, action, req string) string {
	t.Helper()
	e := core.WAFEvent{ID: fmt.Sprintf("%020d-%s", at.UnixNano(), req), At: at, RequestID: req, OrgID: org, ProjectID: project, EnvironmentID: env, ServiceID: svc,
		Host: "app.example.com", Method: "GET", ClientIP: "203.0.113.7", Action: action, Matches: []core.WAFMatch{{RuleID: 942100}}}
	if err := h.db.Org(org).AddWAFEvents(context.Background(), []core.WAFEvent{e}); err != nil {
		t.Fatal(err)
	}
	return e.ID
}

func TestPlatformWAFEvents(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.WAF = fakeWAFManager{}
	var orgB core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Beta Inc"}, &orgB)
	var proj struct {
		Project core.Project     `json:"project"`
		Env     core.Environment `json:"production_environment"`
	}
	w.owner.must(201, "POST", "/orgs/"+orgB.ID+"/projects", map[string]string{"name": "Blog"}, &proj)
	var svcB core.Service
	w.owner.must(201, "POST", "/orgs/"+orgB.ID+"/projects/"+proj.Project.ID+"/services", map[string]any{
		"name": "site", "source": map[string]any{"type": "image", "image": "nginx:1.27"}, "port": 80, "public": true}, &svcB)

	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	// Interleaved by time across the two orgs: A at +0,+2,+4,+6 and B at +1,+3,+5.
	var a, b []string
	for i := range 4 {
		action := []string{"block", "log"}[i%2]
		a = append(a, seedWAFEvent(t, h, w.orgA, w.project, w.prod, w.svc, base.Add(time.Duration(2*i)*time.Minute), action, fmt.Sprintf("a%d", i)))
	}
	for i := range 3 {
		b = append(b, seedWAFEvent(t, h, orgB.ID, proj.Project.ID, proj.Env.ID, svcB.ID, base.Add(time.Duration(2*i+1)*time.Minute), "block", fmt.Sprintf("b%d", i)))
	}
	newestFirst := []string{a[3], b[2], a[2], b[1], a[1], b[0], a[0]}

	get := func(c *client, query url.Values) platformWAFEventsView {
		var v platformWAFEventsView
		c.must(200, "GET", "/platform/waf/events?"+query.Encode(), nil, &v)
		return v
	}

	t.Run("merged in time order with names", func(t *testing.T) {
		v := get(w.owner, nil)
		if !slices.Equal(v.ids(), newestFirst) || v.Next != "" {
			t.Fatalf("ids %v next %q", v.ids(), v.Next)
		}
		first, second := v.Items[0], v.Items[1]
		if first.OrgID != w.orgA || first.OrgName != "Acme Inc" || first.ProjectName != "Shop" || first.ServiceName != "Web Frontend" || first.EnvironmentName == "" {
			t.Fatalf("org A item %+v", first)
		}
		if second.OrgID != orgB.ID || second.OrgName != "Beta Inc" || second.ProjectName != "Blog" || second.ServiceName != "site" {
			t.Fatalf("org B item %+v", second)
		}
	})

	t.Run("paging has no duplicates or gaps", func(t *testing.T) {
		for _, limit := range []string{"1", "2", "3", "7", "8"} {
			var got []string
			before := ""
			for range 10 {
				q := url.Values{"limit": {limit}}
				if before != "" {
					q.Set("before", before)
				}
				v := get(w.owner, q)
				got = append(got, v.ids()...)
				if v.Next == "" {
					break
				}
				before = v.Next
			}
			if !slices.Equal(got, newestFirst) {
				t.Fatalf("limit %s: %v want %v", limit, got, newestFirst)
			}
		}
	})

	for _, tc := range []struct {
		name  string
		query url.Values
		want  []string
	}{
		{"action block", url.Values{"action": {"block"}}, []string{b[2], a[2], b[1], b[0], a[0]}},
		{"action log", url.Values{"action": {"log"}}, []string{a[3], a[1]}},
		{"org B", url.Values{"org": {orgB.ID}}, []string{b[2], b[1], b[0]}},
		{"request id", url.Values{"request_id": {"b1"}}, []string{b[1]}},
		{"org and action", url.Values{"org": {w.orgA}, "action": {"block"}}, []string{a[2], a[0]}},
		{"unknown org", url.Values{"org": {"org_does_not_exist"}}, []string{}},
		{"unknown request id", url.Values{"request_id": {"nope"}}, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if v := get(w.owner, tc.query); !slices.Equal(v.ids(), tc.want) {
				t.Fatalf("got %v want %v", v.ids(), tc.want)
			}
		})
	}

	t.Run("invalid parameters", func(t *testing.T) {
		for _, q := range []string{"action=allow", "limit=0", "limit=201", "limit=x"} {
			if r := w.owner.do("GET", "/platform/waf/events?"+q, nil); r.status != 422 {
				t.Fatalf("%s: %d %s", q, r.status, r.body)
			}
		}
	})

	t.Run("no-store", func(t *testing.T) {
		r := w.owner.must(200, "GET", "/platform/waf/events", nil, nil)
		if r.header.Get("Cache-Control") != "no-store" {
			t.Fatalf("cache control %q", r.header.Get("Cache-Control"))
		}
	})

	t.Run("admin only", func(t *testing.T) {
		h.client().must(401, "GET", "/platform/waf/events", nil, nil)
		h.login("member@example.com", "member "+"pass"+"word").must(403, "GET", "/platform/waf/events", nil, nil)
	})

	t.Run("unavailable", func(t *testing.T) {
		h.s.d.WAF = nil
		w.owner.must(503, "GET", "/platform/waf/events", nil, nil)
	})
}
