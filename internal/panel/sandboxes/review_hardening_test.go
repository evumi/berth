package sandboxes

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/sandboxtoken"
)

func TestProjectScopedCreateBlocksCustomTemplateAndCrossProjectSnapshot(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.st.projects["prj_a"] = &core.Project{ID: "prj_a", OrgID: "org_a", Name: "Alpha"}
	f.st.projects["prj_b"] = &core.Project{ID: "prj_b", OrgID: "org_a", Name: "Beta"}

	tplID := ids.New(ids.SandboxTemplate)
	tpl := &core.CustomSandboxTemplate{
		ID:          tplID,
		OrgID:       "org_a",
		Name:        "my-tpl",
		Image:       "alpine:3.21",
		NetworkMode: core.SandboxNetworkIsolated,
		CPUMilli:    500,
		MemoryMB:    256,
		DiskMB:      256,
		CreatedAt:   f.now,
		UpdatedAt:   f.now,
	}
	if err := f.st.Org("org_a").CreateSandboxTemplate(ctx, tpl); err != nil {
		t.Fatal(err)
	}

	// Project-scoped create must reject org-level custom templates with 404.
	_, err := f.mgr.Create(WithProjectScope(ctx, "prj_a"), "org_a", "usr_1", CreateInput{
		ProjectID:     "prj_a",
		ProjectScoped: true,
		Template:      tplID,
	})
	if !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("project-scoped custom template err = %v, want core.ErrNotFound", err)
	}

	// Snapshot created from prj_b (or org-level without project) must return 404 to prj_a.
	f.st.snapshots["sbs_otherproj"] = &core.SandboxSnapshot{
		ID:         "sbs_otherproj",
		OrgID:      "org_a",
		ProjectID:  "prj_b",
		Name:       "beta-snap",
		StorageKey: "berth/sbs_otherproj.tar.gz",
		CreatedAt:  f.now,
	}
	f.st.snapshots["sbs_orgwide"] = &core.SandboxSnapshot{
		ID:         "sbs_orgwide",
		OrgID:      "org_a",
		ProjectID:  "",
		Name:       "org-snap",
		StorageKey: "berth/sbs_orgwide.tar.gz",
		CreatedAt:  f.now,
	}
	for _, snapID := range []string{"sbs_otherproj", "sbs_orgwide"} {
		_, err := f.mgr.Create(WithProjectScope(ctx, "prj_a"), "org_a", "usr_1", CreateInput{
			ProjectID:      "prj_a",
			ProjectScoped:  true,
			Template:       "alpine",
			FromSnapshotID: snapID,
		})
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("project-scoped create from snapshot %s err = %v, want core.ErrNotFound", snapID, err)
		}
	}

	// Read-only + tmpfs + from_snapshot_id is rejected up front as invalid (422).
	f.st.snapshots["sbs_sameproj"] = &core.SandboxSnapshot{
		ID:         "sbs_sameproj",
		OrgID:      "org_a",
		ProjectID:  "prj_a",
		Name:       "alpha-snap",
		StorageKey: "berth/sbs_sameproj.tar.gz",
		CreatedAt:  f.now,
	}
	_, err = f.mgr.Create(WithProjectScope(ctx, "prj_a"), "org_a", "usr_1", CreateInput{
		ProjectID:      "prj_a",
		ProjectScoped:  true,
		Template:       "alpine",
		StorageMode:    core.SandboxStorageTmpfs,
		WorkspaceMode:  core.SandboxWorkspaceReadOnly,
		FromSnapshotID: "sbs_sameproj",
	})
	var vErr *InputError
	if !errors.As(err, &vErr) {
		t.Fatalf("read-only tmpfs + snapshot err = %v, want InputError", err)
	}
}

func TestTokenRevocationPersistsAcrossManagerRestartAndRejectsInvalidJTI(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	kr, err := sandboxtoken.NewEphemeralKeyRing()
	if err != nil {
		t.Fatal(err)
	}
	f.mgr.keyRing = kr

	sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "alpine"})
	if err != nil {
		t.Fatal(err)
	}

	// Issue two tokens.
	tok1, err := f.mgr.IssueToken(ctx, "org_a", "usr_1", sbx.ID, IssueTokenInput{TTLSeconds: 600})
	if err != nil {
		t.Fatal(err)
	}
	tok2, err := f.mgr.IssueToken(ctx, "org_a", "usr_1", sbx.ID, IssueTokenInput{TTLSeconds: 600})
	if err != nil {
		t.Fatal(err)
	}

	// Invalid JTI syntax is rejected.
	if _, err := f.mgr.RevokeTokens(ctx, "org_a", "usr_1", sbx.ID, "not-a-valid-jti", false); err == nil {
		t.Fatal("expected invalid JTI to be rejected")
	}

	// Revoke tok1 by JTI.
	if _, err := f.mgr.RevokeTokens(ctx, "org_a", "usr_1", sbx.ID, tok1.JTI, false); err != nil {
		t.Fatalf("RevokeTokens(jti): %v", err)
	}
	if _, err := f.mgr.AuthenticateBearer(ctx, tok1.Token); err == nil {
		t.Fatal("revoked tok1 should fail AuthenticateBearer")
	}
	if _, err := f.mgr.AuthenticateBearer(ctx, tok2.Token); err != nil {
		t.Fatalf("non-revoked tok2 should succeed, got %v", err)
	}

	// Simulate panel restart: brand new Manager with empty in-memory RevocationList, same Store + KeyRing.
	mgr2 := New(Config{
		Store:   f.st,
		Secrets: f.sec,
		Agents:  f.agents,
		Nodes:   f.picker,
		Quota:   f.quota,
		KeyRing: kr,
		Now:     func() time.Time { return f.now },
	})
	if _, err := mgr2.AuthenticateBearer(ctx, tok1.Token); err == nil {
		t.Fatal("revoked tok1 must remain revoked after Manager restart")
	}
	if _, err := mgr2.AuthenticateBearer(ctx, tok2.Token); err != nil {
		t.Fatalf("tok2 should still authenticate after Manager restart: %v", err)
	}

	// Revoke all (epoch bump) persists across a third Manager instance.
	epoch, err := mgr2.RevokeTokens(ctx, "org_a", "usr_1", sbx.ID, "", true)
	if err != nil || epoch < 2 {
		t.Fatalf("RevokeTokens(all) = (%d, %v), want epoch >= 2", epoch, err)
	}
	mgr3 := New(Config{
		Store:   f.st,
		Secrets: f.sec,
		Agents:  f.agents,
		Nodes:   f.picker,
		Quota:   f.quota,
		KeyRing: kr,
		Now:     func() time.Time { return f.now },
	})
	if _, err := mgr3.AuthenticateBearer(ctx, tok2.Token); err == nil {
		t.Fatal("epoch-revoked tok2 must remain rejected after restart")
	}

	// Expired JTI is pruned by ReapOnce.
	expiredJTI := ids.New(ids.SandboxToken)
	_ = f.st.System().RecordRevokedSandboxJTI(ctx, expiredJTI, "org_a", sbx.ID, f.now.Add(-time.Minute))
	mgr3.ReapOnce(ctx)
	active, _ := f.st.System().ListActiveRevokedSandboxJTIs(ctx, f.now)
	if _, exists := active[expiredJTI]; exists {
		t.Fatal("expected ReapOnce to prune expired JTI")
	}
}

