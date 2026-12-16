package config

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/configdoc"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

// fakeBox seals by prefixing the AAD, so a token opened for another (org, env) fails.
type fakeBox struct{}

func (fakeBox) SealOrgSecret(_ context.Context, org, purpose, id string, v []byte) ([]byte, []byte, error) {
	return append([]byte(org+"|"+purpose+"|"+id+"|"), v...), []byte("n"), nil
}

func (fakeBox) OpenOrgSecret(_ context.Context, org, purpose, id string, c, _ []byte) ([]byte, error) {
	p := org + "|" + purpose + "|" + id + "|"
	if !strings.HasPrefix(string(c), p) {
		return nil, errors.New("wrong aad")
	}
	return c[len(p):], nil
}

// fakeSender records every command per node, in order.
type fakeSender struct {
	mu   sync.Mutex
	log  []string // "node:kind"
	msgs map[string][]*agentpb.PanelMessage
	// hook runs before a command is recorded (set before use).
	hook func(node string)
}

func (f *fakeSender) Send(ctx context.Context, node string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if f.hook != nil {
		f.hook(node)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.msgs == nil {
		f.msgs = map[string][]*agentpb.PanelMessage{}
	}
	f.msgs[node] = append(f.msgs[node], cmd)
	kind := "run"
	if cmd.GetConfig() != nil {
		kind = "config"
	}
	f.log = append(f.log, node+":"+kind)
	return &agentpb.CommandResult{Ok: true}, nil
}

func (f *fakeSender) Subscribe(string) (<-chan *agentpb.LogChunk, func()) { return nil, func() {} }

func (f *fakeSender) configs(node string) []*agentpb.SetConfig {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*agentpb.SetConfig
	for _, m := range f.msgs[node] {
		if c := m.GetConfig(); c != nil {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeSender) waitConfigs(t *testing.T, node string, n int) []*agentpb.SetConfig {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if c := f.configs(node); len(c) >= n {
			return c
		}
		if time.Now().After(deadline) {
			t.Fatalf("node %s got %d config pushes, want %d", node, len(f.configs(node)), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func ids(es []*agentpb.EnvConfig) string {
	var out []string
	for _, e := range es {
		out = append(out, e.GetEnvId())
	}
	return strings.Join(out, ",")
}

type fixture struct {
	st                  *memstore.Store
	svc                 *Service
	sync                *Syncer
	send                *fakeSender
	prod1, prev1, prod2 *core.Environment
}

func setup(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	st := memstore.New()
	f := &fixture{st: st, send: &fakeSender{}}
	var err error
	if f.prod1, err = st.Org("org1").CreateProject(ctx, &core.Project{ID: "prj1", Name: "one"}); err != nil {
		t.Fatal(err)
	}
	f.prev1 = &core.Environment{ID: "env_pr1", ProjectID: "prj1", Kind: core.EnvPreview, Name: "pr-1", Status: core.EnvActive}
	if err := st.Org("org1").CreateEnvironment(ctx, f.prev1); err != nil {
		t.Fatal(err)
	}
	if f.prod2, err = st.Org("org2").CreateProject(ctx, &core.Project{ID: "prj2", Name: "two"}); err != nil {
		t.Fatal(err)
	}
	f.sync = &Syncer{Store: st, Sender: f.send, PushTimeout: time.Second}
	f.svc = &Service{Store: st, Box: fakeBox{}, Pusher: f.sync}
	return f
}

func (f *fixture) instance(t *testing.T, org, id, env, node string, state core.InstanceState) {
	t.Helper()
	if err := f.st.Org(org).CreateInstance(context.Background(), &core.Instance{ID: id, EnvironmentID: env, NodeID: node, State: state}); err != nil {
		t.Fatal(err)
	}
}

func TestSyncerPushesOnlyHostedEnvironments(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	if _, _, err := f.svc.Put(ctx, "org1", f.prod1.ID, []byte(`{"a":1}`), 0, "u"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.Put(ctx, "org2", f.prod2.ID, []byte(`{"b":2}`), 0, "u"); err != nil {
		t.Fatal(err)
	}
	tok1, err := f.svc.Token(ctx, "org1", f.prod1.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.instance(t, "org1", "i1", f.prod1.ID, "nA", core.InstanceHealthy)
	f.instance(t, "org2", "i2", f.prod2.ID, "nA", core.InstanceHealthy)
	f.instance(t, "org1", "i3", f.prev1.ID, "nB", core.InstanceStarting)
	f.instance(t, "org1", "i4", f.prev1.ID, "nA", core.InstanceStopped) // gone: not hosted

	f.sync.bg.Wait() // pushes for the writes above found no connected node
	// Hello: a full sync with exactly the environments that have live instances on the node
	f.sync.NodeConnected("nA", true)
	f.sync.NodeConnected("nB", true)
	f.sync.NodeConnected("nOld", false) // an agent without the config listener gets nothing
	a := f.send.waitConfigs(t, "nA", 1)[0]
	if !a.GetPrune() || ids(a.GetUpsert()) != "env_prj1,env_prj2" || strings.Join(a.GetKeepEnvIds(), ",") != "env_prj1,env_prj2" {
		t.Fatalf("nA full sync: %v", a)
	}
	e1 := a.GetUpsert()[0]
	if string(e1.GetDocument()) != `{"a":1}` || e1.GetVersion() != 1 || e1.GetOrgId() != "org1" || e1.GetNetwork() != "berth-env_prj1" ||
		len(e1.GetTokens()) != 1 || !configdoc.HashEqual(e1.GetTokens()[0].GetSha256(), configdoc.HashToken(tok1)) {
		t.Fatalf("nA env_prj1: %v", e1)
	}
	if e2 := a.GetUpsert()[1]; len(e2.GetTokens()) != 0 || e2.GetOrgId() != "org2" {
		t.Fatalf("nA env_prj2 (never deployed: no token): %v", e2)
	}
	b := f.send.waitConfigs(t, "nB", 1)[0]
	if ids(b.GetUpsert()) != "env_pr1" || b.GetUpsert()[0].GetVersion() != 0 || string(b.GetUpsert()[0].GetDocument()) != "{}" {
		t.Fatalf("nB full sync: %v", b)
	}
	if len(f.send.configs("nOld")) != 0 {
		t.Fatal("an old agent got config")
	}

	// a change goes to the nodes hosting that environment only, and wakes nothing else
	if _, _, err := f.svc.Put(ctx, "org1", f.prod1.ID, []byte(`{"a":2}`), 1, "u"); err != nil {
		t.Fatal(err)
	}
	up := f.send.waitConfigs(t, "nA", 2)[1]
	if up.GetPrune() || ids(up.GetUpsert()) != "env_prj1" || string(up.GetUpsert()[0].GetDocument()) != `{"a":2}` {
		t.Fatalf("change push: %v", up)
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(f.send.configs("nB")); n != 1 {
		t.Fatalf("nB got %d pushes for an environment it does not host", n)
	}
	// nothing changed: the periodic sync sends nothing
	if err := f.sync.SyncNode(ctx, "nA"); err != nil {
		t.Fatal(err)
	}
	if n := len(f.send.configs("nA")); n != 2 {
		t.Fatalf("idle resync pushed (%d)", n)
	}
	// the org2 instance leaves nA: the next sync removes its config there
	if err := f.st.Org("org2").UpdateInstanceRouting(ctx, "i2", "", core.InstanceStopped, 0); err != nil {
		t.Fatal(err)
	}
	if err := f.sync.SyncNode(ctx, "nA"); err != nil {
		t.Fatal(err)
	}
	rm := f.send.waitConfigs(t, "nA", 3)[2]
	if strings.Join(rm.GetRemoveEnvIds(), ",") != "env_prj2" || len(rm.GetUpsert()) != 0 {
		t.Fatalf("removal: %v", rm)
	}
	// rotation reaches the hosting node with both hashes
	if _, err := f.svc.Rotate(ctx, "org1", "prj1", []string{f.prod1.ID}); err != nil {
		t.Fatal(err)
	}
	rot := f.send.waitConfigs(t, "nA", 4)[3]
	if toks := rot.GetUpsert()[0].GetTokens(); len(toks) != 2 || toks[1].GetExpiresUnix() == 0 || toks[0].GetExpiresUnix() != 0 {
		t.Fatalf("rotation push: %v", rot)
	}
	// a reconnect (agent restart) gets a full sync again
	f.sync.NodeConnected("nA", true)
	again := f.send.waitConfigs(t, "nA", 5)[4]
	if !again.GetPrune() || ids(again.GetUpsert()) != "env_prj1" {
		t.Fatalf("resync after reconnect: %v", again)
	}
}

// An agent that restarts while an incremental sync is in flight receives only that diff on its
// new connection; the full sync its Hello asks for must still follow.
func TestSyncNodeInFlightAcrossReconnect(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	f.instance(t, "org1", "i1", f.prod1.ID, "nA", core.InstanceHealthy)
	f.sync.NodeConnected("nA", true)
	f.send.waitConfigs(t, "nA", 1)
	f.sync.bg.Wait()
	f.instance(t, "org1", "i3", f.prev1.ID, "nA", core.InstanceHealthy)
	var once sync.Once
	f.send.hook = func(string) { once.Do(func() { f.sync.NodeConnected("nA", true) }) }
	if err := f.sync.SyncNode(ctx, "nA"); err != nil {
		t.Fatal(err)
	}
	f.sync.bg.Wait()
	c := f.send.waitConfigs(t, "nA", 3)
	if c[1].GetPrune() || ids(c[1].GetUpsert()) != "env_pr1" {
		t.Fatalf("incremental sync: %v", c[1])
	}
	if !c[2].GetPrune() || ids(c[2].GetUpsert()) != "env_pr1,env_prj1" {
		t.Fatalf("no full sync after the reconnect: %v", c[2])
	}
}

func TestAgentsInjectAndPushBeforeStart(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	f.sync.NodeConnected("nA", true)
	f.send.waitConfigs(t, "nA", 1) // empty full sync
	f.sync.bg.Wait()
	if _, _, err := f.svc.Put(ctx, "org1", f.prod1.ID, []byte(`{"x":1}`), 0, "u"); err != nil {
		t.Fatal(err)
	}
	ag := Agents{Inner: f.send, Service: f.svc, Sync: f.sync, PublicURL: "https://panel.example.com"}
	// the orchestrator records the instance, then sends RunContainer
	f.instance(t, "org1", "i1", f.prod1.ID, "nA", core.InstanceStarting)
	run := &agentpb.RunContainer{InstanceId: "i1", Network: "berth-env_prj1", Env: map[string]string{"A": "1"}, Redact: []string{"secret"},
		Labels: map[string]string{"berth.org": "org1", "berth.env": f.prod1.ID}}
	if _, err := ag.Send(ctx, "nA", &agentpb.PanelMessage{RequestId: "r1", Cmd: &agentpb.PanelMessage_Run{Run: run}}); err != nil {
		t.Fatal(err)
	}
	f.send.mu.Lock()
	order := strings.Join(f.send.log, " ")
	sent := f.send.msgs["nA"][len(f.send.msgs["nA"])-1]
	f.send.mu.Unlock()
	if !strings.HasSuffix(order, "nA:config nA:run") {
		t.Fatalf("config was not pushed before the container start: %s", order)
	}
	r := sent.GetRun()
	tok := r.GetEnv()[EnvToken]
	if sent.GetRequestId() != "r1" || r.GetEnv()[EnvURL] != "https://panel.example.com" || !configdoc.WellFormed(tok) || !r.GetConfigGateway() ||
		r.GetEnv()["A"] != "1" || len(r.GetRedact()) != 2 || r.GetRedact()[1] != tok {
		t.Fatalf("run: %v", sent)
	}
	if _, ok := run.GetEnv()[EnvToken]; ok {
		t.Fatal("the caller's RunContainer was modified")
	}
	cfgs := f.send.configs("nA")
	if last := cfgs[len(cfgs)-1]; ids(last.GetUpsert()) != "env_prj1" ||
		!configdoc.HashEqual(last.GetUpsert()[0].GetTokens()[0].GetSha256(), configdoc.HashToken(tok)) {
		t.Fatalf("pre-start push: %v", last)
	}
	// a second instance of the same environment: same token, no second push
	n := len(cfgs)
	if _, err := ag.Send(ctx, "nA", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Run{Run: run}}); err != nil {
		t.Fatal(err)
	}
	f.send.mu.Lock()
	tok2 := f.send.msgs["nA"][len(f.send.msgs["nA"])-1].GetRun().GetEnv()[EnvToken]
	f.send.mu.Unlock()
	if tok2 != tok || len(f.send.configs("nA")) != n {
		t.Fatalf("second instance: token changed %v, pushes %d -> %d", tok2 != tok, n, len(f.send.configs("nA")))
	}
}

func TestPreviewSnapshotAndDrop(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	// production has nothing yet: the preview starts empty
	if err := f.svc.SnapshotPreview(ctx, "org1", f.prev1); err != nil {
		t.Fatal(err)
	}
	if d, _ := f.svc.Get(ctx, "org1", f.prev1.ID); d.Version != 0 {
		t.Fatalf("snapshot of nothing: %+v", d)
	}
	if _, _, err := f.svc.Put(ctx, "org1", f.prod1.ID, []byte(`{"flag":true}`), 0, "u"); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.SnapshotPreview(ctx, "org1", f.prev1); err != nil {
		t.Fatal(err)
	}
	d, _ := f.svc.Get(ctx, "org1", f.prev1.ID)
	if d.Version != 1 || string(d.Document) != `{"flag":true}` {
		t.Fatalf("snapshot: %+v", d)
	}
	vs, _ := f.svc.Versions(ctx, "org1", f.prev1.ID, 0, 10)
	if len(vs) != 1 || vs[0].Action != "snapshot" || vs[0].SourceVersion != 1 {
		t.Fatalf("snapshot version: %+v", vs)
	}
	// then they diverge: production changes do not reach the preview, a repeat does nothing
	if _, _, err := f.svc.Put(ctx, "org1", f.prod1.ID, []byte(`{"flag":false}`), 1, "u"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.Put(ctx, "org1", f.prev1.ID, []byte(`{"flag":true,"mine":1}`), 1, "u"); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.SnapshotPreview(ctx, "org1", f.prev1); err != nil {
		t.Fatal(err)
	}
	if d, _ := f.svc.Get(ctx, "org1", f.prev1.ID); d.Version != 2 || string(d.Document) != `{"flag":true,"mine":1}` {
		t.Fatalf("diverged preview: %+v", d)
	}
	// closing the preview deletes its document, versions and token
	if _, err := f.svc.Token(ctx, "org1", f.prev1.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Drop(ctx, "org1", f.prev1.ID); err != nil {
		t.Fatal(err)
	}
	if d, _ := f.svc.Get(ctx, "org1", f.prev1.ID); d.Version != 0 {
		t.Fatalf("after drop: %+v", d)
	}
	if ts, _ := f.svc.Tokens(ctx, "org1", "prj1"); len(ts) != 0 {
		t.Fatalf("token kept: %+v", ts)
	}
	// another org's environment is not found
	if _, err := f.svc.Get(ctx, "org2", f.prod1.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org get: %v", err)
	}
	if _, err := f.svc.Token(ctx, "org2", f.prod1.ID); err == nil {
		t.Fatal("cross-org token")
	}
}

func TestOrgQuota(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	o := f.st.Org("org1")
	big := `{"v":"` + strings.Repeat("x", 500<<10) + `"}`
	var envs []string
	for i := range 11 {
		e := &core.Environment{ID: "env_q" + string(rune('a'+i)), ProjectID: "prj1", Kind: core.EnvPreview, Name: "q" + string(rune('a'+i)), Status: core.EnvActive}
		if err := o.CreateEnvironment(ctx, e); err != nil {
			t.Fatal(err)
		}
		envs = append(envs, e.ID)
	}
	for i, e := range envs {
		_, _, err := f.svc.Put(ctx, "org1", e, []byte(big), 0, "u")
		if i < 10 && err != nil {
			t.Fatalf("doc %d: %v", i, err)
		}
		if i == 10 && !errors.Is(err, core.ErrQuotaExceeded) {
			t.Fatalf("doc 11 over 5 MB: %v", err)
		}
	}
	// another org is not affected
	if _, _, err := f.svc.Put(ctx, "org2", f.prod2.ID, []byte(big), 0, "u"); err != nil {
		t.Fatalf("org2: %v", err)
	}
	// 512 KB per document
	var fe *configdoc.FieldError
	if _, _, err := f.svc.Put(ctx, "org2", f.prod2.ID, []byte(`{"v":"`+strings.Repeat("x", 512<<10)+`"}`), 1, "u"); !errors.As(err, &fe) {
		t.Fatalf("over 512 KB: %v", err)
	}
}

func TestBatchesIncludeFlagsDocument(t *testing.T) {
	s := &Syncer{BatchBytes: 1024}
	ups := []*agentpb.EnvConfig{
		{EnvId: "env_1", Document: make([]byte, 400), FlagsDocument: make([]byte, 400)},
		{EnvId: "env_2", Document: make([]byte, 400), FlagsDocument: make([]byte, 400)},
		{EnvId: "env_3", Document: make([]byte, 100), FlagsDocument: make([]byte, 100)},
	}
	got := s.batches(ups)
	if len(got) != 2 {
		t.Fatalf("batches count = %d, want 2 (first 800B, second 800B+200B)", len(got))
	}
	if len(got[0].Upsert) != 1 || len(got[1].Upsert) != 2 {
		t.Fatalf("unexpected batch sizes: [%d, %d]", len(got[0].Upsert), len(got[1].Upsert))
	}
}

// Connected: every node of this fake is connected (what an Agents without the method meant before).
func (*fakeSender) Connected(string) bool { return true }
