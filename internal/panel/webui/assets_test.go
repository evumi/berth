package webui

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
)

func compressedBytes(t *testing.T, source string) []byte {
	t.Helper()
	var out bytes.Buffer
	writer := gzip.NewWriter(&out)
	if _, err := io.WriteString(writer, source); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestPackedAssets(t *testing.T) {
	const source = "console.log('hello');"
	packed := compressedBytes(t, source)
	h := New(fstest.MapFS{
		"assets/app-hash.js.gz":      {Data: packed},
		"assets/module-hash.wasm.gz": {Data: compressedBytes(t, "\x00asm\x01\x00\x00\x00")},
		"assets/types-hash.json.gz":  {Data: compressedBytes(t, `{"types":"declaration"}`)},
		"favicon.svg":                {Data: []byte("<svg/>")},
	})
	get := func(method, name, accept, etag, byteRange string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, name, nil)
		r.Header.Set("Accept-Encoding", accept)
		r.Header.Set("If-None-Match", etag)
		r.Header.Set("Range", byteRange)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for _, tc := range []struct {
		accept, encoding string
		status           int
	}{
		{"", "", 200}, {"gzip", "gzip", 200}, {"br, gzip", "gzip", 200},
		{"gzip;q=0", "", 200}, {"gzip;q=0, *;q=1", "", 200}, {"*;q=.5", "gzip", 200},
		{"gzip;q=.5, identity;q=1", "", 200}, {"gzip;q=1, identity;q=0", "gzip", 200},
		{"gzip;q=0, identity;q=0", "", 406}, {"*;q=0", "", 406},
		{"gzip;q=invalid", "", 200}, {"gzip;q=NaN", "", 200},
	} {
		t.Run(tc.accept, func(t *testing.T) {
			w := get("GET", "/assets/app-hash.js", tc.accept, "", "")
			if w.Code != tc.status || w.Header().Get("Content-Encoding") != tc.encoding {
				t.Fatalf("status %d encoding %q", w.Code, w.Header().Get("Content-Encoding"))
			}
			if !strings.Contains(w.Header().Get("Vary"), "Accept-Encoding") {
				t.Fatal("missing Vary")
			}
			if w.Code != 200 {
				return
			}
			if !strings.Contains(w.Header().Get("Content-Type"), "javascript") || !strings.Contains(w.Header().Get("Cache-Control"), "immutable") {
				t.Fatalf("headers %v", w.Header())
			}
			body := w.Body.Bytes()
			if tc.encoding == "gzip" {
				if !bytes.Equal(body, packed) {
					t.Fatal("gzip bytes were recompressed")
				}
				var err error
				body, err = inflate(body)
				if err != nil {
					t.Fatal(err)
				}
			}
			if string(body) != source {
				t.Fatalf("body %q", body)
			}
		})
	}
	gz := get("GET", "/assets/app-hash.js", "gzip", "", "")
	identity := get("GET", "/assets/app-hash.js", "", "", "")
	if gz.Header().Get("ETag") == identity.Header().Get("ETag") {
		t.Fatal("representation tags collide")
	}
	for _, accept := range []string{"", "gzip"} {
		first := get("GET", "/assets/app-hash.js", accept, "", "")
		head := get("HEAD", "/assets/app-hash.js", accept, "", "")
		if head.Code != 200 || head.Body.Len() != 0 || head.Header().Get("Content-Length") != first.Header().Get("Content-Length") {
			t.Fatalf("HEAD %v", head)
		}
		cached := get("GET", "/assets/app-hash.js", accept, first.Header().Get("ETag"), "")
		if cached.Code != 304 || cached.Body.Len() != 0 || cached.Header().Get("Vary") == "" {
			t.Fatalf("conditional %v", cached)
		}
		partial := get("GET", "/assets/app-hash.js", accept, "", "bytes=0-3")
		if partial.Code != 206 || !bytes.Equal(partial.Body.Bytes(), first.Body.Bytes()[:4]) {
			t.Fatalf("range %v", partial)
		}
	}
	if w := get("GET", "/assets/app-hash.js", "gzip", identity.Header().Get("ETag"), ""); w.Code != 200 {
		t.Fatal("wrong representation validated")
	}
	for name, want := range map[string]string{"module-hash.wasm": "application/wasm", "types-hash.json": "application/json"} {
		if w := get("GET", "/assets/"+name, "gzip", "", ""); w.Header().Get("Content-Type") != want {
			t.Fatalf("MIME %v", w.Header())
		}
	}
	for _, name := range []string{"/assets/app-hash.js.gz", "/assets/missing.js", "/.keep", "/api/v1/missing"} {
		if w := get("GET", name, "gzip", "", ""); w.Code != 404 {
			t.Fatalf("%s: %d", name, w.Code)
		}
	}
	if w := get("GET", "/favicon.svg", "gzip", "", ""); w.Code != 200 || w.Body.String() != "<svg/>" || w.Header().Get("Content-Encoding") != "" {
		t.Fatalf("raw asset %v", w)
	}
}

func TestPackedShellNonce(t *testing.T) {
	shell := `<html><meta name="berth-csp-nonce" content="__BERTH_CSP_NONCE__"><script>window.boot=1</script></html>`
	h := New(fstest.MapFS{"_shell.html.gz": {Data: compressedBytes(t, shell)}})
	var previous string
	for _, name := range []string{"/", "/o/org_1", "/_shell.html"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", name, nil))
		if w.Code != 200 || strings.Contains(w.Body.String(), "__BERTH_CSP_NONCE__") || w.Body.String() == previous {
			t.Fatalf("shell %v", w)
		}
		if !strings.Contains(w.Header().Get("Content-Security-Policy"), "'nonce-") || !strings.Contains(w.Header().Get("Content-Security-Policy"), "'sha256-") || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
			t.Fatalf("shell headers %v", w.Header())
		}
		previous = w.Body.String()
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/_shell.html.gz", nil))
	if w.Code != 404 {
		t.Fatalf("shell sidecar: %d", w.Code)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("HEAD", "/", nil))
	if w.Code != 200 || w.Body.Len() != 0 {
		t.Fatal("HEAD shell")
	}
}

type countingAssetFS struct {
	fs.FS
	reads atomic.Int32
}

func (f *countingAssetFS) ReadFile(name string) ([]byte, error) {
	f.reads.Add(1)
	return fs.ReadFile(f.FS, name)
}

func (f *countingAssetFS) Stat(name string) (fs.FileInfo, error) { return fs.Stat(f.FS, name) }

func TestAssetMetadataAvoidsRepeatedBodyReads(t *testing.T) {
	source := strings.Repeat(`{"types":"declarations"}`, 350_000)
	fsys := &countingAssetFS{FS: fstest.MapFS{"assets/types.json.gz": {Data: compressedBytes(t, source)}}}
	h := New(fsys).(*handler)
	h.immutableAssets = true
	fsys.reads.Store(0)
	request := func(method, encoding, etag string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/assets/types.json", nil)
		r.Header.Set("Accept-Encoding", encoding)
		r.Header.Set("If-None-Match", etag)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	identity := request("HEAD", "identity", "")
	if identity.Code != 200 || identity.Body.Len() != 0 || identity.Header().Get("Content-Length") != strconv.Itoa(len(source)) {
		t.Fatalf("initial HEAD: %d %v", identity.Code, identity.Header())
	}
	wantTag := fmt.Sprintf(`"%x"`, sha256.Sum256([]byte(source)))
	if identity.Header().Get("ETag") != wantTag {
		t.Fatal("wrong identity validator")
	}
	if fsys.reads.Load() != 1 {
		t.Fatalf("metadata reads = %d", fsys.reads.Load())
	}
	gzipHead := request("HEAD", "gzip", "")
	for range 3 {
		for _, tc := range []struct{ encoding, tag string }{{"identity", wantTag}, {"gzip", gzipHead.Header().Get("ETag")}} {
			for _, method := range []string{"HEAD", "GET"} {
				w := request(method, tc.encoding, "W/"+tc.tag)
				if w.Code != 304 || w.Body.Len() != 0 {
					t.Fatalf("%s cached: %d", method, w.Code)
				}
			}
			if w := request("HEAD", tc.encoding, ""); w.Code != 200 || w.Body.Len() != 0 {
				t.Fatal("warm HEAD")
			}
		}
	}
	if fsys.reads.Load() != 1 {
		t.Fatalf("HEAD/304 reloaded/inflated body: %d reads", fsys.reads.Load())
	}
	for range 2 {
		w := request("GET", "identity", "")
		if w.Code != 200 || w.Body.String() != source {
			t.Fatal("identity body mismatch")
		}
	}
	if fsys.reads.Load() != 3 {
		t.Fatalf("identity body retained across requests: %d reads", fsys.reads.Load())
	}
	for i := range 10 {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", fmt.Sprintf("/assets/missing-%d.json", i), nil))
		if w.Code != 404 {
			t.Fatal("missing asset")
		}
	}
	entries := 0
	h.assets.Range(func(_, _ any) bool { entries++; return true })
	if entries != 1 {
		t.Fatalf("negative cache entries: %d", entries)
	}
}

func TestMutableAssetReplacement(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		for _, encoding := range []string{"identity", "gzip"} {
			t.Run(fmt.Sprintf("compressed=%v/%s", compressed, encoding), func(t *testing.T) {
				fsys := fstest.MapFS{}
				counted := &countingAssetFS{FS: fsys}
				h := New(counted).(*handler)
				name := "favicon.svg"
				stored := name
				if compressed {
					stored += ".gz"
				}
				request := func(method, tag string) *httptest.ResponseRecorder {
					r := httptest.NewRequest(method, "/"+name, nil)
					r.Header.Set("Accept-Encoding", encoding)
					r.Header.Set("If-None-Match", tag)
					w := httptest.NewRecorder()
					h.ServeHTTP(w, r)
					return w
				}
				var oldTag string
				for _, source := range []string{"<svg>original</svg>", "<svg>replacement with a longer body</svg>", "<svg/>"} {
					data := []byte(source)
					if compressed {
						data = compressedBytes(t, source)
					}
					fsys[stored] = &fstest.MapFile{Data: data}
					before := counted.reads.Load()
					w := request("GET", oldTag)
					if counted.reads.Load() != before+1 {
						t.Fatal("metadata and body did not use a single snapshot")
					}
					body := w.Body.Bytes()
					if w.Code != 200 || w.Header().Get("Content-Length") != strconv.Itoa(len(body)) {
						t.Fatalf("replacement: %d %v, body length %d", w.Code, w.Header(), len(body))
					}
					if w.Header().Get("Content-Encoding") == "gzip" {
						var err error
						body, err = inflate(body)
						if err != nil {
							t.Fatal(err)
						}
					}
					if string(body) != source || w.Header().Get("ETag") == oldTag {
						t.Fatal("stale representation after replacement")
					}
					oldTag = w.Header().Get("ETag")
					if cached := request("GET", oldTag); cached.Code != 304 || cached.Body.Len() != 0 {
						t.Fatal("current representation not validated")
					}
					if head := request("HEAD", ""); head.Code != 200 || head.Body.Len() != 0 || head.Header().Get("Content-Length") != w.Header().Get("Content-Length") {
						t.Fatal("HEAD does not match current representation")
					}
				}
				delete(fsys, stored)
				if missing := request("GET", oldTag); missing.Code != 404 {
					t.Fatalf("deleted asset: %d", missing.Code)
				}
				h.assets.Range(func(_, _ any) bool { t.Error("mutable asset retained in cache"); return true })
			})
		}
	}
}

func TestCorruptAssetMetadataFailsBeforeHeaders(t *testing.T) {
	h := New(fstest.MapFS{"assets/broken.json.gz": {Data: []byte("invalid gzip")}})
	for _, method := range []string{"HEAD", "GET"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, "/assets/broken.json", nil)
		r.Header.Set("Accept-Encoding", "gzip")
		h.ServeHTTP(w, r)
		if w.Code != 500 || w.Header().Get("Content-Encoding") != "" || w.Header().Get("ETag") != "" {
			t.Fatalf("invalid asset %d %v", w.Code, w.Header())
		}
	}
}

func TestPackedDocsFilesKeepTheirTypes(t *testing.T) {
	h := New(fstest.MapFS{
		"docs/cli/install.md.gz": {Data: compressedBytes(t, "# Install\n")},
		"llms.txt.gz":            {Data: compressedBytes(t, "# Berth\n")},
		"docs/commands.json.gz":  {Data: compressedBytes(t, `{"total":1}`)},
	})
	for name, want := range map[string]string{
		"/docs/cli/install.md": "text/markdown; charset=utf-8",
		"/llms.txt":            "text/plain; charset=utf-8",
		"/docs/commands.json":  "application/json",
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", name, nil))
		if w.Code != 200 || w.Header().Get("Content-Type") != want {
			t.Errorf("%s: status %d, type %q, want %q", name, w.Code, w.Header().Get("Content-Type"), want)
		}
		if w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: missing nosniff", name)
		}
	}
}
