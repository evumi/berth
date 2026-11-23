package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func addPitrCrossTenantCases(t *testing.T, db *DB, a, b *graph, cases map[string]func(t *testing.T)) {
	ctx := context.Background()
	sa, sb := db.Org(a.org.ID), db.Org(b.org.ID)
	at := time.Now().UTC().Truncate(time.Second)
	must(t, sa.PutPitrConfig(ctx, &store.PitrConfig{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, Enabled: true, WindowDays: 7, Status: store.PitrStarting}))
	base := &store.PitrBase{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, Trigger: "enable", StartedAt: at, ObjectKey: "k/base.tar.gz"}
	must(t, sa.CreatePitrBase(ctx, base))
	gap := &store.PitrGap{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, Timeline: 1, FromLSN: "0/1000000", ToLSN: "0/3000000", From: at, To: at.Add(time.Minute), Reason: "slot_lost"}
	added, err := sa.AddPitrGap(ctx, gap)
	must(t, err)
	if !added {
		t.Fatal("first gap not added")
	}
	rs := &store.PitrRestore{SourceServiceID: a.service.ID, SourceEnvironmentID: a.prod.ID, TargetTime: at, Status: store.PitrRestorePreparing}
	must(t, sa.CreatePitrRestore(ctx, rs))
	isNotFound := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	}
	cfgIntact := func(t *testing.T) {
		t.Helper()
		c, err := sa.PitrConfigOf(ctx, a.service.ID, a.prod.ID)
		must(t, err)
		if !c.Enabled || c.Status != store.PitrStarting || c.OrgID != a.org.ID || c.WindowDays != 7 {
			t.Fatalf("A's pitr config changed: %+v", c)
		}
	}
	cases["PitrConfigOf"] = func(t *testing.T) {
		_, err := sb.PitrConfigOf(ctx, a.service.ID, a.prod.ID)
		isNotFound(t, err)
	}
	cases["PutPitrConfig"] = func(t *testing.T) {
		// A's service, B's service with A's environment, and A's service with B's environment.
		isNotFound(t, sb.PutPitrConfig(ctx, &store.PitrConfig{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, WindowDays: 1, Status: store.PitrDisabled}))
		isNotFound(t, sb.PutPitrConfig(ctx, &store.PitrConfig{ServiceID: b.service.ID, EnvironmentID: a.prod.ID, WindowDays: 1, Status: store.PitrDisabled}))
		isNotFound(t, sa.PutPitrConfig(ctx, &store.PitrConfig{ServiceID: a.service.ID, EnvironmentID: b.prod.ID, WindowDays: 1, Status: store.PitrDisabled}))
		cfgIntact(t)
	}
	// Both match on org_id, so another org's ids write nothing; they answer "not applied"
	// rather than an error because a switched-off row answers the same way.
	cases["PutPitrStatus"] = func(t *testing.T) {
		ok, err := sb.PutPitrStatus(ctx, &store.PitrConfig{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, Status: store.PitrFailed, LagBytes: 9})
		must(t, err)
		if ok {
			t.Fatal("B wrote A's status")
		}
		cfgIntact(t)
	}
	cases["FinishPitrStop"] = func(t *testing.T) {
		must(t, sb.FinishPitrStop(ctx, a.service.ID, a.prod.ID))
		cfgIntact(t)
	}
	cases["CreatePitrBase"] = func(t *testing.T) {
		isNotFound(t, sb.CreatePitrBase(ctx, &store.PitrBase{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, Trigger: "manual"}))
		isNotFound(t, sb.CreatePitrBase(ctx, &store.PitrBase{ServiceID: b.service.ID, EnvironmentID: a.prod.ID, Trigger: "manual"}))
		l, err := sa.PitrBases(ctx, a.service.ID, a.prod.ID, 10)
		must(t, err)
		if len(l) != 1 {
			t.Fatalf("A lists %d bases after B's attempts", len(l))
		}
	}
	cases["UpdatePitrBase"] = func(t *testing.T) {
		evil := *base
		evil.Status, evil.Error = store.PitrBaseFailed, "evil"
		isNotFound(t, sb.UpdatePitrBase(ctx, &evil))
		l, err := sa.PitrBases(ctx, a.service.ID, a.prod.ID, 10)
		must(t, err)
		if len(l) != 1 || l[0].Status != store.PitrBaseRunning || l[0].Error != "" {
			t.Fatalf("A's base changed: %+v", l)
		}
	}
	cases["PitrBases"] = func(t *testing.T) {
		l, err := sb.PitrBases(ctx, a.service.ID, a.prod.ID, 10)
		must(t, err)
		if len(l) != 0 {
			t.Fatal("B lists A's bases")
		}
	}
	cases["AddPitrGap"] = func(t *testing.T) {
		evil := *gap
		evil.ID = ""
		evil.FromLSN = "0/9000000"
		_, err := sb.AddPitrGap(ctx, &evil)
		isNotFound(t, err)
		l, err := sa.PitrGaps(ctx, a.service.ID, a.prod.ID)
		must(t, err)
		if len(l) != 1 {
			t.Fatalf("A lists %d gaps", len(l))
		}
		// The same timeline and start LSN is recorded once.
		again := *gap
		again.ID = ""
		added, err := sa.AddPitrGap(ctx, &again)
		must(t, err)
		if added {
			t.Fatal("duplicate gap added")
		}
	}
	cases["PitrGaps"] = func(t *testing.T) {
		l, err := sb.PitrGaps(ctx, a.service.ID, a.prod.ID)
		must(t, err)
		if len(l) != 0 {
			t.Fatal("B lists A's gaps")
		}
	}
	cases["CreatePitrRestore"] = func(t *testing.T) {
		isNotFound(t, sb.CreatePitrRestore(ctx, &store.PitrRestore{SourceServiceID: a.service.ID, SourceEnvironmentID: a.prod.ID, TargetTime: at}))
		isNotFound(t, sb.CreatePitrRestore(ctx, &store.PitrRestore{SourceServiceID: b.service.ID, SourceEnvironmentID: a.prod.ID, TargetTime: at}))
	}
	cases["UpdatePitrRestore"] = func(t *testing.T) {
		evil := *rs
		evil.Status, evil.Error = store.PitrRestoreFailed, "evil"
		isNotFound(t, sb.UpdatePitrRestore(ctx, &evil))
		got, err := sa.PitrRestore(ctx, rs.ID)
		must(t, err)
		if got.Status != store.PitrRestorePreparing || got.Error != "" {
			t.Fatalf("A's restore changed: %+v", got)
		}
	}
	cases["PitrRestore"] = func(t *testing.T) {
		_, err := sb.PitrRestore(ctx, rs.ID)
		isNotFound(t, err)
	}
	cases["PitrRestores"] = func(t *testing.T) {
		l, err := sb.PitrRestores(ctx, a.service.ID, 10)
		must(t, err)
		if len(l) != 0 {
			t.Fatal("B lists A's restores")
		}
	}
}

