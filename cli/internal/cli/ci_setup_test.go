package cli

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	minisign "github.com/jedisct1/go-minisign"
)

// ciPanel is a fake panel with one organization and the given services.
type ciPanel struct {
	services    []map[string]any
	trusts      []map[string]any
	oldPanel    bool   // no deploy trusts
	patchStatus int    // answer to PATCH, 200 by default
	connections string // JSON list
	writes      []string
}

func (p *ciPanel) handler(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/v1")
	list := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"items": v}) }
	fail := func(status int, code string) {
		w.WriteHeader(status)
		io.WriteString(w, `{"error":{"code":"`+code+`","message":"no"}}`)
	}
	if r.Method != http.MethodGet {
		b, _ := io.ReadAll(r.Body)
		p.writes = append(p.writes, r.Method+" "+path+" "+string(b))
		if r.Method == http.MethodPatch && p.patchStatus != 0 {
			fail(p.patchStatus, "forbidden")
			return
		}
		io.WriteString(w, `{}`)
		return
	}
	switch path {
	case "/me":
		io.WriteString(w, `{"orgs":[{"org":{"id":"org_1","name":"Acme"},"role":"owner"}]}`)
	case "/orgs/org_1/projects":
		list([]map[string]any{{"id": "prj_1", "name": "Shop"}})
	case "/orgs/org_1/projects/prj_1/services":
		list(p.services)
	case "/orgs/org_1/projects/prj_1/environments":
		list([]map[string]any{{"id": "env_pr", "kind": "preview"}, {"id": "env_1", "kind": "production"}})
	case "/orgs/org_1/github/repos":
		list([]map[string]any{{"id": 77, "full_name": "Acme/Web"}})
	case "/orgs/org_1/git/connections":
		io.WriteString(w, `{"connections":[`+p.connections+`]}`)
	default:
		for _, s := range p.services {
			base := "/orgs/org_1/services/" + s["id"].(string)
			if path == base {
				_ = json.NewEncoder(w).Encode(s)
				return
			}
			if path == base+"/deploy-trusts" && !p.oldPanel {
				list(p.trusts)
				return
			}
		}
		fail(404, "not_found")
	}
}

func ciService(id, kind string, source map[string]any) map[string]any {
	return map[string]any{"id": id, "project_id": "prj_1", "name": "name-" + id, "kind": kind, "production_deploy": "auto", "source": source}
}

func gitSource(url string, extra map[string]any) map[string]any {
	s := map[string]any{"type": "git", "repo_url": url, "branch": "main"}
	for k, v := range extra {
		s[k] = v
	}
	return s
}

// ciRepo makes a git repository with files and an origin, and enters dir inside it.
func ciRepo(t *testing.T, origin, dir string, files map[string]string) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	root := t.TempDir()
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"remote", "add", "origin", origin}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	for name, body := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(filepath.Join(root, dir))
	return root
}

// ciRelease serves a release signed with a test key.
func ciRelease(t *testing.T) {
	t.Helper()
	pub, sign := testSigner(t)
	sums := []byte(strings.Repeat("a", 64) + "  berth-linux-amd64\n" + strings.Repeat("b", 64) + "  berth-linux-arm64\n")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest.json":
			io.WriteString(w, `{"schema":1,"tag_name":"v9.9.9"}`)
		case "/v9.9.9/SHA256SUMS":
			w.Write(sums)
		case "/v9.9.9/SHA256SUMS.minisig":
			w.Write(sign("v9.9.9", sums))
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	oldKey, oldTransport := releasePublicKey, updateTransport
	releasePublicKey, updateTransport = pub, srv.Client().Transport
	t.Cleanup(func() { releasePublicKey, updateTransport = oldKey, oldTransport })
	t.Setenv("BERTH_UPDATE_RELEASE_URL", srv.URL)
}

