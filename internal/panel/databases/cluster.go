package databases

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Clustered databases (Postgres, MySQL, Redis, MongoDB) run as members: a primary and up to
// MaxMembers-1 replicas, each with its own volume on its own node. Clients never dial a member
// directly; they dial the database slug, which is served by:
//
//   - Postgres: PgBouncer (transaction pooling), paused during a switchover so queries wait
//     instead of failing;
//   - MySQL: ProxySQL, which holds queries while its writer hostgroup has no server;
//   - Redis: HAProxy that sends clients to the member reporting role:master;
//   - MongoDB: no proxy; the slug is a seed and the driver follows the replica set.
//
// Members are reached by their member alias (MemberAlias) on the environment network, through
// the east-west proxy when they run on another node.
//
// The containers start through constant scripts: the script text never contains user input;
// the member, role and primary come in as BERTH_* variables, the credentials as the database's
// own variables (expanded at run time, so no password is in a command the service API shows).
// Member scripts re-enter the image entrypoint so the server still drops root and owns its data.

// MongoReplicaKey is the variable holding the key MongoDB members authenticate each other with
// (a keyfile: 64 base64-alphabet characters). Not a connection credential, so never revealed.
const MongoReplicaKey = "MONGO_REPLICA_KEY"

// PitrMaxSlotWALKeepMB is max_slot_wal_keep_size of every PostgreSQL member (docs/proposals/
// database-pitr.md 2.2): how much WAL a stalled archive may make the primary keep.
const PitrMaxSlotWALKeepMB = 4096

// MaxMembers bounds a cluster: one primary and four replicas.
const MaxMembers = 5

// ProxyMember is Instance.Member of a database's proxy instances (they run no member).
const ProxyMember = -1

// Environment variables a member container is started with (never secrets).
const (
	EnvMember      = "BERTH_MEMBER"       // ordinal
	EnvRole        = "BERTH_ROLE"         // primary | replica
	EnvPrimaryHost = "BERTH_PRIMARY_HOST" // member alias of the primary (replicas)
	EnvMemberHost  = "BERTH_MEMBER_HOST"  // own member alias
	EnvReseed      = "BERTH_RESEED"       // "1": discard the data and copy it from the primary
	// EnvStartToken is new for every container the panel creates for a Postgres member. The
	// member script records it in PGDATA, so a restart of the same container (Docker's
	// on-failure policy) is told apart from a start the panel asked for: only the latter may
	// reseed or demote a data directory (postgresMemberScript).
	EnvStartToken = core.DBStartTokenEnv
	// EnvPGDATA is panel-owned for Postgres members: the catalog version decides where the data
	// lives, never the image or a service variable.
	EnvPGDATA = "PGDATA"
)

// Clustered reports whether kind runs as members with replication.
func Clustered(kind string) bool {
	switch kind {
	case "postgres", "mysql", "redis", "mongodb":
		return true
	}
	return false
}

// IsCluster reports whether svc is a clustered database.
func IsCluster(svc *core.Service) bool {
	// Platform databases own their startup command, ACLs and persistent-volume lifecycle.
	// In particular, project Valkey must not run the standalone Redis member script.
	return IsDatabase(svc) && svc.Platform == "" && Clustered(svc.Source.DatabaseKind)
}

// Replicated reports whether svc deploys, fails over and is backed up as cluster members.
// Unlike IsCluster it includes a project Valkey its owner gave more than one member and a
// project D2 database with more than one replica; with one, both keep their own command.
// User-facing database APIs keep using IsCluster.
func Replicated(svc *core.Service) bool {
	switch svc.Platform {
	case core.PlatformValkey:
		return IsDatabase(svc) && svc.Source.DatabaseKind == "redis" && svc.Replicas > 1
	case core.PlatformD2:
		return ReplicatedD2(svc)
	}
	return IsCluster(svc)
}

// UsesProxy reports whether clients of kind reach the primary through proxy instances.
func UsesProxy(kind string) bool { return Clustered(kind) && kind != "mongodb" }

// MemberInstance is the running member container of a clustered database a client command
// runs in (proxies have neither a database client nor data): the primary's, or with
// core.DBReplica a replica's, falling back to the primary when no replica runs. A database
// not yet deployed as a cluster runs as member 0. nil when no member runs.
func MemberInstance(ctx context.Context, os store.OrgStore, svc *core.Service, envID string, want core.DBRole) (*core.Instance, error) {
	return MemberInstanceOn(ctx, os, svc, envID, want, nil)
}

// MemberInstanceOn is MemberInstance that passes over replicas on nodes reachable rejects (a
// node that is offline); nil reachable accepts every node. Members waiting to be copied again
// (DBSyncing) are never returned: their data may have diverged.
func MemberInstanceOn(ctx context.Context, os store.OrgStore, svc *core.Service, envID string, want core.DBRole, reachable func(nodeID string) bool) (*core.Instance, error) {
	ms, err := os.DBMembers(ctx, svc.ID, envID)
	if err != nil {
		return nil, err
	}
	// No members yet: the database still runs as the single copy it was before clustering.
	role := map[int]core.DBRole{}
	if len(ms) == 0 {
		role[0] = core.DBPrimary
	}
	for _, m := range ms {
		role[m.Ordinal] = m.Role
	}
	insts, err := os.ServiceInstances(ctx, svc.ID, envID)
	if err != nil {
		return nil, err
	}
	var primary *core.Instance
	for i := range insts {
		in := &insts[i]
		if in.Member == ProxyMember || in.State != core.InstanceHealthy || in.ContainerID == "" || in.NodeID == "" {
			continue
		}
		switch role[in.Member] {
		case core.DBPrimary:
			if primary == nil {
				primary = in
			}
		case core.DBReplica:
			if want == core.DBReplica && (reachable == nil || reachable(in.NodeID)) {
				return in, nil
			}
		}
	}
	return primary, nil
}

// MemberAlias is the network alias of member ordinal. Slugs never contain "--", so it cannot
// collide with another service's slug.
func MemberAlias(slug string, ordinal int) string { return slug + "--m" + strconv.Itoa(ordinal) }

// MemberVolume is the volume name of member ordinal for the service volume name. Member 0 keeps
// the name a single-copy database had, so existing data is its data.
func MemberVolume(name string, ordinal int) string {
	if ordinal <= 0 {
		return name
	}
	return name + "-m" + strconv.Itoa(ordinal)
}

// MemberEnv is what a member container gets on top of the service variables.
func MemberEnv(slug string, ordinal int, role core.DBRole, primary int, reseed bool) map[string]string {
	r := "replica"
	if role == core.DBPrimary {
		r = "primary"
	}
	env := map[string]string{
		EnvMember:     strconv.Itoa(ordinal),
		EnvRole:       r,
		EnvMemberHost: MemberAlias(slug, ordinal),
	}
	if role != core.DBPrimary {
		env[EnvPrimaryHost] = MemberAlias(slug, primary)
	}
	if reseed {
		env[EnvReseed] = "1"
	}
	return env
}

// EnvMinReplicas makes a Redis primary refuse writes while fewer replicas are connected.
const EnvMinReplicas = "BERTH_MIN_REPLICAS"

// QuorumEnv is set on members of a cluster of three or more Redis members: a primary that does
// not reach a majority of the members (a partition that leaves it running while a replica is
// promoted on the other side) stops accepting writes instead of becoming a second primary.
// Smaller clusters keep accepting writes with no replica, as before.
func QuorumEnv(kind string, members int) map[string]string {
	n := WriteQuorum(kind, members)
	if n == 0 {
		return nil
	}
	return map[string]string{EnvMinReplicas: strconv.Itoa(n)}
}