func TestReconcileHelloPreservesPausedAndKeepsVolumeOnExitedPersistent(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// Seed a paused sandbox (container exists on node as exited) and a running volume sandbox (container disappeared).
	paused := &core.Sandbox{
		ID:          "sbx_paused1",
		OrgID:       "org_a",
		NodeID:      "node_1",
		ContainerID: "ctr_paused1",
		Status:      core.SandboxPaused,
		StorageMode: core.SandboxStorageVolume,
		CreatedAt:   f.now.Add(-10 * time.Minute),
	}
	volRunning := &core.Sandbox{
		ID:          "sbx_volrun1",
		OrgID:       "org_a",
		NodeID:      "node_1",
		ContainerID: "ctr_volrun1",
		Status:      core.SandboxRunning,
		StorageMode: core.SandboxStorageVolume,
		CreatedAt:   f.now.Add(-10 * time.Minute),
	}
	f.st.sandboxes[paused.ID] = paused
	f.st.sandboxes[volRunning.ID] = volRunning

	// Hello reports both containers as exited: paused container must be left intact,
	// whereas unexpected exited volume sandbox stops with KeepVolume=true.
	f.mgr.ReconcileHello(ctx, core.Node{ID: "node_1"}, &agentpb.Hello{
		SandboxesRunning: []*agentpb.RunningSandbox{
			{SandboxId: paused.ID, OrgId: "org_a", ContainerId: paused.ContainerID, State: "exited"},
			{SandboxId: volRunning.ID, OrgId: "org_a", ContainerId: volRunning.ContainerID, State: "exited"},
		},
	})

	// Paused sandbox container must NOT be stopped/destroyed.
	f.agents.mu.Lock()
	calls := append([]sentCall(nil), f.agents.calls...)
	f.agents.mu.Unlock()
	var sawPausedStop, sawVolKeepStop bool
	for _, c := range calls {
		if st := c.msg.GetStopSandbox(); st != nil {
			if st.GetSandboxId() == paused.ID {
				sawPausedStop = true
			}
			if st.GetSandboxId() == volRunning.ID && st.GetKeepVolume() {
				sawVolKeepStop = true
			}
		}
	}
	if sawPausedStop {
		t.Fatal("ReconcileHello must not destroy a paused sandbox's container")
	}
	if !sawVolKeepStop {
		t.Fatal("ReconcileHello should preserve volume (KeepVolume=true) when stopping disappeared volume sandbox")
	}
	if got := f.st.sandboxes[paused.ID].Status; got != core.SandboxPaused {
		t.Fatalf("paused sandbox status = %s, want paused", got)
	}
}

type fakeEgressAgent struct {
	*fakeAgent
	egressIso map[string]bool
}

func (a *fakeEgressAgent) SandboxEgressIsolation(nodeID string) bool { return a.egressIso[nodeID] }

func TestForkValidatesResourcesNetworkAndEgressIsolation(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	eg := &fakeEgressAgent{fakeAgent: f.agents, egressIso: map[string]bool{"node_1": false}}
	f.mgr.agents = eg

	src, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "alpine"})
	if err != nil {
		t.Fatal(err)
	}

	// Negative / out-of-range CPU is rejected.
	if _, err := f.mgr.Fork(ctx, "org_a", "usr_1", src.ID, ForkInput{CPUMilli: -100}); err == nil {
		t.Fatal("expected negative cpu_milli to be rejected on Fork")
	}
	// Invalid network_mode is rejected.
	if _, err := f.mgr.Fork(ctx, "org_a", "usr_1", src.ID, ForkInput{NetworkMode: "bogus"}); err == nil {
		t.Fatal("expected invalid network_mode to be rejected on Fork")
	}
	// Non-isolated network_mode without SandboxEgressIsolation capability is rejected.
	if _, err := f.mgr.Fork(ctx, "org_a", "usr_1", src.ID, ForkInput{NetworkMode: core.SandboxNetworkInternet}); err == nil {
		t.Fatal("expected Fork to fail closed when node lacks SandboxEgressIsolation")
	}
	// Invalid external_user_id (control char) is rejected.
	if _, err := f.mgr.Fork(ctx, "org_a", "usr_1", src.ID, ForkInput{ExternalUserID: "bad\nuser"}); err == nil {
		t.Fatal("expected control char in external_user_id to be rejected on Fork")
	}
	// Read-only workspace on tmpfs fork is rejected (requires volume staging).
	if _, err := f.mgr.Fork(ctx, "org_a", "usr_1", src.ID, ForkInput{
		StorageMode:   core.SandboxStorageTmpfs,
		WorkspaceMode: core.SandboxWorkspaceReadOnly,
	}); err == nil {
		t.Fatal("expected read-only tmpfs Fork to be rejected")
	}
}

func TestStartPersistsHardExpiresAtAndPreservesShortIdleTimeout(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{
		Template:           "alpine",
		StorageMode:        core.SandboxStorageVolume,
		LifecycleMode:      core.SandboxLifecycleEphemeral,
		IdleTimeoutSeconds: 120, // < 300
	})
	if err != nil {
		t.Fatal(err)
	}
	if sbx.IdleTimeoutSeconds != 120 {
		t.Fatalf("created idle_timeout_seconds = %d, want 120", sbx.IdleTimeoutSeconds)
	}

	if _, err := f.mgr.Stop(ctx, "org_a", "usr_1", sbx.ID); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	// Advance clock by 2 hours before Start.
	f.now = f.now.Add(2 * time.Hour)
	started, err := f.mgr.Start(ctx, "org_a", "usr_1", sbx.ID)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if started.IdleTimeoutSeconds != 120 {
		t.Fatalf("Start inflated idle_timeout_seconds to %d, want 120", started.IdleTimeoutSeconds)
	}
	wantHard := f.now.Add(core.MaxSandboxHardLifetime)
	if !started.HardExpiresAt.Equal(wantHard) {
		t.Fatalf("Start hard_expires_at = %v, want %v", started.HardExpiresAt, wantHard)
	}
	reloaded, err := f.st.Org("org_a").Sandbox(ctx, sbx.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.HardExpiresAt.Equal(wantHard) {
		t.Fatalf("persisted hard_expires_at = %v, want %v", reloaded.HardExpiresAt, wantHard)
	}
}

func TestMeteringRequeuesFailedDeltaAndCountsInitialNetworkBytes(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "alpine"})
	if err != nil {
		t.Fatal(err)
	}
	f.agents.usage = map[string]core.SandboxLiveUsage{
		"node_1:" + sbx.ID: {
			CPUMilli:   500,
			MemoryMB:   128,
			NetRxBytes: 4096,
			NetTxBytes: 8192,
		},
	}
	for range 3 {
		f.mgr.RecordPanelExecDelta(sbx.ID)
	}

	// Wrap store to fail the first InsertSandboxUsageSlice call.
	failOnce := true
	origStore := f.mgr.store
	f.mgr.store = &usageFailStoreWrapper{Store: origStore, failOnce: &failOnce}

	f.now = f.now.Add(60 * time.Second)
	f.mgr.SettleOnce(ctx)

	// Delta must have been re-queued, and no slice written yet.
	if len(f.st.usageSlices) != 0 {
		t.Fatalf("expected 0 slices after failed insert, got %d", len(f.st.usageSlices))
	}

	// Next settlement succeeds and includes both the re-queued exec count and initial net bytes.
	f.now = f.now.Add(60 * time.Second)
	f.mgr.SettleOnce(ctx)
	if len(f.st.usageSlices) != 1 {
		t.Fatalf("expected 1 usage slice after retry, got %d", len(f.st.usageSlices))
	}
	for _, sl := range f.st.usageSlices {
		if sl.ExecCount != 3 {
			t.Fatalf("slice ExecCount = %d, want 3 (re-queued)", sl.ExecCount)
		}
		if sl.NetRxBytes != 4096 || sl.NetTxBytes != 8192 {
			t.Fatalf("slice net bytes = (%d, %d), want (4096, 8192) on first observation", sl.NetRxBytes, sl.NetTxBytes)
		}
	}
}

type usageFailStoreWrapper struct {
	store.Store
	failOnce *bool
}

func (w *usageFailStoreWrapper) Org(orgID string) store.OrgStore {
	return &usageFailOrgWrapper{OrgStore: w.Store.Org(orgID), failOnce: w.failOnce}
}

func (w *usageFailStoreWrapper) Tx(_ context.Context, fn func(store.Store) error) error {
	return fn(w)
}

type usageFailOrgWrapper struct {
	store.OrgStore
	failOnce *bool
}

func (w *usageFailOrgWrapper) InsertSandboxUsageSlice(ctx context.Context, sl *core.SandboxUsageSlice) (bool, error) {
	if *w.failOnce {
		*w.failOnce = false
		return false, errors.New("simulated db error")
	}
	return w.OrgStore.InsertSandboxUsageSlice(ctx, sl)
}

