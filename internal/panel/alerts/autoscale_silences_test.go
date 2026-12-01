package alerts

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/store"
)

func TestAutoscaleBlockedAndAtMaxAlerts(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	os := w.ms.Org(w.org)

	// Enable autoscale on service.
	svc, err := os.Service(ctx, w.service)
	must(t, err)
	svc.Autoscale = &core.Autoscale{Min: 1, Max: 4, CPUPercent: 70}
	must(t, os.UpdateService(ctx, svc))

	atMaxMap := map[string]AutoscaleAtMaxState{}
	w.m = New(Config{
		Store:  w.ms,
		Notify: w.sink.Notify,
		Now:    w.clk.Now,
		Log:    slog.New(slog.DiscardHandler),
		AutoscaleAtMax: func() map[string]AutoscaleAtMaxState {
			return atMaxMap
		},
	})
	must(t, w.m.ensure(ctx, w.org))

	// 1. Blocked scale event triggers KindAutoscaleBlocked.
	must(t, os.AddScaleEvent(ctx, &core.ScaleEvent{
		ID:            "sev_blocked1",
		ServiceID:     w.service,
		EnvironmentID: w.prod,
		From:          2,
		To:            4,
		Actor:         core.ScaleActorAutoscale,
		Reason:        "org quota exceeded",
		Blocked:       true,
		At:            w.clk.Now().Add(-1 * time.Minute),
	}))
	evs := w.eval()
	var blockedFired bool
	for _, ev := range evs {
		if ev.Kind == notify.AutoscaleBlocked && ev.State == notify.StateFiring {
			blockedFired = true
		}
	}
	if !blockedFired {
		t.Fatalf("expected autoscale_blocked firing event, got %+v", evs)
	}

	// Subsequent unblocked scale resolves KindAutoscaleBlocked.
	w.clk.Add(1 * time.Minute)
	must(t, os.AddScaleEvent(ctx, &core.ScaleEvent{
		ID:            "sev_ok1",
		ServiceID:     w.service,
		EnvironmentID: w.prod,
		From:          2,
		To:            3,
		Actor:         core.ScaleActorAutoscale,
		Reason:        "cpu 85%",
		Blocked:       false,
		At:            w.clk.Now(),
	}))
	evs = w.eval()
	var blockedResolved bool
	for _, ev := range evs {
		if ev.Kind == notify.AutoscaleBlocked && ev.State == notify.StateResolved {
			blockedResolved = true
		}
	}
	if !blockedResolved {
		t.Fatalf("expected autoscale_blocked resolved event, got %+v", evs)
	}

	// 2. Sustained at-max (15m default window) triggers KindAutoscaleAtMax.
	key := w.service + "|" + w.prod
	atMaxMap[key] = AutoscaleAtMaxState{
		Since:  w.clk.Now().Add(-5 * time.Minute), // only 5m so far -> should NOT fire yet
		Max:    4,
		Demand: 7,
	}
	evs = w.eval()
	for _, ev := range evs {
		if ev.Kind == notify.AutoscaleAtMax {
			t.Fatalf("autoscale_at_max fired prematurely at 5m: %+v", ev)
		}
	}

	// Advance clock by 12m (total 17m >= 15m default window) -> fires.
	w.clk.Add(12 * time.Minute)
	evs = w.eval()
	var atMaxFired bool
	for _, ev := range evs {
		if ev.Kind == notify.AutoscaleAtMax && ev.State == notify.StateFiring {
			atMaxFired = true
		}
	}
	if !atMaxFired {
		t.Fatalf("expected autoscale_at_max firing event after 15m, got %+v", evs)
	}

	// Clear at-max -> resolves.
	delete(atMaxMap, key)
	w.clk.Add(1 * time.Minute)
	evs = w.eval()
	var atMaxResolved bool
	for _, ev := range evs {
		if ev.Kind == notify.AutoscaleAtMax && ev.State == notify.StateResolved {
			atMaxResolved = true
		}
	}
	if !atMaxResolved {
		t.Fatalf("expected autoscale_at_max resolved event, got %+v", evs)
	}
}

func TestAlertSilenceSuppressesNotificationButRecordsIncident(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)

	// Create an active silence scoped to w.project for KindOOM.
	starts := w.clk.Now().Add(-5 * time.Minute)
	ends := w.clk.Now().Add(30 * time.Minute)
	sil, err := w.m.CreateSilence(ctx, w.org, SilenceInput{
		ProjectID: w.project,
		Kind:      KindOOM,
		Reason:    "planned load test",
		StartsAt:  &starts,
		EndsAt:    &ends,
	}, "usr_qa")
	must(t, err)
	if !sil.Active {
		t.Fatalf("expected created silence to be active: %+v", sil)
	}

	// Trigger OOM on w.inst (inside w.project).
	w.m.ContainerEvent("nod_1", &agentpb.ContainerEvent{InstanceId: w.inst.ID, ContainerId: "c1", Action: "oom"})
	evs := w.eval()
	if len(evs) != 0 {
		t.Fatalf("expected outbound notifications to be suppressed while silenced, got %+v", evs)
	}

	// Incident must STILL be recorded and flagged Silenced=true!
	incs, err := w.m.Incidents(ctx, w.org, store.IncidentFiring, 10, time.Time{}, "")
	must(t, err)
	if len(incs) != 1 || incs[0].Kind != KindOOM || !incs[0].Silenced {
		t.Fatalf("expected 1 firing OOM incident with Silenced=true, got %+v", incs)
	}

	// Delete the silence and trigger a new crash_loop -> notification goes out normally!
	_, err = w.m.DeleteSilence(ctx, w.org, sil.ID)
	must(t, err)
	w.die(4, w.inst.ID)
	evs = w.eval()
	var crashFired bool
	for _, ev := range evs {
		if ev.Kind == notify.ContainerCrashLoop {
			crashFired = true
		}
	}
	if !crashFired {
		t.Fatalf("expected unsilenced crash_loop alert to notify, got %+v", evs)
	}
}

