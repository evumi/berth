package stops

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/engine"
)

func shortProbes(t *testing.T) {
	t.Helper()
	timeout, first, most := probeTimeout, probeRetry, probeRetryMax
	probeTimeout, probeRetry, probeRetryMax = 200*time.Millisecond, time.Millisecond, 2*time.Millisecond
	t.Cleanup(func() { probeTimeout, probeRetry, probeRetryMax = timeout, first, most })
}

// fakeStream is an engine whose event stream and willingness to answer the test drives.
type fakeStream struct {
	msgs chan events.Message
	errs chan error

	mu      sync.Mutex
	serving bool
	probes  int
	got     []string
}

func newFakeStream(serving bool) *fakeStream {
	return &fakeStream{msgs: make(chan events.Message), errs: make(chan error, 1), serving: serving}
}

func (f *fakeStream) probe(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.probes++
	if !f.serving {
		return errors.New("connection refused")
	}
	return nil
}

func (f *fakeStream) serve(on bool) {
	f.mu.Lock()
	f.serving = on
	f.mu.Unlock()
}

func (f *fakeStream) emit(m events.Message) {
	f.mu.Lock()
	f.got = append(f.got, string(m.Action)+" "+m.Actor.ID)
	f.mu.Unlock()
}

func (f *fakeStream) emitted() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.got)
}

func (f *fakeStream) send(action events.Action, id string) {
	f.msgs <- events.Message{Action: action, Actor: events.Actor{ID: id}}
}

func (f *fakeStream) probed(t *testing.T, n int) {
	t.Helper()
	eventually(t, "probes", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.probes >= n })
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting: %s", what)
		}
	}
}

func TestForward(t *testing.T) {
	die, stop, start := events.ActionDie, events.ActionStop, events.ActionStart
	gone := errors.New("unexpected EOF")
	tests := []struct {
		name    string
		serving bool
		noProbe bool
		run     func(t *testing.T, f *fakeStream)
		want    []string
	}{
		{name: "operator's stop", serving: true, run: func(t *testing.T, f *fakeStream) {
			f.send(die, "a")
			f.send(stop, "a")
			eventually(t, "both", func() bool { return len(f.emitted()) == 2 })
			f.errs <- gone
		}, want: []string{"die a", "stop a"}},
		{name: "engine shuts down, one stop grace after the other", run: func(t *testing.T, f *fakeStream) {
			f.send(die, "a")
			f.send(stop, "a")
			f.probed(t, 5) // however long it takes
			f.send(die, "b")
			f.send(stop, "b")
			f.probed(t, 10)
			f.errs <- gone
		}},
		{name: "operator's stop just before the engine shuts down", serving: true, run: func(t *testing.T, f *fakeStream) {
			f.send(stop, "a")
			eventually(t, "the operator's", func() bool { return len(f.emitted()) == 1 })
			f.serve(false)
			f.send(die, "b")
			f.send(stop, "b")
			f.probed(t, 5)
			f.errs <- gone
		}, want: []string{"stop a"}},
		{name: "busy engine answers late", run: func(t *testing.T, f *fakeStream) {
			f.send(die, "a")
			f.send(stop, "a")
			f.probed(t, 3)
			if got := f.emitted(); len(got) != 0 {
				t.Errorf("emitted %v before the engine answered", got)
			}
			f.serve(true)
			eventually(t, "both", func() bool { return len(f.emitted()) == 2 })
			f.errs <- gone
		}, want: []string{"die a", "stop a"}},
		{name: "a start waits behind the exit before it", run: func(t *testing.T, f *fakeStream) {
			f.send(start, "z") // nothing held: at once
			f.send(die, "a")
			f.send(start, "a")
			f.probed(t, 3)
			f.serve(true)
			eventually(t, "all", func() bool { return len(f.emitted()) == 3 })
			f.errs <- gone
		}, want: []string{"start z", "die a", "start a"}},
		{name: "Podman holds nothing back", noProbe: true, run: func(t *testing.T, f *fakeStream) {
			f.send(die, "a")
			f.errs <- gone
		}, want: []string{"die a"}},
		{name: "engine killed", serving: true, run: func(_ *testing.T, f *fakeStream) { f.errs <- gone }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			shortProbes(t)
			f := newFakeStream(tc.serving)
			var probe Probe
			if !tc.noProbe {
				probe = f.probe
			}
			done := make(chan error, 1)
			go func() {
				done <- Forward(t.Context(), client.EventsResult{Messages: f.msgs, Err: f.errs}, probe, f.emit)
			}()
			tc.run(t, f)
			if err := <-done; !errors.Is(err, gone) {
				t.Errorf("err = %v", err)
			}
			if got := f.emitted(); !slices.Equal(got, tc.want) {
				t.Errorf("emitted %q, want %q", got, tc.want)
			}
		})
	}
}

