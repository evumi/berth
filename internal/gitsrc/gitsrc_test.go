package gitsrc

import (
	"context"
	"encoding/base64"
	"errors"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/evumi/berth/internal/agent/netguard"
)

func TestValidateURL(t *testing.T) {
	tests := []struct {
		url        string
		allowLocal bool
		ok         bool
	}{
		{"https://github.com/acme/app.git", false, true},
		{"https://git.example.com:8443/acme/app", false, true},
		{"http://github.com/acme/app.git", false, false},
		{"ssh://git@github.com/acme/app.git", false, false},
		{"git@github.com:acme/app.git", false, false},
		{"git://github.com/acme/app.git", false, false},
		{"https://user:pass@github.com/acme/app.git", false, false},
		{"https://token@github.com/acme/app.git", false, false},
		{"https://github.com/acme/app.git?x=1", false, false},
		{"https://github.com/acme/app.git#frag", false, false},
		{"https:///acme/app.git", false, false},
		{"https://github.com/acme/app .git", false, false},
		{"ext::sh -c touch% /tmp/pwned", false, false},
		{"file:///tmp/repo", false, false},
		{"file:///tmp/repo", true, true},
		{"file://host/tmp/repo", true, false},
		{"file:relative", true, false},
		{"", false, false},
		{"/tmp/repo", true, false},
	}
	for _, tt := range tests {
		_, err := ValidateURL(tt.url, tt.allowLocal)
		if (err == nil) != tt.ok {
			t.Errorf("ValidateURL(%q, %v) err = %v, want ok=%v", tt.url, tt.allowLocal, err, tt.ok)
		}
		if err != nil && !errors.Is(err, ErrInvalidURL) {
			t.Errorf("ValidateURL(%q) err %v is not ErrInvalidURL", tt.url, err)
		}
	}
}

func TestValidateURLErrorDoesNotEchoCredentials(t *testing.T) {
	_, err := ValidateURL("https://x-access-token:supersecret@github.com/a/b", false)
	if err == nil || strings.Contains(err.Error(), "supersecret") {
		t.Fatalf("err = %v", err)
	}
}

func TestValidateRef(t *testing.T) {
	good := []string{"", "main", "feature/x", "v1.2.3", "refs/heads/main", strings.Repeat("a", 40)}
	bad := []string{"-main", "--upload-pack=x", "a..b", "a b", "a~1", "a^", "a:b", "a\\b", "a@{1}", "x.lock", "/abs", "x/", "a\x00b", "a//b"}
	for _, r := range good {
		if err := ValidateRef(r); err != nil {
			t.Errorf("ValidateRef(%q) = %v", r, err)
		}
	}
	for _, r := range bad {
		if err := ValidateRef(r); err == nil {
			t.Errorf("ValidateRef(%q) accepted", r)
		}
	}
}

func TestIsCommitSHA(t *testing.T) {
	if !IsCommitSHA("0123456789abcdef0123456789abcdef01234567") {
		t.Fatal("sha not detected")
	}
	for _, s := range []string{"main", "0123456", "0123456789ABCDEF0123456789abcdef01234567", strings.Repeat("a", 41)} {
		if IsCommitSHA(s) {
			t.Errorf("IsCommitSHA(%q) = true", s)
		}
	}
}

func TestCleanRelPath(t *testing.T) {
	tests := []struct {
		in, want string
		ok       bool
	}{
		{"", ".", true},
		{".", ".", true},
		{"./", ".", true},
		{"apps/web", "apps/web", true},
		{"./apps/web/", "apps/web", true},
		{"apps/../web", "web", true},
		{"apps\\web", "apps/web", true},
		{"..", "", false},
		{"../x", "", false},
		{"apps/../../x", "", false},
		{"/etc", "", false},
		{"\\etc", "", false},
		{"a\x00b", "", false},
	}
	for _, tt := range tests {
		got, err := CleanRelPath(tt.in)
		if (err == nil) != tt.ok || got != tt.want {
			t.Errorf("CleanRelPath(%q) = %q, %v; want %q ok=%v", tt.in, got, err, tt.want, tt.ok)
		}
		if err != nil && !errors.Is(err, ErrPathEscape) {
			t.Errorf("CleanRelPath(%q) err %v is not ErrPathEscape", tt.in, err)
		}
	}
}

