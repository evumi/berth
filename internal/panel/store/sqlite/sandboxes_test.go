package sqlite

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

func addSandboxCrossTenantCases(t *testing.T, db *DB, a, b *graph, cases map[string]func(*testing.T)) {
	ctx := context.Background()
	sa, sb := db.Org(a.org.ID), db.Org(b.org.ID)
	notFound := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	}

	base := time.Now().UTC().Truncate(time.Millisecond)
	sbxA := &core.Sandbox{
		Name:               "alpha-box",
		Template:           "python",
		Image:              "python:3.13-slim",
		NodeID:             "nod_a",
		ContainerID:        "ctr_a",
		Status:             core.SandboxRunning,
		CPUMilli:           1000,
		MemoryMB:           512,
		DiskMB:             256,
		PidsLimit:          256,
		NetworkMode:        core.SandboxNetworkIsolated,
		RuntimeMode:        core.SandboxRuntimeRunsc,
		RootfsMode:         core.SandboxRootfsReadonly,
		EnvCiphertext:      []byte("alpha-cipher"),
		EnvNonce:           []byte("alpha-nonce"),
		EnvMeta:            []core.SandboxEnvMeta{{Key: "API_KEY", Last4: "1234"}},
		IdleTimeoutSeconds: 300,
		LastActivityAt:     base,
		ExpiresAt:          base.Add(5 * time.Minute),
		HardExpiresAt:      base.Add(24 * time.Hour),
		CreatedAt:          base,
	}
	must(t, sa.CreateSandbox(ctx, sbxA))

	snapA := &core.SandboxSnapshot{
		SandboxID:  sbxA.ID,
		Name:       "alpha-snap",
		Template:   "python",
		Image:      "python:3.13-slim",
		StorageKey: "sandboxes/alpha/snap1.tar.zst.enc",
		SHA256:     "deadbeef",
		SizeBytes:  1024,
		CreatedBy:  a.user.ID,
		CreatedAt:  base,
	}
	must(t, sa.CreateSandboxSnapshot(ctx, snapA))

	credA := &core.RegistryCredential{
		ID:       ids.New("rcr"),
		Name:     "alpha-ghcr",
		Server:   "ghcr.io",
		Username: "alpha",
	}
	must(t, sa.CreateRegistryCredential(ctx, credA, store.SealedSecret{Cipher: []byte("c"), Nonce: []byte("n")}))

	cases["CreateSandbox"] = func(t *testing.T) {
		// Caller-supplied OrgID is overridden to B; reusing A's ID fails with Conflict;
		// referencing A's project, snapshot, or registry credential fails with NotFound.
		own := &core.Sandbox{OrgID: a.org.ID, Image: "alpine:3.21", CPUMilli: 500, MemoryMB: 256}
		must(t, sb.CreateSandbox(ctx, own))
		if own.OrgID != b.org.ID {
			t.Fatalf("sandbox created outside B: %s", own.OrgID)
		}
		if _, err := sa.Sandbox(ctx, own.ID); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("A sees B's sandbox: %v", err)
		}
		must(t, sb.DeleteSandbox(ctx, own.ID))

		dup := &core.Sandbox{ID: sbxA.ID, Image: "alpine:3.21"}
		if err := sb.CreateSandbox(ctx, dup); !errors.Is(err, core.ErrConflict) {
			t.Fatalf("reusing A's sandbox id: got %v, want ErrConflict", err)
		}
		notFound(t, sb.CreateSandbox(ctx, &core.Sandbox{ProjectID: a.project.ID, Image: "alpine:3.21"}))
		notFound(t, sb.CreateSandbox(ctx, &core.Sandbox{FromSnapshotID: snapA.ID, Image: "alpine:3.21"}))
		notFound(t, sb.CreateSandbox(ctx, &core.Sandbox{RegistryCredentialID: credA.ID, Image: "ghcr.io/a/priv:1"}))
	}
	cases["Sandbox"] = func(t *testing.T) {
		_, err := sb.Sandbox(ctx, sbxA.ID)
		notFound(t, err)
	}
	cases["Sandboxes"] = func(t *testing.T) {
		list, err := sb.Sandboxes(ctx, "", "", 100)
		must(t, err)
		for _, item := range list {
			if item.ID == sbxA.ID || item.OrgID == a.org.ID {
				t.Fatalf("B listed A's sandbox: %+v", item)
			}
		}
	}
	cases["SandboxesFiltered"] = func(t *testing.T) {
		list, err := sb.SandboxesFiltered(ctx, store.SandboxFilter{ProjectID: a.project.ID, Limit: 100})
		must(t, err)
		for _, item := range list {
			if item.ID == sbxA.ID || item.OrgID == a.org.ID {
				t.Fatalf("B filtered A's sandbox: %+v", item)
			}
		}
	}
	cases["UpdateSandboxCheckpoint"] = func(t *testing.T) {
		notFound(t, sb.UpdateSandboxCheckpoint(ctx, sbxA.ID, core.SandboxCheckpointLocal, "ckpt_evil", "", 1024, "x86_64"))
	}
	cases["BumpSandboxTokenEpoch"] = func(t *testing.T) {
		_, err := sb.BumpSandboxTokenEpoch(ctx, sbxA.ID)
		notFound(t, err)
	}
	cases["UpdateSandboxMeteredAt"] = func(t *testing.T) {
		notFound(t, sb.UpdateSandboxMeteredAt(ctx, sbxA.ID, base.Add(time.Minute)))
	}
	cases["RetainedSandboxUsage"] = func(t *testing.T) {
		paused, storageMB, err := sb.RetainedSandboxUsage(ctx)
		must(t, err)
		if paused != 0 || storageMB != 0 {
			t.Fatalf("B retained usage included A: paused=%d storage=%d", paused, storageMB)
		}
	}
	sliceA := &core.SandboxUsageSlice{
		SandboxID:         sbxA.ID,
		ProjectID:         a.project.ID,
		ExternalUserID:    "usr_a",
		Template:          "python",
		NodeID:            "nod_a",
		State:             core.SandboxRunning,
		StorageMode:       core.SandboxStorageTmpfs,
		CPUMilli:          1000,
		MemoryMB:          512,
		DiskMB:            256,
		WindowStart:       base,
		DurationSeconds:   60,
		VCPUSeconds:       60,
		CPUCoreSeconds:    12,
		MemoryGiBSeconds:  30,
		StorageGiBSeconds: 15,
		ExecCount:         3,
	}
	inserted, err := sa.InsertSandboxUsageSlice(ctx, sliceA)
	must(t, err)
	if !inserted {
		t.Fatal("expected first slice insert to succeed")
	}
	cases["InsertSandboxUsageSlice"] = func(t *testing.T) {
		own := *sliceA
		own.OrgID = a.org.ID
		own.SandboxID = "sbx_b_own"
		ok, err := sb.InsertSandboxUsageSlice(ctx, &own)
		must(t, err)
		if !ok {
			t.Fatal("expected B slice insert to succeed")
		}
		// A must not see B's slice.
		slicesA, err := sa.ListSandboxUsageSlices(ctx, store.SandboxUsageQuery{})
		must(t, err)
		for _, sl := range slicesA {
			if sl.SandboxID == "sbx_b_own" || sl.OrgID != a.org.ID {
				t.Fatalf("A saw B's usage slice: %+v", sl)
			}
		}
	}
	cases["QuerySandboxUsage"] = func(t *testing.T) {
		buckets, err := sb.QuerySandboxUsage(ctx, store.SandboxUsageQuery{Granularity: "day", GroupBy: "sandbox"})
		must(t, err)
		for _, bkt := range buckets {
			if bkt.SandboxID == sbxA.ID {
				t.Fatalf("B queried A's sandbox usage: %+v", bkt)
			}
		}
	}
	cases["ListSandboxUsageSlices"] = func(t *testing.T) {
		list, err := sb.ListSandboxUsageSlices(ctx, store.SandboxUsageQuery{})
		must(t, err)
		for _, sl := range list {
			if sl.SandboxID == sbxA.ID || sl.OrgID == a.org.ID {
				t.Fatalf("B listed A's usage slice: %+v", sl)
			}
		}
	}
	cases["UpdateSandboxRunning"] = func(t *testing.T) {
		notFound(t, sb.UpdateSandboxRunning(ctx, sbxA.ID, "nod_evil", "ctr_evil", base.Add(time.Hour)))
	}
	cases["UpdateSandboxState"] = func(t *testing.T) {
		notFound(t, sb.UpdateSandboxState(ctx, sbxA.ID, core.SandboxStopped, "ctr_evil", "hijack", base.Add(time.Minute)))
	}
	cases["SetSandboxHardExpiresAt"] = func(t *testing.T) {
		notFound(t, sb.SetSandboxHardExpiresAt(ctx, sbxA.ID, base.Add(48*time.Hour)))
	}
	cases["TouchSandbox"] = func(t *testing.T) {
		_, err := sb.TouchSandbox(ctx, sbxA.ID, base.Add(time.Minute), base.Add(10*time.Minute), 600)
		notFound(t, err)
	}
	cases["UpdateSandboxPreviewPorts"] = func(t *testing.T) {
		notFound(t, sb.UpdateSandboxPreviewPorts(ctx, sbxA.ID, []core.SandboxPreviewPort{
			{ContainerPort: 3000, HostPort: 40000, BackendAddr: "127.0.0.1:40000", Hostname: "evil.example", Protected: false},
		}))
	}
	cases["ClearSandboxSecrets"] = func(t *testing.T) {
		notFound(t, sb.ClearSandboxSecrets(ctx, sbxA.ID))
		got, err := sa.Sandbox(ctx, sbxA.ID)
		must(t, err)
		if !bytes.Equal(got.EnvCiphertext, []byte("alpha-cipher")) || !bytes.Equal(got.EnvNonce, []byte("alpha-nonce")) {
			t.Fatalf("cross-org ClearSandboxSecrets modified A's secrets: %x / %x", got.EnvCiphertext, got.EnvNonce)
		}
	}
	cases["ReleaseSandboxVolume"] = func(t *testing.T) {
		notFound(t, sb.ReleaseSandboxVolume(ctx, sbxA.ID, core.SandboxStopped, "", time.Now(), time.Now()))
	}
	cases["FinishSandboxRemoval"] = func(t *testing.T) {
		own := *sbxA
		own.ID, own.Name, own.NodeID = "", "alpha-removed", removalNode(t, db)
		must(t, sa.CreateSandbox(ctx, &own))
		must(t, sa.ReleaseSandboxVolume(ctx, own.ID, core.SandboxStopped, "", time.Now(), time.Now()))
		must(t, sb.FinishSandboxRemoval(ctx, own.ID))
		refs, err := db.System().SandboxRemovalsByNode(ctx, own.NodeID)
		must(t, err)
		if len(refs) != 1 || refs[0].ID != own.ID || refs[0].OrgID != own.OrgID {
			t.Fatalf("A's recorded removals = %+v", refs)
		}
		must(t, sa.DeleteSandbox(ctx, own.ID))
	}
	cases["UpdateSandboxImage"] = func(t *testing.T) {
		own := *sbxA
		own.ID, own.Name = "", "alpha-stopped"
		own.StorageMode, own.VolumeName, own.Status = core.SandboxStorageVolume, "berth-sbx-alpha", core.SandboxStopped
		must(t, sa.CreateSandbox(ctx, &own))
		notFound(t, sb.UpdateSandboxImage(ctx, own.ID, "", "evil:1", ""))
		notFound(t, sb.ReleaseSandboxVolume(ctx, own.ID, core.SandboxStopped, "", time.Now(), time.Now()))
		got, err := sa.Sandbox(ctx, own.ID)
		must(t, err)
		if got.Image != sbxA.Image || got.VolumeName != "berth-sbx-alpha" {
			t.Fatalf("A's sandbox changed: %+v", got)
		}
		must(t, sa.DeleteSandbox(ctx, own.ID))
	}
	cases["DeleteSandbox"] = func(t *testing.T) {
		notFound(t, sb.DeleteSandbox(ctx, sbxA.ID))
		got, err := sa.Sandbox(ctx, sbxA.ID)
		must(t, err)
		if got.Status != core.SandboxRunning || got.NodeID != "nod_a" {
			t.Fatalf("A's sandbox changed after cross-tenant operations: %+v", got)
		}
	}
	cases["ActiveSandboxUsage"] = func(t *testing.T) {
		cntB, cpuB, memB, err := sb.ActiveSandboxUsage(ctx)
		must(t, err)
		if cntB != 0 || cpuB != 0 || memB != 0 {
			t.Fatalf("B active sandbox usage included A: cnt=%d cpu=%d mem=%d", cntB, cpuB, memB)
		}
		cntA, cpuA, memA, err := sa.ActiveSandboxUsage(ctx)
		must(t, err)
		if cntA != 1 || cpuA != 1000 || memA != 512 {
			t.Fatalf("A active sandbox usage = (%d, %d, %d), want (1, 1000, 512)", cntA, cpuA, memA)
		}
	}
	cases["CreateSandboxSnapshot"] = func(t *testing.T) {
		own := &core.SandboxSnapshot{
			OrgID: a.org.ID, Name: "b-snap", Image: "alpine:3.21", StorageKey: "sandboxes/b/s1.tar.zst",
		}
		must(t, sb.CreateSandboxSnapshot(ctx, own))
		if own.OrgID != b.org.ID {
			t.Fatalf("snapshot created outside B: %s", own.OrgID)
		}
		if _, err := sa.SandboxSnapshot(ctx, own.ID); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("A sees B's snapshot: %v", err)
		}
		must(t, sb.DeleteSandboxSnapshot(ctx, own.ID))

		dup := &core.SandboxSnapshot{ID: snapA.ID, Name: "dup", Image: "alpine:3.21", StorageKey: "k"}
		if err := sb.CreateSandboxSnapshot(ctx, dup); !errors.Is(err, core.ErrConflict) {
			t.Fatalf("reusing A's snapshot id: got %v, want ErrConflict", err)
		}
		notFound(t, sb.CreateSandboxSnapshot(ctx, &core.SandboxSnapshot{
			SandboxID: sbxA.ID, Name: "hijack", Image: "alpine:3.21", StorageKey: "k",
		}))
	}
	cases["SandboxSnapshot"] = func(t *testing.T) {
		_, err := sb.SandboxSnapshot(ctx, snapA.ID)
		notFound(t, err)
	}
	cases["SandboxSnapshots"] = func(t *testing.T) {
		list, err := sb.SandboxSnapshots(ctx)
		must(t, err)
		for _, item := range list {
			if item.ID == snapA.ID || item.OrgID == a.org.ID {
				t.Fatalf("B listed A's snapshot: %+v", item)
			}
		}
	}
	cases["DeleteSandboxSnapshot"] = func(t *testing.T) {
		notFound(t, sb.DeleteSandboxSnapshot(ctx, snapA.ID))
		if _, err := sa.SandboxSnapshot(ctx, snapA.ID); err != nil {
			t.Fatalf("A's snapshot deleted cross-tenant: %v", err)
		}
	}

	tplA := &core.CustomSandboxTemplate{
		CreatedBy:          a.user.ID,
		Name:               "arch-eval",
		Description:        "Minimal Arch Linux preset",
		Image:              "archlinux:base",
		CPUMilli:           1000,
		MemoryMB:           512,
		DiskMB:             256,
		PidsLimit:          256,
		NetworkMode:        core.SandboxNetworkAllowlist,
		EgressAllowlist:    []string{"archlinux.org"},
		RuntimeMode:        core.SandboxRuntimeRunsc,
		RootfsMode:         core.SandboxRootfsReadonly,
		IdleTimeoutSeconds: 300,
		EnvCiphertext:      []byte("tpl-cipher"),
		EnvNonce:           []byte("tpl-nonce"),
		EnvMeta:            []core.SandboxEnvMeta{{Key: "TOKEN", Last4: "9999"}},
		CreatedAt:          base,
		UpdatedAt:          base,
	}
	must(t, sa.CreateSandboxTemplate(ctx, tplA))

	cases["CreateSandboxTemplate"] = func(t *testing.T) {
		// Different org may reuse the same template name; OrgID is always forced to B.
		own := &core.CustomSandboxTemplate{
			OrgID: a.org.ID, Name: "arch-eval", Image: "archlinux:base", CPUMilli: 500, MemoryMB: 256, DiskMB: 128, PidsLimit: 128, IdleTimeoutSeconds: 300,
		}
		must(t, sb.CreateSandboxTemplate(ctx, own))
		if own.OrgID != b.org.ID {
			t.Fatalf("template created outside B: %s", own.OrgID)
		}
		if _, err := sa.SandboxTemplate(ctx, own.ID); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("A sees B's template: %v", err)
		}
		// Case-insensitive duplicate name within same org fails with ErrConflict.
		dupName := &core.CustomSandboxTemplate{
			Name: "ARCH-EVAL", Image: "alpine:3.21", CPUMilli: 500, MemoryMB: 256, DiskMB: 128, PidsLimit: 128, IdleTimeoutSeconds: 300,
		}
		if err := sb.CreateSandboxTemplate(ctx, dupName); !errors.Is(err, core.ErrConflict) {
			t.Fatalf("duplicate name in B: got %v, want ErrConflict", err)
		}
		must(t, sb.DeleteSandboxTemplate(ctx, own.ID))

		// Reusing A's template ID fails with ErrConflict.
		dupID := &core.CustomSandboxTemplate{ID: tplA.ID, Name: "other", Image: "alpine:3.21"}
		if err := sb.CreateSandboxTemplate(ctx, dupID); !errors.Is(err, core.ErrConflict) {
			t.Fatalf("reusing A's template id: got %v, want ErrConflict", err)
		}
	}
	cases["SandboxTemplate"] = func(t *testing.T) {
		_, err := sb.SandboxTemplate(ctx, tplA.ID)
		notFound(t, err)
	}
	cases["SandboxTemplates"] = func(t *testing.T) {
		list, err := sb.SandboxTemplates(ctx)
		must(t, err)
		for _, item := range list {
			if item.ID == tplA.ID || item.OrgID == a.org.ID {
				t.Fatalf("B listed A's template: %+v", item)
			}
		}
	}
	cases["UpdateSandboxTemplate"] = func(t *testing.T) {
		hijack := *tplA
		hijack.Name = "hijacked"
		notFound(t, sb.UpdateSandboxTemplate(ctx, &hijack))
		got, err := sa.SandboxTemplate(ctx, tplA.ID)
		must(t, err)
		if got.Name != "arch-eval" || !bytes.Equal(got.EnvCiphertext, []byte("tpl-cipher")) {
			t.Fatalf("A's template modified cross-tenant: %+v", got)
		}
	}
	cases["DeleteSandboxTemplate"] = func(t *testing.T) {
		notFound(t, sb.DeleteSandboxTemplate(ctx, tplA.ID))
		if _, err := sa.SandboxTemplate(ctx, tplA.ID); err != nil {
			t.Fatalf("A's template deleted cross-tenant: %v", err)
		}
	}
}

