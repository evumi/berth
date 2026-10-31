// Package dbcontrol runs the fixed replication operations the panel drives a clustered
// database with (DatabaseControl): reading a member's role, fencing, promoting and repointing
// members, and pausing or repointing the proxies in front of them.
//
// Every operation is a fixed client argv executed in the member's container, like dbbrowse. The
// panel sends no SQL, shell or credential: hosts are member aliases checked against aliasRe, a
// MySQL position is a GTID set checked against gtidRe, and credentials are the container's own
// variables, passed to the client through its environment or stdin, never argv.
package dbcontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agent/dbbrowse"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
)

// aliasRe matches a member alias (databases.MemberAlias): slug "--m" ordinal.
var aliasRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?--m[0-9]{1,2}$`)

// gtidRe matches the characters of a GTID set (uuid:interval[:interval],...); validate bounds
// its length.
var gtidRe = regexp.MustCompile(`^[0-9a-fA-F:,\- \n]*$`)

// identRe bounds the user names written into a Postgres conninfo.
var identRe = regexp.MustCompile(`^[A-Za-z0-9_]{1,63}$`)

// pgbouncerPrimaryFile must match databases.PgBouncerPrimaryFile (the proxy script includes it).
const pgbouncerPrimaryFile = "/etc/pgbouncer/berth-primary.ini"

const maxOutput = 64 << 10

type Runner struct {
	Docker *client.Client
	active sync.Map // container id → an operation is running
}

// step is one client invocation.
type step struct {
	argv    []string
	env     []string
	stdin   string
	timeout time.Duration
	// tolerate reports whether a failed run is the state the step wants anyway (e.g. RESUME
	// on a proxy that is not paused); stderr never leaves the agent.
	tolerate func(stderr string) bool
	// check rejects a successful run's output (a wait that timed out).
	check func(out []byte) error
}

// op is a planned operation: steps run in order, parse reads the last one's output.
type op struct {
	steps []step
	parse func(out []byte) (*agentpb.DatabaseControlResult, error)
	// poll repeats the last step until parse reports done (draining a ProxySQL server).
	poll func(out []byte) bool
	// pollFor bounds poll.
	pollFor time.Duration
}

func (r *Runner) Control(ctx context.Context, q *agentpb.DatabaseControl) (*agentpb.DatabaseControlResult, error) {
	if err := validate(q); err != nil {
		return nil, err
	}
	// One operation per container: two switchovers must not interleave their steps.
	if _, busy := r.active.LoadOrStore(q.GetContainerId(), true); busy {
		return nil, errors.New("another database operation is running in this container")
	}
	defer r.active.Delete(q.GetContainerId())
	_, env, err := dbbrowse.Scoped(ctx, r.Docker, q.GetContainerId(), dbbrowse.Scope{Instance: q.GetInstanceId(), Org: q.GetOrgId(), Service: q.GetServiceId(), Env: q.GetEnvironmentId()})
	if err != nil {
		return nil, err
	}
	if q.GetOp() == "external_tls_config" {
		return &agentpb.DatabaseControlResult{Position: env["BERTH_EXTERNAL_TLS_FINGERPRINT"]}, nil
	}
	p, err := plan(q, env)
	if err != nil {
		return nil, err
	}
	var out []byte
	for i, s := range p.steps {
		last := i == len(p.steps)-1
		deadline := time.Now().Add(p.pollFor)
		for {
			if out, err = r.exec(ctx, q.GetContainerId(), s); err == nil && s.check != nil {
				err = s.check(out)
			}
			if err != nil {
				return nil, fmt.Errorf("%s %s: %w", q.GetKind(), q.GetOp(), err)
			}
			if !last || p.poll == nil || p.poll(out) {
				break
			}
			if time.Now().After(deadline) {
				return nil, fmt.Errorf("%s %s: timed out after %s", q.GetKind(), q.GetOp(), p.pollFor)
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
	if p.parse == nil {
		return &agentpb.DatabaseControlResult{}, nil
	}
	res, err := p.parse(out)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", q.GetKind(), q.GetOp(), err)
	}
	return res, nil
}

func validate(q *agentpb.DatabaseControl) error {
	if t := q.GetTarget(); t != "" && !aliasRe.MatchString(t) {
		return errors.New("invalid target member")
	}
	if len(q.GetMembers()) > 16 {
		return errors.New("too many members")
	}
	for _, m := range q.GetMembers() {
		if !aliasRe.MatchString(m) {
			return errors.New("invalid member")
		}
	}
	if len(q.GetPosition()) > 64<<10 || !gtidRe.MatchString(q.GetPosition()) {
		return errors.New("invalid position")
	}
	return nil
}

func needTarget(q *agentpb.DatabaseControl) error {
	if q.GetTarget() == "" {
		return fmt.Errorf("%s needs a target member", q.GetOp())
	}
	return nil
}

func plan(q *agentpb.DatabaseControl, env map[string]string) (*op, error) {
	switch q.GetKind() {
	case "postgres":
		if strings.HasPrefix(q.GetOp(), "proxy_") {
			return planPgBouncer(q, env)
		}
		return planPostgres(q, env)
	case "mysql":
		if strings.HasPrefix(q.GetOp(), "proxy_") {
			return planProxySQL(q, env)
		}
		return planMySQL(q, env)
	case "redis":
		return planRedis(q, env)
	case "mongodb":
		return planMongo(q)
	}
	return nil, errors.New("unsupported database engine")
}

func unsupported(q *agentpb.DatabaseControl) error {
	return fmt.Errorf("%s does not support %s", q.GetKind(), q.GetOp())
}

// ---------- Postgres ----------

func psql(env map[string]string, sql string, timeout time.Duration, vars ...string) step {
	argv := []string{"psql", "-X", "-h", "127.0.0.1", "-p", "5432", "--no-password", "-qtA", "--set=ON_ERROR_STOP=1"}
	for _, v := range vars {
		argv = append(argv, "-v", v)
	}
	argv = append(argv, "-f", "-")
	return step{argv: argv, stdin: sql, timeout: timeout,
		env: []string{"PGUSER=" + env["POSTGRES_USER"], "PGDATABASE=" + env["POSTGRES_DB"], "PGPASSWORD=" + env["POSTGRES_PASSWORD"], "PGCONNECT_TIMEOUT=3"}}
}

const pgStatusSQL = `SELECT pg_is_in_recovery()::int,
	COALESCE((SELECT status FROM pg_stat_wal_receiver LIMIT 1), ''),
	COALESCE(pg_wal_lsn_diff(pg_last_wal_receive_lsn(), pg_last_wal_replay_lsn()), 0)::bigint,
	CASE WHEN pg_is_in_recovery() THEN COALESCE(pg_last_wal_replay_lsn()::text, '') ELSE pg_current_wal_lsn()::text END;
