package agent

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/traefik"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

func TestTraefikTrustArgsAddReplaceRemove(t *testing.T) {
	base := []string{"--log.level=INFO", "--providers.file.watch=true"}

	added := traefikTrustArgs(base, []string{"10.0.0.0/8"})
	wantAdded := append(append([]string{}, base...), webTrustFlag+"10.0.0.0/8", websecureTrustFlag+"10.0.0.0/8")
	if !equalStrings(added, wantAdded) {
		t.Fatalf("add: got %v want %v", added, wantAdded)
	}

	replaced := traefikTrustArgs(added, []string{"192.168.0.0/16", "10.0.0.0/8"})
	wantReplaced := append(append([]string{}, base...), webTrustFlag+"192.168.0.0/16,10.0.0.0/8", websecureTrustFlag+"192.168.0.0/16,10.0.0.0/8")
	if !equalStrings(replaced, wantReplaced) {
		t.Fatalf("replace: got %v want %v", replaced, wantReplaced)
	}

	removed := traefikTrustArgs(replaced, nil)
	if !equalStrings(removed, base) {
		t.Fatalf("remove: got %v want %v", removed, base)
	}

	// Removing from args that never had the flags is a no-op, not an error.
	noop := traefikTrustArgs(base, nil)
	if !equalStrings(noop, base) {
		t.Fatalf("no-op remove: got %v want %v", noop, base)
	}
}

// fakeTraefik is a minimal Docker daemon double for the berth-traefik container: it answers
// inspect with a fixed snapshot and records every mutating call (remove/create/start), in the
// style of ingress_test.go's fake servers.
type fakeTraefik struct {
	mu        sync.Mutex
	container map[string]any // GET /containers/berth-traefik/json response body ("Config"/"State"/"Id")
	removed   int
	creates   []container.CreateRequest
	starts    int
	nextID    string
}

func newFakeTraefik(labels map[string]string, image string, cmd []string) *fakeTraefik {
	return &fakeTraefik{
		container: map[string]any{
			"Id": "existing",
			"Config": map[string]any{
				"Image":  image,
				"Cmd":    cmd,
				"Labels": labels,
			},
			"HostConfig": map[string]any{"NetworkMode": "host"},
			"State":      map[string]any{"Running": true},
		},
		nextID: "recreated",
	}
}

func (f *fakeTraefik) server(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.Method == http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(f.container); err != nil {
				t.Fatal(err)
			}
		case r.Method == http.MethodDelete:
			f.removed++
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && filepath.Base(r.URL.Path) == "create":
			var req container.CreateRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatal(err)
			}
			f.creates = append(f.creates, req)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": f.nextID})
		case r.Method == http.MethodPost && filepath.Base(r.URL.Path) == "start":
			f.starts++
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, 500)
		}
	}))
}

func dockerClient(t *testing.T, url string) *client.Client {
	cli, err := client.New(client.WithHost(url), client.WithAPIVersion("1.51"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cli.Close() })
	return cli
}

func TestRecreateTraefikTrustAddsFlags(t *testing.T) {
	f := newFakeTraefik(map[string]string{ingressOwner: "n1"}, core.TraefikImage, []string{"--log.level=INFO"})
	srv := f.server(t)
	defer srv.Close()
	p := &ingressSetup{cli: dockerClient(t, srv.URL), cfg: Config{}, node: "n1"}

	if err := p.recreateTraefikTrustLocked(context.Background(), []string{"10.0.0.0/8"}); err != nil {
		t.Fatal(err)
	}
	if f.removed != 1 || len(f.creates) != 1 || f.starts != 1 {
		t.Fatalf("removed=%d creates=%d starts=%d", f.removed, len(f.creates), f.starts)
	}
	got := f.creates[0].Config.Cmd
	want := []string{"--log.level=INFO", webTrustFlag + "10.0.0.0/8", websecureTrustFlag + "10.0.0.0/8"}
	if !equalStrings(got, want) {
		t.Fatalf("cmd got %v want %v", got, want)
	}
	if f.creates[0].Config.Image != core.TraefikImage {
		t.Fatalf("image %q", f.creates[0].Config.Image)
	}
}

