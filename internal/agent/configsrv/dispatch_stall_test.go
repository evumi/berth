package configsrv

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/configdoc"
	"github.com/evumi/berth/internal/queues"
)

// A project whose Valkey does not answer must not hold up deliveries of the others.
func TestDispatcherStalledValkeyHoldsUpNobodyElse(t *testing.T) {
	addr := testValkey(t)
	ctx := t.Context()
	stuck, live := uniq("qs"), uniq("ql")
	envUserFor(t, addr, live)
	cons := newConsumer(t, "bsk_secret-"+live)
	const silent = "192.0.2.1:6379"
	s := New(Config{NodeID: "nod_test",
		KVDial: func(ctx context.Context, a string) (net.Conn, error) {
			if a != silent {
				return (&net.Dialer{}).DialContext(ctx, "tcp", a)
			}
			c, peer := net.Pipe() // nothing ever reads or answers
			t.Cleanup(func() { _ = peer.Close() })
			return c, nil
		},
		Backends: func(context.Context, string, string) ([]string, error) {
			return []string{strings.TrimPrefix(cons.srv.URL, "http://")}, nil
		}})
	t.Cleanup(s.Close)
	def := &agentpb.QueueDef{Name: "jobs", Mode: "push", ConsumerServiceId: "svc_x", Path: "/jobs", MaxBatchSize: 10, Concurrency: 2, MaxAttempts: 3, TimeoutSeconds: 5}
	tokA, _ := configdoc.NewToken()
	tokB, _ := configdoc.NewToken()
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{
		qEnv(stuck, tokA, silent, true, false, def), qEnv(live, tokB, addr, true, false, def)}}))
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); s.RunQueues(runCtx) }()
	t.Cleanup(func() { stop(); <-done })

	time.Sleep(500 * time.Millisecond) // the first poll of the silent Valkey is under way
	q := s.envs[live].q
	id := queues.NewID()
	sealed, err := queues.Seal(q.key, q.aad("jobs", id), queues.Payload{Body: []byte(`1`), ContentType: queues.ContentJSON})
	must(t, err)
	_, _, err = queues.Publish(ctx, envExec{s, q}, q.defs["jobs"].Def, queues.New{ID: id, Sealed: sealed, Size: 1}, time.Now(), 0)
	must(t, err)
	sent := time.Now()
	for cons.count() == 0 {
		if time.Since(sent) > 3*time.Second {
			t.Fatalf("not delivered after %s", time.Since(sent).Round(time.Millisecond))
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Logf("delivered after %s", time.Since(sent).Round(time.Millisecond))
}
