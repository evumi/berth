package dbcontrol

import (
	"bytes"
	"cmp"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// proxy_activity lists the transactions a PAUSE of this PgBouncer would wait for, without
// changing anything (docs/ARCHITECTURE.md §16b "Before a pause"). A PAUSE without a database
// waits for every database behind the proxy and holds all new queries meanwhile, so one
// transaction somebody keeps open stops the queries of everyone until the PAUSE gives up.
//
// PgBouncer knows which server connections are bound to a client, but its times are those of the
// connection and of the last request: a transaction kept open with a heartbeat looks new. The
// server knows when the transaction began. The two are joined by the backend's process ID, on the
// server PgBouncer itself is connected to (a read entry leads to a replica).

// pgActivitySQL returns pid, database, state and the transaction's age in seconds (-1: none). A
// role that may not see another role's session gets NULL as its state.
const pgActivitySQL = `SET statement_timeout = '5s';
SELECT pid, datname, state, COALESCE(floor(EXTRACT(EPOCH FROM clock_timestamp() - xact_start)), -1)::bigint
 FROM pg_stat_activity WHERE pid = ANY (string_to_array(:'pids', ',')::int[]);
`

// maxActivityServers bounds the servers asked: a cluster has at most 16 members.
const maxActivityServers = 16

func proxyActivity(ctx context.Context, env map[string]string, exec execFn) (*agentpb.DatabaseControlResult, error) {
	out, err := exec(ctx, pgbouncerCSV(env, "SHOW STATE"))
	if err != nil {
		return nil, fmt.Errorf("read the proxy's state: %w", err)
	}
	var act core.ProxyActivity
	if act.Paused, err = pgbouncerPaused(out); err != nil {
		return nil, err
	}
	if out, err = exec(ctx, pgbouncerCSV(env, "SHOW SERVERS")); err != nil {
		return nil, fmt.Errorf("list the proxy's server connections: %w", err)
	}
	bound, err := boundServers(out)
	if err != nil {
		return nil, err
	}
	type group struct{ db, phase string }
	groups := map[group]*core.ProxyTransactions{}
	for _, addr := range slices.SortedFunc(maps.Keys(bound), netip.AddrPort.Compare) {
		if out, err = exec(ctx, pgActivity(env, addr, bound[addr])); err != nil {
			return nil, fmt.Errorf("read the open transactions: %w", err)
		}
		rows, err := pgActivityRows(out)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			switch {
			case r.state == "" || r.state == "disabled": // no privilege, or track_activities is off
				act.Hidden++
				continue
			case r.age < 0: // it ended since PgBouncer was asked
				continue
			}
			g := groups[group{r.db, r.state}]
			if g == nil {
				g = &core.ProxyTransactions{Database: r.db, Phase: r.state}
				groups[group{r.db, r.state}] = g
			}
			g.Count++
			g.OldestSeconds = max(g.OldestSeconds, r.age)
		}
	}
	for _, g := range groups {
		act.Transactions = append(act.Transactions, *g)
	}
	slices.SortFunc(act.Transactions, func(a, b core.ProxyTransactions) int {
		return cmp.Or(cmp.Compare(b.OldestSeconds, a.OldestSeconds), cmp.Compare(a.Database, b.Database), cmp.Compare(a.Phase, b.Phase))
	})
	raw, err := json.Marshal(act)
	if err != nil {
		return nil, err
	}
	return &agentpb.DatabaseControlResult{Ready: true, Position: string(raw)}, nil
}

// boundServers maps each server to the backends bound to a client right now. Idle server
// connections, and clients that wait without one, never delay a PAUSE.
func boundServers(out []byte) (map[netip.AddrPort][]string, error) {
	rows, err := pgBouncerListing(out, "database", "state", "addr", "port", "remote_pid")
	if err != nil {
		return nil, err
	}
	bound := map[netip.AddrPort][]string{}
	for _, r := range rows {
		if r["database"] == "pgbouncer" || r["state"] != "active" {
			continue
		}
		ip, err := netip.ParseAddr(r["addr"])
		port, perr := strconv.ParseUint(r["port"], 10, 16)
		pid, ierr := strconv.ParseInt(r["remote_pid"], 10, 32)
		if err != nil || perr != nil || ierr != nil || pid <= 0 {
			return nil, errors.New("PgBouncer server listing names no backend")
		}
		addr := netip.AddrPortFrom(ip, uint16(port))
		bound[addr] = append(bound[addr], strconv.FormatInt(pid, 10))
	}
	if len(bound) > maxActivityServers {
		return nil, errors.New("too many servers behind the proxy")
	}
	return bound, nil
}

// pgActivity asks one server about the backends pids. It connects there directly: through the
// pooler it would take a connection of the pool it looks at, or wait for one.
func pgActivity(env map[string]string, addr netip.AddrPort, pids []string) step {
	e := maps.Clone(env)
	e["POSTGRES_DB"] = "postgres" // auth_dbname: always there; the view covers every database
	s := psql(e, pgActivitySQL, 10*time.Second, "pids="+strings.Join(pids, ","))
	s.argv[3], s.argv[5] = addr.Addr().String(), strconv.Itoa(int(addr.Port()))
	s.argv[slices.Index(s.argv, "-qtA")] = "-qt"
	s.argv = slices.Insert(s.argv, 1, "--csv")
	s.stdoutLimit = 1 << 20
	return s
}

type pgBackend struct {
	db, state string
	age       int64
}

func pgActivityRows(out []byte) ([]pgBackend, error) {
	rows, err := csv.NewReader(bytes.NewReader(out)).ReadAll()
	if err != nil {
		return nil, errors.New("invalid session listing")
	}
	list := make([]pgBackend, 0, len(rows))
	for _, r := range rows {
		if len(r) != 4 {
			return nil, errors.New("invalid session listing")
		}
		age, err := strconv.ParseInt(r[3], 10, 64)
		if err != nil {
			return nil, errors.New("invalid session listing")
		}
		list = append(list, pgBackend{db: r[1], state: r[2], age: age})
	}
	return list, nil
}

// pgbouncerPaused reads "paused" from SHOW STATE.
func pgbouncerPaused(out []byte) (bool, error) {
	rows, err := pgBouncerListing(out, "key", "value")
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		if row["key"] == "paused" {
			return row["value"] == "yes", nil
		}
	}
	return false, errors.New("PgBouncer state is missing pause status")
}
