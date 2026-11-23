// Package backend records which store a panel data directory belongs to.
//
// The panel's own state lives in SQLite (berth.db in the data directory) or, when
// --database-url is set, in PostgreSQL. Several operator commands (backup, retire, move, ...)
// work on berth.db as a file and know nothing about the database URL; a marker file in the data
// directory lets them refuse a PostgreSQL panel instead of failing on a missing file or, worse,
// acting on a stale berth.db left behind by migrate-db.
package backend

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// File is the marker's name inside the data directory.
const File = "store-backend"

const postgres = "postgres"

// ErrPostgres is wrapped by every refusal.
var ErrPostgres = errors.New("the panel state is in PostgreSQL")

// MarkPostgres records that the data directory's panel state is in PostgreSQL.
func MarkPostgres(dataDir string) error {
	return os.WriteFile(filepath.Join(dataDir, File), []byte(postgres+"\n"), 0o600)
}

// IsPostgres reports whether the data directory is marked as a PostgreSQL panel.
func IsPostgres(dataDir string) bool {
	b, err := os.ReadFile(filepath.Join(dataDir, File))
	return err == nil && strings.TrimSpace(string(b)) == postgres
}

// RequireSQLite returns an error naming feature when the data directory is a PostgreSQL panel's.
// Features that read or copy berth.db call it before they touch anything.
func RequireSQLite(dataDir, feature string) error {
	if !IsPostgres(dataDir) {
		return nil
	}
	return fmt.Errorf("%s is not available: the panel state of %s is in PostgreSQL, and this works on the SQLite file berth.db. "+
		"Back the database up with pg_dump or your provider's backups and keep master.key and ca/ from the data directory: %w",
		feature, dataDir, ErrPostgres)
}
