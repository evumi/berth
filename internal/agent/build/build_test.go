package build

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

func TestSelectBuilder(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	write := func(p, s string) {
		t.Helper()
		p = filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("Dockerfile", "FROM scratch")
	write("apps/web/index.js", "")
	write("apps/api/Dockerfile", "FROM scratch")
	write("docker/Dockerfile.prod", "FROM scratch")
	write("apps/api/docker/api.Dockerfile", "FROM scratch")
	if err := os.MkdirAll(filepath.Join(root, "apps", "dir", "Dockerfile"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "Dockerfile"), []byte("FROM scratch"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "Dockerfile"), filepath.Join(root, "apps", "evil.Dockerfile")); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name, subdir, dfPath string
		kind, dir, file      string
		wantErr              bool
	}{
		{name: "root dockerfile", kind: KindDockerfile, dir: ".", file: "Dockerfile"},
		{name: "no dockerfile → railpack", subdir: "apps/web", kind: KindRailpack},
		{name: "subdir dockerfile", subdir: "apps/api", kind: KindDockerfile, dir: "apps/api", file: "Dockerfile"},
		{name: "explicit path", dfPath: "docker/Dockerfile.prod", kind: KindDockerfile, dir: "docker", file: "Dockerfile.prod"},
		{name: "explicit path relative to subdir", subdir: "apps/api", dfPath: "docker/api.Dockerfile", kind: KindDockerfile, dir: "apps/api/docker", file: "api.Dockerfile"},
		{name: "explicit path climbs within repo", subdir: "apps/web", dfPath: "../../docker/Dockerfile.prod", kind: KindDockerfile, dir: "docker", file: "Dockerfile.prod"},
		{name: "explicit path wins over subdir Dockerfile", subdir: "apps/api", dfPath: "../../Dockerfile", kind: KindDockerfile, dir: ".", file: "Dockerfile"},
		{name: "traversal out of repo", dfPath: "../../etc/passwd", wantErr: true},
		{name: "traversal from subdir", subdir: "apps/web", dfPath: "../../../x", wantErr: true},
		{name: "absolute", dfPath: "/etc/passwd", wantErr: true},
		{name: "symlink out of repo", subdir: "apps", dfPath: "evil.Dockerfile", wantErr: true},
		{name: "missing explicit", dfPath: "nope/Dockerfile", wantErr: true},
		{name: "directory named Dockerfile", subdir: "apps/dir", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctxDir := filepath.Join(root, filepath.FromSlash(tt.subdir))
			sel, err := selectBuilder(root, ctxDir, tt.dfPath)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("accepted: %+v", sel)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if sel.Kind != tt.kind {
				t.Fatalf("kind = %s", sel.Kind)
			}
			if tt.kind == KindDockerfile {
				if want := filepath.Join(root, filepath.FromSlash(tt.dir)); sel.DockerfileDir != want || sel.DockerfileName != tt.file {
					t.Fatalf("got %s %s, want %s %s", sel.DockerfileDir, sel.DockerfileName, want, tt.file)
				}
			}
		})
	}
}

func TestSecretsHash(t *testing.T) {
	key := []byte("org key")
	a := secretsHash(key, map[string]string{"B": "2", "A": "1"})
	b := secretsHash(key, map[string]string{"A": "1", "B": "2"})
	if a != b {
		t.Fatal("hash depends on map order")
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("A=1\nB=2\n"))
	if a != hex.EncodeToString(mac.Sum(nil)) {
		t.Fatalf("unexpected hash %s", a)
	}
	// Without the key, a build step cannot confirm a guess with a plain hash.
	plain := sha256.Sum256([]byte("A=1\nB=2\n"))
	if a == hex.EncodeToString(plain[:]) {
		t.Fatal("hash is not keyed")
	}
	if secretsHash([]byte("other org"), map[string]string{"A": "1", "B": "2"}) == a {
		t.Fatal("hash does not depend on the key")
	}
	if secretsHash(key, map[string]string{"A": "1", "B": "3"}) == a {
		t.Fatal("value change did not change hash")
	}
	// "A=1\nB" vs "A" with value "1\nB": the separator makes these distinct inputs per key.
	if secretsHash(key, map[string]string{"AB": "1"}) == secretsHash(key, map[string]string{"A": "B1"}) {
		t.Fatal("key/value boundary is ambiguous")
	}
}

