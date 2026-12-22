package configsrv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/configdoc"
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

func TestDispatcherGlobalWorkerPoolBoundsConcurrency(t *testing.T) {
	var (
		active     atomic.Int32
		peak       atomic.Int32
		totalCalls atomic.Int32
		mu         sync.Mutex
		perEnv     = map[string]int{}
		perEnvPeak = map[string]int{}
	)
	s := New(Config{
		NodeID: "nod_test",
		KVDial: func(ctx context.Context, addr string) (net.Conn, error) {
			totalCalls.Add(1)
			cur := active.Add(1)
			for {
				p := peak.Load()
				if cur <= p || peak.CompareAndSwap(p, cur) {
					break
				}
			}
			mu.Lock()
			perEnv[addr]++
			if perEnv[addr] > perEnvPeak[addr] {
				perEnvPeak[addr] = perEnv[addr]
			}
			mu.Unlock()

			time.Sleep(20 * time.Millisecond)

			mu.Lock()
			perEnv[addr]--
			mu.Unlock()
			active.Add(-1)
			return nil, errors.New("dial refused")
		},
		Backends: func(context.Context, string, string) ([]string, error) {
			return []string{"127.0.0.1:8080"}, nil
		},
	})
	defer s.Close()

	const numEnvs = 20
	const queuesPerEnv = 4
	envs := make([]*agentpb.EnvConfig, 0, numEnvs)
	for i := range numEnvs {
		tok, _ := configdoc.NewToken()
		defs := make([]*agentpb.QueueDef, 0, queuesPerEnv)
		for q := range queuesPerEnv {
			defs = append(defs, &agentpb.QueueDef{
				Name: fmt.Sprintf("q%d", q), Mode: "push", ConsumerServiceId: "svc_x", Path: "/jobs",
				MaxBatchSize: 10, Concurrency: 1, MaxAttempts: 3, TimeoutSeconds: 5,
			})
		}
		envs = append(envs, qEnv(fmt.Sprintf("env%02d", i), tok, fmt.Sprintf("192.0.2.%d:6379", i+1), true, false, defs...))
	}
	if err := s.Apply(context.Background(), &agentpb.SetConfig{Prune: true, Upsert: envs}); err != nil {
		t.Fatal(err)
	}

	s.dispatchOnce(context.Background())
	s.disp.wg.Wait()

	if got, want := int(totalCalls.Load()), numEnvs*queuesPerEnv; got != want {
		t.Fatalf("total polls = %d, want %d", got, want)
	}
	if got := int(peak.Load()); got > dispatchWorkers {
		t.Fatalf("global concurrent workers = %d, exceeds dispatchWorkers (%d)", got, dispatchWorkers)
	}
	if got := int(peak.Load()); got < 2 {
		t.Fatalf("expected concurrent worker execution, peak = %d", got)
	}
	for addr, p := range perEnvPeak {
		if p > maxEnvPollWorkers {
			t.Fatalf("env %s peak concurrency = %d, exceeds maxEnvPollWorkers (%d)", addr, p, maxEnvPollWorkers)
		}
	}
}

func TestDispatcherBackoffUsesPostCallNow(t *testing.T) {
	t.Run("push queue with slow failing Valkey gets positive backoff", func(t *testing.T) {
		var calls atomic.Int32
		s := New(Config{
			NodeID: "nod_test",
			KVDial: func(ctx context.Context, _ string) (net.Conn, error) {
				calls.Add(1)
				// Exceed pollMin (200ms) so a stale pre-call timestamp would already be in the past.
				time.Sleep(250 * time.Millisecond)
				return nil, errors.New("valkey timeout")
			},
			Backends: func(context.Context, string, string) ([]string, error) {
				return []string{"127.0.0.1:8080"}, nil
			},
		})
		defer s.Close()
		tok, _ := configdoc.NewToken()
		def := &agentpb.QueueDef{Name: "jobs", Mode: "push", ConsumerServiceId: "svc_x", Path: "/jobs", MaxBatchSize: 10, Concurrency: 1, MaxAttempts: 3, TimeoutSeconds: 5}
		if err := s.Apply(context.Background(), &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{qEnv("env1", tok, "192.0.2.10:6379", true, false, def)}}); err != nil {
			t.Fatal(err)
		}

		s.dispatchOnce(context.Background())
		s.disp.wg.Wait()
		after := time.Now()

		st := s.qstate("env1|jobs")
		s.disp.mu.Lock()
		nextPoll := st.nextPoll
		s.disp.mu.Unlock()
		if rem := nextPoll.Sub(after); rem < 100*time.Millisecond {
			t.Fatalf("nextPoll has no positive backoff after slow call: remaining %v", rem)
		}

		// Dispatching immediately after the slow failure must NOT poll again yet.
		s.dispatchOnce(context.Background())
		s.disp.wg.Wait()
		if got := calls.Load(); got != 1 {
			t.Fatalf("polls = %d, want 1 (backoff was ignored)", got)
		}
	})

	t.Run("no-backend tick uses post-call timestamp for nextPoll and lastTick", func(t *testing.T) {
		var calls atomic.Int32
		var finishAt atomic.Int64
		s := New(Config{
			NodeID: "nod_test",
			KVDial: func(ctx context.Context, _ string) (net.Conn, error) {
				calls.Add(1)
				time.Sleep(250 * time.Millisecond)
				finishAt.Store(time.Now().UnixNano())
				return nil, errors.New("valkey timeout")
			},
			Backends: func(context.Context, string, string) ([]string, error) {
				return nil, nil
			},
		})
		defer s.Close()
		tok, _ := configdoc.NewToken()
		def := &agentpb.QueueDef{Name: "jobs", Mode: "push", ConsumerServiceId: "svc_x", Path: "/jobs", MaxBatchSize: 10, Concurrency: 1, MaxAttempts: 3, TimeoutSeconds: 5}
		if err := s.Apply(context.Background(), &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{qEnv("env2", tok, "192.0.2.11:6379", true, false, def)}}); err != nil {
			t.Fatal(err)
		}

		s.dispatchOnce(context.Background())
		s.disp.wg.Wait()
		after := time.Now()

		st := s.qstate("env2|jobs")
		s.disp.mu.Lock()
		nextPoll, lastTick := st.nextPoll, st.lastTick
		s.disp.mu.Unlock()
		if rem := nextPoll.Sub(after); rem < 700*time.Millisecond {
			t.Fatalf("no-backend nextPoll remaining = %v, want near pollMax (%v)", rem, pollMax)
		}
		if lastTick.UnixNano() < finishAt.Load() {
			t.Fatalf("lastTick (%v) recorded before slow Tick finished (%v)", lastTick, time.Unix(0, finishAt.Load()))
		}

		s.dispatchOnce(context.Background())
		s.disp.wg.Wait()
		if got := calls.Load(); got != 1 {
			t.Fatalf("polls = %d, want 1", got)
		}
	})
}
