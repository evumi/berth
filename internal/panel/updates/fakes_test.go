package updates

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	minisign "github.com/jedisct1/go-minisign"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// testKey is a minisign key pair made for the tests.
type testKey struct {
	pub  string
	priv minisign.PrivateKey
}

func newTestKey(t *testing.T) testKey {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	var sk minisign.PrivateKey
	sk.SignatureAlgorithm = [2]byte{'E', 'd'}
	rand.Read(sk.KeyId[:])
	copy(sk.SecretKey[:], priv)
	raw := append(append([]byte("Ed"), sk.KeyId[:]...), pub...)
	return testKey{pub: base64.StdEncoding.EncodeToString(raw), priv: sk}
}

func (k testKey) sign(t *testing.T, data []byte) []byte {
	t.Helper()
	sig, err := k.priv.Sign(data, minisign.SignOptions{Hashed: true, TrustedComment: "berth test"})
	if err != nil {
		t.Fatal(err)
	}
	return sig.Encode()
}

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// fakeRelease builds the assets of a release like release.yml does.
type fakeRelease struct {
	tag    string
	assets map[string][]byte
}

func buildRelease(t *testing.T, tag string, key *testKey, panelBin []byte) fakeRelease {
	t.Helper()
	files := map[string][]byte{}
	agents := map[string][]byte{}
	for _, a := range Archs {
		agents[a] = []byte("agent " + tag + " " + a)
		files["berth-agent-linux-"+a] = agents[a]
		files["berth-panel-linux-"+a] = panelBin
	}
	for _, a := range Archs {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		root := "berth_" + tag + "_linux_" + a + "/"
		add := func(name string, body []byte) {
			tw.WriteHeader(&tar.Header{Name: root + name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg})
			tw.Write(body)
		}
		tw.WriteHeader(&tar.Header{Name: root, Mode: 0o755, Typeflag: tar.TypeDir})
		add("berth-panel", panelBin)
		add("berth-agent", agents[a])
		add("agent-binaries/berth-agent-linux-amd64", agents["amd64"])
		add("agent-binaries/berth-agent-linux-arm64", agents["arm64"])
		add("README.md", []byte("readme"))
		tw.Close()
		gz.Close()
		files[TarballName(tag, a)] = buf.Bytes()
	}
	var sums strings.Builder
	for name, b := range files {
		fmt.Fprintf(&sums, "%s  %s\n", sum(b), name)
	}
	files[SumsAsset] = []byte(sums.String())
	if key != nil {
		files[SigAsset] = key.sign(t, files[SumsAsset])
	}
	return fakeRelease{tag: tag, assets: files}
}

// fakeGitHub serves npm and the GitHub API; asset downloads redirect to a second server, like
// GitHub's storage host.
type fakeGitHub struct {
	t        *testing.T
	token    string
	npm      *httptest.Server
	api      *httptest.Server
	storage  *httptest.Server
	mu       sync.Mutex
	latest   string
	next     string
	releases map[string]fakeRelease
	calls    map[string]int
	leaked   bool // the storage host saw an Authorization header
	limited  bool
}

func newFakeGitHub(t *testing.T, token string) *fakeGitHub {
	f := &fakeGitHub{t: t, token: token, releases: map[string]fakeRelease{}, calls: map[string]int{}}
	f.npm = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls["npm"]++
		if r.URL.EscapedPath() != "/@evumi%2Fberth-config" && r.URL.EscapedPath() != "/@evumi%2fberth-config" {
			http.NotFound(w, r)
			return
		}
		tags := map[string]string{"latest": f.latest}
		if f.next != "" {
			tags["next"] = f.next
		}
		json.NewEncoder(w).Encode(map[string]any{"name": "@evumi/berth-config", "dist-tags": tags})
	}))
	f.storage = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Header.Get("Authorization") != "" {
			f.leaked = true
		}
		parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 2)
		rel, ok := f.releases[parts[0]]
		if !ok || len(parts) < 2 {
			http.NotFound(w, r)
			return
		}
		w.Write(rel.assets[parts[1]])
	}))
	f.api = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls["github"]++
		if f.limited {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+f.token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		p := r.URL.Path
		switch {
		case p == "/repos/evumi/berth":
			w.Write([]byte(`{"full_name":"evumi/berth"}`))
		case strings.HasPrefix(p, "/repos/evumi/berth/releases/tags/"):
			tag := strings.TrimPrefix(p, "/repos/evumi/berth/releases/tags/")
			rel, ok := f.releases[tag]
			if !ok {
				http.NotFound(w, r)
				return
			}
			var as []map[string]any
			i := 0
			for name, b := range rel.assets {
				i++
				as = append(as, map[string]any{"id": assetID(tag, name), "name": name, "size": len(b), "state": "uploaded"})
			}
			json.NewEncoder(w).Encode(map[string]any{"tag_name": tag, "body": "## Changes\n- faster\n<script>alert(1)</script>",
				"html_url": "https://github.com/evumi/berth/releases/tag/" + tag, "published_at": "2026-10-26T00:00:00Z", "assets": as})
		case strings.HasPrefix(p, "/repos/evumi/berth/releases/assets/"):
			if r.Header.Get("Accept") != "application/octet-stream" {
				http.Error(w, "want octet-stream", http.StatusBadRequest)
				return
			}
			id := strings.TrimPrefix(p, "/repos/evumi/berth/releases/assets/")
			for tag, rel := range f.releases {
				for name := range rel.assets {
					if strconv.FormatInt(assetID(tag, name), 10) == id {
						http.Redirect(w, r, f.storage.URL+"/"+tag+"/"+name+"?sig=xyz", http.StatusFound)
						return
					}
				}
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() { f.npm.Close(); f.api.Close(); f.storage.Close() })
	return f
}

func assetID(tag, name string) int64 {
	h := sha256.Sum256([]byte(tag + "/" + name))
	var n int64
	for _, b := range h[:6] {
		n = n<<8 | int64(b)
	}
	return n
}

func (f *fakeGitHub) set(fn func(f *fakeGitHub)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeGitHub) count(k string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[k]
}

// memStore is an in-memory SettingsStore.
type memStore struct {
	mu sync.Mutex
	s  Settings
}

func (m *memStore) UpdateSettings(context.Context) (Settings, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.s, nil
}

func (m *memStore) SaveUpdateSettings(_ context.Context, s Settings) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.s = s
	return nil
}

