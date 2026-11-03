//go:build linux

package wafplugin

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/wafwire"
)

// Set BERTH_WAF_TEST_BINARY to a statically linked Linux berth-waf to exercise actual isolation,
// including the resource limits and NoNewPrivs the binary applies to itself (cmd/berth-waf's
// harden) and, when the host has a writable cgroup v2 hierarchy, the agent-created cgroup.
func TestIsolationRuntime(t *testing.T) {
	binary := os.Getenv("BERTH_WAF_TEST_BINARY")
	if binary == "" {
		t.Skip("requires explicit Linux plugin binary and root namespace support")
	}
	if os.Geteuid() != 0 {
		t.Fatal("isolation integration test requires root")
	}
	root := t.TempDir()
	b, e := os.ReadFile(binary)
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(root, "berth-waf"), b, 0555); e != nil {
		t.Fatal(e)
	}
	ln, e := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(t.TempDir(), "waf.sock"), Net: "unix"})
	if e != nil {
		t.Fatal(e)
	}
	defer ln.Close()
	f, e := ln.File()
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	cmd, cgroupCleanup, e := isolatedCommand(root, f, &agentpb.SetWAFPlugin{CpuLimit: 1, MemoryLimitMb: 256})
	if e != nil {
		t.Fatal(e)
	}
	if len(cmd.Env) != 3 || len(cmd.ExtraFiles) != 1 || cmd.SysProcAttr.Credential.Uid == 0 {
		t.Fatal("unsafe execution contract")
	}
	if e = cmd.Start(); e != nil {
		t.Fatal(e)
	}
	cgroupCleanup()
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()

	client := wafwire.NewClient(ln.Addr().String())
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var hello wafwire.Hello
	for {
		if err := client.Call(ctx, "/hello", nil, &hello); err == nil {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("isolated plugin handshake failed")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if hello.Protocol != wafwire.Protocol {
		t.Fatal("protocol mismatch")
	}
	status, err := os.ReadFile(filepath.Join("/proc", fmt.Sprint(cmd.Process.Pid), "status"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(status), "Uid:\t65534\t65534\t65534\t65534") {
		t.Fatalf("wrong child uid: %s", status)
	}
	// Verified on the actual isolated plugin process, not the test harness: the harness setting
	// PR_SET_NO_NEW_PRIVS on itself proves nothing about whether cmd/berth-waf applied it.
	if !strings.Contains(string(status), "NoNewPrivs:\t1") {
		t.Fatalf("plugin did not set NoNewPrivs: %s", status)
	}
	for _, ns := range []string{"net", "pid", "mnt", "ipc"} {
		host, err := os.Readlink("/proc/self/ns/" + ns)
		if err != nil {
			t.Fatal(err)
		}
		child, err := os.Readlink(filepath.Join("/proc", fmt.Sprint(cmd.Process.Pid), "ns", ns))
		if err != nil || host == child {
			t.Fatalf("namespace %s not isolated: %v", ns, err)
		}
	}
	// When the test host has a writable cgroup v2 hierarchy, isolatedCommand should have put the
	// plugin in it. On a host without one this is a no-op (UseCgroupFD stays false); either way
	// isolation itself must not depend on it.
	if cmd.SysProcAttr.UseCgroupFD {
		procs, err := os.ReadFile(filepath.Join(cgroupRoot, "berth-waf", "cgroup.procs"))
		if err != nil || !strings.Contains(string(procs), fmt.Sprint(cmd.Process.Pid)) {
			t.Fatalf("plugin pid not placed in its cgroup: err=%v procs=%s", err, procs)
		}
	}
}