func TestOrgSandboxQuotasPersistence(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	sys := db.System()

	u := &core.User{Email: "sbxquota@example.com", Name: "Owner", PasswordHash: "hash"}
	must(t, sys.CreateUser(ctx, u))
	o := &core.Org{
		Slug:               "sbxorg",
		Name:               "Sandbox Org",
		MaxSandboxes:       12,
		MaxSandboxCPUMilli: 12000,
		MaxSandboxMemoryMB: 16384,
	}
	must(t, sys.CreateOrg(ctx, o, u.ID, &core.OrgKey{WrappedDEK: []byte("dek"), KEKVersion: 1}))

	got, err := db.Org(o.ID).Get(ctx)
	must(t, err)
	if got.MaxSandboxes != 12 || got.MaxSandboxCPUMilli != 12000 || got.MaxSandboxMemoryMB != 16384 {
		t.Fatalf("Get org sandbox quotas = (%d, %d, %d), want (12, 12000, 16384)",
			got.MaxSandboxes, got.MaxSandboxCPUMilli, got.MaxSandboxMemoryMB)
	}

	orgs, _, err := sys.OrgsForUser(ctx, u.ID)
	must(t, err)
	if len(orgs) != 1 || orgs[0].MaxSandboxes != 12 || orgs[0].MaxSandboxCPUMilli != 12000 || orgs[0].MaxSandboxMemoryMB != 16384 {
		t.Fatalf("OrgsForUser = %+v", orgs)
	}

	listed, err := sys.ListOrgs(ctx)
	must(t, err)
	if len(listed) != 1 || listed[0].MaxSandboxes != 12 || listed[0].MaxSandboxCPUMilli != 12000 || listed[0].MaxSandboxMemoryMB != 16384 {
		t.Fatalf("ListOrgs = %+v", listed)
	}

	got.MaxSandboxes = 25
	got.MaxSandboxCPUMilli = 20000
	got.MaxSandboxMemoryMB = 32768
	must(t, db.Org(o.ID).UpdateQuotas(ctx, got))

	updated, err := db.Org(o.ID).Get(ctx)
	must(t, err)
	if updated.MaxSandboxes != 25 || updated.MaxSandboxCPUMilli != 20000 || updated.MaxSandboxMemoryMB != 32768 {
		t.Fatalf("after UpdateQuotas = (%d, %d, %d), want (25, 20000, 32768)",
			updated.MaxSandboxes, updated.MaxSandboxCPUMilli, updated.MaxSandboxMemoryMB)
	}
}

