package dbcontrol

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/moby/moby/client"
)

const secret = "s3cr3t'pw"

var env = map[string]string{
	"POSTGRES_USER": "app", "POSTGRES_PASSWORD": secret, "POSTGRES_DB": "app", "BERTH_MEMBER": "1",
	"MYSQL_ROOT_PASSWORD": secret, "REDIS_PASSWORD": secret,
}

func TestPlansKeepSecretsOutOfArgv(t *testing.T) {
	ops := map[string][]string{
		"postgres": {"status", "unfence", "fence", "promote", "follow", "proxy_pause", "proxy_resume", "proxy_primary"},
		"mysql":    {"status", "fence", "promote", "follow", "clone", "proxy_pause", "proxy_resume", "proxy_offline"},
		"redis":    {"status", "fence", "handover", "promote", "follow", "proxy_config", "probe_user"},
		"mongodb":  {"status", "rs_sync", "promote"},
	}
	for kind, list := range ops {
		for _, name := range list {
			q := &agentpb.DatabaseControl{Kind: kind, Op: name, Target: "db--m0", Members: []string{"db--m0", "db--m1"}, Position: "3e11fa47-71ca-11e1-9e33-c80aa9429562:1-5"}
			p, err := plan(q, env)
			if err != nil {
				t.Fatalf("%s %s: %v", kind, name, err)
			}
			if len(p.steps) == 0 {
				t.Fatalf("%s %s: no steps", kind, name)
			}
			for _, s := range p.steps {
				if strings.Contains(strings.Join(s.argv, " "), secret) {
					t.Errorf("%s %s: password in argv %q", kind, name, s.argv)
				}
				if s.timeout <= 0 {
					t.Errorf("%s %s: no timeout", kind, name)
				}
			}
		}
	}
}

func TestPlanRejects(t *testing.T) {
	for _, q := range []*agentpb.DatabaseControl{
		{Kind: "postgres", Op: "follow", Target: "db--m0; DROP"},
		{Kind: "postgres", Op: "follow", Target: "other-host"},
		{Kind: "mongodb", Op: "rs_sync", Target: "db--m0", Members: []string{"evil:27017"}},
		{Kind: "mysql", Op: "promote", Position: "x'); DROP TABLE t; --"},
	} {
		if err := validate(q); err == nil {
			t.Errorf("accepted %+v", q)
		}
	}
	for _, q := range []*agentpb.DatabaseControl{
		{Kind: "postgres", Op: "follow"},
		{Kind: "redis", Op: "handover"},
		{Kind: "mongodb", Op: "handover", Target: "db--m1"},
		{Kind: "libsql", Op: "status"},
		{Kind: "postgres", Op: "drop_everything"},
	} {
		if _, err := plan(q, env); err == nil {
			t.Errorf("planned %+v", q)
		}
	}
	if _, err := plan(&agentpb.DatabaseControl{Kind: "postgres", Op: "follow", Target: "db--m0"}, map[string]string{"POSTGRES_USER": "a b", "BERTH_MEMBER": "1"}); err == nil {
		t.Error("user with a space accepted into the conninfo")
	}
}

func TestSQLString(t *testing.T) {
	if got := sqlString(`a'b\c`); got != `'a\'b\\c'` {
		t.Fatalf("sqlString = %s", got)
	}
}

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		name  string
		parse func([]byte) (*agentpb.DatabaseControlResult, error)
		out   string
		role  string
		ready bool
		lag   int64
	}{
		{"pg primary", parsePgStatus, "0||0|0/3000060\n", "primary", true, 0},
		{"pg replica", parsePgStatus, "1|streaming|128|0/3000060\n", "replica", true, 128},
		{"pg replica with upstream", parsePgStatus, "1|streaming|128|0|0/3000060|pg--m1\n", "replica", true, 128},
		{"pg replica catching up", lastLine(parsePgStatus), "t\n1|startup|0|0/3000060\n", "replica", false, 0},
		{"mysql primary", parseMySQLStatus, "0\t\t\t0\tuuid:1-5\n", "primary", true, 0},
		{"mysql replica", parseMySQLStatus, "1\tON\tON\t2\tuuid:1-5\n", "replica", true, 2},
		{"mysql replica stopped", parseMySQLStatus, "1\tOFF\tON\t0\tuuid:1-5\n", "replica", false, 0},
		{"redis primary", parseRedisInfo, "# Replication\r\nrole:master\r\nmaster_repl_offset:42\r\n", "primary", true, 0},
		{"redis replica down", parseRedisInfo, "role:slave\r\nmaster_link_status:down\r\n", "replica", false, 0},
		{"redis replica full sync", parseRedisInfo, "role:slave\r\nmaster_link_status:down\r\nmaster_sync_in_progress:1\r\nmaster_sync_left_bytes:4096\r\n", "replica", false, 4096},
		{"mongo", parseJSON, `{"role":"replica","ready":true,"lag":3,"position":"Timestamp(1, 2)"}`, "replica", true, 3},
		{"mongo uninitialized", parseJSON, `{"role":"uninitialized"}`, "uninitialized", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := tc.parse([]byte(tc.out))
			if err != nil {
				t.Fatal(err)
			}
			if r.Role != tc.role || r.Ready != tc.ready || r.Lag != tc.lag {
				t.Fatalf("got %+v", r)
			}
		})
	}
	if _, err := parsePgStatus([]byte("ERROR")); err == nil {
		t.Error("garbage parsed")
	}
}

