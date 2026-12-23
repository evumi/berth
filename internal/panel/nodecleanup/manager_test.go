package nodecleanup

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/diskguard"
	"github.com/evumi/berth/internal/panel/store"
)

type fakeStore struct {
	mu         sync.Mutex
	data       map[string][]byte
	nodes      []core.Node
	scopes     []store.DeployScope
	images     []string
	protectErr error
	volumeErr  error
	slotErr    bool
}

func (s *fakeStore) SystemSetting(_ context.Context, k string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.data[k]
	if !ok {
		return nil, core.ErrNotFound
	}
	return append([]byte{}, b...), nil
}
func (s *fakeStore) PutSystemSetting(_ context.Context, k string, b []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.slotErr && k == slotKey {
		return errors.New("disk")
	}
	s.data[k] = append([]byte{}, b...)
	return nil
}
func (s *fakeStore) ListNodes(context.Context) ([]core.Node, error) { return s.nodes, nil }
func (s *fakeStore) Node(_ context.Context, id string) (*core.Node, error) {
	for _, n := range s.nodes {
		if n.ID == id {
			return &n, nil
		}
	}
	return nil, core.ErrNotFound
}
func (s *fakeStore) RetainedImages(context.Context, int) ([]string, error) {
	return s.images, s.protectErr
}
func (s *fakeStore) VolumeScopes(context.Context) ([]store.DeployScope, error) {
	if s.volumeErr != nil {
		return nil, s.volumeErr
	}
	return s.scopes, s.protectErr
}

type fakeAgents struct {
	mu      sync.Mutex
	calls   []*agentpb.PanelMessage
	offline map[string]bool
	send    func(context.Context, *agentpb.PanelMessage) (*agentpb.CommandResult, error)
}

