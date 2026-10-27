package api

import (
	"bytes"
	"context"
	"io"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/objectstorage"
)

type storageTransferFake struct {
	ObjectStorage
	mu                sync.Mutex
	org, project, env string
	object            objectstorage.Object
	data              []byte
}

func (f *storageTransferFake) Upload(_ context.Context, org, project, env, bucket string, o objectstorage.Object, r io.Reader, overwrite bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if org != f.org || project != f.project || env != f.env || bucket != "assets" {
		return core.ErrNotFound
	}
	if f.data != nil && !overwrite {
		return &objectstorage.Error{Status: 409, Code: "conflict", Message: "Already exists"}
	}
	data, err := io.ReadAll(r)
	if err == nil {
		f.object, f.data = o, data
	}
	return err
}
func (f *storageTransferFake) OpenObject(_ context.Context, org, project, env, bucket, key string) (objectstorage.Object, io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if org != f.org || project != f.project || env != f.env || bucket != "assets" || key != f.object.Key {
		return objectstorage.Object{}, nil, core.ErrNotFound
	}
	return f.object, io.NopCloser(bytes.NewReader(f.data)), nil
}

func TestStorageContentTransport(t *testing.T) {
	f := &storageTransferFake{}
	h := newHarness(t, func(d *Deps) { d.ObjectStorage = f })
	w := setupWorld(t, h)
	f.org, f.project, f.env = w.orgA, w.project, w.prod
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/storage/buckets/assets/objects/content"
	key := "目录/中文 + #?%.svg"
	endpoint := base + "?environment=" + w.prod + "&key=" + url.QueryEscape(key)
	transfer := func(c *client, method, endpoint, kind string, data []byte, size int64) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, h.srv.URL+"/api/v1"+endpoint, bytes.NewReader(data))
		r.ContentLength = size
		r.Header.Set("Content-Type", kind)
		if !c.noCSRF {
			r.Header.Set(auth.CSRFHeader, c.csrf())
		}
		for _, cookie := range c.hc.Jar.Cookies(r.URL) {
			r.AddCookie(cookie)
		}
		rr := httptest.NewRecorder()
		h.srv.Config.Handler.ServeHTTP(rr, r)
		return rr
	}
	data := []byte("<svg><script>throw 'untrusted'</script></svg>\x00\xff")
	r := transfer(w.owner, "PUT", endpoint, "image/svg+xml", data, int64(len(data)))
	if r.Code != 204 {
		t.Fatalf("upload: %d %s", r.Code, r.Body.String())
	}
	for _, preview := range []string{"false", "true"} {
		r = transfer(w.owner, "GET", endpoint+"&preview="+preview, "", nil, 0)
		if r.Code != 200 || !bytes.Equal(r.Body.Bytes(), data) {
			t.Fatalf("download: %d", r.Code)
		}
		if r.Header().Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(r.Header().Get("Content-Disposition"), "attachment;") || r.Header().Get("Content-Security-Policy") != "default-src 'none'; sandbox" || r.Header().Get("X-Content-Type-Options") != "nosniff" || r.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unsafe tenant content headers: %v", r.Header())
		}
	}
	if r = transfer(w.owner, "PUT", endpoint, "text/plain", data, int64(len(data))); r.Code != 409 {
		t.Fatalf("overwrite guard: %d", r.Code)
	}
	for _, kind := range []string{"text/html", "image/png"} {
		r = transfer(w.owner, "PUT", endpoint+"&overwrite=true", kind, data, int64(len(data)))
		if r.Code != 204 {
			t.Fatal(r.Code)
		}
		r = transfer(w.owner, "GET", endpoint+"&preview=true", "", nil, 0)
		want := "application/octet-stream"
		if kind == "image/png" {
			want = kind
		}
		if r.Header().Get("Content-Type") != want {
			t.Fatalf("preview MIME: %q", r.Header().Get("Content-Type"))
		}
	}
	for _, size := range []int64{-1, objectstorage.MaxUploadSize + 1} {
		if r = transfer(w.owner, "PUT", endpoint, "", nil, size); r.Code != 413 {
			t.Fatalf("size guard: %d", r.Code)
		}
	}
	if r = transfer(w.owner, "PUT", endpoint+"&overwrite=oops", "", nil, 0); r.Code != 422 {
		t.Fatalf("invalid overwrite: %d", r.Code)
	}
	w.owner.noCSRF = true
	if r = transfer(w.owner, "PUT", endpoint, "", nil, 0); r.Code != 403 {
		t.Fatalf("missing CSRF: %d", r.Code)
	}
	w.owner.noCSRF = false
	viewerUser := h.createUser("transfer-viewer@example.test", "transfer-viewer-test-password")
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": viewerUser.Email, "role": "viewer"}, nil)
	viewer := h.login(viewerUser.Email, "transfer-viewer-test-password")
	var other core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other storage org"}, &other)
	for _, method := range []string{"GET", "PUT"} {
		if r = transfer(viewer, method, endpoint, "", nil, 0); r.Code != 403 {
			t.Fatalf("viewer %s: %d", method, r.Code)
		}
		for _, wrong := range []string{strings.Replace(endpoint, w.orgA, other.ID, 1), strings.Replace(endpoint, w.project, "missing-project", 1), strings.Replace(endpoint, w.prod, w.preview, 1), strings.Replace(endpoint, "/assets/", "/other-bucket/", 1)} {
			if r = transfer(w.owner, method, wrong, "", nil, 0); r.Code != 404 {
				t.Fatalf("scoped %s: %d", method, r.Code)
			}
		}
	}
}
