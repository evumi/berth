package backups

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/backupcrypto"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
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
