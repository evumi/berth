package memstore

import (
	"context"
	"errors"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// TestDataCrossTenant mirrors the SQLite cross-tenant checks for the P2 methods.
func TestDataCrossTenant(t *testing.T) {
	ctx := context.Background()
	s := New()
	mk := func(org string) (store.OrgStore, *core.Service, *core.Service, *core.Environment) {
		if err := s.System().CreateOrg(ctx, &core.Org{ID: org}, "usr", nil); err != nil {
			t.Fatal(err)
		}
		os := s.Org(org)
		env, _ := os.CreateProject(ctx, &core.Project{ID: "prj_" + org})
		db := &core.Service{ID: "svc_db_" + org, ProjectID: "prj_" + org}
		app := &core.Service{ID: "svc_app_" + org, ProjectID: "prj_" + org}
		_ = os.CreateService(ctx, db)
		_ = os.CreateService(ctx, app)
		return os, db, app, env
	}
	a, aDB, aApp, aEnv := mk("org_a")
	b, bDB, bApp, _ := mk("org_b")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	nf := func(err error) {
		t.Helper()
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("want not found, got %v", err)
		}
	}
	must(a.PutBackupTarget(ctx, &store.BackupTarget{Endpoint: "https://s3", Bucket: "a", SecretCipher: []byte("c")}))
	bk := &store.Backup{ServiceID: aDB.ID, EnvironmentID: aEnv.ID}
	must(a.CreateBackup(ctx, bk))
	must(a.SetBackupSchedule(ctx, aDB.ID, 2))
	must(linkErr(a.AddServiceLink(ctx, &store.ServiceLink{DatabaseID: aDB.ID, ServiceID: aApp.ID})))
	if added, err := a.AddServiceLink(ctx, &store.ServiceLink{DatabaseID: aDB.ID, ServiceID: aApp.ID}); err != nil || added {
		t.Fatalf("relink: %v %v", added, err) // the sqlite store answers the same (shared_databases_test.go)
	}
	aPeer := &core.Service{ID: "svc_peer_org_a", ProjectID: "prj_org_a", Slug: "peer", Name: "peer", Source: core.Source{Type: core.SourceImage, Image: "nginx:alpine"}}
	aPeer.Defaults()
	must(a.CreateService(ctx, aPeer))
	must(linkErr(a.AddServiceDependency(ctx, &store.ServiceDependency{ProjectID: "prj_org_a", SourceServiceID: aApp.ID, TargetServiceID: aPeer.ID, EnvKey: "PEER_URL"})))
	if added, err := a.AddServiceDependency(ctx, &store.ServiceDependency{ProjectID: "prj_org_a", SourceServiceID: aApp.ID, TargetServiceID: aPeer.ID}); err != nil || added {
		t.Fatalf("re-add dep: %v %v", added, err)
	}
	ch := []store.NotificationChannel{{Kind: "slack"}}
	must(a.ReplaceNotificationChannels(ctx, ch))

	_, err := b.BackupTarget(ctx)
	nf(err)
	nf(b.DeleteBackupTarget(ctx))
	nf(b.CreateBackup(ctx, &store.Backup{ServiceID: aDB.ID}))
	nf(b.CreateBackup(ctx, &store.Backup{ServiceID: bDB.ID, EnvironmentID: aEnv.ID}))
	nf(b.UpdateBackup(ctx, &store.Backup{ID: bk.ID, Status: store.BackupFailed}))
	_, err = b.Backup(ctx, bk.ID)
	nf(err)
	if l, _ := b.Backups(ctx, aDB.ID, 10); len(l) != 0 {
		t.Fatal("listed A's backups")
	}
	nf(b.SetBackupSchedule(ctx, aDB.ID, 5))
	_, err = b.BackupScheduleOf(ctx, aDB.ID)
	nf(err)
	nf(linkErr(b.AddServiceLink(ctx, &store.ServiceLink{DatabaseID: aDB.ID, ServiceID: bApp.ID})))
	nf(linkErr(b.AddServiceLink(ctx, &store.ServiceLink{DatabaseID: bDB.ID, ServiceID: aApp.ID})))
	if l, _ := b.ServiceLinks(ctx, aDB.ID); len(l) != 0 {
		t.Fatal("listed A's links")
	}
	nf(b.DeleteServiceLink(ctx, aDB.ID, aApp.ID))
	nf(linkErr(b.AddServiceDependency(ctx, &store.ServiceDependency{ProjectID: "prj_org_b", SourceServiceID: aApp.ID, TargetServiceID: bApp.ID})))
	nf(linkErr(b.AddServiceDependency(ctx, &store.ServiceDependency{ProjectID: "prj_org_b", SourceServiceID: bApp.ID, TargetServiceID: aPeer.ID})))
	if l, _ := b.ServiceDependencies(ctx, "prj_org_a"); len(l) != 0 {
		t.Fatal("listed A's dependencies")
	}
	nf(b.DeleteServiceDependency(ctx, "prj_org_a", aApp.ID, aPeer.ID))
	if l, _ := a.ServiceDependencies(ctx, "prj_org_a"); len(l) != 1 || l[0].EnvKey != "PEER_URL" {
		t.Fatalf("A's dependencies = %+v", l)
	}
	must(a.DeleteServiceDependency(ctx, "prj_org_a", aApp.ID, aPeer.ID))
	if l, _ := a.ServiceDependencies(ctx, "prj_org_a"); len(l) != 0 {
		t.Fatal("A's dependency not deleted")
	}
	if l, _ := b.NotificationChannels(ctx); len(l) != 0 {
		t.Fatal("listed A's channels")
	}
	if err := b.ReplaceNotificationChannels(ctx, []store.NotificationChannel{{ID: ch[0].ID, Kind: "webhook"}}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("took over A's channel id: %v", err)
	}
	if l, _ := b.NotifyLanguage(ctx); l != "zh" {
		t.Fatal("language default")
	}
	nf(s.Org("org_missing").SetNotifyLanguage(ctx, "en"))

	got, _ := a.Backup(ctx, bk.ID)
	if got.Status != store.BackupRunning {
		t.Fatal("A's backup changed")
	}
	if l, _ := a.NotificationChannels(ctx); len(l) != 1 || l[0].Kind != "slack" {
		t.Fatal("A's channels changed")
	}
	if all, _ := s.System().BackupSchedules(ctx); len(all) != 1 || all[0].OrgID != "org_a" {
		t.Fatalf("schedules %+v", all)
	}
}

// linkErr drops AddServiceLink's added result where a test checks only the error.
func linkErr(_ bool, err error) error { return err }