// testSigner makes a release key and a function that signs a release's checksums with it.
func testSigner(t *testing.T) (string, func(tag string, sums []byte) []byte) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var sk minisign.PrivateKey
	sk.SignatureAlgorithm = [2]byte{'E', 'd'}
	copy(sk.SecretKey[:], priv)
	return base64.StdEncoding.EncodeToString(append(append([]byte("Ed"), sk.KeyId[:]...), pub...)), func(tag string, sums []byte) []byte {
		s, err := sk.Sign(sums, minisign.SignOptions{Hashed: true, TrustedComment: "berth " + tag + " SHA256SUMS"})
		if err != nil {
			t.Error(err)
		}
		return s.Encode()
	}
}

func ciTerminal(t *testing.T) {
	old := stdinTerminal
	stdinTerminal = func() bool { return true }
	t.Cleanup(func() { stdinTerminal = old })
}

func noGitHubAPI(t *testing.T) {
	old := githubAPI
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	githubAPI = srv.URL
	t.Cleanup(func() { githubAPI = old })
}

func readFile(t *testing.T, elem ...string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(elem...))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func wantAll(t *testing.T, got string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in:\n%s", w, got)
		}
	}
}

const nodeProject = `{"scripts":{"test":"vitest","build":"vite build"}}`

func TestCISetupGitHubMatchesTheService(t *testing.T) {
	noGitHubAPI(t)
	p := &ciPanel{services: []map[string]any{
		ciService("svc_other", "http", gitSource("https://github.com/acme/other", nil)),
		ciService("svc_web", "http", gitSource("https://github.com/Acme/Web.git", map[string]any{"github_repo_id": 42})),
	}}
	root := ciRepo(t, "git@github.com:acme/web.git", ".", map[string]string{"package.json": nodeProject, "package-lock.json": "{}"})
	out, errOut, err := runWith(t, p.handler, "", "ci", "setup", "--yes")
	if err != nil {
		t.Fatal(err, errOut)
	}
	f := readFile(t, root, ".github/workflows/berth-deploy.yml")
	wantAll(t, f, `branches: ["main"]`, `- run: "npm ci"`, `- run: "npm run test"`, "uses: evumi/berth-deploy@v1", `org: "org_1"`,
		`service: "svc_web"`, `environment: "env_1"`, `panel: "http://127.0.0.1`, "permissions: { id-token: write }", `concurrency: "berth-svc_web-${{ github.ref }}"`, "github.ref == 'refs/heads/main'")
	if strings.Contains(f, "BERTH_TOKEN") {
		t.Error("a trusted repository needs no token")
	}
	want := []string{
		`POST /orgs/org_1/services/svc_web/deploy-trusts {"environment_id":"env_1","repository_id":"42","repository":"acme/web","ref":"refs/heads/main"}`,
		`PATCH /orgs/org_1/services/svc_web {"production_deploy":"manual"}`,
	}
	if strings.Join(p.writes, "\n") != strings.Join(want, "\n") {
		t.Errorf("writes:\n%s", strings.Join(p.writes, "\n"))
	}
	wantAll(t, out, "Review .github/workflows/berth-deploy.yml", "Until then, pushes do not deploy")

	// Running it again finds everything in place.
	p.trusts = []map[string]any{{"id": "dtr_1", "environment_id": "env_1", "repository_id": "42", "repository": "old/name", "ref": "refs/heads/main"}}
	p.services[1]["production_deploy"], p.writes = "manual", nil
	if _, errOut, err := runWith(t, p.handler, "", "ci", "setup", "--yes", "--panel-placeholder"); err == nil {
		t.Error("unknown flag accepted", errOut)
	}
	// Another test server has another address, so the file differs and is protected.
	if _, _, err := runWith(t, p.handler, "", "ci", "setup", "--yes"); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("overwrote a file: %v", err)
	}
	if _, _, err := runWith(t, p.handler, "", "ci", "setup", "--yes", "--force"); err != nil || len(p.writes) != 0 {
		t.Fatalf("second run: %v %v", err, p.writes)
	}
}