func TestValidateEgressSecretsRejectsWildcardHosts(t *testing.T) {
	_, _, _, _, err := validateEgressSecrets([]core.SandboxEgressSecretInput{{
		Name:          "openai",
		TargetBaseURL: "https://*.openai.com/v1",
		HeaderName:    "Authorization",
		HeaderPrefix:  "Bearer ",
		Value:         "sk-test-1234",
	}})
	if err == nil || !strings.Contains(err.Error(), "concrete public domain") {
		t.Fatalf("expected wildcard rejection, got err=%v", err)
	}
}

type fakeCheckpointAgent struct {
	*fakeAgent
}

func (a *fakeCheckpointAgent) SandboxCheckpoint(string) bool { return true }

func TestCheckpointArchiveDeletedOnResumeStopAndSupersededPause(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	snapS3 := &fakeSnapS3{
		target: &SnapshotS3Target{
			Target:    &agentpb.S3Target{Endpoint: "https://s3.example", Bucket: "bkt", AccessKey: "ak", SecretKey: "sk"},
			KeyPrefix: "berth",
		},
	}
	f.mgr.snapshots = snapS3
	f.mgr.agents = &fakeCheckpointAgent{fakeAgent: f.agents}
	f.agents.sendFn = func(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		switch {
		case cmd.GetCreateSandbox() != nil:
			return &agentpb.CommandResult{
				Ok:     true,
				Result: &agentpb.CommandResult_CreateSandbox{CreateSandbox: &agentpb.CreateSandboxResult{ContainerId: "ctr_" + cmd.GetCreateSandbox().GetSandboxId()}},
			}, nil
		case cmd.GetStartSandbox() != nil:
			return &agentpb.CommandResult{
				Ok:     true,
				Result: &agentpb.CommandResult_StartSandbox{StartSandbox: &agentpb.StartSandboxResult{ContainerId: "ctr_" + cmd.GetStartSandbox().GetSpec().GetSandboxId()}},
			}, nil
		case cmd.GetPauseSandbox() != nil:
			p := cmd.GetPauseSandbox()
			return &agentpb.CommandResult{
				Ok: true,
				Result: &agentpb.CommandResult_PauseSandbox{PauseSandbox: &agentpb.PauseSandboxResult{
					CheckpointId: p.GetCheckpointId(),
					SizeBytes:    2048,
					Sha256:       "abcd",
					CpuSignature: "linux/amd64",
					Archived:     p.GetArchiveKey() != "",
				}},
			}, nil
		case cmd.GetResumeSandbox() != nil:
			return &agentpb.CommandResult{
				Ok: true,
				Result: &agentpb.CommandResult_ResumeSandbox{ResumeSandbox: &agentpb.ResumeSandboxResult{
					ContainerId:  "ctr_" + cmd.GetResumeSandbox().GetSandboxId(),
					RestoredMode: "memory",
				}},
			}, nil
		default:
			return &agentpb.CommandResult{Ok: true}, nil
		}
	}

	sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{
		Template:      "alpine",
		StorageMode:   core.SandboxStorageVolume,
		LifecycleMode: core.SandboxLifecyclePersistent,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Pause with ArchiveToS3=true, then Resume -> consumed S3 archive deleted and metadata cleared.
	paused1, err := f.mgr.Pause(ctx, "org_a", "usr_1", sbx.ID, PauseInput{ArchiveToS3: true})
	if err != nil {
		t.Fatalf("Pause #1: %v", err)
	}
	key1 := paused1.CheckpointKey
	if paused1.CheckpointState != core.SandboxCheckpointArchived || key1 == "" {
		t.Fatalf("expected archived checkpoint #1, got state=%s key=%q", paused1.CheckpointState, key1)
	}
	res1, err := f.mgr.Resume(ctx, "org_a", "usr_1", sbx.ID, ResumeInput{})
	if err != nil {
		t.Fatalf("Resume #1: %v", err)
	}
	if res1.Sandbox.CheckpointState != core.SandboxCheckpointNone || res1.Sandbox.CheckpointKey != "" || res1.Sandbox.CheckpointSizeBytes != 0 {
		t.Fatalf("expected cleared checkpoint metadata after resume, got %+v", res1.Sandbox)
	}

	// 2. Pause with ArchiveToS3=true, then Stop -> S3 archive deleted and metadata cleared.
	paused2, err := f.mgr.Pause(ctx, "org_a", "usr_1", sbx.ID, PauseInput{ArchiveToS3: true})
	if err != nil {
		t.Fatalf("Pause #2: %v", err)
	}
	key2 := paused2.CheckpointKey
	if key2 == "" {
		t.Fatal("expected archived checkpoint #2 key")
	}
	if _, err := f.mgr.Stop(ctx, "org_a", "usr_1", sbx.ID); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	// 3. Start, seed a stale CheckpointKey on the running row, then Pause #3 -> superseded key deleted.
	if _, err := f.mgr.Start(ctx, "org_a", "usr_1", sbx.ID); err != nil {
		t.Fatalf("Start: %v", err)
	}
	const staleKey = "berth/sandbox-checkpoints/org_a/stale-old.tar.gz.enc"
	if err := f.st.Org("org_a").UpdateSandboxCheckpoint(ctx, sbx.ID, core.SandboxCheckpointArchived, "ckpt_old", staleKey, 1024, "linux/amd64"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.mgr.Pause(ctx, "org_a", "usr_1", sbx.ID, PauseInput{ArchiveToS3: true}); err != nil {
		t.Fatalf("Pause #3: %v", err)
	}

	snapS3.mu.Lock()
	deleted := append([]string(nil), snapS3.deletedKeys...)
	snapS3.mu.Unlock()
	for _, want := range []string{key1, key2, staleKey} {
		found := false
		for _, got := range deleted {
			if got == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected S3 archive %q to be deleted; deleted=%v", want, deleted)
		}
	}
}

func TestPausePersistsPendingCheckpointForInterruptedRecovery(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.mgr.agents = &fakeCheckpointAgent{fakeAgent: f.agents}

	sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "alpine"})
	if err != nil {
		t.Fatal(err)
	}

	var persistedBeforeSend string
	f.agents.sendFn = func(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		if p := cmd.GetPauseSandbox(); p != nil {
			// Verify pending CheckpointID is ALREADY saved in DB before agent dispatch!
			cur, err := f.st.Org("org_a").Sandbox(ctx, sbx.ID)
			if err == nil {
				persistedBeforeSend = cur.CheckpointID
			}
			// Explicit worker rejection (Ok: false) confirms pause did not happen and rolls back.
			return &agentpb.CommandResult{Ok: false, Error: "checkpoint unsupported"}, nil
		}
		return &agentpb.CommandResult{Ok: true}, nil
	}
	if _, err := f.mgr.Pause(ctx, "org_a", "usr_1", sbx.ID, PauseInput{}); err == nil {
		t.Fatal("expected explicit Pause worker rejection")
	}
	if persistedBeforeSend == "" {
		t.Fatal("expected pending CheckpointID to be persisted before dispatching PauseSandbox")
	}
	// On explicit worker failure, pending CheckpointID must be rolled back to empty.
	afterReject, err := f.st.Org("org_a").Sandbox(ctx, sbx.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterReject.Status != core.SandboxRunning || afterReject.CheckpointID != "" {
		t.Fatalf("after rejected pause: status=%s ckpt=%q, want running/empty", afterReject.Status, afterReject.CheckpointID)
	}

	// Transport/timeout error (outcome unknown) MUST preserve status=pausing and the pending
	// CheckpointID so Hello reconciliation recovers the completed checkpoint instead of destroying it.
	var pendingOnDrop string
	f.agents.sendFn = func(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		if p := cmd.GetPauseSandbox(); p != nil {
			pendingOnDrop = p.GetCheckpointId()
			return nil, context.DeadlineExceeded
		}
		return &agentpb.CommandResult{Ok: true}, nil
	}
	if _, err := f.mgr.Pause(ctx, "org_a", "usr_1", sbx.ID, PauseInput{}); err == nil {
		t.Fatal("expected timeout error from Pause")
	}
	afterDrop, err := f.st.Org("org_a").Sandbox(ctx, sbx.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterDrop.Status != core.SandboxPausing || afterDrop.CheckpointID != pendingOnDrop || pendingOnDrop == "" {
		t.Fatalf("after unknown transport error: status=%s ckpt=%q want pausing/%q", afterDrop.Status, afterDrop.CheckpointID, pendingOnDrop)
	}

	// Simulate panel restart (in-memory pending transitions cleared): next Hello reports the
	// container exited/paused after the worker finished checkpointing; reconciliation must
	// preserve the checkpoint and promote the row to paused (never destroy).
	f.mgr.clearPendingTransition(sbx.ID, "")
	f.mgr.ReconcileHello(ctx, core.Node{ID: "node_1"}, &agentpb.Hello{
		SandboxesRunning: []*agentpb.RunningSandbox{
			{SandboxId: sbx.ID, OrgId: "org_a", ContainerId: sbx.ContainerID, State: "paused"},
		},
	})
	recovered, err := f.st.Org("org_a").Sandbox(ctx, sbx.ID)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.Status != core.SandboxPaused || recovered.CheckpointID != pendingOnDrop {
		t.Fatalf("expected interrupted pause to recover as paused with %q, got status=%s ckpt=%q", pendingOnDrop, recovered.Status, recovered.CheckpointID)
	}
}

func TestReconcileHelloPreservesCheckpointOnInterruptedResume(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	resuming := &core.Sandbox{
		ID:              "sbx_res1",
		OrgID:           "org_a",
		NodeID:          "node_1",
		ContainerID:     "ctr_res1",
		Status:          core.SandboxResuming,
		StorageMode:     core.SandboxStorageTmpfs,
		CheckpointState: core.SandboxCheckpointLocal,
		CheckpointID:    "ckpt_res1",
		CreatedAt:       f.now.Add(-10 * time.Minute),
	}
	f.st.sandboxes[resuming.ID] = resuming

	// Hello reports the retained checkpoint container as exited/paused before Resume completed.
	f.mgr.ReconcileHello(ctx, core.Node{ID: "node_1"}, &agentpb.Hello{
		SandboxesRunning: []*agentpb.RunningSandbox{
			{SandboxId: resuming.ID, OrgId: "org_a", ContainerId: resuming.ContainerID, State: "paused"},
		},
	})

	f.agents.mu.Lock()
	calls := append([]sentCall(nil), f.agents.calls...)
	f.agents.mu.Unlock()
	for _, c := range calls {
		if c.msg.GetDestroySandbox() != nil || c.msg.GetStopSandbox() != nil {
			t.Fatalf("ReconcileHello destroyed/stopped resuming checkpoint container: %+v", c.msg)
		}
	}
	got := f.st.sandboxes[resuming.ID]
	if got.Status != core.SandboxPaused || got.CheckpointID != "ckpt_res1" {
		t.Fatalf("interrupted resuming sandbox = (status=%s ckpt=%q), want (paused, ckpt_res1)", got.Status, got.CheckpointID)
	}
}

func TestMeteringDoesNotRebillCumulativeNetworkTrafficAfterPanelRestart(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "alpine"})
	if err != nil {
		t.Fatal(err)
	}
	f.agents.usage = map[string]core.SandboxLiveUsage{
		"node_1:" + sbx.ID: {CPUMilli: 250, MemoryMB: 128, NetRxBytes: 5000, NetTxBytes: 9000},
	}

	// Slice 1: initial accounting bills 5000/9000 and sets LastMeteredAt.
	f.now = f.now.Add(60 * time.Second)
	f.mgr.SettleOnce(ctx)

	// Simulate panel restart: wipe in-memory prevNetRx/prevNetTx while container & DB survive.
	f.mgr.meter.mu.Lock()
	f.mgr.meter.prevNetRx = map[string]int64{}
	f.mgr.meter.prevNetTx = map[string]int64{}
	f.mgr.meter.mu.Unlock()

	// Slice 2: no new traffic occurred (counters still 5000/9000) -> delta MUST be 0/0, not 5000/9000.
	f.now = f.now.Add(60 * time.Second)
	f.mgr.SettleOnce(ctx)

	// Slice 3: 1000/2000 new bytes arrive -> delta MUST be 1000/2000.
	f.agents.usage["node_1:"+sbx.ID] = core.SandboxLiveUsage{CPUMilli: 250, MemoryMB: 128, NetRxBytes: 6000, NetTxBytes: 11000}
	f.now = f.now.Add(60 * time.Second)
	f.mgr.SettleOnce(ctx)

	var totalRx, totalTx int64
	for _, sl := range f.st.usageSlices {
		totalRx += sl.NetRxBytes
		totalTx += sl.NetTxBytes
	}
	if totalRx != 6000 || totalTx != 11000 {
		t.Fatalf("total billed net bytes across restart = (%d, %d), want (6000, 11000)", totalRx, totalTx)
	}
}

