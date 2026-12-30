package machines_test

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/cloudprov"
	"github.com/evumi/berth/internal/panel/cloudprov/fake"
	"github.com/evumi/berth/internal/panel/machines"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

type fakeNodeControl struct {
	removed []string
	tokens  int
}

func (f *fakeNodeControl) CreateMachineJoinToken(_ context.Context, spec core.JoinToken) (string, error) {
	f.tokens++
	return "jtok-plain-" + spec.MachineID, nil
}

func (f *fakeNodeControl) RemoveNode(_ context.Context, nodeID string) error {
	f.removed = append(f.removed, nodeID)
	return nil
}

type fakePanelInfo struct {
	endpoints []string
}

func (fakePanelInfo) PanelURL() string      { return "https://panel.berth.test" }
func (fakePanelInfo) GRPCAddr() string      { return "panel.berth.test:7001" }
func (fakePanelInfo) CAFingerprint() string { return "deadbeef" }
func (f fakePanelInfo) AgentEndpoints(context.Context) ([]string, error) {
	return f.endpoints, nil
}

func setupTestManager(t *testing.T, caps cloudprov.Capabilities) (*machines.Manager, *fake.Provider, *fakeNodeControl, *atomic.Pointer[time.Time]) {
	t.Helper()
	mgr, fp, nc, clock, _ := setupTestManagerDB(t, caps, nil)
	return mgr, fp, nc, clock
}

func setupTestManagerDB(t *testing.T, caps cloudprov.Capabilities, wrap func(store.Store) store.Store) (*machines.Manager, *fake.Provider, *fakeNodeControl, *atomic.Pointer[time.Time], *sqlite.DB) {
	t.Helper()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	kek := make([]byte, 32)
	for i := range kek {
		kek[i] = byte(i + 1)
	}
	box, err := secrets.New(kek, db.System())
	if err != nil {
		t.Fatal(err)
	}
	fp := fake.New(caps)
	reg := cloudprov.NewRegistry()
	reg.Register(core.CloudProviderFake, fp.Factory())

	nc := &fakeNodeControl{}
	nowVal := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	clock := &atomic.Pointer[time.Time]{}
	clock.Store(&nowVal)

	var st store.Store = db
	if wrap != nil {
		st = wrap(st)
	}
	mgr, err := machines.New(machines.Config{
		Store:    st,
		Secrets:  box,
		Registry: reg,
		Nodes:    nc,
		Panel:    fakePanelInfo{},
		PanelID:  "pnl-test01",
		Now:      func() time.Time { return *clock.Load() },
	})
	if err != nil {
		t.Fatal(err)
	}
	return mgr, fp, nc, clock, db
}

func TestBerthNodeProvisionBootstrapAndPerSecondReclaim(t *testing.T) {
	mgr, fp, nc, clock := setupTestManager(t, cloudprov.Capabilities{BillingUnit: core.BillingSecond, MinBillableSeconds: 60, SupportsSpot: true})
	ctx := context.Background()

	prov, err := mgr.CreateProvider(ctx, machines.CreateProviderInput{
		Name:              "gcp-spot",
		Kind:              core.CloudProviderFake,
		Credentials:       []byte("super-secret-sa-key-9876"),
		MaxInstances:      5,
		MaxCreatesPerHour: 10,
		Enabled:           true,
	})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	if prov.CredentialsLast4 != "9876" {
		t.Fatalf("expected last4=9876, got %q", prov.CredentialsLast4)
	}

	pool := &core.MachinePool{
		Name:               "spot-builders",
		ProviderID:         prov.ID,
		BootstrapMode:      core.BootstrapBerthNode,
		Roles:              core.MachinePoolRoles{Builder: true, Worker: false},
		Region:             "us-central1",
		Arch:               "amd64",
		InstanceType:       "e2-standard-4",
		Spot:               true,
		BillingUnit:        core.BillingSecond,
		MaxInstances:       2,
		IdleTTLSeconds:     180,
		MaxLifetimeSeconds: 7200,
		BootTimeoutSeconds: 300,
		Enabled:            true,
	}
	if err := mgr.CreatePool(ctx, pool); err != nil {
		t.Fatalf("CreatePool: %v", err)
	}

	// Acquire a builder via unified Lease API.
	acq, err := mgr.Acquire(ctx, machines.AcquireRequest{
		Consumer:      "builder",
		ConsumerRef:   "dep_1",
		BootstrapMode: core.BootstrapBerthNode,
		Role:          "builder",
		Arch:          "amd64",
		TTL:           30 * time.Minute,
	})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if acq.Reused || acq.Machine.State != core.MachineBooting {
		t.Fatalf("unexpected acquire result: %+v", acq)
	}

	// Verify cloud-init user_data contains ONLY the single-use bootstrap token, NOT any join token or cloud secret!
	ud := fp.UserData[acq.Machine.ProviderInstanceID]
	if strings.Contains(ud, "jtok-plain") || strings.Contains(ud, "super-secret") {
		t.Fatalf("user_data leaked secret material: %s", ud)
	}
	// Extract BOOT_TOKEN from user_data and redeem once via BootstrapBroker.
	var bootTok string
	for _, line := range strings.Split(ud, "\n") {
		if strings.HasPrefix(line, "BOOT_TOKEN='") {
			bootTok = strings.TrimSuffix(strings.TrimPrefix(line, "BOOT_TOKEN='"), "'")
		}
	}
	if bootTok == "" {
		t.Fatalf("BOOT_TOKEN missing from user_data:\n%s", ud)
	}
	ex, err := mgr.ExchangeBootstrapToken(ctx, bootTok)
	if err != nil {
		t.Fatalf("ExchangeBootstrapToken: %v", err)
	}
	if ex.Mode != core.BootstrapBerthNode || !strings.HasPrefix(ex.JoinToken, "jtok-plain-") {
		t.Fatalf("unexpected bootstrap exchange: %+v", ex)
	}
	// Replay must fail!
	if _, err := mgr.ExchangeBootstrapToken(ctx, bootTok); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("expected ErrNotFound on bootstrap replay, got %v", err)
	}

	// Simulate berth-agent enrolling.
	if err := mgr.OnNodeEnrolled(ctx, acq.Machine.ID, "nod_ephem1"); err != nil {
		t.Fatalf("OnNodeEnrolled: %v", err)
	}

	// While lease is held, reconciler must NOT reclaim even past idle_ttl.
	t1 := clock.Load().Add(10 * time.Minute)
	clock.Store(&t1)
	rep, err := mgr.ReconcileOnce(ctx)
	if err != nil || rep.ReclaimedIdle != 0 {
		t.Fatalf("reclaimed while lease active! rep=%+v err=%v", rep, err)
	}

	// Release lease, advance past idle_ttl (180s), reconciler deletes VM and removes node!
	if err := mgr.Release(ctx, acq.Lease.ID, acq.Machine.ID, "done", false); err != nil {
		t.Fatalf("Release: %v", err)
	}
	t2 := clock.Load().Add(4 * time.Minute)
	clock.Store(&t2)
	rep, err = mgr.ReconcileOnce(ctx)
	if err != nil || rep.ReclaimedIdle != 1 {
		t.Fatalf("expected 1 reclaimed idle machine, got rep=%+v err=%v", rep, err)
	}
	if len(nc.removed) != 1 || nc.removed[0] != "nod_ephem1" {
		t.Fatalf("expected node removed on teardown, got %+v", nc.removed)
	}
	if fp.Deletes.Load() != 1 {
		t.Fatalf("expected 1 cloud delete, got %d", fp.Deletes.Load())
	}
}

