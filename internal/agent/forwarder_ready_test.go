package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/dataplane"
)

// serveDataplane runs a dataplane with the given start-up probe on a socket of its own.
func serveDataplane(t *testing.T, probe func() (bool, error)) string {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the dataplane's control socket checks peer credentials, Linux only")
	}
	dir, err := os.MkdirTemp("", "dp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, dataplane.SocketName)
	srv := dataplane.NewServer(dataplane.ServerConfig{Version: "test", Probe: probe, ProbeEvery: 10 * time.Millisecond})
	ln, err := dataplane.ListenSocket(sock)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = srv.Serve(ln); close(done) }()
	t.Cleanup(func() {
		_ = ln.Close()
		srv.CloseConns()
		<-done
		srv.Close()
	})
	return sock
}

// An agent that started without the forwarder because the dataplane could not serve yet
// restarts itself once the dataplane can, and only then.
func TestAgentRestartsWhenTheDataplaneTurnsReady(t *testing.T) {
	var up atomic.Bool
	sock := serveDataplane(t, func() (bool, error) {
		if up.Load() {
			return false, nil
		}
		return true, fmt.Errorf("DNS on port 53: %w", syscall.EADDRNOTAVAIL)
	})
	client := dataplane.NewClient(dataplane.ClientConfig{Socket: sock})
	if h, err := client.Connect(context.Background()); err != nil || h.Ready || !h.Retrying {
		t.Fatalf("hello %+v (%v)", h, err)
	}
	var restarts atomic.Int32
	done := make(chan struct{})
	go func() {
		restartWhenDataplaneReady(t.Context(), slog.New(slog.NewTextHandler(io.Discard, nil)), client,
			func() { restarts.Add(1) }, 10*time.Millisecond)
		close(done)
	}()
	time.Sleep(100 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("the watch ended while the dataplane was still checking")
	default:
	}
	if restarts.Load() != 0 {
		t.Fatal("restarted while the dataplane cannot serve")
	}
	up.Store(true)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("no restart after the dataplane turned ready")
	}
	if restarts.Load() != 1 {
		t.Fatalf("%d restarts, want 1", restarts.Load())
	}
}

// A dataplane that stops checking (the failure turned into one that stays) ends the watch
// without a restart.
func TestAgentKeepsRunningWhenTheDataplaneGivesUp(t *testing.T) {
	var busy atomic.Bool
	sock := serveDataplane(t, func() (bool, error) {
		if busy.Load() {
			return false, errors.New("DNS on port 53: address already in use")
		}
		return true, fmt.Errorf("DNS on port 53: %w", syscall.EADDRNOTAVAIL)
	})
	client := dataplane.NewClient(dataplane.ClientConfig{Socket: sock})
	var restarts atomic.Int32
	done := make(chan struct{})
	go func() {
		restartWhenDataplaneReady(t.Context(), slog.New(slog.NewTextHandler(io.Discard, nil)), client,
			func() { restarts.Add(1) }, 10*time.Millisecond)
		close(done)
	}()
	busy.Store(true)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the watch went on after the dataplane gave up")
	}
	if restarts.Load() != 0 {
		t.Fatal("restarted for a dataplane that cannot serve")
	}
}
