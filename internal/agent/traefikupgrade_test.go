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

	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agent/traefik"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/moby/moby/api/types/container"
)

type fakeTraefikUpgrade struct {
	mu                 sync.Mutex
	container          map[string]any
	imagePresent       bool
	pullErr            bool
	failStartNew       bool
	exitNew            bool          // the new container starts, then exits
	hangStartNew       chan struct{} // starting the new container blocks until this closes
	ops                []string
	createdImgs        []string
	createdCmds        [][]string
	createdLabels      []map[string]string
	createdEntrypoints [][]string
}

// shortTraefikWaits shortens the upgrade's waits. The tests using it do not run in parallel.
func shortTraefikWaits(t *testing.T) {
	t.Helper()
	retry, wait, settle, poll := traefikUpgradeRetry, traefikHealthWait, traefikHealthSettle, traefikHealthPoll
	traefikUpgradeRetry, traefikHealthWait, traefikHealthSettle, traefikHealthPoll = 5*time.Millisecond, 50*time.Millisecond, 5*time.Millisecond, time.Millisecond
	t.Cleanup(func() {
		traefikUpgradeRetry, traefikHealthWait, traefikHealthSettle, traefikHealthPoll = retry, wait, settle, poll
	})
}

func newFakeTraefikUpgrade(labels map[string]string, image string, cmd []string, running bool) *fakeTraefikUpgrade {
	return &fakeTraefikUpgrade{
		container: map[string]any{
			"Id":         "old-id",
			"Config":     map[string]any{"Image": image, "Entrypoint": []string{"/entrypoint.sh"}, "Cmd": cmd, "Labels": labels},
			"HostConfig": map[string]any{"NetworkMode": "host", "RestartPolicy": map[string]any{"Name": "unless-stopped"}},
			"State":      map[string]any{"Running": running},
		},
	}
}