func TestCISetupGitLabAndGitea(t *testing.T) {
	ciRelease(t)
	cases := []struct {
		name, origin, dir string
		service           map[string]any
		connections       string
		files             map[string]string
		args              []string
		file              string
		want, wantOut     []string
		not               []string
	}{
		{name: "gitlab source", origin: "https://gitlab.com/group/sub/app.git",
			service: ciService("svc_1", "http", gitSource("https://gitlab.com/group/sub/app.git", map[string]any{"git_connection_id": "gcn_1", "git_repo_id": 5})),
			files:   map[string]string{"go.mod": "module x"}, file: ".gitlab-ci.yml",
			want: []string{"test:\n", "image: golang:latest", `"go test ./..."`, "stage: .post", `"$CI_COMMIT_BRANCH == \"main\""`, "berth-linux-$arch", strings.Repeat("a", 64), strings.Repeat("b", 64),
				"/v9.9.9/", `--service svc_1 --env env_1 --wait --ref \"$CI_COMMIT_SHA\"`},
			wantOut: []string{"berth org machine-token-create --org org_1 --project prj_1", "https://gitlab.com/group/sub/app/-/settings/ci_cd", "Set production deployments to manual"}},
		{name: "gitlab with its own pipeline", origin: "git@gitlab.com:g/site.git",
			service: ciService("svc_1", "http", gitSource("https://gitlab.com/g/site", nil)),
			files:   map[string]string{".gitlab-ci.yml": "unit:\n  script: [make]\n"}, file: ".gitlab/berth-deploy.yml",
			want: []string{"berth-deploy-svc_1:", "environment: \"berth/svc_1\""}, not: []string{"test:\n"}, wantOut: []string{"include: [{ local: /.gitlab/berth-deploy.yml }]"}},
		{name: "gitlab image in its own registry", origin: "https://gitlab.com/g/app.git", args: []string{"--org", "org_1", "--service", "svc_1"},
			service: ciService("svc_1", "http", map[string]any{"type": "image", "image": "registry.gitlab.com/g/app:latest"}),
			files:   map[string]string{"Dockerfile": "FROM scratch"}, file: ".gitlab-ci.yml",
			want: []string{"docker:28-dind", "$CI_REGISTRY_PASSWORD", `--image \"$image\" --ref`}, not: []string{"REGISTRY_USERNAME"}, wantOut: []string{"privileged"}},
		{name: "self-hosted gitea found by its connection", origin: "ssh://git@code.example.com:2222/acme/web.git",
			service:     ciService("svc_1", "http", gitSource("https://code.example.com/acme/web.git", map[string]any{"git_connection_id": "gcn_1"})),
			connections: `{"id":"gcn_1","provider":"gitea","base_url":"https://code.example.com"}`,
			files:       map[string]string{"Makefile": "test:\n\ttrue\n"}, file: ".gitea/workflows/berth-deploy.yml",
			want:    []string{`- run: "make test"`, "BERTH_TOKEN: ${{ secrets.BERTH_TOKEN }}", `--ref "$GITHUB_SHA"`},
			wantOut: []string{"https://code.example.com/acme/web/settings/actions/secrets", "ubuntu-latest"}},
		{name: "codeberg static in a subdirectory", origin: "https://codeberg.org/acme/web.git", dir: "site", args: []string{"--org", "org_1", "--service", "svc_1"},
			service: ciService("svc_1", "static", map[string]any{"type": "static"}),
			files:   map[string]string{"site/package.json": nodeProject, "site/pnpm-lock.yaml": ""}, file: ".forgejo/workflows/berth-deploy.yml",
			want: []string{`working-directory: "site"`, `"pnpm run build"`, `--dir "site/dist"`, `cache-dependency-path: "site/pnpm-lock.yaml"`}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := &ciPanel{services: []map[string]any{c.service}, connections: c.connections}
			root := ciRepo(t, c.origin, c.dir, c.files)
			out, errOut, err := runWith(t, p.handler, "", append([]string{"ci", "setup", "--yes", "--branch", "main"}, c.args...)...)
			if err != nil {
				t.Fatal(err, errOut)
			}
			f := readFile(t, root, c.file)
			wantAll(t, f, c.want...)
			wantAll(t, out, c.wantOut...)
			for _, n := range c.not {
				if strings.Contains(f, n) {
					t.Errorf("unexpected %q in:\n%s", n, f)
				}
			}
			for _, w := range p.writes {
				if strings.Contains(w, "deploy-trusts") {
					t.Errorf("only GitHub can use a trust: %s", w)
				}
			}
			if c.name == "gitlab with its own pipeline" && readFile(t, root, ".gitlab-ci.yml") != c.files[".gitlab-ci.yml"] {
				t.Error("the project's pipeline was changed")
			}
		})
	}
}

