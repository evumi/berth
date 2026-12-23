package ghrunner_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/cloudprov"
	"github.com/evumi/berth/internal/panel/cloudprov/fake"
	"github.com/evumi/berth/internal/panel/ghrunner"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/machines"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store/sqlite"
	"github.com/evumi/berth/internal/testutil/dbtemplate"
)

// Migrations are slow under -race, so every test clones one migrated file.
var testDB dbtemplate.Template

func migratedDB(path string) error {
	db, err := sqlite.Open(path)
	if err != nil {
		return err
	}
	return db.Close()
}

type fakeGH struct {
	mu          sync.Mutex
	isFork      bool
	jitCalls    int
	names       []string // runner names, in the order GitHub was asked for them
	statuses    map[int64]string
	conclusions map[int64]string
	runners     map[int64]string // the runner GitHub says a job is on
}

func (f *fakeGH) GenerateRepoJITConfig(_ context.Context, _, _ int64, name string, _ []string) (*github.JITRunnerConfig, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jitCalls++
	f.names = append(f.names, name)
	out := &github.JITRunnerConfig{EncodedJITConfig: "jit-encoded-" + name}
	out.Runner.ID = int64(f.jitCalls)
	out.Runner.Name = name
	return out, nil
}

func (f *fakeGH) GetWorkflowJob(_ context.Context, _, _, jobID int64) (*github.WorkflowJobDetails, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.statuses[jobID]
	if st == "" {
		st = "in_progress"
	}
	conc := f.conclusions[jobID]
	if conc == "" {
		conc = "success"
	}
	return &github.WorkflowJobDetails{ID: jobID, Status: st, Conclusion: conc, RunnerName: f.runners[jobID]}, nil
}

func (f *fakeGH) IsWorkflowRunFromFork(_ context.Context, _, _, _ int64) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.isFork, nil
}

type fakeAgentDisp struct {
	mu      sync.Mutex
	sent    []*agentpb.RunEphemeralRunner
	sandbox map[string]bool
	dedCI   map[string]bool
}

func (f *fakeAgentDisp) Send(_ context.Context, _ string, msg *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if r := msg.GetRunEphemeralRunner(); r != nil {
		f.mu.Lock()
		f.sent = append(f.sent, r)
		f.mu.Unlock()
		return &agentpb.CommandResult{
			Ok:     true,
			Result: &agentpb.CommandResult_EphemeralRunner{EphemeralRunner: &agentpb.EphemeralRunnerResult{ContainerId: "ctr-" + r.GetJobId(), ExitCode: 0}},
		}, nil
	}
	return &agentpb.CommandResult{Ok: true}, nil
}
func (f *fakeAgentDisp) SupportsEphemeralRunner(nodeID string) bool   { return f.sandbox[nodeID] }
func (f *fakeAgentDisp) SupportsDedicatedCIRunner(nodeID string) bool { return f.dedCI[nodeID] }

type testPanelEndpoints struct{}

func (testPanelEndpoints) PanelURL() string      { return "https://panel.berth.test" }
func (testPanelEndpoints) GRPCAddr() string      { return "panel.berth.test:7001" }
func (testPanelEndpoints) CAFingerprint() string { return "abcd1234" }

