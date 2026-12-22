package otelengine

import (
	"encoding/binary"
	"math"
	"runtime"
	"strings"
	"testing"
	"time"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/otelwire"
)

var memoryTestNow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// ingestMemorySpan goes through the wire format so every string is its own allocation,
// as it is for a received request.
func ingestMemorySpan(t *testing.T, agg *aggregator, trace, span int, failed bool, attr, stack string) {
	t.Helper()
	str := func(k, v string) *commonpb.KeyValue {
		return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}}
	}
	tid, sid := make([]byte, 16), make([]byte, 8)
	binary.BigEndian.PutUint32(tid[12:], uint32(trace+1))
	sid[7] = byte(span + 1)
	sp := &tracepb.Span{TraceId: tid, SpanId: sid, Name: "GET /x", Kind: tracepb.Span_SPAN_KIND_SERVER,
		StartTimeUnixNano: uint64(memoryTestNow.UnixNano()), EndTimeUnixNano: uint64(memoryTestNow.UnixNano() + 1000),
		Attributes: []*commonpb.KeyValue{str("http.url", attr)}}
	if failed {
		sp.Status = &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR}
	}
	if stack != "" {
		sp.Events = []*tracepb.Span_Event{{Name: "exception", Attributes: []*commonpb.KeyValue{str("exception.stacktrace", stack)}}}
	}
	raw, err := proto.Marshal(&coltracepb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
		ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{sp}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	var req coltracepb.ExportTraceServiceRequest
	if err := proto.Unmarshal(raw, &req); err != nil {
		t.Fatal(err)
	}
	id := verifiedIdentity{OrgID: "org_1", OrgSlug: "acme", ServiceID: "svc_1", EnvID: "env_1"}
	agg.IngestTraces(&req, id, otelwire.ServicePolicy{StoreNormalRatio: 1}, true, "api")
}

func heapInUse() int64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

// An error storm with deep stacks holds about 100 MiB at the count cap alone.
func TestRetainedTracesStayWithinByteBudget(t *testing.T) {
	agg := newAggregator(func() time.Time { return memoryTestNow })
	agg.maxRetainedBytes = retainedTraceBudget(128 << 20)
	stack := strings.Repeat("s", maxExceptionStacktraceBytes)
	before := heapInUse()
	for trace := range maxRetainedTraces {
		// Three requests per trace, so traces also grow after being retained.
		for span := range 3 {
			ingestMemorySpan(t, agg, trace, span, true, "/x", stack)
		}
		if agg.retainedBytes > agg.maxRetainedBytes {
			t.Fatalf("retained %d over budget %d", agg.retainedBytes, agg.maxRetainedBytes)
		}
	}
	if grown := heapInUse() - before; grown > 40<<20 {
		t.Errorf("heap grew %d MiB with a 32 MiB budget", grown>>20)
	}
	if agg.Dropped() == 0 || len(agg.traces) == 0 {
		t.Fatalf("dropped %d, retained %d", agg.Dropped(), len(agg.traces))
	}
	agg.Drain("nod_1", math.MaxInt)
	if agg.retainedBytes != 0 || len(agg.traces) != 0 {
		t.Fatalf("after drain: %d bytes, %d traces", agg.retainedBytes, len(agg.traces))
	}
}

func TestByteBudgetEvictsNormalTracesBeforeErrors(t *testing.T) {
	agg := newAggregator(func() time.Time { return memoryTestNow })
	agg.maxRetainedBytes = 64 << 10
	stack := strings.Repeat("s", 8<<10)
	ingestMemorySpan(t, agg, 0, 0, false, "/x", "")
	for trace := 1; trace <= 6; trace++ {
		ingestMemorySpan(t, agg, trace, 0, true, "/x", stack)
	}
	batch := func() (errs, normal int) {
		for _, tr := range agg.Drain("nod_1", math.MaxInt).Traces {
			if tr.Status == "error" {
				errs++
			} else {
				normal++
			}
		}
		return
	}
	for trace := 7; trace <= 20; trace++ {
		ingestMemorySpan(t, agg, trace, 0, true, "/x", stack)
	}
	// A normal trace cannot push out errors once they fill the budget.
	agg.maxRetainedBytes = agg.retainedBytes
	ingestMemorySpan(t, agg, 99, 0, false, strings.Repeat("u", 1024), "")
	if errs, normal := batch(); errs == 0 || normal != 0 {
		t.Fatalf("errors %d, normal %d", errs, normal)
	}
}