func TestCISetupAsksOnlyWhenItMust(t *testing.T) {
	noGitHubAPI(t)
	static := ciService("svc_site", "static", map[string]any{"type": "static"})
	db := ciService("svc_db", "http", map[string]any{"type": "database"})
	files := map[string]string{"package.json": nodeProject, "package-lock.json": ""}
	t.Run("no match", func(t *testing.T) {
		ciTerminal(t)
		p := &ciPanel{services: []map[string]any{db, static}}
		root := ciRepo(t, "https://github.com/acme/web", ".", files)
		// Service 1, the default output directory, then confirm.
		_, errOut, err := runWith(t, p.handler, "9\n1\n\ny\n", "ci", "setup", "--branch", "main")
		if err != nil {
			t.Fatal(err, errOut)
		}
		wantAll(t, errOut, "No service builds from this repository", "Shop / name-svc_site (svc_site)")
		if strings.Contains(errOut, "svc_db") {
			t.Error("offered a database")
		}
		wantAll(t, readFile(t, root, ".github/workflows/berth-deploy.yml"), `path: "dist"`, "static-dir: site")
		// The numeric ID came from the panel's GitHub App.
		if len(p.writes) != 1 || !strings.Contains(p.writes[0], `"repository_id":"77"`) {
			t.Errorf("writes: %v", p.writes)
		}
	})
	t.Run("no match without a terminal", func(t *testing.T) {
		p := &ciPanel{services: []map[string]any{static}}
		ciRepo(t, "https://github.com/acme/web", ".", files)
		if _, _, err := runWith(t, p.handler, "", "ci", "setup", "--yes"); err == nil || !strings.Contains(err.Error(), "--service") {
			t.Fatalf("guessed a service: %v", err)
		}
	})
	t.Run("monorepo", func(t *testing.T) {
		url := "https://github.com/acme/web"
		p := &ciPanel{services: []map[string]any{
			ciService("svc_a", "http", gitSource(url, map[string]any{"subdir": "apps/a"})),
			ciService("svc_b", "http", gitSource(url, map[string]any{"subdir": "/apps/b/"}))}}
		ciRepo(t, url, "apps/b", map[string]string{"apps/b/go.mod": "module b"})
		out, errOut, err := runWith(t, p.handler, "", "ci", "setup", "--dry-run")
		if err != nil {
			t.Fatal(err, errOut)
		}
		wantAll(t, out, `service: "svc_b"`, `working-directory: "apps/b"`)
	})
}