func TestSandboxLifecycleAndSnapshots(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)

	t0 := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

	// Create a snapshot first so a sandbox can reference FromSnapshotID.
	snap1 := &core.SandboxSnapshot{
		Name:       "base-workspace",
		Template:   "python",
		Image:      "python:3.13-slim",
		StorageKey: "org/snap-1.tar.zst.enc",
		SHA256:     "abc123",
		SizeBytes:  4096,
		CreatedBy:  g.user.ID,
		CreatedAt:  t0,
	}
	must(t, os.CreateSandboxSnapshot(ctx, snap1))
	if snap1.ID == "" {
		t.Fatal("snapshot ID was not generated")
	}

	gotSnap, err := os.SandboxSnapshot(ctx, snap1.ID)
	must(t, err)
	if gotSnap.Name != snap1.Name || gotSnap.StorageKey != snap1.StorageKey || gotSnap.SizeBytes != 4096 {
		t.Fatalf("SandboxSnapshot = %+v", gotSnap)
	}

	regCred := &core.RegistryCredential{
		ID:       ids.New("rcr"),
		Name:     "test-ghcr",
		Server:   "ghcr.io",
		Username: "bot",
	}
	must(t, os.CreateRegistryCredential(ctx, regCred, store.SealedSecret{Cipher: []byte("c"), Nonce: []byte("n")}))

	sbx := &core.Sandbox{
		ProjectID:            g.project.ID,
		CreatedBy:            g.user.ID,
		Name:                 "agent-runner",
		Template:             "python",
		Image:                "python:3.13-slim",
		RegistryCredentialID: regCred.ID,
		NodeID:               "nod_1",
		Status:               core.SandboxCreating,
		CPUMilli:             2000,
		MemoryMB:             1024,
		DiskMB:               512,
		PidsLimit:            256,
		NetworkMode:          core.SandboxNetworkAllowlist,
		EgressAllowlist:      []string{"pypi.org", "github.com"},
		RuntimeMode:          core.SandboxRuntimeRunsc,
		RootfsMode:           core.SandboxRootfsReadonly,
		EnvCiphertext:        []byte("ciphertext-bytes"),
		EnvNonce:             []byte("nonce-bytes"),
		EnvMeta:              []core.SandboxEnvMeta{{Key: "OPENAI_API_KEY", Last4: "9876"}},
		FromSnapshotID:       snap1.ID,
		IdleTimeoutSeconds:   300,
		LastActivityAt:       t0,
		ExpiresAt:            t0.Add(5 * time.Minute),
		HardExpiresAt:        t0.Add(24 * time.Hour),
		CreatedAt:            t0,
	}
	must(t, os.CreateSandbox(ctx, sbx))
	if sbx.ID == "" {
		t.Fatal("sandbox ID was not generated")
	}

	// Read back and verify all fields.
	got, err := os.Sandbox(ctx, sbx.ID)
	must(t, err)
	if got.Status != core.SandboxCreating || got.NetworkMode != core.SandboxNetworkAllowlist ||
		!reflect.DeepEqual(got.EgressAllowlist, []string{"pypi.org", "github.com"}) ||
		!bytes.Equal(got.EnvCiphertext, []byte("ciphertext-bytes")) ||
		!bytes.Equal(got.EnvNonce, []byte("nonce-bytes")) ||
		!reflect.DeepEqual(got.EnvMeta, []core.SandboxEnvMeta{{Key: "OPENAI_API_KEY", Last4: "9876"}}) ||
		got.FromSnapshotID != snap1.ID || got.CPUMilli != 2000 || got.MemoryMB != 1024 {
		t.Fatalf("Sandbox after create = %+v", got)
	}

	// Active usage includes creating sandboxes.
	cnt, cpu, mem, err := os.ActiveSandboxUsage(ctx)
	must(t, err)
	if cnt != 1 || cpu != 2000 || mem != 1024 {
		t.Fatalf("ActiveSandboxUsage (creating) = (%d, %d, %d)", cnt, cpu, mem)
	}

	// Transition to running.
	exp1 := t0.Add(10 * time.Minute)
	must(t, os.UpdateSandboxRunning(ctx, sbx.ID, "nod_2", "ctr_abc", exp1))
	got, err = os.Sandbox(ctx, sbx.ID)
	must(t, err)
	if got.Status != core.SandboxRunning || got.NodeID != "nod_2" || got.ContainerID != "ctr_abc" || !got.ExpiresAt.Equal(exp1) {
		t.Fatalf("after UpdateSandboxRunning = %+v", got)
	}

	// TouchSandbox refreshes last_activity_at, expires_at, and idle_timeout_seconds.
	t1 := t0.Add(3 * time.Minute)
	exp2 := t1.Add(20 * time.Minute)
	touched, err := os.TouchSandbox(ctx, sbx.ID, t1, exp2, 1200)
	must(t, err)
	if !touched.LastActivityAt.Equal(t1) || !touched.ExpiresAt.Equal(exp2) || touched.IdleTimeoutSeconds != 1200 {
		t.Fatalf("TouchSandbox = %+v", touched)
	}

	// TouchSandbox with idleTimeoutSec=0 keeps existing idle_timeout_seconds and clamps expires_at to hard_expires_at.
	t2 := t0.Add(23 * time.Hour)
	touched, err = os.TouchSandbox(ctx, sbx.ID, t2, t0.Add(30*time.Hour), 0)
	must(t, err)
	if touched.IdleTimeoutSeconds != 1200 || !touched.ExpiresAt.Equal(sbx.HardExpiresAt) {
		t.Fatalf("TouchSandbox hard clamp = %+v", touched)
	}

	// UpdateSandboxPreviewPorts persists TokenHash despite json:"-" on core.SandboxPreviewPort.
	ports := []core.SandboxPreviewPort{
		{
			ContainerPort: 5173,
			HostPort:      41234,
			BackendAddr:   "100.64.0.2:41234",
			Hostname:      "sbx1-5173.alpha.preview.berth.test",
			Protected:     true,
			TokenHash:     "sha256:secret-token-hash",
			CreatedAt:     t1,
		},
	}
	must(t, os.UpdateSandboxPreviewPorts(ctx, sbx.ID, ports))
	got, err = os.Sandbox(ctx, sbx.ID)
	must(t, err)
	if len(got.PreviewPorts) != 1 || got.PreviewPorts[0].TokenHash != "sha256:secret-token-hash" ||
		got.PreviewPorts[0].BackendAddr != "100.64.0.2:41234" || !got.PreviewPorts[0].Protected {
		t.Fatalf("PreviewPorts round-trip = %+v", got.PreviewPorts)
	}

	// Second sandbox on another node to test listing & filters.
	sbx2 := &core.Sandbox{
		Name:      "second-box",
		Image:     "alpine:3.21",
		NodeID:    "nod_3",
		Status:    core.SandboxFailed,
		CPUMilli:  500,
		MemoryMB:  256,
		Error:     "image pull denied",
		CreatedAt: t0.Add(time.Minute),
	}
	must(t, os.CreateSandbox(ctx, sbx2))

	all, err := os.Sandboxes(ctx, "", "", 10)
	must(t, err)
	if len(all) != 2 || all[0].ID != sbx2.ID || all[1].ID != sbx.ID {
		t.Fatalf("Sandboxes newest-first = %+v", all)
	}
	limited, err := os.Sandboxes(ctx, "", "", 1)
	must(t, err)
	if len(limited) != 1 || limited[0].ID != sbx2.ID {
		t.Fatalf("Sandboxes limit=1 = %+v", limited)
	}
	byStatus, err := os.Sandboxes(ctx, string(core.SandboxRunning), "", 10)
	must(t, err)
	if len(byStatus) != 1 || byStatus[0].ID != sbx.ID {
		t.Fatalf("Sandboxes status=running = %+v", byStatus)
	}
	byNode, err := os.Sandboxes(ctx, "", "nod_3", 10)
	must(t, err)
	if len(byNode) != 1 || byNode[0].ID != sbx2.ID {
		t.Fatalf("Sandboxes node=nod_3 = %+v", byNode)
	}

	// Failed sandbox does not count toward active usage.
	cnt, cpu, mem, err = os.ActiveSandboxUsage(ctx)
	must(t, err)
	if cnt != 1 || cpu != 2000 || mem != 1024 {
		t.Fatalf("ActiveSandboxUsage with failed sandbox = (%d, %d, %d)", cnt, cpu, mem)
	}

	// Stop sandbox, verify ContainerID is preserved when passing empty containerID,
	// verify ClearSandboxSecrets clears ciphertext/nonce but keeps EnvMeta,
	// verify TouchSandbox and UpdateSandboxRunning reject stopped sandboxes.
	stoppedAt := t0.Add(15 * time.Minute)
	must(t, os.UpdateSandboxState(ctx, sbx.ID, core.SandboxStopped, "", "user killed", stoppedAt))
	must(t, os.ClearSandboxSecrets(ctx, sbx.ID))

	got, err = os.Sandbox(ctx, sbx.ID)
	must(t, err)
	if got.Status != core.SandboxStopped || got.ContainerID != "ctr_abc" || got.Error != "user killed" ||
		!got.StoppedAt.Equal(stoppedAt) || len(got.EnvCiphertext) != 0 || len(got.EnvNonce) != 0 ||
		len(got.EnvMeta) != 1 || got.EnvMeta[0].Key != "OPENAI_API_KEY" {
		t.Fatalf("after stop + clear secrets = %+v", got)
	}

	if _, err := os.TouchSandbox(ctx, sbx.ID, t0.Add(20*time.Minute), t0.Add(25*time.Minute), 300); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("TouchSandbox on stopped sandbox: got %v, want ErrNotFound", err)
	}
	if err := os.UpdateSandboxRunning(ctx, sbx.ID, "nod_2", "ctr_abc", t0.Add(25*time.Minute)); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("UpdateSandboxRunning on stopped sandbox: got %v, want ErrNotFound", err)
	}

	cnt, cpu, mem, err = os.ActiveSandboxUsage(ctx)
	must(t, err)
	if cnt != 0 || cpu != 0 || mem != 0 {
		t.Fatalf("ActiveSandboxUsage after stop = (%d, %d, %d), want (0, 0, 0)", cnt, cpu, mem)
	}

	// Snapshot ordering and deletion.
	snap2 := &core.SandboxSnapshot{
		SandboxID:  sbx.ID,
		Name:       "after-run",
		Image:      "python:3.13-slim",
		StorageKey: "org/snap-2.tar.zst.enc",
		SizeBytes:  8192,
		CreatedAt:  t0.Add(10 * time.Minute),
	}
	must(t, os.CreateSandboxSnapshot(ctx, snap2))
	snaps, err := os.SandboxSnapshots(ctx)
	must(t, err)
	if len(snaps) != 2 || snaps[0].ID != snap2.ID || snaps[1].ID != snap1.ID {
		t.Fatalf("SandboxSnapshots newest-first = %+v", snaps)
	}
	must(t, os.DeleteSandboxSnapshot(ctx, snap1.ID))
	if _, err := os.SandboxSnapshot(ctx, snap1.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("deleted snapshot still found: %v", err)
	}

	must(t, os.DeleteSandbox(ctx, sbx.ID))
	if _, err := os.Sandbox(ctx, sbx.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("deleted sandbox still found: %v", err)
	}
}

