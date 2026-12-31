package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agent/stops"
	"github.com/evumi/berth/internal/agent/stops/enginefake"
	"github.com/evumi/berth/internal/core"
)

// fakeIngressEngine is an engine with at most one container, berth-traefik.
type fakeIngressEngine struct {
	mu        sync.Mutex
	down      bool // every request fails, like a daemon that is not back yet
	container map[string]any
	failStart int // the next starts fail
	inspects  int
	starts    int
	other     []string // any other request: recovery only inspects and starts
}

func (f *fakeIngressEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case f.down:
		http.Error(w, `{"message":"daemon is not running"}`, http.StatusServiceUnavailable)
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/"+ingressContainer+"/json"):
		f.inspects++
		if f.container == nil {
			http.Error(w, `{"message":"no such container"}`, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(f.container)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/c1/start"):
		if f.failStart > 0 {
			f.failStart--
			http.Error(w, `{"message":"address already in use"}`, http.StatusInternalServerError)
			return
		}
		f.starts++
		f.container["State"] = map[string]any{"Status": "running", "Running": true}
		w.WriteHeader(http.StatusNoContent)
	default:
		f.other = append(f.other, r.Method+" "+r.URL.Path)
		http.Error(w, `{"message":"unexpected"}`, http.StatusInternalServerError)
	}
}

func (f *fakeIngressEngine) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *fakeIngressEngine) counts() (inspects, starts int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.inspects, f.starts
}

func traefikContainer(labels map[string]string, restart string, state map[string]any) map[string]any {
	return map[string]any{
		"Id":         "c1",
		"Config":     map[string]any{"Image": core.TraefikImage, "Labels": labels},
		"HostConfig": map[string]any{"NetworkMode": "host", "RestartPolicy": map[string]any{"Name": restart}},
		"State":      state,
	}
}

func recoverySetup(t *testing.T, f *fakeIngressEngine) *ingressSetup {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ingress-enabled"), []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &ingressSetup{
		cli: dockerClient(t, srv.URL), node: "n1", ingressNode: true,
		cfg: Config{DataDir: dir, Logger: slog.New(slog.DiscardHandler)},
	}
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting: %s", what)
		}
	}
}

func shortIngressRetry(t *testing.T) {
	t.Helper()
	first, most, wfirst, wmost := ingressStartRetry, ingressStartRetryMax, ingressWatchRetry, ingressWatchRetryMax
	ingressStartRetry, ingressStartRetryMax = time.Millisecond, 5*time.Millisecond
	ingressWatchRetry, ingressWatchRetryMax = time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() {
		ingressStartRetry, ingressStartRetryMax, ingressWatchRetry, ingressWatchRetryMax = first, most, wfirst, wmost
	})
}