func TestJoinWithinRejectsSymlinkEscape(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(root, "apps", "web"), 0o755))
	must(t, os.Symlink(outside, filepath.Join(root, "escape")))
	must(t, os.Symlink("apps", filepath.Join(root, "inner")))

	if got, err := JoinWithin(root, "apps/web"); err != nil || got != filepath.Join(root, "apps", "web") {
		t.Fatalf("apps/web: %q %v", got, err)
	}
	if got, err := JoinWithin(root, "inner/web"); err != nil || got != filepath.Join(root, "apps", "web") {
		t.Fatalf("inner/web: %q %v", got, err)
	}
	for _, p := range []string{"escape", "escape/x", "../", "/etc"} {
		if _, err := JoinWithin(root, p); err == nil {
			t.Errorf("JoinWithin(%q) accepted", p)
		}
	}
}

func TestSymlinkWithin(t *testing.T) {
	tests := []struct {
		name, target string
		ok           bool
	}{
		{"a/link", "../b", true},
		{"a/link", "b/c", true},
		{"link", "a/../b", true},
		{"a/link", "../../b", false},
		{"link", "..", false},
		{"link", "/etc/passwd", false},
		{"link", "", false},
	}
	for _, tt := range tests {
		if got := symlinkWithin(nil, tt.name, tt.target); got != tt.ok {
			t.Errorf("symlinkWithin(%q, %q) = %v", tt.name, tt.target, got)
		}
	}
}

func TestSymlinkWithinFollowsOtherLinks(t *testing.T) {
	up := strings.Repeat("l/", 12) + strings.Repeat("../", 12) + "etc/hostname"
	tests := []struct {
		links map[string]string
		name  string
		ok    bool
	}{
		{map[string]string{"l": ".", "package.json": up}, "package.json", false},
		{map[string]string{"a/up": "..", "x": "a/up/a/up/.."}, "x", false},
		{map[string]string{"a/b": "../c", "c/d": "x", "link": "a/b/d"}, "link", true},
		{map[string]string{"loop1": "loop2", "loop2": "loop1"}, "loop1", false},
		{map[string]string{"d/abs": "/etc", "x": "d/abs/passwd"}, "x", false},
	}
	for _, tt := range tests {
		if got := symlinkWithin(tt.links, tt.name, tt.links[tt.name]); got != tt.ok {
			t.Errorf("%v: symlinkWithin(%q) = %v, want %v", tt.links, tt.name, got, tt.ok)
		}
	}
}

func TestCloneRejectsSymlinkChainEscape(t *testing.T) {
	f := newFixture(t)
	up := strings.Repeat("l/", 12) + strings.Repeat("../", 12) + "etc/hostname"
	f.commit(t, "c", map[string]string{"l": "symlink:.", "package.json": "symlink:" + up})
	co, err := Clone(context.Background(), Options{URL: f.url(), AllowLocal: true, TempDir: t.TempDir()})
	if err == nil {
		co.Close()
		t.Fatal("symlink chain that escapes the checkout was accepted")
	}
	if !errors.Is(err, ErrPathEscape) {
		t.Fatalf("err = %v, want ErrPathEscape", err)
	}
}

func TestScrub(t *testing.T) {
	tok := "ghs_abc+/def=="
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok))
	in := strings.Join([]string{
		"raw " + tok,
		"query " + url.QueryEscape(tok),
		"path " + url.PathEscape(tok),
		"b64 " + base64.StdEncoding.EncodeToString([]byte(tok)),
		"b64url " + base64.RawURLEncoding.EncodeToString([]byte(tok)),
		"Authorization: Basic " + basic,
	}, "\n")
	out := Scrub(in, tok)
	for _, leak := range []string{tok, url.QueryEscape(tok), basic, base64.StdEncoding.EncodeToString([]byte(tok))} {
		if strings.Contains(out, leak) {
			t.Fatalf("scrubbed output still contains %q:\n%s", leak, out)
		}
	}
	if Scrub("nothing", "") != "nothing" {
		t.Fatal("empty token changed input")
	}
}

