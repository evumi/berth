package config

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// fakeStorage is a StorageSource: the members of the project's storage for bound environments.
type fakeStorage struct {
	mu      sync.Mutex
	members []*agentpb.EnvStorageMember
	bound   map[string]bool // env -> has a binding

	bindings []*agentpb.EnvStorageBinding
	readPort int32
}

func (s *fakeStorage) EnvStorageMembers(_ context.Context, _, _, env string) ([]*agentpb.EnvStorageMember, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*agentpb.EnvStorageMember(nil), s.members...), s.bound[env], nil
}

// EnvStorageKeys makes fakeStorage a StorageKeySource.
func (s *fakeStorage) EnvStorageKeys(context.Context, string, string, string) ([]*agentpb.EnvStorageBinding, int32, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bindings, s.readPort, nil
}

func (s *fakeStorage) setKeys(port int32, bs ...*agentpb.EnvStorageBinding) {
	s.mu.Lock()
	s.bindings, s.readPort = bs, port
	s.mu.Unlock()
}

func (s *fakeStorage) set(ms ...*agentpb.EnvStorageMember) {
	s.mu.Lock()
	s.members = ms
	s.mu.Unlock()
}

func member(addr, node, region string) *agentpb.EnvStorageMember {
	return &agentpb.EnvStorageMember{Addr: addr, NodeId: node, Region: region}
}

func memberList(e *agentpb.EnvConfig) string {
	var out []string
	for _, m := range e.GetStorage().GetMembers() {
		out = append(out, m.GetAddr())
	}
	return strings.Join(out, ",")
}

