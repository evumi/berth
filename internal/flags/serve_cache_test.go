package flags

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/evumi/berth/internal/configdoc"
)

type fixedSource struct{ snap Snapshot }

func (s *fixedSource) LookupFlags(*http.Request, string) (string, Snapshot, <-chan struct{}, error) {
	return "env_1", s.snap, nil, nil
}

// largeSnapshot is a document near the per-environment size limit.
func largeSnapshot(tb testing.TB) Snapshot {
	var doc Document
	for i := range MaxFlags {
		f := Flag{Key: fmt.Sprintf("flag_%03d", i), Status: StatusRunning, Percentage: 50, Salt: "salt_salt_1",
			Overrides: map[string]string{}}
		for j := range 40 {
			f.Overrides[fmt.Sprintf("user-%03d-%03d", i, j)] = "treatment"
		}
		doc.Flags = append(doc.Flags, f)
	}
	_, raw, err := Canonical(doc, nil)
	if err != nil {
		tb.Fatal(err)
	}
	return Snapshot{Version: 1, Digest: Digest(raw), Doc: raw}
}

func BenchmarkEvaluateOneFlag(b *testing.B) {
	h := &Handler{Source: &fixedSource{largeSnapshot(b)}}
	token := configdoc.TokenPrefix + strings.Repeat("A", 43)
	b.ReportAllocs()
	for b.Loop() {
		r := httptest.NewRequest(http.MethodPost, "/v1/flags/evaluate", strings.NewReader(`{"subject":"u1","keys":["flag_001"]}`))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			b.Fatal(w.Code, w.Body)
		}
	}
}

// A changed document is read again: the digest, not the environment, keys the parsed copy.
func TestEvaluateFollowsTheSnapshot(t *testing.T) {
	src := &fixedSource{}
	h := &Handler{Source: src}
	for _, status := range []Status{StatusCompleted, StatusOff, StatusCompleted} {
		_, raw, err := Canonical(Document{Flags: []Flag{{Key: "banner", Status: status, Salt: "salt_salt_1"}}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		src.snap = Snapshot{Version: 1, Digest: Digest(raw), Doc: raw}
		for range 2 {
			r := httptest.NewRequest(http.MethodPost, "/v1/flags/evaluate", strings.NewReader(`{"subject":"u1"}`))
			r.Header.Set("Authorization", "Bearer "+configdoc.TokenPrefix+strings.Repeat("A", 43))
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			want := fmt.Sprintf(`"enabled":%t`, status == StatusCompleted)
			if !strings.Contains(w.Body.String(), want) {
				t.Fatalf("status %s: %s, want %s", status, w.Body, want)
			}
		}
	}
}

// Reaching maxParsed must evict only the least recently used environment instead of wiping all 256.
func TestDocumentCacheEvictsLRUInsteadOfWipingAll(t *testing.T) {
	h := &Handler{}
	mkSnap := func(i int) Snapshot {
		_, raw, err := Canonical(Document{Flags: []Flag{{Key: fmt.Sprintf("flag_%d", i), Status: StatusCompleted, Salt: "salt_salt_1"}}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return Snapshot{Version: 1, Digest: Digest(raw), Doc: raw}
	}
	snaps := make([]Snapshot, maxParsed+2)
	for i := range snaps {
		snaps[i] = mkSnap(i)
	}
	for i := range maxParsed {
		if _, err := h.document(fmt.Sprintf("env_%03d", i), snaps[i]); err != nil {
			t.Fatal(err)
		}
	}
	// Touch env_000 so env_001 becomes the least recently used entry.
	if _, err := h.document("env_000", snaps[0]); err != nil {
		t.Fatal(err)
	}
	// Inserting one more environment must evict only env_001, keeping the other 255 warm.
	if _, err := h.document("env_new", snaps[maxParsed]); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	n := len(h.parsed)
	_, has0 := h.parsed["env_000"]
	_, has1 := h.parsed["env_001"]
	_, has2 := h.parsed["env_002"]
	_, hasNew := h.parsed["env_new"]
	h.mu.Unlock()
	if n != maxParsed || !has0 || has1 || !has2 || !hasNew {
		t.Fatalf("cache after +1 insert: len=%d has0=%v has1=%v has2=%v hasNew=%v", n, has0, has1, has2, hasNew)
	}
	// Updating an existing environment at capacity must not wipe or evict any other entry.
	if _, err := h.document("env_000", snaps[maxParsed+1]); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	n = len(h.parsed)
	_, has2 = h.parsed["env_002"]
	h.mu.Unlock()
	if n != maxParsed || !has2 {
		t.Fatalf("cache after in-place update: len=%d has2=%v", n, has2)
	}
}

// GET /v1/flags/{key} must parse JSON at most once on an uncached snapshot (and reuse the parsed
// cache on repeated cached reads).
func TestGetSingleFlagNoDoubleParse(t *testing.T) {
	var parses atomic.Int32
	orig := parseDoc
	parseDoc = func(raw []byte) (Document, error) {
		parses.Add(1)
		return orig(raw)
	}
	t.Cleanup(func() { parseDoc = orig })

	_, raw, err := Canonical(Document{Flags: []Flag{{Key: "banner", Status: StatusCompleted, Salt: "salt_salt_1"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	token := configdoc.TokenPrefix + strings.Repeat("A", 43)

	// Uncached (empty digest): must parse exactly once, never twice.
	src := &fixedSource{snap: Snapshot{Version: 1, Digest: "", Doc: raw}}
	h := &Handler{Source: src}
	r := httptest.NewRequest(http.MethodGet, "/v1/flags/banner", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"key":"banner"`) {
		t.Fatalf("uncached GET /v1/flags/banner = %d %s", w.Code, w.Body)
	}
	if got := parses.Load(); got != 1 {
		t.Fatalf("uncached GET /v1/flags/banner parsed %d times, want 1", got)
	}

	// Cached (with digest): repeated GET /v1/flags/banner parses once total.
	parses.Store(0)
	src.snap = Snapshot{Version: 1, Digest: Digest(raw), Doc: raw}
	for range 5 {
		req := httptest.NewRequest(http.MethodGet, "/v1/flags/banner", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"key":"banner"`) {
			t.Fatalf("cached GET /v1/flags/banner = %d %s", rec.Code, rec.Body)
		}
	}
	if got := parses.Load(); got != 1 {
		t.Fatalf("5 cached GET /v1/flags/banner calls parsed %d times, want 1", got)
	}
}
