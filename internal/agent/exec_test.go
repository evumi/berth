package agent

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
)

// fakeProc is an echo "PTY": input comes back as output; "exit N\r" ends it with code N.
// It ignores SIGHUP when ignoreHup is set, so the kill path can be tested.
type fakeProc struct {
	out       *io.PipeReader
	w         *io.PipeWriter
	ignoreHup bool
	ignoreAll bool

	mu      sync.Mutex
	code    int
	running bool
	signals []syscall.Signal
	sizes   [][2]int32
	closed  bool
	input   bytes.Buffer
}

func newFakeProc() *fakeProc {
	r, w := io.Pipe()
	return &fakeProc{out: r, w: w, running: true}
}

func (p *fakeProc) Read(b []byte) (int, error) { return p.out.Read(b) }

func (p *fakeProc) Write(b []byte) (int, error) {
	p.mu.Lock()
	p.input.Write(b)
	line := p.input.String()
	p.mu.Unlock()
	if _, err := p.w.Write(b); err != nil {
		return 0, err
	}
	if i := strings.Index(line, "exit "); i >= 0 && strings.HasSuffix(line, "\r") {
		code := 0
		for _, c := range strings.TrimSuffix(line[i+5:], "\r") {
			code = code*10 + int(c-'0')
		}
		p.exit(code)
	}
	return len(b), nil
}

func (p *fakeProc) exit(code int) {
	p.mu.Lock()
	if p.running {
		p.running, p.code = false, code
	}
	p.mu.Unlock()
	_ = p.w.Close()
}

func (p *fakeProc) Resize(_ context.Context, cols, rows int32) error {
	p.mu.Lock()
	p.sizes = append(p.sizes, [2]int32{cols, rows})
	p.mu.Unlock()
	return nil
}

func (p *fakeProc) ExitCode(context.Context) (int, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.code, p.running, nil
}

func (p *fakeProc) Signal(_ context.Context, sig syscall.Signal) (int, error) {
	p.mu.Lock()
	p.signals = append(p.signals, sig)
	p.mu.Unlock()
	if p.ignoreAll || (sig == syscall.SIGHUP && p.ignoreHup) {
		return 1, nil
	}
	p.exit(128 + int(sig))
	return 1, nil
}

func (p *fakeProc) Close() error {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	_ = p.w.CloseWithError(errors.New("closed"))
	return nil
}

func (p *fakeProc) gotSignals() []syscall.Signal {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]syscall.Signal(nil), p.signals...)
}

type fakeExecer struct {
	mu    sync.Mutex
	procs []*fakeProc
	next  func() *fakeProc
	err   error
	reqs  []*agentpb.ExecStart
}

func (f *fakeExecer) Exec(_ context.Context, req *agentpb.ExecStart) (*ExecHandle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, req)
	if f.err != nil {
		return nil, f.err
	}
	p := newFakeProc()
	if f.next != nil {
		p = f.next()
	}
	f.procs = append(f.procs, p)
	return &ExecHandle{Proc: p, Argv: []string{"/bin/sh"}, Redact: []string{"hunter2-supersecret"}}, nil
}

func (f *fakeExecer) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.procs)
}

type execSink struct {
	mu   sync.Mutex
	outs []*agentpb.ExecOutput
}

func (s *execSink) send(_ context.Context, m *agentpb.AgentMessage) bool {
	if o := m.GetExecOutput(); o != nil {
		s.mu.Lock()
		s.outs = append(s.outs, o)
		s.mu.Unlock()
	}
	return true
}

// wait returns the stream's output so far and its final message, once there is one.
func (s *execSink) wait(t *testing.T, id string, timeout time.Duration) (string, *agentpb.ExecOutput) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		data, last := s.peek(id)
		if last != nil {
			return data, last
		}
		time.Sleep(5 * time.Millisecond)
	}
	data, _ := s.peek(id)
	t.Fatalf("stream %s did not end; output %q", id, data)
	return "", nil
}

func (s *execSink) peek(id string) (string, *agentpb.ExecOutput) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	var last *agentpb.ExecOutput
	for _, o := range s.outs {
		if o.GetStreamId() != id {
			continue
		}
		b.Write(o.GetData())
		if o.GetEof() {
			last = o
		}
	}
	return b.String(), last
}

func (s *execSink) waitData(t *testing.T, id, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if d, _ := s.peek(id); strings.Contains(d, want) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	d, _ := s.peek(id)
	t.Fatalf("output %q does not contain %q", d, want)
}

func newTestExec(ex Execer, l execLimits) (*execManager, *execSink) {
	s := &execSink{}
	if l.HangupGrace == 0 {
		l.HangupGrace = 50 * time.Millisecond
	}
	if l.DropGrace == 0 {
		l.DropGrace = 50 * time.Millisecond
	}
	return newExecManager(slog.New(slog.NewTextHandler(io.Discard, nil)), ex, l, s.send), s
}

func input(id, s string) *agentpb.ExecInput { return &agentpb.ExecInput{StreamId: id, Data: []byte(s)} }