func (f *fakeAgents) Connected(n string) bool { return !f.offline[n] }
func (f *fakeAgents) Send(ctx context.Context, _ string, p *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, p)
	f.mu.Unlock()
	if f.send != nil {
		return f.send(ctx, p)
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_NodeCleanup{NodeCleanup: &agentpb.NodeCleanupResult{}}}, nil
}
func (f *fakeAgents) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.calls) }
func fixture(t *testing.T) (*Manager, *fakeStore, *fakeAgents) {
	t.Helper()
	s := &fakeStore{data: map[string][]byte{}, nodes: []core.Node{{ID: "nod_a"}, {ID: "nod_off"}}, images: []string{"app:live"}, scopes: []store.DeployScope{{OrgID: "org_a", ServiceID: "svc_a", EnvironmentID: "env_a"}}}
	a := &fakeAgents{offline: map[string]bool{"nod_off": true}}
	m := New(context.Background(), Config{Store: s, Agents: a, Location: time.UTC, NodeTimeout: 20 * time.Millisecond})
	t.Cleanup(m.Close)
	return m, s, a
}
func waitDone(t *testing.T, m *Manager) {
	t.Helper()
	deadline := time.After(time.Second)
	for {
		m.mu.Lock()
		running := m.running
		m.mu.Unlock()
		if !running {
			return
		}
		select {
		case <-deadline:
			t.Fatal("cleanup did not finish")
		case <-time.After(time.Millisecond):
		}
	}
}
func TestSettingsAndJSON(t *testing.T) {
	m, _, _ := fixture(t)
	v, err := m.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if v.Settings.Hour != 3 || v.Settings.Enabled || v.Settings.KeepDeployments != 3 {
		t.Fatalf("defaults %+v", v)
	}
	b, _ := json.Marshal(v)
	if strings.Contains(string(b), "null") {
		t.Fatal(string(b))
	}
	if v.Settings.LogDays != 30 || v.Settings.LogMB != 30 {
		t.Fatalf("log defaults %+v", v.Settings)
	}
	for _, field := range []string{"hour", "minute", "keep_deployments", "weekdays", "build_cache_keep_gb", "log_days", "log_mb"} {
		s := Defaults()
		switch field {
		case "hour":
			s.Hour = 24
		case "minute":
			s.Minute = -1
		case "keep_deployments":
			s.KeepDeployments = 0
		case "weekdays":
			s.Weekdays = []int{1, 1}
		case "build_cache_keep_gb":
			s.BuildCacheKeepGB = -1
		case "log_days":
			s.LogDays = 0
		case "log_mb":
			s.LogMB = 10241
		}
		var e *InputError
		if err := m.Put(context.Background(), s); !errors.As(err, &e) || e.Field != field {
			t.Fatalf("%s: %v", field, err)
		}
	}
}
func TestRunResultsAndSnapshot(t *testing.T) {
	m, s, a := fixture(t)
	if err := m.RunNow(); err != nil {
		t.Fatal(err)
	}
	waitDone(t, m)
	v, err := m.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Results) != 2 || v.Results[0].Status != "ok" || v.Results[1].Status != "offline" {
		t.Fatalf("%+v", v.Results)
	}
	a.mu.Lock()
	p := a.calls[0].GetNodeCleanup()
	a.mu.Unlock()
	if p.KeepImages[0] != "app:live" || p.KnownVolumePrefixes[0] != "berth-org_a-svc_a-env_a-" || p.TempDirMaxAgeSeconds != 86400 || !p.ReportOrphanVolumes ||
		p.LogMaxAgeSeconds != 30*86400 || p.LogMaxBytes != 30<<20 {
		t.Fatalf("%+v", p)
	}
	s.protectErr = errors.New("db read")
	if err := m.RunNow(); err != nil {
		t.Fatal(err)
	}
	waitDone(t, m)
	if a.count() != 1 {
		t.Fatal("sent command without protections")
	}
	r, err := m.result(context.Background(), "nod_a")
	if err != nil || r.Status != "failed" {
		t.Fatalf("%+v %v", r, err)
	}
}
func TestConcurrentRunAndAppCancellation(t *testing.T) {
	m, _, a := fixture(t)
	entered := make(chan struct{})
	a.send = func(ctx context.Context, _ *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err := m.RunNow(); err != nil {
		t.Fatal(err)
	}
	<-entered
	if !errors.Is(m.RunNow(), core.ErrConflict) {
		t.Fatal("overlap accepted")
	}
	m.Close()
	if !errors.Is(m.RunNow(), ErrUnavailable) {
		t.Fatal("run after close")
	}
}
func TestNodeFailureStatuses(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		res          *agentpb.CommandResult
		timeout      bool
	}{{"old", "agent_too_old", &agentpb.CommandResult{Error: "unsupported command"}, false}, {"refused", "failed", &agentpb.CommandResult{Error: "failure"}, false}, {"missing payload", "failed", &agentpb.CommandResult{Ok: true}, false}, {"timeout", "failed", nil, true}} {
		t.Run(tc.name, func(t *testing.T) {
			m, _, a := fixture(t)
			a.send = func(ctx context.Context, _ *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
				if tc.timeout {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return tc.res, nil
			}
			if err := m.RunNow(); err != nil {
				t.Fatal(err)
			}
			waitDone(t, m)
			r, err := m.result(context.Background(), "nod_a")
			if err != nil || r.Status != tc.status || r.FinishedAt.IsZero() {
				t.Fatalf("%+v %v", r, err)
			}
		})
	}
}
func TestSchedulePersistenceAndWeekdays(t *testing.T) {
	m, s, a := fixture(t)
	cfg := Defaults()
	cfg.Enabled = true
	cfg.Weekdays = []int{1}
	if err := m.Put(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 26, 3, 0, 0, 0, time.UTC)
	if err := m.tick(now.Add(-24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if a.count() != 0 {
		t.Fatal("ran wrong weekday")
	}
	if err := m.tick(now); err != nil {
		t.Fatal(err)
	}
	waitDone(t, m)
	if err := m.tick(now); err != nil {
		t.Fatal(err)
	}
	waitDone(t, m)
	if a.count() != 1 {
		t.Fatal("duplicate slot")
	}
	other := New(context.Background(), Config{Store: s, Agents: a, Location: time.UTC})
	defer other.Close()
	if err := other.tick(now); err != nil {
		t.Fatal(err)
	}
	if a.count() != 1 {
		t.Fatal("restart repeated slot")
	}
	s.slotErr = true
	if err := m.tick(now.Add(7 * 24 * time.Hour)); err == nil {
		t.Fatal("ignored slot persistence failure")
	}
	if a.count() != 1 {
		t.Fatal("sent without durable slot")
	}
}
func TestManualVolumeDeletion(t *testing.T) {
	const name = "berth-org_z-svc_z-env_z-data"
	for _, tc := range []struct {
		name                        string
		confirm                     string
		reported, protected, refuse bool
		want                        error
	}{{"confirm", "wrong", true, false, false, nil}, {"unreported", name, false, false, false, core.ErrNotFound}, {"protected", name, true, true, false, core.ErrConflict}, {"agent refusal", name, true, false, true, core.ErrConflict}, {"success", name, true, false, false, nil}} {
		t.Run(tc.name, func(t *testing.T) {
			m, s, a := fixture(t)
			r := Result{NodeID: "nod_a", Status: "ok"}
			r.normalize()
			if tc.reported {
				r.OrphanVolumes = append(r.OrphanVolumes, OrphanVolume{Name: name})
			}
			if err := m.save(context.Background(), resultPrefix+"nod_a", r); err != nil {
				t.Fatal(err)
			}
			if tc.protected {
				s.scopes = append(s.scopes, store.DeployScope{OrgID: "org_z", ServiceID: "svc_z", EnvironmentID: "env_z"})
			}
			a.send = func(context.Context, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
				return &agentpb.CommandResult{Ok: !tc.refuse}, nil
			}
			err := m.DeleteVolume(context.Background(), "nod_a", name, tc.confirm)
			if tc.name == "confirm" {
				if _, ok := errors.AsType[*InputError](err); !ok {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v want %v", err, tc.want)
			}
			r, _ = m.result(context.Background(), "nod_a")
			if tc.name == "success" && len(r.OrphanVolumes) != 0 {
				t.Fatal("orphan retained")
			}
			if tc.protected && a.count() != 0 {
				t.Fatal("protected volume sent")
			}
		})
	}
}

func TestVolumeProtectionReadFailureBlocksAllCleanup(t *testing.T) {
	m, s, a := fixture(t)
	s.volumeErr = errors.New("volume scopes unavailable")
	if err := m.RunNow(); err != nil {
		t.Fatal(err)
	}
	waitDone(t, m)
	if a.count() != 0 {
		t.Fatal("sent cleanup without volume protections")
	}
	r, err := m.result(context.Background(), "nod_a")
	if err != nil || r.Status != "failed" {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestResultSurvivesManagerRestart(t *testing.T) {
	m, s, a := fixture(t)
	if err := m.RunNow(); err != nil {
		t.Fatal(err)
	}
	waitDone(t, m)
	other := New(context.Background(), Config{Store: s, Agents: a, Location: time.UTC})
	defer other.Close()
	v, err := other.Get(context.Background())
	if err != nil || len(v.Results) != 2 || v.Results[0].Status != "ok" {
		t.Fatalf("%+v %v", v, err)
	}
}

// Settings saved before the log limits existed read with the defaults; LogMaxBytes follows them.
func TestLogLimitsFromOlderSettings(t *testing.T) {
	_, s, _ := fixture(t)
	s.data[settingsKey] = []byte(`{"enabled":true,"weekdays":[],"hour":3,"minute":0,"keep_deployments":3}`)
	if got := LogMaxBytes(context.Background(), s); got != 30<<20 {
		t.Fatalf("LogMaxBytes = %d", got)
	}
	s.data[settingsKey] = []byte(`{"weekdays":[],"hour":3,"keep_deployments":3,"log_days":7,"log_mb":100}`)
	if got := LogMaxBytes(context.Background(), s); got != 100<<20 {
		t.Fatalf("LogMaxBytes = %d", got)
	}
	s.data[settingsKey] = []byte(`not json`)
	if got := LogMaxBytes(context.Background(), s); got != 0 {
		t.Fatalf("LogMaxBytes on a bad setting = %d, want the agent default", got)
	}
}

func TestCleanImagesIsImageOnlyAndKeepsInFlightImages(t *testing.T) {
	m, s, a := fixture(t)
	if err := m.Put(context.Background(), Settings{Enabled: true, Hour: 3, KeepDeployments: 3, LogDays: 7, LogMB: 100}); err != nil {
		t.Fatal(err)
	}
	s.images = []string{"app:live", "app:in-flight"}
	if err := m.CleanImages(context.Background(), "nod_a"); err != nil {
		t.Fatal(err)
	}
	if a.count() != 1 {
		t.Fatalf("calls = %d", a.count())
	}
	req := a.calls[0].GetNodeCleanup()
	if req == nil || !req.PruneImages || len(req.KeepImages) != 2 || req.KeepImages[1] != "app:in-flight" {
		t.Fatalf("request %+v", req)
	}
	if req.PruneBuildCache || req.PruneStoppedContainers || req.TempDirMaxAgeSeconds != 0 || req.LogMaxAgeSeconds != 0 || req.LogMaxBytes != 0 || req.ReportOrphanVolumes {
		t.Fatalf("early cleanup must only prune images: %+v", req)
	}
	if _, err := s.SystemSetting(context.Background(), resultPrefix+"nod_a"); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("early cleanup replaced the scheduled run's stored result")
	}
	if err := m.CleanImages(context.Background(), "nod_off"); err == nil || a.count() != 1 {
		t.Fatalf("offline node: %v, calls %d", err, a.count())
	}
	s.protectErr = errors.New("db")
	if err := m.CleanImages(context.Background(), "nod_a"); err == nil || a.count() != 1 {
		t.Fatalf("without the keep list nothing may be pruned: %v, calls %d", err, a.count())
	}
}

func TestCleanImagesDoesNothingWhileCleanupIsDisabled(t *testing.T) {
	m, _, a := fixture(t)
	// Defaults: node cleanup is off.
	if err := m.CleanImages(context.Background(), "nod_a"); !errors.Is(err, diskguard.ErrCleanupDisabled) || a.count() != 0 {
		t.Fatalf("err %v, calls %d; want ErrCleanupDisabled and no agent request", err, a.count())
	}
}

// The disk guard's early cleanup is visible in the view: what it removed, or why it did not run.
func TestEarlyCleanupIsRecordedPerNode(t *testing.T) {
	ctx := context.Background()
	m, _, a := fixture(t)
	if v, err := m.Get(ctx); err != nil || len(v.EarlyCleanups) != 0 {
		t.Fatalf("before any early cleanup: %+v %v", v, err)
	}
	// Disabled: nothing deleted, and that is recorded.
	if err := m.CleanImages(ctx, "nod_a"); !errors.Is(err, diskguard.ErrCleanupDisabled) {
		t.Fatal(err)
	}
	v, _ := m.Get(ctx)
	if len(v.EarlyCleanups) != 1 || v.EarlyCleanups[0].NodeID != "nod_a" || v.EarlyCleanups[0].Error != diskguard.ErrCleanupDisabled.Error() {
		t.Fatalf("disabled attempt: %+v", v.EarlyCleanups)
	}
	if err := m.Put(ctx, Settings{Enabled: true, Hour: 3, KeepDeployments: 3, LogDays: 7, LogMB: 100}); err != nil {
		t.Fatal(err)
	}
	a.send = func(context.Context, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_NodeCleanup{NodeCleanup: &agentpb.NodeCleanupResult{ImagesRemoved: 4, ImageBytes: 1 << 30}}}, nil
	}
	before := time.Now().Add(-time.Second)
	if err := m.CleanImages(ctx, "nod_a"); err != nil {
		t.Fatal(err)
	}
	_ = m.CleanImages(ctx, "nod_off") // offline: recorded with its error
	v, _ = m.Get(ctx)
	if len(v.EarlyCleanups) != 2 {
		t.Fatalf("records %+v", v.EarlyCleanups)
	}
	got := v.EarlyCleanups[0]
	if got.NodeID != "nod_a" || got.ImagesRemoved != 4 || got.ImageBytes != 1<<30 || got.Error != "" || got.StartedAt.Before(before) || got.FinishedAt.Before(got.StartedAt) {
		t.Fatalf("success record %+v", got)
	}
	if off := v.EarlyCleanups[1]; off.NodeID != "nod_off" || off.Error != "node is offline" {
		t.Fatalf("offline record %+v", off)
	}
	// A failed agent request replaces the node's record with the error and zero counts.
	a.send = func(context.Context, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		return nil, errors.New("agent gone")
	}
	_ = m.CleanImages(ctx, "nod_a")
	v, _ = m.Get(ctx)
	if got := v.EarlyCleanups[0]; got.ImagesRemoved != 0 || !strings.Contains(got.Error, "agent gone") {
		t.Fatalf("failed record %+v", got)
	}
	if len(v.Results) != 0 {
		t.Fatalf("early cleanup replaced the scheduled results: %+v", v.Results)
	}
	b, _ := json.Marshal(v)
	if !strings.Contains(string(b), `"early_cleanups":[`) {
		t.Fatalf("json %s", b)
	}
}

func TestCleanImagesRefusesOverlapAndPreservesRecord(t *testing.T) {
	ctx := context.Background()
	m, _, a := fixture(t)
	if err := m.Put(ctx, Settings{Enabled: true, Hour: 3, KeepDeployments: 3, LogDays: 7, LogMB: 100}); err != nil {
		t.Fatal(err)
	}
	// Seed a successful early cleanup record that overlapping attempts must not overwrite.
	a.send = func(context.Context, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_NodeCleanup{NodeCleanup: &agentpb.NodeCleanupResult{ImagesRemoved: 2, ImageBytes: 512}}}, nil
	}
	if err := m.CleanImages(ctx, "nod_a"); err != nil {
		t.Fatal(err)
	}

	// While a scheduled/manual run is active, CleanImages returns ErrConflict and leaves the record intact.
	schedEntered, schedRelease := make(chan struct{}), make(chan struct{})
	a.send = func(_ context.Context, _ *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		close(schedEntered)
		<-schedRelease
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_NodeCleanup{NodeCleanup: &agentpb.NodeCleanupResult{}}}, nil
	}
	if err := m.RunNow(); err != nil {
		t.Fatal(err)
	}
	<-schedEntered
	if err := m.CleanImages(ctx, "nod_a"); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("CleanImages during scheduled run: err = %v, want ErrConflict", err)
	}
	close(schedRelease)
	waitDone(t, m)
	v, err := m.Get(ctx)
	if err != nil || len(v.EarlyCleanups) != 1 || v.EarlyCleanups[0].ImagesRemoved != 2 || v.EarlyCleanups[0].Error != "" {
		t.Fatalf("early cleanup record overwritten by overlap refusal: %+v %v", v.EarlyCleanups, err)
	}

	// Concurrent CleanImages on the same node also returns ErrConflict without overwriting.
	earlyEntered, earlyRelease := make(chan struct{}), make(chan struct{})
	a.send = func(_ context.Context, _ *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		close(earlyEntered)
		<-earlyRelease
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_NodeCleanup{NodeCleanup: &agentpb.NodeCleanupResult{ImagesRemoved: 5}}}, nil
	}
	done := make(chan error, 1)
	go func() { done <- m.CleanImages(ctx, "nod_a") }()
	<-earlyEntered
	if err := m.CleanImages(ctx, "nod_a"); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("concurrent CleanImages: err = %v, want ErrConflict", err)
	}
	close(earlyRelease)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	v, err = m.Get(ctx)
	if err != nil || len(v.EarlyCleanups) != 1 || v.EarlyCleanups[0].ImagesRemoved != 5 || v.EarlyCleanups[0].Error != "" {
		t.Fatalf("record after concurrent CleanImages: %+v %v", v.EarlyCleanups, err)
	}
}