func TestOrgHashKeyStableAndPerOrg(t *testing.T) {
	dir := t.TempDir()
	k1, err := loadHashKey(dir)
	if err != nil {
		t.Fatal(err)
	}
	k2, err := loadHashKey(dir)
	if err != nil || !bytes.Equal(k1, k2) || len(k1) != 32 {
		t.Fatalf("key not stable across restarts: %v", err)
	}
	if fi, err := os.Stat(filepath.Join(dir, hashKeyFile)); err != nil || fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("key file readable by others: %v %v", fi.Mode(), err)
	}
	b := &Builder{hashKey: k1}
	if bytes.Equal(b.orgHashKey("orgA"), b.orgHashKey("orgB")) || !bytes.Equal(b.orgHashKey("orgA"), b.orgHashKey("orgA")) {
		t.Fatal("org keys not distinct and stable")
	}
}

func TestRedactor(t *testing.T) {
	secret := "s3cr3t/value+=?"
	r := NewRedactor([]string{secret, "", "other"})
	forms := []string{
		secret,
		base64.StdEncoding.EncodeToString([]byte(secret)),
		base64.RawURLEncoding.EncodeToString([]byte(secret)),
		url.QueryEscape(secret),
		url.PathEscape(secret),
	}
	for _, f := range forms {
		got := string(r.Redact([]byte("x " + f + " y other")))
		if strings.Contains(got, f) || strings.Contains(got, "other") || got != "x *** y ***" {
			t.Errorf("Redact(%q) = %q", f, got)
		}
	}
	if string(NewRedactor(nil).Redact([]byte("keep"))) != "keep" {
		t.Fatal("empty redactor changed input")
	}
}

func TestBuildPublicLogSettings(t *testing.T) {
	var red Redactor
	b := &Builder{cfg: Config{NewRedactor: func(values []string) Redactor {
		red = NewRedactor(values)
		return red
	}}}
	// Invalid org stops before any network or Docker call, after the build redactor is built.
	_, err := b.Build(context.Background(), &agentpb.Build{
		BuildSecrets: map[string]string{
			"PORT": "8080", "NODE_ENV": "production", "LOG_LEVEL": "info", "PASSWORD": "637912",
		},
		Redact: []string{"explicit-secret"}, GitToken: "git-secret",
	}, nil)
	if err == nil || red == nil {
		t.Fatal("expected validation failure after redactor initialization")
	}
	got := string(red.Redact([]byte("listen :8080 production info 637912 explicit-secret git-secret")))
	if want := "listen :8080 production info *** *** ***"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

// Two secrets that overlap in the output: the old longest-first replace masked one and left
// the rest of the other readable.
func TestRedactorOverlappingSecrets(t *testing.T) {
	r := NewRedactor([]string{"AAAA1111BBBB", "BBBB2222CCCC"})
	got := string(r.Redact([]byte("x AAAA1111BBBB2222CCCC y")))
	if got != "x *** y" {
		t.Fatalf("got %q", got)
	}
	var out []string
	w := newLineWriter(r, func(b []byte) { out = append(out, string(b)) })
	_, _ = w.Write([]byte("a AAAA1111BB"))
	_, _ = w.Write([]byte("BB2222CCCC b\n"))
	w.Flush()
	if strings.Join(out, "") != "a *** b\n" {
		t.Fatalf("line writer: %q", out)
	}
}

// A line longer than maxLine is cut without splitting a secret at the cut.
func TestLineWriterLongLineKeepsSecretWhole(t *testing.T) {
	secret := "0123456789abcdef"
	var out []byte
	w := newLineWriter(NewRedactor([]string{secret}), func(b []byte) { out = append(out, b...) })
	line := strings.Repeat("x", maxLine-5) + secret + "tail"
	for i := 0; i < len(line); i += 7 {
		_, _ = w.Write([]byte(line[i:min(i+7, len(line))]))
	}
	w.Flush()
	if strings.Contains(string(out), "0123") || strings.Contains(string(out), "cdef") {
		t.Fatal("secret split across the maxLine cut leaked")
	}
}

func TestLineWriterDoesNotSplitSecrets(t *testing.T) {
	var got []string
	w := newLineWriter(NewRedactor([]string{"TOPSECRET"}), func(b []byte) { got = append(got, string(b)) })
	_, _ = w.Write([]byte("line one TOP"))
	_, _ = w.Write([]byte("SECRET end\nnext "))
	_, _ = w.Write([]byte("TOPSEC"))
	_, _ = w.Write([]byte("RET\n"))
	w.Line("tail")
	_, _ = w.Write([]byte("partial TOPSECRET"))
	w.Flush()
	all := strings.Join(got, "")
	if strings.Contains(all, "TOPSECRET") || strings.Contains(all, "TOP") && strings.Contains(all, "SECRET end") {
		t.Fatalf("leak: %q", got)
	}
	if all != "line one *** end\nnext ***\ntail\npartial ***" {
		t.Fatalf("got %q", all)
	}
}

func TestSameRegistry(t *testing.T) {
	if !sameRegistry("registry.example.com:5000", "https://registry.example.com:5000/") {
		t.Fatal("same host not matched")
	}
	if sameRegistry("registry-1.docker.io", "registry.example.com") {
		t.Fatal("different host matched")
	}
	auth := registryAuth(&agentpb.RegistryAuth{Server: "reg.example.com", Username: "u", Password: "p"})
	if ac, _ := auth(context.Background(), "registry-1.docker.io", nil, nil); ac.Password != "" {
		t.Fatal("push credentials sent to another registry")
	}
	if ac, _ := auth(context.Background(), "reg.example.com", nil, nil); ac.Password != "p" {
		t.Fatal("push credentials missing")
	}
	if ac, _ := registryAuth(nil)(context.Background(), "reg.example.com", nil, nil); ac.Password != "" {
		t.Fatal("credentials without push")
	}
}

func TestRailpackVersionMatchesModule(t *testing.T) {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		t.Skip("no build info")
	}
	for _, d := range bi.Deps {
		switch d.Path {
		case "github.com/railwayapp/railpack":
			if d.Version != RailpackVersion {
				t.Fatalf("railpack module %s, frontend pinned to %s", d.Version, RailpackVersion)
			}
		case "github.com/moby/buildkit":
			if d.Version != BuildkitVersion {
				t.Fatalf("buildkit module %s, buildkitd image pinned to %s", d.Version, BuildkitVersion)
			}
		}
	}
	if !strings.Contains(DefaultRailpackFrontend, ":"+RailpackVersion+"@sha256:") {
		t.Fatal("frontend image not pinned by tag and digest")
	}
}

