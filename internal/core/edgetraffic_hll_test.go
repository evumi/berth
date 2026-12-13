package core

import (
	"crypto/sha256"
	"encoding/binary"
	"math"
	"testing"
)

func synthHash(i uint64) uint64 {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], i)
	sum := sha256.Sum256(b[:])
	return binary.BigEndian.Uint64(sum[:8])
}

func TestEdgeHLLPrecision14AccuracyAndDownfold(t *testing.T) {
	const total = 100_000
	var hll14, hll10 []byte
	for i := uint64(1); i <= total; i++ {
		h := synthHash(i)
		hll14 = AddHLLWithPrecision(hll14, h, EdgeTrafficHLLPrecision14)
		hll10 = AddHLLWithPrecision(hll10, h, EdgeTrafficHLLPrecision)
	}
	if len(hll14) != EdgeTrafficHLLRegisters14 {
		t.Fatalf("len(hll14) = %d, want %d", len(hll14), EdgeTrafficHLLRegisters14)
	}
	est14 := EstimateHLL(hll14)
	relErr14 := math.Abs(float64(est14-total)) / float64(total)
	// p=14 standard error is ~0.81%; 3% tolerance is ~3.7 sigma and deterministic for sha256(1..N).
	if relErr14 > 0.03 {
		t.Fatalf("p=14 estimate = %d (relErr=%.4f), want within 3%% of %d", est14, relErr14, total)
	}

	// Exact mathematical downfolding from p=14 to p=10 must match direct p=10 register-for-register!
	folded := DownfoldHLL(hll14, EdgeTrafficHLLPrecision)
	if len(folded) != EdgeTrafficHLLRegisters {
		t.Fatalf("len(folded) = %d, want %d", len(folded), EdgeTrafficHLLRegisters)
	}
	for i := range folded {
		if folded[i] != hll10[i] {
			t.Fatalf("DownfoldHLL register[%d] = %d, want exact match %d", i, folded[i], hll10[i])
		}
	}

	// Mixed-precision MergeHLL(p=14, p=10) must downfold cleanly and produce accurate combined UV.
	var firstHalf14, secondHalf10 []byte
	for i := uint64(1); i <= 50_000; i++ {
		firstHalf14 = AddHLLWithPrecision(firstHalf14, synthHash(i), EdgeTrafficHLLPrecision14)
	}
	for i := uint64(25_001); i <= 75_000; i++ {
		secondHalf10 = AddHLLWithPrecision(secondHalf10, synthHash(i), EdgeTrafficHLLPrecision)
	}
	merged := MergeHLL(firstHalf14, secondHalf10)
	if len(merged) != EdgeTrafficHLLRegisters {
		t.Fatalf("mixed MergeHLL len = %d, want %d", len(merged), EdgeTrafficHLLRegisters)
	}
	estMerged := EstimateHLL(merged)
	relMerged := math.Abs(float64(estMerged-75_000)) / 75_000.0
	if relMerged > 0.10 {
		t.Fatalf("mixed MergeHLL estimate = %d (relErr=%.4f), want within 10%% of 75000", estMerged, relMerged)
	}

	// Same-precision p=14 MergeHLL keeps full 16384-byte precision.
	var secondHalf14 []byte
	for i := uint64(25_001); i <= 75_000; i++ {
		secondHalf14 = AddHLLWithPrecision(secondHalf14, synthHash(i), EdgeTrafficHLLPrecision14)
	}
	merged14 := MergeHLL(firstHalf14, secondHalf14)
	if len(merged14) != EdgeTrafficHLLRegisters14 {
		t.Fatalf("p=14 MergeHLL len = %d, want %d", len(merged14), EdgeTrafficHLLRegisters14)
	}
	estMerged14 := EstimateHLL(merged14)
	relMerged14 := math.Abs(float64(estMerged14-75_000)) / 75_000.0
	if relMerged14 > 0.03 {
		t.Fatalf("p=14 MergeHLL estimate = %d (relErr=%.4f), want within 3%% of 75000", estMerged14, relMerged14)
	}

	// Live precision upgrade mid-bucket (p=10 -> p=14) MUST preserve existing p=10 sketch accuracy
	// rather than zero-extending registers and corrupting UV estimates.
	var live []byte
	for i := uint64(1); i <= 25_000; i++ {
		live = AddHLLWithPrecision(live, synthHash(i), EdgeTrafficHLLPrecision)
	}
	for i := uint64(25_001); i <= 50_000; i++ {
		live = AddHLLWithPrecision(live, synthHash(i), EdgeTrafficHLLPrecision14)
	}
	if len(live) != EdgeTrafficHLLRegisters {
		t.Fatalf("live upgraded bucket len = %d, want preserved p=10 (%d)", len(live), EdgeTrafficHLLRegisters)
	}
	estLive := EstimateHLL(live)
	relLive := math.Abs(float64(estLive-50_000)) / 50_000.0
	if relLive > 0.10 {
		t.Fatalf("live upgraded bucket estimate = %d (relErr=%.4f), want within 10%% of 50000", estLive, relLive)
	}
}

func TestNormalizeTelemetryPlatformRawIngestAndDuckDB(t *testing.T) {
	cfg := DefaultTelemetryPlatform()
	cfg.EdgeHLLPrecision = EdgeTrafficHLLPrecision14
	cfg.ColdArchive.Mode = ColdArchiveModeLocal
	cfg.ColdArchive.Datasets = []string{ColdDatasetEdgeEvents, ColdDatasetWAFEvents, ColdDatasetOTelTraces}
	cfg.RawIngest.Enabled = true
	cfg.RawIngest.FlushIntervalSeconds = 15
	cfg.RawIngest.FlushMaxRows = 50000
	cfg.RawIngest.MaxBufferMBPerNode = 128
	cfg.RawIngest.CompactionEnabled = true
	cfg.RawIngest.CompactionMinParts = 4
	cfg.RawIngest.CompactionTargetMB = 128
	cfg.DuckDBQuery.Enabled = true
	cfg.DuckDBQuery.MemoryLimitMB = 2048
	cfg.DuckDBQuery.Threads = 4
	cfg.DuckDBQuery.TimeoutSeconds = 45
	cfg.DuckDBQuery.MaxScanMB = 8192

	norm, err := NormalizeTelemetryPlatform(cfg)
	if err != nil {
		t.Fatalf("NormalizeTelemetryPlatform valid high-scale config failed: %v", err)
	}
	if norm.EdgeHLLPrecision != 14 || !norm.RawIngest.Enabled || !norm.DuckDBQuery.Enabled {
		t.Fatalf("unexpected normalized config: %+v", norm)
	}

	// Raw ingest requires cold_archive.mode != off.
	bad := cfg
	bad.ColdArchive.Mode = ColdArchiveModeOff
	if _, err := NormalizeTelemetryPlatform(bad); err == nil {
		t.Fatal("expected error when raw_ingest.enabled=true with cold_archive.mode=off")
	}

	// Invalid HLL precision must be rejected.
	badP := cfg
	badP.EdgeHLLPrecision = 11
	if _, err := NormalizeTelemetryPlatform(badP); err == nil {
		t.Fatal("expected error for unsupported edge_hll_precision=11")
	}
}
