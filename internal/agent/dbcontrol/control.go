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
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agent/dbbrowse"
	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/valkey"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// aliasRe matches a member alias (databases.MemberAlias): slug "--m" ordinal.
var aliasRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?--m[0-9]{1,2}$`)

// jwtRe matches a compact JWT (libSQL probe token).
var jwtRe = regexp.MustCompile(`^[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$`)

// gtidRe matches the characters of a GTID set (uuid:interval[:interval],...); validate bounds
// its length.
var gtidRe = regexp.MustCompile(`^[0-9a-fA-F:,\- \n]*$`)

// identRe bounds the member ordinal written into a Postgres conninfo and the database names of
// the application databases this agent creates (appDBName is stricter still).
var identRe = regexp.MustCompile(`^[A-Za-z0-9_]{1,63}$`)

// pgNameRe is a Postgres database name the proxy read entries (proxy_read) are made for: what a
// user creates by hand may hold "-" and ".", like POSTGRES_DB, which the panel does not restrict.
// Space, quotes, "=", ";", "#", "," and backslash stay out: they end a name or a value in
// PgBouncer's ini or in a connection string.
var pgNameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,63}$`)

// pgUserRe is a POSTGRES_USER as the panel accepts it (databases.ValidateCredentialVariable:
// letters, digits, "_", "." and "-", no length limit, which this bounds).
var pgUserRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,255}$`)

// connValue writes v as a connection-string value: a plain word as it is, anything else in single
// quotes with libpq's backslash escapes. pgNameRe and pgUserRe only let plain words through; this
// keeps a later widening of them from writing an unquoted value into a connection string.
func connValue(v string) string {
	if plainRe.MatchString(v) {
		return v
	}
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(v) + "'"
}

var plainRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// appDBName matches exactly what the panel's identifierFor (internal/panel/databases) ever
// generates for provision_app_db/deprovision_app_db's Target: the only name this agent ever
// treats as a Postgres database or role identifier. The agent never imports or trusts the
// panel's own check; this is its own, independent copy of the same pattern.
var appDBName = regexp.MustCompile(`^t_[a-z0-9_]{1,46}_[a-z0-9]{6}$`)

// appDBPassword matches the alphabet databases.Password (internal/panel/databases) generates:
// upper/lower/digit only, so it is always a safe psql -v string substitution body.
var appDBPassword = regexp.MustCompile(`^[A-Za-z0-9]{8,128}$`)

// pgbouncerPrimaryFile must match databases.PgBouncerPrimaryFile (the proxy script includes it).
const pgbouncerPrimaryFile = "/etc/pgbouncer/berth-primary.ini"

// pgbouncerConfigFile must match the config databases.pgbouncerTemplate writes.
const pgbouncerConfigFile = "/etc/pgbouncer/pgbouncer.ini"

// proxysqlConfigFile must match the config databases.proxysqlScript writes.
const proxysqlConfigFile = "/etc/proxysql.cnf"

const maxOutput = 64 << 10

// maxRotatePayload bounds external_tls_rotate's Position (a JSON-encoded file list; see
// rotateFiles): comfortably above any real certificate bundle (a handful of KiB) but well short
// of letting a request exhaust memory.
const maxRotatePayload = 512 << 10

type Runner struct {
	Docker *client.Client
	// AgentResolver reports whether a container created now on network would resolve through
	// the agent's DNS (the forwarder runs and serves that bridge); nil: never (proxy_runtime).
	AgentResolver func(ctx context.Context, network string) bool
	// Redact extends a running container's ad hoc redaction set after external_tls_rotate
	// writes a new private key into it (*docker.Runtime implements it). Optional: nil is safe,
	// see docker.Runtime.AddRedact's doc comment.
	Redact Redactor
	// api replaces Docker for command execution in tests.
	api  docker.ExecClient
	lock opLock
}

func (r *Runner) execAPI() docker.ExecClient {
	if r.api != nil {
		return r.api
	}
	return r.Docker
}

// Redactor is the agent runtime capability external_tls_rotate needs (*docker.Runtime).
type Redactor interface {
	AddRedact(instanceID string, values []string)
}

// step is one client invocation.
type step struct {
	argv    []string
	env     []string
	stdin   string
	timeout time.Duration
	// stdoutLimit overrides the default for bounded, larger administrative listings.
	stdoutLimit int
	// tolerate reports whether a failed run is the state the step wants anyway (e.g. RESUME
	// on a proxy that is not paused); stderr never leaves the agent.
	tolerate func(stderr string) bool
	// check rejects a successful run's output (a wait that timed out).
	check func(out []byte) error
	// fileOp marks a read, write or removal of one of the container's own files (no network,
	// stdin the agent closes): it ends by itself, so it runs without the in-container timeout.
	// BusyBox's timeout leaves its watcher process to PID 1, and a PID 1 that does not reap
	// (PgBouncer in proxies started before the reaping script, redis-server in members) keeps
	// it as a zombie, about 70 KiB of gVisor memory each. These are the periodic reads
	// (proxy_config, proxy_read), the read file's rewrite and a member's promoted marker; the
	// agent's context still bounds the wait for them. Clients that wait on a server (psql, redis-cli) keep the
	// timeout: none of them bounds every wait itself (redis-cli -t bounds only the connect).
	fileOp bool
	// resp is the same command sent to a Redis member over its published port (RESP), which
	// the step prefers to an exec: redis-server as PID 1 does not reap either, so every
	// redis-cli under BusyBox timeout left a zombie in the member. The connection's deadline
	// bounds it; the exec remains for a member without a backend binding.
	resp []string
}

// readFirstLine is a configuration's version line (databases.proxyConfigLine).
func readFirstLine(file string) step {
	return step{argv: []string{"sed", "-n", "1p", file}, timeout: 5 * time.Second, fileOp: true}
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
	// One changing operation per container: two switchovers must not interleave their steps. A
	// read takes no part: the database page polls status every 15 s, and a poll that met a
	// running promote used to be refused, or it refused the promote's next step.
	if q.GetOp() == "proxy_route" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, proxyRouteTimeout)
		defer cancel()
	}
	if !readOnlyOp(q.GetOp()) {
		release, err := r.lock.acquire(ctx, q.GetContainerId(), opLockWait)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	ins, env, err := dbbrowse.Scoped(ctx, r.Docker, q.GetContainerId(), dbbrowse.Scope{Instance: q.GetInstanceId(), Org: q.GetOrgId(), Service: q.GetServiceId(), Env: q.GetEnvironmentId()})
	if err != nil {
		return nil, err
	}
	switch q.GetOp() {
	case "proxy_kill", "proxy_pause":
		if postgresSessionHold(q, env) {
			err := holdPostgresSessions(ctx, env, func(ctx context.Context, s step) ([]byte, error) {
				return r.exec(ctx, q.GetContainerId(), s)
			})
			if err != nil {
				return nil, fmt.Errorf("postgres %s: %w", q.GetOp(), err)
			}
			return &agentpb.DatabaseControlResult{Ready: true}, nil
		}
		if q.GetKind() == "postgres" {
			err := holdPostgresTransactions(ctx, q.GetPosition(), env, func(ctx context.Context, s step) ([]byte, error) { return r.exec(ctx, q.GetContainerId(), s) })
			if err != nil {
				return nil, fmt.Errorf("postgres proxy_pause: %w", err)
			}
			return &agentpb.DatabaseControlResult{Ready: true}, nil
		}
	case "proxy_activity":
		if q.GetKind() != "postgres" {
			return nil, unsupported(q)
		}
		res, err := proxyActivity(ctx, env, func(ctx context.Context, s step) ([]byte, error) { return r.exec(ctx, q.GetContainerId(), s) })
		if err != nil {
			return nil, fmt.Errorf("postgres proxy_activity: %w", err)
		}
		return res, nil
	case "proxy_resume":
		if q.GetKind() == "postgres" {
			res, err := r.resumePostgresSessions(ctx, q.GetContainerId(), env)
			if err != nil {
				return nil, fmt.Errorf("postgres proxy_resume: %w", err)
			}
			return res, nil
		}
	case "proxy_runtime":
		return r.proxyRuntime(ctx, ins), nil
	case "proxy_read":
		res, err := proxyRead(ctx, q, env, func(ctx context.Context, s step) ([]byte, error) { return r.exec(ctx, q.GetContainerId(), s) })
		if err != nil {
			return nil, fmt.Errorf("%s proxy_read: %w", q.GetKind(), err)
		}
		return res, nil
	case "proxy_route":
		res, err := proxyRoute(ctx, q, env, func(ctx context.Context, s step) ([]byte, error) { return r.exec(ctx, q.GetContainerId(), s) })
		if err != nil {
			return nil, fmt.Errorf("%s proxy_route: %w", q.GetKind(), err)
		}
		return res, nil
	case "external_tls_config":
		return &agentpb.DatabaseControlResult{Position: r.externalTLSFingerprint(ctx, q.GetContainerId(), q.GetKind(), env)}, nil
	case "external_tls_rotate":
		instance := ""
		if ins.Config != nil {
			instance = ins.Config.Labels[docker.LabelInstance]
		}
		return r.externalTLSRotate(ctx, q, instance, env)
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
			if out, err = r.run(ctx, q.GetContainerId(), ins, env, s); err == nil && s.check != nil {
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

// opLockWait bounds how long an operation waits for the one running in its container. The
// panel's own step timeouts are longer, so a refusal after it names the running operation.
const opLockWait = 30 * time.Second

// readOnlyOp lists the operations that only read: they change nothing a switchover depends on.
func readOnlyOp(op string) bool {
	switch op {
	case "status", "databases", "proxy_config", "proxy_runtime", "proxy_activity", "external_tls_config", "probe":
		return true
	}
	return false
}

// opLock serializes the changing operations of one container. The zero value is ready.
type opLock struct {
	mu   sync.Mutex
	busy map[string]chan struct{}
}

// acquire waits up to max (and for ctx) for the container's running operation, then holds the
// lock until release.
func (l *opLock) acquire(ctx context.Context, id string, max time.Duration) (release func(), err error) {
	timer := time.NewTimer(max)
	defer timer.Stop()
	for {
		l.mu.Lock()
		running, busy := l.busy[id]
		if !busy {
			if l.busy == nil {
				l.busy = map[string]chan struct{}{}
			}
			done := make(chan struct{})
			l.busy[id] = done
			l.mu.Unlock()
			return func() {
				l.mu.Lock()
				delete(l.busy, id)
				l.mu.Unlock()
				close(done)
			}, nil
		}
		l.mu.Unlock()
		select {
		case <-running:
		case <-ctx.Done():
			return nil, errBusy
		case <-timer.C:
			return nil, errBusy
		}
	}
}

var errBusy = errors.New("another database operation is running in this container")

func validate(q *agentpb.DatabaseControl) error {
	if op := q.GetOp(); op == "provision_app_db" || op == "deprovision_app_db" {
		// Target here is not a member alias (an application's dedicated database/role name
		// instead), so this runs before, and instead of, the member/GTID checks below.
		if q.GetKind() != "postgres" {
			return errors.New("app database provisioning is only supported for postgres")
		}
		if !appDBName.MatchString(q.GetTarget()) {
			return errors.New("invalid app database name")
		}
		if op == "provision_app_db" {
			if !appDBPassword.MatchString(q.GetPosition()) {
				return errors.New("invalid app database password")
			}
		} else if q.GetPosition() != "" {
			return errors.New("deprovision_app_db takes no position")
		}
		return nil
	}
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
	if q.GetKind() == "libsql" && q.GetOp() == "probe" {
		// Position carries the panel's short-lived database token (libsqlProbeScript).
		if p := q.GetPosition(); len(p) > 4096 || !jwtRe.MatchString(p) {
			return errors.New("invalid token")
		}
		return nil
	}
	if q.GetOp() == "external_tls_rotate" {
		// Position carries a JSON file list (rotateFiles), not a GTID set; rotateFiles itself
		// re-validates every file's path and size with docker.ValidateFiles.
		if n := len(q.GetPosition()); n == 0 || n > maxRotatePayload {
			return errors.New("invalid file list")
		}
		return nil
	}
	if q.GetKind() == "postgres" && q.GetOp() == "proxy_read" && q.GetPosition() != "" {
		// Position carries the cluster's databases, one name per line (the primary's databases).
		if len(q.GetPosition()) > 64<<10 {
			return errors.New("invalid database list")
		}
		for name := range strings.SplitSeq(q.GetPosition(), "\n") {
			if !pgNameRe.MatchString(name) {
				return errors.New("invalid database list")
			}
		}
		return nil
	}
	if q.GetKind() == "postgres" && q.GetOp() == "proxy_route" && q.GetPosition() == proxyRouteQuick {
		return nil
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
	case "libsql":
		return planLibSQL(q, env)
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
	CASE WHEN pg_last_wal_receive_lsn() IS NOT DISTINCT FROM pg_last_wal_replay_lsn() THEN 0
		ELSE COALESCE(EXTRACT(EPOCH FROM now() - pg_last_xact_replay_timestamp()), 0)::bigint END,
	CASE WHEN pg_is_in_recovery() THEN COALESCE(pg_last_wal_replay_lsn()::text, '') ELSE pg_current_wal_lsn()::text END,
	COALESCE((SELECT sender_host FROM pg_stat_wal_receiver WHERE status = 'streaming' LIMIT 1), '');
`