func TestBuildRejectsBadRequests(t *testing.T) {
	b, err := New(Config{AllowLocalGit: true, NamePrefix: "berth-test-unit-"})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	good := func() *agentpb.Build {
		return &agentpb.Build{OrgId: "org1", ProjectId: "prj1", ServiceId: "svc1", Image: "berth/svc1:dep1", RepoUrl: "https://example.com/a.git"}
	}
	tests := map[string]func(*agentpb.Build){
		"org id":      func(r *agentpb.Build) { r.OrgId = "../x" },
		"empty org":   func(r *agentpb.Build) { r.OrgId = "" },
		"project id":  func(r *agentpb.Build) { r.ProjectId = "a b" },
		"image":       func(r *agentpb.Build) { r.Image = "" },
		"image attrs": func(r *agentpb.Build) { r.Image = "x,push=true" },
		"secret name": func(r *agentpb.Build) { r.BuildSecrets = map[string]string{"A=B": "v"} },
		"env name":    func(r *agentpb.Build) { r.BuildEnv = map[string]string{"-x": "v"} },
		"secret as env": func(r *agentpb.Build) {
			r.BuildSecrets = map[string]string{"K": "v"}
			r.BuildEnv = map[string]string{"K": "v"}
		},
		"http url": func(r *agentpb.Build) { r.RepoUrl = "http://example.com/a.git" },
		"platform": func(r *agentpb.Build) { r.Platform = "linux/386" },
	}
	for name, mut := range tests {
		t.Run(name, func(t *testing.T) {
			r := good()
			mut(r)
			if _, err := b.Build(context.Background(), r, nil); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	if _, err := b.Build(context.Background(), nil, nil); err == nil {
		t.Fatal("nil request accepted")
	}
}

func TestValidPlatform(t *testing.T) {
	tests := []struct {
		platform string
		wantErr  bool
	}{
		{platform: "", wantErr: false},
		{platform: "linux/amd64"},
		{platform: "linux/arm64"},
		{platform: "linux/386", wantErr: true},
		{platform: "linux/arm64/v8", wantErr: true},
		{platform: "linux/amd64,linux/arm64", wantErr: true},
		{platform: "Linux/amd64", wantErr: true},
		{platform: " linux/amd64", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.platform, func(t *testing.T) {
			err := validPlatform(tt.platform)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validPlatform(%q) = %v, wantErr %v", tt.platform, err, tt.wantErr)
			}
		})
	}
}

func TestBuildErrorsAreRedacted(t *testing.T) {
	b, err := New(Config{NamePrefix: "berth-test-unit-"})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	var logged strings.Builder
	tok := "ghs_SUPERSECRET"
	_, err = b.Build(context.Background(), &agentpb.Build{
		OrgId: "org1", ProjectId: "p", Image: "berth/s:d",
		RepoUrl: "https://127.0.0.1:1/" + tok + ".git", GitToken: tok,
	}, func(c []byte) { logged.Write(c) })
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), tok) || strings.Contains(logged.String(), tok) {
		t.Fatalf("token leaked: err=%v log=%q", err, logged.String())
	}
	if errors.Unwrap(err) != nil {
		t.Fatal("build error exposes its cause")
	}
}

