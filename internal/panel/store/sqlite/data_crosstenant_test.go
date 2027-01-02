package sqlite

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// dataFixture is org A's P2 data.
type dataFixture struct {
	db      *core.Service
	peer    *core.Service
	backup  *store.Backup
	channel store.NotificationChannel
}

func buildData(t *testing.T, db *DB, g *graph) *dataFixture {
	t.Helper()
	ctx := context.Background()
	os := db.Org(g.org.ID)
	f := &dataFixture{}
	f.db = &core.Service{ProjectID: g.project.ID, Slug: "pg", Name: "pg", Stateful: true,
		Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres", Image: "postgres:17"}}
	f.db.Defaults()
	must(t, os.CreateService(ctx, f.db))
	f.peer = &core.Service{ProjectID: g.project.ID, Slug: "upstream", Name: "upstream", Port: 3430,
		Source: core.Source{Type: core.SourceImage, Image: "nginx:alpine"}}
	f.peer.Defaults()
	must(t, os.CreateService(ctx, f.peer))
	must(t, linkErr(os.AddServiceDependency(ctx, &store.ServiceDependency{
		ProjectID: g.project.ID, SourceServiceID: g.service.ID, TargetServiceID: f.peer.ID, EnvKey: "UPSTREAM_URL",
	})))
	must(t, os.PutBackupTarget(ctx, &store.BackupTarget{Endpoint: "https://s3.example.com", Bucket: "b-" + g.org.Slug,
		AccessKey: "AK", SecretCipher: []byte("c"), SecretNonce: []byte("n"), SecretLast4: "wxyz", RetentionDays: 7}))
	f.backup = &store.Backup{ServiceID: f.db.ID, EnvironmentID: g.prod.ID, Trigger: "manual", ObjectKey: g.org.ID + "/k"}
	must(t, os.CreateBackup(ctx, f.backup))
	must(t, os.SetBackupSchedule(ctx, f.db.ID, 3))
	must(t, linkErr(os.AddServiceLink(ctx, &store.ServiceLink{DatabaseID: f.db.ID, ServiceID: g.service.ID})))
	chans := []store.NotificationChannel{{Kind: "webhook", SecretCipher: []byte("c"), SecretNonce: []byte("n"), Events: []string{"deployment.failed"}}}
	must(t, os.ReplaceNotificationChannels(ctx, chans))
	f.channel = chans[0]
	must(t, os.PutNotificationMessage(ctx, &store.NotificationMessage{ChannelID: chans[0].ID, Ref: "deployment:dep_shared", ChatID: "42", MessageID: 7}))
	must(t, os.SetNotifyLanguage(ctx, "en"))
	port := 20001
	if g.org.Slug != "alpha" {
		port = 20002
	}
	must(t, os.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: f.db.ID, Enabled: true, Port: port,
		AllowCIDRs: []string{"203.0.113.0/24"}, NodeID: "node_shared"}))
	must(t, os.HoldExternalPort(ctx, &store.ExternalHold{InstanceID: g.instance.ID, NodeID: "nod_x", Port: port + 100, ContainerPort: 80}))
	if g.org.Slug == "alpha" {
		// A runs its database in multi-ingress mode on a real ingress node (the table has a
		// foreign key); the same port on that node must stay A's.
		ing := &core.Node{ID: "nod_ingress", Name: "ingress-1", Status: core.NodeOnline, BackendIP: "127.0.0.1"}
		must(t, db.System().UpsertNode(ctx, ing))
		must(t, os.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: f.db.ID, Enabled: true, Port: port, MultiIngress: true,
			AllowCIDRs: []string{"203.0.113.0/24"}, NodeID: "node_shared"}))
		must(t, os.SetExternalIngressNodes(ctx, f.db.ID, []string{"nod_ingress"}))
	}
	must(t, os.PutDatabaseKey(ctx, &store.DatabaseKey{ServiceID: f.db.ID, EnvironmentID: g.prod.ID, PublicKey: "pub-" + g.org.Slug,
		KeyCipher: []byte("c-" + g.org.Slug), KeyNonce: []byte("n")}))
	return f
}

