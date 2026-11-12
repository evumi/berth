package nodecleanup

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func storageAgent(t *testing.T, a *fakeAgents) {
	t.Helper()
	a.send = func(_ context.Context, p *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		switch c := p.Cmd.(type) {
		case *agentpb.PanelMessage_StorageReport:
			return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_StorageReport{StorageReport: &agentpb.StorageReportResult{
				DiskTotalBytes: 1000, DiskUsedBytes: 600, DiskFreeBytes: 400, MeasuredAtUnix: time.Now().Unix(),
				Categories:    []*agentpb.StorageCategory{{Kind: "images_unused", Bytes: 100, ReclaimableBytes: 80, Count: 2}},
				OrphanVolumes: []*agentpb.OrphanVolume{{Name: "berth-org_z-svc_z-env_z-data", SizeBytes: 50}},
				Services: []*agentpb.ServiceStorage{
					{OrgId: "org_a", ServiceId: "svc_a", ImageBytes: 10, VolumeBytes: 20},
					{OrgId: "org_a", ServiceId: "svc_big", VolumeBytes: 500},
					{OrgId: "../etc", ServiceId: "svc_x", ImageBytes: 1}, // never passed on
				},
			}}}, nil
		case *agentpb.PanelMessage_StorageCleanup:
			r := &agentpb.StorageCleanupResult{DryRun: c.StorageCleanup.DryRun, ImageBytes: 80, Images: 2}
			switch v := c.StorageCleanup.Volume; v {
			case "":
			case "berth-org_q-svc_q-env_q-data": // mounted again, or gone
				r.VolumeRefused, r.Warnings = true, []string{"volume: not an orphan service volume"}
			case "berth-org_io-svc_io-env_io-data": // Docker failed
				r.Warnings = []string{"volume: remove volume: i/o error"}
			default:
				r.VolumeRemoved, r.VolumeBytes = v, 50
			}
			return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_StorageCleanup{StorageCleanup: r}}, nil
		}
		t.Errorf("unexpected command %T", p.Cmd)
		return nil, errors.New("unexpected")
	}
}

