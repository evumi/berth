package build

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestMiseReleaseURL(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		asset, official, err := miseReleaseURL(arch, "")
		if err != nil || !strings.HasPrefix(official, "https://github.com/jdx/mise/releases/download/v"+pinnedMiseVersion+"/") || !strings.HasSuffix(official, "/"+asset) {
			t.Fatalf("official %s: %q %q %v", arch, asset, official, err)
		}
		for _, prefix := range []string{"https://mirror.example", "https://mirror.example/", "https://mirror.example/github/"} {
			_, got, err := miseReleaseURL(arch, prefix)
			want := strings.TrimRight(prefix, "/") + "/" + official
			if err != nil || got != want {
				t.Fatalf("mirror prefix: got %q, want %q: %v", got, want, err)
			}
		}
	}
	if _, _, err := miseReleaseURL("other", ""); err == nil {
		t.Fatal("unrecognized architecture accepted")
	}
}

func TestMiseDownloadStallCancelsResponseAndCleansUp(t *testing.T) {
	done := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	dir := t.TempDir()
	err := downloadMiseReleaseWithStall(context.Background(), newLineWriter(NewRedactor(nil), nil), releaseHTTPClient(server.Client().Transport), server.URL, dir, filepath.Join(dir, "mise"), miseArtifact{}, 30*time.Millisecond)
	if !errors.Is(err, errMiseStalled) || !strings.Contains(err.Error(), "check node access") {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("download response left open")
	}
	files, _ := os.ReadDir(dir)
	if len(files) != 0 {
		t.Fatal("partial download not removed", files)
	}
}

// Model a transport that reports EOF when cancellation closes the response.
type canceledReleaseBody struct {
	ctx    context.Context
	cancel context.CancelFunc
	closed bool
}

func (b *canceledReleaseBody) Read([]byte) (int, error) {
	if b.cancel != nil {
		b.cancel()
	}
	<-b.ctx.Done()
	return 0, io.EOF
}

func (b *canceledReleaseBody) Close() error { b.closed = true; return nil }

func TestMiseDownloadCanceledEOF(t *testing.T) {
	for _, stalled := range []bool{false, true} {
		t.Run(fmt.Sprintf("stalled=%t", stalled), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var body *canceledReleaseBody
			client := releaseHTTPClient(buildRoundTripper(func(r *http.Request) (*http.Response, error) {
				body = &canceledReleaseBody{ctx: r.Context()}
				if !stalled {
					body.cancel = cancel
				}
				return &http.Response{StatusCode: http.StatusOK, Body: body, ContentLength: -1, Header: make(http.Header)}, nil
			}))
			dir := t.TempDir()
			err := downloadMiseReleaseWithStall(ctx, newLineWriter(NewRedactor(nil), nil), client, "https://release.test/asset", dir, filepath.Join(dir, "mise"), miseArtifact{}, 10*time.Millisecond)
			want := context.Canceled
			if stalled {
				want = errMiseStalled
			}
			if !errors.Is(err, want) {
				t.Fatalf("got %v, want %v", err, want)
			}
			if body == nil || !body.closed {
				t.Fatal("download response left open")
			}
			files, err := os.ReadDir(dir)
			if err != nil || len(files) != 0 {
				t.Fatal("partial download not removed", files, err)
			}
		})
	}
}

func TestMiseReleaseMirrorRejectsUnsafeConfigurationWithoutQuotingIt(t *testing.T) {
	for _, value := range []string{
		"http://mirror.example", "socks5://mirror.example", "//mirror.example", "https:mirror.example", "https:///missing-host",
		"https://user:mirror-secret@mirror.example", "https://mirror.example/?token=mirror-secret", "https://mirror.example/?",
		"https://mirror.example/#mirror-secret", "https://mirror.example/#", "https://mirror.example/../cache", "https://mirror.example/./cache",
		"https://mirror.example/%2e%2e/cache", "https://mirror.example/back\\slash", "https://mirror.example/%5cpath",
		"https://mirror.example:0", "https://mirror.example:65536", "https://mirror.example:", "https://mirror.example:mirror-secret",
	} {
		t.Run(value, func(t *testing.T) {
			_, _, err := miseReleaseURL("amd64", value)
			if err == nil || !strings.Contains(err.Error(), githubReleaseMirrorEnv) || !strings.Contains(err.Error(), "unset") {
				t.Fatalf("unsafe configuration did not explain how to fix it: %v", err)
			}
			if strings.Contains(err.Error(), "mirror-secret") || strings.Contains(err.Error(), value) {
				t.Fatalf("configuration leaked: %v", err)
			}
		})
	}
}