// Every refusal comes before the first change, on the panel and on disk.
func TestCISetupChangesNothingWhenRefused(t *testing.T) {
	noGitHubAPI(t)
	url := "https://github.com/acme/app"
	git := ciService("svc_1", "http", gitSource(url, nil))
	image := ciService("svc_1", "http", map[string]any{"type": "image", "image": "ghcr.io/acme/app:1"})
	given := []string{"--org", "org_1", "--service", "svc_1"}
	cases := map[string]struct {
		service  map[string]any
		origin   string
		oldPanel bool
		terminal bool
		in       string
		args     []string
		want     string
	}{
		"declined":              {service: git, terminal: true, in: "n\n", args: []string{"--repository-id", "1"}, want: "nothing was changed"},
		"no terminal":           {service: git, args: []string{"--repository-id", "1"}, want: "--yes"},
		"unknown repository id": {service: git, args: []string{"--yes"}, want: "gh api repos/acme/app"},
		"old panel":             {service: git, oldPanel: true, args: []string{"--yes"}, want: "--use-token"},
		"old panel, image":      {service: image, oldPanel: true, args: append([]string{"--yes", "--use-token", "--branch", "main"}, given...), want: "upgrade it"},
		"other repository":      {service: git, origin: "https://github.com/acme/fork", args: append([]string{"--yes"}, given...), want: "another repository"},
		"public image": {service: ciService("svc_1", "http", map[string]any{"type": "image", "image": "nginx:1.27"}),
			args: append([]string{"--yes", "--branch", "main"}, given...), want: "public image"},
		"unknown platform": {service: ciService("svc_1", "http", gitSource("https://code.example.com/a/b", nil)), origin: "https://code.example.com/a/b",
			args: []string{"--yes"}, want: "--provider"},
		"branch injection": {service: git, args: []string{"--yes", "--branch", "a'b"}, want: "--branch"},
		"output elsewhere": {service: git, args: []string{"--yes", "--output", "../x.yml"}, want: "--output"},
		"escaping dir":     {service: git, args: []string{"--yes", "--static-dir", "../x"}, want: "--static-dir"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if c.terminal {
				ciTerminal(t)
			}
			if c.origin == "" {
				c.origin = url
			}
			p := &ciPanel{services: []map[string]any{c.service}, oldPanel: c.oldPanel}
			root := ciRepo(t, c.origin, ".", map[string]string{"go.mod": "module x"})
			_, _, err := runWith(t, p.handler, c.in, append([]string{"ci", "setup"}, c.args...)...)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error = %v, want %q", err, c.want)
			}
			if _, err := os.Stat(filepath.Join(root, ".github")); err == nil || len(p.writes) != 0 {
				t.Errorf("changed something: %v", p.writes)
			}
		})
	}
}

func TestCISetupNeedsOwnerForManualDeploys(t *testing.T) {
	p := &ciPanel{patchStatus: 403, services: []map[string]any{ciService("svc_1", "http", gitSource("https://github.com/a/b", map[string]any{"github_repo_id": 1}))}}
	ciRepo(t, "https://github.com/a/b", ".", nil)
	_, _, err := runWith(t, p.handler, "", "ci", "setup", "--yes")
	if err == nil || !strings.Contains(err.Error(), "service update --org org_1 --service svc_1 --production-deploy manual") {
		t.Fatalf("error = %v", err)
	}
	// Nothing tests this project, so the workflow must not pass by itself.
	b, _ := os.ReadFile(".github/workflows/berth-deploy.yml")
	wantAll(t, string(b), "- run: exit 1")
}

func TestGitRemoteSame(t *testing.T) {
	service := parseRemote("https://github.com/acme/web")
	for remote, want := range map[string]bool{
		"git@github.com:Acme/Web.git":           true,
		"github-work:acme/web.git":              true, // an SSH alias
		"ssh://git@ssh.github.com:443/acme/web": true,
		"git@gitlab.com:acme/web.git":           false,
		"github-work:acme/other.git":            false,
		"":                                      false,
	} {
		if got := parseRemote(remote).same(service); got != want {
			t.Errorf("%q: %v", remote, got)
		}
	}
}

func TestCISetupImageOnlyFromTheBranch(t *testing.T) {
	w := workflow{kind: workflowImage, provider: providerGitHub, branch: "main", image: "ghcr.io/acme/web:latest", dir: ".", service: "svc_1"}
	_, image, _ := strings.Cut(w.render(), "\n  image:\n")
	image, _, _ = strings.Cut(image, "\n  deploy:\n")
	wantAll(t, image, "github.ref == 'refs/heads/main'", "docker/build-push-action")
}