// WriteQuorum is how many replicas must hold a write besides the primary for it to be on a
// majority of the members: 1 of 3, 2 of 5. 0 below three members or for other kinds.
func WriteQuorum(kind string, members int) int {
	if kind != "redis" || members < 3 {
		return 0
	}
	return members / 2
}

// CheckMemberCount refuses a Redis member count that is even: it adds no write quorum
// (QuorumEnv), so a primary cut off from its replicas keeps writing. Only a new count is
// checked; a cluster that already runs two members keeps deploying and upgrading as it is.
func CheckMemberCount(cur, next *core.Service) error {
	// Its members' volumes hold replicas' copies, and a single D2 runs the image's own
	// standalone server on member 0's volume: going back to one could serve stale data.
	if cur != nil && ReplicatedD2(cur) && next.Replicas == 1 && next.Platform == core.PlatformD2 {
		return fmt.Errorf("a D2 database with replicas cannot go back to one member; keep at least 2: %w", core.ErrInvalid)
	}
	if next.Source.Type != core.SourceDatabase || next.Source.DatabaseKind != "redis" || next.Replicas < 2 || next.Replicas%2 == 1 {
		return nil
	}
	if cur != nil && cur.Replicas == next.Replicas {
		return nil
	}
	return fmt.Errorf("Redis runs one member or an odd number (3 or 5), so a primary cut off from its replicas stops accepting writes: %w", core.ErrInvalid)
}

// MaxOrdinal bounds member ordinals (new members take the lowest free one). Proxies list every
// ordinal below it up front, so adding or removing a member never restarts a proxy (which
// would drop its clients' connections); aliases without a member just do not resolve.
const MaxOrdinal = 2 * MaxMembers

const PostgresPoolModeEnv = "BERTH_PG_POOL_MODE"

// PostgresMajorEnv tells the PgBouncer script the managed database's PostgreSQL major version:
// the script tracks search_path only from 18 (see pgbouncerTemplate). It is not part of the
// configuration hash; an unknown or unparsable version reads as 0, which never tracks it.
const PostgresMajorEnv = "BERTH_PG_MAJOR"

// PostgresMajor is the PostgreSQL major version svc runs, 0 when unknown.
func PostgresMajor(svc *core.Service) int {
	if svc.Source.DatabaseKind != "postgres" {
		return 0
	}
	v, ok := VersionOf(svc)
	if !ok {
		return 0
	}
	n, err := strconv.Atoi(v.ID)
	if err != nil {
		return 0
	}
	return n
}

// ValidatePoolMode keeps the setting limited to PostgreSQL's supported pooling modes.
func ValidatePoolMode(kind, mode string) error {
	if mode == "" {
		return nil
	}
	if kind != "postgres" || (mode != "transaction" && mode != "session") {
		return fmt.Errorf("database_pool_mode must be transaction or session and is only supported for postgres")
	}
	return nil
}

func PostgresPoolMode(svc *core.Service) string {
	if svc.Source.DatabasePoolMode == "session" {
		return "session"
	}
	return "transaction"
}

// ServiceProxyConfigVersion also detects a change in the desired PostgreSQL pooling mode.
func ServiceProxyConfigVersion(svc *core.Service) string {
	if svc.Source.DatabaseKind == "postgres" && PostgresPoolMode(svc) == "session" {
		return pgbouncerConfig + " session"
	}
	return ProxyConfigVersion(svc.Source.DatabaseKind)
}

// compatiblePgBouncerConfigs are earlier PgBouncer script versions a running proxy may keep:
// they differ from the current script only where a new container is not needed (v0.2.1 ran
// PgBouncer itself as PID 1, which does not reap; the agent no longer leaves it periodic
// orphans). Such a proxy is replaced only when it is replaced anyway, so the upgrade closes no
// client connection; containers started from now on get the current script.
//
// f810632fbc7a is the script of the releases before search_path/IntervalStyle tracking. It serves read entries (<db>_ro, <user>_ro) exactly as the current script
// does, and the read-route pass (deploy/readroute.go) skips a proxy that is not "current": were
// it missing here, every existing cluster would stop repointing its read entry at a replica
// that fell behind or went away until its database was redeployed, which also drops the
// clients. What that proxy lacks is only the extra tracked parameters (a client's search_path
// from "options" on PostgreSQL 18, IntervalStyle on the server connection a statement lands on).
var compatiblePgBouncerConfigs = []string{
	"# berth-postgres-proxy 3a68738aa46c",
	"# berth-postgres-proxy f810632fbc7a",
}

// compatibleProxySQLConfigs are earlier ProxySQL script versions, kept for the same reason; they
// route read entries the same way. 484751ee0ddb (the releases before this one) lacks the watcher
// that parks member slots whose name does not resolve yet: ProxySQL keeps health-checking an
// unresolvable name, as it always did, until the proxy is replaced.
var compatibleProxySQLConfigs = []string{
	"# berth-mysql-proxy 484751ee0ddb",
}

// ProxyConfigCurrent reports whether a proxy that reports the configuration version got
// (proxy_config) serves svc as it is configured: the current version, or a compatible earlier
// one with the same pooling mode.
func ProxyConfigCurrent(svc *core.Service, got string) bool {
	want := ServiceProxyConfigVersion(svc)
	if got == want {
		return true
	}
	if got == "" {
		return false
	}
	switch svc.Source.DatabaseKind {
	case "postgres":
		mode := strings.TrimPrefix(want, pgbouncerConfig) // "" or " session"
		for _, c := range compatiblePgBouncerConfigs {
			if got == c+mode {
				return true
			}
		}
	case "mysql":
		return slices.Contains(compatibleProxySQLConfigs, got)
	}
	return false
}

// ProxyEnv is what a proxy container gets on top of the service variables. The primary only
// seeds PgBouncer's first configuration: later switchovers rewrite it in the container.
func ProxyEnv(slug string, primary int) map[string]string {
	return map[string]string{
		"BERTH_SLUG":        slug,
		EnvPrimaryHost:      MemberAlias(slug, primary),
		"BERTH_MAX_ORDINAL": strconv.Itoa(MaxOrdinal),
	}
}

