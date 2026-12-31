package dbcontrol

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	_ "modernc.org/sqlite"
)

// proxysqlSim does with the server lists what ProxySQL 3.0.11 does (lib/ProxySQL_Admin.cpp,
// lib/MySQL_HostGroups_Manager.cpp): the admin interface runs plain SQL on SQLite, a load makes
// the runtime what the configured table says, a server the load removes is OFFLINE_HARD until it
// has no connection in use, reading the runtime table forgets such idle servers, and the
// read_only monitor files the writable members in the writer hostgroup.
type proxysqlSim struct {
	t      *testing.T
	db     *sql.DB
	rt     map[simKey]*simServer
	broken int // connections in use on servers that were removed
}

type simKey struct {
	hg   int
	host string
}

type simServer struct {
	status string
	used   int
}

const simColumns = ` (hostgroup_id INT NOT NULL DEFAULT 0, hostname VARCHAR NOT NULL, port INT NOT NULL DEFAULT 3306, gtid_port INT NOT NULL DEFAULT 0,
	status VARCHAR CHECK (UPPER(status) IN ('ONLINE','SHUNNED','OFFLINE_SOFT', 'OFFLINE_HARD')) NOT NULL DEFAULT 'ONLINE', weight INT NOT NULL DEFAULT 1,
	compression INT NOT NULL DEFAULT 0, max_connections INT NOT NULL DEFAULT 1000, max_replication_lag INT NOT NULL DEFAULT 0, use_ssl INT NOT NULL DEFAULT 0,
	max_latency_ms INT NOT NULL DEFAULT 0, comment VARCHAR NOT NULL DEFAULT '', PRIMARY KEY (hostgroup_id, hostname, port))`

// newProxySQLSim starts with the proxy script's configuration: every slot is a reader, the ones
// without a member OFFLINE_HARD, and every member serves reads.
func newProxySQLSim(t *testing.T, slots, members int) *proxysqlSim {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	p := &proxysqlSim{t: t, db: db, rt: map[simKey]*simServer{}}
	p.sql("CREATE TABLE mysql_servers" + simColumns)
	p.sql("CREATE TABLE runtime_mysql_servers" + simColumns)
	for i := range slots {
		status := "ONLINE"
		if i >= members {
			status = "OFFLINE_HARD"
		} else {
			p.sql(fmt.Sprintf("INSERT INTO mysql_servers (hostgroup_id, hostname) VALUES (30, 'db--m%d')", i))
		}
		p.sql(fmt.Sprintf("INSERT INTO mysql_servers (hostgroup_id, hostname, status) VALUES (20, 'db--m%d', '%s')", i, status))
	}
	p.load()
	return p
}

