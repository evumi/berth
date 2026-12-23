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

// A handler that failed after acknowledging messages answers 200, but the messages it left are
// failures: the queue page counts and lists them.
func TestPartlyFailedBatchIsAFailure(t *testing.T) {
	addr := testValkey(t)
	ctx := t.Context()
	env := uniq("qp")
	envUserFor(t, addr, env)
	cons := newConsumer(t, "bsk_secret-"+env)
	s := New(Config{NodeID: "nod_test", Backends: func(context.Context, string, string) ([]string, error) {
		return []string{strings.TrimPrefix(cons.srv.URL, "http://")}, nil
	}})
	t.Cleanup(s.Close)
	def := &agentpb.QueueDef{Name: "jobs", Mode: "push", ConsumerServiceId: "svc_x", Path: "/jobs", MaxBatchSize: 10, Concurrency: 1, MaxAttempts: 3, TimeoutSeconds: 5}
	tok, _ := configdoc.NewToken()
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{qEnv(env, tok, addr, true, false, def)}}))
	q := s.envs[env].q
	ids := []string{queues.NewID(), queues.NewID()}
	for _, id := range ids {
		sealed, err := queues.Seal(q.key, q.aad("jobs", id), queues.Payload{Body: []byte(`1`), ContentType: queues.ContentJSON})
		must(t, err)
		_, _, err = queues.Publish(ctx, envExec{s, q}, q.defs["jobs"].Def, queues.New{ID: id, Sealed: sealed, Size: 1}, time.Now(), 0)
		must(t, err)
	}
	cons.answer.Store(`{"acks":["` + ids[0] + `"],"retries":[],"retryAll":{},"failed":true}`)
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); s.RunQueues(runCtx) }()
	t.Cleanup(func() { stop(); <-done })

	var log []queues.Delivery
	waitFor(t, "both messages settled", func() bool {
		log, _ = queues.Deliveries(ctx, envExec{s, q}, q.defs["jobs"].Def, 10)
		return len(log) == 2
	})
	got := map[string]queues.Delivery{}
	for _, d := range log {
		got[d.MessageID] = d
	}
	if d := got[ids[0]]; d.Result != "ok" || d.Error != "" {
		t.Errorf("the acknowledged message: %+v", d)
	}
	if d := got[ids[1]]; d.Result != "failed" || d.Error == "" || d.Status != 200 {
		t.Errorf("the message left by the failed handler: %+v", d)
	}
}