func TestTruncatedValuesDoNotKeepTheOriginal(t *testing.T) {
	agg := newAggregator(func() time.Time { return memoryTestNow })
	huge := strings.Repeat("u", 200<<10)
	before := heapInUse()
	for trace := range 200 {
		ingestMemorySpan(t, agg, trace, 0, true, huge, "")
	}
	if grown := heapInUse() - before; grown > 8<<20 {
		t.Errorf("200 traces with one truncated value each hold %d MiB", grown>>20)
	}
	runtime.KeepAlive(agg)
}

func TestRetainedTraceBudget(t *testing.T) {
	for limit, want := range map[int64]int{128 << 20: 32 << 20, 512 << 20: 128 << 20, math.MaxInt64: 32 << 20} {
		if got := retainedTraceBudget(limit); got != want {
			t.Errorf("retainedTraceBudget(%d) = %d, want %d", limit, got, want)
		}
	}
}

// Regression test: an incoming trace that cannot fit in the byte budget even after evicting
// all lower-or-equal priority traces must be dropped WITHOUT wiping out existing traces.
func TestOversizedIncomingTraceDoesNotEvictExistingTraces(t *testing.T) {
	t.Run("exceeds_entire_budget", func(t *testing.T) {
		agg := newAggregator(func() time.Time { return memoryTestNow })
		agg.maxRetainedBytes = 12 << 10
		for trace := range 5 {
			ingestMemorySpan(t, agg, trace, 0, false, "/ok", "")
		}
		wantCount := len(agg.traces)
		wantBytes := agg.retainedBytes
		if wantCount != 5 {
			t.Fatalf("setup retained %d traces, want 5", wantCount)
		}

		// Oversized error trace (> 12 KiB budget) must not wipe out the 5 normal traces.
		ingestMemorySpan(t, agg, 99, 0, true, "/err", strings.Repeat("s", maxExceptionStacktraceBytes))
		if len(agg.traces) != wantCount || agg.retainedBytes != wantBytes {
			t.Fatalf("oversized error trace evicted existing traces: count=%d (want %d), bytes=%d (want %d)",
				len(agg.traces), wantCount, agg.retainedBytes, wantBytes)
		}
		if agg.Dropped() != 1 {
			t.Fatalf("dropped = %d, want 1", agg.Dropped())
		}
	})

	t.Run("cannot_fit_with_protected_higher_priority_traces", func(t *testing.T) {
		agg := newAggregator(func() time.Time { return memoryTestNow })
		agg.maxRetainedBytes = 32 << 10
		// Seed ~20 KiB of protected error traces and 3 small normal traces.
		for trace := range 2 {
			ingestMemorySpan(t, agg, trace, 0, true, "/err", strings.Repeat("e", 8<<10))
		}
		for trace := 10; trace < 13; trace++ {
			ingestMemorySpan(t, agg, trace, 0, false, "/ok", "")
		}
		wantCount := len(agg.traces)
		wantBytes := agg.retainedBytes
		if wantCount != 5 {
			t.Fatalf("setup retained %d traces, want 5 (bytes=%d budget=%d)", wantCount, wantBytes, agg.maxRetainedBytes)
		}

		// Build a normal (non-error, non-exception) multi-span trace (~16 KiB) that cannot fit
		// alongside the ~20 KiB of protected error traces in a 32 KiB budget even if all 3
		// existing normal traces were evicted. Those 3 normal traces must stay intact.
		id := verifiedIdentity{OrgID: "org_1", OrgSlug: "acme", ServiceID: "svc_1", EnvID: "env_1"}
		var bigNormal []parsedSpan
		for j := range 16 {
			sid := string([]byte{'0', '0', '0', '0', '0', '0', '0', '0', '0', '0', '0', '0', '0', '0', '0', byte('a' + j)})
			bigNormal = append(bigNormal, parsedSpan{
				traceID: "00000000000000000000000000000099",
				spanID:  sid,
				name:    "GET /big",
				startNS: memoryTestNow.UnixNano(),
				endNS:   memoryTestNow.UnixNano() + 1000,
				status:  "ok",
				wire: otelwire.SpanWire{
					SpanID:     sid,
					Name:       "GET /big",
					Status:     "ok",
					Attributes: map[string]string{"payload": strings.Repeat("p", 1024)},
				},
			})
		}
		agg.retainTraceAt(id, "00000000000000000000000000000099", bigNormal, 500_000, 1.0, memoryTestNow.UnixNano())
		if len(agg.traces) != wantCount || agg.retainedBytes != wantBytes {
			t.Fatalf("oversized normal trace wiped out existing normal traces: count=%d (want %d), bytes=%d (want %d)",
				len(agg.traces), wantCount, agg.retainedBytes, wantBytes)
		}
		if agg.Dropped() != 1 {
			t.Fatalf("dropped = %d, want 1", agg.Dropped())
		}

		// Oversized growth of an already-retained normal trace also must not wipe out peers.
		existingTID := "0000000000000000000000000000000b" // trace 10 -> uint32(11)
		if _, ok := agg.traces[traceKey{orgID: "org_1", traceID: existingTID}]; !ok {
			t.Fatalf("expected trace %s to be retained", existingTID)
		}
		for i := range bigNormal {
			bigNormal[i].traceID = existingTID
			bigNormal[i].spanID = string([]byte{'0', '0', '0', '0', '0', '0', '0', '0', '0', '0', '0', '0', '0', '0', 'b', byte('a' + i)})
			bigNormal[i].wire.SpanID = bigNormal[i].spanID
		}
		agg.retainTraceAt(id, existingTID, bigNormal, 500_000, 1.0, memoryTestNow.UnixNano())
		if len(agg.traces) != wantCount || agg.retainedBytes != wantBytes {
			t.Fatalf("oversized existing-trace growth evicted peer traces: count=%d (want %d), bytes=%d (want %d)",
				len(agg.traces), wantCount, agg.retainedBytes, wantBytes)
		}
		if agg.Dropped() != 2 {
			t.Fatalf("dropped = %d, want 2", agg.Dropped())
		}
	})

	t.Run("at_count_cap_oversized_trace_does_not_evict", func(t *testing.T) {
		agg := newAggregator(func() time.Time { return memoryTestNow })
		agg.maxRetainedBytes = 64 << 20
		id := verifiedIdentity{OrgID: "org_1", OrgSlug: "acme", ServiceID: "svc_1", EnvID: "env_1"}
		for i := range maxRetainedTraces {
			tid := strings.Repeat("0", 24) + string([]byte{
				'0' + byte((i/1000)%10), '0' + byte((i/100)%10), '0' + byte((i/10)%10), '0' + byte(i%10),
				'0', '0', '0', '1',
			})
			agg.retainTraceAt(id, tid, []parsedSpan{{
				traceID: tid, spanID: "0000000000000001", name: "ok", status: "ok",
				startNS: memoryTestNow.UnixNano(), endNS: memoryTestNow.UnixNano() + 1000,
				wire: otelwire.SpanWire{SpanID: "0000000000000001", Name: "ok", Status: "ok"},
			}}, 500_000, 1.0, memoryTestNow.UnixNano())
		}
		if len(agg.traces) != maxRetainedTraces {
			t.Fatalf("setup count = %d, want %d", len(agg.traces), maxRetainedTraces)
		}
		// Now clamp budget below the incoming oversized trace's size (> maxRetainedBytes).
		agg.maxRetainedBytes = agg.retainedBytes + 1024
		wantBytes := agg.retainedBytes
		perSpanPayload := strings.Repeat("z", agg.maxRetainedBytes/10+1024)
		var hugeSpans []parsedSpan
		for j := range 12 {
			sid := string([]byte{'0', '0', '0', '0', '0', '0', '0', '0', '0', '0', '0', '0', '0', '0', 'a', byte('a' + j)})
			hugeSpans = append(hugeSpans, parsedSpan{
				traceID: "ffffffffffffffffffffffffffffffff",
				spanID:  sid,
				name:    "err", status: "error", isError: true,
				startNS: memoryTestNow.UnixNano(), endNS: memoryTestNow.UnixNano() + 1000,
				wire: otelwire.SpanWire{
					SpanID:     sid,
					Name:       "err",
					Status:     "error",
					Attributes: map[string]string{"k": perSpanPayload},
				},
			})
		}
		agg.retainTraceAt(id, "ffffffffffffffffffffffffffffffff", hugeSpans, 500_000, 1.0, memoryTestNow.UnixNano())
		if len(agg.traces) != maxRetainedTraces || agg.retainedBytes != wantBytes {
			t.Fatalf("at count cap, oversized trace evicted existing traces: count=%d (want %d), bytes=%d (want %d)",
				len(agg.traces), maxRetainedTraces, agg.retainedBytes, wantBytes)
		}
		if agg.Dropped() != 1 {
			t.Fatalf("dropped = %d, want 1", agg.Dropped())
		}
	})
}
