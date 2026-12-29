package templates

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

type tarEntry struct {
	name, body, link string
	dir              bool
}

func tarball(t *testing.T, entries ...tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: 0644, Size: int64(len(e.body)), Typeflag: tar.TypeReg}
		switch {
		case e.dir:
			h.Typeflag, h.Size = tar.TypeDir, 0
		case e.link != "":
			h.Typeflag, h.Linkname, h.Size = tar.TypeSymlink, e.link, 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Size > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type tokenFor map[string]string // org -> token

func (m tokenFor) GitToken(_ context.Context, svc *core.Service) (string, error) {
	return m[svc.OrgID], nil
}

// fakeGitHub answers the commits and tarball APIs like GitHub does for evumi/tpl. With a token
// set, it is a private repository: anything else is a 404.
func fakeGitHub(t *testing.T, archive []byte, token string) *GitHub {
	t.Helper()
	sha := strings.Repeat("b", 40)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token != "" && r.Header.Get("Authorization") != "Bearer "+token {
			http.NotFound(w, r)
			return
		}
		switch r.URL.Path {
		case "/api/repos/evumi/tpl/commits/main":
			if r.Header.Get("Accept") != "application/vnd.github.sha" {
				http.Error(w, "accept", http.StatusBadRequest)
				return
			}
			w.Write([]byte(sha))
		case "/api/repos/evumi/tpl/tarball/" + sha:
			w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return &GitHub{Client: srv.Client(), API: srv.URL + "/api"}
}

func TestGitHubFetch(t *testing.T) {
	archive := tarball(t,
		tarEntry{name: "tpl-bbbb/", dir: true},
		tarEntry{name: "tpl-bbbb/README.md", body: "root readme"},
		tarEntry{name: "tpl-bbbb/app/package.json", body: "{}"},
		tarEntry{name: "tpl-bbbb/app/src/index.ts", body: "export {}"},
		tarEntry{name: "tpl-bbbb/app/link.ts", link: "../../etc/passwd"},
	)
	g := fakeGitHub(t, archive, "")
	ctx := context.Background()
	snap, err := g.Fetch(ctx, "org_a", "https://github.com/evumi/tpl", "main", "")
	if err != nil {
		t.Fatal(err)
	}
	if snap.Commit != strings.Repeat("b", 40) || len(snap.Files) != 3 || snap.Files["README.md"] != "root readme" || snap.Files["app/src/index.ts"] != "export {}" {
		t.Fatalf("snapshot: %+v", snap)
	}
	snap, err = g.Fetch(ctx, "org_a", "https://github.com/evumi/tpl.git", "main", "app")
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Files) != 2 || snap.Files["package.json"] != "{}" || snap.Files["src/index.ts"] != "export {}" {
		t.Fatalf("subdir snapshot: %+v", snap.Files)
	}
}

func TestGitHubFetchRejects(t *testing.T) {
	ctx := context.Background()
	good := tarball(t, tarEntry{name: "tpl-bbbb/package.json", body: "{}"})
	cases := []struct {
		name, repo, branch, subdir string
		archive                    []byte
	}{
		{"not github", "https://gitlab.com/evumi/tpl", "main", "", good},
		{"credentials", "https://u:p@github.com/evumi/tpl", "main", "", good},
		{"extra path", "https://github.com/evumi/tpl/tree/main", "main", "", good},
		{"unknown branch", "https://github.com/evumi/tpl", "dev", "", good},
		{"empty subdir", "https://github.com/evumi/tpl", "main", "missing", good},
		{"binary", "https://github.com/evumi/tpl", "main", "", tarball(t, tarEntry{name: "tpl-bbbb/logo.png", body: "\x89PNG\x00\x01"})},
		{"node_modules", "https://github.com/evumi/tpl", "main", "", tarball(t, tarEntry{name: "tpl-bbbb/node_modules/x/index.js", body: "x"})},
		{"file too large", "https://github.com/evumi/tpl", "main", "", tarball(t, tarEntry{name: "tpl-bbbb/big.txt", body: strings.Repeat("a", 1<<20+1)})},
		{"not gzip", "https://github.com/evumi/tpl", "main", "", []byte("plain text")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := fakeGitHub(t, tc.archive, "")
			_, err := g.Fetch(ctx, "org_a", tc.repo, tc.branch, tc.subdir)
			if _, ok := errors.AsType[*FetchError](err); !ok {
				t.Fatalf("want a FetchError, got %v", err)
			}
		})
	}
}