func TestSilenceDerivesProjectIDAndNotificationLifecycle(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)

	// P0-5: Creating a silence with only ServiceID derives and persists ProjectID.
	ends := w.clk.Now().Add(20 * time.Minute)
	silSvc, err := w.m.CreateSilence(ctx, w.org, SilenceInput{
		ServiceID: w.service,
		Kind:      KindOOM,
		Reason:    "service-only silence",
		EndsAt:    &ends,
	}, "usr_qa")
	must(t, err)
	if silSvc.ProjectID != w.project {
		t.Fatalf("derived ProjectID = %q, want %q", silSvc.ProjectID, w.project)
	}
	stored, err := w.ms.Org(w.org).AlertSilence(ctx, silSvc.ID)
	must(t, err)
	if stored.ProjectID != w.project {
		t.Fatalf("stored ProjectID = %q, want %q", stored.ProjectID, w.project)
	}
	_, err = w.m.DeleteSilence(ctx, w.org, silSvc.ID)
	must(t, err)

	// P1-6: "at the maximum ..." blocked scale event must NOT fire KindAutoscaleBlocked.
	os := w.ms.Org(w.org)
	svc, err := os.Service(ctx, w.service)
	must(t, err)
	svc.Autoscale = &core.Autoscale{Min: 1, Max: 4, CPUPercent: 70}
	must(t, os.UpdateService(ctx, svc))
	must(t, os.AddScaleEvent(ctx, &core.ScaleEvent{
		ID:            "sev_atmax_only",
		ServiceID:     w.service,
		EnvironmentID: w.prod,
		From:          4,
		To:            4,
		Actor:         core.ScaleActorAutoscale,
		Reason:        "at the maximum of 4 replicas (demand 6)",
		Blocked:       true,
		At:            w.clk.Now(),
	}))
	for _, ev := range w.eval() {
		if ev.Kind == notify.AutoscaleBlocked {
			t.Fatalf("at-max scale event must not trigger autoscale_blocked: %+v", ev)
		}
	}

	// P1-7a: Unsilenced firing -> silence added -> resolves during silence -> MUST still send resolved!
	w.die(4, w.inst.ID)
	evs := w.eval()
	var firedCrash bool
	for _, ev := range evs {
		if ev.Kind == notify.ContainerCrashLoop && ev.State == notify.StateFiring {
			firedCrash = true
		}
	}
	if !firedCrash {
		t.Fatalf("expected crash_loop firing notification, got %+v", evs)
	}
	ends2 := w.clk.Now().Add(30 * time.Minute)
	silDuring, err := w.m.CreateSilence(ctx, w.org, SilenceInput{
		ProjectID: w.project,
		Kind:      KindCrashLoop,
		Reason:    "mitigating",
		EndsAt:    &ends2,
	}, "usr_qa")
	must(t, err)
	// Advance past crash-loop window so it resolves while silenced.
	w.clk.Add(15 * time.Minute)
	evs = w.eval()
	var resolvedDuringSilence bool
	for _, ev := range evs {
		if ev.Kind == notify.ContainerCrashLoop && ev.State == notify.StateResolved {
			resolvedDuringSilence = true
		}
	}
	if !resolvedDuringSilence {
		t.Fatalf("expected resolved notification even during silence when firing was sent, got %+v", evs)
	}
	_, _ = w.m.DeleteSilence(ctx, w.org, silDuring.ID)

	// P1-7b: Silenced firing -> resolves while still silenced -> NO orphaned resolved notification!
	ends3 := w.clk.Now().Add(40 * time.Minute)
	silFull, err := w.m.CreateSilence(ctx, w.org, SilenceInput{
		ProjectID: w.project,
		Kind:      KindCrashLoop,
		Reason:    "full silence",
		EndsAt:    &ends3,
	}, "usr_qa")
	must(t, err)
	w.die(4, w.inst.ID)
	if evs := w.eval(); len(evs) != 0 {
		t.Fatalf("expected silenced firing to be suppressed, got %+v", evs)
	}
	w.clk.Add(15 * time.Minute) // still inside 40m silence, crash loop clears
	if evs := w.eval(); len(evs) != 0 {
		t.Fatalf("expected no orphaned resolved notification when firing was never sent, got %+v", evs)
	}
	_, _ = w.m.DeleteSilence(ctx, w.org, silFull.ID)

	// P1-7c: Silenced firing -> silence expires while still firing -> sends StateFiring!
	ends4 := w.clk.Now().Add(2 * time.Minute)
	_, err = w.m.CreateSilence(ctx, w.org, SilenceInput{
		ProjectID: w.project,
		Kind:      KindCrashLoop,
		Reason:    "short silence",
		EndsAt:    &ends4,
	}, "usr_qa")
	must(t, err)
	w.die(4, w.inst.ID)
	if evs := w.eval(); len(evs) != 0 {
		t.Fatalf("expected initial silenced firing suppressed, got %+v", evs)
	}
	w.clk.Add(3 * time.Minute) // silence expired while crash loop is still active (window 10m)
	evs = w.eval()
	var firedAfterSilence bool
	for _, ev := range evs {
		if ev.Kind == notify.ContainerCrashLoop && ev.State == notify.StateFiring {
			firedAfterSilence = true
		}
	}
	if !firedAfterSilence {
		t.Fatalf("expected firing notification once silence expired while incident still active, got %+v", evs)
	}
}
