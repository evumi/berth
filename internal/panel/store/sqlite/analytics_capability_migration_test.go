package sqlite

import (
	"context"
	"database/sql"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func TestAnalyticsCapabilityMigration(t *testing.T) {
	ctx := context.Background()
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "old.db")+"?_pragma=foreign_keys(1)")
	must(t, err)
	defer raw.Close()
	raw.SetMaxOpenConns(1)
	db := newRawDB(raw)
	names, err := fs.Glob(migrationFS, "migrations/*.sql")
	must(t, err)
	sort.Strings(names)
	var body []byte
	for _, name := range names {
		b, err := migrationFS.ReadFile(name)
		must(t, err)
		if strings.HasPrefix(name, "migrations/0067_") {
			body = b
			break
		}
		_, err = raw.Exec(string(b))
		must(t, err)
	}
	if body == nil {
		t.Fatal("migration 0067 is missing")
	}
	// buildGraph writes services and domains through today's store, which needs the later columns.
	regions, err := migrationFS.ReadFile("migrations/0075_service_deployment_regions.sql")
	must(t, err)
	_, err = raw.Exec(string(regions))
	must(t, err)
	kind, err := migrationFS.ReadFile("migrations/0083_service_kind.sql")
	must(t, err)
	_, err = raw.Exec(string(kind))
	must(t, err)
	for _, m := range []string{"0068_alerts_uptime.sql", "0089_autoscale.sql", "0090_release_controls.sql", "0091_service_pause.sql", "0092_domain_dns_auto.sql", "0093_git_connections.sql", "0101_ci_tokens_deploy_hooks_status_pages.sql", "0103_static_sites.sql", "0104_rbac_eng_qa_projects.sql", "0119_static_site_quota.sql"} {
		b, err := migrationFS.ReadFile("migrations/" + m)
		must(t, err)
		_, err = raw.Exec(string(b))
		must(t, err)
	}
	// 0074 only adds this one domain column; 0100 adds services.otel and extra_ports; 0106 adds max_public_ports on orgs; 0107 adds sandbox quotas on orgs.
	_, err = raw.Exec(`ALTER TABLE domains ADD COLUMN dns_state TEXT NOT NULL DEFAULT ''`)
	must(t, err)
	_, err = raw.Exec(`ALTER TABLE services ADD COLUMN otel TEXT NOT NULL DEFAULT ''`)
	must(t, err)
	_, err = raw.Exec(`ALTER TABLE services ADD COLUMN extra_ports TEXT NOT NULL DEFAULT ''`)
	must(t, err)
	_, err = raw.Exec(`ALTER TABLE orgs ADD COLUMN max_public_ports INTEGER NOT NULL DEFAULT 0`)
	must(t, err)
	_, err = raw.Exec(`ALTER TABLE orgs ADD COLUMN max_sandboxes INTEGER NOT NULL DEFAULT 0`)
	must(t, err)
	_, err = raw.Exec(`ALTER TABLE orgs ADD COLUMN max_sandbox_cpu_milli INTEGER NOT NULL DEFAULT 0`)
	must(t, err)
	_, err = raw.Exec(`ALTER TABLE orgs ADD COLUMN max_sandbox_memory_mb INTEGER NOT NULL DEFAULT 0`)
	must(t, err)
	_, err = raw.Exec(`ALTER TABLE orgs ADD COLUMN max_paused_sandboxes INTEGER NOT NULL DEFAULT 0`)
	must(t, err)
	_, err = raw.Exec(`ALTER TABLE orgs ADD COLUMN max_sandbox_storage_gb INTEGER NOT NULL DEFAULT 0`)
	must(t, err)
	_, err = raw.Exec(`ALTER TABLE instances ADD COLUMN health_reason TEXT NOT NULL DEFAULT ''`)
	must(t, err)
	_, err = raw.Exec(`ALTER TABLE services ADD COLUMN run_user TEXT NOT NULL DEFAULT ''`)
	must(t, err)
	_, err = raw.Exec(`ALTER TABLE services ADD COLUMN entrypoint TEXT NOT NULL DEFAULT 'null'`)
	must(t, err)
	_, err = raw.Exec(`ALTER TABLE projects ADD COLUMN demo_protected INTEGER NOT NULL DEFAULT 0`)
	must(t, err)
	_, err = raw.Exec(`ALTER TABLE services ADD COLUMN scale_to_zero TEXT NOT NULL DEFAULT ''`)
	must(t, err)
	_, err = raw.Exec(`ALTER TABLE services ADD COLUMN sleeping_at INTEGER NOT NULL DEFAULT 0`)
	must(t, err)
	_, err = raw.Exec(`ALTER TABLE services ADD COLUMN last_active_at INTEGER NOT NULL DEFAULT 0`)
	must(t, err)
	_, err = raw.Exec(`ALTER TABLE orgs ADD COLUMN demo_sandbox_exempt INTEGER NOT NULL DEFAULT 0`)
	must(t, err)

	web := buildGraph(t, db, "web", 1)
	off := buildGraph(t, db, "off", 2)
	on := buildGraph(t, db, "on", 3)

	_, err = raw.ExecContext(ctx, `INSERT INTO project_capabilities(project_id, org_id, name, enabled_at, enabled_by) VALUES (?,?,?,?,?)`,
		web.project.ID, web.org.ID, "kv", 1, "user")
	must(t, err)
	bind := func(id string, g *graph, svc, env, site, mode string) {
		t.Helper()
		_, err := raw.ExecContext(ctx, `INSERT INTO analytics_bindings(id, org_id, service_id, environment_id, site_id, collection_mode, updated_at) VALUES (?,?,?,?,?,?,0)`,
			id, g.org.ID, svc, env, site, mode)
		must(t, err)
	}
	bind("bnd_site", web, web.service.ID, web.prod.ID, "site_1", "on")
	bind("bnd_empty_off", off, off.service.ID, off.prod.ID, "", "off")
	bind("bnd_empty_on", on, on.service.ID, on.prod.ID, "", "on")

	_, err = raw.ExecContext(ctx, string(body))
	must(t, err)

	capOf := func(projectID string) []string {
		t.Helper()
		rows, err := raw.QueryContext(ctx, `SELECT name || '|' || enabled_by || '|' || CAST(enabled_at > 0 AS TEXT) FROM project_capabilities WHERE project_id = ? ORDER BY name`, projectID)
		must(t, err)
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			must(t, rows.Scan(&s))
			out = append(out, s)
		}
		return out
	}
	if got := capOf(web.project.ID); strings.Join(got, ",") != "analytics|migration|1,kv|user|1" {
		t.Fatalf("bound project capabilities = %v", got)
	}
	if got := capOf(off.project.ID); len(got) != 0 {
		t.Fatalf("project with only an empty off binding got capabilities %v", got)
	}
	if got := capOf(on.project.ID); len(got) != 0 {
		t.Fatalf("project with only an empty collecting binding got capabilities %v", got)
	}

	var n int
	must(t, raw.QueryRowContext(ctx, `SELECT count(*) FROM analytics_bindings WHERE id = 'bnd_empty_off'`).Scan(&n))
	if n != 0 {
		t.Fatal("empty off binding was not deleted")
	}
	must(t, raw.QueryRowContext(ctx, `SELECT count(*) FROM analytics_bindings WHERE id IN ('bnd_site','bnd_empty_on')`).Scan(&n))
	if n != 2 {
		t.Fatalf("bindings that carry data were removed: %d kept", n)
	}
}
