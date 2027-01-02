package wafplugin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/wafwire"
)

func testManagerProfile() core.WAFProfile {
	p := core.DefaultWAFPlatform()
	p.Enabled = true
	s := core.DefaultWAFSettings()
	s.Production.Enabled = true
	return *core.EffectiveWAF(p, s, core.EnvProduction, nil)
}

// fakeClient points a wafwire.Client at an httptest server instead of a unix socket, so these
// tests can control what the "plugin" answers without a real berth-waf process.
func fakeClient(addr string) *wafwire.Client {
	return &wafwire.Client{HTTP: &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return net.Dial("tcp", addr)
	}}}}
}

func TestDisabledRestoreAndBounds(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	m := New(ctx, Config{DataDir: dir, Version: "v1.2.3"})
	if err := m.Set(ctx, &agentpb.SetWAFPlugin{Enabled: false}); err != nil {
		t.Fatal(err)
	}
	m.Close()
	if _, err := os.Stat(filepath.Join(dir, "waf-plugin.json")); err != nil {
		t.Fatal(err)
	}
	m = New(ctx, Config{DataDir: dir, Version: "v1.2.3"})
	defer m.Close()
	if m.Status().State != "disabled" {
		t.Fatal(m.Status())
	}
	if err := m.Configure(ctx, make([]core.WAFProfile, wafwire.MaxProfiles+1)); err == nil {
		t.Fatal("unbounded profiles")
	}
	for i := range 1100 {
		// Distinct clients: identical events would merge into one (TestEventsMerge...).
		m.Event(core.WAFEvent{At: time.Now(), OrgID: fmt.Sprint(i % 3), ClientIP: fmt.Sprintf("10.0.%d.%d", i>>8, i&255)})
	}
	// The queue itself still caps at 1000 (100 of the 1100 dropped); draining now takes most of
	// a full queue in one call (eventDrainBatch) instead of a tenth of it.
	if m.Status().Dropped != 100 || len(m.Events()) != eventDrainBatch {
		t.Fatal("unbounded event queue")
	}
	if remaining := len(m.Events()); remaining != 1000-eventDrainBatch {
		t.Fatalf("remaining queued events = %d, want %d", remaining, 1000-eventDrainBatch)
	}
	// Disabled is not down: nothing was asked of the engine, so nothing failed (see
	// TestInspectCountsOnlyWhatARequestedPluginDid for a plugin that was asked for).
	if _, err := m.Inspect(ctx, wafwire.Request{}); err == nil || m.Status().Failures != 0 || m.Status().Inspections != 0 {
		t.Fatal("a disabled plugin counted engine work")
	}
}

// Before the fix, every wake (including Set re-sending an identical persisted command, which
// the panel does on every agent Hello) unconditionally stopped a running plugin and made run()
// re-handshake it from scratch, failing in-flight inspections for no reason. run() now only
// tears the process down when restartNeeded reports a material difference, or an explicit
// force. This exercises that decision directly: a real end-to-end run() cycle needs a running
// isolated plugin, which (like TestIsolationRuntime) requires a root Linux agent and is not
// exercised here.
func TestRestartNeededOnlyOnMaterialChange(t *testing.T) {
	m := &Manager{}
	running := &agentpb.SetWAFPlugin{Enabled: true, Version: "v1.0.0", Sha256: strings.Repeat("a", 64), Url: "https://example.com/a", CpuLimit: 2, MemoryLimitMb: 256}
	m.desired = running
	m.active = running
	if m.restartNeeded() {
		t.Fatal("identical desired/active should not need a restart")
	}

	// Re-sending the exact same command (what OnHello triggers via Set) must not force one either.
	same := &agentpb.SetWAFPlugin{Enabled: true, Version: "v1.0.0", Sha256: running.Sha256, Url: running.Url, CpuLimit: 2, MemoryLimitMb: 256}
	m.desired = same
	if m.restartNeeded() {
		t.Fatal("re-sending an identical command should not need a restart")
	}

	// An incidental field (the download URL, re-staged under a new path) is not material.
	m.desired = &agentpb.SetWAFPlugin{Enabled: true, Version: "v1.0.0", Sha256: running.Sha256, Url: "https://example.com/b", CpuLimit: 2, MemoryLimitMb: 256}
	if m.restartNeeded() {
		t.Fatal("a URL-only change should not need a restart")
	}

	for _, tt := range []struct {
		name string
		d    *agentpb.SetWAFPlugin
	}{
		{"version bump", &agentpb.SetWAFPlugin{Enabled: true, Version: "v1.1.0", Sha256: running.Sha256, CpuLimit: 2, MemoryLimitMb: 256}},
		{"checksum change", &agentpb.SetWAFPlugin{Enabled: true, Version: "v1.0.0", Sha256: strings.Repeat("b", 64), CpuLimit: 2, MemoryLimitMb: 256}},
		{"cpu change", &agentpb.SetWAFPlugin{Enabled: true, Version: "v1.0.0", Sha256: running.Sha256, CpuLimit: 4, MemoryLimitMb: 256}},
		{"memory change", &agentpb.SetWAFPlugin{Enabled: true, Version: "v1.0.0", Sha256: running.Sha256, CpuLimit: 2, MemoryLimitMb: 512}},
		{"disabled", &agentpb.SetWAFPlugin{Enabled: false}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := &Manager{desired: tt.d, active: running}
			if !m.restartNeeded() {
				t.Fatal("material change should need a restart")
			}
		})
	}

	// A forced restart applies even with no material change, and is consumed (one-shot).
	m2 := &Manager{desired: running, active: running, forceRestart: true}
	if !m2.restartNeeded() {
		t.Fatal("forced restart ignored")
	}
	if m2.restartNeeded() {
		t.Fatal("force flag should be consumed after one restart")
	}
}

