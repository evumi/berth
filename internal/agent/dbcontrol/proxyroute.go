package dbcontrol

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// proxy_route makes a PgBouncer send writes to the primary the panel recorded, and proves it
// (docs/ARCHITECTURE.md §16b "Write route"). proxy_primary is one step of a switchover; this is
// what keeps its result: a container's file system can be rebuilt at a restart (gVisor's root
// overlay), and the start script then writes the member of the container's creation again.
//
// The file, what the process loaded and a connection are checked, in that order, and only a
// wrong file or a wrong loaded route is written and reloaded.

// pgbouncerPrimaryAppliedFile holds the SHA-256 of the berth-primary.ini that was verified. It
// is lost together with that file, so while both match nothing has to be asked of PgBouncer.
const pgbouncerPrimaryAppliedFile = "/etc/pgbouncer/berth-primary.applied"

// proxyRouteQuick (DatabaseControl.position) accepts a matching marker instead of connecting.
const proxyRouteQuick = "quick"

// proxyRouteTimeout bounds the whole operation, the wait for the container's lock included. The
// panel waits longer (proxyRouteWait), so the operation never outlives the slot the panel holds,
// and a forced promotion waits longer still (promotionSlotWait).
const proxyRouteTimeout = 45 * time.Second

func pgPrimaryLine(host string) string { return "* = host=" + host + " port=5432\n" }

func writePgPrimary(host string) step {
	return step{argv: []string{"dd", "of=" + pgbouncerPrimaryFile, "status=none"}, stdin: pgPrimaryLine(host), timeout: 5 * time.Second, fileOp: true}
}

func clearPgPrimaryApplied() step {
	return step{argv: []string{"rm", "-f", pgbouncerPrimaryAppliedFile}, timeout: 5 * time.Second, fileOp: true}
}

// proxyRoute's result has Position "changed" when the route was not already right.
func proxyRoute(ctx context.Context, q *agentpb.DatabaseControl, env map[string]string, exec execFn) (*agentpb.DatabaseControlResult, error) {
	if q.GetKind() != "postgres" {
		return nil, unsupported(q)
	}
	if err := needTarget(q); err != nil {
		return nil, err
	}
	target := q.GetTarget()
	if !slices.Contains(q.GetMembers(), target) {
		return nil, errors.New("the target is not a member of the cluster")
	}
	read := func(file string) (string, error) {
		out, err := exec(ctx, step{argv: []string{"cat", file}, timeout: 5 * time.Second, tolerate: contains("No such file"), fileOp: true})
		return string(out), err
	}
	want := pgPrimaryLine(target)
	file, err := read(pgbouncerPrimaryFile)
	if err != nil {
		return nil, fmt.Errorf("read the write route: %w", err)
	}
	marker := sha256Hex([]byte(want)) + "\n"
	marked := false
	if file == want {
		applied, err := read(pgbouncerPrimaryAppliedFile)
		if err != nil {
			return nil, fmt.Errorf("read the applied marker: %w", err)
		}
		marked = applied == marker
	}
	if marked {
		quick := q.GetPosition() == proxyRouteQuick
		if !quick {
			// PgBouncer as PID 1 (older scripts) keeps every client run as a zombie.
			pid1, err := read("/proc/1/comm")
			if err != nil {
				return nil, fmt.Errorf("read PID 1: %w", err)
			}
			quick = strings.TrimSpace(pid1) == "pgbouncer"
		}
		if quick {
			return &agentpb.DatabaseControlResult{Ready: true}, nil
		}
	}
	// A name like a read entry's may be routed to the replicas (berth-read.ini).
	dbs := []string{"postgres"}
	if db := env["POSTGRES_DB"]; db != "" && db != "postgres" && db != "pgbouncer" && !strings.HasSuffix(db, "_ro") && pgNameRe.MatchString(db) {
		dbs = append(dbs, db)
	}
	ok := &agentpb.DatabaseControlResult{Ready: true}
	right := false
	if file == want {
		if right, err = pgRouteVerified(ctx, target, dbs, env, exec); err != nil {
			return nil, err
		}
	}
	if !right {
		if _, err := exec(ctx, clearPgPrimaryApplied()); err != nil {
			return nil, fmt.Errorf("clear the applied marker: %w", err)
		}
		if file != want {
			if _, err := exec(ctx, writePgPrimary(target)); err != nil {
				return nil, fmt.Errorf("write the write route: %w", err)
			}
		}
		if _, err := exec(ctx, pgbouncerAdmin(env, "RELOAD", 10*time.Second, nil)); err != nil {
			return nil, fmt.Errorf("reload PgBouncer: %w", err)
		}
		if right, err = pgRouteVerified(ctx, target, dbs, env, exec); err != nil {
			return nil, fmt.Errorf("the write route was corrected, but not verified: %w", err)
		}
		if !right {
			return nil, errors.New("PgBouncer still routes to another member after the reload")
		}
		ok.Position = "changed"
		marked = false
	}
	if !marked {
		if _, err := exec(ctx, step{argv: []string{"dd", "of=" + pgbouncerPrimaryAppliedFile, "status=none"}, stdin: marker, timeout: 5 * time.Second, fileOp: true}); err != nil {
			return nil, fmt.Errorf("write the applied marker: %w", err)
		}
	}
	return ok, nil
}

