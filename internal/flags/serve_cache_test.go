package flags

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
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
