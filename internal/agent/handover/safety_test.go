//go:build unix

package handover

import (
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func socketFile(t *testing.T) *os.File {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f, err := ln.(*net.TCPListener).File()
	ln.Close()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func TestDuplicateNamesAndFDsDoNotLeakOrDoubleAdopt(t *testing.T) {
	reset(t)
	a, b := socketFile(t), socketFile(t)
	adup, err := syscall.Dup(int(a.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	bdup, err := syscall.Dup(int(b.Fd()))
	if err != nil {
		syscall.Close(adup)
		t.Fatal(err)
	}
	afd, bfd := uintptr(adup), uintptr(bdup)
	parsed = false
	t.Setenv(EnvKey, fmt.Sprintf("edge=%d,edge=%d,alias=%d", afd, bfd, afd))
	mu.Lock()
	parseLocked()
	mu.Unlock()
	if len(inherited) != 1 || inherited["edge"] == nil {
		t.Fatalf("inherited=%v", inherited)
	}
	if _, err := unix.FcntlInt(bfd, unix.F_GETFD, 0); err == nil {
		t.Fatal("duplicate name leaked descriptor")
	}
	CloseUnused()
	if _, err := unix.FcntlInt(afd, unix.F_GETFD, 0); err == nil {
		t.Fatal("unused descriptor leaked")
	}
}

func TestMalformedInheritedFDDoesNotCloseRegularFile(t *testing.T) {
	reset(t)
	f, err := os.CreateTemp(t.TempDir(), "ordinary")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	parsed = false
	t.Setenv(EnvKey, fmt.Sprintf("file=%d,negative=-4,plus=+4,overflow=18446744073709551615", f.Fd()))
	CloseUnused()
	if _, err := f.WriteString("still open"); err != nil {
		t.Fatal("parser closed unrelated file:", err)
	}
}

func TestClosedListenerIsNotPrepared(t *testing.T) {
	reset(t)
	ln, err := Listen("edge", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Listen("edge", "127.0.0.1:0"); err == nil {
		t.Fatal("duplicate name overwrote live listener")
	}
	ln.Close()
	if err := Prepare(); err != nil || len(prepared) != 0 {
		t.Fatalf("closed listener prepared: %v %v", prepared, err)
	}
}

func TestFailedExecClosesPreparedDescriptors(t *testing.T) {
	reset(t)
	ln, err := Listen("edge", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := Prepare(); err != nil {
		t.Fatal(err)
	}
	fd := prepared["edge"].Fd()
	ln.Close()
	if err := Exec("/nonexistent/berth-agent"); err == nil {
		t.Fatal("exec unexpectedly succeeded")
	}
	if len(prepared) != 0 {
		t.Fatal("prepared files retained after failed exec")
	}
	if _, err := unix.FcntlInt(fd, unix.F_GETFD, 0); err == nil {
		t.Fatal("prepared socket remains open after exec failure")
	}
}

// This runs the actual exec path in a child test process, retaining the listening socket
// and its queued connection across replacement of the process image.
func TestExecPreservesListenerAcrossProcessImage(t *testing.T) {
	if phase := os.Getenv("BERTH_HANDOVER_TEST_PHASE"); phase != "" {
		if phase == "old" {
			ln, err := Listen("relay-test", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := ln.Addr().String()
			if err := Prepare(); err != nil {
				t.Fatal(err)
			}
			ln.Close()
			c, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = c.Write([]byte("queued"))
			_ = os.Setenv("BERTH_HANDOVER_TEST_PHASE", "new")
			_ = os.Setenv("BERTH_HANDOVER_TEST_ADDR", addr)
			exe, _ := os.Executable()
			t.Fatal(Exec(exe))
		}
		ln, err := Listen("relay-test", os.Getenv("BERTH_HANDOVER_TEST_ADDR"))
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		CloseUnused()
		_ = ln.(*listener).Listener.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second))
		c, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		body := make([]byte, 6)
		if _, err := io.ReadFull(c, body); err != nil || string(body) != "queued" {
			t.Fatalf("body=%q err=%v", body, err)
		}
		if !Inherited() {
			t.Fatal("inheritance not retained after parse")
		}
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestExecPreservesListenerAcrossProcessImage$", "-test.timeout=15s")
	cmd.Env = append(os.Environ(), "BERTH_HANDOVER_TEST_PHASE=old")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "PASS") {
		t.Fatalf("exec handover: %v\n%s", err, out)
	}
}

func TestExecFlagFailureRestoresEarlierCloseOnExec(t *testing.T) {
	f := socketFile(t)
	invalid, err := syscall.Dup(int(f.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	syscall.Close(invalid)
	if err := execWith("/nonexistent/berth-agent", []uintptr{f.Fd(), uintptr(invalid)}, nil); err == nil {
		t.Fatal("invalid descriptor accepted")
	}
	flags, err := unix.FcntlInt(f.Fd(), unix.F_GETFD, 0)
	if err != nil || flags&unix.FD_CLOEXEC == 0 {
		t.Fatalf("flags=%d err=%v", flags, err)
	}
}