func TestSandboxSystemQueries(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 1)
	b := buildGraph(t, db, "bravo", 2)
	sa, sb, sys := db.Org(a.org.ID), db.Org(b.org.ID), db.System()

	nowT := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	// 1. Running, expired by idle expires_at (org A, node 1).
	expIdle := &core.Sandbox{
		Image:         "alpine:3.21",
		NodeID:        "nod_1",
		ContainerID:   "ctr_1",
		Status:        core.SandboxRunning,
		CreatedAt:     nowT.Add(-20 * time.Minute),
		ExpiresAt:     nowT.Add(-1 * time.Minute),
		HardExpiresAt: nowT.Add(23 * time.Hour),
		PreviewPorts: []core.SandboxPreviewPort{
			{ContainerPort: 3000, BackendAddr: "10.0.0.1:30001", Hostname: "p1.alpha.preview.test", Protected: true, TokenHash: "tok1"},
			{ContainerPort: 3001, BackendAddr: "", Hostname: "incomplete.alpha.preview.test"},
		},
	}
	must(t, sa.CreateSandbox(ctx, expIdle))

	// 2. Creating, expired by hard_expires_at even though expires_at is in the future (org B, node 1).
	expHard := &core.Sandbox{
		Image:         "alpine:3.21",
		NodeID:        "nod_1",
		ContainerID:   "ctr_2",
		Status:        core.SandboxCreating,
		CreatedAt:     nowT.Add(-25 * time.Hour),
		ExpiresAt:     nowT.Add(10 * time.Minute),
		HardExpiresAt: nowT.Add(-1 * time.Hour),
		PreviewPorts: []core.SandboxPreviewPort{
			// Creating sandboxes must NOT appear in AllActiveSandboxPreviewRoutes.
			{ContainerPort: 8000, BackendAddr: "10.0.0.1:30002", Hostname: "creating.bravo.preview.test"},
		},
	}
	must(t, sb.CreateSandbox(ctx, expHard))

	// 3. Running, NOT expired (org B, node 2), with preview port.
	live := &core.Sandbox{
		Image:         "node:22-slim",
		NodeID:        "nod_2",
		ContainerID:   "ctr_3",
		Status:        core.SandboxRunning,
		CreatedAt:     nowT.Add(-10 * 24 * time.Hour), // old created_at, but active so MUST NOT be pruned!
		ExpiresAt:     nowT.Add(30 * time.Minute),
		HardExpiresAt: nowT.Add(20 * time.Hour),
		PreviewPorts: []core.SandboxPreviewPort{
			{ContainerPort: 5173, BackendAddr: "10.0.0.2:40001", Hostname: "p2.bravo.preview.test", Protected: false, TokenHash: "tok2"},
		},
	}
	must(t, sb.CreateSandbox(ctx, live))

	// 4. Stopped with old stopped_at -> should be pruned, must not appear in expired/active/routes.
	oldStopped := &core.Sandbox{
		Image:         "alpine:3.21",
		NodeID:        "nod_1",
		Status:        core.SandboxStopped,
		CreatedAt:     nowT.Add(-10 * 24 * time.Hour),
		ExpiresAt:     nowT.Add(-9 * 24 * time.Hour),
		HardExpiresAt: nowT.Add(-9 * 24 * time.Hour),
		StoppedAt:     nowT.Add(-8 * 24 * time.Hour),
		PreviewPorts: []core.SandboxPreviewPort{
			{ContainerPort: 3000, BackendAddr: "10.0.0.1:30099", Hostname: "stopped.alpha.preview.test"},
		},
	}
	must(t, sa.CreateSandbox(ctx, oldStopped))

	// 5. Failed with stopped_at=0 and old created_at -> should be pruned.
	oldFailedNoStopped := &core.Sandbox{
		Image:     "alpine:3.21",
		Status:    core.SandboxFailed,
		CreatedAt: nowT.Add(-8 * 24 * time.Hour),
	}
	must(t, sa.CreateSandbox(ctx, oldFailedNoStopped))

	// 6. Stopped recently (old created_at, recent stopped_at) -> must NOT be pruned.
	recentStopped := &core.Sandbox{
		Image:     "alpine:3.21",
		Status:    core.SandboxExpired,
		CreatedAt: nowT.Add(-9 * 24 * time.Hour),
		StoppedAt: nowT.Add(-2 * 24 * time.Hour),
	}
	must(t, sb.CreateSandbox(ctx, recentStopped))

	// ExpiredSandboxes across orgs.
	expired, err := sys.ExpiredSandboxes(ctx, nowT, 10)
	must(t, err)
	if len(expired) != 2 {
		t.Fatalf("ExpiredSandboxes = %+v, want 2", expired)
	}
	gotExpIDs := map[string]bool{expired[0].ID: true, expired[1].ID: true}
	if !gotExpIDs[expIdle.ID] || !gotExpIDs[expHard.ID] {
		t.Fatalf("ExpiredSandboxes IDs = %+v, want %s and %s", expired, expIdle.ID, expHard.ID)
	}
	expLim, err := sys.ExpiredSandboxes(ctx, nowT, 1)
	must(t, err)
	if len(expLim) != 1 {
		t.Fatalf("ExpiredSandboxes limit=1 = %+v", expLim)
	}

	// An unresolved resuming sandbox with a past pre-pause expires_at must be excluded from
	// ExpiredSandboxes (reaper must not destroy its retained checkpoint before reconciliation)
	// while still appearing in ActiveSandboxesByNode for Hello reconciliation.
	resumingPast := &core.Sandbox{
		Image:         "alpine:3.21",
		Status:        core.SandboxResuming,
		NodeID:        "nod_3",
		CreatedAt:     nowT.Add(-time.Hour),
		ExpiresAt:     nowT.Add(-15 * time.Minute),
		HardExpiresAt: nowT.Add(-5 * time.Minute),
	}
	must(t, sa.CreateSandbox(ctx, resumingPast))
	expAfterResuming, err := sys.ExpiredSandboxes(ctx, nowT, 10)
	must(t, err)
	for _, ref := range expAfterResuming {
		if ref.ID == resumingPast.ID {
			t.Fatalf("ExpiredSandboxes must exclude resuming sandbox %s", resumingPast.ID)
		}
	}
	onNode3, err := sys.ActiveSandboxesByNode(ctx, "nod_3")
	must(t, err)
	if len(onNode3) != 1 || onNode3[0].ID != resumingPast.ID {
		t.Fatalf("ActiveSandboxesByNode(nod_3) = %+v, want resuming sandbox %s", onNode3, resumingPast.ID)
	}

	// ActiveSandboxesByNode.
	onNode1, err := sys.ActiveSandboxesByNode(ctx, "nod_1")
	must(t, err)
	if len(onNode1) != 2 {
		t.Fatalf("ActiveSandboxesByNode(nod_1) = %+v, want 2", onNode1)
	}
	onNode2, err := sys.ActiveSandboxesByNode(ctx, "nod_2")
	must(t, err)
	if len(onNode2) != 1 || onNode2[0].ID != live.ID || onNode2[0].OrgID != b.org.ID {
		t.Fatalf("ActiveSandboxesByNode(nod_2) = %+v", onNode2)
	}

	// AllActiveSandboxPreviewRoutes: only running sandboxes with non-empty Hostname and BackendAddr.
	routes, err := sys.AllActiveSandboxPreviewRoutes(ctx)
	must(t, err)
	if len(routes) != 2 {
		t.Fatalf("AllActiveSandboxPreviewRoutes = %+v, want 2", routes)
	}
	byHost := map[string]core.SandboxPreviewRoute{}
	for _, r := range routes {
		byHost[r.Hostname] = r
	}
	if r, ok := byHost["p1.alpha.preview.test"]; !ok || r.SandboxID != expIdle.ID || r.OrgID != a.org.ID || r.NodeID != "nod_1" || r.BackendAddr != "10.0.0.1:30001" || !r.Protected || r.TokenHash != "tok1" {
		t.Fatalf("route p1 = %+v (ok=%v)", r, ok)
	}
	if r, ok := byHost["p2.bravo.preview.test"]; !ok || r.SandboxID != live.ID || r.OrgID != b.org.ID || r.NodeID != "nod_2" || r.BackendAddr != "10.0.0.2:40001" || r.Protected || r.TokenHash != "tok2" {
		t.Fatalf("route p2 = %+v (ok=%v)", r, ok)
	}

	// PruneOldSandboxes (7 day retention).
	pruned, err := sys.PruneOldSandboxes(ctx, nowT.Add(-7*24*time.Hour))
	must(t, err)
	if pruned != 2 {
		t.Fatalf("PruneOldSandboxes deleted %d, want 2", pruned)
	}
	if _, err := sa.Sandbox(ctx, oldStopped.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("oldStopped should be pruned: %v", err)
	}
	if _, err := sa.Sandbox(ctx, oldFailedNoStopped.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("oldFailedNoStopped should be pruned: %v", err)
	}
	// Active sandbox with old created_at and recently stopped sandbox must survive.
	if _, err := sb.Sandbox(ctx, live.ID); err != nil {
		t.Fatalf("active sandbox was pruned: %v", err)
	}
	if _, err := sb.Sandbox(ctx, recentStopped.ID); err != nil {
		t.Fatalf("recentStopped sandbox was pruned: %v", err)
	}
}

