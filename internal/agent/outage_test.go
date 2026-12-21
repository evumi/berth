package agent

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/evumi/berth/internal/agent/mesh"
	"github.com/evumi/berth/internal/agentpb"
)

func TestOutageProbeThrottle(t *testing.T) {
	var o outage
	t0 := time.Unix(1_000_000, 0)
	o.begin(t0, errors.New("recv: rpc error: code = Unavailable desc = connection timed out"))
	var probed []int
	for i := range 10 {
		if o.failedRound(t0.Add(time.Duration(i)*5*time.Second), errors.New("no panel address ready within 10s")) {
			probed = append(probed, o.rounds)
		}
	}
	// The first three rounds, then once a minute.
	if want := []int{1, 2, 3}; len(probed) != 3 || probed[0] != want[0] || probed[2] != want[2] {
		t.Fatalf("probed rounds %v", probed)
	}
	if !o.failedRound(t0.Add(2*time.Minute), nil) {
		t.Fatal("no probe a minute after the last one")
	}
	attrs := o.restoredAttrs(t0.Add(12*time.Minute + 26*time.Second))
	m := map[string]any{}
	for i := 0; i < len(attrs); i += 2 {
		m[attrs[i].(string)] = attrs[i+1]
	}
	if m["down"] != 12*time.Minute+26*time.Second || m["failed_rounds"] != 11 ||
		!strings.Contains(m["cause"].(string), "connection timed out") || !strings.Contains(m["first_err"].(string), "no panel address ready") {
		t.Fatalf("restored attrs %v", m)
	}
}

func TestProbeAddrsClassifies(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refused := closed.Addr().String()
	closed.Close()
	const blackhole = "192.0.2.1:7001" // TEST-NET-1; the fake dialer never answers it
	var d net.Dialer
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == blackhole {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return d.DialContext(ctx, network, addr)
	}
	start := time.Now()
	got := probeAddrs(context.Background(), dial, []string{ln.Addr().String(), refused, blackhole},
		func(string) string { return "TRANSIENT_FAILURE" })
	if el := time.Since(start); el > outageProbeBudget+time.Second {
		t.Fatalf("probes not in parallel: %v", el)
	}
	want := []string{"ok", "refused", "timeout"}
	for i, p := range got {
		if p.TCP != want[i] || p.Grpc != "TRANSIENT_FAILURE" {
			t.Fatalf("probe %d: %+v, want tcp %s", i, p, want[i])
		}
	}
}

func TestClassifyDialNamesDNSFirst(t *testing.T) {
	// A resolver timeout is both a DNSError and a net.Error timeout.
	err := &net.OpError{Op: "dial", Err: &net.DNSError{Err: "i/o timeout", Name: "panel.example", IsTimeout: true}}
	if got := classifyDial(err); got != "dns" {
		t.Fatalf("resolver timeout classified %q", got)
	}
	if got := classifyDial(context.DeadlineExceeded); got != "timeout" {
		t.Fatal(got)
	}
}

// A stream that opens but is never adopted (no HelloAck: the panel refuses or fails it) does
// not close the outage; the next adopted one does, with the whole duration.
func TestOutageClosesOnlyOnAdoption(t *testing.T) {
	logs := &syncBuffer{}
	a := &agent{log: slog.New(slog.NewTextHandler(logs, nil)), endpoints: &panelEndpoints{}}
	var o outage
	t0 := time.Now().Add(-5 * time.Minute)
	o.begin(t0, errors.New("recv: connection timed out"))
	o.failedRound(t0.Add(10*time.Second), errors.New("no panel address ready"))
	var adopted atomic.Bool
	a.restoredLogger(context.Background(), o, "10.0.0.1:7001", &adopted) // never called: not adopted
	o.streamFailed(errors.New("connect: Unavailable"))
	if strings.Contains(logs.String(), "reachable again") || o.start != t0 {
		t.Fatalf("an unadopted stream closed the outage: %+v\n%s", o, logs.String())
	}
	var adopted2 atomic.Bool
	f := a.restoredLogger(context.Background(), o, "10.0.0.1:7001", &adopted2)
	f()
	f() // a takeover stream's ack must not log twice
	out := logs.String()
	if strings.Count(out, "panel reachable again") != 1 || !strings.Contains(out, "down=5m") || !strings.Contains(out, `last_err="connect: Unavailable"`) || !adopted2.Load() {
		t.Fatalf("restored record:\n%s", out)
	}
}