func TestPauseReservesCheckpointQuotaBeforeUnlocking(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.mgr.agents = &fakeCheckpointAgent{fakeAgent: f.agents}

	sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{
		Template: "alpine",
		MemoryMB: 512,
	})
	if err != nil {
		t.Fatal(err)
	}
	var reservedDuringRPC int64
	f.agents.sendFn = func(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		if p := cmd.GetPauseSandbox(); p != nil {
			cur, _ := f.st.Org("org_a").Sandbox(ctx, sbx.ID)
			if cur != nil {
				reservedDuringRPC = cur.CheckpointSizeBytes
			}
			return &agentpb.CommandResult{
				Ok: true,
				Result: &agentpb.CommandResult_PauseSandbox{PauseSandbox: &agentpb.PauseSandboxResult{
					CheckpointId: p.GetCheckpointId(),
					SizeBytes:    123456,
					CpuSignature: "linux/amd64",
				}},
			}, nil
		}
		return &agentpb.CommandResult{Ok: true}, nil
	}
	paused, err := f.mgr.Pause(ctx, "org_a", "usr_1", sbx.ID, PauseInput{})
	if err != nil {
		t.Fatalf("Pause: %v", err)
	}
	wantReserved := int64(512) << 20
	if reservedDuringRPC != wantReserved {
		t.Fatalf("in-flight checkpoint reservation = %d, want %d", reservedDuringRPC, wantReserved)
	}
	if paused.CheckpointSizeBytes != 123456 {
		t.Fatalf("final checkpoint size = %d, want 123456", paused.CheckpointSizeBytes)
	}
}

func TestReconcileHelloFinalizesRunningResumingSandbox(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	snaps := &fakeSnapS3{}
	f.mgr.snapshots = snaps

	resuming := &core.Sandbox{
		ID:                  "sbx_res_run",
		OrgID:               "org_a",
		NodeID:              "node_1",
		ContainerID:         "ctr_old",
		Status:              core.SandboxResuming,
		StorageMode:         core.SandboxStorageTmpfs,
		LifecycleMode:       core.SandboxLifecycleEphemeral,
		IdleTimeoutSeconds:  600,
		CheckpointState:     core.SandboxCheckpointArchived,
		CheckpointID:        "ckpt_consumed",
		CheckpointKey:       "snaps/sandbox-checkpoints/org_a/sbx_res_run/ckpt_consumed.tar.gz.enc",
		CheckpointSizeBytes: 128 << 20,
		CheckpointCPUSig:    "sig-v1",
		CreatedAt:           f.now.Add(-10 * time.Minute),
	}
	f.st.sandboxes[resuming.ID] = resuming

	// Panel restarted (or Resume timed out) AFTER worker restored container to running state.
	wantDeadline := f.now.Add(2 * time.Hour).UTC().Truncate(time.Second)
	f.mgr.ReconcileHello(ctx, core.Node{ID: "node_1"}, &agentpb.Hello{
		SandboxesRunning: []*agentpb.RunningSandbox{
			{
				SandboxId:    resuming.ID,
				OrgId:        "org_a",
				ContainerId:  "ctr_restored",
				State:        "running",
				DeadlineUnix: wantDeadline.Unix(),
			},
		},
	})

	got := f.st.sandboxes[resuming.ID]
	if got.Status != core.SandboxRunning {
		t.Fatalf("status=%s, want running", got.Status)
	}
	if got.ContainerID != "ctr_restored" {
		t.Fatalf("container_id=%q, want ctr_restored", got.ContainerID)
	}
	if got.CheckpointState != core.SandboxCheckpointNone || got.CheckpointID != "" || got.CheckpointKey != "" || got.CheckpointSizeBytes != 0 {
		t.Fatalf("consumed checkpoint metadata not cleared: state=%s id=%q key=%q size=%d", got.CheckpointState, got.CheckpointID, got.CheckpointKey, got.CheckpointSizeBytes)
	}
	if !got.HardExpiresAt.Equal(wantDeadline) {
		t.Fatalf("hard_expires_at=%v, want %v", got.HardExpiresAt, wantDeadline)
	}
	if !got.LastMeteredAt.Equal(f.now) {
		t.Fatalf("last_metered_at=%v, want %v", got.LastMeteredAt, f.now)
	}
	if len(snaps.deletedKeys) != 1 || snaps.deletedKeys[0] != "snaps/sandbox-checkpoints/org_a/sbx_res_run/ckpt_consumed.tar.gz.enc" {
		t.Fatalf("expected consumed checkpoint archive deletion, got %v", snaps.deletedKeys)
	}
}

