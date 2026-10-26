//go:build emulate

// Tests against vercel-labs/emulate (Apache-2.0), a stateful GitHub REST emulator, pinned as a
// devDependency of web/ (web/package.json). Run them with
//
//	(cd web && pnpm install) && GOTOOLCHAIN=auto go test -tags emulate ./internal/panel/github/
//
// The emulator listens on a free loopback port and is stopped when the test ends. It covers the
// app JWT (GET /app/installations/{id}), installation tokens (scoping and permissions) and
// signed webhook delivery of push and pull_request events. It does not implement the manifest
// conversion, GET /user/installations, GET /installation/repositories, commit statuses or
// PATCH /app/hook/config; those are tested against githubtest.
package github_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/github"
)

type emulator struct {
	url   string
	token string // a user token of octocat
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// startEmulator runs emulate's GitHub service with seed and stops it at the end of the test.
func startEmulator(t *testing.T, seed map[string]any) *emulator {
	t.Helper()
	bin := os.Getenv("BERTH_EMULATE_BIN")
	if bin == "" {
		bin, _ = filepath.Abs("../../../web/node_modules/emulate/dist/index.js")
	}
	if _, err := os.Stat(bin); err != nil {
		t.Fatalf("emulate is not installed (run pnpm install in web/): %v", err)
	}
	dir := t.TempDir()
	b, _ := json.Marshal(seed)
	seedFile := filepath.Join(dir, "emulate.config.json")
	if err := os.WriteFile(seedFile, b, 0o600); err != nil {
		t.Fatal(err)
	}
	port := freePort(t)
	cmd := exec.Command("node", bin, "start", "--service", "github", "--host", "127.0.0.1", "--port", fmt.Sprint(port), "--seed", seedFile)
	cmd.Dir = dir
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	u := fmt.Sprintf("http://127.0.0.1:%d", port)
	for i := 0; i < 150; i++ {
		res, err := http.Get(u + "/zen")
		if err == nil {
			res.Body.Close()
			return &emulator{url: u, token: "emu_octocat_token"}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("emulate did not start: %s", out.String())
	return nil
}

func (e *emulator) call(t *testing.T, method, path string, body any, out any) int {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, _ := http.NewRequest(method, e.url+path, rd)
	req.Header.Set("Authorization", "token "+e.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if out != nil {
		_ = json.NewDecoder(res.Body).Decode(out)
	}
	return res.StatusCode
}

type recorder struct {
	mu    sync.Mutex
	push  []github.PushEvent
	pulls []github.PullRequestEvent
}

func (r *recorder) Push(_ context.Context, _ string, ev github.PushEvent) error {
	r.mu.Lock()
	r.push = append(r.push, ev)
	r.mu.Unlock()
	return nil
}

func (r *recorder) PullRequest(_ context.Context, _ string, ev github.PullRequestEvent) error {
	r.mu.Lock()
	r.pulls = append(r.pulls, ev)
	r.mu.Unlock()
	return nil
}

func TestAgainstEmulate(t *testing.T) {
	ctx := context.Background()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))

	db := openDB(t)
	org := mkOrg(t, db, "alpha")
	rec := &recorder{}
	app := github.New(github.Config{AppID: 4242, Slug: "berth-emu", PrivateKey: key, WebhookSecret: "emu-webhook-secret"})
	wh := &github.Webhook{App: app, Store: db, Handler: rec}
	hook := httptest.NewServer(wh)
	t.Cleanup(hook.Close)

	perms := map[string]string{"contents": "read", "metadata": "read", "pull_requests": "write", "statuses": "write"}
	emu := startEmulator(t, map[string]any{
		"tokens": map[string]any{"emu_octocat_token": map[string]any{"login": "octocat", "scopes": []string{"repo", "user", "admin:org"}}},
		"github": map[string]any{
			"users": []any{map[string]any{"login": "octocat", "name": "The Octocat"}},
			"orgs":  []any{map[string]any{"login": "acme", "name": "Acme", "members": []any{map[string]any{"login": "octocat", "role": "admin"}}}},
			"repos": []any{
				map[string]any{"owner": "acme", "name": "web", "auto_init": true},
				map[string]any{"owner": "acme", "name": "api", "auto_init": true},
			},
			"apps": []any{map[string]any{
				"app_id": 4242, "slug": "berth-emu", "name": "Berth Emu", "private_key": keyPEM,
				"permissions": perms, "events": []string{"push", "pull_request"},
				"webhook_url": hook.URL, "webhook_secret": "emu-webhook-secret",
				"installations": []any{map[string]any{"installation_id": 100, "account": "acme", "repository_selection": "selected", "repositories": []string{"web"}}},
			}},
		},
	})
	app = github.New(github.Config{AppID: 4242, Slug: "berth-emu", PrivateKey: key, WebhookSecret: "emu-webhook-secret",
		APIURL: emu.url, WebURL: emu.url, Sleep: func(context.Context, time.Duration) error { return nil }})
	wh.App = app

	// App JWT: the installation as GitHub describes it.
	inst, err := app.Installation(ctx, 100)
	if err != nil {
		t.Fatalf("installation: %v", err)
	}
	if inst.Account.Login != "acme" || inst.Account.Type != "Organization" || inst.RepositorySelection != "selected" {
		t.Fatalf("installation %+v", inst)
	}
	if _, err := app.Installation(ctx, 999); !github.IsNotFound(err) {
		t.Fatalf("unknown installation: %v", err)
	}
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	forged := github.New(github.Config{AppID: 4242, PrivateKey: other, WebhookSecret: "x", APIURL: emu.url, WebURL: emu.url,
		Sleep: func(context.Context, time.Duration) error { return nil }, MaxAttempts: 1})
	if _, err := forged.Installation(ctx, 100); err == nil {
		t.Fatal("a JWT signed with another key was accepted")
	}

	// Installation tokens: scoped to the installation's repositories and its permissions.
	var web, api struct {
		ID int64 `json:"id"`
	}
	emu.call(t, "GET", "/repos/acme/web", nil, &web)
	emu.call(t, "GET", "/repos/acme/api", nil, &api)
	if web.ID == 0 || api.ID == 0 {
		t.Fatalf("repo ids %d %d", web.ID, api.ID)
	}
	if tok, err := app.InstallationToken(ctx, 100, []int64{web.ID}, github.PermClone); err != nil || !strings.HasPrefix(tok, "ghs_") {
		t.Fatalf("clone token: %q %v", tok, err)
	}
	if _, err := app.InstallationToken(ctx, 100, []int64{web.ID}, github.PermFeedback); err != nil {
		t.Fatalf("feedback token: %v", err)
	}
	if _, err := app.InstallationToken(ctx, 100, []int64{api.ID}, github.PermClone); err == nil {
		t.Fatal("token for a repository outside the installation")
	}
	if _, err := app.InstallationToken(ctx, 100, []int64{web.ID}, map[string]string{"administration": "write"}); err == nil {
		t.Fatal("token with a permission the app does not have")
	}

	// Signed webhooks: a push and a pull request on the connected repository reach the org that
	// holds the installation.
	if err := db.Org(org.ID).AddInstallation(ctx, &core.GitHubInstallation{InstallationID: 100, AccountLogin: "acme"}); err != nil {
		t.Fatal(err)
	}
	content := base64.StdEncoding.EncodeToString([]byte("hello\n"))
	if st := emu.call(t, "PUT", "/repos/acme/web/contents/hello.txt", map[string]any{"message": "add hello", "content": content}, nil); st >= 300 {
		t.Fatalf("contents put: %d", st)
	}
	var head struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	emu.call(t, "GET", "/repos/acme/web/git/ref/heads/main", nil, &head)
	if st := emu.call(t, "POST", "/repos/acme/web/git/refs", map[string]any{"ref": "refs/heads/feature", "sha": head.Object.SHA}, nil); st >= 300 {
		t.Fatalf("create branch: %d", st)
	}
	if st := emu.call(t, "PUT", "/repos/acme/web/contents/feature.txt", map[string]any{"message": "feature", "content": content, "branch": "feature"}, nil); st >= 300 {
		t.Fatalf("contents put on branch: %d", st)
	}
	if st := emu.call(t, "POST", "/repos/acme/web/pulls", map[string]any{"title": "Feature", "head": "feature", "base": "main"}, nil); st >= 300 {
		t.Fatalf("create pull request: %d", st)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		wh.Wait()
		rec.mu.Lock()
		np, nr := len(rec.push), len(rec.pulls)
		rec.mu.Unlock()
		if np >= 2 && nr >= 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	var mainPush *github.PushEvent
	for i := range rec.push {
		if rec.push[i].Branch == "main" {
			mainPush = &rec.push[i]
		}
	}
	if mainPush == nil || mainPush.RepoID != web.ID || mainPush.InstallationID != 100 || len(mainPush.SHA) != 40 {
		t.Fatalf("push events %+v", rec.push)
	}
	if len(rec.pulls) == 0 {
		t.Fatal("no pull_request event")
	}
	pr := rec.pulls[0]
	if pr.Action != "opened" || pr.RepoID != web.ID || pr.Number <= 0 || pr.HeadRef != "feature" || pr.FromFork() {
		t.Fatalf("pull request %+v", pr)
	}
	_ = errors.New
}
