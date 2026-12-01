package otelstore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
)

func TestComputeFingerprintMultiLanguageAndFrameworkStripping(t *testing.T) {
	// 1. Node/JS/TS: ignores node_modules & node:internal, strips line/col & build dir prefixes.
	jsStack1 := `TypeError: Cannot read properties of undefined (reading 'id')
    at node:internal/process/task_queues:95:5
    at Object.<anonymous> (/app/node_modules/express/lib/router/index.js:284:7)
    at chargeIntent (/app/src/worker/payments.ts:84:11)
    at processOrder (/tmp/build-abc123/src/worker/orders.ts:42:9)`
	jsStack2 := `TypeError: Cannot read properties of undefined (reading 'id')
    at chargeIntent (/workspace/src/worker/payments.ts:102:3)
    at processOrder (/tmp/build-xyz999/src/worker/orders.ts:55:17)`
	fpJS1 := ComputeFingerprint(FingerprintInput{ErrorType: "TypeError", Message: "Cannot read properties", Stacktrace: jsStack1})
	fpJS2 := ComputeFingerprint(FingerprintInput{ErrorType: "TypeError", Message: "Different msg", Stacktrace: jsStack2})
	if fpJS1.Fingerprint != fpJS2.Fingerprint {
		t.Fatalf("JS fingerprints diverged on refactor/build path:\n1: %+v\n2: %+v", fpJS1, fpJS2)
	}
	if fpJS1.Culprit != "src/worker/payments.ts:chargeIntent" {
		t.Fatalf("JS culprit = %q, want src/worker/payments.ts:chargeIntent", fpJS1.Culprit)
	}

	// 2. Go: ignores runtime & stdlib frames, strips pointer args & line numbers.
	goStack1 := `goroutine 42 [running]:
runtime/debug.Stack()
	/usr/local/go/src/runtime/debug/stack.go:24 +0x5e
github.com/acme/shop/internal/payments.(*Client).Charge(0xc000123456, 0x10)
	/workspace/internal/payments/charge.go:84 +0x1a4
github.com/acme/shop/internal/api.handleCheckout(0xc000abcdef)
	/workspace/internal/api/checkout.go:42 +0x88
net/http.HandlerFunc.ServeHTTP(0xc000111111)
	/usr/local/go/src/net/http/server.go:2166 +0x29`
	goStack2 := `goroutine 99 [running]:
github.com/acme/shop/internal/payments.(*Client).Charge(0xc000999999, 0x99)
	/app/internal/payments/charge.go:91 +0x200
github.com/acme/shop/internal/api.handleCheckout(0xc000222222)
	/app/internal/api/checkout.go:50 +0x12`
	fpGo1 := ComputeFingerprint(FingerprintInput{ErrorType: "pgconn.PgError", Message: "deadlock detected", Stacktrace: goStack1})
	fpGo2 := ComputeFingerprint(FingerprintInput{ErrorType: "pgconn.PgError", Message: "deadlock detected", Stacktrace: goStack2})
	if fpGo1.Fingerprint != fpGo2.Fingerprint {
		t.Fatalf("Go fingerprints diverged:\n1: %+v\n2: %+v", fpGo1, fpGo2)
	}
	if fpGo1.Culprit != "internal/payments/charge.go:payments.(*Client).Charge" {
		t.Fatalf("Go culprit = %q", fpGo1.Culprit)
	}

	// 3. Python: innermost (last) non-site-packages frame wins as culprit.
	pyStack := `Traceback (most recent call last):
  File "/app/src/orders.py", line 42, in create_order
    charge(user_id)
  File "/app/src/payments.py", line 84, in charge
    requests.post(url)
  File "/usr/lib/python3.11/site-packages/urllib3/connectionpool.py", line 703, in urlopen
    raise ReadTimeoutError()
ValueError: payment declined`
	fpPy := ComputeFingerprint(FingerprintInput{ErrorType: "ValueError", Message: "payment declined", Stacktrace: pyStack})
	if fpPy.Culprit != "src/payments.py:charge" {
		t.Fatalf("Python culprit = %q, want src/payments.py:charge", fpPy.Culprit)
	}
	if len(fpPy.Frames) != 2 || fpPy.Frames[1] != "src/orders.py:create_order" {
		t.Fatalf("Python frames = %+v", fpPy.Frames)
	}

	// 4. Java/Kotlin: ignores java.base / sun.reflect frames.
	javaStack := `java.lang.NullPointerException: missing order
	at sun.reflect.NativeMethodAccessorImpl.invoke0(Native Method)
	at java.base/java.lang.Thread.run(Thread.java:1583)
	at com.acme.shop.PaymentService.charge(PaymentService.java:84)
	at com.acme.shop.OrderController.checkout(OrderController.kt:42)`
	fpJava := ComputeFingerprint(FingerprintInput{ErrorType: "NullPointerException", Message: "missing order", Stacktrace: javaStack})
	if fpJava.Culprit != "PaymentService.java:com.acme.shop.PaymentService.charge" {
		t.Fatalf("Java culprit = %q", fpJava.Culprit)
	}

	// 5. Fallback message normalization (no stacktrace).
	msg1 := `failed order 'ORD-12345' for user 550e8400-e29b-41d4-a716-446655440000 at 2026-12-01T10:15:30Z from 192.168.1.42:8080 hash deadbeef1234 url https://api.test/pay?token=abc&retry=1 retries 3`
	msg2 := `failed order 'ORD-98765' for user 11111111-2222-3333-4444-555555555555 at 2026-12-02T22:00:00Z from 10.0.0.9:9090 hash 0xfeedface9999 url https://api.test/pay?token=xyz&retry=9 retries 99`
	fpM1 := ComputeFingerprint(FingerprintInput{ErrorType: "PaymentError", Message: msg1, Route: "POST /v1/pay"})
	fpM2 := ComputeFingerprint(FingerprintInput{ErrorType: "PaymentError", Message: msg2, Route: "POST /v1/pay"})
	if fpM1.Fingerprint != fpM2.Fingerprint {
		t.Fatalf("normalized messages diverged:\n1: %q\n2: %q", NormalizeErrorMessage(msg1), NormalizeErrorMessage(msg2))
	}
	if fpM1.Culprit != "POST /v1/pay" {
		t.Fatalf("fallback culprit = %q, want POST /v1/pay", fpM1.Culprit)
	}
}

