package docker

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"
)

func fakeProc(t *testing.T, root string, pid, sid int, comm, cgroup string) {
	t.Helper()
	dir := filepath.Join(root, strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stat := strconv.Itoa(pid) + " (" + comm + ") S 1 " + strconv.Itoa(sid) + " " + strconv.Itoa(sid) + " 34816 0 0"
	if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cgroup"), []byte(cgroup), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSignalSession(t *testing.T) {
	const cid = "4f1c0ffee4f1c0ffee4f1c0ffee4f1c0ffee4f1c0ffee4f1c0ffee4f1c0ffee1"
	in := "0::/system.slice/docker-" + cid + ".scope\n"
	other := "0::/system.slice/docker-aaaa.scope\n"
	root := t.TempDir()
	fakeProc(t, root, 100, 100, "sh", in)             // the exec's shell (session leader)
	fakeProc(t, root, 101, 100, "sleep) S 1 7 7", in) // a job; a hostile comm cannot fake the session
	fakeProc(t, root, 102, 100, "evil", other)        // same session id but another container
	fakeProc(t, root, 103, 55, "app", in)             // the container's main process: other session
	if err := os.MkdirAll(filepath.Join(root, "self"), 0o700); err != nil {
		t.Fatal(err)
	}

	var hit []int
	kill := func(pid int, sig syscall.Signal) error {
		if sig != syscall.SIGHUP {
			t.Fatalf("signal %v", sig)
		}
		hit = append(hit, pid)
		return nil
	}
	n, err := signalSession(root, 100, cid, syscall.SIGHUP, kill)
	if err != nil || n != 2 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	slices.Sort(hit)
	if !slices.Equal(hit, []int{100, 101}) {
		t.Fatalf("signalled %v", hit)
	}

	// A leader outside the container (a recycled PID, or a PID from another namespace) is refused.
	hit = nil
	if _, err := signalSession(root, 103, "bbbb", syscall.SIGHUP, kill); err == nil || len(hit) != 0 {
		t.Fatalf("err=%v hit=%v", err, hit)
	}
	if _, err := signalSession(root, 999, cid, syscall.SIGHUP, kill); err == nil || len(hit) != 0 {
		t.Fatalf("missing leader: err=%v hit=%v", err, hit)
	}
}
