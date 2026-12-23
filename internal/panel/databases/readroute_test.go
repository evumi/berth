package databases

import (
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

// Every link of a PostgreSQL, MySQL or Redis gets <KIND>_READ_URL, set to the read entry of the
// proxy on the database's own network and to the link's one address anywhere else; MongoDB and
// libSQL have none; LinkKeys names it so it goes with the link.
func TestReadLinkVariables(t *testing.T) {
	c := Credentials{User: "app", Password: "pw", Database: "app"}
	for _, tc := range []struct {
		kind, key, read string
	}{
		{"postgres", "POSTGRES_READ_URL", "postgres://app:pw@db:5432/app_ro?sslmode=disable"},
		{"mysql", "MYSQL_READ_URL", "mysql://app_ro:pw@db:3306/app"},
		{"redis", "REDIS_READ_URL", "redis://app:pw@db:6381/0"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			vals := LinkVariables(tc.kind, "", "db", c)
			if vals[tc.key] != tc.read {
				t.Fatalf("%s = %q, want %q", tc.key, vals[tc.key], tc.read)
			}
			if vals[kinds[tc.kind].URLKey] == tc.read || vals[kinds[tc.kind].URLKey] == "" {
				t.Fatalf("the primary URL %q must stay its own", vals[kinds[tc.kind].URLKey])
			}
			if !slices.Contains(LinkKeys(tc.kind, ""), tc.key) || !slices.Contains(LinkKeys(tc.kind, "DB"), tc.key) {
				t.Fatalf("LinkKeys %v lack %s: it would outlive the link", LinkKeys(tc.kind, ""), tc.key)
			}
			// Other addresses have no read route: the read URL is the primary's.
			if g := SharedLinkVariables(tc.kind, "", "gw", 7000, c); g[tc.key] != g[kinds[tc.kind].URLKey] {
				t.Fatalf("gateway read URL %q", g[tc.key])
			}
			if p := PrefixedLinkVariables(tc.kind, "BOUND", "db", kinds[tc.kind].Port, c); p[tc.key] != p[kinds[tc.kind].URLKey] {
				t.Fatalf("bound read URL %q", p[tc.key])
			}
			for _, k := range LinkKeys(tc.kind, "") {
				if LinkVariables(tc.kind, "", "db", c)[k] == "" {
					t.Fatalf("link key %s has no value: it would be written empty", k)
				}
			}
		})
	}
	for _, kind := range []string{"mongodb", "libsql"} {
		if ReadURLKey(kind) != "" || slices.ContainsFunc(LinkKeys(kind, ""), func(k string) bool { return strings.HasSuffix(k, "_READ_URL") }) {
			t.Errorf("%s has a read URL", kind)
		}
	}
}

// ReadMembers: the replicas on the proxy's node, else in its region, else any healthy one, and
// the primary when none is healthy: a replica that lags past the threshold, does not
// replicate or did not answer is out.
func TestReadMembers(t *testing.T) {
	m := func(alias, node, region string, ready bool, lag time.Duration) ReadTarget {
		return ReadTarget{Alias: alias, NodeID: node, Region: region, Ready: ready, Known: true, Lag: lag}
	}
	primary := ReadTarget{Alias: "pg--m0", NodeID: "n0", Region: "nrt", Primary: true, Ready: true, Known: true}
	max := 30 * time.Second
	for _, tc := range []struct {
		name         string
		node, region string
		ms           []ReadTarget
		want         []string
		fallback     bool
	}{
		{"own node first", "n1", "nrt", []ReadTarget{primary, m("pg--m1", "n1", "nrt", true, 0), m("pg--m2", "n2", "nrt", true, 0)}, []string{"pg--m1"}, false},
		{"own region next", "n3", "sgp", []ReadTarget{primary, m("pg--m1", "n1", "nrt", true, 0), m("pg--m2", "n2", "sgp", true, 0)}, []string{"pg--m2"}, false},
		{"region replicas are all listed", "n9", "nrt", []ReadTarget{primary, m("pg--m2", "n2", "nrt", true, 0), m("pg--m1", "n1", "nrt", true, 0), m("pg--m3", "n3", "sgp", true, 0)}, []string{"pg--m1", "pg--m2"}, false},
		{"no region label: every replica", "n9", "", []ReadTarget{primary, m("pg--m1", "n1", "nrt", true, 0), m("pg--m2", "n2", "sgp", true, 0)}, []string{"pg--m1", "pg--m2"}, false},
		{"own node lags: the region", "n1", "nrt", []ReadTarget{primary, m("pg--m1", "n1", "nrt", true, 31*time.Second), m("pg--m2", "n2", "nrt", true, time.Second)}, []string{"pg--m2"}, false},
		{"at the threshold is still in", "n1", "nrt", []ReadTarget{primary, m("pg--m1", "n1", "nrt", true, 30*time.Second)}, []string{"pg--m1"}, false},
		{"all lag: the primary", "n1", "nrt", []ReadTarget{primary, m("pg--m1", "n1", "nrt", true, time.Minute), m("pg--m2", "n2", "nrt", true, time.Hour)}, []string{"pg--m0"}, true},
		{"not replicating: the primary", "n1", "nrt", []ReadTarget{primary, m("pg--m1", "n1", "nrt", false, 0)}, []string{"pg--m0"}, true},
		{"unknown negative lag: the primary", "n1", "nrt", []ReadTarget{primary, m("pg--m1", "n1", "nrt", true, -time.Second)}, []string{"pg--m0"}, true},
		{"did not answer: the primary", "n1", "nrt", []ReadTarget{primary, {Alias: "pg--m1", NodeID: "n1", Region: "nrt"}}, []string{"pg--m0"}, true},
		{"single copy: the primary", "n0", "nrt", []ReadTarget{primary}, []string{"pg--m0"}, true},
		{"the primary is never a replica", "n0", "nrt", []ReadTarget{primary, m("pg--m1", "n1", "sgp", true, 0)}, []string{"pg--m1"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, fb := ReadMembers(tc.node, tc.region, tc.ms, "pg--m0", max)
			if !reflect.DeepEqual(got, tc.want) || fb != tc.fallback {
				t.Fatalf("ReadMembers = %v fallback %v, want %v %v", got, fb, tc.want, tc.fallback)
			}
		})
	}
}

