package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/evumi/berth/cli/catalog"
)

func defaultsFunc(m map[string]string) func(context.Context) map[string]string {
	return func(context.Context) map[string]string { return m }
}

func TestSessionEnvironmentIsNeverDropped(t *testing.T) {
	body := ""
	f := &fakeDoer{do: func(r *catalog.Request) (*Response, error) {
		body = string(r.Body)
		return jsonResponse(`{}`), nil
	}}
	cs := connect(t, Options{Doer: f, Defaults: defaultsFunc(map[string]string{"org": "org_1", "service": "svc_1", "env": "env_staging"})})
	res, text := callTool(t, cs, toolWrite, map[string]any{"command": "service backup", "args": map[string]any{"service": "svc_2"}})
	if res.IsError {
		t.Fatal(text)
	}
	if reqs := f.requests(); len(reqs) != 1 || !strings.Contains(reqs[0], "/svc_2/") || !strings.Contains(body, "env_staging") {
		t.Fatalf("backup ran without the session environment: %v %s", reqs, body)
	}
}

func TestLinkedDefaults(t *testing.T) {
	linked := map[string]string{"org": "org_1", "project": "prj_1", "service": "svc_1", "env": "env_staging"}
	for _, tc := range []struct {
		name, tool, command string
		args                map[string]any
		pinned              map[string]string
		want                string // the request, or "" for a refusal
	}{
		{"fills a read", toolRead, "domain list", nil, nil, "GET /orgs/org_1/services/svc_1/domains?environment=env_staging"},
		{"no environment for another service", toolRead, "domain list", map[string]any{"service": "svc_2"}, nil, "GET /orgs/org_1/services/svc_2/domains"},
		{"nothing for another organization", toolRead, "domain list", map[string]any{"org": "org_2"}, nil, ""},
		{"never a destructive target", toolWrite, "service delete", nil, nil, ""},
		{"never a project to delete", toolWrite, "project delete", nil, nil, ""},
		{"explicit destructive target", toolWrite, "service delete", map[string]any{"service": "svc_1"}, nil, "DELETE /orgs/org_1/services/svc_1"},
		{"session service is explicit", toolWrite, "service delete", nil, map[string]string{"service": "svc_9"}, "DELETE /orgs/org_1/services/svc_9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeDoer{}
			cs := connect(t, Options{Doer: f, Defaults: defaultsFunc(tc.pinned), Linked: defaultsFunc(linked)})
			args := tc.args
			if args == nil {
				args = map[string]any{}
			}
			res, text := callTool(t, cs, tc.tool, map[string]any{"command": tc.command, "args": args})
			got := strings.Join(f.requests(), " ")
			if got != tc.want || res.IsError != (tc.want == "") {
				t.Fatalf("sent %q, want %q (%s)", got, tc.want, text)
			}
		})
	}
	t.Run("static publish", func(t *testing.T) {
		f := &fakeDoer{}
		cs := connect(t, Options{Doer: f, Linked: defaultsFunc(linked)})
		files := []any{map[string]any{"path": "index.html", "content": "x"}}
		if res, text := callTool(t, cs, toolPublishStatic, map[string]any{"files": files, "wait": false}); !res.IsError || !strings.Contains(text, "explicit service") || len(f.requests()) != 0 {
			t.Fatalf("published over the linked service: %v %s", f.requests(), text)
		}
	})
	t.Run("search does not advertise the target", func(t *testing.T) {
		s := &server{opts: Options{Defaults: defaultsFunc(nil), Linked: defaultsFunc(linked)}}
		defaults := s.commandDefaults(t.Context())
		del, _ := catalog.Lookup("service delete")
		get, _ := catalog.Lookup("service get")
		if defaults(del)["service"] != "" || defaults(get)["service"] != "svc_1" {
			t.Fatalf("delete %v, get %v", defaults(del), defaults(get))
		}
	})
}

func TestOverviewReportsWhatItLeftOut(t *testing.T) {
	list := func(prefix string, n int) *Response {
		items := make([]string, n)
		for i := range items {
			items[i] = fmt.Sprintf(`{"id":"%s_%d"}`, prefix, i)
		}
		return jsonResponse(`{"items":[` + strings.Join(items, ",") + `]}`)
	}
	f := &fakeDoer{do: func(r *catalog.Request) (*Response, error) {
		switch {
		case r.Path == "/orgs/org_1/projects":
			return list("prj", 7), nil
		case strings.HasSuffix(r.Path, "/services"):
			return list("svc", 3), nil
		}
		return jsonResponse(`{"items":[]}`), nil
	}}
	cs := connect(t, Options{Doer: f})
	_, text := callTool(t, cs, toolOverview, map[string]any{"org": "org_1"})
	// 5 of 7 projects expanded with 3 services each, 10 of those 15 with domains.
	for _, want := range []string{`"projects_without_services":2`, `"services_without_domains":5`, "only the first"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %s in %s", want, text)
		}
	}
	f.do = func(r *catalog.Request) (*Response, error) { return list("one", 1), nil }
	if _, text := callTool(t, cs, toolOverview, map[string]any{"org": "org_1"}); strings.Contains(text, "omitted") {
		t.Errorf("complete overview reports omissions: %s", text)
	}
}
