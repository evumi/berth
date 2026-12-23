package ghrunner_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/panel/ghrunner"
)

type budgetEnv struct {
	t     *testing.T
	dir   string
	now   time.Time
	cache *ghrunner.CacheProxy
}

func newBudgetEnv(t *testing.T, limit int64) *budgetEnv {
	t.Helper()
	e := &budgetEnv{t: t, dir: t.TempDir(), now: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)}
	e.open()
	e.cache.SetMaxTotalBytes(limit)
	return e
}

func (e *budgetEnv) open() {
	cp, err := ghrunner.NewCacheProxy(e.dir, []byte("cache-budget-test-key-32-bytes!!"), func() time.Time { return e.now })
	if err != nil {
		e.t.Fatal(err)
	}
	e.cache = cp
}

func (e *budgetEnv) do(org, method, path string, body io.Reader, contentRange string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, body)
	req.Header.Set("Authorization", "Bearer "+e.cache.MintToken(org, 1, false, e.now.Add(time.Hour)))
	if contentRange != "" {
		req.Header.Set("Content-Range", contentRange)
	}
	rec := httptest.NewRecorder()
	e.cache.ServeHTTP(rec, req)
	return rec
}

func (e *budgetEnv) reserve(org, key string, size int64) (int64, int) {
	rec := e.do(org, http.MethodPost, "/_apis/artifactcache/caches",
		strings.NewReader(fmt.Sprintf(`{"key":%q,"version":"v","cacheSize":%d}`, key, size)), "")
	var out struct {
		CacheID int64 `json:"cacheId"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out.CacheID, rec.Code
}

func (e *budgetEnv) mustReserve(org, key string, size int64) int64 {
	e.t.Helper()
	id, code := e.reserve(org, key, size)
	if code != http.StatusCreated {
		e.t.Fatalf("reserve %s/%s: %d", org, key, code)
	}
	return id
}

func (e *budgetEnv) patch(org string, id int64, body io.Reader, contentRange string) int {
	return e.do(org, http.MethodPatch, "/_apis/artifactcache/caches/"+strconv.FormatInt(id, 10), body, contentRange).Code
}

func (e *budgetEnv) commit(org string, id int64) int {
	return e.do(org, http.MethodPost, "/_apis/artifactcache/caches/"+strconv.FormatInt(id, 10), strings.NewReader(`{}`), "").Code
}

func (e *budgetEnv) stored(org string, id int64) bool {
	return e.do(org, http.MethodGet, "/blobs/"+strconv.FormatInt(id, 10), nil, "").Code == http.StatusOK
}

func (e *budgetEnv) put(org, key string, size int) int64 {
	e.t.Helper()
	id := e.mustReserve(org, key, int64(size))
	if code := e.patch(org, id, strings.NewReader(strings.Repeat("a", size)), ""); code != http.StatusNoContent {
		e.t.Fatalf("upload %s: %d", key, code)
	}
	if code := e.commit(org, id); code != http.StatusNoContent {
		e.t.Fatalf("commit %s: %d", key, code)
	}
	return id
}

func (e *budgetEnv) diskBytes() int64 {
	e.t.Helper()
	files, err := filepath.Glob(filepath.Join(e.dir, "cache-*.bin"))
	if err != nil {
		e.t.Fatal(err)
	}
	var n int64
	for _, f := range files {
		st, err := os.Stat(f)
		if err != nil {
			e.t.Fatal(err)
		}
		n += st.Size()
	}
	return n
}

// failingBody yields n bytes and then an error, like a dropped connection.
type failingBody struct{ n int }

func (b *failingBody) Read(p []byte) (int, error) {
	if b.n == 0 {
		return 0, errors.New("connection reset")
	}
	n := min(b.n, len(p))
	b.n -= n
	return n, nil
}

const kib = 1 << 10

func TestCacheProxyUncommittedUploadsStayWithinBudget(t *testing.T) {
	cases := []struct {
		name     string
		declared int64
		ranged   bool
	}{
		{name: "undeclared appends"},
		{name: "declared", declared: 200 * kib},
		{name: "understated size", declared: 1},
		{name: "ranged", ranged: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newBudgetEnv(t, 1024*kib)
			refused := 0
			for i := range 20 {
				org := fmt.Sprintf("org_%d", i%4)
				id, code := e.reserve(org, fmt.Sprint(i), tc.declared)
				if code == http.StatusCreated {
					cr := ""
					if tc.ranged {
						cr = fmt.Sprintf("bytes 0-%d/*", 200*kib-1)
					}
					code = e.patch(org, id, strings.NewReader(strings.Repeat("a", 200*kib)), cr)
				}
				switch code {
				case http.StatusNoContent:
				case http.StatusInsufficientStorage:
					refused++
				default:
					t.Fatalf("upload %d: %d", i, code)
				}
			}
			if refused == 0 || e.diskBytes() > 1024*kib {
				t.Fatalf("refused=%d disk=%d, budget %d", refused, e.diskBytes(), 1024*kib)
			}
		})
	}
}

// Declared sizes alone exercise the shares, which only matter above 2 GiB.
func TestCacheProxyUncommittedShares(t *testing.T) {
	const artifact = 512 << 20
	e := newBudgetEnv(t, 16<<30) // org share 4 GiB, all uploads 8 GiB
	kept := e.put("org_other", "kept", 10)
	for _, org := range []string{"org_a", "org_b"} {
		for i := range 8 {
			e.mustReserve(org, fmt.Sprint(i), artifact)
		}
		if _, code := e.reserve(org, "over", artifact); code != http.StatusInsufficientStorage {
			t.Fatalf("%s past its share: %d", org, code)
		}
	}
	if _, code := e.reserve("org_c", "over", artifact); code != http.StatusInsufficientStorage {
		t.Fatalf("past the share of all uploads: %d", code)
	}
	if !e.stored("org_other", kept) {
		t.Fatal("committed entry lost to reservations")
	}
}

// seed writes an index of n empty committed entries, IDs from first, older ones first.
func (e *budgetEnv) seed(first int, n int, org string) []string {
	e.t.Helper()
	var entries []string
	for i := range n {
		id := first + i
		at := e.now.Add(time.Duration(i-n) * time.Second).Format(time.RFC3339Nano)
		if err := os.WriteFile(filepath.Join(e.dir, fmt.Sprintf("cache-%d.bin", id)), nil, 0o600); err != nil {
			e.t.Fatal(err)
		}
		entries = append(entries, fmt.Sprintf(`{"id":%d,"org_id":%q,"repo_id":1,"key":"k%d","version":"v","committed":true,"created_at":%q,"last_accessed_at":%q}`, id, org, id, at, at))
	}
	return entries
}

// Empty entries cost no bytes but every request scans them and every commit writes them.
func TestCacheProxyEntriesPerOrgAreCapped(t *testing.T) {
	e := newBudgetEnv(t, 1024*kib)
	entries := append(e.seed(1, 1002, "org_a"), e.seed(5000, 3, "org_b")...)
	if err := os.WriteFile(filepath.Join(e.dir, "index.json"), []byte(`{"version":1,"entries":[`+strings.Join(entries, ",")+`]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	e.open() // an index from before the cap is trimmed on load
	count := func() int {
		files, err := filepath.Glob(filepath.Join(e.dir, "cache-*.bin"))
		if err != nil {
			t.Fatal(err)
		}
		return len(files)
	}
	if n := count(); n != 1003 || e.stored("org_a", 1) || e.stored("org_a", 2) || !e.stored("org_b", 5000) {
		t.Fatalf("%d entries after load, want the two oldest of org_a dropped", n)
	}
	// Entry 3 was just read, so entry 4 is now the least recently used.
	e.now = e.now.Add(time.Minute)
	if !e.stored("org_a", 3) {
		t.Fatal("entry 3 missing")
	}
	e.now = e.now.Add(time.Minute)
	added := e.put("org_a", "new", 0)
	if n := count(); n != 1003 || e.stored("org_a", 4) || !e.stored("org_a", 3) || !e.stored("org_a", added) || !e.stored("org_b", 5000) {
		t.Fatalf("%d entries after a commit, want entry 4 dropped", n)
	}
	e.open()
	if n := count(); n != 1003 || !e.stored("org_a", added) {
		t.Fatalf("%d entries after restart", n)
	}
}

func TestCacheProxyOpenReservationLimit(t *testing.T) {
	e := newBudgetEnv(t, 1024*kib)
	var first int64
	for i := range 32 {
		id := e.mustReserve("org_a", fmt.Sprint(i), 0)
		if i == 0 {
			first = id
		}
	}
	if _, code := e.reserve("org_a", "more", 0); code != http.StatusTooManyRequests {
		t.Fatalf("33rd reservation: %d", code)
	}
	e.mustReserve("org_b", "other", 0)
	if code := e.commit("org_a", first); code != http.StatusNoContent {
		t.Fatalf("commit: %d", code)
	}
	e.mustReserve("org_a", "after-commit", 0)
	e.now = e.now.Add(2 * time.Hour)
	e.cache.Sweep()
	for i := range 32 {
		e.mustReserve("org_a", "after-sweep-"+fmt.Sprint(i), 0)
	}
}

func TestCacheProxyEvictsCommittedToMakeRoom(t *testing.T) {
	e := newBudgetEnv(t, 100*kib)
	old := e.put("org_a", "old", 40*kib)
	e.now = e.now.Add(time.Minute)
	recent := e.put("org_b", "recent", 40*kib)
	e.mustReserve("org_c", "new", 50*kib)
	if e.stored("org_a", old) || !e.stored("org_b", recent) {
		t.Fatal("want only the least recently used entry evicted")
	}
}

func TestCacheProxyFailedUploadsReturnTheirBytes(t *testing.T) {
	cases := []struct {
		name string
		body func() io.Reader
		rng  string
		code int
	}{
		{"dropped append", func() io.Reader { return &failingBody{n: 80 * kib} }, "", http.StatusBadRequest},
		{"dropped chunk", func() io.Reader { return &failingBody{n: 80 * kib} }, "bytes 0-92159/*", http.StatusBadRequest},
		{"body past its range", func() io.Reader { return strings.NewReader(strings.Repeat("a", 90*kib)) }, "bytes 0-81919/*", http.StatusRequestEntityTooLarge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newBudgetEnv(t, 100*kib)
			id := e.mustReserve("org_a", "k", 0)
			if code := e.patch("org_a", id, tc.body(), tc.rng); code != tc.code {
				t.Fatalf("upload: %d, want %d", code, tc.code)
			}
			if n := e.diskBytes(); n != 0 {
				t.Fatalf("%d bytes left on disk", n)
			}
			e.put("org_a", "next", 100*kib)
		})
	}
}

// actions/cache sends chunks of one entry in parallel and out of order.
func TestCacheProxyParallelChunksCountedOnce(t *testing.T) {
	const chunk, chunks = 100 * kib, 8
	for _, declared := range []int64{0, chunk * chunks} {
		t.Run(fmt.Sprint("declared ", declared), func(t *testing.T) {
			e := newBudgetEnv(t, chunk*chunks) // no room to count anything twice
			id := e.mustReserve("org_a", "k", declared)
			var wg sync.WaitGroup
			for i := chunks - 1; i >= 0; i-- {
				for range 2 { // a retried chunk overlaps its original
					wg.Add(1)
					go func() {
						defer wg.Done()
						rng := fmt.Sprintf("bytes %d-%d/*", i*chunk, (i+1)*chunk-1)
						body := strings.NewReader(strings.Repeat(string(rune('a'+i)), chunk))
						if code := e.patch("org_a", id, body, rng); code != http.StatusNoContent {
							t.Errorf("chunk %d: %d", i, code)
						}
					}()
				}
			}
			wg.Wait()
			if code := e.commit("org_a", id); code != http.StatusNoContent {
				t.Fatalf("commit: %d", code)
			}
			got := e.do("org_a", http.MethodGet, "/blobs/"+strconv.FormatInt(id, 10), nil, "").Body.String()
			var want strings.Builder
			for i := range chunks {
				want.WriteString(strings.Repeat(string(rune('a'+i)), chunk))
			}
			if got != want.String() {
				t.Fatalf("blob corrupted, len %d", len(got))
			}
		})
	}
}

func TestCacheProxySparseRangeCountsAsClaimed(t *testing.T) {
	e := newBudgetEnv(t, 100*kib)
	id := e.mustReserve("org_a", "far", 0)
	if code := e.patch("org_a", id, strings.NewReader("x"), "bytes 90000-90000/*"); code != http.StatusNoContent {
		t.Fatalf("sparse chunk: %d", code)
	}
	if _, code := e.reserve("org_b", "k", 50*kib); code != http.StatusInsufficientStorage {
		t.Fatalf("reserve beside a sparse claim: %d", code)
	}
	huge := e.mustReserve("org_b", "huge", 0)
	if code := e.patch("org_b", huge, strings.NewReader("x"), "bytes 9223372036854775807-9223372036854775807/*"); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("overflowing range: %d", code)
	}
}

