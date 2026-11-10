package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/panel/panelmove"
)

// A download that broke half way is started again from an empty file: what the broken attempt
// wrote must not stay in front of the next one's bytes (the restore would fail, after the
// switch, with no panel left to serve).
func TestFetchSnapshotRestartsABrokenDownload(t *testing.T) {
	whole := bytes.Repeat([]byte("snapshot-"), 1000)
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			// Announce the whole body, send a part, cut the connection.
			w.Header().Set("Content-Length", "9000")
			_, _ = w.Write(whole[:3000])
			if hj, ok := w.(http.Hijacker); ok {
				if c, _, err := hj.Hijack(); err == nil {
					c.Close()
				}
			}
			return
		}
		_, _ = w.Write(whole)
	}))
	defer srv.Close()
	f, err := os.CreateTemp(t.TempDir(), "dl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	a := &autoMoveIn{from: []string{srv.URL}, out: io.Discard}
	if err := a.fetch(context.Background(), "prep", "bearer", f, time.Now().Add(20*time.Second)); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(f.Name())
	if attempts.Load() < 2 || !bytes.Equal(got, whole) {
		t.Fatalf("after %d attempts the file holds %d bytes, want %d", attempts.Load(), len(got), len(whole))
	}
	// The manual command's loop does the same.
	attempts.Store(0)
	var buf bytes.Buffer
	if err := fetchSnapshot(context.Background(), srv.URL+panelmove.PathPrefix+"prep", "bearer", &buf, time.Now().Add(20*time.Second), io.Discard); err != nil || !bytes.Equal(buf.Bytes(), whole) {
		t.Fatalf("%v, %d bytes", err, buf.Len())
	}
}

// A machine that was the panel before still has its old, retired data directory at the same
// path. A move back to it must not start a panel on that directory and call the move done.
func TestMoveInRefusesADataDirectoryThatIsNotThisMoves(t *testing.T) {
	base := t.TempDir()
	oldDir := filepath.Join(base, "old", "panel")
	must(t, mkdir(oldDir))
	old := startTestPanel(t, oldDir)
	exe, _ := os.Executable()
	rt := &panelmove.Runtime{Version: version, Arch: runtime.GOARCH, Exe: exe, User: "berth", DataDir: oldDir, Args: []string{"--data-dir", oldDir}}
	// A prepared move on the old panel, by its files (what Handler reads).
	token := strings.Repeat("k", 43)
	must(t, os.WriteFile(filepath.Join(oldDir, "panel-move.key"), panelmove.TokenKey(token), 0o600))
	must(t, panelmove.WriteSidecarForTest(oldDir, "pmv_now", token, panelmove.PhasePrepared))
	must(t, panelmove.Snapshot(context.Background(), oldDir, "prep", version))
	httpAddr, _ := serveHTTP(t, "127.0.0.1:0", &healthz{move: panelmove.Handler(oldDir, rt), next: http.NotFoundHandler()})
	_ = old

	host := &fakeHost{t: t, root: filepath.Join(base, "target")}
	leftover := filepath.Join(host.root, oldDir)
	must(t, mkdir(leftover))
	must(t, os.WriteFile(filepath.Join(leftover, "berth.db"), []byte("an earlier panel's data"), 0o600))
	status := filepath.Join(base, "status.json")
	run := func() error {
		return (&autoMoveIn{from: []string{"http://" + httpAddr}, token: token, statusFile: status, wait: time.Second, root: host.root, host: host, exe: exe, out: io.Discard}).Run(context.Background())
	}
	err := run()
	if err == nil || !strings.Contains(err.Error(), "not from this move") {
		t.Fatalf("a leftover data directory was taken for the move's: %v", err)
	}
	host.mu.Lock()
	calls := len(host.calls)
	host.mu.Unlock()
	if calls != 0 {
		t.Fatalf("the service was touched: %v", host.calls)
	}
	if b, _ := os.ReadFile(status); !bytes.Contains(b, []byte(`"step":"failed"`)) || bytes.Contains(b, []byte(`"active"`)) {
		t.Fatalf("status %s", b)
	}
	if got, _ := os.ReadFile(filepath.Join(leftover, "berth.db")); string(got) != "an earlier panel's data" {
		t.Fatal("the leftover directory was changed")
	}
	// A directory another move left is refused the same way; this move's own is its to start.
	must(t, os.WriteFile(filepath.Join(leftover, moveInMarker), []byte("pmv_earlier\n"), 0o600))
	if err := run(); err == nil {
		t.Fatal("another move's directory was started")
	}
	must(t, os.WriteFile(filepath.Join(leftover, moveInMarker), []byte("pmv_now\n"), 0o600))
	must(t, run())
	host.mu.Lock()
	defer host.mu.Unlock()
	if len(host.calls) == 0 || host.calls[len(host.calls)-1] != "start berth-panel.service" {
		t.Fatalf("a rerun after this move's restore did not start the service: %v", host.calls)
	}
}