func setupRunnerEnv(t *testing.T) (*sqlite.DB, *ghrunner.Manager, *machines.Manager, *fake.Provider, *fakeGH, *fakeAgentDisp, *ghrunner.CacheProxy, *atomic.Pointer[time.Time], string) {
	t.Helper()
	dir := t.TempDir()
	db, err := sqlite.Open(testDB.CloneTo(t, filepath.Join(dir, "test.db"), migratedDB))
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
	orgKey, err := box.NewOrgKey("org_acme")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := db.System().CreateUser(ctx, &core.User{ID: "usr_1", Email: "a@acme.test", PasswordHash: "x"}); err != nil {
		t.Fatal(err)
	}
	if err := db.System().CreateOrg(ctx, &core.Org{ID: "org_acme", Name: "Acme", Slug: "acme01"}, "usr_1", orgKey); err != nil {
		t.Fatal(err)
	}

	fp := fake.New(cloudprov.Capabilities{BillingUnit: core.BillingHour, MinBillableSeconds: 3600})
	reg := cloudprov.NewRegistry()
	reg.Register(core.CloudProviderFake, fp.Factory())

	nowVal := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	clock := &atomic.Pointer[time.Time]{}
	clock.Store(&nowVal)

	machMgr, err := machines.New(machines.Config{
		Store:    db,
		Secrets:  box,
		Registry: reg,
		Panel:    testPanelEndpoints{},
		PanelID:  "pnl-ci01",
		Now:      func() time.Time { return *clock.Load() },
	})
	if err != nil {
		t.Fatal(err)
	}

	cache, err := ghrunner.NewCacheProxy(filepath.Join(dir, "cache"), kek, func() time.Time { return *clock.Load() })
	if err != nil {
		t.Fatal(err)
	}

	fgh := &fakeGH{statuses: map[int64]string{}}
	fag := &fakeAgentDisp{sandbox: map[string]bool{}, dedCI: map[string]bool{}}
	sched := scheduler.New(db.System(), nil)

	runnerMgr, err := ghrunner.New(ghrunner.Config{
		Store:     db,
		GitHub:    fgh,
		Scheduler: sched,
		Agents:    fag,
		Machines:  machMgr,
		Cache:     cache,
		PanelURL:  func() string { return "https://panel.berth.test" },
		Now:       func() time.Time { return *clock.Load() },
	})
	if err != nil {
		t.Fatal(err)
	}
	machMgr.SetStandaloneBootstrapHook(runnerMgr.BootstrapJobForMachine)

	return db, runnerMgr, machMgr, fp, fgh, fag, cache, clock, "org_acme"
}

