package capabilities

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
)

// fakeBox seals by prefixing the AAD, so a secret opened for another (org, env) fails.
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

// fakeAgents answers ValkeyExec like a Valkey would for the commands the manager sends, and
// records them per node.
type fakeAgents struct {
	mu          sync.Mutex
	execs       map[string][][]string // node -> commands
	persistence string
	data        map[string]string // node + "\x00" + key: every node is its own Valkey
	runs        []*agentpb.RunContainer
}

func (f *fakeAgents) Send(_ context.Context, node string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r := cmd.GetRun(); r != nil {
		f.runs = append(f.runs, r)
		return &agentpb.CommandResult{Ok: true}, nil
	}
	v := cmd.GetValkey()
	if v == nil {
		return &agentpb.CommandResult{Ok: true}, nil
	}
	if f.execs == nil {
		f.execs, f.data = map[string][][]string{}, map[string]string{}
	}
	res := &agentpb.ValkeyResult{}
	for _, c := range v.GetCommands() {
		var args []string
		for _, a := range c.GetArgs() {
			args = append(args, string(a))
		}
		f.execs[node] = append(f.execs[node], args)
		rep := &agentpb.ValkeyReply{Str: []byte("OK")}
		nk := func(key string) string { return node + "\x00" + key }
		switch args[0] {
		case "INFO":
			info := "# Memory\r\nused_memory:4242\r\nused_memory_human:4.1K\r\n"
			if args[1] == "persistence" {
				info = f.persistence
				if info == "" {
					info = "aof_enabled:1\r\naof_last_write_status:ok\r\n"
				}
			}
			rep = &agentpb.ValkeyReply{Str: []byte(info)}
		case "SET":
			f.data[nk(args[1])] = args[2]
		case "GET":
			if d, ok := f.data[nk(args[1])]; ok {
				rep = &agentpb.ValkeyReply{Str: []byte(d)}
			} else {
				rep = &agentpb.ValkeyReply{IsNil: true}
			}
		case "EXISTS":
			rep = &agentpb.ValkeyReply{IsInt: true}
			if _, ok := f.data[nk(args[1])]; ok {
				rep.Int = 1
			}
		case "TYPE":
			rep = &agentpb.ValkeyReply{Str: []byte("none")}
			if strings.HasSuffix(args[1], ":hashkey") {
				rep = &agentpb.ValkeyReply{Str: []byte("hash")}
			} else if _, ok := f.data[nk(args[1])]; ok {
				rep = &agentpb.ValkeyReply{Str: []byte("string")}
			}
		case "STRLEN":
			rep = &agentpb.ValkeyReply{IsInt: true, Int: int64(len(f.data[nk(args[1])]))}
		case "PTTL", "MEMORY":
			rep = &agentpb.ValkeyReply{IsInt: true, Int: -1}
		case "UNLINK":
			_, ok := f.data[nk(args[1])]
			delete(f.data, nk(args[1]))
			rep = &agentpb.ValkeyReply{IsInt: true}
			if ok {
				rep.Int = 1
			}
		case "SCAN":
			var keys []*agentpb.ValkeyReply
			pfx := strings.TrimSuffix(args[3], "*")
			for k := range f.data {
				if k, ok := strings.CutPrefix(k, node+"\x00"); ok && strings.HasPrefix(k, pfx) {
					keys = append(keys, &agentpb.ValkeyReply{Str: []byte(k)})
				}
			}
			rep = &agentpb.ValkeyReply{IsArray: true, Array: []*agentpb.ValkeyReply{{Str: []byte("0")}, {IsArray: true, Array: keys}}}
		}
		res.Replies = append(res.Replies, rep)
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Valkey{Valkey: res}}, nil
}

func (f *fakeAgents) Subscribe(string) (<-chan *agentpb.LogChunk, func()) { return nil, func() {} }

func (f *fakeAgents) commands(node string) [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]string(nil), f.execs[node]...)
}

type fakeTeardown struct {
	st      store.Store
	mu      sync.Mutex
	deleted []string
}

func (f *fakeTeardown) DeleteService(ctx context.Context, orgID, serviceID string) (*core.TeardownReport, error) {
	f.mu.Lock()
	f.deleted = append(f.deleted, serviceID)
	f.mu.Unlock()
	return &core.TeardownReport{}, f.st.Org(orgID).DeleteService(ctx, serviceID)
}