// pgDatabasesSQL lists the databases a read entry is made for (proxy_read).
const pgDatabasesSQL = "SELECT datname FROM pg_database WHERE datallowconn AND NOT datistemplate ORDER BY 1;\n"

func planPostgres(q *agentpb.DatabaseControl, env map[string]string) (*op, error) {
	switch q.GetOp() {
	case "status":
		s := psql(env, pgStatusSQL, 10*time.Second)
		s.argv[3] = "/var/run/postgresql"
		return &op{steps: []step{s}, parse: parsePgStatus}, nil
	case "databases":
		// Listed on a member, whose PID 1 (postgres) reaps what BusyBox timeout leaves behind,
		// rather than through a proxy, whose PgBouncer PID 1 (older scripts) does not.
		s := psql(env, pgDatabasesSQL, 10*time.Second)
		s.argv[3] = "/var/run/postgresql"
		return &op{steps: []step{s}, parse: parsePgDatabases}, nil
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
		// Replication connections remain allowed. The local socket stays open: it is how this
		// agent reads the member (status, databases) and lifts the fence, and a "local" reject
		// locked it out of all three, a repeated fence included. Only agent execs use the
		// socket; no application reaches it.
		fence := psql(env, `\! sed -i '1i host all all all reject # berth-fence' "$PGDATA/pg_hba.conf"
\if :SHELL_ERROR
SELECT 1/0;
\endif
-- A backend applies a reload between statements, never inside one: the reload and the wait
-- for it are separate statements, checked here rather than in a single DO block.
SELECT pg_conf_load_time() AS berth_before \gset
SELECT pg_reload_conf();
SELECT pg_sleep(0.1);
SELECT pg_conf_load_time() > :'berth_before' AS berth_reloaded \gset
\if :berth_reloaded
\else
SELECT pg_sleep(0.5);
SELECT pg_conf_load_time() > :'berth_before' AS berth_reloaded \gset
\endif
\if :berth_reloaded
\else
SELECT pg_sleep(2);
SELECT pg_conf_load_time() > :'berth_before' AS berth_reloaded \gset
\endif
\if :berth_reloaded
\else
\echo 'configuration reload timed out'
SELECT 1/0;
\endif
-- Other client sessions are listed first and terminated one by one: in a single WHERE the
-- planner may call pg_terminate_backend before the clause that spares this session.
DO $fence$
DECLARE p int;
BEGIN
  IF EXISTS (SELECT 1 FROM pg_hba_file_rules WHERE error IS NOT NULL) THEN
    RAISE EXCEPTION 'invalid client authentication rules';
  END IF;
  FOR p IN SELECT pid FROM pg_stat_activity WHERE backend_type = 'client backend' AND pid <> pg_backend_pid() LOOP
    IF NOT pg_terminate_backend(p, 5000) AND EXISTS (SELECT 1 FROM pg_stat_activity WHERE pid = p) THEN
      RAISE EXCEPTION 'client termination failed';
    END IF;
  END LOOP;
END $fence$;
CHECKPOINT;
`+pgStatusSQL, 60*time.Second)
		fence.argv[3] = "/var/run/postgresql"
		return &op{steps: []step{fence}, parse: lastLine(parsePgStatus)}, nil
	case "promote":
		sql := "SELECT CASE WHEN pg_is_in_recovery() THEN pg_promote(true, 60) ELSE true END;\n" + pgStatusSQL
		return &op{steps: []step{psql(env, sql, 75*time.Second)}, parse: lastLine(parsePgStatus)}, nil
	case "mark_promoted":
		// The member was promoted in place: a restart of this container starts it as the primary
		// (the panel's Postgres member script), without recreating it. The token is the
		// container's own; it travels on stdin, never in argv.
		token := env[core.DBStartTokenEnv]
		if token == "" {
			return nil, errors.New("the container has no start token")
		}
		dir := env["PGDATA"]
		if dir == "" {
			dir = "/var/lib/postgresql/data"
		}
		return &op{steps: []step{{argv: []string{"dd", "of=" + path.Join(dir, core.PostgresPromotedName), "status=none"}, stdin: token + "\n", timeout: 5 * time.Second, fileOp: true}}}, nil
	case "follow":
		if err := needTarget(q); err != nil {
			return nil, err
		}
		user := env["POSTGRES_USER"]
		member := env["BERTH_MEMBER"]
		if !pgUserRe.MatchString(user) || !identRe.MatchString(member) {
			return nil, errors.New("database user cannot be used for replication")
		}
		conninfo := "conninfo=host=" + q.GetTarget() + " port=5432 user=" + connValue(user) + " application_name=m" + member
		sql := "ALTER SYSTEM SET primary_conninfo = :'conninfo';\nSELECT pg_reload_conf();\n"
		return &op{steps: []step{psql(env, sql, 15*time.Second, conninfo)}}, nil
	case "provision_app_db":
		// validate already bound Target to appDBName and Position to appDBPassword: the same
		// name is both the dedicated role and the database it owns, so the application reaches
		// only that one database, never the instance's own admin account or any other
		// application's (templates.Database "existing" bind, databases.LinkExisting). Each
		// statement is its own exec (CREATE ROLE/DATABASE have no IF NOT EXISTS, and
		// CREATE DATABASE cannot run in the same script as a later statement once
		// ON_ERROR_STOP has to tolerate "already exists" on an earlier one); ALTER ROLE always
		// runs after CREATE ROLE, so a retry with a different generated password still ends
		// with the password this call was given, never a stale one from a half-finished retry.
		name := q.GetTarget()
		createRole := psql(env, `CREATE ROLE :"name" WITH LOGIN;`, 10*time.Second, "name="+name)
		createRole.tolerate = contains("already exists")
		// The new password travels through the exec's environment, never argv (rule 1): \getenv
		// (a psql meta-command, not a shell) reads it back into a psql variable to substitute.
		alterRole := psql(env, "\\getenv password APPDB_PASSWORD\nALTER ROLE :\"name\" WITH PASSWORD :'password';\n", 10*time.Second, "name="+name)
		alterRole.env = append(alterRole.env, "APPDB_PASSWORD="+q.GetPosition())
		createDB := psql(env, `CREATE DATABASE :"name" OWNER :"name";`, 15*time.Second, "name="+name)
		createDB.tolerate = contains("already exists")
		// Every database grants CONNECT to PUBLIC, so the role could also enter the instance's
		// main database (the session's own: POSTGRES_DB) and list its tables there. Berth itself
		// connects as POSTGRES_USER, a superuser; login roles someone made by hand had their
		// access through PUBLIC too and get it by name first.
		revoke := psql(env, `REVOKE ALL ON DATABASE :"name" FROM PUBLIC;
SELECT current_database() AS berth_main \gset
SELECT format('GRANT CONNECT ON DATABASE %I TO %I', current_database(), rolname) FROM pg_roles
 WHERE rolcanlogin AND NOT rolsuper AND rolname !~ :'apps' AND has_database_privilege('public', current_database(), 'CONNECT') \gexec
REVOKE CONNECT ON DATABASE :"berth_main" FROM PUBLIC;
`, 10*time.Second, "name="+name, "apps="+appDBName.String())
		return &op{steps: []step{createRole, alterRole, createDB, revoke}}, nil
	case "deprovision_app_db":
		// DROP DATABASE/ROLE IF EXISTS are themselves idempotent, so (unlike provisioning) the
		// last script is one. Terminating the role's own backends first lets the drop proceed even
		// while the application still holds a connection open. DROP ROLE also fails for as long as
		// the role owns anything in another database (a large object it created in the main
		// database or in postgres, where CONNECT is open to everyone), and then its login
		// survives the removal: DROP OWNED runs in each database the role could enter first.
		name := q.GetTarget()
		mainDB := env["POSTGRES_DB"]
		if mainDB == "" {
			mainDB = env["POSTGRES_USER"] // the image's default
		}
		var steps []step
		seen := map[string]bool{}
		for _, db := range []string{mainDB, "postgres", "template1"} {
			if seen[db] {
				continue
			}
			seen[db] = true
			e := maps.Clone(env)
			e["POSTGRES_DB"] = db
			owned := psql(e, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = :'name') AS berth_role \gset
\if :berth_role
DROP OWNED BY :"name";
\endif
`, 20*time.Second, "name="+name)
			owned.tolerate = contains(`database "` + db + `" does not exist`)
			steps = append(steps, owned)
		}
		sql := `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = :'name' AND pid <> pg_backend_pid();
DROP DATABASE IF EXISTS :"name";
DROP ROLE IF EXISTS :"name";
`
		return &op{steps: append(steps, psql(env, sql, 20*time.Second, "name="+name))}, nil
	}
	return nil, unsupported(q)
}

// parsePgDatabases returns the database names, one per line, in Position.
func parsePgDatabases(out []byte) (*agentpb.DatabaseControlResult, error) {
	var names []string
	for l := range strings.SplitSeq(string(out), "\n") {
		if l = strings.TrimSpace(l); pgNameRe.MatchString(l) {
			names = append(names, l)
		}
	}
	if len(names) == 0 {
		return nil, errors.New("no databases listed")
	}
	return &agentpb.DatabaseControlResult{Position: strings.Join(names, "\n")}, nil
}

func parsePgStatus(out []byte) (*agentpb.DatabaseControlResult, error) {
	f := strings.Split(strings.TrimSpace(string(out)), "|")
	// role | receiver status | bytes received but not replayed | replay delay in seconds | position
	// | upstream (a status of an agent before the delay column has four fields, without it).
	var secs int64
	upstream := ""
	if len(f) == 6 {
		upstream, f = f[5], f[:5]
	}
	if len(f) == 5 {
		secs, _ = strconv.ParseInt(f[3], 10, 64)
		f = append(f[:3], f[4])
	}
	if len(f) != 4 {
		return nil, errors.New("unexpected status output")
	}
	lag, _ := strconv.ParseInt(f[2], 10, 64)
	if f[0] == "1" {
		return &agentpb.DatabaseControlResult{Role: "replica", Ready: f[1] == "streaming", Lag: lag, LagSeconds: secs, Position: f[3], Upstream: upstream}, nil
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
	case "proxy_resume":
		return &op{steps: []step{pgbouncerAdmin(env, "RESUME", 10*time.Second, contains("pooler is not paused"))}}, nil
	case "proxy_primary":
		if err := needTarget(q); err != nil {
			return nil, err
		}
		return &op{steps: []step{clearPgPrimaryApplied(), writePgPrimary(q.GetTarget()), pgbouncerAdmin(env, "RELOAD", 10*time.Second, nil)}}, nil
	case "proxy_config":
		// The configuration's first line names its version (databases.pgbouncerTemplate).
		return &op{steps: []step{readFirstLine(pgbouncerConfigFile)},
			parse: func(out []byte) (*agentpb.DatabaseControlResult, error) {
				return &agentpb.DatabaseControlResult{Position: strings.TrimSpace(string(out))}, nil
			}}, nil
	}
	return nil, unsupported(q)
}

// Older agents used KILL, which leaves per-database holds even in transaction
// containers. Clear those before the global hold, regardless of the current mode.
func (r *Runner) resumePostgresSessions(ctx context.Context, containerID string, env map[string]string) (*agentpb.DatabaseControlResult, error) {
	out, err := r.exec(ctx, containerID, pgbouncerCSV(env, "SHOW DATABASES"))
	if err != nil {
		return nil, err
	}
	names, err := pausedPostgresDatabases(out)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		resume := pgbouncerResumeDatabase(env, name)
		if _, err := r.exec(ctx, containerID, resume); err != nil {
			return nil, err
		}
	}
	if _, err := r.exec(ctx, containerID, pgbouncerAdmin(env, "RESUME", 10*time.Second, contains("pooler is not paused"))); err != nil {
		return nil, err
	}
	return &agentpb.DatabaseControlResult{Ready: true}, nil
}

func pgbouncerResumeDatabase(env map[string]string, name string) step {
	resume := pgbouncerAdmin(env, "", 10*time.Second, nil)
	resume.argv = append(resume.argv[:len(resume.argv)-2], "-v", "ON_ERROR_STOP=1")
	resume.env = append(resume.env, "BERTH_DATABASE="+name)
	resume.stdin = "\\getenv database BERTH_DATABASE\nRESUME :\"database\";\n"
	return resume
}

func pausedPostgresDatabases(data []byte) ([]string, error) {
	rows, err := csv.NewReader(bytes.NewReader(data)).ReadAll()
	if err != nil || len(rows) == 0 {
		return nil, errors.New("invalid PgBouncer database listing")
	}
	nameColumn, pausedColumn := -1, -1
	for i, col := range rows[0] {
		switch col {
		case "name":
			nameColumn = i
		case "paused":
			pausedColumn = i
		}
	}
	if nameColumn < 0 || pausedColumn < 0 {
		return nil, errors.New("PgBouncer database listing is missing pool state")
	}
	var names []string
	for _, row := range rows[1:] {
		name := row[nameColumn]
		if row[pausedColumn] != "1" || name == "pgbouncer" {
			continue
		}
		if name == "" || len(name) > 63 || strings.ContainsAny(name, "\x00\r\n") {
			return nil, errors.New("invalid paused PostgreSQL database name")
		}
		names = append(names, name)
	}
	return names, nil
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

// mysqlStatusSQL's fourth column is the lag in seconds: 0 once the replica executed everything it
// received, as the Postgres query reports 0 when replay reached the received LSN, else the age of
// the transaction it applied last, or -1 when GTID_SUBSET = 0 (confirmed behind) and no applied
// transaction timestamp is available yet (fresh restart or first large transaction). That age
// alone read as lag on an idle primary: 30 s without a write and every replica lagged. The
// received set and not LAST_QUEUED_TRANSACTION, which is empty after a restart although the relay
// log may still hold a backlog.
const mysqlStatusSQL = `SELECT @@global.read_only,
	IFNULL((SELECT SERVICE_STATE FROM performance_schema.replication_connection_status LIMIT 1), ''),
	IFNULL((SELECT SERVICE_STATE FROM performance_schema.replication_applier_status LIMIT 1), ''),
	IF(GTID_SUBSET(IFNULL((SELECT RECEIVED_TRANSACTION_SET FROM performance_schema.replication_connection_status LIMIT 1), ''), @@global.gtid_executed), 0,
		IFNULL((SELECT GREATEST(TIMESTAMPDIFF(SECOND, LAST_APPLIED_TRANSACTION_ORIGINAL_COMMIT_TIMESTAMP, NOW()), 0) FROM performance_schema.replication_applier_status_by_worker WHERE LAST_APPLIED_TRANSACTION <> '' ORDER BY LAST_APPLIED_TRANSACTION_END_APPLY_TIMESTAMP DESC LIMIT 1), -1)),
	REPLACE(@@global.gtid_executed, '\n', '');
`

// sqlIdent quotes s as a MySQL identifier.
func sqlIdent(s string) string { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }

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
		// The in-place mark goes first: if this fails half way, a restart then comes up
		// read-only (the panel reopens it) instead of writable beside the new primary.
		sql := "SET PERSIST super_read_only = ON;\nSET PERSIST read_only = ON;\n" + mysqlStatusSQL
		return &op{steps: []step{mysqlClearPromoted(), mysqlRoot(env, sql, 30*time.Second)}, parse: parseMySQLStatus}, nil
	case "unfence":
		// Undoes the SQL half of fence, in promote's order (read_only OFF alone leaves
		// super_read_only on). The panel sends it when a fence failed, before the proxies
		// resume on this member: without it they resumed on a primary that refuses writes.
		// The in-place mark fence removed stays removed: a restart then comes up read-only,
		// as every primary does until the panel makes it writable (member script).
		return &op{steps: []step{mysqlRoot(env, "SET PERSIST super_read_only = OFF;\nSET PERSIST read_only = OFF;\n", 30*time.Second)}}, nil
	case "mark_promoted":
		// The member was promoted in place: a restart of this container starts it writable
		// (the panel's MySQL member script), without recreating it.
		token := env[core.DBStartTokenEnv]
		if token == "" {
			return nil, errors.New("the container has no start token")
		}
		return &op{steps: []step{{argv: []string{"dd", "of=" + core.MySQLPromotedFile, "status=none"}, stdin: token + "\n", timeout: 5 * time.Second, fileOp: true}}}, nil
	case "promote":
		var steps []step
		if strings.TrimSpace(q.GetPosition()) == "" {
			// No fenced primary to name a position (a forced promotion, or a member that is
			// the primary already): what the replica received but its applier has not run yet
			// is part of what it has, and RESET REPLICA ALL below discards the relay logs.
			// Nothing received is an empty set, which needs no wait.
			drain := mysqlRoot(env, "SELECT IF(r = '', 0, WAIT_FOR_EXECUTED_GTID_SET(r, 60)) FROM (SELECT IFNULL((SELECT RECEIVED_TRANSACTION_SET FROM performance_schema.replication_connection_status LIMIT 1), '') AS r) t;\n", 70*time.Second)
			drain.check = func(out []byte) error {
				if strings.TrimSpace(string(out)) != "0" {
					return errors.New("the replica did not apply everything it received within 60 s")
				}
				return nil
			}
			steps = append(steps, drain)
		}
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
		// RESET REPLICA drops the relay logs and their metadata: their default name follows the
		// container's hostname, so a replaced container (same data, new hostname) failed START
		// REPLICA (relay log info not found) on every rolling deployment and was copied again.
		// GTID auto-positioning fetches anything not yet applied again, so nothing is lost.
		sql := "SET PERSIST read_only = ON;\nSET PERSIST super_read_only = ON;\nSTOP REPLICA;\nRESET REPLICA;\n" +
			"CHANGE REPLICATION SOURCE TO SOURCE_HOST=" + sqlString(q.GetTarget()) + ", SOURCE_PORT=3306, SOURCE_USER='root', SOURCE_PASSWORD=" +
			sqlString(env["MYSQL_ROOT_PASSWORD"]) + ", SOURCE_AUTO_POSITION=1, GET_SOURCE_PUBLIC_KEY=1, SOURCE_CONNECT_RETRY=2;\nSTART REPLICA;\n"
		// A member that follows another is no longer the in-place primary (mark_promoted).
		return &op{steps: []step{mysqlClearPromoted(), mysqlRoot(env, sql, 30*time.Second)}}, nil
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
		return &op{steps: []step{mysqlClearPromoted(), s}}, nil
	}
	return nil, unsupported(q)
}

// mysqlClearPromoted removes the in-place promotion mark (mark_promoted).
func mysqlClearPromoted() step {
	return step{argv: []string{"rm", "-f", core.MySQLPromotedFile}, timeout: 5 * time.Second}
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
	lag, err := strconv.ParseInt(f[3], 10, 64)
	ready := f[1] == "ON" && f[2] == "ON"
	if err != nil || lag < 0 {
		// Replica has unapplied received transactions (GTID_SUBSET = 0) with no applied
		// transaction timestamp yet: never report lag=0 or Ready=true.
		ready = false
		lag = -1
	}
	return &agentpb.DatabaseControlResult{Role: "replica", Ready: ready, Lag: lag, Position: f[4]}, nil
}

// ProxySQL: proxy_pause takes the old primary out of rotation (OFFLINE_SOFT: running
// transactions finish, nothing new starts on it) and waits until it has no connection in use;
// with no writer online then, new writes wait in ProxySQL. proxy_resume puts the
// member back online, where the monitor files it under readers or writers by read_only.
func proxysqlAdmin(env map[string]string, sql string) step {
	return mysql(env, "6032", "berth", env["MYSQL_ROOT_PASSWORD"], sql, 10*time.Second)
}

// proxysqlEdit edits the configured servers and loads them. The monitor files the writable member
// in the writer hostgroup at runtime only, so a plain load removes it there: its transactions
// break, and the monitor's next pass puts it back online, even when the edit was to pause it. The
// runtime's writers are therefore loaded with the edit (which applies to them too) and then taken
// out of the configuration again, where a later load would bring back a former primary. except is
// a member the monitor is to file anew, by its read_only. SAVE MYSQL SERVERS FROM RUNTIME is no
// shortcut: it loses the OFFLINE_HARD slots kept for members to come.
func proxysqlEdit(env map[string]string, except, edit string) step {
	const drop = "DELETE FROM mysql_servers WHERE hostgroup_id = 10;\n"
	return proxysqlAdmin(env, drop+
		"INSERT INTO mysql_servers SELECT * FROM runtime_mysql_servers WHERE hostgroup_id = 10 AND status IN ('ONLINE', 'OFFLINE_SOFT') AND hostname <> "+sqlString(except)+";\n"+
		edit+"LOAD MYSQL SERVERS TO RUNTIME;\n"+drop)
}

func planProxySQL(q *agentpb.DatabaseControl, env map[string]string) (*op, error) {
	if q.GetOp() == "proxy_config" {
		// The configuration's first line names its version (databases.proxysqlScript).
		return &op{steps: []step{readFirstLine(proxysqlConfigFile)},
			parse: func(out []byte) (*agentpb.DatabaseControlResult, error) {
				return &agentpb.DatabaseControlResult{Position: strings.TrimSpace(string(out))}, nil
			}}, nil
	}
	if q.GetOp() == "proxy_members" {
		return planProxySQLMembers(q, env)
	}
	if err := needTarget(q); err != nil {
		return nil, err
	}
	host := sqlString(q.GetTarget())
	switch q.GetOp() {
	case "proxy_pause":
		set := proxysqlEdit(env, "", "UPDATE mysql_servers SET status='OFFLINE_SOFT' WHERE hostname="+host+";\n")
		used := proxysqlAdmin(env, "SELECT IFNULL(SUM(ConnUsed), 0) FROM stats_mysql_connection_pool WHERE srv_host="+host+";\n")
		return &op{steps: []step{set, used}, poll: func(out []byte) bool { return strings.TrimSpace(string(out)) == "0" }, pollFor: 30 * time.Second}, nil
	case "proxy_resume":
		// A former primary may still be filed as a writer: it must not come back online there.
		return &op{steps: []step{proxysqlEdit(env, q.GetTarget(), "UPDATE mysql_servers SET status='ONLINE' WHERE hostname="+host+";\n")}}, nil
	case "proxy_offline":
		return &op{steps: []step{proxysqlEdit(env, q.GetTarget(), "UPDATE mysql_servers SET status='OFFLINE_HARD' WHERE hostname="+host+" AND hostgroup_id=20;\n")}}, nil
	}
	return nil, unsupported(q)
}

// ---------- Redis ----------

func redisCLI(env map[string]string, timeout time.Duration, args ...string) step {
	return step{argv: append([]string{"redis-cli", "-h", "127.0.0.1", "-p", "6379", "--no-auth-warning"}, args...),
		env: []string{"REDISCLI_AUTH=" + env["REDIS_PASSWORD"]}, timeout: timeout, resp: args}
}

// run runs s over RESP when it has a resp form and the container a Redis backend binding,
// else as an exec.
func (r *Runner) run(ctx context.Context, id string, ins container.InspectResponse, env map[string]string, s step) ([]byte, error) {
	if len(s.resp) > 0 {
		if addr := redisBackend(ins); addr != "" {
			return respRun(ctx, addr, env["REDIS_PASSWORD"], s)
		}
	}
	return r.exec(ctx, id, s)
}

// redisBackend is the member's 6379 binding on a specific host address (the node's backend
// address, as dbbrowse uses), or "".
func redisBackend(ins container.InspectResponse) string {
	if ins.NetworkSettings == nil {
		return ""
	}
	for p, bs := range ins.NetworkSettings.Ports {
		if p.String() != "6379/tcp" {
			continue
		}
		for _, b := range bs {
			if b.HostIP.IsValid() && !b.HostIP.IsUnspecified() && b.HostPort != "" {
				return net.JoinHostPort(b.HostIP.String(), b.HostPort)
			}
		}
	}
	return ""
}

// respRun sends one command and returns its reply as redis-cli prints a plain one. An error
// reply fails the step; like a client's stderr, its text stays here.
func respRun(ctx context.Context, addr, password string, s step) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	cmd := &agentpb.ValkeyCommand{}
	for _, a := range s.resp {
		cmd.Args = append(cmd.Args, []byte(a))
	}
	res, err := valkey.Run(ctx, addr, "", password, []*agentpb.ValkeyCommand{cmd})
	if err != nil {
		if ctx.Err() != nil {
			return nil, errors.New("timed out")
		}
		return nil, errors.New("database client unavailable")
	}
	if len(res.GetReplies()) != 1 {
		return nil, errors.New("unexpected reply")
	}
	rep := res.GetReplies()[0]
	switch {
	case rep.GetError() != "":
		return nil, errors.New("the command was refused")
	case rep.GetIsInt():
		return []byte(strconv.FormatInt(rep.GetInt(), 10) + "\n"), nil
	}
	return append(rep.GetStr(), '\n'), nil
}

// haproxyConfig must match the cfg path of databases.haproxyRedisTemplate.
const haproxyConfig = "/tmp/haproxy.cfg"

func planRedis(q *agentpb.DatabaseControl, env map[string]string) (*op, error) {
	if q.GetOp() == "proxy_config" {
		// On the HAProxy proxy: the configuration's first line names its version, so the panel
		// can replace a proxy started with an older one.
		return &op{steps: []step{readFirstLine(haproxyConfig)},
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
		// A member that follows another is no longer the in-place primary (mark_promoted).
		clear := step{argv: []string{"rm", "-f", core.RedisPromotedFile}, timeout: 5 * time.Second, fileOp: true}
		return &op{steps: []step{clear, redisCLI(env, 10*time.Second, "REPLICAOF", q.GetTarget(), "6379")}}, nil
	case "mark_promoted":
		// The member was promoted in place: a restart of this container starts it as the
		// primary (the panel's Redis member script), without recreating it.
		token := env[core.DBStartTokenEnv]
		if token == "" {
			return nil, errors.New("the container has no start token")
		}
		return &op{steps: []step{{argv: []string{"dd", "of=" + core.RedisPromotedFile, "status=none"}, stdin: token + "\n", timeout: 5 * time.Second, fileOp: true}}}, nil
	case "probe_user":
		return planRedisProbeUser(env)
	}
	return nil, unsupported(q)
}

// planRedisProbeUser creates (or resets) the agents' forwarder probe user live: ROLE and PING
// only, its password derived from the container's own REDIS_PASSWORD (core.RedisProbePassword).
// Only the SHA-256 of the probe password is in argv, as the ACL stores it; the member script
// writes the same rule into the config for the next start. Idempotent.
func planRedisProbeUser(env map[string]string) (*op, error) {
	pw := env["REDIS_PASSWORD"]
	if pw == "" {
		return nil, errors.New("the container has no REDIS_PASSWORD")
	}
	argv := append([]string{"ACL", "SETUSER", core.RedisProbeUser, "reset", "on", "#" + core.RedisProbePasswordHash(pw)}, strings.Fields(core.RedisProbeRules)...)
	s := redisCLI(env, 10*time.Second, argv...)
	s.check = func(out []byte) error {
		if strings.TrimSpace(string(out)) != "OK" {
			return errors.New("ACL SETUSER was refused")
		}
		return nil
	}
	return &op{steps: []step{s}}, nil
}

func parseRedisInfo(out []byte) (*agentpb.DatabaseControlResult, error) {
	info := map[string]string{}
	for l := range strings.SplitSeq(string(out), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), ":"); ok {
			info[k] = v
		}
	}
	switch info["role"] {
	case "master":
		return &agentpb.DatabaseControlResult{Role: "primary", Ready: true, Position: info["master_repl_offset"]}, nil
	case "slave":
		r := &agentpb.DatabaseControlResult{Role: "replica", Ready: info["master_link_status"] == "up", Position: info["slave_repl_offset"]}
		// During a full sync the offset stands still; the bytes left show the copy moving.
		if info["master_sync_in_progress"] == "1" {
			r.Lag, _ = strconv.ParseInt(info["master_sync_left_bytes"], 10, 64)
		}
		return r, nil
	}
	return nil, errors.New("unexpected status output")
}

// ---------- MongoDB ----------

// The scripts authenticate like dbbrowse (the container's own root credentials, read by
// mongosh from its environment) and connect directly to the local member.
const mongoConnect = `const c=new Mongo("mongodb://127.0.0.1:27017/?directConnection=true&serverSelectionTimeoutMS=3000&connectTimeoutMS=3000");const a=c.getDB("admin");a.auth(process.env.MONGO_INITDB_ROOT_USERNAME,process.env.MONGO_INITDB_ROOT_PASSWORD);`

// mongosh 2 throws a failed command (replSetGetStatus on a member without a config, code 94)
// instead of returning ok:0, and its async rewriting lets no try/catch see it: hello, which
// never fails, says whether the member has a config (setName).
const mongoStatus = `function status(){if(!a.runCommand({hello:1}).setName)return{role:"uninitialized"};const s=a.runCommand({replSetGetStatus:1});const me=s.members.find(m=>m.self);const pr=s.members.find(m=>m.state===1);let lag=0;if(pr&&me&&me.state!==1)lag=Math.max(0,Math.round((pr.optimeDate-me.optimeDate)/1000));return{role:me.state===1?"primary":"replica",ready:me.state===1||me.state===2,lag:lag,position:String(me.optime.ts)};}`

const mongoWaitPrimary = `function waitPrimary(){for(let i=0;i<150;i++){if(a.runCommand({hello:1}).isWritablePrimary)return;sleep(200);}throw new Error("not primary");}`

// mongoSync initiates the set on the member if needed (with itself, BERTH_TARGET) and then
// changes the membership to BERTH_MEMBERS one member per reconfig, which is all MongoDB
// allows. New members join as non-voting until they caught up (MongoDB 4.4+ newlyAdded).
const mongoSync = mongoConnect + mongoStatus + mongoWaitPrimary + `
const want=process.env.BERTH_MEMBERS.split(",").filter(Boolean);
const ord=h=>parseInt(h.split("--m")[1],10);
if(!a.runCommand({hello:1}).setName){const me=process.env.BERTH_TARGET;const r=a.runCommand({replSetInitiate:{_id:"rs0",members:[{_id:ord(me),host:me+":27017"}]}});if(!r.ok)throw new Error("initiate "+r.codeName);}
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

// ---------- libSQL (sqld) ----------

// libsqlHTTP sends one HTTP/1.0 request to a loopback port of the container and prints the
// response: the image has bash but no HTTP client. The script is constant; port, method, body
// and path are its positional arguments, and every one of them is a constant of this file.
const libsqlHTTP = `exec 3<>/dev/tcp/127.0.0.1/"$1"
printf '%s %s HTTP/1.0\r\nHost: localhost\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s' "$2" "$4" "${#3}" "$3" >&3
cat <&3`

// libsqlProbeScript sends a write transaction that is rolled back (BEGIN IMMEDIATE, ROLLBACK)
// through the replica's own HTTP API with the panel's short-lived token from $T: a replica
// forwards it to the primary over the replication link, so an answer means that link works. A
// TCP connect is no evidence: a connection to a primary cut off from the network stays open for
// minutes. The token travels in the environment, never argv.
const libsqlProbeScript = `exec 3<>/dev/tcp/127.0.0.1/8080
b='{"requests":[{"type":"execute","stmt":{"sql":"BEGIN IMMEDIATE"}},{"type":"execute","stmt":{"sql":"ROLLBACK"}},{"type":"close"}]}'
printf 'POST /v2/pipeline HTTP/1.0\r\nHost: localhost\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s' "$T" "${#b}" "$b" >&3
timeout 5 cat <&3 || true`

// libsqlAdminPort must match databases.LibSQLAdminAddr (loopback only).
const libsqlAdminPort = "9090"

const (
	libsqlStats       = "/v1/namespaces/default/stats"
	libsqlConfig      = "/v1/namespaces/default/config"
	libsqlBlockReason = "berth switchover"
	libsqlBlock       = `{"block_reads":false,"block_writes":true,"block_reason":"` + libsqlBlockReason + `"}`
	libsqlUnblock     = `{"block_reads":false,"block_writes":false}`
	libsqlAdminWait   = 10 * time.Second
)

func libsqlAdmin(method, path, body string) step {
	return step{argv: []string{"bash", "-c", libsqlHTTP, "_", libsqlAdminPort, method, body, path}, timeout: libsqlAdminWait,
		check: func(out []byte) error {
			_, err := httpBody(out)
			return err
		}}
}

// httpBody returns the body of a 2xx response.
func httpBody(out []byte) ([]byte, error) {
	head, body, ok := bytes.Cut(out, []byte("\r\n\r\n"))
	if !ok {
		return nil, errors.New("unexpected admin response")
	}
	line, _, _ := bytes.Cut(head, []byte("\r\n"))
	f := strings.Fields(string(line))
	if len(f) < 2 || !strings.HasPrefix(f[0], "HTTP/") || len(f[1]) != 3 || f[1][0] != '2' {
		return nil, errors.New("admin request refused")
	}
	return body, nil
}

// planLibSQL: the role is the one the panel started the member with (BERTH_ROLE in the
// container's environment; sqld does not report it), the position is the namespace's
// replication index, and fencing blocks writes on the primary, including those its replicas
// forward (sqld does not persist the block: a restart lifts it).
func planLibSQL(q *agentpb.DatabaseControl, env map[string]string) (*op, error) {
	role := env["BERTH_ROLE"]
	if role != "primary" && role != "replica" {
		return nil, errors.New("not a replicated libSQL member")
	}
	stats := step{argv: []string{"bash", "-c", libsqlHTTP, "_", libsqlAdminPort, "GET", "", libsqlStats}, timeout: libsqlAdminWait}
	parse := func(out []byte) (*agentpb.DatabaseControlResult, error) { return parseLibSQLStatus(role, out) }
	switch q.GetOp() {
	case "status":
		return &op{steps: []step{stats}, parse: parse}, nil
	case "fence":
		if role != "primary" {
			return nil, errors.New("only the primary is fenced")
		}
		return &op{steps: []step{libsqlAdmin("POST", libsqlConfig, libsqlBlock), stats}, parse: parse}, nil
	case "unfence":
		return &op{steps: []step{libsqlAdmin("POST", libsqlConfig, libsqlUnblock)}}, nil
	case "probe":
		if role != "replica" {
			return nil, errors.New("only a replica is probed")
		}
		probe := step{argv: []string{"bash", "-c", libsqlProbeScript}, env: []string{"T=" + q.GetPosition()}, timeout: libsqlAdminWait}
		return &op{steps: []step{probe}, parse: func(out []byte) (*agentpb.DatabaseControlResult, error) {
			return &agentpb.DatabaseControlResult{Role: role, Ready: libsqlReachedPrimary(out)}, nil
		}}, nil
	}
	return nil, unsupported(q)
}

// libsqlReachedPrimary reads libsqlProbeScript's output: the primary answered the forwarded
// transaction, or refused it because a switchover fenced it (its block reason is ours). Any
// other outcome (no answer, a local error) is not evidence that the primary is alive.
func libsqlReachedPrimary(out []byte) bool {
	body, err := httpBody(out)
	if err != nil {
		return false
	}
	if bytes.Contains(body, []byte(libsqlBlockReason)) {
		return true
	}
	var v struct {
		Results []struct {
			Type string `json:"type"`
		} `json:"results"`
	}
	return json.Unmarshal(body, &v) == nil && len(v.Results) >= 2 && v.Results[0].Type == "ok" && v.Results[1].Type == "ok"
}

// parseLibSQLStatus reads the stats response. Ready means the member answers: sqld does not
// report the state of its replication stream (probe tests the link to the primary).
func parseLibSQLStatus(role string, out []byte) (*agentpb.DatabaseControlResult, error) {
	body, err := httpBody(out)
	if err != nil {
		return nil, err
	}
	var v struct {
		ReplicationIndex *uint64 `json:"replication_index"`
	}
	if err := json.Unmarshal(body, &v); err != nil || v.ReplicationIndex == nil {
		return nil, errors.New("unexpected status output")
	}
	return &agentpb.DatabaseControlResult{Role: role, Ready: true, Position: strconv.FormatUint(*v.ReplicationIndex, 10)}, nil
}

// ---------- database external access TLS ----------
//
// Both operations act on the proxy container that publishes the database's external port
// (PgBouncer, ProxySQL or the HAProxy/Redis proxy), not a database member. DatabaseControl's
// proto is not extended for this: external_tls_rotate's file list travels as JSON in Position
// (already capped at 64 KiB per file by docker.ValidateFiles, and at maxRotatePayload overall by
// validate), reusing agentpb.ContainerFile's own shape so docker's existing file rules and
// archive building apply unchanged.

// externalTLSCertFile is the server certificate file external_tls_config reads back to compute
// the fingerprint ensureProxies compares (deploy); it must match the name tlsProxyFiles writes
// (internal/panel/deploy/external_tls.go).
func externalTLSCertFile(kind string) string {
	switch kind {
	case "postgres":
		return "server.crt"
	case "mysql":
		return "proxysql-cert.pem"
	case "redis":
		return "server.pem"
	}
	return ""
}

// externalTLSFingerprint is the sha256 of the proxy's current server certificate PEM, read back
// from the container's file (not the env the proxy was started with), so a hot reload
// (external_tls_rotate) is reflected without restarting it. redis's server.pem also holds the
// private key after the certificate; leadingCertPEM strips it so the fingerprint matches exactly
// what deploy hashes (sha256 of the certificate PEM alone). A container started before this
// agent version (or one external_tls_rotate has not reached, e.g. it predates files entirely)
// falls back to the env fingerprint it was started with.
func (r *Runner) externalTLSFingerprint(ctx context.Context, containerID, kind string, env map[string]string) string {
	name := externalTLSCertFile(kind)
	if name != "" {
		if b, err := r.readContainerFile(ctx, containerID, docker.FilesDir+"/"+name); err == nil {
			if cert := leadingCertPEM(b); len(cert) > 0 {
				return sha256Hex(cert)
			}
		}
	}
	return env["BERTH_EXTERNAL_TLS_FINGERPRINT"]
}

// leadingCertPEM returns the leading run of "CERTIFICATE" PEM blocks at the start of b, exactly
// as written (byte for byte), stopping at the first block of another type (redis's server.pem:
// certificate chain then the private key) or at the end of b (postgres' server.crt, mysql's
// proxysql-cert.pem: certificate-only files). pem.Decode's rest is b advanced past the block it
// parsed, so b with rest's length trimmed off the end is exactly the bytes consumed.
func leadingCertPEM(b []byte) []byte {
	rest := b
	for {
		block, r := pem.Decode(rest)
		if block == nil || block.Type != "CERTIFICATE" {
			break
		}
		rest = r
	}
	return b[:len(b)-len(rest)]
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// readContainerFile reads one file out of a running container (CopyFromContainer), bounded like
// docker.ValidateFiles allows (maxOutput is also 64 KiB). Nothing here ever reaches the panel on
// error: a missing or oversized file is just a cache miss for the caller.
func (r *Runner) readContainerFile(ctx context.Context, containerID, filePath string) ([]byte, error) {
	var arch io.Reader
	res, err := r.Docker.CopyFromContainer(ctx, containerID, client.CopyFromContainerOptions{SourcePath: filePath})
	if err == nil {
		defer res.Content.Close()
		arch = res.Content
	} else if arch, err = docker.ExecReadTar(ctx, r.Docker, containerID, filePath, maxOutput+64<<10); err != nil {
		// Podman cannot read a gVisor container's files from the host; neither way worked.
		return nil, err
	}
	tr := tar.NewReader(arch)
	h, err := tr.Next()
	if err != nil {
		return nil, err
	}
	if h.Typeflag != tar.TypeReg {
		return nil, errors.New("not a regular file")
	}
	b, err := io.ReadAll(io.LimitReader(tr, maxOutput+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxOutput {
		return nil, errors.New("file too large")
	}
	return b, nil
}

// rotateFiles is external_tls_rotate's Position payload: a JSON array of agentpb.ContainerFile
// (path/content/mode/uid/gid; encoding/json already round-trips it, including base64 for
// content, since the generated struct's only exported fields are the proto ones).
func rotateFiles(position string) ([]*agentpb.ContainerFile, error) {
	var files []*agentpb.ContainerFile
	if err := json.Unmarshal([]byte(position), &files); err != nil {
		return nil, errors.New("invalid file list")
	}
	if len(files) == 0 {
		return nil, errors.New("external_tls_rotate needs at least one file")
	}
	return files, nil
}

// externalTLSRotate writes the proxy's new certificate files with CopyToContainer (never a
// shell) and reloads the proxy in place.
func (r *Runner) externalTLSRotate(ctx context.Context, q *agentpb.DatabaseControl, instance string, env map[string]string) (*agentpb.DatabaseControlResult, error) {
	files, err := rotateFiles(q.GetPosition())
	if err != nil {
		return nil, err
	}
	if err := docker.ValidateFiles(files); err != nil {
		return nil, err
	}
	if r.Redact != nil {
		var secrets []string
		for _, f := range files {
			if c := f.GetContent(); len(c) > 0 {
				secrets = append(secrets, string(c))
			}
		}
		r.Redact.AddRedact(instance, secrets)
	}
	tarball, err := docker.FilesArchive(files)
	if err != nil {
		return nil, err
	}
	// filesArchive is read twice at most: kept for the fallback below.
	raw := bytes.Clone(tarball.Bytes())
	if _, err := r.Docker.CopyToContainer(ctx, q.GetContainerId(), client.CopyToContainerOptions{
		DestinationPath: "/", Content: tarball, CopyUIDGID: true,
	}); err != nil {
		// Podman cannot write into a gVisor container from the host: write from inside it.
		if xerr := docker.ExecWriteTar(ctx, r.Docker, q.GetContainerId(), "/", bytes.NewReader(raw)); xerr != nil {
			return nil, errors.New("could not write the certificate files")
		}
	}
	if err := r.reloadExternalProxy(ctx, q.GetContainerId(), q.GetKind(), env); err != nil {
		return nil, fmt.Errorf("the certificate files were written but the proxy could not be reloaded: %w", err)
	}
	name := externalTLSCertFile(q.GetKind())
	var fingerprint string
	for _, f := range files {
		if path.Base(f.GetPath()) == name {
			if cert := leadingCertPEM(f.GetContent()); len(cert) > 0 {
				fingerprint = sha256Hex(cert)
			}
			break
		}
	}
	return &agentpb.DatabaseControlResult{Position: fingerprint, Ready: true, Role: q.GetKind()}, nil
}

// pgbouncerExternalConfig must match the config path the external PgBouncer instance was started
// with (databases.pgbouncerScript's external.ini), so pkill -f can find exactly that process.
const pgbouncerExternalConfig = "external.ini"

// reloadExternalProxy reloads the engine's external (TLS-only) listener so it serves the files
// external_tls_rotate just wrote, without dropping connections on the plaintext listener.
func (r *Runner) reloadExternalProxy(ctx context.Context, containerID, kind string, env map[string]string) error {
	switch kind {
	case "redis":
		// The HAProxy/Redis proxy is PID 1, started with "-W" (master-worker): USR2 forks a new
		// worker that re-reads its config and files, then the old worker drains and exits. No
		// client connection is dropped (eastwest.DockerAPI.Reload uses the same signal).
		if _, err := r.Docker.ContainerKill(ctx, containerID, client.ContainerKillOptions{Signal: "USR2"}); err != nil {
			return fmt.Errorf("reload HAProxy: %w", err)
		}
		return nil
	case "postgres":
		// The external listener is a second, backgrounded PgBouncer process (not PID 1), so a
		// container-wide signal is not enough; pkill -f targets it by its config file argument.
		// PgBouncer has reloaded TLS certificate/key files on RELOAD (equivalent to SIGHUP) since
		// 1.16.0, without recycling connections whose TLS settings did not change since 1.24.0;
		// the pinned image (edoburu/pgbouncer v1.26.1-p0) is well past both.
		if _, err := r.exec(ctx, containerID, pgbouncerExternalReloadStep()); err != nil {
			return fmt.Errorf("reload PgBouncer: %w", err)
		}
		return nil
	case "mysql":
		// The external ProxySQL listener has its own admin interface (port 6042, datadir
		// /etc/berth-tls; databases.proxysqlScript) with credentials from admin_variables:
		// admin_credentials="berth:$MYSQL_ROOT_PASSWORD". "PROXYSQL RELOAD TLS" reloads the
		// frontend certificate files from datadir with zero downtime since ProxySQL 2.3.0 (the
		// pinned image is 3.0.11); the password travels through MYSQL_PWD, never argv.
		if _, err := r.exec(ctx, containerID, proxysqlExternalReloadStep(env)); err != nil {
			return fmt.Errorf("reload ProxySQL: %w", err)
		}
		return nil
	}
	return fmt.Errorf("%s: unsupported database engine", kind)
}

// pgbouncerExternalReloadStep is the exec that reloads the external PgBouncer's TLS files.
func pgbouncerExternalReloadStep() step {
	return step{argv: []string{"pkill", "-HUP", "-f", pgbouncerExternalConfig}, timeout: 5 * time.Second}
}

// proxysqlExternalReloadStep is the exec that reloads the external ProxySQL's TLS files. The
// admin password travels through MYSQL_PWD (mysql's env, set by the mysql() helper), never argv.
func proxysqlExternalReloadStep(env map[string]string) step {
	return mysql(env, "6042", "berth", env["MYSQL_ROOT_PASSWORD"], "PROXYSQL RELOAD TLS;\n", 10*time.Second)
}

// ---------- exec ----------

type limitedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	limit := b.limit
	if limit == 0 {
		limit = maxOutput
	}
	if b.Len()+len(p) > limit {
		return 0, errors.New("output too large")
	}
	return b.Buffer.Write(p)
}

// exec runs s in the container. The in-container timeout bounds the client even if the agent
// goes away (Docker does not end exec processes on disconnect); a fileOp needs none.
func (r *Runner) exec(ctx context.Context, id string, s step) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout+5*time.Second)
	defer cancel()
	argv := execArgv(s)
	ex, err := r.execAPI().ExecCreate(ctx, id, client.ExecCreateOptions{Cmd: argv, Env: s.env, AttachStdin: s.stdin != "", AttachStdout: true, AttachStderr: true})
	if err != nil {
		return nil, errors.New("database client unavailable")
	}
	att, err := r.execAPI().ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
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
	out := limitedBuffer{limit: s.stdoutLimit}
	var stderr limitedBuffer
	if _, err = stdcopy.StdCopy(&out, &stderr, att.Reader); err != nil {
		if ctx.Err() != nil {
			return nil, errors.New("timed out")
		}
		return nil, errors.New("output interrupted or too large")
	}
	// The engine records the exit code a moment after it closes the output.
	code, err := docker.ExecExit(ctx, r.execAPI(), ex.ID)
	if err != nil {
		return nil, errors.New("database client unavailable")
	}
	if code != 0 {
		if s.tolerate != nil && s.tolerate(stderr.String()) {
			return out.Bytes(), nil
		}
		// stderr stays here: client errors can quote the statement, and some carry a password.
		if code == 137 {
			return nil, errors.New("timed out")
		}
		return nil, fmt.Errorf("client exited with status %d", code)
	}
	return out.Bytes(), nil
}

func execArgv(s step) []string {
	if s.fileOp {
		return slices.Clone(s.argv)
	}
	return append([]string{"timeout", "-s", "KILL", strconv.Itoa(int(s.timeout.Seconds()))}, s.argv...)
}

// proxyRuntime reports what a database proxy container was created with, beyond its
// configuration (proxy_config): the image reference and whether it predates the agent resolver
// although its network has it now. The panel replaces such a proxy once (cluster.go
// proxyOutdated); one created after that carries the resolver, so it is never replaced again,
// and with the forwarder off nothing is reported legacy (a rollback replaces nothing).
func (r *Runner) proxyRuntime(ctx context.Context, ins container.InspectResponse) *agentpb.DatabaseControlResult {
	res := &agentpb.DatabaseControlResult{}
	if ins.Config == nil {
		return res
	}
	res.Image = ins.Config.Labels[docker.LabelImageRef]
	if res.Image == "" {
		res.Image = ins.Config.Image
	}
	network := ""
	if ins.HostConfig != nil {
		var attached []string
		if ins.NetworkSettings != nil {
			for name := range ins.NetworkSettings.Networks {
				attached = append(attached, name)
			}
		}
		network = docker.ContainerNetwork(string(ins.HostConfig.NetworkMode), attached)
	}
	if ins.Config.Labels[docker.LabelResolver] != docker.ResolverAgent && strings.HasPrefix(network, docker.NetworkPrefix) &&
		r.AgentResolver != nil && r.AgentResolver(ctx, network) {
		res.LegacyResolver = true
	}
	return res
}
