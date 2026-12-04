package agentsrv

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// sandboxExecBuffer bounds queued stdout/stderr chunks per sandbox exec stream so a slow
// consumer cannot stall the node's shared control stream. One extra channel slot is reserved
// exclusively for the terminal End event.
const sandboxExecBuffer = 256

// sandboxExecCloseWait bounds how long Close waits for the agent's final EOF event after
// sending SandboxExecCancel.
var sandboxExecCloseWait = 2 * time.Second

var _ core.SandboxExecStream = (*SandboxExecStream)(nil)

// sandboxExecTable routes SandboxExecOutput to active sandbox exec streams.
type sandboxExecTable struct {
	mu sync.Mutex
	m  map[string]*SandboxExecStream
}

func (t *sandboxExecTable) add(s *SandboxExecStream) {
	t.mu.Lock()
	if t.m == nil {
		t.m = map[string]*SandboxExecStream{}
	}
	t.m[s.id] = s
	t.mu.Unlock()
}

func (t *sandboxExecTable) remove(s *SandboxExecStream) {
	t.mu.Lock()
	if t.m[s.id] == s {
		delete(t.m, s.id)
	}
	t.mu.Unlock()
}

func (t *sandboxExecTable) get(id string) *SandboxExecStream {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.m[id]
}

// SandboxExecStream is one non-TTY streaming command execution inside an isolated sandbox.
type SandboxExecStream struct {
	r         *Registry
	c         *conn
	nodeID    string
	id        string
	startedAt time.Time
	events    chan core.SandboxExecEvent
	done      chan struct{}

	mu         sync.Mutex
	ended      bool
	closing    bool
	cancelOnce sync.Once
	closeOnce  sync.Once
	cancelWG   sync.WaitGroup
}

// OpenSandboxExec starts a non-TTY streaming exec inside a sandbox container on nodeID.
// Fails immediately when the node is offline or lacks Hello.sandboxes.
func (r *Registry) OpenSandboxExec(ctx context.Context, nodeID string, start *agentpb.SandboxExecStart) (core.SandboxExecStream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	c := r.conns[nodeID]
	var caps Capabilities
	if c != nil {
		caps = c.caps
	}
	r.mu.Unlock()
	if c == nil {
		return nil, fmt.Errorf("node %s: %w", nodeID, ErrNodeOffline)
	}
	if !caps.Sandboxes {
		return nil, ErrSandboxesUnsupported
	}
	if start == nil {
		start = &agentpb.SandboxExecStart{}
	}
	s := &SandboxExecStream{
		r:         r,
		c:         c,
		nodeID:    nodeID,
		id:        NewRequestID(),
		startedAt: r.now(),
		// +1 reserves the final slot strictly for the terminal End event.
		events: make(chan core.SandboxExecEvent, sandboxExecBuffer+1),
		done:   make(chan struct{}),
	}
	r.sandboxExecs.add(s)
	if err := c.send(&agentpb.PanelMessage{
		RequestId: s.id,
		Cmd:       &agentpb.PanelMessage_SandboxExecStart{SandboxExecStart: start},
	}); err != nil {
		r.sandboxExecs.remove(s)
		return nil, fmt.Errorf("node %s: %w", nodeID, ErrNodeOffline)
	}
	go func() {
		select {
		case <-c.done:
			s.finish(core.SandboxExecEnd{
				ExitCode:     -1,
				ErrorCode:    "node_offline",
				ErrorMessage: "the node disconnected",
			})
		case <-s.done:
		}
	}()
	return s, nil
}

// ID returns the stream's request/stream ID.
func (s *SandboxExecStream) ID() string { return s.id }

// Events yields stdout/stderr chunks followed by a single terminal event with End != nil,
// and is closed immediately after the terminal event.
func (s *SandboxExecStream) Events() <-chan core.SandboxExecEvent { return s.events }

// Cancel asks the agent to terminate the running sandbox exec without blocking the caller.
func (s *SandboxExecStream) Cancel() {
	s.cancelOnce.Do(func() {
		s.mu.Lock()
		ended := s.ended
		s.mu.Unlock()
		if ended {
			return
		}
		s.sendCancel()
	})
}

func (s *SandboxExecStream) sendCancel() {
	m := &agentpb.PanelMessage{
		RequestId: NewRequestID(),
		Cmd: &agentpb.PanelMessage_SandboxExecCancel{
			SandboxExecCancel: &agentpb.SandboxExecCancel{StreamId: s.id},
		},
	}
	s.cancelWG.Add(1)
	go func() {
		defer s.cancelWG.Done()
		_ = s.c.send(m)
	}()
}

// Close cancels the execution if still running, stops buffering further output, and releases
// stream resources after a bounded wait for the agent's EOF.
func (s *SandboxExecStream) Close() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		ended := s.ended
		s.closing = true
		s.mu.Unlock()
		if ended {
			return
		}
		s.Cancel()
		t := time.NewTimer(sandboxExecCloseWait)
		defer t.Stop()
		select {
		case <-s.done:
			return
		case <-t.C:
		}
		s.finish(core.SandboxExecEnd{
			ExitCode:     -1,
			ErrorCode:    "cancelled",
			ErrorMessage: "sandbox exec closed",
		})
	})
}

// finish emits the single terminal End event and closes the events channel once.
func (s *SandboxExecStream) finish(end core.SandboxExecEnd) {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	s.ended = true
	if end.DurationMS <= 0 {
		if d := s.r.now().Sub(s.startedAt).Milliseconds(); d > 0 {
			end.DurationMS = d
		}
	}
	endCopy := end
	select {
	case s.events <- core.SandboxExecEvent{End: &endCopy}:
	default:
	}
	close(s.events)
	close(s.done)
	s.mu.Unlock()
	s.r.sandboxExecs.remove(s)
}

// deliver runs on the node's receive goroutine and never blocks it.
func (s *SandboxExecStream) deliver(o *agentpb.SandboxExecOutput) {
	overflow := false
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	if len(o.GetData()) > 0 && !s.closing {
		if len(s.events) < sandboxExecBuffer {
			stream := o.GetStream()
			if stream == "" {
				stream = "stdout"
			}
			s.events <- core.SandboxExecEvent{
				Stream: stream,
				Data:   append([]byte(nil), o.GetData()...),
			}
		} else {
			overflow = true
		}
	}
	s.mu.Unlock()

	switch {
	case overflow:
		s.Cancel()
		s.finish(core.SandboxExecEnd{
			ExitCode:     -1,
			Truncated:    true,
			ErrorCode:    "output_overflow",
			ErrorMessage: "client did not keep up with sandbox output",
		})
	case o.GetEof():
		s.finish(core.SandboxExecEnd{
			ExitCode:     int(o.GetExitCode()),
			TimedOut:     o.GetTimedOut(),
			Truncated:    o.GetTruncated(),
			ErrorCode:    o.GetErrorCode(),
			ErrorMessage: o.GetErrorMessage(),
		})
	}
}

// deliverSandboxExec routes agent SandboxExecOutput frames to the owning stream. Output from a
// different node is dropped so one agent cannot inject into another node's stream.
func (r *Registry) deliverSandboxExec(nodeID string, o *agentpb.SandboxExecOutput) {
	s := r.sandboxExecs.get(o.GetStreamId())
	if s == nil || s.nodeID != nodeID {
		return
	}
	s.deliver(o)
}
