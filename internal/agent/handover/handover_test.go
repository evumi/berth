//go:build linux

// The agent hands sockets over only on Linux; darwin rejects the adopted listener in adopt's
// socket checks, so these tests run where the code runs.

package handover

import (
	"io"
	"net"
	"os"
	"syscall"
	"testing"
	"time"
)

func reset(t *testing.T) {
	t.Helper()
	mu.Lock()
	for _, f := range inherited {
		_ = f.Close()
	}
	for _, f := range prepared {
		_ = f.Close()
	}
	for _, ln := range active {
		_ = ln.(*listener).Listener.Close()
	}
	parsed, inherited, active, prepared = true, map[string]*os.File{}, nil, nil
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		for _, f := range inherited {
			_ = f.Close()
		}
		for _, f := range prepared {
			_ = f.Close()
		}
		for _, ln := range active {
			_ = ln.(*listener).Listener.Close()
		}
		inherited, active, prepared = nil, nil, nil
	})
}

// A connection made after the old listener closed waits in the accept queue and is accepted by
// the listener the next process adopts.
func TestPreparedSocketSurvivesCloseAndIsAdopted(t *testing.T) {
	reset(t)
	ln, err := Listen("edge", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := Prepare(); err != nil {
		t.Fatal(err)
	}
	_ = ln.Close() // the old process drains and closes its listener

	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial while handing over: %v", err)
	}
	defer c.Close()
	if _, err := c.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}

	// What exec(2) does: the next process finds the duplicate under its name.
	mu.Lock()
	dup, err := syscall.Dup(int(prepared["edge"].Fd()))
	mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	reset(t)
	inherited["edge"] = adopt(uintptr(dup), "edge")
	if inherited["edge"] == nil {
		_ = syscall.Close(dup)
		t.Fatalf("adopt rejected TCP socket fd %d", dup)
	}
	ln2, err := Listen("edge", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer ln2.Close()
	if ln2.Addr().String() != addr {
		t.Fatalf("adopted %s, want %s", ln2.Addr(), addr)
	}
	_ = ln2.(*listener).Listener.(*net.TCPListener).SetDeadline(time.Now().Add(2 * time.Second))
	s, err := ln2.Accept()
	if err != nil {
		t.Fatalf("queued connection not accepted: %v", err)
	}
	defer s.Close()
	buf := make([]byte, 4)
	if _, err := io.ReadFull(s, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("read %q, %v", buf, err)
	}
}

// An inherited socket bound elsewhere (the address flag changed) is not adopted.
func TestInheritedSocketForAnotherAddressIsReplaced(t *testing.T) {
	reset(t)
	old, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f, err := old.(*net.TCPListener).File()
	if err != nil {
		t.Fatal(err)
	}
	_ = old.Close()
	inherited["relay"] = f
	ln, err := Listen("relay", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if ln.Addr().String() == old.Addr().String() {
		t.Fatal("adopted a socket bound to a different address")
	}
}

func TestParseIgnoresMalformedPairs(t *testing.T) {
	mu.Lock()
	parsed, inherited = false, nil
	mu.Unlock()
	t.Setenv(EnvKey, "a=1,=5,b=x,c")
	CloseUnused()
	if os.Getenv(EnvKey) != "" {
		t.Fatal("the list must not leak to child processes")
	}
	if len(inherited) != 0 {
		t.Fatalf("adopted %v", inherited)
	}
}