func TestSandboxRefCreatedAtPreviewStateAndMonotonicTouch(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	sys := db.System()

	t0 := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	sbx := &core.Sandbox{
		Image:              "alpine:3.21",
		NodeID:             "nod_1",
		Status:             core.SandboxCreating,
		IdleTimeoutSeconds: 300,
		LastActivityAt:     t0,
		ExpiresAt:          t0.Add(5 * time.Minute),
		HardExpiresAt:      t0.Add(24 * time.Hour),
		CreatedAt:          t0,
	}
	must(t, os.CreateSandbox(ctx, sbx))

	// H9: ActiveSandboxesByNode and ExpiredSandboxes populate CreatedAt.
	refs, err := sys.ActiveSandboxesByNode(ctx, "nod_1")
	must(t, err)
	if len(refs) != 1 || !refs[0].CreatedAt.Equal(t0) {
		t.Fatalf("ActiveSandboxesByNode CreatedAt = %+v, want %v", refs, t0)
	}
	expRefs, err := sys.ExpiredSandboxes(ctx, t0.Add(10*time.Minute), 10)
	must(t, err)
	if len(expRefs) != 1 || !expRefs[0].CreatedAt.Equal(t0) {
		t.Fatalf("ExpiredSandboxes CreatedAt = %+v, want %v", expRefs, t0)
	}

	// H10: UpdateSandboxPreviewPorts with non-empty ports requires status='running',
	// while clearing (empty slice) works in any state.
	port := core.SandboxPreviewPort{
		ContainerPort: 3000,
		HostPort:      41000,
		BackendAddr:   "10.0.0.1:41000",
		Hostname:      "sbx-3000.alpha.preview.test",
		Protected:     true,
		CreatedAt:     t0,
	}
	if err := os.UpdateSandboxPreviewPorts(ctx, sbx.ID, []core.SandboxPreviewPort{port}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("UpdateSandboxPreviewPorts on creating sandbox = %v, want ErrNotFound", err)
	}
	must(t, os.UpdateSandboxRunning(ctx, sbx.ID, "nod_1", "ctr_1", t0.Add(5*time.Minute)))
	must(t, os.UpdateSandboxPreviewPorts(ctx, sbx.ID, []core.SandboxPreviewPort{port}))

	// M8: ExtendTimeout (idleTimeoutSec > 0) raises expires_at to t0+30m.
	extExp := t0.Add(30 * time.Minute)
	updated, err := os.TouchSandbox(ctx, sbx.ID, t0.Add(time.Minute), extExp, 1800)
	must(t, err)
	if !updated.ExpiresAt.Equal(extExp) || updated.IdleTimeoutSeconds != 1800 {
		t.Fatalf("extend TouchSandbox = %+v", updated)
	}

	// A stale activity touch (idleTimeoutSec == 0) passing an earlier expiresAt (computed from
	// stale 300s idle timeout) MUST NOT shrink expires_at and instead uses the current 1800s timeout.
	staleTouchAt := t0.Add(2 * time.Minute)
	staleExp := staleTouchAt.Add(5 * time.Minute) // t0+7m < t0+30m!
	touched, err := os.TouchSandbox(ctx, sbx.ID, staleTouchAt, staleExp, 0)
	must(t, err)
	wantExp := staleTouchAt.Add(30 * time.Minute) // t0+32m (using persisted 1800s)
	if !touched.ExpiresAt.Equal(wantExp) || touched.IdleTimeoutSeconds != 1800 {
		t.Fatalf("monotonic TouchSandbox = %+v, want expires_at=%v", touched, wantExp)
	}

	// Even an activity touch with an older lastActivity and older expiresAt must never shrink expires_at.
	olderTouched, err := os.TouchSandbox(ctx, sbx.ID, t0, t0.Add(5*time.Minute), 0)
	must(t, err)
	if !olderTouched.ExpiresAt.Equal(wantExp) || !olderTouched.LastActivityAt.Equal(staleTouchAt) {
		t.Fatalf("stale TouchSandbox shrank timestamps: %+v, want last=%v exp=%v", olderTouched, staleTouchAt, wantExp)
	}

	// Explicit shorten (idleTimeoutSec > 0) updates both idle_timeout_seconds and expires_at.
	shortExp := t0.Add(4 * time.Minute)
	shortened, err := os.TouchSandbox(ctx, sbx.ID, t0.Add(3*time.Minute), shortExp, 60)
	must(t, err)
	if !shortened.ExpiresAt.Equal(shortExp) || shortened.IdleTimeoutSeconds != 60 {
		t.Fatalf("explicit shorten TouchSandbox = %+v, want exp=%v idle=60", shortened, shortExp)
	}

	// H10: Stopping sandbox rejects non-empty preview port write, allows clearing to nil/empty.
	must(t, os.UpdateSandboxState(ctx, sbx.ID, core.SandboxStopped, "", "killed", t0.Add(5*time.Minute)))
	if err := os.UpdateSandboxPreviewPorts(ctx, sbx.ID, []core.SandboxPreviewPort{port}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("UpdateSandboxPreviewPorts on stopped sandbox = %v, want ErrNotFound", err)
	}
	must(t, os.UpdateSandboxPreviewPorts(ctx, sbx.ID, nil))
	got, err := os.Sandbox(ctx, sbx.ID)
	must(t, err)
	if len(got.PreviewPorts) != 0 {
		t.Fatalf("expected cleared preview ports, got %+v", got.PreviewPorts)
	}
}