func (p *proxysqlSim) sql(q string) string {
	p.t.Helper()
	rows, err := p.db.Query(q)
	if err != nil {
		p.t.Fatalf("%s: %v", q, err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		p.t.Fatal(err)
	}
	var out []string
	for rows.Next() {
		v, to := make([]string, len(cols)), make([]any, len(cols))
		for i := range v {
			to[i] = &v[i]
		}
		if err := rows.Scan(to...); err != nil {
			p.t.Fatal(err)
		}
		out = append(out, strings.Join(v, "\t"))
	}
	if err := rows.Err(); err != nil {
		p.t.Fatalf("%s: %v", q, err)
	}
	return strings.Join(out, "\n") + "\n"
}

func (p *proxysqlSim) purge() {
	maps.DeleteFunc(p.rt, func(_ simKey, s *simServer) bool { return s.status == "OFFLINE_HARD" && s.used == 0 })
}

func (p *proxysqlSim) remove(s *simServer) {
	s.status = "OFFLINE_HARD"
	p.broken += s.used
}

func (p *proxysqlSim) load() {
	p.purge()
	want := map[simKey]string{}
	for l := range strings.Lines(p.sql("SELECT hostgroup_id || ' ' || hostname || ' ' || status FROM mysql_servers")) {
		var k simKey
		var status string
		if n, _ := fmt.Sscan(l, &k.hg, &k.host, &status); n == 3 {
			want[k] = status
		}
	}
	for k, s := range p.rt {
		if _, ok := want[k]; !ok && s.status != "OFFLINE_HARD" {
			p.remove(s)
		}
	}
	for k, status := range want {
		if p.rt[k] == nil {
			p.rt[k] = &simServer{}
		}
		p.rt[k].status = status
	}
}

func (p *proxysqlSim) dump(table string) {
	p.purge()
	p.sql("DELETE FROM " + table)
	for k, s := range p.rt {
		p.sql(fmt.Sprintf("INSERT INTO %s (hostgroup_id, hostname, status) VALUES (%d, '%s', '%s')", table, k.hg, k.host, s.status))
	}
}

// monitor is one pass of the read_only check over the members.
func (p *proxysqlSim) monitor(readOnly map[string]bool) {
	for host, ro := range readOnly {
		w, r := p.rt[simKey{10, host}], p.rt[simKey{20, host}]
		writer := w != nil && w.status != "OFFLINE_HARD"
		switch {
		case ro && writer:
			p.remove(w)
		case !ro && !writer && r != nil && r.status != "OFFLINE_HARD":
			if w != nil {
				w.status = "ONLINE" // whatever the reader's status: a removed server is taken back like this
			} else {
				p.rt[simKey{10, host}] = &simServer{status: r.status}
			}
		}
	}
	p.purge()
}

func (p *proxysqlSim) exec(_ context.Context, s step) ([]byte, error) {
	if !slices.Contains(s.argv, "6032") {
		return []byte("1\n"), nil // MySQL itself: the read user has its grant
	}
	var out string
	for q := range strings.SplitSeq(s.stdin, ";\n") {
		switch q = strings.TrimSpace(q); {
		case q == "":
		case q == "LOAD MYSQL SERVERS TO RUNTIME":
			p.load()
		case q == "SAVE MYSQL SERVERS FROM RUNTIME":
			p.dump("mysql_servers")
		case strings.Contains(q, "stats_mysql_connection_pool"):
			n := 0
			for k, s := range p.rt {
				if strings.Contains(q, "'"+k.host+"'") {
					n += s.used
				}
			}
			out = fmt.Sprintln(n)
		default:
			if strings.Contains(q, "runtime_mysql_servers") {
				p.dump("runtime_mysql_servers")
			}
			out = p.sql(q)
		}
	}
	return []byte(out), nil
}

func (p *proxysqlSim) do(op, target string) {
	p.t.Helper()
	o, err := plan(&agentpb.DatabaseControl{Kind: "mysql", Op: op, Target: target}, env)
	if err != nil {
		p.t.Fatal(err)
	}
	for _, s := range o.steps {
		if _, err := p.exec(context.Background(), s); err != nil {
			p.t.Fatal(err)
		}
	}
}

// at lists a hostgroup's servers that are in service or paused.
func (p *proxysqlSim) at(hg int) string {
	var out []string
	for k, s := range p.rt {
		if k.hg == hg && s.status != "OFFLINE_HARD" {
			out = append(out, strings.TrimPrefix(k.host, "db--")+" "+s.status)
		}
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

func (p *proxysqlSim) want(hg int, servers string) {
	p.t.Helper()
	if got := p.at(hg); got != servers {
		p.t.Fatalf("hostgroup %d has %q, want %q", hg, got, servers)
	}
}

// The panel sends the read list every few minutes, and members come and go: none of that may
// interrupt the writer or use up the slots that wait for later members.
func TestProxySQLEditsLeaveTheWriterAndTheFreeSlotsAlone(t *testing.T) {
	p := newProxySQLSim(t, 5, 3)
	p.monitor(map[string]bool{"db--m0": false, "db--m1": true, "db--m2": true})
	p.want(10, "m0 ONLINE")
	p.rt[simKey{10, "db--m0"}].used = 2 // running transactions
	undisturbed := func(after string) {
		t.Helper()
		p.want(10, "m0 ONLINE")
		if p.broken != 0 {
			t.Fatalf("%s broke %d connections of the writer", after, p.broken)
		}
	}
	read := func(hosts ...string) {
		t.Helper()
		if _, err := proxyRead(context.Background(), readQ("mysql", hosts...), proxyEnv, p.exec); err != nil {
			t.Fatal(err)
		}
	}
	read("db--m1")
	p.want(30, "m1 ONLINE")
	undisturbed("a new read list")
	p.do("proxy_offline", "db--m2")
	p.want(20, "m0 ONLINE, m1 ONLINE")
	undisturbed("removing a replica")
	p.do("proxy_resume", "db--m3") // the member a scale-up added in a slot that was free
	p.want(20, "m0 ONLINE, m1 ONLINE, m3 ONLINE")
	undisturbed("adding a replica")

	// A read member left paused is brought back although the list is the same.
	p.rt[simKey{30, "db--m1"}].status = "OFFLINE_SOFT"
	read("db--m1")
	p.want(30, "m1 ONLINE")
	undisturbed("repairing the read list")
	if n := strings.TrimSpace(p.sql("SELECT COUNT(*) FROM mysql_servers WHERE hostgroup_id = 10")); n != "0" {
		t.Fatal("the writer stayed in the configuration, where a later load brings back a former primary")
	}
}

// A switchover: no write reaches a member between the pause and the release, a former primary
// never comes back as a writer, and running transactions finish.
func TestProxySQLHoldsWritesUntilTheRelease(t *testing.T) {
	for _, late := range []bool{false, true} { // the monitor's pass may come after the release began
		t.Run(fmt.Sprintf("late monitor %t", late), func(t *testing.T) {
			p := newProxySQLSim(t, 4, 3)
			before := map[string]bool{"db--m0": false, "db--m1": true, "db--m2": true}
			after := map[string]bool{"db--m0": true, "db--m1": false, "db--m2": true}
			p.monitor(before)
			p.rt[simKey{10, "db--m0"}].used = 1
			held := func(when string) {
				t.Helper()
				if w := p.at(10); strings.Contains(w, "ONLINE") {
					t.Fatalf("%s: writes go to %s", when, w)
				}
			}
			p.do("proxy_pause", "db--m0")
			held("after the pause")
			p.monitor(before)
			held("after the monitor's next pass")
			if p.broken != 0 {
				t.Fatal("the pause broke a running transaction")
			}
			p.rt[simKey{10, "db--m0"}].used = 0
			p.do("proxy_pause", "db--m1")
			p.monitor(before)
			held("after the target was paused too")

			if !late {
				p.monitor(after)
				held("after the promotion")
			}
			for _, m := range []string{"db--m0", "db--m1", "db--m2"} {
				p.do("proxy_resume", m)
				for range 2 {
					if w := p.at(10); strings.Contains(w, "m0 ONLINE") {
						t.Fatalf("resuming %s sent writes to the former primary", m)
					}
					p.monitor(after)
				}
			}
			p.want(10, "m1 ONLINE")
			p.want(20, "m0 ONLINE, m1 ONLINE, m2 ONLINE")
			p.want(30, "m0 ONLINE, m1 ONLINE, m2 ONLINE")
		})
	}
}

// The panel resends the read list every few minutes: nothing is loaded when ProxySQL already
// serves it, whatever the order.
func TestMySQLProxyReadLeavesAnUnchangedListAlone(t *testing.T) {
	f := &fakeProxy{user: "1", runtime: "db--m2\ndb--m1"}
	if _, err := proxyRead(context.Background(), readQ("mysql", "db--m1", "db--m2"), proxyEnv, f.exec); err != nil {
		t.Fatal(err)
	}
	if f.ran("LOAD MYSQL SERVERS") != 0 || f.ran("mysql_servers") != 1 {
		t.Fatalf("an unchanged list was loaded again: %+v", f.steps)
	}
}
