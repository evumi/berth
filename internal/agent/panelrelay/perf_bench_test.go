package panelrelay

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{
		conns:  make(chan net.Conn, 64),
		closed: make(chan struct{}),
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 18091} }

func (l *pipeListener) DialContext(_ context.Context, _, _ string) (net.Conn, error) {
	c1, c2 := net.Pipe()
	select {
	case l.conns <- c2:
		return c1, nil
	case <-l.closed:
		_ = c1.Close()
		_ = c2.Close()
		return nil, net.ErrClosed
	}
}

func BenchmarkPanelRelayLoopbackProxy(b *testing.B) {
	ln := newPipeListener()
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == testHealth {
				w.WriteHeader(http.StatusOK)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true}`)
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		_ = srv.Close()
		_ = ln.Close()
	}()

	var dials atomic.Int64
	dialFn := func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		return ln.DialContext(ctx, network, addr)
	}

	r := New(Config{
		Log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		ProbeInterval: time.Hour,
	})
	// Keep all production Transport settings (DisableKeepAlives, MaxIdleConns, etc.) intact;
	// only replace DialContext with our in-memory loopback pipe so it runs cleanly without OS port binds.
	rt := r.proxy.Transport.(*relayTransport)
	tr := rt.base.(*http.Transport)
	tr.DialContext = dialFn
	defer tr.CloseIdleConnections()

	if err := r.Apply(&agentpb.PanelRelay{Backends: []string{"http://127.0.0.1:18091"}, HealthPath: testHealth}); err != nil {
		b.Fatal(err)
	}
	r.setHealth(context.Background(), r.backends[0], true)

	// Warm one request.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://panel.example.com/api/v1/services", nil)
	r.proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		b.Fatalf("warmup status=%d body=%s", rec.Code, rec.Body.String())
	}
	dials.Store(0)

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "http://panel.example.com/api/v1/services", nil)
		r.proxy.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("status=%d", rec.Code)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(dials.Load())/float64(b.N), "dials/op")
}

func TestRelayKeepAliveFailoverAndAtomicFastPath(t *testing.T) {
	lnA := newPipeListener()
	lnB := newPipeListener()
	var hitsA, hitsB atomic.Int32
	srvA := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsA.Add(1)
		_, _ = io.WriteString(w, "A")
	})}
	srvB := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsB.Add(1)
		_, _ = io.WriteString(w, "B")
	})}
	go func() { _ = srvA.Serve(lnA) }()
	go func() { _ = srvB.Serve(lnB) }()
	defer func() { _ = srvA.Close(); _ = lnA.Close(); _ = srvB.Close(); _ = lnB.Close() }()

	var dialsA, dialsB atomic.Int32
	r := New(Config{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), ProbeInterval: time.Hour})
	tr := r.proxy.Transport.(*relayTransport).base.(*http.Transport)
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		switch addr {
		case "127.0.0.1:18101":
			dialsA.Add(1)
			return lnA.DialContext(ctx, network, addr)
		case "127.0.0.1:18102":
			dialsB.Add(1)
			return lnB.DialContext(ctx, network, addr)
		default:
			return nil, &net.OpError{Op: "dial", Net: network, Err: net.ErrClosed}
		}
	}
	defer tr.CloseIdleConnections()

	if err := r.Apply(&agentpb.PanelRelay{
		Backends:   []string{"http://127.0.0.1:18101", "http://127.0.0.1:18102"},
		HealthPath: testHealth,
	}); err != nil {
		t.Fatal(err)
	}
	r.setHealth(context.Background(), r.backends[0], true)
	r.setHealth(context.Background(), r.backends[1], true)

	doReq := func() (int, string) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "http://panel.example.com/x", nil)
		r.proxy.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}

	// Multiple healthy requests reuse the single keep-alive connection to A.
	for range 5 {
		if code, body := doReq(); code != 200 || body != "A" {
			t.Fatalf("got %d %q, want 200 A", code, body)
		}
	}
	if dialsA.Load() != 1 || hitsA.Load() != 5 || hitsB.Load() != 0 {
		t.Fatalf("dialsA=%d hitsA=%d hitsB=%d", dialsA.Load(), hitsA.Load(), hitsB.Load())
	}

	// Mark A unhealthy -> idle conns closed, traffic moves cleanly to B.
	r.setHealth(context.Background(), r.backends[0], false)
	if code, body := doReq(); code != 200 || body != "B" {
		t.Fatalf("after failover: got %d %q, want 200 B", code, body)
	}
	if hitsB.Load() != 1 || dialsB.Load() != 1 {
		t.Fatalf("hitsB=%d dialsB=%d", hitsB.Load(), dialsB.Load())
	}
}