func TestResumePreservesResumingOnUnknownTransportError(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.mgr.agents = &fakeCheckpointAgent{fakeAgent: f.agents}

	paused := &core.Sandbox{
		ID:              "sbx_res_drop",
		OrgID:           "org_a",
		NodeID:          "node_1",
		ContainerID:     "ctr_res_drop",
		Image:           "alpine:3.21",
		Status:          core.SandboxPaused,
		StorageMode:     core.SandboxStorageTmpfs,
		LifecycleMode:   core.SandboxLifecycleEphemeral,
		CheckpointState: core.SandboxCheckpointLocal,
		CheckpointID:    "ckpt_drop",
		CreatedAt:       f.now.Add(-10 * time.Minute),
	}
	f.st.sandboxes[paused.ID] = paused

	f.agents.sendFn = func(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		if cmd.GetResumeSandbox() != nil {
			return nil, context.DeadlineExceeded
		}
		return &agentpb.CommandResult{Ok: true}, nil
	}
	if _, err := f.mgr.Resume(ctx, "org_a", "usr_1", paused.ID, ResumeInput{}); err == nil {
		t.Fatal("expected timeout error from Resume")
	}
	if got := f.st.sandboxes[paused.ID].Status; got != core.SandboxResuming {
		t.Fatalf("status after unknown transport error = %s, want resuming", got)
	}

	// Simulate panel restart (in-memory pending cleared) + Hello reporting container running ->
	// finalized to running and checkpoint cleared.
	f.mgr.clearPendingTransition(paused.ID, "")
	f.mgr.ReconcileHello(ctx, core.Node{ID: "node_1"}, &agentpb.Hello{
		SandboxesRunning: []*agentpb.RunningSandbox{
			{SandboxId: paused.ID, OrgId: "org_a", ContainerId: paused.ContainerID, State: "running"},
		},
	})
	got := f.st.sandboxes[paused.ID]
	if got.Status != core.SandboxRunning || got.CheckpointState != core.SandboxCheckpointNone {
		t.Fatalf("after Hello reconcile: status=%s ckptState=%s, want running/none", got.Status, got.CheckpointState)
	}
}

func TestReapOnceDoesNotExpireUnresolvedResumingSandbox(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// Idle-paused sandbox whose pre-pause expires_at and hard_expires_at are already in the past.
	resuming := &core.Sandbox{
		ID:              "sbx_res_exp",
		OrgID:           "org_a",
		NodeID:          "node_1",
		ContainerID:     "ctr_res_exp",
		Status:          core.SandboxResuming,
		StorageMode:     core.SandboxStorageTmpfs,
		CheckpointState: core.SandboxCheckpointLocal,
		CheckpointID:    "ckpt_res_exp",
		CreatedAt:       f.now.Add(-2 * time.Hour),
		ExpiresAt:       f.now.Add(-30 * time.Minute),
		HardExpiresAt:   f.now.Add(-5 * time.Minute),
	}
	f.st.sandboxes[resuming.ID] = resuming

	f.mgr.ReapOnce(ctx)

	got := f.st.sandboxes[resuming.ID]
	if got.Status != core.SandboxResuming {
		t.Fatalf("ReapOnce expired unresolved resuming sandbox: status=%s, want resuming", got.Status)
	}
	f.agents.mu.Lock()
	calls := append([]sentCall(nil), f.agents.calls...)
	f.agents.mu.Unlock()
	for _, c := range calls {
		if c.msg.GetDestroySandbox() != nil {
			t.Fatalf("ReapOnce sent DestroySandbox for unresolved resuming sandbox")
		}
	}
}

func TestPendingPauseRecoversOnlineWithoutReconnect(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	snapS3 := &fakeSnapS3{
		target: &SnapshotS3Target{
			Target:    &agentpb.S3Target{Endpoint: "https://s3.example", Bucket: "bkt", AccessKey: "ak", SecretKey: "sk"},
			KeyPrefix: "berth",
		},
	}
	f.mgr.snapshots = snapS3
	f.mgr.agents = &fakeCheckpointAgent{fakeAgent: f.agents}

	sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "alpine"})
	if err != nil {
		t.Fatal(err)
	}

	var firstReqID, replayReqID, replayArchiveKey string
	var replayHadArchiveS3 bool
	attempt := 0
	f.agents.sendFn = func(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		if p := cmd.GetPauseSandbox(); p != nil {
			attempt++
			if attempt == 1 {
				firstReqID = cmd.GetRequestId()
				return nil, context.DeadlineExceeded
			}
			replayReqID = cmd.GetRequestId()
			replayArchiveKey = p.GetArchiveKey()
			replayHadArchiveS3 = p.GetArchiveS3() != nil
			// Connected worker returns the cached CommandResult (or replays idempotently after restart).
			return &agentpb.CommandResult{
				Ok: true,
				Result: &agentpb.CommandResult_PauseSandbox{PauseSandbox: &agentpb.PauseSandboxResult{
					CheckpointId: p.GetCheckpointId(),
					SizeBytes:    9876,
					CpuSignature: "linux/amd64",
					Archived:     true,
				}},
			}, nil
		}
		return &agentpb.CommandResult{Ok: true}, nil
	}

	if _, err := f.mgr.Pause(ctx, "org_a", "usr_1", sbx.ID, PauseInput{ArchiveToS3: true}); err == nil {
		t.Fatal("expected unknown outcome error on timeout")
	}
	if got := f.st.sandboxes[sbx.ID].Status; got != core.SandboxPausing {
		t.Fatalf("status after timeout = %s, want pausing", got)
	}

	// Transient S3 resolver failure must keep the transition pending without sending a
	// credential-less replay that would silently degrade archived pause to local-only.
	snapS3.err = errors.New("temporary backup target lookup error")
	f.mgr.ReapOnce(ctx)
	if attempt != 1 {
		t.Fatalf("replay ran despite ResolveSnapshotS3 failure (attempt=%d, want 1)", attempt)
	}
	if got := f.st.sandboxes[sbx.ID].Status; got != core.SandboxPausing {
		t.Fatalf("status after transient S3 resolver error = %s, want pausing", got)
	}
	snapS3.err = nil

	// Online recovery runs via ReapOnce (and RunReaper pendingWake) without any node reconnect,
	// re-resolving archival parameters freshly on replay so an agent restart can recover archival.
	f.mgr.ReapOnce(ctx)

	if firstReqID == "" || replayReqID != firstReqID {
		t.Fatalf("online recovery must reuse exact RequestId: first=%q replay=%q", firstReqID, replayReqID)
	}
	if replayArchiveKey == "" || !replayHadArchiveS3 {
		t.Fatalf("pending pause replay must reconstruct archival request: key=%q hasS3=%v", replayArchiveKey, replayHadArchiveS3)
	}
	got := f.st.sandboxes[sbx.ID]
	if got.Status != core.SandboxPaused || got.CheckpointSizeBytes != 9876 || got.CheckpointState != core.SandboxCheckpointArchived || got.CheckpointKey == "" {
		t.Fatalf("after online recovery: status=%s size=%d state=%s key=%q", got.Status, got.CheckpointSizeBytes, got.CheckpointState, got.CheckpointKey)
	}
}

