package otelwire

import "testing"

func TestHistogramRoundTripAndQuantiles(t *testing.T) {
	h := make([]uint32, NumHistBuckets)
	// 90 fast requests (~20ms), 9 medium (~200ms), 1 slow (~1500ms)
	for range 90 {
		h[HistBucketIndex(20_000)]++
	}
	for range 9 {
		h[HistBucketIndex(200_000)]++
	}
	h[HistBucketIndex(1_500_000)]++

	blob := EncodeHist(h)
	if len(blob) == 0 || len(blob) > 20 {
		t.Fatalf("expected compact encoding, got %d bytes", len(blob))
	}
	dec := DecodeHist(blob)
	p50 := HistQuantileMS(dec, 0.50)
	p95 := HistQuantileMS(dec, 0.95)
	p99 := HistQuantileMS(dec, 0.99)
	if p50 < 14 || p50 > 22 {
		t.Fatalf("p50 = %v, want ~17..20", p50)
	}
	if p95 < 140 || p95 > 210 {
		t.Fatalf("p95 = %v, want ~170..200", p95)
	}
	if p99 < 140 || p99 > 2000 {
		t.Fatalf("p99 = %v, want >=140", p99)
	}
}