func TestScrubErrKeepsSentinels(t *testing.T) {
	err := scrubErr(errors.Join(ErrTooLarge, errors.New("token=sekrit")), "sekrit")
	if strings.Contains(err.Error(), "sekrit") {
		t.Fatalf("token leaked: %v", err)
	}
	if !errors.Is(err, ErrTooLarge) {
		t.Fatal("lost ErrTooLarge")
	}
	if errors.Unwrap(err) != nil {
		t.Fatal("scrubbed error must not expose the original")
	}
}

func TestFirstLine(t *testing.T) {
	if got := firstLine("\nfix: thing\r\n\nbody"); got != "fix: thing" {
		t.Fatalf("got %q", got)
	}
}

func TestDialControl(t *testing.T) {
	strict := context.Background()
	lan := context.WithValue(context.Background(), policyKey{}, netguard.Policy{AllowPrivate: true})
	for _, a := range []string{"127.0.0.1:443", "[::1]:443", "169.254.169.254:443", "0.0.0.0:443",
		"10.0.0.5:443", "192.168.1.10:443", "100.64.0.7:443", "[fd7a:115c:a1e0::1]:443", "[::ffff:10.0.0.5]:443"} {
		if err := dialControl(strict, "tcp", a, nil); !errors.Is(err, netguard.ErrNotAllowed) {
			t.Errorf("%s allowed by default (%v)", a, err)
		}
	}
	for _, a := range []string{"127.0.0.1:443", "169.254.169.254:443", "100.100.100.200:80"} {
		if err := dialControl(lan, "tcp", a, nil); err == nil {
			t.Errorf("%s allowed with --allow-private-dials", a)
		}
	}
	if err := dialControl(lan, "tcp", "10.0.0.5:443", nil); err != nil {
		t.Errorf("private forge refused with --allow-private-dials: %v", err)
	}
	if err := dialControl(strict, "tcp", "140.82.112.3:443", nil); err != nil {
		t.Errorf("public address refused: %v", err)
	}
}

// A clone URL pointing at a private address fails with "address not allowed" only, never the
// resolved address or a connection detail.
func TestClonePrivateAddressRefused(t *testing.T) {
	for _, u := range []string{"https://10.1.2.3:8443/acme/app.git", "https://127.0.0.1:1/acme/app.git"} {
		_, err := Clone(context.Background(), Options{URL: u, TempDir: t.TempDir(), Timeout: 10 * time.Second})
		if !errors.Is(err, netguard.ErrNotAllowed) {
			t.Fatalf("%s: err = %v", u, err)
		}
		if strings.Contains(err.Error(), "10.1.2.3") || strings.Contains(err.Error(), "127.0.0.1") || strings.Contains(err.Error(), "dial") {
			t.Fatalf("%s: error reveals the address: %v", u, err)
		}
	}
}

// ---- clones from a local repository ----

type fixture struct {
	dir  string
	repo *git.Repository
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	repo, err := git.PlainInitWithOptions(dir, &git.PlainInitOptions{
		InitOptions: git.InitOptions{DefaultBranch: plumbing.NewBranchReferenceName("main")},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{dir: dir, repo: repo}
}

func (f *fixture) commit(t *testing.T, msg string, files map[string]string) plumbing.Hash {
	t.Helper()
	wt, err := f.repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		p := filepath.Join(f.dir, filepath.FromSlash(name))
		must(t, os.MkdirAll(filepath.Dir(p), 0o755))
		if after, ok := strings.CutPrefix(content, "symlink:"); ok {
			must(t, os.Symlink(after, p))
		} else {
			must(t, os.WriteFile(p, []byte(content), 0o644))
		}
		if _, err := wt.Add(name); err != nil {
			t.Fatal(err)
		}
	}
	h, err := wt.Commit(msg, &git.CommitOptions{Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()}})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func (f *fixture) url() string { return "file://" + f.dir }

func TestCloneLocal(t *testing.T) {
	f := newFixture(t)
	first := f.commit(t, "first commit\n\nbody", map[string]string{"README": "v1", "apps/web/index.js": "1"})
	second := f.commit(t, "second", map[string]string{"README": "v2"})
	ref, err := f.repo.CreateTag("v1", first, nil)
	if err != nil || ref == nil {
		t.Fatal(err)
	}
	must(t, f.repo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName("feature"), first)))

	ctx := context.Background()
	tmp := t.TempDir()
	tests := []struct {
		name, ref, subdir string
		wantSHA           plumbing.Hash
		wantMsg, readme   string
	}{
		{"default head", "", "", second, "second", "v2"},
		{"branch", "main", "", second, "second", "v2"},
		{"other branch", "feature", "", first, "first commit", "v1"},
		{"tag", "v1", "", first, "first commit", "v1"},
		{"full ref", "refs/heads/main", "", second, "second", "v2"},
		{"sha", first.String(), "apps/web", first, "first commit", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			co, err := Clone(ctx, Options{URL: f.url(), Ref: tt.ref, Subdir: tt.subdir, AllowLocal: true, TempDir: tmp})
			if err != nil {
				t.Fatal(err)
			}
			defer co.Close()
			if co.CommitSHA != tt.wantSHA.String() || co.CommitMessage != tt.wantMsg {
				t.Fatalf("got %s %q", co.CommitSHA, co.CommitMessage)
			}
			if tt.readme != "" {
				b, err := os.ReadFile(filepath.Join(co.Dir, "README"))
				if err != nil || string(b) != tt.readme {
					t.Fatalf("README = %q, %v", b, err)
				}
			}
			if tt.subdir != "" && co.Dir != filepath.Join(co.Root, filepath.FromSlash(tt.subdir)) {
				t.Fatalf("dir %s", co.Dir)
			}
			parent := filepath.Dir(co.Root)
			must(t, co.Close())
			if _, err := os.Stat(parent); !os.IsNotExist(err) {
				t.Fatalf("checkout not removed: %v", err)
			}
		})
	}
	// No temp directories left behind.
	if ents, _ := os.ReadDir(tmp); len(ents) != 0 {
		t.Fatalf("leftover temp dirs: %v", ents)
	}
}

