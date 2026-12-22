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
