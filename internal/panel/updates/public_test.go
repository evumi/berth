package updates

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPublicManifestFailureClassification(t *testing.T) {
	valid := `{"schema":1,"tag_name":"v1.0.0","assets":[{"name":"SHA256SUMS","size":1}]}`
	for _, tc := range []struct {
		name, body, code string
		status           int
		truncated        bool
	}{
		{name: "json", body: `{`, code: CodeInvalidManifest},
		{name: "schema", body: strings.Replace(valid, `"schema":1`, `"schema":2`, 1), code: CodeInvalidManifest},
		{name: "unknown asset", body: strings.Replace(valid, "SHA256SUMS", ".env", 1), code: CodeInvalidManifest},
		{name: "traversal", body: strings.Replace(valid, "SHA256SUMS", "../SHA256SUMS", 1), code: CodeInvalidManifest},
		{name: "empty asset", body: strings.Replace(valid, `"size":1`, `"size":0`, 1), code: CodeInvalidManifest},
		{name: "large asset", body: strings.Replace(valid, `"size":1`, `"size":1073741825`, 1), code: CodeInvalidManifest},
		{name: "duplicate", body: strings.Replace(valid, `}]`, `},{"name":"SHA256SUMS","size":1}]`, 1), code: CodeInvalidManifest},
		{name: "prerelease on stable", body: `{"schema":1,"tag_name":"v1.0.0-rc.1","prerelease":true}`, code: CodeInvalidManifest},
		{name: "server failure", status: http.StatusBadGateway, code: CodeNetwork},
		{name: "interrupted body", body: `{`, truncated: true, code: CodeNetwork},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.truncated {
					w.Header().Set("Content-Length", "100")
				}
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
				w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			c := Client{ReleaseURL: srv.URL, HTTP: srv.Client()}
			_, err := c.publicLatest(context.Background(), false)
			var ce *CheckError
			if !errors.As(err, &ce) || ce.Code != tc.code {
				t.Fatalf("got %v, want code %s", err, tc.code)
			}
		})
	}
}

func publicDocument(rel fakeRelease) map[string]any {
	assets := []map[string]any{}
	for name, b := range rel.assets {
		assets = append(assets, map[string]any{"name": name, "size": len(b)})
	}
	return map[string]any{"schema": 1, "tag_name": rel.tag, "prerelease": strings.Contains(rel.tag, "-"), "assets": assets, "published_at": "2026-10-31T00:00:00Z"}
}

func TestPublicUpgradeWithoutGitHubCredentials(t *testing.T) {
	f := newMgr(t, "v0.0.1")
	rel := buildRelease(t, "v0.0.2", &f.key, f.panelBin)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("credentials sent to public source")
		}
		switch r.URL.Path {
		case "/berth/latest.json":
			json.NewEncoder(w).Encode(publicDocument(rel))
		default:
			b, ok := rel.assets[strings.TrimPrefix(r.URL.Path, "/berth/v0.0.2/")]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Write(b)
		}
	}))
	defer srv.Close()
	f.m.cfg.ReleaseURL = srv.URL + "/berth"
	f.m.client.ReleaseURL = f.m.cfg.ReleaseURL
	f.m.client.HTTP = srv.Client()
	st := f.m.Check(context.Background())
	if !st.Available || !st.Signed || st.Error != "" || st.Settings.ReleaseURL == "" {
		t.Fatalf("status: %+v", st)
	}
	if err := f.m.StartUpgrade(context.Background(), "v0.0.2", false, "admin"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.restarts:
	case <-time.After(5 * time.Second):
		t.Fatalf("upgrade failed: %+v", f.m.Status(context.Background()).Upgrade)
	}
	b, err := os.ReadFile(f.exe)
	if err != nil || !bytes.Equal(b, f.panelBin) {
		t.Fatalf("installed binary: %q %v", b, err)
	}
	if f.gh.count("npm") != 0 || f.gh.count("github") != 0 {
		t.Fatal("public upgrade contacted legacy services")
	}
}