// postgresMemberScript prepares the data directory and starts Postgres:
//   - a replica with no data copies the primary (pg_basebackup) and starts as a standby;
//   - BERTH_RESEED discards a replica's data first (it diverged from the primary);
//   - every member accepts replication connections with the database password;
//   - a replica's primary_conninfo names the primary it was started for. It lives in
//     postgresql.auto.conf, not on the command line (which would override it), so the agent
//     repoints a running replica with ALTER SYSTEM, and a restart of the same container keeps
//     what the agent set (only a new container takes BERTH_PRIMARY_HOST); the password comes
//     from PGPASSWORD;
//   - a primary drops standby.signal: the panel's member roles are the source of truth.
//
// A data directory with berth-restore/target is a point-in-time restore (internal/agent/pitr
// builds the volume): the first start arms recovery.signal, and while recovery has not ended
// every start passes the fixed restore_command (a local copy from berth-restore/wal) and the
// target, which the script re-checks against a strict UTC timestamp before it uses it. Once
// PostgreSQL promoted itself the signal is gone and the settings are not passed again, even
// if berth-restore/ is still there; the agent deletes it when the restore is finished.
//
// max_slot_wal_keep_size bounds what the PITR archiver's replication slot may make this
// server keep: an archive that stalls costs the archive a gap, never the database its disk.
//
// wal_log_hints keeps pg_rewind possible after an unclean switchover; hot_standby_feedback
// keeps a backup's long pg_dump on a replica from being cancelled by the primary's vacuum.
//
// PGDATA is the volume's mount point up to PostgreSQL 17 and cannot be removed itself (EBUSY),
// so wipe empties it instead.
//
// A member promoted in place by a forced promotion (the primary's node is lost) keeps its
// replica container: the panel writes this container's start token to berth-promoted in PGDATA
// (control op mark_promoted), and a restart of the same container then starts it as the primary
// instead of refusing. Another token (a new container) ignores the file.
//
// The role comes from the container's environment, which a restart of the same container
// (Docker's on-failure policy) keeps even after the panel promoted the member in place. So a
// data directory that is a primary (PG_VERSION without standby.signal; pg_promote removes the
// signal) is demoted or wiped only on a start the panel asked for: BERTH_START_TOKEN differs
// from the token the last start recorded in PGDATA. A restart refuses instead of turning the
// live primary into a standby or emptying it. BERTH_RESEED is one-shot the same way.
var postgresMemberScript = `set -eu
export PGPASSWORD="$POSTGRES_PASSWORD"
hba='host replication all all scram-sha-256'
wipe() { mkdir -p "$PGDATA"; find "$PGDATA" -mindepth 1 -maxdepth 1 -exec rm -rf {} +; }
tokenf="$PGDATA/berth-start-token"
token="${BERTH_START_TOKEN:-}"
asked=0
if [ -n "$token" ] && [ "$(cat "$tokenf" 2>/dev/null || true)" != "$token" ]; then asked=1; fi
mkdir -p /docker-entrypoint-initdb.d
printf '%s\n' "grep -qxF '$hba' \"\$PGDATA/pg_hba.conf\" || echo '$hba' >> \"\$PGDATA/pg_hba.conf\"" > /docker-entrypoint-initdb.d/00-berth-replication.sh
promoted=0
if [ "$BERTH_ROLE" = replica ] && [ "$asked" != 1 ] && [ -n "$token" ] && [ -s "$PGDATA/PG_VERSION" ] && [ ! -e "$PGDATA/standby.signal" ] && [ "$(cat "$PGDATA/berth-promoted" 2>/dev/null || true)" = "$token" ]; then
	echo "berth: the panel promoted this member in place; starting it as the primary"
	promoted=1
fi
if [ "$BERTH_ROLE" = replica ] && [ "$promoted" != 1 ]; then
	if [ -s "$PGDATA/PG_VERSION" ] && [ ! -e "$PGDATA/standby.signal" ] && [ "$asked" != 1 ]; then
		echo "berth: refusing to start as a replica: $PGDATA holds a primary (it was promoted) and this restart was not requested by the panel; nothing was changed. Deploy the database to settle the member roles." >&2
		exit 1
	fi
	if [ "${BERTH_RESEED:-}" = 1 ] && { [ "$asked" = 1 ] || [ -z "$token" ]; }; then
		echo "berth: discarding this replica's data to copy the primary again"; wipe
	fi
	if [ ! -s "$PGDATA/PG_VERSION" ]; then
		wipe
		until pg_basebackup -h "$BERTH_PRIMARY_HOST" -p 5432 -U "$POSTGRES_USER" -D "$PGDATA" -X stream -c fast -w; do
			echo "berth: waiting for the primary $BERTH_PRIMARY_HOST to copy its data"; wipe; sleep 3
		done
	fi
	case "$POSTGRES_USER" in ''|*[!A-Za-z0-9_.-]*) echo "invalid POSTGRES_USER" >&2; exit 1 ;; esac
	sed -i '/ # berth-fence$/d' "$PGDATA/pg_hba.conf"
	touch "$PGDATA/standby.signal"
	conf="$PGDATA/postgresql.auto.conf"
	touch "$conf"
	# A restart of this container keeps the primary the agent last repointed it at (follow): the
	# environment names the primary of the deployment that created it, which a switchover or a
	# forced promotion has since changed.
	if [ "$asked" = 1 ] || ! grep -q '^primary_conninfo' "$conf"; then
		sed -i '/^primary_conninfo/d' "$conf"
		printf "primary_conninfo = 'host=%s port=5432 user=%s application_name=m%s'\n" "$BERTH_PRIMARY_HOST" "$POSTGRES_USER" "$BERTH_MEMBER" >> "$conf"
	fi
	chown -R postgres:postgres "$PGDATA"; chmod 700 "$PGDATA"
elif [ -s "$PGDATA/PG_VERSION" ]; then
	rm -f "$PGDATA/standby.signal"
fi
if [ -n "$token" ] && [ -s "$PGDATA/PG_VERSION" ]; then
	printf '%s\n' "$token" > "$tokenf"; chown postgres:postgres "$tokenf" 2>/dev/null || true
fi
if [ -s "$PGDATA/pg_hba.conf" ]; then grep -qxF "$hba" "$PGDATA/pg_hba.conf" || echo "$hba" >> "$PGDATA/pg_hba.conf"; fi
rdir="$PGDATA/berth-restore"
set --
if [ "$BERTH_ROLE" != replica ] && [ -s "$PGDATA/PG_VERSION" ] && [ -f "$rdir/target" ]; then
	target=$(cat "$rdir/target")
	if ! printf '%s' "$target" | grep -Eq '^[0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,6})?\+00$'; then
		echo "berth: refusing to start: the recovery target in $rdir/target is not a UTC timestamp" >&2
		exit 1
	fi
	if [ ! -e "$rdir/started" ]; then touch "$rdir/started" "$PGDATA/recovery.signal"; fi
	if [ -e "$PGDATA/recovery.signal" ]; then
		rm -f "$PGDATA/standby.signal"
		if [ -f "$PGDATA/postgresql.auto.conf" ]; then sed -i '/^primary_conninfo/d' "$PGDATA/postgresql.auto.conf"; fi
		echo "berth: restoring this database to $target"
		set -- -c "restore_command=cp $rdir/wal/%f %p" -c "recovery_target_time=$target" -c recovery_target_action=promote -c recovery_target_inclusive=true
	fi
	chown -R postgres:postgres "$PGDATA"; chmod 700 "$PGDATA"
fi
exec docker-entrypoint.sh postgres -c wal_log_hints=on -c hot_standby=on -c max_wal_senders=16 -c wal_keep_size=1024 \
	-c max_slot_wal_keep_size=` + strconv.Itoa(PitrMaxSlotWALKeepMB) + ` -c recovery_target_timeline=latest -c hot_standby_feedback=on "$@"`

// mysqlMemberScript starts MySQL with GTIDs (replicas join with CLONE and auto-positioning,
// driven by the agent) and a server id per member. BERTH_RESEED empties the data directory: the
// image initialises a fresh server, which the panel then clones from the primary.
//
// CLONE ends with a server restart, which mysqld only does under a supervisor
// (MYSQLD_PARENT_PID; exit code 16 asks for the restart), so the script is that supervisor and
// forwards docker stop's SIGTERM for a clean shutdown.
//
// Every existing data directory starts fenced, regardless of persisted role flags copied by
// CLONE. Only an explicit panel control operation makes the confirmed primary writable.
// Fresh directories cannot use super_read_only until image initialization has finished.
//
// BERTH_RESEED is one-shot (ReseedGuard). The start token is recorded only once the image has
// initialized the directory (MySQL refuses to initialize a non-empty one): by a watcher on the
// first start, and before every restart of the supervisor loop (CLONE replaces the directory).
//
// A member promoted in place keeps its replica container: recreating it to say
// BERTH_ROLE=primary would hold writes for the ~20 s MySQL takes to start under gVisor. The
// panel writes this container's start token to core.MySQLPromotedFile instead (control op
// mark_promoted), so a restart of the same container (an OOM kill) starts it writable, as the
// primary. Another token (a new container) drops the file; fence, follow and clone remove it.
var mysqlMemberScript = `set -eu
` + ReseedGuard("/var/lib/mysql") + `if [ "$reseed" = 1 ]; then echo "berth: discarding this replica's data to copy the primary again"; rm -rf /var/lib/mysql/* /var/lib/mysql/.[!.]* 2>/dev/null || true; fi
if [ -n "$token" ]; then (until [ -d /var/lib/mysql/mysql ]; do sleep 1; done; printf '%s\n' "$token" > "$tokenf") & fi
ro=ON
pid=
trap 'if [ -n "$pid" ]; then kill -TERM "$pid" 2>/dev/null; wait "$pid"; fi; exit 0' TERM INT
while :; do
	ro=ON
	super=OFF
	promoted=0
	if [ -d /var/lib/mysql/mysql ]; then super=ON; fi
	if [ -f ` + core.MySQLPromotedFile + ` ]; then
		if [ "$super" = ON ] && [ -n "$token" ] && [ "$(cat ` + core.MySQLPromotedFile + `)" = "$token" ]; then
			promoted=1
			echo "berth: the panel promoted this member in place; starting it as the primary"
		else rm -f ` + core.MySQLPromotedFile + `; fi
	fi
	if [ "$super" = ON ]; then ` + recordStartToken + `; fi
	if [ "$promoted" = 1 ]; then ro=OFF; super=OFF; fi
	MYSQLD_PARENT_PID=$$ docker-entrypoint.sh mysqld --server-id=$((BERTH_MEMBER + 1)) --gtid-mode=ON --enforce-gtid-consistency=ON \
		--report-host="$BERTH_MEMBER_HOST" --plugin-load-add=mysql_clone.so --persisted-globals-load=OFF --read-only="$ro" --super-read-only="$super" &
	pid=$!
	rc=0; wait "$pid" || rc=$?
	[ "$rc" -eq 16 ] || exit "$rc"
done`

