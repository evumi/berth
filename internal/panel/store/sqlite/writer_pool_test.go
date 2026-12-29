package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/evumi/berth/internal/panel/store"
)

func openFileStore(t *testing.T) *DB {
	t.Helper()
	d, err := Open(fixtureSchema.Clone(t, func(path string) error {
		db, err := Open(path)
		if err != nil {
			return err
		}
		return db.Close()
	}))
	must(t, err)
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// The backup must read through its own connection: with the writer busy it still completes, so it
// never makes a writer wait for it either.
func TestVacuumIntoDoesNotUseTheWriter(t *testing.T) {
	d := openFileStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	must(t, d.System().PutSystemSetting(ctx, "saved", []byte("yes")))

	writer, err := d.db.Conn(ctx)
	must(t, err)
	dst := filepath.Join(t.TempDir(), "copy.db")
	short, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	err = d.VacuumInto(short, dst)
	must(t, writer.Close())
	must(t, err)

	c, err := Open(dst)
	must(t, err)
	defer c.Close()
	if v, err := c.System().SystemSetting(ctx, "saved"); err != nil || string(v) != "yes" {
		t.Fatalf("copy has %q, %v", v, err)
	}
}

// Using the outer store for a write inside its transaction waits for a connection the same
// goroutine holds. It must fail at once instead of blocking every writer.
func TestOuterStoreWriteInsideTxFails(t *testing.T) {
	d := openFileStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for name, write := range map[string]func() error{
		"exec":    func() error { _, err := d.q.ExecContext(ctx, `DELETE FROM system_settings`); return err },
		"prepare": func() error { _, err := d.q.PrepareContext(ctx, `DELETE FROM system_settings`); return err },
		"tx":      func() error { return d.Tx(ctx, func(store.Store) error { return nil }) },
		"query": func() error {
			rows, err := d.q.QueryContext(ctx, `DELETE FROM system_settings RETURNING key`)
			if err == nil {
				err = errors.Join(rows.Err(), rows.Close())
			}
			return err
		},
		"query row": func() error {
			var k string
			return d.q.QueryRowContext(ctx, `DELETE FROM system_settings RETURNING key`).Scan(&k)
		},
	} {
		if err := d.Tx(ctx, func(store.Store) error { return write() }); !errors.Is(err, errOuterStoreInTx) {
			t.Errorf("%s inside a transaction = %v, want %v", name, err, errOuterStoreInTx)
		}
	}
	must(t, d.System().PutSystemSetting(ctx, "after", []byte("1")))
}

// Another goroutine that shares the transaction's context only waits its turn.
func TestConcurrentWriteWaitsForTx(t *testing.T) {
	d := openFileStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	done := make(chan error, 1)
	must(t, d.Tx(ctx, func(tx store.Store) error {
		go func() { done <- d.System().PutSystemSetting(ctx, "other", []byte("1")) }()
		for d.db.Stats().WaitCount == 0 && ctx.Err() == nil {
			time.Sleep(time.Millisecond)
		}
		return tx.System().PutSystemSetting(ctx, "own", []byte("1"))
	}))
	must(t, <-done)
}

func TestPanicInTxReleasesTheWriter(t *testing.T) {
	d := openFileStore(t)
	func() {
		defer func() { _ = recover() }()
		_ = d.Tx(context.Background(), func(store.Store) error { panic("callback") })
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	must(t, d.System().PutSystemSetting(ctx, "after", []byte("1")))
}
