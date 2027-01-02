package dbbrowse

import (
	"context"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agent/valkey"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
)

func TestSelectDatabase(t *testing.T) {
	for _, tc := range []struct {
		kind, name, want string
		ok               bool
	}{
		{"postgres", "", "main", true},
		{"postgres", "ttt_backup", "ttt_backup", true},
		{"postgres", "Odd name=x", "Odd name=x", true},
		{"postgres", "a\x00b", "main", false},
		{"postgres", strings.Repeat("x", 201), "main", false},
		{"mysql", "", "shop", true},
		{"mysql", "--other", "--other", true},
		{"mongodb", "", "app", true},
		{"mongodb", "reports", "reports", true},
		{"mongodb", "admin", "app", false},
		{"mongodb", "Local", "app", false},
		{"redis", "3", "0", true},
		{"redis", "03", "0", false},
		{"redis", "-1", "0", false},
		{"redis", "x", "0", false},
		{"libsql", "other", "", false},
	} {
		t.Run(tc.kind+"/"+tc.name, func(t *testing.T) {
			env := map[string]string{"POSTGRES_DB": "main", "MYSQL_DATABASE": "shop"}
			err := selectDatabase(tc.kind, tc.name, env)
			if (err == nil) != tc.ok || defaultDatabase(tc.kind, env) != tc.want {
				t.Fatalf("database %q, err %v", defaultDatabase(tc.kind, env), err)
			}
		})
	}
}

func TestMongoDefaultIsTheApplicationDatabase(t *testing.T) {
	for value, want := range map[string]string{"shop": "shop", "": "app", "admin": "app", "Local": "app"} {
		args, _, err := plan(&agentpb.DatabaseBrowse{Kind: "mongodb"}, map[string]string{"MONGO_INITDB_DATABASE": value})
		if err != nil || !strings.Contains(strings.Join(args, "\n"), `const d=c.getDB("`+want+`")`) {
			t.Fatalf("%q: %v %v", value, args, err)
		}
	}
}

func TestPlanUsesSelectedDatabase(t *testing.T) {
	for kind, want := range map[string]string{
		"postgres": "PGDATABASE=it's \"x\"", "mysql": "--database=it's \"x\"", "mongodb": `c.getDB("it's \"x\"")`,
	} {
		env := map[string]string{"POSTGRES_DB": "main", "MYSQL_DATABASE": "shop"}
		if err := selectDatabase(kind, `it's "x"`, env); err != nil {
			t.Fatal(err)
		}
		args, vars, err := plan(&agentpb.DatabaseBrowse{Kind: kind}, env)
		if joined := strings.Join(append(args, vars...), "\n"); err != nil || !strings.Contains(joined, want) {
			t.Fatalf("%s: %v\n%s", kind, err, joined)
		}
	}
	for kind, want := range map[string]string{"postgres": "pg_database", "mysql": "SCHEMATA", "mongodb": "listDatabases"} {
		args, _, err := plan(&agentpb.DatabaseBrowse{Kind: kind, ListDatabases: true}, map[string]string{})
		if err != nil || !strings.Contains(strings.Join(args, "\n"), want) {
			t.Fatalf("%s: %v %v", kind, err, args)
		}
	}
}

func TestQueryRefusesDatabaseOfSingleDatabaseEngine(t *testing.T) {
	r := fakeDBRunner(t, "8080/tcp", nil, "127.0.0.1:1")
	res, err := r.Query(context.Background(), &agentpb.DatabaseQuery{ContainerId: "ctr", OrgId: "o", ServiceId: "s", EnvironmentId: "e", InstanceId: "i", Kind: "libsql", Sql: "SELECT 1", Database: "other"})
	if err != nil || res.GetErrorCode() != "invalid" {
		t.Fatalf("%v %v", res, err)
	}
}

func TestRedisDatabases(t *testing.T) {
	got := redisDatabases("# Keyspace\r\ndb12:keys=1,expires=0\r\ndb0:keys=4,expires=0\r\ndb2:keys=9,expires=1\r\ndbx:keys=1\r\n")
	if want := "[[0] [2] [12]]"; fmt.Sprint(got) != want {
		t.Fatalf("got %v, want %s", got, want)
	}
	if got := fmt.Sprint(redisDatabases("# Keyspace\r\n")); got != "[[0]]" {
		t.Fatal(got)
	}
}

