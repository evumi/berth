// Package stops tells an operator's stop of a container from the container engine's own, and
// remembers the operator's.
//
// Docker sends the same events for both and its API does not say which one it was. What differs
// is the order of a shutdown: dockerd (24 to 29, cmd/dockerd and daemon/command) first closes its
// API listeners, waits until none serves any more, and only then stops the containers, one stop
// grace after the other. The event streams that are already open last until the end, so they
// still carry those exits, possibly minutes before they break. So an engine that accepts a new
// connection after an exit was seen had not begun to shut down when the container exited, and
// one that does not answer is given as long as it takes: it answers, or the stream breaks.
//
// Podman has no daemon that takes containers down with it, and records a user's stop on the
// container (LibpodContainer.StoppedByUser).
package stops

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"sync"
	"time"

	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/atomicfile"
	"github.com/evumi/berth/internal/agent/engine"
)

// Variables so tests can shorten them.
var (
	probeTimeout  = 2 * time.Second
	probeRetry    = 100 * time.Millisecond // first delay between two probes, doubled each time
	probeRetryMax = 2 * time.Second
	// settleTime is how long the stream must be quiet after the engine answered (Forward).
	// settleMax bounds the wait on a stream that is never quiet.
	settleTime = 50 * time.Millisecond
	settleMax  = time.Second
)

// Probe reports nil when the engine serves a new connection.
type Probe func(ctx context.Context) error

// EngineProbe is the Probe of the selected engine; nil for Podman, which needs none.
func EngineProbe(cfg engine.Config) Probe {
	if cfg.EngineKind() == engine.Podman {
		return nil
	}
	return func(ctx context.Context) error {
		// A client of its own: a pooled connection could outlive the listeners.
		cli, err := cfg.NewClient()
		if err != nil {
			return err
		}
		defer cli.Close()
		_, err = cli.Ping(ctx, client.PingOptions{})
		return err
	}
}

// Subscribe opens the event stream of the containers in f. An exit from opened on is on the
// stream; the caller looks for earlier ones itself. opened is a moment at which the engine
// served: with systemd's docker.socket a connection made while dockerd starts waits until it
// serves, and before that dockerd stops the containers a crash left running, which it would
// otherwise replay as stops of an operator. dockerd answers before it subscribes, so an event
// could fall between the two if it were not asked for those since opened, which it takes from its
// memory. opened is zero with Podman: a repeated exit does no harm there, because who stopped a
// container is read from the container. The caller ends ctx when it is done with the stream, also
// after an error.
func Subscribe(ctx context.Context, cli *client.Client, kind engine.Kind, f client.Filters) (res client.EventsResult, opened time.Time) {
	opts := client.EventsListOptions{Filters: f.Add("type", string(events.ContainerEventType))}
	if kind != engine.Podman {
		if _, err := cli.Ping(ctx, client.PingOptions{}); err != nil {
			return failed(err)
		}
		opened = time.Now()
		opts.Since = opened.UTC().Format(time.RFC3339Nano)
	}
	res = cli.Events(ctx, opts)
	if !opened.IsZero() && time.Since(opened) > subscribeMax {
		return failed(errLateStream)
	}
	return res, opened
}

// subscribeMax is how long after its ping an engine may take to open the stream. One that takes
// longer may have been restarted in between, with the request waiting on docker.socket: the new
// daemon does not know the exits since opened, so they would never be reported.
const subscribeMax = time.Second

var errLateStream = errors.New("the engine took too long to open the event stream; connecting again")

func failed(err error) (client.EventsResult, time.Time) {
	errs := make(chan error, 1)
	errs <- err
	return client.EventsResult{Err: errs}, time.Time{}
}

// OnStream reports whether an exit at finished is on the stream Subscribe opened.
func OnStream(opened, finished time.Time) bool {
	return !opened.IsZero() && !finished.Before(opened)
}

// ErrStreamClosed is Forward's result when the engine ended the stream without an error.
var ErrStreamClosed = errors.New("event stream closed")

// Forward passes the messages of an engine event stream to emit, in order, until ctx ends (nil)
// or the stream does (its error). It holds back an exit or a stop, and what follows it, until
// probe says that the engine still serves. When the stream ends first, the engine was going down
// and took the containers with it: the held messages are dropped, and the caller finds the
// exited containers once it is connected again. The next engine may answer the probe while the end
// of this stream is still to be read, so the stream must also be quiet for a moment (settleTime).
// A nil probe holds nothing back.
func Forward(ctx context.Context, res client.EventsResult, probe Probe, emit func(events.Message)) error {
	pctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	var (
		held   []events.Message
		asked  int              // how many of held had arrived when the running probe began
		answer chan struct{}    // nil: no probe runs
		quiet  <-chan time.Time // nil: not waiting for a quiet stream
		latest time.Time        // when that wait ends in any case; zero until a message came during it
	)
	ask := func() {
		answered := make(chan struct{})
		asked, answer = len(held), answered
		wg.Go(func() {
			if untilServing(pctx, probe) {
				close(answered)
			}
		})
	}
	// settle waits for a quiet stream (again). It always leaves a timer that will fire.
	settle := func() {
		if latest.IsZero() {
			latest = time.Now().Add(settleMax)
		}
		quiet = time.After(min(settleTime, time.Until(latest)))
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-res.Err:
			return streamEnd(ctx, err)
		case m, ok := <-res.Messages:
			if !ok {
				return streamEnd(ctx, nil)
			}
			if probe == nil || len(held) == 0 && !ends(m) {
				emit(m)
				continue
			}
			held = append(held, m)
			if quiet != nil {
				settle()
			} else if answer == nil {
				ask()
			}
		case <-answer:
			answer = nil
			quiet, latest = time.After(settleTime), time.Time{}
		case <-quiet:
			// With socket activation a connection made during the shutdown waits for the next
			// daemon, which may answer it. The stream of the old one has ended by then, but an agent
			// that was busy may not have read that far.
			select {
			case err := <-res.Err:
				return streamEnd(ctx, err)
			case m, ok := <-res.Messages:
				if !ok {
					return streamEnd(ctx, nil)
				}
				held = append(held, m)
				if latest.IsZero() || time.Now().Before(latest) {
					settle()
					continue
				}
			default:
			}
			quiet = nil
			n := asked
			for n < len(held) && !ends(held[n]) {
				n++
			}
			for _, m := range held[:n] {
				emit(m)
			}
			held = append([]events.Message(nil), held[n:]...)
			if len(held) > 0 {
				ask()
			}
		}
	}
}