`

func planPostgres(q *agentpb.DatabaseControl, env map[string]string) (*op, error) {
	switch q.GetOp() {
	case "status":
		s := psql(env, pgStatusSQL, 10*time.Second)
		s.argv[3] = "/var/run/postgresql"
		return &op{steps: []step{s}, parse: parsePgStatus}, nil
	case "unfence":
		clear := step{argv: []string{"sed", "-i", "/ # berth-fence$/d", env["PGDATA"] + "/pg_hba.conf"}, timeout: 5 * time.Second}
		// Official images default PGDATA when it is omitted from the control environment.
		if env["PGDATA"] == "" {
			clear.argv[3] = "/var/lib/postgresql/data/pg_hba.conf"
		}
		reload := psql(env, "SELECT pg_reload_conf();\n", 10*time.Second)
		reload.argv[3] = "/var/run/postgresql"
		signal := step{argv: []string{"sh", "-c", `set -eu
kill -HUP "$(head -n 1 "${PGDATA:-/var/lib/postgresql/data}/postmaster.pid")"
sleep 1`}, timeout: 5 * time.Second}
		return &op{steps: []step{clear, signal, reload}}, nil
	case "fence":
		// Reject new TCP clients and terminate existing ones before reading the final LSN.
		// Replication connections remain allowed; the local socket is for this control session.
		fence := psql(env, `\! sed -i '1i host all all all reject # berth-fence\nlocal all all reject # berth-fence' "$PGDATA/pg_hba.conf"
