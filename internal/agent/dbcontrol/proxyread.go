package dbcontrol

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// The read entries of the replica proxies (docs/ARCHITECTURE.md §16b "Read entries"). The panel
// lists the members a proxy's read entry sends to, nearest first and without the ones that lag
// (q.Members; the primary alone when none qualifies), and this operation makes the proxy serve
// exactly them:
//
//   - PgBouncer: a database "<db>_ro" for every database of the cluster, listing the members as
//     its hosts, in berth-read.ini (included by the proxy's configuration) and RELOAD. The
//     databases are read from the cluster itself, so one created later gets its entry at the
//     next call.
//   - ProxySQL: hostgroup 30, which the read user's default hostgroup is. The user also exists
//     in MySQL (SELECT on the application's database only, created here when missing and then
//     replicated to the members).
//
// Both are idempotent: nothing is reloaded when the proxy already serves the list.

// pgbouncerReadFile must match databases.PgBouncerReadFile (the proxy script includes it).
const pgbouncerReadFile = "/etc/pgbouncer/berth-read.ini"

// pgbouncerReadAppliedFile holds the SHA-256 of the berth-read.ini PgBouncer was last verified to
// have loaded. The ini is written before the reload, so comparing against the ini itself read a
// failed reload as done on the next call; this marker is written only after SHOW DATABASES lists
// every entry. PgBouncer does not include it.
const pgbouncerReadAppliedFile = "/etc/pgbouncer/berth-read.applied"

// proxysqlReadHostgroup must match databases.ProxySQLReadHostgroup.
const proxysqlReadHostgroup = 30

// execFn runs one client step in the proxy container.
type execFn func(ctx context.Context, s step) ([]byte, error)

func proxyRead(ctx context.Context, q *agentpb.DatabaseControl, env map[string]string, exec execFn) (*agentpb.DatabaseControlResult, error) {
	if len(q.GetMembers()) == 0 {
		return nil, errors.New("proxy_read needs at least one member")
	}
	switch q.GetKind() {
	case "postgres":
		var dbs []string
		if q.GetPosition() != "" {
			dbs = strings.Split(q.GetPosition(), "\n")
		}
		return pgProxyRead(ctx, q.GetMembers(), dbs, env, exec)
	case "mysql":
		return mysqlProxyRead(ctx, q.GetMembers(), env, exec)
	}
	return nil, unsupported(q)
}

// pgListThroughProxy lists the cluster's databases through the proxy (auth_dbname is postgres),
// from the primary.
func pgListThroughProxy(ctx context.Context, env map[string]string, exec execFn) ([]string, error) {
	list := step{argv: []string{"psql", "-X", "-h", "127.0.0.1", "-p", "5432", "--no-password", "-d", "postgres", "-qtA",
		"-c", "SELECT datname FROM pg_database WHERE datallowconn AND NOT datistemplate ORDER BY 1"},
		env:     []string{"PGUSER=" + env["POSTGRES_USER"], "PGPASSWORD=" + env["POSTGRES_PASSWORD"], "PGCONNECT_TIMEOUT=3"},
		timeout: 15 * time.Second}
	out, err := exec(ctx, list)
	if err != nil {
		return nil, err
	}
	dbs := []string{}
	for _, l := range strings.Split(string(out), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			dbs = append(dbs, l)
		}
	}
	return dbs, nil
}

// pgReadEntries renders berth-read.ini: one "<db>_ro" per database, pointing at hosts. A
// database whose "_ro" name is itself a database of the cluster keeps that database, and the
// names PgBouncer or the cluster use for themselves get none.
func pgReadEntries(dbs, hosts []string) string {
	have := map[string]bool{}
	for _, d := range dbs {
		have[d] = true
	}
	names := slices.Clone(dbs)
	slices.Sort(names)
	var b strings.Builder
	for _, d := range slices.Compact(names) {
		if len(d) > 60 || !pgNameRe.MatchString(d) || d == "postgres" || d == "pgbouncer" || strings.HasPrefix(d, "template") || have[d+"_ro"] {
			continue
		}
		fmt.Fprintf(&b, "%s_ro = host=%s port=5432 dbname=%s\n", d, strings.Join(hosts, ","), connValue(d))
	}
	return b.String()
}