func TestCloneLocalErrors(t *testing.T) {
	f := newFixture(t)
	f.commit(t, "c", map[string]string{"big": strings.Repeat("x", 4096), "dir/file": "x"})
	tmp := t.TempDir()
	ctx := context.Background()

	cases := []struct {
		name string
		opts Options
		is   error
	}{
		{"not allowed", Options{URL: f.url()}, ErrInvalidURL},
		{"bad ref", Options{URL: f.url(), Ref: "-x", AllowLocal: true}, ErrInvalidRef},
		{"missing branch", Options{URL: f.url(), Ref: "nope", AllowLocal: true}, ErrInvalidRef},
		{"missing sha", Options{URL: f.url(), Ref: strings.Repeat("a", 40), AllowLocal: true}, ErrInvalidRef},
		{"subdir escape", Options{URL: f.url(), Subdir: "../..", AllowLocal: true}, ErrPathEscape},
		{"too large", Options{URL: f.url(), AllowLocal: true, MaxBytes: 1024}, ErrTooLarge},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.opts.TempDir = tmp
			_, err := Clone(ctx, c.opts)
			if !errors.Is(err, c.is) {
				t.Fatalf("err = %v, want %v", err, c.is)
			}
		})
	}
	if _, err := Clone(ctx, Options{URL: f.url(), Subdir: "nope", AllowLocal: true, TempDir: tmp}); err == nil {
		t.Fatal("missing subdir accepted")
	}
	if ents, _ := os.ReadDir(tmp); len(ents) != 0 {
		t.Fatalf("leftover temp dirs: %v", ents)
	}
}

func TestCloneRejectsEscapingSymlink(t *testing.T) {
	f := newFixture(t)
	f.commit(t, "c", map[string]string{"package.json": "symlink:/etc/passwd"})
	_, err := Clone(context.Background(), Options{URL: f.url(), AllowLocal: true, TempDir: t.TempDir()})
	if !errors.Is(err, ErrPathEscape) {
		t.Fatalf("err = %v", err)
	}

	g := newFixture(t)
	g.commit(t, "c", map[string]string{"real/file": "x", "link": "symlink:real/file"})
	co, err := Clone(context.Background(), Options{URL: g.url(), AllowLocal: true, TempDir: t.TempDir()})
	if err != nil {
		t.Fatalf("internal symlink rejected: %v", err)
	}
	co.Close()
}

