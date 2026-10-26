package agentsrv

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

type fakeConnStream struct {
	grpc.ServerStream
	mu   sync.Mutex
	sent []*agentpb.PanelMessage
	err  error
}

func (f *fakeConnStream) Send(m *agentpb.PanelMessage) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.sent = append(f.sent, m)
	return nil
}

func (f *fakeConnStream) Recv() (*agentpb.AgentMessage, error) { return nil, io.EOF }

func (f *fakeConnStream) msgs() []*agentpb.PanelMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*agentpb.PanelMessage(nil), f.sent...)
}

func newExecRegistry(t *testing.T, nodes ...string) (*Registry, map[string]*conn, map[string]*fakeConnStream) {
	t.Helper()
	r := newRegistry(nil, slog.New(slog.NewTextHandler(io.Discard, nil)), 0)
	conns := map[string]*conn{}
	streams := map[string]*fakeConnStream{}
	for _, n := range nodes {
		fs := &fakeConnStream{}
		c := &conn{nodeID: n, stream: fs, done: make(chan struct{}), cancel: func() {}}
		r.register(c)
		conns[n], streams[n] = c, fs
	}
	return r, conns, streams
}

func drain(t *testing.T, s core.TerminalSession) []core.TerminalEvent {
	t.Helper()
	var out []core.TerminalEvent
	timeout := time.After(3 * time.Second)
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok {
				return out
			}
			out = append(out, ev)
		case <-timeout:
			t.Fatal("session did not end")
		}
	}
}

func TestOpenExecOffline(t *testing.T) {
	r, _, _ := newExecRegistry(t)
	if _, err := r.OpenTerminal(context.Background(), "node_x", core.TerminalRequest{InstanceID: "i"}); !errors.Is(err, ErrNodeOffline) {
		t.Fatalf("err %v", err)
	}
}

func TestOpenExecRelay(t *testing.T) {
	r, _, streams := newExecRegistry(t, "node_a", "node_b")
	sess, err := r.OpenTerminal(context.Background(), "node_a", core.TerminalRequest{InstanceID: "ins_1", ContainerID: "c1", Cols: 90, Rows: 20})
	if err != nil {
		t.Fatal(err)
	}
	s := sess.(*ExecStream)
	sent := streams["node_a"].msgs()
	if len(sent) != 1 || sent[0].GetRequestId() != s.ID() || sent[0].GetExecStart().GetInstanceId() != "ins_1" ||
		sent[0].GetExecStart().GetCols() != 90 || sent[0].GetExecStart().GetRows() != 20 || len(sent[0].GetExecStart().GetArgv()) != 0 {
		t.Fatalf("sent %v", sent)
	}
	if err := sess.Input([]byte("ls\r")); err != nil {
		t.Fatal(err)
	}
	if err := sess.Resize(100, 30); err != nil {
		t.Fatal(err)
	}
	sent = streams["node_a"].waitMsgs(t, 3)
	if string(sent[1].GetExecInput().GetData()) != "ls\r" || sent[1].GetExecInput().GetStreamId() != s.ID() ||
		sent[2].GetExecResize().GetCols() != 100 || sent[2].GetExecResize().GetStreamId() != s.ID() {
		t.Fatalf("sent %v", sent)
	}

	// another node cannot write into this terminal
	r.deliverExec("node_b", &agentpb.ExecOutput{StreamId: s.ID(), Data: []byte("forged"), Eof: true})
	r.deliverExec("node_a", &agentpb.ExecOutput{StreamId: s.ID(), Shell: "/bin/sh"})
	r.deliverExec("node_a", &agentpb.ExecOutput{StreamId: s.ID(), Data: []byte("hello")})
	r.deliverExec("node_a", &agentpb.ExecOutput{StreamId: s.ID(), Eof: true, ExitCode: 2})
	evs := drain(t, sess)
	if len(evs) != 2 || !evs[0].Started || evs[0].Shell != "/bin/sh" || string(evs[1].Data) != "hello" {
		t.Fatalf("events %+v", evs)
	}
	if end := sess.End(); end.ExitCode != 2 || end.Code != "" {
		t.Fatalf("end %+v", end)
	}
	if err := sess.Input([]byte("x")); err == nil {
		t.Fatal("input after the end")
	}
	if r.execs.get(s.ID()) != nil {
		t.Fatal("stream still routed")
	}
	sess.Close() // after the end: no ExecClose, no wait
	if n := len(streams["node_a"].msgs()); n != 3 {
		t.Fatalf("%d messages sent", n)
	}
}

