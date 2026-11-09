package agent

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/dataplane"
)

// fakeSystemctl records systemctl calls.
type fakeSystemctl struct {
	mu    sync.Mutex
	calls []string
}

func (f *fakeSystemctl) run(_ context.Context, argv ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, strings.Join(argv, " "))
	return nil, nil
}

func (f *fakeSystemctl) list() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func systemdSup(t *testing.T, sc *fakeSystemctl) (*dataplane.Supervisor, string) {
	t.Helper()
	unitDir := t.TempDir()
	sup := &dataplane.Supervisor{Mode: dataplane.ModeSystemd, Exe: "/usr/local/bin/berth-agent", DataDir: "/var/lib/berth-agent",
		Socket: filepath.Join(t.TempDir(), "none.sock"), UnitDir: unitDir, Run: sc.run}
	unit := filepath.Join(unitDir, dataplane.UnitName)
	if err := os.WriteFile(unit, []byte(dataplane.UnitFile(sup.Exe, sup.DataDir)), 0o644); err != nil {
		t.Fatal(err)
	}
	return sup, unit
}

func resetDataplaneGlobals(t *testing.T) {
	prevCtl, prevSup := dpCtl.Load(), dpSup.Load()
	t.Cleanup(func() { dpCtl.Store(prevCtl); dpSup.Store(prevSup) })
}

// A rollback with the forwarder off (or a dataplane that failed at start) still disables and
// removes the dataplane's unit: with the previous binary it would crash-loop, enabled at boot.
func TestReleaseDataplaneWithForwarderOffStopsTheUnit(t *testing.T) {
	resetDataplaneGlobals(t)
	sc := &fakeSystemctl{}
	sup, unit := systemdSup(t, sc)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	dpCtl.Store(nil)
	dpSup.Store(&dataplaneSup{sup: sup, socket: sup.Socket, log: log, dataDir: t.TempDir()})
	releaseDataplane(context.Background())
	if got := strings.Join(sc.list(), ";"); got != "disable --now "+dataplane.UnitName+";daemon-reload" {
		t.Fatalf("systemctl calls %q", got)
	}
	if _, err := os.Stat(unit); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unit file still there: %v", err)
	}
}

// Releasing the dataplane stops the client's reconnect loop first: it must not write and enable
// the unit again after the rollback removed it.
func TestReleaseDataplaneDoesNotReenableTheUnit(t *testing.T) {
	resetDataplaneGlobals(t)
	sc := &fakeSystemctl{}
	sup, unit := systemdSup(t, sc)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	client := dataplane.NewClient(dataplane.ClientConfig{Socket: sup.Socket, Log: log, Ensure: sup.Ensure, StatusEvery: 50 * time.Millisecond})
	lctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		client.Start(lctx)
	}()
	dpCtl.Store(&dataplaneCtl{client: client, sup: sup, log: log, dataDir: t.TempDir(), stopLoop: func() {
		client.Retire()
		cancel()
		<-loopDone
	}})
	releaseDataplane(context.Background())
	time.Sleep(3 * time.Second) // the loop's Ensure runs after 3 failed connects (< 1 s)
	calls := sc.list()
	for i, c := range calls {
		if strings.HasPrefix(c, "disable") {
			for _, after := range calls[i+1:] {
				if strings.HasPrefix(after, "enable") {
					t.Fatalf("the unit was enabled again after the release: %q", calls)
				}
			}
		}
	}
	if _, err := os.Stat(unit); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unit file written again: %v (calls %q)", err, calls)
	}
}
