package objectstorage

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Cluster administration of one VaultS3 member.
//
// Source of truth: Kodiqa-Solutions/VaultS3 tag v5.0.16 (commit 7c170967):
//   - routes: internal/api/api.go (`/cluster/status|join|leave|drain|undrain|repair`, under /api/v1);
//   - handlers and payloads: internal/api/clusterops.go, repair payload in internal/cluster/replicarepair.go
//     (RepairStats); the operator walkthrough is docs/SCALING.md §4 and `vaults3-cli cluster`
//     (cmd/vaults3-cli/cluster.go) calls the same routes.
//
// Authentication is the admin session (POST /api/v1/auth/login, Bearer token), the one Settings and
// Grant already use: every /api/v1/cluster route is admin-only. The X-Cluster-Secret header is NOT
// part of this API. VaultS3 uses it only on the peer channel (`/cluster/*` at the server root, no
// /api/v1 prefix: members calling each other, or an operator using curl), where join and leave take
// snake_case bodies and a follower answers 307 to the leader. The panel therefore never needs, sends
// or stores the cluster secret; it only seals it for WP2b to inject into member containers.
//
// Three properties of the real API that upper layers must plan around:
//   - Join and Leave only work on the Raft leader. Any other member answers HTTP 500 whose message
//     contains "not cluster leader" (no redirect on the admin route); ClusterStatus names the leader.
//   - Repair is node-local. Without metadata sharding every member sees every object and each claims
//     only the objects it is ring primary for, so a full repair needs POST /cluster/repair on every
//     member, and RepairStatus (GET) reports the last completed scan of the member asked, not a
//     running one (the response has no "running" field; a new scan shows as a changed LastRun).
//   - Join is AddVoter: the member votes at once, before it holds any data or is even reachable, so
//     joining a member that is not up yet lowers write availability immediately.

// ClusterAdmin is the cluster surface of one storage member. Every method talks to the member the
// client was built for; the caller picks the leader (ClusterStatus) for Join and Leave.
type ClusterAdmin interface {
	// ClusterStatus is the member's view of the Raft configuration. A member that is not in cluster
	// mode answers Clustered=false, not an error.
	ClusterStatus(context.Context) (ClusterStatus, error)
	// Join adds a voting member at its Raft address. Leader only (ErrNotLeader otherwise).
	Join(ctx context.Context, nodeID, raftAddr string) error
	// Leave removes a member from the Raft configuration. Leader only. Removing a member that is
	// not in the configuration succeeds.
	Leave(ctx context.Context, nodeID string) error
	// Drain makes the named member refuse object writes (503) and keep serving reads; Undrain reverses
	// it. nodeID may be any member: the asked member forwards over the peer channel.
	Drain(ctx context.Context, nodeID string) error
	Undrain(ctx context.Context, nodeID string) error
	// Repair starts a replica repair scan on this member (HTTP 202) and returns at once.
	Repair(context.Context) error
	// RepairStatus reports the last completed scan of this member.
	RepairStatus(context.Context) (RepairStatus, error)
	// ClusterInfo is the capacity of every member as the asked member rolls it up (GET
	// /api/v1/cluster/info, 5.0.16). Read only; any answering member serves it.
	ClusterInfo(context.Context) (ClusterInfo, error)
}

// Sentinel errors a ClusterAdmin returns. Anything else (a transport error, HTTP 500 for a Raft
// timeout) means the outcome of a mutation is unknown: read ClusterStatus before retrying.
var (
	ErrNotClustered = errors.New("storage member is not running in cluster mode")
	ErrNotLeader    = errors.New("storage member is not the cluster leader")
	ErrNoQuorum     = errors.New("storage cluster has no quorum for this change")
)

// Raft suffrage values reported by ClusterMember.Suffrage.
const (
	SuffrageVoter    = "Voter"
	SuffrageNonvoter = "Nonvoter"
)

