package docker

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agent/stops"
	"github.com/evumi/berth/internal/agent/stops/enginefake"
	"github.com/evumi/berth/internal/agentpb"
)

// eventsAgent is the part of the agent that follows engine events and connects again.
type eventsAgent struct {
	*Runtime
	mu   sync.Mutex
	got  []string
	stop func()
}

func startEvents(t *testing.T, e *enginefake.Engine, ledger string, podman bool) *eventsAgent {
	t.Helper()
	cli, err := client.New(client.WithHost(e.URL), client.WithAPIVersion("1.51"))
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	a := &eventsAgent{Runtime: &Runtime{cli: cli, engine: engine.Config{Kind: engine.Docker}, log: log, stops: stops.Open(ledger, log),
		engineProbe: func(ctx context.Context) error {
			p, err := client.New(client.WithHost(e.URL))
			if err != nil {
				return err
			}
			defer p.Close()
			_, err = p.Ping(ctx, client.PingOptions{})
			return err
		}}}
	if podman {
		e.Podman()
		a.engine.Kind, a.engineProbe, a.libpod = engine.Podman, nil, engine.NewLibpod(unixProxy(t, e.URL))
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			_ = a.Events(ctx, func(ev *agentpb.ContainerEvent) {
				s := fmt.Sprintf("%s %s", ev.GetAction(), ev.GetInstanceId())
				if ev.GetAction() == "die" && ev.GetExitCode() != 0 {
					s += fmt.Sprintf(" %d", ev.GetExitCode())
				}
				if ev.GetMissed() {
					s += " missed"
				}
				a.mu.Lock()
				a.got = append(a.got, s)
				a.mu.Unlock()
			})
			time.Sleep(time.Millisecond)
		}
	}()
	a.stop = sync.OnceFunc(func() { cancel(); <-done; cli.Close() })
	t.Cleanup(a.stop)
	watching(t, e)
	return a
}

// unixProxy serves the fake on a unix socket, the only place libpod is reached at.
func unixProxy(t *testing.T, target string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "bp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	u, _ := url.Parse(target)
	srv := httptest.NewUnstartedServer(httputil.NewSingleHostReverseProxy(u))
	sock := filepath.Join(dir, "p.sock")
	srv.Listener.Close()
	if srv.Listener, err = net.Listen("unix", sock); err != nil {
		t.Fatal(err)
	}
	srv.Start()
	t.Cleanup(srv.Close)
	return "unix://" + sock
}

func watching(t *testing.T, e *enginefake.Engine) {
	t.Helper()
	within(t, "the agent to follow events", func() bool { return e.Watched() })
}

func within(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting: %s", what)
		}
	}
}

// expect waits for exactly these events since the last call.
func (a *eventsAgent) expect(t *testing.T, want ...string) {
	t.Helper()
	read := func() []string { a.mu.Lock(); defer a.mu.Unlock(); return slices.Clone(a.got) }
	for deadline := time.Now().Add(5 * time.Second); len(read()) < len(want) && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond) // nothing more
	if got := read(); !slices.Equal(got, want) {
		t.Fatalf("events %q, want %q", got, want)
	}
	a.mu.Lock()
	a.got = nil
	a.mu.Unlock()
}

// restartWhileSubscribing breaks the stream and restarts the engine, with docker.socket holding
// its connections, right after it answered the next ping.
func restartWhileSubscribing(t *testing.T, e *enginefake.Engine, check func()) {
	t.Helper()
	e.SocketActivated()
	e.AfterPing = func() { e.CloseAPI(); e.StopContainers(); e.Kill() }
	e.DropStreams()
	within(t, "the request for events to wait", e.Waiting)
	time.Sleep(1100 * time.Millisecond) // stops.subscribeMax
	e.Boot()
	check()
}

func instance(id string) enginefake.Container {
	return enginefake.Container{ID: "c-" + id, Name: "berth-" + id, Labels: map[string]string{LabelInstance: id}, Restart: "on-failure"}
}

