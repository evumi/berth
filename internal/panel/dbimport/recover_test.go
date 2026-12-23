package dbimport

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"testing"
	"time"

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

type blockingReader struct {
	data    []byte
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *blockingReader) Read(p []byte) (int, error) {
	r.once.Do(func() { close(r.started) })
	<-r.release
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

// sweep must hold l.mu across the re-read and cancel/stage transition rather than releasing
// TryLock early; active Append and concurrent Start calls must never have their staged file
// deleted or status overwritten underneath them.
func TestSweepDoesNotRaceActiveAppendOrStart(t *testing.T) {
	t.Run("active Append blocks stale sweep", func(t *testing.T) {
		ctx := context.Background()
		e := setup(t, "postgres", "17")
		v, err := e.m.Create(ctx, e.org, e.db.ID, "usr_owner", CreateInput{Source: "upload", Filename: "app.sql", SizeBytes: int64(len(pgDump))})
		if err != nil {
			t.Fatal(err)
		}
		// Advance clock past StaleAfter so sweep would cancel the import if it were idle.
		future := time.Now().Add(DefaultStaleAfter + time.Hour)
		e.m.cfg.Now = func() time.Time { return future }

		br := &blockingReader{data: pgDump, started: make(chan struct{}), release: make(chan struct{})}
		appendErr := make(chan error, 1)
		go func() {
			_, err := e.m.Append(ctx, e.org, e.db.ID, v.ID, 0, br)
			appendErr <- err
		}()
		<-br.started

		// Sweep while Append holds l.mu must not cancel or delete the staged file.
		e.m.sweep(ctx, false)
		e.m.sweep(ctx, true)

		close(br.release)
		if err := <-appendErr; err != nil {
			t.Fatalf("Append failed after concurrent sweep: %v", err)
		}
		got, err := e.m.Get(ctx, e.org, e.db.ID, v.ID)
		if err != nil || got.Status != store.ImportReady {
			t.Fatalf("status = %v (err %v), want ready", got.Status, err)
		}
	})

	t.Run("concurrent sweep and Start after restart serialize cleanly", func(t *testing.T) {
		ctx := context.Background()
		for range 12 {
			e := setup(t, "postgres", "17")
			v := e.upload(t, "app.sql", pgDump, len(pgDump))
			// Simulate a restart (empty m.live) after StaleAfter has elapsed.
			cfg := e.m.cfg
			future := time.Now().Add(DefaultStaleAfter + time.Hour)
			cfg.Now = func() time.Time { return future }
			restarted := New(cfg, e.ms, fakeCreds{}, e.bk, e.node, e.node)

			startCh := make(chan struct{})
			var wg sync.WaitGroup
			var startErr error
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-startCh
				restarted.sweep(ctx, false)
			}()
			go func() {
				defer wg.Done()
				<-startCh
				_, startErr = restarted.Start(ctx, e.org, e.db.ID, v.ID, "usr_owner", StartInput{})
			}()
			close(startCh)
			wg.Wait()
			restarted.Wait()

			im, err := e.ms.Org(e.org).DatabaseImport(ctx, v.ID)
			if err != nil {
				t.Fatal(err)
			}
			if startErr == nil {
				if im.Status != store.ImportSucceeded {
					t.Fatalf("Start won but import ended in %s (%q), want succeeded", im.Status, im.Error)
				}
			} else {
				if !errors.Is(startErr, core.ErrConflict) {
					t.Fatalf("Start error = %v, want ErrConflict when sweep won", startErr)
				}
				if im.Status != store.ImportCanceled {
					t.Fatalf("sweep won but status = %s, want canceled", im.Status)
				}
				p, err := restarted.stagePath(e.org, v.ID)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("staged file still exists after cancel: %v", err)
				}
			}
		}
	})
}
