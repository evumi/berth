package objectstorage

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/evumi/berth/internal/core"
)

// A project's storage may be a VaultS3 Raft cluster of 3 to 5 members instead of one source with
// standbys (docs/proposals/multi-node-object-storage.md, §2). This file holds the stored shape,
// the member start command and the pure rules; cluster_manage.go creates and changes clusters,
// cluster_reconcile.go advances them.
//
// Networking, without host networking. VaultS3 binds Raft to the address it announces, and
// 5.0.16 resolves cluster.bind_addr with net.ResolveTCPAddr, which accepts a name. So each member
// binds its own alias (its service slug, which Docker or Podman resolve to the container's own
// address inside the environment network) and its peers dial `<slug>:9001` and `<slug>:9000`
// through the east-west forwarders (core.StorageRaftPort is published as an extra port of the
// member, eastwest.Compute forwards it under the slug). Two upstream facts make this work:
//   - Raft dials the recorded server address string with net.DialTimeout, so a name is fine, and a
//     member that restarts on a new container address keeps its record;
//   - bootstrap records the resolved IP of the bootstrap member, so the panel re-joins every
//     member, the bootstrap one included, with its alias address (a join of a known ID updates
//     its address).
// With the data port left at 9000 on every member, VaultS3 derives each peer's API address from
// its Raft host, so no peer_apis map is needed.
//
// Unverified until gate G0.8 on real hosts: that the alias resolves to the member's own bindable
// address inside gVisor and Podman, and that Raft survives the forwarder hop (docs/proposals/
// multi-node-object-storage.md §2.3.2).

const (
	// MinClusterMembers is the smallest cluster: Raft tolerates a lost member only from 3 up.
	MinClusterMembers = 3
	// MaxClusterMembers bounds Raft voters; more members make every commit slower.
	MaxClusterMembers = 5
	// MinClusterReplicas: one copy would lose data with its member.
	MinClusterReplicas = 2
	// defaultClusterReplicas is min(members, 3).
	defaultClusterReplicas = 3
)

// Member statuses. A member that is in the Raft configuration (Joined) is ready, degraded (its
// node is up but it does not answer or is not a voter) or offline (its node is); the others are
// steps of a change in progress.
const (
	memberProvisioning = "provisioning"
	memberJoining      = "joining" // started and answering, not yet in the configuration
	memberReady        = "ready"
	memberDegraded     = "degraded"
	memberOffline      = "offline"
	memberLeaving      = "leaving"
	memberFailed       = "failed"
)

// Cluster states.
const (
	ClusterForming  = "forming"
	ClusterReady    = "ready"
	ClusterDegraded = "degraded" // some members are down, a majority is live
	// ClusterNoQuorum: fewer than a majority of voters are live. Writes are refused; objects a
	// live member holds may still be read.
	ClusterNoQuorum = "no_quorum"
)

// Operations. One runs at a time per project; reconcile advances it.
const (
	opForm        = "form"
	opAdd         = "add"
	opRemove      = "remove"
	opReplace     = "replace"
	opReconfigure = "reconfigure"
	opRepair      = "repair"
)

// clusterRecord is the cluster part of the project's storage document (version 3).
type clusterRecord struct {
	// Replicas is the desired placement.replica_count; Applied is what the members run with. They
	// differ until a reconfigure restarted every member.
	Replicas int  `json:"replicas"`
	Applied  int  `json:"applied_replicas"`
	Stretch  bool `json:"stretch,omitempty"`
	// Secret is the sealed X-Cluster-Secret all members share (credential.SecretKey). The panel's
	// own admin calls never send it (cluster_client.go).
	Secret  sealed         `json:"secret"`
	Members []memberRecord `json:"members"`
	// NextID numbers Raft IDs: n1, n2, ... never reused, so a replaced member is a new one.
	NextID int `json:"next_id"`
	// Bootstrapped: the first member is a confirmed voter at its alias address. Until then it
	// starts with VAULTS3_CLUSTER_BOOTSTRAP=true, afterwards never.
	Bootstrapped bool `json:"bootstrapped,omitempty"`
	// AppliedPeers is the peer_apis list the running members started with (peerAPIs). A member
	// missing from it (added or replaced since) makes the next reconcile restart the others.
	AppliedPeers string `json:"applied_peers,omitempty"`
	// AppliedScript is the scriptVersion the running members started with; a panel with another
	// script restarts them once so the change takes effect (the deploy hook passes the new one).
	AppliedScript string     `json:"applied_script,omitempty"`
	Op            *clusterOp `json:"op,omitempty"`
	// LastError is why the last operation was abandoned, for the view.
	LastError string          `json:"last_error,omitempty"`
	Observed  clusterObserved `json:"observed"`
}

