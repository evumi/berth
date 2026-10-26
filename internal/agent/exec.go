package agent

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"syscall"
	"time"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
)

// ExecProc is one interactive TTY process (implemented by *docker.ExecProcess).
type ExecProc interface {
	io.Reader // terminal output; returns an error once the process ended or Close was called
	io.Writer // terminal input
	Resize(ctx context.Context, cols, rows int32) error
	// ExitCode is valid once running is false.
	ExitCode(ctx context.Context) (code int, running bool, err error)
	// Signal signals the process's session inside the container; best effort.
	Signal(ctx context.Context, sig syscall.Signal) (int, error)
	Close() error
}

// ExecHandle is a started exec process plus what the agent needs to relay it.
type ExecHandle struct {
	Proc   ExecProc
	Argv   []string
	Redact []string // values redacted from the output, as for the container's logs
}

// Execer starts exec processes; the Docker runtime implements it. A Runtime without it refuses
// terminals.
type Execer interface {
	Exec(ctx context.Context, req *agentpb.ExecStart) (*ExecHandle, error)
}

// Exec limits. Defaults suit production; tests shorten them.
type execLimits struct {
	MaxSessions  int           // concurrent sessions per node (default 16)
	Idle         time.Duration // no input for this long ends the session (default 15 min)
	MaxDuration  time.Duration // default 1 h
	HangupGrace  time.Duration // SIGHUP → SIGKILL (default 2 s)
	DropGrace    time.Duration // SIGKILL → drop the connection (default 1 s)
	FlushDelay   time.Duration // held-back redaction tail is released after this quiet time (default 30 ms)
	Rate         int           // output bytes per second (default 1 MiB)
	Burst        int           // output token bucket size (default 256 KiB)
	StartTimeout time.Duration // exec create + attach (default 20 s)
}

const (
	maxExecInput   = 64 << 10 // bytes per ExecInput
	execInputQueue = 256      // ExecInput messages buffered per session
	execReadChunk  = 16 << 10
)

func (l *execLimits) defaults() {
	if l.MaxSessions <= 0 {
		l.MaxSessions = 16
	}
	if l.Idle <= 0 {
		l.Idle = 15 * time.Minute
	}
	if l.MaxDuration <= 0 {
		l.MaxDuration = time.Hour
	}
	if l.HangupGrace <= 0 {
		l.HangupGrace = 2 * time.Second
	}
	if l.DropGrace <= 0 {
		l.DropGrace = time.Second
	}
	if l.FlushDelay <= 0 {
		l.FlushDelay = 30 * time.Millisecond
	}
	if l.Rate <= 0 {
		l.Rate = 1 << 20
	}
	if l.Burst <= 0 {
		l.Burst = 256 << 10
	}
	if l.StartTimeout <= 0 {
		l.StartTimeout = 20 * time.Second
	}
}

// Session end reasons, sent as ExecOutput.error_code (empty for a normal exit or a close).
const (
	execCodeNotFound      = "not_found"
	execCodeNoShell       = "no_shell"
	execCodeLimit         = "session_limit"
	execCodeIdle          = "idle_timeout"
	execCodeMaxDuration   = "max_duration"
	execCodeInvalid       = "invalid"
	execCodeInputOverflow = "input_overflow"
	execCodeUnavailable   = "unavailable"
	execCodeInternal      = "internal"
)

type execManager struct {
	log    *slog.Logger
	ex     Execer // nil: terminals are refused
	limits execLimits
	send   func(ctx context.Context, m *agentpb.AgentMessage) bool
	now    func() time.Time

	mu       sync.Mutex
	sessions map[string]*execSession
}

func newExecManager(log *slog.Logger, ex Execer, limits execLimits, send func(context.Context, *agentpb.AgentMessage) bool) *execManager {
	limits.defaults()
	return &execManager{log: log, ex: ex, limits: limits, send: send, now: time.Now, sessions: map[string]*execSession{}}
}

type execSession struct {
	id     string
	input  chan []byte
	resize chan [2]int32
	stop   chan string // end reason ("" = closed by the panel); buffered 1
	lastIn time.Time
	mu     sync.Mutex
}

func (s *execSession) touch(t time.Time) {
	s.mu.Lock()
	s.lastIn = t
	s.mu.Unlock()
}

func (s *execSession) idleSince() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastIn
}

func (s *execSession) end(reason string) {
	select {
	case s.stop <- reason:
	default:
	}
}

func (m *execManager) output(ctx context.Context, o *agentpb.ExecOutput) bool {
	return m.send(ctx, &agentpb.AgentMessage{Msg: &agentpb.AgentMessage_ExecOutput{ExecOutput: o}})
}