func TestPendingResumeRecoversOnlineWithoutReconnect(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.mgr.agents = &fakeCheckpointAgent{fakeAgent: f.agents}

	paused := &core.Sandbox{
		ID:                  "sbx_res_online",
		OrgID:               "org_a",
		NodeID:              "node_1",
		ContainerID:         "ctr_res_online",
		Image:               "alpine:3.21",
		Status:              core.SandboxPaused,
		NetworkMode:         core.SandboxNetworkInternet,
		StorageMode:         core.SandboxStorageTmpfs,
		LifecycleMode:       core.SandboxLifecycleEphemeral,
		IdleTimeoutSeconds:  600,
		CheckpointState:     core.SandboxCheckpointLocal,
		CheckpointID:        "ckpt_online",
		CheckpointSizeBytes: 64 << 20,
		CreatedAt:           f.now.Add(-20 * time.Minute),
		ExpiresAt:           f.now.Add(-10 * time.Minute),
	}
	f.st.sandboxes[paused.ID] = paused

	var firstReqID, replayReqID, replayNetMode string
	attempt := 0
	f.agents.sendFn = func(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		if r := cmd.GetResumeSandbox(); r != nil {
			attempt++
			if attempt == 1 {
				firstReqID = cmd.GetRequestId()
				return nil, context.DeadlineExceeded
			}
			replayReqID = cmd.GetRequestId()
			if r.GetFallbackSpec() != nil {
				replayNetMode = r.GetFallbackSpec().GetNetworkMode()
			}
			return &agentpb.CommandResult{
				Ok: true,
				Result: &agentpb.CommandResult_ResumeSandbox{ResumeSandbox: &agentpb.ResumeSandboxResult{
					ContainerId:  "ctr_res_online",
					RestoredMode: "memory",
				}},
			}, nil
		}
		return &agentpb.CommandResult{Ok: true}, nil
	}

	if _, err := f.mgr.Resume(ctx, "org_a", "usr_1", paused.ID, ResumeInput{}); err == nil {
		t.Fatal("expected unknown outcome error on timeout")
	}
	if got := f.st.sandboxes[paused.ID].Status; got != core.SandboxResuming {
		t.Fatalf("status after timeout = %s, want resuming", got)
	}

	// Online recovery promotes resuming -> running without node reconnect and without expiring it,
	// preserving persisted network_mode=internet in FallbackSpec in case the agent restarted.
	f.mgr.ReapOnce(ctx)

	if firstReqID == "" || replayReqID != firstReqID {
		t.Fatalf("online recovery must reuse exact RequestId: first=%q replay=%q", firstReqID, replayReqID)
	}
	if replayNetMode != string(core.SandboxNetworkInternet) {
		t.Fatalf("pending resume replay lost network_mode: got %q, want internet", replayNetMode)
	}
	got := f.st.sandboxes[paused.ID]
	if got.Status != core.SandboxRunning || got.CheckpointState != core.SandboxCheckpointNone || got.CheckpointSizeBytes != 0 {
		t.Fatalf("after online resume recovery: status=%s ckptState=%s size=%d", got.Status, got.CheckpointState, got.CheckpointSizeBytes)
	}
}

func TestReconcileHelloDefersPendingTransitionRollback(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.mgr.agents = &fakeCheckpointAgent{fakeAgent: f.agents}

	// 1. Pause times out -> agent reconnects while checkpointing is still running (Hello reports "running").
	// ReconcileHello must NOT roll back pausing or clear pending recovery; subsequent ReapOnce resolves RequestId.
	sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "alpine"})
	if err != nil {
		t.Fatal(err)
	}
	pauseAttempt := 0
	f.agents.sendFn = func(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		if p := cmd.GetPauseSandbox(); p != nil {
			pauseAttempt++
			if pauseAttempt == 1 {
				return nil, context.DeadlineExceeded
			}
			return &agentpb.CommandResult{
				Ok: true,
				Result: &agentpb.CommandResult_PauseSandbox{PauseSandbox: &agentpb.PauseSandboxResult{
					CheckpointId: p.GetCheckpointId(),
					SizeBytes:    4096,
					CpuSignature: "linux/amd64",
				}},
			}, nil
		}
		return &agentpb.CommandResult{Ok: true}, nil
	}
	if _, err := f.mgr.Pause(ctx, "org_a", "usr_1", sbx.ID, PauseInput{}); err == nil {
		t.Fatal("expected timeout error from Pause")
	}
	ckptID := f.st.sandboxes[sbx.ID].CheckpointID
	if ckptID == "" || f.st.sandboxes[sbx.ID].Status != core.SandboxPausing {
		t.Fatalf("after timeout: status=%s ckpt=%q", f.st.sandboxes[sbx.ID].Status, ckptID)
	}

	// Intermediate Hello still sees the container running before checkpoint completes.
	f.mgr.ReconcileHello(ctx, core.Node{ID: "node_1"}, &agentpb.Hello{
		SandboxesRunning: []*agentpb.RunningSandbox{
			{SandboxId: sbx.ID, OrgId: "org_a", ContainerId: sbx.ContainerID, State: "running"},
		},
	})
	mid := f.st.sandboxes[sbx.ID]
	if mid.Status != core.SandboxPausing || mid.CheckpointID != ckptID {
		t.Fatalf("Hello prematurely rolled back pending pause: status=%s ckpt=%q, want pausing/%q", mid.Status, mid.CheckpointID, ckptID)
	}

	// Intermediate Hello during S3 archival can also report the container paused before upload
	// completes (and upload could still fail and roll back to running); Hello must still defer!
	f.mgr.ReconcileHello(ctx, core.Node{ID: "node_1"}, &agentpb.Hello{
		SandboxesRunning: []*agentpb.RunningSandbox{
			{SandboxId: sbx.ID, OrgId: "org_a", ContainerId: sbx.ContainerID, State: "paused"},
		},
	})
	midPaused := f.st.sandboxes[sbx.ID]
	if midPaused.Status != core.SandboxPausing || midPaused.CheckpointID != ckptID {
		t.Fatalf("Hello prematurely finalized pending pause on paused snapshot: status=%s ckpt=%q, want pausing/%q", midPaused.Status, midPaused.CheckpointID, ckptID)
	}

	// Pending RequestId resolves -> sandbox cleanly promoted to paused with actual size.
	f.mgr.ReapOnce(ctx)
	donePause := f.st.sandboxes[sbx.ID]
	if donePause.Status != core.SandboxPaused || donePause.CheckpointID != ckptID || donePause.CheckpointSizeBytes != 4096 {
		t.Fatalf("after pending pause recovery: status=%s ckpt=%q size=%d", donePause.Status, donePause.CheckpointID, donePause.CheckpointSizeBytes)
	}

	// 1b. Archived pause whose S3 upload fails and rolls back to running after a paused Hello snapshot.
	sbx2, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "alpine"})
	if err != nil {
		t.Fatal(err)
	}
	f.mgr.snapshots = &fakeSnapS3{
		target: &SnapshotS3Target{
			Target:    &agentpb.S3Target{Endpoint: "https://s3.example", Bucket: "bkt", AccessKey: "ak", SecretKey: "sk"},
			KeyPrefix: "berth",
		},
	}
	archAttempt := 0
	f.agents.sendFn = func(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		if cmd.GetPauseSandbox() != nil {
			archAttempt++
			if archAttempt == 1 {
				return nil, context.DeadlineExceeded
			}
			// Worker's S3 upload failed and rolled the container back to running.
			return &agentpb.CommandResult{Ok: false, Error: "archive checkpoint to S3: upload failed"}, nil
		}
		return &agentpb.CommandResult{Ok: true}, nil
	}
	if _, err := f.mgr.Pause(ctx, "org_a", "usr_1", sbx2.ID, PauseInput{ArchiveToS3: true}); err == nil {
		t.Fatal("expected timeout error from archived Pause")
	}
	f.mgr.ReconcileHello(ctx, core.Node{ID: "node_1"}, &agentpb.Hello{
		SandboxesRunning: []*agentpb.RunningSandbox{
			{SandboxId: sbx2.ID, OrgId: "org_a", ContainerId: sbx2.ContainerID, State: "paused"},
		},
	})
	if got := f.st.sandboxes[sbx2.ID].Status; got != core.SandboxPausing {
		t.Fatalf("Hello must defer archived pause on paused snapshot, got %s", got)
	}
	f.mgr.ReapOnce(ctx)
	rolledBack := f.st.sandboxes[sbx2.ID]
	if rolledBack.Status != core.SandboxRunning || rolledBack.CheckpointID != "" {
		t.Fatalf("after S3 archive rollback reply: status=%s ckpt=%q, want running/empty", rolledBack.Status, rolledBack.CheckpointID)
	}

	// 2. Resume times out -> intermediate Hello still reports container "paused".
	// ReconcileHello must NOT revert resuming or drop pending recovery; subsequent ReapOnce finalizes running.
	resumeAttempt := 0
	f.agents.sendFn = func(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		if cmd.GetResumeSandbox() != nil {
			resumeAttempt++
			if resumeAttempt == 1 {
				return nil, context.DeadlineExceeded
			}
			return &agentpb.CommandResult{
				Ok: true,
				Result: &agentpb.CommandResult_ResumeSandbox{ResumeSandbox: &agentpb.ResumeSandboxResult{
					ContainerId:  sbx.ContainerID,
					RestoredMode: "memory",
				}},
			}, nil
		}
		return &agentpb.CommandResult{Ok: true}, nil
	}
	if _, err := f.mgr.Resume(ctx, "org_a", "usr_1", sbx.ID, ResumeInput{}); err == nil {
		t.Fatal("expected timeout error from Resume")
	}
	f.mgr.ReconcileHello(ctx, core.Node{ID: "node_1"}, &agentpb.Hello{
		SandboxesRunning: []*agentpb.RunningSandbox{
			{SandboxId: sbx.ID, OrgId: "org_a", ContainerId: sbx.ContainerID, State: "paused"},
		},
	})
	if got := f.st.sandboxes[sbx.ID].Status; got != core.SandboxResuming {
		t.Fatalf("Hello prematurely reverted pending resume: status=%s, want resuming", got)
	}
	f.mgr.ReapOnce(ctx)
	doneResume := f.st.sandboxes[sbx.ID]
	if doneResume.Status != core.SandboxRunning || doneResume.CheckpointState != core.SandboxCheckpointNone {
		t.Fatalf("after pending resume recovery: status=%s ckptState=%s", doneResume.Status, doneResume.CheckpointState)
	}
}

