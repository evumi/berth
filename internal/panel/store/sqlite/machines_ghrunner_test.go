package sqlite

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func addRunnerCrossTenantCases(t *testing.T, db *DB, a, b *graph, cases map[string]func(t *testing.T)) {
	ctx := context.Background()
	sa := db.Org(a.org.ID)
	sb := db.Org(b.org.ID)

	notFound := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	}

	prof := &core.RunnerProfile{
		ID:             "rpf_alpha",
		Name:           "default-free",
		MatchLabels:    []string{"self-hosted", "berth"},
		PoolIDs:        []string{"mpl_1"},
		ExecutionMode:  core.RunnerModeAuto,
		CPUMilli:       2000,
		MemoryMB:       2048,
		TimeoutMinutes: 60,
		CacheEnabled:   true,
		Enabled:        true,
	}
	must(t, sa.CreateRunnerProfile(ctx, prof))

	job := &core.RunnerJob{
		ID:                   "rjb_alpha",
		ProfileID:            prof.ID,
		GitHubInstallationID: 100,
		GitHubRepoID:         200,
		GitHubRepoFullName:   "acme/app",
		GitHubRunID:          300,
		GitHubJobID:          400123,
		IsPrivate:            true,
		Labels:               []string{"self-hosted", "berth"},
		Status:               core.RunnerJobQueued,
		ExecutionMode:        core.RunnerModeAuto,
	}
	must(t, sa.CreateRunnerJob(ctx, job))

	cases["CreateRunnerProfile"] = func(t *testing.T) {
		p := &core.RunnerProfile{OrgID: a.org.ID, Name: "bravo-prof", MatchLabels: []string{"self-hosted"}, ExecutionMode: core.RunnerModeAuto, CPUMilli: 1000, MemoryMB: 1024, TimeoutMinutes: 30, Enabled: true}
		must(t, sb.CreateRunnerProfile(ctx, p))
		if p.OrgID != b.org.ID {
			t.Fatalf("CreateRunnerProfile kept caller org %s", p.OrgID)
		}
		if _, err := sa.RunnerProfile(ctx, p.ID); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("org B profile leaked into org A: %v", err)
		}
		// Taking over A's profile ID must fail.
		hijack := &core.RunnerProfile{ID: prof.ID, Name: "hijack", MatchLabels: []string{"x"}, ExecutionMode: core.RunnerModeAuto, CPUMilli: 1000, MemoryMB: 1024, TimeoutMinutes: 30}
		if err := sb.CreateRunnerProfile(ctx, hijack); err == nil {
			t.Fatal("expected conflict creating duplicate profile id")
		}
	}
	cases["UpdateRunnerProfile"] = func(t *testing.T) {
		upd := *prof
		upd.Name = "evil"
		notFound(t, sb.UpdateRunnerProfile(ctx, &upd))
	}
	cases["RunnerProfile"] = func(t *testing.T) { _, err := sb.RunnerProfile(ctx, prof.ID); notFound(t, err) }
	cases["ListRunnerProfiles"] = func(t *testing.T) {
		list, err := sb.ListRunnerProfiles(ctx)
		must(t, err)
		for _, item := range list {
			if item.OrgID == a.org.ID || item.ID == prof.ID {
				t.Fatalf("org B listed org A profile: %+v", item)
			}
		}
	}
	cases["DeleteRunnerProfile"] = func(t *testing.T) {
		notFound(t, sb.DeleteRunnerProfile(ctx, prof.ID))
		if _, err := sa.RunnerProfile(ctx, prof.ID); err != nil {
			t.Fatalf("cross-org delete removed org A profile: %v", err)
		}
	}
	cases["CreateRunnerJob"] = func(t *testing.T) {
		j := &core.RunnerJob{OrgID: a.org.ID, ProfileID: "p", GitHubInstallationID: 2, GitHubRepoID: 3, GitHubRepoFullName: "bravo/repo", GitHubRunID: 4, GitHubJobID: 555001, Status: core.RunnerJobQueued, ExecutionMode: core.RunnerModeAuto}
		must(t, sb.CreateRunnerJob(ctx, j))
		if j.OrgID != b.org.ID {
			t.Fatalf("CreateRunnerJob kept caller org %s", j.OrgID)
		}
		if _, err := sa.RunnerJob(ctx, j.ID); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("org B job leaked into org A: %v", err)
		}
	}
	cases["RunnerJob"] = func(t *testing.T) { _, err := sb.RunnerJob(ctx, job.ID); notFound(t, err) }
	cases["RunnerJobByGitHubID"] = func(t *testing.T) { _, err := sb.RunnerJobByGitHubID(ctx, job.GitHubJobID); notFound(t, err) }
	cases["ListRunnerJobs"] = func(t *testing.T) {
		list, err := sb.ListRunnerJobs(ctx, "", 50)
		must(t, err)
		for _, item := range list {
			if item.OrgID == a.org.ID || item.ID == job.ID {
				t.Fatalf("org B listed org A job: %+v", item)
			}
		}
	}
	cases["RunnerJobByLease"] = func(t *testing.T) {
		lease := "mls_alpha"
		must(t, sa.UpdateRunnerJobState(ctx, job.ID, store.RunnerJobUpdate{Status: core.RunnerJobRunning, LeaseID: &lease}))
		if got, err := sa.RunnerJobByLease(ctx, lease); err != nil || got.ID != job.ID {
			t.Fatalf("owner lookup = %+v, %v", got, err)
		}
		_, err := sb.RunnerJobByLease(ctx, lease)
		notFound(t, err)
	}
	cases["UpdateRunnerJobState"] = func(t *testing.T) {
		notFound(t, sb.UpdateRunnerJobState(ctx, job.ID, store.RunnerJobUpdate{Status: core.RunnerJobCancelled}))
	}
}

