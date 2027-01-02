package dbbrowse

import (
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/jackc/pgx/v5/pgconn"
)

// maxDatabases bounds a list of databases; the engines are asked for one more to know whether
// the list is complete.
const maxDatabases = 500

const (
	postgresListSQL = `SELECT datname AS name FROM pg_catalog.pg_database WHERE datallowconn AND NOT datistemplate AND has_database_privilege(datname,'CONNECT') ORDER BY 1 LIMIT 501`
	// information_schema shows the application user only the databases it was granted.
	mysqlListSQL = `SELECT SCHEMA_NAME AS name FROM information_schema.SCHEMATA WHERE SCHEMA_NAME NOT IN ('information_schema','performance_schema','mysql','sys') ORDER BY 1 LIMIT 501`
)

// mongoDatabaseKey names a MongoDB's application database (databases.MongoDatabaseKey). One
// created before Berth set it has none; the browser opens "app" there.
const mongoDatabaseKey = "MONGO_INITDB_DATABASE"

// defaultDatabase is the database env connects to: the one selectDatabase put there, else the
// instance's own.
func defaultDatabase(kind string, env map[string]string) string {
	switch kind {
	case "postgres":
		return env["POSTGRES_DB"]
	case "mysql":
		return env["MYSQL_DATABASE"]
	case "mongodb":
		if name := env[mongoDatabaseKey]; name != "" && !core.MongoSystemDatabase(name) {
			return name
		}
		return "app"
	case "redis":
		return "0"
	}
	return ""
}

var errInvalidDatabase = errors.New("invalid database name")

// selectDatabase makes env connect to database name instead of the default. env is the caller's
// own copy of the container's variables. An empty name changes nothing.
func selectDatabase(kind, name string, env map[string]string) error {
	if name == "" {
		return nil
	}
	if len(name) > 200 || strings.ContainsFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return errInvalidDatabase
	}
	switch kind {
	case "postgres":
		env["POSTGRES_DB"] = name
	case "mysql":
		env["MYSQL_DATABASE"] = name
	case "mongodb":
		if core.MongoSystemDatabase(name) {
			return errInvalidDatabase
		}
		env[mongoDatabaseKey] = name
	case "redis":
		if n, err := strconv.ParseUint(name, 10, 31); err != nil || strconv.FormatUint(n, 10) != name {
			return errInvalidDatabase
		}
	default:
		return errInvalidDatabase
	}
	return nil
}

// keepPGReadConn pools a connection to the default database only. An idle session in another
// one would make the user's own DROP DATABASE or CREATE DATABASE ... TEMPLATE fail.
func (r *Runner) keepPGReadConn(selected string, key pgPoolKey, conn *pgconn.PgConn, wire *queryConn) {
	if selected != "" {
		closePGConn(conn)
		return
	}
	r.putPGReadConn(key, conn, wire)
}

func redisCommand(args ...string) *agentpb.ValkeyCommand {
	c := &agentpb.ValkeyCommand{}
	for _, s := range args {
		c.Args = append(c.Args, []byte(s))
	}
	return c
}

// redisDatabases lists index 0 and every index that holds keys, from INFO keyspace
// ("db3:keys=12,expires=0,..."). Empty ones have nothing to browse.
func redisDatabases(info string) [][]string {
	found := []int{0}
	for line := range strings.Lines(info) {
		rest, ok := strings.CutPrefix(line, "db")
		if !ok {
			continue
		}
		index, _, ok := strings.Cut(rest, ":")
		if n, err := strconv.Atoi(index); ok && err == nil && n > 0 && len(found) < maxDatabases {
			found = append(found, n)
		}
	}
	slices.Sort(found)
	rows := make([][]string, len(found))
	for i, n := range found {
		rows[i] = []string{strconv.Itoa(n)}
	}
	return rows
}
