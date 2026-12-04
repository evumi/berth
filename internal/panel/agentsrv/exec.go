package agentsrv

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// execBuffer is how many output messages (at most 16 KiB each) a terminal may have waiting for
// its browser. The agent rate-limits output; a client that still falls this far behind loses
// the session ("output_overflow") rather than stalling the node's stream.
const execBuffer = 256

// Panel→agent terminal messages (input, resize, close) go through a bounded per-session queue
// drained by one goroutine, so a caller never blocks on the node's shared stream. When the
// stream does not take a message within execSendTimeout (a stuck agent), the session ends
// ("node_busy") instead of holding the browser's input.
const execQueue = 64

var execSendTimeout = 5 * time.Second

var _ core.TerminalOpener = (*Registry)(nil)

// execTable routes ExecOutput to open terminal streams. The zero value is ready to use.
type execTable struct {
	mu sync.Mutex
	m  map[string]*ExecStream
}

func (t *execTable) add(s *ExecStream) {
	t.mu.Lock()
	if t.m == nil {
		t.m = map[string]*ExecStream{}
	}
	t.m[s.id] = s
	t.mu.Unlock()
}

func (t *execTable) remove(s *ExecStream) {
	t.mu.Lock()
	if t.m[s.id] == s {
		delete(t.m, s.id)
	}
	t.mu.Unlock()
}

func (t *execTable) get(id string) *ExecStream {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.m[id]
}

// ExecStream is one terminal session relayed to an agent (core.TerminalSession).
type ExecStream struct {
	r       *Registry
	c       *conn
	nodeID  string
	id      string // the ExecStart request_id = the agent's stream_id
	events  chan core.TerminalEvent
	queue   chan *agentpb.PanelMessage
	timeout time.Duration // execSendTimeout when the session opened

	mu      sync.Mutex
	ended   bool
	closing bool // Close was called: drop output, wait for the end
	end     core.TerminalEnd
	closeMu sync.Once
	done    chan struct{}
}

// OpenTerminal starts a terminal on the node's agent. It does not wait for the node to
// reconnect: a terminal on an offline node fails at once with ErrNodeOffline. Input, resize and
// close go to the connection the session started on; when that connection drops the session
// ends with code node_offline (the agent hangs the process up on its side).
func (r *Registry) OpenTerminal(ctx context.Context, nodeID string, req core.TerminalRequest) (core.TerminalSession, error) {
	s, err := r.OpenExec(ctx, nodeID, &agentpb.ExecStart{
		InstanceId: req.InstanceID, SandboxId: req.SandboxID, OrgId: req.OrgID,
		ContainerId: req.ContainerID, Argv: req.Argv,
		Cols: int32(req.Cols), Rows: int32(req.Rows),
	})
	if err != nil {
		return nil, err
	}
	return s, nil
}

// OpenExec is OpenTerminal with the protocol message.
func (r *Registry) OpenExec(ctx context.Context, nodeID string, start *agentpb.ExecStart) (*ExecStream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	c := r.conns[nodeID]
	r.mu.Unlock()
	if c == nil {
		return nil, fmt.Errorf("node %s: %w", nodeID, ErrNodeOffline)
	}
	s := &ExecStream{
		r: r, c: c, nodeID: nodeID, id: NewRequestID(),
		events: make(chan core.TerminalEvent, execBuffer), done: make(chan struct{}),
		queue: make(chan *agentpb.PanelMessage, execQueue), timeout: execSendTimeout,
	}
	r.execs.add(s)
	if err := c.send(&agentpb.PanelMessage{RequestId: s.id, Cmd: &agentpb.PanelMessage_ExecStart{ExecStart: start}}); err != nil {
		r.execs.remove(s)
		return nil, fmt.Errorf("node %s: %w", nodeID, ErrNodeOffline)
	}
	go func() {
		select {
		case <-c.done:
			s.finish(core.TerminalEnd{ExitCode: -1, Code: "node_offline", Message: "the node disconnected"})
		case <-s.done:
		}
	}()
	go s.writer()
	return s, nil
}

// writer sends the queued messages in order until the session ends. A Send that blocks only
// blocks this goroutine, and one that takes longer than execSendTimeout ends the session (as
// does a queue that stays full that long, see enqueue).
func (s *ExecStream) writer() {
	for {
		select {
		case m := <-s.queue:
			t := time.AfterFunc(s.timeout, s.busy)
			err := s.c.send(m)
			t.Stop()
			if err != nil {
				return // the stream broke; the connection watcher ends the session
			}
		case <-s.done:
			return
		}
	}
}

var errExecBusy = errors.New("the node did not accept terminal input in time")

// enqueue hands m to the writer, waiting at most execSendTimeout for room.
func (s *ExecStream) enqueue(m *agentpb.PanelMessage) error {
	select {
	case s.queue <- m:
		return nil
	case <-s.done:
		return errExecEnded
	default:
	}
	t := time.NewTimer(s.timeout)
	defer t.Stop()
	select {
	case s.queue <- m:
		return nil
	case <-s.done:
		return errExecEnded
	case <-t.C:
		s.busy()
		return errExecBusy
	}
}

