package cli

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// linkPanel is a panel that records the requests it gets.
type linkPanel struct {
	url  string
	mu   sync.Mutex
	reqs []string
}

func newLinkPanel(t *testing.T) *linkPanel {
	p := &linkPanel{}
	p.url = testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.reqs = append(p.reqs, r.Method+" "+strings.TrimPrefix(r.URL.RequestURI(), "/api/v1"))
		p.mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/static-upload"), r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/static-files"):
			io.WriteString(w, `{"id":"dep_1","status":"live","url":"https://site.example.test"}`)
		default:
			io.WriteString(w, `{"id":"x_1"}`)
		}
	}).URL
	return p
}

func (p *linkPanel) take() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.reqs
	p.reqs = nil
	return out
}

// linkFixture is an empty working directory and an empty config directory.
func linkFixture(t *testing.T) (store, string) {
	for _, k := range []string{"BERTH_ORG", "BERTH_PROJECT", "BERTH_SERVICE", "BERTH_ENV", "BERTH_PANEL", "BERTH_TOKEN"} {
		t.Setenv(k, "")
	}
	s := store{dir: t.TempDir()}
	if err := os.Chmod(s.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BERTH_CONFIG_DIR", s.dir)
	dir := t.TempDir()
	t.Chdir(dir)
	return s, dir
}

func writeLink(t *testing.T, dir string, link projectLink) {
	t.Helper()
	if err := saveProjectLink(dir, link); err != nil {
		t.Fatal(err)
	}
}

func TestLinkedPanelNeverGetsAForeignToken(t *testing.T) {
	commands := map[string][]string{
		"api":     {"api", "--path", "/me"},
		"catalog": {"service", "get", "--org", "org_1", "--service", "svc_1"},
		"status":  {"status", "--org", "org_1", "--service", "svc_1"},
		"publish": {"publish", "index.html", "--org", "org_1", "--service", "svc_1"},
	}
	for name, args := range commands {
		t.Run(name, func(t *testing.T) {
			s, dir := linkFixture(t)
			linked, home := newLinkPanel(t), newLinkPanel(t)
			writeLink(t, dir, projectLink{Panel: linked.url})
			if err := os.WriteFile("index.html", []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}

			// A token without any panel of the user's own: refuse.
			t.Setenv("BERTH_TOKEN", "fake-token")
			if err := Run(t.Context(), args, io.Discard, io.Discard, "test"); err == nil || !strings.Contains(err.Error(), "BERTH_TOKEN is not sent") {
				t.Fatalf("err = %v", err)
			}
			// With a saved default: use that one and say so.
			seed(t, s, home.url, false)
			seed(t, s, linked.url, false)
			if err := s.savePanel(home.url); err != nil {
				t.Fatal(err)
			}
			var errOut bytes.Buffer
			if err := Run(t.Context(), args, io.Discard, &errOut, "test"); err != nil {
				t.Fatal(err)
			}
			if got := linked.take(); len(got) != 0 {
				t.Fatalf("linked panel received %v", got)
			}
			if len(home.take()) == 0 || !strings.Contains(errOut.String(), "Ignoring panel "+linked.url) {
				t.Fatalf("default panel not used or no notice: %q", errOut.String())
			}

			// Without a token a panel the user is signed in to is used, any other is not.
			t.Setenv("BERTH_TOKEN", "")
			if err := Run(t.Context(), args, io.Discard, io.Discard, "test"); err != nil {
				t.Fatal(err)
			}
			if len(linked.take()) == 0 || len(home.take()) != 0 {
				t.Fatal("signed-in linked panel not used")
			}
			if err := removeCredentials(s, linked.url); err != nil {
				t.Fatal(err)
			}
			_ = os.Remove(stateName)
			if err := Run(t.Context(), args, io.Discard, io.Discard, "test"); err != nil {
				t.Fatal(err)
			}
			if got := linked.take(); len(got) != 0 || len(home.take()) == 0 {
				t.Fatalf("unknown linked panel received %v", got)
			}
		})
	}
}

func TestMCPIgnoresUnknownLinkedPanel(t *testing.T) {
	s, dir := linkFixture(t)
	linked, home := newLinkPanel(t), newLinkPanel(t)
	seed(t, s, home.url, false)
	writeLink(t, dir, projectLink{Panel: linked.url, Org: "org_1", Service: "svc_1"})
	var errOut bytes.Buffer
	cs := serveMCP(t, &errOut)
	mcpCall(t, cs, "berth_read", map[string]any{"path": "/me"})
	if len(linked.take()) != 0 || len(home.take()) != 1 {
		t.Fatal("request did not go to the saved panel")
	}
	// IDs of another panel mean nothing here.
	if _, text := mcpCall(t, cs, "berth_context", nil); strings.Contains(text, "svc_1") {
		t.Fatalf("linked IDs of an ignored panel are in use: %s", text)
	}
	if !strings.Contains(errOut.String(), "Ignoring panel") {
		t.Fatalf("no notice: %q", errOut.String())
	}
}

func TestLinkSearchStopsAtRepositoryAndHome(t *testing.T) {
	for _, stop := range []string{"repository", "worktree", "home"} {
		t.Run(stop, func(t *testing.T) {
			_, outer := linkFixture(t)
			writeLink(t, outer, projectLink{Org: "org_outer"})
			root := filepath.Join(outer, "work")
			sub := filepath.Join(root, "a", "b")
			if err := os.MkdirAll(sub, 0o755); err != nil {
				t.Fatal(err)
			}
			t.Chdir(sub)
			if got := readProjectLink(); got.Org != "org_outer" {
				t.Fatalf("setup: link not found: %+v", got)
			}
			var err error
			switch stop {
			case "repository":
				err = os.Mkdir(filepath.Join(root, ".git"), 0o755)
			case "worktree":
				err = os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: elsewhere\n"), 0o600)
			case "home":
				t.Setenv("HOME", root)
				t.Setenv("USERPROFILE", root)
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := readProjectLink(); got != (projectLink{}) {
				t.Fatalf("link above the %s used: %+v", stop, got)
			}
			// The root itself still counts.
			writeLink(t, root, projectLink{Org: "org_root"})
			if got := readProjectLink(); got.Org != "org_root" {
				t.Fatalf("link at the root ignored: %+v", got)
			}
		})
	}
}

func TestLinkedIDsPerCommand(t *testing.T) {
	link := projectLink{Org: "org_1", Project: "prj_1", Service: "svc_1", Environment: "env_staging"}
	for _, tc := range []struct {
		name string
		args []string
		env  map[string]string
		want string // the request, or "" for a refusal
	}{
		{"read", []string{"domain", "list"}, nil, "GET /orgs/org_1/services/svc_1/domains?environment=env_staging"},
		{"empty flag means production", []string{"domain", "list", "--env", ""}, nil, "GET /orgs/org_1/services/svc_1/domains"},
		{"another service", []string{"domain", "list", "--service", "svc_2"}, nil, "GET /orgs/org_1/services/svc_2/domains"},
		{"service of the shell", []string{"domain", "list"}, map[string]string{"BERTH_SERVICE": "svc_2"}, "GET /orgs/org_1/services/svc_2/domains"},
		{"project of the shell", []string{"service", "get"}, map[string]string{"BERTH_PROJECT": "prj_2"}, ""},
		{"another organization", []string{"service", "get", "--org", "org_2"}, nil, ""},
		{"environment of the shell stays", []string{"domain", "list", "--service", "svc_2"}, map[string]string{"BERTH_ENV": "env_2"}, "GET /orgs/org_1/services/svc_2/domains?environment=env_2"},
		{"service delete", []string{"service", "delete"}, nil, ""},
		{"project delete", []string{"project", "delete"}, nil, ""},
		{"static patch", []string{"static", "patch", "--delete", "old.txt"}, nil, ""},
		{"sql write", []string{"sql", "--write", "--yes", "--query", "DELETE FROM t"}, nil, ""},
		{"service delete by flag", []string{"service", "delete", "--service", "svc_1"}, nil, "DELETE /orgs/org_1/services/svc_1"},
		{"service delete by variable", []string{"service", "delete"}, map[string]string{"BERTH_SERVICE": "svc_1"}, "DELETE /orgs/org_1/services/svc_1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, dir := linkFixture(t)
			p := newLinkPanel(t)
			seed(t, s, p.url, false)
			writeLink(t, dir, link)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			err := Run(t.Context(), tc.args, io.Discard, io.Discard, "test")
			got := strings.Join(p.take(), " ")
			if got != tc.want || (err != nil) != (tc.want == "") {
				t.Fatalf("sent %q, want %q (err %v)", got, tc.want, err)
			}
		})
	}
}

func TestPublishTargetWithLink(t *testing.T) {
	link := projectLink{Org: "org_1", Project: "prj_1", Service: "svc_1", Environment: "env_staging"}
	bound := `{"org":"org_1","project":"prj_1","service":"svc_site","environment":"env_site","input":"index.html"}`
	for _, tc := range []struct {
		name, state   string
		args          []string
		path, wantEnv string
	}{
		{"binding wins", bound, []string{"publish"}, "/orgs/org_1/services/svc_site/static-upload", "environment_id=env_site"},
		{"link fills a missing binding", "", []string{"publish", "index.html"}, "/orgs/org_1/services/svc_1/static-upload", "environment_id=env_staging"},
		{"explicit linked service keeps its environment", bound, []string{"publish", "--service", "svc_1"}, "/orgs/org_1/services/svc_1/static-upload", "environment_id=env_staging"},
		{"patch follows the binding", bound, []string{"static", "patch", "--delete", "old.txt"}, "PATCH /orgs/org_1/services/svc_site/static-files", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, dir := linkFixture(t)
			p := newLinkPanel(t)
			seed(t, s, p.url, false)
			writeLink(t, dir, link)
			if err := os.WriteFile("index.html", []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.state != "" {
				if err := os.WriteFile(stateName, []byte(tc.state), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := Run(t.Context(), tc.args, io.Discard, io.Discard, "test"); err != nil {
				t.Fatal(err)
			}
			got := p.take()
			if len(got) != 1 || !strings.Contains(got[0], tc.path) || !strings.Contains(got[0], tc.wantEnv) {
				t.Fatalf("sent %v, want %s with %q", got, tc.path, tc.wantEnv)
			}
		})
	}
}

func TestStatusFailsWithoutAnySection(t *testing.T) {
	for _, tc := range []struct {
		name, readable string
		fails          bool
	}{
		{"all fail", "none", true},
		{"one works", "/domains", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := linkFixture(t)
			panel := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/svc_1") || strings.HasSuffix(r.URL.Path, tc.readable) {
					io.WriteString(w, `{"items":[]}`)
					return
				}
				w.WriteHeader(http.StatusForbidden)
			})
			seed(t, s, panel.URL, false)
			var out bytes.Buffer
			err := Run(t.Context(), []string{"status", "--json", "--org", "org_1", "--service", "svc_1"}, &out, io.Discard, "test")
			if (err != nil) != tc.fails || !strings.Contains(out.String(), "deployments_error") {
				t.Fatalf("err = %v, report %s", err, out.String())
			}
		})
	}
}
