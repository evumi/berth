package objectstorage

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func members(n int, down ...int) (*clusterRecord, map[string]bool) {
	c := &clusterRecord{Replicas: 3}
	live := map[string]bool{}
	for i := range n {
		id := string(rune('a' + i))
		c.Members = append(c.Members, memberRecord{ServiceID: id, Joined: true, Status: memberReady})
		live[id] = true
	}
	for _, i := range down {
		live[string(rune('a'+i))] = false
	}
	return c, live
}

func TestClusterRules(t *testing.T) {
	t.Run("add", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			members     int
			down        []int
			adding      int
			wantQuorum  bool
			wantInvalid bool
		}{
			{"three to five", 3, nil, 2, false, false},
			{"three to four", 3, nil, 1, false, false},
			{"six is too many", 5, nil, 1, false, true},
			{"a member down", 3, []int{1}, 1, true, false},
			{"two down", 3, []int{0, 1}, 1, true, false},
		} {
			c, live := members(tc.members, tc.down...)
			err := checkAdd(c, live, tc.adding)
			e, _ := errors.AsType[*Error](err)
			switch {
			case tc.wantInvalid && (e == nil || e.Status != http.StatusUnprocessableEntity):
				t.Errorf("%s: %v", tc.name, err)
			case tc.wantQuorum && (e == nil || e.Status != http.StatusConflict):
				t.Errorf("%s: %v", tc.name, err)
			case !tc.wantInvalid && !tc.wantQuorum && err != nil:
				t.Errorf("%s: %v", tc.name, err)
			}
		}
	})
	t.Run("remove", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			members  int
			replicas int
			down     []int
			target   string
			ok       bool
		}{
			{"five to four", 5, 3, nil, "a", true},
			{"three is the floor", 3, 3, nil, "a", false},
			{"fewer members than copies", 5, 5, nil, "a", false},
			{"one down, remove a live one", 5, 3, []int{4}, "a", true},
			{"two down, remove a live one", 5, 3, []int{3, 4}, "a", false},
			{"two down, remove a dead one", 5, 3, []int{3, 4}, "e", true},
			{"three down", 5, 3, []int{2, 3, 4}, "e", false},
			{"unknown member", 5, 3, nil, "z", false},
		} {
			c, live := members(tc.members, tc.down...)
			c.Replicas = tc.replicas
			err := checkRemove(c, live, tc.target)
			if (err == nil) != tc.ok {
				t.Errorf("%s: %v", tc.name, err)
			}
			if tc.target == "z" && !errors.Is(err, core.ErrNotFound) {
				t.Errorf("%s: %v", tc.name, err)
			}
		}
	})
	t.Run("replace", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			members int
			down    []int
			target  string
			ok      bool
		}{
			{"one dead of three", 3, []int{1}, "b", true},
			{"two dead of three", 3, []int{1, 2}, "b", false},
			{"two dead of five", 5, []int{3, 4}, "e", true},
			{"three dead of five", 5, []int{2, 3, 4}, "e", false},
			{"all live", 3, nil, "a", true},
		} {
			c, live := members(tc.members, tc.down...)
			if err := checkReplace(c, live, tc.target); (err == nil) != tc.ok {
				t.Errorf("%s: %v", tc.name, err)
			}
		}
	})
	t.Run("sizes and replicas", func(t *testing.T) {
		for n, want := range map[int]bool{1: false, 2: false, 3: true, 4: false, 5: true, 6: false} {
			if validClusterSize(n) != want {
				t.Errorf("size %d", n)
			}
		}
		if defaultReplicas(3) != 3 || defaultReplicas(5) != 3 {
			t.Error("default replicas are min(members, 3)")
		}
		for _, tc := range []struct {
			r, n int
			ok   bool
		}{{2, 3, true}, {3, 3, true}, {1, 3, false}, {4, 3, false}, {5, 5, true}} {
			if err := validReplicas(tc.r, tc.n); (err == nil) != tc.ok {
				t.Errorf("replicas %d of %d: %v", tc.r, tc.n, err)
			}
		}
	})
	t.Run("raft address", func(t *testing.T) {
		if got := memberRaftAddr("berth-s3-abcd1234"); got != "berth-s3-abcd1234:9001" {
			t.Fatal(got)
		}
		// The client of WP2a accepts it as a Raft address and as a node ID.
		if err := validRaftAddr(memberRaftAddr("berth-s3-abcd1234")); err != nil {
			t.Fatal(err)
		}
		c := &clusterRecord{}
		if a, b := c.newRaftID(), c.newRaftID(); a != "n1" || b != "n2" || validMemberID(a) != nil {
			t.Fatal(a, b)
		}
	})
}

