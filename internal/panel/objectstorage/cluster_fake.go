package objectstorage

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"sort"
	"sync"
	"time"
)

// This file is a test double: nothing in the panel constructs it. It lives outside a _test file so
// the member lifecycle (WP2b), the API (WP2c) and routing (WP4) can test against one shared model
// of a VaultS3 5.0.16 cluster. It is deliberately deterministic (no goroutines, no sleeps): a test
// drives time with Step and Settle.
//
// What it models, and where each rule comes from (VaultS3 v5.0.16; hashicorp/raft semantics):
//   - Raft configuration: Boot(bootstrap) creates a one-member configuration, Join is AddVoter
//     (the member votes at once, even if it is not running), Leave is RemoveServer (removing an
//     unknown member succeeds). Both are leader-only (ErrNotLeader), like cluster/node.go.
//   - Quorum: a member counts only while its process runs at the joined Raft address. A change is
//     refused (ErrNoQuorum, configuration unchanged) unless a majority of the NEW configuration is
//     live, which is when real Raft could commit it. Real Raft would instead keep the uncommitted
//     entry and stall writes; refusing is the simplification that keeps tests readable.
//   - Leader: kept while it is live and quorum holds, else the lowest live member ID is elected;
//     with no quorum there is no leader (real Raft steps down after its lease; no delay here).
//   - Writes: refused with no leader (ErrNoQuorum), on a drained member (ErrDrained, HTTP 503) and
//     on a stopped member. Copies go to the first `replicas` members of the object's placement order
//     that are live: asynchronous, best-effort redundancy as upstream documents it (SCALING.md §9c).
//   - Repair: node-local like upstream. A scan on member M walks only the objects whose ring primary
//     (first member of the placement order over the whole configuration) is M. For each it counts
//     copies on current members, offline members included ("a node that cannot be reached is never
//     counted as a node that lost its copy"): enough copies is nothing to do; none at all is
//     Unrecoverable; copies only on unreachable members, or too few live targets, is Undecidable;
//     otherwise copies are made onto live members (Repaired, BytesCopied). RepairStatus reports the
//     last COMPLETED scan only and has no running flag, as in the real API.
//
// What it does not model: Raft terms and log lengths, a partition that leaves a live minority
// (a stopped member is the only fault), versioned buckets, erasure coding, metadata sharding,
// bandwidth limits, and the real ring's 128 virtual nodes (placement is a hash ordering, which is
// stable per key and member set but not VaultS3's actual placement).

// ErrUnreachable is what a stopped or unknown member answers: no connection, so nothing is known
// about the outcome of a mutation.
var ErrUnreachable = errors.New("storage member unreachable")

// ErrDrained is the 503 SlowDown a drained member answers for object writes.
var ErrDrained = errors.New("storage member is drained")

// FakeCluster is an in-memory VaultS3 cluster. Create with NewFakeCluster; safe for concurrent use.
type FakeCluster struct {
	mu       sync.Mutex
	replicas int
	batch    int
	now      func() time.Time
	procs    map[string]*fakeClusterProc
	config   []fakeClusterServer
	leader   string
	objects  map[string]*fakeClusterObject
	overhead map[string]int64
}

type fakeClusterProc struct {
	id, addr string
	up       bool
	writable bool
	disk     int64 // total bytes of the member's filesystem; 0: the default
	scan     *fakeClusterScan
	last     RepairStatus
}

type fakeClusterServer struct{ id, addr string }

type fakeClusterObject struct {
	size    int64
	holders map[string]bool // member IDs whose disk holds the object
}

type fakeClusterScan struct {
	queue []string
	next  int
	st    RepairStatus
	began time.Time
}

// NewFakeCluster returns a cluster with no processes. replicas is placement.replica_count (at
// least 1). A repair scan handles 100 objects per Step; see SetRepairBatch.
func NewFakeCluster(replicas int) *FakeCluster {
	return &FakeCluster{replicas: max(replicas, 1), batch: 100, now: time.Now, procs: map[string]*fakeClusterProc{}, objects: map[string]*fakeClusterObject{}}
}

// SetClock replaces the clock that stamps completed repair scans.
func (f *FakeCluster) SetClock(now func() time.Time) { f.mu.Lock(); f.now = now; f.mu.Unlock() }

// SetRepairBatch sets how many objects one Step of a repair scan handles.
func (f *FakeCluster) SetRepairBatch(n int) { f.mu.Lock(); f.batch = max(n, 1); f.mu.Unlock() }

