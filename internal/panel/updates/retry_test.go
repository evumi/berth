package updates

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// fullDisk leaves a partial backup behind, as VACUUM INTO does when the disk fills up.
type fullDisk struct{}

func (fullDisk) VacuumInto(_ context.Context, path string) error {
	_ = os.WriteFile(path, []byte("partial"), 0o600)
	return errors.New("database or disk is full")
}

func TestFailedAutoUpgradeWaitsAndLeavesNothing(t *testing.T) {
	ctx := context.Background()
	f := newMgr(t, "v0.0.1")
	f.m.d.DB = fullDisk{}
	f.publish(t, "v0.0.2", true)
	f.m.Check(ctx)
	on, all := true, "00:00"
	f.m.UpdateSettings(ctx, SettingsPatch{AutoUpgrade: &on, WindowStart: &all, WindowEnd: &all}, "u")
	now := time.Date(2026, 10, 26, 3, 0, 0, 0, time.UTC)
	f.m.cfg.Now = func() time.Time { return now }
	starts := func() (n int) {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, a := range f.audits {
			if a == ":update.started" {
				n++
			}
		}
		return n
	}
	f.m.maybeAuto(ctx)
	waitState(t, f.m, StepFailed)
	if left, _ := filepath.Glob(filepath.Join(f.data, "backups", "*")); len(left) != 0 {
		t.Errorf("partial backup left behind: %v", left)
	}
	now = now.Add(time.Minute) // the next pass of the update loop
	f.m.maybeAuto(ctx)
	if n := starts(); n != 1 {
		t.Fatalf("%d automatic attempts within a minute, want 1", n)
	}
	now = now.Add(autoRetryAfter)
	f.m.maybeAuto(ctx)
	if n := starts(); n != 2 {
		t.Fatalf("%d attempts after the pause, want 2", n)
	}
	waitState(t, f.m, StepFailed)
}