func TestBuildCanceled(t *testing.T) {
	b, err := New(Config{AllowLocalGit: true, NamePrefix: "berth-test-unit-"})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = b.Build(ctx, &agentpb.Build{OrgId: "o", ProjectId: "p", Image: "berth/s:d", RepoUrl: "file://" + t.TempDir()}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

func TestResolvedBuildEnv(t *testing.T) {
	for _, tc := range []struct{ name, repo, marker, initial, want string }{
		{"branch checkout", "https://github.com/acme/app", "1", "", "actual"},
		{"pinned checkout", "https://github.com/acme/app", "1", "requested", "actual"},
		{"editor revision is not git", "", "1", "revision", ""},
		{"old panel", "https://github.com/acme/app", "", "user-value", "user-value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &agentpb.Build{RepoUrl: tc.repo, BuildEnv: map[string]string{"BERTH": tc.marker, "BERTH_GIT_COMMIT_SHA": tc.initial, "CUSTOM": "keep"}, BuildSecrets: map[string]string{"NPM_TOKEN": "private"}}
			env := resolvedBuildEnv(req, "actual")
			if env["BERTH_GIT_COMMIT_SHA"] != tc.want || env["CUSTOM"] != "keep" {
				t.Fatal(env)
			}
			if _, ok := env["NPM_TOKEN"]; ok {
				t.Fatal("secret became public")
			}
			if req.BuildEnv["BERTH_GIT_COMMIT_SHA"] != tc.initial {
				t.Fatal("input map mutated")
			}
		})
	}
}

func TestRemoteRegistryCache(t *testing.T) {
	push := &agentpb.RegistryAuth{Server: "reg.berth.internal:5000", Username: "u", Password: "p"}

	imp, exp := remoteRegistryCache(push, "reg.berth.internal:5000/org1/svc1:buildcache-prod", false)
	if len(imp) != 1 || len(exp) != 1 || imp[0].Type != "registry" || exp[0].Attrs["mode"] != "max" || exp[0].Attrs["ignore-error"] != "true" {
		t.Fatalf("unexpected cache entries: imp=%+v exp=%+v", imp, exp)
	}
	// Disabled when no-cache is set (e.g. secret-bearing worker apps).
	if i, e := remoteRegistryCache(push, "reg.berth.internal:5000/org1/svc1:buildcache-prod", true); i != nil || e != nil {
		t.Fatalf("no-cache must disable remote registry cache")
	}
	// Refuses third-party registries or comma injection.
	if i, e := remoteRegistryCache(push, "evil.example.com/org1/svc1:cache", false); i != nil || e != nil {
		t.Fatalf("third-party registry cache ref must be rejected")
	}
	if i, e := remoteRegistryCache(push, "reg.berth.internal:5000/org1/svc1:c,mode=min", false); i != nil || e != nil {
		t.Fatalf("comma-injected cache ref must be rejected")
	}
	if i, e := remoteRegistryCache(nil, "reg.berth.internal:5000/org1/svc1:cache", false); i != nil || e != nil {
		t.Fatalf("nil push auth must disable remote cache")
	}
}
