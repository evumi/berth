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
	red       map[string]OTelREDObservation
	dropped   map[string]map[string]uint64 // serviceID:envID -> nodeID -> cumulative drops
	newErrors map[string][]OTelErrorIssueObservation
	issues    map[string]OTelErrorIssueObservation // issueID -> latest status/metadata
	spikes    map[string]OTelErrorSpikeObservation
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

func (f *fakeOTelSource) QueryNewErrors(_ context.Context, _, serviceID, envID string, _ time.Duration) ([]OTelErrorIssueObservation, bool) {
	if f.newErrors == nil {
		return nil, true
	}
	v, ok := f.newErrors[serviceID+":"+envID]
	if !ok {
		return nil, true
	}
	return append([]OTelErrorIssueObservation(nil), v...), true
}

func (f *fakeOTelSource) QueryErrorIssues(_ context.Context, _ string, issueIDs []string) (map[string]OTelErrorIssueObservation, bool) {
	out := make(map[string]OTelErrorIssueObservation, len(issueIDs))
	for _, id := range issueIDs {
		if v, ok := f.issues[id]; ok {
			out[id] = v
		}
	}
	return out, true
}

func (f *fakeOTelSource) QueryErrorSpike(_ context.Context, _, serviceID, envID string, _ time.Duration) (OTelErrorSpikeObservation, bool) {
	if f.spikes == nil {
		return OTelErrorSpikeObservation{}, true
	}
	v, ok := f.spikes[serviceID+":"+envID]
	if !ok {
		return OTelErrorSpikeObservation{}, true
	}
	return v, true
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

func TestOTelErrorNewRegressionAndSpikeAlerts(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)

	src := &fakeOTelSource{
		red:       map[string]OTelREDObservation{},
		dropped:   map[string]map[string]uint64{},
		newErrors: map[string][]OTelErrorIssueObservation{},
		issues:    map[string]OTelErrorIssueObservation{},
		spikes:    map[string]OTelErrorSpikeObservation{},
	}
	w.m = New(Config{
		Store:  w.ms,
		Notify: w.sink.Notify,
		Now:    w.clk.Now,
		OTel:   src,
	})
	must(t, w.m.ensure(ctx, w.org))
	w.setRule(KindErrorNew, func(r *store.AlertRule) { r.Enabled = true; r.WindowSeconds = 300 })
	w.setRule(KindErrorSpike, func(r *store.AlertRule) { r.Enabled = true; r.Threshold = 10; r.WindowSeconds = 300 })

	key := w.service + ":" + w.prod

	// 1. New open issue fires once and deduplicates on repeated evaluation within window.
	openIssue := OTelErrorIssueObservation{
		IssueID:          "err_issue_1",
		ErrorType:        "PaymentTimeoutError",
		Title:            "stripe charge timed out",
		Culprit:          "worker/payments.ts:chargeIntent",
		Status:           core.ErrorStatusOpen,
		TotalCount:       3,
		LastDeploymentID: "dep_1",
		LastCommitSHA:    "a1b2c3d4e5f6",
		SampleTraceID:    "4bf92f3577b34da6a3ce929d0e0e4736",
		FirstSeenAt:      w.clk.Now(),
	}
	src.newErrors[key] = []OTelErrorIssueObservation{openIssue}
	src.issues["err_issue_1"] = openIssue
	got := w.eval()
	expect(t, got, "service.error_new/firing")
	if got[0].ErrorIssueID != "err_issue_1" || got[0].ErrorType != "PaymentTimeoutError" || got[0].ErrorRegressed || got[0].ErrorCommitSHA != "a1b2c3d4e5f6" {
		t.Fatalf("unexpected error_new event: %+v", got[0])
	}
	for _, lang := range []string{"en", "zh"} {
		title, text := notify.Render(lang, got[0])
		if !strings.Contains(text, "PaymentTimeoutError") || !strings.Contains(text, "worker/payments.ts:chargeIntent") || !strings.Contains(text, "a1b2c3d") || title == got[0].Kind {
			t.Fatalf("error_new render %s = %q / %q", lang, title, text)
		}
	}

	// Second tick: same issue still open -> deduplicated (no notification).
	w.clk.Add(30 * time.Second)
	if dup := w.eval(); len(dup) != 0 {
		t.Fatalf("expected deduplication, got %+v", dup)
	}

	// Window expires (10m > 5m): QueryNewErrors no longer returns it, but issue is still open
	// in store -> incident MUST stay open (no false StateClosed / StateResolved).
	w.clk.Add(10 * time.Minute)
	src.newErrors[key] = nil
	if aged := w.eval(); len(aged) != 0 {
		t.Fatalf("open issue falsely closed after window expiry: %+v", aged)
	}

	// User marks issue resolved -> MUST emit StateResolved (not StateClosed / notifyGone).
	resolvedIssue := openIssue
	resolvedIssue.Status = core.ErrorStatusResolved
	src.issues["err_issue_1"] = resolvedIssue
	got = w.eval()
	expect(t, got, "service.error_new/resolved")
	if titleEn, textEn := notify.Render("en", got[0]); !strings.Contains(titleEn, "Resolved:") || !strings.Contains(textEn, "PaymentTimeoutError") {
		t.Fatalf("resolved error_new render en = %q / %q", titleEn, textEn)
	}

	// 2. Regression on a newer deployment dep_2 fires a regression alert!
	regAt := w.clk.Now()
	regIssue := OTelErrorIssueObservation{
		IssueID:          "err_issue_1",
		ErrorType:        "PaymentTimeoutError",
		Title:            "stripe charge timed out",
		Culprit:          "worker/payments.ts:chargeIntent",
		Status:           core.ErrorStatusRegressed,
		TotalCount:       7,
		LastDeploymentID: "dep_2",
		LastCommitSHA:    "fedcba987654",
		SampleTraceID:    "4bf92f3577b34da6a3ce929d0e0e4736",
		RegressedAt:      regAt,
	}
	src.newErrors[key] = []OTelErrorIssueObservation{regIssue}
	src.issues["err_issue_1"] = regIssue
	got = w.eval()
	expect(t, got, "service.error_new/firing")
	if !got[0].ErrorRegressed || got[0].ErrorCommitSHA != "fedcba987654" {
		t.Fatalf("expected regressed firing event, got %+v", got)
	}
	titleEn, textEn := notify.Render("en", got[0])
	if !strings.Contains(titleEn, "Error regressed") || !strings.Contains(textEn, "fedcba9") {
		t.Fatalf("regressed render en = %q / %q", titleEn, textEn)
	}
	titleZh, textZh := notify.Render("zh", got[0])
	if !strings.Contains(titleZh, "异常回归") || !strings.Contains(textZh, "fedcba9") {
		t.Fatalf("regressed render zh = %q / %q", titleZh, textZh)
	}

	// Subsequent deployment dep_3 while STILL regressed (same regressed_at) MUST NOT mutate
	// TargetKey or re-fire a duplicate regression alert!
	w.clk.Add(1 * time.Minute)
	regIssueDep3 := regIssue
	regIssueDep3.LastDeploymentID = "dep_3"
	regIssueDep3.LastCommitSHA = "112233445566"
	regIssueDep3.TotalCount = 12
	src.newErrors[key] = []OTelErrorIssueObservation{regIssueDep3}
	src.issues["err_issue_1"] = regIssueDep3
	if dupReg := w.eval(); len(dupReg) != 0 {
		t.Fatalf("subsequent deployment while still regressed re-fired duplicate alert: %+v", dupReg)
	}

	// Marking the regressed issue ignored resolves the alert cleanly with StateResolved.
	src.newErrors[key] = nil
	ignoredIssue := regIssueDep3
	ignoredIssue.Status = core.ErrorStatusIgnored
	src.issues["err_issue_1"] = ignoredIssue
	expect(t, w.eval(), "service.error_new/resolved")

	// 3. Error spike alert: below threshold (9) does not fire; >= threshold (14) fires; drop back (2) resolves.
	src.spikes[key] = OTelErrorSpikeObservation{Count: 9}
	if got = w.eval(); len(got) != 0 {
		t.Fatalf("below spike threshold fired: %+v", got)
	}
	src.spikes[key] = OTelErrorSpikeObservation{
		Count:        14,
		TopIssueID:   "err_issue_1",
		TopErrorType: "PaymentTimeoutError",
		TopTitle:     "stripe charge timed out",
		TopCulprit:   "worker/payments.ts:chargeIntent",
		TopCommitSHA: "fedcba987654",
	}
	got = w.eval()
	expect(t, got, "service.error_spike/firing")
	if got[0].Value != 14 || got[0].ErrorType != "PaymentTimeoutError" {
		t.Fatalf("unexpected spike event: %+v", got[0])
	}
	src.spikes[key] = OTelErrorSpikeObservation{Count: 2}
	got = w.eval()
	expect(t, got, "service.error_spike/resolved")
}