// redisMemberScript starts Redis; a replica follows the primary from its first start. Members
// announce their alias, which FAILOVER TO names the new primary by. Each member also has the
// agents' forwarder probe user (core.RedisProbeUser: ROLE and PING only), whose password is
// derived from REDIS_PASSWORD exactly like core.RedisProbePassword; the file stores only its
// SHA-256 (core.RedisProbePasswordHash), never a plaintext probe password.
//
// BERTH_RESEED is one-shot (ReseedGuard): a Docker restart of a reseeded replica, which the
// panel may have promoted in place since, keeps its data.
//
// A member promoted in place (FAILOVER) keeps its replica container: restarting it to say
// BERTH_ROLE=primary would refuse writes for seconds, and HAProxy cannot hold them. The panel
// writes this container's start token to core.RedisPromotedFile instead (control op mark_promoted),
// so a Docker restart of the same container (an OOM kill) starts it as the primary; a new
// container (another token) drops the file, and repointing the member (follow) clears it.
var redisMemberScript = `set -eu
umask 077
cfg=/data/berth-redis.conf
nl='
'
cr=$(printf '\r')
case "${REDIS_PASSWORD:-}" in *"$nl"*|*"$cr"*) echo "invalid control character in REDIS_PASSWORD" >&2; exit 1 ;; esac
esc() { printf '%s' "$1" | sed 's/\\/\\\\/g; s/"/\\"/g'; }
` + ReseedGuard("/data") + `if [ "$reseed" = 1 ]; then echo "berth: discarding this replica's data to copy the primary again"; rm -rf /data/*; fi
` + recordStartToken + `
role=$BERTH_ROLE
if [ -f ` + core.RedisPromotedFile + ` ]; then
	if [ -n "$token" ] && [ "$(cat ` + core.RedisPromotedFile + `)" = "$token" ]; then
		role=primary
		echo "berth: the panel promoted this member in place; starting it as the primary"
	else rm -f ` + core.RedisPromotedFile + `; fi
fi
printf 'appendonly yes\nrequirepass "%s"\nmasterauth "%s"\nreplica-announce-ip %s\n' "$(esc "$REDIS_PASSWORD")" "$(esc "$REDIS_PASSWORD")" "$BERTH_MEMBER_HOST" > "$cfg"
p=$(printf 'berth-probe:%s' "$REDIS_PASSWORD" | sha256sum | cut -c1-64)
h=$(printf '%s' "$p" | sha256sum | cut -c1-64)
printf 'user berth-probe on #%s -@all +role +ping\n' "$h" >> "$cfg"
if [ "$role" = replica ]; then printf 'replicaof %s 6379\n' "$BERTH_PRIMARY_HOST" >> "$cfg"; fi
case "${BERTH_MIN_REPLICAS:-}" in
'') ;;
*[!0-9]*) echo "invalid BERTH_MIN_REPLICAS" >&2; exit 1 ;;
*) printf 'min-replicas-to-write %s\nmin-replicas-max-lag 5\n' "$BERTH_MIN_REPLICAS" >> "$cfg" ;;
esac
chown redis:redis "$cfg"
exec docker-entrypoint.sh redis-server "$cfg"`

// mongoMemberScript starts mongod as a member of replica set rs0. Members authenticate to each
// other with the key in MONGO_REPLICA_KEY (written to a file only mongod can read). The agent
// initiates the set and adds members. BERTH_RESEED is one-shot (ReseedGuard).
var mongoMemberScript = `set -eu
` + ReseedGuard("/data/db") + `if [ "$reseed" = 1 ]; then echo "berth: discarding this replica's data to copy the primary again"; rm -rf /data/db/*; fi
` + recordStartToken + `
umask 077
printf '%s' "$MONGO_REPLICA_KEY" > /etc/berth-mongo.key
chown mongodb:mongodb /etc/berth-mongo.key 2>/dev/null || chown 999:999 /etc/berth-mongo.key
exec docker-entrypoint.sh mongod --replSet ` + MongoReplicaSet + ` --keyFile /etc/berth-mongo.key --bind_ip_all`

// ReseedGuard is the shell lines that set reseed=1 when this start of a replica should discard
// its data: BERTH_RESEED is set and BERTH_START_TOKEN differs from the token the last start
// recorded in dir (berth-start-token). A Docker restart of the same container (an OOM kill)
// keeps its environment, BERTH_RESEED included, but not a new token, so it never wipes again,
// even if the panel promoted the member in place since. Without a token (a container from an
// older panel) BERTH_RESEED applies as before. It also sets tokenf and token for
// recordStartToken.
func ReseedGuard(dir string) string {
	return `tokenf=` + dir + `/berth-start-token
token="${BERTH_START_TOKEN:-}"
reseed=0
if [ "${BERTH_ROLE:-}" = replica ] && [ "${BERTH_RESEED:-}" = 1 ]; then
	if [ -z "$token" ] || [ "$(cat "$tokenf" 2>/dev/null || true)" != "$token" ]; then reseed=1
	else echo "berth: BERTH_RESEED was applied by an earlier start of this container; keeping the data"; fi
fi
`
}

// recordStartToken records this start's token after ReseedGuard (and any wipe).
const recordStartToken = `if [ -n "$token" ]; then printf '%s\n' "$token" > "$tokenf"; fi`

// RecordStartToken is recordStartToken for scripts outside this package.
const RecordStartToken = recordStartToken

// valkeyMemberScript is redisMemberScript for Valkey images: they have redis-cli and
// redis-server links, but run as the valkey user and drop root only for valkey-server.
var valkeyMemberScript = strings.NewReplacer(
	"chown redis:redis ", "chown valkey:valkey ",
	"exec docker-entrypoint.sh redis-server ", "exec docker-entrypoint.sh valkey-server ",
).Replace(redisMemberScript)

// MemberCommand is the command of a member container of kind on its official image.
func MemberCommand(kind string) []string { return memberCommand(kind, kind) }

// memberCommand is MemberCommand for a catalog engine (Version.Engine), which differs from
// the kind for Valkey.
func memberCommand(kind, engine string) []string {
	if kind == "redis" && engine == "valkey" {
		return []string{"sh", "-c", valkeyMemberScript}
	}
	switch kind {
	case "postgres":
		return []string{"sh", "-c", postgresMemberScript}
	case "mysql":
		return []string{"sh", "-c", mysqlMemberScript}
	case "redis":
		return []string{"sh", "-c", redisMemberScript}
	case "mongodb":
		return []string{"sh", "-c", mongoMemberScript}
	}
	return nil
}

