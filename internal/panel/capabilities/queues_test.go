package capabilities

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/valkey"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/envsecrets"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/queues"
)

func strp(s string) *string { return &s }
func intp(n int) *int       { return &n }

// consumerService adds a user service to the fixture's project.
func (f *fixture) consumerService(t *testing.T, id string) {
	t.Helper()
	svc := &core.Service{ID: id, ProjectID: "prj1", Slug: id, Name: "worker " + id, Port: 8080}
	svc.Defaults()
	if err := f.st.Org("org1").CreateService(context.Background(), svc); err != nil {
		t.Fatal(err)
	}
}

func TestQueueDefinitionsAndAgentEntry(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	f.consumerService(t, "svc_w")
	if _, err := f.m.Queues(ctx, "org1", "prj1", f.prod.ID); !isCode(err, "capability_disabled") {
		t.Fatalf("queues off: %v", err)
	}
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "queues", true, "", "usr_1"); err != nil {
		t.Fatal(err)
	}
	// Definitions work before the Valkey runs; stats are null until then.
	q, err := f.m.CreateQueue(ctx, "org1", "prj1", f.prod.ID, QueueInput{Name: "emails", ConsumerServiceID: strp("svc_w"), Path: strp("/jobs/email")}, "usr_1")
	if err != nil {
		t.Fatal(err)
	}
	if q.Mode != "push" || q.MaxBatchSize != 10 || q.MaxBatchTimeout != 5 || q.Concurrency != 10 || q.MaxAttempts != 5 || q.TimeoutSeconds != 30 ||
		q.RetentionSeconds != 604800 || q.ConsumerServiceName != "worker svc_w" || q.Stats != nil {
		t.Fatalf("created %+v", q)
	}
	if _, err := f.m.CreateQueue(ctx, "org1", "prj1", f.prod.ID, QueueInput{Name: "jobs"}, "usr_1"); err != nil {
		t.Fatal(err)
	}
	for name, in := range map[string]QueueInput{
		"name":                {Name: "Bad Name"},
		"consumer_service_id": {Name: "x", Mode: strp("push"), Path: strp("/x")},
		"path":                {Name: "x", ConsumerServiceID: strp("svc_w"), Path: strp("no-slash")},
		"max_batch_size":      {Name: "x", MaxBatchSize: intp(101)},
		"max_batch_timeout":   {Name: "x", MaxBatchTimeout: intp(61)},
		"retention_seconds":   {Name: "x", RetentionSeconds: intp(60)},
		"mode":                {Name: "x", Mode: strp("fanout")},
	} {
		var ce *Error
		if _, err := f.m.CreateQueue(ctx, "org1", "prj1", f.prod.ID, in, ""); !errors.As(err, &ce) || ce.Field != name {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := f.m.CreateQueue(ctx, "org1", "prj1", f.prod.ID, QueueInput{Name: "x", ConsumerServiceID: strp("svc_nope"), Path: strp("/x")}, ""); !isField(err, "consumer_service_id") {
		t.Fatalf("unknown consumer: %v", err)
	}
	if _, err := f.m.CreateQueue(ctx, "org1", "prj1", f.prod.ID, QueueInput{Name: "jobs"}, ""); !isCode(err, "conflict") {
		t.Fatalf("duplicate: %v", err)
	}
	// Another org's environment is not found.
	if _, err := f.m.Queues(ctx, "org2", "prj1", f.prod.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("other org: %v", err)
	}
	v, changed, err := f.m.UpdateQueue(ctx, "org1", "prj1", f.prod.ID, "emails", QueueInput{Concurrency: intp(3), Path: strp("/jobs/email")})
	if err != nil || v.Concurrency != 3 || strings.Join(changed, ",") != "concurrency" {
		t.Fatalf("update %+v %v %v", v, changed, err)
	}

	// The agent entry: nothing until the Valkey row exists... (queues on: the row exists).
	f.live(t, "nod_a")
	f.m.Wait()
	eq, err := f.m.EnvQueues(ctx, "org1", "prj1", f.prod.ID)
	if err != nil || eq == nil {
		t.Fatal(eq, err)
	}
	if eq.GetBackend() != "100.64.0.9:31000" || eq.GetUser() != UserName(f.prod.ID) || eq.GetPrefix() != Prefix(f.prod.ID) ||
		len(eq.GetMessageKey()) != 32 || len(eq.GetSigningSecret()) != 64 || !eq.GetQueuesEnabled() || eq.GetAlarms() ||
		len(eq.GetQueues()) != 2 || eq.GetQueues()[0].GetName() != "emails" || eq.GetQueues()[0].GetConcurrency() != 3 ||
		eq.GetMessagesPerDay() != queues.DefaultMessagesPerDay {
		t.Fatalf("entry %+v", eq)
	}
	// Secrets are made once per environment.
	again, _ := f.m.EnvQueues(ctx, "org1", "prj1", f.prod.ID)
	if string(again.GetMessageKey()) != string(eq.GetMessageKey()) || again.GetSigningSecret() != eq.GetSigningSecret() {
		t.Fatal("secrets changed between pushes")
	}
	prev, _ := f.m.EnvQueues(ctx, "org1", "prj1", f.prev.ID)
	if prev.GetSigningSecret() == eq.GetSigningSecret() || string(prev.GetMessageKey()) == string(eq.GetMessageKey()) || len(prev.GetQueues()) != 0 {
		t.Fatal("a preview shares production's secrets or queues")
	}

	// New containers get the same BERTH_SIGNING_SECRET (redacted), without CRON_SECRET.
	run := &agentpb.RunContainer{Labels: map[string]string{"berth.org": "org1", "berth.env": f.prod.ID, "berth.service": "svc_w"}}
	c := envsecrets.Inject(ctx, f.st, fakeBox{}, nil, run)
	if c == nil || c.GetEnv()[store.SecretSigning] != eq.GetSigningSecret() || !containsStr(c.GetRedact(), eq.GetSigningSecret()) {
		t.Fatalf("run %+v", c)
	}
	if _, ok := c.GetEnv()[store.SecretCron]; ok {
		t.Fatal("CRON_SECRET without cron")
	}
	if c := f.m.prepareRun(ctx, run); c != nil {
		if _, ok := c.GetEnv()[EnvKVURL]; ok {
			t.Fatal("kv variables without kv")
		}
	}

	// PR creation never copies production definitions. Closing a PR retains shared definitions.
	if err := f.m.SnapshotPreview(ctx, "org1", f.prev); err != nil {
		t.Fatal(err)
	}
	l, err := f.m.Queues(ctx, "org1", "prj1", f.prev.ID)
	if err != nil || len(l) != 0 {
		t.Fatalf("preview queues %+v %v", l, err)
	}
	if _, err := f.m.CreateQueue(ctx, "org1", "prj1", f.prev.ID, QueueInput{Name: "shared"}, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Drop(ctx, "org1", f.prev.ID); err != nil {
		t.Fatal(err)
	}
	if l, _ := f.m.Queues(ctx, "org1", "prj1", f.prev.ID); len(l) != 1 {
		t.Fatalf("closed preview keeps queues: %+v", l)
	}

	// Queues off (alarms off too): no entry, no signing secret for new containers.
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "kv", true, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "queues", false, "", ""); err != nil {
		t.Fatal(err)
	}
	if eq, _ := f.m.EnvQueues(ctx, "org1", "prj1", f.prod.ID); eq != nil {
		t.Fatalf("entry with queues off: %+v", eq)
	}
	if c := envsecrets.Inject(ctx, f.st, fakeBox{}, nil, run); c != nil {
		t.Fatalf("signing secret with queues off: %+v", c)
	}
}

func containsStr(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func isCode(err error, code string) bool {
	var ce *Error
	return errors.As(err, &ce) && ce.Code == code
}

func isField(err error, field string) bool {
	var ce *Error
	return errors.As(err, &ce) && ce.Field == field
}

// realAgents runs ValkeyExec in a real Valkey (BERTH_TEST_VALKEY) as its default user.
type realAgents struct{ addr string }

func (r realAgents) Send(ctx context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	v := cmd.GetValkey()
	if v == nil {
		return &agentpb.CommandResult{Ok: true}, nil
	}
	c, err := valkey.Dial(ctx, r.addr)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	var cmds [][][]byte
	for _, x := range v.GetCommands() {
		cmds = append(cmds, x.GetArgs())
	}
	reps, err := c.Pipeline(cmds)
	if err != nil {
		return nil, err
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Valkey{Valkey: &agentpb.ValkeyResult{Replies: reps}}}, nil
}

// The management side against a real Valkey: test messages, stats, message bodies, the DLQ,
// alarms and their target, deleting a queue.
func TestQueueManagementValkey(t *testing.T) {
	addr := os.Getenv("BERTH_TEST_VALKEY")
	if addr == "" {
		t.Skip("BERTH_TEST_VALKEY not set")
	}
	ctx := context.Background()
	f := setup(t)
	f.consumerService(t, "svc_w")
	for _, c := range []string{"queues", "alarms"} {
		if _, _, err := f.m.Set(ctx, "org1", "prj1", c, true, "", "usr_1"); err != nil {
			t.Fatal(err)
		}
	}
	f.live(t, "nod_a")
	f.m.Agents = realAgents{addr}
	env := f.prod.ID
	t.Cleanup(func() { _ = queues.DeleteEnvData(context.Background(), adminExec{f.m, &target{}}, env) })
	_ = queues.DeleteEnvData(ctx, adminExec{f.m, &target{}}, env)
	if _, err := f.m.CreateQueue(ctx, "org1", "prj1", env, QueueInput{Name: "jobs", MaxAttempts: intp(1)}, "usr_1"); err != nil {
		t.Fatal(err)
	}
	sent, err := f.m.SendMessage(ctx, "org1", "prj1", env, "jobs", queues.MessageInput{Body: json.RawMessage(`"hello"`), ContentType: "text"})
	if err != nil {
		t.Fatal(err)
	}
	l, err := f.m.Queues(ctx, "org1", "prj1", env)
	if err != nil || len(l) != 1 || l[0].Stats == nil || l[0].Stats.Ready != 1 {
		t.Fatalf("list %+v %v", l, err)
	}
	msg, err := f.m.Message(ctx, "org1", "prj1", env, "jobs", sent.ID)
	if err != nil || string(msg.Body) != `"hello"` || msg.ContentType != "text" || msg.State != "ready" {
		t.Fatalf("message %+v %v", msg, err)
	}
	// Dead-letter it the way a consumer would (one attempt), then replay and purge.
	d := queues.Def{Env: env, Name: "jobs", MaxAttempts: 1}
	ex := adminExec{f.m, &target{}}
	cl, _ := queues.Claim(ctx, ex, d, time.Now(), 1, time.Minute, 0, 0, "n")
	if _, dead, _ := queues.Fail(ctx, ex, d, time.Now(), queues.Outcome{Result: "failed", Status: 500}, -1, cl[0].Lease()); dead != 1 {
		t.Fatal("not dead")
	}
	dl, next, err := f.m.DeadLetters(ctx, "org1", "prj1", env, "jobs", "", 10)
	if err != nil || len(dl) != 1 || dl[0].ID != sent.ID || dl[0].Reason != "max_attempts" || dl[0].LastStatus != 500 || next != "" || dl[0].Body != nil {
		t.Fatalf("dlq %+v %q %v", dl, next, err)
	}
	if n, err := f.m.Replay(ctx, "org1", "prj1", env, "jobs", nil, true); err != nil || n != 1 {
		t.Fatalf("replay %d %v", n, err)
	}
	if v, _ := f.m.Queue(ctx, "org1", "prj1", env, "jobs"); v.Stats.Ready != 1 || v.Stats.Dead != 0 || len(v.Series) != 60 {
		t.Fatalf("after replay %+v", v.Stats)
	}
	if _, err := f.m.Replay(ctx, "org1", "prj1", env, "jobs", []string{"nope"}, false); !isField(err, "ids") {
		t.Fatalf("bad ids: %v", err)
	}
	cl, _ = queues.Claim(ctx, ex, d, time.Now(), 1, time.Minute, 0, 0, "n")
	_, _, _ = queues.Fail(ctx, ex, d, time.Now(), queues.Outcome{Result: "failed", Status: 500}, -1, cl[0].Lease())
	if n, err := f.m.Purge(ctx, "org1", "prj1", env, "jobs", []string{sent.ID}, false); err != nil || n != 1 {
		t.Fatalf("purge %d %v", n, err)
	}
	if log, err := f.m.Deliveries(ctx, "org1", "prj1", env, "jobs", 10); err != nil || len(log) != 2 {
		t.Fatalf("deliveries %+v %v", log, err)
	}

	// Alarms: no target yet (they wait), then a target; list and cancel.
	if _, err := f.m.SetAlarmTarget(ctx, "org1", "prj1", env, AlarmTargetInput{ConsumerServiceID: "svc_w", Path: "nope"}, ""); !isField(err, "path") {
		t.Fatalf("bad path: %v", err)
	}
	av, err := f.m.Alarms(ctx, "org1", "prj1", env, "", 10)
	if err != nil || av.Target != nil || len(av.Items) != 0 {
		t.Fatalf("alarms %+v %v", av, err)
	}
	ad := queues.AlarmDef(env, 30*time.Second)
	if _, err := queues.SetAlarm(ctx, ex, ad, "user-1", queues.New{ID: queues.NewID(), Sealed: []byte("x")}, time.Now().Add(time.Hour), time.Now(), 0); err != nil {
		t.Fatal(err)
	}
	av, err = f.m.SetAlarmTarget(ctx, "org1", "prj1", env, AlarmTargetInput{ConsumerServiceID: "svc_w", Path: "/alarm"}, "usr_1")
	if err != nil || av.Target == nil || av.Target.Path != "/alarm" || len(av.Items) != 1 || av.Items[0].Key != "user-1" || av.Stats.Delayed != 1 {
		t.Fatalf("alarms with target %+v %v", av, err)
	}
	if l, _ := f.m.Queues(ctx, "org1", "prj1", env); len(l) != 1 {
		t.Fatal("the alarm queue is listed as a queue")
	}
	if _, err := f.m.Queue(ctx, "org1", "prj1", env, queues.AlarmQueue); !isCode(err, "not_found") {
		t.Fatalf("the alarm queue as a queue: %v", err)
	}
	if err := f.m.CancelAlarm(ctx, "org1", "prj1", env, "user-1"); err != nil {
		t.Fatal(err)
	}
	if err := f.m.CancelAlarm(ctx, "org1", "prj1", env, "user-1"); !isCode(err, "not_found") {
		t.Fatalf("second cancel: %v", err)
	}
	eq, _ := f.m.EnvQueues(ctx, "org1", "prj1", env)
	if !eq.GetAlarms() || len(eq.GetQueues()) != 2 {
		t.Fatalf("entry with alarms %+v", eq)
	}

	// Deleting a queue deletes its data.
	if err := f.m.DeleteQueue(ctx, "org1", "prj1", env, "jobs"); err != nil {
		t.Fatal(err)
	}
	r, _ := ex.Exec(ctx, valkey.Args("EXISTS", queues.Base(env, "jobs")+"log"))
	if r[0].GetInt() != 0 {
		t.Fatal("queue data left after delete")
	}
	if _, err := f.m.Queue(ctx, "org1", "prj1", env, "jobs"); !isCode(err, "not_found") {
		t.Fatalf("deleted queue: %v", err)
	}
}

func TestQueueBindingsSharePreviewScopeAndKeepSingleConsumer(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	os := f.st.Org("org1")
	for _, id := range []string{"producer", "consumer"} {
		if err := os.CreateService(ctx, &core.Service{ID: id, ProjectID: "prj1", Slug: id, Source: core.Source{Type: core.SourceImage}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "queues", true, "", ""); err != nil {
		t.Fatal(err)
	}
	f.live(t, "nodeA")
	bindings := []string{"producer", "consumer"}
	mode, consumer, path := "push", "consumer", "/messages"
	if _, err := f.m.CreateQueue(ctx, "org1", "prj1", f.prev.ID, QueueInput{Name: "jobs", Mode: &mode, ConsumerServiceID: &consumer, Path: &path, BindingServiceIDs: &bindings}, ""); err != nil {
		t.Fatal(err)
	}
	pr2 := &core.Environment{ID: "env_pr2", ProjectID: "prj1", Kind: core.EnvPreview, Name: "pr-2", Status: core.EnvActive}
	if err := os.CreateEnvironment(ctx, pr2); err != nil {
		t.Fatal(err)
	}
	a, err := f.m.EnvQueues(ctx, "org1", "prj1", f.prev.ID)
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.m.EnvQueues(ctx, "org1", "prj1", pr2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if a.ResourceEnvironmentId != b.ResourceEnvironmentId || string(a.MessageKey) != string(b.MessageKey) || a.SigningSecret != b.SigningSecret || a.Prefix != b.Prefix {
		t.Fatal("preview queue identities differ")
	}
	if len(b.Queues) != 1 || b.Queues[0].ConsumerServiceId != "consumer" {
		t.Fatal("bindings changed delivery target")
	}
	for _, id := range bindings {
		run := f.m.prepareRun(ctx, &agentpb.RunContainer{Labels: map[string]string{"berth.org": "org1", "berth.env": pr2.ID, "berth.service": id}})
		if run == nil || run.Env["BERTH_QUEUE_BINDINGS"] != "{\"jobs\":\"/v1/queues/jobs\"}" {
			t.Fatal("binding not injected")
		}
	}
	production, err := f.m.EnvQueues(ctx, "org1", "prj1", f.prod.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(production.Queues) != 0 || string(production.MessageKey) == string(a.MessageKey) {
		t.Fatal("production queue isolation lost")
	}
	empty := []string{}
	if _, _, err := f.m.UpdateQueue(ctx, "org1", "prj1", pr2.ID, "jobs", QueueInput{BindingServiceIDs: &empty}); err != nil {
		t.Fatal(err)
	}
	q, err := f.m.Queue(ctx, "org1", "prj1", f.prev.ID, "jobs")
	if err != nil || q.ConsumerServiceID != "consumer" {
		t.Fatal("unbind changed queue consumer", err)
	}
}
