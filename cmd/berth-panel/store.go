package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/evumi/berth/internal/panel/store/backend"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

// ---- store selection (owner: integrator) ----

// storeFlags choose where the panel keeps its own state. Empty keeps SQLite in the data
// directory, exactly as before; a PostgreSQL URL switches to PostgreSQL (docs/POSTGRES.md).
type storeFlags struct {
	url, urlFile string
}

func (f *storeFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.url, "database-url", os.Getenv("BERTH_DATABASE_URL"),
		"PostgreSQL URL for the panel's own state, postgres://user:password@host:5432/berth?sslmode=verify-full (env BERTH_DATABASE_URL, preferred: arguments are visible to other users). Empty: SQLite in --data-dir")
	fs.StringVar(&f.urlFile, "database-url-file", os.Getenv("BERTH_DATABASE_URL_FILE"),
		"file holding the PostgreSQL URL (env BERTH_DATABASE_URL_FILE); used when --database-url is empty")
}

// value returns the configured PostgreSQL URL, "" for SQLite.
func (f storeFlags) value() (string, error) {
	if u := strings.TrimSpace(f.url); u != "" {
		return u, nil
	}
	if f.urlFile == "" {
		return "", nil
	}
	b, err := os.ReadFile(f.urlFile)
	if err != nil {
		return "", fmt.Errorf("database url file: %w", err)
	}
	u := strings.TrimSpace(string(b))
	if u == "" {
		return "", fmt.Errorf("database url file %s is empty", f.urlFile)
	}
	return u, nil
}

// errPostgresFeature is the refusal for a feature that only exists for the SQLite file.
func errPostgresFeature(feature string) error {
	return fmt.Errorf("%s is not available with a PostgreSQL store (--database-url): it copies or fences the SQLite file berth.db. "+
		"Use pg_dump or your provider's backups for the database, and keep master.key and ca/ from the data directory", feature)
}

// panelUpgradeBlocked is the reason the in-panel self-update is off (updates.Config), "" when it
// works. Its safety net is a VACUUM INTO copy of berth.db taken before the swap, restored when
// the new binary cannot start; PostgreSQL has neither.
func panelUpgradeBlocked(dbURL string) string {
	if dbURL == "" {
		return ""
	}
	return "in-place panel upgrades need the pre-upgrade copy of berth.db they roll back to, which a PostgreSQL store does not have. " +
		"Take a database backup (pg_dump), then replace the berth-panel binary and restart it; agents can still be updated from here"
}

// panelMoveUnsupported is the reason a panel move cannot start (panelmove.Config), "" when it can.
// A move ships berth.db inside encrypted snapshots.
func panelMoveUnsupported(dbURL string) string {
	if dbURL == "" {
		return ""
	}
	return "moving the panel to another node copies berth.db in snapshots, and this panel stores its state in PostgreSQL. " +
		"Point a panel on the new machine at the same database instead (stop this one first: only one panel may write to it)"
}

// openStore opens the panel's store: PostgreSQL when dbURL is set, otherwise SQLite in dataDir.
func openStore(ctx context.Context, dataDir, dbURL string) (*sqlite.DB, error) {
	if dbURL == "" {
		if backend.IsPostgres(dataDir) {
			return nil, fmt.Errorf("%s belongs to a panel that stores its state in PostgreSQL: set --database-url (or BERTH_DATABASE_URL); "+
				"starting on SQLite here would run an empty panel next to the real one", dataDir)
		}
		return sqlite.Open(filepath.Join(dataDir, "berth.db"))
	}
	db, err := sqlite.OpenPostgres(dbURL)
	if err != nil {
		return nil, err
	}
	// A data directory that still holds a SQLite panel next to an empty PostgreSQL database
	// means migrate-db was forgotten: starting would create a second, empty panel.
	if st, err := os.Stat(filepath.Join(dataDir, "berth.db")); err == nil && st.Mode().IsRegular() && !backend.IsPostgres(dataDir) {
		n, err := db.System().CountUsers(ctx)
		if err != nil {
			db.Close()
			return nil, err
		}
		if n == 0 {
			db.Close()
			return nil, fmt.Errorf("%s holds a SQLite panel (berth.db) but the PostgreSQL database is empty: copy it first with "+
				"`berth-panel migrate-db --from %s --to <url>`, or move berth.db away to start a new panel", dataDir, filepath.Join(dataDir, "berth.db"))
		}
	}
	if err := backend.MarkPostgres(dataDir); err != nil {
		db.Close()
		return nil, fmt.Errorf("record the store backend: %w", err)
	}
	return db, nil
}