func TestVultrHourlySameOrgReuseAndBoundaryReclaim(t *testing.T) {
	mgr, fp, _, clock := setupTestManager(t, cloudprov.Capabilities{BillingUnit: core.BillingHour, MinBillableSeconds: 3600})
	ctx := context.Background()

	prov, err := mgr.CreateProvider(ctx, machines.CreateProviderInput{
		Name:        "vultr-main",
		Kind:        core.CloudProviderFake,
		Credentials: []byte("vultr-api-key-1234"),
		Enabled:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	pool := &core.MachinePool{
		Name:               "vultr-ci-hourly",
		ProviderID:         prov.ID,
		BootstrapMode:      core.BootstrapStandaloneRunner,
		Roles:              core.MachinePoolRoles{Runner: true},
		Region:             "ewr",
		Arch:               "amd64",
		InstanceType:       "vc2-4c-8gb",
		BillingUnit:        core.BillingHour,
		ReusePolicy:        core.ReuseSameOrgHourly,
		MaxInstances:       3,
		IdleTTLSeconds:     180,
		MaxLifetimeSeconds: 10800,
		Enabled:            true,
	}
	if err := mgr.CreatePool(ctx, pool); err != nil {
		t.Fatal(err)
	}

	// Job 1 for org_alpha creates a fresh Vultr VM.
	acq1, err := mgr.Acquire(ctx, machines.AcquireRequest{
		Consumer:         "github_runner",
		ConsumerRef:      "rjb_1",
		OrgID:            "org_alpha",
		BootstrapMode:    core.BootstrapStandaloneRunner,
		Role:             "runner",
		AllowReuseHourly: true,
	})
	if err != nil || acq1.Reused {
		t.Fatalf("acq1 failed or unexpectedly reused: %+v err=%v", acq1, err)
	}
	// Redeem bootstrap -> transitions machine to ready.
	var bootTok string
	for _, line := range strings.Split(fp.UserData[acq1.Machine.ProviderInstanceID], "\n") {
		if strings.HasPrefix(line, "BOOT_TOKEN='") {
			bootTok = strings.TrimSuffix(strings.TrimPrefix(line, "BOOT_TOKEN='"), "'")
		}
	}
	ex, err := mgr.ExchangeBootstrapToken(ctx, bootTok)
	if err != nil || ex.RunnerToken == "" || ex.ReusePolicy != core.ReuseSameOrgHourly {
		t.Fatalf("standalone bootstrap exchange failed: %+v err=%v", ex, err)
	}

	// Job 1 finishes after 5 minutes; machine stays warm inside its paid Vultr hour!
	t5 := clock.Load().Add(5 * time.Minute)
	clock.Store(&t5)
	if err := mgr.Release(ctx, acq1.Lease.ID, acq1.Machine.ID, "completed", true); err != nil {
		t.Fatal(err)
	}
	// Reconciler at minute 20 must NOT delete it yet (40 min paid time left!).
	t20 := clock.Load().Add(15 * time.Minute)
	clock.Store(&t20)
	rep, _ := mgr.ReconcileOnce(ctx)
	if rep.ReclaimedIdle != 0 || fp.Deletes.Load() != 0 {
		t.Fatalf("hourly VM reclaimed too early at minute 20! rep=%+v", rep)
	}

	// Job 2 for org_beta MUST NOT reuse org_alpha's VM (provisions a second VM).
	acqBeta, err := mgr.Acquire(ctx, machines.AcquireRequest{
		Consumer:         "github_runner",
		ConsumerRef:      "rjb_beta",
		OrgID:            "org_beta",
		BootstrapMode:    core.BootstrapStandaloneRunner,
		Role:             "runner",
		AllowReuseHourly: true,
	})
	if err != nil || acqBeta.Reused || acqBeta.Machine.ID == acq1.Machine.ID {
		t.Fatalf("org_beta must not reuse org_alpha's VM: %+v err=%v", acqBeta, err)
	}

	// Job 3 for org_alpha DOES reuse acq1's warm VM ($0 extra cost, 0 cold start!).
	acqAlpha2, err := mgr.Acquire(ctx, machines.AcquireRequest{
		Consumer:         "github_runner",
		ConsumerRef:      "rjb_alpha2",
		OrgID:            "org_alpha",
		BootstrapMode:    core.BootstrapStandaloneRunner,
		Role:             "runner",
		AllowReuseHourly: true,
	})
	if err != nil || !acqAlpha2.Reused || acqAlpha2.Machine.ID != acq1.Machine.ID {
		t.Fatalf("expected org_alpha to reuse warm hourly VM: %+v err=%v", acqAlpha2, err)
	}
	if err := mgr.Release(ctx, acqAlpha2.Lease.ID, acqAlpha2.Machine.ID, "completed", true); err != nil {
		t.Fatal(err)
	}

	// Advance to minute 56 (4 min before next billable hour) -> Reconciler reclaims acq1 right before Vultr bills hour 2!
	t56 := time.Date(2026, 12, 9, 10, 56, 0, 0, time.UTC)
	clock.Store(&t56)
	rep, err = mgr.ReconcileOnce(ctx)
	if err != nil || rep.ReclaimedIdle != 1 {
		t.Fatalf("expected hourly VM reclaimed at minute 56, got rep=%+v err=%v", rep, err)
	}
}

type failedMachineLookup struct{ store.Store }
type failedMachineSystem struct{ store.SystemStore }

func (s failedMachineLookup) System() store.SystemStore {
	return failedMachineSystem{s.Store.System()}
}

func (failedMachineSystem) MachineByProviderID(context.Context, string, string) (*core.MachineInstance, error) {
	return nil, errors.New("store unavailable")
}

func TestOrphanSweepKeepsMachineWhenLookupFails(t *testing.T) {
	mgr, fp, _, clock, _ := setupTestManagerDB(t, cloudprov.Capabilities{BillingUnit: core.BillingSecond},
		func(st store.Store) store.Store { return failedMachineLookup{st} })
	if _, err := mgr.CreateProvider(t.Context(), machines.CreateProviderInput{
		Name: "guard", Kind: core.CloudProviderFake, Credentials: []byte("test-key"), Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	fp.PlantOrphan(cloudprov.Instance{ID: "maybe-owned", State: "running",
		Labels: map[string]string{"berth-panel": "pnl-test01"}, CreatedAt: clock.Load().Add(-time.Hour)})
	rep, err := mgr.ReconcileOnce(t.Context())
	if err != nil || rep.OrphansDeleted != 0 || fp.Deletes.Load() != 0 {
		t.Fatalf("sweep after lookup failure: %+v err=%v deletes=%d", rep, err, fp.Deletes.Load())
	}
}

func TestOrphanSweepAndKillSwitch(t *testing.T) {
	mgr, fp, _, clock := setupTestManager(t, cloudprov.Capabilities{BillingUnit: core.BillingSecond})
	ctx := context.Background()

	prov, err := mgr.CreateProvider(ctx, machines.CreateProviderInput{
		Name:         "gcp-guard",
		Kind:         core.CloudProviderFake,
		Credentials:  []byte("key-abcd"),
		MaxInstances: 5,
		Enabled:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	pool := &core.MachinePool{
		Name:          "pool-1",
		ProviderID:    prov.ID,
		BootstrapMode: core.BootstrapBerthNode,
		Roles:         core.MachinePoolRoles{Worker: true},
		Region:        "us-east1",
		InstanceType:  "e2-small",
		MaxInstances:  2,
		Enabled:       true,
	}
	if err := mgr.CreatePool(ctx, pool); err != nil {
		t.Fatal(err)
	}

	// Plant an untracked orphan VM with this panel's label created 10 minutes ago.
	fp.PlantOrphan(cloudprov.Instance{
		ID:        "orphan-999",
		Name:      "berth-orphan",
		State:     "running",
		Labels:    map[string]string{"berth-panel": "pnl-test01"},
		CreatedAt: clock.Load().Add(-10 * time.Minute),
	})

	rep, err := mgr.ReconcileOnce(ctx)
	if err != nil || rep.OrphansDeleted != 1 {
		t.Fatalf("expected 1 orphan deleted, got rep=%+v err=%v", rep, err)
	}

	// Provision one legit machine, then trip Kill Switch with terminateAll=true.
	if _, err := mgr.ProvisionMachine(ctx, machines.ProvisionRequest{PoolID: pool.ID}); err != nil {
		t.Fatal(err)
	}
	ks, term, err := mgr.SetKillSwitch(ctx, true, "cost incident", "usr_admin", true)
	if err != nil || !ks.Paused || term != 1 {
		t.Fatalf("SetKillSwitch: ks=%+v term=%d err=%v", ks, term, err)
	}
	// Further provisioning is blocked while Kill Switch is tripped.
	if _, err := mgr.ProvisionMachine(ctx, machines.ProvisionRequest{PoolID: pool.ID}); !errors.Is(err, machines.ErrKillSwitchActive) {
		t.Fatalf("expected ErrKillSwitchActive, got %v", err)
	}
}

func TestWarmPoolMinInstancesAndFailureAlerts(t *testing.T) {
	dir := t.TempDir()
	db, err := sqlite.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	box, err := secrets.New(key, db.System())
	if err != nil {
		t.Fatal(err)
	}
	fp := fake.New(cloudprov.Capabilities{BillingUnit: core.BillingSecond, SupportsLabels: true, SupportsUserData: true})
	reg := cloudprov.NewRegistry()
	reg.Register(core.CloudProviderFake, fp.Factory())

	var alerts []string
	now := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)
	mgr, err := machines.New(machines.Config{
		Store:    db,
		Secrets:  box,
		Registry: reg,
		Nodes:    &fakeNodeControl{},
		Panel:    fakePanelInfo{},
		Now:      func() time.Time { return now },
		PanelID:  "pnl-warm01",
		OnAlert: func(_ context.Context, kind, _ string, _ map[string]any) {
			alerts = append(alerts, kind)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	prov, err := mgr.CreateProvider(ctx, machines.CreateProviderInput{
		Name:              "warm-prov",
		Kind:              core.CloudProviderFake,
		Credentials:       []byte("secret-9999"),
		MaxInstances:      10,
		MaxCreatesPerHour: 20,
		Enabled:           true,
	})
	if err != nil {
		t.Fatal(err)
	}
	pool := &core.MachinePool{
		Name:          "warm-workers",
		ProviderID:    prov.ID,
		BootstrapMode: core.BootstrapBerthNode,
		Roles:         core.MachinePoolRoles{Worker: true},
		Region:        "us-east1",
		InstanceType:  "e2-medium",
		MinInstances:  2,
		MaxInstances:  4,
		Enabled:       true,
	}
	if err := mgr.CreatePool(ctx, pool); err != nil {
		t.Fatal(err)
	}

	// ReconcileOnce tops up pool to MinInstances = 2.
	rep, err := mgr.ReconcileOnce(ctx)
	if err != nil || rep.WarmedInstances != 2 {
		t.Fatalf("expected 2 warmed instances, got rep=%+v err=%v", rep, err)
	}
	// Second sweep sees 2 active -> provisions 0 more.
	rep, err = mgr.ReconcileOnce(ctx)
	if err != nil || rep.WarmedInstances != 0 {
		t.Fatalf("expected 0 extra warmed instances, got rep=%+v err=%v", rep, err)
	}

	// Consecutive provision failures (3x) trigger cloud.provision_failed alert.
	fp.CreateErr = errors.New("cloud quota exceeded")
	for i := 0; i < 3; i++ {
		if _, err := mgr.ProvisionMachine(ctx, machines.ProvisionRequest{PoolID: pool.ID}); err == nil {
			t.Fatalf("expected create failure on attempt %d", i+1)
		}
	}
	if len(alerts) != 1 || alerts[0] != "cloud.provision_failed" {
		t.Fatalf("expected cloud.provision_failed alert after 3 failures, got %v", alerts)
	}

	// Kill switch blocks warm-pool top-up even after terminating existing machines.
	fp.CreateErr = nil
	if _, _, err := mgr.SetKillSwitch(ctx, true, "pause", "usr_1", true); err != nil {
		t.Fatal(err)
	}
	rep, err = mgr.ReconcileOnce(ctx)
	if err != nil || rep.WarmedInstances != 0 {
		t.Fatalf("kill switch must block warm pool provisioning, got rep=%+v err=%v", rep, err)
	}
}

func TestConcurrentQuotaAndDeletePoolHistoryAndDeletingRetry(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	kek := make([]byte, 32)
	for i := range kek {
		kek[i] = byte(i + 2)
	}
	box, err := secrets.New(kek, db.System())
	if err != nil {
		t.Fatal(err)
	}
	fp := fake.New(cloudprov.Capabilities{BillingUnit: core.BillingSecond, MinBillableSeconds: 60, SupportsSpot: true})
	reg := cloudprov.NewRegistry()
	reg.Register(core.CloudProviderFake, fp.Factory())
	mgr, err := machines.New(machines.Config{
		Store:    db,
		Secrets:  box,
		Registry: reg,
		Nodes:    &fakeNodeControl{},
		Panel:    fakePanelInfo{},
		PanelID:  "pnl-conc01",
		Now:      func() time.Time { return time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	prov, err := mgr.CreateProvider(ctx, machines.CreateProviderInput{
		Name: "conc-prov", Kind: core.CloudProviderFake, Credentials: []byte("sec-1234"),
		MaxInstances: 5, MaxCreatesPerHour: 20, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// M4: standalone_runner pool must reject min_instances > 0.
	badPool := &core.MachinePool{
		Name: "bad-warm-standalone", ProviderID: prov.ID, BootstrapMode: core.BootstrapStandaloneRunner,
		Roles: core.MachinePoolRoles{Runner: true}, Region: "us-central1", InstanceType: "e2-small",
		MinInstances: 1, MaxInstances: 2, Enabled: true,
	}
	if err := mgr.CreatePool(ctx, badPool); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for standalone_runner min_instances > 0, got %v", err)
	}

	pool := &core.MachinePool{
		Name: "cap-pool", ProviderID: prov.ID, BootstrapMode: core.BootstrapBerthNode,
		Roles: core.MachinePoolRoles{Builder: true}, Region: "us-central1", InstanceType: "e2-small",
		MaxInstances: 2, Enabled: true,
	}
	if err := mgr.CreatePool(ctx, pool); err != nil {
		t.Fatal(err)
	}

	// C5: 6 concurrent provisions against MaxInstances=2 must succeed for at most 2.
	var wg sync.WaitGroup
	var okCount atomic.Int32
	var createdIDs []string
	var idMu sync.Mutex
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			inst, perr := mgr.ProvisionMachine(ctx, machines.ProvisionRequest{PoolID: pool.ID})
			if perr == nil {
				okCount.Add(1)
				idMu.Lock()
				createdIDs = append(createdIDs, inst.ID)
				idMu.Unlock()
			}
		}()
	}
	wg.Wait()
	if okCount.Load() != 2 {
		t.Fatalf("expected exactly 2 machines provisioned under MaxInstances=2, got %d", okCount.Load())
	}

	// H5: transient cloud DeleteInstance error keeps MachineDeleting so ReconcileOnce retries.
	fp.DeleteErr = errors.New("temporary cloud 503")
	if err := mgr.DeleteMachine(ctx, createdIDs[0]); err == nil {
		t.Fatal("expected DeleteMachine to fail on transient cloud error")
	}
	m0, err := db.System().Machine(ctx, createdIDs[0])
	if err != nil || m0.State != core.MachineDeleting {
		t.Fatalf("expected state=deleting after transient delete error, got %+v err=%v", m0, err)
	}
	fp.DeleteErr = nil
	if _, err := mgr.ReconcileOnce(ctx); err != nil {
		t.Fatalf("ReconcileOnce retry: %v", err)
	}
	m0, _ = db.System().Machine(ctx, createdIDs[0])
	if m0.State != core.MachineDeleted {
		t.Fatalf("expected state=deleted after ReconcileOnce retry, got %s", m0.State)
	}

	// Delete the second machine, then verify H7: DeletePool & DeleteProvider succeed with historical deleted rows!
	if err := mgr.DeleteMachine(ctx, createdIDs[1]); err != nil {
		t.Fatal(err)
	}
	if err := mgr.DeleteProvider(ctx, prov.ID); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("expected ErrConflict deleting provider while pool still exists, got %v", err)
	}
	if err := mgr.DeletePool(ctx, pool.ID); err != nil {
		t.Fatalf("DeletePool with historical deleted machines must succeed, got %v", err)
	}
	if err := mgr.DeleteProvider(ctx, prov.ID); err != nil {
		t.Fatalf("DeleteProvider after deleting pool must succeed, got %v", err)
	}
}

func TestColdBootUserDataAndPublicIPRefresh(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	kek := make([]byte, 32)
	for i := range kek {
		kek[i] = byte(i + 7)
	}
	box, err := secrets.New(kek, db.System())
	if err != nil {
		t.Fatal(err)
	}
	fp := fake.New(cloudprov.Capabilities{
		BillingUnit: core.BillingHour, MinBillableSeconds: 3600, SupportsLabels: true, SupportsUserData: true,
	})
	reg := cloudprov.NewRegistry()
	reg.Register(core.CloudProviderFake, fp.Factory())
	reg.Register(core.CloudProviderVultr, fp.Factory())
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	mgr, err := machines.New(machines.Config{
		Store:    db,
		Secrets:  box,
		Registry: reg,
		Nodes:    &fakeNodeControl{},
		Panel:    fakePanelInfo{endpoints: []string{"10.77.0.3:7001"}},
		PanelID:  "pnl-cold01",
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	prov, err := mgr.CreateProvider(ctx, machines.CreateProviderInput{
		Name: "vultr-sim", Kind: core.CloudProviderVultr, Credentials: []byte(`{"api_key":"k-1234"}`),
		MaxInstances: 5, MaxCreatesPerHour: 20, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	nonVultrProv, err := mgr.CreateProvider(ctx, machines.CreateProviderInput{
		Name: "generic-sim", Kind: core.CloudProviderFake, Credentials: []byte(`{"api_key":"k-5678"}`),
		MaxInstances: 5, MaxCreatesPerHour: 20, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	nonVultrPool := &core.MachinePool{
		Name: "generic-node-pool", ProviderID: nonVultrProv.ID, BootstrapMode: core.BootstrapBerthNode,
		Roles: core.MachinePoolRoles{Builder: true}, Region: "us-east-1", InstanceType: "c7g.large",
		MaxInstances: 2, Enabled: true,
	}
	if err := mgr.CreatePool(ctx, nonVultrPool); err != nil {
		t.Fatal(err)
	}
	nodePool := &core.MachinePool{
		Name: "node-pool", ProviderID: prov.ID, BootstrapMode: core.BootstrapBerthNode,
		Roles: core.MachinePoolRoles{Builder: true, Runner: true}, Region: "ewr", InstanceType: "vc2-2c-4gb",
		MaxInstances: 2, Enabled: true,
	}
	if err := mgr.CreatePool(ctx, nodePool); err != nil {
		t.Fatal(err)
	}
	runnerPool := &core.MachinePool{
		Name: "runner-pool", ProviderID: prov.ID, BootstrapMode: core.BootstrapStandaloneRunner,
		Region: "ewr", InstanceType: "vc2-2c-4gb", MaxInstances: 2, Enabled: true,
	}
	if err := mgr.CreatePool(ctx, runnerPool); err != nil {
		t.Fatal(err)
	}
	if !runnerPool.Roles.Runner {
		t.Fatal("expected standalone_runner pool to automatically set Roles.Runner=true")
	}

	mNode, err := mgr.ProvisionMachine(ctx, machines.ProvisionRequest{PoolID: nodePool.ID})
	if err != nil {
		t.Fatal(err)
	}
	mRun, err := mgr.ProvisionMachine(ctx, machines.ProvisionRequest{PoolID: runnerPool.ID})
	if err != nil {
		t.Fatal(err)
	}
	mNonVultr, err := mgr.ProvisionMachine(ctx, machines.ProvisionRequest{PoolID: nonVultrPool.ID})
	if err != nil {
		t.Fatal(err)
	}
	nonVultrUD := fp.UserData[mNonVultr.ProviderInstanceID]
	if strings.Contains(nonVultrUD, "169.254.169.254/v1.json") || strings.Contains(nonVultrUD, "99-berth-vpc-") {
		t.Fatalf("non-vultr user_data must skip Vultr metadata probe:\n%s", nonVultrUD)
	}

	// Verify both generated cloud-init scripts pass POSIX sh syntax check and include cold-boot installs.
	nodeUD := fp.UserData[mNode.ProviderInstanceID]
	for _, want := range []string{
		"DPkg::Lock::Timeout=180",
		"https://get.docker.com",
		"https://tailscale.com/install.sh",
		"TS_VERSION='" + core.TailscaleVersion + "'\n",
		"APT_PKGS=\"$APT_PKGS tailscale=$TS_VERSION\"",
		"-o /usr/share/keyrings/tailscale-archive-keyring.gpg", // where the repository's .list looks
		"TAILSCALE_VERSION=\"$TS_VERSION\" sh ",
		"apt-mark hold tailscale",
		"BERTH_JOIN_TOKEN=\"$JOIN_TOKEN\"",
		"--hostname \"$MACHINE_NAME\"",
		"--backend-ip \"$BACKEND_IP\"",
		"99-berth-vpc-",
		"network-type",
		"openssl s_client -connect",
	} {
		if !strings.Contains(nodeUD, want) {
			t.Fatalf("berth_node user_data missing %q", want)
		}
	}
	runnerUD := fp.UserData[mRun.ProviderInstanceID]
	for _, want := range []string{
		"DPkg::Lock::Timeout=180",
		"https://get.docker.com",
		"installdependencies.sh",
		"usermod -aG docker runner",
		"releases/latest",
		"BERTH_RUNNER_JIT",
	} {
		if !strings.Contains(runnerUD, want) {
			t.Fatalf("standalone_runner user_data missing %q", want)
		}
	}
	// Workflows call `docker buildx` and `docker compose`; the distribution's package has neither.
	if strings.Contains(runnerUD, "-qq docker.io") {
		t.Fatal("standalone_runner installs docker.io, which lacks the buildx and compose plugins")
	}
	if !strings.Contains(nodeUD, "docker-buildx-plugin docker-compose-plugin") {
		t.Fatal("berth_node installs Docker without the buildx and compose plugins")
	}
	for name, script := range map[string]string{"berth_node": nodeUD, "standalone_runner": runnerUD} {
		cmd := exec.Command("sh", "-n")
		cmd.Stdin = strings.NewReader(script)
		if out, serr := cmd.CombinedOutput(); serr != nil {
			t.Fatalf("%s user_data failed sh -n: %v\n%s", name, serr, out)
		}
	}

	// Verify BootstrapExchangeResult includes MachineName for --hostname.
	var bootTok string
	for _, line := range strings.Split(nodeUD, "\n") {
		if strings.HasPrefix(line, "BOOT_TOKEN='") {
			bootTok = strings.TrimSuffix(strings.TrimPrefix(line, "BOOT_TOKEN='"), "'")
			break
		}
	}
	if bootTok == "" {
		t.Fatal("could not extract BOOT_TOKEN from user_data")
	}
	exch, err := mgr.ExchangeBootstrapToken(ctx, bootTok)
	if err != nil {
		t.Fatalf("ExchangeBootstrapToken: %v", err)
	}
	if exch.MachineName != mNode.Name {
		t.Fatalf("expected MachineName %q, got %q", mNode.Name, exch.MachineName)
	}
	if exch.GRPCAddr != "10.77.0.3:7001" || len(exch.GRPCAddrs) != 2 || exch.GRPCAddrs[0] != "10.77.0.3:7001" || exch.GRPCAddrs[1] != "panel.berth.test:7001" {
		t.Fatalf("expected VPC endpoint prioritized in GRPCAddrs, got addr=%q addrs=%v", exch.GRPCAddr, exch.GRPCAddrs)
	}

	// Simulate Vultr returning empty PublicIP on initial CreateInstance, then assigning an IP later.
	empty := ""
	if err := db.System().TransitionMachineState(ctx, mNode.ID, core.MachineBooting, core.MachineBooting, store.MachineUpdate{PublicIP: &empty}); err != nil {
		t.Fatal(err)
	}
	ci := fp.Instances[mNode.ProviderInstanceID]
	ci.PublicIP = "45.32.5.99"
	fp.Instances[mNode.ProviderInstanceID] = ci

	if _, err := mgr.ReconcileOnce(ctx); err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}
	refreshed, err := db.System().Machine(ctx, mNode.ID)
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.PublicIP != "45.32.5.99" {
		t.Fatalf("expected ReconcileOnce to backfill PublicIP=45.32.5.99, got %q", refreshed.PublicIP)
	}
}

type placementStore struct {
	store.Store
	unavailable bool
}

type unavailablePlacements struct{ store.OrgStore }

func (s *placementStore) Org(id string) store.OrgStore {
	org := s.Store.Org(id)
	if s.unavailable {
		return unavailablePlacements{org}
	}
	return org
}

func (unavailablePlacements) DataNodeIDs(context.Context) ([]string, error) {
	return nil, errors.New("placement read failed")
}

// A service's data can be on an elastic machine from before the scheduler kept it away. Neither
// the end of the machine's lifetime nor idleness may delete it.
func TestMachineWithDataIsNeverReclaimed(t *testing.T) {
	ctx := context.Background()
	for _, tt := range []struct {
		name string
		put  func(t *testing.T, os store.OrgStore, env string) (remove func())
	}{
		{"the volume of a stopped service", func(t *testing.T, os store.OrgStore, env string) func() {
			if err := os.CreateService(ctx, &core.Service{ID: "svc_1", ProjectID: "prj_1", Slug: "files", Source: core.Source{Type: core.SourceImage, Image: "x"},
				Stateful: true, Volumes: []core.Volume{{Name: "data", MountPath: "/data"}}}); err != nil {
				t.Fatal(err)
			}
			if err := os.SetVolumeNode(ctx, "svc_1", env, "nod_1"); err != nil {
				t.Fatal(err)
			}
			return func() { _ = os.SetVolumeNode(ctx, "svc_1", env, "nod_2") }
		}},
		{"a stopped database member", func(t *testing.T, os store.OrgStore, env string) func() {
			if err := os.CreateService(ctx, &core.Service{ID: "svc_1", ProjectID: "prj_1", Slug: "pg", Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres", Image: "x"}}); err != nil {
				t.Fatal(err)
			}
			if err := os.PutDBMember(ctx, &core.DBMember{ServiceID: "svc_1", EnvironmentID: env, NodeID: "nod_1", Role: core.DBPrimary}); err != nil {
				t.Fatal(err)
			}
			return func() {
				if err := os.DeleteDBMember(ctx, "svc_1", env, 0); err != nil {
					t.Fatal(err)
				}
			}
		}},
		{"a member of a database cluster", func(t *testing.T, os store.OrgStore, env string) func() {
			if err := os.CreateService(ctx, &core.Service{ID: "svc_1", ProjectID: "prj_1", Slug: "pg", Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres", Image: "x"}}); err != nil {
				t.Fatal(err)
			}
			if err := os.CreateDeployment(ctx, &core.Deployment{ID: "dep_1", ProjectID: "prj_1", ServiceID: "svc_1", EnvironmentID: env, Status: core.DeployLive}); err != nil {
				t.Fatal(err)
			}
			i := &core.Instance{ID: "ins_1", DeploymentID: "dep_1", ServiceID: "svc_1", EnvironmentID: env, NodeID: "nod_1", State: core.InstanceHealthy}
			if err := os.CreateInstance(ctx, i); err != nil {
				t.Fatal(err)
			}
			return func() { i.State = core.InstanceStopped; _ = os.UpdateInstance(ctx, i) }
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			placements := new(placementStore)
			mgr, fp, _, clock, db := setupTestManagerDB(t, cloudprov.Capabilities{BillingUnit: core.BillingSecond}, func(st store.Store) store.Store {
				placements.Store = st
				return placements
			})
			if err := db.System().CreateUser(ctx, &core.User{ID: "usr_1", Email: "a@example.com", PasswordHash: "x"}); err != nil {
				t.Fatal(err)
			}
			if err := db.System().CreateOrg(ctx, &core.Org{ID: "org_1", Name: "Acme", Slug: "acme"}, "usr_1", &core.OrgKey{WrappedDEK: []byte("k"), KEKVersion: 1}); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"nod_1", "nod_2"} {
				if err := db.System().UpsertNode(ctx, &core.Node{ID: id, Name: id, Status: core.NodeOnline, Worker: true, Ephemeral: id == "nod_1", CertSerial: id}); err != nil {
					t.Fatal(err)
				}
			}
			os := db.Org("org_1")
			env, err := os.CreateProject(ctx, &core.Project{ID: "prj_1", Name: "app", Slug: "app"})
			if err != nil {
				t.Fatal(err)
			}
			remove := tt.put(t, os, env.ID)

			prov, err := mgr.CreateProvider(ctx, machines.CreateProviderInput{Name: "p", Kind: core.CloudProviderFake, Credentials: []byte("key-1234"), Enabled: true})
			if err != nil {
				t.Fatal(err)
			}
			if err := mgr.CreatePool(ctx, &core.MachinePool{Name: "workers", ProviderID: prov.ID, BootstrapMode: core.BootstrapBerthNode, Roles: core.MachinePoolRoles{Worker: true},
				InstanceType: "small", BillingUnit: core.BillingSecond, MaxInstances: 1, IdleTTLSeconds: 60, MaxLifetimeSeconds: 3600, Enabled: true}); err != nil {
				t.Fatal(err)
			}
			acq, err := mgr.Acquire(ctx, machines.AcquireRequest{Consumer: "worker", ConsumerRef: "dep_1", BootstrapMode: core.BootstrapBerthNode, Role: "worker", TTL: time.Minute})
			if err != nil {
				t.Fatal(err)
			}
			_, tok, _ := strings.Cut(fp.UserData[acq.Machine.ProviderInstanceID], "BOOT_TOKEN='")
			tok, _, _ = strings.Cut(tok, "'")
			if _, err := mgr.ExchangeBootstrapToken(ctx, tok); err != nil {
				t.Fatal(err)
			}
			if err := mgr.OnNodeEnrolled(ctx, acq.Machine.ID, "nod_1"); err != nil {
				t.Fatal(err)
			}
			if err := mgr.Release(ctx, acq.Lease.ID, acq.Machine.ID, "done", false); err != nil {
				t.Fatal(err)
			}
			for _, d := range []time.Duration{10 * time.Minute, time.Hour, 10 * time.Minute, time.Hour} { // idle, expired, past the grace, much later
				now := clock.Load().Add(d)
				clock.Store(&now)
				if _, err := mgr.ReconcileOnce(ctx); err != nil {
					t.Fatal(err)
				}
				if n := fp.Deletes.Load(); n != 0 {
					t.Fatalf("the machine was deleted with the data on it")
				}
			}
			if m, err := db.System().Machine(ctx, acq.Machine.ID); err != nil || !strings.Contains(m.LastError, "stores data") {
				t.Fatalf("nothing says why it is kept: %+v %v", m, err)
			}
			remove()
			placements.unavailable = true
			if _, err := mgr.ReconcileOnce(ctx); err != nil || fp.Deletes.Load() != 0 {
				t.Fatalf("unsafe cleanup on a failed placement read: deletes=%d err=%v", fp.Deletes.Load(), err)
			}
			placements.unavailable = false
			if _, err := mgr.ReconcileOnce(ctx); err != nil || fp.Deletes.Load() != 1 {
				t.Fatalf("still there without the data: %v", err)
			}
		})
	}
}

type fakeDrainer struct {
	mu      sync.Mutex
	drained []string
}

func (d *fakeDrainer) DrainNodeForMachine(_ context.Context, nodeID string) error {
	d.mu.Lock()
	d.drained = append(d.drained, nodeID)
	d.mu.Unlock()
	return nil
}

func (d *fakeDrainer) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.drained)
}

func setupTestManagerWithDrainer(t *testing.T, caps cloudprov.Capabilities, drainer machines.NodeDrainer, wrap func(store.Store) store.Store) (*machines.Manager, *fake.Provider, *fakeNodeControl, *atomic.Pointer[time.Time], *sqlite.DB) {
	t.Helper()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	kek := make([]byte, 32)
	for i := range kek {
		kek[i] = byte(i + 3)
	}
	box, err := secrets.New(kek, db.System())
	if err != nil {
		t.Fatal(err)
	}
	fp := fake.New(caps)
	reg := cloudprov.NewRegistry()
	reg.Register(core.CloudProviderFake, fp.Factory())
	nc := &fakeNodeControl{}
	nowVal := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	clock := &atomic.Pointer[time.Time]{}
	clock.Store(&nowVal)
	var st store.Store = db
	if wrap != nil {
		st = wrap(st)
	}
	mgr, err := machines.New(machines.Config{
		Store:    st,
		Secrets:  box,
		Registry: reg,
		Nodes:    nc,
		Drainer:  drainer,
		Panel:    fakePanelInfo{},
		PanelID:  "pnl-sbx01",
		Now:      func() time.Time { return *clock.Load() },
	})
	if err != nil {
		t.Fatal(err)
	}
	return mgr, fp, nc, clock, db
}

func TestReconcileProtectsSandboxesAndDoesNotDrainDataNodesOnExpiry(t *testing.T) {
	ctx := context.Background()

	seedOrgAndPool := func(t *testing.T, mgr *machines.Manager, db *sqlite.DB) (*core.MachinePool, string) {
		t.Helper()
		if err := db.System().CreateUser(ctx, &core.User{ID: "usr_1", Email: "a@example.com", PasswordHash: "x"}); err != nil {
			t.Fatal(err)
		}
		if err := db.System().CreateOrg(ctx, &core.Org{ID: "org_1", Name: "Acme", Slug: "acme"}, "usr_1", &core.OrgKey{WrappedDEK: []byte("k"), KEKVersion: 1}); err != nil {
			t.Fatal(err)
		}
		if err := db.System().UpsertNode(ctx, &core.Node{ID: "nod_1", Name: "nod_1", Status: core.NodeOnline, Worker: true, Ephemeral: true, CertSerial: "nod_1"}); err != nil {
			t.Fatal(err)
		}
		env, err := db.Org("org_1").CreateProject(ctx, &core.Project{ID: "prj_1", Name: "app", Slug: "app"})
		if err != nil {
			t.Fatal(err)
		}
		prov, err := mgr.CreateProvider(ctx, machines.CreateProviderInput{Name: "p", Kind: core.CloudProviderFake, Credentials: []byte("key-1234"), Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		pool := &core.MachinePool{
			Name: "workers", ProviderID: prov.ID, BootstrapMode: core.BootstrapBerthNode,
			Roles: core.MachinePoolRoles{Worker: true}, InstanceType: "small",
			BillingUnit: core.BillingSecond, MaxInstances: 2, IdleTTLSeconds: 60, MaxLifetimeSeconds: 3600, Enabled: true,
		}
		if err := mgr.CreatePool(ctx, pool); err != nil {
			t.Fatal(err)
		}
		return pool, env.ID
	}

	provisionEnrolled := func(t *testing.T, mgr *machines.Manager, fp *fake.Provider, nodeID string) *core.MachineInstance {
		t.Helper()
		acq, err := mgr.Acquire(ctx, machines.AcquireRequest{Consumer: "worker", ConsumerRef: "ref_" + nodeID, BootstrapMode: core.BootstrapBerthNode, Role: "worker", TTL: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		_, tok, _ := strings.Cut(fp.UserData[acq.Machine.ProviderInstanceID], "BOOT_TOKEN='")
		tok, _, _ = strings.Cut(tok, "'")
		if _, err := mgr.ExchangeBootstrapToken(ctx, tok); err != nil {
			t.Fatal(err)
		}
		if err := mgr.OnNodeEnrolled(ctx, acq.Machine.ID, nodeID); err != nil {
			t.Fatal(err)
		}
		if err := mgr.Release(ctx, acq.Lease.ID, acq.Machine.ID, "done", false); err != nil {
			t.Fatal(err)
		}
		return acq.Machine
	}

	mkSandbox := func(t *testing.T, db *sqlite.DB, id, nodeID string, storage core.SandboxStorageMode, lifecycle core.SandboxLifecycleMode, status core.SandboxStatus, now time.Time) {
		t.Helper()
		if err := db.Org("org_1").CreateSandbox(ctx, &core.Sandbox{
			ID: id, Name: id, Template: "alpine", Image: "alpine:3.21", NodeID: nodeID, Status: status,
			CPUMilli: 500, MemoryMB: 256, DiskMB: 512, NetworkMode: core.SandboxNetworkIsolated,
			RuntimeMode: core.SandboxRuntimeRunsc, RootfsMode: core.SandboxRootfsReadonly,
			StorageMode: storage, WorkspaceMode: core.SandboxWorkspaceWrite, LifecycleMode: lifecycle,
			IdleAction: core.SandboxIdleKill, IdleTimeoutSeconds: 300, TokenEpoch: 1, CreatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("active and paused ephemeral sandboxes keep node busy against idle reclaim", func(t *testing.T) {
		for _, status := range []core.SandboxStatus{core.SandboxCreating, core.SandboxRunning, core.SandboxPaused} {
			t.Run(string(status), func(t *testing.T) {
				drainer := &fakeDrainer{}
				mgr, fp, _, clock, db := setupTestManagerWithDrainer(t, cloudprov.Capabilities{BillingUnit: core.BillingSecond}, drainer, nil)
				seedOrgAndPool(t, mgr, db)
				inst := provisionEnrolled(t, mgr, fp, "nod_1")
				mkSandbox(t, db, "sbx_busy", "nod_1", core.SandboxStorageTmpfs, core.SandboxLifecycleEphemeral, status, *clock.Load())

				// Past IdleTTL (60s) but before ExpiresAt (1h): must NOT be reclaimed while sandbox is active/paused.
				t1 := clock.Load().Add(10 * time.Minute)
				clock.Store(&t1)
				if _, err := mgr.ReconcileOnce(ctx); err != nil {
					t.Fatal(err)
				}
				if fp.Deletes.Load() != 0 {
					t.Fatalf("machine deleted while %s sandbox was on it", status)
				}
				if cur, _ := db.System().Machine(ctx, inst.ID); cur.State != core.MachineReady {
					t.Fatalf("machine state = %s, want ready", cur.State)
				}

				// Once sandbox is removed and IdleTTL elapses, idle reclaim succeeds.
				if err := db.Org("org_1").DeleteSandbox(ctx, "sbx_busy"); err != nil {
					t.Fatal(err)
				}
				t2 := clock.Load().Add(2 * time.Minute)
				clock.Store(&t2)
				if _, err := mgr.ReconcileOnce(ctx); err != nil {
					t.Fatal(err)
				}
				if fp.Deletes.Load() != 1 {
					t.Fatalf("expected machine reclaimed after sandbox deletion, deletes=%d", fp.Deletes.Load())
				}
			})
		}
	})

	t.Run("stopped volume sandbox or persistent sandbox or live DB is never drained on ExpiresAt", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			seed func(t *testing.T, db *sqlite.DB, envID string, now time.Time)
		}{
			{"stopped volume sandbox", func(t *testing.T, db *sqlite.DB, _ string, now time.Time) {
				mkSandbox(t, db, "sbx_vol", "nod_1", core.SandboxStorageVolume, core.SandboxLifecycleEphemeral, core.SandboxStopped, now)
			}},
			{"running persistent sandbox", func(t *testing.T, db *sqlite.DB, _ string, now time.Time) {
				mkSandbox(t, db, "sbx_pers", "nod_1", core.SandboxStorageTmpfs, core.SandboxLifecyclePersistent, core.SandboxRunning, now)
			}},
			{"live stateful DB instance", func(t *testing.T, db *sqlite.DB, envID string, _ time.Time) {
				os := db.Org("org_1")
				if err := os.CreateService(ctx, &core.Service{ID: "svc_db", ProjectID: "prj_1", Slug: "pg", Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres", Image: "postgres:17"}}); err != nil {
					t.Fatal(err)
				}
				if err := os.CreateDeployment(ctx, &core.Deployment{ID: "dep_db", ProjectID: "prj_1", ServiceID: "svc_db", EnvironmentID: envID, Status: core.DeployLive}); err != nil {
					t.Fatal(err)
				}
				if err := os.CreateInstance(ctx, &core.Instance{ID: "ins_db", DeploymentID: "dep_db", ServiceID: "svc_db", EnvironmentID: envID, NodeID: "nod_1", State: core.InstanceHealthy}); err != nil {
					t.Fatal(err)
				}
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				drainer := &fakeDrainer{}
				mgr, fp, _, clock, db := setupTestManagerWithDrainer(t, cloudprov.Capabilities{BillingUnit: core.BillingSecond}, drainer, nil)
				_, envID := seedOrgAndPool(t, mgr, db)
				inst := provisionEnrolled(t, mgr, fp, "nod_1")
				tc.seed(t, db, envID, *clock.Load())

				// Advance well past ExpiresAt (1h) and past the 5m drain grace window.
				for _, step := range []time.Duration{2 * time.Hour, 10 * time.Minute, time.Hour} {
					tNext := clock.Load().Add(step)
					clock.Store(&tNext)
					if _, err := mgr.ReconcileOnce(ctx); err != nil {
						t.Fatal(err)
					}
					if fp.Deletes.Load() != 0 {
						t.Fatalf("data-holding machine deleted past ExpiresAt")
					}
					if drainer.count() != 0 {
						t.Fatalf("DrainNodeForMachine called %d times on data-holding node; must NOT drain", drainer.count())
					}
					cur, err := db.System().Machine(ctx, inst.ID)
					if err != nil {
						t.Fatal(err)
					}
					if cur.State != core.MachineReady {
						t.Fatalf("data-holding machine stranded in state %s, want ready", cur.State)
					}
					if !strings.Contains(cur.LastError, "stores data") {
						t.Fatalf("expected stores data note, got %q", cur.LastError)
					}
				}
			})
		}
	})

	t.Run("expired standalone runner lease forces single-use and destroys VM", func(t *testing.T) {
		mgr, fp, _, clock := setupTestManager(t, cloudprov.Capabilities{BillingUnit: core.BillingHour, MinBillableSeconds: 3600})
		prov, err := mgr.CreateProvider(ctx, machines.CreateProviderInput{Name: "vultr", Kind: core.CloudProviderFake, Credentials: []byte("key-1234"), Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		pool := &core.MachinePool{
			Name: "hourly-runners", ProviderID: prov.ID, BootstrapMode: core.BootstrapStandaloneRunner,
			Roles: core.MachinePoolRoles{Runner: true}, Region: "ewr", InstanceType: "vc2-2c-4gb",
			BillingUnit: core.BillingHour, ReusePolicy: core.ReuseSameOrgHourly, MaxInstances: 2,
			IdleTTLSeconds: 180, MaxLifetimeSeconds: 10800, Enabled: true,
		}
		if err := mgr.CreatePool(ctx, pool); err != nil {
			t.Fatal(err)
		}
		acq, err := mgr.Acquire(ctx, machines.AcquireRequest{
			Consumer: "github_runner", ConsumerRef: "job_timeout", OrgID: "org_1",
			BootstrapMode: core.BootstrapStandaloneRunner, Role: "runner", AllowReuseHourly: true, TTL: 15 * time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, tok, _ := strings.Cut(fp.UserData[acq.Machine.ProviderInstanceID], "BOOT_TOKEN='")
		tok, _, _ = strings.Cut(tok, "'")
		if _, err := mgr.ExchangeBootstrapToken(ctx, tok); err != nil {
			t.Fatal(err)
		}
		// Advance past lease TTL (15m) while still well within the paid hour (40m left).
		t20 := clock.Load().Add(20 * time.Minute)
		clock.Store(&t20)
		rep, err := mgr.ReconcileOnce(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if rep.ExpiredLeases != 1 {
			t.Fatalf("ExpiredLeases = %d, want 1", rep.ExpiredLeases)
		}
		if fp.Deletes.Load() != 1 {
			t.Fatalf("standalone VM with expired unverified lease must be destroyed, deletes=%d", fp.Deletes.Load())
		}
	})
}

func TestSetKillSwitchSkipsDataHoldingMachines(t *testing.T) {
	ctx := context.Background()
	placements := new(placementStore)
	mgr, fp, _, clock, db := setupTestManagerDB(t, cloudprov.Capabilities{BillingUnit: core.BillingSecond}, func(st store.Store) store.Store {
		placements.Store = st
		return placements
	})
	if err := db.System().CreateUser(ctx, &core.User{ID: "usr_1", Email: "a@example.com", PasswordHash: "x"}); err != nil {
		t.Fatal(err)
	}
	if err := db.System().CreateOrg(ctx, &core.Org{ID: "org_1", Name: "Acme", Slug: "acme"}, "usr_1", &core.OrgKey{WrappedDEK: []byte("k"), KEKVersion: 1}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"nod_data", "nod_stateless"} {
		if err := db.System().UpsertNode(ctx, &core.Node{ID: id, Name: id, Status: core.NodeOnline, Worker: true, Ephemeral: true, CertSerial: id}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Org("org_1").CreateSandbox(ctx, &core.Sandbox{
		ID: "sbx_vol_ks", Name: "vol", Template: "alpine", Image: "alpine:3.21", NodeID: "nod_data",
		Status: core.SandboxStopped, CPUMilli: 500, MemoryMB: 256, DiskMB: 512,
		NetworkMode: core.SandboxNetworkIsolated, RuntimeMode: core.SandboxRuntimeRunsc,
		RootfsMode: core.SandboxRootfsReadonly, StorageMode: core.SandboxStorageVolume,
		WorkspaceMode: core.SandboxWorkspaceWrite, LifecycleMode: core.SandboxLifecyclePersistent,
		IdleAction: core.SandboxIdleStop, IdleTimeoutSeconds: 300, TokenEpoch: 1, CreatedAt: *clock.Load(),
	}); err != nil {
		t.Fatal(err)
	}

	prov, err := mgr.CreateProvider(ctx, machines.CreateProviderInput{Name: "p", Kind: core.CloudProviderFake, Credentials: []byte("key-1234"), MaxInstances: 5, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	workerPool := &core.MachinePool{
		Name: "workers", ProviderID: prov.ID, BootstrapMode: core.BootstrapBerthNode,
		Roles: core.MachinePoolRoles{Worker: true}, InstanceType: "small", MaxInstances: 3, Enabled: true,
	}
	runnerPool := &core.MachinePool{
		Name: "runners", ProviderID: prov.ID, BootstrapMode: core.BootstrapStandaloneRunner,
		Roles: core.MachinePoolRoles{Runner: true}, InstanceType: "small", MaxInstances: 2, Enabled: true,
	}
	if err := mgr.CreatePool(ctx, workerPool); err != nil {
		t.Fatal(err)
	}
	if err := mgr.CreatePool(ctx, runnerPool); err != nil {
		t.Fatal(err)
	}

	mData, err := mgr.ProvisionMachine(ctx, machines.ProvisionRequest{PoolID: workerPool.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.OnNodeEnrolled(ctx, mData.ID, "nod_data"); err != nil {
		t.Fatal(err)
	}
	mStateless, err := mgr.ProvisionMachine(ctx, machines.ProvisionRequest{PoolID: workerPool.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.OnNodeEnrolled(ctx, mStateless.ID, "nod_stateless"); err != nil {
		t.Fatal(err)
	}
	mRunner, err := mgr.ProvisionMachine(ctx, machines.ProvisionRequest{PoolID: runnerPool.ID})
	if err != nil {
		t.Fatal(err)
	}

	// Kill switch with terminateAll=true must preserve mData while terminating mStateless and mRunner.
	ks, term, err := mgr.SetKillSwitch(ctx, true, "cost spike", "usr_1", true)
	if err != nil {
		t.Fatal(err)
	}
	if !ks.Paused || term != 2 {
		t.Fatalf("SetKillSwitch = (paused=%v term=%d), want (true, 2)", ks.Paused, term)
	}
	gotData, _ := db.System().Machine(ctx, mData.ID)
	gotStateless, _ := db.System().Machine(ctx, mStateless.ID)
	gotRunner, _ := db.System().Machine(ctx, mRunner.ID)
	if gotData.State != core.MachineReady {
		t.Fatalf("data-holding machine was terminated: state=%s", gotData.State)
	}
	if gotStateless.State != core.MachineDeleted || gotRunner.State != core.MachineDeleted {
		t.Fatalf("stateless=%s runner=%s, want both deleted", gotStateless.State, gotRunner.State)
	}
	if fp.Deletes.Load() != 2 {
		t.Fatalf("cloud deletes = %d, want 2", fp.Deletes.Load())
	}

	// Even after deleting the sandbox, if DataNodeIDs lookup fails, SetKillSwitch must fail closed and keep mData.
	if err := db.Org("org_1").DeleteSandbox(ctx, "sbx_vol_ks"); err != nil {
		t.Fatal(err)
	}
	placements.unavailable = true
	_, term, err = mgr.SetKillSwitch(ctx, true, "retry during db outage", "usr_1", true)
	if err != nil || term != 0 || fp.Deletes.Load() != 2 {
		t.Fatalf("SetKillSwitch failed open during DataNodeIDs error: term=%d deletes=%d err=%v", term, fp.Deletes.Load(), err)
	}
	placements.unavailable = false
	_, term, err = mgr.SetKillSwitch(ctx, true, "clean retry", "usr_1", true)
	if err != nil || term != 1 || fp.Deletes.Load() != 3 {
		t.Fatalf("SetKillSwitch after data removed: term=%d deletes=%d err=%v", term, fp.Deletes.Load(), err)
	}
}