func miseTestArchive(t *testing.T) ([]byte, []byte, miseArtifact) {
	t.Helper()
	binary := []byte("checksum-verified mise fixture\n")
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "mise/bin/mise", Mode: 0755, Size: int64(len(binary)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(binary); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	sum := func(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
	return buf.Bytes(), binary, miseArtifact{archiveSHA256: sum(buf.Bytes()), binarySHA256: sum(binary)}
}

func TestMiseReleaseMirrorDownloadsPublicAssetWithDoubleVerification(t *testing.T) {
	archive, binary, art := miseTestArchive(t)
	t.Setenv("GITHUB_TOKEN", "installation-secret")
	t.Setenv("GH_TOKEN", "installation-secret")
	_, official, _ := miseReleaseURL("amd64", "")
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		for _, key := range []string{"Authorization", "Proxy-Authorization", "Cookie", "Referer"} {
			if r.Header.Get(key) != "" {
				t.Errorf("public asset received %s", key)
			}
		}
		switch r.URL.Path {
		case "/cache/" + official:
			http.SetCookie(w, &http.Cookie{Name: "release", Value: "cookie-secret"})
			w.Header().Set("Location", "/asset?signature=temporary-secret")
			w.WriteHeader(http.StatusFound)
		case "/asset":
			_, _ = w.Write(archive)
		default:
			t.Errorf("unexpected mirror path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	_, downloadURL, err := miseReleaseURL("amd64", server.URL+"/cache/")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "mise")
	var logs strings.Builder
	out := newLineWriter(NewRedactor(nil), func(b []byte) { _, _ = logs.Write(b) })
	if err := downloadMiseRelease(context.Background(), out, releaseHTTPClient(server.Client().Transport), downloadURL, dir, bin, art); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(bin)
	if err != nil || !bytes.Equal(got, binary) || requests.Load() != 2 {
		t.Fatalf("verified binary missing: requests=%d binary=%q err=%v", requests.Load(), got, err)
	}
	if strings.Contains(logs.String(), "secret") || strings.Contains(logs.String(), "signature") {
		t.Fatalf("download progress leaked credentials: %s", logs.String())
	}
	fi, _ := os.Stat(bin)
	if fi.Mode().Perm() != 0755 {
		t.Fatalf("binary mode = %v", fi.Mode())
	}
}

func TestMiseReleaseChecksumFailuresNeverReplaceBinary(t *testing.T) {
	archive, _, original := miseTestArchive(t)
	for _, layer := range []string{"archive", "binary"} {
		t.Run(layer, func(t *testing.T) {
			art := original
			if layer == "archive" {
				art.archiveSHA256 = strings.Repeat("0", 64)
			} else {
				art.binarySHA256 = strings.Repeat("0", 64)
			}
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(archive) }))
			defer server.Close()
			dir := t.TempDir()
			bin := filepath.Join(dir, "mise")
			if err := os.WriteFile(bin, []byte("previous verified binary"), 0755); err != nil {
				t.Fatal(err)
			}
			err := downloadMiseRelease(context.Background(), newLineWriter(NewRedactor(nil), nil), releaseHTTPClient(server.Client().Transport), server.URL, dir, bin, art)
			if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
				t.Fatalf("%s verification bypassed: %v", layer, err)
			}
			got, _ := os.ReadFile(bin)
			entries, _ := os.ReadDir(dir)
			if string(got) != "previous verified binary" || len(entries) != 1 {
				t.Fatalf("failed download changed binary or left temporary files: %q %v", got, entries)
			}
		})
	}
}

func TestReleaseClientRejectsUnsafeRedirectAndHidesSignedURL(t *testing.T) {
	for _, target := range []string{"http://mirror.example/asset?signature=temporary-secret", "https://user:password-secret@mirror.example/asset?signature=temporary-secret"} {
		t.Run(target, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", target)
				w.WriteHeader(http.StatusFound)
			}))
			defer server.Close()
			err := downloadMiseRelease(context.Background(), newLineWriter(NewRedactor(nil), nil), releaseHTTPClient(server.Client().Transport), server.URL+"/?signature=initial-secret", t.TempDir(), "unused", miseArtifact{})
			if !errors.Is(err, errReleaseRedirect) || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "http:") || strings.Contains(err.Error(), "https:") {
				t.Fatalf("unsafe redirect or secret leak: %v", err)
			}
		})
	}
}

func TestReleaseClientClearsRedirectCredentialsAndRetainsDefaultProxy(t *testing.T) {
	client := releaseHTTPClient(nil)
	if client.Transport != nil || client.Jar != nil {
		t.Fatal("release client no longer uses the default proxy transport without a cookie jar")
	}
	req, _ := http.NewRequest(http.MethodGet, "https://mirror.example/asset?signature=public-release-signature", nil)
	for _, key := range []string{"Authorization", "Proxy-Authorization", "Cookie", "Cookie2", "Referer"} {
		req.Header.Set(key, "credential-secret")
	}
	if err := client.CheckRedirect(req, nil); err != nil {
		t.Fatal(err)
	}
	if len(req.Header) != 0 {
		t.Fatalf("redirect forwarded credentials: %v", req.Header)
	}
	if err := client.CheckRedirect(req, make([]*http.Request, 10)); err == nil {
		t.Fatal("redirect loop not bounded")
	}
}

func TestReleaseRequestErrorsHideURLsAndPreserveCancellation(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded, fmt.Errorf("proxy password-secret could not open https://mirror.example/asset?signature=temporary-secret")} {
		err := &releaseRequestError{cause: &url.Error{Op: "Get", URL: "https://user:password-secret@mirror.example/?signature=temporary-secret", Err: cause}}
		if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "https://") || !errors.Is(err, cause) {
			t.Fatalf("URL leaked or underlying failure lost: %v", err)
		}
		var rawURL *url.Error
		if errors.As(err, &rawURL) || errors.Unwrap(err) != nil {
			t.Fatal("unsanitized URL error escaped through the error chain")
		}
	}
}
