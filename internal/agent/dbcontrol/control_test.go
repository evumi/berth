package dbcontrol

import (
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

const secret = "s3cr3t'pw"

var env = map[string]string{
	"POSTGRES_USER": "app", "POSTGRES_PASSWORD": secret, "POSTGRES_DB": "app", "BERTH_MEMBER": "1",
	"MYSQL_ROOT_PASSWORD": secret, "REDIS_PASSWORD": secret,
}

func TestPlansKeepSecretsOutOfArgv(t *testing.T) {
	ops := map[string][]string{
		"postgres": {"status", "unfence", "fence", "promote", "follow", "proxy_pause", "proxy_resume", "proxy_primary"},
		"mysql":    {"status", "fence", "promote", "follow", "clone", "proxy_pause", "proxy_resume"},
		"redis":    {"status", "fence", "handover", "promote", "follow", "proxy_config"},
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
		{"pg replica catching up", lastLine(parsePgStatus), "t\n1|startup|0|0/3000060\n", "replica", false, 0},
		{"mysql primary", parseMySQLStatus, "0\t\t\t0\tuuid:1-5\n", "primary", true, 0},
		{"mysql replica", parseMySQLStatus, "1\tON\tON\t2\tuuid:1-5\n", "replica", true, 2},
		{"mysql replica stopped", parseMySQLStatus, "1\tOFF\tON\t0\tuuid:1-5\n", "replica", false, 0},
		{"redis primary", parseRedisInfo, "# Replication\r\nrole:master\r\nmaster_repl_offset:42\r\n", "primary", true, 0},
		{"redis replica down", parseRedisInfo, "role:slave\r\nmaster_link_status:down\r\n", "replica", false, 0},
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

func TestPostgresFenceClosesClientPaths(t *testing.T) {
	p, err := planPostgres(&agentpb.DatabaseControl{Op: "fence"}, env)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.steps) != 1 || !strings.Contains(p.steps[0].stdin, "host all all all reject") || !strings.Contains(p.steps[0].stdin, "local all all reject") {
		t.Fatal("TCP clients not blocked")
	}
	s := p.steps[0]
	if s.argv[3] != "/var/run/postgresql" || !strings.Contains(s.stdin, "pg_terminate_backend(pid, 5000)") || strings.Index(s.stdin, "pg_terminate_backend") > strings.Index(s.stdin, "CHECKPOINT") {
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