// MemberCommandFor is the member command of svc. A project Valkey's own start script already
// takes the member variables (it keeps its ACL file and memory limit), so it is kept.
func MemberCommandFor(svc *core.Service) []string {
	switch {
	case svc.Platform == core.PlatformValkey:
		return svc.Command
	case ReplicatedD2(svc):
		return []string{"sh", "-c", libsqlMemberScript}
	}
	engine := svc.Source.DatabaseKind
	if v, ok := VersionOf(svc); ok {
		engine = v.Engine
	}
	return memberCommand(svc.Source.DatabaseKind, engine)
}

// StartsPromotedInPlace reports whether svc's member command reads core.RedisPromotedFile, so a
// member promoted in place (mark_promoted) survives a restart of its container as the primary.
// The Redis member script always does; a project Valkey keeps the command it was created or last
// resized with, which older panels wrote without it.
func StartsPromotedInPlace(svc *core.Service) bool {
	if svc.Platform != core.PlatformValkey {
		return true
	}
	return slices.ContainsFunc(svc.Command, func(a string) bool { return strings.Contains(a, core.RedisPromotedFile) })
}

// Proxy images, pinned by multi-arch index digest.
const (
	PgBouncerImage = core.PgBouncerImage
	ProxySQLImage  = core.ProxySQLImage
	// The east-west proxy's HAProxy (internal/agent/eastwest.DefaultImage).
	HAProxyImage = core.HAProxyImage
)

// ExternalTLSDir is where the proxy that publishes a database's external port gets its TLS
// certificate and key (RunContainer files); the proxy scripts start a TLS-only listener when
// they are present.
const (
	ExternalTLSDir  = "/etc/berth-tls/"
	externalTLSData = "/etc/berth-tls"
)

// ExternalTLSPort is the container port of kind's TLS-only external listener (0: none). The
// external port is published there, never on the plaintext port internal clients use.
func ExternalTLSPort(kind string) int {
	switch kind {
	case "postgres":
		return 6432
	case "mysql":
		return 3307
	case "redis":
		return 6380
	}
	return 0
}

// PgBouncerPrimaryFile holds the [databases] line naming the primary. The script writes it only
// when missing, so a proxy restarted after a switchover keeps the primary the agent set
// (DatabaseControl rewrites it, then RELOAD).
const PgBouncerPrimaryFile = "/etc/pgbouncer/berth-primary.ini"

// pgbouncerScript defaults to transaction pooling. Session mode retains the backend
// until its client disconnects and requires disconnecting clients during a primary
// switch. Protocol-level prepared
// statements are tracked (max_prepared_statements). PgBouncer computes the SCRAM exchange from
// the userlist entry; the password is in no config the database user can read. A replaced
// member keeps its alias but not its address, so DNS answers are cached for a second only.
// Roles other than the admin (a template's isolated t_* role) are looked up through
// auth_user's default auth_query, so they log in through the proxy too.
//
// With external TLS files present (the proxy that publishes the external port), a second
// PgBouncer listens on 6432 and requires TLS, in session pooling in front of the first one:
// internal clients keep the plaintext listener, the published port accepts only TLS, and
// switchovers (PAUSE, primary rewrite) stay on the first one.
//
// The shell stays PID 1 and reaps: PgBouncer never waits for children it did not start, and
// the agent's BusyBox timeout leaves its watcher process to PID 1 on every exec, so under a
// PgBouncer PID 1 each exec left a zombie (about 70 KiB of gVisor sentry memory each). The
// shell passes TERM and INT on and ignores HUP, which the agent's pkill -f external.ini also
// sends it (its own command line names that file).
const pgbouncerTemplate = `set -eu
case "${BERTH_PG_POOL_MODE:-transaction}" in
  transaction) pool_mode=transaction; mode_version= ;;
  session) pool_mode=session; mode_version=' session' ;;
  *) echo 'invalid PostgreSQL pool mode' >&2; exit 1 ;;
esac
nl='
'
cr=$(printf '\r')
no_ctl() { case "$1" in *"$nl"*|*"$cr"*) echo "invalid control character in database credential" >&2; exit 1 ;; esac; }
case "$POSTGRES_USER" in ''|*[!A-Za-z0-9_.-]*) echo "invalid POSTGRES_USER" >&2; exit 1 ;; esac
no_ctl "${POSTGRES_PASSWORD:-}"
esc() { printf '%s' "$1" | sed 's/"/""/g'; }
umask 077
printf '"%s" "%s"\n' "$(esc "$POSTGRES_USER")" "$(esc "$POSTGRES_PASSWORD")" > /etc/pgbouncer/userlist.txt
[ -f ` + PgBouncerPrimaryFile + ` ] || printf '* = host=%s port=5432\n' "$BERTH_PRIMARY_HOST" > ` + PgBouncerPrimaryFile + `
# Until the agent's first proxy_read the read entry of the application database is the primary.
rodb=${POSTGRES_DB:-app}
case "$rodb" in *[!A-Za-z0-9_]*) rodb=app ;; esac
[ -f ` + PgBouncerReadFile + ` ] || printf '%s_ro = host=%s port=5432 dbname=%s\n' "$rodb" "$BERTH_PRIMARY_HOST" "$rodb" > ` + PgBouncerReadFile + `
# statement_timeout, idle_in_transaction_session_timeout and lock_timeout are ignored so clients
# that send them as startup parameters (slonik, some JDBC setups) can connect; the pooler does
# not apply them, so they must be set with SET or on the role instead.
# track_extra_parameters names IntervalStyle (PgBouncer's default before 1.26; from 1.26 every
# parameter PostgreSQL reports is tracked and the option only adds to that, so naming it keeps
# older images from dropping it) and, for PostgreSQL 18 or later (BERTH_PG_MAJOR), search_path.
# PostgreSQL reports search_path itself only from 18, where PgBouncer tracks it fully (options,
# startup parameter and SET in transaction pooling). PgBouncer 1.26 tracks search_path from a
# hard-coded list whatever this option says, and before 18 it cannot see the server's value: a
# client's options=-c search_path=x then reached only a brand-new server connection, while a
# reused one (reset by DISCARD ALL) kept the default because PgBouncer still believed it held x
# (1 of 50 sequential clients, every new backend of 50 parallel ones, on 17.11). So before 18
# search_path is also in ignore_startup_parameters: options and startup search_path are ignored
# consistently, and a client's own SET search_path works for its session (session pooling only:
# in transaction pooling SET of any session setting can reach other clients). Use ALTER ROLE ...
# SET search_path there. Any other parameter inside options stays ignored because options is in
# the ignore list.
pg_major=${BERTH_PG_MAJOR:-0}
case "$pg_major" in ''|*[!0-9]*) pg_major=0 ;; esac
track='IntervalStyle'
ignore='extra_float_digits,options,statement_timeout,idle_in_transaction_session_timeout,lock_timeout'
if [ "$pg_major" -ge 18 ]; then
  track='IntervalStyle, search_path'
else
  ignore="$ignore,search_path"
fi
cat > /etc/pgbouncer/pgbouncer.ini <<EOF
# @CONFIG@$mode_version
[databases]
%include ` + PgBouncerPrimaryFile + `
%include ` + PgBouncerReadFile + `
[pgbouncer]
listen_addr = 0.0.0.0
listen_port = 5432
auth_type = scram-sha-256
auth_file = /etc/pgbouncer/userlist.txt
auth_user = $POSTGRES_USER
auth_dbname = postgres
admin_users = $POSTGRES_USER
pool_mode = $pool_mode
max_client_conn = 4000
default_pool_size = 40
max_prepared_statements = 512
server_reset_query = DISCARD ALL
ignore_startup_parameters = $ignore
track_extra_parameters = $track
server_connect_timeout = 3
dns_max_ttl = 1
server_login_retry = 1
query_wait_timeout = 120
unix_socket_dir =
EOF
if [ -f ` + ExternalTLSDir + `server.key ]; then
cat > /etc/pgbouncer/external.ini <<EOF
[databases]
* = host=127.0.0.1 port=5432
[pgbouncer]
listen_addr = 0.0.0.0
listen_port = 6432
auth_type = scram-sha-256
auth_file = /etc/pgbouncer/userlist.txt
auth_user = $POSTGRES_USER
auth_dbname = postgres
pool_mode = session
max_client_conn = 1000
default_pool_size = 1000
ignore_startup_parameters = $ignore
track_extra_parameters = $track
server_connect_timeout = 3
server_login_retry = 1
unix_socket_dir =
client_tls_sslmode = require
client_tls_cert_file = ` + ExternalTLSDir + `server.crt
client_tls_key_file = ` + ExternalTLSDir + `server.key
client_tls_protocols = secure
EOF
pgbouncer /etc/pgbouncer/external.ini &
ext=$!
sleep 1
kill -0 "$ext"
fi
pgbouncer /etc/pgbouncer/pgbouncer.ini &
pid=$!
trap 'kill -TERM "$pid" 2>/dev/null || :' TERM
trap 'kill -INT "$pid" 2>/dev/null || :' INT
trap : HUP
status=0
while :; do
wait "$pid" && status=0 || status=$?
kill -0 "$pid" 2>/dev/null || break
done
exit "$status"`