func TestMachinesAndLeasesStore(t *testing.T) {
	db := openTest(t)
	ctx := context.Background()
	sys := db.System()

	prov := &core.CloudProvider{
		Name:                  "gcp-main",
		Kind:                  core.CloudProviderGCP,
		ConfigJSON:            `{"project_id":"demo-proj"}`,
		CredentialsCiphertext: []byte("ct"),
		CredentialsNonce:      []byte("nonce"),
		CredentialsLast4:      "9a8b",
		MaxInstances:          8,
		MaxCreatesPerHour:     20,
		Enabled:               true,
	}
	must(t, sys.CreateCloudProvider(ctx, prov))
	gotProv, err := sys.CloudProvider(ctx, prov.ID)
	if err != nil || gotProv.Name != "gcp-main" || gotProv.CredentialsLast4 != "9a8b" {
		t.Fatalf("CloudProvider mismatch: %+v, err=%v", gotProv, err)
	}

	pool := &core.MachinePool{
		Name:               "vultr-hourly-runners",
		ProviderID:         prov.ID,
		BootstrapMode:      core.BootstrapStandaloneRunner,
		Roles:              core.MachinePoolRoles{Runner: true},
		Region:             "ewr",
		Arch:               "amd64",
		InstanceType:       "vc2-4c-8gb",
		ImageRef:           "snap-123",
		BillingUnit:        core.BillingHour,
		CostTier:           10,
		HourlyCostCents:    7,
		MaxInstances:       4,
		IdleTTLSeconds:     300,
		MaxLifetimeSeconds: 21600,
		BootTimeoutSeconds: 300,
		ReusePolicy:        core.ReuseSameOrgHourly,
		Enabled:            true,
	}
	must(t, sys.CreateMachinePool(ctx, pool))

	bootHash := sha256.Sum256([]byte("boot-secret-1"))
	runnerHash := sha256.Sum256([]byte("runner-secret-1"))
	baseNow := time.Now().UTC().Truncate(time.Second)
	m := &core.MachineInstance{
		PoolID:             pool.ID,
		ProviderID:         prov.ID,
		Name:               "berth-mch-1",
		Region:             "ewr",
		Arch:               "amd64",
		State:              core.MachineBooting,
		BootstrapMode:      core.BootstrapStandaloneRunner,
		ReusePolicy:        core.ReuseSameOrgHourly,
		BoundOrgID:         "org_a",
		BootstrapTokenHash: bootHash[:],
		BootstrapExpiresAt: baseNow.Add(3 * time.Minute),
		RunnerTokenHash:    runnerHash[:],
		CreatedAt:          baseNow,
		ExpiresAt:          baseNow.Add(6 * time.Hour),
	}
	must(t, sys.CreateMachine(ctx, m))

	consumed, err := sys.ConsumeBootstrapToken(ctx, bootHash[:], baseNow.Add(time.Minute))
	if err != nil || consumed.ID != m.ID {
		t.Fatalf("ConsumeBootstrapToken first call: %+v, err=%v", consumed, err)
	}
	if _, err := sys.ConsumeBootstrapToken(ctx, bootHash[:], baseNow.Add(time.Minute)); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("expected ErrNotFound on second bootstrap consume, got %v", err)
	}

	if err := sys.TransitionMachineState(ctx, m.ID, core.MachineIntent, core.MachineReady, store.MachineUpdate{}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("expected ErrConflict on wrong CAS state, got %v", err)
	}
	readyAt := baseNow.Add(40 * time.Second)
	must(t, sys.TransitionMachineState(ctx, m.ID, core.MachineBooting, core.MachineReady, store.MachineUpdate{ReadyAt: &readyAt}))

	// Same-org hourly reuse: found for org_a with plenty of hour left, NOT found for org_b or near hourly boundary!
	reusable, err := sys.FindReusableHourlyMachine(ctx, []string{pool.ID}, "org_a", baseNow.Add(10*time.Minute), 10*time.Minute)
	if err != nil || reusable.ID != m.ID {
		t.Fatalf("FindReusableHourlyMachine org_a: %+v, err=%v", reusable, err)
	}
	if _, err := sys.FindReusableHourlyMachine(ctx, []string{pool.ID}, "org_b", baseNow.Add(10*time.Minute), 10*time.Minute); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for different org_b on same_org_hourly VM, got %v", err)
	}
	if _, err := sys.FindReusableHourlyMachine(ctx, []string{pool.ID}, "org_a", baseNow.Add(56*time.Minute), 10*time.Minute); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("expected ErrNotFound near hourly boundary, got %v", err)
	}

	lease := &core.MachineLease{
		MachineID:   m.ID,
		PoolID:      pool.ID,
		Consumer:    "github_runner",
		ConsumerRef: "rjb_1",
		OrgID:       "org_a",
		AcquiredAt:  baseNow.Add(11 * time.Minute),
		ExpiresAt:   baseNow.Add(40 * time.Minute),
	}
	must(t, sys.CreateMachineLease(ctx, lease))
	if _, err := sys.FindReusableHourlyMachine(ctx, []string{pool.ID}, "org_a", baseNow.Add(12*time.Minute), 10*time.Minute); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("expected leased machine to be excluded from reuse, got %v", err)
	}
	must(t, sys.ReleaseMachineLease(ctx, lease.ID, "completed", baseNow.Add(15*time.Minute)))
	if _, err := sys.FindReusableHourlyMachine(ctx, []string{pool.ID}, "org_a", baseNow.Add(16*time.Minute), 10*time.Minute); err != nil {
		t.Fatalf("expected machine reusable after lease release, got %v", err)
	}
}