// The start script is fixed text: it edits the image's yaml for the replica count and nothing
// else, and refuses to start on anything that is not a plain count.
func TestClusterStartScript(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "vaults3.yaml")
	yaml := "cluster:\n  enabled: false\n  placement:\n    replica_count: 3           # keep >= 2\n    read_quorum: 2\n    write_quorum: 2\n    virtual_nodes: 128\n"
	if err := os.WriteFile(cfg, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	// The stand-in server prints the config it was started with.
	stub := "#!/bin/sh\n[ \"$1\" = \"-config\" ] || exit 9\ncat \"$2\"\n"
	if err := os.WriteFile(filepath.Join(bin, "vaults3"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	script := strings.Replace(clusterScript, "/etc/vaults3/vaults3.yaml", cfg, 1)
	run := func(replicas string) (string, error) {
		cmd := exec.Command("sh", "-c", script, core.StorageClusterArg)
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "TMPDIR=" + dir, "BERTH_S3_CLUSTER_REPLICAS=" + replicas}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	for replicas, want := range map[string][]string{
		"3": {"    replica_count: 3  ", "    read_quorum: 2\n", "    write_quorum: 2\n"},
		"5": {"    replica_count: 5  ", "    read_quorum: 2\n", "    write_quorum: 2\n"},
		"2": {"    replica_count: 2  ", "    read_quorum: 1\n", "    write_quorum: 1\n"},
	} {
		out, err := run(replicas)
		if err != nil {
			t.Fatalf("replicas %s: %v\n%s", replicas, err, out)
		}
		for _, w := range want {
			if !strings.Contains(out, w) {
				t.Errorf("replicas %s: %q missing from\n%s", replicas, w, out)
			}
		}
		if !strings.Contains(out, "virtual_nodes: 128") || !strings.Contains(out, "enabled: false") {
			t.Errorf("replicas %s: the rest of the file changed:\n%s", replicas, out)
		}
	}
	for _, bad := range []string{"", "1", "6", "3; reboot", "$(id)", "03", "x"} {
		if out, err := run(bad); err == nil {
			t.Errorf("replica count %q started the server:\n%s", bad, out)
		}
	}
	// The image's own file stays what it was.
	if b, _ := os.ReadFile(cfg); string(b) != yaml {
		t.Fatalf("the image's config was edited in place:\n%s", b)
	}
	// Peers, keys and secrets never travel in the script.
	for _, forbidden := range []string{"VAULTS3_SECRET_KEY", "VAULTS3_CLUSTER_SECRET", "BERTH_S3_PEER"} {
		if strings.Contains(clusterScript, forbidden) {
			t.Errorf("the script mentions %s", forbidden)
		}
	}
	if c := ClusterMemberCommand(); len(c) != 4 || c[0] != "sh" || c[1] != "-c" || c[3] != core.StorageClusterArg {
		t.Fatalf("command %v", c)
	}
	// The service is recognised as a member by its command alone.
	if core.StorageClusterMember(&core.Service{Platform: core.PlatformStorage, Command: MemberCommand()}) {
		t.Fatal("a standby's command is not a cluster member's")
	}
}

func TestClusterMemberConsistencyNote(t *testing.T) {
	cf := clusterSetup(t, 3)
	ctx := context.Background()
	cf.form(t)
	b, err := cf.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "uploads"}, "user")
	must(t, err)
	cf.tick()
	for _, mem := range cf.view(t).Members {
		if mem.Error != "" || mem.Status != memberReady {
			t.Fatalf("member %+v", mem)
		}
	}
	// A member that lags: the bucket is missing from its listing. It stays a ready voter and says so.
	delete(cf.c.objects, "uploads")
	cf.tick()
	for _, mem := range cf.view(t).Members {
		if !strings.Contains(mem.Error, "uploads") || mem.Status != memberReady {
			t.Fatalf("member %+v (bucket %s)", mem, b.Name)
		}
	}
	must(t, cf.c.CreateBucket(ctx, "uploads"))
	cf.tick()
	for _, mem := range cf.view(t).Members {
		if mem.Error != "" {
			t.Fatalf("member %+v", mem)
		}
	}
}