func TestEventsAroundAnEngineRestart(t *testing.T) {
	recovered := func(t *testing.T, a *eventsAgent, id, outcome string) {
		t.Helper()
		res, err := a.RecoverContainer(t.Context(), &agentpb.RecoverContainer{InstanceId: id, ContainerId: "c-" + id})
		if err != nil || res.GetOutcome() != outcome {
			t.Errorf("recover %s: %v %v, want %s", id, res, err, outcome)
		}
	}
	tests := []struct {
		name   string
		podman bool
		run    func(t *testing.T, e *enginefake.Engine, a *eventsAgent)
	}{
		{name: "clean restart", run: func(t *testing.T, e *enginefake.Engine, a *eventsAgent) {
			e.Restart()
			a.expect(t, "die web missed", "die job missed")
			recovered(t, a, "web", RecoverStarted)
		}},
		{name: "clean stop with a long stop grace, started later", run: func(t *testing.T, e *enginefake.Engine, a *eventsAgent) {
			e.CloseAPI()
			e.StopContainers()
			pings := e.Pings()
			within(t, "several probes", func() bool { return e.Pings() >= pings+2 })
			a.expect(t) // neither an exit nor an operator's stop
			e.Kill()
			e.Boot()
			a.expect(t, "die web missed", "die job missed")
		}},
		{name: "SIGKILL", run: func(t *testing.T, e *enginefake.Engine, a *eventsAgent) {
			e.Crash()
			a.expect(t, "die web 137 missed", "die job 137 missed")
			recovered(t, a, "job", RecoverStarted)
		}},
		{name: "SIGKILL, connected again before it serves", run: func(t *testing.T, e *enginefake.Engine, a *eventsAgent) {
			e.SocketActivated()
			e.Kill()
			within(t, "the agent to connect", e.Waiting)
			e.Boot()
			a.expect(t, "die web 137 missed", "die job 137 missed")
			recovered(t, a, "web", RecoverStarted)
		}},
		{name: "stopped by an operator", run: func(t *testing.T, e *enginefake.Engine, a *eventsAgent) {
			e.OperatorStop("c-web")
			a.expect(t, "die web", "stop web")
			recovered(t, a, "web", RecoverStoppedOutside)
			e.Restart()
			a.expect(t, "die job missed")
			e.Crash()
			a.expect(t, "die job missed") // its first exit; nothing started it
			recovered(t, a, "web", RecoverStoppedOutside)
			e.OperatorStart("c-web")
			a.expect(t, "start web")
			e.Crash()
			a.expect(t, "die web 137 missed", "die job missed")
		}},
		{name: "exited before, and told", run: func(t *testing.T, e *enginefake.Engine, a *eventsAgent) {
			e.Exit("c-web", 1)
			a.expect(t, "die web 1")
			e.Restart()
			a.expect(t, "die job missed") // the panel has web in hand
		}},
		{name: "stopped by Berth to close a port", run: func(t *testing.T, e *enginefake.Engine, a *eventsAgent) {
			if err := a.StopContainer(t.Context(), &agentpb.StopContainer{ContainerId: "c-web", KeepStopped: true}); err != nil {
				t.Fatal(err)
			}
			a.expect(t, "die web", "stop web")
			recovered(t, a, "web", RecoverStoppedOutside)
			e.Restart()
			a.expect(t, "die job missed")
			list, err := a.ListManaged(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range list {
				if got := c.GetStoppedOutside(); got != (c.GetInstanceId() == "web") {
					t.Errorf("%s stopped outside = %v", c.GetInstanceId(), got)
				}
			}
		}},
		{name: "restarted between the ping and the stream", run: func(t *testing.T, e *enginefake.Engine, a *eventsAgent) {
			restartWhileSubscribing(t, e, func() { a.expect(t, "die web missed", "die job missed") })
		}},
		{name: "stopped by Berth", run: func(t *testing.T, e *enginefake.Engine, a *eventsAgent) {
			if err := a.StopContainer(t.Context(), &agentpb.StopContainer{ContainerId: "c-web"}); err != nil {
				t.Fatal(err)
			}
			a.expect(t, "die web", "stop web")
			recovered(t, a, "web", RecoverStarted)
		}},
		{name: "Podman: stopped by an operator", podman: true, run: func(t *testing.T, e *enginefake.Engine, a *eventsAgent) {
			e.OperatorStop("c-web")
			a.expect(t, "die web", "stop web")
			recovered(t, a, "web", RecoverStoppedOutside)
		}},
		{name: "Podman: stopped by an operator while its API was away", podman: true, run: func(t *testing.T, e *enginefake.Engine, a *eventsAgent) {
			e.Kill()
			e.OperatorStop("c-web")
			e.Exit("c-job", 2)
			e.Boot()
			a.expect(t, "stop web missed", "die job 2 missed")
			recovered(t, a, "web", RecoverStoppedOutside)
			recovered(t, a, "job", RecoverStarted)
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := enginefake.New(t, instance("web"), instance("job"))
			a := startEvents(t, e, filepath.Join(t.TempDir(), "stopped.json"), tc.podman)
			tc.run(t, e, a)
		})
	}
}

// Hello says which containers an operator stopped, also after an agent restart, until something
// starts them.
func TestListManagedTellsOperatorStops(t *testing.T) {
	e := enginefake.New(t, instance("web"), instance("job"))
	ledger := filepath.Join(t.TempDir(), "stopped.json")
	a := startEvents(t, e, ledger, false)
	held := func(a *eventsAgent, want ...string) {
		t.Helper()
		list, err := a.ListManaged(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, c := range list {
			if c.GetStoppedOutside() {
				got = append(got, c.GetInstanceId())
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("stopped outside: %q, want %q", got, want)
		}
	}
	e.OperatorStop("c-web")
	a.expect(t, "die web", "stop web")
	e.Exit("c-job", 0)
	a.expect(t, "die job")
	held(a, "web")

	a.stop()
	within(t, "the stream to end", e.Unwatched)
	a = startEvents(t, e, ledger, false)
	a.expect(t, "die job missed")
	held(a, "web")

	// Started, and gone again, while the agent was away: that was no operator's stop.
	a.stop()
	within(t, "the stream to end", e.Unwatched)
	e.OperatorStart("c-web")
	e.Exit("c-web", 1)
	a = startEvents(t, e, ledger, false)
	a.expect(t, "die web 1 missed", "die job missed")
	held(a)
}

// dockerd answers the request for events before it subscribes. A stop in between is neither lost
// nor taken for an exit that nobody saw.
func TestEventsStopWhileSubscribing(t *testing.T) {
	e := enginefake.New(t, instance("web"))
	e.BeforeSubscribe = func() { e.OperatorStop("c-web") }
	a := startEvents(t, e, "", false)
	a.expect(t, "die web", "stop web")
}

func TestEventsReportsAnUnreachableEngine(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	cli, err := client.New(client.WithHost(srv.URL), client.WithAPIVersion("1.51"))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	if err := (&Runtime{cli: cli}).Events(t.Context(), func(*agentpb.ContainerEvent) {}); err == nil {
		t.Error("no error")
	}
}
