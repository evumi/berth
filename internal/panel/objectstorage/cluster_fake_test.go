package objectstorage

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

var bg = context.Background()

func raftAddr(id string) string { return "10.0.0." + id[len(id)-1:] + ":9001" }

// threeMembers boots node-1 (bootstrap), node-2 and node-3 and joins them through the leader.
func threeMembers(t *testing.T, replicas int) *FakeCluster {
	t.Helper()
	f := NewFakeCluster(replicas)
	for i, id := range []string{"node-1", "node-2", "node-3"} {
		if err := f.Boot(id, raftAddr(id), i == 0); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"node-2", "node-3"} {
		if err := f.Admin("node-1").Join(bg, id, raftAddr(id)); err != nil {
			t.Fatalf("join %s: %v", id, err)
		}
	}
	return f
}

func writeObjects(t *testing.T, f *FakeCluster, n int) {
	t.Helper()
	for i := range n {
		if err := f.Write("node-1", fmt.Sprintf("obj-%03d", i), 1024); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFakeClusterFormation(t *testing.T) {
	f := NewFakeCluster(3)
	if err := f.Boot("node-1", raftAddr("node-1"), true); err != nil {
		t.Fatal(err)
	}
	st, err := f.Admin("node-1").ClusterStatus(bg)
	if err != nil || !st.Clustered || !st.IsLeader || st.LeaderID != "node-1" || len(st.Members) != 1 {
		t.Fatalf("single member status = %+v, %v", st, err)
	}
	if err := f.Boot("node-2", raftAddr("node-2"), false); err != nil {
		t.Fatal(err)
	}
	// A started but not joined member sees an empty configuration and no leader.
	st, _ = f.Admin("node-2").ClusterStatus(bg)
	if !st.Clustered || st.LeaderID != "" || len(st.Members) != 0 {
		t.Fatalf("unjoined status = %+v", st)
	}
	if err := f.Admin("node-2").Join(bg, "node-2", raftAddr("node-2")); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("join on a non-member = %v, want ErrNotLeader", err)
	}
	if err := f.Boot("node-2", "10.9.9.9:9001", false); err == nil {
		t.Fatal("a second process with the same ID started")
	}
	if err := f.Admin("node-1").Join(bg, "node-2", raftAddr("node-2")); err != nil {
		t.Fatal(err)
	}
	if err := f.Admin("node-1").Join(bg, "node-2", raftAddr("node-2")); err != nil {
		t.Fatalf("joining twice must be a no-op: %v", err)
	}
	// Every member agrees on the configuration and the leader.
	for _, id := range []string{"node-1", "node-2"} {
		st, err := f.Admin(id).ClusterStatus(bg)
		if err != nil || st.LeaderID != "node-1" || st.Voters() != 2 || st.SelfID != id || st.IsLeader != (id == "node-1") {
			t.Fatalf("%s status = %+v, %v", id, st, err)
		}
		if m, ok := st.Member("node-1"); !ok || !m.Leader {
			t.Fatalf("%s does not mark the leader: %+v", id, st.Members)
		}
	}
}

func TestFakeClusterJoinRules(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*FakeCluster)
		call  func(*FakeCluster) error
		want  error
		after []string
	}{
		{
			name: "join on a follower",
			call: func(f *FakeCluster) error { return f.Admin("node-2").Join(bg, "node-4", raftAddr("node-4")) },
			want: ErrNotLeader, after: []string{"node-1", "node-2", "node-3"},
		},
		{
			name:  "join of a member that is not running keeps quorum when most members are live (3 of 4)",
			call:  func(f *FakeCluster) error { return f.Admin("node-1").Join(bg, "node-4", raftAddr("node-4")) },
			after: []string{"node-1", "node-2", "node-3", "node-4"},
		},
		{
			name: "join with two members down would need three live of four",
			setup: func(f *FakeCluster) {
				_ = f.Stop("node-3")
			},
			call: func(f *FakeCluster) error { return f.Admin("node-1").Join(bg, "node-4", raftAddr("node-4")) },
			want: ErrNoQuorum, after: []string{"node-1", "node-2", "node-3"},
		},
		{
			name: "join of a running member is accepted even with one member down",
			setup: func(f *FakeCluster) {
				_ = f.Stop("node-3")
				_ = f.Boot("node-4", raftAddr("node-4"), false)
			},
			call:  func(f *FakeCluster) error { return f.Admin("node-1").Join(bg, "node-4", raftAddr("node-4")) },
			after: []string{"node-1", "node-2", "node-3", "node-4"},
		},
		{
			name: "join on a stopped member",
			setup: func(f *FakeCluster) {
				_ = f.Stop("node-1")
			},
			call: func(f *FakeCluster) error { return f.Admin("node-1").Join(bg, "node-4", raftAddr("node-4")) },
			want: ErrUnreachable, after: []string{"node-1", "node-2", "node-3"},
		},
		{
			name: "invalid identifiers are refused before anything changes",
			call: func(f *FakeCluster) error { return f.Admin("node-1").Join(bg, "bad id", raftAddr("node-4")) },
			want: &Error{Status: 422}, after: []string{"node-1", "node-2", "node-3"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := threeMembers(t, 3)
			if tc.setup != nil {
				tc.setup(f)
			}
			err := tc.call(f)
			switch want := tc.want.(type) {
			case nil:
				if err != nil {
					t.Fatalf("error = %v", err)
				}
			case *Error:
				var got *Error
				if !errors.As(err, &got) || got.Status != want.Status {
					t.Fatalf("error = %v, want status %d", err, want.Status)
				}
			default:
				if !errors.Is(err, want) {
					t.Fatalf("error = %v, want %v", err, want)
				}
			}
			if got := f.Members(); !slices.Equal(got, tc.after) {
				t.Fatalf("members = %v, want %v", got, tc.after)
			}
		})
	}
}