func TestCostFirstThreeTierSchedulingAndHourlyReuse(t *testing.T) {
	db, rm, mm, fp, _, fag, _, clock, orgID := setupRunnerEnv(t)
	ctx := context.Background()

	// Seed Tier 1a free gVisor sandbox node + Tier 1b dedicated CI static node.
	if err := db.System().UpsertNode(ctx, &core.Node{
		ID: "nod_free_sbx", Name: "free-sbx", Status: core.NodeOnline, Worker: true, Runner: true, Runsc: true, CostTier: 0, MemoryMB: 4096, Arch: "amd64", CertSerial: "s1",
	}); err != nil {
		t.Fatal(err)
	}
	fag.sandbox["nod_free_sbx"] = true

	if err := db.System().UpsertNode(ctx, &core.Node{
		ID: "nod_free_dedci", Name: "free-docker-ci", Status: core.NodeOnline, Worker: false, Ingress: false, Runner: true, DedicatedCI: true, CostTier: 0, MemoryMB: 8192, Arch: "amd64", CertSerial: "s2",
	}); err != nil {
		t.Fatal(err)
	}
	fag.dedCI["nod_free_dedci"] = true

	// Seed Tier 2 Vultr same_org_hourly elastic pool.
	prov, err := mm.CreateProvider(ctx, machines.CreateProviderInput{
		Name: "vultr-free-credit", Kind: core.CloudProviderFake, Credentials: []byte("vultr-key-9999"), Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	pool := &core.MachinePool{
		Name: "vultr-ci-hourly", ProviderID: prov.ID, BootstrapMode: core.BootstrapStandaloneRunner,
		Roles: core.MachinePoolRoles{Runner: true}, Region: "ewr", Arch: "amd64", InstanceType: "vc2-4c-8gb",
		BillingUnit: core.BillingHour, ReusePolicy: core.ReuseSameOrgHourly, MaxInstances: 2, Enabled: true,
	}
	if err := mm.CreatePool(ctx, pool); err != nil {
		t.Fatal(err)
	}

	// Org creates two profiles: auto (free first) and vm (always cloud VM).
	autoProf := &core.RunnerProfile{
		Name: "berth-auto", MatchLabels: []string{"self-hosted", "berth"}, PoolIDs: []string{pool.ID},
		ExecutionMode: core.RunnerModeAuto, CPUMilli: 2000, MemoryMB: 2048, TimeoutMinutes: 30, CacheEnabled: true, Enabled: true,
	}
	if err := rm.CreateProfile(ctx, orgID, autoProf); err != nil {
		t.Fatal(err)
	}
	vmProf := &core.RunnerProfile{
		Name: "berth-vm", MatchLabels: []string{"self-hosted", "berth", "vm"}, PoolIDs: []string{pool.ID},
		ExecutionMode: core.RunnerModeVM, CPUMilli: 4000, MemoryMB: 4096, TimeoutMinutes: 30, CacheEnabled: true, Enabled: true,
	}
	if err := rm.CreateProfile(ctx, orgID, vmProf); err != nil {
		t.Fatal(err)
	}

	// 1. Non-Docker job -> lands on Tier 1a free gVisor sandbox ($0, zero cloud VMs created!).
	err = rm.HandleWorkflowJob(ctx, orgID, github.WorkflowJobEvent{
		Action: "queued", InstallationID: 1, RepoID: 10, RepoFullName: "acme/web", IsPrivate: true,
		RunID: 100, JobID: 1001, Labels: []string{"self-hosted", "berth", "linux", "x64"},
	})
	if err != nil {
		t.Fatalf("job 1001 queued: %v", err)
	}
	rm.Wait()
	j1, err := db.Org(orgID).RunnerJobByGitHubID(ctx, 1001)
	if err != nil || j1.TierUsed != "static_free" || j1.ExecutionMode != core.RunnerModeSandbox || j1.NodeID != "nod_free_sbx" || j1.Status != core.RunnerJobCompleted {
		t.Fatalf("job 1001 unexpected: %+v err=%v", j1, err)
	}
	if fp.Creates.Load() != 0 {
		t.Fatalf("expected 0 cloud VMs for Tier 1a job, got %d", fp.Creates.Load())
	}

	// 2. Docker job -> lands on Tier 1b free dedicated CI static host ($0, full Docker compatible!).
	err = rm.HandleWorkflowJob(ctx, orgID, github.WorkflowJobEvent{
		Action: "queued", InstallationID: 1, RepoID: 10, RepoFullName: "acme/web", IsPrivate: true,
		RunID: 101, JobID: 1002, Labels: []string{"self-hosted", "berth", "docker"},
	})
	if err != nil {
		t.Fatalf("job 1002 queued: %v", err)
	}
	rm.Wait()
	j2, err := db.Org(orgID).RunnerJobByGitHubID(ctx, 1002)
	if err != nil || j2.TierUsed != "static_free" || j2.ExecutionMode != core.RunnerModeDedicatedCI || j2.NodeID != "nod_free_dedci" {
		t.Fatalf("job 1002 unexpected: %+v err=%v", j2, err)
	}

	// 3. Explicit VM job -> provisions Tier 2 Vultr same_org_hourly standalone VM.
	err = rm.HandleWorkflowJob(ctx, orgID, github.WorkflowJobEvent{
		Action: "queued", InstallationID: 1, RepoID: 10, RepoFullName: "acme/web", IsPrivate: true,
		RunID: 102, JobID: 1003, Labels: []string{"self-hosted", "berth", "vm"},
	})
	if err != nil {
		t.Fatalf("job 1003 queued: %v", err)
	}
	j3, _ := db.Org(orgID).RunnerJobByGitHubID(ctx, 1003)
	if j3.TierUsed != "elastic_vm" || j3.MachineID == "" {
		t.Fatalf("job 1003 expected elastic_vm, got %+v", j3)
	}
	// VM boots and exchanges bootstrap token -> gets JIT config for j3 + runner_token!
	m3, _ := db.System().Machine(ctx, j3.MachineID)
	var bootTok string
	for _, line := range strings.Split(fp.UserData[m3.ProviderInstanceID], "\n") {
		if strings.HasPrefix(line, "BOOT_TOKEN='") {
			bootTok = strings.TrimSuffix(strings.TrimPrefix(line, "BOOT_TOKEN='"), "'")
		}
	}
	ex, err := mm.ExchangeBootstrapToken(ctx, bootTok)
	if err != nil || ex.InitialJob == nil || ex.InitialJob.JobID != j3.LeaseID || ex.InitialJob.CacheToken == "" {
		t.Fatalf("VM bootstrap exchange unexpected: %+v err=%v", ex, err)
	}
	// VM completes j3 after 4 minutes (GitHub confirms j3 ran on this lease).
	if err := rm.HandleWorkflowJob(ctx, orgID, github.WorkflowJobEvent{
		Action: "in_progress", InstallationID: 1, RepoID: 10, RepoFullName: "acme/web", IsPrivate: true,
		RunID: 102, JobID: 1003, Labels: []string{"self-hosted", "berth", "vm"}, RunnerName: "berth-" + j3.LeaseID,
	}); err != nil {
		t.Fatalf("job 1003 in_progress: %v", err)
	}
	t4 := clock.Load().Add(4 * time.Minute)
	clock.Store(&t4)
	if err := rm.CompleteJobFromMachine(ctx, ex.RunnerToken, ex.InitialJob.JobID, "completed"); err != nil {
		t.Fatalf("CompleteJobFromMachine: %v", err)
	}

	// 4. Second VM job for SAME org reuses the warm Vultr hourly VM ($0 extra cost, 0 cold start!).
	err = rm.HandleWorkflowJob(ctx, orgID, github.WorkflowJobEvent{
		Action: "queued", InstallationID: 1, RepoID: 11, RepoFullName: "acme/api", IsPrivate: true,
		RunID: 103, JobID: 1004, Labels: []string{"self-hosted", "berth", "vm"},
	})
	if err != nil {
		t.Fatalf("job 1004 queued: %v", err)
	}
	j4, _ := db.Org(orgID).RunnerJobByGitHubID(ctx, 1004)
	if j4.TierUsed != "hourly_reuse" || j4.MachineID != j3.MachineID {
		t.Fatalf("expected hourly_reuse on %s, got %+v", j3.MachineID, j4)
	}
	claim, err := rm.ClaimJobForMachine(ctx, ex.RunnerToken)
	if err != nil || claim.Action != "run" || claim.Job == nil || claim.Job.JobID != j4.LeaseID {
		t.Fatalf("expected VM to claim j4: %+v err=%v", claim, err)
	}
	if err := rm.HandleWorkflowJob(ctx, orgID, github.WorkflowJobEvent{
		Action: "in_progress", InstallationID: 1, RepoID: 11, RepoFullName: "acme/api", IsPrivate: true,
		RunID: 103, JobID: 1004, Labels: []string{"self-hosted", "berth", "vm"}, RunnerName: "berth-" + j4.LeaseID,
	}); err != nil {
		t.Fatalf("job 1004 in_progress: %v", err)
	}
	if err := rm.CompleteJobFromMachine(ctx, ex.RunnerToken, claim.Job.JobID, "completed"); err != nil {
		t.Fatal(err)
	}
	// Idle at minute 15 -> VM waits for more jobs inside paid hour.
	t15 := clock.Load().Add(11 * time.Minute)
	clock.Store(&t15)
	claimWait, err := rm.ClaimJobForMachine(ctx, ex.RunnerToken)
	if err != nil || claimWait.Action != "wait" {
		t.Fatalf("expected wait at minute 15, got %+v err=%v", claimWait, err)
	}
	// Near hourly boundary (minute 56) -> VM told to shutdown and cloud instance deleted!
	t56 := time.Date(2026, 12, 9, 12, 56, 0, 0, time.UTC)
	clock.Store(&t56)
	claimStop, err := rm.ClaimJobForMachine(ctx, ex.RunnerToken)
	if err != nil || claimStop.Action != "shutdown" || fp.Deletes.Load() != 1 {
		t.Fatalf("expected shutdown at minute 56, got %+v deletes=%d err=%v", claimStop, fp.Deletes.Load(), err)
	}
}

func TestHardRule7RejectsPublicAndForkPRs(t *testing.T) {
	db, rm, _, _, fgh, _, _, _, orgID := setupRunnerEnv(t)
	ctx := context.Background()

	prof := &core.RunnerProfile{
		Name: "strict-private", MatchLabels: []string{"self-hosted", "berth"},
		ExecutionMode: core.RunnerModeAuto, AllowPublicRepos: false, AllowForkPRs: false, Enabled: true,
	}
	if err := rm.CreateProfile(ctx, orgID, prof); err != nil {
		t.Fatal(err)
	}

	// Public repo must be rejected.
	if err := rm.HandleWorkflowJob(ctx, orgID, github.WorkflowJobEvent{
		Action: "queued", InstallationID: 1, RepoID: 50, RepoFullName: "acme/oss", IsPrivate: false,
		RunID: 500, JobID: 5001, Labels: []string{"self-hosted", "berth"},
	}); err != nil {
		t.Fatal(err)
	}
	j1, err := db.Org(orgID).RunnerJobByGitHubID(ctx, 5001)
	if err != nil || j1.Status != core.RunnerJobRejected {
		t.Fatalf("expected public repo rejected, got %+v err=%v", j1, err)
	}

	// Enable public repos but keep AllowForkPRs=false -> fork PR must still be rejected!
	prof.AllowPublicRepos = true
	if err := rm.UpdateProfile(ctx, orgID, prof); err != nil {
		t.Fatal(err)
	}
	fgh.isFork = true
	if err := rm.HandleWorkflowJob(ctx, orgID, github.WorkflowJobEvent{
		Action: "queued", InstallationID: 1, RepoID: 50, RepoFullName: "acme/oss", IsPrivate: false,
		RunID: 501, JobID: 5002, Labels: []string{"self-hosted", "berth"},
	}); err != nil {
		t.Fatal(err)
	}
	j2, err := db.Org(orgID).RunnerJobByGitHubID(ctx, 5002)
	if err != nil || j2.Status != core.RunnerJobRejected || !j2.IsForkPR {
		t.Fatalf("expected fork PR rejected, got %+v err=%v", j2, err)
	}
}

func TestCacheProxyIsolationAndReadOnlyEnforcement(t *testing.T) {
	_, _, _, _, _, _, cache, clock, orgID := setupRunnerEnv(t)
	exp := clock.Load().Add(time.Hour)

	tokRW := cache.MintToken(orgID, 42, false, exp)
	tokRO := cache.MintToken(orgID, 42, true, exp)
	tokOtherOrg := cache.MintToken("org_other", 42, false, exp)

	// 1. Reserve -> Upload -> Commit with RW token.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/_apis/artifactcache/caches", strings.NewReader(`{"key":"go-mod-v1","version":"abc"}`))
	req.Header.Set("Authorization", "Bearer "+tokRW)
	cache.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("reserve status=%d body=%s", rec.Code, rec.Body.String())
	}
	var res struct{ CacheID int64 `json:"cacheId"` }
	_ = json.Unmarshal(rec.Body.Bytes(), &res)

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPatch, "/_apis/artifactcache/caches/1", bytes.NewReader([]byte("cached-tar-bytes")))
	req.Header.Set("Authorization", "Bearer "+tokRW)
	cache.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("upload status=%d", rec.Code)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/_apis/artifactcache/caches/1", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+tokRW)
	cache.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("commit status=%d", rec.Code)
	}

	// 2. Read-only PR token can READ & download, but gets 403 on write!
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/_apis/artifactcache/cache?keys=go-mod-v1&version=abc", nil)
	req.Header.Set("Authorization", "Bearer "+tokRO)
	cache.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("RO lookup status=%d", rec.Code)
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/blobs/1", nil)
	req.Header.Set("Authorization", "Bearer "+tokRO)
	cache.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "cached-tar-bytes" {
		t.Fatalf("RO download status=%d body=%q", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/_apis/artifactcache/caches", strings.NewReader(`{"key":"poison","version":"abc"}`))
	req.Header.Set("Authorization", "Bearer "+tokRO)
	cache.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("RO reserve must be 403, got %d", rec.Code)
	}

	// 3. Different org gets 204 on lookup and 404 on blob download (zero cross-tenant leak!).
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/_apis/artifactcache/cache?keys=go-mod-v1&version=abc", nil)
	req.Header.Set("Authorization", "Bearer "+tokOtherOrg)
	cache.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("cross-org lookup must be 204, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/blobs/1", nil)
	req.Header.Set("Authorization", "Bearer "+tokOtherOrg)
	cache.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-org download must be 404, got %d", rec.Code)
	}
}