// A cancelled move leaves no registry of its own on the node, and a node whose move-in never
// started one is not touched (it may run the panel's registry).
func TestUndoRegistryOnlyRemovesTheMoveIns(t *testing.T) {
	ctx := context.Background()
	status := filepath.Join(t.TempDir(), "status.json")
	host := &fakeRegistryHost{}
	if err := undoRegistry(ctx, status, host); err != nil || host.removed != 0 {
		t.Fatalf("without a move-in's registry: removed %d, %v", host.removed, err)
	}
	if err := host.Start(ctx, "100.64.0.9:5000", &panelmove.RegistryInfo{Username: "berth", Password: "pw"}, caDirForTest(t), registryScratch(status)); err != nil {
		t.Fatal(err)
	}
	if err := undoRegistry(ctx, status, host); err != nil || host.removed != 1 {
		t.Fatalf("removed %d, %v", host.removed, err)
	}
	if _, err := os.Stat(registryScratch(status)); !os.IsNotExist(err) {
		t.Fatal("the registry's material outlived the cancel")
	}
	// The command the agent runs needs nothing but the status file.
	if err := moveInCommand([]string{"--undo-registry"}, io.Discard); err == nil {
		t.Fatal("--undo-registry without --status-file was accepted")
	}
}

func caDirForTest(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ca.key"), []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A registry that cannot be copied never stops the move-in: the panel still arrives, and the
// status says what is missing.
func TestRegistryCopyFailureIsReportedNotFatal(t *testing.T) {
	status := filepath.Join(t.TempDir(), "status.json")
	a := &autoMoveIn{from: []string{"http://127.0.0.1:1"}, statusFile: status, out: io.Discard, registry: &fakeRegistryHost{}, registryRetry: 10 * time.Millisecond}
	b := &panelmove.Bundle{TargetMeshIP: "100.64.0.9", Registry: &panelmove.RegistryInfo{Addr: "100.64.0.1:5000", Username: "berth", Password: "pw"}}
	a.status(stepWaiting, nil)
	a.copyRegistry(context.Background(), b, "bearer", caDirForTest(t), "final", true, time.Now().Add(100*time.Millisecond))
	got, _ := os.ReadFile(status)
	for _, want := range []string{`"step":"waiting"`, `"state":"failed"`, `"stage":"final"`, "unreachable"} {
		if !strings.Contains(string(got), want) {
			t.Fatalf("status lacks %s: %s", want, got)
		}
	}
	// Without a registry on the old panel nothing is started or reported.
	host := &fakeRegistryHost{}
	a2 := &autoMoveIn{statusFile: filepath.Join(t.TempDir(), "s.json"), out: io.Discard, registry: host}
	a2.copyRegistry(context.Background(), &panelmove.Bundle{TargetMeshIP: "100.64.0.9"}, "bearer", "", "prep", true, time.Now())
	if _, err := os.Stat(a2.statusFile); !os.IsNotExist(err) || len(host.started) != 0 {
		t.Fatal("a panel without a registry started one on the target")
	}
}

// A Headscale that does not move with the panel (it runs elsewhere): the admin is told how
// the new panel reaches it and what shutting its machine down costs.
func TestMoveSaysWhereAHeadscaleThatStaysIs(t *testing.T) {
	cfg := func(url, login, publicHost string) config {
		var c config
		c.multi.headscaleURL, c.multi.loginServer, c.edge.headscaleHost = url, login, publicHost
		return c
	}
	one := func(c config) string {
		t.Helper()
		w := moveWarnings(c, meshMove{mc: meshControl(c)})
		if len(w) != 1 {
			t.Fatalf("warnings %v", w)
		}
		return w[0]
	}
	if w := moveWarnings(cfg("", "", ""), meshMove{}); len(w) != 0 {
		t.Fatalf("without a mesh: %v", w)
	}
	remote := one(cfg("http://127.0.0.1:8085", "https://mesh.example.com", ""))
	for _, want := range []string{"Headscale stays on this machine", "https://mesh.example.com", "API key", "shut down", "no node can join"} {
		if !strings.Contains(remote, want) {
			t.Errorf("remote management warning lacks %q: %s", want, remote)
		}
	}
	if w := one(cfg("http://127.0.0.1:8085", "", "")); !strings.Contains(w, "cannot manage the mesh") || !strings.Contains(w, "shut down") {
		t.Errorf("unmanaged: %s", w)
	}
	if w := one(cfg("https://hs.example.com", "", "")); !strings.Contains(w, "https://hs.example.com") || !strings.Contains(w, "shut down") {
		t.Errorf("unchanged: %s", w)
	}
	// The registry's note is there whatever happens to Headscale.
	reg := cfg("", "", "")
	reg.multi.registry = true
	if w := moveWarnings(reg, meshMove{}); len(w) != 1 || !strings.Contains(w[0], "image registry") {
		t.Fatalf("registry: %v", w)
	}
}

func TestProbeHeadscale(t *testing.T) {
	ctx := context.Background()
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path+" "+r.Header.Get("Authorization"))
		if strings.HasPrefix(r.URL.Path, "/down") {
			http.Error(w, "no", http.StatusBadGateway)
		}
	}))
	defer srv.Close()
	if p := probeHeadscale(ctx, srv.URL+"/"); p.Error != "" || p.URL != srv.URL+"/" {
		t.Fatalf("%+v", p)
	}
	// The key is never sent to an address that is only being checked.
	if len(paths) != 1 || paths[0] != "/health " {
		t.Fatalf("%v", paths)
	}
	defer func(d time.Duration) { probePause = d }(probePause)
	probePause = time.Millisecond
	if p := probeHeadscale(ctx, srv.URL+"/down"); p.Error != "HTTP 502" || len(paths) != 4 {
		t.Fatalf("a 502 counted as Headscale answering: %+v after %d requests", p, len(paths))
	}
	if p := probeHeadscale(ctx, "http://127.0.0.1:1"); p.Error == "" || strings.Contains(p.Error, "127.0.0.1:1/health") {
		t.Fatalf("%+v", p)
	}
}