func TestRecreateTraefikTrustReplacesFlags(t *testing.T) {
	cmd := []string{"--log.level=INFO", webTrustFlag + "1.2.3.0/24", websecureTrustFlag + "1.2.3.0/24"}
	f := newFakeTraefik(map[string]string{installConfigLabel: "abc123"}, core.TraefikImage, cmd)
	srv := f.server(t)
	defer srv.Close()
	p := &ingressSetup{cli: dockerClient(t, srv.URL), cfg: Config{}, node: "n1"}

	if err := p.recreateTraefikTrustLocked(context.Background(), []string{"10.0.0.0/8"}); err != nil {
		t.Fatal(err)
	}
	if f.removed != 1 || len(f.creates) != 1 {
		t.Fatalf("removed=%d creates=%d", f.removed, len(f.creates))
	}
	got := f.creates[0].Config.Cmd
	want := []string{"--log.level=INFO", webTrustFlag + "10.0.0.0/8", websecureTrustFlag + "10.0.0.0/8"}
	if !equalStrings(got, want) {
		t.Fatalf("cmd got %v want %v", got, want)
	}
	// The install label and every other label travel through unchanged.
	if f.creates[0].Config.Labels[installConfigLabel] != "abc123" {
		t.Fatalf("labels %v", f.creates[0].Config.Labels)
	}
}

