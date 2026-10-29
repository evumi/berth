package templates

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
			var fe *FetchError
			if !errors.As(err, &fe) {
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
	for i := 0; i < 80; i++ {
		entries = append(entries, tarEntry{name: "tpl-bbbb/skip/" + strings.Repeat("x", i+1), body: strings.Repeat("0", 1<<20)})
	}
	_, err := untar(bytes.NewReader(tarball(t, entries...)), "keep")
	var fe *FetchError
	if !errors.As(err, &fe) || !strings.Contains(fe.Msg, "too large") {
		t.Fatalf("want the archive rejected as too large, got %v", err)
	}
}
