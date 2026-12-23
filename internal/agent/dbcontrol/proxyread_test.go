package dbcontrol

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

// fakeProxy answers the steps proxy_read runs in a proxy container and records them.
type fakeProxy struct {
	steps      []step
	dbs        string // pg_database listing
	readFile   string // current berth-read.ini
	applied    string // the marker of the last verified reload (berth-read.applied)
	failReload int    // RELOAD fails this many times
	user       string // MySQL: how many SELECT grants the read user has (its user always exists)
	runtime    string // ProxySQL runtime read hostgroup, one hostname per line; a load replaces it
	stuck      bool   // a load leaves the runtime as it is
	shown      string // PgBouncer SHOW DATABASES in CSV, "" echoes the written file
	written    string
}

func (f *fakeProxy) exec(_ context.Context, s step) ([]byte, error) {
	f.steps = append(f.steps, s)
	a := strings.Join(s.argv, " ")
	switch {
	case strings.Contains(a, "FROM pg_database"):
		return []byte(f.dbs), nil
	case strings.HasPrefix(a, "cat "+pgbouncerReadAppliedFile):
		return []byte(f.applied), nil
	case strings.HasPrefix(a, "cat "):
		return []byte(f.readFile), nil
	case strings.HasPrefix(a, "rm -f "+pgbouncerReadAppliedFile):
		f.applied = ""
		return nil, nil
	case strings.HasPrefix(a, "dd of="+pgbouncerReadAppliedFile):
		f.applied = s.stdin
		return nil, nil
	case strings.HasPrefix(a, "dd "):
		f.written, f.readFile = s.stdin, s.stdin
		return nil, nil
	case strings.HasSuffix(a, "-c RELOAD") && f.failReload > 0:
		f.failReload--
		return nil, errors.New("client exited with status 2")
	case strings.Contains(a, "SHOW DATABASES"):
		if f.shown != "" {
			return []byte(f.shown), nil
		}
		var b strings.Builder
		b.WriteString("name,host,port,database\napp,h,5432,app\n")
		for _, l := range strings.Split(f.written, "\n") {
			if n, _, ok := strings.Cut(l, " = "); ok {
				b.WriteString(n + ",h,5432,x\n")
			}
		}
		return []byte(b.String()), nil
	case strings.Contains(s.stdin, "FROM mysql.user"):
		return []byte("1\n"), nil // the client that made the user died before its GRANT
	case strings.Contains(s.stdin, "FROM information_schema.SCHEMA_PRIVILEGES"):
		return []byte(f.user + "\n"), nil
	case strings.Contains(s.stdin, "INSERT INTO mysql_servers (hostgroup_id"):
		if !f.stuck {
			var hosts []string
			for _, l := range strings.Split(s.stdin, "\n") {
				if _, rest, ok := strings.Cut(l, "VALUES (30, '"); ok {
					h, _, _ := strings.Cut(rest, "'")
					hosts = append(hosts, h)
				}
			}
			f.runtime = strings.Join(hosts, "\n")
		}
	case strings.Contains(s.stdin, "FROM runtime_mysql_servers"):
		return []byte(f.runtime + "\n"), nil
	}
	return nil, nil
}

func (f *fakeProxy) ran(sub string) int {
	n := 0
	for _, s := range f.steps {
		if strings.Contains(strings.Join(s.argv, " ")+s.stdin, sub) {
			n++
		}
	}
	return n
}

func readQ(kind string, members ...string) *agentpb.DatabaseControl {
	return &agentpb.DatabaseControl{Kind: kind, Op: "proxy_read", Target: "db--m0", Members: members}
}

var proxyEnv = map[string]string{
	"POSTGRES_USER": "app", "POSTGRES_PASSWORD": secret, "POSTGRES_DB": "app",
	"MYSQL_USER": "app", "MYSQL_PASSWORD": secret, "MYSQL_DATABASE": "app", "MYSQL_ROOT_PASSWORD": secret + "root",
}

