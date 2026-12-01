package pluginhost

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	minisign "github.com/jedisct1/go-minisign"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/updates"
)

type testKey struct {
	pub  string
	priv minisign.PrivateKey
}

func newTestKey(t *testing.T) testKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var sk minisign.PrivateKey
	sk.SignatureAlgorithm = [2]byte{'E', 'd'}
	if _, err := rand.Read(sk.KeyId[:]); err != nil {
		t.Fatal(err)
	}
	copy(sk.SecretKey[:], priv)
	raw := append(append([]byte("Ed"), sk.KeyId[:]...), pub...)
	return testKey{pub: base64.StdEncoding.EncodeToString(raw), priv: sk}
}

func (k testKey) signRelease(t *testing.T, tag string, data []byte) []byte {
	t.Helper()
	sig, err := k.priv.Sign(data, minisign.SignOptions{
		Hashed:         true,
		TrustedComment: updates.ReleaseTrustedComment(tag),
	})
	if err != nil {
		t.Fatal(err)
	}
	return sig.Encode()
}

func shaHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

type releaseManifest struct {
	Schema      int       `json:"schema"`
	Tag         string    `json:"tag_name"`
	PublishedAt time.Time `json:"published_at"`
	Prerelease  bool      `json:"prerelease"`
	Assets      []struct {
		Name string `json:"name"`
		Size int64  `json:"size"`
	} `json:"assets"`
}