// dataCrossTenant returns the cross-tenant cases for the DataStore methods (merged into
// TestCrossTenant so the method coverage check includes them) and a check that A is intact.
func dataCrossTenant(t *testing.T, db *DB, a, b *graph) (map[string]func(*testing.T), func(*testing.T)) {
	ctx := context.Background()
	fa := buildData(t, db, a)
	fb := buildData(t, db, b)
	sb := db.Org(b.org.ID)
	notFound := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	}
	cases := map[string]func(*testing.T){
		"BackupTarget": func(t *testing.T) {
			bt, err := sb.BackupTarget(ctx)
			must(t, err)
			if bt.OrgID != b.org.ID || bt.Bucket != "b-bravo" {
				t.Fatalf("got another org's target: %+v", bt)
			}
		},
		"PutBackupTarget": func(t *testing.T) {
			// The org comes from the store, never from the argument.
			must(t, sb.PutBackupTarget(ctx, &store.BackupTarget{OrgID: a.org.ID, Endpoint: "https://evil", Bucket: "b-bravo",
				AccessKey: "AK", SecretCipher: []byte("c"), SecretNonce: []byte("n")}))
			notFound(t, db.Org("org_doesnotexist").PutBackupTarget(ctx, &store.BackupTarget{Endpoint: "https://x", Bucket: "x",
				SecretCipher: []byte("c"), SecretNonce: []byte("n")}))
		},
		"DeleteBackupTarget": func(t *testing.T) {
			notFound(t, db.Org("org_doesnotexist").DeleteBackupTarget(ctx))
		},
		"CreateBackup": func(t *testing.T) {
			notFound(t, sb.CreateBackup(ctx, &store.Backup{ServiceID: fa.db.ID}))
			notFound(t, sb.CreateBackup(ctx, &store.Backup{ServiceID: fb.db.ID, EnvironmentID: a.prod.ID}))
		},
		"UpdateBackup": func(t *testing.T) {
			notFound(t, sb.UpdateBackup(ctx, &store.Backup{ID: fa.backup.ID, Status: store.BackupFailed, Error: "evil"}))
		},
		"Backup": func(t *testing.T) {
			_, err := sb.Backup(ctx, fa.backup.ID)
			notFound(t, err)
		},
		"Backups": func(t *testing.T) {
			l, err := sb.Backups(ctx, fa.db.ID, 10)
			must(t, err)
			if len(l) != 0 {
				t.Fatal("listed A's backups")
			}
		},
		"SetBackupSchedule": func(t *testing.T) { notFound(t, sb.SetBackupSchedule(ctx, fa.db.ID, 5)) },
		"PutBackupSchedule": func(t *testing.T) { notFound(t, sb.PutBackupSchedule(ctx, fa.db.ID, 5, `{"frequency":"hourly"}`)) },
		"BackupScheduleOf": func(t *testing.T) {
			_, err := sb.BackupScheduleOf(ctx, fa.db.ID)
			notFound(t, err)
		},
		"AddServiceLink": func(t *testing.T) {
			notFound(t, linkErr(sb.AddServiceLink(ctx, &store.ServiceLink{DatabaseID: fa.db.ID, ServiceID: b.service.ID})))
			notFound(t, linkErr(sb.AddServiceLink(ctx, &store.ServiceLink{DatabaseID: fb.db.ID, ServiceID: a.service.ID})))
		},
		"ServiceLinks": func(t *testing.T) {
			l, err := sb.ServiceLinks(ctx, fa.db.ID)
			must(t, err)
			if len(l) != 0 {
				t.Fatal("listed A's links")
			}
		},
		"ForeignRedisIndexes": func(t *testing.T) {
			sa := db.Org(a.org.ID)
			_, err := db.q.ExecContext(ctx, `INSERT INTO foreign_redis_indexes(org_id, database_id, redis_db, project_id) VALUES (?,?,1,?)`, a.org.ID, fa.db.ID, a.project.ID)
			must(t, err)
			if m, err := sa.ForeignRedisIndexes(ctx, fa.db.ID); err != nil || len(m) != 1 {
				t.Fatalf("A's own indexes: %v %v", m, err)
			}
			if m, err := sb.ForeignRedisIndexes(ctx, fa.db.ID); err != nil || len(m) != 0 {
				t.Fatalf("listed A's indexes: %v %v", m, err)
			}
		},
		"CopyForeignRedisIndexes": func(t *testing.T) {
			notFound(t, sb.CopyForeignRedisIndexes(ctx, fa.db.ID, fb.db.ID))
			notFound(t, sb.CopyForeignRedisIndexes(ctx, fb.db.ID, fa.db.ID))
		},
		"DeleteServiceLink": func(t *testing.T) { notFound(t, sb.DeleteServiceLink(ctx, fa.db.ID, a.service.ID)) },
		"AddServiceDependency": func(t *testing.T) {
			notFound(t, linkErr(sb.AddServiceDependency(ctx, &store.ServiceDependency{ProjectID: b.project.ID, SourceServiceID: a.service.ID, TargetServiceID: fb.peer.ID})))
			notFound(t, linkErr(sb.AddServiceDependency(ctx, &store.ServiceDependency{ProjectID: b.project.ID, SourceServiceID: b.service.ID, TargetServiceID: fa.peer.ID})))
			notFound(t, linkErr(sb.AddServiceDependency(ctx, &store.ServiceDependency{ProjectID: a.project.ID, SourceServiceID: b.service.ID, TargetServiceID: fb.peer.ID})))
		},
		"ServiceDependencies": func(t *testing.T) {
			l, err := sb.ServiceDependencies(ctx, a.project.ID)
			must(t, err)
			if len(l) != 0 {
				t.Fatal("listed A's service dependencies")
			}
		},
		"DeleteServiceDependency": func(t *testing.T) {
			notFound(t, sb.DeleteServiceDependency(ctx, a.project.ID, a.service.ID, fa.peer.ID))
			notFound(t, sb.DeleteServiceDependency(ctx, b.project.ID, a.service.ID, fa.peer.ID))
		},
		"NotificationChannels": func(t *testing.T) {
			l, err := sb.NotificationChannels(ctx)
			must(t, err)
			for _, c := range l {
				if c.OrgID != b.org.ID || c.ID == fa.channel.ID {
					t.Fatal("listed A's channel")
				}
			}
		},
		"ReplaceNotificationChannels": func(t *testing.T) {
			// Reusing A's channel id must not take it over.
			err := sb.ReplaceNotificationChannels(ctx, []store.NotificationChannel{{ID: fa.channel.ID, Kind: "slack"}})
			if !errors.Is(err, core.ErrConflict) {
				t.Fatalf("want conflict, got %v", err)
			}
			l, _ := sb.NotificationChannels(ctx)
			if len(l) != 1 || l[0].ID != fb.channel.ID {
				t.Fatalf("B's channels changed by a failed replace: %+v", l)
			}
		},
		"NotificationMessage": func(t *testing.T) {
			// Same channel id and ref as A's row: B sees nothing.
			_, err := sb.NotificationMessage(ctx, fa.channel.ID, "deployment:dep_shared")
			notFound(t, err)
			own, err := sb.NotificationMessage(ctx, fb.channel.ID, "deployment:dep_shared")
			must(t, err)
			if own.OrgID != b.org.ID || own.MessageID != 7 {
				t.Fatalf("B's own row: %+v", own)
			}
		},
		"PutNotificationMessage": func(t *testing.T) {
			// B cannot attach a message to A's channel, nor overwrite A's row.
			notFound(t, sb.PutNotificationMessage(ctx, &store.NotificationMessage{ChannelID: fa.channel.ID, Ref: "deployment:dep_shared", ChatID: "9", MessageID: 99}))
			got, err := db.Org(a.org.ID).NotificationMessage(ctx, fa.channel.ID, "deployment:dep_shared")
			must(t, err)
			if got.MessageID != 7 || got.ChatID != "42" {
				t.Fatalf("A's row changed: %+v", got)
			}
		},
		"NotifyLanguage": func(t *testing.T) {
			l, err := db.Org("org_doesnotexist").NotifyLanguage(ctx)
			must(t, err)
			if l != "zh" {
				t.Fatal("default language")
			}
		},
		"ExternalAccess": func(t *testing.T) {
			_, err := sb.ExternalAccess(ctx, fa.db.ID)
			notFound(t, err)
			own, err := sb.ExternalAccess(ctx, fb.db.ID)
			must(t, err)
			if own.OrgID != b.org.ID || own.Port != 20002 {
				t.Fatalf("B's own row: %+v", own)
			}
		},
		"SetExternalAccess": func(t *testing.T) {
			notFound(t, sb.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: fa.db.ID, Enabled: true, Port: 20009, NodeID: "node_shared"}))
			// A's port on the same node is taken for B too, and B only learns "conflict".
			err := sb.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: fb.db.ID, Enabled: true, Port: 20001, NodeID: "node_shared"})
			if !errors.Is(err, core.ErrConflict) {
				t.Fatalf("want conflict, got %v", err)
			}
		},
		"ExternalIngressNodes": func(t *testing.T) {
			_, err := sb.ExternalIngressNodes(ctx, fa.db.ID)
			notFound(t, err)
			own, err := sb.ExternalIngressNodes(ctx, fb.db.ID)
			must(t, err)
			if len(own) != 0 {
				t.Fatalf("B's own ingress nodes: %v", own)
			}
		},
		"SetExternalIngressNodes": func(t *testing.T) {
			notFound(t, sb.SetExternalIngressNodes(ctx, fa.db.ID, []string{"nod_ingress"}))
			// B takes A's port on A's ingress node: B only learns "conflict", whichever way it asks.
			orig, err := sb.ExternalAccess(ctx, fb.db.ID)
			must(t, err)
			defer func() { must(t, sb.SetExternalAccess(ctx, orig)) }()
			err = sb.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: fb.db.ID, Enabled: true, Port: 20001, NodeID: "nod_ingress"})
			if !errors.Is(err, core.ErrConflict) {
				t.Fatalf("B pinned on A's ingress node and port: %v", err)
			}
			must(t, sb.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: fb.db.ID, Enabled: true, Port: 20001, MultiIngress: true, NodeID: "node_other"}))
			err = sb.SetExternalIngressNodes(ctx, fb.db.ID, []string{"nod_ingress"})
			if !errors.Is(err, core.ErrConflict) {
				t.Fatalf("B listening on A's ingress node and port: %v", err)
			}
			if used, err := db.System().ExternalPortsInUse(ctx, "nod_ingress", fb.db.ID); err != nil || len(used) != 1 || used[0] != 20001 {
				t.Fatalf("ports in use on the ingress node: %v %v", used, err)
			}
		},
		"HoldExternalPort": func(t *testing.T) {
			notFound(t, sb.HoldExternalPort(ctx, &store.ExternalHold{InstanceID: a.instance.ID, NodeID: "nod_x", Port: 20199, ContainerPort: 80}))
		},
		"ExternalHolds": func(t *testing.T) {
			hs, err := sb.ExternalHolds(ctx, a.service.ID)
			must(t, err)
			if len(hs) != 0 {
				t.Fatalf("A's holds listed for B: %+v", hs)
			}
			hs, err = sb.ExternalHolds(ctx, b.service.ID)
			must(t, err)
			if len(hs) != 1 || hs[0].InstanceID != b.instance.ID || hs[0].Port != 20102 {
				t.Fatalf("B's own holds: %+v", hs)
			}
		},
		"DatabaseKey": func(t *testing.T) {
			_, err := sb.DatabaseKey(ctx, fa.db.ID, a.prod.ID)
			notFound(t, err)
			// B's own service with A's environment id is not found either.
			_, err = sb.DatabaseKey(ctx, fb.db.ID, a.prod.ID)
			notFound(t, err)
			own, err := sb.DatabaseKey(ctx, fb.db.ID, b.prod.ID)
			must(t, err)
			if own.OrgID != b.org.ID || own.PublicKey != "pub-bravo" || string(own.KeyCipher) != "c-bravo" {
				t.Fatalf("B's own key: %+v", own)
			}
		},
		"PutDatabaseKey": func(t *testing.T) {
			k := func(svc, env string) *store.DatabaseKey {
				return &store.DatabaseKey{OrgID: b.org.ID, ServiceID: svc, EnvironmentID: env, PublicKey: "evil", KeyCipher: []byte("x"), KeyNonce: []byte("n")}
			}
			notFound(t, sb.PutDatabaseKey(ctx, k(fa.db.ID, a.prod.ID)))
			notFound(t, sb.PutDatabaseKey(ctx, k(fa.db.ID, b.prod.ID)))
			notFound(t, sb.PutDatabaseKey(ctx, k(fb.db.ID, a.prod.ID)))
		},
		"SetNotifyLanguage": func(t *testing.T) {
			notFound(t, db.Org("org_doesnotexist").SetNotifyLanguage(ctx, "en"))
			must(t, sb.SetNotifyLanguage(ctx, "zh"))
		},
	}
	intact := func(t *testing.T) {
		sa := db.Org(a.org.ID)
		bt, err := sa.BackupTarget(ctx)
		must(t, err)
		if bt.Endpoint != "https://s3.example.com" || bt.Bucket != "b-alpha" {
			t.Errorf("A's target changed: %+v", bt)
		}
		bk, err := sa.Backup(ctx, fa.backup.ID)
		must(t, err)
		if bk.Status != store.BackupRunning || bk.Error != "" {
			t.Errorf("A's backup changed: %+v", bk)
		}
		sc, err := sa.BackupScheduleOf(ctx, fa.db.ID)
		must(t, err)
		if sc.Hour != 3 || sc.Spec != "" {
			t.Errorf("A's schedule changed: %+v", sc)
		}
		links, _ := sa.ServiceLinks(ctx, fa.db.ID)
		if len(links) != 1 {
			t.Errorf("A's links = %d", len(links))
		}
		deps, _ := sa.ServiceDependencies(ctx, a.project.ID)
		if len(deps) != 1 || deps[0].SourceServiceID != a.service.ID || deps[0].TargetServiceID != fa.peer.ID || deps[0].EnvKey != "UPSTREAM_URL" {
			t.Errorf("A's dependencies = %+v", deps)
		}
		ch, _ := sa.NotificationChannels(ctx)
		if len(ch) != 1 || ch[0].ID != fa.channel.ID || ch[0].Kind != "webhook" {
			t.Errorf("A's channels changed: %+v", ch)
		}
		if l, _ := sa.NotifyLanguage(ctx); l != "en" {
			t.Errorf("A's language = %s", l)
		}
		all, err := db.System().BackupSchedules(ctx)
		must(t, err)
		if len(all) != 2 {
			t.Errorf("schedules across orgs = %d", len(all))
		}
		ea, err := sa.ExternalAccess(ctx, fa.db.ID)
		must(t, err)
		if !ea.Enabled || ea.Port != 20001 || ea.NodeID != "node_shared" || len(ea.AllowCIDRs) != 1 {
			t.Errorf("A's external access changed: %+v", ea)
		}
		if hs, err := sa.ExternalHolds(ctx, a.service.ID); err != nil || len(hs) != 1 || hs[0].Port != 20101 || hs[0].NodeID != "nod_x" {
			t.Errorf("A's holds changed: %+v %v", hs, err)
		}
		if ns, err := sa.ExternalIngressNodes(ctx, fa.db.ID); err != nil || len(ns) != 1 || ns[0] != "nod_ingress" {
			t.Errorf("A's ingress nodes changed: %v %v", ns, err)
		}
		if ts, err := db.System().ExternalIngressTargets(ctx); err != nil || len(ts) != 1 || ts[0].OrgID != a.org.ID {
			t.Errorf("ingress targets: %+v %v", ts, err)
		}
		dk, err := sa.DatabaseKey(ctx, fa.db.ID, a.prod.ID)
		must(t, err)
		if dk.PublicKey != "pub-alpha" || string(dk.KeyCipher) != "c-alpha" {
			t.Errorf("A's database key changed: %+v", dk)
		}
	}
	return cases, intact
}