func (m *execManager) refuse(ctx context.Context, id, code, msg string) {
	m.output(ctx, &agentpb.ExecOutput{StreamId: id, Eof: true, ExitCode: -1, Error: msg, ErrorCode: code})
}

// start opens a session bound to the panel stream (sessCtx): when the stream ends, the process
// is hung up, since nobody can see its output any more.
func (m *execManager) start(sessCtx context.Context, id string, req *agentpb.ExecStart) {
	if m.ex == nil {
		m.refuse(sessCtx, id, execCodeUnavailable, "terminals are not available on this node")
		return
	}
	s := &execSession{
		id: id, input: make(chan []byte, execInputQueue), resize: make(chan [2]int32, 8),
		stop: make(chan string, 1), lastIn: m.now(),
	}
	m.mu.Lock()
	if _, dup := m.sessions[id]; dup {
		m.mu.Unlock()
		return
	}
	if len(m.sessions) >= m.limits.MaxSessions {
		m.mu.Unlock()
		m.refuse(sessCtx, id, execCodeLimit, "too many terminal sessions on this node")
		return
	}
	m.sessions[id] = s
	m.mu.Unlock()
	go func() {
		defer func() {
			m.mu.Lock()
			delete(m.sessions, id)
			m.mu.Unlock()
		}()
		m.run(sessCtx, s, req)
	}()
}

func (m *execManager) lookup(id string) *execSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions[id]
}

// input never blocks the stream reader: a session whose process does not read its input ends.
func (m *execManager) input(in *agentpb.ExecInput) {
	s := m.lookup(in.GetStreamId())
	if s == nil {
		return
	}
	if len(in.GetData()) > maxExecInput {
		s.end(execCodeInvalid)
		return
	}
	s.touch(m.now())
	if len(in.GetData()) == 0 {
		return
	}
	select {
	case s.input <- in.GetData():
	default:
		s.end(execCodeInputOverflow)
	}
}

func (m *execManager) resize(r *agentpb.ExecResize) {
	if s := m.lookup(r.GetStreamId()); s != nil {
		select {
		case s.resize <- [2]int32{r.GetCols(), r.GetRows()}:
		default: // a newer resize follows
		}
	}
}

func (m *execManager) close(id string) {
	if s := m.lookup(id); s != nil {
		s.end("")
	}
}

func execErrorCode(err error) (string, string) {
	switch {
	case errors.Is(err, docker.ErrExecNotFound):
		return execCodeNotFound, "the instance's container is not running on this node"
	case errors.Is(err, docker.ErrNoShell):
		return execCodeNoShell, "no shell was found in the container (tried /bin/sh, /bin/bash, /bin/ash, busybox)"
	case errors.Is(err, docker.ErrInvalid):
		return execCodeInvalid, "invalid terminal request"
	}
	return execCodeInternal, "could not start the terminal"
}

func endMessage(code string) string {
	switch code {
	case execCodeIdle:
		return "the terminal was closed after 15 minutes without input"
	case execCodeMaxDuration:
		return "the terminal reached its maximum duration"
	case execCodeInputOverflow:
		return "the process is not reading its input"
	case execCodeInvalid:
		return "terminal input too large"
	}
	return ""
}