func streamEnd(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return nil
	}
	if err == nil {
		return ErrStreamClosed
	}
	return err
}

func ends(m events.Message) bool {
	return m.Action == events.ActionDie || m.Action == events.ActionStop
}

// untilServing probes until the engine serves (true) or ctx ends.
func untilServing(ctx context.Context, probe Probe) bool {
	for delay := probeRetry; ; delay = min(delay*2, probeRetryMax) {
		actx, cancel := context.WithTimeout(ctx, probeTimeout)
		err := probe(actx)
		cancel()
		if err == nil {
			return ctx.Err() == nil
		}
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return false
		case <-t.C:
		}
	}
}

// EventTime is when the engine recorded m.
func EventTime(m events.Message) time.Time {
	switch {
	case m.TimeNano != 0:
		return time.Unix(0, m.TimeNano)
	case m.Time != 0:
		return time.Unix(m.Time, 0)
	}
	return time.Now()
}

// Ledger records, by container id, the stops an operator made. They are kept in a file, so they
// outlive the agent and the engine. A stop counts until its container starts again: Started
// clears it, and Held compares the container's last start, for one the agent did not see. A
// replacement container has another id. The rest of the state is this process's only. A nil
// Ledger remembers nothing.
type Ledger struct {
	path string
	log  *slog.Logger

	mu    sync.Mutex
	held  map[string]time.Time // operator's stop, persisted
	own   map[string]bool      // Berth stops it: the next stop is not an operator's
	exits map[string]time.Time // last exit passed on
}

// Open reads the ledger at path ("": memory only). A file that cannot be read starts it empty:
// a stopped container is then started again, the lesser harm.
func Open(path string, log *slog.Logger) *Ledger {
	if log == nil {
		log = slog.Default()
	}
	l := &Ledger{path: path, log: log, held: map[string]time.Time{}, own: map[string]bool{}, exits: map[string]time.Time{}}
	if path == "" {
		return l
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return l
	}
	var held map[string]time.Time
	if err == nil {
		err = json.Unmarshal(b, &held)
	}
	if err != nil {
		log.Warn("stopped containers: could not read the record; starting without it", "path", path, "err", err)
		return l
	}
	maps.Copy(l.held, held)
	return l
}

// Stopped records a stop event of a container: an operator's, unless Own announced it.
func (l *Ledger) Stopped(id string, at time.Time) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.own[id] {
		delete(l.own, id)
		return
	}
	l.held[id] = at
	l.saveLocked()
}

// Hold records an operator's stop whatever Own says.
func (l *Ledger) Hold(id string, at time.Time) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.held[id] = at
	l.saveLocked()
}

// Own announces that Berth is about to stop the container.
func (l *Ledger) Own(id string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.own[id] = true
	l.mu.Unlock()
}

// IsOwn reports an announced stop that was not followed by a stop event or a start yet.
func (l *Ledger) IsOwn(id string) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.own[id]
}

// Started forgets everything about a container that runs again.
func (l *Ledger) Started(id string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.own, id)
	delete(l.exits, id)
	if _, ok := l.held[id]; ok {
		delete(l.held, id)
		l.saveLocked()
	}
}

// Marked reports a recorded stop, which only counts when Held confirms it.
func (l *Ledger) Marked(id string) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.held[id]
	return ok
}

// Held reports whether an operator stopped the container after its last start. The caller found
// it not running.
func (l *Ledger) Held(id string, lastStart time.Time) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	at, ok := l.held[id]
	return ok && !lastStart.After(at)
}

// Exited records an exit that was passed on.
func (l *Ledger) Exited(id string, at time.Time) {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.exits[id] = at
	l.mu.Unlock()
}

// Reported reports whether the exit at finished was passed on already. The engine records an
// exit's event after the exit itself.
func (l *Ledger) Reported(id string, finished time.Time) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	at, ok := l.exits[id]
	return ok && !finished.After(at)
}

// Keep forgets every container that keep does not know any more.
func (l *Ledger) Keep(keep func(id string) bool) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	maps.DeleteFunc(l.own, func(id string, _ bool) bool { return !keep(id) })
	maps.DeleteFunc(l.exits, func(id string, _ time.Time) bool { return !keep(id) })
	n := len(l.held)
	maps.DeleteFunc(l.held, func(id string, _ time.Time) bool { return !keep(id) })
	if len(l.held) != n {
		l.saveLocked()
	}
}

func (l *Ledger) saveLocked() {
	if l.path == "" {
		return
	}
	b, err := json.Marshal(l.held)
	if err == nil {
		err = atomicfile.Write(l.path, b, 0o600)
	}
	if err != nil {
		l.log.Warn("stopped containers: could not save the record; an operator's stop may be undone after an agent restart", "path", l.path, "err", err)
	}
}

// ParseTime reads a time of a container's state; zero when there is none.
func ParseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}
