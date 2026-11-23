package sqlite

import (
	"os"
	"path/filepath"
	"testing"
)

// A data directory whose name holds URI syntax still opens the file in it.
func TestOpenPathWithURISyntax(t *testing.T) {
	skipPG(t)
	dir := filepath.Join(t.TempDir(), "a#b?c%41")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "berth.db")
	for range 2 {
		db, err := Open(p)
		if err != nil {
			t.Fatal(err)
		}
		db.Close()
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("database not at its path: %v", err)
	}
}
