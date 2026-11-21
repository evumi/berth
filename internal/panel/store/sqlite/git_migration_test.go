package sqlite

import (
	"context"
	"database/sql"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

// 0093 replaces github_push_heads with git_push_heads keyed by connection: heads recorded by an
// older panel must survive as GitHub (connection ”) heads, still readable through the store.
func TestGitConnectionsMigrationKeepsPushHeads(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "old.db")
	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	must(t, err)
	raw.SetMaxOpenConns(1)
	defer raw.Close()

	// A database as the previous release left it: migrations up to 0092 applied and recorded.
	names, err := fs.Glob(migrationFS, "migrations/*.sql")
	must(t, err)
	sort.Strings(names)
	_, err = raw.Exec(`CREATE TABLE schema_migrations (version TEXT PRIMARY KEY, applied_at INTEGER NOT NULL)`)
	must(t, err)
	applied := 0
	for _, name := range names {
		if strings.HasPrefix(name, "migrations/0093_") {
			break
		}
		b, err := migrationFS.ReadFile(name)
		must(t, err)
		_, err = raw.Exec(string(b))
		must(t, err)
		_, err = raw.Exec(`INSERT INTO schema_migrations(version, applied_at) VALUES (?, 1)`, strings.TrimSuffix(strings.TrimPrefix(name, "migrations/"), ".sql"))
		must(t, err)
		applied++
	}
	if applied == 0 {
		t.Fatal("no migration before 0093 found")
	}

	for _, org := range []string{"org_a", "org_b"} {
		_, err = raw.Exec(`INSERT INTO orgs(id, slug, name, created_at) VALUES (?, ?, ?, 1)`, org, org, org)
		must(t, err)
	}
	heads := []struct {
		org    string
		repo   int64
		branch string
		sha    string
		at     time.Time
	}{
		{"org_a", 5, "main", "sha-a-main", time.Unix(1000, 0)},
		{"org_a", 5, "dev", "sha-a-dev", time.Unix(1001, 0)},
		{"org_a", 6, "main", "sha-a-6", time.Unix(1002, 0)},
		{"org_b", 5, "main", "sha-b-main", time.Unix(1003, 0)},
	}
	for _, h := range heads {
		_, err = raw.Exec(`INSERT INTO github_push_heads(org_id, repo_id, branch, sha, pushed_at) VALUES (?,?,?,?,?)`, h.org, h.repo, h.branch, h.sha, ts(h.at))
		must(t, err)
	}
	must(t, raw.Close())

	db, err := Open(path) // applies 0093 (and anything after it)
	must(t, err)
	defer db.Close()

	var old int
	must(t, db.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'github_push_heads'`).Scan(&old))
	if old != 0 {
		t.Error("github_push_heads still exists")
	}
	var total, nonGitHub int
	must(t, db.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(connection_id <> ''), 0) FROM git_push_heads`).Scan(&total, &nonGitHub))
	if total != len(heads) || nonGitHub != 0 {
		t.Fatalf("git_push_heads has %d rows (%d with a connection), want %d GitHub rows", total, nonGitHub, len(heads))
	}
	for _, h := range heads {
		got, err := db.Org(h.org).PushHead(ctx, core.RepoRef{ID: h.repo}, h.branch)
		if err != nil {
			t.Errorf("%s repo %d %s: %v", h.org, h.repo, h.branch, err)
			continue
		}
		if got.SHA != h.sha || !got.PushedAt.Equal(h.at) || got.ConnectionID != "" {
			t.Errorf("%s repo %d %s: %+v", h.org, h.repo, h.branch, got)
		}
	}
	// Heads stay per org.
	if _, err := db.Org("org_b").PushHead(ctx, core.RepoRef{ID: 5}, "dev"); err == nil {
		t.Error("org_b sees org_a's branch")
	}
}