// migrateDBCommand is `berth-panel migrate-db`: copy a SQLite panel into an empty PostgreSQL
// database. It runs offline; the panel that owns the SQLite file should be stopped so the copy
// is the final state.
func migrateDBCommand(args []string, out io.Writer) (bool, error) {
	if len(args) == 0 || args[0] != "migrate-db" {
		return false, nil
	}
	fs := flag.NewFlagSet("migrate-db", flag.ContinueOnError)
	fs.SetOutput(out)
	from := fs.String("from", "", "SQLite database file (berth.db) or the panel data directory that holds it")
	var to storeFlags
	fs.StringVar(&to.url, "to", "", "PostgreSQL URL of an empty database (default: BERTH_DATABASE_URL)")
	fs.StringVar(&to.urlFile, "to-file", "", "file holding the PostgreSQL URL (default: BERTH_DATABASE_URL_FILE)")
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return true, nil
		}
		return true, err
	}
	if fs.NArg() != 0 || *from == "" {
		return true, errors.New("migrate-db needs --from <berth.db or data directory> and --to <postgres url>")
	}
	if to.url == "" && to.urlFile == "" {
		to.url, to.urlFile = os.Getenv("BERTH_DATABASE_URL"), os.Getenv("BERTH_DATABASE_URL_FILE")
	}
	url, err := to.value()
	if err != nil {
		return true, err
	}
	if url == "" {
		return true, errors.New("migrate-db needs the target: --to, --to-file or BERTH_DATABASE_URL")
	}
	dataDir, file := "", *from
	if st, err := os.Stat(*from); err == nil && st.IsDir() {
		dataDir, file = *from, filepath.Join(*from, "berth.db")
	} else if filepath.Base(*from) == "berth.db" {
		dataDir = filepath.Dir(*from)
	}
	if dataDir != "" && backend.IsPostgres(dataDir) {
		return true, fmt.Errorf("%s already belongs to a PostgreSQL panel: %w", dataDir, backend.ErrPostgres)
	}
	ctx := context.Background()
	dst, err := sqlite.OpenPostgres(url)
	if err != nil {
		return true, fmt.Errorf("target database: %w", err)
	}
	defer dst.Close()
	fmt.Fprintf(out, "Copying %s into PostgreSQL in one transaction...\n", file)
	counts, err := sqlite.CopyToPostgres(ctx, file, dst, func(table string, rows int64) {
		if rows > 0 {
			fmt.Fprintf(out, "  %-32s %d rows\n", table, rows)
		}
	})
	if err != nil {
		return true, fmt.Errorf("nothing was copied: %w", err)
	}
	var tables, rows int64
	for _, c := range counts {
		tables++
		rows += c.Target
	}
	fmt.Fprintf(out, "Verified %d tables, %d rows: every table has the same row count in SQLite and PostgreSQL.\n", tables, rows)
	if dataDir != "" {
		if err := backend.MarkPostgres(dataDir); err != nil {
			return true, fmt.Errorf("copied, but could not mark %s as a PostgreSQL panel: %w", dataDir, err)
		}
		fmt.Fprintf(out, "Marked %s as a PostgreSQL panel. berth.db was left in place; keep it until the panel has run on PostgreSQL, then archive it.\n", dataDir)
	}
	fmt.Fprintln(out, "Start the panel with --database-url (or BERTH_DATABASE_URL) set to the same URL.")
	return true, nil
}

// ---- end store selection ----