\if :SHELL_ERROR
SELECT 1/0;
\endif
DO $fence$
DECLARE loaded timestamptz := pg_conf_load_time(); attempts int := 0;
BEGIN
  PERFORM pg_reload_conf();
  WHILE pg_conf_load_time() <= loaded LOOP
    PERFORM pg_sleep(0.05);
    attempts := attempts + 1;
    IF attempts >= 100 THEN RAISE EXCEPTION 'configuration reload timed out'; END IF;
  END LOOP;
  IF EXISTS (SELECT 1 FROM pg_hba_file_rules WHERE error IS NOT NULL) THEN
    RAISE EXCEPTION 'invalid client authentication rules';
  END IF;
  IF EXISTS (SELECT 1 FROM pg_stat_activity WHERE backend_type = 'client backend' AND pid <> pg_backend_pid() AND NOT pg_terminate_backend(pid, 5000)) THEN
    RAISE EXCEPTION 'client termination failed';
  END IF;
END $fence$;
CHECKPOINT;
`+pgStatusSQL, 60*time.Second)
		fence.argv[3] = "/var/run/postgresql"
		return &op{steps: []step{fence}, parse: lastLine(parsePgStatus)}, nil
	case "promote":
		sql := "SELECT CASE WHEN pg_is_in_recovery() THEN pg_promote(true, 60) ELSE true END;\n" + pgStatusSQL
		return &op{steps: []step{psql(env, sql, 75*time.Second)}, parse: lastLine(parsePgStatus)}, nil
	case "follow":
		if err := needTarget(q); err != nil {
			return nil, err
		}
		user := env["POSTGRES_USER"]
		member := env["BERTH_MEMBER"]
		if !identRe.MatchString(user) || !identRe.MatchString(member) {
			return nil, errors.New("database user cannot be used for replication")
		}
		conninfo := "conninfo=host=" + q.GetTarget() + " port=5432 user=" + user + " application_name=m" + member
		sql := "ALTER SYSTEM SET primary_conninfo = :'conninfo';\nSELECT pg_reload_conf();\n"
		return &op{steps: []step{psql(env, sql, 15*time.Second, conninfo)}}, nil
	}
	return nil, unsupported(q)
}

func parsePgStatus(out []byte) (*agentpb.DatabaseControlResult, error) {
	f := strings.Split(strings.TrimSpace(string(out)), "|")
	if len(f) != 4 {
		return nil, errors.New("unexpected status output")
	}
	lag, _ := strconv.ParseInt(f[2], 10, 64)
	if f[0] == "1" {
		return &agentpb.DatabaseControlResult{Role: "replica", Ready: f[1] == "streaming", Lag: lag, Position: f[3]}, nil
	}
	return &agentpb.DatabaseControlResult{Role: "primary", Ready: true, Position: f[3]}, nil
}

// lastLine parses the last output line (earlier statements print their own rows).
func lastLine(parse func([]byte) (*agentpb.DatabaseControlResult, error)) func([]byte) (*agentpb.DatabaseControlResult, error) {
	return func(out []byte) (*agentpb.DatabaseControlResult, error) {
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		return parse([]byte(lines[len(lines)-1]))
	}
}

// PgBouncer: PAUSE waits for running transactions to end and holds new ones; the primary is
// repointed while paused, then RESUME releases the held queries to it.
func pgbouncerAdmin(env map[string]string, cmd string, timeout time.Duration, tolerate func(string) bool) step {
	return step{argv: []string{"psql", "-X", "-h", "127.0.0.1", "-p", "5432", "--no-password", "-d", "pgbouncer", "-tA", "-c", cmd},
		env: []string{"PGUSER=" + env["POSTGRES_USER"], "PGPASSWORD=" + env["POSTGRES_PASSWORD"], "PGCONNECT_TIMEOUT=3"}, timeout: timeout, tolerate: tolerate}
}

func planPgBouncer(q *agentpb.DatabaseControl, env map[string]string) (*op, error) {
	switch q.GetOp() {
	case "proxy_pause":
		return &op{steps: []step{pgbouncerAdmin(env, "PAUSE", 40*time.Second, contains("already suspended/paused"))}}, nil
	case "proxy_resume":
		return &op{steps: []step{pgbouncerAdmin(env, "RESUME", 10*time.Second, contains("not paused/suspended"))}}, nil
	case "proxy_primary":
		if err := needTarget(q); err != nil {
			return nil, err
		}
		write := step{argv: []string{"dd", "of=" + pgbouncerPrimaryFile, "status=none"}, stdin: "* = host=" + q.GetTarget() + " port=5432\n", timeout: 5 * time.Second}
		return &op{steps: []step{write, pgbouncerAdmin(env, "RELOAD", 10*time.Second, nil)}}, nil
	}
	return nil, unsupported(q)
}

func contains(s string) func(string) bool {
	return func(stderr string) bool { return strings.Contains(stderr, s) }
}

// ---------- MySQL ----------

func mysql(env map[string]string, port, user, password, sql string, timeout time.Duration) step {
	return step{argv: []string{"mysql", "--protocol=TCP", "-h", "127.0.0.1", "-P", port, "-u" + user, "--connect-timeout=3", "--batch", "--skip-column-names", "--raw"},
		env: []string{"MYSQL_PWD=" + password}, stdin: sql, timeout: timeout}
}

func mysqlRoot(env map[string]string, sql string, timeout time.Duration) step {
	return mysql(env, "3306", "root", env["MYSQL_ROOT_PASSWORD"], sql, timeout)
}

const mysqlStatusSQL = `SELECT @@global.read_only,
	IFNULL((SELECT SERVICE_STATE FROM performance_schema.replication_connection_status LIMIT 1), ''),
	IFNULL((SELECT SERVICE_STATE FROM performance_schema.replication_applier_status LIMIT 1), ''),
	IFNULL((SELECT TIMESTAMPDIFF(SECOND, LAST_APPLIED_TRANSACTION_ORIGINAL_COMMIT_TIMESTAMP, NOW()) FROM performance_schema.replication_applier_status_by_worker WHERE LAST_APPLIED_TRANSACTION <> '' ORDER BY LAST_APPLIED_TRANSACTION_END_APPLY_TIMESTAMP DESC LIMIT 1), 0),
	REPLACE(@@global.gtid_executed, '\n', '');