func TestScheduledCleanupWaitsForActiveCleanImages(t *testing.T) {
	ctx := context.Background()
	m, _, a := fixture(t)
	m.cfg.NodeTimeout = 2 * time.Second
	if err := m.Put(ctx, Settings{Enabled: true, Hour: 3, KeepDeployments: 3, LogDays: 7, LogMB: 100}); err != nil {
		t.Fatal(err)
	}
	earlyEntered, earlyRelease := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	inFlight := 0
	maxInFlight := 0
	schedCalls := 0
	a.send = func(_ context.Context, p *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		req := p.GetNodeCleanup()
		mu.Lock()
		inFlight++
		if inFlight > maxInFlight {
			maxInFlight = inFlight
		}
		isEarly := !req.ReportOrphanVolumes
		if !isEarly {
			schedCalls++
		}
		mu.Unlock()
		defer func() {
			mu.Lock()
			inFlight--
			mu.Unlock()
		}()
		if isEarly {
			close(earlyEntered)
			<-earlyRelease
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_NodeCleanup{NodeCleanup: &agentpb.NodeCleanupResult{}}}, nil
	}
	earlyDone := make(chan error, 1)
	go func() { earlyDone <- m.CleanImages(ctx, "nod_a") }()
	<-earlyEntered
	if err := m.RunNow(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(25 * time.Millisecond)
	mu.Lock()
	gotBefore := schedCalls
	mu.Unlock()
	if gotBefore != 0 {
		t.Fatalf("scheduled cleanup ran while CleanImages was still in flight (%d calls)", gotBefore)
	}
	close(earlyRelease)
	if err := <-earlyDone; err != nil {
		t.Fatal(err)
	}
	waitDone(t, m)
	mu.Lock()
	defer mu.Unlock()
	if maxInFlight != 1 || schedCalls != 1 {
		t.Fatalf("maxInFlight=%d schedCalls=%d, want 1 and 1", maxInFlight, schedCalls)
	}
}

func TestCloseCancelsInFlightCleanImagesAndPreservesAgentError(t *testing.T) {
	ctx := context.Background()
	s := &fakeStore{data: map[string][]byte{}, nodes: []core.Node{{ID: "nod_a"}}, images: []string{"app:live"}}
	a := &fakeAgents{}
	m := New(ctx, Config{Store: s, Agents: a, Location: time.UTC, NodeTimeout: 11 * time.Minute})
	if err := m.Put(ctx, Settings{Enabled: true, Hour: 3, KeepDeployments: 3, LogDays: 7, LogMB: 100}); err != nil {
		t.Fatal(err)
	}

	// Preserve agent error text verbatim when !res.Ok.
	a.send = func(context.Context, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		return &agentpb.CommandResult{Ok: false, Error: "docker daemon busy pruning"}, nil
	}
	err := m.CleanImages(ctx, "nod_a")
	if err == nil || !strings.Contains(err.Error(), "docker daemon busy pruning") {
		t.Fatalf("CleanImages error = %v, want agent error text", err)
	}
	v, _ := m.Get(ctx)
	if len(v.EarlyCleanups) != 1 || !strings.Contains(v.EarlyCleanups[0].Error, "docker daemon busy pruning") {
		t.Fatalf("recorded error = %+v", v.EarlyCleanups)
	}

	// Close cancels an in-flight CleanImages immediately instead of hanging for NodeTimeout.
	entered := make(chan struct{})
	a.send = func(c context.Context, _ *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		close(entered)
		<-c.Done()
		return nil, c.Err()
	}
	resCh := make(chan error, 1)
	go func() { resCh <- m.CleanImages(context.Background(), "nod_a") }()
	<-entered
	start := time.Now()
	m.Close()
	select {
	case err := <-resCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("CleanImages after Close: %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("CleanImages did not cancel on Manager.Close")
	}
	if time.Since(start) > time.Second {
		t.Fatalf("Close took %s", time.Since(start))
	}
}

// Nodes are cleaned one after another, so a later node may be asked long after the run began:
// an image a deployment picked up meanwhile (a rollback) must be in its keep list.
func TestEachNodeGetsAFreshKeepList(t *testing.T) {
	m, s, a := fixture(t)
	s.nodes = []core.Node{{ID: "nod_a"}, {ID: "nod_b"}}
	a.send = func(context.Context, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		s.images = []string{"app:live", "app:rollback"}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_NodeCleanup{NodeCleanup: &agentpb.NodeCleanupResult{}}}, nil
	}
	if err := m.RunNow(); err != nil {
		t.Fatal(err)
	}
	waitDone(t, m)
	if a.count() != 2 {
		t.Fatalf("%d commands", a.count())
	}
	if got := a.calls[1].GetNodeCleanup().GetKeepImages(); !slices.Contains(got, "app:rollback") {
		t.Fatalf("second node's keep list %v", got)
	}
}