type kicks struct{ n int }

func (k *kicks) Kick() { k.n++ }

type pushes struct {
	mu   sync.Mutex
	envs []string
}

func (p *pushes) EnvChanged(_, env string) {
	p.mu.Lock()
	p.envs = append(p.envs, env)
	p.mu.Unlock()
}

type fixture struct {
	st         *memstore.Store
	m          *Manager
	agents     *fakeAgents
	td         *fakeTeardown
	kick       *kicks
	push       *pushes
	prod, prev *core.Environment
	other      *core.Environment // production of a project in another org
}

func setup(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	st := memstore.New()
	f := &fixture{st: st, agents: &fakeAgents{}, td: &fakeTeardown{st: st}, kick: &kicks{}, push: &pushes{}}
	var err error
	if f.prod, err = st.Org("org1").CreateProject(ctx, &core.Project{ID: "prj1", Name: "shop"}); err != nil {
		t.Fatal(err)
	}
	f.prev = &core.Environment{ID: "env_pr1", ProjectID: "prj1", Kind: core.EnvPreview, Name: "pr-1", Status: core.EnvActive}
	if err := st.Org("org1").CreateEnvironment(ctx, f.prev); err != nil {
		t.Fatal(err)
	}
	if f.other, err = st.Org("org2").CreateProject(ctx, &core.Project{ID: "prj2", Name: "two"}); err != nil {
		t.Fatal(err)
	}
	f.m = &Manager{Store: st, Box: fakeBox{}, Agents: f.agents, Teardown: f.td, Deploys: f.kick, Push: f.push}
	return f
}

// live makes the Valkey's deployment live: a healthy instance in production, then the hook.
func (f *fixture) live(t *testing.T, node string) *store.ProjectValkey {
	t.Helper()
	ctx := context.Background()
	os := f.st.Org("org1")
	pv, err := os.ProjectValkey(ctx, "prj1")
	if err != nil {
		t.Fatal(err)
	}
	inst := &core.Instance{ID: "ins_" + node, ServiceID: pv.ServiceID, EnvironmentID: f.prod.ID, NodeID: node, ContainerID: "ctr_" + node,
		BackendAddr: "100.64.0.9:31000", State: core.InstanceHealthy, CreatedAt: time.Now()}
	if err := os.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	svc, _ := os.Service(ctx, pv.ServiceID)
	f.m.DeploymentFinished("org1", core.Deployment{}, *svc, *f.prod, core.DeployLive, "")
	f.m.Wait()
	pv, _ = os.ProjectValkey(ctx, "prj1")
	return pv
}

func TestEnableProvisionsValkey(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	os := f.st.Org("org1")
	v, ch, err := f.m.Set(ctx, "org1", "prj1", "kv", true, "", "usr_1")
	if err != nil {
		t.Fatal(err)
	}
	if !v.KV.Enabled || v.Valkey.Status != store.ValkeyProvisioning || v.Valkey.MemoryLimitMB != DefaultMemoryMB || ch.Valkey != store.ValkeyProvisioning {
		t.Fatalf("view %+v change %+v", v, ch)
	}
	pv, err := os.ProjectValkey(ctx, "prj1")
	if err != nil {
		t.Fatal(err)
	}
	svc, err := os.Service(ctx, pv.ServiceID)
	if err != nil {
		t.Fatal(err)
	}
	if svc.Platform != core.PlatformValkey || svc.Source.Image != Image || !svc.Stateful || svc.Public || svc.Strategy != core.StrategyRecreate ||
		svc.Port != Port || len(svc.Volumes) != 1 || svc.Resources.MemoryMB != 128 || svc.Source.DatabaseKind != "redis" {
		t.Fatalf("service %+v", svc)
	}
	script := strings.Join(svc.Command, " ")
	for _, want := range []string{"--maxmemory 64mb", "--maxmemory-policy noeviction", "--appendonly yes", "--appendfsync everysec", "--aclfile", "--databases 1"} {
		if !strings.Contains(script, want) {
			t.Fatalf("command lacks %q: %s", want, script)
		}
	}
	ds, _ := os.Deployments(ctx, svc.ID, f.prod.ID, 10)
	if len(ds) != 1 || ds[0].Status != core.DeployQueued || f.kick.n != 1 {
		t.Fatalf("deployments %+v kicks %d", ds, f.kick.n)
	}
	if ds, _ := os.Deployments(ctx, svc.ID, f.prev.ID, 10); len(ds) != 0 {
		t.Fatal("the Valkey was queued in a preview")
	}
	// A second Valkey-backed capability shares it.
	if _, ch, err := f.m.Set(ctx, "org1", "prj1", "queues", true, "", "usr_1"); err != nil || ch.Valkey != "" {
		t.Fatalf("queues: %v %+v", err, ch)
	}
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "cron", true, "", "usr_1"); err != nil {
		t.Fatal(err)
	}
	svcs, _ := os.Services(ctx, "prj1")
	if len(svcs) != 1 {
		t.Fatalf("%d services", len(svcs))
	}
	// Unknown capability, other org's project.
	var ce *Error
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "workers", true, "", ""); !errors.As(err, &ce) || ce.Status != 404 {
		t.Fatalf("unknown: %v", err)
	}
	if _, _, err := f.m.Set(ctx, "org2", "prj1", "kv", true, "", ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("other org: %v", err)
	}
	if _, err := f.m.Get(ctx, "org2", "prj1"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("other org get: %v", err)
	}
	if v, _ := f.m.Get(ctx, "org2", "prj2"); v.KV.Enabled || v.Valkey.Status != "none" {
		t.Fatalf("other project: %+v", v)
	}
}