func (f *fakeTraefikUpgrade) server(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if f.hangStartNew != nil && strings.HasSuffix(p, "/new-id/start") {
			<-f.hangStartNew
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.Method == http.MethodGet && strings.Contains(p, "/containers/") && strings.HasSuffix(p, "/json"):
			if f.container == nil {
				http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(f.container)
		case r.Method == http.MethodGet && strings.Contains(p, "/images/") && strings.HasSuffix(p, "/json"):
			f.ops = append(f.ops, "image-inspect")
			if !f.imagePresent {
				http.Error(w, `{"message":"no such image"}`, http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"sha256:new"}`))
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/images/create"):
			f.ops = append(f.ops, "image-pull")
			if f.pullErr {
				http.Error(w, `{"message":"registry unreachable"}`, http.StatusInternalServerError)
				return
			}
			f.imagePresent = true
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"Pull complete"}` + "\n"))
		case r.Method == http.MethodDelete && strings.Contains(p, "/containers/"):
			f.ops = append(f.ops, "remove")
			if f.container == nil {
				http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
				return
			}
			f.container = nil
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/containers/create"):
			var body struct {
				container.Config
				HostConfig *container.HostConfig `json:"HostConfig"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if f.container != nil {
				http.Error(w, `{"message":"name in use"}`, http.StatusConflict)
				return
			}
			f.ops = append(f.ops, "create:"+body.Image)
			f.createdImgs = append(f.createdImgs, body.Image)
			f.createdCmds = append(f.createdCmds, body.Cmd)
			f.createdLabels = append(f.createdLabels, body.Labels)
			f.createdEntrypoints = append(f.createdEntrypoints, body.Entrypoint)
			id := "new-id"
			if sameImage(body.Image, core.PreviousTraefikImages[0]) {
				id = "rollback-id"
			}
			f.container = map[string]any{
				"Id":         id,
				"Config":     map[string]any{"Image": body.Image, "Cmd": body.Cmd, "Labels": body.Labels},
				"HostConfig": body.HostConfig,
				"State":      map[string]any{"Running": false},
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": id})
		case r.Method == http.MethodPost && strings.Contains(p, "/containers/") && strings.HasSuffix(p, "/start"):
			if f.failStartNew && strings.Contains(p, "/new-id/") {
				f.ops = append(f.ops, "start-fail")
				http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
				return
			}
			f.ops = append(f.ops, "start")
			if f.container != nil {
				f.container["State"] = map[string]any{"Running": !(f.exitNew && strings.Contains(p, "/new-id/")), "ExitCode": 1}
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "unexpected "+r.Method+" "+p, http.StatusNotFound)
		}
	}))
}

func TestReconcileTraefikImageUpgradesManagedContainers(t *testing.T) {
	shortTraefikWaits(t)
	prev := core.PreviousTraefikImages[0]
	_, digest, _ := strings.Cut(prev, "@")
	tests := []struct {
		name   string
		labels map[string]string
		image  string
		kind   engine.Kind
		wantTo string
	}{
		{
			name:   "install.sh control node",
			labels: map[string]string{"berth.system": "traefik", installConfigLabel: "abc123"},
			image:  prev,
			kind:   engine.Docker,
			wantTo: core.TraefikImage,
		},
		{
			name:   "in-place promoted ingress node",
			labels: map[string]string{"berth.system": "traefik", ingressOwner: "n1", ingressOwner + ".mode": "public"},
			image:  prev,
			kind:   engine.Docker,
			wantTo: core.TraefikImage,
		},
		{
			name:   "enrolled ingress node with berth.system only",
			labels: map[string]string{"berth.system": "traefik"},
			image:  prev,
			kind:   engine.Docker,
			wantTo: core.TraefikImage,
		},
		{
			name:   "podman qualified digest image",
			labels: map[string]string{"berth.system": "traefik"},
			image:  "docker.io/library/traefik@" + digest,
			kind:   engine.Podman,
			wantTo: "docker.io/library/" + core.TraefikImage,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cmd := []string{"--entrypoints.web.address=:80", "--entrypoints.websecure.address=:443", http3Flag}
			labels := map[string]string{"org.opencontainers.image.version": "v3.5.4"}
			for k, v := range tc.labels {
				labels[k] = v
			}
			f := newFakeTraefikUpgrade(labels, tc.image, cmd, true)
			srv := f.server(t)
			defer srv.Close()
			p := &ingressSetup{
				cli:  dockerClient(t, srv.URL),
				cfg:  Config{Engine: engine.Config{Kind: tc.kind}},
				node: "n1",
			}

			p.reconcileTraefikImage(context.Background())

			if len(f.createdImgs) != 1 || f.createdImgs[0] != tc.wantTo {
				t.Fatalf("created images = %v, want [%s]; ops=%v", f.createdImgs, tc.wantTo, f.ops)
			}
			// Pull must happen before remove so a failed pull never drops ingress.
			pullIdx := -1
			rmIdx := -1
			for i, op := range f.ops {
				if op == "image-pull" && pullIdx < 0 {
					pullIdx = i
				}
				if op == "remove" && rmIdx < 0 {
					rmIdx = i
				}
			}
			if pullIdx < 0 || rmIdx < 0 || pullIdx > rmIdx {
				t.Fatalf("expected image-pull before remove, ops=%v", f.ops)
			}
			if !equalStrings(f.createdCmds[0], cmd) {
				t.Fatalf("cmd changed: got %v want %v", f.createdCmds[0], cmd)
			}
			if _, stale := f.createdLabels[0]["org.opencontainers.image.version"]; stale {
				t.Fatalf("stale OCI label leaked into recreated container: %v", f.createdLabels[0])
			}
			for k, want := range tc.labels {
				if f.createdLabels[0][k] != want {
					t.Fatalf("label %s = %q, want %q", k, f.createdLabels[0][k], want)
				}
			}
			if len(f.createdEntrypoints[0]) != 0 {
				t.Fatalf("default entrypoint should be cleared so new image supplies its own; got %v", f.createdEntrypoints[0])
			}
			if h3 := p.http3(); h3 == nil || !*h3 {
				t.Fatalf("http3 = %v, want true", h3)
			}
		})
	}
}

func TestReconcileTraefikImageSkipsIneligibleContainers(t *testing.T) {
	prev := core.PreviousTraefikImages[0]
	prevTagOnly, _, _ := strings.Cut(prev, "@")
	tests := []struct {
		name    string
		labels  map[string]string
		image   string
		running bool
	}{
		{
			name:    "already on current pinned image",
			labels:  map[string]string{"berth.system": "traefik", ingressOwner: "n1"},
			image:   core.TraefikImage,
			running: true,
		},
		{
			name:    "foreign image tag",
			labels:  map[string]string{"berth.system": "traefik", ingressOwner: "n1"},
			image:   "traefik:v2.0.0",
			running: true,
		},
		{
			name:    "unpinned previous tag without digest",
			labels:  map[string]string{"berth.system": "traefik", ingressOwner: "n1"},
			image:   prevTagOnly,
			running: true,
		},
		{
			name:    "different ingress owner node",
			labels:  map[string]string{"berth.system": "traefik", ingressOwner: "other-node"},
			image:   prev,
			running: true,
		},
		{
			name:    "unlabeled container without berth.system",
			labels:  map[string]string{},
			image:   prev,
			running: true,
		},
		{
			name:    "active probe container",
			labels:  map[string]string{"berth.system": "traefik", ingressOwner: "n1", ingressOwner + ".mode": "probe"},
			image:   prev,
			running: true,
		},
		{
			name:    "stopped container",
			labels:  map[string]string{"berth.system": "traefik", ingressOwner: "n1"},
			image:   prev,
			running: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeTraefikUpgrade(tc.labels, tc.image, []string{"--log.level=INFO"}, tc.running)
			srv := f.server(t)
			defer srv.Close()
			p := &ingressSetup{cli: dockerClient(t, srv.URL), cfg: Config{}, node: "n1"}

			p.reconcileTraefikImage(context.Background())

			if len(f.ops) != 0 {
				t.Fatalf("unexpected docker ops for %s: %v", tc.name, f.ops)
			}
		})
	}
}

func TestReconcileTraefikImagePullFailureLeavesRunningContainerAlone(t *testing.T) {
	f := newFakeTraefikUpgrade(map[string]string{"berth.system": "traefik", installConfigLabel: "abc"}, core.PreviousTraefikImages[0], []string{"--log.level=INFO"}, true)
	f.pullErr = true
	srv := f.server(t)
	defer srv.Close()
	p := &ingressSetup{cli: dockerClient(t, srv.URL), cfg: Config{}, node: "n1"}

	p.reconcileTraefikImage(context.Background())

	for _, op := range f.ops {
		if op == "remove" || strings.HasPrefix(op, "create:") {
			t.Fatalf("mutated container after pull failure: ops=%v", f.ops)
		}
	}
	if f.container == nil {
		t.Fatal("running container disappeared after pull failure")
	}
}

func TestReconcileTraefikImageRollsBackOnStartFailure(t *testing.T) {
	shortTraefikWaits(t)
	prev := core.PreviousTraefikImages[0]
	f := newFakeTraefikUpgrade(map[string]string{"berth.system": "traefik", ingressOwner: "n1"}, prev, []string{"--log.level=INFO"}, true)
	f.imagePresent = true
	f.failStartNew = true
	srv := f.server(t)
	defer srv.Close()
	p := &ingressSetup{cli: dockerClient(t, srv.URL), cfg: Config{}, node: "n1"}

	p.reconcileTraefikImage(context.Background())

	if len(f.createdImgs) != 2 || f.createdImgs[0] != core.TraefikImage || f.createdImgs[1] != prev {
		t.Fatalf("expected create new then rollback to prev, got %v (ops=%v)", f.createdImgs, f.ops)
	}
	if f.container == nil || f.container["Id"] != "rollback-id" {
		t.Fatalf("container after rollback = %+v", f.container)
	}
	if st, _ := f.container["State"].(map[string]any); st["Running"] != true {
		t.Fatalf("rollback container is not running: %+v", f.container)
	}
}

func TestReconcileTraefikImageAppliesPersistedTrustAndTracing(t *testing.T) {
	shortTraefikWaits(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "traefik-trusted-proxies"), []byte("10.0.0.0/8\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, tracingEndpointFile), []byte("http://127.0.0.1:4318/v1/traces\n"), 0644); err != nil {
		t.Fatal(err)
	}
	f := newFakeTraefikUpgrade(map[string]string{"berth.system": "traefik", installConfigLabel: "abc"}, core.PreviousTraefikImages[0], []string{"--log.level=INFO"}, true)
	f.imagePresent = true
	srv := f.server(t)
	defer srv.Close()
	p := &ingressSetup{cli: dockerClient(t, srv.URL), cfg: Config{DataDir: dir}, node: "n1"}

	p.reconcileTraefikImage(context.Background())

	if len(f.createdCmds) != 1 {
		t.Fatalf("created=%d", len(f.createdCmds))
	}
	joined := strings.Join(f.createdCmds[0], " ")
	if !strings.Contains(joined, webTrustFlag+"10.0.0.0/8") || !strings.Contains(joined, traefikTracingEndpointFlag+"http://127.0.0.1:4318/v1/traces") {
		t.Fatalf("expected persisted trust and tracing flags, got %v", f.createdCmds[0])
	}
}

func TestReconcileTraefikImageSkipsDuringActiveLease(t *testing.T) {
	f := newFakeTraefikUpgrade(map[string]string{"berth.system": "traefik", ingressOwner: "n1"}, core.PreviousTraefikImages[0], []string{"--log.level=INFO"}, true)
	f.imagePresent = true
	srv := f.server(t)
	defer srv.Close()
	p := &ingressSetup{cli: dockerClient(t, srv.URL), cfg: Config{}, node: "n1"}
	p.lease = time.AfterFunc(time.Hour, func() {})
	defer p.lease.Stop()

	p.reconcileTraefikImage(context.Background())

	if len(f.createdImgs) != 0 {
		t.Fatalf("mutated container while promotion lease active: %v", f.ops)
	}
}

func TestSwapTraefikImageSkipsWhenContextCancelled(t *testing.T) {
	f := newFakeTraefikUpgrade(map[string]string{"berth.system": "traefik", ingressOwner: "n1"}, core.PreviousTraefikImages[0], []string{"--log.level=INFO"}, true)
	f.imagePresent = true
	srv := f.server(t)
	defer srv.Close()
	p := &ingressSetup{cli: dockerClient(t, srv.URL), cfg: Config{}, node: "n1"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := p.swapTraefikImage(ctx); err != nil {
		t.Fatalf("swapTraefikImage: %v", err)
	}
	if len(f.ops) != 0 {
		t.Fatalf("mutated container after context cancellation: %v", f.ops)
	}
}

func (f *fakeTraefikUpgrade) requireRunning(t *testing.T, id string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.container == nil || f.container["Id"] != id {
		t.Fatalf("container = %+v, want %s; ops=%v", f.container, id, f.ops)
	}
	if st, _ := f.container["State"].(map[string]any); st["Running"] != true {
		t.Fatalf("container %s is not running: %+v", id, f.container)
	}
}

// The engine accepts the start, then Traefik exits (a refused flag, a port in use).
func TestReconcileTraefikImageRollsBackWhenTraefikExits(t *testing.T) {
	shortTraefikWaits(t)
	f := newFakeTraefikUpgrade(map[string]string{"berth.system": "traefik", ingressOwner: "n1"}, core.PreviousTraefikImages[0], []string{"--log.level=INFO"}, true)
	f.imagePresent, f.exitNew = true, true
	srv := f.server(t)
	defer srv.Close()
	p := &ingressSetup{cli: dockerClient(t, srv.URL), cfg: Config{}, node: "n1"}

	swapped, retry := p.reconcileTraefikImage(context.Background())

	if !swapped || retry {
		t.Fatalf("swapped=%v retry=%v, want a rollback that is not retried", swapped, retry)
	}
	f.requireRunning(t, "rollback-id")
}

// A Traefik whose API answered before the swap must answer after it.
func TestReconcileTraefikImageRollsBackWhenAPIStaysSilent(t *testing.T) {
	shortTraefikWaits(t)
	f := newFakeTraefikUpgrade(map[string]string{"berth.system": "traefik", ingressOwner: "n1"}, core.PreviousTraefikImages[0], []string{"--log.level=INFO"}, true)
	f.imagePresent = true
	srv := f.server(t)
	defer srv.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.container == nil || f.container["Id"] == "new-id" {
			http.Error(w, "down", http.StatusServiceUnavailable)
		}
	}))
	defer api.Close()
	p := &ingressSetup{cli: dockerClient(t, srv.URL), cfg: Config{TraefikAPI: api.URL}, node: "n1"}

	p.reconcileTraefikImage(context.Background())

	f.requireRunning(t, "rollback-id")
}

// The rollback has its own time: here the swap's ran out while the engine was starting the new
// container, which also still holds the name.
func TestSwapTraefikImageRollsBackAfterTimeout(t *testing.T) {
	shortTraefikWaits(t)
	old := traefikUpgradeSwapTimeout
	traefikUpgradeSwapTimeout = 300 * time.Millisecond
	defer func() { traefikUpgradeSwapTimeout = old }()
	f := newFakeTraefikUpgrade(map[string]string{"berth.system": "traefik", ingressOwner: "n1"}, core.PreviousTraefikImages[0], []string{"--log.level=INFO"}, true)
	f.imagePresent, f.hangStartNew = true, make(chan struct{})
	srv := f.server(t)
	defer srv.Close()
	defer close(f.hangStartNew)
	p := &ingressSetup{cli: dockerClient(t, srv.URL), cfg: Config{}, node: "n1"}

	if swapped, err := p.swapTraefikImage(context.Background()); err == nil || !swapped {
		t.Fatalf("swapped=%v err=%v, want a rolled back swap", swapped, err)
	}
	f.requireRunning(t, "rollback-id")
}

func TestStartTraefikUpgradeRetriesFailedPull(t *testing.T) {
	shortTraefikWaits(t)
	f := newFakeTraefikUpgrade(map[string]string{"berth.system": "traefik", ingressOwner: "n1"}, core.PreviousTraefikImages[0], []string{"--log.level=INFO"}, true)
	f.pullErr = true
	srv := f.server(t)
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &ingressSetup{cli: dockerClient(t, srv.URL), cfg: Config{}, node: "n1"}

	p.startTraefikUpgrade(ctx)
	<-p.upgrade.done
	if p.upgrade.swapped {
		t.Fatal("swapped without an image")
	}
	f.mu.Lock()
	f.pullErr = false
	f.mu.Unlock()
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.mu.Lock()
		n := len(f.createdImgs)
		f.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the failed pull was not retried")
		}
		time.Sleep(time.Millisecond)
	}
	// Let the swap finish before the server goes away.
	p.mu.Lock()
	defer p.mu.Unlock()
	f.requireRunning(t, "new-id")
}

// Until the upgrade succeeds the node's Traefik still takes trust and tracing changes.
func TestRecreateTraefikAcceptsPreviousImage(t *testing.T) {
	prev := core.PreviousTraefikImages[0]
	for name, recreate := range map[string]func(*ingressSetup) error{
		"trust": func(p *ingressSetup) error {
			return p.recreateTraefikTrustLocked(context.Background(), []string{"10.0.0.0/8"})
		},
		"tracing": func(p *ingressSetup) error {
			return p.recreateTraefikTracingLocked(context.Background(), "http://127.0.0.1:4318")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeTraefik(map[string]string{ingressOwner: "n1"}, prev, []string{"--log.level=INFO"})
			srv := f.server(t)
			defer srv.Close()
			if err := recreate(&ingressSetup{cli: dockerClient(t, srv.URL), node: "n1"}); err != nil {
				t.Fatal(err)
			}
			if len(f.creates) != 1 || f.creates[0].Config.Image != prev {
				t.Fatalf("creates = %+v, want one on the previous image", f.creates)
			}
		})
	}
}

// Closing an unfinished promotion runs at agent start and shutdown: it must work, at once,
// without a registry. Opening is what moves the container to the pinned image.
func TestConfigureOnPreviousImage(t *testing.T) {
	prev := core.PreviousTraefikImages[0]
	for _, tc := range []struct {
		name, mode string
		public     bool
		want       []string // images created
		pull       bool
	}{
		{name: "private stays", mode: "private"},
		{name: "probe closes on its own image", mode: "probe", want: []string{prev}},
		{name: "opening upgrades", mode: "private", public: true, want: []string{core.TraefikImage}, pull: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeTraefikUpgrade(map[string]string{ingressOwner: "n1", ingressOwner + ".mode": tc.mode}, prev, nil, true)
			srv := f.server(t)
			defer srv.Close()
			cfg := Config{DataDir: t.TempDir()}
			cfg.defaults()
			p := &ingressSetup{cli: dockerClient(t, srv.URL), cfg: cfg, node: "n1"}
			if _, err := p.configure(context.Background(), tc.public, false); err != nil {
				t.Fatal(err)
			}
			if p.lease != nil {
				p.lease.Stop()
			}
			if !equalStrings(f.createdImgs, tc.want) {
				t.Fatalf("created %v, want %v", f.createdImgs, tc.want)
			}
			if got := strings.Contains(strings.Join(f.ops, " "), "image-pull"); got != tc.pull {
				t.Fatalf("pulled = %v, want %v; ops=%v", got, tc.pull, f.ops)
			}
		})
	}
}

// The panel goes on to the next ingress node when this one confirms its routes, so the
// confirmation waits for a pending swap and comes from the Traefik that is there afterwards.
func TestRouteConfirmationWaitsForTraefikUpgrade(t *testing.T) {
	for _, tc := range []struct {
		name     string
		swapped  bool
		finish   bool
		deadline time.Duration
		confirms int
	}{
		{name: "swapped", swapped: true, finish: true, deadline: time.Minute, confirms: 2},
		{name: "nothing to upgrade", finish: true, deadline: time.Minute, confirms: 1},
		{name: "slow registry", deadline: 20 * time.Millisecond, confirms: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := &traefikUpgrade{done: make(chan struct{}), deadline: time.Now().Add(tc.deadline)}
			// One request per confirmation: the service is there at the first look.
			asked := make(chan struct{}, 8)
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked <- struct{}{}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"name":"smoke@file","status":"enabled"}`))
			}))
			defer api.Close()
			dir := t.TempDir()
			d := &dispatcher{log: slog.New(slog.NewTextHandler(io.Discard, nil)),
				routes:  &traefik.Writer{Dir: filepath.Join(dir, "dynamic"), StateFile: filepath.Join(dir, "state.json"), APIURL: api.URL},
				ingress: &ingressSetup{cfg: Config{DataDir: dir}, node: "n1", upgrade: u}}
			res := make(chan *agentpb.CommandResult, 1)
			go func() {
				res <- d.execute(context.Background(), "routes", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Routes{Routes: &agentpb.ApplyRoutes{Version: "1", TraefikYaml: []byte("http: {}"), ExpectServices: []string{"smoke"}}}})
			}()
			<-asked
			if tc.finish {
				select {
				case r := <-res:
					t.Fatalf("confirmed before the upgrade was over: %+v", r)
				case <-time.After(30 * time.Millisecond):
				}
				u.swapped = tc.swapped
				close(u.done)
			}
			r := <-res
			if !r.Ok || !r.GetRoutes().GetConfirmed() {
				t.Fatalf("result %+v", r)
			}
			if got := 1 + len(asked); got != tc.confirms {
				t.Fatalf("confirmations = %d, want %d", got, tc.confirms)
			}
		})
	}
}