// The PgBouncer script includes the read file and seeds it with the application database's
// read entry on the primary, so reads work before the agent's first proxy_read; its version
// line changed with it (every proxy is replaced once).
func TestPgBouncerScriptHasReadEntry(t *testing.T) {
	var dir string
	render := func(db string) (conf, read string) {
		dir = t.TempDir() + "/"
		script := strings.ReplaceAll(pgbouncerScript, "/etc/pgbouncer/", dir)
		script = strings.Replace(script, "\npgbouncer "+dir+"pgbouncer.ini &", "\ncat "+dir+"pgbouncer.ini &", 1)
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = []string{"POSTGRES_USER=postgres", "POSTGRES_PASSWORD=pw", "BERTH_PRIMARY_HOST=pg--m0", "PATH=/usr/bin:/bin"}
		if db != "" {
			cmd.Env = append(cmd.Env, "POSTGRES_DB="+db)
		}
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(dir + "berth-read.ini")
		if err != nil {
			t.Fatal(err)
		}
		return string(out), string(b)
	}
	conf, read := render("shop")
	if !strings.Contains(conf, "%include "+dir+"berth-read.ini\n") || !strings.HasSuffix(PgBouncerReadFile, "/berth-read.ini") {
		t.Errorf("pgbouncer.ini does not include the read file:\n%s", conf)
	}
	if want := "shop_ro = host=pg--m0 port=5432 dbname=shop\n"; read != want {
		t.Errorf("read file %q, want %q", read, want)
	}
	if _, read := render(""); read != "app_ro = host=pg--m0 port=5432 dbname=app\n" {
		t.Errorf("default read file %q", read)
	}
	for _, valid := range []string{"my-app", "app.v2", "my-app.prod_1"} {
		want := valid + "_ro = host=pg--m0 port=5432 dbname=" + valid + "\n"
		if _, read := render(valid); read != want {
			t.Errorf("valid database name %q: got %q, want %q", valid, read, want)
		}
	}
	for _, bad := range []string{"a b;rm", "app=bad", "app#comment", "app'quote", "postgres", "pgbouncer", "template1", strings.Repeat("a", 61)} {
		if _, read := render(bad); read != "app_ro = host=pg--m0 port=5432 dbname=app\n" {
			t.Errorf("unsafe or reserved database name %q reached the file: %q", bad, read)
		}
	}
}

// The ProxySQL script carries a version line (so proxies of the old script are replaced), lists
// active members in the read hostgroup and defines the read user there.
func TestProxySQLScriptHasReadUser(t *testing.T) {
	dir := t.TempDir()
	script := strings.ReplaceAll(proxysqlScript, "/etc/proxysql", dir+"/proxysql")
	i := strings.Index(script, "\nexec proxysql")
	if i < 0 {
		t.Fatal("proxysqlScript missing exec proxysql")
	}
	script = script[:i] + "\ncat " + dir + "/proxysql.cnf"
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = []string{"BERTH_SLUG=db", "BERTH_MAX_ORDINAL=2", MySQLMembersEnv + "=0,1", "MYSQL_USER=app", "MYSQL_PASSWORD=pw", "MYSQL_ROOT_PASSWORD=root", "PATH=/usr/bin:/bin"}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	conf := string(out)
	if first := strings.SplitN(conf, "\n", 2)[0]; first != ProxyConfigVersion("mysql") || !strings.HasPrefix(first, "# berth-mysql-proxy ") {
		t.Fatalf("first line %q, want the version %q", first, ProxyConfigVersion("mysql"))
	}
	for _, want := range []string{
		`{ address="db--m0", port=3306, hostgroup=20, max_connections=1000 }`,
		`{ address="db--m0", port=3306, hostgroup=30, max_connections=1000 }`,
		`{ address="db--m1", port=3306, hostgroup=20, max_connections=1000 }`,
		`{ address="db--m1", port=3306, hostgroup=30, max_connections=1000 }`,
		`{ username="app_ro", password="pw", default_hostgroup=30, transaction_persistent=1 }`,
		`{ username="app", password="pw", default_hostgroup=10, transaction_persistent=1 }`,
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("proxysql.cnf lacks %s\n%s", want, conf)
		}
	}
	if ServiceProxyConfigVersion(&core.Service{Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "mysql"}}) != ProxyConfigVersion("mysql") {
		t.Error("a MySQL proxy has no version to compare")
	}
}

