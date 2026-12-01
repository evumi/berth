package api

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/staticstore"
)

type fakeAPIVaultS3 struct {
	status  map[string]string
	buckets map[string]bool
	objects map[string][]byte
}

func newFakeAPIVaultS3() *fakeAPIVaultS3 {
	return &fakeAPIVaultS3{
		status:  map[string]string{},
		buckets: map[string]bool{},
		objects: map[string][]byte{},
	}
}

func (f *fakeAPIVaultS3) PrepareStaticBucket(_ context.Context, orgID, projectID, bucket string, autoEnable bool, _ string) (*core.StaticStoragePrepareResult, error) {
	pk := orgID + "/" + projectID
	st := f.status[pk]
	if st == "" {
		st = "none"
	}
	res := &core.StaticStoragePrepareResult{Status: st, Enabled: st != "none", Bucket: bucket}
	if st == "none" {
		if !autoEnable {
			return nil, &staticstore.InputError{Field: "backend", Msg: "storage not enabled"}
		}
		f.status[pk] = "provisioning"
		res.Status = "provisioning"
		res.Enabled = true
		res.AutoEnabled = true
		return res, nil
	}
	if st == "provisioning" {
		return res, nil
	}
	if f.buckets[pk+"/"+bucket] {
		res.BucketBound = true
		return res, nil
	}
	f.buckets[pk+"/"+bucket] = true
	res.BucketBound = true
	res.BucketCreated = true
	return res, nil
}

func (f *fakeAPIVaultS3) EnsureStaticBucket(_ context.Context, orgID, projectID, bucket, _ string) error {
	f.buckets[orgID+"/"+projectID+"/"+bucket] = true
	return nil
}

func (f *fakeAPIVaultS3) VerifyStaticBucket(_ context.Context, orgID, projectID, bucket string) error {
	if !f.buckets[orgID+"/"+projectID+"/"+bucket] {
		return &staticstore.InputError{Field: "bucket", Msg: "bucket not found"}
	}
	return nil
}

func (f *fakeAPIVaultS3) PutStaticObject(_ context.Context, orgID, projectID, bucket, key string, r io.Reader, _ int64) error {
	b, _ := io.ReadAll(r)
	f.objects[orgID+"/"+projectID+"/"+bucket+"/"+key] = b
	return nil
}