// proxysqlTemplate (proxysqlScript with its version line) lists every possible member in ProxySQL. Its monitor reads read_only on each
// and keeps exactly the writable one in the writer hostgroup: while a switchover drains and
// fences the old primary and makes the new one writable, the hostgroup is empty for a moment
// and queries wait (connect_timeout_server_max) instead of failing. The admin interface (the
// agent drains a member through it) listens on loopback only, with the root password.
//
// The read user (the application user + "_ro", same password; ReadUser) has the read hostgroup
// as its default and no query rules: its queries go to the members hostgroup 30 holds, which the
// agent narrows to the replicas (proxy_read; every member until its first call). It exists in
// MySQL with SELECT on the application's database only.
//
// With external TLS files present, a second ProxySQL listens on 3307 in front of the first one
// and requires TLS of every user (use_ssl); it reads its certificate from its datadir.
const proxysqlTemplate = `set -eu
nl='
'
cr=$(printf '\r')
no_ctl() { case "$1" in *"$nl"*|*"$cr"*) echo "invalid control character in database credential" >&2; exit 1 ;; esac; }
no_ctl "${MYSQL_ROOT_PASSWORD:-}"
no_ctl "${MYSQL_USER:-}"
no_ctl "${MYSQL_PASSWORD:-}"
esc() { printf '%s' "$1" | sed 's/\\/\\\\/g; s/"/\\"/g'; }
umask 077
servers=""
i=0
while [ "$i" -lt "$BERTH_MAX_ORDINAL" ]; do
	servers="$servers{ address=\"$BERTH_SLUG--m$i\", port=3306, hostgroup=20, max_connections=1000 },"
	servers="$servers{ address=\"$BERTH_SLUG--m$i\", port=3306, hostgroup=` + proxysqlReadHG + `, max_connections=1000 },"
	i=$((i + 1))
done
# log_unhealthy_connections=false: the runtime health probe connects, reads the greeting and
# leaves without logging in, which ProxySQL logs as "Closing unhealthy client connection ...
# user 'unknown'" every probe. hostgroup_manager_verbose=0: every LOAD MYSQL SERVERS TO RUNTIME
# (the read-route refresh every few minutes, the watcher below) dumped about 125 lines of server
# tables at the default 1; 0 keeps the one-line notice.
cat > /etc/proxysql.cnf <<EOF
# @CONFIG@
datadir="/var/lib/proxysql"
admin_variables={ admin_credentials="berth:$(esc "$MYSQL_ROOT_PASSWORD")" mysql_ifaces="127.0.0.1:6032" }
mysql_variables={
	threads=2
	max_connections=4000
	interfaces="0.0.0.0:3306"
	server_version="8.4.0"
	monitor_username="root"
	monitor_password="$(esc "$MYSQL_ROOT_PASSWORD")"
	monitor_read_only_interval=500
	monitor_read_only_timeout=500
	monitor_read_only_max_timeout_count=2
	monitor_connect_interval=2000
	monitor_local_dns_cache_ttl=1000
	connect_timeout_server_max=60000
	shun_on_failures=1000
	log_unhealthy_connections=false
	hostgroup_manager_verbose=0
}
mysql_servers=( ${servers%,} )
mysql_replication_hostgroups=( { writer_hostgroup=10, reader_hostgroup=20, check_type="read_only" } )
mysql_users=(
	{ username="$(esc "$MYSQL_USER")", password="$(esc "$MYSQL_PASSWORD")", default_hostgroup=10, transaction_persistent=1 },
	{ username="root", password="$(esc "$MYSQL_ROOT_PASSWORD")", default_hostgroup=10, transaction_persistent=1 },
	{ username="$(esc "${MYSQL_USER}_ro")", password="$(esc "$MYSQL_PASSWORD")", default_hostgroup=` + proxysqlReadHG + `, transaction_persistent=1 }
)
EOF
if [ -f ` + ExternalTLSDir + `proxysql-key.pem ]; then
cat > /etc/proxysql-external.cnf <<EOF
datadir="` + externalTLSData + `"
admin_variables={ admin_credentials="berth:$(esc "$MYSQL_ROOT_PASSWORD")" mysql_ifaces="127.0.0.1:6042" }
mysql_variables={
	threads=2
	max_connections=1000
	interfaces="0.0.0.0:3307"
	server_version="8.4.0"
	have_ssl=true
	monitor_enabled=false
	connect_timeout_server_max=60000
}
mysql_servers=( { address="127.0.0.1", port=3306, hostgroup=10, max_connections=1000 } )
mysql_users=(
	{ username="$(esc "$MYSQL_USER")", password="$(esc "$MYSQL_PASSWORD")", default_hostgroup=10, transaction_persistent=1, use_ssl=1 },
	{ username="root", password="$(esc "$MYSQL_ROOT_PASSWORD")", default_hostgroup=10, transaction_persistent=1, use_ssl=1 }
)
EOF
proxysql -f --initial -c /etc/proxysql-external.cnf -D ` + externalTLSData + ` &
ext=$!
sleep 1
kill -0 "$ext"
fi
# Pre-provisioned slots whose alias has never resolved are parked OFFLINE_HARD: the monitor skips
# them (ProxySQL monitors only servers that are not OFFLINE_HARD), so a database with fewer
# members than slots does not log connect and read_only errors for names that do not exist. The
# first time an alias resolves its slot goes back ONLINE and stays so (a member that later goes
# away is handled by the monitor exactly as before). The watcher only moves slots between those
# two states, so when it cannot run (no getent or mysql client, admin not answering) every slot
# stays ONLINE, the previous behaviour. Membership changes still need no proxy restart.
# A failed sleep (a signal, memory pressure) only skips a wait: the watcher ends when the admin
# interface has not answered for good (30 passes), and whenever it ends it puts every slot it
# parked back ONLINE (EXIT trap), so a slot is never left parked with nobody to unpark it.
berth_park_missing() {
	set +e
	command -v getent >/dev/null 2>&1 || return 0
	command -v mysql >/dev/null 2>&1 || return 0
	command -v sleep >/dev/null 2>&1 || return 0
	admin() { MYSQL_PWD="$MYSQL_ROOT_PASSWORD" mysql --protocol=TCP -h 127.0.0.1 -P 6032 -uberth --connect-timeout=3 --batch --skip-column-names -e "$1"; }
	until admin 'SELECT 1' >/dev/null 2>&1; do sleep 1 || :; done
	seen=" "
	parked=" "
	berth_unpark() {
		for i in $parked; do
			admin "UPDATE mysql_servers SET status='ONLINE' WHERE hostname='$BERTH_SLUG--m$i' AND status='OFFLINE_HARD';" >/dev/null 2>&1
		done
		[ "$parked" = " " ] || admin 'LOAD MYSQL SERVERS TO RUNTIME;' >/dev/null 2>&1
	}
	trap berth_unpark EXIT
	gone=0
	while :; do
		i=0
		while [ "$i" -lt "$BERTH_MAX_ORDINAL" ]; do
			h="$BERTH_SLUG--m$i"
			case "$seen" in
			*" $i "*) ;;
			*)
				if getent hosts "$h" >/dev/null 2>&1; then
					case "$parked" in
					*" $i "*)
						if admin "UPDATE mysql_servers SET status='ONLINE' WHERE hostname='$h' AND status='OFFLINE_HARD'; LOAD MYSQL SERVERS TO RUNTIME;" >/dev/null 2>&1; then seen="$seen$i "; fi ;;
					*) seen="$seen$i " ;;
					esac
				else
					case "$parked" in
					*" $i "*) ;;
					*)
						if admin "UPDATE mysql_servers SET status='OFFLINE_HARD' WHERE hostname='$h' AND status='ONLINE'; LOAD MYSQL SERVERS TO RUNTIME;" >/dev/null 2>&1; then parked="$parked$i "; fi ;;
					esac
				fi ;;
			esac
			i=$((i + 1))
		done
		sleep 2 || :
		if admin 'SELECT 1' >/dev/null 2>&1; then gone=0; else gone=$((gone + 1)); fi
		[ "$gone" -lt 30 ] || return 0
	done
}
berth_park_missing &
exec proxysql -f --initial -c /etc/proxysql.cnf -D /var/lib/proxysql`

