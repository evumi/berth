package dbcontrol

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// pgPauseTimeout bounds a PAUSE, and with it how long queries wait for one that cannot finish.
const pgPauseTimeout = 40 * time.Second

func postgresSessionHold(q *agentpb.DatabaseControl, env map[string]string) bool {
	return q.GetKind() == "postgres" && (q.GetOp() == "proxy_kill" ||
		(q.GetOp() == "proxy_pause" && env["BERTH_PG_POOL_MODE"] == "session"))
}

// PAUSE installs the global hold before waiting for sessions to disconnect. KILL
// refuses to run during that hold, but KILL_CLIENT works. Separate KILL then PAUSE
// commands allow a new wildcard database to acquire a session between commands.
func holdPostgresSessions(ctx context.Context, env map[string]string, exec execFn) error {
	ctx, cancel := context.WithTimeout(ctx, pgPauseTimeout)
	defer cancel()
	pauseDone := make(chan struct{})
	var pauseErr error
	go func() {
		_, pauseErr = exec(ctx, pgbouncerAdmin(env, "PAUSE", pgPauseTimeout, contains("already paused")))
		close(pauseDone)
	}()
	// Join before releasing the per-container operation lock, including on errors.
	defer func() {
		cancel()
		<-pauseDone
	}()
	if err := pollPgBouncer(ctx, func() (bool, error) {
		select {
		case <-pauseDone:
			if pauseErr != nil {
				return false, pauseErr
			}
		default:
		}
		out, err := exec(ctx, pgbouncerCSV(env, "SHOW STATE"))
		if err != nil {
			return false, err
		}
		return pgbouncerPaused(out)
	}); err != nil {
		return err
	}
	out, err := exec(ctx, pgbouncerCSV(env, "SHOW CLIENTS"))
	if err != nil {
		return err
	}
	ids, err := pgBouncerClientIDs(out)
	if err != nil {
		return err
	}
	if len(ids) > 0 {
		if _, err := exec(ctx, pgbouncerDisconnectClients(env, ids)); err != nil {
			return err
		}
	}
	// "already paused" only confirms admission is stopped; a previous attempt
	// may still have sessions draining. Never report success until servers leave.
	if err := waitServersGone(ctx, env, exec); err != nil {
		return err
	}
	<-pauseDone
	return pauseErr
}

func waitServersGone(ctx context.Context, env map[string]string, exec execFn) error {
	return pollPgBouncer(ctx, func() (bool, error) {
		out, err := exec(ctx, pgbouncerCSV(env, "SHOW SERVERS"))
		if err != nil {
			return false, err
		}
		rows, err := pgBouncerListing(out, "database", "id")
		return len(rows) == 0, err
	})
}

// holdPostgresTransactions is the hold with transaction pooling: PAUSE returns once every
// transaction ended. A proxy an earlier attempt left paused refuses the command while its last
// transactions may still run, so there the empty server list is what proves the drain.
//
// position may hold a shorter limit in whole seconds: before planned maintenance the panel has
// already waited for long transactions, and every query waits as long as the PAUSE does. Without
// one (an older panel, or a proxy that is about to stop) transactions get the full time.
func holdPostgresTransactions(ctx context.Context, position string, env map[string]string, exec execFn) error {
	limit := pgPauseTimeout
	if n, err := strconv.Atoi(position); err == nil && n > 0 {
		limit = min(limit, time.Duration(n)*time.Second)
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	already := false
	pause := pgbouncerAdmin(env, "PAUSE", limit, func(stderr string) bool {
		already = strings.Contains(stderr, "already paused")
		return already
	})
	if _, err := exec(ctx, pause); err != nil || !already {
		return err
	}
	return waitServersGone(ctx, env, exec)
}

// IDs come only from pgBouncerClientIDs. Let psql send separate Query messages
// from stdin: PgBouncer rejects multiple commands in one -c string. Keep one exec
// for the whole client set so large pools still fit the hold deadline. Clients
// can leave between SHOW and KILL_CLIENT, so continue after command errors; the
// subsequent server-drain check is mandatory and fails closed if any survived.
func pgbouncerDisconnectClients(env map[string]string, ids []string) step {
	s := pgbouncerAdmin(env, "", 30*time.Second, nil)
	s.argv = append(s.argv[:len(s.argv)-2], "-q", "-v", "ON_ERROR_STOP=0")
	var commands strings.Builder
	for _, id := range ids {
		commands.WriteString("KILL_CLIENT " + id + ";\n")
	}
	s.stdin = commands.String()
	return s
}

func pgbouncerCSV(env map[string]string, command string) step {
	s := pgbouncerAdmin(env, command, 10*time.Second, nil)
	if command == "SHOW CLIENTS" || command == "SHOW SERVERS" || command == "SHOW DATABASES" {
		// The configured 4000-client limit produces well over 64 KiB of CSV, and so do about
		// 680 databases (a row each, plus one per read entry).
		s.stdoutLimit = 8 << 20
	}
	for i, arg := range s.argv {
		if arg == "-tA" {
			s.argv[i] = "--csv"
		}
	}
	return s
}

func pollPgBouncer(ctx context.Context, check func() (bool, error)) error {
	for {
		if done, err := check(); err != nil || done {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func pgBouncerListing(out []byte, columns ...string) ([]map[string]string, error) {
	rows, err := csv.NewReader(bytes.NewReader(out)).ReadAll()
	if err != nil || len(rows) == 0 {
		return nil, errors.New("invalid PgBouncer listing")
	}
	indices := make(map[string]int, len(columns))
	for _, column := range columns {
		found := false
		for i, header := range rows[0] {
			if header == column {
				indices[column], found = i, true
			}
		}
		if !found {
			return nil, errors.New("PgBouncer listing is missing required columns")
		}
	}
	result := make([]map[string]string, 0, len(rows)-1)
	for _, row := range rows[1:] {
		values := make(map[string]string, len(columns))
		for column, index := range indices {
			values[column] = row[index]
		}
		result = append(result, values)
	}
	return result, nil
}

func pgBouncerClientIDs(out []byte) ([]string, error) {
	rows, err := pgBouncerListing(out, "database", "id")
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, row := range rows {
		if row["database"] == "pgbouncer" {
			continue
		}
		id, err := strconv.ParseUint(row["id"], 10, 64)
		if err != nil || id == 0 {
			return nil, errors.New("invalid PgBouncer client ID")
		}
		ids = append(ids, strconv.FormatUint(id, 10))
	}
	return ids, nil
}