// Two nodes of one environment get the same members in their own order (their member, their
// region, the rest), the node's region and the gateway port; a node whose agent has no gateway
// and an environment without a binding get nothing; a member change is pushed to the nodes
// whose list it changes.
func TestSyncerPushesStorageMembersPerNode(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	for id, region := range map[string]string{"nA": "us", "nB": "eu", "nOld": "us"} {
		if err := f.st.System().UpsertNode(ctx, &core.Node{ID: id, Region: region}); err != nil {
			t.Fatal(err)
		}
	}
	st := &fakeStorage{bound: map[string]bool{"env_prj1": true}}
	st.set(member("10.0.0.2:9000", "nB", "eu"), member("10.0.0.1:9000", "nA", "us"), member("10.0.0.3:9000", "nC", "us"))
	f.sync.Storage = st
	f.sync.S3Gateway = func(n string) bool { return n != "nOld" }
	f.instance(t, "org1", "i1", f.prod1.ID, "nA", core.InstanceHealthy)
	f.instance(t, "org1", "i2", f.prod1.ID, "nB", core.InstanceHealthy)
	f.instance(t, "org1", "i3", f.prod1.ID, "nOld", core.InstanceHealthy)
	f.instance(t, "org1", "i4", f.prev1.ID, "nA", core.InstanceHealthy) // no binding in the preview
	for _, n := range []string{"nA", "nB", "nOld"} {
		f.sync.NodeConnected(n, true)
	}
	get := func(node string, n int, env string) *agentpb.EnvConfig {
		t.Helper()
		for _, e := range f.send.waitConfigs(t, node, n)[n-1].GetUpsert() {
			if e.GetEnvId() == env {
				return e
			}
		}
		t.Fatalf("%s: no %s in push %d", node, env, n)
		return nil
	}
	a, b := get("nA", 1, "env_prj1"), get("nB", 1, "env_prj1")
	if memberList(a) != "10.0.0.1:9000,10.0.0.3:9000,10.0.0.2:9000" || a.GetStorage().GetRegion() != "us" || a.GetStorage().GetGatewayPort() != core.S3GatewayPort {
		t.Fatalf("nA: %v", a.GetStorage())
	}
	if memberList(b) != "10.0.0.2:9000,10.0.0.1:9000,10.0.0.3:9000" || b.GetStorage().GetRegion() != "eu" {
		t.Fatalf("nB: %v", b.GetStorage())
	}
	if got := get("nOld", 1, "env_prj1"); got.GetStorage() != nil {
		t.Fatalf("an agent without the gateway was sent storage: %v", got.GetStorage())
	}
	if got := get("nA", 1, "env_pr1"); got.GetStorage() != nil {
		t.Fatalf("an environment without a binding was sent storage: %v", got.GetStorage())
	}
	// The members carry their regions and nodes for the agent's own choice.
	if m := a.GetStorage().GetMembers()[0]; m.GetNodeId() != "nA" || m.GetRegion() != "us" {
		t.Fatalf("member %v", m)
	}
	// The member on nC is replaced by one on nB's region: both nodes see the change, nOld not.
	st.set(member("10.0.0.2:9000", "nB", "eu"), member("10.0.0.1:9000", "nA", "us"), member("10.0.0.4:9000", "nD", "eu"))
	for _, n := range []string{"nA", "nB", "nOld"} {
		if err := f.sync.SyncNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	if got := memberList(get("nA", 2, "env_prj1")); got != "10.0.0.1:9000,10.0.0.2:9000,10.0.0.4:9000" {
		t.Fatalf("nA after the replacement: %s", got)
	}
	if got := memberList(get("nB", 2, "env_prj1")); got != "10.0.0.2:9000,10.0.0.4:9000,10.0.0.1:9000" {
		t.Fatalf("nB after the replacement: %s", got)
	}
	if n := len(f.send.configs("nOld")); n != 1 {
		t.Fatalf("a node without the gateway was pushed again (%d) for a member change", n)
	}
	// An unchanged list is not pushed again.
	for _, n := range []string{"nA", "nB"} {
		if err := f.sync.SyncNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(f.send.configs("nA")); n != 2 {
		t.Fatalf("nA pushed %d times", n)
	}
}

// Read standbys and keys (WP4b, WP4c) reach only the agents that serve them: an older gateway
// would forward writes to a read standby and has no read port. The keys are pushed again when
// they change, and their secrets stay out of the fingerprint the panel keeps.
func TestSyncerPushesReadStandbysAndKeysOnlyToAgentsThatServeThem(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	for id, region := range map[string]string{"nNew": "eu", "nOther": "us", "nOld": "eu"} {
		if err := f.st.System().UpsertNode(ctx, &core.Node{ID: id, Region: region}); err != nil {
			t.Fatal(err)
		}
	}
	st := &fakeStorage{bound: map[string]bool{"env_prj1": true}}
	read := member("10.0.0.2:9000", "nB", "eu")
	read.ServiceId, read.ReadOnly = "svc_read", true
	src := member("10.0.0.1:9000", "nA", "us")
	src.ServiceId = "svc_src"
	st.set(src, read)
	binding := func(secret string) *agentpb.EnvStorageBinding {
		return &agentpb.EnvStorageBinding{Id: "sbind_1", Keys: []*agentpb.EnvStorageKey{
			{AccessKey: "AKSRC", SecretKey: secret, ServiceId: "svc_src"},
			{AccessKey: "AKRO", SecretKey: "ro-" + secret, ServiceId: "svc_read", ReadOnly: true}}}
	}
	st.setKeys(core.S3ReadGatewayPort, binding("first-secret-value"))
	f.sync.Storage = st
	f.sync.S3Gateway = func(string) bool { return true }
	f.sync.S3Keys = func(n string) bool { return n != "nOld" }
	for _, n := range []string{"nNew", "nOther", "nOld"} {
		f.instance(t, "org1", "i_"+n, f.prod1.ID, n, core.InstanceHealthy)
		f.sync.NodeConnected(n, true)
	}
	get := func(node string, n int) *agentpb.EnvStorage {
		t.Helper()
		for _, e := range f.send.waitConfigs(t, node, n)[n-1].GetUpsert() {
			if e.GetEnvId() == "env_prj1" {
				return e.GetStorage()
			}
		}
		t.Fatalf("%s: nothing for env_prj1 in push %d", node, n)
		return nil
	}
	isRead := func(s *agentpb.EnvStorage) []string {
		var out []string
		for _, m := range s.GetMembers() {
			if m.GetReadOnly() {
				out = append(out, m.GetServiceId())
			}
		}
		return out
	}
	// The read endpoint follows the node: each node is told its own region, which the agent
	// uses to pick the read standby nearest to it.
	eu, us := get("nNew", 1), get("nOther", 1)
	if eu.GetRegion() != "eu" || us.GetRegion() != "us" {
		t.Fatalf("regions %q %q", eu.GetRegion(), us.GetRegion())
	}
	for name, s := range map[string]*agentpb.EnvStorage{"nNew": eu, "nOther": us} {
		if got := isRead(s); len(got) != 1 || got[0] != "svc_read" || s.GetReadPort() != core.S3ReadGatewayPort || len(s.GetBindings()) != 1 || len(s.GetBindings()[0].GetKeys()) != 2 {
			t.Fatalf("%s: %v", name, s)
		}
	}
	// A gateway that predates the read port: the primary only, no keys, no read port.
	old := get("nOld", 1)
	if len(isRead(old)) != 0 || old.GetReadPort() != 0 || len(old.GetBindings()) != 0 || len(old.GetMembers()) != 1 || old.GetMembers()[0].GetServiceId() != "svc_src" {
		t.Fatalf("nOld: %v", old)
	}
	// A new key (a failover) is pushed to the agents that serve keys, and not to the one that
	// does not (nothing changed for it).
	st.setKeys(core.S3ReadGatewayPort, binding("second-secret-value"))
	for _, n := range []string{"nNew", "nOther", "nOld"} {
		if err := f.sync.SyncNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	if got := get("nNew", 2).GetBindings()[0].GetKeys()[0].GetSecretKey(); got != "second-secret-value" {
		t.Fatalf("the new key was not pushed: %q", got)
	}
	if n := len(f.send.configs("nOld")); n != 1 {
		t.Fatalf("an agent without keys was pushed %d times for a key change", n)
	}
	// An unchanged set is not pushed again, and the panel's fingerprint never holds a secret.
	if err := f.sync.SyncNode(ctx, "nNew"); err != nil {
		t.Fatal(err)
	}
	if n := len(f.send.configs("nNew")); n != 2 {
		t.Fatalf("nNew pushed %d times", n)
	}
	f.sync.mu.Lock()
	defer f.sync.mu.Unlock()
	for node, envs := range f.sync.sent {
		for env, fp := range envs {
			if strings.Contains(fp, "secret-value") {
				t.Fatalf("%s/%s: a secret is in the fingerprint", node, env)
			}
		}
	}
}
