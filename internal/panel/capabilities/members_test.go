package capabilities

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

func status(err error) int {
	if e, ok := errors.AsType[*Error](err); ok {
		return e.Status
	}
	return 0
}

func TestValkeyMembers(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	os := f.st.Org("org1")
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "kv", true, "", ""); err != nil {
		t.Fatal(err)
	}
	pv := f.live(t, "nodeA")
	for _, n := range []int{0, 2, 4, 6} {
		if _, err := f.m.SetMembers(ctx, "org1", "prj1", "", n, "usr_1"); status(err) != http.StatusUnprocessableEntity {
			t.Fatalf("%d members: %v", n, err)
		}
	}
	if _, err := f.m.SetMembers(ctx, "org2", "prj1", "", 3, "usr_1"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("another org's project: %v", err)
	}
	kicks := f.kick.n
	prev, err := f.m.SetMembers(ctx, "org1", "prj1", "", 3, "usr_1")
	if err != nil || prev != 1 || f.kick.n != kicks+1 {
		t.Fatalf("prev %d err %v kicks %d", prev, err, f.kick.n)
	}
	svc, _ := os.Service(ctx, pv.ServiceID)
	if svc.Replicas != 3 || !databases.Replicated(svc) || !strings.Contains(strings.Join(svc.Command, " "), "BERTH_ROLE") {
		t.Fatalf("service %+v", svc)
	}
	ds, _ := os.Deployments(ctx, svc.ID, f.prod.ID, 10)
	if len(ds) == 0 || ds[0].Status != core.DeployQueued {
		t.Fatalf("deployments %+v", ds)
	}
	if _, err := f.m.SetMembers(ctx, "org1", "prj1", "", 1, "usr_1"); status(err) != http.StatusConflict {
		t.Fatalf("back to one member: %v", err)
	}

	// The deployment ran: member 0 (the old copy on nodeA) is the primary, two replicas and
	// a proxy on nodeA.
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
	if err := os.CreateInstance(ctx, &core.Instance{ID: "ins_proxy", ServiceID: svc.ID, EnvironmentID: f.prod.ID, NodeID: "nodeA", ContainerID: "ctr_proxy",
		Member: databases.ProxyMember, BackendAddr: "100.64.0.9:32000", State: core.InstanceHealthy, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	f.m.Reconcile(ctx)

	tg, err := f.m.target(ctx, os, pv)
	if err != nil || tg.containerID != "ctr_nodeA" || tg.backend != "100.64.0.9:32000" || len(tg.members) != 3 {
		t.Fatalf("target %+v %v", tg, err)
	}
	// ACLs do not replicate: every member has the environment users, the proxy none.
	for _, n := range []string{"nodeA", "nodeB", "nodeC"} {
		if !slices.ContainsFunc(f.agents.commands(n), func(c []string) bool { return c[0] == "ACL" && c[1] == "SETUSER" && c[2] == UserName(f.prod.ID) }) {
			t.Fatalf("no users on %s: %v", n, f.agents.commands(n))
		}
	}
	for _, c := range f.agents.commands("nodeA") {
		if c[0] == "INFO" || c[0] == "ACL" {
			continue
		}
		t.Fatalf("unexpected command %v", c)
	}
	v, err := f.m.Get(ctx, "org1", "prj1")
	if err != nil || v.Valkey.Members != 3 || len(v.Valkey.MemberStatus) != 3 || v.Valkey.MemberStatus[0].Role != core.DBPrimary || !v.Valkey.MemberStatus[2].Running {
		t.Fatalf("view %+v %v", v.Valkey, err)
	}
	kv, err := f.m.EnvKV(ctx, "org1", "prj1", f.prod.ID)
	if err != nil || kv.GetBackend() != "100.64.0.9:32000" {
		t.Fatalf("clients must reach the primary through the proxy: %v %v", kv.GetBackend(), err)
	}

	// A newer proxy on a lost node is passed over: every node gets the same address.
	for n, st := range map[string]core.NodeStatus{"nodeA": core.NodeOnline, "nodeB": core.NodeOffline} {
		if err := f.st.System().UpsertNode(ctx, &core.Node{ID: n, Name: n, Status: st}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.CreateInstance(ctx, &core.Instance{ID: "ins_proxy_b", ServiceID: svc.ID, EnvironmentID: f.prod.ID, NodeID: "nodeB", ContainerID: "ctr_proxy_b",
		Member: databases.ProxyMember, BackendAddr: "100.64.0.8:32000", State: core.InstanceHealthy, CreatedAt: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if tg, err := f.m.target(ctx, os, pv); err != nil || tg.backend != "100.64.0.9:32000" || tg.acks != 1 {
		t.Fatalf("target %+v %v, want the proxy on the online node and one replica ack", tg, err)
	}
}