type memberRecord struct {
	ServiceID string `json:"service_id"`
	NodeID    string `json:"node_id"`
	Region    string `json:"region,omitempty"`
	RaftID    string `json:"raft_id"`
	Status    string `json:"status"`
	Error     string `json:"error,omitempty"`
	// Joined: a voter in the Raft configuration at its alias address, confirmed by a member.
	Joined   bool       `json:"joined,omitempty"`
	JoinedAt *time.Time `json:"joined_at,omitempty"`
}

type clusterOp struct {
	Kind string `json:"kind"`
	Step string `json:"step"`
	// Target is the member service a remove or replace is about; New are the services being added,
	// joined in order.
	Target    string   `json:"target,omitempty"`
	New       []string `json:"new,omitempty"`
	Queue     []string `json:"queue,omitempty"`     // reconfigure: members still to restart
	Restarted bool     `json:"restarted,omitempty"` // reconfigure: the head of Queue was redeployed
	Retries   int      `json:"retries,omitempty"`   // reconfigure: failed restarts of the head of Queue
	Round     int      `json:"round,omitempty"`     // repair rounds started
	// PrevRepaired is how many objects the last finished repair round copied: under steady writes
	// every round finds the newest objects short of a copy (a write returns at its quorum), so a
	// round that copies no more than the one before means only fresh writes are left.
	PrevRepaired int                  `json:"prev_repaired,omitempty"`
	Base         map[string]time.Time `json:"base,omitempty"` // repair: each member's last scan when the round began
	StartedAt    time.Time            `json:"started_at"`
	Error        string               `json:"error,omitempty"`
}

// clusterObserved is what the last reconcile saw; it is shown, never trusted for a decision.
type clusterObserved struct {
	State  string      `json:"state"`
	Leader string      `json:"leader,omitempty"` // service ID
	Voters int         `json:"voters"`
	Live   int         `json:"live"`
	At     time.Time   `json:"at"`
	Repair *RepairView `json:"repair,omitempty"`
}

// ClusterInput is PUT .../storage/cluster: the members' nodes, the replica count (0: the default
// min(members, 3)) and whether members may span regions.
type ClusterInput struct {
	Nodes        []string `json:"nodes"`
	Replicas     int      `json:"replicas,omitempty"`
	AllowStretch bool     `json:"allow_stretch,omitempty"`
}

// ClusterView is View.cluster.
type ClusterView struct {
	State    string              `json:"state"`
	Replicas int                 `json:"replicas"`
	Stretch  bool                `json:"allow_stretch"`
	Voters   int                 `json:"voters"`
	Live     int                 `json:"live"`
	Quorum   int                 `json:"quorum"`
	Leader   string              `json:"leader,omitempty"`
	Members  []ClusterMemberView `json:"members"`
	// Operation is the change in progress (a member is being added, removed or replaced, the
	// replica count applied, a repair run).
	Operation *ClusterOperation `json:"operation,omitempty"`
	LastError string            `json:"last_error,omitempty"`
	Repair    *RepairView       `json:"repair,omitempty"`
	// Migration is set while the cluster is being filled from the project's single-node storage,
	// which keeps serving until the switch: the members are the new cluster's.
	Migration *TransferView `json:"migration,omitempty"`
	// What the panel's last capacity reading saw (about every 30 s, kept in memory only): the
	// logical bytes of the objects, the bytes the members hold in all, and their ratio (about the
	// replica count when nothing but copies is stored). Absent until the first reading, and the
	// ratio while a reachable member has not measured its footprint yet.
	ObjectBytes   *int64     `json:"object_bytes,omitempty"`
	StoredBytes   *int64     `json:"stored_bytes,omitempty"`
	Amplification *float64   `json:"amplification,omitempty"`
	ObservedAt    *time.Time `json:"observed_at,omitempty"`
	// Gateway totals the application gateways' open connections; absent when no node reports.
	Gateway *GatewayView `json:"gateway,omitempty"`
}