func TestFakeClusterJoinOfUnreachableMemberToSingleMemberCluster(t *testing.T) {
	// The hazard behind the "join only a running member" rule: AddVoter makes the new member
	// vote at once, so a one-member cluster that adds a member which is not up cannot commit.
	f := NewFakeCluster(3)
	_ = f.Boot("node-1", raftAddr("node-1"), true)
	if err := f.Admin("node-1").Join(bg, "node-2", raftAddr("node-2")); !errors.Is(err, ErrNoQuorum) {
		t.Fatalf("join of an unstarted member = %v, want ErrNoQuorum", err)
	}
	if got := f.Members(); !slices.Equal(got, []string{"node-1"}) {
		t.Fatalf("members = %v", got)
	}
	// A running member at the wrong address is as good as absent: the address is what peers dial.
	_ = f.Boot("node-2", "10.0.0.2:9001", false)
	if err := f.Admin("node-1").Join(bg, "node-2", "10.0.0.99:9001"); !errors.Is(err, ErrNoQuorum) {
		t.Fatalf("join at the wrong address = %v, want ErrNoQuorum", err)
	}
	// Re-announcing the right address (AutoJoin heals a changed address the same way) works.
	if err := f.Admin("node-1").Join(bg, "node-2", "10.0.0.2:9001"); err != nil {
		t.Fatal(err)
	}
}

func TestFakeClusterQuorumLoss(t *testing.T) {
	f := threeMembers(t, 3)
	writeObjects(t, f, 5)
	_ = f.Stop("node-2")
	if f.Leader() != "node-1" {
		t.Fatalf("one member down must keep the leader, got %q", f.Leader())
	}
	if err := f.Write("node-1", "still-writable", 10); err != nil {
		t.Fatalf("write with 2 of 3 live: %v", err)
	}
	_ = f.Stop("node-1") // leader gone as well: 1 of 3 live
	if f.Leader() != "" {
		t.Fatalf("leader = %q without a quorum", f.Leader())
	}
	st, err := f.Admin("node-3").ClusterStatus(bg)
	if err != nil || st.LeaderID != "" || st.IsLeader || st.Voters() != 3 {
		t.Fatalf("status without quorum = %+v, %v", st, err)
	}
	if err := f.Write("node-3", "no-quorum", 10); !errors.Is(err, ErrNoQuorum) {
		t.Fatalf("write without quorum = %v", err)
	}
	if err := f.Admin("node-3").Join(bg, "node-4", raftAddr("node-4")); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("join without a leader = %v, want ErrNotLeader", err)
	}
	if err := f.Admin("node-3").Leave(bg, "node-1"); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("leave without a leader = %v, want ErrNotLeader", err)
	}
	if _, err := f.Admin("node-1").ClusterStatus(bg); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("a stopped member answers %v, want ErrUnreachable", err)
	}
	_ = f.Start("node-2") // 2 of 3: the cluster recovers and elects the lowest live ID
	if f.Leader() != "node-2" {
		t.Fatalf("leader after recovery = %q, want node-2", f.Leader())
	}
	if err := f.Write("node-2", "recovered", 10); err != nil {
		t.Fatalf("write after recovery: %v", err)
	}
	_ = f.Start("node-1")
	if f.Leader() != "node-2" {
		t.Fatalf("a returning member must not steal leadership, got %q", f.Leader())
	}
}