func TestPostgresDatabaseSelectionAgainstRealServer(t *testing.T) {
	dsn := os.Getenv("BERTH_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("BERTH_TEST_PG_DSN is not set")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	pw, _ := u.User.Password()
	ctx := context.Background()
	env := func(db string) map[string]string {
		e := map[string]string{"POSTGRES_USER": u.User.Username(), "POSTGRES_PASSWORD": pw, "POSTGRES_DB": u.Path[1:]}
		if err := selectDatabase("postgres", db, e); err != nil {
			t.Fatal(err)
		}
		return e
	}
	admin := func(db, sql string) {
		t.Helper()
		conn, _, err := dialPostgresConn(ctx, u.Host, env(db), true)
		if err != nil {
			t.Fatal(err)
		}
		defer closePGConn(conn)
		if _, err := conn.Exec(ctx, sql).ReadAll(); err != nil {
			t.Fatal(err)
		}
	}
	const name = "berth select=test"
	admin("", `DROP DATABASE IF EXISTS "`+name+`"`)
	admin("", `CREATE DATABASE "`+name+`"`)
	dropped := false
	t.Cleanup(func() {
		if !dropped {
			admin("", `DROP DATABASE IF EXISTS "`+name+`" WITH (FORCE)`)
		}
	})
	admin(name, "CREATE TABLE public.only_here (n int); INSERT INTO public.only_here VALUES (7)")

	r := &Runner{}
	t.Cleanup(r.Close)
	list, err := r.browsePostgresNative(ctx, &agentpb.DatabaseBrowse{Kind: "postgres", ListDatabases: true}, u.Host, env(""))
	if err != nil || !slices.ContainsFunc(list.Rows, func(row []string) bool { return row[0] == name }) || slices.ContainsFunc(list.Rows, func(row []string) bool { return strings.HasPrefix(row[0], "template") }) {
		t.Fatalf("%+v %v", list, err)
	}
	tables, err := r.browsePostgresNative(ctx, &agentpb.DatabaseBrowse{Kind: "postgres", Database: name}, u.Host, env(name))
	if err != nil || fmt.Sprint(tables.Rows) != "[[public only_here]]" {
		t.Fatalf("%+v %v", tables, err)
	}
	out := &QueryResult{DatabaseQueryResult: core.DatabaseQueryResult{Mode: "read"}}
	if err := r.queryPostgresRead(ctx, u.Host, env(name), &agentpb.DatabaseQuery{Sql: "SELECT n FROM only_here", Database: name}, out); err != nil || *out.Rows[0][0] != "7" {
		t.Fatalf("%+v %v", out, err)
	}
	// Nothing stays connected to it: the user can drop it right after browsing.
	admin("", `DROP DATABASE "`+name+`"`)
	dropped = true
}

// Needs a throwaway Valkey or Redis that requires the password "berth-test", for example
// valkey-server --requirepass berth-test with BERTH_TEST_REDIS_BROWSE=127.0.0.1:6379.
func TestRedisDatabaseSelectionAgainstRealServer(t *testing.T) {
	addr := os.Getenv("BERTH_TEST_REDIS_BROWSE")
	if addr == "" {
		t.Skip("BERTH_TEST_REDIS_BROWSE is not set")
	}
	env := map[string]string{"REDIS_PASSWORD": "berth-test"}
	ap := netip.MustParseAddrPort(addr)
	ctx := context.Background()
	set := func(args ...string) {
		t.Helper()
		if _, err := valkey.Run(ctx, addr, "", env["REDIS_PASSWORD"], []*agentpb.ValkeyCommand{redisCommand("SELECT", "9"), redisCommand(args...)}); err != nil {
			t.Fatal(err)
		}
	}
	set("SET", "berth:select-test", "nine")
	t.Cleanup(func() { set("DEL", "berth:select-test") })
	port, _ := network.PortFrom(6379, network.TCP)
	var c container.InspectResponse
	c.NetworkSettings = &container.NetworkSettings{}
	c.NetworkSettings.Ports = network.PortMap{port: {{HostIP: ap.Addr(), HostPort: strconv.Itoa(int(ap.Port()))}}}
	browse := func(q *agentpb.DatabaseBrowse) *Result {
		t.Helper()
		out, err := (&Runner{}).redis(ctx, q, c, env)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got := browse(&agentpb.DatabaseBrowse{ListDatabases: true}); !slices.ContainsFunc(got.Rows, func(row []string) bool { return row[0] == "9" }) {
		t.Fatalf("%+v", got)
	}
	if got := browse(&agentpb.DatabaseBrowse{Database: "9", Collection: "berth:select-test"}); fmt.Sprint(got.Rows) != `[[string "nine"]]` {
		t.Fatalf("%+v", got)
	}
	if got := browse(&agentpb.DatabaseBrowse{Collection: "berth:select-test"}); got.Rows[0][0] != "none" {
		t.Fatalf("index 0 shows index 9: %+v", got)
	}
	if _, err := (&Runner{}).redis(ctx, &agentpb.DatabaseBrowse{Database: "99999"}, c, env); err == nil {
		t.Fatal("an index out of range was accepted")
	}
}