// Boot starts a member process listening at raftAddr. With bootstrap it forms a one-member
// configuration and leads it (a second bootstrap is ignored, as raft.ErrCantBootstrap is); without
// it the process runs outside the configuration until the leader Joins it.
func (f *FakeCluster) Boot(id, raftAddr string, bootstrap bool) error {
	if err := validMemberID(id); err != nil {
		return err
	}
	if err := validRaftAddr(raftAddr); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.procs[id]; ok {
		return errors.New("fake cluster: member already started")
	}
	f.procs[id] = &fakeClusterProc{id: id, addr: raftAddr, up: true, writable: true}
	if bootstrap && len(f.config) == 0 {
		f.config = []fakeClusterServer{{id, raftAddr}}
	}
	f.elect()
	return nil
}

// Stop powers a member off (kill -9, node down). Its disk, and so its copies, survive.
func (f *FakeCluster) Stop(id string) error { return f.setUp(id, false) }

// Start powers a stopped member back on; it keeps its disk and rejoins on its own.
func (f *FakeCluster) Start(id string) error { return f.setUp(id, true) }

func (f *FakeCluster) setUp(id string, up bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.procs[id]
	if !ok {
		return ErrUnreachable
	}
	p.up = up
	if !up {
		p.scan = nil // a scan dies with its process
	}
	f.elect()
	return nil
}

// Wipe empties a member's disk (replaced VPS, lost volume). The member keeps its place in the
// Raft configuration, as it would after a restart on a new volume.
func (f *FakeCluster) Wipe(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, o := range f.objects {
		delete(o.holders, id)
	}
}

// Admin returns the cluster admin API as seen through one member.
func (f *FakeCluster) Admin(id string) ClusterAdmin { return fakeClusterAdmin{f, id} }

// Write stores an object through member via (an S3 PUT), placing copies as described above.
func (f *FakeCluster) Write(via, key string, size int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, err := f.up(via)
	if err != nil {
		return err
	}
	if !p.writable {
		return ErrDrained
	}
	if f.leader == "" || !f.isMember(via) {
		return ErrNoQuorum
	}
	o := &fakeClusterObject{size: size, holders: map[string]bool{}}
	for _, id := range f.placement(key) {
		if f.live(id) && len(o.holders) < f.replicas {
			o.holders[id] = true
		}
	}
	f.objects[key] = o
	return nil
}

// Copies lists the members whose disk currently holds key, sorted. Removed members do not count.
func (f *FakeCluster) Copies(key string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	o := f.objects[key]
	if o == nil {
		return nil
	}
	var out []string
	for id := range o.holders {
		if f.isMember(id) {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// Leader is the elected leader, empty while there is none.
func (f *FakeCluster) Leader() string { f.mu.Lock(); defer f.mu.Unlock(); return f.leader }

// Members lists the Raft configuration in join order.
func (f *FakeCluster) Members() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.config))
	for _, s := range f.config {
		out = append(out, s.id)
	}
	return out
}

// RepairRunning reports a scan in progress on the member (not visible through the real API).
func (f *FakeCluster) RepairRunning(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.procs[id]
	return p != nil && p.scan != nil
}

// Step advances every running scan on a live member by one batch and returns how many scans
// are still running.
func (f *FakeCluster) Step() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	running := 0
	for _, id := range f.procIDs() {
		p := f.procs[id]
		if p.scan == nil || !p.up {
			continue
		}
		f.advance(p)
		if p.scan != nil {
			running++
		}
	}
	return running
}

// Settle steps until no scan is running.
func (f *FakeCluster) Settle() {
	for range 1_000_000 {
		if f.Step() == 0 {
			return
		}
	}
	panic("fake cluster: repair never settled")
}

