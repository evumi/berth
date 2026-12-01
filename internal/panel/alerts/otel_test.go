package alerts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/store"
)

type fakeOTelSource struct {
	red     map[string]OTelREDObservation
	dropped map[string]map[string]uint64 // serviceID:envID -> nodeID -> cumulative drops
}

func (f *fakeOTelSource) QueryRED(_ context.Context, _, serviceID, envID string, _ time.Duration) (OTelREDObservation, bool) {
	v, ok := f.red[serviceID+":"+envID]
	return v, ok
}

func (f *fakeOTelSource) QueryDropped(_ context.Context, _, serviceID, envID string) (map[string]uint64, bool) {
	v, ok := f.dropped[serviceID+":"+envID]
	if !ok {
		return nil, false
	}
	return maps.Clone(v), true
}

func makeScriptVersion(id, projectID, kind, name, source string) *core.ScriptVersion {
	sum := sha256.Sum256([]byte(source))
	return &core.ScriptVersion{
		ID:        id,
		ProjectID: projectID,
		Kind:      kind,
		Name:      name,
		Source:    source,
		SHA256:    hex.EncodeToString(sum[:]),
	}
}

func TestOTelAlertRulesAndHookEnrichment(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)

	src := &fakeOTelSource{
		red:     map[string]OTelREDObservation{},
		dropped: map[string]map[string]uint64{},
	}
	const alertSrc = "export default (i) => ({ title: 'Custom OTel Title' })"
	must(t, w.ms.Org(w.org).CreateScriptVersion(ctx, makeScriptVersion("jsv_alert_1", w.project, "otel_alert", "alert-hook", alertSrc)))

	var hookReply string
	var hookErr error
	var gotSource string
	w.m = New(Config{
		Store:  w.ms,
		Notify: w.sink.Notify,
		Now:    w.clk.Now,
		OTel:   src,
		Moe: func(_ context.Context, kind, source string, _ json.RawMessage) (json.RawMessage, error) {
			if kind != "otel_alert" {
				return nil, errors.New("bad kind")
			}
			gotSource = source
			if hookErr != nil {
				return nil, hookErr
			}
			return json.RawMessage(hookReply), nil
		},
	})
	must(t, w.m.ensure(ctx, w.org))
	w.setRule(KindOTelErrorRate, func(r *store.AlertRule) { r.Enabled = true; r.Threshold = 5; r.MinRequests = 20 })
	w.setRule(KindOTelP95Latency, func(r *store.AlertRule) { r.Enabled = true; r.Threshold = 500; r.MinRequests = 20 })
	w.setRule(KindOTelDropped, func(r *store.AlertRule) { r.Enabled = true; r.Threshold = 10 })

	// Configure service with otel_alert ScriptVersion ID.
	svc, err := w.ms.Org(w.org).Service(ctx, w.service)
	must(t, err)
	svc.OTel = &core.ServiceOTel{Mode: core.OTelModeOn, AlertScript: "jsv_alert_1"}
	must(t, w.ms.Org(w.org).UpdateService(ctx, svc))

	key := w.service + ":" + w.prod
	// Initial eval establishes baseline for nod_1 (pre-existing 100 drops must NOT trigger a startup storm).
	src.dropped[key] = map[string]uint64{"nod_1": 100}
	if got := w.eval(); len(got) != 0 {
		t.Fatalf("startup baseline eval fired unexpectedly: %+v", got)
	}

	// 1. Trigger error rate + P95 latency + dropped (+25 delta), with hook enrichment.
	hookReply = `{"title":"Custom OTel Title","message":"Enriched body for checkout","tags":{"team":"checkout"}}`
	src.red[key] = OTelREDObservation{
		Requests: 100, Errors: 15, ErrorRate: 15.0, P95MS: 850,
		TopOperation: "POST /pay", SampleTraceID: "0123456789abcdef0123456789abcdef",
		SampleErrorType: "PaymentError", SampleErrorMessage: "gateway 502",
	}
	src.dropped[key] = map[string]uint64{"nod_1": 125}

	got := w.eval()
	expect(t, got, "service.otel_error_rate/firing", "service.otel_p95_latency/firing", "service.otel_dropped/firing")
	if gotSource != alertSrc {
		t.Fatalf("Moe received source %q, want resolved ScriptVersion.Source %q", gotSource, alertSrc)
	}
	title, text := notify.Render("en", got[0])
	if title != "Custom OTel Title" || !strings.Contains(text, "Enriched body for checkout") || !strings.Contains(text, "team=checkout") {
		t.Fatalf("enriched render = %q / %q", title, text)
	}

	// 2. Hook failure falls back cleanly to built-in EN/ZH templates on resolve.
	hookErr = errors.New("vm timeout")
	src.red[key] = OTelREDObservation{Requests: 100, Errors: 1, ErrorRate: 1.0, P95MS: 120}
	w.clk.Add(10 * time.Minute) // slides dropped delta past 5m window & startup grace window
	got = w.eval()
	expect(t, got, "service.otel_error_rate/resolved", "service.otel_p95_latency/resolved", "service.otel_dropped/resolved")
	for _, ev := range got {
		for _, lang := range []string{"en", "zh"} {
			ti, tx := notify.Render(lang, ev)
			if ti == "" || tx == "" || ti == ev.Kind {
				t.Fatalf("fallback render %s/%s = %q / %q", ev.Kind, lang, ti, tx)
			}
		}
	}

	// 3. Hook suppression skips sending notification while still tracking incident.
	hookErr = nil
	hookReply = `{"suppress":true}`
	src.red[key] = OTelREDObservation{Requests: 100, Errors: 20, ErrorRate: 20.0, P95MS: 100}
	got = w.eval()
	if len(got) != 0 {
		t.Fatalf("suppressed alert still notified: %+v", got)
	}
}

