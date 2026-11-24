package capabilities

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// resolverBox is fakeBox that also resolves the Valkey's variables, as secrets.Box does.
type resolverBox struct {
	fakeBox
	pw string
}

func (b resolverBox) Resolve(context.Context, store.OrgStore, string, string) (map[string]string, []string, error) {
	return map[string]string{passwordEnv: b.pw}, nil, nil
}

// A Valkey with several members and no proxy: KV and queue entries list every member (the
// primary first) with the probe derived from the admin password, and every member gets the probe
// user; with a proxy, the entries are what they were.
func TestValkeyForwarderEntries(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	const admin = "kv-admin-password"
	f.m.Box = resolverBox{pw: admin}
	os := f.st.Org("org1")
	for _, c := range []string{"kv", "queues"} {
		if _, _, err := f.m.Set(ctx, "org1", "prj1", c, true, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	pv := f.live(t, "nodeA") // member 0 on nodeA, 100.64.0.9:31000
	if _, err := f.m.SetMembers(ctx, "org1", "prj1", "", 3, "usr_1"); err != nil {
		t.Fatal(err)
	}
	svc, _ := os.Service(ctx, pv.ServiceID)
	for i, n := range []string{"nodeA", "nodeB", "nodeC"} {
		role := core.DBReplica
		if i == 0 {
			role = core.DBPrimary
		}
		if err := os.PutDBMember(ctx, &core.DBMember{ServiceID: svc.ID, EnvironmentID: f.prod.ID, Ordinal: i, NodeID: n, Role: role, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if i > 0 {
			if err := os.CreateInstance(ctx, &core.Instance{ID: "ins_m_" + n, ServiceID: svc.ID, EnvironmentID: f.prod.ID, NodeID: n, ContainerID: "ctr_m_" + n,
				Member: i, BackendAddr: "100.64.0.1" + n[4:] + ":31000", State: core.InstanceHealthy, CreatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}
	}
	f.m.Reconcile(ctx)
	hash := core.RedisProbePasswordHash(admin)
	for _, n := range []string{"nodeA", "nodeB", "nodeC"} {
		if !slices.ContainsFunc(f.agents.commands(n), func(c []string) bool {
			return slices.Equal(c, []string{"ACL", "SETUSER", core.RedisProbeUser, "reset", "on", "#" + hash, "-@all", "+role", "+ping"})
		}) {
			t.Fatalf("no probe user on %s: %v", n, f.agents.commands(n))
		}
		for _, c := range f.agents.commands(n) {
			if strings.Contains(strings.Join(c, " "), core.RedisProbePassword(admin)) || strings.Contains(strings.Join(c, " "), admin) {
				t.Fatalf("plaintext password in a command on %s", n)
			}
		}
	}
	probe := core.RedisProbePassword(admin)
	kv, err := f.m.EnvKV(ctx, "org1", "prj1", f.prod.ID)
	if err != nil {
		t.Fatal(err)
	}
	var addrs []string
	for _, b := range kv.GetMembers() {
		addrs = append(addrs, b.GetAddr()+"@"+b.GetNodeId())
	}
	sorted := slices.Sorted(slices.Values(addrs))
	if kv.GetBackend() != "100.64.0.9:31000" || len(addrs) != 3 || addrs[0] != "100.64.0.9:31000@nodeA" ||
		!slices.Equal(sorted, []string{"100.64.0.1B:31000@nodeB", "100.64.0.1C:31000@nodeC", "100.64.0.9:31000@nodeA"}) {
		t.Fatalf("kv backend %s members %v (the primary first)", kv.GetBackend(), addrs)
	}
	if kv.GetProbe().GetUser() != core.RedisProbeUser || kv.GetProbe().GetPassword() != probe {
		t.Fatalf("kv members %v probe %v", addrs, kv.GetProbe())
	}
	eq, err := f.m.EnvQueues(ctx, "org1", "prj1", f.prod.ID)
	if err != nil || len(eq.GetMembers()) != 3 || eq.GetProbe().GetPassword() != probe || eq.GetBackend() != "100.64.0.9:31000" {
		t.Fatalf("queues %v %v", eq, err)
	}

	// A proxy: today's entries.
	if err := os.CreateInstance(ctx, &core.Instance{ID: "ins_proxy", ServiceID: svc.ID, EnvironmentID: f.prod.ID, NodeID: "nodeA", ContainerID: "ctr_proxy",
		Member: databases.ProxyMember, BackendAddr: "100.64.0.9:32000", State: core.InstanceHealthy, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := f.st.System().UpsertNode(ctx, &core.Node{ID: "nodeA", Name: "nodeA", Status: core.NodeOnline}); err != nil {
		t.Fatal(err)
	}
	kv, _ = f.m.EnvKV(ctx, "org1", "prj1", f.prod.ID)
	if kv.GetBackend() != "100.64.0.9:32000" || kv.GetMembers() != nil || kv.GetProbe() != nil {
		t.Fatalf("with a proxy: %v", kv)
	}

	// A Box that cannot resolve variables: no probe, the backend alone.
	f.m.Box = fakeBox{}
	if err := os.UpdateInstanceRouting(ctx, "ins_proxy", core.InstanceHealthy, core.InstanceStopped, 0); err != nil {
		t.Fatal(err)
	}
	kv, _ = f.m.EnvKV(ctx, "org1", "prj1", f.prod.ID)
	if kv.GetMembers() != nil || kv.GetProbe() != nil {
		t.Fatalf("without the admin password: %v", kv)
	}
}

// The start script writes the probe user after the default user and replaces an older one.
func TestValkeyStartScriptProbeUser(t *testing.T) {
	dir := t.TempDir()
	acl := filepath.Join(dir, "users.acl")
	if err := os.WriteFile(acl, []byte("user default on #old ~* &* +@all\nuser berth-probe on #old -@all +role +ping\nuser env-x on #abc ~e:x:* +@all\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := strings.ReplaceAll(startScript, "/data/users.acl", acl)
	script = script[:strings.Index(script, "set -- ")] + `cat "$f"`
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "REDIS_PASSWORD=adminpw"}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	want := "user berth-probe on #" + core.RedisProbePasswordHash("adminpw") + " " + core.RedisProbeRules
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "user default on #") || lines[1] != want || lines[2] != "user env-x on #abc ~e:x:* +@all" {
		t.Fatalf("users.acl:\n%s", out)
	}
	if strings.Contains(string(out), core.RedisProbePassword("adminpw")) {
		t.Fatal("plaintext probe password in the ACL file")
	}
}

// Draining the Valkey's proxies outside a deployment re-pushes every environment's entries.
func TestValkeyBackendsChangedPushes(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "kv", true, "", ""); err != nil {
		t.Fatal(err)
	}
	pv := f.live(t, "nodeA")
	svc, _ := f.st.Org("org1").Service(ctx, pv.ServiceID)
	take := func() []string {
		f.push.mu.Lock()
		defer f.push.mu.Unlock()
		out := f.push.envs
		f.push.envs = nil
		return out
	}
	take()
	f.m.BackendsChanged("org1", core.Service{ID: "svc_other", ProjectID: "prj1"}, *f.prod)
	if got := take(); len(got) != 0 {
		t.Fatalf("pushed for another service: %v", got)
	}
	f.m.BackendsChanged("org1", *svc, *f.prod)
	if got := take(); !slices.Contains(got, f.prod.ID) || !slices.Contains(got, f.prev.ID) {
		t.Fatalf("pushed %v", got)
	}
}

// A Valkey member promoted in place keeps its replica container: a restart of that same
// container (same start token in the promoted file) starts as the primary, so an OOM kill
// before the next deployment does not make it follow the old primary, which is its replica now.
// A new container drops a stale file and follows its primary.
func TestValkeyMemberStartsPromotedInPlace(t *testing.T) {
	bin := t.TempDir()
	_, e1 := os.Stat("/usr/bin/sha256sum")
	_, e2 := os.Stat("/bin/sha256sum")
	if e1 != nil && e2 != nil { // macOS has shasum only
		if err := os.WriteFile(filepath.Join(bin, "sha256sum"), []byte("#!/bin/sh\nexec shasum -a 256\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	render := func(file, token string) (string, bool) {
		dir := t.TempDir()
		promoted := filepath.Join(dir, "berth-promoted")
		if file != "" {
			if err := os.WriteFile(promoted, []byte(file+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		script := strings.ReplaceAll(startScript, "/data/", dir+"/")
		script = script[:strings.Index(script, "exec docker-entrypoint.sh")] + `cat "$cfg"`
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "REDIS_PASSWORD=pw", "BERTH_ROLE=replica", "BERTH_PRIMARY_HOST=x--m0",
			"BERTH_MEMBER_HOST=x--m1", core.DBStartTokenEnv + "=" + token}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v:\n%s", err, out)
		}
		_, serr := os.Stat(promoted)
		return string(out), serr == nil
	}
	if out, kept := render("tok-a", "tok-a"); strings.Contains(out, "replicaof") || !kept {
		t.Errorf("same container: replicaof present or mark dropped (kept %v):\n%s", kept, out)
	}
	if out, kept := render("tok-a", "tok-b"); !strings.Contains(out, "replicaof x--m0 6379\n") || kept {
		t.Errorf("new container: no replicaof or stale mark kept (kept %v):\n%s", kept, out)
	}
	if out, _ := render("", "tok-a"); !strings.Contains(out, "replicaof x--m0 6379\n") {
		t.Errorf("unmarked replica:\n%s", out)
	}
	if out, _ := render("tok-a", ""); !strings.Contains(out, "replicaof x--m0 6379\n") {
		t.Errorf("container without a token:\n%s", out)
	}
}