func TestExecEchoRedactExit(t *testing.T) {
	ex := &fakeExecer{}
	m, s := newTestExec(ex, execLimits{})
	ctx := context.Background()
	m.start(ctx, "req_1", &agentpb.ExecStart{InstanceId: "ins_1", ContainerId: "c1", Cols: 100, Rows: 30})
	s.waitData(t, "req_1", "") // started
	waitReady(t, s, "req_1")
	m.input(input("req_1", "echo hunter2-"))
	m.input(input("req_1", "supersecret\r"))
	m.resize(&agentpb.ExecResize{StreamId: "req_1", Cols: 120, Rows: 40})
	s.waitData(t, "req_1", "echo ***\r")
	m.input(input("req_1", "exit 3\r"))
	data, last := s.wait(t, "req_1", 3*time.Second)
	if strings.Contains(data, "hunter2") {
		t.Fatalf("secret leaked: %q", data)
	}
	if last.GetExitCode() != 3 || last.GetErrorCode() != "" {
		t.Fatalf("last %+v", last)
	}
	p := ex.procs[0]
	p.mu.Lock()
	sizes := p.sizes
	p.mu.Unlock()
	if len(sizes) != 1 || sizes[0] != [2]int32{120, 40} {
		t.Fatalf("resizes %v", sizes)
	}
	if len(p.gotSignals()) != 0 {
		t.Fatalf("a normal exit sent signals %v", p.gotSignals())
	}
	waitGone(t, m, "req_1")
}

func waitReady(t *testing.T, s *execSink, id string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		for _, o := range s.outs {
			if o.GetStreamId() == id && o.GetShell() != "" {
				s.mu.Unlock()
				if o.GetShell() != "/bin/sh" {
					t.Fatalf("shell %q", o.GetShell())
				}
				return
			}
		}
		s.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("no ready message")
}