func TestPgReadEntries(t *testing.T) {
	for _, tc := range []struct {
		name  string
		dbs   []string
		hosts []string
		want  string
	}{
		{"one", []string{"app"}, []string{"db--m1"}, "app_ro = host=db--m1 port=5432 dbname=app\n"},
		{"round robin over the tier", []string{"app"}, []string{"db--m1", "db--m2"}, "app_ro = host=db--m1,db--m2 port=5432 dbname=app\n"},
		{"sorted, system names skipped", []string{"shop", "postgres", "app", "template1"}, []string{"db--m1"},
			"app_ro = host=db--m1 port=5432 dbname=app\nshop_ro = host=db--m1 port=5432 dbname=shop\n"},
		{"unsafe names skipped", []string{"app", "a b", `a"b`, "x;y", strings.Repeat("a", 61)}, []string{"db--m1"}, "app_ro = host=db--m1 port=5432 dbname=app\n"},
		{"a real _ro database keeps its name", []string{"app", "app_ro"}, []string{"db--m1"}, "app_ro_ro = host=db--m1 port=5432 dbname=app_ro\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := pgReadEntries(tc.dbs, tc.hosts); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPostgresProxyReadWritesTheReadFileAndReloads(t *testing.T) {
	f := &fakeProxy{dbs: "app\nshop\npostgres\n"}
	res, err := proxyRead(context.Background(), readQ("postgres", "db--m1", "db--m2"), proxyEnv, f.exec)
	if err != nil || !res.GetReady() {
		t.Fatalf("%+v %v", res, err)
	}
	want := "app_ro = host=db--m1,db--m2 port=5432 dbname=app\nshop_ro = host=db--m1,db--m2 port=5432 dbname=shop\n"
	if f.written != want {
		t.Fatalf("wrote %q, want %q", f.written, want)
	}
	if f.ran("dd of="+pgbouncerReadFile) != 1 || f.ran("RELOAD") != 1 {
		t.Fatalf("write/reload steps wrong: %d %d", f.ran("dd of="), f.ran("RELOAD"))
	}
	for _, s := range f.steps {
		if strings.Contains(strings.Join(s.argv, " "), secret) {
			t.Fatalf("the password is in argv: %q", s.argv)
		}
	}
	// Nothing changed: nothing written, no reload.
	f2 := &fakeProxy{dbs: "app\nshop\npostgres\n", applied: sha256Hex([]byte(want))}
	if _, err := proxyRead(context.Background(), readQ("postgres", "db--m1", "db--m2"), proxyEnv, f2.exec); err != nil {
		t.Fatal(err)
	}
	if f2.ran("dd of=") != 0 || f2.ran("RELOAD") != 0 {
		t.Fatal("an unchanged read list was written and reloaded again")
	}
	// A reload PgBouncer refused (it keeps the old configuration) is an error, not success.
	f3 := &fakeProxy{dbs: "app\n", shown: "name,host,port,database\napp,h,5432,app\n"}
	if _, err := proxyRead(context.Background(), readQ("postgres", "db--m1"), proxyEnv, f3.exec); err == nil || !strings.Contains(err.Error(), "app_ro") {
		t.Fatalf("err = %v", err)
	}
}

// Sequence A -> B (reload fails) -> A must not skip rewriting berth-read.ini and reloading when
// returning to A: the failed B attempt overwrote berth-read.ini, so .applied must be cleared
// before writing .ini.
func TestPostgresProxyReadOscillationAfterFailedReload(t *testing.T) {
	ctx := context.Background()
	f := &fakeProxy{dbs: "app\n"}
	wantA := "app_ro = host=db--m1 port=5432 dbname=app\n"
	wantB := "app_ro = host=db--m2 port=5432 dbname=app\n"

	// 1. Apply host set A.
	if _, err := proxyRead(ctx, readQ("postgres", "db--m1"), proxyEnv, f.exec); err != nil {
		t.Fatalf("apply A: %v", err)
	}
	if f.readFile != wantA || strings.TrimSpace(f.applied) != sha256Hex([]byte(wantA)) {
		t.Fatalf("after A: readFile=%q applied=%q", f.readFile, f.applied)
	}

	// 2. Attempt host set B, where RELOAD fails after writing berth-read.ini.
	f.failReload = 1
	if _, err := proxyRead(ctx, readQ("postgres", "db--m2"), proxyEnv, f.exec); err == nil {
		t.Fatal("B reload failure returned nil")
	}
	if f.readFile != wantB {
		t.Fatalf("expected failed B attempt to have written B to ini, got %q", f.readFile)
	}
	if strings.TrimSpace(f.applied) != "" {
		t.Fatalf("stale .applied hash survived overwrite on failed reload: %q", f.applied)
	}

	// 3. Oscillate back to A: must rewrite berth-read.ini back to A and RELOAD.
	beforeWrites := f.ran("dd of=" + pgbouncerReadFile)
	beforeReloads := f.ran("RELOAD")
	if _, err := proxyRead(ctx, readQ("postgres", "db--m1"), proxyEnv, f.exec); err != nil {
		t.Fatalf("re-apply A after failed B: %v", err)
	}
	if f.readFile != wantA {
		t.Fatalf("berth-read.ini stayed stale after returning to A: %q", f.readFile)
	}
	if f.ran("dd of="+pgbouncerReadFile) != beforeWrites+1 || f.ran("RELOAD") != beforeReloads+1 {
		t.Fatalf("returning to A skipped rewrite/reload: writes %d->%d reloads %d->%d",
			beforeWrites, f.ran("dd of="+pgbouncerReadFile), beforeReloads, f.ran("RELOAD"))
	}
	if strings.TrimSpace(f.applied) != sha256Hex([]byte(wantA)) {
		t.Fatalf("after re-apply A: applied=%q", f.applied)
	}

	// 4. Same sequence when PgBouncer refuses the reload (SHOW DATABASES misses the entry).
	f.shown = "name,host,port,database\napp,h,5432,app\n"
	if _, err := proxyRead(ctx, readQ("postgres", "db--m2"), proxyEnv, f.exec); err == nil {
		t.Fatal("refused B reload returned nil")
	}
	if strings.TrimSpace(f.applied) != "" {
		t.Fatalf("stale .applied hash survived refused reload: %q", f.applied)
	}
	f.shown = ""
	if _, err := proxyRead(ctx, readQ("postgres", "db--m1"), proxyEnv, f.exec); err != nil {
		t.Fatalf("re-apply A after refused B: %v", err)
	}
	if f.readFile != wantA || strings.TrimSpace(f.applied) != sha256Hex([]byte(wantA)) {
		t.Fatalf("after recovery to A: readFile=%q applied=%q", f.readFile, f.applied)
	}
}

func TestMySQLProxyReadCreatesTheUserAndFillsTheHostgroup(t *testing.T) {
	f := &fakeProxy{user: "0"}
	if _, err := proxyRead(context.Background(), readQ("mysql", "db--m1", "db--m2"), proxyEnv, f.exec); err != nil {
		t.Fatal(err)
	}
	if f.ran("CREATE USER IF NOT EXISTS 'app_ro'@'%'") != 1 || f.ran("GRANT SELECT ON `app`.* TO 'app_ro'@'%'") != 1 {
		t.Fatalf("the read user was not created with SELECT on the application database: %+v", f.steps)
	}
	if f.ran("ON *.*") != 0 {
		t.Fatal("the read user must not get a global grant")
	}
	if f.ran("BEGIN;\nDELETE FROM mysql_servers WHERE hostgroup_id = 30") != 1 ||
		f.ran("(30, 'db--m1', 3306, 1000, 1000)") != 1 || f.ran("(30, 'db--m2', 3306, 1000, 1000)") != 1 ||
		f.ran("COMMIT;\nLOAD MYSQL SERVERS TO RUNTIME;") != 1 {
		t.Fatalf("hostgroup 30 not rewritten atomically: %+v", f.steps)
	}
	for _, s := range f.steps {
		if strings.Contains(strings.Join(s.argv, " "), secret) {
			t.Fatalf("a password is in argv: %q", s.argv)
		}
	}
	// The user exists already and so does its grant: nothing is created (a statement per call
	// would fill the binlog). A user without its grant gets it: the first run above is that case.
	f2 := &fakeProxy{user: "1"}
	if _, err := proxyRead(context.Background(), readQ("mysql", "db--m1"), proxyEnv, f2.exec); err != nil {
		t.Fatal(err)
	}
	if f2.ran("CREATE USER") != 0 {
		t.Fatal("an existing read user was created again")
	}
	// The runtime table disagreeing with the list is an error.
	f3 := &fakeProxy{user: "1", runtime: "db--m9", stuck: true}
	if _, err := proxyRead(context.Background(), readQ("mysql", "db--m1"), proxyEnv, f3.exec); err == nil {
		t.Fatal("a runtime that does not hold the list was reported done")
	}
}

func TestProxyReadRejects(t *testing.T) {
	f := &fakeProxy{}
	if _, err := proxyRead(context.Background(), readQ("postgres"), proxyEnv, f.exec); err == nil {
		t.Error("no member accepted")
	}
	if _, err := proxyRead(context.Background(), readQ("redis", "db--m1"), proxyEnv, f.exec); err == nil {
		t.Error("redis has no proxy_read")
	}
	bad := map[string]string{"MYSQL_USER": "app'; DROP", "MYSQL_PASSWORD": "x", "MYSQL_ROOT_PASSWORD": "r"}
	if _, err := proxyRead(context.Background(), readQ("mysql", "db--m1"), bad, f.exec); err == nil {
		t.Error("an unsafe MySQL user name reached SQL")
	}
	for _, m := range []string{"db--m1; rm", "evil:5432", "db--m1,db--m2"} {
		if err := validate(readQ("postgres", m)); err == nil {
			t.Errorf("member %q validated", m)
		}
	}
	if err := validate(readQ("postgres", "db--m1")); err != nil {
		t.Errorf("a plain proxy_read is invalid: %v", err)
	}
	failing := func(context.Context, step) ([]byte, error) { return nil, errors.New("client exited with status 2") }
	if _, err := proxyRead(context.Background(), readQ("postgres", "db--m1"), proxyEnv, failing); err == nil {
		t.Error("a failing client was reported done")
	}
}

func TestParsePgStatusReplayDelay(t *testing.T) {
	for _, tc := range []struct {
		out       string
		lag, secs int64
		position  string
	}{
		{"1|streaming|128|7|0/3000060", 128, 7, "0/3000060"},
		{"1|streaming|0|0|0/3000060", 0, 0, "0/3000060"},
		{"1|streaming|128|0/3000060", 128, 0, "0/3000060"}, // an agent before the delay column
	} {
		r, err := parsePgStatus([]byte(tc.out))
		if err != nil || r.Lag != tc.lag || r.LagSeconds != tc.secs || r.Position != tc.position {
			t.Errorf("%q: %+v %v", tc.out, r, err)
		}
	}
	if !strings.Contains(pgStatusSQL, "pg_last_xact_replay_timestamp") {
		t.Error("the status query does not measure the replay delay")
	}
}

func TestProxySQLProxyConfigReadsVersionLine(t *testing.T) {
	p, err := plan(&agentpb.DatabaseControl{Kind: "mysql", Op: "proxy_config"}, proxyEnv)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.steps) != 1 || strings.Join(p.steps[0].argv, " ") != "sed -n 1p "+proxysqlConfigFile || len(p.steps[0].env) != 0 {
		t.Fatalf("steps %+v", p.steps)
	}
	if r, err := p.parse([]byte("# berth-mysql-proxy abc\n")); err != nil || r.GetPosition() != "# berth-mysql-proxy abc" {
		t.Fatalf("%+v %v", r, err)
	}
}

// With the databases the panel read on the primary, proxy_read runs no client in the proxy
// when nothing changed: only the read file is read, without the timeout wrapper.
func TestPostgresProxyReadWithTheListRunsNoClient(t *testing.T) {
	want := "app_ro = host=db--m1 port=5432 dbname=app\n"
	f := &fakeProxy{applied: sha256Hex([]byte(want))}
	q := readQ("postgres", "db--m1")
	q.Position = "app\npostgres"
	if err := validate(q); err != nil {
		t.Fatal(err)
	}
	if _, err := proxyRead(context.Background(), q, proxyEnv, f.exec); err != nil {
		t.Fatal(err)
	}
	for _, s := range f.steps {
		if argv := execArgv(s); argv[0] != "cat" {
			t.Errorf("an unchanged read list ran %q in the proxy", argv)
		}
	}
	for _, bad := range []string{"app\nx;drop", "app\n", strings.Repeat("a\n", 40000)} {
		q.Position = bad
		if validate(q) == nil {
			t.Errorf("database list %.20q accepted", bad)
		}
	}
}

func TestPostgresDatabasesOnAMember(t *testing.T) {
	p, err := plan(&agentpb.DatabaseControl{Kind: "postgres", Op: "databases"}, env)
	if err != nil {
		t.Fatal(err)
	}
	if argv := execArgv(p.steps[0]); argv[0] != "timeout" || argv[4] != "psql" {
		t.Fatalf("databases runs %q, want psql under timeout (postgres reaps)", argv)
	}
	r, err := p.parse([]byte("app\nshop\n\n"))
	if err != nil || r.GetPosition() != "app\nshop" {
		t.Fatalf("parse %+v %v", r, err)
	}
}
