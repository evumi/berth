// Package enginefake is a container engine for tests that behaves like dockerd around a stop, a
// crash and a restart of the engine itself.
package enginefake

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
)

// Container is one container of the fake.
type Container struct {
	ID, Name string
	Image    string
	Labels   map[string]string
	Restart  container.RestartPolicyMode

	Status            container.ContainerState
	ExitCode          int
	Started, Finished time.Time
	UserStopped       bool // Podman's StoppedByUser

	Starts, Stops int // through the API
}

// Engine is the fake. Its methods other than ServeHTTP are what happens on the host.
type Engine struct {
	URL string
	// BeforeSubscribe runs once, when a watcher got its answer but is not subscribed yet.
	BeforeSubscribe func()
	// AfterPing runs once, when the engine answered a ping.
	AfterPing func()

	mu         sync.Mutex
	up         *sync.Cond // serving or gone changed
	socket     bool
	gone       bool
	waiting    int
	podman     bool
	serving    bool
	containers []*Container
	streams    []*stream
	past       []past
	failStarts int
	pings      int
	settled    bool
}

// past is one event the engine still knows.
type past struct {
	c *Container
	m events.Message
}

type stream struct {
	filters map[string]map[string]bool
	msgs    chan events.Message
	end     chan struct{}
}

// New starts a fake with the given running containers.
func New(t testing.TB, containers ...Container) *Engine {
	t.Helper()
	e := &Engine{serving: true}
	e.up = sync.NewCond(&e.mu)
	for _, c := range containers {
		c.Status, c.Started = container.StateRunning, time.Now()
		e.containers = append(e.containers, &c)
	}
	srv := httptest.NewServer(e)
	e.URL = srv.URL
	t.Cleanup(func() {
		e.Kill()
		e.mu.Lock()
		e.gone = true
		e.up.Broadcast()
		e.mu.Unlock()
		srv.Close()
	})
	return e
}

// Podman makes the engine leave stop events out and record who stopped a container instead.
func (e *Engine) Podman() { e.mu.Lock(); e.podman = true; e.mu.Unlock() }

// SocketActivated makes a request to an engine that does not serve wait for the next one, as
// systemd's docker.socket does.
func (e *Engine) SocketActivated() { e.mu.Lock(); e.socket = true; e.mu.Unlock() }

// Waiting reports a request that waits for the engine to serve.
func (e *Engine) Waiting() bool { e.mu.Lock(); defer e.mu.Unlock(); return e.waiting > 0 }

// OperatorStop is `docker stop` or `podman stop`.
func (e *Engine) OperatorStop(id string) { e.mu.Lock(); defer e.mu.Unlock(); e.stopLocked(e.find(id)) }

// OperatorStart is `docker start`.
func (e *Engine) OperatorStart(id string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.startLocked(e.find(id))
}

// Exit ends a container's process.
func (e *Engine) Exit(id string, code int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.exitLocked(e.find(id), code)
}

// CloseAPI is the first step of a clean shutdown: nothing new is served, open streams stay.
func (e *Engine) CloseAPI() { e.mu.Lock(); e.serving = false; e.mu.Unlock() }

// StopContainers is the second one: every running container is stopped, with its events.
func (e *Engine) StopContainers() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, c := range e.containers {
		e.stopLocked(c)
	}
}

// Kill ends the engine at once; containers run on (or, after StopContainers, it is the end of a
// clean shutdown).
func (e *Engine) Kill() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.serving = false
	e.dropLocked()
}

// DropStreams breaks the event streams; the engine serves on.
func (e *Engine) DropStreams() { e.mu.Lock(); defer e.mu.Unlock(); e.dropLocked() }

func (e *Engine) dropLocked() {
	for _, s := range e.streams {
		close(s.end)
	}
	e.streams = nil
}

