package api

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestBuildLogETagAndGzip(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	bigLog := []byte(strings.Repeat("step building bundle output line 0123456789\n", 80))
	if err := os.AppendBuildLog(ctx, w.dep, bigLog); err != nil {
		t.Fatal(err)
	}
	if err := os.UpdateDeploymentStatus(ctx, w.dep, core.DeployQueued, core.DeployLive, "", h.s.now()); err != nil {
		t.Fatal(err)
	}

	baseURL, err := url.Parse(h.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	cookies := w.owner.hc.Jar.Cookies(baseURL)

	// Request with Accept-Encoding: gzip verifies selective compression and the ETag.
	req := httptest.NewRequest("GET", apiPrefix+"/orgs/"+w.orgA+"/deployments/"+w.dep+"/build-log", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.srv.Config.Handler.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected gzip encoding, got %q", rec.Header().Get("Content-Encoding"))
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, no-cache" {
		t.Fatalf("Cache-Control = %q, want every use revalidated", cc)
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag on terminal build log")
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := io.ReadAll(zr)
	_ = zr.Close()
	if err != nil || string(plain) != string(bigLog) {
		t.Fatalf("decompressed mismatch: len=%d err=%v", len(plain), err)
	}

	// Conditional 304 check.
	req304 := httptest.NewRequest("GET", apiPrefix+"/orgs/"+w.orgA+"/deployments/"+w.dep+"/build-log", nil)
	req304.Header.Set("If-None-Match", etag)
	for _, c := range cookies {
		req304.AddCookie(c)
	}
	rec304 := httptest.NewRecorder()
	h.srv.Config.Handler.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("expected 304, got %d", rec304.Code)
	}
}

// Cancelling sets the final status first; the orchestrator writes its last lines afterwards.
func TestCancelledBuildLogIsRevalidated(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	path := "/orgs/" + w.orgA + "/deployments/" + w.dep + "/build-log"
	must(t, os.AppendBuildLog(ctx, w.dep, []byte("step 1\n")))
	w.owner.must(200, "POST", "/orgs/"+w.orgA+"/deployments/"+w.dep+"/cancel", nil, nil)
	first := w.owner.do("GET", path, nil)
	if cc := first.header.Get("Cache-Control"); cc != "private, no-cache" {
		t.Errorf("Cache-Control = %q", cc)
	}
	must(t, os.AppendBuildLog(ctx, w.dep, []byte("==> Cancelled\n")))
	second := w.owner.do("GET", path, nil)
	if first.header.Get("ETag") == second.header.Get("ETag") || !strings.Contains(string(second.body), "Cancelled") {
		t.Errorf("the grown log is not told apart: %q %q", second.header.Get("ETag"), second.body)
	}
}
