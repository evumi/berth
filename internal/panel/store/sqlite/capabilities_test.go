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
	must(t, sa.SetProjectValkeyMode(ctx, a.project.ID, core.ValkeyRegional, "nrt", []string{"nrt", "sgp"}, time.Time{}))
	must(t, sa.UpsertProjectValkeyCell(ctx, &store.ProjectValkeyCell{ProjectID: a.project.ID, Region: "sgp", ServiceID: "svc_cell_sgp", MemoryLimitMB: 64}))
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
		if v.Status != store.ValkeyProvisioning || v.UsedBytes != 0 || v.ServiceID != svc.ID ||
			v.Mode != core.ValkeyRegional || v.HomeRegion != "nrt" || !reflect.DeepEqual(v.Regions, []string{"nrt", "sgp"}) {
			t.Fatalf("A's valkey changed: %+v", v)
		}
		cells, err := sa.ProjectValkeyCells(ctx, a.project.ID)
		must(t, err)
		if len(cells) != 1 || cells[0].Region != "sgp" || cells[0].ServiceID != "svc_cell_sgp" || cells[0].Status != store.ValkeyProvisioning || cells[0].UsedBytes != 0 {
			t.Fatalf("A's cells changed: %+v", cells)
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
		"SetProjectValkeyMode": func(t *testing.T) {
			notFound(t, sb.SetProjectValkeyMode(ctx, a.project.ID, core.ValkeySingle, "xx", nil, time.Time{}))
			aIntact(t)
		},
		"ProjectValkeyCells": func(t *testing.T) { _, err := sb.ProjectValkeyCells(ctx, a.project.ID); notFound(t, err) },
		"ProjectValkeyCell":  func(t *testing.T) { _, err := sb.ProjectValkeyCell(ctx, a.project.ID, "sgp"); notFound(t, err) },
		"UpsertProjectValkeyCell": func(t *testing.T) {
			// B can neither add a cell to A's project nor replace A's cell in a region.
			notFound(t, sb.UpsertProjectValkeyCell(ctx, &store.ProjectValkeyCell{ProjectID: a.project.ID, Region: "tyo", ServiceID: "svc_x", MemoryLimitMB: 1}))
			notFound(t, sb.UpsertProjectValkeyCell(ctx, &store.ProjectValkeyCell{ProjectID: a.project.ID, Region: "sgp", ServiceID: "svc_x", MemoryLimitMB: 1}))
			aIntact(t)
		},
		"SetProjectValkeyCellStatus": func(t *testing.T) {
			notFound(t, sb.SetProjectValkeyCellStatus(ctx, a.project.ID, "sgp", "svc_cell_sgp", nil, store.ValkeyFailed, "x", time.Time{}))
			aIntact(t)
		},
		"SetProjectValkeyCellUsage": func(t *testing.T) {
			notFound(t, sb.SetProjectValkeyCellUsage(ctx, a.project.ID, "sgp", 99, time.Time{}))
			aIntact(t)
		},
		"DeleteProjectValkeyCell": func(t *testing.T) {
			notFound(t, sb.DeleteProjectValkeyCell(ctx, a.project.ID, "sgp"))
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

func TestProjectValkeyCells(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 111)
	os := db.Org(g.org.ID)
	svc := addValkeyService(t, db, g)

	// No Valkey row yet: no cell either, and the mode has nothing to change.
	cell := func(region, service string) *store.ProjectValkeyCell {
		return &store.ProjectValkeyCell{ProjectID: g.project.ID, Region: region, ServiceID: service, MemoryLimitMB: 64}
	}
	if err := os.UpsertProjectValkeyCell(ctx, cell("sgp", "svc_sgp")); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cell without a valkey: %v", err)
	}
	if err := os.SetProjectValkeyMode(ctx, g.project.ID, core.ValkeyRegional, "nrt", nil, time.Time{}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("mode without a valkey: %v", err)
	}

	// A new row is single, without a home region, regions or cells (what every project that
	// predates the migration reads as).
	must(t, os.CreateProjectValkey(ctx, &store.ProjectValkey{ProjectID: g.project.ID, ServiceID: svc.ID, MemoryLimitMB: 64}))
	pv, err := os.ProjectValkey(ctx, g.project.ID)
	must(t, err)
	if pv.Mode != core.ValkeySingle || pv.HomeRegion != "" || pv.Regions == nil || len(pv.Regions) != 0 {
		t.Fatalf("new row = %+v", pv)
	}
	cells, err := os.ProjectValkeyCells(ctx, g.project.ID)
	must(t, err)
	if cells == nil || len(cells) != 0 {
		t.Fatalf("cells of a single project = %#v", cells)
	}
	if err := os.CreateProjectValkey(ctx, &store.ProjectValkey{ProjectID: g.project.ID, ServiceID: "svc_x", MemoryLimitMB: 1, Mode: "global"}); !errors.Is(err, core.ErrInvalid) && !errors.Is(err, core.ErrConflict) {
		t.Fatalf("unknown mode on create: %v", err)
	}

	// Mode: the order of the regions and the home region round-trip; an empty home region keeps
	// the recorded one.
	must(t, os.SetProjectValkeyMode(ctx, g.project.ID, core.ValkeyRegional, "nrt", []string{"sgp", "nrt"}, time.Time{}))
	pv, _ = os.ProjectValkey(ctx, g.project.ID)
	if pv.Mode != core.ValkeyRegional || pv.HomeRegion != "nrt" || !reflect.DeepEqual(pv.Regions, []string{"sgp", "nrt"}) {
		t.Fatalf("regional row = %+v", pv)
	}
	must(t, os.SetProjectValkeyMode(ctx, g.project.ID, core.ValkeyRegional, "", []string{"nrt", "sgp", "fra"}, time.Time{}))
	pv, _ = os.ProjectValkey(ctx, g.project.ID)
	if pv.HomeRegion != "nrt" || !reflect.DeepEqual(pv.Regions, []string{"nrt", "sgp", "fra"}) {
		t.Fatalf("home region was not kept: %+v", pv)
	}
	if err := os.SetProjectValkeyMode(ctx, g.project.ID, "global", "", nil, time.Time{}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("unknown mode: %v", err)
	}

	// Cells: validation, insert, list sorted by region.
	for _, bad := range []*store.ProjectValkeyCell{cell("", "svc_x"), cell("Not A Region", "svc_x"), cell("sgp", ""), {ProjectID: g.project.ID, Region: "sgp", ServiceID: "svc_x"}} {
		if err := os.UpsertProjectValkeyCell(ctx, bad); !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("invalid cell %+v: %v", bad, err)
		}
	}
	must(t, os.UpsertProjectValkeyCell(ctx, cell("sgp", "svc_sgp")))
	must(t, os.UpsertProjectValkeyCell(ctx, cell("fra", "svc_fra")))
	cells, err = os.ProjectValkeyCells(ctx, g.project.ID)
	must(t, err)
	if len(cells) != 2 || cells[0].Region != "fra" || cells[1].Region != "sgp" || cells[0].Status != store.ValkeyProvisioning || cells[0].OrgID != g.org.ID {
		t.Fatalf("cells = %+v", cells)
	}
	got, err := os.ProjectValkeyCell(ctx, g.project.ID, "sgp")
	must(t, err)
	if got.ServiceID != "svc_sgp" || got.MemoryLimitMB != 64 {
		t.Fatalf("cell = %+v", got)
	}
	if _, err := os.ProjectValkeyCell(ctx, g.project.ID, "tyo"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("no tyo cell: %v", err)
	}

	// Status: the service guard and the CAS, like the home row's; usage is per cell.
	if err := os.SetProjectValkeyCellStatus(ctx, g.project.ID, "sgp", "svc_other", nil, store.ValkeyReady, "", time.Time{}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("other service: %v", err)
	}
	if err := os.SetProjectValkeyCellStatus(ctx, g.project.ID, "sgp", "svc_sgp", []string{store.ValkeyDeleting}, store.ValkeyReady, "", time.Time{}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("CAS: %v", err)
	}
	if err := os.SetProjectValkeyCellStatus(ctx, g.project.ID, "tyo", "svc_sgp", nil, store.ValkeyReady, "", time.Time{}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("missing cell: %v", err)
	}
	must(t, os.SetProjectValkeyCellStatus(ctx, g.project.ID, "sgp", "svc_sgp", []string{store.ValkeyProvisioning}, store.ValkeyFailed, "no node", time.Time{}))
	must(t, os.SetProjectValkeyCellUsage(ctx, g.project.ID, "sgp", 777, time.Time{}))
	if err := os.SetProjectValkeyCellUsage(ctx, g.project.ID, "tyo", 1, time.Time{}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("usage of a missing cell: %v", err)
	}
	got, _ = os.ProjectValkeyCell(ctx, g.project.ID, "sgp")
	if got.Status != store.ValkeyFailed || got.Error != "no node" || got.UsedBytes != 777 {
		t.Fatalf("cell = %+v", got)
	}
	if other, _ := os.ProjectValkeyCell(ctx, g.project.ID, "fra"); other.Status != store.ValkeyProvisioning || other.UsedBytes != 0 {
		t.Fatalf("another cell changed: %+v", other)
	}
	if pv, _ = os.ProjectValkey(ctx, g.project.ID); pv.Status != store.ValkeyProvisioning || pv.UsedBytes != 0 {
		t.Fatalf("the home row changed: %+v", pv)
	}

	// Upserting a region again replaces its service (a retry that recreated it) and starts
	// from provisioning with no usage, keeping the creation time.
	created := got.CreatedAt
	must(t, os.UpsertProjectValkeyCell(ctx, cell("sgp", "svc_sgp2")))
	got, _ = os.ProjectValkeyCell(ctx, g.project.ID, "sgp")
	if got.ServiceID != "svc_sgp2" || got.Status != store.ValkeyProvisioning || got.Error != "" || got.UsedBytes != 0 || !got.CreatedAt.Equal(created) {
		t.Fatalf("upserted cell = %+v (created %v)", got, created)
	}

	// Deleting one cell leaves the others and the project's users alone.
	_, err = os.CreateValkeyUser(ctx, vkUser(g.prod.ID, 1))
	must(t, err)
	must(t, os.DeleteProjectValkeyCell(ctx, g.project.ID, "fra"))
	if err := os.DeleteProjectValkeyCell(ctx, g.project.ID, "fra"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("second delete: %v", err)
	}
	if cells, _ = os.ProjectValkeyCells(ctx, g.project.ID); len(cells) != 1 || cells[0].Region != "sgp" {
		t.Fatalf("cells = %+v", cells)
	}
	if _, err := os.ValkeyUser(ctx, g.prod.ID); err != nil {
		t.Fatalf("user lost with a cell: %v", err)
	}

	// Deleting the project's Valkey takes its cells with it.
	must(t, os.DeleteProjectValkey(ctx, g.project.ID))
	if _, err := os.ProjectValkeyCells(ctx, g.project.ID); err != nil {
		t.Fatal(err)
	}
	var n int
	must(t, db.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM project_valkey_cells`).Scan(&n))
	if n != 0 {
		t.Fatalf("%d cell rows outlived the Valkey", n)
	}
	// And so does deleting the project.
	must(t, os.CreateProjectValkey(ctx, &store.ProjectValkey{ProjectID: g.project.ID, ServiceID: svc.ID, MemoryLimitMB: 64}))
	must(t, os.UpsertProjectValkeyCell(ctx, cell("sgp", "svc_sgp")))
	must(t, os.MarkProjectDeleting(ctx, g.project.ID))
	must(t, os.DeleteProject(ctx, g.project.ID))
	must(t, db.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM project_valkey_cells`).Scan(&n))
	if n != 0 {
		t.Fatalf("%d cell rows outlived the project", n)
	}
}
