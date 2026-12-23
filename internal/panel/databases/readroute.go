package databases

import (
	"slices"
	"strings"
	"time"
)

// Read entries (docs/ARCHITECTURE.md §16b "Read entries", docs/API.md "Read URLs"): a second way
// into a replicated PostgreSQL, MySQL or Redis/Valkey that sends reads to a replica, nearest
// first, and writes nowhere that is not a replica's refusal. Every link of such a database
// gets <KIND>_READ_URL next to <KIND>_URL. It is set for single-copy databases too, where it
// leads to the primary, so the application never changes when the database gains replicas.
//
// Read-your-writes is NOT guaranteed on a read URL: a replica applies the primary's writes
// asynchronously (a round trip plus the apply time, normally tens to hundreds of milliseconds,
// longer during write bursts). Read what must reflect a write just made from <KIND>_URL.
const (
	// ReadSuffix ends the PostgreSQL read database ("app" -> "app_ro") and the MySQL read user.
	ReadSuffix = "_ro"
	// PgBouncerReadFile holds the read databases' [databases] lines; the agent rewrites it
	// (DatabaseControl proxy_read) and the proxy script includes it.
	PgBouncerReadFile = "/etc/pgbouncer/berth-read.ini"
	// ProxySQLReadHostgroup is the hostgroup of the read user's members.
	ProxySQLReadHostgroup = 30
	proxysqlReadHG        = "30" // ProxySQLReadHostgroup, for the script's constant string
	// RedisReadPort is the port the agents' forwarders serve the read-only route on, next to the
	// service's 6379 on the same virtual IP.
	RedisReadPort = 6381
	// DefaultReadMaxLag is the replication lag above which a replica leaves the read entries
	// (they fall back to the primary when none is left).
	DefaultReadMaxLag = 30 * time.Second
	// ReadRefresh is how long a proxy keeps a read list before it is sent again even though
	// nothing changed: PostgreSQL databases created since get their read entry from it.
	ReadRefresh = 5 * time.Minute
)

// ReadURLKey is the variable holding kind's read URL ("" for kinds without one).
func ReadURLKey(kind string) string {
	switch kind {
	case "postgres":
		return "POSTGRES_READ_URL"
	case "mysql":
		return "MYSQL_READ_URL"
	case "redis":
		return "REDIS_READ_URL"
	}
	return ""
}

// ReadUser is the MySQL read-only user for the application user.
func ReadUser(user string) string { return user + ReadSuffix }

// ReadURLAt is the read URL of kind on an environment network, where every member is reached
// through the same host as the primary: PostgreSQL by the database "<db>_ro", MySQL by the user
// "<user>_ro", Redis by the forwarder's read port. "" for kinds without a read entry.
func ReadURLAt(kind, host string, port int, c Credentials) string {
	switch kind {
	case "postgres":
		rc := c
		rc.Database += ReadSuffix
		return URLAt(kind, host, port, rc)
	case "mysql":
		rc := c
		rc.User = ReadUser(c.User)
		return URLAt(kind, host, port, rc)
	case "redis":
		return URLAt(kind, host, RedisReadPort, c)
	}
	return ""
}

// ReadTarget is one member as the read entry's choice sees it.
type ReadTarget struct {
	Alias   string // MemberAlias
	NodeID  string
	Region  string
	Primary bool
	// Ready: the member reports itself a replica that replicates.
	Ready bool
	// Lag is the replication lag; Known false: the member did not say (its node or the member
	// does not answer), so it is not trusted.
	Lag   time.Duration
	Known bool
}

// ReadMembers are the members a proxy on (node, region) should send reads to, nearest first
// as tiers: replicas on its own node, else in its own region, else every healthy replica. A
// replica is healthy when it replicates and lags at most maxLag. With none, the primary alone:
// the read entry falls back to it rather than to nothing. fallback says that no replica
// qualified (also true for a single-copy database).
func ReadMembers(node, region string, ms []ReadTarget, primary string, maxLag time.Duration) (aliases []string, fallback bool) {
	var ok []ReadTarget
	for _, m := range ms {
		if !m.Primary && m.Ready && m.Known && m.Lag >= 0 && m.Lag <= maxLag {
			ok = append(ok, m)
		}
	}
	slices.SortFunc(ok, func(a, b ReadTarget) int { return strings.Compare(a.Alias, b.Alias) })
	pick := func(keep func(ReadTarget) bool) []string {
		var out []string
		for _, m := range ok {
			if keep(m) {
				out = append(out, m.Alias)
			}
		}
		return out
	}
	if node != "" {
		if a := pick(func(m ReadTarget) bool { return m.NodeID == node }); len(a) > 0 {
			return a, false
		}
	}
	if region != "" {
		if a := pick(func(m ReadTarget) bool { return m.Region == region }); len(a) > 0 {
			return a, false
		}
	}
	if a := pick(func(ReadTarget) bool { return true }); len(a) > 0 {
		return a, false
	}
	return []string{primary}, true
}
