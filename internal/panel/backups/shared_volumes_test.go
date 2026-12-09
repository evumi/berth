package backups

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/backupcrypto"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// A volume another service shares belongs to its owner: the owner's backups hold it, a follower
// backs up only its own volumes, and a follower without any is not a volume backup service.
func TestVolumeBackupCoversOwnVolumesOnly(t *testing.T) {
	only := &core.Service{Volumes: []core.Volume{{Name: "uploads", MountPath: "/srv/uploads", FromService: "svc_web"}}}
	if IsBackupable(only) || IsVolumeBackupService(only) {
		t.Fatal("a service with only shared volumes has nothing of its own to back up")
	}

	e := newExtEnv(t)
	ctx := context.Background()
	pass := "volume-backup-secret-passphrase-123!"
	e.configureTarget(t, &pass)
	svc := &core.Service{
		ID: ids.New(ids.Service), ProjectID: e.project.ID, Name: "worker", Slug: "worker",
		Source: core.Source{Type: core.SourceImage, Image: "app:1"}, Stateful: true,
		Volumes: []core.Volume{{Name: "tmp", MountPath: "/tmp/x"}, {Name: "uploads", MountPath: "/srv/uploads", FromService: "svc_web"}},
	}
	svc.Defaults()
	if err := e.ms.Org(e.org).CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	_ = e.ms.Org(e.org).SetVolumeNode(ctx, svc.ID, e.prod.ID, "node1")
	_ = e.ms.Org(e.org).CreateInstance(ctx, &core.Instance{ID: ids.New(ids.Instance), OrgID: e.org, ServiceID: svc.ID, EnvironmentID: e.prod.ID,
		NodeID: "node1", ContainerID: "ctr-worker", State: core.InstanceHealthy})
	view, err := e.m.GetServiceBackupSettings(ctx, e.org, svc.ID, e.prod.ID)
	if err != nil || len(view.Volumes) != 1 || view.Volumes[0].Name != "tmp" {
		t.Fatalf("settings volumes %+v %v", view, err)
	}
	var sent []*agentpb.VolumeBackupEntry
	sum := sha256.Sum256([]byte("tmp"))
	e.agents.onSend = func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		vb := m.GetRunVolumeBackup()
		if vb == nil {
			return &agentpb.CommandResult{Ok: true}, nil
		}
		sent = vb.GetVolumes()
		var items []*agentpb.VolumeBackupItemResult
		for _, v := range vb.GetVolumes() {
			e.s3.put(v.GetObjectKey(), []byte("vol-bytes"), e.now)
			items = append(items, &agentpb.VolumeBackupItemResult{Name: v.GetName(), ObjectKey: v.GetObjectKey(), SizeBytes: 9, Sha256: hex.EncodeToString(sum[:])})
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_VolumeBackup{VolumeBackup: &agentpb.VolumeBackupResult{
			Items: items, TotalSizeBytes: 9, Encryption: backupcrypto.Algorithm, KeyVersion: 1}}}, nil
	}
	if _, err := e.m.Run(ctx, e.org, svc.ID, RunOptions{By: "u1"}); err != nil {
		t.Fatal(err)
	}
	e.m.Wait()
	if len(sent) != 1 || sent[0].GetName() != "tmp" || sent[0].GetDockerVolume() != "berth-"+e.org+"-"+svc.ID+"-"+e.prod.ID+"-tmp" {
		t.Fatalf("backed up %+v, want only the follower's own volume", sent)
	}
}