`

// sqlString quotes s as a MySQL string literal.
func sqlString(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`, "\x00", `\0`, "\n", `\n`, "\r", `\r`).Replace(s) + "'"
}

func planMySQL(q *agentpb.DatabaseControl, env map[string]string) (*op, error) {
	switch q.GetOp() {
	case "status":
		return &op{steps: []step{mysqlRoot(env, mysqlStatusSQL, 10*time.Second)}, parse: parseMySQLStatus}, nil
	case "fence":
		// After ProxySQL drained the member: no client can write any more, and the returned
		// GTID set is everything the new primary must apply before it takes writes.
		sql := "SET PERSIST super_read_only = ON;\nSET PERSIST read_only = ON;\n" + mysqlStatusSQL
		return &op{steps: []step{mysqlRoot(env, sql, 30*time.Second)}, parse: parseMySQLStatus}, nil
	case "promote":
		var steps []step
		if p := strings.TrimSpace(q.GetPosition()); p != "" {
			// Everything the fenced primary committed must be applied here first.
			wait := mysqlRoot(env, "SELECT WAIT_FOR_EXECUTED_GTID_SET("+sqlString(p)+", 60);\n", 70*time.Second)
			wait.check = func(out []byte) error {
				if strings.TrimSpace(string(out)) != "0" {
					return errors.New("the replica did not catch up with the old primary within 60 s")
				}
				return nil
			}
			steps = append(steps, wait)
		}
		sql := "STOP REPLICA;\nRESET REPLICA ALL;\nSET PERSIST super_read_only = OFF;\nSET PERSIST read_only = OFF;\n" + mysqlStatusSQL
		return &op{steps: append(steps, mysqlRoot(env, sql, 30*time.Second)), parse: parseMySQLStatus}, nil
	case "follow":
		if err := needTarget(q); err != nil {
			return nil, err
		}
		sql := "SET PERSIST read_only = ON;\nSET PERSIST super_read_only = ON;\nSTOP REPLICA;\n" +
			"CHANGE REPLICATION SOURCE TO SOURCE_HOST=" + sqlString(q.GetTarget()) + ", SOURCE_PORT=3306, SOURCE_USER='root', SOURCE_PASSWORD=" +
			sqlString(env["MYSQL_ROOT_PASSWORD"]) + ", SOURCE_AUTO_POSITION=1, GET_SOURCE_PUBLIC_KEY=1, SOURCE_CONNECT_RETRY=2;\nSTART REPLICA;\n"
		return &op{steps: []step{mysqlRoot(env, sql, 30*time.Second)}}, nil
	case "clone":
		// Replaces the member's data with the primary's; the server then restarts (the member
		// script supervises it), which ends this client with an error. The panel waits for the
		// member to come back and sends follow.
		if err := needTarget(q); err != nil {
			return nil, err
		}
		donor := q.GetTarget() + ":3306"
		sql := "SET GLOBAL clone_valid_donor_list = " + sqlString(donor) + ";\nCLONE INSTANCE FROM 'root'@" + sqlString(q.GetTarget()) + ":3306 IDENTIFIED BY " + sqlString(env["MYSQL_ROOT_PASSWORD"]) + ";\n"
		s := mysqlRoot(env, sql, 2*time.Hour)
		s.tolerate = func(stderr string) bool {
			return strings.Contains(stderr, "Lost connection") || strings.Contains(stderr, "server has gone away") || strings.Contains(stderr, "3707")
		}
		return &op{steps: []step{s}}, nil
	}
	return nil, unsupported(q)
}