func TestCacheProxyPersistenceTTLAndEviction(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	signKey := []byte("cache-persist-test-key-32bytes!!")

	cp, err := ghrunner.NewCacheProxy(dir, signKey, clock)
	if err != nil {
		t.Fatal(err)
	}
	tok := cp.MintToken("org_a", 7, false, now.Add(24*time.Hour))

	putBlob := func(p *ghrunner.CacheProxy, key, body string) int64 {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/_apis/artifactcache/caches", strings.NewReader(`{"key":"`+key+`","version":"v1"}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		p.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("reserve %s: %d %s", key, rec.Code, rec.Body.String())
		}
		var out struct{ CacheID int64 `json:"cacheId"` }
		_ = json.Unmarshal(rec.Body.Bytes(), &out)

		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodPatch, "/_apis/artifactcache/caches/"+strconv.FormatInt(out.CacheID, 10), strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		p.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("upload %s: %d", key, rec.Code)
		}

		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodPost, "/_apis/artifactcache/caches/"+strconv.FormatInt(out.CacheID, 10), strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		p.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("commit %s: %d", key, rec.Code)
		}
		return out.CacheID
	}

	id1 := putBlob(cp, "k1", "1111111111") // 10 bytes
	now = now.Add(time.Minute)
	id2 := putBlob(cp, "k2", "2222222222") // 10 bytes

	// Plant an orphan blob on disk to verify startup cleanup.
	orphan := filepath.Join(dir, "cache-999.bin")
	if err := os.WriteFile(orphan, []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Simulate panel restart: reload index from disk.
	cp2, err := ghrunner.NewCacheProxy(dir, signKey, clock)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("expected orphan blob cleaned on startup")
	}
	// Verify k1 survives restart and updates LastAccessedAt on download.
	now = now.Add(time.Minute)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/blobs/"+strconv.FormatInt(id1, 10), nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	cp2.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "1111111111" {
		t.Fatalf("reloaded k1 download failed: %d %q", rec.Code, rec.Body.String())
	}

	// Enforce 15-byte cap -> LRU should evict k2 (older access) and keep k1!
	cp2.SetMaxTotalBytes(15)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/blobs/"+strconv.FormatInt(id2, 10), nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	cp2.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected LRU-evicted k2 to be 404, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/blobs/"+strconv.FormatInt(id1, 10), nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	cp2.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected recently-accessed k1 to remain, got %d", rec.Code)
	}

	// Advance past 7-day TTL -> Sweep deletes k1 and its blob file.
	now = now.Add(8 * 24 * time.Hour)
	if removed := cp2.Sweep(); removed == 0 {
		t.Fatalf("expected Sweep to remove expired entry")
	}
	if _, err := os.Stat(filepath.Join(dir, "cache-1.bin")); !os.IsNotExist(err) {
		t.Fatalf("expected expired blob file removed from disk")
	}
}