func TestOpenExecNodeDisconnects(t *testing.T) {
	r, conns, _ := newExecRegistry(t, "node_a")
	sess, err := r.OpenTerminal(context.Background(), "node_a", core.TerminalRequest{InstanceID: "i"})
	if err != nil {
		t.Fatal(err)
	}
	close(conns["node_a"].done)
	drain(t, sess)
	if end := sess.End(); end.Code != "node_offline" || end.ExitCode != -1 {
		t.Fatalf("end %+v", end)
	}
}

func TestOpenExecOverflow(t *testing.T) {
	r, _, streams := newExecRegistry(t, "node_a")
	sess, _ := r.OpenTerminal(context.Background(), "node_a", core.TerminalRequest{InstanceID: "i"})
	id := sess.(*ExecStream).ID()
	for i := 0; i < execBuffer+1; i++ {
		r.deliverExec("node_a", &agentpb.ExecOutput{StreamId: id, Data: []byte("x")})
	}
	drain(t, sess)
	if end := sess.End(); end.Code != "output_overflow" {
		t.Fatalf("end %+v", end)
	}
	last := streams["node_a"].waitMsgs(t, 2)
	if last[len(last)-1].GetExecClose().GetStreamId() != id {
		t.Fatal("agent was not told to close")
	}
}

func TestOpenExecCloseWaitsForExit(t *testing.T) {
	r, _, streams := newExecRegistry(t, "node_a")
	sess, _ := r.OpenTerminal(context.Background(), "node_a", core.TerminalRequest{InstanceID: "i"})
	id := sess.(*ExecStream).ID()
	go func() {
		for {
			ms := streams["node_a"].msgs()
			if ms[len(ms)-1].GetExecClose() != nil {
				// output during the hangup is dropped, the exit status is kept
				r.deliverExec("node_a", &agentpb.ExecOutput{StreamId: id, Data: []byte("bye")})
				r.deliverExec("node_a", &agentpb.ExecOutput{StreamId: id, Eof: true, ExitCode: 129})
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	sess.Close()
	evs := drain(t, sess)
	if len(evs) != 0 || sess.End().ExitCode != 129 {
		t.Fatalf("events %v end %+v", evs, sess.End())
	}

	// no answer from the agent: Close gives up after execCloseWait
	old := execCloseWait
	execCloseWait = 50 * time.Millisecond
	defer func() { execCloseWait = old }()
	sess2, _ := r.OpenTerminal(context.Background(), "node_a", core.TerminalRequest{InstanceID: "i"})
	sess2.Close()
	sess2.Close()
	if end := sess2.End(); end.ExitCode != -1 {
		t.Fatalf("end %+v", end)
	}
}

// Over the real gRPC stream: ExecStart reaches the agent and its ExecOutput is routed back.
func TestExecOverGRPC(t *testing.T) {
	h := newHarness(t, Config{})
	ctx := context.Background()
	token, _, _, err := h.srv.CreateJoinToken(ctx, false, "u")
	if err != nil {
		t.Fatal(err)
	}
	e, err := h.enroll(token)
	if err != nil {
		t.Fatal(err)
	}
	a, err := h.connect(e, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer a.cancel()
	waitFor(t, "connected", func() bool { return h.srv.Registry().Connected(e.id) })
	sess, err := h.srv.Registry().OpenTerminal(ctx, e.id, core.TerminalRequest{InstanceID: "ins_1", ContainerID: "c1", Argv: []string{"/bin/sh"}})
	if err != nil {
		t.Fatal(err)
	}
	var start *agentpb.PanelMessage
	for start == nil {
		m, err := a.stream.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if m.GetExecStart() != nil {
			start = m
		}
	}
	if start.GetExecStart().GetInstanceId() != "ins_1" || start.GetExecStart().GetArgv()[0] != "/bin/sh" {
		t.Fatalf("start %v", start)
	}
	id := start.GetRequestId()
	for _, o := range []*agentpb.ExecOutput{{StreamId: id, Shell: "/bin/sh"}, {StreamId: id, Data: []byte("$ ")}, {StreamId: id, Eof: true, ExitCode: 0}} {
		if err := a.stream.Send(&agentpb.AgentMessage{Msg: &agentpb.AgentMessage_ExecOutput{ExecOutput: o}}); err != nil {
			t.Fatal(err)
		}
	}
	evs := drain(t, sess)
	if len(evs) != 2 || !evs[0].Started || string(evs[1].Data) != "$ " || sess.End().ExitCode != 0 {
		t.Fatalf("events %+v end %+v", evs, sess.End())
	}
}