// ClusterMember is one Raft server. Address is its Raft address as joined, host:raftPort.
type ClusterMember struct {
	NodeID   string
	Address  string
	Suffrage string
	Leader   bool
}

// ClusterStatus mirrors GET /api/v1/cluster/status (internal/api/clusterops.go handleClusterStatus).
// LeaderID is empty while the asked member sees no leader (no quorum, or an election).
type ClusterStatus struct {
	Clustered bool
	SelfID    string
	LeaderID  string
	IsLeader  bool
	// Writable is false while this member is drained.
	Writable bool
	Members  []ClusterMember
}

// Voters counts the voting members of the configuration.
func (s ClusterStatus) Voters() int {
	n := 0
	for _, m := range s.Members {
		if m.Suffrage == SuffrageVoter {
			n++
		}
	}
	return n
}

// Member returns the named member of the configuration.
func (s ClusterStatus) Member(nodeID string) (ClusterMember, bool) {
	for _, m := range s.Members {
		if m.NodeID == nodeID {
			return m, true
		}
	}
	return ClusterMember{}, false
}

// RepairStatus mirrors the RepairStats JSON of GET /api/v1/cluster/repair. LastRun is nil until the
// member finished its first scan. A scan is settled when Repaired is 0 and Undecidable and
// Unrecoverable are 0 on every member.
type RepairStatus struct {
	Scanned       int
	Repaired      int
	Undecidable   int
	Unrecoverable int
	BytesCopied   int64
	DurationMs    int64
	LastRun       *time.Time
}

// Settled reports a completed scan that found nothing to do or to worry about.
func (r RepairStatus) Settled() bool {
	return r.LastRun != nil && r.Repaired == 0 && r.Undecidable == 0 && r.Unrecoverable == 0
}

// ClusterInfo mirrors GET /api/v1/cluster/info (internal/api/system.go handleClusterInfo). Three
// sizes are in it and must not be mixed up (upstream issue #43): ObjectBytes is logical, each
// object's current version once, cluster-wide (every member reports the same number, so it is not
// summed); a node's Stored is physical, what VaultS3's own directories occupy on that member
// (nil until its first background walk finished); Disk is the whole filesystem under them.
type ClusterInfo struct {
	// Nodes lists the asked member first, then the peers it reached over the cluster channel.
	Nodes       []ClusterNodeInfo
	ObjectBytes int64
	ObjectCount int64
	// StoredBytes is the sum of Stored over the nodes that measured (MeasuredNodes of them): a
	// partial sum understates, so ratios are only meaningful when it covers every reachable node.
	StoredBytes   int64
	MeasuredNodes int
}

// ClusterNodeInfo is one member of ClusterInfo. Reachable is false for a peer the asked member
// could not read; its other fields are then empty.
type ClusterNodeInfo struct {
	NodeID    string
	Reachable bool
	Version   string
	// Stored is nil until the member finished a footprint walk.
	Stored    *int64
	DiskTotal int64
	DiskFree  int64
}

// Amplification is stored bytes over object bytes: about the replica count when objects are only
// replicated, higher with old versions, delete markers and unfinished multipart uploads. It is
// false while the numbers cannot answer: nothing logical stored, or some reachable member has not
// measured its footprint yet.
func (i ClusterInfo) Amplification() (float64, bool) {
	reachable := 0
	for _, n := range i.Nodes {
		if n.Reachable {
			reachable++
		}
	}
	if i.ObjectBytes <= 0 || reachable == 0 || i.MeasuredNodes < reachable {
		return 0, false
	}
	return float64(i.StoredBytes) / float64(i.ObjectBytes), true
}

// Both identifiers end up in a JSON body that VaultS3 stores in its Raft configuration. They are
// panel-generated, so anything else is a bug worth failing on rather than forwarding.
var memberIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

func validMemberID(id string) error {
	if !memberIDPattern.MatchString(id) {
		return invalid("node_id", "Invalid storage member ID.")
	}
	return nil
}