// AgentSearchDomain is the agent forwarder's DNS domain (vipdns.SearchDomain), which it adds to
// the search list of containers on a node it serves.
const AgentSearchDomain = "agent.berth.internal"

// haproxyRedisScript sends clients to the member reporting role:master. Members are resolved
// through the engine's DNS at run time, read from the container's resolv.conf: Docker's embedded
// resolver at 127.0.0.11, or Podman's aardvark-dns on the bridge gateway (a member that does
// not exist yet is simply down). HAProxy's resolver does not apply resolv.conf's search list,
// and Docker's embedded resolver answers a single-label name only for a container on the same
// node (it does not forward it). So where the agent forwarder serves names (resolv.conf searches
// AgentSearchDomain), each member also gets a server under that domain: the agent's DNS answers
// it with the member's virtual IP on every node. A member on the proxy's own node can therefore
// register both names (the engine's DNS answers the first, the agent's the second); both lead to
// the same member, so the duplicate costs a second check connection and nothing else. Skipping it
// would change the script and replace every running proxy, which is not worth it. A member that stops being the primary has its client
// connections closed so clients reconnect to the new one. HAProxy expands "${REDIS_PASSWORD}" itself (quoted heredoc), so the password is not
// written to the file.
//
// The demoted primary answers FAILOVER's paused writes with READONLY and keeps answering every
// later write on its connections that way until it is marked down, so detection must be fast.
// An expect that does not match waits for more data until "timeout check"; min-recv makes the
// first 40 bytes of the INFO reply conclusive (HAProxy clears its input before each send, and
// the role line ends by byte 33), and the pipelined QUIT closes the check connection cleanly.
// Checks run every 200ms; fall 2 keeps one slow answer from dropping a healthy primary's
// sessions. A demotion fails the expect at once, so "timeout check" only bounds a stalled
// member: it is 3s because a proxy on another node reaches the primary through the mesh, where
// a healthy check already takes ~500ms and 1s timed out several times an hour. The first line carries a version (proxyConfigLine) that the panel reads back.
// With the external TLS certificate present, a TLS-only frontend on 6380 serves the published
// port.
//
// No client or server idle timeout: an idle SUBSCRIBE or BLPOP k 0 stays open as long as both
// ends do. TCP keepalive on both legs (idle 30s, then every 10s, 3 probes) reclaims a peer that
// vanished without a FIN within about a minute, so Redis drops the dead subscriber.
//
// The read port (RedisReadPort, REDIS_READ_URL) balances over the replicas whose link to the
// primary is up and falls back to the primary when none is: the same entry the agent forwarder
// serves, without its lag threshold, for databases that keep HAProxy (a Podman node, an agent
// without the forwarder). Before it, the read URL of such a database was refused.
//
// In forwarder mode (ARCHITECTURE §11 "Agent forwarder") no such proxy runs: the agents forward
// the slug and the dataplane of the external-port node serves the TLS port.
const haproxyRedisTemplate = `set -eu
nl='
'
cr=$(printf '\r')
case "${REDIS_PASSWORD:-}" in *"$nl"*|*"$cr"*|*\"*) echo "invalid character in REDIS_PASSWORD" >&2; exit 1 ;; esac
cfg=/tmp/haproxy.cfg
cat > $cfg <<'EOF'
# @CONFIG@
global
	maxconn 20000
resolvers docker
	parse-resolv-conf
	hold valid 2s
defaults
	mode tcp
	timeout connect 2s
	timeout check 3s
	option clitcpka
	option srvtcpka
	clitcpka-idle 30s
	clitcpka-intvl 10s
	clitcpka-cnt 3
	srvtcpka-idle 30s
	srvtcpka-intvl 10s
	srvtcpka-cnt 3
	default-server init-addr none resolvers docker inter 200ms fall 2 rise 1 on-marked-down shutdown-sessions
frontend redis
	bind :6379
	default_backend primary
frontend redis_read
	bind :6381
	use_backend replicas if { nbsrv(replicas) gt 0 }
	default_backend primary
backend primary
	option tcp-check
	tcp-check connect
	tcp-check send "AUTH ${REDIS_PASSWORD}\r\n"
	tcp-check expect string +OK
	tcp-check send "INFO replication\r\nQUIT\r\n"
	tcp-check expect min-recv 40 string role:master
EOF
agent=
while read -r key rest; do
	if [ "$key" = search ]; then
		case " $rest " in *" ` + AgentSearchDomain + ` "*) agent=1 ;; esac
	fi
done < /etc/resolv.conf || :
servers() {
	i=0
	while [ "$i" -lt "$BERTH_MAX_ORDINAL" ]; do
		printf '\tserver m%s %s--m%s:6379 check\n' "$i" "$BERTH_SLUG" "$i" >> $cfg
		if [ -n "$agent" ]; then
			printf '\tserver m%sa %s--m%s.` + AgentSearchDomain + `:6379 check\n' "$i" "$BERTH_SLUG" "$i" >> $cfg
		fi
		i=$((i + 1))
	done
}
servers
cat >> $cfg <<'EOF'
backend replicas
	balance roundrobin
	option tcp-check
	tcp-check connect
	tcp-check send "AUTH ${REDIS_PASSWORD}\r\n"
	tcp-check expect string +OK
	tcp-check send "INFO replication\r\nQUIT\r\n"
	tcp-check expect string role:slave
	tcp-check expect string master_link_status:up
EOF
servers
if [ -f ` + ExternalTLSDir + `server.pem ]; then
	printf 'frontend external_tls\n\tbind :6380 ssl crt ` + ExternalTLSDir + `server.pem ssl-min-ver TLSv1.2\n\tdefault_backend primary\n' >> $cfg
fi
exec haproxy -W -db -f $cfg`

