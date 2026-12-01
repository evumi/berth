package waf

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	minisign "github.com/jedisct1/go-minisign"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/updates"
)

const testVersion = "v0.9.0-rc.1"

func hexSum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// releaseServer serves one signed release (metadata, SHA256SUMS, its signature, the plugin) over
// TLS and counts the requests it gets.
type releaseServer struct {
	*httptest.Server
	pub      string
	requests atomic.Int64
}

func newReleaseServer(t *testing.T, tag string, plugin []byte) *releaseServer {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	var sk minisign.PrivateKey
	sk.SignatureAlgorithm = [2]byte{'E', 'd'}
	rand.Read(sk.KeyId[:])
	copy(sk.SecretKey[:], priv)
	rs := &releaseServer{pub: base64.StdEncoding.EncodeToString(append(append([]byte("Ed"), sk.KeyId[:]...), pub...))}
	name := "berth-waf-linux-amd64"
	sums := []byte(fmt.Sprintf("%s  %s\n", hexSum(plugin), name))
	sig, err := sk.Sign(sums, minisign.SignOptions{Hashed: true, TrustedComment: updates.ReleaseTrustedComment(tag)})
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{"SHA256SUMS": sums, "SHA256SUMS.minisig": sig.Encode(), name: plugin}
	rs.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rs.requests.Add(1)
		p := strings.TrimPrefix(r.URL.Path, "/")
		if p == tag+"/release.json" {
			assets := []map[string]any{}
			for n, b := range files {
				assets = append(assets, map[string]any{"name": n, "size": len(b)})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"schema": 1, "tag_name": tag, "prerelease": true, "assets": assets})
			return
		}
		if b, ok := files[strings.TrimPrefix(p, tag+"/")]; ok && strings.HasPrefix(p, tag+"/") {
			_, _ = w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(rs.Close)
	return rs
}

func writeBundled(t *testing.T, root, version string, body []byte) {
	t.Helper()
	dir := filepath.Join(root, version)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "berth-waf-linux-amd64"), body, 0o644); err != nil {
		t.Fatal(err)
	}
}

func stagedBytes(t *testing.T, data, version string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(data, "plugins", "waf", version, "berth-waf-linux-amd64"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestStageUsesTheBundledPluginWithoutTheNetwork(t *testing.T) {
	data := t.TempDir()
	plugin := []byte("bundled plugin")
	writeBundled(t, filepath.Join(data, "plugins", "bundled"), testVersion, plugin)
	// A release source that fails the test if it is ever asked.
	rs := newReleaseServer(t, testVersion, []byte("downloaded plugin"))
	m := New(Config{Store: memstore.New(), DataDir: data, ReleaseURL: rs.URL, HTTP: rs.Client()})
	sum, err := m.stage(context.Background(), testVersion, "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if sum != hexSum(plugin) || string(stagedBytes(t, data, testVersion)) != string(plugin) {
		t.Fatalf("staged %s", sum)
	}
	if n := rs.requests.Load(); n != 0 {
		t.Fatalf("a bundled plugin still asked the release source %d times", n)
	}
	// Staged again: unchanged, and the staged file is what Download serves.
	if s2, err := m.stage(context.Background(), testVersion, "amd64"); err != nil || s2 != sum {
		t.Fatal(s2, err)
	}
	rec := httptest.NewRecorder()
	m.Download(rec, httptest.NewRequest("GET", "/downloads/plugins/"+testVersion+"/berth-waf-linux-amd64", nil))
	if rec.Code != 200 || rec.Body.String() != string(plugin) {
		t.Fatalf("download %d %q", rec.Code, rec.Body.String())
	}
}

func TestStageRestagesAChangedBundledPlugin(t *testing.T) {
	data := t.TempDir()
	root := filepath.Join(data, "plugins", "bundled")
	writeBundled(t, root, testVersion, []byte("first"))
	m := New(Config{Store: memstore.New(), DataDir: data})
	if _, err := m.stage(context.Background(), testVersion, "amd64"); err != nil {
		t.Fatal(err)
	}
	writeBundled(t, root, testVersion, []byte("second"))
	sum, err := m.stage(context.Background(), testVersion, "amd64")
	if err != nil || sum != hexSum([]byte("second")) || string(stagedBytes(t, data, testVersion)) != "second" {
		t.Fatal(sum, err)
	}
}

// A symlink in the bundled directory is never followed: os.Open would hash and stage whatever
// it points at (here a file outside the plugin directory).
func TestStageRefusesASymlinkedBundledPlugin(t *testing.T) {
	data := t.TempDir()
	root := filepath.Join(data, "plugins", "bundled")
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("not a plugin"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, testVersion)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "berth-waf-linux-amd64")); err != nil {
		t.Skip("no symlinks here:", err)
	}
	if got := fileSHA256(filepath.Join(dir, "berth-waf-linux-amd64")); got != "" {
		t.Fatalf("a symlink was hashed: %s", got)
	}
	m := New(Config{Store: memstore.New(), DataDir: data})
	if sum, err := m.stage(context.Background(), testVersion, "amd64"); err == nil {
		t.Fatalf("a symlinked bundled plugin was staged: %s", sum)
	}
	if _, err := os.Stat(filepath.Join(data, "plugins", "waf", testVersion, "berth-waf-linux-amd64")); err == nil {
		t.Fatal("the link's target was staged")
	}
}