type statusExec struct{ out string }

func (e statusExec) Run(_ context.Context, _ string, args []string, _ []string) ([]byte, error) {
	return []byte(e.out), nil
}

func TestProbeMeshPicksControlPeer(t *testing.T) {
	j := &mesh.Joiner{Exec: statusExec{out: `{"BackendState":"Running","Health":["could not connect to the 'Tokyo' relay server"],
		"Self":{"Relay":"sin","TailscaleIPs":["100.64.0.2"]},
		"Peer":{"a":{"HostName":"seoul","TailscaleIPs":["100.64.0.3"],"Online":true,"CurAddr":"1.2.3.4:41641"},
		        "b":{"HostName":"us","TailscaleIPs":["100.64.0.1"],"Online":false,"Relay":"sfo"}}}`}}
	mp := probeMesh(context.Background(), j, "100.64.0.1")
	if !mp.ControlFound || mp.ControlOnline || mp.ControlCurAddr != "" || mp.ControlRelay != "sfo" || mp.Self != "sin" ||
		mp.Backend != "Running" || len(mp.Health) != 1 {
		t.Fatalf("%+v", mp)
	}
}

// syncBuffer is a log sink the agent writes to from several goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// ack adopts the session as the real panel does (agentsrv sends HelloAck on every stream).
func ack(t *testing.T, s *panelSession) {
	t.Helper()
	if err := s.stream.Send(&agentpb.PanelMessage{RequestId: "ack", Cmd: &agentpb.PanelMessage_HelloAck{HelloAck: &agentpb.HelloAck{}}}); err != nil {
		t.Fatal(err)
	}
}

// A panel outage leaves a trail: the stream end with how long it lasted, a diagnostics record
// per probed round (the panel port refuses), and one record when the panel is back that says
// how long it was down and why.
func TestPanelOutageIsLogged(t *testing.T) {
	p := newReconnectPanel(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	stop := servePanelOn(t, p, ln)
	logs := &syncBuffer{}
	enrolledAgent(t, p, addr, Config{ReconnectMin: 20 * time.Millisecond, ReconnectMax: time.Second, DialBudget: 200 * time.Millisecond,
		Logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}, nil)
	waitHello(t, p, 10*time.Second)
	ack(t, <-p.sessions)
	// The ack is handled asynchronously: ending the stream before the agent adopted it would log
	// adopted=false.
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end) && !strings.Contains(logs.String(), "panel adopted the stream"); {
		time.Sleep(10 * time.Millisecond)
	}

	stop()
	time.Sleep(time.Second)
	ln, err = net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	servePanelOn(t, p, ln)
	waitHello(t, p, 5*time.Second)
	ack(t, <-p.sessions)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(logs.String(), "panel reachable again") {
		time.Sleep(20 * time.Millisecond)
	}
	out := logs.String()
	for _, want := range []string{
		`msg="panel stream ended, reconnecting"`, "lasted=", "adopted=true",
		`msg="panel unreachable: diagnostics"`, addr + ".tcp=refused",
		`msg="panel reachable again"`, "failed_rounds=", "cause=",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("log lacks %q:\n%s", want, out)
		}
	}
}

// The diagnostic probes the live list only: a retired address no longer costs its budget.
func TestLogOutageProbeSkipsRetired(t *testing.T) {
	logs := &syncBuffer{}
	ep := &panelEndpoints{retired: []string{"127.0.0.1:1"}}
	a := &agent{log: slog.New(slog.NewTextHandler(logs, nil)), endpoints: ep, conns: &panelConns{conns: map[string]*grpc.ClientConn{}}}
	a.logOutageProbe(context.Background(), outage{start: time.Now()}, []string{"127.0.0.1:1", "127.0.0.1:2"}, "")
	out := logs.String()
	if strings.Contains(out, "127.0.0.1:1.") || !strings.Contains(out, "127.0.0.1:2.tcp") {
		t.Fatalf("probe record:\n%s", out)
	}
}