func TestStartStoppedTraefik(t *testing.T) {
	promoted := map[string]string{"berth.system": "traefik", ingressOwner: "n1", ingressOwner + ".mode": "public"}
	installed := map[string]string{"berth.system": "traefik", installConfigLabel: "abc"}
	enrolled := map[string]string{"berth.system": "traefik"}
	exited := map[string]any{"Status": "exited", "ExitCode": 0}
	tests := []struct {
		name      string
		container map[string]any // nil: there is none
		setup     func(*ingressSetup)
		engine    func(*fakeIngressEngine)
		start     bool
		retry     bool
	}{
		{name: "promoted node", container: traefikContainer(promoted, "unless-stopped", exited), start: true},
		{name: "control node of install.sh", container: traefikContainer(installed, "unless-stopped", exited), start: true},
		{name: "enrolled ingress node", container: traefikContainer(enrolled, "unless-stopped", exited), start: true},
		{name: "restart policy always", container: traefikContainer(enrolled, "always", exited), start: true},
		{name: "created but never started", container: traefikContainer(promoted, "unless-stopped", map[string]any{"Status": "created"}), start: true},

		{name: "running", container: traefikContainer(promoted, "unless-stopped", map[string]any{"Status": "running", "Running": true})},
		{name: "restarting", container: traefikContainer(promoted, "unless-stopped", map[string]any{"Status": "restarting", "Restarting": true})},
		{name: "paused", container: traefikContainer(promoted, "unless-stopped", map[string]any{"Status": "paused", "Running": true, "Paused": true})},
		{name: "being removed", container: traefikContainer(promoted, "unless-stopped", map[string]any{"Status": "removing"})},
		{name: "removed by an undone promotion"},
		{name: "promotion undone, container left", container: traefikContainer(promoted, "unless-stopped", exited),
			setup: func(p *ingressSetup) { _ = os.Remove(filepath.Join(p.cfg.DataDir, "ingress-enabled")) }},
		{name: "expired probe", container: traefikContainer(map[string]string{"berth.system": "traefik", ingressOwner: "n1", ingressOwner + ".mode": "probe"}, "no", exited)},
		{name: "kept down by the operator", container: traefikContainer(promoted, "no", exited)},
		{name: "another node's", container: traefikContainer(map[string]string{"berth.system": "traefik", ingressOwner: "n2"}, "unless-stopped", exited)},
		{name: "not Berth's", container: traefikContainer(nil, "unless-stopped", exited)},
		{name: "not an ingress node", container: traefikContainer(enrolled, "unless-stopped", exited),
			setup: func(p *ingressSetup) { p.ingressNode = false }},
		{name: "probe in progress", container: traefikContainer(promoted, "unless-stopped", exited),
			setup: func(p *ingressSetup) { p.lease = time.NewTimer(time.Hour) }},
		{name: "agent shutting down", container: traefikContainer(promoted, "unless-stopped", exited),
			setup: func(p *ingressSetup) { p.closed = true }},

		{name: "engine not back yet", container: traefikContainer(promoted, "unless-stopped", exited),
			engine: func(f *fakeIngressEngine) { f.down = true }, retry: true},
		{name: "start fails", container: traefikContainer(promoted, "unless-stopped", exited),
			engine: func(f *fakeIngressEngine) { f.failStart = 1 }, retry: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeIngressEngine{container: tc.container}
			p := recoverySetup(t, f)
			if tc.setup != nil {
				tc.setup(p)
			}
			if tc.engine != nil {
				tc.engine(f)
			}
			if retry := p.startStoppedTraefik(context.Background()); retry != tc.retry {
				t.Errorf("retry = %v, want %v", retry, tc.retry)
			}
			if _, starts := f.counts(); (starts == 1) != tc.start || starts > 1 {
				t.Errorf("starts = %d, want started %v", starts, tc.start)
			}
			if len(f.other) != 0 {
				t.Errorf("unexpected requests: %v", f.other)
			}
		})
	}
}

// watchedIngress runs the recovery of an ingress node's Traefik against e, as the agent does.
type watchedIngress struct {
	*ingressSetup
	stop func()
}

