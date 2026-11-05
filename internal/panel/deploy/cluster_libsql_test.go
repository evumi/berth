package deploy

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// keySecrets opens every org secret to seed (a database signing key's seed).
type keySecrets struct {
	fakeSecrets
	seed []byte
}

func (k keySecrets) OpenOrgSecret(context.Context, string, string, string, []byte, []byte) ([]byte, error) {
	return append([]byte(nil), k.seed...), nil
}

// d2Cluster creates a replicated D2 database with a sealed signing key; it returns the key's
// public half.
func d2Cluster(t *testing.T, e *tenv, id string, replicas int) string {
	t.Helper()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	e.o.secrets = keySecrets{seed: priv.Seed()}
	svc := e.service(id, func(s *core.Service) {
		s.Port, s.Public, s.Stateful = 8080, false, true
		s.Replicas, s.Strategy = replicas, core.StrategyRolling
		s.Platform = core.PlatformD2
		s.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "libsql", Image: "ghcr.io/tursodatabase/libsql-server:v0.24.33"}
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/var/lib/sqld"}}
	})
	svc.Command = databases.MemberCommandFor(svc)
	ctx := context.Background()
	os := e.st.Org(e.org)
	if err := os.UpdateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	pub := base64.RawURLEncoding.EncodeToString(priv.Public().(ed25519.PublicKey))
	if err := os.PutDatabaseKey(ctx, &store.DatabaseKey{ServiceID: id, EnvironmentID: e.env, PublicKey: pub, KeyCipher: []byte("sealed"), KeyNonce: []byte("nonce"), CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	return pub
}

// d2WithLostPrimary deploys a three-member D2 database and takes its primary's node offline.
func d2WithLostPrimary(t *testing.T) (*tenv, string, string, map[int]core.Instance) {
	e := newTestEnv(t, 3, func(c *Config) { c.OfflineGrace = time.Hour })
	pub := d2Cluster(t, e, "svc_x", 3)
	d := e.queue("svc_x", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	members := map[int]core.Instance{}
	for o, is := range e.live("svc_x") {
		members[o] = is[0]
	}
	old := members[e.primaryOf("svc_x")].NodeID
	mustOffline(t, e, old, time.Now())
	e.agents.reset()
	return e, old, pub, members
}

// unreachedPrimaryHook answers like replicas whose primary is gone: status at the given
// positions, and a probe that does not reach the primary unless the replica is in alive.
func unreachedPrimaryHook(positions map[string]string, alive map[string]bool) func(string, *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
	return func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		q := m.GetDatabaseControl()
		pos, ok := positions[q.GetContainerId()]
		if q == nil || !ok {
			return nil, nil, false
		}
		r := &agentpb.DatabaseControlResult{Role: "replica", Ready: true, Position: pos}
		switch q.GetOp() {
		case "status":
		case "probe":
			r.Ready = alive[q.GetContainerId()]
		default:
			return nil, nil, false
		}
		res := okRes(m)
		res.Result = &agentpb.CommandResult_DatabaseControl{DatabaseControl: r}
		return res, nil, true
	}
}

func TestD2ClusterStartsMembersWithReplicationTLS(t *testing.T) {
	e := newTestEnv(t, 3)
	d2Cluster(t, e, "svc_x", 3)
	d := e.queue("svc_x", nil)
	e.wait(d.ID, core.DeployLive)
	runs := e.agents.cmds("run")
	if len(runs) != 3 {
		t.Fatalf("runs %d, want one per member", len(runs))
	}
	roles := map[string]int{}
	for _, s := range runs {
		r := s.msg.GetRun()
		roles[r.GetEnv()["BERTH_ROLE"]]++
		files := map[string]*agentpb.ContainerFile{}
		for _, f := range r.GetFiles() {
			files[f.GetPath()] = f
		}
		key := files[databases.ExternalTLSDir+databases.LibSQLReplicationKey]
		if files[databases.ExternalTLSDir+databases.LibSQLReplicationCA] == nil || files[databases.ExternalTLSDir+databases.LibSQLReplicationCert] == nil || key == nil || key.GetMode() != 0o600 {
			t.Fatalf("replication files %v", files)
		}
		if strings.Contains(strings.Join(r.GetCommand(), " "), "PRIVATE KEY") {
			t.Fatal("key material in the command")
		}
	}
	if roles["primary"] != 1 || roles["replica"] != 2 {
		t.Fatalf("roles %v", roles)
	}
	// Every member publishes the replication port, and its address is recorded for east-west.
	for _, s := range runs {
		if xs := s.msg.GetRun().GetExtraPorts(); len(xs) != 1 || xs[0] != databases.LibSQLReplicationPort {
			t.Fatalf("extra ports %v", xs)
		}
	}
	for o, is := range e.live("svc_x") {
		if is[0].ExtraBackends[databases.LibSQLReplicationPort] == "" {
			t.Fatalf("member %d has no replication address: %+v", o, is[0])
		}
	}
}

func TestD2FailoverPromotesTheMostAdvancedReplica(t *testing.T) {
	e, old, pub, members := d2WithLostPrimary(t)
	e.agents.setHook(unreachedPrimaryHook(map[string]string{members[1].ContainerID: "7", members[2].ContainerID: "12"}, nil))
	if err := e.o.failoverNow(context.Background(), old); err != nil && !errors.Is(err, errFailoverPending) {
		t.Fatal(err)
	}
	if p := e.primaryOf("svc_x"); p != 2 {
		t.Fatalf("primary %d, want the replica at the larger replication index", p)
	}
	ms, _ := e.st.Org(e.org).DBMembers(context.Background(), "svc_x", e.env)
	for _, m := range ms {
		if m.Ordinal == 0 && m.Role != core.DBSyncing {
			t.Fatalf("old primary recorded as %q; it must copy the new primary again whatever its container reports", m.Role)
		}
	}
	probes := dbOps(e, "probe")
	if len(probes) != 2 {
		t.Fatalf("probes %d", len(probes))
	}
	claims, err := databases.VerifyToken(pub, probes[0].GetPosition())
	if err != nil || claims["a"] != "ro" || claims["exp"] == nil {
		t.Fatalf("probe token claims %v, %v", claims, err)
	}
	deps, _ := e.st.Org(e.org).Deployments(context.Background(), "svc_x", e.env, 5)
	if len(deps) == 0 || deps[0].Status.Terminal() {
		t.Fatalf("no deployment queued to restart the new primary: %+v", deps)
	}
	// That deployment restarts member 2 as the primary, and member 1 on it.
	e.agents.reset()
	e.o.Kick()
	if d := e.wait(deps[0].ID, core.DeployLive); d == nil {
		t.Fatal("deployment did not go live")
	}
	started := map[int]string{}
	for _, s := range e.agents.cmds("run") {
		r := s.msg.GetRun()
		for o, m := range members {
			if s.node == m.NodeID && o != 0 { // one member per node
				started[o] = r.GetEnv()["BERTH_ROLE"] + "@" + r.GetEnv()["BERTH_PRIMARY_HOST"]
			}
		}
	}
	if !strings.HasPrefix(started[2], "primary") || started[1] != "replica@"+databases.MemberAlias("x", 2) {
		t.Fatalf("restarted %v", started)
	}
}

func TestD2FailoverWaitsWhileAReplicaStillReachesThePrimary(t *testing.T) {
	e, old, _, members := d2WithLostPrimary(t)
	e.agents.setHook(unreachedPrimaryHook(map[string]string{members[1].ContainerID: "7", members[2].ContainerID: "12"},
		map[string]bool{members[1].ContainerID: true}))
	if err := e.o.failoverNow(context.Background(), old); !errors.Is(err, errFailoverPending) {
		t.Fatalf("err %v, want pending", err)
	}
	if p := e.primaryOf("svc_x"); p != 0 {
		t.Fatalf("promoted although the primary is alive: primary %d", p)
	}
}

func TestD2FailoverWaitsWhenAProbeFails(t *testing.T) {
	e, old, _, members := d2WithLostPrimary(t)
	lost := unreachedPrimaryHook(map[string]string{members[1].ContainerID: "7", members[2].ContainerID: "12"}, nil)
	e.agents.setHook(func(n string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "probe" && q.GetContainerId() == members[2].ContainerID {
			return nil, errors.New("container not answering"), true
		}
		return lost(n, m)
	})
	if err := e.o.failoverNow(context.Background(), old); !errors.Is(err, errFailoverPending) {
		t.Fatalf("err %v, want pending", err)
	}
	if p := e.primaryOf("svc_x"); p != 0 {
		t.Fatalf("promoted beside an unknown replica: primary %d", p)
	}
}

func TestReturnedFormerD2PrimaryIsFenced(t *testing.T) {
	e, old, _, members := d2WithLostPrimary(t)
	e.agents.setHook(unreachedPrimaryHook(map[string]string{members[1].ContainerID: "9", members[2].ContainerID: "3"}, nil))
	if err := e.o.failoverNow(context.Background(), old); err != nil && !errors.Is(err, errFailoverPending) {
		t.Fatal(err)
	}
	if e.primaryOf("svc_x") != 1 {
		t.Fatalf("primary %d", e.primaryOf("svc_x"))
	}
	// The old primary's container still runs as a primary when its node returns.
	e.agents.setHook(nil)
	e.agents.reset()
	e.agents.mu.Lock()
	e.agents.offline[old] = false
	e.agents.mu.Unlock()
	if err := e.o.fenceLibSQLPrimaries(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	fences := dbOps(e, "fence")
	if len(fences) != 1 || fences[0].GetContainerId() != members[0].ContainerID {
		t.Fatalf("fences %+v", fences)
	}
}
