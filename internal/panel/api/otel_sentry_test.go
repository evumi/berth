package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/otel"
	"github.com/evumi/berth/internal/panel/otelstore"
)

func TestOTelSentryAndSourceMapsAPI(t *testing.T) {
	ts, err := otelstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ts.Close() })

	h := newHarness(t, func(d *Deps) {
		d.OTel = otel.New(otel.Config{
			Store:        d.Store,
			Telemetry:    ts,
			Box:          d.Secrets.(otel.Box),
			PanelURL:     func() string { return "https://panel.example.com" },
			AllowPrivate: true,
			DataDir:      t.TempDir(),
		})
	})

	w := setupWorld(t, h)
	h.createUser("viewer@example.com", "viewer password")
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": "viewer@example.com", "role": "viewer"}, nil)
	viewer := h.login("viewer@example.com", "viewer password")

	// 1. Initially disabled.
	var dsnView core.OTelSentryDSNView
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/services/"+w.svc+"/otel/sentry-dsn", nil, &dsnView)
	if dsnView.Enabled {
		t.Fatalf("expected disabled initially: %+v", dsnView)
	}

	// 2. Owner creates DSN; viewer sees masked metadata only (no raw DSN).
	w.owner.must(200, "POST", "/orgs/"+w.orgA+"/services/"+w.svc+"/otel/sentry-dsn", map[string]any{}, &dsnView)
	if !dsnView.Enabled || dsnView.ProjectNum <= 0 || dsnView.DSN == "" {
		t.Fatalf("unexpected created DSN: %+v", dsnView)
	}
	u, err := url.Parse(dsnView.DSN)
	if err != nil || u.User == nil {
		t.Fatalf("invalid DSN %q: %v", dsnView.DSN, err)
	}
	pubKey := u.User.Username()

	var viewerView core.OTelSentryDSNView
	viewer.must(200, "GET", "/orgs/"+w.orgA+"/services/"+w.svc+"/otel/sentry-dsn", nil, &viewerView)
	if !viewerView.Enabled || viewerView.DSN != "" || viewerView.DSNMasked == "" {
		t.Fatalf("viewer should get masked DSN only: %+v", viewerView)
	}
	viewer.must(403, "POST", "/orgs/"+w.orgA+"/services/"+w.svc+"/otel/sentry-dsn", map[string]any{}, nil)

	// 3. Cross-tenant gets 404.
	var orgB struct {
		ID string `json:"id"`
	}
	w.owner.must(201, "POST", "/orgs", map[string]any{"name": "Other Org", "slug": "otherorg"}, &orgB)
	w.owner.must(404, "GET", "/orgs/"+orgB.ID+"/services/"+w.svc+"/otel/sentry-dsn", nil, nil)

	// 4. Upload a Source Map v3.
	smJSON := `{"version":3,"file":"app.js","sources":["src/index.ts"],"names":["handleClick"],"mappings":"AAKIA"}`
	var uploadResp struct {
		Items []core.OTelSourceMapMeta `json:"items"`
	}
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/services/"+w.svc+"/otel/sourcemaps", map[string]any{
		"release": "v1.0.0",
		"files":   []map[string]any{{"path": "/assets/app.js", "map": smJSON}},
	}, &uploadResp)
	if len(uploadResp.Items) != 1 {
		t.Fatalf("expected 1 uploaded sourcemap, got %+v", uploadResp)
	}

	// 5. Public CORS preflight on Sentry envelope endpoint.
	pnum := strconv.FormatInt(dsnView.ProjectNum, 10)
	optReq := httptest.NewRequest(http.MethodOptions, apiPrefix+"/sentry/api/"+pnum+"/envelope/", nil)
	optReq.Header.Set("Origin", "https://app.example.com")
	optRec := httptest.NewRecorder()
	h.s.mux.ServeHTTP(optRec, optReq)
	if optRec.Code != 204 || optRec.Header().Get("Access-Control-Allow-Origin") != "https://app.example.com" {
		t.Fatalf("OPTIONS sentry envelope: %d hdr=%v", optRec.Code, optRec.Header())
	}

	// 6. Send real Sentry envelope via X-Sentry-Auth.
	envPayload := "{\"event_id\":\"abcdef0123456789abcdef0123456789\"}\n{\"type\":\"event\"}\n" +
		`{"release":"v1.0.0","exception":{"values":[{"type":"ReferenceError","value":"x is not defined","stacktrace":{"frames":[{"filename":"https://app.example.com/assets/app.js","function":"e","lineno":1,"colno":1}]}}]}}` + "\n"
	postReq := httptest.NewRequest(http.MethodPost, apiPrefix+"/sentry/api/"+pnum+"/envelope/", bytes.NewBufferString(envPayload))
	postReq.Header.Set("X-Sentry-Auth", "Sentry sentry_version=7, sentry_key="+pubKey)
	postRec := httptest.NewRecorder()
	h.s.mux.ServeHTTP(postRec, postReq)
	if postRec.Code != 200 || !strings.Contains(postRec.Body.String(), "abcdef0123456789abcdef0123456789") {
		t.Fatalf("POST sentry envelope: %d %s", postRec.Code, postRec.Body.String())
	}

	// 7. Verify symbolicated error appears in GET /services/{service}/errors.
	var errList core.OTelErrorIssueList
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/services/"+w.svc+"/errors", nil, &errList)
	if len(errList.Items) != 1 || errList.Items[0].ErrorType != "ReferenceError" || errList.Items[0].Culprit != "src/index.ts:handleClick" {
		t.Fatalf("unexpected error list: %+v", errList.Items)
	}

	// 8. List, delete sourcemap and DSN.
	var listResp struct {
		Items []core.OTelSourceMapMeta `json:"items"`
	}
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/services/"+w.svc+"/otel/sourcemaps?release=v1.0.0", nil, &listResp)
	if len(listResp.Items) != 1 {
		t.Fatalf("expected 1 sourcemap in list, got %+v", listResp)
	}
	w.owner.must(204, "DELETE", "/orgs/"+w.orgA+"/services/"+w.svc+"/otel/sourcemaps/"+uploadResp.Items[0].ID, nil, nil)
	w.owner.must(204, "DELETE", "/orgs/"+w.orgA+"/services/"+w.svc+"/otel/sentry-dsn", nil, nil)
}