// blockedBody hands over one byte, then waits until released.
type blockedBody struct {
	started, release chan struct{}
	sent             bool
}

func (b *blockedBody) Read(p []byte) (int, error) {
	if !b.sent {
		b.sent, p[0] = true, 'a'
		return 1, nil
	}
	close(b.started)
	<-b.release
	return 0, io.EOF
}

func TestCacheProxyCommitWaitsForUploads(t *testing.T) {
	e := newBudgetEnv(t, 100*kib)
	id := e.mustReserve("org_a", "k", 0)
	body := &blockedBody{started: make(chan struct{}), release: make(chan struct{})}
	done := make(chan int)
	go func() { done <- e.patch("org_a", id, body, "") }()
	<-body.started
	if code := e.commit("org_a", id); code != http.StatusConflict {
		t.Fatalf("commit during upload: %d", code)
	}
	close(body.release)
	if code := <-done; code != http.StatusNoContent {
		t.Fatalf("upload: %d", code)
	}
	if code := e.commit("org_a", id); code != http.StatusNoContent {
		t.Fatalf("commit: %d", code)
	}
}

func TestCacheProxyRestartDropsUnindexedBlobs(t *testing.T) {
	e := newBudgetEnv(t, 100*kib)
	kept := e.put("org_a", "kept", 10)
	left := e.mustReserve("org_a", "left", 0)
	if code := e.patch("org_a", left, strings.NewReader("partial"), ""); code != http.StatusNoContent {
		t.Fatalf("upload: %d", code)
	}
	e.open()
	if n := e.diskBytes(); n != 10 || !e.stored("org_a", kept) {
		t.Fatalf("disk=%d after restart, want the committed 10", n)
	}
	// The restored entry counts against the budget again.
	e.cache.SetMaxTotalBytes(100 * kib)
	e.mustReserve("org_a", "full", 100*kib)
	if e.stored("org_a", kept) {
		t.Fatal("restored entry was not counted")
	}
}

