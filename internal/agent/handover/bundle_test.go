//go:build linux

package handover

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func resetBundles(t *testing.T) {
	t.Helper()
	reset(t)
	mu.Lock()
	closeStashedLocked()
	inheritedBundles = map[string]bundle{}
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		closeStashedLocked()
		for name, b := range inheritedBundles {
			for _, f := range b.files {
				if f != nil {
					_ = f.Close()
				}
			}
			delete(inheritedBundles, name)
		}
		mu.Unlock()
	})
}

func closeOnExec(t *testing.T, fd uintptr) bool {
	t.Helper()
	flags, err := unix.FcntlInt(fd, unix.F_GETFD, 0)
	if err != nil {
		t.Fatalf("fd %d: %v", fd, err)
	}
	return flags&unix.FD_CLOEXEC != 0
}

func isOpen(fd uintptr) bool {
	_, err := unix.FcntlInt(fd, unix.F_GETFD, 0)
	return err == nil
}

// rawDup duplicates f without close-on-exec, as exec(2) leaves an inherited descriptor.
func rawDup(t *testing.T, f *os.File) uintptr {
	t.Helper()
	fd, err := unix.FcntlInt(f.Fd(), unix.F_DUPFD, 3)
	if err != nil {
		t.Fatal(err)
	}
	return uintptr(fd)
}