func TestRecreateTraefikTrustRemovesFlags(t *testing.T) {
	cmd := []string{"--log.level=INFO", webTrustFlag + "1.2.3.0/24", websecureTrustFlag + "1.2.3.0/24"}
	f := newFakeTraefik(map[string]string{ingressOwner: "n1"}, core.TraefikImage, cmd)
	srv := f.server(t)
	defer srv.Close()
	p := &ingressSetup{cli: dockerClient(t, srv.URL), cfg: Config{}, node: "n1"}

	if err := p.recreateTraefikTrustLocked(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if f.removed != 1 || len(f.creates) != 1 {
		t.Fatalf("removed=%d creates=%d", f.removed, len(f.creates))
	}
	want := []string{"--log.level=INFO"}
	if !equalStrings(f.creates[0].Config.Cmd, want) {
		t.Fatalf("cmd got %v want %v", f.creates[0].Config.Cmd, want)
	}
}

func TestRecreateTraefikTrustLeavesUnlabeledContainerAlone(t *testing.T) {
	f := newFakeTraefik(map[string]string{"berth.system": "traefik"}, core.TraefikImage, []string{"--log.level=INFO"})
	srv := f.server(t)
	defer srv.Close()
	p := &ingressSetup{cli: dockerClient(t, srv.URL), cfg: Config{}, node: "n1"}

	if err := p.recreateTraefikTrustLocked(context.Background(), []string{"10.0.0.0/8"}); err != nil {
		t.Fatal(err)
	}
	if f.removed != 0 || len(f.creates) != 0 || f.starts != 0 {
		t.Fatalf("mutated an unlabeled container: removed=%d creates=%d starts=%d", f.removed, len(f.creates), f.starts)
	}
}

func TestRecreateTraefikTrustLeavesWrongImageAlone(t *testing.T) {
	f := newFakeTraefik(map[string]string{ingressOwner: "n1"}, "traefik:v2.0.0", []string{"--log.level=INFO"})
	srv := f.server(t)
	defer srv.Close()
	p := &ingressSetup{cli: dockerClient(t, srv.URL), cfg: Config{}, node: "n1"}

	if err := p.recreateTraefikTrustLocked(context.Background(), []string{"10.0.0.0/8"}); err != nil {
		t.Fatal(err)
	}
	if f.removed != 0 || len(f.creates) != 0 {
		t.Fatalf("mutated a container on the wrong image: removed=%d creates=%d", f.removed, len(f.creates))
	}
}

// Podman reports the pinned image by its full name, with or without the tag; the container is
// still the agent's Traefik and gets its trusted proxies. Another repository, digest or an
// unpinned tag is not.
func TestSameImage(t *testing.T) {
	name, digest, _ := strings.Cut(core.TraefikImage, "@")
	repo, _, _ := strings.Cut(name, ":")
	for ref, want := range map[string]bool{
		core.TraefikImage:                           true,
		"docker.io/library/" + core.TraefikImage:    true,
		"docker.io/library/" + repo + "@" + digest:  true,
		repo + "@" + digest:                         true,
		name:                                        false, // the tag alone can be moved
		"docker.io/library/" + name:                 false,
		"quay.io/other/" + core.TraefikImage:        false,
		repo + "@sha256:" + strings.Repeat("0", 64): false,
		"traefik:v2.0.0":                            false,
		"not an image":                              false,
		"":                                          false,
	} {
		if got := sameImage(ref, core.TraefikImage); got != want {
			t.Errorf("sameImage(%q) = %v, want %v", ref, got, want)
		}
	}
}

func TestRecreateTraefikTrustFullyQualifiedImage(t *testing.T) {
	image := "docker.io/library/" + core.TraefikImage
	f := newFakeTraefik(map[string]string{ingressOwner: "n1"}, image, []string{"--log.level=INFO"})
	srv := f.server(t)
	defer srv.Close()
	p := &ingressSetup{cli: dockerClient(t, srv.URL), cfg: Config{}, node: "n1"}

	if err := p.recreateTraefikTrustLocked(context.Background(), []string{"10.0.0.0/8"}); err != nil {
		t.Fatal(err)
	}
	if f.removed != 1 || len(f.creates) != 1 || f.starts != 1 {
		t.Fatalf("removed=%d creates=%d starts=%d", f.removed, len(f.creates), f.starts)
	}
	if f.creates[0].Config.Image != image {
		t.Fatalf("image %q", f.creates[0].Config.Image)
	}
}

func TestRecreateTraefikTrustNoOpWhenAlreadyApplied(t *testing.T) {
	cmd := []string{"--log.level=INFO", webTrustFlag + "10.0.0.0/8", websecureTrustFlag + "10.0.0.0/8"}
	f := newFakeTraefik(map[string]string{ingressOwner: "n1"}, core.TraefikImage, cmd)
	srv := f.server(t)
	defer srv.Close()
	p := &ingressSetup{cli: dockerClient(t, srv.URL), cfg: Config{}, node: "n1"}

	if err := p.recreateTraefikTrustLocked(context.Background(), []string{"10.0.0.0/8"}); err != nil {
		t.Fatal(err)
	}
	if f.removed != 0 || len(f.creates) != 0 {
		t.Fatalf("recreated a container that already matched: removed=%d creates=%d", f.removed, len(f.creates))
	}
}

func TestRecreateTraefikTrustNotFoundIsFileOnly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no such container", http.StatusNotFound)
	}))
	defer srv.Close()
	p := &ingressSetup{cli: dockerClient(t, srv.URL), cfg: Config{}, node: "n1"}
	if err := p.recreateTraefikTrustLocked(context.Background(), []string{"10.0.0.0/8"}); err != nil {
		t.Fatal(err)
	}
}

