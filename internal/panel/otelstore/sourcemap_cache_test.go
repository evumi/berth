package otelstore

import (
	"bytes"
	"compress/gzip"
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

func testSourceMap(source string) []byte {
	return []byte(`{"version":3,"sources":["` + source + `"],"names":[],"mappings":"AAAA"}`)
}

func TestSourceMapCacheSharedAndNeverStale(t *testing.T) {
	ctx := context.Background()
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	put := func(source string) string {
		t.Helper()
		m, err := st.PutSourceMap(ctx, "org_c", "cache-org", "svc_1", "v1", "", "/app.js", "u", testSourceMap(source), now)
		if err != nil {
			t.Fatal(err)
		}
		return m.ID
	}
	lookup := func() *SourceMap {
		t.Helper()
		sm, err := st.LookupSourceMap(ctx, "org_c", "cache-org", "svc_1", []string{"v1"}, "cdn/app.js")
		if err != nil {
			t.Fatal(err)
		}
		return sm
	}

	put("a.ts")
	got := make([]*SourceMap, 16)
	var wg sync.WaitGroup
	for i := range got {
		wg.Go(func() {
			got[i], _ = st.LookupSourceMap(ctx, "org_c", "cache-org", "svc_1", []string{"v1"}, "/app.js")
		})
	}
	wg.Wait()
	for _, sm := range got {
		if sm == nil || sm != got[0] {
			t.Fatal("concurrent lookups did not share one decoded map")
		}
	}
	if lookup() != got[0] {
		t.Fatal("a later lookup decoded the map again")
	}

	// Same clock reading: the replacement must still be told apart.
	id := put("b.ts")
	if sm := lookup(); sm == nil || sm.Sources[0] != "b.ts" {
		t.Fatalf("after re-upload: %+v", sm)
	}
	if err := st.DeleteSourceMap(ctx, "org_c", "cache-org", "svc_1", id); err != nil {
		t.Fatal(err)
	}
	if sm := lookup(); sm != nil {
		t.Fatalf("after delete: %+v", sm)
	}
}

func TestSourceMapCacheByteBudget(t *testing.T) {
	blob := func(names int) []byte {
		return gzipTestBytes(t, []byte(`{"version":3,"sources":["`+strings.Repeat("s", names)+`"],"names":[],"mappings":"AAAA"}`))
	}
	c := newSourceMapCache(10_000)
	fetches := 0
	load := func(row string, size int) {
		t.Helper()
		if _, err := c.load(sourceMapKey{orgID: "o", rowID: row}, func() ([]byte, error) { fetches++; return blob(size), nil }); err != nil {
			t.Fatal(err)
		}
		if c.used > c.max {
			t.Fatalf("cache holds %d of %d bytes", c.used, c.max)
		}
	}
	load("a", 3000)
	load("b", 3000)
	load("a", 3000) // a is now the most recent
	load("c", 3000)
	load("d", 3000) // evicts b
	load("a", 3000)
	if fetches != 4 {
		t.Fatalf("fetches = %d, want 4", fetches)
	}
	load("b", 3000)
	load("huge", 6000)
	load("huge", 6000)
	if fetches != 7 {
		t.Fatalf("fetches = %d, want 7: a map over half the budget is not kept", fetches)
	}
}

func gzipTestBytes(t *testing.T, raw []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}