func udpFile(t *testing.T) *os.File {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f, err := pc.(*net.UDPConn).File()
	_ = pc.Close()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

// sealedManifest writes a manifest as Exec would and returns its descriptor.
func sealedManifest(t *testing.T, m manifest) *os.File {
	t.Helper()
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	f, err := newStateFile(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

// A bundle adopts TCP and UDP sockets (close-on-exec again) and leaves anything else alone.
func TestBundleAdoptsSocketsOnly(t *testing.T) {
	resetBundles(t)
	regular, err := os.CreateTemp(t.TempDir(), "ordinary")
	if err != nil {
		t.Fatal(err)
	}
	defer regular.Close()
	udp := rawDup(t, udpFile(t))
	tcp := rawDup(t, socketFile(t))
	if closeOnExec(t, udp) || closeOnExec(t, tcp) {
		t.Fatal("test setup: duplicates must be inheritable")
	}
	mf := sealedManifest(t, manifest{V: 1, Bundles: []manifestBundle{
		{Name: "dns", FDs: []int{int(regular.Fd()), int(udp), int(tcp)}, State: []byte("state")},
	}})
	t.Setenv(StateEnvKey, strconv.Itoa(int(mf.Fd())))
	mu.Lock()
	parsed = false
	parseLocked()
	mu.Unlock()
	if os.Getenv(StateEnvKey) != "" {
		t.Fatal("the manifest descriptor must not leak to child processes")
	}
	if !Inherited() {
		t.Fatal("bundles count as inherited")
	}
	files, state, ok := Take("dns")
	if !ok || string(state) != "state" || len(files) != 3 {
		t.Fatalf("take: %v %q %d", ok, state, len(files))
	}
	if files[0] != nil {
		t.Fatal("adopted a regular file")
	}
	if _, err := regular.WriteString("still open"); err != nil {
		t.Fatal("closed an unrelated file:", err)
	}
	for _, f := range files[1:] {
		if f == nil {
			t.Fatal("socket not adopted")
		}
		if !closeOnExec(t, f.Fd()) {
			t.Fatal("adopted socket is inheritable")
		}
		_ = f.Close()
	}
	if isOpen(mf.Fd()) {
		t.Fatal("manifest descriptor still open")
	}
	if _, _, ok := Take("dns"); ok {
		t.Fatal("taken twice")
	}
}

// A descriptor that is not a sealed memfd is never read or closed as a manifest.
func TestUnsealedManifestIgnored(t *testing.T) {
	resetBundles(t)
	f, err := os.CreateTemp(t.TempDir(), "manifest")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	_, _ = f.WriteString(`{"v":1,"bundles":[{"name":"x","fds":[0]}]}`)
	t.Setenv(StateEnvKey, strconv.Itoa(int(f.Fd())))
	mu.Lock()
	parsed = false
	parseLocked()
	mu.Unlock()
	if _, _, ok := Take("x"); ok {
		t.Fatal("read an unsealed file as a manifest")
	}
	if _, err := f.WriteString("x"); err != nil {
		t.Fatal("closed an unrelated file:", err)
	}
}

// Connected and UDP sockets are never adopted under a listener name.
func TestListenerNameRejectsNonListeningSockets(t *testing.T) {
	resetBundles(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	cf, err := c.(*net.TCPConn).File()
	if err != nil {
		t.Fatal(err)
	}
	defer cf.Close()
	if f := adopt(cf.Fd(), "edge"); f != nil {
		t.Fatal("adopted a connected socket as a listener")
	}
	if f := adopt(udpFile(t).Fd(), "edge"); f != nil {
		t.Fatal("adopted a UDP socket as a listener")
	}
}

// Nothing taken is closed by CloseUnused.
func TestCloseUnusedClosesBundles(t *testing.T) {
	resetBundles(t)
	fd := rawDup(t, socketFile(t))
	mf := sealedManifest(t, manifest{V: 1, Bundles: []manifestBundle{{Name: "gone", FDs: []int{int(fd)}}}})
	t.Setenv(StateEnvKey, strconv.Itoa(int(mf.Fd())))
	mu.Lock()
	parsed = false
	parseLocked()
	mu.Unlock()
	if !isOpen(fd) {
		t.Fatal("adopted socket closed early")
	}
	CloseUnused()
	if isOpen(fd) {
		t.Fatal("unused bundle socket leaked")
	}
}

func TestStashValidation(t *testing.T) {
	resetBundles(t)
	if err := Stash("a,b", nil, nil); err == nil {
		t.Fatal("invalid name accepted")
	}
	if err := Stash("x", []*os.File{nil}, nil); err == nil {
		t.Fatal("nil file accepted")
	}
	if err := Stash("x", nil, []byte("s")); err != nil {
		t.Fatal(err)
	}
	if err := Stash("x", nil, nil); err == nil {
		t.Fatal("duplicate name accepted")
	}
}

// A failed exec closes stashed sockets and leaves nothing behind.
func TestFailedExecClosesStash(t *testing.T) {
	resetBundles(t)
	f := udpFile(t)
	dup, err := syscall.Dup(int(f.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	syscall.CloseOnExec(dup)
	if err := Stash("dns", []*os.File{os.NewFile(uintptr(dup), "dup")}, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := Exec("/nonexistent/berth-agent"); err == nil {
		t.Fatal("exec unexpectedly succeeded")
	}
	if isOpen(uintptr(dup)) {
		t.Fatal("stashed socket still open after a failed exec")
	}
	if len(stashed) != 0 {
		t.Fatal("stash retained")
	}
}

// The real exec: a listener, a connected TCP pair, a UDP socket and a large state cross the
// process image; the bytes queued on each are still there, and a bundle nobody takes is closed.
func TestExecPassesBundles(t *testing.T) {
	const big = 3 << 20
	state := bytes.Repeat([]byte("0123456789abcdef"), big/16)
	switch os.Getenv("BERTH_BUNDLE_TEST_PHASE") {
	case "old":
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		s, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		var files []*os.File
		for _, x := range []interface{ File() (*os.File, error) }{ln.(*net.TCPListener), c.(*net.TCPConn), s.(*net.TCPConn), pc.(*net.UDPConn)} {
			f, err := x.File()
			if err != nil {
				t.Fatal(err)
			}
			files = append(files, f)
		}
		// Queued while nobody serves: a datagram, stream bytes and a pending connection.
		_, _ = c.Write([]byte("stream"))
		if _, err := pc.WriteTo([]byte("dgram"), pc.LocalAddr()); err != nil {
			t.Fatal(err)
		}
		pending, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_, _ = pending.Write([]byte("queued"))
		other := rawDupNoCloexecFree(t, socketFile(t))
		if err := Stash("net", files, state); err != nil {
			t.Fatal(err)
		}
		if err := Stash("unused", []*os.File{other}, nil); err != nil {
			t.Fatal(err)
		}
		_ = os.Setenv("BERTH_BUNDLE_TEST_PHASE", "new")
		_ = os.Setenv("BERTH_BUNDLE_TEST_UNUSED", strconv.Itoa(int(other.Fd())))
		exe, _ := os.Executable()
		t.Fatal(Exec(exe))
	case "new":
		files, got, ok := Take("net")
		if !ok || !bytes.Equal(got, state) || len(files) != 4 {
			t.Fatalf("take: ok=%v state=%d files=%d", ok, len(got), len(files))
		}
		if os.Getenv(StateEnvKey) != "" {
			t.Fatal("state env leaked")
		}
		for i, f := range files {
			if f == nil || !closeOnExec(t, f.Fd()) {
				t.Fatalf("file %d: %v not adopted or inheritable", i, f)
			}
		}
		unused, _ := strconv.Atoi(os.Getenv("BERTH_BUNDLE_TEST_UNUSED"))
		if !isOpen(uintptr(unused)) {
			t.Fatal("untaken bundle closed before CloseUnused")
		}
		CloseUnused()
		if isOpen(uintptr(unused)) {
			t.Fatal("untaken bundle leaked")
		}
		ln, err := net.FileListener(files[0])
		if err != nil {
			t.Fatal(err)
		}
		c, err := net.FileConn(files[1])
		if err != nil {
			t.Fatal(err)
		}
		s, err := net.FileConn(files[2])
		if err != nil {
			t.Fatal(err)
		}
		pc, err := net.FilePacketConn(files[3])
		if err != nil {
			t.Fatal(err)
		}
		_ = s.SetDeadline(time.Now().Add(5 * time.Second))
		buf := make([]byte, 6)
		if _, err := io.ReadFull(s, buf); err != nil || string(buf) != "stream" {
			t.Fatalf("stream: %q %v", buf, err)
		}
		_, _ = s.Write([]byte("back"))
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.ReadFull(c, buf[:4]); err != nil || string(buf[:4]) != "back" {
			t.Fatalf("stream back: %q %v", buf[:4], err)
		}
		_ = pc.SetDeadline(time.Now().Add(5 * time.Second))
		n, _, err := pc.ReadFrom(buf)
		if err != nil || string(buf[:n]) != "dgram" {
			t.Fatalf("datagram: %q %v", buf[:n], err)
		}
		_ = ln.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second))
		q, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		_ = q.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.ReadFull(q, buf); err != nil || string(buf) != "queued" {
			t.Fatalf("queued: %q %v", buf, err)
		}
		fmt.Println("BUNDLES OK")
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestExecPassesBundles$", "-test.timeout=30s", "-test.v")
	cmd.Env = append(os.Environ(), "BERTH_BUNDLE_TEST_PHASE=old")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "BUNDLES OK") {
		t.Fatalf("exec handover: %v\n%s", err, out)
	}
	if strings.Contains(string(out), StateEnvKey) {
		t.Fatal("state leaked into output")
	}
}

// rawDupNoCloexecFree duplicates f close-on-exec (as Stash expects) and leaves its lifetime to
// the caller.
func rawDupNoCloexecFree(t *testing.T, f *os.File) *os.File {
	t.Helper()
	fd, err := unix.FcntlInt(f.Fd(), unix.F_DUPFD_CLOEXEC, 3)
	if err != nil {
		t.Fatal(err)
	}
	return os.NewFile(uintptr(fd), "dup")
}