// With socket activation, a connection made while Docker shuts down is answered by the next
// daemon. The stream of the old one has ended by then, which decides.
func TestForwardAnswerOfTheNextDaemon(t *testing.T) {
	shortProbes(t)
	f := newFakeStream(true)
	probing, answer := make(chan struct{}), make(chan struct{})
	probe := func(context.Context) error { close(probing); <-answer; return nil }
	done := make(chan error, 1)
	emit := func(m events.Message) { f.emit(m) }
	go func() {
		done <- Forward(t.Context(), client.EventsResult{Messages: f.msgs, Err: f.errs}, probe, emit)
	}()
	f.send(events.ActionStop, "a")
	<-probing
	f.errs <- io.ErrUnexpectedEOF
	close(answer)
	if err := <-done; !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("err = %v", err)
	}
	if got := f.emitted(); len(got) != 0 {
		t.Errorf("emitted %v", got)
	}
}

// The agent was busy while Docker restarted: the next daemon answers while events of the old one,
// and the end of its stream, are still to be read. Taking them for an operator's would leave the
// container stopped.
func TestForwardReadsBehindTheNextDaemon(t *testing.T) {
	shortProbes(t)
	before := settleTime
	settleTime = 5 * time.Second // the end of the stream comes first, however slow the machine is
	t.Cleanup(func() { settleTime = before })
	for range 20 {
		f := newFakeStream(true)
		done := make(chan error, 1)
		go func() {
			done <- Forward(t.Context(), client.EventsResult{Messages: f.msgs, Err: f.errs}, f.probe, f.emit)
		}()
		for _, id := range []string{"a", "b", "c"} {
			f.send(events.ActionDie, id)
			time.Sleep(time.Millisecond)
			f.send(events.ActionStop, id)
		}
		time.Sleep(time.Millisecond)
		f.errs <- io.ErrUnexpectedEOF
		if err := <-done; !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("err = %v", err)
		}
		if got := f.emitted(); len(got) != 0 {
			t.Fatalf("emitted %v", got)
		}
	}
}

// Events that never pause do not hold back an exit forever.
func TestForwardOnABusyStream(t *testing.T) {
	shortProbes(t)
	before := settleMax
	settleMax = 100 * time.Millisecond
	t.Cleanup(func() { settleMax = before })
	f := newFakeStream(true)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Forward(ctx, client.EventsResult{Messages: f.msgs, Err: f.errs}, f.probe, f.emit)
	}()
	f.send(events.ActionDie, "a")
	eventually(t, "the exit", func() bool { f.send(events.ActionStart, "z"); return slices.Contains(f.emitted(), "die a") })
	cancel()
	<-done
}

// However the messages fall around the end of the wait, forwarding goes on.
func TestForwardNeverStalls(t *testing.T) {
	shortProbes(t)
	quietBefore, maxBefore := settleTime, settleMax
	settleTime, settleMax = 2*time.Microsecond, 20*time.Microsecond
	t.Cleanup(func() { settleTime, settleMax = quietBefore, maxBefore })
	f := newFakeStream(true)
	var emitted, sent atomic.Int64
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Forward(ctx, client.EventsResult{Messages: f.msgs, Err: f.errs}, f.probe, func(events.Message) { emitted.Add(1) })
	}()
	for end := time.Now().Add(300 * time.Millisecond); time.Now().Before(end); sent.Add(1) {
		f.send(events.ActionDie, "a")
	}
	eventually(t, "everything that was sent", func() bool { return emitted.Load() == sent.Load() })
	cancel()
	<-done
}