func TestSandboxCreateRejectsDeletingProjectAndEnforcesTemplateCap(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)

	// Deleting project rejects new sandbox bindings inside the transaction.
	must(t, os.MarkProjectDeleting(ctx, g.project.ID))
	if err := os.CreateSandbox(ctx, &core.Sandbox{ProjectID: g.project.ID, Image: "alpine:3.21"}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("CreateSandbox on deleting project = %v, want ErrConflict", err)
	}

	// Custom template cap (MaxCustomSandboxTemplatesPerOrg = 50) enforced atomically inside tx
	// even under concurrent creates.
	var wg sync.WaitGroup
	errs := make(chan error, core.MaxCustomSandboxTemplatesPerOrg+10)
	for i := range core.MaxCustomSandboxTemplatesPerOrg + 10 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			errs <- os.CreateSandboxTemplate(ctx, &core.CustomSandboxTemplate{
				Name:  fmt.Sprintf("tpl-%03d", n),
				Image: "alpine:3.21",
			})
		}(i)
	}
	wg.Wait()
	close(errs)

	created, quotaErrs := 0, 0
	for err := range errs {
		switch {
		case err == nil:
			created++
		case errors.Is(err, core.ErrQuotaExceeded):
			quotaErrs++
		default:
			t.Fatalf("unexpected CreateSandboxTemplate error: %v", err)
		}
	}
	if created != core.MaxCustomSandboxTemplatesPerOrg || quotaErrs != 10 {
		t.Fatalf("concurrent template creates: created=%d quotaErrs=%d, want %d and 10",
			created, quotaErrs, core.MaxCustomSandboxTemplatesPerOrg)
	}
	list, err := os.SandboxTemplates(ctx)
	must(t, err)
	if len(list) != core.MaxCustomSandboxTemplatesPerOrg {
		t.Fatalf("persisted template count = %d, want %d", len(list), core.MaxCustomSandboxTemplatesPerOrg)
	}
}

