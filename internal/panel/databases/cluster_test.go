package databases

import (
	"context"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestMemberNames(t *testing.T) {
	if got := MemberAlias("pg", 3); got != "pg--m3" {
		t.Fatalf("MemberAlias = %q", got)
	}
	for _, tc := range []struct {
		ord  int
		want string
	}{{0, "data"}, {ProxyMember, "data"}, {2, "data-m2"}} {
		if got := MemberVolume("data", tc.ord); got != tc.want {
			t.Errorf("MemberVolume(data, %d) = %q, want %q", tc.ord, got, tc.want)
		}
	}
}

func TestMemberEnv(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ord    int
		role   core.DBRole
		reseed bool
		want   map[string]string
	}{
		{"primary", 0, core.DBPrimary, false, map[string]string{EnvMember: "0", EnvRole: "primary", EnvMemberHost: "pg--m0"}},
		{"replica", 2, core.DBReplica, false, map[string]string{EnvMember: "2", EnvRole: "replica", EnvMemberHost: "pg--m2", EnvPrimaryHost: "pg--m1"}},
		{"syncing reseed", 3, core.DBSyncing, true, map[string]string{EnvMember: "3", EnvRole: "replica", EnvMemberHost: "pg--m3", EnvPrimaryHost: "pg--m1", EnvReseed: "1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := MemberEnv("pg", tc.ord, tc.role, 1, tc.reseed); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("MemberEnv = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestProxyEnv(t *testing.T) {
	want := map[string]string{"BERTH_SLUG": "pg", EnvPrimaryHost: "pg--m1", "BERTH_MAX_ORDINAL": "10"}
	if got := ProxyEnv("pg", 1); !reflect.DeepEqual(got, want) {
		t.Fatalf("ProxyEnv = %v, want %v", got, want)
	}
}

func TestClusterKinds(t *testing.T) {
	for _, kind := range []string{"postgres", "mysql", "redis", "mongodb"} {
		if !Clustered(kind) || MemberCommand(kind) == nil {
			t.Errorf("%s: not clustered or no member command", kind)
		}
		if UsesProxy(kind) != (ProxyImage(kind) != "") || UsesProxy(kind) != (ProxyCommand(kind) != nil) {
			t.Errorf("%s: UsesProxy disagrees with ProxyImage/ProxyCommand", kind)
		}
	}
	if UsesProxy("mongodb") || Clustered("clickhouse") {
		t.Error("mongodb has no proxy; clickhouse is not clustered")
	}
}

// The scripts are constants handed to sh -c; a syntax error would only show at deploy time.
func TestClusterScriptsParse(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	for _, kind := range []string{"postgres", "mysql", "redis", "mongodb"} {
		for _, cmd := range [][]string{MemberCommand(kind), ProxyCommand(kind)} {
			if cmd == nil {
				continue
			}
			if out, err := exec.Command(sh, "-n", "-c", cmd[2]).CombinedOutput(); err != nil {
				t.Errorf("%s: %v: %s", kind, err, out)
			}
		}
	}
}

func TestMemberInstance(t *testing.T) {
	ctx := context.Background()
	var svc *core.Service
	inst := func(id string, member int, state core.InstanceState) core.Instance {
		return core.Instance{ID: id, NodeID: "n", ContainerID: "ctr-" + id, Member: member, State: state}
	}
	for _, tc := range []struct {
		name  string
		insts []core.Instance
		want  core.DBRole
		got   string
		bare  bool // no member rows: a single copy from before clustering
	}{
		{"single copy", []core.Instance{inst("old", 0, core.InstanceHealthy)}, core.DBReplica, "old", true},
		{"primary skips proxies", []core.Instance{inst("proxy", ProxyMember, core.InstanceHealthy), inst("m1", 1, core.InstanceHealthy), inst("m0", 0, core.InstanceHealthy)}, core.DBPrimary, "m0", false},
		{"replica", []core.Instance{inst("m0", 0, core.InstanceHealthy), inst("m1", 1, core.InstanceHealthy)}, core.DBReplica, "m1", false},
		{"replica falls back to the primary", []core.Instance{inst("m0", 0, core.InstanceHealthy), inst("m1", 1, core.InstanceDraining), inst("m2", 2, core.InstanceHealthy)}, core.DBReplica, "m0", false},
		{"none running", []core.Instance{inst("proxy", ProxyMember, core.InstanceHealthy)}, core.DBPrimary, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			os, env := f.os, f.prod.ID
			svc = f.app
			for o, r := range []core.DBRole{core.DBPrimary, core.DBReplica, core.DBSyncing} {
				if tc.bare {
					break
				}
				if err := os.PutDBMember(ctx, &core.DBMember{OrgID: f.org, ServiceID: svc.ID, EnvironmentID: env, Ordinal: o, NodeID: "n", Role: r}); err != nil {
					t.Fatal(err)
				}
			}
			for i := range tc.insts {
				in := tc.insts[i]
				in.OrgID, in.ServiceID, in.EnvironmentID = f.org, svc.ID, env
				if err := os.CreateInstance(ctx, &in); err != nil {
					t.Fatal(err)
				}
			}
			in, err := MemberInstance(ctx, os, svc, env, tc.want)
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			if in != nil {
				got = in.ID
			}
			if got != tc.got {
				t.Fatalf("got %q, want %q", got, tc.got)
			}
		})
	}
}

func TestMemberStartupSafety(t *testing.T) {
	if !strings.Contains(mysqlMemberScript, "ro=ON") || !strings.Contains(mysqlMemberScript, "if [ -d /var/lib/mysql/mysql ]; then super=ON; fi") || !strings.Contains(mysqlMemberScript, "--persisted-globals-load=OFF") {
		t.Fatal("MySQL restart can inherit writable donor settings")
	}
	if strings.Contains(redisMemberScript, "--requirepass") || strings.Contains(redisMemberScript, "--masterauth") || !strings.Contains(redisMemberScript, "umask 077") || !strings.Contains(redisMemberScript, `redis-server "$cfg"`) {
		t.Fatal("Redis credentials must stay in a private config file")
	}
	primary := strings.Split(postgresMemberScript, `elif [ -s "$PGDATA/PG_VERSION" ]; then`)[1]
	if strings.Contains(primary, "berth-fence") {
		t.Fatal("primary restart clears persistent fence")
	}
}
