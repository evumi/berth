package agent

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
)

// The panel closes a job's log when its result arrives, so the output must be there by then.
func TestResultFollowsTheOutputOfItsCommand(t *testing.T) {
	p := newReconnectPanel(t)
	addr := startPanel(t, p)
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	if err := Enroll(ctx, addr, "join-123", fingerprint(p.ca.cert.Raw), dir, "h1"); err != nil {
		t.Fatal(err)
	}
	const lines = 200
	rt := &fakeJobs{fakeRuntime: &fakeRuntime{}, lines: strings.Split(strings.Repeat("line ", lines-1)+"line", " ")}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = Run(ctx, Config{PanelAddr: addr, DataDir: dir, Version: "test", Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			HeartbeatInterval: 20 * time.Millisecond, ReconnectMin: 20 * time.Millisecond, ReconnectMax: 100 * time.Millisecond},
			Deps{Runtime: rt, Builder: fakeBuilder{}, MeshExec: noTailscale{}})
	}()
	t.Cleanup(func() { cancel(); <-done })
	s := <-p.sessions
	for k := range 20 {
		id := fmt.Sprintf("job-%d", k)
		if err := s.stream.Send(jobMsg(id, id)); err != nil {
			t.Fatal(err)
		}
		got := 0
		for finished := false; !finished; {
			select {
			case m := <-s.in:
				if l := m.GetLog(); l.GetStreamId() == id && len(l.GetData()) > 0 {
					got += strings.Count(string(l.GetData()), "\n")
				}
				finished = m.GetResult().GetRequestId() == id
			case <-time.After(10 * time.Second):
				t.Fatal("no result")
			}
		}
		if got != lines {
			t.Fatalf("%s: %d of %d lines arrived before the result", id, got, lines)
		}
	}
}

type fakeLogs struct {
	*fakeRuntime
	lines []docker.LogLine
}

func (f *fakeLogs) Logs(_ context.Context, _ *agentpb.StreamLogs, emit func(docker.LogLine)) error {
	for _, l := range f.lines {
		emit(l)
	}
	return nil
}

// The panel stores a chunk's time for its lines and resumes after the newest one it has.
func TestContainerLogLinesKeepTheirOwnTime(t *testing.T) {
	f := &fakeLogs{fakeRuntime: &fakeRuntime{}}
	base := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	for i := range 50 {
		f.lines = append(f.lines, docker.LogLine{InstanceID: "i1", At: base.Add(time.Duration(i) * time.Second),
			Stderr: i%2 == 1, Data: fmt.Appendf(nil, "line %d\n", i)})
	}
	s := newSink()
	d := &dispatcher{rt: f, send: s.send}
	d.streamLogs(context.Background(), "s", &agentpb.StreamLogs{InstanceId: "i1"})
	if len(s.msgs) != len(f.lines)+1 || !s.msgs[len(f.lines)].GetLog().GetEof() {
		t.Fatalf("%d messages, want %d lines and an end of stream", len(s.msgs), len(f.lines))
	}
	for i, want := range f.lines {
		l := s.msgs[i].GetLog()
		if l.GetAtUnixNano() != want.At.UnixNano() || string(l.GetData()) != string(want.Data) || l.GetStderr() != want.Stderr || l.GetInstanceId() != "i1" {
			t.Fatalf("chunk %d = %v, want %+v", i, l, want)
		}
	}
}

func TestBuildLogBatcherJoinsLines(t *testing.T) {
	var got []string
	b := &buildLogBatcher{emit: func(p []byte) { got = append(got, string(p)) }}
	b.Add([]byte("a\n"))
	b.Add([]byte("b\n"))
	b.Close()
	b.Add([]byte("late\n"))
	if len(got) != 1 || got[0] != "a\nb\n" {
		t.Fatalf("got %q", got)
	}
}

// The end of stream is sent after Close, so Close must wait for a batch the timer is sending.
func TestBuildLogBatcherCloseWaitsForTheTimer(t *testing.T) {
	sending, release := make(chan struct{}), make(chan struct{})
	b := &buildLogBatcher{emit: func([]byte) { close(sending); <-release }}
	b.Add([]byte("last line\n"))
	<-sending
	closed := make(chan struct{})
	go func() { b.Close(); close(closed) }()
	select {
	case <-closed:
		t.Error("Close returned while a batch was still being sent")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	<-closed
}