func TestFakeClusterLeaveRules(t *testing.T) {
	tests := []struct {
		name   string
		setup  func(*FakeCluster)
		via    string
		leave  string
		want   error
		after  []string
		leader string
	}{
		{name: "leave a live member of a healthy cluster", via: "node-1", leave: "node-3", after: []string{"node-1", "node-2"}, leader: "node-1"},
		{name: "leave on a follower", via: "node-2", leave: "node-3", want: ErrNotLeader, after: []string{"node-1", "node-2", "node-3"}, leader: "node-1"},
		{
			name:  "leave a live member while another is down would break quorum",
			setup: func(f *FakeCluster) { _ = f.Stop("node-3") },
			via:   "node-1", leave: "node-2", want: ErrNoQuorum, after: []string{"node-1", "node-2", "node-3"}, leader: "node-1",
		},
		{
			name:  "leave the dead member restores a two member quorum",
			setup: func(f *FakeCluster) { _ = f.Stop("node-3") },
			via:   "node-1", leave: "node-3", after: []string{"node-1", "node-2"}, leader: "node-1",
		},
		{name: "leave an unknown member succeeds and changes nothing", via: "node-1", leave: "node-9", after: []string{"node-1", "node-2", "node-3"}, leader: "node-1"},
		{name: "the leader leaves and another member takes over", via: "node-1", leave: "node-1", after: []string{"node-2", "node-3"}, leader: "node-2"},
		{
			name:  "leave when two of three are down",
			setup: func(f *FakeCluster) { _ = f.Stop("node-2"); _ = f.Stop("node-3") },
			via:   "node-1", leave: "node-3", want: ErrNotLeader, after: []string{"node-1", "node-2", "node-3"}, leader: "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := threeMembers(t, 3)
			if tc.setup != nil {
				tc.setup(f)
			}
			err := f.Admin(tc.via).Leave(bg, tc.leave)
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
			if got := f.Members(); !slices.Equal(got, tc.after) {
				t.Fatalf("members = %v, want %v", got, tc.after)
			}
			if f.Leader() != tc.leader {
				t.Fatalf("leader = %q, want %q", f.Leader(), tc.leader)
			}
		})
	}
	t.Run("the last member cannot leave", func(t *testing.T) {
		f := NewFakeCluster(1)
		_ = f.Boot("node-1", raftAddr("node-1"), true)
		if err := f.Admin("node-1").Leave(bg, "node-1"); !errors.Is(err, ErrNoQuorum) {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("a two member cluster loses quorum when either member is down", func(t *testing.T) {
		f := NewFakeCluster(2)
		_ = f.Boot("node-1", raftAddr("node-1"), true)
		_ = f.Boot("node-2", raftAddr("node-2"), false)
		if err := f.Admin("node-1").Join(bg, "node-2", raftAddr("node-2")); err != nil {
			t.Fatal(err)
		}
		_ = f.Stop("node-2")
		if f.Leader() != "" {
			t.Fatalf("leader = %q: two members tolerate no failure", f.Leader())
		}
	})
}

func TestFakeClusterDrain(t *testing.T) {
	f := threeMembers(t, 3)
	if err := f.Admin("node-1").Drain(bg, "node-2"); err != nil { // forwarded to another member
		t.Fatal(err)
	}
	st, _ := f.Admin("node-2").ClusterStatus(bg)
	if st.Writable {
		t.Fatal("drained member reports writable")
	}
	if err := f.Write("node-2", "k", 1); !errors.Is(err, ErrDrained) {
		t.Fatalf("write through a drained member = %v", err)
	}
	if err := f.Write("node-1", "k", 1); err != nil {
		t.Fatalf("other members keep writing: %v", err)
	}
	if st, _ := f.Admin("node-1").ClusterStatus(bg); !st.Writable {
		t.Fatal("draining node-2 must not drain node-1")
	}
	if err := f.Admin("node-3").Undrain(bg, "node-2"); err != nil {
		t.Fatal(err)
	}
	if err := f.Write("node-2", "k2", 1); err != nil {
		t.Fatalf("write after undrain: %v", err)
	}
	if err := f.Admin("node-1").Drain(bg, "node-9"); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("drain of an unknown member = %v", err)
	}
	if err := f.Admin("node-1").Drain(bg, ""); err == nil {
		t.Fatal("an empty member ID must not mean \"the member asked\"")
	}
	_ = f.Stop("node-3")
	if err := f.Admin("node-1").Drain(bg, "node-3"); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("drain of a stopped member = %v", err)
	}
}