func TestPublicChannelsAndValidation(t *testing.T) {
	for _, tc := range []struct {
		name         string
		stable, next map[string]any
		pre          bool
		want         string
		fail         bool
	}{
		{name: "stable", stable: publicDocument(fakeRelease{tag: "v1.0.0"}), next: publicDocument(fakeRelease{tag: "v2.0.0-rc.1"}), want: "v1.0.0"},
		{name: "opt in", stable: publicDocument(fakeRelease{tag: "v1.0.0"}), next: publicDocument(fakeRelease{tag: "v2.0.0-rc.1"}), pre: true, want: "v2.0.0-rc.1"},
		{name: "stable beats old preview", stable: publicDocument(fakeRelease{tag: "v2.0.0"}), next: publicDocument(fakeRelease{tag: "v2.0.0-rc.1"}), pre: true, want: "v2.0.0"},
		{name: "no preview yet", stable: publicDocument(fakeRelease{tag: "v1.0.0"}), pre: true, want: "v1.0.0"},
		{name: "empty", fail: true},
		{name: "prerelease on stable", stable: publicDocument(fakeRelease{tag: "v1.0.0-rc.1"}), fail: true},
		{name: "path traversal", stable: map[string]any{"schema": 1, "tag_name": "../../evil"}, fail: true},
		{name: "unknown schema", stable: map[string]any{"schema": 2, "tag_name": "v1.0.0"}, fail: true},
		{name: "private asset", stable: publicDocument(fakeRelease{tag: "v1.0.0", assets: map[string][]byte{".env": []byte("x")}}), fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				d := tc.stable
				if r.URL.Path == "/next.json" {
					d = tc.next
				}
				if d == nil {
					http.NotFound(w, r)
					return
				}
				json.NewEncoder(w).Encode(d)
			}))
			defer srv.Close()
			c := Client{ReleaseURL: srv.URL, HTTP: srv.Client()}
			rel, err := c.publicLatest(context.Background(), tc.pre)
			if tc.fail {
				if err == nil {
					t.Fatal("accepted bad manifest")
				}
				return
			}
			if err != nil || rel.Tag != tc.want {
				t.Fatalf("got %+v %v", rel, err)
			}
		})
	}
}

func TestPublicDownloadRejectsRedirectAndTamperedArchive(t *testing.T) {
	f := newMgr(t, "v0.0.1")
	rel := buildRelease(t, "v0.0.2", &f.key, f.panelBin)
	rel.assets[TarballName(rel.tag, "amd64")] = []byte("tampered")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/latest.json" {
			json.NewEncoder(w).Encode(publicDocument(rel))
			return
		}
		w.Write(rel.assets[strings.TrimPrefix(r.URL.Path, "/v0.0.2/")])
	}))
	defer srv.Close()
	c := Client{ReleaseURL: srv.URL, HTTP: srv.Client()}
	r, err := c.publicLatest(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	_, err = stage(context.Background(), &c, stageOptions{Release: r, Arch: "amd64", DataDir: t.TempDir(), PublicKey: f.key.pub, Step: func(string) {}})
	if err == nil {
		t.Fatal("accepted tampered R2 bytes")
	}
	redirect := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "http://example.com/asset", 302) }))
	defer redirect.Close()
	c.ReleaseURL = redirect.URL
	c.HTTP = redirect.Client()
	if _, err = c.publicRequest(context.Background(), "latest.json", nil); err == nil {
		t.Fatal("accepted insecure redirect")
	}
}

func TestPublicDownloadResumes(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("credential leaked")
		}
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Length", "6")
			w.Write([]byte("abc"))
			return
		}
		if r.Header.Get("Range") != "bytes=3-" {
			t.Errorf("range: %s", r.Header.Get("Range"))
		}
		w.Header().Set("Content-Range", "bytes 3-5/6")
		w.WriteHeader(http.StatusPartialContent)
		w.Write([]byte("def"))
	}))
	defer server.Close()
	c := Client{ReleaseURL: server.URL, HTTP: server.Client()}
	var out bytes.Buffer
	err := c.Download(context.Background(), Asset{PublicTag: "v1.0.0", Name: SumsAsset, Size: 6}, &out, 10)
	if err != nil || out.String() != "abcdef" || calls.Load() != 2 {
		t.Fatalf("resume: %q %v calls=%d", out.String(), err, calls.Load())
	}
}