type ClusterMemberView struct {
	ServiceID string     `json:"service_id"`
	NodeID    string     `json:"node_id"`
	NodeName  string     `json:"node_name,omitempty"`
	Region    string     `json:"region,omitempty"`
	Status    string     `json:"status"`
	Error     string     `json:"error,omitempty"`
	Head      bool       `json:"head,omitempty"` // holds the storage domains
	Leader    bool       `json:"leader,omitempty"`
	JoinedAt  *time.Time `json:"joined_at,omitempty"`
	// Voter: whether the member votes in the Raft configuration; absent until the panel has asked.
	Voter *bool `json:"voter,omitempty"`
	// UsedBytes is what the member's data directories occupy; DiskTotalBytes and DiskFreeBytes
	// are its filesystem. Absent until measured or while the member is unreachable.
	UsedBytes      *int64 `json:"used_bytes,omitempty"`
	DiskTotalBytes *int64 `json:"disk_total_bytes,omitempty"`
	DiskFreeBytes  *int64 `json:"disk_free_bytes,omitempty"`
	// Gateway is this member's share of the application gateways' work.
	Gateway *MemberGateway `json:"gateway,omitempty"`
}

type ClusterOperation struct {
	Kind      string    `json:"kind"`
	Step      string    `json:"step"`
	Target    string    `json:"target,omitempty"`
	StartedAt time.Time `json:"started_at"`
	Error     string    `json:"error,omitempty"`
}

// RepairView sums the last completed repair scan of every member.
type RepairView struct {
	Scanned       int        `json:"scanned"`
	Repaired      int        `json:"repaired"`
	Undecidable   int        `json:"undecidable"`
	Unrecoverable int        `json:"unrecoverable"`
	BytesCopied   int64      `json:"bytes_copied"`
	LastRun       *time.Time `json:"last_run,omitempty"`
	Running       bool       `json:"running"`
}

// clusterScript is a clustered member's whole start command: fixed text, peers and secrets arrive
// as environment variables the panel generates, never user input (AGENTS.md rule 1). The image's
// yaml keeps placement.replica_count (3) and its quorums, which cannot be set from the environment,
// so the script writes the member's count into a copy and verifies the edit took. It also writes
// cluster.peer_apis from BERTH_S3_CLUSTER_PEER_APIS ("n1=<alias>:9000 n2=..."): a follower forwards
// a write to the leader at the address Raft's transport announces, which is the leader's container
// address and unreachable from other nodes, unless peer_apis names it (VaultS3 leaderAPIAddr).
// Each entry is checked against a fixed pattern before it reaches the file. Everything else
// about the cluster (node ID, bind address, Raft port, data directory, secret, bootstrap) is
// VAULTS3_CLUSTER_* environment.
const clusterScript = `set -eu
cfg=/etc/vaults3/vaults3.yaml
out="${TMPDIR:-/tmp}/berth-vaults3.yaml"
r="${BERTH_S3_CLUSTER_REPLICAS:-}"
case "$r" in
  2|3|4|5) ;;
  *) echo "berth: invalid replica count" >&2; exit 2 ;;
esac
q=2
if [ "$r" -lt 3 ]; then q=1; fi
sed -e "s/^    replica_count: [0-9]*/    replica_count: $r/" -e "s/^    read_quorum: [0-9]*/    read_quorum: $q/" -e "s/^    write_quorum: [0-9]*/    write_quorum: $q/" "$cfg" > "$out"
grep -q "^    replica_count: $r" "$out" || { echo "berth: cannot set the replica count" >&2; exit 2; }
p="${BERTH_S3_CLUSTER_PEER_APIS:-}"
if [ -n "$p" ]; then
  lines=""
  for e in $p; do
    printf '%s' "$e" | grep -Eq '^n[0-9]{1,4}=[a-z0-9][a-z0-9-]{0,62}:[0-9]{1,5}$' || { echo "berth: invalid peer API entry" >&2; exit 2; }
    lines="$lines    ${e%%=*}: \"${e#*=}\"\n"
  done
  grep -q "^  peer_apis: {}$" "$out" || { echo "berth: cannot set the peer APIs" >&2; exit 2; }
  awk -v l="$lines" '/^  peer_apis: \{\}$/ { printf "  peer_apis:\n%s", l; next } { print }' "$out" > "$out.p" && mv "$out.p" "$out"
fi
exec vaults3 -config "$out"`

// scriptVersion identifies how a member starts: clusterScript's text, run in place of the image
// entrypoint (members formed before that ran vaults3 with the script as ignored arguments).
var scriptVersion = func() string {
	h := sha256.Sum256([]byte("exec\x00" + clusterScript))
	return hex.EncodeToString(h[:6])
}()

// ClusterMemberCommand starts a clustered member. The extra argument is sh's $0 and marks the
// service for the deploy path (core.StorageClusterMember).
func ClusterMemberCommand() []string {
	return []string{"sh", "-c", clusterScript, core.StorageClusterArg}
}

func (c *clusterRecord) member(serviceID string) *memberRecord {
	for i := range c.Members {
		if c.Members[i].ServiceID == serviceID {
			return &c.Members[i]
		}
	}
	return nil
}

