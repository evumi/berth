package backups

import (
	"testing"
	"time"

	"github.com/evumi/berth/internal/panel/store"
)

// A scheduled backup that failed is tried again, a few times and not at once; a later slot
// starts over.
func TestScheduledDue(t *testing.T) {
	slot := time.Date(2027, 1, 2, 3, 0, 0, 0, time.UTC)
	now := slot.Add(time.Hour)
	b := func(trigger string, st store.BackupStatus, started, finished time.Duration) store.Backup {
		return store.Backup{Trigger: trigger, Status: st, At: slot.Add(started), FinishedAt: slot.Add(finished)}
	}
	old := b("scheduled", store.BackupFailed, time.Minute, 2*time.Minute)
	for name, tc := range map[string]struct {
		recent []store.Backup
		want   bool
	}{
		"none yet":                {nil, true},
		"succeeded":               {[]store.Backup{b("scheduled", store.BackupSucceeded, 0, time.Minute)}, false},
		"running":                 {[]store.Backup{{Trigger: "scheduled", Status: store.BackupRunning, At: slot}}, false},
		"failed a while ago":      {[]store.Backup{old}, true},
		"failed just now":         {[]store.Backup{b("scheduled", store.BackupFailed, 50*time.Minute, 55*time.Minute)}, false},
		"second try succeeded":    {[]store.Backup{b("scheduled", store.BackupSucceeded, 20*time.Minute, 21*time.Minute), old}, false},
		"second try runs":         {[]store.Backup{{Trigger: "scheduled", Status: store.BackupRunning, At: slot.Add(20 * time.Minute)}, old}, false},
		"all tries failed":        {[]store.Backup{old, old, old}, false},
		"a manual one failed":     {[]store.Backup{b("manual", store.BackupFailed, 50*time.Minute, 55*time.Minute)}, true},
		"the previous slot's ran": {[]store.Backup{b("scheduled", store.BackupSucceeded, -24*time.Hour, -23*time.Hour)}, true},
	} {
		if got := scheduledDue(tc.recent, slot, now); got != tc.want {
			t.Errorf("%s: due = %v, want %v", name, got, tc.want)
		}
	}
}
