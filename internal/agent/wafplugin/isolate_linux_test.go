//go:build linux

package wafplugin

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/wafwire"
	"golang.org/x/sys/unix"
)

// Set BERTH_WAF_TEST_BINARY to a statically linked Linux berth-waf to exercise actual isolation.
func TestIsolationRuntime(t *testing.T) {
	binary := os.Getenv("BERTH_WAF_TEST_BINARY")
	if binary == "" {
		t.Skip("requires explicit Linux plugin binary and root namespace support")
	}
	if os.Geteuid() != 0 {
		t.Fatal("isolation integration test requires root")
	}
	if os.Getenv("BERTH_WAF_NNP_CHILD") == "1" {
		runtime.LockOSThread()
		if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
			t.Fatal(err)
		}
	} else {
		child := exec.Command(os.Args[0], "-test.run=^TestIsolationRuntime$")
		child.Env = append(os.Environ(), "BERTH_WAF_NNP_CHILD=1")
		if out, err := child.CombinedOutput(); err != nil {
			t.Fatalf("NoNewPrivileges child: %v %s", err, out)
		}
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
	cmd, e := isolatedCommand(root, f, &agentpb.SetWAFPlugin{CpuLimit: 1, MemoryLimitMb: 256})
	if e != nil {
		t.Fatal(e)
	}
	if len(cmd.Env) != 3 || len(cmd.ExtraFiles) != 1 || cmd.SysProcAttr.Credential.Uid == 0 {
		t.Fatal("unsafe execution contract")
	}
	if e = cmd.Start(); e != nil {
		t.Fatal(e)
	}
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
}