// pgRouteVerified reports whether the running PgBouncer sends dbs to target; false: it has
// another route loaded. An error: the route is right (or unknown) and no primary answers on it.
// "*" itself is not in SHOW DATABASES, only the databases a client asked for, so each is
// connected to first when it is missing there.
func pgRouteVerified(ctx context.Context, target string, dbs []string, env map[string]string, exec execFn) (bool, error) {
	hosts := func() (map[string]string, error) {
		out, err := exec(ctx, pgbouncerCSV(env, "SHOW DATABASES"))
		if err != nil {
			return nil, fmt.Errorf("list the loaded routes: %w", err)
		}
		return pgbouncerHosts(out)
	}
	// right: no database goes elsewhere. all: each of them is listed.
	check := func(loaded map[string]string) (right, all bool) {
		all = true
		for _, db := range dbs {
			h, have := loaded[db]
			if have && h != target {
				return false, false
			}
			all = all && have
		}
		return true, all
	}
	loaded, err := hosts()
	if err != nil {
		return false, err
	}
	right, all := check(loaded)
	if !right {
		return false, nil
	}
	var probeErr error
	writable := false
	for _, db := range dbs {
		ok, err := pgProbePrimary(ctx, db, env, exec)
		// A full pool queues the probe like any client. With the route itself proven on the
		// other database, that says nothing about where this one leads.
		if err != nil && !(writable && errors.Is(err, errProbeQueued)) {
			probeErr = err
			break
		}
		writable = writable || ok
	}
	if probeErr == nil && !writable {
		probeErr = errors.New("no database to verify the write route with")
	}
	if !all {
		if loaded, err = hosts(); err != nil {
			return false, err
		}
		if right, _ = check(loaded); !right {
			return false, nil
		}
	}
	return probeErr == nil, probeErr
}

// errProbeQueued: the proxy accepted the client and ran nothing before the probe was ended.
var errProbeQueued = errors.New("the proxy did not run the query in time")

// pgProbePrimary connects to db as an application does and asks whether the server takes writes.
// false without an error: a server answered that db does not exist (it may have been dropped).
func pgProbePrimary(ctx context.Context, db string, env map[string]string, exec execFn) (bool, error) {
	missing := false
	s := step{argv: []string{"psql", "-X", "-h", "127.0.0.1", "-p", "5432", "--no-password", "-d", db, "-qtA", "-c", "SELECT pg_is_in_recovery() OR current_setting('transaction_read_only')::boolean"},
		env:     []string{"PGUSER=" + env["POSTGRES_USER"], "PGPASSWORD=" + env["POSTGRES_PASSWORD"], "PGCONNECT_TIMEOUT=6"},
		timeout: 8 * time.Second,
		tolerate: func(stderr string) bool {
			missing = strings.Contains(stderr, `database "`+db+`" does not exist`)
			return missing
		}}
	out, err := exec(ctx, s)
	switch {
	case err != nil && ctx.Err() == nil && err.Error() == "timed out":
		return false, fmt.Errorf("database %s: %w", db, errProbeQueued)
	case err != nil:
		return false, fmt.Errorf("no connection to database %s through the proxy: %w", db, err)
	case missing:
		return false, nil
	case strings.TrimSpace(string(out)) == "f":
		return true, nil
	}
	return false, fmt.Errorf("the member behind the proxy takes no writes (database %s)", db)
}

// pgbouncerHosts maps each database of SHOW DATABASES in CSV to its host.
func pgbouncerHosts(out []byte) (map[string]string, error) {
	rows, err := csv.NewReader(strings.NewReader(string(out))).ReadAll()
	if err != nil || len(rows) == 0 {
		return nil, errors.New("invalid PgBouncer database listing")
	}
	name, host := slices.Index(rows[0], "name"), slices.Index(rows[0], "host")
	if name < 0 || host < 0 {
		return nil, errors.New("PgBouncer database listing is missing the hosts")
	}
	m := make(map[string]string, len(rows)-1)
	for _, r := range rows[1:] {
		m[r[name]] = r[host]
	}
	return m, nil
}
