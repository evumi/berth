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
