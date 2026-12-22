package databases

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/vipdns"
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
		if l == "backend replicas" {
			break // the read entry's checks (TestRedisProxyServesTheReadPort)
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
	script = strings.Replace(script, "\npgbouncer "+dir+"pgbouncer.ini &", "\ncat "+dir+"pgbouncer.ini &", 1)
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
			script = strings.Replace(script, "\npgbouncer "+dir+"pgbouncer.ini &", "\ncat "+dir+"pgbouncer.ini &", 1)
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

// The root passwords Berth generates must fit the limit it enforces on the ones users set.
func TestGeneratedMySQLRootPasswordFitsReplication(t *testing.T) {
	c := Generate("mysql")
	if c.RootPassword == "" {
		t.Fatal("no root password generated")
	}
	if err := ValidateCredentialVariable("mysql", "MYSQL_ROOT_PASSWORD", c.RootPassword); err != nil {
		t.Fatalf("the generated root password is refused: %v", err)
	}
}

func TestValidateCredentialVariableAndProxySecretEnv(t *testing.T) {
	for _, tc := range []struct {
		kind, key, val string
		wantErr        bool
	}{
		{"postgres", "POSTGRES_PASSWORD", "s3cr3t!@#", false},
		{"postgres", "POSTGRES_PASSWORD", "bad\npass", true},
		{"postgres", "POSTGRES_PASSWORD", "bad\x00pass", true},
		{"postgres", "POSTGRES_USER", "app_user", false},
		{"postgres", "POSTGRES_USER", "app;id", true},
		{"redis", "REDIS_PASSWORD", "ok-pass", false},
		{"redis", "REDIS_PASSWORD", "line1\nrequirepass hacked", true},
		{"mysql", "MYSQL_PASSWORD", "ok'pass", false},
		{"mysql", "MYSQL_PASSWORD", "bad\rpass", true},
		{"mysql", "MYSQL_PASSWORD", strings.Repeat("p", 64), false},
		{"mysql", "MYSQL_ROOT_PASSWORD", strings.Repeat("r", 32), false},
		{"mysql", "MYSQL_ROOT_PASSWORD", strings.Repeat("r", 33), true},
		{"mysql", "MYSQL_ROOT_PASSWORD", "bad\nroot", true},
		{"postgres", "MYSQL_ROOT_PASSWORD", strings.Repeat("r", 33), false},
		{"postgres", "UNRELATED_VAR", "has\nnewline", false},
	} {
		err := ValidateCredentialVariable(tc.kind, tc.key, tc.val)
		if (err != nil) != tc.wantErr {
			t.Errorf("%s %s=%q: err=%v, wantErr=%v", tc.kind, tc.key, tc.val, err, tc.wantErr)
		}
	}

	all := map[string]string{
		"POSTGRES_USER":     "app",
		"POSTGRES_PASSWORD": "pw",
		"APP_SECRET":        "must-not-enter-proxy",
		"STRIPE_KEY":        "sk_live_xxx",
	}
	got := ProxySecretEnv("postgres", all)
	if len(got) != 2 || got["POSTGRES_USER"] != "app" || got["POSTGRES_PASSWORD"] != "pw" {
		t.Fatalf("ProxySecretEnv(postgres) = %v", got)
	}
	if _, leaked := got["APP_SECRET"]; leaked {
		t.Fatal("ProxySecretEnv leaked unrelated variable")
	}
}

// Members move into the deployment regions by replication for every replicated engine; a single
// copy has nothing to replicate from.
func TestRegionMovable(t *testing.T) {
	db := func(kind, platform string, replicas int) *core.Service {
		return &core.Service{Source: core.Source{Type: core.SourceDatabase, DatabaseKind: kind}, Platform: platform, Replicas: replicas}
	}
	for _, tc := range []struct {
		name string
		svc  *core.Service
		want bool
	}{
		{"postgres members", db("postgres", "", 3), true},
		{"mysql members", db("mysql", "", 2), true},
		{"redis members", db("redis", "", 2), true},
		{"valkey members", db("redis", core.PlatformValkey, 3), true},
		{"libsql replicas", db("libsql", core.PlatformD2, 3), true},
		{"single libsql", db("libsql", core.PlatformD2, 1), false},
		{"mongodb members", db("mongodb", "", 3), true},
		{"single mongodb", db("mongodb", "", 1), true},
		{"single valkey", db("redis", core.PlatformValkey, 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := RegionMovable(tc.svc); got != tc.want {
				t.Fatalf("RegionMovable = %v, want %v", got, tc.want)
			}
		})
	}
}

// A Docker node with the agent forwarder answers a member on another node only under the
// agent's search domain, which HAProxy's resolver never appends; a Podman node (no forwarder)
// keeps the single-label names alone.
func TestRedisProxyResolvesRemoteMembersUnderTheAgentDomain(t *testing.T) {
	if AgentSearchDomain != vipdns.SearchDomain {
		t.Fatalf("AgentSearchDomain %q, the agent serves %q", AgentSearchDomain, vipdns.SearchDomain)
	}
	render := func(resolv string) string {
		dir := t.TempDir()
		rc := dir + "/resolv.conf"
		if err := os.WriteFile(rc, []byte(resolv), 0o644); err != nil {
			t.Fatal(err)
		}
		script := strings.Replace(haproxyRedisScript, "cfg=/tmp/haproxy.cfg", "cfg="+dir+"/haproxy.cfg", 1)
		script = strings.Replace(script, "< /etc/resolv.conf", "< "+rc, 1)
		script = strings.Replace(script, "exec haproxy -W -db -f $cfg", "cat $cfg", 1)
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = []string{"BERTH_SLUG=rd", "BERTH_MAX_ORDINAL=2", "PATH=/usr/bin:/bin"}
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	docker := render("nameserver 127.0.0.11\nsearch agent.berth.internal\noptions ndots:15\n")
	for _, want := range []string{
		"server m0 rd--m0:6379 check\n", "server m0a rd--m0.agent.berth.internal:6379 check\n",
		"server m1 rd--m1:6379 check\n", "server m1a rd--m1.agent.berth.internal:6379 check\n",
	} {
		if !strings.Contains(docker, want) {
			t.Errorf("with the agent domain, missing %q:\n%s", want, docker)
		}
	}
	for _, resolv := range []string{"nameserver 10.89.0.1\nsearch dns.podman\n", "search agent.berth.internal.example\n", ""} {
		if out := render(resolv); strings.Contains(out, "agent.berth.internal:") || !strings.Contains(out, "server m1 rd--m1:6379 check\n") {
			t.Errorf("resolv.conf %q:\n%s", resolv, out)
		}
	}
}

// A member promoted in place keeps its replica container: a restart of that same container
// (same start token in the promoted file) starts as the primary; a new container ignores and
// drops a stale file and follows its primary.
func TestRedisMemberStartsPromotedInPlace(t *testing.T) {
	render := func(file string, token string) (string, bool) {
		dir := t.TempDir()
		promoted := dir + "/berth-promoted"
		if file != "" {
			if err := os.WriteFile(promoted, []byte(file+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		script := strings.ReplaceAll(redisMemberScript, "/data/", dir+"/")
		script = script[:strings.Index(script, "chown ")] + `cat "$cfg"`
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "BERTH_ROLE=replica", "BERTH_PRIMARY_HOST=x--m0", "REDIS_PASSWORD=pw", "BERTH_MEMBER_HOST=x--m1", EnvStartToken + "=" + token}
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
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
	if out, _ := render("", ""); !strings.Contains(out, "replicaof x--m0 6379\n") {
		t.Errorf("container without a token:\n%s", out)
	}
}

// A MySQL member promoted in place keeps its replica container: a restart of that same
// container (same start token in the promoted file) starts mysqld writable; a new container
// drops a stale file and starts read-only, like a member with no file or without a token.
func TestMySQLMemberStartsPromotedInPlace(t *testing.T) {
	run := func(file, token string, initialized bool) (string, bool) {
		dir := t.TempDir()
		promoted := dir + "/berth-promoted"
		if initialized {
			if err := os.Mkdir(dir+"/mysql", 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if file != "" {
			if err := os.WriteFile(promoted, []byte(file+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		script := strings.ReplaceAll(mysqlMemberScript, "/var/lib/mysql", dir)
		// Print the flags the supervisor would hand mysqld instead of starting it.
		script = strings.Replace(script, "MYSQLD_PARENT_PID=$$ docker-entrypoint.sh mysqld", "MYSQLD_PARENT_PID=$$ echo mysqld", 1)
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "BERTH_ROLE=replica", "BERTH_MEMBER=1", "BERTH_MEMBER_HOST=x--m1", EnvStartToken + "=" + token}
		var out strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &out
		cmd.WaitDelay = 200 * time.Millisecond // the token watcher keeps the pipe open
		if err := cmd.Run(); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
			t.Fatalf("%v:\n%s", err, out.String())
		}
		_ = os.Mkdir(dir+"/mysql", 0o700) // ends the watcher
		_, serr := os.Stat(promoted)
		return out.String(), serr == nil
	}
	if out, kept := run("tok-a", "tok-a", true); !strings.Contains(out, "--read-only=OFF --super-read-only=OFF") || !strings.Contains(out, "promoted this member in place") || !kept {
		t.Errorf("same container: not writable or mark dropped (kept %v):\n%s", kept, out)
	}
	if out, kept := run("tok-a", "tok-b", true); !strings.Contains(out, "--read-only=ON --super-read-only=ON") || kept {
		t.Errorf("new container: writable or stale mark kept (kept %v):\n%s", kept, out)
	}
	if out, _ := run("", "tok-a", true); !strings.Contains(out, "--read-only=ON --super-read-only=ON") {
		t.Errorf("unmarked member:\n%s", out)
	}
	if out, _ := run("tok-a", "", true); !strings.Contains(out, "--read-only=ON --super-read-only=ON") {
		t.Errorf("container without a token:\n%s", out)
	}
	// A mark without an initialized datadir (a fresh directory cannot use super_read_only yet).
	if out, kept := run("tok-a", "tok-a", false); !strings.Contains(out, "--read-only=ON --super-read-only=OFF") || kept {
		t.Errorf("mark on an empty datadir (kept %v):\n%s", kept, out)
	}
}

// REDIS_READ_URL works on a database that keeps HAProxy (a Podman node has no agent forwarder):
// the read port balances over replicas whose link is up and falls back to the primary.
func TestRedisProxyServesTheReadPort(t *testing.T) {
	dir := t.TempDir()
	script := strings.Replace(haproxyRedisScript, "cfg=/tmp/haproxy.cfg", "cfg="+dir+"/haproxy.cfg", 1)
	script = strings.Replace(script, "exec haproxy -W -db -f $cfg", "cat $cfg", 1)
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = []string{"BERTH_SLUG=rd", "BERTH_MAX_ORDINAL=2", "PATH=/usr/bin:/bin"}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	cfg := string(out)
	read := fmt.Sprintf("frontend redis_read\n\tbind :%d\n\tuse_backend replicas if { nbsrv(replicas) gt 0 }\n\tdefault_backend primary\n", RedisReadPort)
	if !strings.Contains(cfg, read) {
		t.Fatalf("no read frontend on %d:\n%s", RedisReadPort, cfg)
	}
	_, replicas, ok := strings.Cut(cfg, "backend replicas\n")
	if !ok {
		t.Fatalf("no replicas backend:\n%s", cfg)
	}
	for _, want := range []string{"tcp-check expect string role:slave\n", "tcp-check expect string master_link_status:up\n", "server m0 rd--m0:6379 check\n", "server m1 rd--m1:6379 check\n"} {
		if !strings.Contains(replicas, want) {
			t.Errorf("replicas backend lacks %q:\n%s", want, replicas)
		}
	}
	primary, _, _ := strings.Cut(cfg, "backend replicas\n")
	if !strings.Contains(primary[strings.Index(primary, "backend primary"):], "server m1 rd--m1:6379 check\n") {
		t.Errorf("primary backend lost its servers:\n%s", primary)
	}
}

// The PgBouncer script stays PID 1 (it reaps the agent's exec leftovers): it survives the HUP of
// the agent's pkill -f external.ini, passes TERM on, and exits with PgBouncer's status.
func TestPgBouncerScriptShellForwardsSignals(t *testing.T) {
	dir := t.TempDir() + "/"
	bin := dir + "bin/"
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	// A stand-in PgBouncer: it records that it runs, and exits 3 on TERM.
	fake := "#!/bin/sh\ntrap 'exit 3' TERM\ntouch " + dir + "running\nwhile :; do sleep 0.05; done\n"
	if err := os.WriteFile(bin+"pgbouncer", []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	script := strings.ReplaceAll(pgbouncerScript, "/etc/pgbouncer/", dir)
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = []string{"POSTGRES_USER=postgres", "POSTGRES_PASSWORD=pw", "BERTH_PRIMARY_HOST=pg--m0", "PATH=" + bin + ":/usr/bin:/bin"}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(dir + "running"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("PgBouncer did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // the traps are set right after the start
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		t.Fatalf("the script ended on HUP: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 3 {
			t.Fatalf("the script ended with %v, want PgBouncer's status 3", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("TERM did not reach PgBouncer")
	}
}

// v0.2.1's PgBouncer script stays current (same pooling mode), so upgrading replaces no proxy;
// older scripts and the other mode do not.
func TestProxyConfigCurrentAcceptsV021(t *testing.T) {
	pg := func(mode string) *core.Service {
		return &core.Service{Source: core.Source{DatabaseKind: "postgres", DatabasePoolMode: mode}}
	}
	const v021 = "# berth-postgres-proxy 3a68738aa46c"
	if ProxyConfigVersion("postgres") == v021 {
		t.Fatal("the script did not change; drop the compatible version")
	}
	for _, tc := range []struct {
		svc  *core.Service
		got  string
		want bool
	}{
		{pg(""), ProxyConfigVersion("postgres"), true},
		{pg("session"), ProxyConfigVersion("postgres") + " session", true},
		{pg(""), v021, true},
		{pg("session"), v021 + " session", true},
		{pg("session"), v021, false},
		{pg(""), v021 + " session", false},
		{pg("session"), "# berth-config postgres e4179fc4c6f4 session", false},
		{pg(""), "", false},
		{&core.Service{Source: core.Source{DatabaseKind: "mysql"}}, v021, false},
	} {
		if got := ProxyConfigCurrent(tc.svc, tc.got); got != tc.want {
			t.Errorf("ProxyConfigCurrent(%q mode, %q) = %v, want %v", tc.svc.Source.DatabasePoolMode, tc.got, got, tc.want)
		}
	}
}

// Clients that send these as startup parameters are not refused; the pooler ignores them.
func TestPgBouncerIgnoresTimeoutStartupParameters(t *testing.T) {
	for _, major := range []string{"17", "18"} {
		main, external := renderPgBouncerINI(t, major)
		for name, ini := range map[string]string{"main": main, "external": external} {
			var ignore string
			for _, line := range strings.Split(ini, "\n") {
				if strings.HasPrefix(line, "ignore_startup_parameters = ") {
					ignore = strings.TrimPrefix(line, "ignore_startup_parameters = ")
				}
			}
			got := strings.Split(ignore, ",")
			for _, want := range []string{"extra_float_digits", "options", "statement_timeout", "idle_in_transaction_session_timeout", "lock_timeout"} {
				if !slices.Contains(got, want) {
					t.Errorf("major %s, %s listener: %s is not ignored: %q", major, name, want, ignore)
				}
			}
		}
	}
}

// renderPgBouncerINI runs the proxy script with PgBouncer replaced by cat and returns the
// configuration files it wrote.
func renderPgBouncerINI(t *testing.T, major string) (main, external string) {
	t.Helper()
	dir := t.TempDir() + "/"
	tls := t.TempDir() + "/"
	for _, f := range []string{"server.key", "server.crt"} {
		if err := os.WriteFile(tls+f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	script := strings.ReplaceAll(pgbouncerScript, "/etc/pgbouncer/", dir)
	script = strings.ReplaceAll(script, ExternalTLSDir, tls)
	script = strings.Replace(script, "\npgbouncer "+dir+"external.ini &", "\ntrue &", 1)
	script = strings.Replace(script, "\npgbouncer "+dir+"pgbouncer.ini &", "\ntrue &", 1)
	script = strings.Replace(script, "kill -0 \"$ext\"", "true", 1)
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = []string{"POSTGRES_USER=postgres", "POSTGRES_PASSWORD=pw", "BERTH_PRIMARY_HOST=pg--m0", "PATH=/usr/bin:/bin"}
	if major != "" {
		cmd.Env = append(cmd.Env, PostgresMajorEnv+"="+major)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	m, err := os.ReadFile(dir + "pgbouncer.ini")
	if err != nil {
		t.Fatal(err)
	}
	e, err := os.ReadFile(dir + "external.ini")
	if err != nil {
		t.Fatal(err)
	}
	return string(m), string(e)
}

// search_path is tracked only where PostgreSQL reports it (18 or later). On 15 to 17 PgBouncer 1.26
// applied a client's options=-c search_path=x to a fresh server connection only (3 of 30 parallel
// clients on 17.11), which is worse than ignoring it everywhere; search_path must also never be
// in the ignore list (PgBouncer lets the ignore list win). IntervalStyle is always tracked.
// Below PostgreSQL 18 search_path is ignored as a startup parameter: PgBouncer 1.26 tracks it
// from a hard-coded list but cannot see the server's value there, so options=-c search_path=x
// reached only brand-new server connections (measured on 17.11). From 18 it is tracked.
func TestPgBouncerTracksSearchPathOnlyFromPostgres18(t *testing.T) {
	for _, tc := range []struct {
		major  string
		want   string
		ignore bool
	}{
		{"", "IntervalStyle", true}, {"0", "IntervalStyle", true}, {"15", "IntervalStyle", true}, {"17", "IntervalStyle", true}, {"junk", "IntervalStyle", true},
		{"18", "IntervalStyle, search_path", false}, {"19", "IntervalStyle, search_path", false},
	} {
		t.Run("major="+tc.major, func(t *testing.T) {
			main, external := renderPgBouncerINI(t, tc.major)
			for name, ini := range map[string]string{"main": main, "external": external} {
				if !strings.Contains(ini, "\ntrack_extra_parameters = "+tc.want+"\n") {
					t.Errorf("%s listener: want track_extra_parameters = %s in\n%s", name, tc.want, ini)
				}
				var ignore string
				for _, line := range strings.Split(ini, "\n") {
					if strings.HasPrefix(line, "ignore_startup_parameters") {
						ignore = line
					}
				}
				if !strings.Contains(ignore, "options") || !strings.Contains(ignore, "statement_timeout") {
					t.Errorf("%s listener: ignore list lost its entries: %q", name, ignore)
				}
				if got := strings.Contains(ignore, "search_path"); got != tc.ignore {
					t.Errorf("%s listener: search_path ignored = %v, want %v: %q", name, got, tc.ignore, ignore)
				}
			}
		})
	}
}

func TestPostgresMajor(t *testing.T) {
	pg := func(v string) *core.Service {
		return &core.Service{Source: core.Source{DatabaseKind: "postgres", DatabaseVersion: v}}
	}
	for _, tc := range []struct {
		svc  *core.Service
		want int
	}{{pg("18"), 18}, {pg("17"), 17}, {pg("15"), 15}, {pg(""), 17}, {pg("99"), 0}, {&core.Service{Source: core.Source{DatabaseKind: "mysql"}}, 0}} {
		if got := PostgresMajor(tc.svc); got != tc.want {
			t.Errorf("PostgresMajor(%+v) = %d, want %d", tc.svc.Source, got, tc.want)
		}
	}
}

// The runtime probe leaves ProxySQL without logging in and every LOAD MYSQL SERVERS TO RUNTIME
// dumps its server tables: both are muted in the log, not in behaviour.
func TestProxySQLQuietLogSettings(t *testing.T) {
	for _, want := range []string{"\tlog_unhealthy_connections=false\n", "\thostgroup_manager_verbose=0\n"} {
		if !strings.Contains(proxysqlScript, want) {
			t.Errorf("the ProxySQL script lacks %q", strings.TrimSpace(want))
		}
	}
}

// Proxies of earlier releases keep read-route maintenance (ProxyReadRouteCompatible) while an
// explicit deployment upgrades f810632fbc7a and 484751ee0ddb to the fixed scripts
// (ProxyConfigCurrent returns false for them). The hashes are pinned from those revisions, not
// computed from the current templates.
func TestProxyReadRouteCompatibleAndCurrent(t *testing.T) {
	pg := func(mode string) *core.Service {
		return &core.Service{Source: core.Source{DatabaseKind: "postgres", DatabasePoolMode: mode}}
	}
	my := &core.Service{Source: core.Source{DatabaseKind: "mysql"}}
	for _, tc := range []struct {
		hash    string
		current bool
	}{
		{"3a68738aa46c", true},  // v0.2.1 kept across redeploy
		{"f810632fbc7a", false}, // pre PG 15-17 search_path fix: read-route ok, redeploy upgrades
	} {
		line := "# berth-postgres-proxy " + tc.hash
		if line == ProxyConfigVersion("postgres") {
			t.Fatalf("%s is the current script; drop it from the compatible list", tc.hash)
		}
		if !ProxyReadRouteCompatible(pg(""), line) || !ProxyReadRouteCompatible(pg("session"), line+" session") || ProxyReadRouteCompatible(pg("session"), line) {
			t.Errorf("ProxyReadRouteCompatible postgres %s", tc.hash)
		}
		if ProxyReadRouteCompatible(my, line) {
			t.Errorf("a PostgreSQL hash is not a MySQL proxy: %s", tc.hash)
		}
		if got := ProxyConfigCurrent(pg(""), line); got != tc.current {
			t.Errorf("ProxyConfigCurrent(postgres, %s) = %v, want %v", tc.hash, got, tc.current)
		}
		if got := ProxyConfigCurrent(pg("session"), line+" session"); got != tc.current {
			t.Errorf("ProxyConfigCurrent(postgres session, %s) = %v, want %v", tc.hash, got, tc.current)
		}
	}
	for _, h := range []string{"484751ee0ddb"} {
		line := "# berth-mysql-proxy " + h
		if line == ProxyConfigVersion("mysql") {
			t.Fatalf("%s is the current script; drop it from the compatible list", h)
		}
		if !ProxyReadRouteCompatible(my, line) {
			t.Errorf("ProxyReadRouteCompatible mysql %s", h)
		}
		if ProxyConfigCurrent(my, line) {
			t.Errorf("ProxyConfigCurrent(mysql, %s) = true, want false so redeploy upgrades it", h)
		}
	}
	if !ProxyReadRouteCompatible(my, ProxyConfigVersion("mysql")) || !ProxyReadRouteCompatible(pg(""), ProxyConfigVersion("postgres")) {
		t.Error("current scripts must be read-route compatible")
	}
	if ProxyConfigCurrent(my, "# berth-mysql-proxy 000000000000") || ProxyConfigCurrent(pg(""), "# berth-postgres-proxy 000000000000") ||
		ProxyReadRouteCompatible(my, "# berth-mysql-proxy 000000000000") || ProxyReadRouteCompatible(pg(""), "# berth-postgres-proxy 000000000000") {
		t.Error("an unknown script version was accepted")
	}
}