func TestCacheProxySignedDownloadContentRangeAndDuplicateReserve(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	cp, err := ghrunner.NewCacheProxy(dir, []byte("sign-key-32-bytes-for-cache-test"), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	cp.SetBaseURL(func() string { return "https://panel.berth.test" })
	tok := cp.MintToken("org_a", 99, false, now.Add(time.Hour))

	// Reserve entry.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/_apis/artifactcache/caches", strings.NewReader(`{"key":"npm-lock-1","version":"v1"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	cp.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("reserve: %d %s", rec.Code, rec.Body.String())
	}
	var res struct{ CacheID int64 `json:"cacheId"` }
	_ = json.Unmarshal(rec.Body.Bytes(), &res)

	// Duplicate reserve for same (org, repo, key, version) returns 409 Conflict.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/_apis/artifactcache/caches", strings.NewReader(`{"key":"npm-lock-1","version":"v1"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	cp.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on duplicate reserve, got %d", rec.Code)
	}

	// Out-of-order Content-Range uploads via WriteAt: chunk 2 (bytes 5-9) before chunk 1 (bytes 0-4).
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPatch, "/_apis/artifactcache/caches/"+strconv.FormatInt(res.CacheID, 10), strings.NewReader("WORLD"))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Range", "bytes 5-9/*")
	cp.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("chunk 2 upload: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPatch, "/_apis/artifactcache/caches/"+strconv.FormatInt(res.CacheID, 10), strings.NewReader("HELLO"))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Range", "bytes 0-4/*")
	cp.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("chunk 1 upload: %d %s", rec.Code, rec.Body.String())
	}

	// Commit.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/_apis/artifactcache/caches/"+strconv.FormatInt(res.CacheID, 10), strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	cp.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("commit: %d", rec.Code)
	}

	// Lookup returns signed archiveLocation rooted at configured panelURL.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/_apis/artifactcache/cache?keys=npm-lock-1&version=v1", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	cp.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("lookup: %d", rec.Code)
	}
	var lookup struct {
		ArchiveLocation string `json:"archiveLocation"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &lookup)
	if !strings.HasPrefix(lookup.ArchiveLocation, "https://panel.berth.test/api/v1/internal/runner/cache/blobs/") || !strings.Contains(lookup.ArchiveLocation, "?sig=") {
		t.Fatalf("unexpected archiveLocation: %q", lookup.ArchiveLocation)
	}

	// Download via ?sig= WITHOUT Authorization header (matching real @actions/cache client).
	blobPath := strings.TrimPrefix(lookup.ArchiveLocation, "https://panel.berth.test/api/v1/internal/runner/cache")
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, blobPath, nil)
	cp.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "HELLOWORLD" {
		t.Fatalf("signed download failed: %d %q", rec.Code, rec.Body.String())
	}
}
