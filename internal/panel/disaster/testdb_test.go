package disaster

import (
	"testing"

	"github.com/evumi/berth/internal/panel/store/sqlite"
	"github.com/evumi/berth/internal/testutil/dbtemplate"
)

// Migrations are slow under -race, so every test clones one migrated file.
var testDBTemplate dbtemplate.Template

func initTestDB(path string) error {
	db, err := sqlite.Open(path)
	if err != nil {
		return err
	}
	return db.Close()
}

// freshTestDB writes a migrated, empty database at path and returns it.
func freshTestDB(t *testing.T, path string) string {
	t.Helper()
	return testDBTemplate.CloneTo(t, path, initTestDB)
}