func TestGitHubFetchPrivateUsesOrgToken(t *testing.T) {
	ctx := context.Background()
	g := fakeGitHub(t, tarball(t, tarEntry{name: "tpl-bbbb/package.json", body: "{}"}), "tok-a")
	g.Tokens = tokenFor{"org_a": "tok-a"}
	if _, err := g.Fetch(ctx, "org_a", "https://github.com/evumi/tpl", "main", ""); err != nil {
		t.Fatalf("org with the token: %v", err)
	}
	_, err := g.Fetch(ctx, "org_b", "https://github.com/evumi/tpl", "main", "")
	var fe *FetchError
	if !errors.As(err, &fe) || !strings.Contains(fe.Msg, "404") || strings.Contains(fe.Msg, "tok-a") {
		t.Fatalf("org without the token: %v", err)
	}
}

func TestUntarBoundsTheArchive(t *testing.T) {
	// Highly compressible: a small download that would inflate past the unpack cap.
	var entries []tarEntry
	for i := range 80 {
		entries = append(entries, tarEntry{name: "tpl-bbbb/skip/" + strings.Repeat("x", i+1), body: strings.Repeat("0", 1<<20)})
	}
	_, err := untar(bytes.NewReader(tarball(t, entries...)), "keep")
	var fe *FetchError
	if !errors.As(err, &fe) || !strings.Contains(fe.Msg, "too large") {
		t.Fatalf("want the archive rejected as too large, got %v", err)
	}
}