func waitGone(t *testing.T, m *execManager, id string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for m.lookup(id) != nil {
		if time.Now().After(deadline) {
			t.Fatal("session still registered")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestExecLimits(t *testing.T) {
	cases := []struct {
		name     string
		limits   execLimits
		proc     func() *fakeProc
		act      func(m *execManager, cancel context.CancelFunc)
		wantCode string
		wantSigs []syscall.Signal
		closed   bool
	}{
		{
			name: "close hangs up", act: func(m *execManager, _ context.CancelFunc) { m.close("req_1") },
			wantSigs: []syscall.Signal{syscall.SIGHUP},
		},
		{
			name: "close kills a process that ignores SIGHUP", proc: func() *fakeProc { p := newFakeProc(); p.ignoreHup = true; return p },
			act:      func(m *execManager, _ context.CancelFunc) { m.close("req_1") },
			wantSigs: []syscall.Signal{syscall.SIGHUP, syscall.SIGKILL},
		},
		{
			name: "unkillable process loses its connection", proc: func() *fakeProc { p := newFakeProc(); p.ignoreAll = true; return p },
			act:      func(m *execManager, _ context.CancelFunc) { m.close("req_1") },
			wantSigs: []syscall.Signal{syscall.SIGHUP, syscall.SIGKILL}, closed: true,
		},
		{
			name: "panel stream ends", act: func(_ *execManager, cancel context.CancelFunc) { cancel() },
			wantSigs: []syscall.Signal{syscall.SIGHUP},
		},
		{
			name: "idle timeout", limits: execLimits{Idle: 150 * time.Millisecond},
			act: func(*execManager, context.CancelFunc) {}, wantCode: execCodeIdle, wantSigs: []syscall.Signal{syscall.SIGHUP},
		},
		{
			name: "max duration", limits: execLimits{MaxDuration: 150 * time.Millisecond},
			act: func(m *execManager, _ context.CancelFunc) {
				// input keeps it from idling out but not past the maximum
				for i := 0; i < 5; i++ {
					m.input(input("req_1", "x"))
				}
			},
			wantCode: execCodeMaxDuration, wantSigs: []syscall.Signal{syscall.SIGHUP},
		},
		{
			name: "input too large", act: func(m *execManager, _ context.CancelFunc) {
				m.input(&agentpb.ExecInput{StreamId: "req_1", Data: make([]byte, maxExecInput+1)})
			},
			wantCode: execCodeInvalid, wantSigs: []syscall.Signal{syscall.SIGHUP},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ex := &fakeExecer{next: c.proc}
			m, s := newTestExec(ex, c.limits)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			m.start(ctx, "req_1", &agentpb.ExecStart{InstanceId: "ins_1", ContainerId: "c1"})
			waitReady(t, s, "req_1")
			c.act(m, cancel)
			_, last := s.wait(t, "req_1", 3*time.Second)
			if last.GetErrorCode() != c.wantCode {
				t.Fatalf("error_code %q, want %q (%s)", last.GetErrorCode(), c.wantCode, last.GetError())
			}
			p := ex.procs[0]
			if got := p.gotSignals(); len(got) != len(c.wantSigs) || (len(got) > 0 && got[len(got)-1] != c.wantSigs[len(c.wantSigs)-1]) {
				t.Fatalf("signals %v, want %v", got, c.wantSigs)
			}
			p.mu.Lock()
			closed := p.closed
			p.mu.Unlock()
			if !closed {
				t.Fatal("connection not closed")
			}
			if c.closed && last.GetExitCode() != -1 {
				t.Fatalf("exit code %d for a process still running", last.GetExitCode())
			}
			waitGone(t, m, "req_1")
		})
	}
}

func TestExecRefusals(t *testing.T) {
	t.Run("node limit", func(t *testing.T) {
		m, s := newTestExec(&fakeExecer{}, execLimits{MaxSessions: 1})
		ctx := context.Background()
		m.start(ctx, "req_1", &agentpb.ExecStart{InstanceId: "i", ContainerId: "c"})
		waitReady(t, s, "req_1")
		m.start(ctx, "req_2", &agentpb.ExecStart{InstanceId: "i", ContainerId: "c"})
		_, last := s.wait(t, "req_2", time.Second)
		if last.GetErrorCode() != execCodeLimit {
			t.Fatalf("%+v", last)
		}
		m.close("req_1")
		s.wait(t, "req_1", 3*time.Second)
		waitGone(t, m, "req_1")
		m.start(ctx, "req_3", &agentpb.ExecStart{InstanceId: "i", ContainerId: "c"})
		waitReady(t, s, "req_3") // the slot is free again
		m.close("req_3")
	})
	for _, c := range []struct {
		err  error
		code string
	}{
		{docker.ErrExecNotFound, execCodeNotFound},
		{docker.ErrNoShell, execCodeNoShell},
		{errors.New("daemon exploded with hunter2"), execCodeInternal},
	} {
		m, s := newTestExec(&fakeExecer{err: c.err}, execLimits{})
		m.start(context.Background(), "req_x", &agentpb.ExecStart{InstanceId: "i", ContainerId: "c"})
		_, last := s.wait(t, "req_x", time.Second)
		if last.GetErrorCode() != c.code || strings.Contains(last.GetError(), "hunter2") {
			t.Fatalf("%v: %+v", c.err, last)
		}
		waitGone(t, m, "req_x")
	}
	t.Run("no execer", func(t *testing.T) {
		m, s := newTestExec(nil, execLimits{})
		m.start(context.Background(), "req_n", &agentpb.ExecStart{InstanceId: "i", ContainerId: "c"})
		if _, last := s.wait(t, "req_n", time.Second); last.GetErrorCode() != execCodeUnavailable {
			t.Fatalf("%+v", last)
		}
	})
}

// Output is limited to Rate bytes per second after the burst, by not reading from the process.
func TestExecOutputRateLimit(t *testing.T) {
	ex := &fakeExecer{}
	m, s := newTestExec(ex, execLimits{Rate: 200 << 10, Burst: 16 << 10})
	m.start(context.Background(), "req_1", &agentpb.ExecStart{InstanceId: "i", ContainerId: "c"})
	waitReady(t, s, "req_1")
	start := time.Now()
	payload := strings.Repeat("y", 96<<10)
	done := make(chan struct{})
	go func() {
		_, _ = ex.procs[0].w.Write([]byte(payload)) // blocks while the agent does not read
		close(done)
	}()
	<-done
	s.waitData(t, "req_1", payload)
	if el := time.Since(start); el < 300*time.Millisecond {
		t.Fatalf("96 KiB at 200 KiB/s after a 16 KiB burst took only %v", el)
	}
	m.close("req_1")
	s.wait(t, "req_1", 3*time.Second)
}

// The dispatcher routes terminal messages without request ids and without CommandResults.
func TestDispatcherRoutesExec(t *testing.T) {
	sk := newSink()
	d := newTestDispatcher(t, &fakeRuntime{}, sk)
	ex := &fakeExecer{}
	d.exec = newExecManager(d.log, ex, execLimits{HangupGrace: 50 * time.Millisecond, DropGrace: 50 * time.Millisecond}, d.send)
	ctx := context.Background()
	d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "req_t", Cmd: &agentpb.PanelMessage_ExecStart{ExecStart: &agentpb.ExecStart{InstanceId: "i", ContainerId: "c"}}})
	deadline := time.Now().Add(3 * time.Second)
	for d.exec.lookup("req_t") == nil || ex.count() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("session not started")
		}
		time.Sleep(5 * time.Millisecond)
	}
	d.handle(ctx, ctx, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_ExecInput{ExecInput: input("req_t", "exit 0\r")}})
	deadline = time.Now().Add(3 * time.Second)
	for {
		sk.mu.Lock()
		var eof bool
		for _, m := range sk.msgs {
			if m.GetResult() != nil {
				sk.mu.Unlock()
				t.Fatal("terminal messages must not produce CommandResults")
			}
			eof = eof || m.GetExecOutput().GetEof()
		}
		sk.mu.Unlock()
		if eof {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no eof")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