func TestNodeAndJoinTokenComputeExtensions(t *testing.T) {
	db := openTest(t)
	ctx := context.Background()
	sys := db.System()

	workerFalse := false
	tokHash := sha256.Sum256([]byte("join-1"))
	jt := &core.JoinToken{
		TokenHash:   tokHash[:],
		Worker:      &workerFalse,
		Builder:     true,
		Runner:      true,
		DedicatedCI: true,
		Ephemeral:   true,
		MachineID:   "mch_123",
		Region:      "us-west1",
		CostTier:    10,
		ExpiresAt:   time.Now().Add(time.Hour),
		CreatedBy:   "system",
	}
	must(t, sys.CreateJoinToken(ctx, jt))
	used, err := sys.UseJoinToken(ctx, tokHash[:], time.Now())
	must(t, err)
	if used.Worker == nil || *used.Worker || !used.Builder || !used.Runner || !used.DedicatedCI || !used.Ephemeral || used.MachineID != "mch_123" || used.Region != "us-west1" || used.CostTier != 10 {
		t.Fatalf("UseJoinToken fields mismatch: %+v", used)
	}

	n := &core.Node{
		ID:          "nod_test1",
		Name:        "free-ci-1",
		Status:      core.NodeOnline,
		Worker:      false,
		Builder:     true,
		Runner:      true,
		DedicatedCI: true,
		Ephemeral:   true,
		MachineID:   "mch_123",
		CostTier:    10,
		CertSerial:  "ser1",
	}
	must(t, sys.UpsertNode(ctx, n))
	n2 := *n
	n2.Runner = false
	n2.DedicatedCI = false
	n2.Ephemeral = false
	n2.MachineID = ""
	n2.CostTier = 99
	must(t, sys.UpsertNode(ctx, &n2))
	got, err := sys.Node(ctx, n.ID)
	must(t, err)
	if !got.Runner || !got.DedicatedCI || !got.Ephemeral || got.MachineID != "mch_123" || got.CostTier != 10 {
		t.Fatalf("UpsertNode clobbered compute columns: %+v", got)
	}

	must(t, sys.SetNodeCompute(ctx, n.ID, store.NodeCompute{Runner: true, DedicatedCI: false, CostTier: 0}))
	got, _ = sys.Node(ctx, n.ID)
	if !got.Runner || got.DedicatedCI || got.CostTier != 0 {
		t.Fatalf("SetNodeCompute did not persist: %+v", got)
	}
}