func TestGitHubFetchCacheTTLAndETag304(t *testing.T) {
	sha1 := strings.Repeat("a", 40)
	sha2 := strings.Repeat("c", 40)
	arch1 := tarball(t, tarEntry{name: "tpl-aaaa/package.json", body: `{"v":1}`})
	arch2 := tarball(t, tarEntry{name: "tpl-cccc/package.json", body: `{"v":2}`})

	var curSHA atomic.Value
	curSHA.Store(sha1)
	var commitHits, tarballHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/repos/evumi/tpl/commits/main":
			commitHits.Add(1)
			sha := curSHA.Load().(string)
			etag := `"` + sha[:8] + `"`
			if r.Header.Get("If-None-Match") == etag {
				w.Header().Set("ETag", etag)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", etag)
			_, _ = w.Write([]byte(sha))
		case "/api/repos/evumi/tpl/tarball/" + sha1:
			tarballHits.Add(1)
			_, _ = w.Write(arch1)
		case "/api/repos/evumi/tpl/tarball/" + sha2:
			tarballHits.Add(1)
			_, _ = w.Write(arch2)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	g := &GitHub{
		Client: srv.Client(),
		API:    srv.URL + "/api",
		Now:    func() time.Time { return now },
	}
	ctx := context.Background()

	// 1st fetch populates branch + snapshot caches.
	s1, err := g.Fetch(ctx, "org_a", "https://github.com/evumi/tpl", "main", "")
	if err != nil || s1.Commit != sha1 || s1.Files["package.json"] != `{"v":1}` {
		t.Fatalf("first fetch: %+v err=%v", s1, err)
	}
	if commitHits.Load() != 1 || tarballHits.Load() != 1 {
		t.Fatalf("expected 1 commit + 1 tarball hit, got %d / %d", commitHits.Load(), tarballHits.Load())
	}

	// Mutating returned map must not corrupt cached files.
	s1.Files["package.json"] = "mutated"

	// 2nd fetch within 5m hits both caches with zero HTTP calls.
	now = now.Add(2 * time.Minute)
	s2, err := g.Fetch(ctx, "org_a", "https://github.com/evumi/tpl", "main", "")
	if err != nil || s2.Commit != sha1 || s2.Files["package.json"] != `{"v":1}` {
		t.Fatalf("cached fetch: %+v err=%v", s2, err)
	}
	if commitHits.Load() != 1 || tarballHits.Load() != 1 {
		t.Fatalf("expected cached hit with 0 new HTTP requests, got %d / %d", commitHits.Load(), tarballHits.Load())
	}

	// Advance past 5m TTL: branch revalidates via ETag (304) and snapshot cache expires cleanly.
	now = now.Add(4 * time.Minute)
	s3, err := g.Fetch(ctx, "org_a", "https://github.com/evumi/tpl", "main", "")
	if err != nil || s3.Commit != sha1 || s3.Files["package.json"] != `{"v":1}` {
		t.Fatalf("304 fetch: %+v err=%v", s3, err)
	}
	if commitHits.Load() != 2 {
		t.Fatalf("expected commit revalidation hit=2, got %d", commitHits.Load())
	}

	// Advance past TTL with a new commit SHA: fetches new tarball.
	curSHA.Store(sha2)
	now = now.Add(6 * time.Minute)
	s4, err := g.Fetch(ctx, "org_a", "https://github.com/evumi/tpl", "main", "")
	if err != nil || s4.Commit != sha2 || s4.Files["package.json"] != `{"v":2}` {
		t.Fatalf("updated sha fetch: %+v err=%v", s4, err)
	}
}

// Without an ETag nothing confirms an expired commit, so it is asked for again.
func TestExpiredBranchWithoutETagIsReadAgain(t *testing.T) {
	var sha atomic.Value
	sha.Store(strings.Repeat("a", 40))
	archive := tarball(t, tarEntry{name: "tpl-x/package.json", body: `{}`})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/commits/") {
			_, _ = w.Write([]byte(sha.Load().(string)))
			return
		}
		_, _ = w.Write(archive)
	}))
	t.Cleanup(srv.Close)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	g := &GitHub{Client: srv.Client(), API: srv.URL, Now: func() time.Time { return now }}
	fetch := func() string {
		t.Helper()
		s, err := g.Fetch(context.Background(), "org_a", "https://github.com/evumi/tpl", "main", "")
		if err != nil {
			t.Fatal(err)
		}
		return s.Commit
	}
	fetch()
	want := strings.Repeat("b", 40)
	sha.Store(want)
	now = now.Add(githubFetchCacheTTL)
	if got := fetch(); got != want {
		t.Fatalf("commit after expiry = %s, want the branch's new one", got)
	}
}

func TestSnapshotCacheStaysWithinItsByteBudget(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	g := &GitHub{}
	size := func() (n int) {
		for _, e := range g.snapCache {
			for name, content := range e.files {
				n += len(name) + len(content)
			}
		}
		return n
	}
	big := map[string]string{"a.txt": strings.Repeat("x", 8<<20)}
	key := func(i int) githubSnapKey { return githubSnapKey{sha: strconv.Itoa(i)} }
	for i := range 10 {
		now = now.Add(time.Second)
		g.cacheSnapshot(key(i), big, now)
		if size() > maxGitHubCacheBytes {
			t.Fatalf("%d bytes cached after %d snapshots", size(), i+1)
		}
		if _, ok := g.snapCache[key(i)]; !ok {
			t.Fatalf("snapshot %d was not cached", i)
		}
	}
	if _, ok := g.snapCache[key(0)]; ok {
		t.Fatal("the oldest snapshot outlived newer ones")
	}
	g.cacheSnapshot(key(99), map[string]string{"a": "b"}, now.Add(githubFetchCacheTTL))
	if len(g.snapCache) != 1 {
		t.Fatalf("%d snapshots kept, want only the unexpired one", len(g.snapCache))
	}
}