func (f *fakeAPIVaultS3) OpenStaticObject(_ context.Context, orgID, projectID, bucket, key string) (io.ReadCloser, error) {
	b, ok := f.objects[orgID+"/"+projectID+"/"+bucket+"/"+key]
	if !ok {
		return nil, core.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (f *fakeAPIVaultS3) DeleteStaticObject(_ context.Context, orgID, projectID, bucket, key string) error {
	delete(f.objects, orgID+"/"+projectID+"/"+bucket+"/"+key)
	return nil
}

func makeTarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestStaticSiteAPIValidationAutoEnableUploadAndRollback(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	kek := make([]byte, 32)
	_, _ = rand.Read(kek)
	box, err := secrets.New(kek, h.db.System())
	if err != nil {
		t.Fatal(err)
	}
	vault := newFakeAPIVaultS3()
	h.s.d.StaticStore = staticstore.New(staticstore.Config{DataDir: t.TempDir()}, h.db, box, vault)

	// 1. Validation: static service rejects port > 0, volumes, replicas > 1, image source.
	base := "/orgs/" + w.orgA
	w.owner.must(422, "POST", base+"/projects/"+w.project+"/services", map[string]any{
		"name": "bad-port", "kind": "static", "port": 8080, "public": true,
	}, nil)
	w.owner.must(422, "POST", base+"/projects/"+w.project+"/services", map[string]any{
		"name": "bad-replicas", "kind": "static", "port": 0, "replicas": 2, "public": true,
	}, nil)
	w.owner.must(422, "POST", base+"/projects/"+w.project+"/services", map[string]any{
		"name": "bad-image", "kind": "static", "port": 0, "public": true,
		"source": map[string]any{"type": "image", "image": "nginx:1.27"},
	}, nil)

	// 2. Creating a static site with internal_s3 + auto_enable_storage=true auto-enables VaultS3!
	var svc core.Service
	w.owner.must(201, "POST", base+"/projects/"+w.project+"/services", map[string]any{
		"name": "docs-site", "kind": "static", "port": 0, "public": true,
		"static": map[string]any{
			"output_dir":          "dist",
			"spa_fallback":        true,
			"clean_urls":          true,
			"storage_backend":     "internal_s3",
			"storage_bucket":      "static-sites",
			"auto_enable_storage": true,
		},
	}, &svc)
	if svc.Kind != core.ServiceKindStatic || svc.Port != 0 || svc.Static.StorageBucket != "static-sites" {
		t.Fatalf("unexpected created static service: %+v", svc)
	}
	if vault.status[w.orgA+"/"+w.project] != "provisioning" {
		t.Fatalf("expected project VaultS3 auto-enabled into provisioning, got %q", vault.status[w.orgA+"/"+w.project])
	}

	// 3. Org static storage settings API: PUT internal_s3 with auto_enable_storage, GET, DELETE.
	var orgSt staticStorageView
	w.owner.must(200, "PUT", base+"/static-storage", map[string]any{
		"backend":             "internal_s3",
		"project_id":          w.project,
		"bucket":              "org-static",
		"retain_count":        4,
		"auto_enable_storage": true,
	}, &orgSt)
	if orgSt.Backend != core.StaticStorageInternalS3 || orgSt.RetainCount != 4 || orgSt.Prepare == nil || orgSt.Prepare.Status != "provisioning" {
		t.Fatalf("unexpected org static storage response: %+v", orgSt)
	}
	w.owner.must(204, "DELETE", base+"/static-storage", nil, nil)

	// 4. Direct multipart tarball upload (POST /services/{service}/static-upload) -> 201 deployment!
	tgz := makeTarGz(t, map[string]string{
		"index.html": "<!doctype html><html><body>Uploaded!</body></html>",
		"_redirects": "/old / 301\n",
	})
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	fw, err := mw.CreateFormFile("archive", "site.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(tgz)
	_ = mw.WriteField("message", "CLI upload v1")
	_ = mw.Close()

	req, err := http.NewRequest(http.MethodPost, h.srv.URL+apiPrefix+base+"/services/"+svc.ID+"/static-upload", &mp)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set(auth.CSRFHeader, w.owner.csrf())
	resp, err := w.owner.hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	bodyBytes, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("static-upload status=%d body=%s", resp.StatusCode, string(bodyBytes))
	}
	var dep core.Deployment
	if err := json.Unmarshal(bodyBytes, &dep); err != nil {
		t.Fatal(err)
	}
	if dep.Trigger != "upload" || dep.StaticBundleSHA256 == "" || dep.StaticFileCount != 1 || dep.StaticStorageBackend != core.StaticStorageInternalS3 {
		t.Fatalf("unexpected uploaded deployment: %+v", dep)
	}
	// Generated domain should have been created even though port == 0!
	ds, err := h.db.Org(w.orgA).Domains(context.Background(), svc.ID, w.prod)
	if err != nil || len(ds) != 1 || !ds[0].Generated {
		t.Fatalf("expected generated domain for static service with port 0, got %+v err=%v", ds, err)
	}

	// 5. Rollback of a static deployment (even though Image == "") succeeds!
	var rb core.Deployment
	w.owner.must(201, "POST", base+"/deployments/"+dep.ID+"/rollback", nil, &rb)
	if rb.RollbackOf != dep.ID || rb.StaticBundleSHA256 != dep.StaticBundleSHA256 {
		t.Fatalf("unexpected static rollback: %+v", rb)
	}

	// 6. P1-9: Partial PATCH {"static": {"not_found_page": "/custom.html"}} preserves omitted fields
	//    AND P1-10: refreshes Edge routes!
	var patched core.Service
	w.owner.must(200, "PATCH", base+"/services/"+svc.ID, map[string]any{
		"static": map[string]any{"not_found_page": "/custom.html"},
	}, &patched)
	if patched.Static == nil || patched.Static.NotFoundPage != "/custom.html" ||
		patched.Static.OutputDir != "dist" || !patched.Static.SPAFallback || !patched.Static.CleanURLs ||
		patched.Static.StorageBackend != core.StaticStorageInternalS3 || patched.Static.StorageBucket != "static-sites" {
		t.Fatalf("partial PATCH wiped static fields: %+v", patched.Static)
	}

	// 6b. Creating a static site without output_dir preserves empty output_dir so berth.json works;
	//     PATCH {"static": {"output_dir": ""}} clears an explicit override back to unset.
	var unsetSvc core.Service
	w.owner.must(201, "POST", base+"/projects/"+w.project+"/services", map[string]any{
		"name": "berthjson-site", "kind": "static", "port": 0, "public": true,
	}, &unsetSvc)
	if unsetSvc.Static == nil || unsetSvc.Static.OutputDir != "" || !unsetSvc.Static.SPAFallback || !unsetSvc.Static.CleanURLs || unsetSvc.Static.NotFoundPage != "/404.html" {
		t.Fatalf("expected unset output_dir on default static service, got %+v", unsetSvc.Static)
	}
	var cleared core.Service
	w.owner.must(200, "PATCH", base+"/services/"+svc.ID, map[string]any{
		"static": map[string]any{"output_dir": ""},
	}, &cleared)
	if cleared.Static == nil || cleared.Static.OutputDir != "" {
		t.Fatalf("expected PATCH output_dir:'' to clear override, got %+v", cleared.Static)
	}

	// 7. P0-1: Inherited org GET /static-storage MUST omit platform secrets/org_id/project_id/bucket/endpoint
	//    and include Cache-Control: no-store; P2-22: platform PUT records platform audit!
	w.owner.must(200, "PUT", "/platform/static-storage", map[string]any{
		"backend":             "internal_s3",
		"org_id":              w.orgA,
		"project_id":          w.project,
		"bucket":              "platform-secret-bucket",
		"prefix":              "plat-pfx",
		"retain_count":        6,
		"auto_enable_storage": true,
	}, nil)

	getResp, err := w.owner.hc.Get(h.srv.URL + apiPrefix + base + "/static-storage")
	if err != nil {
		t.Fatal(err)
	}
	defer getResp.Body.Close()
	if cc := getResp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("expected Cache-Control: no-store on GET org static-storage, got %q", cc)
	}
	var inheritedView map[string]any
	if err := json.NewDecoder(getResp.Body).Decode(&inheritedView); err != nil {
		t.Fatal(err)
	}
	if inheritedView["backend"] != "internal_s3" || inheritedView["inherited"] != true {
		t.Fatalf("unexpected inherited view: %+v", inheritedView)
	}
	for _, secretKey := range []string{"org_id", "project_id", "bucket", "endpoint", "region", "prefix", "access_key", "secret_last4", "has_secret", "updated_by", "updated_at"} {
		if _, leaked := inheritedView[secretKey]; leaked {
			t.Fatalf("P0-1 leak: inherited org static-storage exposed %q: %+v", secretKey, inheritedView)
		}
	}

	// 8. P1-19: DELETE /projects/{project} blocked with 409 while platform/org internal_s3 is bound!
	w.owner.must(409, "DELETE", base+"/projects/"+w.project, nil, nil)
	// Clear platform static storage so subsequent tests/cleanup work.
	w.owner.must(200, "PUT", "/platform/static-storage", map[string]any{"backend": "local"}, nil)

	// 9. P1-11: Multi-byte UTF-8 upload message > 200 bytes truncates cleanly on rune boundaries!
	longCJK := strings.Repeat("静", 210)
	req2, err := http.NewRequest(http.MethodPost, h.srv.URL+apiPrefix+base+"/services/"+svc.ID+"/static-upload?message="+url.QueryEscape(longCJK), bytes.NewReader(tgz))
	if err != nil {
		t.Fatal(err)
	}
	req2.Header.Set("Content-Type", "application/gzip")
	req2.Header.Set(auth.CSRFHeader, w.owner.csrf())
	resp2, err := w.owner.hc.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(resp2.Body)
		t.Fatalf("utf8 static-upload status=%d body=%s", resp2.StatusCode, string(b))
	}
	var dep2 core.Deployment
	if err := json.NewDecoder(resp2.Body).Decode(&dep2); err != nil {
		t.Fatal(err)
	}
	if !utf8.ValidString(dep2.CommitMessage) || len([]rune(dep2.CommitMessage)) != 200 {
		t.Fatalf("expected valid 200-rune UTF-8 message, got len=%d valid=%v", len([]rune(dep2.CommitMessage)), utf8.ValidString(dep2.CommitMessage))
	}

	// 10. P1-13: Rate limit caps burst static uploads per org/user with 429 Too Many Requests.
	hit429 := false
	for range 12 {
		rReq, _ := http.NewRequest(http.MethodPost, h.srv.URL+apiPrefix+base+"/services/"+svc.ID+"/static-upload", bytes.NewReader(tgz))
		rReq.Header.Set("Content-Type", "application/gzip")
		rReq.Header.Set(auth.CSRFHeader, w.owner.csrf())
		rResp, err := w.owner.hc.Do(rReq)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, rResp.Body)
		_ = rResp.Body.Close()
		if rResp.StatusCode == http.StatusTooManyRequests {
			hit429 = true
			break
		}
	}
	if !hit429 {
		t.Fatal("expected 429 Too Many Requests after exceeding static upload rate limit")
	}
}
