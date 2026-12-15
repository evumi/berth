package otelstore

import (
	"context"
	"strings"
	"testing"
	"time"
)

// Sample Source Map v3 mapping generated line 1:
//   genCol 0 -> source 0 ("src/checkout.ts"), origLine 10 (0-based 9), origCol 4, name 0 ("submitOrder")
//   genCol 20 -> source 0 ("src/checkout.ts"), origLine 12 (0-based 11), origCol 8, name 1 ("chargeCard")
// VLQ encoding:
//   [0, 0, 9, 4, 0]  -> A, A, S, I, A  => "AASAA" wait: 9<<1 = 18 = 'S', 4<<1 = 8 = 'I' => "AASIA"
//   [20, 0, 2, 4, 1] -> 20<<1=40=(32|8)=oB? Let's encode precisely via helper in test!
func encodeVLQSegment(fields ...int) string {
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

func sampleSourceMapJSON() []byte {
	// Line 1: genCol 0 -> src 0, line 10 (0-based 9), col 5 (0-based 4), name 0 ("submitOrder")
	//         genCol 42 -> src 0, line 14 (0-based 13, delta +4), col 9 (0-based 8, delta +4), name 1 ("chargeCard")
	mappings := encodeVLQSegment(0, 0, 9, 4, 0) + "," + encodeVLQSegment(42, 0, 4, 4, 1)
	return []byte(`{
		"version": 3,
		"file": "app.a1b2c3.js",
		"sources": ["src/checkout.ts"],
		"names": ["submitOrder", "chargeCard"],
		"mappings": "` + mappings + `",
		"sourcesContent": ["\n\n\n\n\n\n\n\n\n    throw new Error('card declined');\n\n\n\n        chargeCard(order);\n"]
	}`)
}

func TestSourceMapVLQParseAndSymbolicate(t *testing.T) {
	sm, err := ParseSourceMap(sampleSourceMapJSON())
	if err != nil {
		t.Fatalf("ParseSourceMap: %v", err)
	}
	loc, ok := sm.Lookup(1, 45)
	if !ok {
		t.Fatal("expected lookup match")
	}
	if loc.Source != "src/checkout.ts" || loc.Line != 14 || loc.Column != 9 || loc.Name != "chargeCard" {
		t.Fatalf("unexpected location: %+v", loc)
	}
	if !strings.Contains(loc.ContextLine, "chargeCard(order)") {
		t.Fatalf("expected context line, got %q", loc.ContextLine)
	}

	minifiedStack := "TypeError: Cannot read properties of undefined\n    at t (https://shop.example.com/assets/app.a1b2c3.js:1:45)\n    at n (https://shop.example.com/assets/app.a1b2c3.js:1:3)"
	sym, count := SymbolicateStacktrace(minifiedStack, func(filePath string) *SourceMap {
		if filePath == "/assets/app.a1b2c3.js" {
			return sm
		}
		return nil
	})
	if count != 2 {
		t.Fatalf("resolved = %d, want 2", count)
	}
	if !strings.Contains(sym, "at chargeCard (src/checkout.ts:14:9)") || !strings.Contains(sym, "at submitOrder (src/checkout.ts:10:5)") {
		t.Fatalf("unexpected symbolicated stack:\n%s", sym)
	}
}

func TestStoreSourceMapsAndExternalErrors(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

	meta, err := st.PutSourceMap(ctx, "org_a", "orga", "svc_web", "v1.2.3", "dep_1", "/assets/app.a1b2c3.js", "usr_1", sampleSourceMapJSON(), now)
	if err != nil {
		t.Fatalf("PutSourceMap: %v", err)
	}
	if meta.FilePath != "/assets/app.a1b2c3.js" || meta.Release != "v1.2.3" {
		t.Fatalf("unexpected meta: %+v", meta)
	}
	list, err := st.ListSourceMaps(ctx, "org_a", "orga", "svc_web", "v1.2.3")
	if err != nil || len(list) != 1 {
		t.Fatalf("ListSourceMaps: %+v, %v", list, err)
	}
	// Lookup by release and by basename fallback.
	sm, err := st.LookupSourceMap(ctx, "org_a", "orga", "svc_web", []string{"v1.2.3"}, "https://cdn.example.com/static/app.a1b2c3.js")
	if err != nil || sm == nil {
		t.Fatalf("LookupSourceMap basename fallback failed: %v", err)
	}
	// Cross-org isolation: org_b cannot see org_a's source maps.
	other, err := st.ListSourceMaps(ctx, "org_b", "orgb", "svc_web", "v1.2.3")
	if err != nil || len(other) != 0 {
		t.Fatalf("org_b saw org_a sourcemaps: %+v, %v", other, err)
	}

	// External error ingestion flows into QueryErrors with deterministic fingerprinting.
	n, err := st.IngestExternalErrors(ctx, "org_a", "orga", []ExternalErrorInput{
		{
			ProjectID:     "prj_1",
			ServiceID:     "svc_web",
			EnvironmentID: "env_prod",
			DeploymentID:  "dep_1",
			CommitSHA:     "abc1234",
			TimestampMS:   now.UnixMilli(),
			ErrorType:     "TypeError",
			Message:       "Cannot read properties of undefined",
			Stacktrace:    "TypeError: boom\n    at chargeCard (src/checkout.ts:14:9)",
			Route:         "POST /checkout",
			Attributes:    map[string]string{"berth.ingest": "sentry", "release": "v1.2.3"},
		},
	}, now)
	if err != nil || n != 1 {
		t.Fatalf("IngestExternalErrors: n=%d err=%v", n, err)
	}
	issues, err := st.QueryErrors(ctx, "org_a", "orga", ErrorFilter{ServiceID: "svc_web", EnvironmentID: "env_prod"})
	if err != nil || len(issues.Items) != 1 {
		t.Fatalf("QueryErrors: %+v, %v", issues, err)
	}
	if issues.Items[0].Culprit != "src/checkout.ts:chargeCard" {
		t.Fatalf("unexpected culprit: %q", issues.Items[0].Culprit)
	}

	if err := st.DeleteSourceMap(ctx, "org_a", "orga", "svc_web", meta.ID); err != nil {
		t.Fatalf("DeleteSourceMap: %v", err)
	}
	listAfter, _ := st.ListSourceMaps(ctx, "org_a", "orga", "svc_web", "")
	if len(listAfter) != 0 {
		t.Fatalf("expected 0 sourcemaps after delete, got %d", len(listAfter))
	}
}