func TestPushImagePicksItsOwnRepository(t *testing.T) {
	bin, digest := t.TempDir(), "@sha256:"+strings.Repeat("a", 64)
	fake := "#!/bin/sh\ncat >/dev/null </dev/null\n[ \"$1\" = inspect ] && printf '%s\\n' 'other.example.com/acme/web" + digest + "' 'acme/web" + digest + "'\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	for image, want := range map[string]string{"docker.io/acme/web:latest": "acme/web" + digest, "ghcr.io/acme/web:latest": ""} {
		lines := workflow{image: image}.pushImage("SHA", ".", "U", "P")
		cmd := exec.Command("sh", "-e", "-c", strings.Join(lines, "\n")+"\necho \"got $image\"")
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if (err == nil) != (want != "") || want != "" && string(out) != "got "+want+"\n" {
			t.Errorf("%s: %v %s", image, err, out)
		}
	}
}

func TestPinnedCLIRejectsABadSignature(t *testing.T) {
	ciRelease(t)
	other, _ := testSigner(t)
	releasePublicKey = other
	if _, err := pinnedCLI(t.Context()); err == nil {
		t.Fatal("accepted checksums signed by another key")
	}
}

func TestParseRemote(t *testing.T) {
	for in, want := range map[string]gitRemote{
		"git@github.com:acme/web.git":               {"github.com", "acme/web"},
		"https://user:secret@gitlab.com/g/s/p.git":  {"gitlab.com", "g/s/p"},
		"ssh://git@code.example.com:2222/a/b/":      {"code.example.com", "a/b"},
		"ssh://git@ssh.github.com:443/acme/web.git": {"github.com", "acme/web"},
		"/srv/git/repo.git":                         {},
		"":                                          {},
	} {
		if got := parseRemote(in); got != want {
			t.Errorf("%q: %+v", in, got)
		}
	}
}

// A repository on another GitHub server shares neither names nor IDs with github.com.
func TestCISetupTrustsOnlyGitHubDotCom(t *testing.T) {
	asked := 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked++
		io.WriteString(w, `{"id":999}`)
	}))
	defer api.Close()
	old := githubAPI
	githubAPI = api.URL
	t.Cleanup(func() { githubAPI = old })
	const enterprise, alias = "https://github.corp.example/acme/shop.git", "git@work:acme/shop.git"
	cases := map[string]struct {
		origin string
		args   []string
		want   string // error, or "" for success
		id     string // of the trust
	}{
		"enterprise":              {origin: enterprise, want: "--use-token"},
		"enterprise with an ID":   {origin: enterprise, args: []string{"--repository-id", "5"}, want: "--use-token"},
		"enterprise with a token": {origin: enterprise, args: []string{"--use-token"}},
		"alias":                   {origin: alias, want: "--repository-id"},
		"alias with an ID":        {origin: alias, args: []string{"--repository-id", "5"}, id: "5"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			asked = 0
			p := &ciPanel{services: []map[string]any{ciService("svc_1", "static", map[string]any{"type": "static"})}}
			root := ciRepo(t, c.origin, ".", map[string]string{"package.json": nodeProject, "package-lock.json": "{}"})
			args := append([]string{"ci", "setup", "--yes", "--org", "org_1", "--service", "svc_1", "--provider", "github", "--branch", "main"}, c.args...)
			out, _, err := runWith(t, p.handler, "", args...)
			_, statErr := os.Stat(filepath.Join(root, ".github"))
			if c.want != "" {
				if err == nil || !strings.Contains(err.Error(), c.want) || statErr == nil || len(p.writes) != 0 {
					t.Fatalf("error = %v, want %q; writes %v", err, c.want, p.writes)
				}
			} else if err != nil || statErr != nil {
				t.Fatal(err, statErr)
			}
			if asked != 0 {
				t.Error("looked the repository up on github.com")
			}
			if trusts := strings.Join(p.writes, "\n"); c.id == "" && trusts != "" || !strings.Contains(trusts, c.id) {
				t.Errorf("writes: %s", trusts)
			}
			if name == "enterprise with a token" {
				wantAll(t, out, "https://github.corp.example/acme/shop/settings/secrets/actions")
			}
		})
	}
}