func TestOTelAlertScriptVersionValidation(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)

	// Create a second project in the same org to test cross-project rejection.
	_, err := w.ms.Org(w.org).CreateProject(ctx, &core.Project{ID: "prj_other", Name: "other", Slug: "other"})
	must(t, err)

	must(t, w.ms.Org(w.org).CreateScriptVersion(ctx, makeScriptVersion("jsv_wrong_kind", w.project, "otel_sampling", "wrong-kind", "export default () => ({})")))
	must(t, w.ms.Org(w.org).CreateScriptVersion(ctx, makeScriptVersion("jsv_wrong_proj", "prj_other", "otel_alert", "wrong-proj", "export default () => ({})")))

	src := &fakeOTelSource{red: map[string]OTelREDObservation{}, dropped: map[string]map[string]uint64{}}
	moeCalls := 0
	w.m = New(Config{
		Store:  w.ms,
		Notify: w.sink.Notify,
		Now:    w.clk.Now,
		OTel:   src,
		Moe: func(_ context.Context, _, _ string, _ json.RawMessage) (json.RawMessage, error) {
			moeCalls++
			return json.RawMessage(`{"title":"Should Not Run"}`), nil
		},
	})
	must(t, w.m.ensure(ctx, w.org))
	w.setRule(KindOTelErrorRate, func(r *store.AlertRule) { r.Enabled = true; r.Threshold = 5; r.MinRequests = 10 })

	key := w.service + ":" + w.prod
	for _, tc := range []struct {
		name     string
		scriptID string
	}{
		{"wrong kind", "jsv_wrong_kind"},
		{"wrong project", "jsv_wrong_proj"},
		{"raw js instead of id", "export default () => ({ title: 'hack' })"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, err := w.ms.Org(w.org).Service(ctx, w.service)
			must(t, err)
			svc.OTel = &core.ServiceOTel{Mode: core.OTelModeOn, AlertScript: tc.scriptID}
			must(t, w.ms.Org(w.org).UpdateService(ctx, svc))

			// Trigger firing, then resolve to reset incident for next subtest.
			src.red[key] = OTelREDObservation{Requests: 100, Errors: 50, ErrorRate: 50}
			got := w.eval()
			expect(t, got, "service.otel_error_rate/firing")
			if got[0].CustomTitle != "" {
				t.Fatalf("unexpected custom title %q for %s", got[0].CustomTitle, tc.name)
			}
			src.red[key] = OTelREDObservation{Requests: 100, Errors: 0, ErrorRate: 0}
			expect(t, w.eval(), "service.otel_error_rate/resolved")
		})
	}
	if moeCalls != 0 {
		t.Fatalf("Moe executed %d times for invalid script versions, want 0", moeCalls)
	}
}

func TestOTelDroppedMultiNodeResetAndStartupGrace(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)

	src := &fakeOTelSource{
		red:     map[string]OTelREDObservation{},
		dropped: map[string]map[string]uint64{},
	}
	w.m = New(Config{
		Store:  w.ms,
		Notify: w.sink.Notify,
		Now:    w.clk.Now,
		OTel:   src,
	})
	must(t, w.m.ensure(ctx, w.org))
	w.setRule(KindOTelDropped, func(r *store.AlertRule) { r.Enabled = true; r.Threshold = 10; r.WindowSeconds = 300 })

	key := w.service + ":" + w.prod

	// Seed a pre-existing open incident (simulating a panel restart while firing).
	r := w.rule(KindOTelDropped)
	must(t, w.ms.Org(w.org).PutAlertIncident(ctx, &store.AlertIncident{
		RuleID: r.ID, Kind: KindOTelDropped, TargetKey: "svc:" + w.service + ":" + w.prod,
		TargetName: "shop / web (production)", ProjectID: w.project, ServiceID: w.service, EnvironmentID: w.prod,
		State: store.IncidentFiring, StartedAt: w.clk.Now().Add(-2 * time.Minute), NotifiedAt: w.clk.Now().Add(-2 * time.Minute),
		Value: 20, Threshold: 10,
	}))

	// 1. First sight of pre-existing node counters establishes baseline with delta=0;
	// startup grace (< 300s) keeps the pre-existing incident open (unknown=true, neither fire nor resolve).
	src.dropped[key] = map[string]uint64{"nod_1": 100, "nod_2": 200}
	if got := w.eval(); len(got) != 0 {
		t.Fatalf("during startup grace got %+v, want none", got)
	}
	w.clk.Add(2 * time.Minute)
	// Single-node counter reset on nod_1 (100 -> 0) while nod_2 stays 200 MUST yield delta=0, NOT 200!
	src.dropped[key] = map[string]uint64{"nod_1": 0, "nod_2": 200}
	if got := w.eval(); len(got) != 0 {
		t.Fatalf("single-node reset to 0 during grace got %+v, want none", got)
	}

	// 2. After the 5m startup grace elapses with 0 drops, the pre-existing incident resolves.
	w.clk.Add(4 * time.Minute)
	expect(t, w.eval(), "service.otel_dropped/resolved")

	// 3. Single-node counter reset with post-restart drops (nod_1: 0->5, nod_2: 200->6 reset)
	// sums only each node's true delta (5 + 6 = 11 >= 10) without disturbing other nodes.
	w.clk.Add(30 * time.Second)
	src.dropped[key] = map[string]uint64{"nod_1": 5, "nod_2": 6}
	got := w.eval()
	expect(t, got, "service.otel_dropped/firing")
	if got[0].Value != 11 {
		t.Fatalf("dropped delta Value = %v, want 11 (5 + 6)", got[0].Value)
	}
}