func TestSandboxPlatformPersistenceAndUsageLedger(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "ledger", 1)
	os := db.Org(g.org.ID)
	sys := db.System()

	base := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	sbx := &core.Sandbox{
		ProjectID:               g.project.ID,
		Name:                    "persistent-box",
		Template:                "python",
		Image:                   "python:3.13-slim",
		NodeID:                  "nod_1",
		Status:                  core.SandboxRunning,
		CPUMilli:                2000,
		MemoryMB:                1024,
		DiskMB:                  2048,
		StorageMode:             core.SandboxStorageVolume,
		WorkspaceMode:           core.SandboxWorkspaceReadOnly,
		LifecycleMode:           core.SandboxLifecyclePersistent,
		IdleAction:              core.SandboxIdlePause,
		VolumeName:              "berth-sbx-vol-1",
		ExternalUserID:          "enduser_42",
		EgressSecretsCiphertext: []byte("es-cipher"),
		EgressSecretsNonce:      []byte("es-nonce"),
		EgressSecretsMeta:       []core.SandboxEgressSecretMeta{{Name: "openai", TargetBaseURL: "https://api.openai.com", HeaderName: "Authorization", HeaderPrefix: "Bearer ", Last4: "9876"}},
		CreatedAt:               base,
		LastActivityAt:          base,
	}
	must(t, os.CreateSandbox(ctx, sbx))

	got, err := os.Sandbox(ctx, sbx.ID)
	must(t, err)
	if got.StorageMode != core.SandboxStorageVolume || got.WorkspaceMode != core.SandboxWorkspaceReadOnly || got.LifecycleMode != core.SandboxLifecyclePersistent || got.IdleAction != core.SandboxIdlePause {
		t.Fatalf("unexpected persistence fields: %+v", got)
	}
	if got.TokenEpoch != 1 || got.ExternalUserID != "enduser_42" || len(got.EgressSecretsMeta) != 1 {
		t.Fatalf("unexpected token/user/secret fields: %+v", got)
	}

	// Token epoch bump.
	ep, err := os.BumpSandboxTokenEpoch(ctx, sbx.ID)
	must(t, err)
	if ep != 2 {
		t.Fatalf("BumpSandboxTokenEpoch = %d, want 2", ep)
	}

	// Checkpoint + paused quota accounting.
	must(t, os.UpdateSandboxCheckpoint(ctx, sbx.ID, core.SandboxCheckpointLocal, "ckpt_1", "", 512<<20, "linux/amd64:avx2"))
	must(t, os.UpdateSandboxState(ctx, sbx.ID, core.SandboxPaused, "", "", base.Add(time.Hour)))
	paused, storageMB, err := os.RetainedSandboxUsage(ctx)
	must(t, err)
	if paused != 1 || storageMB != 2048+512 {
		t.Fatalf("RetainedSandboxUsage = (%d, %d), want (1, %d)", paused, storageMB, 2048+512)
	}

	// PruneOldSandboxes must NEVER delete paused or volume-backed stopped sandboxes.
	pruned, err := sys.PruneOldSandboxes(ctx, base.Add(30*24*time.Hour))
	must(t, err)
	if pruned != 0 {
		t.Fatalf("PruneOldSandboxes pruned %d retained sandboxes, want 0", pruned)
	}

	// Insert immutable usage slices (idempotent on duplicate).
	sl := &core.SandboxUsageSlice{
		SandboxID:         sbx.ID,
		ProjectID:         g.project.ID,
		ExternalUserID:    "enduser_42",
		Template:          "python",
		NodeID:            "nod_1",
		State:             core.SandboxRunning,
		StorageMode:       core.SandboxStorageVolume,
		CPUMilli:          2000,
		MemoryMB:          1024,
		DiskMB:            2048,
		WindowStart:       base,
		DurationSeconds:   60,
		VCPUSeconds:       120,
		CPUCoreSeconds:    45,
		MemoryGiBSeconds:  60,
		StorageGiBSeconds: 120,
		ExecCount:         5,
	}
	ok1, err := os.InsertSandboxUsageSlice(ctx, sl)
	must(t, err)
	ok2, err := os.InsertSandboxUsageSlice(ctx, sl)
	must(t, err)
	if !ok1 || ok2 {
		t.Fatalf("idempotency failed: ok1=%v ok2=%v", ok1, ok2)
	}

	// Delete the sandbox row completely and verify usage ledger survives intact!
	must(t, os.DeleteSandbox(ctx, sbx.ID))
	dayBuckets, err := os.QuerySandboxUsage(ctx, store.SandboxUsageQuery{
		From: base.Add(-time.Hour), To: base.Add(time.Hour), Granularity: "day", GroupBy: "external_user",
	})
	must(t, err)
	if len(dayBuckets) != 1 || dayBuckets[0].ExternalUserID != "enduser_42" || dayBuckets[0].ActiveSeconds != 60 || dayBuckets[0].ExecCount != 5 {
		t.Fatalf("daily usage ledger after sandbox delete = %+v", dayBuckets)
	}
	hourBuckets, err := os.QuerySandboxUsage(ctx, store.SandboxUsageQuery{
		From: base.Add(-time.Hour), To: base.Add(time.Hour), Granularity: "hour", GroupBy: "sandbox",
	})
	must(t, err)
	if len(hourBuckets) != 1 || hourBuckets[0].SandboxID != sbx.ID || hourBuckets[0].Bucket != "2026-06-15T10:00:00Z" {
		t.Fatalf("hourly usage ledger = %+v", hourBuckets)
	}

	// Pruning old raw slices preserves sandbox_usage_daily permanently.
	prunedSlices, err := sys.PruneOldSandboxUsageSlices(ctx, base.Add(time.Hour))
	must(t, err)
	if prunedSlices != 1 {
		t.Fatalf("PruneOldSandboxUsageSlices = %d, want 1", prunedSlices)
	}
	dayAfterPrune, err := os.QuerySandboxUsage(ctx, store.SandboxUsageQuery{Granularity: "day", GroupBy: "external_user"})
	must(t, err)
	if len(dayAfterPrune) != 1 || dayAfterPrune[0].ActiveSeconds != 60 {
		t.Fatalf("daily usage lost after raw slice prune: %+v", dayAfterPrune)
	}
}

