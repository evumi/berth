package wafengine

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/wafwire"
)

func BenchmarkWAFEnginePendingInspect(b *testing.B) {
	e := New("bench", 4)
	defer e.Close()
	e.maxPending = 1024

	p := testProfile()
	p.ResponseHeaders = true
	if _, err := e.Configure(context.Background(), []core.WAFProfile{p}); err != nil {
		b.Fatal(err)
	}

	baseReq := wafwire.Request{
		ProfileID: p.ID,
		Method:    "GET",
		URI:       "/api/items?page=2",
		Protocol:  "HTTP/1.1",
		Host:      "example.com",
		ClientIP:  "203.0.113.10",
		Headers: http.Header{
			"User-Agent": {"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36"},
			"Accept":     {"application/json"},
		},
	}

	// Populate 500 pending response transactions.
	for i := 0; i < 500; i++ {
		req := baseReq
		req.Transaction = fmt.Sprintf("%064x", i+1)
		if _, err := e.Inspect(context.Background(), req); err != nil {
			b.Fatalf("prepopulate %d: %v", i, err)
		}
	}

	ctx := context.Background()
	respHeaders := http.Header{"Content-Type": {"application/json"}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tok := fmt.Sprintf("f%063x", i+1)
		req := baseReq
		req.Transaction = tok
		if _, err := e.Inspect(ctx, req); err != nil {
			b.Fatalf("Inspect: %v", err)
		}
		if _, err := e.InspectResponse(ctx, wafwire.Response{
			Transaction: tok,
			ProfileID:   p.ID,
			Status:      200,
			Protocol:    "HTTP/1.1",
			Headers:     respHeaders,
		}); err != nil {
			b.Fatalf("InspectResponse: %v", err)
		}
	}
}
