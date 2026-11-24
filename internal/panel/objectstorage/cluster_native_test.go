package objectstorage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestVaultS3NativeCluster runs the cluster client against three real VaultS3 processes on
// loopback. It needs no container engine: point BERTH_TEST_VAULTS3_BIN at a vaults3 binary built
// from tag v5.0.16 (go build ./cmd/vaults3 in the upstream repository; internal/dashboard/dist must
// exist for go:embed) and it runs, otherwise it skips. It is a smoke test of the endpoints and
// payloads of cluster_client.go, not a substitute for gate G0 on real hosts.
func TestVaultS3NativeCluster(t *testing.T) {
	bin := os.Getenv("BERTH_TEST_VAULTS3_BIN")
	if bin == "" {
		t.Skip("set BERTH_TEST_VAULTS3_BIN to a vaults3 5.0.16 binary")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	const admin, adminSecret, clusterSecret = "berth-admin", "berth-admin-secret-for-test-only", "berth-cluster-secret-for-test-only"
	free := func() int {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		return l.Addr().(*net.TCPAddr).Port
	}
	type member struct {
		id        string
		api, raft int
		dir       string
		cmd       *exec.Cmd
		c         *s3Client
	}
	ids := []string{"n1", "n2", "n3"}
	members := map[string]*member{}
	peerAPIs := ""
	for _, id := range ids {
		m := &member{id: id, api: free(), raft: free(), dir: t.TempDir()}
		members[id] = m
		peerAPIs += fmt.Sprintf("    %s: \"127.0.0.1:%d\"\n", id, m.api)
	}
	start := func(m *member) {
		t.Helper()
		cfg := fmt.Sprintf(`server:
  address: "127.0.0.1"
  port: %d
storage:
  data_dir: %q
  metadata_dir: %q
  min_free_mb: 0
cluster:
  enabled: true
  node_id: %q
  bind_addr: "127.0.0.1"
  raft_port: %d
  api_port: %d
  bootstrap: %v
  data_dir: %q
  peer_apis:
%s  placement: {replica_count: 3, read_quorum: 2, write_quorum: 2, virtual_nodes: 128}
  repair: {interval_secs: -1}
`, m.api, filepath.Join(m.dir, "data"), filepath.Join(m.dir, "meta"), m.id, m.raft, m.api, m.id == "n1", filepath.Join(m.dir, "raft"), peerAPIs)
		path := filepath.Join(m.dir, "vaults3.yaml")
		if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		m.cmd = exec.Command(bin, "-config", path)
		// Secrets travel in the environment, never in argv.
		m.cmd.Env = append(os.Environ(), "VAULTS3_ACCESS_KEY="+admin, "VAULTS3_SECRET_KEY="+adminSecret, "VAULTS3_CLUSTER_SECRET="+clusterSecret)
		var logs bytes.Buffer
		m.cmd.Stdout, m.cmd.Stderr = &logs, &logs
		if err := m.cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = m.cmd.Process.Kill()
			_ = m.cmd.Wait()
			if t.Failed() {
				t.Logf("%s log tail:\n%s", m.id, tail(logs.String(), 3000))
			}
		})
		addr := fmt.Sprintf("127.0.0.1:%d", m.api)
		c, err := newS3Client(Connection{Endpoint: "http://" + addr, Region: Region, AccessKey: admin, SecretKey: adminSecret, Transport: fixedTransport(addr)})
		if err != nil {
			t.Fatal(err)
		}
		m.c = c.(*s3Client)
		deadline := time.Now().Add(60 * time.Second)
		for m.c.Verify(ctx) != nil {
			if time.Now().After(deadline) {
				t.Fatalf("%s did not become ready:\n%s", m.id, tail(logs.String(), 3000))
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	for _, id := range ids {
		start(members[id])
	}
	raftAddr := func(id string) string { return fmt.Sprintf("127.0.0.1:%d", members[id].raft) }
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		deadline := time.Now().Add(45 * time.Second)
		for !ok() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(250 * time.Millisecond)
		}
	}
	status := func(id string) ClusterStatus {
		t.Helper()
		st, err := members[id].c.ClusterStatus(ctx)
		if err != nil {
			t.Fatalf("status %s: %v", id, err)
		}
		return st
	}

	waitFor("n1 to lead", func() bool { st, err := members["n1"].c.ClusterStatus(ctx); return err == nil && st.IsLeader })
	if st := status("n2"); !st.Clustered || st.LeaderID != "" || len(st.Members) != 0 {
		t.Fatalf("a started, unjoined member reports %+v", st)
	}

	// Join: leader only; the follower says so in a way the client classifies.
	if err := members["n1"].c.Join(ctx, "n2", raftAddr("n2")); err != nil {
		t.Fatalf("join n2: %v", err)
	}
	waitFor("n2 to see the leader", func() bool { return status("n2").LeaderID == "n1" })
	if err := members["n2"].c.Join(ctx, "n3", raftAddr("n3")); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("join through a follower = %v, want ErrNotLeader", err)
	}
	if err := members["n1"].c.Join(ctx, "n3", raftAddr("n3")); err != nil {
		t.Fatalf("join n3: %v", err)
	}
	waitFor("n3 to see three voters", func() bool { st := status("n3"); return st.LeaderID == "n1" && st.Voters() == 3 })
	for _, id := range ids {
		st := status(id)
		if st.SelfID != id || st.LeaderID != "n1" || st.IsLeader != (id == "n1") || !st.Writable || len(st.Members) != 3 {
			t.Fatalf("%s status = %+v", id, st)
		}
	}

	// IAM replicates: a key issued through n1 signs requests on n3 (gate G0.1, loopback only).
	if err := members["n1"].c.CreateBucket(ctx, "smoke"); err != nil {
		t.Fatal(err)
	}
	cred, err := members["n1"].c.Grant(ctx, "smoke-user", "smoke-policy", "smoke", "write")
	if err != nil {
		t.Fatal(err)
	}
	addr3 := fmt.Sprintf("127.0.0.1:%d", members["n3"].api)
	app3, err := newS3Client(Connection{Endpoint: "http://" + addr3, Region: Region, AccessKey: cred.AccessKey, SecretKey: cred.SecretKey, Transport: fixedTransport(addr3)})
	if err != nil {
		t.Fatal(err)
	}
	waitFor("the application key to work on n3", func() bool {
		return app3.Write(ctx, "smoke", Object{Key: "hello.txt", Size: 5, ContentType: "text/plain"}, bytes.NewReader([]byte("hello"))) == nil
	})
	if _, err := members["n2"].c.Stat(ctx, "smoke", "hello.txt"); err != nil {
		t.Fatalf("object written through n3 is not visible on n2: %v", err)
	}

	// Repair is per member; status shows the completed scan.
	for _, id := range ids {
		if err := members[id].c.Repair(ctx); err != nil {
			t.Fatalf("repair %s: %v", id, err)
		}
	}
	for _, id := range ids {
		waitFor(id+" repair scan to complete", func() bool {
			rs, err := members[id].c.RepairStatus(ctx)
			return err == nil && rs.LastRun != nil
		})
		rs, _ := members[id].c.RepairStatus(ctx)
		t.Logf("repair %s: %+v", id, rs)
		if rs.Unrecoverable != 0 {
			t.Errorf("%s reports unrecoverable objects: %+v", id, rs)
		}
	}

	// Drain a member from another member (forwarded over the peer channel with the cluster secret).
	if err := members["n1"].c.Drain(ctx, "n2"); err != nil {
		t.Fatalf("drain n2: %v", err)
	}
	waitFor("n2 to report drained", func() bool { return !status("n2").Writable })
	if !status("n1").Writable {
		t.Fatal("draining n2 drained n1")
	}
	if err := members["n1"].c.Undrain(ctx, "n2"); err != nil {
		t.Fatalf("undrain n2: %v", err)
	}
	waitFor("n2 to report writable", func() bool { return status("n2").Writable })

	// Leave a member, then lose quorum, and record what the real API says (the client leaves such
	// errors unclassified; see clusterError).
	if err := members["n1"].c.Leave(ctx, "n3"); err != nil {
		t.Fatalf("leave n3: %v", err)
	}
	waitFor("two voters", func() bool { return status("n1").Voters() == 2 })
	if err := members["n1"].c.Leave(ctx, "unknown-member"); err != nil {
		t.Logf("leave of an unknown member: %v", err)
	}
	_ = members["n2"].cmd.Process.Kill()
	_ = members["n2"].cmd.Wait()
	joinCtx, joinCancel := context.WithTimeout(ctx, 40*time.Second)
	defer joinCancel()
	err = members["n1"].c.Join(joinCtx, "n9", "127.0.0.1:1")
	var ae *adminError
	if errors.As(err, &ae) {
		t.Logf("join without quorum: HTTP %d %q", ae.status, ae.message)
	} else {
		t.Logf("join without quorum: %v", err)
	}
	if !errors.Is(err, ErrNoQuorum) {
		t.Errorf("join without a quorum = %v, want ErrNoQuorum", err)
	}
}

func tail(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}