func parseMySQLStatus(out []byte) (*agentpb.DatabaseControlResult, error) {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	f := strings.Split(lines[len(lines)-1], "\t")
	if len(f) != 5 {
		return nil, errors.New("unexpected status output")
	}
	if f[0] == "0" {
		return &agentpb.DatabaseControlResult{Role: "primary", Ready: true, Position: f[4]}, nil
	}
	lag, _ := strconv.ParseInt(f[3], 10, 64)
	return &agentpb.DatabaseControlResult{Role: "replica", Ready: f[1] == "ON" && f[2] == "ON", Lag: lag, Position: f[4]}, nil
}

// ProxySQL: proxy_pause takes the old primary out of rotation (OFFLINE_SOFT: running
// transactions finish, nothing new starts on it) and waits until it has no connection in use;
// with the writer hostgroup then empty, new writes wait in ProxySQL. proxy_resume puts the
// member back online, where the monitor files it under readers or writers by read_only.
func proxysqlAdmin(env map[string]string, sql string) step {
	return mysql(env, "6032", "berth", env["MYSQL_ROOT_PASSWORD"], sql, 10*time.Second)
}

func planProxySQL(q *agentpb.DatabaseControl, env map[string]string) (*op, error) {
	if err := needTarget(q); err != nil {
		return nil, err
	}
	host := sqlString(q.GetTarget())
	switch q.GetOp() {
	case "proxy_pause":
		set := proxysqlAdmin(env, "UPDATE mysql_servers SET status='OFFLINE_SOFT' WHERE hostname="+host+";\nLOAD MYSQL SERVERS TO RUNTIME;\n")
		used := proxysqlAdmin(env, "SELECT IFNULL(SUM(ConnUsed), 0) FROM stats_mysql_connection_pool WHERE srv_host="+host+";\n")
		return &op{steps: []step{set, used}, poll: func(out []byte) bool { return strings.TrimSpace(string(out)) == "0" }, pollFor: 30 * time.Second}, nil
	case "proxy_resume":
		return &op{steps: []step{proxysqlAdmin(env, "UPDATE mysql_servers SET status='ONLINE' WHERE hostname="+host+";\nLOAD MYSQL SERVERS TO RUNTIME;\n")}}, nil
	}
	return nil, unsupported(q)
}

// ---------- Redis ----------

func redisCLI(env map[string]string, timeout time.Duration, args ...string) step {
	return step{argv: append([]string{"redis-cli", "-h", "127.0.0.1", "-p", "6379", "--no-auth-warning"}, args...),
		env: []string{"REDISCLI_AUTH=" + env["REDIS_PASSWORD"]}, timeout: timeout}
}

// haproxyConfig must match the cfg path of databases.haproxyRedisTemplate.
const haproxyConfig = "/tmp/haproxy.cfg"