func TestComputeFingerprintLinearTimeLargeInput(t *testing.T) {
	hugeStack := strings.Repeat("    at fn (/app/node_modules/pkg/a.js:1:1)\n", 10000) +
		"    at realFn (/app/src/real.ts:10:2)\n"
	hugeMsg := strings.Repeat("a1b2c3d4-e5f6-7890-abcd-ef1234567890 'id-12345' 127.0.0.1 ", 5000)

	start := time.Now()
	res := ComputeFingerprint(FingerprintInput{
		ErrorType:  "StressError",
		Message:    hugeMsg,
		Stacktrace: hugeStack,
		Route:      "GET /stress",
	})
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("ComputeFingerprint took %v on large input, expected O(n) fast execution", elapsed)
	}
	if len(res.Fingerprint) != 64 || len(res.Title) > maxErrorTitleChars {
		t.Fatalf("unexpected fingerprint result: %+v", res)
	}
}

func TestErrorTrackingIngestionBucketsRegressionAndIsolation(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 12, 30, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	mkTrace := func(traceID, spanID, orgID, slug, projID, svcID, envID, depID, sha string, at time.Time, errType, errMsg, stack string) otelwire.TraceBundle {
		return otelwire.TraceBundle{
			OrgID:         orgID,
			OrgSlug:       slug,
			ProjectID:     projID,
			ServiceID:     svcID,
			ServiceName:   "api",
			EnvironmentID: envID,
			DeploymentID:  depID,
			CommitSHA:     sha,
			TraceID:       traceID,
			RootSpanName:  "POST /v1/orders",
			HTTPMethod:    "POST",
			HTTPRoute:     "/v1/orders",
			HTTPStatus:    500,
			Status:        "error",
			StartedAtNS:   at.UnixNano(),
			DurationUS:    120_000,
			SpanCount:     1,
			ErrorSpanCount: 1,
			Spans: []otelwire.SpanWire{{
				SpanID:        spanID,
				ProjectID:     projID,
				ServiceID:     svcID,
				ServiceName:   "api",
				EnvironmentID: envID,
				DeploymentID:  depID,
				CommitSHA:     sha,
				Name:          "POST /v1/orders",
				Kind:          "server",
				StartUnixNS:   at.UnixNano(),
				DurationUS:    120_000,
				Status:        "error",
				Attributes:    map[string]string{"http.request.method": "POST", "http.route": "/v1/orders", "http.response.status_code": "500"},
				Events: []core.OTelSpanEvent{{
					Name:       "exception",
					TimeUnixNS: at.UnixNano(),
					Attributes: map[string]string{
						"exception.type":       errType,
						"exception.message":    errMsg,
						"exception.stacktrace": stack,
					},
				}},
			}},
		}
	}

	stackA := "PaymentTimeoutError: gateway timeout\n    at charge (/app/payments.ts:40:5)"
	// 1. Ingest 2 occurrences across 2 different hours + 1 HTTP 500 span without explicit exception event.
	t1 := now.Add(-90 * time.Minute)
	t2 := now.Add(-10 * time.Minute)
	_, err = st.IngestBatch(ctx, "org_a", "org-a", "b:1", nil, []otelwire.TraceBundle{
		mkTrace("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "1111111111111111", "org_a", "org-a", "prj_1", "svc_api", "env_prod", "dep_1", "aaaa1111", t1, "PaymentTimeoutError", "stripe timeout 700ms", stackA),
		mkTrace("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "2222222222222222", "org_a", "org-a", "prj_1", "svc_api", "env_prod", "dep_1", "aaaa1111", t2, "PaymentTimeoutError", "stripe timeout 820ms", stackA),
		{
			OrgID: "org_a", OrgSlug: "org-a", ProjectID: "prj_1", ServiceID: "svc_api", EnvironmentID: "env_prod",
			DeploymentID: "dep_1", CommitSHA: "aaaa1111", TraceID: "cccccccccccccccccccccccccccccccc",
			RootSpanName: "GET /v1/boom", HTTPMethod: "GET", HTTPRoute: "/v1/boom", HTTPStatus: 502, Status: "error",
			StartedAtNS: t2.UnixNano(), DurationUS: 50_000, SpanCount: 1, ErrorSpanCount: 1,
			Spans: []otelwire.SpanWire{{
				SpanID: "3333333333333333", ProjectID: "prj_1", ServiceID: "svc_api", EnvironmentID: "env_prod",
				DeploymentID: "dep_1", CommitSHA: "aaaa1111", Name: "GET /v1/boom", Kind: "server",
				StartUnixNS: t2.UnixNano(), DurationUS: 50_000, Status: "error", StatusMessage: "upstream 502",
				Attributes: map[string]string{"http.request.method": "GET", "http.route": "/v1/boom", "http.response.status_code": "502"},
			}},
		},
	}, now)
	if err != nil {
		t.Fatal(err)
	}

	// Replaying the exact same batchID must NOT double count!
	_, err = st.IngestBatch(ctx, "org_a", "org-a", "b:1", nil, []otelwire.TraceBundle{
		mkTrace("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "1111111111111111", "org_a", "org-a", "prj_1", "svc_api", "env_prod", "dep_1", "aaaa1111", t1, "PaymentTimeoutError", "stripe timeout 700ms", stackA),
	}, now)
	if err != nil {
		t.Fatal(err)
	}

	// Re-delivering the exact same (trace_id, span_id) under a DIFFERENT batchID must also NOT double count!
	_, err = st.IngestBatch(ctx, "org_a", "org-a", "b:1-dup", nil, []otelwire.TraceBundle{
		mkTrace("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "1111111111111111", "org_a", "org-a", "prj_1", "svc_api", "env_prod", "dep_1", "aaaa1111", t1, "PaymentTimeoutError", "stripe timeout 700ms", stackA),
	}, now)
	if err != nil {
		t.Fatal(err)
	}

	// Ingest an issue in Org B to verify cross-tenant isolation.
	_, err = st.IngestBatch(ctx, "org_b", "org-b", "b:orgb", nil, []otelwire.TraceBundle{
		mkTrace("dddddddddddddddddddddddddddddddd", "4444444444444444", "org_b", "org-b", "prj_b", "svc_b", "env_b", "dep_b", "bbbb2222", t2, "OrgBError", "secret b", stackA),
	}, now)
	if err != nil {
		t.Fatal(err)
	}

	listA, err := st.QueryErrors(ctx, "org_a", "org-a", ErrorFilter{ProjectID: "prj_1", EnvironmentID: "env_prod", Sort: "count"})
	if err != nil {
		t.Fatal(err)
	}
	if len(listA.Items) != 2 || listA.Counts.Open != 2 {
		t.Fatalf("listA = %+v", listA)
	}
	payIssue := listA.Items[0]
	if payIssue.ErrorType != "PaymentTimeoutError" || payIssue.TotalCount != 2 || len(payIssue.Buckets) != 2 {
		t.Fatalf("payIssue = %+v", payIssue)
	}
	if payIssue.FirstCommitSHA != "aaaa1111" || payIssue.FirstDeploymentID != "dep_1" {
		t.Fatalf("commit attribution = %+v", payIssue)
	}
	httpIssue := listA.Items[1]
	if httpIssue.ErrorType != "HTTP 502" || httpIssue.TotalCount != 1 {
		t.Fatalf("httpIssue = %+v", httpIssue)
	}

	// Cross-tenant check: Org B cannot read Org A's issue ID.
	if _, err := st.GetErrorIssue(ctx, "org_b", "org-b", payIssue.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-tenant GetErrorIssue err = %v, want ErrNotFound", err)
	}

	// 2. Resolve payIssue in dep_1.
	resolved := core.ErrorStatusResolved
	det, err := st.UpdateErrorIssue(ctx, "org_a", "org-a", payIssue.ID, ErrorUpdate{
		Status:                 &resolved,
		ResolvedInDeploymentID: "dep_1",
		Now:                    now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if det.Status != core.ErrorStatusResolved || det.ResolvedInDeploymentID != "dep_1" || det.ResolvedAt == nil {
		t.Fatalf("resolved detail = %+v", det)
	}

	// Same deployment dep_1 emitting another error must NOT regress.
	_, err = st.IngestBatch(ctx, "org_a", "org-a", "b:2", nil, []otelwire.TraceBundle{
		mkTrace("eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", "5555555555555555", "org_a", "org-a", "prj_1", "svc_api", "env_prod", "dep_1", "aaaa1111", now.Add(10*time.Second), "PaymentTimeoutError", "stripe timeout 900ms", stackA),
	}, now.Add(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	det, err = st.GetErrorIssue(ctx, "org_a", "org-a", payIssue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if det.Status != core.ErrorStatusResolved || det.TotalCount != 3 {
		t.Fatalf("same deploy should stay resolved: status=%s count=%d", det.Status, det.TotalCount)
	}

	// Newer deployment dep_2 emitting the same error MUST regress!
	regTime := now.Add(20 * time.Second)
	_, err = st.IngestBatch(ctx, "org_a", "org-a", "b:3", nil, []otelwire.TraceBundle{
		mkTrace("ffffffffffffffffffffffffffffffff", "6666666666666666", "org_a", "org-a", "prj_1", "svc_api", "env_prod", "dep_2", "cccc3333", regTime, "PaymentTimeoutError", "stripe timeout 950ms", stackA),
	}, regTime)
	if err != nil {
		t.Fatal(err)
	}
	det, err = st.GetErrorIssue(ctx, "org_a", "org-a", payIssue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if det.Status != core.ErrorStatusRegressed || det.RegressedAt == nil || det.LastDeploymentID != "dep_2" || det.LastCommitSHA != "cccc3333" || det.TotalCount != 4 {
		t.Fatalf("newer deploy should regress: %+v", det)
	}

	// 3. Ignored issue stays ignored even on newer deployment.
	ignored := core.ErrorStatusIgnored
	if _, err := st.UpdateErrorIssue(ctx, "org_a", "org-a", httpIssue.ID, ErrorUpdate{Status: &ignored, Now: regTime}); err != nil {
		t.Fatal(err)
	}
	_, err = st.IngestBatch(ctx, "org_a", "org-a", "b:4", nil, []otelwire.TraceBundle{{
		OrgID: "org_a", OrgSlug: "org-a", ProjectID: "prj_1", ServiceID: "svc_api", EnvironmentID: "env_prod",
		DeploymentID: "dep_2", CommitSHA: "cccc3333", TraceID: "1234567890abcdef1234567890abcdef",
		RootSpanName: "GET /v1/boom", HTTPMethod: "GET", HTTPRoute: "/v1/boom", HTTPStatus: 502, Status: "error",
		StartedAtNS: regTime.Add(5 * time.Second).UnixNano(), DurationUS: 50_000, SpanCount: 1, ErrorSpanCount: 1,
		Spans: []otelwire.SpanWire{{
			SpanID: "7777777777777777", ProjectID: "prj_1", ServiceID: "svc_api", EnvironmentID: "env_prod",
			DeploymentID: "dep_2", CommitSHA: "cccc3333", Name: "GET /v1/boom", Kind: "server",
			StartUnixNS: regTime.Add(5 * time.Second).UnixNano(), DurationUS: 50_000, Status: "error", StatusMessage: "upstream 502",
			Attributes: map[string]string{"http.request.method": "GET", "http.route": "/v1/boom", "http.response.status_code": "502"},
		}},
	}}, regTime.Add(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	ignDet, err := st.GetErrorIssue(ctx, "org_a", "org-a", httpIssue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ignDet.Status != core.ErrorStatusIgnored || ignDet.TotalCount != 2 {
		t.Fatalf("ignored issue changed status: %+v", ignDet)
	}

	// 4. Alert queries: recent new/regressed issues and spike count.
	recent, err := st.QueryRecentNewErrors(ctx, "org_a", "org-a", "svc_api", "env_prod", now.Add(-5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(recent) != 1 || recent[0].ID != payIssue.ID || recent[0].Status != core.ErrorStatusRegressed {
		t.Fatalf("QueryRecentNewErrors = %+v, want regressed payIssue", recent)
	}
	spike, err := st.QueryErrorSpike(ctx, "org_a", "org-a", "svc_api", "env_prod", now.Add(-15*time.Minute), regTime.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	// Expected count = 4 (3 payIssue events + 1 httpIssue event before it was ignored; the
	// post-ignore httpIssue event in b:4 must NOT increment error_events_1m).
	if spike.Count != 4 || spike.TopIssueID != payIssue.ID {
		t.Fatalf("QueryErrorSpike = %+v, want count=4 top=%s", spike, payIssue.ID)
	}

	// 5. Keyset pagination & LIKE wildcard escaping.
	page1, err := st.QueryErrors(ctx, "org_a", "org-a", ErrorFilter{ProjectID: "prj_1", Status: "all", Limit: 1, Sort: "last_seen"})
	if err != nil || len(page1.Items) != 1 || page1.Next == "" {
		t.Fatalf("page1 = %+v err=%v", page1, err)
	}
	page2, err := st.QueryErrors(ctx, "org_a", "org-a", ErrorFilter{ProjectID: "prj_1", Status: "all", Limit: 1, Sort: "last_seen", Cursor: page1.Next})
	if err != nil || len(page2.Items) != 1 || page2.Next != "" || page2.Items[0].ID == page1.Items[0].ID {
		t.Fatalf("page2 = %+v err=%v", page2, err)
	}
	// Wildcard '%' must be escaped, not match everything.
	wild, err := st.QueryErrors(ctx, "org_a", "org-a", ErrorFilter{ProjectID: "prj_1", Status: "all", Query: "%"})
	if err != nil || len(wild.Items) != 0 {
		t.Fatalf("wildcard search returned %+v err=%v", wild, err)
	}

	// 6. Delete issue.
	deletedSvc, err := st.DeleteErrorIssue(ctx, "org_a", "org-a", httpIssue.ID)
	if err != nil || deletedSvc != "svc_api" {
		t.Fatalf("DeleteErrorIssue = %q, %v", deletedSvc, err)
	}
	if _, err := st.GetErrorIssue(ctx, "org_a", "org-a", httpIssue.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("deleted issue still readable: %v", err)
	}
}

func TestErrorTrackingRetentionPruning(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	oldTime := now.Add(-40 * 24 * time.Hour)
	newTime := now.Add(-1 * time.Hour)
	for i, at := range []time.Time{oldTime, newTime} {
		tid := fmt.Sprintf("%032x", i+1)
		sid := fmt.Sprintf("%016x", i+1)
		_, err := st.IngestBatch(ctx, "org_r", "org-r", fmt.Sprintf("b:%d", i), nil, []otelwire.TraceBundle{{
			OrgID: "org_r", OrgSlug: "org-r", ProjectID: "prj_1", ServiceID: "svc_1", EnvironmentID: "env_1",
			TraceID: tid, RootSpanName: fmt.Sprintf("op-%d", i), Status: "error", StartedAtNS: at.UnixNano(), DurationUS: 1000,
			SpanCount: 1, ErrorSpanCount: 1,
			Spans: []otelwire.SpanWire{{
				SpanID: sid, ProjectID: "prj_1", ServiceID: "svc_1", EnvironmentID: "env_1",
				Name: fmt.Sprintf("op-%d", i), Kind: "server", StartUnixNS: at.UnixNano(), DurationUS: 1000, Status: "error",
				Events: []core.OTelSpanEvent{{
					Name:       "exception",
					TimeUnixNS: at.UnixNano(),
					Attributes: map[string]string{
						"exception.type":    fmt.Sprintf("Err%d", i),
						"exception.message": fmt.Sprintf("msg %d", i),
					},
				}},
			}},
		}}, now)
		if err != nil {
			t.Fatal(err)
		}
	}

	// Prune with 30-day retention: the 40-day old error issue and its buckets must be pruned, keeping the 1-hour old one.
	if _, err := st.PruneOrg(ctx, "org_r", "org-r", 30, DefaultMaxBytesPerOrg, now); err != nil {
		t.Fatal(err)
	}
	res, err := st.QueryErrors(ctx, "org_r", "org-r", ErrorFilter{ProjectID: "prj_1", Status: "all"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Items) != 1 || res.Items[0].ErrorType != "Err1" {
		t.Fatalf("after 30d prune, items = %+v, want only Err1", res.Items)
	}
}

func TestErrorRegressionWithoutDeploymentIDGraceAndSizeEviction(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	mkNoDeploy := func(traceHex, spanHex string, at time.Time, errType, stack string) otelwire.TraceBundle {
		return otelwire.TraceBundle{
			OrgID: "org_nd", OrgSlug: "org-nd", ProjectID: "prj_1", ServiceID: "svc_1", EnvironmentID: "env_1",
			TraceID: traceHex, RootSpanName: "POST /run", Status: "error", StartedAtNS: at.UnixNano(), DurationUS: 1000,
			SpanCount: 1, ErrorSpanCount: 1,
			Spans: []otelwire.SpanWire{{
				SpanID: spanHex, ProjectID: "prj_1", ServiceID: "svc_1", EnvironmentID: "env_1",
				Name: "POST /run", Kind: "server", StartUnixNS: at.UnixNano(), DurationUS: 1000, Status: "error",
				Events: []core.OTelSpanEvent{{
					Name:       "exception",
					TimeUnixNS: at.UnixNano(),
					Attributes: map[string]string{
						"exception.type":       errType,
						"exception.message":    "boom",
						"exception.stacktrace": stack,
					},
				}},
			}},
		}
	}

	stack := "BoomError: boom\n    at run (/app/src/run.ts:10:1)"
	if _, err := st.IngestBatch(ctx, "org_nd", "org-nd", "nd:1", nil, []otelwire.TraceBundle{
		mkNoDeploy("10000000000000000000000000000001", "1000000000000001", now, "BoomError", stack),
	}, now); err != nil {
		t.Fatal(err)
	}
	list, err := st.QueryErrors(ctx, "org_nd", "org-nd", ErrorFilter{ServiceID: "svc_1"})
	if err != nil || len(list.Items) != 1 {
		t.Fatalf("list = %+v err=%v", list, err)
	}
	issueID := list.Items[0].ID

	// Resolve with empty deployment_id.
	resolved := core.ErrorStatusResolved
	if _, err := st.UpdateErrorIssue(ctx, "org_nd", "org-nd", issueID, ErrorUpdate{Status: &resolved, Now: now}); err != nil {
		t.Fatal(err)
	}

	// Event 30s later (<= 60s grace) must NOT regress.
	if _, err := st.IngestBatch(ctx, "org_nd", "org-nd", "nd:2", nil, []otelwire.TraceBundle{
		mkNoDeploy("10000000000000000000000000000002", "1000000000000002", now.Add(30*time.Second), "BoomError", stack),
	}, now.Add(30*time.Second)); err != nil {
		t.Fatal(err)
	}
	det, err := st.GetErrorIssue(ctx, "org_nd", "org-nd", issueID)
	if err != nil || det.Status != core.ErrorStatusResolved {
		t.Fatalf("within 60s grace should stay resolved: %+v err=%v", det, err)
	}

	// Event 65s later (> 60s grace) MUST regress.
	if _, err := st.IngestBatch(ctx, "org_nd", "org-nd", "nd:3", nil, []otelwire.TraceBundle{
		mkNoDeploy("10000000000000000000000000000003", "1000000000000003", now.Add(65*time.Second), "BoomError", stack),
	}, now.Add(65*time.Second)); err != nil {
		t.Fatal(err)
	}
	det, err = st.GetErrorIssue(ctx, "org_nd", "org-nd", issueID)
	if err != nil || det.Status != core.ErrorStatusRegressed {
		t.Fatalf("after 60s grace should regress: %+v err=%v", det, err)
	}

	// Size-based FIFO eviction prunes stale resolved issues before open issues.
	bigStack := strings.Repeat("    at frame (/app/src/big.ts:12:3)\n", 300) // ~11 KiB each
	var bigBatch []otelwire.TraceBundle
	for i := range 25 {
		at := now.Add(time.Duration(i+100) * time.Second)
		bigBatch = append(bigBatch, mkNoDeploy(fmt.Sprintf("%032x", 100+i), fmt.Sprintf("%016x", 100+i), at, fmt.Sprintf("BigErr%d", i), bigStack))
	}
	if _, err := st.IngestBatch(ctx, "org_nd", "org-nd", "nd:big", nil, bigBatch, now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	all, err := st.QueryErrors(ctx, "org_nd", "org-nd", ErrorFilter{ServiceID: "svc_1", Status: "all", Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	// Mark oldest 20 BigErr issues resolved.
	for _, it := range all.Items {
		if strings.HasPrefix(it.ErrorType, "BigErr") && it.ErrorType != "BigErr24" && it.ErrorType != "BigErr23" && it.ErrorType != "BigErr22" {
			if _, err := st.UpdateErrorIssue(ctx, "org_nd", "org-nd", it.ID, ErrorUpdate{Status: &resolved, Now: now.Add(3 * time.Minute)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	before, _ := st.OrgUsage(ctx, "org_nd", "org-nd", 200<<10, 90)
	if _, err := st.PruneOrg(ctx, "org_nd", "org-nd", 90, 200<<10, now.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	after, _ := st.OrgUsage(ctx, "org_nd", "org-nd", 200<<10, 90)
	if after.TotalBytes >= before.TotalBytes {
		t.Fatalf("expected error issue size eviction to reclaim bytes: before=%d after=%d", before.TotalBytes, after.TotalBytes)
	}
	// Active regressed issue & newest open issues must survive after stale resolved issues are evicted.
	remaining, err := st.QueryErrors(ctx, "org_nd", "org-nd", ErrorFilter{ServiceID: "svc_1", Status: "unresolved", Limit: 50})
	if err != nil || len(remaining.Items) != 4 {
		t.Fatalf("expected all 4 open/regressed issues to survive stale eviction: %+v err=%v", remaining, err)
	}
}

func TestPythonDeepTracebackPreservesTailCulpritFrames(t *testing.T) {
	// 250+ lines (within 16 KiB) of outer ASGI/middleware frames followed by the actual raising
	// application frames at the bottom; tail slicing MUST preserve the innermost raising frames.
	var sb strings.Builder
	sb.WriteString("Traceback (most recent call last):\n")
	for i := range 120 {
		fmt.Fprintf(&sb, "  File \"/usr/lib/python3.11/site-packages/starlette/middleware%d.py\", line %d, in call_next\n    await app(scope)\n", i, i+1)
	}
	sb.WriteString("  File \"/app/src/checkout.py\", line 42, in submit_order\n    charge_card(order)\n")
	sb.WriteString("  File \"/app/src/payments.py\", line 99, in charge_card\n    raise PaymentDeclinedError('declined')\n")
	sb.WriteString("PaymentDeclinedError: declined\n")

	stack := sb.String()
	if strings.Count(stack, "\n") <= maxStackLinesScan {
		t.Fatalf("expected > %d lines, got %d", maxStackLinesScan, strings.Count(stack, "\n"))
	}
	fp := ComputeFingerprint(FingerprintInput{
		ErrorType:  "PaymentDeclinedError",
		Message:    "declined",
		Stacktrace: stack,
	})
	if fp.Culprit != "src/payments.py:charge_card" {
		t.Fatalf("deep Python culprit = %q, want src/payments.py:charge_card (frames=%+v)", fp.Culprit, fp.Frames)
	}
	if len(fp.Frames) != 2 || fp.Frames[1] != "src/checkout.py:submit_order" {
		t.Fatalf("deep Python frames = %+v", fp.Frames)
	}
}

func TestErrorTimestampClampingIgnoredSpikeDrainingRegressionAndStatusValidation(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	// P2 #4: invalid status returns core.ErrInvalid upfront even for an org with no traces.db yet.
	if _, err := st.QueryErrors(ctx, "org_empty", "org-empty", ErrorFilter{Status: "bogus"}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("invalid status on empty org err = %v, want core.ErrInvalid", err)
	}

	// P1 #1: span/event timestamps wildly in the future (+1y) or ancient (-200d) are clamped back
	// to the valid trace/now window and cannot pin issues in the future or bypass retention.
	traceTime := now.Add(-2 * time.Minute)
	_, err = st.IngestBatch(ctx, "org_sec", "org-sec", "sec:clock", nil, []otelwire.TraceBundle{{
		OrgID: "org_sec", OrgSlug: "org-sec", ProjectID: "prj_1", ServiceID: "svc_1", EnvironmentID: "env_1",
		TraceID: "aa000000000000000000000000000001", RootSpanName: "POST /skew", Status: "error",
		StartedAtNS: traceTime.UnixNano(), DurationUS: 5000, SpanCount: 1, ErrorSpanCount: 1,
		Spans: []otelwire.SpanWire{{
			SpanID: "aa00000000000001", ProjectID: "prj_1", ServiceID: "svc_1", EnvironmentID: "env_1",
			Name: "POST /skew", Kind: "server",
			StartUnixNS: now.Add(365 * 24 * time.Hour).UnixNano(), // skewed future span
			DurationUS:  5000, Status: "error",
			Events: []core.OTelSpanEvent{{
				Name:       "exception",
				TimeUnixNS: now.Add(400 * 24 * time.Hour).UnixNano(), // skewed future event
				Attributes: map[string]string{
					"exception.type":       "SkewedFutureError",
					"exception.message":    "year 2027 event",
					"exception.stacktrace": "    at run (/app/src/skew.ts:1:1)",
				},
			}},
		}},
	}}, now)
	if err != nil {
		t.Fatal(err)
	}
	skewList, err := st.QueryErrors(ctx, "org_sec", "org-sec", ErrorFilter{ServiceID: "svc_1"})
	if err != nil || len(skewList.Items) != 1 {
		t.Fatalf("skewList = %+v err=%v", skewList, err)
	}
	if !skewList.Items[0].LastSeenAt.Equal(traceTime) {
		t.Fatalf("clamped LastSeenAt = %v, want traceTime %v", skewList.Items[0].LastSeenAt, traceTime)
	}

	// P1 #3: Ignored issues do NOT count toward error_events_1m / error_spike, and QueryErrorSpike
	// reports the genuinely spiking issue over the recent window (NOT an older high-lifetime issue).
	mkErr := func(n int, at time.Time, errType, stack, depID string, depCreated time.Time) otelwire.TraceBundle {
		return otelwire.TraceBundle{
			OrgID: "org_sec", OrgSlug: "org-sec", ProjectID: "prj_1", ServiceID: "svc_spike", EnvironmentID: "env_1",
			DeploymentID: depID, DeploymentCreatedAtNS: depCreated.UnixNano(),
			TraceID: fmt.Sprintf("bb%030x", n), RootSpanName: "POST /pay", Status: "error",
			StartedAtNS: at.UnixNano(), DurationUS: 5000, SpanCount: 1, ErrorSpanCount: 1,
			Spans: []otelwire.SpanWire{{
				SpanID: fmt.Sprintf("bb%014x", n), ProjectID: "prj_1", ServiceID: "svc_spike", EnvironmentID: "env_1",
				DeploymentID: depID, DeploymentCreatedAtNS: depCreated.UnixNano(),
				Name: "POST /pay", Kind: "server", StartUnixNS: at.UnixNano(), DurationUS: 5000, Status: "error",
				Events: []core.OTelSpanEvent{{
					Name:       "exception",
					TimeUnixNS: at.UnixNano(),
					Attributes: map[string]string{
						"exception.type":       errType,
						"exception.message":    errType + " happened",
						"exception.stacktrace": stack,
					},
				}},
			}},
		}
	}
	oldStack := "    at oldFn (/app/src/old.ts:10:1)"
	spikeStack := "    at newSpikeFn (/app/src/spike.ts:20:1)"
	ignoredStack := "    at noisyFn (/app/src/noisy.ts:30:1)"
	dep1At := now.Add(-48 * time.Hour)
	dep2At := now.Add(-10 * time.Minute)
	dep3At := now.Add(5 * time.Minute)

	// Seed OldHighLifetimeError with 20 events 24h ago (high lifetime total_count) + 1 event now.
	var oldBatch []otelwire.TraceBundle
	for i := range 20 {
		oldBatch = append(oldBatch, mkErr(100+i, now.Add(-24*time.Hour), "OldHighLifetimeError", oldStack, "dep_1", dep1At))
	}
	oldBatch = append(oldBatch, mkErr(200, now.Add(-2*time.Minute), "OldHighLifetimeError", oldStack, "dep_1", dep1At))
	// Seed NoisyIgnoredError once, mark ignored, then fire 15 more times in current window.
	oldBatch = append(oldBatch, mkErr(201, now.Add(-3*time.Hour), "NoisyIgnoredError", ignoredStack, "dep_1", dep1At))
	if _, err := st.IngestBatch(ctx, "org_sec", "org-sec", "sec:seed", nil, oldBatch, now); err != nil {
		t.Fatal(err)
	}
	listed, err := st.QueryErrors(ctx, "org_sec", "org-sec", ErrorFilter{ServiceID: "svc_spike", Status: "all"})
	if err != nil {
		t.Fatal(err)
	}
	var noisyID, oldID string
	for _, it := range listed.Items {
		switch it.ErrorType {
		case "NoisyIgnoredError":
			noisyID = it.ID
		case "OldHighLifetimeError":
			oldID = it.ID
		}
	}
	ignoredStatus := core.ErrorStatusIgnored
	if _, err := st.UpdateErrorIssue(ctx, "org_sec", "org-sec", noisyID, ErrorUpdate{Status: &ignoredStatus, Now: now}); err != nil {
		t.Fatal(err)
	}

	var recentBatch []otelwire.TraceBundle
	for i := range 15 {
		recentBatch = append(recentBatch, mkErr(300+i, now.Add(-1*time.Minute), "NoisyIgnoredError", ignoredStack, "dep_1", dep1At))
	}
	for i := range 5 {
		recentBatch = append(recentBatch, mkErr(400+i, now.Add(-1*time.Minute), "ActualSpikeError", spikeStack, "dep_1", dep1At))
	}
	if _, err := st.IngestBatch(ctx, "org_sec", "org-sec", "sec:recent", nil, recentBatch, now); err != nil {
		t.Fatal(err)
	}

	spike, err := st.QueryErrorSpike(ctx, "org_sec", "org-sec", "svc_spike", "env_1", now.Add(-5*time.Minute), now)
	if err != nil {
		t.Fatal(err)
	}
	// Expected count = 1 (OldHighLifetimeError) + 5 (ActualSpikeError) = 6; the 15 ignored events MUST NOT count!
	if spike.Count != 6 {
		t.Fatalf("spike.Count = %d, want 6 (ignored events must be excluded)", spike.Count)
	}
	// TopIssue MUST be ActualSpikeError (5 in recent window), NOT OldHighLifetimeError (21 lifetime, 1 recent)!
	if spike.TopErrorType != "ActualSpikeError" {
		t.Fatalf("spike.TopErrorType = %q, want ActualSpikeError (not lifetime leader OldHighLifetimeError)", spike.TopErrorType)
	}

	// P1 #4: Resolve OldHighLifetimeError in newly live dep_2 (created at dep2At).
	// A delayed draining event from older dep_1 (created at dep1At < dep2At) MUST NOT regress!
	resolvedStatus := core.ErrorStatusResolved
	if _, err := st.UpdateErrorIssue(ctx, "org_sec", "org-sec", oldID, ErrorUpdate{
		Status:                 &resolvedStatus,
		ResolvedInDeploymentID: "dep_2",
		ResolvedInDeploymentAt: dep2At.UnixNano(),
		Now:                    now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.IngestBatch(ctx, "org_sec", "org-sec", "sec:drain", nil, []otelwire.TraceBundle{
		mkErr(500, now.Add(30*time.Second), "OldHighLifetimeError", oldStack, "dep_1", dep1At),
	}, now.Add(30*time.Second)); err != nil {
		t.Fatal(err)
	}
	det, err := st.GetErrorIssue(ctx, "org_sec", "org-sec", oldID)
	if err != nil || det.Status != core.ErrorStatusResolved {
		t.Fatalf("draining older deployment dep_1 triggered false regression: status=%s err=%v", det.Status, err)
	}

	// A strictly newer deployment dep_3 (created at dep3At > dep2At) MUST trigger regression!
	if _, err := st.IngestBatch(ctx, "org_sec", "org-sec", "sec:newdep", nil, []otelwire.TraceBundle{
		mkErr(501, now.Add(6*time.Minute), "OldHighLifetimeError", oldStack, "dep_3", dep3At),
	}, now.Add(6*time.Minute)); err != nil {
		t.Fatal(err)
	}
	det, err = st.GetErrorIssue(ctx, "org_sec", "org-sec", oldID)
	if err != nil || det.Status != core.ErrorStatusRegressed {
		t.Fatalf("strictly newer deployment dep_3 did not regress: status=%s err=%v", det.Status, err)
	}

	// Verify QueryErrorIssuesByIDs returns current status for tracked issues.
	byID, err := st.QueryErrorIssuesByIDs(ctx, "org_sec", "org-sec", []string{oldID, noisyID, "err_missing"})
	if err != nil {
		t.Fatal(err)
	}
	if len(byID) != 2 || byID[oldID].Status != core.ErrorStatusRegressed || byID[noisyID].Status != core.ErrorStatusIgnored {
		t.Fatalf("QueryErrorIssuesByIDs = %+v", byID)
	}
}

func TestCodexP2NewErrorPaginationSubHourSpikeRankingAndOversizedPythonIngest(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 12, 50, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	mkErr := func(n int, svc string, at time.Time, errType, stack string) otelwire.TraceBundle {
		return otelwire.TraceBundle{
			OrgID: "org_p2", OrgSlug: "org-p2", ProjectID: "prj_1", ServiceID: svc, EnvironmentID: "env_1",
			DeploymentID: "dep_1", DeploymentCreatedAtNS: now.Add(-2 * time.Hour).UnixNano(),
			TraceID: fmt.Sprintf("cc%030x", n), RootSpanName: "POST /work", Status: "error",
			StartedAtNS: at.UnixNano(), DurationUS: 5000, SpanCount: 1, ErrorSpanCount: 1,
			Spans: []otelwire.SpanWire{{
				SpanID: fmt.Sprintf("cc%014x", n), ProjectID: "prj_1", ServiceID: svc, EnvironmentID: "env_1",
				DeploymentID: "dep_1", DeploymentCreatedAtNS: now.Add(-2 * time.Hour).UnixNano(),
				Name: "POST /work", Kind: "server", StartUnixNS: at.UnixNano(), DurationUS: 5000, Status: "error",
				Events: []core.OTelSpanEvent{{
					Name: "exception", TimeUnixNS: at.UnixNano(),
					Attributes: map[string]string{
						"exception.type":       errType,
						"exception.message":    "boom",
						"exception.stacktrace": stack,
					},
				}},
			}},
		}
	}

	// 1. Codex P2 #1: >100 distinct new issues in one alert window must NOT be truncated at 50 or 100.
	const totalNew = 125
	bundles := make([]otelwire.TraceBundle, 0, totalNew)
	for i := 0; i < totalNew; i++ {
		at := now.Add(-3 * time.Minute).Add(time.Duration(i) * time.Second)
		bundles = append(bundles, mkErr(i+1, "svc_many", at, fmt.Sprintf("ErrorKind%03d", i), fmt.Sprintf("at fn%03d (/app/handlers/h%03d.ts:10:1)", i, i)))
	}
	if _, err := st.IngestBatch(ctx, "org_p2", "org-p2", "p2:many", nil, bundles, now); err != nil {
		t.Fatal(err)
	}
	recent, err := st.QueryRecentNewErrors(ctx, "org_p2", "org-p2", "svc_many", "env_1", now.Add(-5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(recent) != totalNew {
		t.Fatalf("QueryRecentNewErrors len = %d, want all %d issues without truncation", len(recent), totalNew)
	}

	// 2. Codex P2 #2: Sub-hour spike ranking at 12:50 with 5m window [12:45, 12:50].
	// Issue A has 20 events at 12:10 (same hour!) and 1 event at 12:49.
	// Issue B has 5 events at 12:49. TopIssue MUST be Issue B, not Issue A!
	tEarlier := time.Date(2026, 12, 1, 12, 10, 0, 0, time.UTC)
	tWindow := time.Date(2026, 12, 1, 12, 49, 0, 0, time.UTC)
	var spikeBundles []otelwire.TraceBundle
	seq := 1000
	for i := 0; i < 20; i++ {
		seq++
		spikeBundles = append(spikeBundles, mkErr(seq, "svc_spike", tEarlier, "OldSameHourBurst", "at old (/app/old.ts:10:1)"))
	}
	seq++
	spikeBundles = append(spikeBundles, mkErr(seq, "svc_spike", tWindow, "OldSameHourBurst", "at old (/app/old.ts:10:1)"))
	for i := 0; i < 5; i++ {
		seq++
		spikeBundles = append(spikeBundles, mkErr(seq, "svc_spike", tWindow, "TrueWindowSpike", "at spike (/app/spike.ts:22:1)"))
	}
	if _, err := st.IngestBatch(ctx, "org_p2", "org-p2", "p2:spike", nil, spikeBundles, now); err != nil {
		t.Fatal(err)
	}
	spike, err := st.QueryErrorSpike(ctx, "org_p2", "org-p2", "svc_spike", "env_1", now.Add(-5*time.Minute), now)
	if err != nil {
		t.Fatal(err)
	}
	if spike.Count != 6 || spike.TopErrorType != "TrueWindowSpike" {
		t.Fatalf("QueryErrorSpike = %+v, want count=6 top=TrueWindowSpike", spike)
	}

	// 3. Codex P2 #3: Full IngestBatch with >16 KiB Python tracebacks sharing an identical middleware prefix
	// and differing only in their innermost raising frame must produce 2 distinct issues with exact culprits.
	var prefix strings.Builder
	prefix.WriteString("Traceback (most recent call last):\n")
	for i := 0; i < 320; i++ {
		fmt.Fprintf(&prefix, "  File \"/usr/lib/python3.12/site-packages/django/core/mw_%03d.py\", line %d, in __call__\n    return self.get_response(req)\n", i, i+5)
	}
	pyA := prefix.String() + "  File \"/app/orders/checkout.py\", line 44, in submit_order\n    raise ValueError('bad order')\nValueError: bad order\n"
	pyB := prefix.String() + "  File \"/app/billing/refund.py\", line 91, in issue_refund\n    raise ValueError('bad refund')\nValueError: bad refund\n"
	if len(pyA) <= maxSampleStacktraceBytes || len(pyB) <= maxSampleStacktraceBytes {
		t.Fatalf("python stacks too short: %d / %d", len(pyA), len(pyB))
	}
	if _, err := st.IngestBatch(ctx, "org_p2", "org-p2", "p2:py", nil, []otelwire.TraceBundle{
		mkErr(9001, "svc_py", now, "ValueError", pyA),
		mkErr(9002, "svc_py", now, "ValueError", pyB),
	}, now); err != nil {
		t.Fatal(err)
	}
	pyList, err := st.QueryErrors(ctx, "org_p2", "org-p2", ErrorFilter{ServiceID: "svc_py", Status: "all"})
	if err != nil {
		t.Fatal(err)
	}
	if len(pyList.Items) != 2 {
		t.Fatalf("expected 2 distinct Python issues for >16KiB stacks, got %d: %+v", len(pyList.Items), pyList.Items)
	}
	culprits := map[string]bool{}
	for _, it := range pyList.Items {
		culprits[it.Culprit] = true
	}
	if !culprits["orders/checkout.py:submit_order"] || !culprits["billing/refund.py:issue_refund"] {
		t.Fatalf("unexpected Python culprits after >16KiB ingest: %+v", culprits)
	}
}
