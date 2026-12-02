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
	return k.signComment(t, data, "berth test")
}

func (k testKey) signRelease(t *testing.T, tag string, data []byte) []byte {
	t.Helper()
	return k.signComment(t, data, ReleaseTrustedComment(tag))
}

func (k testKey) signComment(t *testing.T, data []byte, comment string) []byte {
	t.Helper()
	sig, err := k.priv.Sign(data, minisign.SignOptions{Hashed: true, TrustedComment: comment})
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
	builders := map[string][]byte{}
	for _, a := range Archs {
		agents[a] = []byte("agent " + tag + " " + a)
		builders[a] = []byte("builder " + tag + " " + a)
		files["berth-agent-linux-"+a] = agents[a]
		files["berth-builder-linux-"+a] = builders[a]
		files["berth-panel-linux-"+a] = panelBin
		files["berth-waf-linux-"+a] = []byte("waf " + tag + " " + a)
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
		add("berth-builder", builders[a])
		add("agent-binaries/berth-agent-linux-amd64", agents["amd64"])
		add("agent-binaries/berth-agent-linux-arm64", agents["arm64"])
		add("agent-binaries/berth-builder-linux-amd64", builders["amd64"])
		add("agent-binaries/berth-builder-linux-arm64", builders["arm64"])
		add("plugins/berth-waf-linux-amd64", files["berth-waf-linux-amd64"])
		add("plugins/berth-waf-linux-arm64", files["berth-waf-linux-arm64"])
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
		files[SigAsset] = key.signRelease(t, tag, files[SumsAsset])
	}
	return fakeRelease{tag: tag, assets: files}
}

// fakeReleases serves npm and the GitHub API; asset downloads redirect to a second server, like
// GitHub's storage host.
type fakeReleases struct {
	t            *testing.T
	api          *httptest.Server
	mu           sync.Mutex
	latest, next string
	releases     map[string]fakeRelease
	calls        map[string]int
	limited      bool
}

func newFakeReleases(t *testing.T) *fakeReleases {
	f := &fakeReleases{t: t, releases: map[string]fakeRelease{}, calls: map[string]int{}}
	f.api = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("public source received credentials")
		}
		if f.limited {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		p := strings.TrimPrefix(r.URL.Path, "/")
		tag := ""
		switch p {
		case "latest.json":
			tag = f.latest
			f.calls["manifest"]++
		case "next.json":
			tag = f.next
			f.calls["manifest"]++
		default:
			parts := strings.SplitN(p, "/", 2)
			if len(parts) != 2 {
				http.NotFound(w, r)
				return
			}
			if parts[1] == "release.json" {
				tag = parts[0]
			} else {
				b, ok := f.releases[parts[0]].assets[parts[1]]
				if !ok {
					http.NotFound(w, r)
					return
				}
				w.Write(b)
				return
			}
		}
		if tag == "" {
			http.NotFound(w, r)
			return
		}
		tag = "v" + strings.TrimPrefix(tag, "v")
		rel, ok := f.releases[tag]
		if !ok {
			rel = fakeRelease{tag: tag}
		}
		json.NewEncoder(w).Encode(publicDocument(rel))
	}))
	t.Cleanup(f.api.Close)
	return f
}
func (f *fakeReleases) set(fn func(*fakeReleases)) { f.mu.Lock(); defer f.mu.Unlock(); fn(f) }
func (f *fakeReleases) count(k string) int         { f.mu.Lock(); defer f.mu.Unlock(); return f.calls[k] }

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
