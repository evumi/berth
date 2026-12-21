package tcpstat

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/credentials"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type fakeConn struct{ net.Conn }

func (fakeConn) LocalAddr() net.Addr { return &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 1000} }
func (fakeConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.ParseIP("198.51.100.2"), Port: 443}
}

type rig struct {
	tr    *Tracker
	clock *fakeClock
	logs  *bytes.Buffer
	info  Info
	err   error
	conn  net.Conn
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{clock: &fakeClock{t: time.Unix(1000, 0)}, logs: &bytes.Buffer{}, conn: fakeConn{}}
	r.info = Info{State: "established"}
	r.tr = NewTracker(slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			return slog.Attr{}
		}
		return a
	}})), Options{
		Read: func(net.Conn) (Info, error) { return r.info, r.err },
		Now:  r.clock.Now,
	})
	r.tr.track("k", r.conn)
	return r
}

func (r *rig) step(d time.Duration, i Info) {
	r.clock.Add(d)
	r.info = i
	r.tr.sample()
}

func TestStallLifecycle(t *testing.T) {
	stalled := Info{State: "established", Unacked: 3, Retransmits: 2, RTO: 800 * time.Millisecond}
	tests := []struct {
		name  string
		recv  time.Duration // LastDataRecv while stalled
		hint  string
		first Info
	}{
		{"peer data still arrives", 100 * time.Millisecond, "our packets toward the peer are lost", Info{State: "established", Unacked: 3, Retransmits: 1}},
		{"silence from the peer", 30 * time.Second, "nothing has arrived from the peer since the stall began", Info{State: "established", Unacked: 3, Retransmits: 1}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.step(time.Second, Info{State: "established"})
			r.step(time.Second, tc.first) // first retransmission: the estimated start
			if r.logs.Len() != 0 {
				t.Fatalf("logged before the stall: %s", r.logs)
			}
			s := stalled
			s.LastDataRecv = tc.recv
			r.step(4*time.Second, s)
			out := r.logs.String()
			for _, want := range []string{"level=WARN", "tcp: sent data not acknowledged", "key=k", "local=192.0.2.1:1000", "remote=198.51.100.2:443", "tcp.state=established", "tcp.unacked=3", "tcp.retrans=2", tc.hint} {
				if !strings.Contains(out, want) {
					t.Errorf("missing %q in %s", want, out)
				}
			}
			// A further sample of the same stall logs nothing.
			r.logs.Reset()
			r.step(time.Second, s)
			if r.logs.Len() != 0 {
				t.Errorf("per-sample log: %s", r.logs)
			}
			attrs := r.tr.Attrs("k")
			if len(attrs) != 1 || !strings.Contains(groupText(attrs), "stalled_for=5s") {
				t.Errorf("attrs during stall: %s", groupText(attrs))
			}
			r.step(time.Second, Info{State: "established", Unacked: 1})
			out = r.logs.String()
			for _, want := range []string{"level=INFO", "tcp: acknowledgements resumed", "tcp.stalled_for=6s"} {
				if !strings.Contains(out, want) {
					t.Errorf("missing %q in %s", want, out)
				}
			}
			if g := groupText(r.tr.Attrs("k")); !strings.Contains(g, "stalled_for=6s") {
				t.Errorf("attrs after recovery: %s", g)
			}
		})
	}
}

// TCP_USER_TIMEOUT: the kernel drops a connection whose data stayed unacknowledged and empties
// its send queue. That is not a recovery, and the sample before it is the one worth keeping.
func TestAbortedByTheKernelWhileStalled(t *testing.T) {
	r := newRig(t)
	r.step(time.Second, Info{State: "established", Unacked: 3, Retransmits: 1, LastDataRecv: 20 * time.Second})
	r.step(2*time.Second, Info{State: "established", Unacked: 3, Retransmits: 3, LastDataRecv: 22 * time.Second})
	r.logs.Reset()
	r.step(8*time.Second, Info{State: "close"})
	out := r.logs.String()
	if strings.Contains(out, "resumed") {
		t.Fatalf("an abort read as a recovery: %s", out)
	}
	for _, want := range []string{"level=WARN", "tcp: connection ended while its data was unacknowledged", "tcp.end_state=close", "tcp.unacked=3", "tcp.retrans=3", "tcp.stalled_for=10s", "nothing has arrived from the peer"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %s", want, out)
		}
	}
	r.logs.Reset()
	r.err = errors.New("use of closed network connection")
	r.step(time.Second, Info{})
	if r.logs.Len() != 0 {
		t.Errorf("logged the close twice: %s", r.logs)
	}
	if g := groupText(r.tr.Attrs("k")); !strings.Contains(g, "state=established") || !strings.Contains(g, "unacked=3") ||
		!strings.Contains(g, "end_state=close") || !strings.Contains(g, "closed=true") {
		t.Errorf("attrs %s", g)
	}
}

// The panel hears from an agent every ten seconds: a stall can begin in a quiet moment and the
// agent's next heartbeat, arriving without acknowledging the panel's data, is what tells the
// direction.
func TestPeerDataLaterInTheStall(t *testing.T) {
	r := newRig(t)
	r.step(time.Second, Info{State: "established", Unacked: 2, Retransmits: 1, LastDataRecv: 6 * time.Second})
	r.step(2*time.Second, Info{State: "established", Unacked: 2, Retransmits: 2, LastDataRecv: 8 * time.Second})
	if !strings.Contains(r.logs.String(), "nothing has arrived from the peer since the stall began") {
		t.Fatalf("entry hint: %s", r.logs)
	}
	r.step(3*time.Second, Info{State: "established", Unacked: 2, Retransmits: 3, LastDataRecv: 500 * time.Millisecond})
	if g := groupText(r.tr.Attrs("k")); !strings.Contains(g, "our packets toward the peer are lost") {
		t.Errorf("attrs %s", g)
	}
}