func watchIngress(t *testing.T, e *enginefake.Engine, dir string) *watchedIngress {
	t.Helper()
	log := slog.New(slog.DiscardHandler)
	cli, err := client.New(client.WithHost(e.URL), client.WithAPIVersion("1.51"))
	if err != nil {
		t.Fatal(err)
	}
	p := &ingressSetup{
		cli: cli, node: "n1", ingressNode: true, cfg: Config{DataDir: dir, Logger: log},
		stops: stops.Open(filepath.Join(dir, ingressStopsFile), log),
		engineProbe: func(ctx context.Context) error {
			c, err := client.New(client.WithHost(e.URL))
			if err != nil {
				return err
			}
			defer c.Close()
			_, err = c.Ping(ctx, client.PingOptions{})
			return err
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.startRecovery(ctx)
	w := &watchedIngress{p, sync.OnceFunc(func() {
		cancel()
		waitUntil(t, "the watch to end", e.Unwatched)
		cli.Close()
	})}
	t.Cleanup(w.stop)
	waitUntil(t, "the agent to watch Traefik", e.Watched)
	return w
}

func runningTraefik() enginefake.Container {
	return enginefake.Container{ID: "c1", Name: ingressContainer, Image: core.TraefikImage,
		Labels: map[string]string{"berth.system": "traefik"}, Restart: container.RestartPolicyUnlessStopped}
}

func TestIngressRecoveryAcrossEngineRestarts(t *testing.T) {
	up := func(t *testing.T, e *enginefake.Engine, starts int) {
		t.Helper()
		waitUntil(t, "Traefik to run", func() bool {
			c := e.Get("c1")
			return c.Status == container.StateRunning && c.Starts == starts
		})
		waitUntil(t, "the agent to watch Traefik", e.Watched)
	}
	down := func(t *testing.T, e *enginefake.Engine) {
		t.Helper()
		waitUntil(t, "the agent to watch Traefik", e.Watched)
		time.Sleep(30 * time.Millisecond)
		if c := e.Get("c1"); c.Status == container.StateRunning {
			t.Fatalf("an operator's stop was undone after %d starts", c.Starts)
		}
	}
	stopped := func(t *testing.T, e *enginefake.Engine, p *watchedIngress) {
		t.Helper()
		e.OperatorStop("c1")
		waitUntil(t, "the stop to be recorded", func() bool { return p.stops.Marked("c1") })
	}
	tests := []struct {
		name string
		run  func(t *testing.T, e *enginefake.Engine, p *watchedIngress, dir string)
	}{
		{"clean restart", func(t *testing.T, e *enginefake.Engine, _ *watchedIngress, _ string) {
			e.Restart()
			up(t, e, 1)
			e.Restart()
			up(t, e, 2)
		}},
		{"killed", func(t *testing.T, e *enginefake.Engine, _ *watchedIngress, _ string) {
			e.Crash()
			up(t, e, 1)
		}},
		{"killed, connected again before it serves", func(t *testing.T, e *enginefake.Engine, _ *watchedIngress, _ string) {
			e.SocketActivated()
			e.Kill()
			waitUntil(t, "the agent to connect", e.Waiting)
			e.Boot()
			up(t, e, 1)
		}},
		{"route pushes go on while the engine does not answer", func(t *testing.T, e *enginefake.Engine, p *watchedIngress, _ string) {
			e.SocketActivated()
			e.Kill()
			waitUntil(t, "the agent to connect", e.Waiting)
			if !p.mu.TryLock() {
				t.Fatal("the ingress is locked while the engine does not answer")
			}
			p.mu.Unlock()
			e.Boot()
			up(t, e, 1)
		}},
		{"restarted between the ping and the stream", func(t *testing.T, e *enginefake.Engine, _ *watchedIngress, _ string) {
			e.SocketActivated()
			e.AfterPing = func() { e.CloseAPI(); e.StopContainers(); e.Kill() }
			e.DropStreams()
			waitUntil(t, "the request for events to wait", e.Waiting)
			time.Sleep(1100 * time.Millisecond) // stops.subscribeMax
			e.Boot()
			up(t, e, 1)
		}},
		{"other containers take long to stop", func(t *testing.T, e *enginefake.Engine, p *watchedIngress, _ string) {
			e.CloseAPI()
			e.StopContainers()
			n := e.Pings()
			waitUntil(t, "several probes", func() bool { return e.Pings() >= n+2 })
			if p.stops.Marked("c1") {
				t.Fatal("the engine's stop was recorded as an operator's")
			}
			e.Kill()
			e.Boot()
			up(t, e, 1)
		}},
		{"first start fails", func(t *testing.T, e *enginefake.Engine, _ *watchedIngress, _ string) {
			e.FailStarts(2)
			e.Crash()
			up(t, e, 1)
		}},
		{"operator's stop", func(t *testing.T, e *enginefake.Engine, p *watchedIngress, dir string) {
			stopped(t, e, p)
			down(t, e)
			e.Restart()
			down(t, e)
			e.Crash()
			down(t, e)
			p.stop() // the agent restarts, then the engine once more
			p = watchIngress(t, e, dir)
			down(t, e)
			e.Crash()
			down(t, e)
			// Started again, it is looked after again.
			e.OperatorStart("c1")
			waitUntil(t, "the record to go", func() bool { return !p.stops.Marked("c1") })
			e.Crash()
			up(t, e, 1)
		}},
		{"operator's stop, started again while the agent was away", func(t *testing.T, e *enginefake.Engine, p *watchedIngress, dir string) {
			stopped(t, e, p)
			p.stop()
			e.OperatorStart("c1")
			p = watchIngress(t, e, dir)
			waitUntil(t, "the record to go", func() bool { return !p.stops.Marked("c1") })
			e.Crash()
			up(t, e, 1)
		}},
		{"operator's stop, then another container", func(t *testing.T, e *enginefake.Engine, p *watchedIngress, _ string) {
			stopped(t, e, p)
			e.Remove("c1")
			next := runningTraefik()
			next.ID, next.Status = "c2", container.StateExited
			e.Add(next)
			e.Crash()
			waitUntil(t, "the replacement to run", func() bool { return e.Get("c2").Starts == 1 })
			if p.stops.Marked("c1") {
				t.Error("the removed container is still recorded")
			}
		}},
		{"stopped while the agent was away: nobody saw who did it", func(t *testing.T, e *enginefake.Engine, p *watchedIngress, dir string) {
			p.stop()
			e.OperatorStop("c1")
			watchIngress(t, e, dir)
			up(t, e, 1)
		}},
		{"operator's stop while the watch begins", func(t *testing.T, e *enginefake.Engine, p *watchedIngress, dir string) {
			p.stop()
			e.BeforeSubscribe = func() { e.OperatorStop("c1") }
			p = watchIngress(t, e, dir)
			waitUntil(t, "the stop to be recorded", func() bool { return p.stops.Marked("c1") })
			down(t, e)
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			shortIngressRetry(t)
			e := enginefake.New(t, runningTraefik())
			dir := t.TempDir()
			tc.run(t, e, watchIngress(t, e, dir), dir)
		})
	}
}

// Podman records a user's stop itself, also one the agent did not see.
func TestIngressRecoveryOnPodman(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stop  func(e *enginefake.Engine)
		start bool
	}{
		{"podman stop", func(e *enginefake.Engine) { e.OperatorStop("c1") }, false},
		{"exited in a reboot", func(e *enginefake.Engine) { e.Exit("c1", 143) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := enginefake.New(t, runningTraefik())
			e.Podman()
			tc.stop(e)
			dir, err := os.MkdirTemp("", "bp") // short: a unix socket path is limited
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.RemoveAll(dir) })
			ln, err := net.Listen("unix", filepath.Join(dir, "p.sock"))
			if err != nil {
				t.Fatal(err)
			}
			srv := &http.Server{Handler: e}
			go func() { _ = srv.Serve(ln) }()
			t.Cleanup(func() { srv.Close() })
			p := &ingressSetup{cli: dockerClient(t, e.URL), node: "n1", ingressNode: true,
				cfg: Config{DataDir: t.TempDir(), Engine: engine.Config{Kind: engine.Podman, Socket: ln.Addr().String()}}}
			if p.startStoppedTraefik(t.Context()) {
				t.Error("wants to try again")
			}
			if got := e.Get("c1").Starts == 1; got != tc.start {
				t.Errorf("started = %v", got)
			}
		})
	}
}