func TestRedisProxyConfigReadsVersionLine(t *testing.T) {
	p, err := plan(&agentpb.DatabaseControl{Kind: "redis", Op: "proxy_config"}, env)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.steps) != 1 || strings.Join(p.steps[0].argv, " ") != "sed -n 1p "+haproxyConfig || len(p.steps[0].env) != 0 {
		t.Fatalf("steps %+v", p.steps)
	}
	r, err := p.parse([]byte("# berth-redis-proxy 2\n"))
	if err != nil || r.GetPosition() != "# berth-redis-proxy 2" {
		t.Fatalf("parse %+v %v", r, err)
	}
}

func TestPgBouncerProxyConfigReadsVersionLine(t *testing.T) {
	p, err := plan(&agentpb.DatabaseControl{Kind: "postgres", Op: "proxy_config"}, env)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.steps) != 1 || strings.Join(p.steps[0].argv, " ") != "sed -n 1p "+pgbouncerConfigFile || len(p.steps[0].env) != 0 {
		t.Fatalf("steps %+v", p.steps)
	}
	r, err := p.parse([]byte("# berth-postgres-proxy 1\n"))
	if err != nil || r.GetPosition() != "# berth-postgres-proxy 1" {
		t.Fatalf("parse %+v %v", r, err)
	}
}

func TestPostgresFenceClosesClientPaths(t *testing.T) {
	p, err := planPostgres(&agentpb.DatabaseControl{Op: "fence"}, env)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.steps) != 1 || !strings.Contains(p.steps[0].stdin, "host all all all reject") {
		t.Fatal("TCP clients not blocked")
	}
	if strings.Contains(p.steps[0].stdin, "local all") {
		t.Fatal("the fence rejects the local socket, which is how the agent reads and unfences the member")
	}
	s := p.steps[0]
	if s.argv[3] != "/var/run/postgresql" || !strings.Contains(s.stdin, "pg_terminate_backend(p, 5000)") || strings.Index(s.stdin, "pg_terminate_backend") > strings.Index(s.stdin, "CHECKPOINT") {
		t.Fatal("fence position sampled before clients finish")
	}
}

func TestPostgresUnfenceReloadsBeforeConnecting(t *testing.T) {
	p, err := planPostgres(&agentpb.DatabaseControl{Op: "unfence"}, env)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.steps) != 3 || p.steps[0].argv[0] != "sed" || !strings.Contains(strings.Join(p.steps[1].argv, " "), "kill -HUP") || p.steps[2].argv[0] != "psql" {
		t.Fatal("must reload the socket fence before connecting")
	}
}

// ---------- external TLS ----------

func TestValidateExternalTLSRotatePosition(t *testing.T) {
	files, err := json.Marshal([]*agentpb.ContainerFile{{Path: docker.FilesDir + "/server.crt", Content: []byte("x"), Mode: 0o644}})
	if err != nil {
		t.Fatal(err)
	}
	if err := validate(&agentpb.DatabaseControl{Op: "external_tls_rotate", Position: string(files)}); err != nil {
		t.Fatalf("a well formed file list rejected: %v", err)
	}
	// A GTID-shaped position must not need to pass gtidRe for this op (it carries JSON, not a
	// position), and an empty or oversized payload is still rejected.
	for _, bad := range []string{"", strings.Repeat("x", maxRotatePayload+1)} {
		if err := validate(&agentpb.DatabaseControl{Op: "external_tls_rotate", Position: bad}); err == nil {
			t.Errorf("accepted position of length %d", len(bad))
		}
	}
	// Every other op keeps the GTID charset check: JSON (quotes, braces, colons-with-letters)
	// must still be rejected as a position for them.
	if err := validate(&agentpb.DatabaseControl{Op: "promote", Position: string(files)}); err == nil {
		t.Fatal("a file list accepted as a GTID position")
	}
}