func planRedis(q *agentpb.DatabaseControl, env map[string]string) (*op, error) {
	if q.GetOp() == "proxy_config" {
		// On the HAProxy proxy: the configuration's first line names its version, so the panel
		// can replace a proxy started with an older one.
		return &op{steps: []step{{argv: []string{"sed", "-n", "1p", haproxyConfig}, timeout: 5 * time.Second}},
			parse: func(out []byte) (*agentpb.DatabaseControlResult, error) {
				return &agentpb.DatabaseControlResult{Position: strings.TrimSpace(string(out))}, nil
			}}, nil
	}
	status := redisCLI(env, 10*time.Second, "INFO", "replication")
	switch q.GetOp() {
	case "status", "fence":
		return &op{steps: []step{status}, parse: parseRedisInfo}, nil
	case "handover":
		// On the primary: FAILOVER pauses writes (clients wait), lets target catch up, makes it
		// the primary and this member its replica, or aborts after the timeout. It returns at
		// once; the panel follows with status.
		if err := needTarget(q); err != nil {
			return nil, err
		}
		return &op{steps: []step{redisCLI(env, 10*time.Second, "FAILOVER", "TO", q.GetTarget(), "6379", "TIMEOUT", "15000")}}, nil
	case "promote":
		return &op{steps: []step{redisCLI(env, 10*time.Second, "REPLICAOF", "NO", "ONE"), status}, parse: parseRedisInfo}, nil
	case "follow":
		if err := needTarget(q); err != nil {
			return nil, err
		}
		return &op{steps: []step{redisCLI(env, 10*time.Second, "REPLICAOF", q.GetTarget(), "6379")}}, nil
	}
	return nil, unsupported(q)
}

func parseRedisInfo(out []byte) (*agentpb.DatabaseControlResult, error) {
	info := map[string]string{}
	for _, l := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), ":"); ok {
			info[k] = v
		}
	}
	switch info["role"] {
	case "master":
		return &agentpb.DatabaseControlResult{Role: "primary", Ready: true, Position: info["master_repl_offset"]}, nil
	case "slave":
		return &agentpb.DatabaseControlResult{Role: "replica", Ready: info["master_link_status"] == "up", Position: info["slave_repl_offset"]}, nil
	}
	return nil, errors.New("unexpected status output")
}

// ---------- MongoDB ----------

// The scripts authenticate like dbbrowse (the container's own root credentials, read by
// mongosh from its environment) and connect directly to the local member.
const mongoConnect = `const c=new Mongo("mongodb://127.0.0.1:27017/?directConnection=true&serverSelectionTimeoutMS=3000&connectTimeoutMS=3000");const a=c.getDB("admin");a.auth(process.env.MONGO_INITDB_ROOT_USERNAME,process.env.MONGO_INITDB_ROOT_PASSWORD);`

const mongoStatus = `function status(){const s=a.runCommand({replSetGetStatus:1});if(!s.ok)return{role:"uninitialized"};const me=s.members.find(m=>m.self);const pr=s.members.find(m=>m.state===1);let lag=0;if(pr&&me&&me.state!==1)lag=Math.max(0,Math.round((pr.optimeDate-me.optimeDate)/1000));return{role:me.state===1?"primary":"replica",ready:me.state===1||me.state===2,lag:lag,position:String(me.optime.ts)};}`

const mongoWaitPrimary = `function waitPrimary(){for(let i=0;i<150;i++){if(a.runCommand({hello:1}).isWritablePrimary)return;sleep(200);}throw new Error("not primary");}`

// mongoSync initiates the set on the member if needed (with itself, BERTH_TARGET) and then
// changes the membership to BERTH_MEMBERS one member per reconfig, which is all MongoDB
// allows. New members join as non-voting until they caught up (MongoDB 4.4+ newlyAdded).
const mongoSync = mongoConnect + mongoStatus + mongoWaitPrimary + `
const want=process.env.BERTH_MEMBERS.split(",").filter(Boolean);
const ord=h=>parseInt(h.split("--m")[1],10);
let s=a.runCommand({replSetGetStatus:1});
if(!s.ok){if(s.code!==94)throw new Error("status "+s.codeName);const me=process.env.BERTH_TARGET;const r=a.runCommand({replSetInitiate:{_id:"rs0",members:[{_id:ord(me),host:me+":27017"}]}});if(!r.ok)throw new Error("initiate "+r.codeName);}
waitPrimary();
for(let i=0;i<32;i++){const cfg=a.runCommand({replSetGetConfig:1}).config;const have=cfg.members.map(m=>m.host.replace(/:27017$/,""));const add=want.find(h=>!have.includes(h));const del=have.find(h=>!want.includes(h));if(!add&&!del)break;
if(add)cfg.members.push({_id:ord(add),host:add+":27017"});else cfg.members=cfg.members.filter(m=>m.host!==del+":27017");
cfg.version++;const r=a.runCommand({replSetReconfig:cfg,maxTimeMS:60000});if(!r.ok)throw new Error("reconfig "+r.codeName);}
print(JSON.stringify(status()));`