// The script writes cluster.peer_apis from BERTH_S3_CLUSTER_PEER_APIS: a follower forwards writes
// to the leader at the address peer_apis names, since Raft announces the leader's container address
// (unreachable from other nodes; seen on real hosts as 503 on every write landing on a follower).
func TestClusterStartScriptPeerAPIs(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "vaults3.yaml")
	yaml := "cluster:\n  enabled: false\n  peer_apis: {}\n  placement:\n    replica_count: 3\n    read_quorum: 2\n    write_quorum: 2\n"
	if err := os.WriteFile(cfg, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "vaults3"), []byte("#!/bin/sh\ncat \"$2\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	script := strings.Replace(clusterScript, "/etc/vaults3/vaults3.yaml", cfg, 1)
	run := func(peers string) (string, error) {
		cmd := exec.Command("sh", "-c", script, core.StorageClusterArg)
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "TMPDIR=" + dir, "BERTH_S3_CLUSTER_REPLICAS=3", "BERTH_S3_CLUSTER_PEER_APIS=" + peers}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	out, err := run("n1=berth-s3-aaaa1111:9000 n2=berth-s3-bbbb2222:9000")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	want := "  peer_apis:\n    n1: \"berth-s3-aaaa1111:9000\"\n    n2: \"berth-s3-bbbb2222:9000\"\n  placement:"
	if !strings.Contains(out, want) || strings.Contains(out, "peer_apis: {}") {
		t.Fatalf("config:\n%s", out)
	}
	if out, err := run(""); err != nil || !strings.Contains(out, "peer_apis: {}") {
		t.Fatalf("without peers the file must stay: %v\n%s", err, out)
	}
	for _, bad := range []string{"n1=evil\n:9000", "n1=a:9000;reboot", "x=a:9000", "n1=a:9000 n2=$(id):9000", "n1=A:9000"} {
		if out, err := run(bad); err == nil {
			t.Errorf("peer list %q started the server:\n%s", bad, out)
		}
	}
}

func TestPeersMissing(t *testing.T) {
	for _, tc := range []struct {
		applied, want string
		missing       bool
	}{
		{"n1=a:9000 n2=b:9000", "n1=a:9000 n2=b:9000", false},
		{"n1=a:9000 n2=b:9000 n3=c:9000", "n1=a:9000 n2=b:9000", false}, // a member left
		{"n1=a:9000 n2=b:9000", "n1=a:9000 n2=b:9000 n4=d:9000", true},  // one was added
		{"", "n1=a:9000", true}, // formed before peer_apis
	} {
		if got := peersMissing(tc.applied, tc.want); got != tc.missing {
			t.Errorf("peersMissing(%q, %q) = %v", tc.applied, tc.want, got)
		}
	}
}

func TestRepairSettled(t *testing.T) {
	for _, tc := range []struct {
		name        string
		round, prev int
		total       RepairView
		settled     bool
	}{
		{"nothing found", 1, 0, RepairView{}, true},
		{"first round always runs a second", 1, 0, RepairView{Repaired: 300}, false},
		{"backlog shrinking to fresh writes", 2, 300, RepairView{Repaired: 220}, true},
		{"backlog growing", 2, 200, RepairView{Repaired: 260}, false},
		{"equal under steady writes", 3, 220, RepairView{Repaired: 220}, true},
		{"undecidable keeps going", 3, 220, RepairView{Repaired: 10, Undecidable: 1}, false},
		{"unrecoverable keeps going", 4, 0, RepairView{Unrecoverable: 2}, false},
	} {
		if got := repairSettled(tc.round, tc.prev, tc.total); got != tc.settled {
			t.Errorf("%s: settled %v", tc.name, got)
		}
	}
}
