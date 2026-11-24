package core

import (
	"crypto/sha256"
	"encoding/hex"
)

// RedisProbeUser is the ACL user the agents' forwarders probe Redis/Valkey members with
// (ARCHITECTURE §11 "Agent forwarder"). It may run ROLE and PING only.
const RedisProbeUser = "berth-probe"

// RedisProbeRules are its ACL rules after the password.
const RedisProbeRules = "-@all +role +ping"

// RedisProbePassword derives the probe user's password from the database password, so the
// member scripts (sha256sum in the container), the panel and the agent agree on it without a
// new stored secret, and knowing it reveals nothing about the database password.
func RedisProbePassword(databasePassword string) string {
	sum := sha256.Sum256([]byte("berth-probe:" + databasePassword))
	return hex.EncodeToString(sum[:])
}

// RedisProbePasswordHash is what the ACL rule stores (#<hash>): SHA-256 of the probe password.
func RedisProbePasswordHash(databasePassword string) string {
	sum := sha256.Sum256([]byte(RedisProbePassword(databasePassword)))
	return hex.EncodeToString(sum[:])
}

// RedisPromotedFile marks a Redis member the panel promoted in place (FAILOVER) with the start
// token (DBStartTokenEnv) of the container it promoted, so a restart of that same container
// starts it as the primary. The agent writes it (mark_promoted) and removes it (follow); the
// member script reads it.
const RedisPromotedFile = "/data/berth-promoted"

// MySQLPromotedFile is RedisPromotedFile for a MySQL member, on its data volume. A stray file in
// the datadir is harmless to mysqld (it only scans directories; berth-start-token lives there
// too), and CLONE or a reseed replaces the directory, which clears it.
const MySQLPromotedFile = "/var/lib/mysql/berth-promoted"

// PostgresPromotedName is the file, in a Postgres member's PGDATA, that marks it as promoted in
// place (mark_promoted) with its container's start token: a restart of that container then
// starts the member as the primary instead of refusing to run it as a replica. The data
// directory's own PG_VERSION and missing standby.signal still have to agree.
const PostgresPromotedName = "berth-promoted"

// DBStartTokenEnv is a database member container's random start token, new for every container.
const DBStartTokenEnv = "BERTH_START_TOKEN"