func TestSandboxStartupAndImageUpdate(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "startup", 1)
	os := db.Org(g.org.ID)
	now := time.Now().UTC().Truncate(time.Millisecond)
	sbx := &core.Sandbox{
		Name: "box", Image: "debian:13", NodeID: removalNode(t, db), Status: core.SandboxRunning,
		StorageMode: core.SandboxStorageVolume, LifecycleMode: core.SandboxLifecyclePersistent, VolumeName: "berth-sbx-1",
		Startup: &core.SandboxStartup{
			Argv: []string{"/usr/local/bin/bosun", "daemon"}, Cwd: "/home/user",
			Env: []core.SandboxEnvMeta{{Key: "TOKEN", Last4: "1234"}}, Restart: core.SandboxRestartAlways,
		},
		StartupEnvCiphertext: []byte("sc"), StartupEnvNonce: []byte("sn"),
		LastActivityAt: now, ExpiresAt: now.Add(time.Hour), CreatedAt: now,
	}
	must(t, os.CreateSandbox(ctx, sbx))
	got, err := os.Sandbox(ctx, sbx.ID)
	must(t, err)
	if !reflect.DeepEqual(got.Startup, sbx.Startup) || string(got.StartupEnvCiphertext) != "sc" || string(got.StartupEnvNonce) != "sn" {
		t.Fatalf("startup did not round trip: %+v", got.Startup)
	}
	if err := os.UpdateSandboxImage(ctx, sbx.ID, "", "debian:14", ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("image of a running sandbox changed: %v", err)
	}
	must(t, os.UpdateSandboxState(ctx, sbx.ID, core.SandboxStopped, "", "", now))
	must(t, os.UpdateSandboxImage(ctx, sbx.ID, "tpl", "debian:14", ""))
	got, err = os.Sandbox(ctx, sbx.ID)
	must(t, err)
	if got.Image != "debian:14" || got.Template != "tpl" || got.VolumeName != "berth-sbx-1" {
		t.Fatalf("after image update: %+v", got)
	}
	must(t, os.ClearSandboxSecrets(ctx, sbx.ID))
	must(t, os.UpdateSandboxState(ctx, sbx.ID, core.SandboxRunning, "", "", time.Time{}))
	must(t, os.ReleaseSandboxVolume(ctx, sbx.ID, core.SandboxExpired, "expired", now, now.Add(time.Minute)))
	if got, err := os.Sandbox(ctx, sbx.ID); err != nil || got.Status != core.SandboxExpired || got.Error != "expired" || !got.StoppedAt.Equal(now) || len(got.StartupEnvCiphertext) != 0 {
		t.Fatalf("released sandbox = %+v, %v; want it expired without secrets", got, err)
	}
	for _, c := range []struct {
		at   time.Duration
		want int
	}{{0, 0}, {time.Minute, 1}, {2 * time.Minute, 0}, {time.Hour, 1}} {
		due, err := db.System().ClaimSandboxRemovals(ctx, now.Add(c.at), now.Add(c.at+10*time.Minute), 5)
		must(t, err)
		if len(due) != c.want || (c.want == 1 && (due[0].ID != sbx.ID || due[0].NodeID != sbx.NodeID || due[0].OrgID != sbx.OrgID)) {
			t.Fatalf("removals due after %s = %+v, want %d", c.at, due, c.want)
		}
	}
	got, err = os.Sandbox(ctx, sbx.ID)
	must(t, err)
	refs, err := db.System().SandboxRemovalsByNode(ctx, sbx.NodeID)
	must(t, err)
	if len(refs) != 1 || refs[0].ID != sbx.ID || refs[0].OrgID != sbx.OrgID {
		t.Fatalf("recorded removals = %+v", refs)
	}
	must(t, db.Org("org_other").FinishSandboxRemoval(ctx, sbx.ID)) // another organization's removal stays
	if refs, _ := db.System().SandboxRemovalsByNode(ctx, sbx.NodeID); len(refs) != 1 {
		t.Fatal("another organization finished the removal")
	}
	must(t, os.FinishSandboxRemoval(ctx, sbx.ID))
	if refs, _ := db.System().SandboxRemovalsByNode(ctx, sbx.NodeID); len(refs) != 0 {
		t.Fatalf("removals after finish = %+v", refs)
	}
	if got.VolumeName != "" || len(got.StartupEnvCiphertext) != 0 || got.Startup == nil {
		t.Fatalf("after release and clear: %+v", got)
	}
	if err := os.UpdateSandboxImage(ctx, sbx.ID, "", "debian:13", ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("image of a released sandbox changed: %v", err)
	}
}

// removalNode creates a node: a removal is recorded only for one that still exists.
func removalNode(t *testing.T, db *DB) string {
	t.Helper()
	n := &core.Node{Name: "machines", Status: core.NodeOnline, BackendIP: "127.0.0.1"}
	must(t, db.System().UpsertNode(context.Background(), n))
	return n.ID
}
