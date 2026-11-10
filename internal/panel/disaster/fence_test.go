package disaster

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/panel/store/sqlite"
)

// A restore is a new panel epoch with node failovers held: the panel it replaces shares its CA
// and may still run, and the nodes have not found the new one yet.
func TestRestoreStartsANewEpochAndHoldsFailovers(t *testing.T) {
	f := fixture(t)
	ctx := context.Background()
	src, err := sqlite.Open(filepath.Join(f.dir, "berth.db"))
	must(t, err)
	if e, err := Epoch(ctx, src.System()); err != nil || e != 1 {
		t.Fatalf("a panel that was never restored: epoch %d, %v", e, err)
	}
	must(t, src.Close())

	archive := filepath.Join(t.TempDir(), "a.bdr")
	_, err = Create(ctx, f.dir, archive, f.key, "v")
	must(t, err)
	first := filepath.Join(t.TempDir(), "first")
	m, err := Restore(ctx, archive, first, f.key)
	must(t, err)
	if m.Epoch != 2 {
		t.Fatalf("restored epoch %d, want 2", m.Epoch)
	}
	// The source is untouched: it is the panel being replaced.
	src, err = sqlite.Open(filepath.Join(f.dir, "berth.db"))
	must(t, err)
	if e, _ := Epoch(ctx, src.System()); e != 1 {
		t.Fatalf("the restore changed the source's epoch to %d", e)
	}
	must(t, src.Close())

	db, err := sqlite.Open(filepath.Join(first, "berth.db"))
	must(t, err)
	if e, err := Epoch(ctx, db.System()); err != nil || e != 2 {
		t.Fatalf("epoch %d, %v", e, err)
	}
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	until, err := ClaimRestoreHold(ctx, db.System(), now, 30*time.Minute)
	if err != nil || !until.Equal(now.Add(30*time.Minute)) {
		t.Fatalf("hold until %v, %v", until, err)
	}
	// It counts from the first start: a restart inside the hold keeps its end.
	if again, _ := ClaimRestoreHold(ctx, db.System(), now.Add(10*time.Minute), 30*time.Minute); !again.Equal(until) {
		t.Fatalf("a restart moved the hold to %v", again)
	}
	if after, _ := ClaimRestoreHold(ctx, db.System(), now.Add(31*time.Minute), 30*time.Minute); !after.IsZero() {
		t.Fatalf("hold still %v after it passed", after)
	}
	if gone, _ := ClaimRestoreHold(ctx, db.System(), now, 30*time.Minute); !gone.IsZero() {
		t.Fatal("a passed hold came back")
	}
	must(t, db.Close())

	// A backup of the restored panel, restored again, is the next epoch.
	archive2 := filepath.Join(t.TempDir(), "b.bdr")
	_, err = Create(ctx, first, archive2, f.key, "v")
	must(t, err)
	m, err = Restore(ctx, archive2, filepath.Join(t.TempDir(), "second"), f.key)
	must(t, err)
	if m.Epoch != 3 {
		t.Fatalf("second restore epoch %d, want 3", m.Epoch)
	}
}

func TestRestoreHoldCanBeTurnedOff(t *testing.T) {
	f := fixture(t)
	ctx := context.Background()
	archive := filepath.Join(t.TempDir(), "a.bdr")
	_, err := Create(ctx, f.dir, archive, f.key, "v")
	must(t, err)
	dest := filepath.Join(t.TempDir(), "r")
	_, err = Restore(ctx, archive, dest, f.key)
	must(t, err)
	db, err := sqlite.Open(filepath.Join(dest, "berth.db"))
	must(t, err)
	defer db.Close()
	if until, err := ClaimRestoreHold(ctx, db.System(), time.Now(), 0); err != nil || !until.IsZero() {
		t.Fatalf("--restore-grace 0: %v %v", until, err)
	}
	if until, _ := ClaimRestoreHold(ctx, db.System(), time.Now(), time.Hour); !until.IsZero() {
		t.Fatal("a declined hold was armed by a later start")
	}
}

