package updates

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

const goodToken = "github_pat_0123456789abcdefABCDEF"

func testClient(f *fakeGitHub) *Client {
	return &Client{HTTP: NewHTTPClient(10 * time.Second), NPMURL: f.npm.URL, GitHubAPI: f.api.URL, Repo: "evumi/berth", Package: DefaultPackage}
}

func TestNPMVersions(t *testing.T) {
	f := newFakeGitHub(t, goodToken)
	f.set(func(f *fakeGitHub) { f.latest, f.next = "0.0.2", "0.1.0-rc.1" })
	latest, next, err := testClient(f).NPMVersions(context.Background())
	if err != nil || latest != "0.0.2" || next != "0.1.0-rc.1" {
		t.Fatalf("%q %q %v", latest, next, err)
	}
}

func TestReleaseErrors(t *testing.T) {
	ctx := context.Background()
	f := newFakeGitHub(t, goodToken)
	f.releases["v0.0.2"] = buildRelease(t, "v0.0.2", nil, []byte("panel"))
	c := testClient(f)

	r, err := c.Release(ctx, goodToken, "v0.0.2")
	if err != nil || r.Tag != "v0.0.2" || len(r.Assets) == 0 || !strings.Contains(r.Body, "faster") {
		t.Fatalf("release: %+v %v", r, err)
	}
	// Missing release while the repository is visible: still publishing.
	if _, err := c.Release(ctx, goodToken, "v0.0.3"); !errors.Is(err, ErrPublishing) {
		t.Fatalf("missing release: %v", err)
	}
	var ce *CheckError
	if _, err := c.Release(ctx, "", "v0.0.2"); !errors.As(err, &ce) || ce.Code != CodeTokenMissing {
		t.Fatalf("no token: %v", err)
	}
	_, err = c.Release(ctx, "github_pat_wrongwrongwrongwrong", "v0.0.2")
	if !errors.As(err, &ce) || ce.Code != CodeTokenInvalid || strings.Contains(err.Error(), "wrongwrong") {
		t.Fatalf("bad token: %v", err)
	}
	f.set(func(f *fakeGitHub) { f.limited = true })
	if _, err := c.Release(ctx, goodToken, "v0.0.2"); !errors.As(err, &ce) || ce.Code != CodeRateLimited {
		t.Fatalf("rate limit: %v", err)
	}
	// A repository the token cannot see answers 404 for everything.
	c.Repo = "evumi/other"
	f.set(func(f *fakeGitHub) { f.limited = false })
	if _, err := c.Release(ctx, goodToken, "v0.0.2"); !errors.As(err, &ce) || ce.Code != CodeNotFound {
		t.Fatalf("invisible repo: %v", err)
	}
}

func TestDownloadDoesNotLeakToken(t *testing.T) {
	ctx := context.Background()
	f := newFakeGitHub(t, goodToken)
	f.releases["v0.0.2"] = buildRelease(t, "v0.0.2", nil, []byte("panel"))
	c := testClient(f)
	r, err := c.Release(ctx, goodToken, "v0.0.2")
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := c.Download(ctx, goodToken, r.Assets[SumsAsset], &buf, 1<<20); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf.Bytes(), f.releases["v0.0.2"].assets[SumsAsset]) {
		t.Fatal("wrong content")
	}
	if f.leaked {
		t.Fatal("the storage host received the Authorization header")
	}
	// Size limit.
	buf.Reset()
	if err := c.Download(ctx, goodToken, r.Assets[TarballName("v0.0.2", "amd64")], &buf, 10); err == nil {
		t.Fatal("want size error")
	}
}