func TestPitrStatusWritesOnlyWhileEnabled(t *testing.T) {
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 111)
	ctx := context.Background()
	s := db.Org(a.org.ID)
	must(t, s.PutPitrConfig(ctx, &store.PitrConfig{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, Enabled: true, WindowDays: 7, Status: store.PitrStarting}))
	// A status write from an older read leaves the window (and the switch) alone.
	must(t, s.PutPitrConfig(ctx, &store.PitrConfig{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, Enabled: true, WindowDays: 3, Status: store.PitrStarting}))
	ok, err := s.PutPitrStatus(ctx, &store.PitrConfig{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, WindowDays: 7, Enabled: true, Status: store.PitrStreaming, LagBytes: 5, ArchivedLSN: "0/1"})
	must(t, err)
	got, _ := s.PitrConfigOf(ctx, a.service.ID, a.prod.ID)
	if !ok || got.Status != store.PitrStreaming || got.LagBytes != 5 || got.WindowDays != 3 || !got.Enabled {
		t.Fatalf("ok=%v config = %+v", ok, got)
	}
	// Switched off: a late status write is dropped, and the pending stop is listed until finished.
	got.Enabled, got.Status = false, store.PitrStopping
	must(t, s.PutPitrConfig(ctx, got))
	if ok, err = s.PutPitrStatus(ctx, &store.PitrConfig{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, Status: store.PitrStreaming}); err != nil || ok {
		t.Fatalf("status written to a disabled config: %v %v", ok, err)
	}
	if all, _ := db.System().PitrConfigs(ctx); len(all) != 1 {
		t.Fatalf("pending stop not listed: %d", len(all))
	}
	must(t, s.FinishPitrStop(ctx, a.service.ID, a.prod.ID))
	got, _ = s.PitrConfigOf(ctx, a.service.ID, a.prod.ID)
	if got.Status != store.PitrDisabled || got.Enabled {
		t.Fatalf("config = %+v", got)
	}
	if all, _ := db.System().PitrConfigs(ctx); len(all) != 0 {
		t.Fatal("a finished stop is listed")
	}
}

func TestPitrStoreRoundTrip(t *testing.T) {
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 111)
	ctx := context.Background()
	s := db.Org(a.org.ID)
	at := time.Now().UTC().Truncate(time.Second)
	cfg := &store.PitrConfig{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, Enabled: true, WindowDays: 3, Status: store.PitrStreaming,
		ArchivedLSN: "0/5000000", Timeline: 2, LagBytes: 42, RecoverableUntil: at, EnabledAt: at}
	must(t, s.PutPitrConfig(ctx, cfg))
	cfg.Status, cfg.LagBytes = store.PitrRetrying, 7
	must(t, s.PutPitrConfig(ctx, cfg))
	got, err := s.PitrConfigOf(ctx, a.service.ID, a.prod.ID)
	must(t, err)
	if got.Status != store.PitrRetrying || got.LagBytes != 7 || got.Timeline != 2 || !got.RecoverableUntil.Equal(at) || got.WindowDays != 3 {
		t.Fatalf("config = %+v", got)
	}
	all, err := db.System().PitrConfigs(ctx)
	must(t, err)
	if len(all) != 1 {
		t.Fatalf("PitrConfigs = %d", len(all))
	}
	cfg.Enabled = false
	must(t, s.PutPitrConfig(ctx, cfg))
	if all, _ = db.System().PitrConfigs(ctx); len(all) != 0 {
		t.Fatal("a disabled config is listed")
	}
	rs := &store.PitrRestore{SourceServiceID: a.service.ID, SourceEnvironmentID: a.prod.ID, TargetTime: at}
	must(t, s.CreatePitrRestore(ctx, rs))
	if run, _ := db.System().PitrRestoresRunning(ctx); len(run) != 1 {
		t.Fatalf("running restores = %d", len(run))
	}
	rs.Status, rs.FinishedAt = store.PitrRestoreSucceeded, at
	must(t, s.UpdatePitrRestore(ctx, rs))
	if run, _ := db.System().PitrRestoresRunning(ctx); len(run) != 0 {
		t.Fatalf("running restores after success = %d", len(run))
	}
}