// pgProxyRead makes the proxy serve hosts for every database. dbs is the list the panel read
// on the primary (databases); without it (an older panel) they are listed through the proxy
// itself, a psql under BusyBox timeout that leaves a zombie under a PgBouncer PID 1.
func pgProxyRead(ctx context.Context, hosts, dbs []string, env map[string]string, exec execFn) (*agentpb.DatabaseControlResult, error) {
	if dbs == nil {
		var err error
		if dbs, err = pgListThroughProxy(ctx, env, exec); err != nil {
			return nil, err
		}
	}
	want := pgReadEntries(dbs, hosts)
	sum := sha256Hex([]byte(want))
	cur, err := exec(ctx, step{argv: []string{"cat", pgbouncerReadAppliedFile}, timeout: 5 * time.Second, tolerate: contains("No such file"), fileOp: true})
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(string(cur)) == sum {
		return &agentpb.DatabaseControlResult{Ready: true}, nil
	}
	// Clear the applied marker before writing berth-read.ini so a failed reload cannot leave
	// stale .ini contents paired with a prior .applied hash when the host set oscillates back.
	if _, err := exec(ctx, step{argv: []string{"rm", "-f", pgbouncerReadAppliedFile}, timeout: 5 * time.Second, fileOp: true}); err != nil {
		return nil, err
	}
	if _, err := exec(ctx, step{argv: []string{"dd", "of=" + pgbouncerReadFile, "status=none"}, stdin: want, timeout: 5 * time.Second, fileOp: true}); err != nil {
		return nil, err
	}
	if _, err := exec(ctx, pgbouncerAdmin(env, "RELOAD", 10*time.Second, nil)); err != nil {
		return nil, err
	}
	// A reload that PgBouncer refuses (it keeps the old configuration) must not read as done.
	shown, err := exec(ctx, pgbouncerCSV(env, "SHOW DATABASES"))
	if err != nil {
		return nil, err
	}
	loaded, err := pgbouncerDatabaseNames(shown)
	if err != nil {
		return nil, err
	}
	for _, l := range strings.Split(want, "\n") {
		if name, _, ok := strings.Cut(l, " = "); ok && !slices.Contains(loaded, name) {
			return nil, fmt.Errorf("PgBouncer did not load %s after the reload", name)
		}
	}
	if _, err := exec(ctx, step{argv: []string{"dd", "of=" + pgbouncerReadAppliedFile, "status=none"}, stdin: sum + "\n", timeout: 5 * time.Second, fileOp: true}); err != nil {
		return nil, err
	}
	return &agentpb.DatabaseControlResult{Ready: true}, nil
}

// pgbouncerDatabaseNames is the name column of SHOW DATABASES in CSV.
func pgbouncerDatabaseNames(out []byte) ([]string, error) {
	rows, err := csv.NewReader(strings.NewReader(string(out))).ReadAll()
	if err != nil {
		return nil, err
	}
	var names []string
	for i, r := range rows {
		if i == 0 || len(r) == 0 {
			continue
		}
		names = append(names, r[0])
	}
	return names, nil
}

// mysqlReadIdent is a MySQL user or database name proxy_read may use: what the panel's own
// credentials hold ("-", "."), written below as a string literal or a backtick identifier.
var mysqlReadIdent = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// mysqlReadUser is the read-only user of a database whose application user is user.
func mysqlReadUser(user string) string { return user + "_ro" }