// xorSealer is a toy sealer: the tests only need the token not to be stored as is.
type xorSealer struct{}

func (xorSealer) Seal(p []byte) ([]byte, []byte, error) {
	out := make([]byte, len(p))
	for i := range p {
		out[i] = p[i] ^ 0x5a
	}
	return out, []byte("nonce"), nil
}
func (xorSealer) Open(c, _ []byte) ([]byte, error) { b, _, _ := xorSealer{}.Seal(c); return b, nil }

// fileDB "backs up" by writing a file with known content.
type fileDB struct{ content string }

func (f fileDB) VacuumInto(_ context.Context, path string) error {
	return os.WriteFile(path, []byte(f.content), 0o600)
}

// fakeNodes is a NodeLister + AgentSender + RouteConfirmer over a node table.
type fakeNodes struct {
	mu        sync.Mutex
	nodes     map[string]*core.Node
	connected map[string]bool
	// onUpdate decides what happens when a node gets UpdateAgent; nil = ok and reconnect on
	// the new version.
	onUpdate func(id string, u *agentpb.UpdateAgent) *agentpb.CommandResult
	order    []string // UpdateAgent arrivals
	active   int      // nodes between UpdateAgent and their reconnect
	maxIngr  int      // most ingress nodes updating at once
	ingrNow  int
	maxAll   int
	refresh  map[string]error
}

func newFakeNodes(ns ...core.Node) *fakeNodes {
	f := &fakeNodes{nodes: map[string]*core.Node{}, connected: map[string]bool{}, refresh: map[string]error{}}
	for i := range ns {
		n := ns[i]
		f.nodes[n.ID] = &n
		f.connected[n.ID] = n.Status == core.NodeOnline
	}
	return f
}

func (f *fakeNodes) ListNodes(context.Context) ([]core.Node, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []core.Node
	for _, n := range f.nodes {
		out = append(out, *n)
	}
	return out, nil
}

func (f *fakeNodes) Connected(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connected[id]
}

func (f *fakeNodes) Send(_ context.Context, id string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	u := cmd.GetUpdateAgent()
	f.mu.Lock()
	f.order = append(f.order, id)
	n := f.nodes[id]
	f.active++
	f.maxAll = max(f.maxAll, f.active)
	if n.Ingress {
		f.ingrNow++
		f.maxIngr = max(f.maxIngr, f.ingrNow)
	}
	hook := f.onUpdate
	f.mu.Unlock()
	if hook != nil {
		if r := hook(id, u); r != nil {
			f.done(id, n.Ingress)
			return r, nil
		}
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		f.mu.Lock()
		f.nodes[id].Version = u.GetVersion()
		f.mu.Unlock()
		f.done(id, n.Ingress)
	}()
	return &agentpb.CommandResult{Ok: true}, nil
}

func (f *fakeNodes) done(id string, ingress bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.active--
	if ingress {
		f.ingrNow--
	}
}

func (f *fakeNodes) RefreshNode(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refresh[id]
}

func writeAgentBins(t *testing.T, dir string) {
	t.Helper()
	os.MkdirAll(dir, 0o755)
	for _, a := range Archs {
		os.WriteFile(filepath.Join(dir, AgentBinary(a)), []byte("agent v0.0.2 "+a), 0o755)
	}
}