func (m *execManager) run(sessCtx context.Context, s *execSession, req *agentpb.ExecStart) {
	l := m.limits
	sctx, cancel := context.WithTimeout(sessCtx, l.StartTimeout)
	h, err := m.ex.Exec(sctx, req)
	cancel()
	if err != nil {
		code, msg := execErrorCode(err)
		if code == execCodeInternal {
			m.log.Warn("exec start failed", "stream", s.id, "instance", req.GetInstanceId(), "err", err)
		}
		m.refuse(sessCtx, s.id, code, msg)
		return
	}
	proc := h.Proc
	started := m.now()
	shell := ""
	if len(h.Argv) > 0 {
		shell = h.Argv[0]
	}
	m.log.Info("terminal opened", "stream", s.id, "instance", req.GetInstanceId(), "shell", shell)
	m.output(sessCtx, &agentpb.ExecOutput{StreamId: s.id, Shell: shell})

	red := redact.NewStream(redact.New(h.Redact))
	chunks := make(chan []byte) // unbuffered: a slow panel stream stalls the reads (backpressure)
	go func() {
		defer close(chunks)
		for {
			b := make([]byte, execReadChunk)
			n, err := proc.Read(b)
			if n > 0 {
				chunks <- b[:n]
			}
			if err != nil {
				return
			}
		}
	}()
	readDone := make(chan struct{})
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			select {
			case b := <-s.input:
				if _, err := proc.Write(b); err != nil {
					return
				}
			case <-sessCtx.Done():
				return
			case <-readDone:
				return
			}
		}
	}()

	bg := context.WithoutCancel(sessCtx)
	tokens := float64(l.Burst)
	lastRefill := m.now()
	emit := func(b []byte) {
		if len(b) > 0 {
			m.output(sessCtx, &agentpb.ExecOutput{StreamId: s.id, Data: b})
		}
	}

	var (
		reason     string
		hangingUp  bool
		flush      <-chan time.Time
		flushT     *time.Timer
		killT      <-chan time.Time
		dropT      <-chan time.Time
		sessDone   = sessCtx.Done()
		maxT       = time.NewTimer(l.MaxDuration)
		idleTicker = time.NewTicker(min(l.Idle/4, 30*time.Second))
	)
	defer maxT.Stop()
	defer idleTicker.Stop()
	hangup := func(r string) {
		if hangingUp {
			return
		}
		hangingUp, reason = true, r
		go func() {
			ctx, cancel := context.WithTimeout(bg, 5*time.Second)
			defer cancel()
			if _, err := proc.Signal(ctx, syscall.SIGHUP); err != nil {
				m.log.Debug("exec hangup", "stream", s.id, "err", err)
			}
		}()
		killT = time.After(l.HangupGrace)
	}

loop:
	for {
		select {
		case b, ok := <-chunks:
			if !ok {
				break loop
			}
			// token bucket: waiting here stops the reads, so a flood blocks the process's writes
			now := m.now()
			tokens = min(float64(l.Burst), tokens+now.Sub(lastRefill).Seconds()*float64(l.Rate))
			lastRefill = now
			if need := float64(len(b)) - tokens; need > 0 {
				wait := time.Duration(need / float64(l.Rate) * float64(time.Second))
				select {
				case <-time.After(wait):
				case <-sessDone:
				}
				tokens += need
				lastRefill = m.now()
			}
			tokens -= float64(len(b))
			emit(red.Write(b))
			if red.Pending() {
				if flushT == nil {
					flushT = time.NewTimer(l.FlushDelay)
				} else {
					flushT.Reset(l.FlushDelay)
				}
				flush = flushT.C
			}
		case <-flush:
			flush = nil
			emit(red.Flush())
		case sz := <-s.resize:
			ctx, cancel := context.WithTimeout(bg, 5*time.Second)
			if err := proc.Resize(ctx, sz[0], sz[1]); err != nil {
				m.log.Debug("exec resize", "stream", s.id, "err", err)
			}
			cancel()
		case r := <-s.stop:
			hangup(r)
		case <-idleTicker.C:
			if m.now().Sub(s.idleSince()) >= l.Idle {
				hangup(execCodeIdle)
			}
		case <-maxT.C:
			hangup(execCodeMaxDuration)
		case <-sessDone:
			sessDone = nil
			hangup("")
		case <-killT:
			killT = nil
			go func() {
				ctx, cancel := context.WithTimeout(bg, 5*time.Second)
				defer cancel()
				_, _ = proc.Signal(ctx, syscall.SIGKILL)
			}()
			dropT = time.After(l.DropGrace)
		case <-dropT:
			// The process ignored both signals or the host cannot signal it (non-root agent,
			// gVisor): drop the connection; the process loses its terminal.
			dropT = nil
			_ = proc.Close()
		}
	}
	if flushT != nil {
		flushT.Stop()
	}
	emit(red.Flush())
	close(readDone)
	_ = proc.Close()
	<-writerDone

	code := -1
	ctx, cancel := context.WithTimeout(bg, 5*time.Second)
	for i := 0; i < 20; i++ {
		c, running, err := proc.ExitCode(ctx)
		if err != nil {
			break
		}
		if !running {
			code = c
			break
		}
		if !hangingUp {
			// the stream ended first; the exit status follows a moment later
			time.Sleep(50 * time.Millisecond)
			continue
		}
		break
	}
	cancel()
	m.log.Info("terminal closed", "stream", s.id, "instance", req.GetInstanceId(), "exit_code", code,
		"reason", reason, "duration", m.now().Sub(started).Round(time.Second))
	m.output(sessCtx, &agentpb.ExecOutput{StreamId: s.id, Eof: true, ExitCode: int32(code), ErrorCode: reason, Error: endMessage(reason)})
}