func mysqlProxyRead(ctx context.Context, hosts []string, env map[string]string, exec execFn) (*agentpb.DatabaseControlResult, error) {
	user, db := env["MYSQL_USER"], env["MYSQL_DATABASE"]
	if db == "" {
		db = "app"
	}
	ro := mysqlReadUser(user)
	if !mysqlReadIdent.MatchString(user) || len(ro) > 32 || !mysqlReadIdent.MatchString(db) {
		return nil, errors.New("the database user or name cannot get a read-only user")
	}
	// The user lives in MySQL, so ProxySQL's backend login works; it is made on the writer
	// (replicas are read-only) and reaches the replicas through replication. Through ProxySQL's
	// own frontend as root, which lands on the writer hostgroup.
	root := func(sql string) step { return mysqlRoot(env, sql, 30*time.Second) }
	// The grant is checked, not the user: a client that died between CREATE USER and GRANT left
	// a user that this check took for finished, and it never got its SELECT.
	out, err := exec(ctx, root("SELECT COUNT(*) FROM information_schema.SCHEMA_PRIVILEGES WHERE GRANTEE = "+sqlString("'"+ro+"'@'%'")+" AND TABLE_SCHEMA = "+sqlString(db)+" AND PRIVILEGE_TYPE = 'SELECT';\n"))
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(string(out)) == "0" {
		// SELECT on the application's database only: not mysql.*, whose tables hold the password
		// hashes, and no write on the primary a fallback read may reach.
		sql := "CREATE USER IF NOT EXISTS " + sqlString(ro) + "@'%' IDENTIFIED BY " + sqlString(env["MYSQL_PASSWORD"]) + ";\n" +
			"GRANT SELECT ON " + sqlIdent(db) + ".* TO " + sqlString(ro) + "@'%';\n"
		if _, err := exec(ctx, root(sql)); err != nil {
			return nil, err
		}
	}
	// The panel resends the list every few minutes: an unchanged one touches nothing, as the
	// load would otherwise rebuild the runtime's servers each time.
	have, err := proxysqlReadHosts(ctx, env, exec)
	if err != nil {
		return nil, err
	}
	if sameHosts(have, hosts) {
		return &agentpb.DatabaseControlResult{Ready: true}, nil
	}
	var b strings.Builder
	b.WriteString("BEGIN;\n")
	fmt.Fprintf(&b, "DELETE FROM mysql_servers WHERE hostgroup_id = %d;\n", proxysqlReadHostgroup)
	for _, h := range hosts {
		fmt.Fprintf(&b, "INSERT INTO mysql_servers (hostgroup_id, hostname, port, weight, max_connections) VALUES (%d, %s, 3306, 1000, 1000);\n", proxysqlReadHostgroup, sqlString(h))
	}
	b.WriteString("COMMIT;\n")
	if _, err := exec(ctx, proxysqlEdit(env, "", b.String())); err != nil {
		return nil, err
	}
	// The hostgroup holds exactly the listed members at runtime.
	got, err := proxysqlReadHosts(ctx, env, exec)
	if err != nil {
		return nil, err
	}
	if !sameHosts(got, hosts) {
		return nil, fmt.Errorf("ProxySQL's read hostgroup holds %d servers, want %d", len(normHosts(got)), len(normHosts(hosts)))
	}
	return &agentpb.DatabaseControlResult{Ready: true}, nil
}

// proxysqlReadHosts lists the servers in service in the runtime's read hostgroup. One left paused
// (OFFLINE_SOFT) does not count, so the list is loaded again and brings it back.
func proxysqlReadHosts(ctx context.Context, env map[string]string, exec execFn) ([]string, error) {
	out, err := exec(ctx, proxysqlAdmin(env, "SELECT hostname FROM runtime_mysql_servers WHERE hostgroup_id = "+strconv.Itoa(proxysqlReadHostgroup)+" AND status IN ('ONLINE', 'SHUNNED');\n"))
	if err != nil {
		return nil, err
	}
	var hosts []string
	for l := range strings.SplitSeq(string(out), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			hosts = append(hosts, l)
		}
	}
	return hosts, nil
}

func normHosts(l []string) []string { return slices.Compact(slices.Sorted(slices.Values(l))) }

// sameHosts reports whether a and b name the same servers, whatever their order.
func sameHosts(a, b []string) bool { return slices.Equal(normHosts(a), normHosts(b)) }