func TestRotateFilesParsesAndRejects(t *testing.T) {
	if _, err := rotateFiles("not json"); err == nil {
		t.Fatal("garbage accepted")
	}
	if _, err := rotateFiles("[]"); err == nil {
		t.Fatal("empty list accepted")
	}
	raw, err := json.Marshal([]*agentpb.ContainerFile{{Path: docker.FilesDir + "/server.crt", Content: []byte("hello"), Mode: 0o644, Uid: 70, Gid: 70}})
	if err != nil {
		t.Fatal(err)
	}
	files, err := rotateFiles(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].GetPath() != docker.FilesDir+"/server.crt" || string(files[0].GetContent()) != "hello" || files[0].GetUid() != 70 {
		t.Fatalf("round trip mismatch: %+v", files[0])
	}
}

// docker.ValidateFiles is pure (no Docker calls), so external_tls_rotate's reuse of the same
// RunContainer.files rules (path confined to FilesDir, one level deep, 1..64 KiB) is tested
// without a container: a path outside FilesDir, a nested path and an oversized file are all
// rejected the same way RunContainer.files would reject them.
func TestExternalTLSRotateReusesFileValidation(t *testing.T) {
	for _, f := range []*agentpb.ContainerFile{
		{Path: "/etc/passwd", Content: []byte("x")},
		{Path: docker.FilesDir + "/sub/server.crt", Content: []byte("x")},
		{Path: docker.FilesDir + "/server.crt", Content: []byte(strings.Repeat("x", 64<<10+1))},
		{Path: docker.FilesDir + "/server.crt", Content: nil},
	} {
		if err := docker.ValidateFiles([]*agentpb.ContainerFile{f}); err == nil {
			t.Errorf("file %+v accepted", f)
		}
	}
}

