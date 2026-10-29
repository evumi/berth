package databases

import (
	"os/exec"
	"reflect"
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
