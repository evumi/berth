package docker

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/evumi/berth/internal/agent/engine"
)

func TestParseSandboxDFOutput(t *testing.T) {
	// BusyBox / Alpine and GNU coreutils both emit POSIX 6-column rows under `df -k -P`.
	raw := `Filesystem           1024-blocks    Used Available Capacity Mounted on
none                    262144      1234    260910   1% /home/user
none                     65536        16     65520   0% /tmp
overlay               10485760   1234567   9251193  12% /
`
	got := parseSandboxDFOutput(raw)
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2 (%+v)", len(got), got)
	}
	if home := got[SandboxHomeDir]; home.usedBytes != 1234<<10 || home.limitBytes != 262144<<10 {
		t.Fatalf("/home/user = %+v, want used=%d limit=%d", home, 1234<<10, 262144<<10)
	}
	if tmp := got["/tmp"]; tmp.usedBytes != 16<<10 || tmp.limitBytes != 65536<<10 {
		t.Fatalf("/tmp = %+v, want used=%d limit=%d", tmp, 16<<10, 65536<<10)
	}
}

func TestParseTmpfsSizeBytes(t *testing.T) {
	cases := []struct {
		opts string
		want int64
	}{
		{"rw,nosuid,nodev,size=256m,uid=1000,gid=1000", 256 << 20},
		{"rw,nosuid,nodev,size=64M,mode=1777", 64 << 20},
		{"size=2g", 2 << 30},
		{"size=512k", 512 << 10},
		{"size=4096", 4096},
		{"rw,nosuid", 0},
		{"size=-1m", 0},
	}
	for _, tc := range cases {
		if got := parseTmpfsSizeBytes(tc.opts); got != tc.want {
			t.Errorf("parseTmpfsSizeBytes(%q) = %d, want %d", tc.opts, got, tc.want)
		}
	}
}

func TestSandboxCPUBaselineOutOfOrderShortDeltaIsolationAndCleanup(t *testing.T) {
	r := &Runtime{sbxPrev: map[string]sandboxCPUSample{}}
	t0 := time.Unix(1_700_000_000, 0)

	// 1. First heartbeat seeds baseline at t0 (0 mCPU).
	if got := r.recordSandboxCPU("ctr1", cpuSample{total: 0, at: t0}, true); got != 0 {
		t.Fatalf("first sample = %d, want 0", got)
	}
	// 2. Second heartbeat 10s later with 5s of CPU -> 500 mCPU.
	if got := r.recordSandboxCPU("ctr1", cpuSample{total: 5_000_000_000, at: t0.Add(10 * time.Second)}, true); got != 500 {
		t.Fatalf("second sample = %d, want 500", got)
	}
	// 3. Out-of-order older sample (t0 + 5s) returns 0 and MUST NOT overwrite baseline backwards.
	if got := r.recordSandboxCPU("ctr1", cpuSample{total: 2_000_000_000, at: t0.Add(5 * time.Second)}, true); got != 0 {
		t.Fatalf("out-of-order sample = %d, want 0", got)
	}
	if prev := r.sbxPrev["ctr1"]; !prev.at.Equal(t0.Add(10 * time.Second)) {
		t.Fatalf("out-of-order sample overwrote sbxPrev backwards: %+v", prev)
	}
	// 4. Short-delta heartbeat (10ms later with 10ms jiffy = would spike to 1000 mCPU) returns 0
	// and preserves baseline.
	if got := r.recordSandboxCPU("ctr1", cpuSample{total: 5_010_000_000, at: t0.Add(10*time.Second + 10*time.Millisecond)}, true); got != 0 {
		t.Fatalf("short-delta heartbeat = %d, want 0 (no spike)", got)
	}
	if prev := r.sbxPrev["ctr1"]; !prev.at.Equal(t0.Add(10 * time.Second)) {
		t.Fatalf("short-delta heartbeat mutated baseline: %+v", prev)
	}
	// 5. On-demand SandboxUsage 10ms later returns cached lastMilli (500, no 1000 mCPU spike)
	// and does NOT overwrite heartbeat's baseline.
	if got := r.recordSandboxCPU("ctr1", cpuSample{total: 5_010_000_000, at: t0.Add(10*time.Second + 10*time.Millisecond)}, false); got != 500 {
		t.Fatalf("short-delta on-demand usage = %d, want 500 (lastMilli)", got)
	}
	// 6. On-demand SandboxUsage 5s later computes fresh 200 mCPU WITHOUT stealing heartbeat's t0+10s baseline.
	if got := r.recordSandboxCPU("ctr1", cpuSample{total: 6_000_000_000, at: t0.Add(15 * time.Second)}, false); got != 200 {
		t.Fatalf("on-demand usage at +5s = %d, want 200", got)
	}
	if prev := r.sbxPrev["ctr1"]; !prev.at.Equal(t0.Add(10 * time.Second)) {
		t.Fatalf("on-demand SandboxUsage stole heartbeat baseline: %+v", prev)
	}
	// 7. Next heartbeat at t0+20s still sees the full 10s delta from t0+10s -> 500 mCPU.
	if got := r.recordSandboxCPU("ctr1", cpuSample{total: 10_000_000_000, at: t0.Add(20 * time.Second)}, true); got != 500 {
		t.Fatalf("next heartbeat = %d, want 500", got)
	}
	// 8. forgetSandboxState removes ctr1 from sbxPrev (no memory leak on idle nodes).
	r.forgetSandboxState("sbx_1", "ctr1")
	if _, exists := r.sbxPrev["ctr1"]; exists {
		t.Fatal("forgetSandboxState did not delete container from sbxPrev")
	}
}

func TestSandboxStatsRespectsContextCancelWhenSemFull(t *testing.T) {
	// Populate 16 running sandboxes where every /stats request hangs until cancelled.
	var list []container.Summary
	for i := range 16 {
		id := "ctr_" + string(rune('a'+i))
		list = append(list, container.Summary{
			ID:    id,
			State: container.StateRunning,
			Labels: map[string]string{
				LabelManaged: "1",
				LabelSandbox: "sbx_" + string(rune('a'+i)),
				LabelOrg:     "org_a",
			},
		})
	}
	var statsStarted atomic.Int32
	unblock := make(chan struct{})
	defer close(unblock)

	cli := newUnixDockerServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
			if strings.Contains(r.URL.RawQuery, LabelSandboxWarm) {
				_, _ = w.Write([]byte("[]"))
				return
			}
			_ = json.NewEncoder(w).Encode(list)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/stats"):
			statsStarted.Add(1)
			select {
			case <-r.Context().Done():
			case <-unblock:
			}
		default:
			http.NotFound(w, r)
		}
	}))

	rt := &Runtime{
		cli:     cli,
		engine:  engine.Config{Kind: engine.Docker},
		log:     slog.New(slog.DiscardHandler),
		sbxPrev: map[string]sandboxCPUSample{},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()

	start := time.Now()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = rt.SandboxStats(ctx)
	}()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("SandboxStats took %v to exit on ctx timeout", elapsed)
		}
	case <-time.After(time.Second):
		t.Fatal("SandboxStats hung after ctx cancellation with saturated semaphore")
	}
	if n := statsStarted.Load(); n > 8 {
		t.Fatalf("expected semaphore cap <=8 while hanging, saw %d", n)
	}
}