// validRaftAddr accepts host:port where host is an IP or a DNS-style name (east-west aliases are
// names). The Raft address is dialled by every other member, so a malformed one breaks the cluster.
func validRaftAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return invalid("raft_addr", "Invalid storage member Raft address.")
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return invalid("raft_addr", "Invalid storage member Raft address.")
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return nil
	}
	if !hostPattern.MatchString(host) {
		return invalid("raft_addr", "Invalid storage member Raft address.")
	}
	return nil
}

var hostPattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)

// clusterError classifies an admin failure using the messages of VaultS3 5.0.16:
//   - clusterops.go: "this node is not running in cluster mode", "replica repair is unavailable
//     (node not clustered)" (HTTP 400);
//   - cluster/node.go ErrNotLeader = "not cluster leader", wrapped by "join failed: ..." (HTTP 500);
//   - hashicorp/raft ErrLeadershipLost, "leadership lost while committing log", HTTP 500: observed
//     from a real 5.0.16 leader whose only peer was killed (TestVaultS3NativeCluster). It means the
//     change could not be committed because the leader lost its majority, or leadership moved
//     mid-commit; either way the configuration may or may not have changed, so read ClusterStatus.
//
// Other statuses, including a Raft commit timeout, stay unclassified (the message was not observed).
func clusterError(err error) error {
	var ae *adminError
	if !errors.As(err, &ae) {
		return err
	}
	msg := strings.ToLower(ae.message)
	switch {
	case ae.status == http.StatusBadRequest && (strings.Contains(msg, "cluster mode") || strings.Contains(msg, "not clustered")):
		return fmt.Errorf("%w (HTTP %d)", ErrNotClustered, ae.status)
	case strings.Contains(msg, "not cluster leader"):
		return fmt.Errorf("%w (HTTP %d)", ErrNotLeader, ae.status)
	case strings.Contains(msg, "leadership lost"):
		return fmt.Errorf("%w (HTTP %d)", ErrNoQuorum, ae.status)
	}
	return err
}

func (c *s3Client) ClusterStatus(ctx context.Context) (ClusterStatus, error) {
	if err := c.login(ctx); err != nil {
		return ClusterStatus{}, err
	}
	var raw struct {
		Clustered bool   `json:"clustered"`
		SelfID    string `json:"selfId"`
		LeaderID  string `json:"leaderId"`
		IsLeader  bool   `json:"isLeader"`
		Writable  bool   `json:"writable"`
		Members   []struct {
			NodeID   string `json:"nodeId"`
			Address  string `json:"address"`
			Suffrage string `json:"suffrage"`
			Leader   bool   `json:"leader"`
		} `json:"members"`
	}
	if err := c.admin(ctx, http.MethodGet, "/api/v1/cluster/status", nil, &raw); err != nil {
		return ClusterStatus{}, clusterError(err)
	}
	st := ClusterStatus{Clustered: raw.Clustered, SelfID: raw.SelfID, LeaderID: raw.LeaderID, IsLeader: raw.IsLeader, Writable: raw.Writable, Members: []ClusterMember{}}
	for _, m := range raw.Members {
		st.Members = append(st.Members, ClusterMember{NodeID: m.NodeID, Address: m.Address, Suffrage: m.Suffrage, Leader: m.Leader})
	}
	return st, nil
}

func (c *s3Client) Join(ctx context.Context, nodeID, raftAddr string) error {
	if err := validMemberID(nodeID); err != nil {
		return err
	}
	if err := validRaftAddr(raftAddr); err != nil {
		return err
	}
	if err := c.login(ctx); err != nil {
		return err
	}
	return clusterError(c.admin(ctx, http.MethodPost, "/api/v1/cluster/join", map[string]string{"nodeId": nodeID, "addr": raftAddr}, nil))
}

func (c *s3Client) Leave(ctx context.Context, nodeID string) error {
	if err := validMemberID(nodeID); err != nil {
		return err
	}
	if err := c.login(ctx); err != nil {
		return err
	}
	return clusterError(c.admin(ctx, http.MethodPost, "/api/v1/cluster/leave", map[string]string{"nodeId": nodeID}, nil))
}