// Placement and repair are modelled per member, so the totals over all members are what a panel
// has to aggregate.
func repairAll(t *testing.T, f *FakeCluster, ids ...string) map[string]RepairStatus {
	t.Helper()
	for _, id := range ids {
		if err := f.Admin(id).Repair(bg); err != nil {
			t.Fatalf("repair %s: %v", id, err)
		}
	}
	f.Settle()
	out := map[string]RepairStatus{}
	for _, id := range ids {
		st, err := f.Admin(id).RepairStatus(bg)
		if err != nil {
			t.Fatal(err)
		}
		out[id] = st
	}
	return out
}

func sum(m map[string]RepairStatus, f func(RepairStatus) int) int {
	n := 0
	for _, s := range m {
		n += f(s)
	}
	return n
}

func TestFakeClusterRepairProgress(t *testing.T) {
	now := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	f := threeMembers(t, 2)
	f.SetClock(func() time.Time { now = now.Add(time.Second); return now })
	f.SetRepairBatch(4)
	writeObjects(t, f, 60)
	for i := range 60 {
		if c := f.Copies(fmt.Sprintf("obj-%03d", i)); len(c) != 2 {
			t.Fatalf("object %d has %d copies on 3 live members with replicas=2", i, len(c))
		}
	}

	// Before any scan there is nothing to report.
	if st, _ := f.Admin("node-1").RepairStatus(bg); st.LastRun != nil || st.Settled() {
		t.Fatalf("status before a scan = %+v", st)
	}

	// A member loses its disk (replaced VPS): the objects it held are one copy short.
	f.Wipe("node-3")
	short := 0
	for i := range 60 {
		if len(f.Copies(fmt.Sprintf("obj-%03d", i))) == 1 {
			short++
		}
	}
	if short == 0 {
		t.Fatal("test setup: wiping node-3 left no object short")
	}

	// The scan runs over several steps; the API only ever shows completed scans.
	for _, id := range []string{"node-1", "node-2", "node-3"} {
		if err := f.Admin(id).Repair(bg); err != nil {
			t.Fatal(err)
		}
	}
	if !f.RepairRunning("node-1") {
		t.Fatal("repair did not start")
	}
	if err := f.Admin("node-1").Repair(bg); err != nil { // a second trigger while running is a no-op
		t.Fatal(err)
	}
	f.Step()
	if st, _ := f.Admin("node-1").RepairStatus(bg); st.LastRun != nil {
		t.Fatalf("a scan in progress must not show as completed: %+v", st)
	}
	f.Settle()
	got := map[string]RepairStatus{}
	for _, id := range []string{"node-1", "node-2", "node-3"} {
		st, err := f.Admin(id).RepairStatus(bg)
		if err != nil || st.LastRun == nil {
			t.Fatalf("%s: %+v, %v", id, st, err)
		}
		got[id] = st
	}
	// Primaries partition the objects, so the members' scans add up to everything exactly once.
	if n := sum(got, func(s RepairStatus) int { return s.Scanned }); n != 60 {
		t.Fatalf("scanned %d objects over all members, want 60", n)
	}
	if n := sum(got, func(s RepairStatus) int { return s.Repaired }); n != short {
		t.Fatalf("repaired %d, want the %d that were short", n, short)
	}
	if b := sum(got, func(s RepairStatus) int { return int(s.BytesCopied) }); b != short*1024 {
		t.Fatalf("bytes copied = %d", b)
	}
	if sum(got, func(s RepairStatus) int { return s.Unrecoverable + s.Undecidable }) != 0 {
		t.Fatalf("unexpected unrecoverable or undecidable: %+v", got)
	}
	for i := range 60 {
		if c := f.Copies(fmt.Sprintf("obj-%03d", i)); len(c) != 2 {
			t.Fatalf("object %d has copies %v after repair", i, c)
		}
	}
	// A second pass finds nothing: every member is settled.
	again := repairAll(t, f, "node-1", "node-2", "node-3")
	for id, st := range again {
		if !st.Settled() {
			t.Fatalf("%s not settled on the second pass: %+v", id, st)
		}
	}
}

