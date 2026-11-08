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

// The Redis proxy's check decides how long clients stay on a demoted primary after FAILOVER
// (every write there is answered READONLY): it must close its connection so a reply without
// role:master fails at once instead of after "timeout check", and run often.
func TestRedisProxyDetectsDemotionFast(t *testing.T) {
	cfg := t.TempDir() + "/haproxy.cfg"
	script := strings.Replace(haproxyRedisScript, "cfg=/tmp/haproxy.cfg", "cfg="+cfg, 1)
	script = strings.Replace(script, "exec haproxy -W -db -f $cfg", "cat $cfg", 1)
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = []string{"BERTH_SLUG=rd", "BERTH_MAX_ORDINAL=2", "PATH=/usr/bin:/bin"}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(out), "\n")
	if !strings.HasPrefix(lines[0], "# berth-redis-proxy ") || lines[0] != ProxyConfigVersion("redis") {
		t.Fatalf("first line %q, want the version %q", lines[0], ProxyConfigVersion("redis"))
	}
	var checks []string
	for _, l := range lines {
		l = strings.TrimSpace(l)
		// A cross-node check of a healthy primary takes ~500ms over the mesh.
		if strings.HasPrefix(l, "timeout check ") && l != "timeout check 3s" {
			t.Errorf("%q, want timeout check 3s", l)
		}
		if strings.HasPrefix(l, "default-server ") {
			for _, want := range []string{" inter 200ms ", " fall 2 ", " rise 1 ", " on-marked-down shutdown-sessions"} {
				if !strings.Contains(l+" ", want) {
					t.Errorf("default-server %q lacks %q", l, want)
				}
			}
		}
		if strings.HasPrefix(l, "tcp-check ") {
			checks = append(checks, l)
		}
	}
	want := []string{
		"tcp-check connect",
		`tcp-check send "AUTH ${REDIS_PASSWORD}\r\n"`,
		"tcp-check expect string +OK",
		`tcp-check send "INFO replication\r\nQUIT\r\n"`,
		"tcp-check expect min-recv 40 string role:master",
	}
	if !reflect.DeepEqual(checks, want) {
		t.Fatalf("checks\n got %q\nwant %q", checks, want)
	}
	if !strings.Contains(string(out), "server m0 rd--m0:6379 check\n") || !strings.Contains(string(out), "server m1 rd--m1:6379 check\n") {
		t.Fatalf("servers missing:\n%s", out)
	}
}

// The PgBouncer script writes the version line first (the agent reads it to replace proxies
// started by an older script) and lets roles other than the admin log in through auth_user.
func TestPgBouncerConfigVersionAndRoleAuth(t *testing.T) {
	dir := t.TempDir() + "/"
	script := strings.ReplaceAll(pgbouncerScript, "/etc/pgbouncer/", dir)
	script = strings.Replace(script, "exec pgbouncer "+dir+"pgbouncer.ini", "cat "+dir+"pgbouncer.ini", 1)
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = []string{"POSTGRES_USER=postgres", "POSTGRES_PASSWORD=pw", "BERTH_PRIMARY_HOST=pg-0", "PATH=/usr/bin:/bin"}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(out), "\n")
	if want := ProxyConfigVersion("postgres"); want == "" || !strings.HasPrefix(want, "# berth-postgres-proxy ") || lines[0] != want {
		t.Fatalf("first line %q, want the version %q", lines[0], want)
	}
	for _, want := range []string{"auth_user = postgres", "auth_dbname = postgres"} {
		if !strings.Contains(string(out), want+"\n") {
			t.Errorf("pgbouncer.ini lacks %q", want)
		}
	}
	ext := pgbouncerScript[strings.Index(pgbouncerScript, "external.ini <<EOF"):]
	if !strings.Contains(ext[:strings.Index(ext, "\nEOF")], "auth_user = $POSTGRES_USER\nauth_dbname = postgres\n") {
		t.Error("the external TLS listener does not let isolated roles log in")
	}
}