// A /configure rejection (the plugin answered, it just didn't like the data) must never make
// Set/run restart a perfectly healthy process — that would just crash-loop the node's WAF over
// bad data that a restart cannot fix. It still surfaces as an error and in status.
func TestConfigureRejectionNeverForcesRestart(t *testing.T) {
	var calls int32
	// The real engine's /configure always answers 200, with per-profile failures (if any) in
	// the body — never a non-200 for a rejected profile (see engine.go's handler).
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(wafwire.ConfigureResult{Failed: []core.WAFConfigureFailure{{ProfileID: "p1", Reason: "invalid profile"}}})
	}))
	defer ts.Close()

	m := &Manager{}
	m.client.Store(fakeClient(ts.Listener.Addr().String()))
	err := m.Configure(context.Background(), []core.WAFProfile{testManagerProfile()})
	if err == nil {
		t.Fatal("a rejected configure must surface as an error")
	}
	if atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("configure called %d times, want 1", calls)
	}
	if m.forceRestart {
		t.Fatal("a rejected /configure must never force a restart: the process is fine, the data was bad")
	}
	if len(m.status.RejectedProfiles) != 1 || m.status.RejectedProfiles[0].ProfileID != "p1" {
		t.Fatalf("status.RejectedProfiles = %+v", m.status.RejectedProfiles)
	}
}

// An actually unreachable plugin (no HTTP answer at all, not just a non-200) is the case worth
// a restart attempt: the process may be dead or stuck.
func TestConfigureTransportFailureForcesRestart(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("plugin should not have been reachable")
	}))
	addr := ts.Listener.Addr().String()
	ts.Close() // nothing listens at addr any more

	m := &Manager{}
	m.client.Store(fakeClient(addr))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := m.Configure(ctx, []core.WAFProfile{testManagerProfile()}); err == nil {
		t.Fatal("an unreachable plugin should surface as an error")
	}
	if !m.forceRestart {
		t.Fatal("an unreachable plugin should be a reason to attempt a restart")
	}
}

func TestBlockWindowLast24h(t *testing.T) {
	var w blockWindow
	base := time.Date(2026, 11, 3, 12, 30, 0, 0, time.UTC)
	w.add(base.Add(-26 * time.Hour)) // outside the window
	w.add(base.Add(-24 * time.Hour)) // the oldest whole hour still counted
	w.add(base.Add(-2 * time.Hour))
	w.add(base)
	w.add(base)
	if got := w.last24h(base); got != 4 {
		t.Fatalf("last24h = %d, want 4", got)
	}
	// 30 hours later every bucket above has aged out; a new block starts the count over.
	later := base.Add(30 * time.Hour)
	w.add(later)
	if got := w.last24h(later); got != 1 {
		t.Fatalf("last24h after rollover = %d, want 1", got)
	}
	m := &Manager{}
	s := m.Status()
	if s.Blocked24h == nil || *s.Blocked24h != 0 || s.Profiles == nil || *s.Profiles != 0 {
		t.Fatalf("status without traffic should report zero, not unknown: %+v", s)
	}
}