// A runner outlives a restart of the panel, and so does what its cache token may do.
func TestCacheProxyRemembersDemotedRunners(t *testing.T) {
	dir, now := t.TempDir(), time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	open := func() *ghrunner.CacheProxy {
		t.Helper()
		c, err := ghrunner.NewCacheProxy(dir, []byte("key"), func() time.Time { return now })
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := open()
	token := func(lease string) string { return c.MintRunnerToken("org_a", 1, lease, false, now.Add(5*time.Hour)) }
	taken, other := token("mls_taken"), token("mls_other")
	c.Demote("mls_taken")
	// Fail-closed promoted runner token also survives a panel restart.
	roTok := c.MintRunnerToken("org_a", 1, "mls_promoted", true, now.Add(5*time.Hour))
	if code := reserveCache(c, roTok, "before-promote"); code != http.StatusForbidden {
		t.Fatalf("unpromoted runner token: %d, want 403", code)
	}
	c.Promote("mls_promoted")
	c = open()
	if code := reserveCache(c, taken, "a"); code != http.StatusForbidden {
		t.Errorf("the demoted runner after a restart: %d", code)
	}
	if code := reserveCache(c, other, "b"); code != http.StatusCreated {
		t.Errorf("another runner: %d", code)
	}
	if code := reserveCache(c, roTok, "after-restart"); code != http.StatusCreated {
		t.Errorf("the promoted runner after a restart: %d, want 201", code)
	}
	now = now.Add(8 * time.Hour) // every token made before the demotion has expired
	c = open()
	c.Demote("mls_next")
	raw, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil || !strings.Contains(string(raw), "mls_next") || strings.Contains(string(raw), "mls_taken") || strings.Contains(string(raw), "mls_promoted") {
		t.Errorf("index %s, %v", raw, err)
	}
}

// blockingResponseWriter stalls after the first Write until release is closed.
type blockingResponseWriter struct {
	hdr     http.Header
	code    int
	started chan struct{}
	release chan struct{}
	once    sync.Once
	n       int
}

func (w *blockingResponseWriter) Header() http.Header {
	if w.hdr == nil {
		w.hdr = http.Header{}
	}
	return w.hdr
}

func (w *blockingResponseWriter) WriteHeader(code int) { w.code = code }

func (w *blockingResponseWriter) Write(p []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	w.once.Do(func() {
		close(w.started)
		<-w.release
	})
	w.n += len(p)
	return len(p), nil
}

// Streaming downloads and slow HTTP error writes during upload must never hold c.mu.Lock()
// or block concurrent cache operations (lookup, reserve, upload, download).
func TestCacheProxyConcurrentStreamingDoesNotBlockOtherOps(t *testing.T) {
	e := newBudgetEnv(t, 4*1024*kib)
	// Put a 256 KiB blob (4x 64 KiB read chunks).
	id := e.put("org_a", "big", 256*kib)

	// 1. Start a streaming download whose client stalls on Write.
	dlWriter := &blockingResponseWriter{started: make(chan struct{}), release: make(chan struct{})}
	dlDone := make(chan struct{})
	go func() {
		defer close(dlDone)
		req := httptest.NewRequest(http.MethodGet, "/blobs/"+strconv.FormatInt(id, 10), nil)
		req.Header.Set("Authorization", "Bearer "+e.cache.MintToken("org_a", 1, true, e.now.Add(time.Hour)))
		e.cache.ServeHTTP(dlWriter, req)
	}()
	<-dlWriter.started

	// While the streaming download is stalled, other cache ops must finish immediately without blocking!
	opsDone := make(chan struct{})
	go func() {
		defer close(opsDone)
		rec := e.do("org_a", http.MethodGet, "/_apis/artifactcache/cache?keys=big&version=v", nil, "")
		if rec.Code != http.StatusOK {
			t.Errorf("concurrent lookup during streaming download = %d", rec.Code)
		}
		// Upload a multi-chunk ranged blob (256 KiB) concurrently.
		id2 := e.mustReserve("org_b", "other", 256*kib)
		if code := e.patch("org_b", id2, strings.NewReader(strings.Repeat("b", 256*kib)), fmt.Sprintf("bytes 0-%d/*", 256*kib-1)); code != http.StatusNoContent {
			t.Errorf("concurrent upload during streaming download = %d", code)
		}
		if code := e.commit("org_b", id2); code != http.StatusNoContent {
			t.Errorf("concurrent commit during streaming download = %d", code)
		}
	}()
	select {
	case <-opsDone:
	case <-time.After(3 * time.Second):
		close(dlWriter.release)
		t.Fatal("concurrent cache ops blocked behind streaming download")
	}
	close(dlWriter.release)
	<-dlDone
	if dlWriter.n != 256*kib {
		t.Fatalf("download wrote %d bytes, want %d", dlWriter.n, 256*kib)
	}

	// 2. A stalled HTTP 507 error response during upload must NOT hold c.mu.Lock() either.
	e2 := newBudgetEnv(t, 128*kib)
	e2.put("org_a", "fill", 100*kib)
	overID := e2.mustReserve("org_b", "over", 0)
	errWriter := &blockingResponseWriter{started: make(chan struct{}), release: make(chan struct{})}
	errDone := make(chan struct{})
	go func() {
		defer close(errDone)
		// Body > 128 KiB total budget triggers 507 inside handleUpload; Write blocks until released.
		req := httptest.NewRequest(http.MethodPatch, "/_apis/artifactcache/caches/"+strconv.FormatInt(overID, 10),
			strings.NewReader(strings.Repeat("x", 200*kib)))
		req.Header.Set("Authorization", "Bearer "+e2.cache.MintToken("org_b", 1, false, e2.now.Add(time.Hour)))
		e2.cache.ServeHTTP(errWriter, req)
	}()
	<-errWriter.started

	lookupDone := make(chan int, 1)
	go func() {
		lookupDone <- e2.do("org_a", http.MethodGet, "/_apis/artifactcache/cache?keys=fill&version=v", nil, "").Code
	}()
	select {
	case code := <-lookupDone:
		if code != http.StatusOK && code != http.StatusNoContent {
			t.Fatalf("concurrent lookup during stalled 507 write = %d", code)
		}
	case <-time.After(3 * time.Second):
		close(errWriter.release)
		t.Fatal("c.mu was held while writing 507 HTTP error response")
	}
	close(errWriter.release)
	<-errDone
	if errWriter.code != http.StatusInsufficientStorage {
		t.Fatalf("expected 507 on budget overflow, got %d", errWriter.code)
	}
}