// Cloning a follower strips FromService entries so the clone never mounts production's shared
// volume (and can land on another node for DR), and preserves Entrypoint, User and ExtraPorts.
func TestVolumeRestoreCloneStripsSharedVolumesAndCopiesRuntimeFields(t *testing.T) {
	e := newExtEnv(t)
	ctx := context.Background()
	e.configureTarget(t, nil)
	_ = e.ms.System().UpsertNode(ctx, &core.Node{ID: "node2", Name: "node2", Worker: true, Status: core.NodeOnline})

	owner := &core.Service{
		ID: ids.New(ids.Service), ProjectID: e.project.ID, Name: "web", Slug: "web",
		Source: core.Source{Type: core.SourceImage, Image: "web:1"}, Stateful: true,
		Volumes: []core.Volume{{Name: "uploads", MountPath: "/srv/uploads"}},
	}
	owner.Defaults()
	if err := e.ms.Org(e.org).CreateService(ctx, owner); err != nil {
		t.Fatal(err)
	}
	_ = e.ms.Org(e.org).SetVolumeNode(ctx, owner.ID, e.prod.ID, "node1")

	follower := &core.Service{
		ID: ids.New(ids.Service), ProjectID: e.project.ID, Name: "worker", Slug: "worker",
		Source:     core.Source{Type: core.SourceImage, Image: "worker:1"},
		Stateful:   true,
		Port:       8080,
		ExtraPorts: []int{9090, 9100},
		Entrypoint: []string{"/bin/tini", "--"},
		Command:    []string{"worker", "--serve"},
		User:       "1000:1000",
		Volumes: []core.Volume{
			{Name: "cache", MountPath: "/var/cache/worker"},
			{Name: "uploads", MountPath: "/srv/uploads", FromService: owner.ID},
		},
	}
	follower.Defaults()
	if err := e.ms.Org(e.org).CreateService(ctx, follower); err != nil {
		t.Fatal(err)
	}
	_ = e.ms.Org(e.org).SetVolumeNode(ctx, follower.ID, e.prod.ID, "node1")

	manifest, _ := json.Marshal(VolumeBackupManifest{
		ConsistencyMode: store.BackupConsistencyOnline,
		NodeID:          "node1",
		Volumes:         []VolumeBackupItem{{Name: "cache", MountPath: "/var/cache/worker", ObjectKey: "k/cache.tar.gz", SizeBytes: 42}},
	})
	bak := &store.Backup{
		ID: ids.New("bak"), ServiceID: follower.ID, EnvironmentID: e.prod.ID,
		BackupType: store.BackupTypeVolume, Status: store.BackupSucceeded,
		ObjectKey: "k/", ManifestJSON: string(manifest), At: e.now, FinishedAt: e.now,
	}
	_ = e.ms.Org(e.org).CreateBackup(ctx, bak)

	e.agents.onSend = func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_VolumeRestore{VolumeRestore: &agentpb.VolumeRestoreResult{TotalBytes: 42, VolumesRestored: 1}}}, nil
	}
	e.m.cfg.Kick = func() {
		svcs, _ := e.ms.Org(e.org).Services(ctx, e.project.ID)
		for _, s := range svcs {
			if s.ID == owner.ID || s.ID == follower.ID {
				continue
			}
			_ = e.ms.Org(e.org).CreateInstance(ctx, &core.Instance{
				ID: ids.New(ids.Instance), OrgID: e.org, ServiceID: s.ID, EnvironmentID: e.prod.ID,
				NodeID: "node2", ContainerID: "ctr-clone", State: core.InstanceHealthy,
			})
		}
	}

	cr, err := e.m.RestoreVolume(ctx, e.org, follower.ID, bak.ID, VolumeRestoreInput{
		Confirm: follower.Slug, Mode: "clone", TargetNodeID: "node2", NewServiceName: "worker-dr", By: "u1",
	})
	if err != nil {
		t.Fatalf("RestoreVolume(clone): %v", err)
	}
	e.m.Wait()
	cloned, err := e.ms.Org(e.org).Service(ctx, cr.TargetServiceID)
	if err != nil {
		t.Fatal(err)
	}
	if len(cloned.Volumes) != 1 || cloned.Volumes[0].Name != "cache" || cloned.Volumes[0].FromService != "" {
		t.Fatalf("cloned volumes = %+v, want own volume only without FromService", cloned.Volumes)
	}
	if !slices.Equal(cloned.Entrypoint, []string{"/bin/tini", "--"}) {
		t.Fatalf("cloned Entrypoint = %v", cloned.Entrypoint)
	}
	if cloned.User != "1000:1000" {
		t.Fatalf("cloned User = %q, want 1000:1000", cloned.User)
	}
	if !slices.Equal(cloned.ExtraPorts, []int{9090, 9100}) {
		t.Fatalf("cloned ExtraPorts = %v, want [9090 9100]", cloned.ExtraPorts)
	}
}