func TestForwardEndsWithItsContext(t *testing.T) {
	shortProbes(t)
	f := newFakeStream(false)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Forward(ctx, client.EventsResult{Messages: f.msgs, Err: f.errs}, f.probe, f.emit)
	}()
	f.send(events.ActionStop, "a")
	cancel()
	if err := <-done; err != nil {
		t.Errorf("err = %v", err)
	}
	if got := f.emitted(); len(got) != 0 {
		t.Errorf("emitted %v", got)
	}
}

// The probe must see what dockerd does first when it shuts down: http.Server.Shutdown closes the
// listeners while the event stream stays open.
func TestEngineProbeSeesClosedListeners(t *testing.T) {
	dir, err := os.MkdirTemp("", "bs") // short: a unix socket path is limited
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	streaming, end := make(chan struct{}), make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_ping" {
			w.Header().Set("Api-Version", "1.52")
			return
		}
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(streaming)
		<-end
	})}
	go func() { _ = srv.Serve(ln) }()
	cfg := engine.Config{Kind: engine.Docker, Socket: sock}
	probe := EngineProbe(cfg)
	if err := probe(t.Context()); err != nil {
		t.Fatalf("a serving engine: %v", err)
	}
	cli, err := cfg.NewClient()
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	go cli.Events(t.Context(), client.EventsListOptions{})
	<-streaming
	stopped := make(chan struct{})
	go func() { defer close(stopped); _ = srv.Shutdown(context.Background()) }()
	eventually(t, "the probe to fail", func() bool { return probe(t.Context()) != nil })
	select {
	case <-stopped:
		t.Error("the event stream ended with the listeners: the test does not show the order")
	default:
	}
	close(end)
	<-stopped

	if EngineProbe(engine.Config{Kind: engine.Podman}) != nil {
		t.Error("Podman has a probe")
	}
}

func TestLedger(t *testing.T) {
	at := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	before, after := at.Add(-time.Hour), at.Add(time.Minute)
	tests := []struct {
		name      string
		do        func(l *Ledger)
		lastStart time.Time
		held      bool
	}{
		{"never stopped", func(*Ledger) {}, before, false},
		{"stopped by an operator", func(l *Ledger) { l.Stopped("c", at) }, before, true},
		{"never started", func(l *Ledger) { l.Hold("c", at) }, time.Time{}, true},
		{"started again", func(l *Ledger) { l.Stopped("c", at); l.Started("c") }, before, false},
		{"started again unseen", func(l *Ledger) { l.Stopped("c", at) }, after, false},
		{"replaced", func(l *Ledger) { l.Stopped("old", at) }, before, false},
		{"stopped by Berth", func(l *Ledger) { l.Own("c"); l.Stopped("c", at) }, before, false},
		{"stopped by Berth, started, then by an operator", func(l *Ledger) {
			l.Own("c")
			l.Stopped("c", at)
			l.Started("c")
			l.Stopped("c", at)
		}, before, true},
		{"container gone", func(l *Ledger) { l.Stopped("c", at); l.Keep(func(string) bool { return false }) }, before, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "stopped.json")
			log := slog.New(slog.DiscardHandler)
			l := Open(path, log)
			tc.do(l)
			if got := l.Held("c", tc.lastStart); got != tc.held {
				t.Errorf("held = %v", got)
			}
			if got := Open(path, log).Held("c", tc.lastStart); got != tc.held {
				t.Errorf("held after an agent restart = %v", got)
			}
		})
	}
}

func TestLedgerWithoutUsableFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stopped.json")
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := Open(path, slog.New(slog.DiscardHandler))
	if l.Marked("c") {
		t.Error("a broken file held a container")
	}
	l.Stopped("c", time.Now())
	if !Open(path, nil).Marked("c") {
		t.Error("a broken file was not replaced")
	}
	var none *Ledger
	none.Stopped("c", time.Now())
	none.Own("c")
	none.Started("c")
	none.Exited("c", time.Now())
	none.Keep(func(string) bool { return true })
	if none.Held("c", time.Time{}) || none.Reported("c", time.Time{}) || none.IsOwn("c") || none.Marked("c") {
		t.Error("a nil ledger remembers")
	}
}