// A finished job is history: nothing that was still working on it may change it.
func TestFinishedRunnerJobNeverChanges(t *testing.T) {
	db := openTest(t)
	ctx := context.Background()
	must(t, db.System().CreateUser(ctx, &core.User{ID: "usr_1", Email: "a@example.com", PasswordHash: "x"}))
	must(t, db.System().CreateOrg(ctx, &core.Org{ID: "org_a", Name: "A", Slug: "orga01"}, "usr_1", &core.OrgKey{OrgID: "org_a", KEKVersion: 1, WrappedDEK: []byte("k")}))
	os := db.Org("org_a")
	job := &core.RunnerJob{ProfileID: "p", GitHubInstallationID: 1, GitHubRepoID: 2, GitHubRepoFullName: "acme/app",
		GitHubRunID: 3, GitHubJobID: 4, Status: core.RunnerJobQueued, ExecutionMode: core.RunnerModeAuto}
	must(t, os.CreateRunnerJob(ctx, job))
	for _, final := range []core.RunnerJobStatus{core.RunnerJobCompleted, core.RunnerJobFailed, core.RunnerJobCancelled, core.RunnerJobRejected} {
		job.ID, job.GitHubJobID, job.Status = "rjb_"+string(final), job.GitHubJobID+1, final
		must(t, os.CreateRunnerJob(ctx, job))
		lease := "mls_late"
		err := os.UpdateRunnerJobState(ctx, job.ID, store.RunnerJobUpdate{Status: core.RunnerJobQueued, LeaseID: &lease})
		got, gerr := os.RunnerJob(ctx, job.ID)
		if !errors.Is(err, core.ErrConflict) || gerr != nil || got.Status != final || got.LeaseID != "" {
			t.Fatalf("%s: err = %v, job = %+v", final, err, got)
		}
	}
}
