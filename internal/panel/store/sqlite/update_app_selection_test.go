package sqlite

import (
	"context"
	"path/filepath"
	"testing"
)

func TestUpdateAppSelectionPersistsAcrossReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "updates.db")
	db, err := Open(path)
	must(t, err)
	st, err := db.UpdateSettings(ctx)
	must(t, err)
	if st.AppInstallationID != 0 || st.AppRepoID != 0 {
		t.Fatal("unexpected default App selection")
	}
	st.AppInstallationID, st.AppRepoID = 42, 75
	must(t, db.SaveUpdateSettings(ctx, st))
	must(t, db.Close())
	db, err = Open(path)
	must(t, err)
	defer db.Close()
	got, err := db.UpdateSettings(ctx)
	must(t, err)
	if got.AppInstallationID != 42 || got.AppRepoID != 75 {
		t.Fatalf("App binding not persisted: %+v", got)
	}
	got.AppInstallationID, got.AppRepoID = 0, 0
	must(t, db.SaveUpdateSettings(ctx, got))
	got, err = db.UpdateSettings(ctx)
	must(t, err)
	if got.AppInstallationID != 0 || got.AppRepoID != 0 {
		t.Fatal("App selection did not clear")
	}
}
