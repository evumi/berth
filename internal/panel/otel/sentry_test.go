package otel

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/otelstore"
)

func encodeTestVLQ(fields ...int) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	var b strings.Builder
	for _, v := range fields {
		var uv uint32
		if v < 0 {
			uv = uint32((-v)<<1) | 1
		} else {
			uv = uint32(v << 1)
		}
		for {
			digit := uv & 31
			uv >>= 5
			if uv > 0 {
				digit |= 32
			}
			b.WriteByte(alphabet[digit])
			if uv == 0 {
				break
			}
		}
	}
	return b.String()
}

func TestSentryEnvelopeAndSourceMapEndToEnd(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	org := &core.Org{ID: "org_sentry", Name: "Sentry Org", Slug: "sentryorg", CreatedAt: now}
	if err := st.System().CreateOrg(ctx, org, "usr_1", &core.OrgKey{OrgID: org.ID}); err != nil {
		t.Fatal(err)
	}
	proj := &core.Project{ID: "prj_s", OrgID: org.ID, Slug: "web", Name: "Web", CreatedAt: now}
	env, err := st.Org(org.ID).CreateProject(ctx, proj)
	if err != nil {
		t.Fatal(err)
	}
	svc := &core.Service{ID: "svc_app", OrgID: org.ID, ProjectID: proj.ID, Slug: "frontend", Name: "Frontend", Port: 3000, Public: true, Kind: core.ServiceHTTP, CreatedAt: now}
	if err := st.Org(org.ID).CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}

	tel, err := otelstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer tel.Close()

	mgr := New(Config{
		Store:     st,
		Telemetry: tel,
		PanelURL:  func() string { return "https://berth.example.com" },
		Now:       func() time.Time { return now },
	})

	// 1. Create DSN.
	dsnView, err := mgr.CreateOrRotateSentryDSN(ctx, org.ID, svc.ID, env.ID, "usr_1")
	if err != nil {
		t.Fatalf("CreateOrRotateSentryDSN: %v", err)
	}
	if !dsnView.Enabled || dsnView.ProjectNum <= 0 || dsnView.DSN == "" {
		t.Fatalf("unexpected DSN view: %+v", dsnView)
	}
	u, err := url.Parse(dsnView.DSN)
	if err != nil || u.User == nil || len(u.User.Username()) != 32 {
		t.Fatalf("invalid DSN URL %q: %v", dsnView.DSN, err)
	}
	pubKey := u.User.Username()

	// 2. Upload Source Map v3 for release "v2.0.0".
	mappings := encodeTestVLQ(0, 0, 24, 6, 0) // line 1 col 1 -> src/pay.ts:25:7 name "processPayment"
	smJSON := `{"version":3,"file":"bundle.js","sources":["src/pay.ts"],"names":["processPayment"],"mappings":"` + mappings + `"}`
	metas, err := mgr.UploadSourceMaps(ctx, org.ID, svc.ID, "v2.0.0", "", "usr_1", []SourceMapUploadFile{
		{Path: "/assets/bundle.js", Map: smJSON},
	})
	if err != nil || len(metas) != 1 {
		t.Fatalf("UploadSourceMaps: %+v, %v", metas, err)
	}

	// 3. Reject wrong key.
	if _, err := mgr.IngestSentryPayload(ctx, dsnView.ProjectNum, "00000000000000000000000000000000", []byte(`{}`), "", false); !errors.Is(err, ErrSentryAuthFailed) {
		t.Fatalf("expected ErrSentryAuthFailed, got %v", err)
	}

	// 4. Send gzipped Sentry Envelope with minified JS stacktrace + sensitive query + trace context.
	eventObj := map[string]any{
		"event_id": "11223344556677889900aabbccddeeff",
		"release":  "v2.0.0",
		"platform": "javascript",
		"level":    "error",
		"request":  map[string]any{"method": "POST", "url": "https://shop.example.com/checkout?token=supersecret"},
		"tags":     map[string]any{"region": "us-east", "api_secret": "must-not-store"},
		"contexts": map[string]any{"trace": map[string]any{"trace_id": "0123456789abcdef0123456789abcdef", "span_id": "0123456789abcdef"}},
		"exception": map[string]any{
			"values": []map[string]any{
				{
					"type":  "TypeError",
					"value": "Cannot read properties of null (reading 'total')",
					"stacktrace": map[string]any{
						"frames": []map[string]any{
							{"filename": "https://shop.example.com/assets/bundle.js", "function": "a", "lineno": 1, "colno": 1},
						},
					},
				},
			},
		},
	}
	evBytes, _ := json.Marshal(eventObj)
	envelopeStr := `{"event_id":"11223344556677889900aabbccddeeff","dsn":"` + dsnView.DSN + `"}` + "\n" +
		`{"type":"session"}` + "\n" + `{"sid":"ignored"}` + "\n" +
		`{"type":"event"}` + "\n" + string(evBytes) + "\n"
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte(envelopeStr))
	_ = zw.Close()

	// Auth extracted from envelope DSN (browser sendBeacon mode) as well as header.
	evID, err := mgr.IngestSentryPayload(ctx, dsnView.ProjectNum, "", gz.Bytes(), "gzip", true)
	if err != nil {
		t.Fatalf("IngestSentryPayload envelope: %v", err)
	}
	if evID != "11223344556677889900aabbccddeeff" {
		t.Fatalf("unexpected event id: %q", evID)
	}

	// 5. Verify symbolicated issue landed in Berth's error tracker.
	issues, err := mgr.ServiceErrors(ctx, org.ID, svc.ID, env.ID, ErrorFilter{})
	if err != nil || len(issues.Items) != 1 {
		t.Fatalf("ServiceErrors: %+v, %v", issues, err)
	}
	issue := issues.Items[0]
	if issue.Culprit != "src/pay.ts:processPayment" {
		t.Fatalf("expected symbolicated culprit src/pay.ts:processPayment, got %q", issue.Culprit)
	}
	if issue.SampleRoute != "POST /checkout" {
		t.Fatalf("query string should be stripped from route, got %q", issue.SampleRoute)
	}
	det, err := mgr.ErrorDetail(ctx, org.ID, issue.ID)
	if err != nil {
		t.Fatalf("ErrorDetail: %v", err)
	}
	if !strings.Contains(det.SampleStacktrace, "processPayment (src/pay.ts:25:7)") {
		t.Fatalf("expected symbolicated stacktrace, got:\n%s", det.SampleStacktrace)
	}
	if _, leaked := det.SampleAttrs["tag.api_secret"]; leaked {
		t.Fatal("sensitive tag leaked into sample attrs")
	}
	if det.SampleTraceID != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("trace_id not preserved: %q", det.SampleTraceID)
	}

	// 6. Legacy /store/ endpoint with X-Sentry-Auth parsing.
	if got := ParseSentryAuthKey("Sentry sentry_version=7, sentry_key="+pubKey+", sentry_client=sentry.go/0.29", ""); got != pubKey {
		t.Fatalf("ParseSentryAuthKey = %q, want %q", got, pubKey)
	}
	if _, err := mgr.IngestSentryPayload(ctx, dsnView.ProjectNum, pubKey, evBytes, "", false); err != nil {
		t.Fatalf("IngestSentryPayload /store/: %v", err)
	}
	issues2, _ := mgr.ServiceErrors(ctx, org.ID, svc.ID, env.ID, ErrorFilter{})
	if issues2.Items[0].TotalCount != 2 {
		t.Fatalf("expected deduplicated count=2, got %d", issues2.Items[0].TotalCount)
	}

	// 7. Rotate keeps project_num, changes key; old key stops working.
	rot, err := mgr.CreateOrRotateSentryDSN(ctx, org.ID, svc.ID, env.ID, "usr_1")
	if err != nil || rot.ProjectNum != dsnView.ProjectNum || rot.DSN == dsnView.DSN {
		t.Fatalf("rotation failed: %+v", rot)
	}
	if _, err := mgr.IngestSentryPayload(ctx, dsnView.ProjectNum, pubKey, evBytes, "", false); !errors.Is(err, ErrSentryAuthFailed) {
		t.Fatalf("old key still accepted after rotation: %v", err)
	}

	// 8. Breadcrumbs, contexts, and user email masking survive sample_attrs cleanly.
	bcEv := map[string]any{
		"event_id": "22222222222222222222222222222222",
		"platform": "javascript",
		"release":  "v2.0.0",
		"message":  "Checkout failed",
		"user":     map[string]any{"email": "alice@example.com"},
		"contexts": map[string]any{
			"browser": map[string]any{"name": "Chrome", "version": "131.0"},
			"os":      map[string]any{"name": "macOS", "version": "15.2"},
		},
		"breadcrumbs": map[string]any{
			"values": []map[string]any{
				{"timestamp": 1765764000, "category": "ui.click", "level": "info", "message": "button#pay"},
				{"timestamp": 1765764001, "category": "fetch", "level": "warning", "data": map[string]any{
					"method": "POST", "url": "https://shop.example.com/api/pay?token=secret123", "status_code": 500, "authorization": "Bearer leaked",
				}},
			},
		},
	}
	bcBytes, _ := json.Marshal(bcEv)
	rotKey := strings.TrimPrefix(strings.SplitN(rot.DSN, "@", 2)[0], "https://")
	if _, err := mgr.IngestSentryPayload(ctx, rot.ProjectNum, rotKey, bcBytes, "", false); err != nil {
		t.Fatalf("breadcrumbs ingest: %v", err)
	}
	issues3, _ := mgr.ServiceErrors(ctx, org.ID, svc.ID, env.ID, ErrorFilter{})
	var bcIssueID string
	for _, it := range issues3.Items {
		if strings.Contains(it.Title, "Checkout failed") {
			bcIssueID = it.ID
		}
	}
	if bcIssueID == "" {
		t.Fatalf("breadcrumbs issue not found: %+v", issues3.Items)
	}
	bcDet, err := mgr.ErrorDetail(ctx, org.ID, bcIssueID)
	if err != nil {
		t.Fatal(err)
	}
	if bcDet.SampleAttrs["sentry.browser"] != "Chrome 131.0" || bcDet.SampleAttrs["sentry.os"] != "macOS 15.2" {
		t.Fatalf("unexpected browser/os attrs: %+v", bcDet.SampleAttrs)
	}
	if bcDet.SampleAttrs["sentry.user"] != "al***@example.com" {
		t.Fatalf("expected masked email, got %q", bcDet.SampleAttrs["sentry.user"])
	}
	bcJSON := bcDet.SampleAttrs["berth.breadcrumbs"]
	if !strings.Contains(bcJSON, "ui.click") || !strings.Contains(bcJSON, "https://shop.example.com/api/pay") {
		t.Fatalf("breadcrumbs missing expected entries: %s", bcJSON)
	}
	if strings.Contains(bcJSON, "secret123") || strings.Contains(bcJSON, "leaked") {
		t.Fatalf("breadcrumbs leaked query/auth secret: %s", bcJSON)
	}
	var parsed []map[string]any
	if err := json.Unmarshal([]byte(bcJSON), &parsed); err != nil || len(parsed) != 2 {
		t.Fatalf("breadcrumbs JSON invalid: err=%v json=%s", err, bcJSON)
	}

	// 9. Signed int overflow item length in envelope must reject cleanly without panic.
	overflowEnv := []byte("{\"event_id\":\"33333333333333333333333333333333\"}\n{\"type\":\"event\",\"length\":9223372036854775807}\n{}")
	if _, err := mgr.IngestSentryPayload(ctx, rot.ProjectNum, rotKey, overflowEnv, "", true); err == nil {
		t.Fatalf("expected overflow envelope length to fail cleanly")
	}

	// 10. Numeric user.id and async V8 frame symbolication work cleanly.
	numEv := map[string]any{
		"event_id": "44444444444444444444444444444444",
		"platform": "javascript",
		"release":  "v1.0.0",
		"user":     map[string]any{"id": 42},
		"exception": map[string]any{
			"values": []map[string]any{{
				"type":  "TypeError",
				"value": "async checkout fail",
				"stacktrace": map[string]any{
					"frames": []map[string]any{
						{"filename": "https://shop.example.com/assets/app.js", "function": "async t", "lineno": 1, "colno": 12},
					},
				},
			}},
		},
	}
	numBytes, _ := json.Marshal(numEv)
	if _, err := mgr.IngestSentryPayload(ctx, rot.ProjectNum, rotKey, numBytes, "", false); err != nil {
		t.Fatalf("numeric user.id ingest failed: %v", err)
	}
	issues4, _ := mgr.ServiceErrors(ctx, org.ID, svc.ID, env.ID, ErrorFilter{})
	foundNumUser := false
	for _, it := range issues4.Items {
		if strings.Contains(it.Title, "async checkout fail") {
			det4, err := mgr.ErrorDetail(ctx, org.ID, it.ID)
			if err != nil {
				t.Fatal(err)
			}
			if det4.SampleAttrs["sentry.user"] != "42" {
				t.Fatalf("expected sentry.user=42, got %q", det4.SampleAttrs["sentry.user"])
			}
			foundNumUser = true
		}
	}
	if !foundNumUser {
		t.Fatalf("numeric user.id issue not found")
	}
}