type meteringGateStore struct {
	store.Store
	afterList func()
}

func (g *meteringGateStore) System() store.SystemStore {
	return &meteringGateSys{SystemStore: g.Store.System(), afterList: g.afterList}
}

type meteringGateSys struct {
	store.SystemStore
	afterList func()
}

func (g *meteringGateSys) MeterableSandboxes(ctx context.Context) ([]core.Sandbox, error) {
	list, err := g.SystemStore.MeterableSandboxes(ctx)
	if err == nil && g.afterList != nil {
		g.afterList()
	}
	return list, err
}

func TestMeteringConcurrentSettleOnceWithStopAndDelete(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	sbxVol, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{
		Template:    "alpine",
		StorageMode: core.SandboxStorageVolume,
	})
	if err != nil {
		t.Fatal(err)
	}
	sbxDel, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{
		Template: "alpine",
	})
	if err != nil {
		t.Fatal(err)
	}

	f.agents.usage = map[string]core.SandboxLiveUsage{
		"node_1:" + sbxVol.ID: {CPUMilli: 500, MemoryMB: 128, NetRxBytes: 1000, NetTxBytes: 2000},
		"node_1:" + sbxDel.ID: {CPUMilli: 500, MemoryMB: 128, NetRxBytes: 3000, NetTxBytes: 4000},
	}
	for range 4 {
		f.mgr.RecordPanelExecDelta(sbxVol.ID)
	}
	for range 7 {
		f.mgr.RecordPanelExecDelta(sbxDel.ID)
	}

	// Advance clock before concurrent operations so all goroutines see a fixed timestamp.
	f.now = f.now.Add(60 * time.Second)

	listed := make(chan struct{})
	proceed := make(chan struct{})
	f.mgr.store = &meteringGateStore{
		Store: f.st,
		afterList: func() {
			close(listed)
			<-proceed
		},
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		f.mgr.SettleOnce(ctx)
	}()

	// Wait until SettleOnce has fetched the stale MeterableSandboxes snapshot.
	<-listed

	// Concurrently Stop sbxVol and Delete sbxDel while SettleOnce is poised to settle them.
	if _, err := f.mgr.Stop(ctx, "org_a", "usr_1", sbxVol.ID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := f.mgr.Delete(ctx, "org_a", sbxDel.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	close(proceed)
	wg.Wait()

	// Verify exact slice totals: no double-billing, no lost deltas.
	var volSlices, delSlices []*core.SandboxUsageSlice
	f.st.mu.Lock()
	for _, sl := range f.st.usageSlices {
		switch sl.SandboxID {
		case sbxVol.ID:
			volSlices = append(volSlices, sl)
		case sbxDel.ID:
			delSlices = append(delSlices, sl)
		}
	}
	f.st.mu.Unlock()

	if len(volSlices) != 1 || volSlices[0].ExecCount != 4 || volSlices[0].NetRxBytes != 1000 {
		t.Fatalf("volSlices = %+v, want 1 slice with exec=4 rx=1000", volSlices)
	}
	if len(delSlices) != 1 || delSlices[0].ExecCount != 7 || delSlices[0].NetRxBytes != 3000 {
		t.Fatalf("delSlices = %+v, want 1 slice with exec=7 rx=3000", delSlices)
	}

	// SettleOnce must never resurrect prevNetRx/prevNetTx for the deleted sandbox.
	f.mgr.meter.mu.Lock()
	defer f.mgr.meter.mu.Unlock()
	for k := range f.mgr.meter.prevNetRx {
		if strings.HasPrefix(k, sbxDel.ID) {
			t.Fatalf("SettleOnce resurrected prevNetRx baseline for deleted sandbox: %q", k)
		}
	}
	for k := range f.mgr.meter.prevNetTx {
		if strings.HasPrefix(k, sbxDel.ID) {
			t.Fatalf("SettleOnce resurrected prevNetTx baseline for deleted sandbox: %q", k)
		}
	}
}

type rollbackUsageStore struct {
	*memStore
	failMeteredAtID string
}

func (s *rollbackUsageStore) Org(orgID string) store.OrgStore {
	return &rollbackUsageOrg{OrgStore: s.memStore.Org(orgID), failMeteredAtID: s.failMeteredAtID}
}

func (s *rollbackUsageStore) Tx(_ context.Context, fn func(store.Store) error) error {
	s.mu.Lock()
	savedSlices := make(map[string]*core.SandboxUsageSlice, len(s.usageSlices))
	for k, v := range s.usageSlices {
		cp := *v
		savedSlices[k] = &cp
	}
	savedMetered := make(map[string]time.Time, len(s.sandboxes))
	for id, sb := range s.sandboxes {
		savedMetered[id] = sb.LastMeteredAt
	}
	s.mu.Unlock()

	err := fn(s)
	if err != nil {
		s.mu.Lock()
		s.usageSlices = savedSlices
		for id, at := range savedMetered {
			if sb, ok := s.sandboxes[id]; ok {
				sb.LastMeteredAt = at
			}
		}
		s.mu.Unlock()
	}
	return err
}

type rollbackUsageOrg struct {
	store.OrgStore
	failMeteredAtID string
}

func (o *rollbackUsageOrg) UpdateSandboxMeteredAt(ctx context.Context, id string, at time.Time) error {
	if id == o.failMeteredAtID {
		return errors.New("simulated update_metered_at failure")
	}
	return o.OrgStore.UpdateSandboxMeteredAt(ctx, id, at)
}

func TestMeteringIsolatesErrorsAcrossOrgsAndSandboxes(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	sbxA1, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "alpine"})
	if err != nil {
		t.Fatal(err)
	}
	sbxA2, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "alpine"})
	if err != nil {
		t.Fatal(err)
	}
	sbxB1, err := f.mgr.Create(ctx, "org_b", "usr_2", CreateInput{Template: "alpine"})
	if err != nil {
		t.Fatal(err)
	}

	f.mgr.RecordPanelExecDelta(sbxA1.ID)
	f.mgr.RecordPanelExecDelta(sbxA2.ID)
	f.mgr.RecordPanelExecDelta(sbxA2.ID)
	f.mgr.RecordPanelExecDelta(sbxB1.ID)

	// Fail UpdateSandboxMeteredAt ONLY on sbxA1 to verify:
	// 1) UpdateSandboxMeteredAt errors are never ignored (sbxA1 rolls back & requeues delta)
	// 2) org_b settles in its own isolated tx (sbxB1 succeeds)
	// 3) org_a falls back per-sandbox so sibling sbxA2 still succeeds!
	wrapped := &rollbackUsageStore{memStore: f.st, failMeteredAtID: sbxA1.ID}
	f.mgr.store = wrapped

	f.now = f.now.Add(60 * time.Second)
	f.mgr.SettleOnce(ctx)

	bySbx := map[string]*core.SandboxUsageSlice{}
	f.st.mu.Lock()
	for _, sl := range f.st.usageSlices {
		bySbx[sl.SandboxID] = sl
	}
	f.st.mu.Unlock()

	if _, ok := bySbx[sbxA1.ID]; ok {
		t.Fatalf("sbxA1 should have rolled back when UpdateSandboxMeteredAt failed, got slice %+v", bySbx[sbxA1.ID])
	}
	if sl := bySbx[sbxA2.ID]; sl == nil || sl.ExecCount != 2 {
		t.Fatalf("sibling sbxA2 slice = %+v, want exec=2 via per-sandbox fallback", sl)
	}
	if sl := bySbx[sbxB1.ID]; sl == nil || sl.ExecCount != 1 {
		t.Fatalf("other-org sbxB1 slice = %+v, want exec=1", sl)
	}

	// sbxA1's delta must have been requeued and settles cleanly once the error clears.
	wrapped.failMeteredAtID = ""
	f.now = f.now.Add(60 * time.Second)
	f.mgr.SettleOnce(ctx)

	var a1Count int64
	f.st.mu.Lock()
	for _, sl := range f.st.usageSlices {
		if sl.SandboxID == sbxA1.ID {
			a1Count += sl.ExecCount
		}
	}
	f.st.mu.Unlock()
	if a1Count != 1 {
		t.Fatalf("sbxA1 exec count after recovery = %d, want 1", a1Count)
	}
}