// busy ends a session whose node stream does not take its messages.
func (s *ExecStream) busy() {
	s.mu.Lock()
	ended := s.ended
	s.mu.Unlock()
	if ended {
		return
	}
	s.hangup()
	s.finish(core.TerminalEnd{ExitCode: -1, Code: "node_busy", Message: errExecBusy.Error()})
}

// hangup tells the agent to close the session without waiting: the send may block behind a
// stuck stream, and nothing waits for it.
func (s *ExecStream) hangup() {
	m := &agentpb.PanelMessage{RequestId: s.id, Cmd: &agentpb.PanelMessage_ExecClose{ExecClose: &agentpb.ExecClose{StreamId: s.id}}}
	go func() { _ = s.c.send(m) }()
}

// ID is the stream id (tests, logs).
func (s *ExecStream) ID() string { return s.id }

func (s *ExecStream) Events() <-chan core.TerminalEvent { return s.events }

func (s *ExecStream) End() core.TerminalEnd {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.end
}

var errExecEnded = errors.New("terminal session ended")

func (s *ExecStream) sendCmd(m *agentpb.PanelMessage) error {
	s.mu.Lock()
	ended := s.ended
	s.mu.Unlock()
	if ended {
		return errExecEnded
	}
	return s.enqueue(m)
}

// Input forwards keystrokes through the session's queue. The caller bounds the size (the
// agent ends sessions over 64 KiB per message) and the rate.
func (s *ExecStream) Input(data []byte) error {
	return s.sendCmd(&agentpb.PanelMessage{RequestId: s.id, Cmd: &agentpb.PanelMessage_ExecInput{
		ExecInput: &agentpb.ExecInput{StreamId: s.id, Data: data},
	}})
}

func (s *ExecStream) Resize(cols, rows int) error {
	return s.sendCmd(&agentpb.PanelMessage{RequestId: s.id, Cmd: &agentpb.PanelMessage_ExecResize{
		ExecResize: &agentpb.ExecResize{StreamId: s.id, Cols: int32(cols), Rows: int32(rows)},
	}})
}

// execCloseWait bounds how long Close waits for the agent's final message (its hangup takes
// up to SIGHUP grace + SIGKILL grace), so the exit code can still be recorded.
var execCloseWait = 5 * time.Second

// Close asks the agent to hang the process up and waits (bounded) for the session to end.
// Output that arrives meanwhile is dropped: nobody reads it any more.
func (s *ExecStream) Close() {
	s.closeMu.Do(func() {
		s.mu.Lock()
		ended := s.ended
		s.closing = true
		s.mu.Unlock()
		if ended {
			return
		}
		if err := s.enqueue(&agentpb.PanelMessage{RequestId: s.id, Cmd: &agentpb.PanelMessage_ExecClose{
			ExecClose: &agentpb.ExecClose{StreamId: s.id},
		}}); err == nil {
			t := time.NewTimer(execCloseWait)
			defer t.Stop()
			select {
			case <-s.done:
				return
			case <-t.C:
			}
		}
		s.finish(core.TerminalEnd{ExitCode: -1})
	})
}

// finish ends the stream once; later calls keep the first end.
func (s *ExecStream) finish(end core.TerminalEnd) {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	s.ended, s.end = true, end
	s.mu.Unlock()
	s.r.execs.remove(s)
	close(s.events)
	close(s.done)
}

// deliver runs on the node's receive goroutine and never blocks it. The send happens under
// s.mu, and finish closes the channel only after marking the stream ended under s.mu, so no
// send can follow the close.
func (s *ExecStream) deliver(o *agentpb.ExecOutput) {
	ev := core.TerminalEvent{Data: o.GetData()}
	if o.GetShell() != "" {
		ev = core.TerminalEvent{Started: true, Shell: o.GetShell()}
	}
	overflow := false
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	if (len(ev.Data) > 0 || ev.Started) && !s.closing {
		select {
		case s.events <- ev:
		default:
			overflow = true
		}
	}
	s.mu.Unlock()
	switch {
	case overflow:
		s.hangup() // never block the node's receive goroutine on a send
		s.finish(core.TerminalEnd{ExitCode: -1, Code: "output_overflow", Message: "the browser did not keep up with the terminal output"})
	case o.GetEof():
		s.finish(core.TerminalEnd{ExitCode: int(o.GetExitCode()), Code: o.GetErrorCode(), Message: o.GetError()})
	}
}

// deliverExec routes agent output. Output for a stream opened on another node is dropped: one
// agent cannot write into another node's terminal.
func (r *Registry) deliverExec(nodeID string, o *agentpb.ExecOutput) {
	s := r.execs.get(o.GetStreamId())
	if s == nil || s.nodeID != nodeID {
		return
	}
	s.deliver(o)
}