// Running proxies are reused across deployments, so the configuration's first line names a hash
// of the script that wrote it; the panel reads it back (control op proxy_config) and replaces a
// proxy whose script changed since. Hashing the template means no edit can forget a bump.
var (
	redisProxyConfig   = proxyConfigLine("redis", haproxyRedisTemplate)
	haproxyRedisScript = strings.Replace(haproxyRedisTemplate, "# @CONFIG@", redisProxyConfig, 1)
	pgbouncerConfig    = proxyConfigLine("postgres", pgbouncerTemplate)
	pgbouncerScript    = strings.Replace(pgbouncerTemplate, "# @CONFIG@", pgbouncerConfig, 1)
	mysqlProxyConfig   = proxyConfigLine("mysql", proxysqlTemplate)
	proxysqlScript     = strings.Replace(proxysqlTemplate, "# @CONFIG@", mysqlProxyConfig, 1)
)

func proxyConfigLine(kind, template string) string {
	sum := sha256.Sum256([]byte(template))
	return "# berth-" + kind + "-proxy " + hex.EncodeToString(sum[:6])
}

// ProxyConfigVersion is what a current proxy of kind reports to proxy_config, or "" when kind's
// proxies cannot report one.
func ProxyConfigVersion(kind string) string {
	switch kind {
	case "redis":
		return redisProxyConfig
	case "postgres":
		return pgbouncerConfig
	case "mysql":
		return mysqlProxyConfig
	}
	return ""
}

// ProxyResources are the reservation (CPURequestMilli, MemoryRequestMB: what placement and the
// capacity view count) and the hard limits (CPUMilli, MemoryMB: the container's) of kind's proxy
// containers. Measured with the pinned images and Berth's scripts (ARCHITECTURE §16b
// "Proxy resources"): PgBouncer 9 MB RSS idle, 25 MB at 2000 clients (cgroup peak 37 MB), one
// core at most (single-threaded); HAProxy 36 MB idle, 68 MB at 2000 clients; ProxySQL 32 MB and
// about 110m CPU idle (its monitor), 61 MB at 500 and 122 MB at 2000 clients. The reservation
// covers the idle footprint with a margin, the limit the measured peak with clear headroom.
func ProxyResources(kind string) core.Resources {
	switch kind {
	case "postgres":
		return core.Resources{CPURequestMilli: 50, CPUMilli: 1000, MemoryRequestMB: 32, MemoryMB: 128}
	case "mysql":
		return core.Resources{CPURequestMilli: 150, CPUMilli: 1000, MemoryRequestMB: 64, MemoryMB: 384}
	}
	return core.Resources{CPURequestMilli: 50, CPUMilli: 1000, MemoryRequestMB: 48, MemoryMB: 256} // HAProxy
}

// ProxyAllocation is what a running proxy instance of svc reserves on its node: the current
// ProxyResources of its kind, whatever it was created with, so lowering the reservation needs
// no proxy to be recreated (its container keeps its old limits until its next replacement).
// ok is false for any other instance.
func ProxyAllocation(inst core.Instance, svc *core.Service) (core.Resources, bool) {
	if inst.Member != ProxyMember || svc == nil || !IsDatabase(svc) || !UsesProxy(svc.Source.DatabaseKind) {
		return core.Resources{}, false
	}
	r := ProxyResources(svc.Source.DatabaseKind)
	if inst.Resources != nil {
		r.CPUMilli, r.MemoryMB = inst.Resources.CPUMilli, inst.Resources.MemoryMB // the limits it runs with
	}
	return r, true
}

// ProxyImage is the image of kind's proxy instances ("" when clients dial members directly).
func ProxyImage(kind string) string {
	switch kind {
	case "postgres":
		return PgBouncerImage
	case "mysql":
		return ProxySQLImage
	case "redis":
		return HAProxyImage
	}
	return ""
}

// ProxySecretEnv returns only the credential environment variables required by kind's database
// proxy container so unrelated user-supplied variables never enter managed proxy containers.
func ProxySecretEnv(kind string, env map[string]string) map[string]string {
	out := map[string]string{}
	var keys []string
	switch kind {
	case "postgres":
		keys = []string{"POSTGRES_USER", "POSTGRES_PASSWORD"}
	case "mysql":
		keys = []string{"MYSQL_USER", "MYSQL_PASSWORD", "MYSQL_ROOT_PASSWORD"}
	case "redis":
		keys = []string{"REDIS_PASSWORD"}
	}
	for _, k := range keys {
		if v, ok := env[k]; ok {
			out[k] = v
		}
	}
	return out
}

// ValidateCredentialVariable checks whether value is safe for database credential key on a
// database service of kind (preventing config-file / newline injection in member and proxy
// startup scripts). Empty kind checks all known credential keys.
func ValidateCredentialVariable(kind, key, value string) error {
	checkNoCtl := func() error {
		if strings.ContainsAny(value, "\r\n\x00") {
			return fmt.Errorf("%s must not contain newline or null characters", key)
		}
		return nil
	}
	switch key {
	case "POSTGRES_USER":
		if kind == "" || kind == "postgres" {
			if value == "" {
				return fmt.Errorf("%s must not be empty", key)
			}
			for i := 0; i < len(value); i++ {
				c := value[i]
				if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '.' || c == '-') {
					return fmt.Errorf("%s may only contain letters, digits, _, . and -", key)
				}
			}
		}
	case "POSTGRES_PASSWORD":
		if kind == "" || kind == "postgres" {
			return checkNoCtl()
		}
	case "MYSQL_USER", "MYSQL_PASSWORD", "MYSQL_ROOT_PASSWORD":
		if kind == "" || kind == "mysql" {
			return checkNoCtl()
		}
	case "REDIS_PASSWORD":
		if kind == "" || kind == "redis" {
			if strings.ContainsAny(value, "\r\n\x00\"") {
				return fmt.Errorf("%s must not contain quotes, newlines or null characters", key)
			}
		}
	case "MONGO_INITDB_ROOT_USERNAME", "MONGO_INITDB_ROOT_PASSWORD", "MONGO_REPLICA_KEY":
		if kind == "" || kind == "mongodb" {
			return checkNoCtl()
		}
	case MongoDatabaseKey:
		// A MongoDB database name: no empty name, no characters MongoDB or a URL path reject.
		if kind == "" || kind == "mongodb" {
			if value == "" || len(value) > 38 || strings.ContainsAny(value, "/\\. \"$*<>:|?\x00\r\n") {
				return fmt.Errorf("%s must be 1 to 38 characters without spaces or any of / \\ . \" $ * < > : | ?", key)
			}
		}
	}
	return nil
}

// ProxyCommand is the command of kind's proxy instances.
func ProxyCommand(kind string) []string {
	switch kind {
	case "postgres":
		return []string{"sh", "-c", pgbouncerScript}
	case "mysql":
		return []string{"sh", "-c", proxysqlScript}
	case "redis":
		return []string{"sh", "-c", haproxyRedisScript}
	}
	return nil
}

// RegionMovable reports whether a deployment can move svc's members into its deployment
// regions through replication (add in-region members, switch the primary over, remove the
// others; ARCHITECTURE §10 "Deployment regions"). A single-copy database has nothing to
// replicate from. MongoDB moves one voter per reconfig (rs_sync) and switches the primary with
// replSetStepUp; a libSQL (D2) replica copies the primary from frame 0 over its replication
// link, and the switchover fences the primary and waits for the target's last frame.
func RegionMovable(svc *core.Service) bool {
	if !Replicated(svc) {
		return false
	}
	switch svc.Source.DatabaseKind {
	case "postgres", "mysql", "redis", "mongodb", "libsql":
		return true
	}
	return false
}