func TestStorageReportStatusesAndCache(t *testing.T) {
	m, s, a := fixture(t)
	s.nodes = append(s.nodes, core.Node{ID: "nod_b"})
	storageAgent(t, a)
	inner := a.send
	a.send = func(ctx context.Context, p *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		r := p.GetStorageReport()
		if r == nil || len(r.KeepImages) != 1 || r.KeepImages[0] != "app:live" || len(r.KnownVolumePrefixes) != 1 || r.LogMaxBytes != 30<<20 {
			t.Errorf("report without the protection lists: %+v", r)
		}
		return inner(ctx, p)
	}
	v, err := m.Storage(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	status := map[string]NodeStorage{}
	for _, n := range v.Nodes {
		status[n.NodeID] = n
	}
	if status["nod_a"].Status != "ok" || status["nod_off"].Status != "offline" || status["nod_a"].DiskFreeBytes != 400 || len(status["nod_a"].OrphanVolumes) != 1 {
		t.Fatalf("nodes %+v", v.Nodes)
	}
	// Services are summed over nodes (nod_a and nod_b both answer) and biggest first.
	if len(v.Services) != 2 || v.Services[0].ServiceID != "svc_big" || v.Services[0].VolumeBytes != 1000 || len(v.Services[0].Nodes) != 2 {
		t.Fatalf("services %+v", v.Services)
	}
	sent := a.count()
	if _, err := m.Storage(context.Background(), true); err != nil || a.count() != sent {
		t.Fatalf("a refresh right after a report measured again (%d calls)", a.count()-sent)
	}
	m.storage.mu.Lock()
	for k, n := range m.storage.nodes {
		n.MeasuredAt = n.MeasuredAt.Add(-time.Hour)
		m.storage.nodes[k] = n
	}
	m.storage.mu.Unlock()
	// Expired: answered at once from the stale entry, measured again in the background.
	v, err = m.Storage(context.Background(), false)
	if err != nil || !v.Nodes[0].Refreshing || v.Nodes[0].Status != "ok" {
		t.Fatalf("stale answer %+v %v", v.Nodes, err)
	}
	deadline := time.Now().Add(time.Second)
	for a.count() != sent+2 {
		if time.Now().After(deadline) {
			t.Fatalf("no background refresh (%d calls)", a.count()-sent)
		}
		time.Sleep(time.Millisecond)
	}
}

// A node measured for the first time that does not answer within the wait is "measuring";
// the measurement finishes in the background and the next request gets it.
func TestStorageFirstMeasurementInBackground(t *testing.T) {
	m, _, a := fixture(t)
	m.storageWait = 10 * time.Millisecond
	storageAgent(t, a)
	inner := a.send
	release := make(chan struct{})
	a.send = func(ctx context.Context, p *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		<-release
		return inner(ctx, p)
	}
	v, err := m.Storage(context.Background(), false)
	if err != nil || v.Nodes[0].Status != "measuring" || !v.Nodes[0].Refreshing {
		t.Fatalf("%+v %v", v.Nodes, err)
	}
	// A second request joins the running measurement instead of starting another.
	if _, err := m.Storage(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	close(release)
	deadline := time.Now().Add(time.Second)
	for {
		v, err = m.Storage(context.Background(), false)
		if err == nil && v.Nodes[0].Status == "ok" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("never measured: %+v", v.Nodes)
		}
		time.Sleep(time.Millisecond)
	}
	if a.count() != 1 {
		t.Fatalf("%d measurements for one node", a.count())
	}
}

func TestStorageAgentTooOld(t *testing.T) {
	m, _, a := fixture(t)
	a.send = func(context.Context, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		return &agentpb.CommandResult{Error: "unknown command"}, nil
	}
	v, err := m.Storage(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range v.Nodes {
		if n.NodeID == "nod_a" && n.Status != "agent_too_old" {
			t.Fatalf("%+v", n)
		}
	}
	c, err := m.StorageCleanup(context.Background(), CleanupRequest{NodeID: "nod_a", Images: true})
	if err != nil || c.Results[0].Status != "agent_too_old" {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestStorageProtectionFailureRefuses(t *testing.T) {
	m, s, a := fixture(t)
	storageAgent(t, a)
	s.volumeErr = errors.New("volume scopes unavailable")
	if _, err := m.Storage(context.Background(), false); err == nil {
		t.Fatal("report without volume protection")
	}
	if _, err := m.StorageCleanup(context.Background(), CleanupRequest{Images: true, DryRun: true}); err == nil {
		t.Fatal("cleanup without volume protection")
	}
	s.volumeErr, s.protectErr = nil, errors.New("images unavailable")
	if _, err := m.StorageCleanup(context.Background(), CleanupRequest{Images: true}); err == nil {
		t.Fatal("cleanup without the image keep list")
	}
	if a.count() != 0 {
		t.Fatal("a command was sent without protection lists")
	}
}

func TestStorageCleanupValidationAndGuard(t *testing.T) {
	m, _, a := fixture(t)
	storageAgent(t, a)
	ctx := context.Background()
	s, _ := m.settings(ctx)
	s.BuildCacheKeepGB = 2
	if err := m.Put(ctx, s); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []CleanupRequest{
		{},
		{Images: true, OrgID: "org_a"},
		{Images: true, OrgID: "org_a", ServiceID: "Svc-A"},
		{BuildCache: true, OrgID: "org_a", ServiceID: "svc_a"},
		{TempDirs: true, OrgID: "org_a", ServiceID: "svc_a"},
	} {
		var e *InputError
		if _, err := m.StorageCleanup(ctx, bad); !errors.As(err, &e) {
			t.Errorf("%+v: %v", bad, err)
		}
	}
	if _, err := m.StorageCleanup(ctx, CleanupRequest{NodeID: "nod_missing", Images: true}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unknown node: %v", err)
	}
	// A preview runs while maintenance runs; a cleanup does not.
	if err := m.acquire(); err != nil {
		t.Fatal(err)
	}
	v, err := m.StorageCleanup(ctx, CleanupRequest{DryRun: true, Images: true, Logs: true, OrgID: "org_a", ServiceID: "svc_a"})
	if err != nil || !v.DryRun || v.TotalBytes != 80 || len(v.Results) != 2 {
		t.Fatalf("preview %+v %v", v, err)
	}
	last := a.calls[len(a.calls)-1].GetStorageCleanup()
	if !last.DryRun || last.BuildCacheKeepBytes != 2<<30 || last.OrgId != "org_a" || last.ServiceId != "svc_a" || last.LogMaxAgeSeconds != 30*24*3600 || len(last.KeepImages) != 1 {
		t.Fatalf("command %+v", last)
	}
	if _, err := m.StorageCleanup(ctx, CleanupRequest{Images: true}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("cleanup during maintenance: %v", err)
	}
	m.release()
	v, err = m.StorageCleanup(ctx, CleanupRequest{NodeID: "nod_a", Images: true})
	if err != nil || v.DryRun || v.Results[0].Status != "ok" || a.calls[len(a.calls)-1].GetStorageCleanup().LogMaxAgeSeconds != 0 {
		t.Fatalf("cleanup %+v %v", v, err)
	}
}

func TestStorageDeleteVolume(t *testing.T) {
	const name = "berth-org_z-svc_z-env_z-data"
	ctx := context.Background()
	m, s, a := fixture(t)
	storageAgent(t, a)
	var e *InputError
	if _, err := m.StorageDeleteVolume(ctx, "nod_a", name, "wrong", false); !errors.As(err, &e) {
		t.Fatalf("confirmation: %v", err)
	}
	if _, err := m.StorageDeleteVolume(ctx, "nod_a", "berth-registry-data", "berth-registry-data", false); !errors.As(err, &e) {
		t.Fatalf("platform volume: %v", err)
	}
	// Agent says it is not an orphan (mounted, or gone).
	if _, err := m.StorageDeleteVolume(ctx, "nod_a", "berth-org_q-svc_q-env_q-data", "berth-org_q-svc_q-env_q-data", false); !errors.Is(err, ErrNotOrphan) {
		t.Fatalf("agent refusal: %v", err)
	}
	if _, err := m.StorageDeleteVolume(ctx, "nod_a", "berth-org_io-svc_io-env_io-data", "berth-org_io-svc_io-env_io-data", false); !errors.Is(err, ErrVolumeFailed) || errors.Is(err, core.ErrConflict) {
		t.Fatalf("docker failure: %v", err)
	}
	r := Result{NodeID: "nod_a", Status: "ok", OrphanVolumes: []OrphanVolume{{Name: name}}}
	r.normalize()
	if err := m.save(ctx, resultPrefix+"nod_a", r); err != nil {
		t.Fatal(err)
	}
	preview, err := m.StorageDeleteVolume(ctx, "nod_a", name, "", true)
	if err != nil || preview.Removed || preview.SizeBytes != 50 || !a.calls[len(a.calls)-1].GetStorageCleanup().DryRun {
		t.Fatalf("preview %+v %v", preview, err)
	}
	done, err := m.StorageDeleteVolume(ctx, "nod_a", name, name, false)
	if err != nil || !done.Removed {
		t.Fatalf("delete %+v %v", done, err)
	}
	if r, _ := m.result(ctx, "nod_a"); len(r.OrphanVolumes) != 0 {
		t.Fatal("the maintenance report still lists the deleted volume")
	}
	// A service that uses the name again protects it before the agent is asked.
	s.scopes = append(s.scopes, store.DeployScope{OrgID: "org_z", ServiceID: "svc_z", EnvironmentID: "env_z"})
	sent := a.count()
	if _, err := m.StorageDeleteVolume(ctx, "nod_a", name, name, false); !errors.Is(err, core.ErrConflict) || a.count() != sent {
		t.Fatalf("protected volume: %v", err)
	}
	if _, err := m.StorageDeleteVolume(ctx, "nod_off", "berth-org_y-svc_y-env_y-data", "berth-org_y-svc_y-env_y-data", false); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("offline node: %v", err)
	}
}

// A measurement that started before a cleanup must not store its pre-cleanup numbers.
func TestStorageMeasurementOverlappingCleanup(t *testing.T) {
	m, _, a := fixture(t)
	m.storageWait = 10 * time.Millisecond
	storageAgent(t, a)
	inner := a.send
	release := make(chan struct{})
	a.send = func(ctx context.Context, p *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		if p.GetStorageReport() != nil {
			if !p.GetStorageReport().Fresh {
				t.Error("a background measurement must ask the agent for a fresh one")
			}
			<-release
		}
		return inner(ctx, p)
	}
	ctx := context.Background()
	if v, err := m.Storage(ctx, false); err != nil || v.Nodes[0].Status != "measuring" {
		t.Fatalf("%+v %v", v, err)
	}
	if _, err := m.StorageCleanup(ctx, CleanupRequest{NodeID: "nod_a", Images: true}); err != nil {
		t.Fatal(err)
	}
	close(release)
	deadline := time.Now().Add(time.Second)
	for {
		m.storage.mu.Lock()
		busy := len(m.storage.inflight) > 0
		_, stored := m.storage.nodes["nod_a"]
		m.storage.mu.Unlock()
		if !busy {
			if stored {
				t.Fatal("a pre-cleanup measurement was stored")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("measurement never finished")
		}
		time.Sleep(time.Millisecond)
	}
}

// A refresh that fails keeps the last numbers with its error, stops "refreshing" (the page
// stops polling) and is not retried for a TTL.
func TestStorageFailedRefreshBacksOff(t *testing.T) {
	m, _, a := fixture(t)
	storageAgent(t, a)
	ctx := context.Background()
	if _, err := m.Storage(ctx, false); err != nil {
		t.Fatal(err)
	}
	m.storage.mu.Lock()
	n := m.storage.nodes["nod_a"]
	n.MeasuredAt = n.MeasuredAt.Add(-time.Hour)
	m.storage.nodes["nod_a"] = n
	m.storage.mu.Unlock()
	a.mu.Lock()
	a.send = func(context.Context, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		return nil, errors.New("stream closed")
	}
	a.mu.Unlock()
	sent := a.count()
	if v, _ := m.Storage(ctx, false); !v.Nodes[0].Refreshing {
		t.Fatalf("stale entry not refreshing: %+v", v.Nodes[0])
	}
	deadline := time.Now().Add(time.Second)
	for {
		v, err := m.Storage(ctx, false)
		if err != nil {
			t.Fatal(err)
		}
		if n := v.Nodes[0]; n.RefreshError != "" {
			if n.Refreshing || n.Status != "ok" || n.DiskFreeBytes != 400 {
				t.Fatalf("failed refresh %+v", n)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("refresh error never reported")
		}
		time.Sleep(time.Millisecond)
	}
	for range 3 {
		if _, err := m.Storage(ctx, false); err != nil {
			t.Fatal(err)
		}
	}
	if got := a.count() - sent; got != 1 {
		t.Fatalf("%d measurements after a failure, want 1 (backoff)", got)
	}
}