// Boot starts the engine again: containers it finds running are stopped before it serves, and
// their events are in its memory from then on.
func (e *Engine) Boot() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.past = nil
	for _, c := range e.containers {
		if c.Status == container.StateRunning {
			e.exitLocked(c, 137)
			if !e.podman {
				e.sendLocked(c, events.ActionStop)
			}
		}
	}
	e.serving = true
	e.up.Broadcast()
}

// Remove deletes a container; Add puts one in its place.
func (e *Engine) Remove(id string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.containers = slices.DeleteFunc(e.containers, func(c *Container) bool { return c.ID == id })
}

// Add creates a container that was not started, or was left exited.
func (e *Engine) Add(c Container) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if c.Status == "" {
		c.Status = container.StateCreated
	}
	e.containers = append(e.containers, &c)
}

// Restart is `systemctl restart docker`.
func (e *Engine) Restart() { e.CloseAPI(); e.StopContainers(); e.Kill(); e.Boot() }

// Crash is a SIGKILL of the engine, which systemd starts again.
func (e *Engine) Crash() { e.Kill(); e.Boot() }

// FailStarts makes the next n starts fail.
func (e *Engine) FailStarts(n int) { e.mu.Lock(); e.failStarts = n; e.mu.Unlock() }

// Get is a copy of the container.
func (e *Engine) Get(id string) Container { e.mu.Lock(); defer e.mu.Unlock(); return *e.find(id) }

// Watched reports an open event stream whose reader has also looked at the containers.
func (e *Engine) Watched() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.streams) > 0 && e.settled
}

// Unwatched reports that no event stream is open.
func (e *Engine) Unwatched() bool { e.mu.Lock(); defer e.mu.Unlock(); return len(e.streams) == 0 }

// Pings is how often a new connection asked whether the engine serves.
func (e *Engine) Pings() int { e.mu.Lock(); defer e.mu.Unlock(); return e.pings }

func (e *Engine) find(idOrName string) *Container {
	for _, c := range e.containers {
		if c.ID == idOrName || c.Name == idOrName {
			return c
		}
	}
	return nil
}

func (e *Engine) startLocked(c *Container) {
	c.Status, c.Started, c.UserStopped = container.StateRunning, time.Now(), false
	e.sendLocked(c, events.ActionStart)
}

func (e *Engine) exitLocked(c *Container, code int) {
	c.Status, c.ExitCode, c.Finished = container.StateExited, code, time.Now()
	e.sendLocked(c, events.ActionDie)
}

func (e *Engine) stopLocked(c *Container) {
	if c.Status != container.StateRunning {
		return
	}
	c.UserStopped = true
	e.exitLocked(c, 0)
	if !e.podman {
		e.sendLocked(c, events.ActionStop)
	}
}

func (e *Engine) sendLocked(c *Container, action events.Action) {
	attrs := map[string]string{"name": c.Name}
	for k, v := range c.Labels {
		attrs[k] = v
	}
	if action == events.ActionDie {
		attrs["exitCode"] = strconv.Itoa(c.ExitCode)
	}
	m := events.Message{Type: events.ContainerEventType, Action: action, TimeNano: time.Now().UnixNano(), Actor: events.Actor{ID: c.ID, Attributes: attrs}}
	m.Time = m.TimeNano / int64(time.Second)
	e.past = append(e.past, past{c, m})
	for _, s := range e.streams {
		if match(s.filters, c) {
			s.msgs <- m
		}
	}
}

// parseSince reads the "seconds.nanoseconds" of the API, in nanoseconds.
func parseSince(s string) int64 {
	sec, nano, _ := strings.Cut(s, ".")
	a, _ := strconv.ParseInt(sec, 10, 64)
	b, _ := strconv.ParseInt(nano, 10, 64)
	return a*int64(time.Second) + b
}