func TestCloneCanceled(t *testing.T) {
	f := newFixture(t)
	f.commit(t, "c", map[string]string{"a": "b"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Clone(ctx, Options{URL: f.url(), AllowLocal: true, TempDir: t.TempDir()})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

func TestCloneHTTPSErrorHasNoToken(t *testing.T) {
	// Loopback is refused by the dialer, so this fails fast without network access.
	tok := "ghs_TOPSECRETTOKEN"
	_, err := Clone(context.Background(), Options{URL: "https://127.0.0.1:1/acme/app.git", Token: tok, TempDir: t.TempDir(), Timeout: 10 * time.Second})
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), tok) || strings.Contains(err.Error(), base64.StdEncoding.EncodeToString([]byte("x-access-token:"+tok))) {
		t.Fatalf("token leaked: %v", err)
	}
	if !errors.Is(err, netguard.ErrNotAllowed) {
		t.Fatalf("expected dial refusal, got %v", err)
	}
}

// TestClonePublicHTTPS hits GitHub; run with BERTH_TEST_NETWORK=1.
func TestClonePublicHTTPS(t *testing.T) {
	if os.Getenv("BERTH_TEST_NETWORK") == "" {
		t.Skip("set BERTH_TEST_NETWORK=1")
	}
	const repoURL = "https://github.com/octocat/Hello-World.git"
	const sha = "7fd1a60b01f91b314f59955a4e4d4e80d8edf11d"
	ctx := context.Background()
	for _, ref := range []string{"", "master", sha} {
		co, err := Clone(ctx, Options{URL: repoURL, Ref: ref, TempDir: t.TempDir()})
		if err != nil {
			t.Fatalf("ref %q: %v", ref, err)
		}
		if ref == sha && co.CommitSHA != sha {
			t.Fatalf("sha %s", co.CommitSHA)
		}
		if _, err := os.Stat(filepath.Join(co.Dir, "README")); err != nil {
			t.Fatalf("ref %q: %v", ref, err)
		}
		co.Close()
	}
	if _, err := Clone(ctx, Options{URL: repoURL, TempDir: t.TempDir(), MaxBytes: 10}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("size limit: %v", err)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestValidateFetchRef(t *testing.T) {
	for _, tc := range []struct {
		ref string
		ok  bool
	}{
		{"", true},
		{"refs/pull/7/head", true},
		{"refs/merge-requests/12/head", true},
		{"main", false},
		{"pull/7/head", false},
		{"refs/pull/7/head:refs/heads/x", false},
		{"refs/pull/*/head", false},
		{"refs/pull/../x", false},
		{"refs/pull/7 /head", false},
		{"refs/pull/7\n/head", false},
		{"refs/pull/7\t/head", false},
		{"refs/pull/\x007/head", false},
		{"+refs/pull/7/head", false},
		{"refs/heads/-x/", false},
	} {
		err := ValidateFetchRef(tc.ref)
		if tc.ok != (err == nil) || (err != nil && !errors.Is(err, ErrInvalidRef)) {
			t.Errorf("ValidateFetchRef(%q) = %v, want ok=%v", tc.ref, err, tc.ok)
		}
	}
}

func TestCloneRejectsInvalidFetchRef(t *testing.T) {
	f := newFixture(t)
	h := f.commit(t, "c", map[string]string{"README": "x"})
	_, err := Clone(context.Background(), Options{URL: f.url(), Ref: h.String(), FetchRef: "refs/pull/1/head:x", AllowLocal: true, TempDir: t.TempDir()})
	if !errors.Is(err, ErrInvalidRef) {
		t.Fatalf("err = %v", err)
	}
}

// With a local transport that serves the SHA, a valid FetchRef changes nothing.
func TestCloneLocalFetchRefIgnoredWhenSHAServed(t *testing.T) {
	f := newFixture(t)
	h := f.commit(t, "c", map[string]string{"README": "x"})
	co, err := Clone(context.Background(), Options{URL: f.url(), Ref: h.String(), FetchRef: "refs/pull/1/head", AllowLocal: true, TempDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer co.Close()
	if co.CommitSHA != h.String() {
		t.Fatalf("sha %s", co.CommitSHA)
	}
}

func TestFetchRefSpec(t *testing.T) {
	got := FetchRefSpec("refs/pull/7/head")
	if string(got) != "+refs/pull/7/head:refs/remotes/origin/berth-pull" {
		t.Fatalf("refspec = %q", got)
	}
	if err := got.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestNormalizeHostPort(t *testing.T) {
	for in, want := range map[string]string{
		"Git.Corp.Example":       "git.corp.example:443",
		"git.corp.example:8443":  "git.corp.example:8443",
		"GIT.corp.example.:443":  "git.corp.example:443",
		"10.0.0.5":               "10.0.0.5:443",
		"[fd7a:115c:a1e0::1]":    "[fd7a:115c:a1e0::1]:443",
		"[fd7a:115c:a1e0::1]:81": "[fd7a:115c:a1e0::1]:81",
	} {
		if got, ok := normalizeHostPort(in); !ok || got != want {
			t.Errorf("normalizeHostPort(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "  ", ":443", "a b", "evil@host"} {
		if got, ok := normalizeHostPort(in); ok {
			t.Errorf("normalizeHostPort(%q) = %q, want refused", in, got)
		}
	}
}

// The allowed host may reach a private address; any other host, and loopback, link-local and
// metadata addresses even for the allowed host, may not. The dial address is checked as the
// transport dials it: host:port first, then the resolved IP in the Control hook.
func TestAllowPrivateHostDialPolicy(t *testing.T) {
	// Built the way Clone builds it, so the test fails if Clone stops carrying the host.
	base, err := dialContext(context.Background(), Options{AllowPrivateHost: "Git.Corp.Example"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		target    string // what the transport dials (before resolution)
		resolved  string // what DNS returned
		wantAllow bool
	}{
		{"allowed host, private", "git.corp.example:443", "10.0.0.5:443", true},
		{"allowed host, mesh", "git.corp.example:443", "100.64.0.7:443", true},
		{"allowed host, ULA", "git.corp.example:443", "[fd7a:115c:a1e0::1]:443", true},
		{"allowed host, case", "GIT.corp.example:443", "10.0.0.5:443", true},
		{"allowed host, public", "git.corp.example:443", "140.82.112.3:443", true},
		{"allowed host, loopback", "git.corp.example:443", "127.0.0.1:443", false},
		{"allowed host, link-local", "git.corp.example:443", "169.254.1.1:443", false},
		{"allowed host, metadata", "git.corp.example:443", "169.254.169.254:443", false},
		{"allowed host, metadata v6", "git.corp.example:443", "[fd00:ec2::254]:443", false},
		{"allowed host, unspecified", "git.corp.example:443", "0.0.0.0:443", false},
		{"other host, private", "evil.example:443", "10.0.0.5:443", false},
		{"redirect host, private", "other.corp.example:443", "10.0.0.5:443", false},
		{"allowed host other port", "git.corp.example:8443", "10.0.0.5:8443", false},
		{"suffix host", "x.git.corp.example:443", "10.0.0.5:443", false},
		{"other host, public", "evil.example:443", "140.82.112.3:443", true},
	} {
		ctx := withHostPolicy(base, tc.target)
		err := dialControl(ctx, "tcp", tc.resolved, nil)
		if tc.wantAllow != (err == nil) {
			t.Errorf("%s: dialControl(%s via %s) = %v, want allow=%v", tc.name, tc.resolved, tc.target, err, tc.wantAllow)
		}
	}
	// Without the option the policy is untouched.
	noOpt := context.WithValue(context.Background(), policyKey{}, netguard.Policy{})
	if err := dialControl(withHostPolicy(noOpt, "git.corp.example:443"), "tcp", "10.0.0.5:443", nil); err == nil {
		t.Error("private address allowed without AllowPrivateHost")
	}
	// The agent's Deny list still applies to the allowed host.
	deny := context.WithValue(context.Background(), policyKey{}, netguard.Policy{Deny: func() ([]netguard.Rule, error) {
		return []netguard.Rule{{Prefix: netip.MustParsePrefix("172.20.0.0/16")}}, nil
	}})
	deny = context.WithValue(deny, allowPrivateHostKey{}, "git.corp.example:443")
	ctx := withHostPolicy(deny, "git.corp.example:443")
	if err := dialControl(ctx, "tcp", "172.20.0.9:443", nil); err == nil {
		t.Error("deny-listed address allowed for the allowed host")
	}
	if err := dialControl(ctx, "tcp", "10.0.0.5:443", nil); err != nil {
		t.Errorf("private address refused for the allowed host: %v", err)
	}
}

func TestDialContextRejectsBadAllowedHost(t *testing.T) {
	if _, err := dialContext(context.Background(), Options{AllowPrivateHost: "a b"}); err == nil {
		t.Fatal("an invalid allowed host was accepted")
	}
	ctx, err := dialContext(context.Background(), Options{})
	if err != nil || ctx.Value(allowPrivateHostKey{}) != nil {
		t.Fatalf("no allowed host expected: %v %v", err, ctx.Value(allowPrivateHostKey{}))
	}
}

func TestCloneRejectsInvalidUser(t *testing.T) {
	f := newFixture(t)
	h := f.commit(t, "c", map[string]string{"README": "x"})
	for _, user := range []string{"a:b", "a\nb", strings.Repeat("u", 256)} {
		if _, err := Clone(context.Background(), Options{URL: f.url(), Ref: h.String(), User: user, Token: "t", AllowLocal: true, TempDir: t.TempDir()}); err == nil {
			t.Errorf("user %q accepted", user)
		}
	}
}

func TestClonePersistentBareMirrorReuseAndIsolation(t *testing.T) {
	f := newFixture(t)
	h1 := f.commit(t, "initial", map[string]string{"app.txt": "v1"})
	must(t, f.repo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewTagReferenceName("v1.0.0"), h1)))

	cacheA := filepath.Join(t.TempDir(), "org-a-prod.git")
	cacheB := filepath.Join(t.TempDir(), "org-b-prod.git")

	// First clone populates persistent bare mirror cacheA.
	co1, err := Clone(context.Background(), Options{
		URL: f.url(), Ref: "main", AllowLocal: true, TempDir: t.TempDir(), CacheDir: cacheA,
	})
	if err != nil {
		t.Fatalf("first cached clone: %v", err)
	}
	if co1.CommitSHA != h1.String() {
		t.Fatalf("commit = %s, want %s", co1.CommitSHA, h1)
	}
	got, err := os.ReadFile(filepath.Join(co1.Dir, "app.txt"))
	must(t, err)
	if string(got) != "v1" {
		t.Fatalf("app.txt = %q, want v1", got)
	}
	co1.Close()

	// Checkout.Close() must remove only the isolated worktree, keeping cacheA intact.
	if _, err := os.Stat(co1.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree was not removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cacheA, "HEAD")); err != nil {
		t.Fatalf("bare mirror was deleted by Checkout.Close: %v", err)
	}

	// Tag disambiguation works cleanly against the warm mirror.
	coTag, err := Clone(context.Background(), Options{
		URL: f.url(), Ref: "v1.0.0", AllowLocal: true, TempDir: t.TempDir(), CacheDir: cacheA,
	})
	if err != nil {
		t.Fatalf("tag clone from mirror: %v", err)
	}
	defer coTag.Close()
	if coTag.CommitSHA != h1.String() {
		t.Fatalf("tag commit = %s, want %s", coTag.CommitSHA, h1)
	}

	// Incremental fetch after a new commit picks up v2 cleanly from the same mirror.
	h2 := f.commit(t, "second", map[string]string{"app.txt": "v2", "new.txt": "ok"})
	co2, err := Clone(context.Background(), Options{
		URL: f.url(), Ref: h2.String(), AllowLocal: true, TempDir: t.TempDir(), CacheDir: cacheA,
	})
	if err != nil {
		t.Fatalf("incremental cached clone: %v", err)
	}
	defer co2.Close()
	if co2.CommitSHA != h2.String() {
		t.Fatalf("commit = %s, want %s", co2.CommitSHA, h2)
	}
	got, err = os.ReadFile(filepath.Join(co2.Dir, "app.txt"))
	must(t, err)
	if string(got) != "v2" {
		t.Fatalf("app.txt = %q, want v2", got)
	}

	// Separate CacheDir remains completely isolated.
	coB, err := Clone(context.Background(), Options{
		URL: f.url(), Ref: "v1.0.0", AllowLocal: true, TempDir: t.TempDir(), CacheDir: cacheB,
	})
	if err != nil {
		t.Fatalf("isolated cacheB clone: %v", err)
	}
	defer coB.Close()
	if _, err := os.Stat(filepath.Join(cacheB, "HEAD")); err != nil {
		t.Fatalf("cacheB mirror missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(coB.Dir, "new.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("isolated tag checkout unexpectedly has v2 file: %v", err)
	}
}
