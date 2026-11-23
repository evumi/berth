package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store/backend"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

// BERTH_TEST_PG_DSN is the PostgreSQL server the PostgreSQL tests use (see store/sqlite/pgtest_test.go).
const pgDSNEnv = "BERTH_TEST_PG_DSN"

var pgSeq atomic.Int64

// newPGDatabase creates an empty database on the test server and returns its URL.
func newPGDatabase(t *testing.T) string {
	t.Helper()
	base := os.Getenv(pgDSNEnv)
	if base == "" {
		t.Skip(pgDSNEnv + " is not set")
	}
	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	name := fmt.Sprintf("berth_cmd_%d_%d", os.Getpid(), pgSeq.Add(1))
	if _, err := admin.Exec(`CREATE DATABASE ` + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		a, err := sql.Open("pgx", base)
		if err != nil {
			return
		}
		defer a.Close()
		_, _ = a.Exec(`DROP DATABASE IF EXISTS ` + name + ` WITH (FORCE)`)
	})
	u, _ := url.Parse(base)
	u.Path = "/" + name
	return u.String()
}

func TestStoreFlagsValue(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "url")
	if err := os.WriteFile(file, []byte(" postgres://u@h/db \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		f    storeFlags
		want string
	}{
		{storeFlags{}, ""},
		{storeFlags{url: "postgres://a@b/c"}, "postgres://a@b/c"},
		{storeFlags{urlFile: file}, "postgres://u@h/db"},
		{storeFlags{url: "postgres://a@b/c", urlFile: file}, "postgres://a@b/c"},
	} {
		got, err := tc.f.value()
		if err != nil || got != tc.want {
			t.Errorf("%+v = %q, %v; want %q", tc.f, got, err, tc.want)
		}
	}
	if _, err := (storeFlags{urlFile: filepath.Join(dir, "missing")}).value(); err == nil {
		t.Error("missing url file accepted")
	}
}

func TestOpenStoreSQLiteDefaultAndMarkedDirectory(t *testing.T) {
	dir := t.TempDir()
	db, err := openStore(context.Background(), dir, "")
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := os.Stat(filepath.Join(dir, "berth.db")); err != nil {
		t.Fatalf("SQLite default did not create berth.db: %v", err)
	}
	if backend.IsPostgres(dir) {
		t.Fatal("a SQLite panel was marked as PostgreSQL")
	}
	// A directory that belongs to a PostgreSQL panel never silently starts an empty SQLite one.
	if err := backend.MarkPostgres(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := openStore(context.Background(), dir, ""); err == nil || !strings.Contains(err.Error(), "--database-url") {
		t.Fatalf("marked directory without a URL: %v", err)
	}
}

func TestPostgresPanelRefusesSQLiteFileFeatures(t *testing.T) {
	dir := t.TempDir()
	if err := backend.MarkPostgres(dir); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"backup", "--data-dir", dir, "--key-file", filepath.Join(dir, "k"), "--output", filepath.Join(dir, "o.bdr")},
		{"retire", "--data-dir", dir},
		{"move-headscale", "--op", "describe", "--data-dir", dir},
	} {
		handled, err := recoveryCommand(args, &bytes.Buffer{})
		if !handled || !errors.Is(err, backend.ErrPostgres) {
			t.Errorf("%v: handled=%v err=%v", args[0], handled, err)
		}
	}
	if got := panelUpgradeBlocked("postgres://x/y"); got == "" || panelUpgradeBlocked("") != "" {
		t.Errorf("self-update gate: %q", got)
	}
	if got := panelMoveUnsupported("postgres://x/y"); got == "" || panelMoveUnsupported("") != "" {
		t.Errorf("panel move gate: %q", got)
	}
}

func TestMigrateDBCommandAndStart(t *testing.T) {
	ctx := context.Background()
	target := newPGDatabase(t)
	dir := t.TempDir()
	lite, err := sqlite.Open(filepath.Join(dir, "berth.db"))
	if err != nil {
		t.Fatal(err)
	}
	u := &core.User{Email: "owner@example.com", Name: "Owner", PasswordHash: "x"}
	if err := lite.System().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	lite.Close()

	// A PostgreSQL panel started before migrating would be a second, empty panel: refused.
	if _, err := openStore(ctx, dir, target); err == nil || !strings.Contains(err.Error(), "migrate-db") {
		t.Fatalf("empty PostgreSQL next to a SQLite panel: %v", err)
	}

	var out bytes.Buffer
	handled, err := migrateDBCommand([]string{"migrate-db", "--from", dir, "--to", target}, &out)
	if !handled || err != nil {
		t.Fatalf("migrate-db: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "Verified") || !strings.Contains(out.String(), "users") || !backend.IsPostgres(dir) {
		t.Fatalf("output %q; marked=%v", out.String(), backend.IsPostgres(dir))
	}

	// The panel's store now opens on PostgreSQL and has the data; berth.db is left alone.
	db, err := openStore(ctx, dir, target)
	if err != nil {
		t.Fatal(err)
	}
	got, err := db.System().UserByEmail(ctx, "owner@example.com")
	if err != nil || got.ID != u.ID {
		t.Fatalf("user after migration: %+v %v", got, err)
	}
	db.Close()
	if _, err := os.Stat(filepath.Join(dir, "berth.db")); err != nil {
		t.Fatal("berth.db was removed")
	}

	// Without the URL the directory no longer starts on SQLite, and a second copy is refused.
	if _, err := openStore(ctx, dir, ""); err == nil {
		t.Fatal("started SQLite on a PostgreSQL panel's directory")
	}
	other := t.TempDir()
	lite2, err := sqlite.Open(filepath.Join(other, "berth.db"))
	if err != nil {
		t.Fatal(err)
	}
	lite2.Close()
	if _, err := migrateDBCommand([]string{"migrate-db", "--from", other, "--to", target}, &bytes.Buffer{}); err == nil ||
		!strings.Contains(err.Error(), "not empty") {
		t.Fatalf("copy into a non-empty database: %v", err)
	}
	if backend.IsPostgres(other) {
		t.Fatal("a refused copy marked the directory")
	}
}

func TestSingleWriterLock(t *testing.T) {
	ctx := context.Background()
	target := newPGDatabase(t)
	a, err := sqlite.OpenPostgres(target)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := sqlite.OpenPostgres(target)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	release, _, err := a.AcquireSingleWriter(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.AcquireSingleWriter(ctx); err == nil || !strings.Contains(err.Error(), "another panel") {
		t.Fatalf("second writer: %v", err)
	}
	release()
	release2, _, err := b.AcquireSingleWriter(ctx)
	if err != nil {
		t.Fatalf("after release: %v", err)
	}
	release2()
}