func TestRetirementMarker(t *testing.T) {
	f := fixture(t)
	ctx := context.Background()
	if r, err := Retired(f.dir); r != nil || err != nil {
		t.Fatalf("fresh directory: %+v %v", r, err)
	}
	at := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	must(t, Retire(f.dir, Retirement{At: at, Reason: "final backup", NewerEpoch: 7}))
	// The first retirement is kept.
	must(t, Retire(f.dir, Retirement{At: at.Add(time.Hour), Reason: "again"}))
	r, err := Retired(f.dir)
	if err != nil || r == nil || r.Reason != "final backup" || !r.At.Equal(at) || r.NewerEpoch != 7 {
		t.Fatalf("%+v %v", r, err)
	}
	if st, err := os.Stat(filepath.Join(f.dir, retiredFile)); err != nil || st.Mode().Perm()&0o077 != 0 {
		t.Fatalf("marker mode %v %v", st.Mode(), err)
	}
	// The marker and the lock stay on the machine the panel left: a restore of this data is the
	// panel that replaces it, and must start.
	unlock, err := Lock(f.dir)
	must(t, err)
	archive := filepath.Join(t.TempDir(), "a.bdr")
	m, err := Create(ctx, f.dir, archive, f.key, "v")
	must(t, err)
	unlock()
	for _, file := range m.Files {
		if strings.Contains(file.Path, "retired") || strings.Contains(file.Path, "lock") {
			t.Fatalf("archive carries %s", file.Path)
		}
	}
	dest := filepath.Join(t.TempDir(), "r")
	_, err = Restore(ctx, archive, dest, f.key)
	must(t, err)
	if r, _ := Retired(dest); r != nil {
		t.Fatal("the restored panel is retired")
	}
	// A damaged marker still retires: starting a panel that may have been replaced is worse.
	must(t, os.WriteFile(filepath.Join(f.dir, retiredFile), []byte("{"), 0o600))
	if r, _ := Retired(f.dir); r == nil {
		t.Fatal("a damaged marker let the panel start")
	}
	must(t, Unretire(f.dir))
	must(t, Unretire(f.dir))
	if r, _ := Retired(f.dir); r != nil {
		t.Fatal("still retired after the undo")
	}
}

func TestDataDirectoryLock(t *testing.T) {
	dir := t.TempDir()
	unlock, err := Lock(dir)
	must(t, err)
	if _, err := Lock(dir); !errors.Is(err, ErrLocked) {
		t.Fatalf("second panel on one data directory: %v", err)
	}
	start := time.Now()
	if _, err := WaitLock(context.Background(), dir, 300*time.Millisecond); !errors.Is(err, ErrLocked) || time.Since(start) < 250*time.Millisecond {
		t.Fatalf("WaitLock: %v after %v", err, time.Since(start))
	}
	go func() { time.Sleep(100 * time.Millisecond); unlock() }()
	again, err := WaitLock(context.Background(), dir, 5*time.Second)
	must(t, err)
	again()
	third, err := Lock(dir)
	must(t, err)
	third()
}

// A directory restored from a move's preparatory snapshot only runs a standby; the marker
// stays out of backups, so a backup of it restores a directory that can run.
func TestStandbyOnlyMarker(t *testing.T) {
	f := fixture(t)
	ctx := context.Background()
	if StandbyOnly(f.dir) {
		t.Fatal("a fresh directory is standby-only")
	}
	must(t, MarkStandbyOnly(f.dir))
	if !StandbyOnly(f.dir) {
		t.Fatal("not marked")
	}
	archive := filepath.Join(t.TempDir(), "a.bdr")
	_, err := Create(ctx, f.dir, archive, f.key, "v")
	must(t, err)
	dest := filepath.Join(t.TempDir(), "r")
	_, err = Restore(ctx, archive, dest, f.key)
	must(t, err)
	if StandbyOnly(dest) {
		t.Fatal("the marker travelled in a backup")
	}
}

// An archive older than a later restore: the operator raises the epoch past what nodes follow.
func TestRaiseEpoch(t *testing.T) {
	f := fixture(t)
	ctx := context.Background()
	archive := filepath.Join(t.TempDir(), "a.bdr")
	_, err := Create(ctx, f.dir, archive, f.key, "v")
	must(t, err)
	dest := filepath.Join(t.TempDir(), "r")
	m, err := Restore(ctx, archive, dest, f.key)
	must(t, err)
	if m.Epoch != 2 {
		t.Fatalf("epoch %d", m.Epoch)
	}
	if e, err := RaiseEpoch(ctx, dest, 2); err != nil || e != 2 {
		t.Fatalf("an epoch already reached: %d %v", e, err)
	}
	if e, err := RaiseEpoch(ctx, dest, 5); err != nil || e != 5 {
		t.Fatalf("raise: %d %v", e, err)
	}
	db, err := sqlite.Open(filepath.Join(dest, "berth.db"))
	must(t, err)
	defer db.Close()
	if e, _ := Epoch(ctx, db.System()); e != 5 {
		t.Fatalf("stored epoch %d", e)
	}
}