func TestLeadingCertPEM(t *testing.T) {
	cert := "-----BEGIN CERTIFICATE-----\nZmFrZS1jZXJ0\n-----END CERTIFICATE-----\n"
	key := "-----BEGIN PRIVATE KEY-----\nZmFrZS1rZXk=\n-----END PRIVATE KEY-----\n"
	for _, tc := range []struct {
		name, in, want string
	}{
		{"certificate only (postgres server.crt, mysql proxysql-cert.pem)", cert, cert},
		{"certificate then key (redis server.pem)", cert + key, cert},
		{"two certificates then key (a full chain)", cert + cert + key, cert + cert},
		{"empty", "", ""},
		{"garbage", "not a pem file", ""},
		{"key only, no leading certificate", key, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := string(leadingCertPEM([]byte(tc.in))); got != tc.want {
				t.Fatalf("leadingCertPEM(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestExternalTLSReloadStepsKeepSecretsOutOfArgv(t *testing.T) {
	pg := pgbouncerExternalReloadStep()
	if strings.Join(pg.argv, " ") != "pkill -HUP -f external.ini" {
		t.Fatalf("pgbouncer reload argv = %v", pg.argv)
	}
	my := proxysqlExternalReloadStep(env)
	if strings.Contains(strings.Join(my.argv, " "), secret) {
		t.Fatalf("proxysql reload password in argv %v", my.argv)
	}
	if len(my.env) == 0 || !strings.Contains(strings.Join(my.env, " "), "MYSQL_PWD="+secret) {
		t.Fatalf("proxysql reload password not carried through MYSQL_PWD: env=%v", my.env)
	}
	if my.argv[0] != "mysql" || !strings.Contains(strings.Join(my.argv, " "), "-P 6042") || !strings.Contains(strings.Join(my.argv, " "), "-uberth") {
		t.Fatalf("proxysql reload does not target the external admin port as berth: %v", my.argv)
	}
}

func TestExternalTLSFingerprintFallsBackWithoutDocker(t *testing.T) {
	// A container the agent cannot reach (no Docker daemon at this address) falls back to the
	// env fingerprint rather than failing the whole external_tls_config call.
	cli, err := client.New(client.WithHost("tcp://127.0.0.1:1"))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	r := &Runner{Docker: cli}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	got := r.externalTLSFingerprint(ctx, "no-such-container", "postgres", map[string]string{"BERTH_EXTERNAL_TLS_FINGERPRINT": "legacy"})
	if got != "legacy" {
		t.Fatalf("fingerprint = %q, want the env fallback", got)
	}
	if got := externalTLSCertFile("mongodb"); got != "" {
		t.Fatalf("unsupported engine %q has a cert file name", got)
	}
}

// appDBFixture is a name matching internal/panel/databases's identifierFor shape.
const appDBFixture = "t_gitea_ab12cd34_x7k2m9"

func TestProvisionAppDB(t *testing.T) {
	q := &agentpb.DatabaseControl{Kind: "postgres", Op: "provision_app_db", Target: appDBFixture, Position: "S3cr3tAppPassw0rd"}
	if err := validate(q); err != nil {
		t.Fatalf("validate: %v", err)
	}
	p, err := plan(q, env)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.steps) != 4 {
		t.Fatalf("steps = %d, want 4 (create role, alter role, create database, revoke)", len(p.steps))
	}
	sawPassword := false
	for i, s := range p.steps {
		argv := strings.Join(s.argv, " ")
		if strings.Contains(argv, "S3cr3tAppPassw0rd") {
			t.Errorf("step %d: new password in argv %q", i, s.argv)
		}
		if strings.Contains(argv, secret) {
			t.Errorf("step %d: admin password in argv %q", i, s.argv)
		}
		if s.timeout <= 0 {
			t.Errorf("step %d: no timeout", i)
		}
		for _, e := range s.env {
			if e == "APPDB_PASSWORD=S3cr3tAppPassw0rd" {
				sawPassword = true
			}
			if strings.HasPrefix(e, "APPDB_PASSWORD=") && e != "APPDB_PASSWORD=S3cr3tAppPassw0rd" {
				t.Errorf("step %d: wrong password in env %q", i, e)
			}
		}
	}
	if !sawPassword {
		t.Fatal("the new password never travels through any step's environment")
	}
	// Only create role and create database tolerate "already exists" (idempotent retries);
	// alter role and revoke must not silently swallow a real failure.
	if p.steps[0].tolerate == nil || !p.steps[0].tolerate("role \"x\" already exists") {
		t.Fatal("create role does not tolerate already-exists")
	}
	if p.steps[1].tolerate != nil {
		t.Fatal("alter role must not tolerate failures")
	}
	if p.steps[2].tolerate == nil || !p.steps[2].tolerate(`database "x" already exists`) {
		t.Fatal("create database does not tolerate already-exists")
	}
	if p.steps[3].tolerate != nil {
		t.Fatal("revoke must not tolerate failures")
	}
	if !strings.Contains(p.steps[3].stdin, "REVOKE CONNECT ON DATABASE :\"berth_main\" FROM PUBLIC") {
		t.Fatalf("the main database still accepts the application's role: %q", p.steps[3].stdin)
	}
}

func TestDeprovisionAppDB(t *testing.T) {
	q := &agentpb.DatabaseControl{Kind: "postgres", Op: "deprovision_app_db", Target: appDBFixture}
	if err := validate(q); err != nil {
		t.Fatalf("validate: %v", err)
	}
	p, err := plan(q, env)
	if err != nil {
		t.Fatal(err)
	}
	// DROP OWNED in each database the role could enter (the main one, postgres, template1), then
	// the drop itself.
	if len(p.steps) != 4 {
		t.Fatalf("steps = %d, want 4", len(p.steps))
	}
	var dbs []string
	for _, o := range p.steps[:3] {
		if !strings.Contains(o.stdin, `DROP OWNED BY :"name"`) {
			t.Fatalf("stdin = %q", o.stdin)
		}
		for _, e := range o.env {
			if db, ok := strings.CutPrefix(e, "PGDATABASE="); ok {
				dbs = append(dbs, db)
			}
		}
	}
	if !slices.Equal(dbs, []string{"app", "postgres", "template1"}) {
		t.Fatalf("DROP OWNED runs in %v", dbs)
	}
	s := p.steps[3]
	if !strings.Contains(s.stdin, "DROP DATABASE IF EXISTS") || !strings.Contains(s.stdin, "DROP ROLE IF EXISTS") ||
		!strings.Contains(s.stdin, "pg_terminate_backend") {
		t.Fatalf("stdin = %q", s.stdin)
	}
	for _, st := range p.steps {
		if strings.Contains(strings.Join(st.argv, " "), secret) {
			t.Errorf("admin password in argv %q", st.argv)
		}
	}
}

func TestAppDBValidationRejects(t *testing.T) {
	for _, q := range []*agentpb.DatabaseControl{
		{Kind: "mysql", Op: "provision_app_db", Target: appDBFixture, Position: "S3cr3tAppPassw0rd"},
		{Kind: "redis", Op: "provision_app_db", Target: appDBFixture, Position: "S3cr3tAppPassw0rd"},
		{Kind: "postgres", Op: "provision_app_db", Target: appDBFixture + "; DROP TABLE x", Position: "S3cr3tAppPassw0rd"},
		{Kind: "postgres", Op: "provision_app_db", Target: "db--m0", Position: "S3cr3tAppPassw0rd"}, // a member alias, not an app db name
		{Kind: "postgres", Op: "provision_app_db", Target: "../../etc/passwd", Position: "S3cr3tAppPassw0rd"},
		{Kind: "postgres", Op: "provision_app_db", Target: appDBFixture, Position: ""},
		{Kind: "postgres", Op: "provision_app_db", Target: appDBFixture, Position: "short"},
		{Kind: "postgres", Op: "provision_app_db", Target: appDBFixture, Position: "has spaces not allowed"},
		{Kind: "postgres", Op: "deprovision_app_db", Target: appDBFixture, Position: "unexpected"},
		{Kind: "postgres", Op: "deprovision_app_db", Target: ""},
	} {
		if err := validate(q); err == nil {
			t.Errorf("accepted %+v", q)
		}
	}
}

func TestPlanLibSQL(t *testing.T) {
	primary := map[string]string{"BERTH_ROLE": "primary", "SQLD_AUTH_JWT_KEY": secret}
	replica := map[string]string{"BERTH_ROLE": "replica", "BERTH_PRIMARY_HOST": "db--m0", "SQLD_AUTH_JWT_KEY": secret}
	const token = "aGVhZA.Ym9keQ.c2ln"
	for _, c := range []struct {
		env map[string]string
		op  string
		ok  bool
	}{
		{primary, "status", true}, {primary, "fence", true}, {primary, "unfence", true}, {primary, "probe", false},
		{replica, "status", true}, {replica, "fence", false}, {replica, "promote", false}, {replica, "probe", true},
		{map[string]string{}, "status", false}, // a single (unreplicated) D2 member
	} {
		q := &agentpb.DatabaseControl{Kind: "libsql", Op: c.op}
		if c.op == "probe" {
			q.Position = token
		}
		p, err := plan(q, c.env)
		if (err == nil) != c.ok {
			t.Fatalf("%s %s: err %v", c.env["BERTH_ROLE"], c.op, err)
		}
		if err != nil {
			continue
		}
		for _, s := range p.steps {
			if a := strings.Join(s.argv, " "); strings.Contains(a, secret) || strings.Contains(a, "db--m0") || strings.Contains(a, token) {
				t.Errorf("%s: secret or environment value in argv %q", c.op, s.argv)
			}
		}
	}
	for _, pos := range []string{"", "a.b", "a.b.c d", "a.b.c;rm", strings.Repeat("a", 5000) + ".b.c"} {
		if validate(&agentpb.DatabaseControl{Kind: "libsql", Op: "probe", Position: pos}) == nil {
			t.Errorf("probe token %.20q accepted", pos)
		}
	}
	if err := validate(&agentpb.DatabaseControl{Kind: "libsql", Op: "probe", Position: token}); err != nil {
		t.Fatal(err)
	}
}

func TestParseLibSQLStatus(t *testing.T) {
	ok := "HTTP/1.1 200 OK\r\ncontent-type: application/json\r\n\r\n{\"rows_read_count\":3,\"replication_index\":42}"
	st, err := parseLibSQLStatus("replica", []byte(ok))
	if err != nil || st.GetRole() != "replica" || !st.GetReady() || st.GetPosition() != "42" {
		t.Fatalf("got %+v, %v", st, err)
	}
	for _, bad := range []string{
		"HTTP/1.1 500 Internal Server Error\r\n\r\n{\"replication_index\":1}",
		"HTTP/1.1 200 OK\r\n\r\n{}",
		"",
	} {
		if _, err := parseLibSQLStatus("primary", []byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestLibSQLReachedPrimary(t *testing.T) {
	head := "HTTP/1.1 200 OK\r\ncontent-type: application/json\r\n\r\n"
	for _, c := range []struct {
		out  string
		want bool
	}{
		{head + `{"results":[{"type":"ok"},{"type":"ok"},{"type":"ok"}]}`, true},
		{head + `{"results":[{"type":"error","error":{"message":"Writes are blocked: berth switchover"}}]}`, true},
		{head + `{"results":[{"type":"error","error":{"message":"connection refused"}}]}`, false},
		{"HTTP/1.1 401 Unauthorized\r\n\r\n", false},
		{"", false}, // no answer within the timeout
	} {
		if got := libsqlReachedPrimary([]byte(c.out)); got != c.want {
			t.Errorf("%q: %t", c.out, got)
		}
	}
}

func TestPostgresSessionHoldSelection(t *testing.T) {
	for _, tc := range []struct {
		kind, op, mode string
		want           bool
	}{
		{"postgres", "proxy_kill", "transaction", true},
		{"postgres", "proxy_kill", "", true},
		{"postgres", "proxy_pause", "session", true},
		{"postgres", "proxy_pause", "transaction", false},
		{"postgres", "proxy_pause", "", false},
		{"mysql", "proxy_pause", "session", false},
	} {
		q := &agentpb.DatabaseControl{Kind: tc.kind, Op: tc.op}
		if got := postgresSessionHold(q, map[string]string{"BERTH_PG_POOL_MODE": tc.mode}); got != tc.want {
			t.Errorf("%+v: got %v", tc, got)
		}
	}
}

func TestPausedPostgresDatabases(t *testing.T) {
	data := []byte("name,paused\napp,1\npgbouncer,1\nidle,0\n\"odd,db\",1\n")
	names, err := pausedPostgresDatabases(data)
	if err != nil || strings.Join(names, "|") != "app|odd,db" {
		t.Fatalf("names %v: %v", names, err)
	}
	for _, data := range []string{"", "name,other\napp,1\n", "name,paused\napp\n", "name,paused\n,1\n"} {
		if _, err := pausedPostgresDatabases([]byte(data)); err == nil {
			t.Fatalf("accepted malformed listing %q", data)
		}
	}
	name := `odd"; KILL; --`
	step := pgbouncerResumeDatabase(env, name)
	if strings.Contains(strings.Join(step.argv, " "), name) || strings.Contains(step.stdin, name) || !strings.Contains(step.stdin, `RESUME :"database"`) {
		t.Fatal("database name must use psql identifier quoting")
	}
	if step.env[len(step.env)-1] != "BERTH_DATABASE="+name {
		t.Fatal("database name did not travel through the environment")
	}
}

func TestRedisProbeUserPlan(t *testing.T) {
	p, err := plan(&agentpb.DatabaseControl{Kind: "redis", Op: "probe_user"}, env)
	if err != nil {
		t.Fatal(err)
	}
	s := p.steps[0]
	want := []string{"ACL", "SETUSER", "berth-probe", "reset", "on", "#" + core.RedisProbePasswordHash(secret), "-@all", "+role", "+ping"}
	if got := s.argv[len(s.argv)-len(want):]; !slices.Equal(got, want) {
		t.Fatalf("argv %q", s.argv)
	}
	if strings.Contains(strings.Join(s.argv, " "), core.RedisProbePassword(secret)) {
		t.Fatal("probe password in argv")
	}
	if !slices.Contains(s.env, "REDISCLI_AUTH="+secret) {
		t.Fatal("admin password not passed through the environment")
	}
	if s.check([]byte("OK\n")) != nil || s.check([]byte("(error) ERR Error in ACL SETUSER modifier\n")) == nil {
		t.Fatal("check")
	}
	if _, err := plan(&agentpb.DatabaseControl{Kind: "redis", Op: "probe_user"}, map[string]string{}); err == nil {
		t.Fatal("planned without a password")
	}
	if _, err := plan(&agentpb.DatabaseControl{Kind: "postgres", Op: "probe_user"}, env); err == nil {
		t.Fatal("probe_user accepted for postgres")
	}
}

// mongosh 2 throws a failed command instead of returning ok:0, past any try/catch: a script
// that learns "no config yet" from replSetGetStatus's failure exits before it can initiate the
// set (found on mongo:8.0.34). Both scripts read it from hello, which never fails.
func TestMongoScriptsDetectConfigWithHello(t *testing.T) {
	for name, s := range map[string]string{"status": mongoStatus, "sync": mongoSync} {
		if !strings.Contains(s, `if(!a.runCommand({hello:1}).setName)`) {
			t.Errorf("%s does not check for a config with hello", name)
		}
		if strings.Contains(s, "s.code!==94") || strings.Contains(s, `replSetGetStatus:1});if(!s.ok)`) {
			t.Errorf("%s still relies on a failed replSetGetStatus returning", name)
		}
	}
}

// mark_promoted writes the container's own start token (never argv) where the member script
// reads it; follow removes it before repointing.
func TestRedisPromotedMark(t *testing.T) {
	withToken := map[string]string{"REDIS_PASSWORD": secret, core.DBStartTokenEnv: "tok-1"}
	p, err := plan(&agentpb.DatabaseControl{Kind: "redis", Op: "mark_promoted"}, withToken)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.steps) != 1 || !slices.Equal(p.steps[0].argv, []string{"dd", "of=" + core.RedisPromotedFile, "status=none"}) || p.steps[0].stdin != "tok-1\n" {
		t.Fatalf("mark_promoted steps %+v", p.steps)
	}
	if _, err := plan(&agentpb.DatabaseControl{Kind: "redis", Op: "mark_promoted"}, env); err == nil {
		t.Fatal("marked a container without a start token")
	}
	f, err := plan(&agentpb.DatabaseControl{Kind: "redis", Op: "follow", Target: "db--m1"}, withToken)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.steps) != 2 || !slices.Equal(f.steps[0].argv, []string{"rm", "-f", core.RedisPromotedFile}) {
		t.Fatalf("follow steps %+v", f.steps)
	}
}

// MySQL: mark_promoted writes the container's own start token (never argv, never a password);
// fence, follow and clone remove the mark first, so a restart of a demoted member cannot come
// up writable beside the new primary.
func TestMySQLPromotedMark(t *testing.T) {
	withToken := map[string]string{"MYSQL_ROOT_PASSWORD": secret, core.DBStartTokenEnv: "tok-1"}
	p, err := plan(&agentpb.DatabaseControl{Kind: "mysql", Op: "mark_promoted"}, withToken)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.steps) != 1 || !slices.Equal(p.steps[0].argv, []string{"dd", "of=" + core.MySQLPromotedFile, "status=none"}) || p.steps[0].stdin != "tok-1\n" {
		t.Fatalf("mark_promoted steps %+v", p.steps)
	}
	if _, err := plan(&agentpb.DatabaseControl{Kind: "mysql", Op: "mark_promoted"}, env); err == nil {
		t.Fatal("marked a container without a start token")
	}
	for _, op := range []string{"fence", "follow", "clone"} {
		q := &agentpb.DatabaseControl{Kind: "mysql", Op: op, Target: "db--m1"}
		f, err := plan(q, withToken)
		if err != nil {
			t.Fatal(err)
		}
		if len(f.steps) != 2 || !slices.Equal(f.steps[0].argv, []string{"rm", "-f", core.MySQLPromotedFile}) {
			t.Fatalf("%s steps %+v", op, f.steps)
		}
		for _, s := range f.steps {
			if strings.Contains(strings.Join(s.argv, " "), secret) || strings.Contains(strings.Join(s.argv, " "), "tok-1") {
				t.Errorf("%s: secret or token in argv %q", op, s.argv)
			}
		}
	}
	// promote is the only op that reopens the member for writes and leaves the mark alone.
	pr, err := plan(&agentpb.DatabaseControl{Kind: "mysql", Op: "promote"}, withToken)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range pr.steps {
		if slices.Contains(s.argv, core.MySQLPromotedFile) {
			t.Fatalf("promote touches the mark: %+v", s.argv)
		}
	}
}

// A replaced MySQL member keeps its data but gets a new hostname, which names its relay logs by
// default: follow resets the replica before repointing it, or START REPLICA cannot open them.
func TestMySQLFollowResetsReplica(t *testing.T) {
	p, err := plan(&agentpb.DatabaseControl{Kind: "mysql", Op: "follow", Target: "db--m1"}, env)
	if err != nil {
		t.Fatal(err)
	}
	sql := p.steps[len(p.steps)-1].stdin
	stop, reset, change := strings.Index(sql, "STOP REPLICA;"), strings.Index(sql, "RESET REPLICA;"), strings.Index(sql, "CHANGE REPLICATION SOURCE")
	if stop < 0 || reset < stop || change < reset || strings.Contains(sql, "RESET REPLICA ALL") {
		t.Fatalf("follow SQL order: %q", strings.ReplaceAll(sql, secret, "***"))
	}
}

// Postgres: mark_promoted writes the container's own start token into PGDATA (never argv) where
// the member script reads it; a missing token is refused.
func TestPostgresPromotedMark(t *testing.T) {
	withToken := map[string]string{"POSTGRES_PASSWORD": secret, "PGDATA": "/data/pg", core.DBStartTokenEnv: "tok-1"}
	p, err := plan(&agentpb.DatabaseControl{Kind: "postgres", Op: "mark_promoted"}, withToken)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.steps) != 1 || !slices.Equal(p.steps[0].argv, []string{"dd", "of=/data/pg/" + core.PostgresPromotedName, "status=none"}) || p.steps[0].stdin != "tok-1\n" {
		t.Fatalf("mark_promoted steps %+v", p.steps)
	}
	if strings.Contains(strings.Join(p.steps[0].argv, " "), "tok-1") {
		t.Fatal("the token is in argv")
	}
	// The official image's default data directory when the control environment names none.
	d, err := plan(&agentpb.DatabaseControl{Kind: "postgres", Op: "mark_promoted"}, map[string]string{core.DBStartTokenEnv: "tok-1"})
	if err != nil || d.steps[0].argv[1] != "of=/var/lib/postgresql/data/"+core.PostgresPromotedName {
		t.Fatalf("default path: %v %+v", err, d)
	}
	if _, err := plan(&agentpb.DatabaseControl{Kind: "postgres", Op: "mark_promoted"}, env); err == nil {
		t.Fatal("marked a container without a start token")
	}
}

// MySQL promote with no fenced primary's position (a forced promotion) first waits until the
// replica applied what it received: RESET REPLICA ALL discards the relay logs. With a position
// (a switchover) it waits for that position instead.
func TestMySQLPromoteWithoutAPositionDrainsTheRelayLog(t *testing.T) {
	p, err := plan(&agentpb.DatabaseControl{Kind: "mysql", Op: "promote"}, env)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.steps) != 2 {
		t.Fatalf("steps %d", len(p.steps))
	}
	sql := p.steps[0].stdin
	if !strings.Contains(sql, "RECEIVED_TRANSACTION_SET") || !strings.Contains(sql, "WAIT_FOR_EXECUTED_GTID_SET") {
		t.Fatalf("first step %q", sql)
	}
	if p.steps[0].check == nil || p.steps[0].check([]byte("0\n")) != nil || p.steps[0].check([]byte("1\n")) == nil || p.steps[0].check([]byte("-1\n")) == nil {
		t.Fatal("the drain wait does not reject a timeout")
	}
	if !strings.Contains(p.steps[1].stdin, "RESET REPLICA ALL") {
		t.Fatalf("second step %v", p.steps[1].argv)
	}
	q, err := plan(&agentpb.DatabaseControl{Kind: "mysql", Op: "promote", Position: "uuid:1-5"}, env)
	if err != nil || len(q.steps) != 2 || strings.Contains(q.steps[0].stdin, "RECEIVED_TRANSACTION_SET") {
		t.Fatalf("switchover promote: %v %+v", err, q)
	}
}

func TestParsePgStatusUpstream(t *testing.T) {
	r, err := parsePgStatus([]byte("1|streaming|0|0|0/3000060|pg--m1\n"))
	if err != nil || r.GetUpstream() != "pg--m1" || r.GetLagSeconds() != 0 || r.GetPosition() != "0/3000060" {
		t.Fatalf("%v %v", r, err)
	}
	// An agent's older five-column answer has no upstream.
	r, err = parsePgStatus([]byte("1|streaming|0|7|0/3000060\n"))
	if err != nil || r.GetUpstream() != "" || r.GetLagSeconds() != 7 {
		t.Fatalf("%v %v", r, err)
	}
}

// The periodic reads of a proxy's own files (proxy_config every read pass for an unverified
// proxy, the read file on every proxy_read) run without BusyBox timeout, whose watcher becomes a
// zombie of a PgBouncer PID 1; clients that talk to a server keep the in-container timeout, so
// they end even when the agent goes away.
func TestFileReadsRunWithoutTheTimeoutWrapper(t *testing.T) {
	for _, kind := range []string{"postgres", "mysql", "redis"} {
		p, err := plan(&agentpb.DatabaseControl{Kind: kind, Op: "proxy_config"}, env)
		if err != nil {
			t.Fatal(err)
		}
		if argv := execArgv(p.steps[0]); argv[0] != "sed" {
			t.Errorf("%s proxy_config runs %q, want sed itself", kind, argv)
		}
	}
	f := &fakeProxy{dbs: "app\n"}
	if _, err := proxyRead(context.Background(), readQ("postgres", "db--m1"), proxyEnv, f.exec); err != nil {
		t.Fatal(err)
	}
	for _, s := range f.steps {
		argv := execArgv(s)
		switch s.argv[0] {
		case "cat", "dd", "rm":
			if argv[0] != s.argv[0] {
				t.Errorf("the read file is handled through %q", argv)
			}
		default:
			if argv[0] != "timeout" || argv[1] != "-s" || argv[2] != "KILL" || argv[4] != s.argv[0] {
				t.Errorf("%s runs as %q, want it under timeout -s KILL", s.argv[0], argv)
			}
		}
	}
	// A Redis member's PID 1 (redis-server) does not reap either: its promoted marker is
	// written and removed without the wrapper.
	for _, op := range []string{"follow", "mark_promoted"} {
		p, err := plan(&agentpb.DatabaseControl{Kind: "redis", Op: op, Target: "db--m1"}, map[string]string{core.DBStartTokenEnv: "t"})
		if err != nil {
			t.Fatal(err)
		}
		if argv := execArgv(p.steps[0]); argv[0] == "timeout" {
			t.Errorf("redis %s runs %q under the in-container timeout", op, argv)
		}
	}
	for _, op := range []string{"proxy_pause", "proxy_resume"} {
		p, err := plan(&agentpb.DatabaseControl{Kind: "postgres", Op: op}, env)
		if err != nil {
			t.Fatal(err)
		}
		if argv := execArgv(p.steps[0]); argv[0] != "timeout" {
			t.Errorf("%s runs %q without the in-container timeout", op, argv)
		}
	}
}

func TestProxySQLOfflinePlan(t *testing.T) {
	p, err := plan(&agentpb.DatabaseControl{Kind: "mysql", Op: "proxy_offline", Target: "db--m2"}, env)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.steps) != 1 {
		t.Fatalf("steps = %d, want 1", len(p.steps))
	}
	want := "UPDATE mysql_servers SET status='OFFLINE_HARD' WHERE hostname='db--m2' AND hostgroup_id=20;\nLOAD MYSQL SERVERS TO RUNTIME;\n"
	if !strings.Contains(p.steps[0].stdin, want) {
		t.Fatalf("stdin = %q, want %q", p.steps[0].stdin, want)
	}
}