func TestReadyAppliesEnvironmentUsers(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "kv", true, "", ""); err != nil {
		t.Fatal(err)
	}
	pv := f.live(t, "nodeA")
	if pv.Status != store.ValkeyReady {
		t.Fatalf("status %s", pv.Status)
	}
	previewUser, _ := f.st.Org("org1").ValkeyUser(ctx, "env_resources_prj1")
	cmds := f.agents.commands("nodeA")
	users := map[string][]string{}
	for _, c := range cmds {
		if c[0] == "ACL" && c[1] == "SETUSER" {
			users[c[2]] = c[3:]
		}
	}
	if len(users) != 2 || users[UserName(f.prod.ID)] == nil || users[previewUser.Username] == nil {
		t.Fatalf("users %v", users)
	}
	prev := users[previewUser.Username]
	for _, want := range []string{"reset", "~" + UserPrefix(previewUser) + "*", "resetchannels", "&" + UserPrefix(previewUser) + "*", "-@dangerous", "-@admin", "-keys", "-scan", "-flushall", "-acl", "-config"} {
		if !slices.Contains(prev, want) {
			t.Fatalf("preview rules lack %q: %v", want, prev)
		}
	}
	for _, r := range prev {
		if strings.HasPrefix(r, ">") {
			t.Fatal("a clear-text password went to Valkey")
		}
		if strings.HasPrefix(r, "~") && r != "~"+UserPrefix(previewUser)+"*" {
			t.Fatalf("preview may reach other keys: %s", r)
		}
	}
	if last := cmds[len(cmds)-1]; last[0] != "ACL" || last[1] != "SAVE" {
		t.Fatalf("not saved: %v", last)
	}

	// The kv entry of the agents and the container env agree on the user and password.
	kv, err := f.m.EnvKV(ctx, "org1", "prj1", f.prev.ID)
	if err != nil || kv == nil || kv.GetBackend() != "100.64.0.9:31000" || kv.GetUser() != previewUser.Username || kv.GetPrefix() != UserPrefix(previewUser) {
		t.Fatalf("EnvKV %+v %v", kv, err)
	}
	run := &agentpb.RunContainer{InstanceId: "ins_app", Env: map[string]string{"A": "1"},
		Labels: map[string]string{"berth.org": "org1", "berth.env": f.prev.ID, "berth.service": "svc_app"}}
	if err := f.st.Org("org1").CreateService(ctx, &core.Service{ID: "svc_app", ProjectID: "prj1", Slug: "app", Name: "app"}); err != nil {
		t.Fatal(err)
	}
	a := Agents{Inner: f.agents, Manager: f.m}
	if _, err := a.Send(ctx, "nodeB", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Run{Run: run}}); err != nil {
		t.Fatal(err)
	}
	got := f.agents.runs[len(f.agents.runs)-1]
	u, err := url.Parse(got.GetEnv()[EnvKVURL])
	if err != nil {
		t.Fatal(err)
	}
	pw, _ := u.User.Password()
	if u.User.Username() != kv.GetUser() || pw != kv.GetPassword() || u.Host != PlaceholderHost || u.Path != "/0" ||
		got.GetEnv()[EnvKVPrefix] != UserPrefix(previewUser) || !got.GetKvGateway() || !slices.Contains(got.GetRedact(), pw) {
		t.Fatalf("run %+v", got)
	}
	if run.GetEnv()[EnvKVURL] != "" {
		t.Fatal("the caller's message was changed")
	}
	// Production and the preview have different passwords.
	kvProd, _ := f.m.EnvKV(ctx, "org1", "prj1", f.prod.ID)
	if kvProd.GetPassword() == kv.GetPassword() || kvProd.GetUser() == kv.GetUser() {
		t.Fatal("production and preview share credentials")
	}
	// The Valkey container gets the platform label and no kv variables.
	pvs, _ := f.st.Org("org1").ProjectValkey(ctx, "prj1")
	vrun := &agentpb.RunContainer{Labels: map[string]string{"berth.org": "org1", "berth.env": f.prod.ID, "berth.service": pvs.ServiceID}}
	if _, err := a.Send(ctx, "nodeA", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Run{Run: vrun}}); err != nil {
		t.Fatal(err)
	}
	got = f.agents.runs[len(f.agents.runs)-1]
	if got.GetLabels()[LabelPlatform] != core.PlatformValkey || got.GetEnv()[EnvKVURL] != "" {
		t.Fatalf("valkey run %+v", got)
	}
	// A spoofed label on another service never reaches the agent: labels are the panel's.
	// Queues on, kv off: apps get no BERTH_KV_URL, agents no kv entry.
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "queues", true, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "kv", false, "", ""); err != nil {
		t.Fatalf("kv off with queues on needs no confirmation: %v", err)
	}
	if kv, _ := f.m.EnvKV(ctx, "org1", "prj1", f.prev.ID); kv != nil {
		t.Fatalf("kv entry with kv off: %+v", kv)
	}
	if _, err := a.Send(ctx, "nodeB", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Run{Run: run}}); err != nil {
		t.Fatal(err)
	}
	if got := f.agents.runs[len(f.agents.runs)-1]; got.GetEnv()[EnvKVURL] != "" || got.GetKvGateway() {
		t.Fatalf("kv off: %+v", got)
	}
	// Usage is recorded by the reconcile.
	f.m.Reconcile(ctx)
	if v, _ := f.m.Get(ctx, "org1", "prj1"); v.Valkey.UsedBytes != 4242 || v.Valkey.NodeID != "nodeA" {
		t.Fatalf("view %+v", v.Valkey)
	}
}