func TestStageIgnoresABundledPluginOfAnotherVersion(t *testing.T) {
	data := t.TempDir()
	writeBundled(t, filepath.Join(data, "plugins", "bundled"), "v0.8.0", []byte("old"))
	rs := newReleaseServer(t, testVersion, []byte("downloaded plugin"))
	m := New(Config{Store: memstore.New(), DataDir: data, ReleaseURL: rs.URL, HTTP: rs.Client(), PublicKey: rs.pub})
	sum, err := m.stage(context.Background(), testVersion, "amd64")
	if err != nil || sum != hexSum([]byte("downloaded plugin")) {
		t.Fatal(sum, err)
	}
}

func TestStageFallsBackToTheSignedRelease(t *testing.T) {
	data := t.TempDir()
	plugin := []byte("downloaded plugin")
	rs := newReleaseServer(t, testVersion, plugin)
	m := New(Config{Store: memstore.New(), DataDir: data, ReleaseURL: rs.URL, HTTP: rs.Client(), PublicKey: rs.pub})
	sum, err := m.stage(context.Background(), testVersion, "amd64")
	if err != nil || sum != hexSum(plugin) || string(stagedBytes(t, data, testVersion)) != string(plugin) {
		t.Fatal(sum, err)
	}
	// A signature by another key is refused: the fallback is still the signed path.
	other := newReleaseServer(t, testVersion, plugin)
	m = New(Config{Store: memstore.New(), DataDir: t.TempDir(), ReleaseURL: other.URL, HTTP: other.Client(), PublicKey: rs.pub})
	if _, err := m.stage(context.Background(), testVersion, "amd64"); err == nil || !strings.Contains(err.Error(), "signature") {
		t.Fatalf("a release signed by another key staged: %v", err)
	}
}

func TestStageWithNeitherSaysSo(t *testing.T) {
	rs := newReleaseServer(t, testVersion, []byte("x"))
	m := New(Config{Store: memstore.New(), DataDir: t.TempDir(), ReleaseURL: rs.URL, HTTP: rs.Client(), PublicKey: rs.pub})
	_, err := m.stage(context.Background(), "v9.9.9", "amd64") // the source has no such release
	if !errors.Is(err, ErrNoPlugin) {
		t.Fatalf("%v", err)
	}
	for _, want := range []string{"No WAF plugin is bundled with this panel", "no signed release exists for version v9.9.9", "custom rules still apply", "CRS engine does not run"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q lacks %q", err, want)
		}
	}
	// An unreachable source is not "no release exists": that would mislead about a real release.
	rs.Close()
	_, err = m.stage(context.Background(), testVersion, "amd64")
	if err == nil || errors.Is(err, ErrNoPlugin) || !strings.Contains(err.Error(), "unreachable") {
		t.Fatalf("%v", err)
	}
}

// A node the panel could not give a plugin is rules_only, not failed; any other staging error is.
func TestSyncReportsRulesOnlyWhenNoPluginExists(t *testing.T) {
	ctx := context.Background()
	rs := newReleaseServer(t, "v9.9.9", []byte("x"))
	st := memstore.New()
	if err := st.System().UpsertNode(ctx, &core.Node{ID: "n1", Ingress: true, Arch: "amd64", Version: testVersion}); err != nil {
		t.Fatal(err)
	}
	agents := &stageAgents{}
	m := New(Config{Store: st, Agents: agents, DataDir: t.TempDir(), Version: testVersion, ReleaseURL: rs.URL, HTTP: rs.Client(), PublicKey: rs.pub, PanelURL: func() string { return "https://panel.example" }})
	p := core.DefaultWAFPlatform()
	p.Enabled = true
	if err := m.Put(ctx, p); err != nil {
		t.Fatal(err)
	}
	m.sync(ctx)
	v, err := m.View(ctx)
	if err != nil || len(v.Nodes) != 1 {
		t.Fatal(v, err)
	}
	n := v.Nodes[0]
	if n.State != StateRulesOnly || !strings.Contains(n.Error, "custom rules still apply") || strings.Contains(n.Error, ErrNoPlugin.Error()) {
		t.Fatalf("%+v", n)
	}
	if got := m.NodeError("n1"); got == "" {
		t.Fatal("promotion no longer sees why the engine is missing")
	}
	// A plugin shows up (bundled): the node is sent it and the state clears.
	writeBundled(t, filepath.Join(m.c.DataDir, "plugins", "bundled"), testVersion, []byte("bundled"))
	m.sync(ctx)
	if agents.sent.Load() != 1 || m.NodeError("n1") != "" {
		t.Fatalf("sent %d, error %q", agents.sent.Load(), m.NodeError("n1"))
	}
	// Another error is a failure and replaces the rules_only mark.
	m.nodeError("n1", "unsupported WAF architecture")
	if v, _ := m.View(ctx); v.Nodes[0].State != "failed" {
		t.Fatalf("%+v", v.Nodes[0])
	}
}

type stageAgents struct{ sent atomic.Int64 }

func (a *stageAgents) Connected(string) bool { return true }
func (a *stageAgents) Send(_ context.Context, _ string, msg *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if msg.GetWafPlugin() != nil {
		a.sent.Add(1)
	}
	return &agentpb.CommandResult{Ok: true}, nil
}
func (a *stageAgents) LastHeartbeat(string) (*agentpb.Heartbeat, bool) { return nil, false }