// In-place restores reject cross-node moves that would split a follower from its shared-volume
// owner or move an owner away from a follower that has its own volumes or direct public ports.
func TestVolumeRestoreInPlaceRejectsCrossNodeShareMismatch(t *testing.T) {
	e := newExtEnv(t)
	ctx := context.Background()
	e.configureTarget(t, nil)
	_ = e.ms.System().UpsertNode(ctx, &core.Node{ID: "node2", Name: "node2", Worker: true, Status: core.NodeOnline})

	owner := &core.Service{
		ID: ids.New(ids.Service), ProjectID: e.project.ID, Name: "web", Slug: "web",
		Source: core.Source{Type: core.SourceImage, Image: "web:1"}, Stateful: true,
		Volumes: []core.Volume{{Name: "uploads", MountPath: "/srv/uploads"}},
	}
	owner.Defaults()
	_ = e.ms.Org(e.org).CreateService(ctx, owner)
	_ = e.ms.Org(e.org).SetVolumeNode(ctx, owner.ID, e.prod.ID, "node1")

	follower := &core.Service{
		ID: ids.New(ids.Service), ProjectID: e.project.ID, Name: "worker", Slug: "worker",
		Source: core.Source{Type: core.SourceImage, Image: "worker:1"}, Stateful: true,
		Volumes: []core.Volume{
			{Name: "cache", MountPath: "/var/cache/worker"},
			{Name: "uploads", MountPath: "/srv/uploads", FromService: owner.ID},
		},
	}
	follower.Defaults()
	_ = e.ms.Org(e.org).CreateService(ctx, follower)
	_ = e.ms.Org(e.org).SetVolumeNode(ctx, follower.ID, e.prod.ID, "node1")

	mkBackup := func(svc *core.Service, volName, mount string) *store.Backup {
		manifest, _ := json.Marshal(VolumeBackupManifest{
			ConsistencyMode: store.BackupConsistencyOnline,
			NodeID:          "node1",
			Volumes:         []VolumeBackupItem{{Name: volName, MountPath: mount, ObjectKey: "k/" + volName + ".tar.gz", SizeBytes: 10}},
		})
		b := &store.Backup{
			ID: ids.New("bak"), ServiceID: svc.ID, EnvironmentID: e.prod.ID,
			BackupType: store.BackupTypeVolume, Status: store.BackupSucceeded,
			ObjectKey: "k/", ManifestJSON: string(manifest), At: e.now, FinishedAt: e.now,
		}
		_ = e.ms.Org(e.org).CreateBackup(ctx, b)
		return b
	}
	ownerBak := mkBackup(owner, "uploads", "/srv/uploads")
	followerBak := mkBackup(follower, "cache", "/var/cache/worker")

	// 1. Follower cannot restore in-place onto node2 while owner is on node1.
	if _, err := e.m.RestoreVolume(ctx, e.org, follower.ID, followerBak.ID, VolumeRestoreInput{
		Confirm: follower.Slug, Mode: "in_place", TargetNodeID: "node2", By: "u1",
	}); err == nil || !strings.Contains(err.Error(), "owner") {
		t.Fatalf("cross-node follower in-place restore: got %v, want owner node mismatch error", err)
	}

	// 2. Owner cannot restore in-place onto node2 while follower has its own volumes on node1.
	if _, err := e.m.RestoreVolume(ctx, e.org, owner.ID, ownerBak.ID, VolumeRestoreInput{
		Confirm: owner.Slug, Mode: "in_place", TargetNodeID: "node2", By: "u1",
	}); err == nil || !strings.Contains(err.Error(), "own volumes") {
		t.Fatalf("cross-node owner in-place restore (follower has own volumes): got %v, want error", err)
	}

	// 3. Remove follower's own volume but give it a direct public port -> still refused cross-node.
	follower.Volumes = []core.Volume{{Name: "uploads", MountPath: "/srv/uploads", FromService: owner.ID}}
	_ = e.ms.Org(e.org).UpdateService(ctx, follower)
	_ = e.ms.Org(e.org).SetServicePublicPorts(ctx, follower.ID, []core.ServicePublicPort{{
		ID: ids.New("pp"), OrgID: e.org, ServiceID: follower.ID, ContainerPort: 9000, HostPort: 30001, Protocol: core.PublicPortTCP, Mode: core.PublicPortDirect,
	}})
	if _, err := e.m.RestoreVolume(ctx, e.org, owner.ID, ownerBak.ID, VolumeRestoreInput{
		Confirm: owner.Slug, Mode: "in_place", TargetNodeID: "node2", By: "u1",
	}); err == nil || !strings.Contains(err.Error(), "direct public ports") {
		t.Fatalf("cross-node owner in-place restore (follower has direct public ports): got %v, want error", err)
	}
}