func TestClosedWhileStalled(t *testing.T) {
	r := newRig(t)
	r.step(time.Second, Info{State: "established", Unacked: 2, Retransmits: 2})
	r.err = errors.New("use of closed network connection")
	r.step(3*time.Second, Info{})
	out := r.logs.String()
	for _, want := range []string{"level=WARN", "tcp: connection closed while its data was unacknowledged", "tcp.stalled_for=3s", "tcp.closed=true", "tcp.unacked=2"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %s", want, out)
		}
	}
	// Sampling stops: no further reads or logs.
	r.logs.Reset()
	r.step(time.Second, Info{})
	if r.logs.Len() != 0 {
		t.Errorf("logged after close: %s", r.logs)
	}
}

func TestSampleErrorWithoutStallIsSilent(t *testing.T) {
	r := newRig(t)
	r.err = errors.ErrUnsupported
	r.step(time.Second, Info{})
	if r.logs.Len() != 0 {
		t.Errorf("logged: %s", r.logs)
	}
	if a := r.tr.Attrs("k"); a != nil {
		t.Errorf("attrs without a sample: %v", a)
	}
}

func TestAttrsNewestOfSeveral(t *testing.T) {
	r := newRig(t)
	r.step(time.Second, Info{State: "established", Unacked: 1})
	r.tr.track("k", fakeConn{})
	r.step(time.Second, Info{State: "close_wait", Lost: 7})
	g := groupText(r.tr.Attrs("k"))
	if !strings.Contains(g, "state=close_wait") || !strings.Contains(g, "lost=7") || !strings.Contains(g, "sampled=0s") || !strings.Contains(g, "closed=false") {
		t.Errorf("attrs: %s", g)
	}
	if r.tr.Attrs("other") != nil {
		t.Error("attrs for an unknown key")
	}
	for range 6 {
		r.tr.track("k", fakeConn{})
	}
	if n := len(r.tr.entries["k"]); n != maxPerKey {
		t.Errorf("entries kept = %d, want %d", n, maxPerKey)
	}
}

func TestRetention(t *testing.T) {
	r := newRig(t)
	r.step(time.Second, Info{State: "established"})
	r.err = errors.New("closed")
	r.step(time.Second, Info{})
	if r.tr.Attrs("k") == nil {
		t.Fatal("closed connection's last sample should stay available")
	}
	if g := groupText(r.tr.Attrs("k")); !strings.Contains(g, "closed=true") {
		t.Errorf("attrs: %s", g)
	}
	r.step(time.Minute, Info{})
	if r.tr.Attrs("k") == nil {
		t.Fatal("dropped before Retain")
	}
	r.step(90*time.Second, Info{})
	if r.tr.Attrs("k") != nil {
		t.Error("kept past Retain")
	}
}

type fakeCreds struct {
	credentials.TransportCredentials
	ai  credentials.AuthInfo
	err error
}

func (f *fakeCreds) ClientHandshake(_ context.Context, _ string, c net.Conn) (net.Conn, credentials.AuthInfo, error) {
	return c, f.ai, f.err
}
func (f *fakeCreds) ServerHandshake(c net.Conn) (net.Conn, credentials.AuthInfo, error) {
	return c, f.ai, f.err
}
func (f *fakeCreds) Clone() credentials.TransportCredentials { c := *f; return &c }

func TestCredentialsPassThrough(t *testing.T) {
	ai := &credentials.TLSInfo{State: tls.ConnectionState{ServerName: "example.com"}}
	for _, tc := range []struct {
		name string
		err  error
	}{{"ok", nil}, {"handshake error", errors.New("bad cert")}} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.tr.entries = map[string][]*entry{}
			creds := r.tr.Credentials(&fakeCreds{ai: ai, err: tc.err}, func(c net.Conn) string { return c.RemoteAddr().String() })
			raw := fakeConn{}
			gotC, gotAI, err := creds.ServerHandshake(raw)
			if !errors.Is(err, tc.err) || gotC != net.Conn(raw) || gotAI != credentials.AuthInfo(ai) {
				t.Fatalf("handshake changed: %v %v %v", gotC, gotAI, err)
			}
			if _, ok := gotAI.(*credentials.TLSInfo); !ok {
				t.Errorf("auth info type %T", gotAI)
			}
			_, _, err = creds.Clone().ClientHandshake(context.Background(), "example.com", raw)
			if !errors.Is(err, tc.err) {
				t.Errorf("client handshake err = %v", err)
			}
			want := 0
			if tc.err == nil {
				want = 2 // the clone tracks into the same tracker
			}
			if n := len(r.tr.entries["198.51.100.2:443"]); n != want {
				t.Errorf("tracked %d, want %d", n, want)
			}
		})
	}
}

func TestNilTracker(t *testing.T) {
	var tr *Tracker
	tr.Run(context.Background())
	if tr.Attrs("k") != nil {
		t.Error("nil tracker attrs")
	}
	c := &fakeCreds{}
	if tr.Credentials(c, nil) != credentials.TransportCredentials(c) {
		t.Error("nil tracker must return the credentials unchanged")
	}
}

func groupText(attrs []any) string {
	var b bytes.Buffer
	h := slog.NewTextHandler(&b, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey || a.Key == slog.LevelKey || a.Key == slog.MessageKey {
			return slog.Attr{}
		}
		return a
	}})
	rec := slog.NewRecord(time.Time{}, slog.LevelInfo, "", 0)
	rec.Add(attrs...)
	_ = h.Handle(context.Background(), rec)
	return b.String()
}