// Three or more members give the primary a write quorum; fewer keep writes without a replica.
func TestRedisQuorum(t *testing.T) {
	render := func(env map[string]string) (string, error) {
		cfg := t.TempDir() + "/berth-redis.conf"
		script := strings.Replace(redisMemberScript, "cfg=/data/berth-redis.conf", "cfg="+cfg, 1)
		script = script[:strings.Index(script, "chown ")] + `cat "$cfg"`
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "BERTH_ROLE=primary", "REDIS_PASSWORD=pw", "BERTH_MEMBER_HOST=m0"}
		for k, v := range env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		out, err := cmd.Output()
		return string(out), err
	}
	for _, tc := range []struct {
		kind    string
		members int
		quorum  string
	}{{"redis", 1, ""}, {"redis", 2, ""}, {"redis", 3, "1"}, {"redis", 5, "2"}, {"postgres", 3, ""}} {
		out, err := render(QuorumEnv(tc.kind, tc.members))
		if err != nil {
			t.Fatal(err)
		}
		want := "min-replicas-to-write " + tc.quorum + "\nmin-replicas-max-lag 5\n"
		if got := strings.Contains(out, "min-replicas-to-write"); got != (tc.quorum != "") || got && !strings.Contains(out, want) {
			t.Errorf("%s with %d members: quorum %v, want %v\n%s", tc.kind, tc.members, got, tc.quorum, out)
		}
	}
	if _, err := render(map[string]string{EnvMinReplicas: "1\nreplicaof evil 6379"}); err == nil {
		t.Error("a non-numeric value reached the config")
	}
}

func TestCheckMemberCount(t *testing.T) {
	redis := func(n int) *core.Service {
		return &core.Service{Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "redis"}, Replicas: n}
	}
	pg := &core.Service{Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres"}, Replicas: 2}
	for _, tc := range []struct {
		name      string
		cur, next *core.Service
		ok        bool
	}{
		{"new single", nil, redis(1), true},
		{"new three", nil, redis(3), true},
		{"new two", nil, redis(2), false},
		{"new four", nil, redis(4), false},
		{"existing two kept", redis(2), redis(2), true},
		{"existing two to three", redis(2), redis(3), true},
		{"one to two", redis(1), redis(2), false},
		{"postgres two", nil, pg, true},
	} {
		if err := CheckMemberCount(tc.cur, tc.next); (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestReplicated(t *testing.T) {
	db := func(kind, platform string, replicas int) *core.Service {
		return &core.Service{Source: core.Source{Type: core.SourceDatabase, DatabaseKind: kind}, Platform: platform, Replicas: replicas}
	}
	for _, tc := range []struct {
		name          string
		svc           *core.Service
		cluster, repl bool
	}{
		{"redis", db("redis", "", 1), true, true},
		{"postgres", db("postgres", "", 3), true, true},
		{"single valkey", db("redis", core.PlatformValkey, 1), false, false},
		{"valkey members", db("redis", core.PlatformValkey, 3), false, true},
		{"libsql", db("libsql", "", 1), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if IsCluster(tc.svc) != tc.cluster || Replicated(tc.svc) != tc.repl {
				t.Fatalf("IsCluster %v Replicated %v", IsCluster(tc.svc), Replicated(tc.svc))
			}
		})
	}
	v := db("redis", core.PlatformValkey, 3)
	v.Command = []string{"sh", "-c", "own"}
	if got := MemberCommandFor(v); !reflect.DeepEqual(got, v.Command) {
		t.Fatalf("valkey member command %v", got)
	}
	if got := MemberCommandFor(db("redis", "", 3)); !reflect.DeepEqual(got, MemberCommand("redis")) {
		t.Fatalf("redis member command %v", got)
	}
}

func TestPostgresPoolModes(t *testing.T) {
	for _, mode := range []string{"", "transaction", "session", "statement", "session\nadmin_users=evil"} {
		t.Run(mode, func(t *testing.T) {
			svc := &core.Service{Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres", DatabasePoolMode: mode}}
			valid := mode == "" || mode == "transaction" || mode == "session"
			if err := Normalize(svc); (err == nil) != valid {
				t.Fatalf("Normalize error = %v", err)
			}
			if !valid {
				return
			}
			if svc.Source.DatabasePoolMode != mode {
				t.Fatal("pool mode was lost")
			}
			dir := t.TempDir() + "/"
			script := strings.ReplaceAll(pgbouncerScript, "/etc/pgbouncer/", dir)
			script = strings.Replace(script, "exec pgbouncer "+dir+"pgbouncer.ini", "cat "+dir+"pgbouncer.ini", 1)
			cmd := exec.Command("sh", "-c", script)
			cmd.Env = []string{"POSTGRES_USER=postgres", "POSTGRES_PASSWORD=pw", "BERTH_PRIMARY_HOST=pg--m0", PostgresPoolModeEnv + "=" + mode, "PATH=/usr/bin:/bin"}
			out, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(string(out), ServiceProxyConfigVersion(svc)+"\n") || !strings.Contains(string(out), "pool_mode = "+PostgresPoolMode(svc)+"\n") {
				t.Fatalf("unexpected config: %s", out)
			}
		})
	}
	for _, kind := range []string{"redis", "libsql", "mysql", "mongodb"} {
		if err := ValidatePoolMode(kind, "session"); err == nil {
			t.Fatalf("accepted pool mode for %s", kind)
		}
	}
}
