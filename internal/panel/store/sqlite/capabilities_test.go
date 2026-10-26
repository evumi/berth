package sqlite

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func vkUser(env string, seed byte) *store.ValkeyUser {
	return &store.ValkeyUser{EnvironmentID: env, Username: "env-" + env, Cipher: []byte{seed, 1}, Nonce: []byte{seed, 2}}
}

func addValkeyService(t *testing.T, db *DB, g *graph) *core.Service {
	t.Helper()
	svc := &core.Service{ID: "svc_valkey" + g.org.Slug, ProjectID: g.project.ID, Slug: "berth-valkey", Name: "Valkey",
		Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "redis", Image: "valkey/valkey:9.0.6-alpine"}, Platform: core.PlatformValkey}
	svc.Defaults()
	must(t, db.Org(g.org.ID).CreateService(context.Background(), svc))
	return svc
}

func TestCapabilities(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 111)
	os := db.Org(g.org.ID)

	caps, err := os.ProjectCapabilities(ctx, g.project.ID)
	must(t, err)
	if len(caps) != 0 {
		t.Fatalf("new project has capabilities: %v", caps)
	}
	must(t, os.SetProjectCapability(ctx, g.project.ID, "kv", true, g.user.ID, time.Time{}))
	must(t, os.SetProjectCapability(ctx, g.project.ID, "kv", true, g.user.ID, time.Time{})) // idempotent
	must(t, os.SetProjectCapability(ctx, g.project.ID, "cron", true, g.user.ID, time.Time{}))
	if err := os.SetProjectCapability(ctx, g.project.ID, "workers", true, "", time.Time{}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("unknown capability: %v", err)
	}
	caps, err = os.ProjectCapabilities(ctx, g.project.ID)
	must(t, err)
	if !reflect.DeepEqual(caps, []string{"cron", "kv"}) {
		t.Fatalf("caps = %v", caps)
	}
	must(t, os.SetProjectCapability(ctx, g.project.ID, "cron", false, "", time.Time{}))
	must(t, os.SetProjectCapability(ctx, g.project.ID, "cron", false, "", time.Time{}))
	caps, _ = os.ProjectCapabilities(ctx, g.project.ID)
	if !reflect.DeepEqual(caps, []string{"kv"}) {
		t.Fatalf("caps = %v", caps)
	}

	// The platform marker survives a round trip and an update.
	svc := addValkeyService(t, db, g)
	got, err := os.Service(ctx, svc.ID)
	must(t, err)
	if got.Platform != core.PlatformValkey {
		t.Fatalf("platform = %q", got.Platform)
	}
	got.Name = "renamed"
	got.Platform = ""
	must(t, os.UpdateService(ctx, got))
	got, _ = os.Service(ctx, svc.ID)
	if got.Platform != core.PlatformValkey {
		t.Fatal("UpdateService changed the platform marker")
	}

	if _, err := os.ProjectValkey(ctx, g.project.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("no valkey yet: %v", err)
	}
	// A user needs the valkey row first.
	if _, err := os.CreateValkeyUser(ctx, vkUser(g.prod.ID, 1)); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("user without valkey: %v", err)
	}
	v := &store.ProjectValkey{ProjectID: g.project.ID, ServiceID: svc.ID, MemoryLimitMB: 64}
	must(t, os.CreateProjectValkey(ctx, v))
	if err := os.CreateProjectValkey(ctx, &store.ProjectValkey{ProjectID: g.project.ID, ServiceID: svc.ID, MemoryLimitMB: 64}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("second valkey: %v", err)
	}
	pv, err := os.ProjectValkey(ctx, g.project.ID)
	must(t, err)
	if pv.Status != store.ValkeyProvisioning || pv.MemoryLimitMB != 64 || pv.ServiceID != svc.ID || pv.OrgID != g.org.ID {
		t.Fatalf("valkey = %+v", pv)
	}
	// Status CAS and the service guard.
	if err := os.SetProjectValkeyStatus(ctx, g.project.ID, "svc_other", nil, store.ValkeyReady, "", time.Time{}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("other service: %v", err)
	}
	if err := os.SetProjectValkeyStatus(ctx, g.project.ID, svc.ID, []string{store.ValkeyDeleting}, store.ValkeyReady, "", time.Time{}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("CAS: %v", err)
	}
	must(t, os.SetProjectValkeyStatus(ctx, g.project.ID, svc.ID, []string{store.ValkeyProvisioning}, store.ValkeyFailed, "no node", time.Time{}))
	must(t, os.SetProjectValkeyUsage(ctx, g.project.ID, 12345, time.Time{}))
	pv, _ = os.ProjectValkey(ctx, g.project.ID)
	if pv.Status != store.ValkeyFailed || pv.Error != "no node" || pv.UsedBytes != 12345 {
		t.Fatalf("valkey = %+v", pv)
	}

	u, err := os.CreateValkeyUser(ctx, vkUser(g.prod.ID, 1))
	must(t, err)
	// A second create returns the stored one.
	u2, err := os.CreateValkeyUser(ctx, vkUser(g.prod.ID, 9))
	must(t, err)
	if u2.Cipher[0] != 1 || u.ProjectID != g.project.ID {
		t.Fatalf("second create replaced the user: %+v", u2)
	}
	_, err = os.CreateValkeyUser(ctx, vkUser(g.preview.ID, 2))
	must(t, err)
	us, err := os.ValkeyUsers(ctx, g.project.ID)
	must(t, err)
	if len(us) != 2 {
		t.Fatalf("users = %d", len(us))
	}
	must(t, os.DeleteValkeyUser(ctx, g.preview.ID))
	if err := os.DeleteValkeyUser(ctx, g.preview.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("second delete: %v", err)
	}
	all, err := db.System().ProjectValkeys(ctx)
	must(t, err)
	if len(all) != 1 || all[0].ProjectID != g.project.ID {
		t.Fatalf("ProjectValkeys = %+v", all)
	}
	must(t, os.DeleteProjectValkey(ctx, g.project.ID))
	if _, err := os.ValkeyUser(ctx, g.prod.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("user outlived the valkey: %v", err)
	}

	// Everything cascades with the project.
	must(t, os.CreateProjectValkey(ctx, &store.ProjectValkey{ProjectID: g.project.ID, ServiceID: svc.ID, MemoryLimitMB: 64}))
	_, err = os.CreateValkeyUser(ctx, vkUser(g.prod.ID, 1))
	must(t, err)
	must(t, os.MarkProjectDeleting(ctx, g.project.ID))
	if err := os.SetProjectCapability(ctx, g.project.ID, "queues", true, "", time.Time{}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("enable on a deleting project: %v", err)
	}
	must(t, os.DeleteProject(ctx, g.project.ID))
	all, _ = db.System().ProjectValkeys(ctx)
	if len(all) != 0 {
		t.Fatalf("valkey outlived the project: %+v", all)
	}
	var n int
	must(t, db.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM valkey_users`).Scan(&n))
	must(t, db.q.QueryRowContext(ctx, `SELECT COUNT(*) + ? FROM project_capabilities`, n).Scan(&n))
	if n != 0 {
		t.Fatalf("%d capability rows outlived the project", n)
	}
}

func capabilityCrossTenant(t *testing.T, db *DB, a, b *graph) map[string]func(*testing.T) {
	ctx := context.Background()
	sa, sb := db.Org(a.org.ID), db.Org(b.org.ID)
	svc := addValkeyService(t, db, a)
	must(t, sa.SetProjectCapability(ctx, a.project.ID, "kv", true, "", time.Time{}))
	must(t, sa.CreateProjectValkey(ctx, &store.ProjectValkey{ProjectID: a.project.ID, ServiceID: svc.ID, MemoryLimitMB: 64}))
	_, err := sa.CreateValkeyUser(ctx, vkUser(a.prod.ID, 7))
	must(t, err)
	notFound := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	}
	aIntact := func(t *testing.T) {
		t.Helper()
		caps, err := sa.ProjectCapabilities(ctx, a.project.ID)
		must(t, err)
		if !reflect.DeepEqual(caps, []string{"kv"}) {
			t.Fatalf("A's capabilities changed: %v", caps)
		}
		v, err := sa.ProjectValkey(ctx, a.project.ID)
		must(t, err)
		if v.Status != store.ValkeyProvisioning || v.UsedBytes != 0 || v.ServiceID != svc.ID {
			t.Fatalf("A's valkey changed: %+v", v)
		}
		u, err := sa.ValkeyUser(ctx, a.prod.ID)
		must(t, err)
		if u.Cipher[0] != 7 {
			t.Fatalf("A's user changed: %+v", u)
		}
	}
	return map[string]func(*testing.T){
		"ProjectCapabilities": func(t *testing.T) { _, err := sb.ProjectCapabilities(ctx, a.project.ID); notFound(t, err) },
		"SetProjectCapability": func(t *testing.T) {
			notFound(t, sb.SetProjectCapability(ctx, a.project.ID, "kv", false, "", time.Time{}))
			notFound(t, sb.SetProjectCapability(ctx, a.project.ID, "queues", true, "", time.Time{}))
			aIntact(t)
		},
		"ProjectValkey": func(t *testing.T) { _, err := sb.ProjectValkey(ctx, a.project.ID); notFound(t, err) },
		"CreateProjectValkey": func(t *testing.T) {
			notFound(t, sb.CreateProjectValkey(ctx, &store.ProjectValkey{ProjectID: a.project.ID, ServiceID: svc.ID, MemoryLimitMB: 1}))
			aIntact(t)
		},
		"SetProjectValkeyStatus": func(t *testing.T) {
			notFound(t, sb.SetProjectValkeyStatus(ctx, a.project.ID, svc.ID, nil, store.ValkeyFailed, "x", time.Time{}))
			aIntact(t)
		},
		"SetProjectValkeyUsage": func(t *testing.T) {
			notFound(t, sb.SetProjectValkeyUsage(ctx, a.project.ID, 99, time.Time{}))
			aIntact(t)
		},
		"DeleteProjectValkey": func(t *testing.T) {
			notFound(t, sb.DeleteProjectValkey(ctx, a.project.ID))
			aIntact(t)
		},
		"ValkeyUser": func(t *testing.T) { _, err := sb.ValkeyUser(ctx, a.prod.ID); notFound(t, err) },
		"ValkeyUsers": func(t *testing.T) {
			l, err := sb.ValkeyUsers(ctx, a.project.ID)
			must(t, err)
			if len(l) != 0 {
				t.Fatalf("B listed A's users: %+v", l)
			}
		},
		"CreateValkeyUser": func(t *testing.T) {
			_, err := sb.CreateValkeyUser(ctx, vkUser(a.preview.ID, 9))
			notFound(t, err)
			_, err = sb.CreateValkeyUser(ctx, vkUser(a.prod.ID, 9))
			notFound(t, err)
			aIntact(t)
		},
		"DeleteValkeyUser": func(t *testing.T) {
			notFound(t, sb.DeleteValkeyUser(ctx, a.prod.ID))
			aIntact(t)
		},
	}
}