// The agent admits as many requests awaiting response inspection as the engine, given the same
// memory budget, keeps; none while no plugin runs (the edge then uses its default).
func TestResponseCapacityFollowsTheRunningPlugin(t *testing.T) {
	m := &Manager{}
	if got := m.ResponseCapacity(); got != 0 {
		t.Fatalf("no plugin running: %d", got)
	}
	for _, mb := range []int32{64, 256, 1024, 4096} {
		m.runningMemoryMB.Store(mb)
		if got := m.ResponseCapacity(); got != wafwire.ResponseTransactions(int(mb)) {
			t.Fatalf("%d MiB: %d, want %d", mb, got, wafwire.ResponseTransactions(int(mb)))
		}
	}
	if got := m.Capacity(); got != 0 {
		t.Fatalf("no plugin CPU running: %d", got)
	}
	for _, cpu := range []int32{1, 2, 4, 32} {
		m.runningCPU.Store(cpu)
		if got := m.Capacity(); got != wafwire.Concurrency(int(cpu)) {
			t.Fatalf("%d CPU: %d, want %d", cpu, got, wafwire.Concurrency(int(cpu)))
		}
	}
}

// Custom rules are the edge's: the engine's /configure never sees them (its decoder rejects
// unknown fields, and a rule edit must not look like a different profile).
func TestConfigureStripsCustomRules(t *testing.T) {
	var body []byte
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(wafwire.ConfigureResult{})
	}))
	defer ts.Close()
	m := &Manager{}
	m.client.Store(fakeClient(ts.Listener.Addr().String()))
	p := testManagerProfile()
	p.Rules = []core.WAFRule{{Code: 970000, Enabled: true, Action: "block", Scope: "all",
		Conditions: []core.WAFCondition{{Field: "path", Op: "under", Values: []string{"/wp-admin"}}}}}
	in := []core.WAFProfile{p}
	if err := m.Configure(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "rules") || strings.Contains(string(body), "wp-admin") {
		t.Fatalf("the engine was sent the rules: %s", body)
	}
	if len(in[0].Rules) != 1 {
		t.Fatal("Configure modified the caller's slice")
	}
	if len(m.profiles) != 1 || len(m.profiles[0].Rules) != 0 {
		t.Fatalf("held profiles %+v", m.profiles)
	}
}

func TestCountRuleHit(t *testing.T) {
	m := &Manager{}
	m.CountRuleHit("block")
	m.CountRuleHit("block")
	m.CountRuleHit("log")
	m.CountRuleHit("allow")
	if m.blocked.Load() != 2 || m.logged.Load() != 1 {
		t.Fatalf("blocked %d logged %d", m.blocked.Load(), m.logged.Load())
	}
	if n := m.blocks.last24h(time.Now()); n != 2 {
		t.Fatalf("24h blocks %d", n)
	}
}

// No plugin was given to the node: requests reaching the engine step are not inspections and
// not failures (the edge still applies its failure policy). A plugin the panel asked for that is
// not running is a failure, counted as before.
func TestInspectCountsOnlyWhatARequestedPluginDid(t *testing.T) {
	m := &Manager{status: core.WAFPluginStatus{State: "disabled"}}
	for range 3 {
		if _, err := m.Inspect(context.Background(), wafwire.Request{}); err == nil {
			t.Fatal("inspected without a plugin")
		}
		if _, err := m.InspectResponse(context.Background(), wafwire.Response{}); err == nil {
			t.Fatal("inspected a response without a plugin")
		}
	}
	if s := m.Status(); s.Inspections != 0 || s.Failures != 0 || s.Timeouts != 0 {
		t.Fatalf("rules-only counted engine work: %+v", s)
	}
	// Turned off explicitly: the same.
	m.desired = &agentpb.SetWAFPlugin{Enabled: false}
	_, _ = m.Inspect(context.Background(), wafwire.Request{})
	if s := m.Status(); s.Inspections != 0 || s.Failures != 0 {
		t.Fatalf("a disabled plugin counted engine work: %+v", s)
	}
	// Requested but not running (crashed, still starting): real failures.
	m.desired = &agentpb.SetWAFPlugin{Enabled: true}
	_, _ = m.Inspect(context.Background(), wafwire.Request{})
	_, _ = m.InspectResponse(context.Background(), wafwire.Response{})
	if s := m.Status(); s.Inspections != 1 || s.Failures != 2 {
		t.Fatalf("a requested plugin that is down: %+v", s)
	}
}

func TestStatusIsRulesOnlyWhenProfilesHaveNoPlugin(t *testing.T) {
	m := &Manager{status: core.WAFPluginStatus{State: "disabled"}}
	if s := m.Status(); s.State != "disabled" {
		t.Fatalf("no profiles: %q", s.State)
	}
	m.profiles = []core.WAFProfile{{ID: "p"}}
	if s := m.Status(); s.State != core.WAFStateRulesOnly {
		t.Fatalf("profiles without a plugin: %q", s.State)
	}
	// A failed or running plugin keeps its own state.
	for _, st := range []string{"failed", "running", "installing"} {
		m.status.State = st
		if s := m.Status(); s.State != st {
			t.Fatalf("%s became %q", st, s.State)
		}
	}
}