func (c *clusterRecord) indexOf(serviceID string) int {
	return slices.IndexFunc(c.Members, func(m memberRecord) bool { return m.ServiceID == serviceID })
}

func (c *clusterRecord) remove(serviceID string) {
	c.Members = slices.DeleteFunc(c.Members, func(m memberRecord) bool { return m.ServiceID == serviceID })
}

// joined are the members in the Raft configuration, leaving ones excluded.
func (c *clusterRecord) joined() []memberRecord {
	var out []memberRecord
	for _, m := range c.Members {
		if m.Joined && m.Status != memberLeaving {
			out = append(out, m)
		}
	}
	return out
}

func (c *clusterRecord) newRaftID() string {
	c.NextID++
	return "n" + strconv.Itoa(c.NextID)
}

// memberRaftAddr is a member's Raft address: its alias, dialled through the east-west forwarders.
func memberRaftAddr(slug string) string { return fmt.Sprintf("%s:%d", slug, core.StorageRaftPort) }

func quorumError(msg string) error { return &Error{http.StatusConflict, "quorum", msg, ""} }
func busy() error {
	return &Error{http.StatusConflict, "cluster_busy", "A change to this storage cluster is already running. Wait for it to finish.", ""}
}

// validClusterSize accepts the sizes a cluster is created or grown to: 3 or 5. A 4-member
// cluster only exists after a removal, and tolerates what 3 do.
func validClusterSize(n int) bool { return n == MinClusterMembers || n == MaxClusterMembers }

// defaultReplicas is min(members, 3).
func defaultReplicas(members int) int { return min(members, defaultClusterReplicas) }

func validReplicas(replicas, members int) error {
	if replicas < MinClusterReplicas || replicas > members {
		return invalid("replicas", fmt.Sprintf("Choose between %d and %d copies of each object.", MinClusterReplicas, members))
	}
	return nil
}

// checkAdd is the panel's rule for adding voters (upstream's join is an immediate AddVoter, so
// the panel starts and confirms the member first and only joins into a healthy cluster): every
// current member is live, the new size stays within the limit, and a majority of the new
// configuration is live once the new member counts.
func checkAdd(c *clusterRecord, live map[string]bool, adding int) error {
	joined := c.joined()
	if len(joined)+adding > MaxClusterMembers {
		return invalid("nodes", fmt.Sprintf("A storage cluster has at most %d members.", MaxClusterMembers))
	}
	liveNow := 0
	for _, m := range joined {
		if live[m.ServiceID] {
			liveNow++
		}
	}
	if liveNow < len(joined) {
		return quorumError("Every member must be healthy before another one joins.")
	}
	if liveNow+adding < majority(len(joined)+adding) {
		return quorumError("A majority of the members must be live.")
	}
	return nil
}

// checkRemove refuses a removal that would leave fewer than 3 voters, more copies than members, or
// a majority that is not live. Upstream refuses nothing (its leave is a plain RemoveServer), so
// every rule here is the panel's.
func checkRemove(c *clusterRecord, live map[string]bool, target string) error {
	joined := c.joined()
	remaining := len(joined) - 1
	if !slices.ContainsFunc(joined, func(m memberRecord) bool { return m.ServiceID == target }) {
		return core.ErrNotFound
	}
	if remaining < MinClusterMembers {
		return quorumError(fmt.Sprintf("A storage cluster keeps at least %d members. Replace this member instead.", MinClusterMembers))
	}
	if c.Replicas > remaining {
		return quorumError("The cluster would have fewer members than copies of each object. Lower the number of copies first.")
	}
	liveRemaining := 0
	for _, m := range joined {
		if m.ServiceID != target && live[m.ServiceID] {
			liveRemaining++
		}
	}
	if liveRemaining < majority(remaining) {
		return quorumError("Removing this member would leave the cluster without a majority of live members.")
	}
	return nil
}

// checkReplace allows a replacement only while a majority of the current voters is live without
// the member being replaced: that majority is what commits the leave, and a minority must never
// edit the configuration (a partition would otherwise look like a dead member).
func checkReplace(c *clusterRecord, live map[string]bool, target string) error {
	joined := c.joined()
	if !slices.ContainsFunc(joined, func(m memberRecord) bool { return m.ServiceID == target }) {
		return core.ErrNotFound
	}
	liveOthers := 0
	for _, m := range joined {
		if m.ServiceID != target && live[m.ServiceID] {
			liveOthers++
		}
	}
	if liveOthers < majority(len(joined)) {
		return quorumError("Most members are down, so the cluster cannot change its membership. Bring members back first; restore from a backup if they are lost for good.")
	}
	return nil
}