func TestPreviewLifecycle(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	os := f.st.Org("org1")
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "kv", true, "", ""); err != nil {
		t.Fatal(err)
	}
	f.live(t, "nodeA")
	first, err := f.m.EnvKV(ctx, "org1", "prj1", f.prev.ID)
	if err != nil {
		t.Fatal(err)
	}
	pr2 := &core.Environment{ID: "env_pr2", ProjectID: "prj1", Kind: core.EnvPreview, Name: "pr-2", Status: core.EnvActive}
	if err := os.CreateEnvironment(ctx, pr2); err != nil {
		t.Fatal(err)
	}
	second, err := f.m.EnvKV(ctx, "org1", "prj1", pr2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if first.User != second.User || first.Password != second.Password || first.Prefix != second.Prefix {
		t.Fatal("previews did not share resource credentials")
	}
	if _, err := os.ValkeyUser(ctx, pr2.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("created per-PR identity")
	}
	if err := f.m.KVPut(ctx, "org1", "prj1", f.prev.ID, "", "shared", []byte("retained"), 0); err != nil {
		t.Fatal(err)
	}
	n := len(f.agents.commands("nodeA"))
	if err := os.UpdateEnvironmentStatus(ctx, f.prev.ID, core.EnvActive, core.EnvDeleted, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Drop(ctx, "org1", f.prev.ID); err != nil {
		t.Fatal(err)
	}
	f.m.Reconcile(ctx)
	for _, cmd := range f.agents.commands("nodeA")[n:] {
		if cmd[0] == "EVAL" || cmd[0] == "UNLINK" {
			t.Fatalf("destructive cleanup: %v", cmd)
		}
	}
	val, err := f.m.KVGet(ctx, "org1", "prj1", pr2.ID, "", "shared")
	if err != nil || val.Value != "retained" {
		t.Fatalf("shared data lost: %+v %v", val, err)
	}
	if kv, _ := f.m.EnvKV(ctx, "org1", "prj1", f.prev.ID); kv != nil {
		t.Fatal("closed deployment has KV access")
	}
}

func TestDisableLastDeletesValkey(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	os := f.st.Org("org1")
	for _, c := range []string{"kv", "queues"} {
		if _, _, err := f.m.Set(ctx, "org1", "prj1", c, true, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	f.live(t, "nodeA")
	pv, _ := os.ProjectValkey(ctx, "prj1")
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "queues", false, "", ""); err != nil {
		t.Fatalf("not the last one: %v", err)
	}
	for _, confirm := range []string{"", "SHOP", "two"} {
		if _, _, err := f.m.Set(ctx, "org1", "prj1", "kv", false, confirm, ""); !errors.Is(err, ErrConfirm) {
			t.Fatalf("confirm %q: %v", confirm, err)
		}
	}
	if caps, _ := os.ProjectCapabilities(ctx, "prj1"); !slices.Contains(caps, "kv") {
		t.Fatal("refused disable changed the capability")
	}
	v, ch, err := f.m.Set(ctx, "org1", "prj1", "kv", false, "shop", "usr_1")
	if err != nil {
		t.Fatal(err)
	}
	if ch.Valkey != store.ValkeyDeleting || v.Valkey.Status != store.ValkeyDeleting && v.Valkey.Status != "none" {
		t.Fatalf("view %+v change %+v", v.Valkey, ch)
	}
	f.m.Wait()
	if len(f.td.deleted) != 1 || f.td.deleted[0] != pv.ServiceID {
		t.Fatalf("teardown %v", f.td.deleted)
	}
	if _, err := os.ProjectValkey(ctx, "prj1"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("valkey row: %v", err)
	}
	if us, _ := os.ValkeyUsers(ctx, "prj1"); len(us) != 0 {
		t.Fatalf("users %v", us)
	}
	if v, _ := f.m.Get(ctx, "org1", "prj1"); v.Valkey.Status != "none" || v.KV.Enabled {
		t.Fatalf("after: %+v", v)
	}
	// Disabling again needs no confirmation (nothing to delete); enabling again provisions anew.
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "kv", false, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, ch, err := f.m.Set(ctx, "org1", "prj1", "alarms", true, "", ""); err != nil || ch.Valkey != store.ValkeyProvisioning {
		t.Fatalf("re-enable %v %+v", err, ch)
	}
}

func TestFailedValkeyRetries(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	os := f.st.Org("org1")
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "kv", true, "", ""); err != nil {
		t.Fatal(err)
	}
	pv, _ := os.ProjectValkey(ctx, "prj1")
	svc, _ := os.Service(ctx, pv.ServiceID)
	f.m.DeploymentFinished("org1", core.Deployment{}, *svc, *f.prod, core.DeployFailed, "no node can run it")
	f.m.Wait()
	if v, _ := f.m.Get(ctx, "org1", "prj1"); v.Valkey.Status != store.ValkeyFailed || v.Valkey.Error != "no node can run it" {
		t.Fatalf("view %+v", v.Valkey)
	}
	// Enabling (again) retries.
	if _, ch, err := f.m.Set(ctx, "org1", "prj1", "kv", true, "", ""); err != nil || ch.Valkey != store.ValkeyProvisioning {
		t.Fatalf("retry %v %+v", err, ch)
	}
	ds, _ := os.Deployments(ctx, svc.ID, f.prod.ID, 10)
	if len(ds) != 2 || f.kick.n != 2 {
		t.Fatalf("deployments %d kicks %d", len(ds), f.kick.n)
	}
	// A provisioning Valkey whose deployment went away (cancelled) is marked failed.
	for _, d := range ds {
		_ = os.UpdateDeploymentStatus(ctx, d.ID, core.DeployQueued, core.DeployCancelled, "", time.Now())
	}
	f.m.Reconcile(ctx)
	if v, _ := f.m.Get(ctx, "org1", "prj1"); v.Valkey.Status != store.ValkeyFailed {
		t.Fatalf("view %+v", v.Valkey)
	}
}

func TestKVBrowser(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	if _, err := f.m.KVList(ctx, "org1", "prj1", f.prod.ID, "", "", "", 10); !errors.Is(err, ErrDisabled) {
		t.Fatalf("kv off: %v", err)
	}
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "kv", true, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.KVList(ctx, "org1", "prj1", f.prod.ID, "", "", "", 10); !errors.Is(err, ErrNotReady) {
		t.Fatalf("provisioning: %v", err)
	}
	f.live(t, "nodeA")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(f.m.KVPut(ctx, "org1", "prj1", f.prod.ID, "", "user/1", []byte("alice"), 0))
	must(f.m.KVPut(ctx, "org1", "prj1", f.prev.ID, "", "user/1", []byte("preview"), 60))
	v, err := f.m.KVGet(ctx, "org1", "prj1", f.prod.ID, "", "user/1")
	if err != nil || v.Value != "alice" || v.Encoding != "utf8" {
		t.Fatalf("get %+v %v", v, err)
	}
	must(f.m.KVPut(ctx, "org1", "prj1", f.prod.ID, "", "bin", []byte{0xff, 0x00}, 0))
	if v, _ := f.m.KVGet(ctx, "org1", "prj1", f.prod.ID, "", "bin"); v.Encoding != "base64" || v.Value != "/wA=" {
		t.Fatalf("binary %+v", v)
	}
	page, err := f.m.KVList(ctx, "org1", "prj1", f.prod.ID, "", "user/", "", 10)
	if err != nil || len(page.Items) != 1 || page.Items[0].Key != "user/1" {
		t.Fatalf("list %+v %v", page, err)
	}
	prevUser, err := f.st.Org("org1").ValkeyUser(ctx, "env_resources_prj1")
	if err != nil {
		t.Fatal(err)
	}
	// Every key the browser touched is under its environment's prefix.
	for _, c := range f.agents.commands("nodeA") {
		switch c[0] {
		case "SET", "GET", "TYPE", "STRLEN", "UNLINK":
			if !strings.HasPrefix(c[1], "e:"+f.prod.ID+":") && !strings.HasPrefix(c[1], UserPrefix(prevUser)) {
				t.Fatalf("outside a prefix: %v", c)
			}
		case "SCAN":
			if c[3] != `e:`+f.prod.ID+`:user/*` {
				t.Fatalf("scan %v", c)
			}
		}
	}
	must(f.m.KVDelete(ctx, "org1", "prj1", f.prod.ID, "", "user/1"))
	var ce *Error
	if err := f.m.KVDelete(ctx, "org1", "prj1", f.prod.ID, "", "user/1"); !errors.As(err, &ce) || ce.Status != 404 {
		t.Fatalf("second delete %v", err)
	}
	if v, _ := f.m.KVGet(ctx, "org1", "prj1", f.prev.ID, "", "user/1"); v.Value != "preview" {
		t.Fatal("the preview's key went with production's")
	}
	// Another org's environment, another project's environment, glob characters in the prefix.
	if _, err := f.m.KVGet(ctx, "org2", "prj1", f.prod.ID, "", "user/1"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("other org: %v", err)
	}
	if _, err := f.m.KVGet(ctx, "org1", "prj1", f.other.ID, "", "x"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("other project env: %v", err)
	}
	if g := globEscape("a*b?[c]\\"); g != `a\*b\?\[c\]\\` {
		t.Fatalf("glob %s", g)
	}
	if err := f.m.KVPut(ctx, "org1", "prj1", f.prod.ID, "", "", []byte("x"), 0); !errors.As(err, &ce) || ce.Status != 422 {
		t.Fatalf("empty key %v", err)
	}
	// Keys of other types are shown read-only: no value, no overwrite.
	if _, err := f.m.KVGet(ctx, "org1", "prj1", f.prod.ID, "", "hashkey"); !errors.As(err, &ce) || ce.Status != 409 || ce.Code != "conflict" {
		t.Fatalf("get a hash: %v", err)
	}
	if err := f.m.KVPut(ctx, "org1", "prj1", f.prod.ID, "", "hashkey", []byte("x"), 0); !errors.As(err, &ce) || ce.Status != 409 {
		t.Fatalf("put over a hash: %v", err)
	}
}

// Connected: every node of this fake is connected (what an Agents without the method meant before).
func (*fakeAgents) Connected(string) bool { return true }