const mongoPromote = mongoConnect + mongoStatus + mongoWaitPrimary + `
if(!a.runCommand({hello:1}).isWritablePrimary){const r=a.runCommand({replSetStepUp:1});if(!r.ok)throw new Error("step up "+r.codeName);}
waitPrimary();print(JSON.stringify(status()));`

func mongosh(script string, env []string, timeout time.Duration) step {
	return step{argv: []string{"mongosh", "--quiet", "--nodb", "--eval", script}, env: env, timeout: timeout}
}

func planMongo(q *agentpb.DatabaseControl) (*op, error) {
	switch q.GetOp() {
	case "status":
		return &op{steps: []step{mongosh(mongoConnect+mongoStatus+`print(JSON.stringify(status()));`, nil, 10*time.Second)}, parse: parseJSON}, nil
	case "rs_sync":
		if err := needTarget(q); err != nil {
			return nil, err
		}
		if len(q.GetMembers()) == 0 {
			return nil, errors.New("rs_sync needs the members")
		}
		env := []string{"BERTH_TARGET=" + q.GetTarget(), "BERTH_MEMBERS=" + strings.Join(q.GetMembers(), ",")}
		return &op{steps: []step{mongosh(mongoSync, env, 5*time.Minute)}, parse: parseJSON}, nil
	case "promote":
		return &op{steps: []step{mongosh(mongoPromote, nil, 60*time.Second)}, parse: parseJSON}, nil
	}
	return nil, unsupported(q)
}

func parseJSON(out []byte) (*agentpb.DatabaseControlResult, error) {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	var v struct {
		Role     string `json:"role"`
		Ready    bool   `json:"ready"`
		Lag      int64  `json:"lag"`
		Position string `json:"position"`
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &v); err != nil || v.Role == "" {
		return nil, errors.New("unexpected status output")
	}
	return &agentpb.DatabaseControlResult{Role: v.Role, Ready: v.Ready, Lag: v.Lag, Position: v.Position}, nil
}

// ---------- exec ----------

type limitedBuffer struct{ bytes.Buffer }

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > maxOutput {
		return 0, errors.New("output too large")
	}
	return b.Buffer.Write(p)
}

// exec runs s in the container. The in-container timeout bounds the client even if the agent
// goes away (Docker does not end exec processes on disconnect).
func (r *Runner) exec(ctx context.Context, id string, s step) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout+5*time.Second)
	defer cancel()
	argv := append([]string{"timeout", "-s", "KILL", strconv.Itoa(int(s.timeout.Seconds()))}, s.argv...)
	ex, err := r.Docker.ExecCreate(ctx, id, client.ExecCreateOptions{Cmd: argv, Env: s.env, AttachStdin: s.stdin != "", AttachStdout: true, AttachStderr: true})
	if err != nil {
		return nil, errors.New("database client unavailable")
	}
	att, err := r.Docker.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
	if err != nil {
		return nil, errors.New("database client unavailable")
	}
	defer att.Close()
	stop := context.AfterFunc(ctx, func() { att.Close() })
	defer stop()
	if s.stdin != "" {
		if _, err := io.WriteString(att.Conn, s.stdin); err != nil {
			return nil, errors.New("database client unavailable")
		}
		_ = att.CloseWrite()
	}
	var out, stderr limitedBuffer
	if _, err = stdcopy.StdCopy(&out, &stderr, att.Reader); err != nil {
		if ctx.Err() != nil {
			return nil, errors.New("timed out")
		}
		return nil, errors.New("output interrupted or too large")
	}
	state, err := r.Docker.ExecInspect(ctx, ex.ID, client.ExecInspectOptions{})
	if err != nil {
		return nil, errors.New("database client unavailable")
	}
	if state.ExitCode != 0 {
		if s.tolerate != nil && s.tolerate(stderr.String()) {
			return out.Bytes(), nil
		}
		// stderr stays here: client errors can quote the statement, and some carry a password.
		if state.ExitCode == 137 {
			return nil, errors.New("timed out")
		}
		return nil, fmt.Errorf("client exited with status %d", state.ExitCode)
	}
	return out.Bytes(), nil
}