func TestForkRejectsPersistentOrVolumeOnEphemeralNode(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	ephemNode := core.Node{ID: "node_ephem", Name: "ephem-1", Status: core.NodeOnline, Worker: true, Runsc: true, Ephemeral: true}
	durableNode := core.Node{ID: "node_durable", Name: "durable-1", Status: core.NodeOnline, Worker: true, Runsc: true, Ephemeral: false}
	f.st.nodes[ephemNode.ID] = &ephemNode
	f.st.nodes[durableNode.ID] = &durableNode
	f.agents.connected = append(f.agents.connected, ephemNode.ID, durableNode.ID)
	f.agents.sbxNodes[ephemNode.ID] = true
	f.agents.sbxNodes[durableNode.ID] = true
	f.agents.runscNodes[ephemNode.ID] = true
	f.agents.runscNodes[durableNode.ID] = true

	// Create must propagate Persistent=true to PickSandboxNode for both volume and persistent sandboxes.
	f.picker.node = durableNode
	if _, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "alpine", StorageMode: core.SandboxStorageVolume}); err != nil {
		t.Fatalf("create volume sandbox: %v", err)
	}
	if !f.picker.lastReq.Persistent {
		t.Fatal("Create with StorageMode=volume must request Persistent=true from node picker")
	}

	// Create an ephemeral tmpfs sandbox on the ephemeral node.
	f.picker.node = ephemNode
	srcEphem, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "alpine"})
	if err != nil {
		t.Fatalf("create ephemeral sandbox: %v", err)
	}
	if f.picker.lastReq.Persistent {
		t.Fatal("Create with ephemeral tmpfs must not require Persistent=true")
	}

	callsBefore := func() int {
		f.agents.mu.Lock()
		defer f.agents.mu.Unlock()
		return len(f.agents.calls)
	}()

	// Forking into persistent lifecycle or volume storage on an ephemeral node must fail closed.
	for _, tc := range []struct {
		name string
		in   ForkInput
	}{
		{"persistent lifecycle on ephemeral node", ForkInput{LifecycleMode: core.SandboxLifecyclePersistent}},
		{"volume storage on ephemeral node", ForkInput{StorageMode: core.SandboxStorageVolume}},
		{"persistent volume on ephemeral node", ForkInput{LifecycleMode: core.SandboxLifecyclePersistent, StorageMode: core.SandboxStorageVolume}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.mgr.Fork(ctx, "org_a", "usr_1", srcEphem.ID, tc.in)
			var uErr *UnavailableError
			if !errors.As(err, &uErr) {
				t.Fatalf("Fork(%s) err = %v, want *UnavailableError", tc.name, err)
			}
			if !strings.Contains(uErr.Message, "ephemeral") {
				t.Fatalf("Fork(%s) message = %q, want mention of ephemeral node", tc.name, uErr.Message)
			}
		})
	}
	f.agents.mu.Lock()
	callsAfter := len(f.agents.calls)
	f.agents.mu.Unlock()
	if callsAfter != callsBefore {
		t.Fatalf("rejected forks must not dispatch agent commands; calls grew %d -> %d", callsBefore, callsAfter)
	}

	// Forking as ephemeral tmpfs on the same ephemeral node is still allowed.
	f.agents.sendFn = func(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		switch {
		case cmd.GetCreateSandbox() != nil:
			return &agentpb.CommandResult{
				Ok:     true,
				Result: &agentpb.CommandResult_CreateSandbox{CreateSandbox: &agentpb.CreateSandboxResult{ContainerId: "ctr_" + cmd.GetCreateSandbox().GetSandboxId()}},
			}, nil
		case cmd.GetForkSandbox() != nil:
			return &agentpb.CommandResult{
				Ok:     true,
				Result: &agentpb.CommandResult_CreateSandbox{CreateSandbox: &agentpb.CreateSandboxResult{ContainerId: "ctr_" + cmd.GetForkSandbox().GetTarget().GetSandboxId()}},
			}, nil
		default:
			return &agentpb.CommandResult{Ok: true}, nil
		}
	}
	ephemFork, err := f.mgr.Fork(ctx, "org_a", "usr_1", srcEphem.ID, ForkInput{
		StorageMode:   core.SandboxStorageTmpfs,
		LifecycleMode: core.SandboxLifecycleEphemeral,
	})
	if err != nil {
		t.Fatalf("ephemeral tmpfs Fork on ephemeral node failed: %v", err)
	}
	if ephemFork.NodeID != ephemNode.ID {
		t.Fatalf("ephemeral fork node = %q, want %q", ephemFork.NodeID, ephemNode.ID)
	}

	// Forking into persistent volume on a non-ephemeral node succeeds.
	f.picker.node = durableNode
	srcDurable, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "alpine"})
	if err != nil {
		t.Fatalf("create durable source sandbox: %v", err)
	}
	durableFork, err := f.mgr.Fork(ctx, "org_a", "usr_1", srcDurable.ID, ForkInput{
		StorageMode:   core.SandboxStorageVolume,
		LifecycleMode: core.SandboxLifecyclePersistent,
	})
	if err != nil {
		t.Fatalf("persistent volume Fork on non-ephemeral node failed: %v", err)
	}
	if durableFork.NodeID != durableNode.ID || durableFork.StorageMode != core.SandboxStorageVolume || durableFork.LifecycleMode != core.SandboxLifecyclePersistent {
		t.Fatalf("unexpected durable fork: %+v", durableFork)
	}
}