func TestIngressRecoveryWithoutIngress(t *testing.T) {
	for name, p := range map[string]*ingressSetup{"nil": nil, "no engine client": {}} {
		t.Run(name, func(*testing.T) { p.startRecovery(context.Background()) })
	}
}

// A change of Traefik's arguments replaces the container. An operator's stop carries over to the
// new one, which stays down until it is started.
func TestRecreatedTraefikKeepsAnOperatorsStop(t *testing.T) {
	for _, held := range []bool{true, false} {
		t.Run(fmt.Sprintf("held=%v", held), func(t *testing.T) {
			f := newFakeTraefik(map[string]string{ingressOwner: "n1"}, core.TraefikImage, []string{"--log.level=INFO"})
			f.container["State"] = map[string]any{"Status": "exited", "StartedAt": "2026-12-31T10:00:00Z", "FinishedAt": "2026-12-31T11:00:00Z"}
			srv := f.server(t)
			defer srv.Close()
			dir := t.TempDir()
			l := stops.Open(filepath.Join(dir, ingressStopsFile), nil)
			if held {
				l.Stopped("existing", time.Date(2026, 12, 31, 11, 0, 0, 0, time.UTC))
			}
			p := &ingressSetup{cli: dockerClient(t, srv.URL), cfg: Config{DataDir: dir}, node: "n1", stops: l}
			if err := p.recreateTraefikTrustLocked(t.Context(), []string{"10.0.0.0/8"}); err != nil {
				t.Fatal(err)
			}
			if len(f.creates) != 1 || (f.starts == 0) != held {
				t.Errorf("creates=%d starts=%d", len(f.creates), f.starts)
			}
			if got := stops.Open(filepath.Join(dir, ingressStopsFile), nil).Marked("recreated"); got != held {
				t.Errorf("replacement recorded as stopped = %v", got)
			}
		})
	}
}

// A stopped Traefik on an earlier image is started, then upgraded, in one agent start.
func TestStoppedTraefikIsStartedThenUpgraded(t *testing.T) {
	shortTraefikWaits(t)
	f := newFakeTraefikUpgrade(map[string]string{"berth.system": "traefik"}, core.PreviousTraefikImages[0], []string{"--log.level=INFO"}, false)
	srv := f.server(t)
	defer srv.Close()
	p := &ingressSetup{cli: dockerClient(t, srv.URL), cfg: Config{}, node: "n1", ingressNode: true}
	p.startTraefikUpgrade(context.Background())
	<-p.upgrade.done
	if !p.upgrade.swapped {
		t.Fatalf("not upgraded: ops=%v", f.ops)
	}
	f.requireRunning(t, "new-id")
}