func TestDataCRUD(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	f := buildData(t, db, g)
	os := db.Org(g.org.ID)

	f.backup.Status, f.backup.SizeBytes, f.backup.FinishedAt = store.BackupSucceeded, 42, time.Now()
	must(t, os.UpdateBackup(ctx, f.backup))
	later := &store.Backup{ServiceID: f.db.ID, Trigger: "scheduled", At: time.Now().Add(time.Hour)}
	must(t, os.CreateBackup(ctx, later))
	l, err := os.Backups(ctx, f.db.ID, 10)
	must(t, err)
	if len(l) != 2 || l[0].ID != later.ID || l[1].SizeBytes != 42 || l[1].Status != store.BackupSucceeded {
		t.Fatalf("backups = %+v", l)
	}
	must(t, os.SetBackupSchedule(ctx, f.db.ID, -1))
	if all, _ := db.System().BackupSchedules(ctx); len(all) != 0 {
		t.Fatal("disabled schedule listed")
	}
	if err := os.SetBackupSchedule(ctx, f.db.ID, 24); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("hour 24: %v", err)
	}
	// A spec is stored and listed; SetBackupSchedule (legacy daily hour) clears it.
	must(t, os.PutBackupSchedule(ctx, f.db.ID, 2, `{"frequency":"weekly"}`))
	if all, _ := db.System().BackupSchedules(ctx); len(all) != 1 || all[0].Spec != `{"frequency":"weekly"}` || all[0].Hour != 2 {
		t.Fatalf("schedules = %+v", all)
	}
	must(t, os.PutBackupSchedule(ctx, f.db.ID, -1, `{"frequency":"weekly"}`))
	if sc, _ := os.BackupScheduleOf(ctx, f.db.ID); sc.Hour != -1 || sc.Spec == "" {
		t.Fatalf("disabled spec = %+v", sc)
	}
	must(t, os.SetBackupSchedule(ctx, f.db.ID, 4))
	if sc, _ := os.BackupScheduleOf(ctx, f.db.ID); sc.Hour != 4 || sc.Spec != "" {
		t.Fatalf("legacy set = %+v", sc)
	}
	if err := os.PutBackupSchedule(ctx, f.db.ID, 1, strings.Repeat("x", 5000)); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("huge spec: %v", err)
	}
	// Links are idempotent and vanish with the service.
	must(t, linkErr(os.AddServiceLink(ctx, &store.ServiceLink{DatabaseID: f.db.ID, ServiceID: g.service.ID})))
	if l, _ := os.ServiceLinks(ctx, f.db.ID); len(l) != 1 {
		t.Fatalf("links = %d", len(l))
	}
	must(t, os.DeleteServiceLink(ctx, f.db.ID, g.service.ID))
	if l, _ := os.ServiceLinks(ctx, f.db.ID); len(l) != 0 {
		t.Fatal("link not deleted")
	}
	// Service dependencies: idempotent upsert (updates env_key when provided), rejects self/cross-project, cascades on delete.
	if added, err := os.AddServiceDependency(ctx, &store.ServiceDependency{ProjectID: g.project.ID, SourceServiceID: g.service.ID, TargetServiceID: f.peer.ID, EnvKey: "ALT_URL"}); err != nil || added {
		t.Fatalf("re-add dependency: added=%v err=%v", added, err)
	}
	if deps, err := os.ServiceDependencies(ctx, g.project.ID); err != nil || len(deps) != 1 || deps[0].EnvKey != "ALT_URL" {
		t.Fatalf("dependencies after update = %+v, %v", deps, err)
	}
	if _, err := os.AddServiceDependency(ctx, &store.ServiceDependency{ProjectID: g.project.ID, SourceServiceID: g.service.ID, TargetServiceID: g.service.ID}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("self dependency: %v", err)
	}
	must(t, os.DeleteServiceDependency(ctx, g.project.ID, g.service.ID, f.peer.ID))
	if deps, err := os.ServiceDependencies(ctx, g.project.ID); err != nil || len(deps) != 0 {
		t.Fatalf("dependency not deleted: %+v, %v", deps, err)
	}
	// Signing keys: replaced in place, scoped to the service's project, gone with the service.
	must(t, os.PutDatabaseKey(ctx, &store.DatabaseKey{ServiceID: f.db.ID, EnvironmentID: g.prod.ID, PublicKey: "pub2", KeyCipher: []byte("c2"), KeyNonce: []byte("n2")}))
	if k, err := os.DatabaseKey(ctx, f.db.ID, g.prod.ID); err != nil || k.PublicKey != "pub2" || string(k.KeyCipher) != "c2" || string(k.KeyNonce) != "n2" {
		t.Fatalf("key = %+v, %v", k, err)
	}
	if err := os.PutDatabaseKey(ctx, &store.DatabaseKey{ServiceID: f.db.ID, EnvironmentID: g.prod.ID}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("empty key: %v", err)
	}
	otherEnv, err := os.CreateProject(ctx, &core.Project{Name: "other", Slug: "other"})
	must(t, err)
	if err := os.PutDatabaseKey(ctx, &store.DatabaseKey{ServiceID: f.db.ID, EnvironmentID: otherEnv.ID, PublicKey: "p", KeyCipher: []byte("c"), KeyNonce: []byte("n")}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("environment of another project: %v", err)
	}
	must(t, os.DeleteService(ctx, f.db.ID))
	if l, _ := os.Backups(ctx, f.db.ID, 10); len(l) != 0 {
		t.Fatal("backups survived the service")
	}
	var keys int
	must(t, db.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM database_signing_keys WHERE service_id = ?`, f.db.ID).Scan(&keys))
	if keys != 0 {
		t.Fatal("signing key survived the service")
	}
	// Replace keeps ids and secrets as given.
	ch, _ := os.NotificationChannels(ctx)
	ch[0].Events = []string{"backup.failed", "node.offline"}
	ch = append(ch, store.NotificationChannel{Kind: "email", Target: "ops@example.com"})
	must(t, os.ReplaceNotificationChannels(ctx, ch))
	got, _ := os.NotificationChannels(ctx)
	if len(got) != 2 || got[0].ID != f.channel.ID || string(got[0].SecretCipher) != "c" || len(got[0].Events) != 2 || got[1].Target != "ops@example.com" {
		t.Fatalf("channels = %+v", got)
	}
	if err := os.SetNotifyLanguage(ctx, "fr"); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("fr: %v", err)
	}
	must(t, os.DeleteBackupTarget(ctx))
	if _, err := os.BackupTarget(ctx); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("target not deleted")
	}
}