func (f *FakeCluster) procIDs() []string {
	ids := make([]string, 0, len(f.procs))
	for id := range f.procs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (f *FakeCluster) up(id string) (*fakeClusterProc, error) {
	p := f.procs[id]
	if p == nil || !p.up {
		return nil, ErrUnreachable
	}
	return p, nil
}

func (f *FakeCluster) isMember(id string) bool {
	return slices.ContainsFunc(f.config, func(s fakeClusterServer) bool { return s.id == id })
}

// live: the member's process runs at the address the configuration holds for it.
func (f *FakeCluster) live(id string) bool {
	for _, s := range f.config {
		if s.id == id {
			p := f.procs[id]
			return p != nil && p.up && p.addr == s.addr
		}
	}
	return false
}

func liveIn(f *FakeCluster, cfg []fakeClusterServer) int {
	n := 0
	for _, s := range cfg {
		if p := f.procs[s.id]; p != nil && p.up && p.addr == s.addr {
			n++
		}
	}
	return n
}

func majority(n int) int { return n/2 + 1 }

func (f *FakeCluster) elect() {
	if len(f.config) == 0 || liveIn(f, f.config) < majority(len(f.config)) {
		f.leader = ""
		return
	}
	if f.leader != "" && f.isMember(f.leader) && f.live(f.leader) {
		return
	}
	f.leader = ""
	for _, s := range f.config {
		if f.live(s.id) && (f.leader == "" || s.id < f.leader) {
			f.leader = s.id
		}
	}
}

// placement orders the current members for a key, best first.
func (f *FakeCluster) placement(key string) []string {
	ids := make([]string, 0, len(f.config))
	for _, s := range f.config {
		ids = append(ids, s.id)
	}
	rank := func(id string) string { h := sha256.Sum256([]byte(key + "|" + id)); return hex.EncodeToString(h[:]) }
	slices.SortFunc(ids, func(a, b string) int { return cmp.Compare(rank(a), rank(b)) })
	return ids
}

func (f *FakeCluster) wanted() int { return min(f.replicas, len(f.config)) }

func (f *FakeCluster) startScan(p *fakeClusterProc) {
	if p.scan != nil || !f.isMember(p.id) {
		return // a running scan is not restarted; a non-member has nothing to claim
	}
	var queue []string
	for key := range f.objects {
		if pl := f.placement(key); len(pl) > 0 && pl[0] == p.id {
			queue = append(queue, key)
		}
	}
	sort.Strings(queue)
	p.scan = &fakeClusterScan{queue: queue, began: f.now()}
}

func (f *FakeCluster) advance(p *fakeClusterProc) {
	s := p.scan
	for range f.batch {
		if s.next >= len(s.queue) {
			break
		}
		f.repairOne(p, s, s.queue[s.next])
		s.next++
	}
	if s.next >= len(s.queue) {
		at := f.now()
		s.st.DurationMs = at.Sub(s.began).Milliseconds()
		s.st.LastRun = &at
		p.last = s.st
		p.scan = nil
	}
}

func (f *FakeCluster) repairOne(p *fakeClusterProc, s *fakeClusterScan, key string) {
	o := f.objects[key]
	s.st.Scanned++
	if o == nil {
		return
	}
	var have, liveHave int
	for id := range o.holders {
		if f.isMember(id) {
			have++
			if f.live(id) {
				liveHave++
			}
		}
	}
	want := f.wanted()
	switch {
	case have == 0:
		s.st.Unrecoverable++
		return
	case liveHave == 0:
		s.st.Undecidable++ // copies exist only where this member cannot reach
		return
	case have >= want:
		return
	}
	need := want - have
	copied := 0
	for _, id := range f.placement(key) {
		if copied == need {
			break
		}
		if f.live(id) && !o.holders[id] {
			o.holders[id] = true
			copied++
			s.st.BytesCopied += o.size
		}
	}
	if copied > 0 {
		s.st.Repaired++
	}
	if copied < need {
		s.st.Undecidable++
	}
}

// fakeClusterAdmin is the admin API of one member.
type fakeClusterAdmin struct {
	f  *FakeCluster
	id string
}

func (a fakeClusterAdmin) ClusterStatus(context.Context) (ClusterStatus, error) {
	f := a.f
	f.mu.Lock()
	defer f.mu.Unlock()
	p, err := f.up(a.id)
	if err != nil {
		return ClusterStatus{}, err
	}
	st := ClusterStatus{Clustered: true, SelfID: p.id, Writable: p.writable, Members: []ClusterMember{}}
	if !f.isMember(p.id) {
		return st, nil // started, not joined: an empty configuration
	}
	st.LeaderID = f.leader
	st.IsLeader = f.leader == p.id
	for _, s := range f.config {
		st.Members = append(st.Members, ClusterMember{NodeID: s.id, Address: s.addr, Suffrage: SuffrageVoter, Leader: s.id == f.leader})
	}
	return st, nil
}

func (a fakeClusterAdmin) Join(_ context.Context, nodeID, raftAddr string) error {
	if err := validMemberID(nodeID); err != nil {
		return err
	}
	if err := validRaftAddr(raftAddr); err != nil {
		return err
	}
	f := a.f
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.up(a.id); err != nil {
		return err
	}
	if f.leader != a.id {
		return ErrNotLeader
	}
	next := slices.Clone(f.config)
	if i := slices.IndexFunc(next, func(s fakeClusterServer) bool { return s.id == nodeID }); i >= 0 {
		next[i].addr = raftAddr
	} else {
		next = append(next, fakeClusterServer{nodeID, raftAddr})
	}
	if liveIn(f, next) < majority(len(next)) {
		return ErrNoQuorum
	}
	f.config = next
	f.elect()
	return nil
}

func (a fakeClusterAdmin) Leave(_ context.Context, nodeID string) error {
	if err := validMemberID(nodeID); err != nil {
		return err
	}
	f := a.f
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.up(a.id); err != nil {
		return err
	}
	if f.leader != a.id {
		return ErrNotLeader
	}
	next := slices.DeleteFunc(slices.Clone(f.config), func(s fakeClusterServer) bool { return s.id == nodeID })
	if len(next) == len(f.config) {
		return nil
	}
	if len(next) == 0 || liveIn(f, next) < majority(len(next)) {
		return ErrNoQuorum
	}
	f.config = next
	if p := f.procs[nodeID]; p != nil {
		p.scan = nil
	}
	f.elect()
	return nil
}

func (a fakeClusterAdmin) Drain(ctx context.Context, nodeID string) error {
	return a.drain(nodeID, false)
}
func (a fakeClusterAdmin) Undrain(ctx context.Context, nodeID string) error {
	return a.drain(nodeID, true)
}

func (a fakeClusterAdmin) drain(nodeID string, writable bool) error {
	if err := validMemberID(nodeID); err != nil {
		return err
	}
	f := a.f
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.up(a.id); err != nil {
		return err
	}
	// Another member is reached over the peer channel by the member asked, which only knows
	// members of its configuration.
	if nodeID != a.id && !f.isMember(nodeID) {
		return ErrUnreachable
	}
	target, err := f.up(nodeID)
	if err != nil {
		return err
	}
	target.writable = writable
	return nil
}

func (a fakeClusterAdmin) Repair(context.Context) error {
	f := a.f
	f.mu.Lock()
	defer f.mu.Unlock()
	p, err := f.up(a.id)
	if err != nil {
		return err
	}
	f.startScan(p)
	return nil
}

func (a fakeClusterAdmin) RepairStatus(context.Context) (RepairStatus, error) {
	f := a.f
	f.mu.Lock()
	defer f.mu.Unlock()
	p, err := f.up(a.id)
	if err != nil {
		return RepairStatus{}, err
	}
	return p.last, nil
}

// standaloneAdmin is the cluster surface of a member that is not in cluster mode, which is every
// storage source today: status says so, the mutations answer ErrNotClustered (HTTP 400 upstream).
type standaloneAdmin struct{}

func (standaloneAdmin) ClusterStatus(context.Context) (ClusterStatus, error) {
	return ClusterStatus{Writable: true, Members: []ClusterMember{}}, nil
}
func (standaloneAdmin) Join(context.Context, string, string) error { return ErrNotClustered }
func (standaloneAdmin) Leave(context.Context, string) error        { return ErrNotClustered }
func (standaloneAdmin) Drain(context.Context, string) error        { return ErrNotClustered }
func (standaloneAdmin) Undrain(context.Context, string) error      { return ErrNotClustered }
func (standaloneAdmin) Repair(context.Context) error               { return ErrNotClustered }
func (standaloneAdmin) RepairStatus(context.Context) (RepairStatus, error) {
	return RepairStatus{}, ErrNotClustered
}

// DefaultFakeDisk is a member's filesystem size unless SetDisk says otherwise.
const DefaultFakeDisk = 100 << 30

// SetDisk sets the size of a member's filesystem; what its copies occupy is taken from it.
func (f *FakeCluster) SetDisk(id string, total int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p := f.procs[id]; p != nil {
		p.disk = total
	}
}

// Overhead adds bytes a member's directories hold besides object copies (old versions, delete
// markers, unfinished multipart uploads); the logical total does not grow.
func (f *FakeCluster) Overhead(id string, bytes int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.overhead == nil {
		f.overhead = map[string]int64{}
	}
	f.overhead[id] = bytes
}

func (a fakeClusterAdmin) ClusterInfo(context.Context) (ClusterInfo, error) {
	f := a.f
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.up(a.id); err != nil {
		return ClusterInfo{}, err
	}
	var info ClusterInfo
	for _, o := range f.objects {
		info.ObjectBytes += o.size
		info.ObjectCount++
	}
	ids := []string{a.id}
	for _, s := range f.config {
		if s.id != a.id {
			ids = append(ids, s.id)
		}
	}
	for _, id := range ids {
		p := f.procs[id]
		if p == nil || !p.up {
			info.Nodes = append(info.Nodes, ClusterNodeInfo{NodeID: id})
			continue
		}
		var stored int64
		for _, o := range f.objects {
			if o.holders[id] {
				stored += o.size
			}
		}
		stored += f.overhead[id]
		total := p.disk
		if total == 0 {
			total = DefaultFakeDisk
		}
		info.Nodes = append(info.Nodes, ClusterNodeInfo{NodeID: id, Reachable: true, Version: "5.0.16", Stored: &stored, DiskTotal: total, DiskFree: max(total-stored, 0)})
		info.StoredBytes += stored
		info.MeasuredNodes++
	}
	return info, nil
}

func (standaloneAdmin) ClusterInfo(context.Context) (ClusterInfo, error) {
	return ClusterInfo{}, ErrNotClustered
}