func (c *s3Client) Drain(ctx context.Context, nodeID string) error {
	return c.drain(ctx, nodeID, "drain")
}
func (c *s3Client) Undrain(ctx context.Context, nodeID string) error {
	return c.drain(ctx, nodeID, "undrain")
}

// drain: an empty body means "the member asked", so the ID is required here, a typo'd or missing
// one must never drain whichever member happened to receive the call.
func (c *s3Client) drain(ctx context.Context, nodeID, action string) error {
	if err := validMemberID(nodeID); err != nil {
		return err
	}
	if err := c.login(ctx); err != nil {
		return err
	}
	return clusterError(c.admin(ctx, http.MethodPost, "/api/v1/cluster/"+action, map[string]string{"nodeId": nodeID}, nil))
}

func (c *s3Client) Repair(ctx context.Context) error {
	if err := c.login(ctx); err != nil {
		return err
	}
	return clusterError(c.admin(ctx, http.MethodPost, "/api/v1/cluster/repair", nil, nil))
}

func (c *s3Client) RepairStatus(ctx context.Context) (RepairStatus, error) {
	if err := c.login(ctx); err != nil {
		return RepairStatus{}, err
	}
	var raw struct {
		Scanned       int        `json:"scanned"`
		Repaired      int        `json:"repaired"`
		Undecidable   int        `json:"undecidable"`
		Unrecoverable int        `json:"unrecoverable"`
		BytesCopied   int64      `json:"bytesCopied"`
		DurationMs    int64      `json:"durationMs"`
		LastRun       *time.Time `json:"lastRun"`
	}
	if err := c.admin(ctx, http.MethodGet, "/api/v1/cluster/repair", nil, &raw); err != nil {
		return RepairStatus{}, clusterError(err)
	}
	return RepairStatus(raw), nil
}

func (c *s3Client) ClusterInfo(ctx context.Context) (ClusterInfo, error) {
	if err := c.login(ctx); err != nil {
		return ClusterInfo{}, err
	}
	var raw struct {
		Nodes []struct {
			NodeID    string `json:"nodeId"`
			Reachable bool   `json:"reachable"`
			Version   string `json:"version"`
			Disk      struct {
				TotalBytes uint64 `json:"totalBytes"`
				FreeBytes  uint64 `json:"freeBytes"`
			} `json:"disk"`
			Usage *struct {
				Bytes uint64 `json:"bytes"`
			} `json:"usage"`
		} `json:"nodes"`
		Totals struct {
			ObjectBytes   int64  `json:"objectBytes"`
			ObjectCount   int64  `json:"objectCount"`
			VaultBytes    uint64 `json:"vaultBytes"`
			MeasuredNodes int    `json:"measuredNodes"`
		} `json:"totals"`
	}
	if err := c.admin(ctx, http.MethodGet, "/api/v1/cluster/info", nil, &raw); err != nil {
		return ClusterInfo{}, clusterError(err)
	}
	out := ClusterInfo{Nodes: []ClusterNodeInfo{}, ObjectBytes: raw.Totals.ObjectBytes, ObjectCount: raw.Totals.ObjectCount,
		StoredBytes: int64(min(raw.Totals.VaultBytes, 1<<62)), MeasuredNodes: raw.Totals.MeasuredNodes}
	for _, n := range raw.Nodes {
		ni := ClusterNodeInfo{NodeID: n.NodeID, Reachable: n.Reachable, Version: n.Version,
			DiskTotal: int64(min(n.Disk.TotalBytes, 1<<62)), DiskFree: int64(min(n.Disk.FreeBytes, 1<<62))}
		if n.Usage != nil {
			b := int64(min(n.Usage.Bytes, 1<<62))
			ni.Stored = &b
		}
		out.Nodes = append(out.Nodes, ni)
	}
	return out, nil
}