func match(filters map[string]map[string]bool, c *Container) bool {
	for l := range filters["label"] {
		if _, ok := c.Labels[l]; !ok {
			return false
		}
	}
	if n := filters["container"]; len(n) > 0 && !slices.ContainsFunc([]string{c.ID, c.Name}, func(s string) bool { return n[s] }) {
		return false
	}
	return true
}

func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	unlock := sync.OnceFunc(e.mu.Unlock)
	defer unlock()
	p := r.URL.Path
	if p == "/_ping" {
		e.pings++
	}
	for e.socket && !e.serving && !e.gone {
		e.waiting++
		e.up.Wait()
		e.waiting--
	}
	if !e.serving {
		http.Error(w, `{"message":"the daemon does not run"}`, http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	var filters map[string]map[string]bool
	_ = json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters)
	_, rest, _ := strings.Cut(p, "/containers/")
	id, op, _ := strings.Cut(rest, "/")
	switch {
	case p == "/_ping":
		w.Header().Set("Api-Version", "1.51")
		if f := e.AfterPing; f != nil {
			e.AfterPing = nil
			unlock()
			f()
		}
	case strings.HasSuffix(p, "/events"):
		s := &stream{filters: filters, msgs: make(chan events.Message, 1000), end: make(chan struct{})}
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		if f := e.BeforeSubscribe; f != nil {
			e.BeforeSubscribe = nil
			e.mu.Unlock()
			f()
			e.mu.Lock()
		}
		if since := parseSince(r.URL.Query().Get("since")); since > 0 {
			for _, p := range e.past {
				if p.m.TimeNano >= since && match(filters, p.c) {
					s.msgs <- p.m
				}
			}
		}
		e.streams, e.settled = append(e.streams, s), false
		unlock()
		e.stream(w, r, s)
	case rest == "json":
		e.settled = true
		out := []map[string]any{}
		for _, c := range e.containers {
			if match(filters, c) {
				out = append(out, map[string]any{"Id": c.ID, "Names": []string{"/" + c.Name}, "Labels": c.Labels, "State": c.Status})
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	case e.find(id) == nil:
		http.Error(w, `{"message":"no such container"}`, http.StatusNotFound)
	case op == "json":
		e.settled = true
		c := e.find(id)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Id": c.ID, "Name": "/" + c.Name, "OCIRuntime": "crun",
			"Config":     map[string]any{"Image": c.Image, "Labels": c.Labels},
			"HostConfig": map[string]any{"NetworkMode": "host", "RestartPolicy": map[string]any{"Name": c.Restart}},
			"State": map[string]any{"Status": c.Status, "Running": c.Status == container.StateRunning, "ExitCode": c.ExitCode,
				"StartedAt": c.Started.Format(time.RFC3339Nano), "FinishedAt": c.Finished.Format(time.RFC3339Nano), "StoppedByUser": c.UserStopped},
		})
	case op == "start":
		if e.failStarts > 0 {
			e.failStarts--
			http.Error(w, `{"message":"address already in use"}`, http.StatusInternalServerError)
			return
		}
		c := e.find(id)
		c.Starts++
		e.startLocked(c)
		w.WriteHeader(http.StatusNoContent)
	case op == "stop":
		c := e.find(id)
		c.Stops++
		e.stopLocked(c)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, `{"message":"unexpected `+r.Method+" "+p+`"}`, http.StatusInternalServerError)
	}
}

func (e *Engine) stream(w http.ResponseWriter, r *http.Request, s *stream) {
	enc := json.NewEncoder(w)
	for {
		select {
		case m := <-s.msgs:
			_ = enc.Encode(m)
			w.(http.Flusher).Flush()
		case <-s.end:
			for { // what was sent before the end arrives
				select {
				case m := <-s.msgs:
					_ = enc.Encode(m)
				default:
					return
				}
			}
		case <-r.Context().Done():
			e.mu.Lock()
			e.streams = slices.DeleteFunc(e.streams, func(x *stream) bool { return x == s })
			e.mu.Unlock()
			return
		}
	}
}
