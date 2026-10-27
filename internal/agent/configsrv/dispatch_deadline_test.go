package configsrv

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/queues"
)

// settlementConn answers AUTH and ACK, retaining the deadline and actual command for checks.
type settlementConn struct {
	io.Reader
	writes   bytes.Buffer
	deadline time.Time
}

func (c *settlementConn) Write(b []byte) (int, error) { return c.writes.Write(b) }
func (*settlementConn) Close() error                  { return nil }
func (*settlementConn) LocalAddr() net.Addr           { return &net.TCPAddr{} }
func (*settlementConn) RemoteAddr() net.Addr          { return &net.TCPAddr{} }
func (c *settlementConn) SetDeadline(d time.Time) error {
	c.deadline = d
	return nil
}
func (c *settlementConn) SetReadDeadline(d time.Time) error  { return c.SetDeadline(d) }
func (c *settlementConn) SetWriteDeadline(d time.Time) error { return c.SetDeadline(d) }

func TestDeliverySettlementBudgetStartsAfterConsumerResponse(t *testing.T) {
	var mu sync.Mutex
	var completed time.Time
	consumer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Make request time distinguishable from the full settlement budget without a 15s sleep.
		time.Sleep(200 * time.Millisecond)
		mu.Lock()
		completed = time.Now()
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer consumer.Close()
	c := &settlementConn{Reader: strings.NewReader("+OK\r\n:1\r\n")}
	s := New(Config{KVDial: func(ctx context.Context, _ string) (net.Conn, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return c, nil
	}})
	defer s.Close()
	q := &qEntry{org: "org", project: "project", env: "env", backend: "127.0.0.1:6379", user: "env-user",
		key: []byte("0123456789abcdef0123456789abcdef"), secret: "synthetic-signing-key"}
	d := qdef{Def: queues.Def{Env: q.env, Name: "jobs", Timeout: time.Second}, path: "/jobs"}
	sealed, err := queues.Seal(q.key, q.aad(d.Name, "message-1"), queues.Payload{Body: []byte(`{"work":true}`)})
	if err != nil {
		t.Fatal(err)
	}
	s.deliver(context.Background(), job{q, d}, &qstate{}, []string{strings.TrimPrefix(consumer.URL, "http://")},
		[]queues.Claimed{{ID: "message-1", Sealed: sealed, Attempt: 1, Published: time.Now()}})
	mu.Lock()
	responseAt := completed
	mu.Unlock()
	if responseAt.IsZero() || c.deadline.Sub(responseAt) < 14900*time.Millisecond {
		t.Fatal("consumer execution consumed the settlement deadline")
	}
	if !strings.Contains(c.writes.String(), "EVAL") || !strings.Contains(c.writes.String(), queues.Lease("message-1", 1)) {
		t.Fatal("successful consumer response was not acknowledged")
	}
}

func TestQueueBackendsFailClosedWhenDockerCannotVerifyOwnership(t *testing.T) {
	broken := false
	backend := "100.64.0.1:32768"
	s := New(Config{Backends: func(context.Context, string, string) ([]string, error) {
		if broken {
			return nil, errors.New("Docker unavailable")
		}
		return []string{backend}, nil
	}})
	defer s.Close()
	ctx := context.Background()
	if got := s.localBackends(ctx, "env", "service"); len(got) != 1 || got[0] != backend {
		t.Fatal("initial backend was not discovered")
	}
	// This port may now have been reused by a different environment. Expire the known state.
	s.disp.mu.Lock()
	cached := s.disp.backends["env|service"]
	cached.at = time.Now().Add(-2 * backendsTTL)
	s.disp.backends["env|service"] = cached
	s.disp.mu.Unlock()
	broken = true
	for range 2 {
		if got := s.localBackends(ctx, "env", "service"); len(got) != 0 {
			t.Fatal("Docker failure revived a stale consumer address")
		}
	}
	broken, backend = false, "100.64.0.1:32769"
	if got := s.localBackends(ctx, "env", "service"); len(got) != 1 || got[0] != backend {
		t.Fatal("backend discovery did not recover after Docker became available")
	}
}