func newReleaseServer(t *testing.T, tag string, files map[string][]byte, hits *atomic.Int64) *httptest.Server {
	t.Helper()
	doc := releaseManifest{
		Schema:      1,
		Tag:         tag,
		PublishedAt: time.Now().UTC(),
	}
	for name, b := range files {
		doc.Assets = append(doc.Assets, struct {
			Name string `json:"name"`
			Size int64  `json:"size"`
		}{Name: name, Size: int64(len(b))})
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/")
		if p == tag+"/release.json" {
			_ = json.NewEncoder(w).Encode(doc)
			return
		}
		prefix := tag + "/"
		if strings.HasPrefix(p, prefix) {
			name := strings.TrimPrefix(p, prefix)
			if b, ok := files[name]; ok {
				if hits != nil && strings.HasPrefix(name, "berth-") {
					hits.Add(1)
				}
				_, _ = w.Write(b)
				return
			}
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestArtifactStagerStageAndDownload(t *testing.T) {
	key := newTestKey(t)
	tag := "v1.2.3"
	bin := []byte("fake-moe-plugin-binary-amd64")
	wantSum := shaHex(bin)
	sums := []byte(fmt.Sprintf("%s  berth-moe-linux-amd64\n", wantSum))
	sig := key.signRelease(t, tag, sums)

	var binaryHits atomic.Int64
	srv := newReleaseServer(t, tag, map[string][]byte{
		"berth-moe-linux-amd64": bin,
		updates.SumsAsset:       sums,
		updates.SigAsset:        sig,
	}, &binaryHits)

	dataDir := t.TempDir()
	stager := ArtifactStager{
		Name:       "moe",
		Label:      "JavaScript",
		DataDir:    dataDir,
		ReleaseURL: srv.URL,
		PublicKey:  key.pub,
		HTTP:       srv.Client(),
	}

	gotSum, err := stager.Stage(context.Background(), tag, "amd64")
	if err != nil {
		t.Fatalf("Stage failed: %v", err)
	}
	if gotSum != wantSum {
		t.Fatalf("Stage sum = %q, want %q", gotSum, wantSum)
	}
	if binaryHits.Load() != 1 {
		t.Fatalf("binary download hits = %d, want 1", binaryHits.Load())
	}

	// Second call hits the local cache without re-downloading the binary.
	gotSum2, err := stager.Stage(context.Background(), tag, "amd64")
	if err != nil || gotSum2 != wantSum {
		t.Fatalf("cached Stage failed: sum=%q err=%v", gotSum2, err)
	}
	if binaryHits.Load() != 1 {
		t.Fatalf("cached Stage re-downloaded binary: hits=%d", binaryHits.Load())
	}

	// Corrupt cached file -> Stage detects mismatch and re-downloads.
	if err := os.WriteFile(stager.BinaryPath(tag, "amd64"), []byte("corrupted"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := stager.Stage(context.Background(), tag, "amd64"); err != nil {
		t.Fatalf("re-stage after corruption failed: %v", err)
	}
	if binaryHits.Load() != 2 {
		t.Fatalf("expected re-download after corruption, hits=%d", binaryHits.Load())
	}

	// DownloadURL & DownloadHandler checks.
	if u := stager.DownloadURL("https://panel.example.com/", tag, "amd64"); u != "https://panel.example.com/downloads/moe/v1.2.3/berth-moe-linux-amd64" {
		t.Fatalf("DownloadURL = %q", u)
	}

	req := httptest.NewRequest(http.MethodGet, "/downloads/moe/v1.2.3/berth-moe-linux-amd64", nil)
	rec := httptest.NewRecorder()
	stager.DownloadHandler(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Fatalf("Cache-Control = %q, want immutable", cc)
	}
	if rec.Body.String() != string(bin) {
		t.Fatalf("body = %q, want %q", rec.Body.String(), bin)
	}

	// HEAD succeeds.
	rec = httptest.NewRecorder()
	stager.DownloadHandler(rec, httptest.NewRequest(http.MethodHead, "/downloads/moe/v1.2.3/berth-moe-linux-amd64", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("HEAD status = %d, want 200", rec.Code)
	}

	// POST rejected with 405.
	rec = httptest.NewRecorder()
	stager.DownloadHandler(rec, httptest.NewRequest(http.MethodPost, "/downloads/moe/v1.2.3/berth-moe-linux-amd64", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", rec.Code)
	}

	// Path traversal / invalid version / wrong binary / wrong prefix -> 404.
	for _, badPath := range []string{
		"/downloads/moe/../v1.2.3/berth-moe-linux-amd64",
		"/downloads/moe/not-a-version/berth-moe-linux-amd64",
		"/downloads/moe/v1.2.3/berth-waf-linux-amd64",
		"/downloads/moe/v1.2.3/berth-moe-linux-386",
		"/downloads/other/v1.2.3/berth-moe-linux-amd64",
	} {
		rec = httptest.NewRecorder()
		stager.DownloadHandler(rec, httptest.NewRequest(http.MethodGet, badPath, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %q status = %d, want 404", badPath, rec.Code)
		}
	}
}

func TestArtifactStagerRejectsBadSignatureAndChecksum(t *testing.T) {
	key := newTestKey(t)
	otherKey := newTestKey(t)
	tag := "v2.0.0"
	bin := []byte("plugin-bytes")
	sums := []byte(fmt.Sprintf("%s  berth-moe-linux-amd64\n", shaHex(bin)))

	t.Run("invalid signature", func(t *testing.T) {
		srv := newReleaseServer(t, tag, map[string][]byte{
			"berth-moe-linux-amd64": bin,
			updates.SumsAsset:       sums,
			updates.SigAsset:        otherKey.signRelease(t, tag, sums),
		}, nil)
		s := ArtifactStager{Name: "moe", DataDir: t.TempDir(), ReleaseURL: srv.URL, PublicKey: key.pub, HTTP: srv.Client()}
		if _, err := s.Stage(context.Background(), tag, "amd64"); err == nil || !strings.Contains(err.Error(), "signature invalid") {
			t.Fatalf("expected signature error, got %v", err)
		}
	})

	t.Run("checksum mismatch", func(t *testing.T) {
		tampered := []byte("tampered-bytes")
		srv := newReleaseServer(t, tag, map[string][]byte{
			"berth-moe-linux-amd64": tampered,
			updates.SumsAsset:       sums,
			updates.SigAsset:        key.signRelease(t, tag, sums),
		}, nil)
		dir := t.TempDir()
		s := ArtifactStager{Name: "moe", DataDir: dir, ReleaseURL: srv.URL, PublicKey: key.pub, HTTP: srv.Client()}
		if _, err := s.Stage(context.Background(), tag, "amd64"); err == nil || !strings.Contains(err.Error(), "checksum failed") {
			t.Fatalf("expected checksum error, got %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "plugins", "moe", tag, "berth-moe-linux-amd64")); !os.IsNotExist(err) {
			t.Fatalf("tampered artifact should not be left staged: err=%v", err)
		}
	})

	t.Run("invalid inputs", func(t *testing.T) {
		s := ArtifactStager{Name: "../bad", DataDir: t.TempDir()}
		if _, err := s.Stage(context.Background(), tag, "amd64"); err == nil {
			t.Fatal("expected invalid plugin name error")
		}
		s.Name = "otel"
		if _, err := s.Stage(context.Background(), "dev", "amd64"); err == nil {
			t.Fatal("expected non-release version error")
		}
		if _, err := s.Stage(context.Background(), tag, "riscv64"); err == nil {
			t.Fatal("expected unsupported arch error")
		}
	})
}

func TestNodeSelectors(t *testing.T) {
	nodes := []core.Node{
		{ID: "n1", Ingress: true, Worker: true, Status: core.NodeOnline},
		{ID: "n2", Ingress: false, IngressPhase: "plugins", Worker: true, Status: core.NodeOnline},
		{ID: "n3", Ingress: false, Worker: true, Status: core.NodeOffline},
		{ID: "n4", Ingress: true, Worker: false, Status: core.NodeOnline},
		{ID: "n5", Ingress: false, Worker: false, Builder: true, Status: core.NodeOnline},
	}

	gotIDs := func(sel NodeSelector) string {
		var ids []string
		for _, n := range SelectNodes(nodes, sel) {
			ids = append(ids, n.ID)
		}
		return strings.Join(ids, ",")
	}

	if got := gotIDs(IngressNodes); got != "n1,n2,n4" {
		t.Errorf("IngressNodes = %q, want n1,n2,n4", got)
	}
	if got := gotIDs(WorkerNodes); got != "n1,n2,n3" {
		t.Errorf("WorkerNodes = %q, want n1,n2,n3", got)
	}
	if got := gotIDs(AllOnlineNodes); got != "n1,n2,n4,n5" {
		t.Errorf("AllOnlineNodes = %q, want n1,n2,n4,n5", got)
	}
	if got := gotIDs(AnyNode(IngressNodes, WorkerNodes)); got != "n1,n2,n3,n4" {
		t.Errorf("AnyNode(Ingress,Worker) = %q, want n1,n2,n3,n4", got)
	}
}

func TestArtifactStagerBundledAndSymlinkRejection(t *testing.T) {
	dir := t.TempDir()
	tag := "v0.2.5-rc.1"
	bin := []byte("bundled-otel-binary")
	bundledDir := filepath.Join(dir, "plugins", "bundled", tag)
	if err := os.MkdirAll(bundledDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundledDir, "berth-otel-linux-amd64"), bin, 0o755); err != nil {
		t.Fatal(err)
	}
	// Symlink in bundled dir must be ignored, never followed.
	outside := filepath.Join(t.TempDir(), "outside-bin")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(bundledDir, "berth-otel-linux-arm64")); err != nil {
		t.Fatal(err)
	}

	s := ArtifactStager{
		Name:       "otel",
		Label:      "OTel",
		DataDir:    dir,
		ReleaseURL: "https://127.0.0.1:1", // unreachable: proves bundled path needs no network
	}
	sum, err := s.Stage(context.Background(), tag, "amd64")
	if err != nil {
		t.Fatalf("Stage bundled amd64 failed: %v", err)
	}
	if sum != shaHex(bin) {
		t.Fatalf("sum = %s, want %s", sum, shaHex(bin))
	}
	// DownloadHandler serves the staged bundled binary cleanly.
	rec := httptest.NewRecorder()
	s.DownloadHandler(rec, httptest.NewRequest(http.MethodGet, "/downloads/otel/"+tag+"/berth-otel-linux-amd64", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != string(bin) {
		t.Fatalf("DownloadHandler status=%d body=%q", rec.Code, rec.Body.String())
	}
	// arm64 symlink must not be staged as bundled (falls through to unreachable release channel).
	if _, err := s.Stage(context.Background(), tag, "arm64"); err == nil {
		t.Fatal("expected symlinked bundled binary to be ignored")
	}

	// Non-canonical semver with build metadata path traversal must be rejected by Stage & DownloadHandler.
	badVer := "v1.0.0+/../../../../tmp/evil"
	if _, err := s.Stage(context.Background(), badVer, "amd64"); err == nil {
		t.Fatalf("expected non-canonical semver %q to be rejected by Stage", badVer)
	}
	recBad := httptest.NewRecorder()
	s.DownloadHandler(recBad, httptest.NewRequest(http.MethodGet, "/downloads/otel/"+badVer+"/berth-otel-linux-amd64", nil))
	if recBad.Code != http.StatusNotFound {
		t.Fatalf("DownloadHandler accepted non-canonical semver %q with status %d", badVer, recBad.Code)
	}
}