// TestUpdateTrustedProxiesDebouncesABurstIntoOneRestart reproduces a burst of route pushes (each
// re-evaluating the policy): only the last one in the burst should actually restart Traefik.
func TestUpdateTrustedProxiesDebouncesABurstIntoOneRestart(t *testing.T) {
	f := newFakeTraefik(map[string]string{ingressOwner: "n1"}, core.TraefikImage, []string{"--log.level=INFO"})
	srv := f.server(t)
	defer srv.Close()
	dir := t.TempDir()
	// Every call writes a file: the burst has to fit even on a busy machine.
	p := &ingressSetup{cli: dockerClient(t, srv.URL), cfg: Config{DataDir: dir}, node: "n1", trustDebounce: 300 * time.Millisecond}

	p.updateTrustedProxies([]string{"10.0.0.0/8"})
	p.updateTrustedProxies([]string{"10.0.0.0/8", "172.16.0.0/12"})
	p.updateTrustedProxies([]string{"192.168.0.0/16"}) // the last one in the burst wins

	deadline := time.Now().Add(2 * time.Second)
	for {
		f.mu.Lock()
		creates := len(f.creates)
		f.mu.Unlock()
		if creates > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.removed != 1 || len(f.creates) != 1 {
		t.Fatalf("burst did not coalesce into one restart: removed=%d creates=%d", f.removed, len(f.creates))
	}
	want := []string{"--log.level=INFO", webTrustFlag + "192.168.0.0/16", websecureTrustFlag + "192.168.0.0/16"}
	if !equalStrings(f.creates[0].Config.Cmd, want) {
		t.Fatalf("cmd got %v want %v", f.creates[0].Config.Cmd, want)
	}
	b, err := os.ReadFile(filepath.Join(dir, trustedProxiesFile))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "192.168.0.0/16\n" {
		t.Fatalf("persisted file %q", b)
	}
}

// TestUpdateTrustedProxiesSkipsRestartDuringAnUncommittedPromotion: while a promotion has not
// committed (p.lease set, the same signal ingress.go's own expire() uses), only the file is
// updated. The promotion's own next container creation (configureLocked) reads the file fresh.
func TestUpdateTrustedProxiesSkipsRestartDuringAnUncommittedPromotion(t *testing.T) {
	f := newFakeTraefik(map[string]string{ingressOwner: "n1"}, core.TraefikImage, []string{"--log.level=INFO"})
	srv := f.server(t)
	defer srv.Close()
	dir := t.TempDir()
	p := &ingressSetup{cli: dockerClient(t, srv.URL), cfg: Config{DataDir: dir}, node: "n1", trustDebounce: 10 * time.Millisecond}
	p.lease = time.AfterFunc(time.Hour, func() {}) // simulate an uncommitted probe/public window
	defer p.lease.Stop()

	p.updateTrustedProxies([]string{"10.0.0.0/8"})
	time.Sleep(100 * time.Millisecond)

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.removed != 0 || len(f.creates) != 0 {
		t.Fatalf("restarted Traefik during an uncommitted promotion: removed=%d creates=%d", f.removed, len(f.creates))
	}
	b, err := os.ReadFile(filepath.Join(dir, trustedProxiesFile))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "10.0.0.0/8\n" {
		t.Fatalf("file was not updated: %q", b)
	}
}

func TestUpdateTrustedProxiesNoDockerClientFileOnly(t *testing.T) {
	dir := t.TempDir()
	p := &ingressSetup{cfg: Config{DataDir: dir}, node: "n1"} // cli nil: no Docker on this node
	p.updateTrustedProxies([]string{"10.0.0.0/8"})
	b, err := os.ReadFile(filepath.Join(dir, trustedProxiesFile))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "10.0.0.0/8\n" {
		t.Fatalf("file %q", b)
	}
}

// TestConfigureLockedIncludesPersistedTrustFlags: the promotion path (ingress.go configureLocked)
// must bake the persisted trusted-proxies file into a Traefik it (re)creates, not just a running
// one. Replacing a container whose stored mode differs from the requested one exercises the same
// build-args-and-create code path as a fresh install without needing to bind real :80/:443.
func TestConfigureLockedIncludesPersistedTrustFlags(t *testing.T) {
	f := newFakeTraefik(map[string]string{ingressOwner: "n1", ingressOwner + ".mode": "probe"}, core.TraefikImage, []string{"--log.level=INFO"})
	srv := f.server(t)
	defer srv.Close()
	cfg := Config{DataDir: t.TempDir()}
	cfg.defaults()
	if _, err := writeTrustedProxiesFile(cfg.DataDir, []string{"10.0.0.0/8"}); err != nil {
		t.Fatal(err)
	}
	p := &ingressSetup{cli: dockerClient(t, srv.URL), cfg: cfg, node: "n1"}

	if _, err := p.configure(context.Background(), false, false); err != nil { // mode "private" != stored "probe"
		t.Fatal(err)
	}
	if len(f.creates) != 1 {
		t.Fatalf("creates=%d", len(f.creates))
	}
	cmd := f.creates[0].Config.Cmd
	foundWeb, foundWebsecure := false, false
	for _, a := range cmd {
		if a == webTrustFlag+"10.0.0.0/8" {
			foundWeb = true
		}
		if a == websecureTrustFlag+"10.0.0.0/8" {
			foundWebsecure = true
		}
	}
	if !foundWeb || !foundWebsecure {
		t.Fatalf("promotion did not bake in the persisted trust flags: %v", cmd)
	}
}

// TestRoutesApplyHookPersistsTrustedProxies exercises the actual wiring dispatch.go's
// PanelMessage_Routes case does: a routes push whose edge table carries a WAF profile in custom
// X-Forwarded-For mode must, on its own (nobody calls updateTrustedProxies directly), persist the
// derived trusted set to <DataDir>/traefik-trusted-proxies and restart the node's Traefik.
func TestRoutesApplyHookPersistsTrustedProxies(t *testing.T) {
	f := newFakeTraefik(map[string]string{ingressOwner: "n1"}, core.TraefikImage, []string{"--log.level=INFO"})
	srv := f.server(t)
	defer srv.Close()
	dir := t.TempDir()
	d := &dispatcher{
		log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		routes:  &traefik.Writer{Dir: filepath.Join(dir, "dynamic"), StateFile: filepath.Join(dir, "routes-state.json")},
		ingress: &ingressSetup{cli: dockerClient(t, srv.URL), cfg: Config{DataDir: dir}, node: "n1", trustDebounce: 10 * time.Millisecond},
	}
	custom := core.WAFClientIP{Mode: "custom", Header: "X-Forwarded-For", TrustedCIDRs: []string{"10.0.0.0/8"}}
	req := &agentpb.ApplyRoutes{Version: "0000000000000001-a", TraefikYaml: []byte("http: {}"), Edge: &agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{wafHost("a.example", custom)}}}
	res := d.execute(context.Background(), "routes", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Routes{Routes: req}})
	if !res.Ok {
		t.Fatalf("routes apply failed: %+v", res)
	}
	b, err := os.ReadFile(filepath.Join(dir, trustedProxiesFile))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "10.0.0.0/8\n" {
		t.Fatalf("trusted proxies file %q", b)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		f.mu.Lock()
		creates := len(f.creates)
		f.mu.Unlock()
		if creates > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.creates) != 1 {
		t.Fatalf("routes push did not restart Traefik with the new trust set: creates=%d", len(f.creates))
	}
}

func TestClientIPFromRoutesIntegratesWithRouteApplyHook(t *testing.T) {
	// Sanity-checks the glue dispatch.go's Routes case relies on: extraction then derivation,
	// end to end on a realistic edge table.
	custom := core.WAFClientIP{Mode: "custom", Header: "X-Forwarded-For", TrustedCIDRs: []string{"10.0.0.0/8"}}
	req := &agentpb.ApplyRoutes{Version: "1", Edge: &agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{wafHost("a.example", custom)}}}
	got := deriveTrustedProxies(clientIPFromRoutes(req))
	if !equalStrings(got, []string{"10.0.0.0/8"}) {
		t.Fatalf("got %v", got)
	}
}
