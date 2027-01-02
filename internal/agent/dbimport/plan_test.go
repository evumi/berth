package dbimport

import (
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

const secret = "s3cr3t-Passw0rd"

func pgEnv() map[string]string {
	return map[string]string{"PGUSER": "app", "PGPASSWORD": secret, "PGDATABASE": "app"}
}

func myEnv() map[string]string {
	return map[string]string{"MYSQL_PWD": secret, "BERTH_DB_USER": "root", "BERTH_DB_NAME": "app"}
}

func TestBuildPlan(t *testing.T) {
	tests := []struct {
		name    string
		req     *agentpb.RunImport
		argv    []string // after the timeout prefix
		env     map[string]string
		prefix  string
		suffix  string
		file    bool
		wantErr string
	}{
		{name: "postgres plain", req: &agentpb.RunImport{Kind: "postgres", Format: "pg_plain", DbEnv: pgEnv()},
			argv: []string{"psql", "--no-password", "--no-psqlrc", "--quiet", "--set=ON_ERROR_STOP=1", "--dbname=app"},
			env:  map[string]string{"PGUSER": "app", "PGPASSWORD": secret, "PGDATABASE": "app"}, prefix: "BEGIN;\n", suffix: "\nCOMMIT;\n"},
		{name: "postgres plain into another database", req: &agentpb.RunImport{Kind: "postgres", Format: "pg_plain", DbEnv: pgEnv(), Options: &agentpb.ImportOptions{Database: "other"}},
			argv: []string{"psql", "--no-password", "--no-psqlrc", "--quiet", "--set=ON_ERROR_STOP=1", "--dbname=other"},
			env:  map[string]string{"PGUSER": "app", "PGPASSWORD": secret, "PGDATABASE": "other"}, prefix: "BEGIN;\n", suffix: "\nCOMMIT;\n"},
		{name: "postgres custom with options", req: &agentpb.RunImport{Kind: "postgres", Format: "pg_custom", DbEnv: pgEnv(), Compression: "gzip",
			Options: &agentpb.ImportOptions{Clean: true, NoOwner: true, NoPrivileges: true, Schema: "public"}},
			argv: []string{"pg_restore", "--no-password", "--single-transaction", "--exit-on-error", "--verbose", "--format=custom", "--dbname=app",
				"--clean", "--if-exists", "--no-owner", "--no-privileges", "--schema=public"},
			env: map[string]string{"PGUSER": "app", "PGPASSWORD": secret, "PGDATABASE": "app"}},
		{name: "postgres tar", req: &agentpb.RunImport{Kind: "postgres", Format: "pg_tar", DbEnv: pgEnv()},
			argv: []string{"pg_restore", "--no-password", "--single-transaction", "--exit-on-error", "--verbose", "--format=tar", "--dbname=app"},
			env:  map[string]string{"PGUSER": "app", "PGPASSWORD": secret, "PGDATABASE": "app"}},
		{name: "postgres connection string as database", req: &agentpb.RunImport{Kind: "postgres", Format: "pg_plain", DbEnv: pgEnv(),
			Options: &agentpb.ImportOptions{Database: "host=evil dbname=x"}}, wantErr: "invalid database name"},
		{name: "postgres URI as database", req: &agentpb.RunImport{Kind: "postgres", Format: "pg_custom", DbEnv: pgEnv(),
			Options: &agentpb.ImportOptions{Database: "postgresql://evil/x"}}, wantErr: "invalid database name"},
		{name: "postgres option injection in schema", req: &agentpb.RunImport{Kind: "postgres", Format: "pg_custom", DbEnv: pgEnv(),
			Options: &agentpb.ImportOptions{Schema: "-x --file=/etc/passwd"}}, wantErr: "invalid schema name"},
		{name: "postgres plain rejects restore options", req: &agentpb.RunImport{Kind: "postgres", Format: "pg_plain", DbEnv: pgEnv(),
			Options: &agentpb.ImportOptions{Clean: true}}, wantErr: "custom and tar archives only"},
		{name: "mysql default database", req: &agentpb.RunImport{Kind: "mysql", Format: "mysql_sql", DbEnv: myEnv()},
			argv: []string{"mysql", "--user=root", "--default-character-set=utf8mb4", "--show-warnings", "--", "app"},
			env:  map[string]string{"MYSQL_PWD": secret}},
		{name: "mysql target database without foreign keys", req: &agentpb.RunImport{Kind: "mysql", Format: "mysql_sql", DbEnv: myEnv(), Compression: "zstd",
			Options: &agentpb.ImportOptions{Database: "shop", DisableForeignKeys: true}},
			argv: []string{"mysql", "--user=root", "--default-character-set=utf8mb4", "--show-warnings", "--init-command=SET FOREIGN_KEY_CHECKS=0", "--", "shop"},
			env:  map[string]string{"MYSQL_PWD": secret}},
		{name: "mysql option as database", req: &agentpb.RunImport{Kind: "mysql", Format: "mysql_sql", DbEnv: myEnv(),
			Options: &agentpb.ImportOptions{Database: "--execute=DROP"}}, wantErr: "invalid user or database name"},
		{name: "mysql rejects postgres options", req: &agentpb.RunImport{Kind: "mysql", Format: "mysql_sql", DbEnv: myEnv(),
			Options: &agentpb.ImportOptions{NoOwner: true}}, wantErr: "only the target database"},
		{name: "mongodb with drop", req: &agentpb.RunImport{Kind: "mongodb", Format: "mongo_archive",
			DbEnv: map[string]string{"BERTH_DB_USER": "root", "BERTH_DB_PASSWORD": secret}, Options: &agentpb.ImportOptions{Clean: true}},
			argv: []string{"mongorestore", "--archive", "--authenticationDatabase=admin", "--username=root", "--config=*", "--drop", "--nsExclude=admin.system.*"},
			env:  map[string]string{}, file: true},
		{name: "mongodb rejects a database", req: &agentpb.RunImport{Kind: "mongodb", Format: "mongo_archive",
			DbEnv: map[string]string{"BERTH_DB_USER": "root"}, Options: &agentpb.ImportOptions{Database: "x"}}, wantErr: "only clean"},
		{name: "format of another engine", req: &agentpb.RunImport{Kind: "postgres", Format: "mysql_sql", DbEnv: pgEnv()}, wantErr: "cannot import"},
		{name: "unknown format", req: &agentpb.RunImport{Kind: "postgres", Format: "sh", DbEnv: pgEnv()}, wantErr: "cannot import"},
		{name: "redis is not importable yet", req: &agentpb.RunImport{Kind: "redis", Format: "redis_rdb"}, wantErr: "cannot import"},
		{name: "zip is unpacked by the panel", req: &agentpb.RunImport{Kind: "postgres", Format: "pg_plain", Compression: "zip", DbEnv: pgEnv()}, wantErr: "unsupported compression"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, err := BuildPlan(tc.req)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(p.Argv[:4], []string{"timeout", "-s", "KILL", "21600"}) {
				t.Fatalf("argv prefix = %v", p.Argv[:4])
			}
			argv := p.Argv[4:]
			if len(argv) != len(tc.argv) {
				t.Fatalf("argv = %q, want %q", argv, tc.argv)
			}
			for i := range argv {
				if tc.argv[i] == "--config=*" {
					if !strings.HasPrefix(argv[i], "--config=/tmp/berth-import-") || argv[i] != "--config="+p.Path {
						t.Fatalf("config arg %q, path %q", argv[i], p.Path)
					}
					continue
				}
				if argv[i] != tc.argv[i] {
					t.Fatalf("argv = %q, want %q", argv, tc.argv)
				}
			}
			for _, a := range p.Argv {
				if strings.Contains(a, secret) {
					t.Fatalf("secret in argv: %q", p.Argv)
				}
			}
			if len(p.Env) != len(tc.env) {
				t.Fatalf("env = %v, want %v", p.Env, tc.env)
			}
			for k, v := range tc.env {
				if p.Env[k] != v {
					t.Fatalf("env = %v, want %v", p.Env, tc.env)
				}
			}
			if string(p.Prefix) != tc.prefix || string(p.Suffix) != tc.suffix {
				t.Fatalf("prefix %q suffix %q", p.Prefix, p.Suffix)
			}
			if (p.File != nil) != tc.file || (tc.file && !strings.Contains(string(p.File), secret)) {
				t.Fatalf("file = %q", p.File)
			}
			if tc.req.GetDbEnv() != nil && len(tc.req.GetDbEnv()) > 0 && !slices.Contains(p.Secrets, secret) && tc.req.GetKind() != "mongodb" {
				t.Fatalf("secrets = %v", p.Secrets)
			}
		})
	}
}

func TestTimeoutBounds(t *testing.T) {
	for in, want := range map[int32]string{0: "21600", 60: "60", -5: "21600", 99999999: "21600"} {
		p, err := BuildPlan(&agentpb.RunImport{Kind: "mysql", Format: "mysql_sql", DbEnv: myEnv(), TimeoutSeconds: in})
		if err != nil || p.Argv[3] != want {
			t.Fatalf("timeout %d: argv %v err %v", in, p.Argv, err)
		}
	}
}

type fakeImporter struct{}

func (fakeImporter) Plan(*agentpb.RunImport) (*Plan, error) { return &Plan{Argv: []string{"x"}}, nil }

func TestRegister(t *testing.T) {
	if _, ok := Lookup("redis"); ok {
		t.Fatal("redis has no importer yet")
	}
	Register("redis-test", fakeImporter{})
	defer func() { mu.Lock(); delete(importers, "redis-test"); mu.Unlock() }()
	if _, ok := Lookup("redis-test"); !ok {
		t.Fatal("registered importer not found")
	}
}
