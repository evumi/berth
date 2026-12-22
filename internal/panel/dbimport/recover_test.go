package dbimport

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// A running row that no goroutine of this process runs (the panel was restored or moved and the
// staged file did not come along, or recording the end failed) must not lock the database.
func TestCancelImportNoPanelProcessRuns(t *testing.T) {
	ctx := context.Background()
	e := setup(t, "postgres", "17")
	v := e.upload(t, "app.sql", pgDump, len(pgDump))
	os := e.ms.Org(e.org)
	im, err := os.DatabaseImport(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	im.Status = store.ImportRunning
	if err := os.UpdateDatabaseImport(ctx, im); err != nil {
		t.Fatal(err)
	}
	e.m.removeStage(e.org, v.ID)
	restarted := New(e.m.cfg, e.ms, fakeCreds{}, e.bk, e.node, e.node)
	restarted.sweep(ctx, true) // finds no file, so cannot close the row by itself

	got, err := restarted.Cancel(ctx, e.org, e.db.ID, v.ID)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if got.Status != store.ImportFailed || got.Error == "" {
		t.Fatalf("status %s, error %q", got.Status, got.Error)
	}
	if _, err := restarted.Create(ctx, e.org, e.db.ID, "usr_owner", CreateInput{Source: "upload", Filename: "b.sql", SizeBytes: 4}); err != nil {
		t.Fatalf("a new import after the discard: %v", err)
	}
}

type ctxStore struct{ store.Store }

func (s ctxStore) Org(id string) store.OrgStore { return ctxOrg{s.Store.Org(id)} }

type ctxOrg struct{ store.OrgStore }

func (o ctxOrg) UpdateDatabaseImport(ctx context.Context, im *store.DatabaseImport) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return o.OrgStore.UpdateDatabaseImport(ctx, im)
}

// The browser does not send another chunk once the panel holds every byte, so the last request
// must record the result even when its client is gone.
func TestLastChunkRecordedAfterClientLeaves(t *testing.T) {
	e := setup(t, "postgres", "17")
	m := New(e.m.cfg, ctxStore{e.ms}, fakeCreds{}, e.bk, e.node, e.node)
	v, err := m.Create(context.Background(), e.org, e.db.ID, "usr_owner", CreateInput{Source: "upload", Filename: "a.sql", SizeBytes: int64(len(pgDump))})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.Append(ctx, e.org, e.db.ID, v.ID, 0, bytes.NewReader(pgDump)); err != nil && !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
	got, err := m.Get(context.Background(), e.org, e.db.ID, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.ImportReady {
		t.Fatalf("status %s, want ready", got.Status)
	}
}

// The panel was killed between the last byte and recording it.
func TestStartupInspectsFullyUploadedImport(t *testing.T) {
	ctx := context.Background()
	e := setup(t, "postgres", "17")
	v := e.upload(t, "app.sql", pgDump, len(pgDump))
	os := e.ms.Org(e.org)
	im, err := os.DatabaseImport(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	im.Status = store.ImportUploading
	if err := os.UpdateDatabaseImport(ctx, im); err != nil {
		t.Fatal(err)
	}
	restarted := New(e.m.cfg, e.ms, fakeCreds{}, e.bk, e.node, e.node)
	restarted.sweep(ctx, true)
	if im, err = os.DatabaseImport(ctx, v.ID); err != nil || im.Status != store.ImportReady {
		t.Fatalf("status %v (%v), want ready", im.Status, err)
	}
}