// Inactive pre-provisioned slots are rendered OFFLINE_HARD deterministically from
// BERTH_MYSQL_MEMBERS (defaulting to member 0) without any background watcher process, and
// invalid BERTH_SLUG or BERTH_MYSQL_MEMBERS values are rejected before config rendering.
func TestProxySQLSlotStatesAndValidation(t *testing.T) {
	if strings.Contains(proxysqlScript, "berth_park_missing") {
		t.Fatal("proxysqlScript must not run a background berth_park_missing watcher")
	}
	render := func(extraEnv ...string) (string, error) {
		dir := t.TempDir()
		script := strings.ReplaceAll(proxysqlScript, "/etc/proxysql", dir+"/proxysql")
		i := strings.Index(script, "\nexec proxysql")
		script = script[:i] + "\ncat " + dir + "/proxysql.cnf"
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = append([]string{"BERTH_SLUG=db", "BERTH_MAX_ORDINAL=4", "MYSQL_USER=app", "MYSQL_PASSWORD=pw", "MYSQL_ROOT_PASSWORD=root", "PATH=/usr/bin:/bin"}, extraEnv...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	// Default (unset BERTH_MYSQL_MEMBERS): slot 0 active in HG 20 & 30; slots 1..3 OFFLINE_HARD in HG 20 only.
	conf, err := render()
	if err != nil {
		t.Fatalf("default render: %v\n%s", err, conf)
	}
	for _, want := range []string{
		`{ address="db--m0", port=3306, hostgroup=20, max_connections=1000 }`,
		`{ address="db--m0", port=3306, hostgroup=30, max_connections=1000 }`,
		`{ address="db--m1", port=3306, hostgroup=20, status="OFFLINE_HARD", max_connections=1000 }`,
		`{ address="db--m2", port=3306, hostgroup=20, status="OFFLINE_HARD", max_connections=1000 }`,
		`{ address="db--m3", port=3306, hostgroup=20, status="OFFLINE_HARD", max_connections=1000 }`,
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("default proxysql.cnf lacks %s\n%s", want, conf)
		}
	}
	for _, forbid := range []string{
		`{ address="db--m1", port=3306, hostgroup=30`,
		`{ address="db--m2", port=3306, hostgroup=30`,
		`{ address="db--m3", port=3306, hostgroup=30`,
	} {
		if strings.Contains(conf, forbid) {
			t.Errorf("default proxysql.cnf must not include inactive slot in HG 30: %s\n%s", forbid, conf)
		}
	}
	// Non-contiguous active members (e.g. after scale-down and re-add): 0 and 2 active, 1 and 3 parked.
	conf, err = render(MySQLMembersEnv + "=0,2")
	if err != nil {
		t.Fatalf("0,2 render: %v\n%s", err, conf)
	}
	for _, want := range []string{
		`{ address="db--m0", port=3306, hostgroup=20, max_connections=1000 }`,
		`{ address="db--m0", port=3306, hostgroup=30, max_connections=1000 }`,
		`{ address="db--m1", port=3306, hostgroup=20, status="OFFLINE_HARD", max_connections=1000 }`,
		`{ address="db--m2", port=3306, hostgroup=20, max_connections=1000 }`,
		`{ address="db--m2", port=3306, hostgroup=30, max_connections=1000 }`,
		`{ address="db--m3", port=3306, hostgroup=20, status="OFFLINE_HARD", max_connections=1000 }`,
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("0,2 proxysql.cnf lacks %s\n%s", want, conf)
		}
	}
	if _, err := render(`BERTH_SLUG=bad"slug`); err == nil {
		t.Error("invalid BERTH_SLUG was accepted")
	}
	if _, err := render("BERTH_SLUG="); err == nil {
		t.Error("empty BERTH_SLUG was accepted")
	}
	if _, err := render(MySQLMembersEnv + "=0;rm"); err == nil {
		t.Error("invalid BERTH_MYSQL_MEMBERS was accepted")
	}
}
