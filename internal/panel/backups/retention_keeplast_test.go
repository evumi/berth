package backups

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/evumi/berth/internal/panel/store"
)

// An object can be complete while its record says failed (the panel restarted, or lost the
// agent's answer). It cannot be restored, so it must not take one of the keep_last places, and
// failed artifacts must be removed even inside the keep_last window rather than leaking in S3.
// Running backups are neither removed nor counted against keep_last.
func TestKeepLastCountsOnlyRestorableBackups(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	e.target(t)
	e.live(t)
	prefix := "berth/" + e.org + "/" + e.db.ID + "/" + e.prod.ID + "/"
	var objs []Object
	add := func(id, typ string, status store.BackupStatus, days int) string {
		at := e.now.Add(-time.Duration(days) * 24 * time.Hour)
		key := prefix + at.Format(time.RFC3339) + ".sql.gz"
		obj := key
		if typ == store.BackupTypeVolume {
			key = prefix + "volumes/" + id + "/"
			obj = key + "data.tar.gz"
		}
		objs = append(objs, Object{Key: obj, LastModified: at})
		if err := e.ms.Org(e.org).CreateBackup(ctx, &store.Backup{ID: id, ServiceID: e.db.ID, EnvironmentID: e.prod.ID,
			BackupType: typ, Status: status, ObjectKey: key, At: at}); err != nil {
			t.Fatal(err)
		}
		return obj
	}
	var removed []string
	for i, typ := range []string{store.BackupTypeLogical, store.BackupTypeVolume} {
		p := []string{"bak_l", "bak_v"}[i]
		add(p+"0", typ, store.BackupRunning, 0)
		add(p+"1", typ, store.BackupSucceeded, 1)
		removed = append(removed, add(p+"2", typ, store.BackupFailed, 2))
		add(p+"3", typ, store.BackupSucceeded, 3)
		removed = append(removed, add(p+"4", typ, store.BackupSucceeded, 4), add(p+"5", typ, store.BackupFailed, 5))
	}
	if _, err := SaveSchedule(ctx, e.ms.Org(e.org), e.db.ID, Schedule{Enabled: true, Frequency: FreqDaily, Hour: 3, Retention: Retention{KeepLast: 2}}); err != nil {
		t.Fatal(err)
	}
	e.s3.objs = objs
	if err := e.m.retain(ctx, e.org, e.db.ID, e.prod, mustTarget(t, e), ""); err != nil {
		t.Fatal(err)
	}
	got, want := slices.Sorted(slices.Values(e.s3.removed)), slices.Sorted(slices.Values(removed))
	if !slices.Equal(got, want) {
		t.Fatalf("removed %v\nwant %v", got, want)
	}
}
