package logdrains

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"
)

type discardRoundTripper struct{}

func (discardRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_, _ = io.Copy(io.Discard, req.Body)
		_ = req.Body.Close()
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/x-protobuf"}},
		Body:       io.NopCloser(bytes.NewReader(nil)),
	}, nil
}

func BenchmarkLogDrainsGzipBatch(b *testing.B) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	res := resource{
		OrgID:           "org_a",
		ProjectID:       "prj_a",
		ProjectName:     "shop",
		EnvironmentID:   "env_prod",
		EnvironmentName: "production",
		ServiceID:       "svc_api",
		ServiceName:     "shop-api",
		DeploymentID:    "dep_1234",
		InstanceID:      "ins_1234",
		NodeID:          "nod_1",
	}
	recs := make([]*record, 200)
	for i := range recs {
		recs[i] = &record{
			res:      res,
			at:       now.Add(time.Duration(i) * time.Millisecond),
			observed: now.Add(time.Duration(i) * time.Millisecond),
			line:     fmt.Sprintf(`{"ts":"2026-12-01T12:00:00Z","level":"info","msg":"handled HTTP request","method":"GET","path":"/api/v1/orders/%d","status":200,"duration_ms":14.2,"trace_id":"%032x","span_id":"%016x","customer_id":"cus_%d"}`, i, i+1, i+1, i),
		}
	}

	b.Run("BuildRequest200JSON", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			req := buildRequest(recs, "v1.0.0")
			if len(req.ResourceLogs) != 1 {
				b.Fatalf("unexpected ResourceLogs: %d", len(req.ResourceLogs))
			}
		}
	})

	req := buildRequest(recs, "v1.0.0")
	sender := &httpSender{
		url:     "https://logs.example.test/v1/logs",
		headers: map[string]string{"Authorization": "Bearer test-token"},
		client:  &http.Client{Transport: discardRoundTripper{}},
	}
	ctx := context.Background()

	b.Run("HTTPSendGzip200", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := sender.send(ctx, req); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("EndToEnd200", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			r := buildRequest(recs, "v1.0.0")
			if _, err := sender.send(ctx, r); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func TestLogDrainsJSONMetaAndGzipPool(t *testing.T) {
	tid := "0123456789abcdef0123456789abcdef"
	sid := "0123456789abcdef"

	// 1. Nested JSON fields must NOT override top-level severity/trace detection.
	nested := `{"msg":"ok","nested":{"level":"fatal","trace_id":"` + tid + `","span_id":"` + sid + `"},"lvl":"warn"}`
	if _, got := severity(nested, false); got != "WARN" {
		t.Fatalf("nested severity = %q, want WARN", got)
	}
	if gt, gs := extractTraceContext(nested); len(gt) != 0 || len(gs) != 0 {
		t.Fatalf("nested trace context leaked: trace=%x span=%x", gt, gs)
	}

	// 2. Priority ordering + escaped strings + invalid JSON fallback to logfmt.
	prio := `{"lvl":"debug","severity":"warn","level":"error","traceId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","trace_id":"` + tid + `","span_id":"` + sid + `","msg":"escaped \"quote\" \\"}`
	if _, got := severity(prio, false); got != "ERROR" {
		t.Fatalf("prio severity = %q, want ERROR", got)
	}
	if gt, gs := extractTraceContext(prio); hex.EncodeToString(gt) != tid || hex.EncodeToString(gs) != sid {
		t.Fatalf("prio trace context = (%x, %x), want (%s, %s)", gt, gs, tid, sid)
	}
	broken := `{"level":"fatal" broken level=warn trace_id=` + tid
	if _, got := severity(broken, false); got != "WARN" {
		t.Fatalf("broken JSON fallback severity = %q, want WARN", got)
	}
	if gt, _ := extractTraceContext(broken); hex.EncodeToString(gt) != tid {
		t.Fatalf("broken JSON fallback trace = %x, want %s", gt, tid)
	}

	// 3. Concurrent httpSender.send exercises sync.Pool gzip.Writer under -race.
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	req := buildRequest([]*record{{
		res: resource{OrgID: "org_a", ServiceID: "svc_1"}, at: now, observed: now, line: prio,
	}}, "v1")
	sender := &httpSender{
		url:    "https://logs.example.test/v1/logs",
		client: &http.Client{Transport: discardRoundTripper{}},
	}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				if _, err := sender.send(context.Background(), req); err != nil {
					t.Errorf("send failed: %v", err)
				}
			}
		}()
	}
	wg.Wait()
}
