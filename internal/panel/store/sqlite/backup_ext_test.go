package sqlite

import (
	"context"
	"errors"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func addBackupExtCrossTenantCases(t *testing.T, db *DB, a, b *graph, cases map[string]func(*testing.T)) {
	ctx := context.Background()
	sa, sb := db.Org(a.org.ID), db.Org(b.org.ID)

	notFound := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	}

	// Seed org A rows.
	keyA := &store.OrgBackupKey{
		Salt: []byte("0123456789abcdef"), KDFMemMiB: 64, KDFTime: 3, KDFThreads: 1,
		Cipher: []byte("cipher-a"), Nonce: []byte("nonce-a"), CreatedBy: a.user.ID,
	}
	must(t, sa.AddOrgBackupKey(ctx, keyA))
	if keyA.KeyVersion != 1 {
		t.Fatalf("first key_version = %d, want 1", keyA.KeyVersion)
	}
	keyA2 := &store.OrgBackupKey{
		Salt: []byte("fedcba9876543210"), KDFMemMiB: 64, KDFTime: 3, KDFThreads: 1,
		Cipher: []byte("cipher-a2"), Nonce: []byte("nonce-a2"), CreatedBy: a.user.ID,
	}
	must(t, sa.AddOrgBackupKey(ctx, keyA2))
	if keyA2.KeyVersion != 2 {
		t.Fatalf("rotated key_version = %d, want 2", keyA2.KeyVersion)
	}

	must(t, sa.PutServiceBackupSettings(ctx, &store.ServiceBackupSettings{
		ServiceID: a.service.ID, ConsistencyMode: store.BackupConsistencyQuiesce,
		ExcludeGlobs: []string{"cache/**", "*.tmp"}, UpdatedBy: a.user.ID,
	}))

	bakA := &store.Backup{
		ServiceID: a.service.ID, EnvironmentID: a.prod.ID, BackupType: store.BackupTypeVolume,
		Status: store.BackupSucceeded, Trigger: "manual", ObjectKey: "a/vol/", SizeBytes: 4096,
		Encryption: "xchacha20poly1305-v1", KeyVersion: 2, SHA256: "abc123", ManifestJSON: `{"volumes":[]}`,
	}
	must(t, sa.CreateBackup(ctx, bakA))

	resA := &store.BackupRestore{
		BackupID: bakA.ID, SourceServiceID: a.service.ID, SourceEnvironmentID: a.prod.ID,
		Kind: store.RestoreKindVolumeInPlace, Status: store.BackupRestorePreparing, CreatedBy: a.user.ID,
	}
	must(t, sa.CreateBackupRestore(ctx, resA))
	must(t, sa.SetVolumeGeneration(ctx, a.service.ID, a.prod.ID, 3))

	cases["OrgBackupKeys"] = func(t *testing.T) {
		list, err := sb.OrgBackupKeys(ctx)
		must(t, err)
		if len(list) != 0 {
			t.Fatalf("org B saw %d backup keys", len(list))
		}
		listA, err := sa.OrgBackupKeys(ctx)
		must(t, err)
		if len(listA) != 2 || listA[0].KeyVersion != 1 || listA[1].KeyVersion != 2 {
			t.Fatalf("org A keys: %+v", listA)
		}
	}
	cases["OrgBackupKey"] = func(t *testing.T) {
		_, err := sb.OrgBackupKey(ctx, 1)
		notFound(t, err)
		got, err := sa.OrgBackupKey(ctx, 1)
		must(t, err)
		if string(got.Cipher) != "cipher-a" {
			t.Fatalf("org A key v1: %+v", got)
		}
	}
	cases["LatestOrgBackupKey"] = func(t *testing.T) {
		_, err := sb.LatestOrgBackupKey(ctx)
		notFound(t, err)
		got, err := sa.LatestOrgBackupKey(ctx)
		must(t, err)
		if got.KeyVersion != 2 {
			t.Fatalf("latest key version = %d, want 2", got.KeyVersion)
		}
	}
	cases["AddOrgBackupKey"] = func(t *testing.T) {
		notFound(t, db.Org("org_doesnotexist").AddOrgBackupKey(ctx, &store.OrgBackupKey{
			Salt: []byte("0123456789abcdef"), KDFMemMiB: 64, KDFTime: 3, KDFThreads: 1,
			Cipher: []byte("c"), Nonce: []byte("n"),
		}))
	}
	cases["ServiceBackupSettingsOf"] = func(t *testing.T) {
		_, err := sb.ServiceBackupSettingsOf(ctx, a.service.ID)
		notFound(t, err)
		got, err := sa.ServiceBackupSettingsOf(ctx, a.service.ID)
		must(t, err)
		if got.ConsistencyMode != store.BackupConsistencyQuiesce || len(got.ExcludeGlobs) != 2 {
			t.Fatalf("org A settings: %+v", got)
		}
	}
	cases["PutServiceBackupSettings"] = func(t *testing.T) {
		notFound(t, sb.PutServiceBackupSettings(ctx, &store.ServiceBackupSettings{
			ServiceID: a.service.ID, ConsistencyMode: store.BackupConsistencyOnline,
		}))
	}
	cases["CreateBackupRestore"] = func(t *testing.T) {
		notFound(t, sb.CreateBackupRestore(ctx, &store.BackupRestore{
			BackupID: bakA.ID, SourceServiceID: a.service.ID, SourceEnvironmentID: a.prod.ID, Kind: store.RestoreKindDatabase,
		}))
		notFound(t, sb.CreateBackupRestore(ctx, &store.BackupRestore{
			BackupID: bakA.ID, SourceServiceID: b.service.ID, SourceEnvironmentID: b.prod.ID, Kind: store.RestoreKindDatabase,
		}))
	}
	cases["UpdateBackupRestore"] = func(t *testing.T) {
		evil := *resA
		evil.Status = store.BackupRestoreFailed
		notFound(t, sb.UpdateBackupRestore(ctx, &evil))
		got, err := sa.BackupRestore(ctx, resA.ID)
		must(t, err)
		if got.Status != store.BackupRestorePreparing {
			t.Fatalf("org B modified org A restore: %+v", got)
		}
	}
	cases["BackupRestore"] = func(t *testing.T) {
		_, err := sb.BackupRestore(ctx, resA.ID)
		notFound(t, err)
	}
	cases["BackupRestores"] = func(t *testing.T) {
		list, err := sb.BackupRestores(ctx, a.service.ID, bakA.ID, 10)
		must(t, err)
		if len(list) != 0 {
			t.Fatalf("org B listed %d restores", len(list))
		}
		listA, err := sa.BackupRestores(ctx, a.service.ID, bakA.ID, 10)
		must(t, err)
		if len(listA) != 1 || listA[0].ID != resA.ID {
			t.Fatalf("org A restores: %+v", listA)
		}
	}
	cases["VolumeGeneration"] = func(t *testing.T) {
		gen, err := sb.VolumeGeneration(ctx, a.service.ID, a.prod.ID)
		must(t, err)
		if gen != 0 {
			t.Fatalf("org B saw generation %d", gen)
		}
		genA, err := sa.VolumeGeneration(ctx, a.service.ID, a.prod.ID)
		must(t, err)
		if genA != 3 {
			t.Fatalf("org A generation = %d, want 3", genA)
		}
	}
	cases["SetVolumeGeneration"] = func(t *testing.T) {
		notFound(t, sb.SetVolumeGeneration(ctx, a.service.ID, a.prod.ID, 9))
		notFound(t, sb.SetVolumeGeneration(ctx, b.service.ID, a.prod.ID, 9))
		genA, err := sa.VolumeGeneration(ctx, a.service.ID, a.prod.ID)
		must(t, err)
		if genA != 3 {
			t.Fatalf("org B changed org A generation to %d", genA)
		}
	}
	cases["AllocateVolumeGeneration"] = func(t *testing.T) {
		_, _, err := sb.AllocateVolumeGeneration(ctx, a.service.ID, a.prod.ID)
		notFound(t, err)
		_, _, err = sb.AllocateVolumeGeneration(ctx, b.service.ID, a.prod.ID)
		notFound(t, err)
		// Org A currently at generation 3: allocate reserves 4 without changing active generation.
		cur, next, err := sa.AllocateVolumeGeneration(ctx, a.service.ID, a.prod.ID)
		must(t, err)
		if cur != 3 || next != 4 {
			t.Fatalf("first allocate = (%d, %d), want (3, 4)", cur, next)
		}
		// Rolling active generation down to 2 must NOT decrement max_generation: next allocate must return 5!
		must(t, sa.SetVolumeGeneration(ctx, a.service.ID, a.prod.ID, 2))
		cur2, next2, err := sa.AllocateVolumeGeneration(ctx, a.service.ID, a.prod.ID)
		must(t, err)
		if cur2 != 2 || next2 != 5 {
			t.Fatalf("allocate after rollback = (%d, %d), want (2, 5)", cur2, next2)
		}
		// Restore active gen back to 3 so sibling subtests are unaffected.
		must(t, sa.SetVolumeGeneration(ctx, a.service.ID, a.prod.ID, 3))
	}
}