func TestFakeClusterReplaceLostMember(t *testing.T) {
	// The owner-confirmed "replace member" flow: leave the dead member, add a new one, repair.
	f := threeMembers(t, 2)
	writeObjects(t, f, 40)
	_ = f.Stop("node-3") // node-3's node is gone for good
	if err := f.Admin("node-1").Leave(bg, "node-3"); err != nil {
		t.Fatalf("leave of the dead member: %v", err)
	}
	if err := f.Boot("node-4", raftAddr("node-4"), false); err != nil {
		t.Fatal(err)
	}
	if err := f.Admin("node-1").Join(bg, "node-4", raftAddr("node-4")); err != nil {
		t.Fatal(err)
	}
	got := repairAll(t, f, "node-1", "node-2", "node-4")
	if n := sum(got, func(s RepairStatus) int { return s.Unrecoverable }); n != 0 {
		t.Fatalf("unrecoverable = %d with replicas=2 and one lost member", n)
	}
	for i := range 40 {
		if c := f.Copies(fmt.Sprintf("obj-%03d", i)); len(c) != 2 {
			t.Fatalf("object %d has copies %v", i, c)
		}
	}
	if st, _ := f.Admin("node-4").ClusterStatus(bg); st.Voters() != 3 || st.LeaderID != "node-1" {
		t.Fatalf("status = %+v", st)
	}
}

func TestFakeClusterRepairClassification(t *testing.T) {
	t.Run("one copy lost with the member is unrecoverable", func(t *testing.T) {
		f := threeMembers(t, 1)
		writeObjects(t, f, 30)
		lost := 0
		for i := range 30 {
			if c := f.Copies(fmt.Sprintf("obj-%03d", i)); len(c) == 1 && c[0] == "node-3" {
				lost++
			}
		}
		if lost == 0 {
			t.Fatal("test setup: node-3 holds nothing")
		}
		_ = f.Stop("node-3")
		if err := f.Admin("node-1").Leave(bg, "node-3"); err != nil {
			t.Fatal(err)
		}
		got := repairAll(t, f, "node-1", "node-2")
		if n := sum(got, func(s RepairStatus) int { return s.Unrecoverable }); n != lost {
			t.Fatalf("unrecoverable = %d, want %d", n, lost)
		}
		if got["node-1"].Settled() && got["node-2"].Settled() {
			t.Fatal("a scan with unrecoverable objects must not look settled")
		}
	})
	t.Run("copies only on an unreachable member are undecidable, not lost", func(t *testing.T) {
		f := threeMembers(t, 2)
		writeObjects(t, f, 40)
		f.Wipe("node-1")     // replaced disk: its objects now have one copy
		_ = f.Stop("node-3") // and the member holding the other copy of some is unreachable (still a member)
		got := repairAll(t, f, "node-1", "node-2")
		if n := sum(got, func(s RepairStatus) int { return s.Undecidable }); n == 0 {
			t.Fatal("expected undecidable objects: their only copy is on an unreachable member")
		}
		if n := sum(got, func(s RepairStatus) int { return s.Unrecoverable }); n != 0 {
			t.Fatalf("a copy on an unreachable member must not be declared lost: %+v", got)
		}
		_ = f.Start("node-3")
		repairAll(t, f, "node-1", "node-2", "node-3") // copies what node-3 held
		for id, st := range repairAll(t, f, "node-1", "node-2", "node-3") {
			if !st.Settled() {
				t.Fatalf("%s not settled after the member returned: %+v", id, st)
			}
		}
		for i := range 40 {
			if c := f.Copies(fmt.Sprintf("obj-%03d", i)); len(c) != 2 {
				t.Fatalf("object %d has copies %v", i, c)
			}
		}
	})
	t.Run("a scan dies with its member", func(t *testing.T) {
		f := threeMembers(t, 2)
		writeObjects(t, f, 20)
		f.SetRepairBatch(1)
		_ = f.Admin("node-2").Repair(bg)
		_ = f.Stop("node-2")
		if f.RepairRunning("node-2") {
			t.Fatal("scan survived its member")
		}
		if _, err := f.Admin("node-2").RepairStatus(bg); !errors.Is(err, ErrUnreachable) {
			t.Fatalf("status of a stopped member = %v", err)
		}
	})
}

func TestStandaloneAdmin(t *testing.T) {
	var a ClusterAdmin = standaloneAdmin{}
	st, err := a.ClusterStatus(bg)
	if err != nil || st.Clustered || !st.Writable || len(st.Members) != 0 {
		t.Fatalf("status = %+v, %v", st, err)
	}
	for name, err := range map[string]error{
		"join":   a.Join(bg, "node-1", "10.0.0.1:9001"),
		"leave":  a.Leave(bg, "node-1"),
		"drain":  a.Drain(bg, "node-1"),
		"undrai": a.Undrain(bg, "node-1"),
		"repair": a.Repair(bg),
	} {
		if !errors.Is(err, ErrNotClustered) {
			t.Errorf("%s = %v, want ErrNotClustered", name, err)
		}
	}
	if _, err := a.RepairStatus(bg); !errors.Is(err, ErrNotClustered) {
		t.Errorf("repair status = %v", err)
	}
}
