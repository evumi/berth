package otelwire

import (
	"encoding/binary"
	"math"
)

// NumHistBuckets is the fixed 40-bucket logarithmic latency histogram covering
// 0.5 ms to >60 s. Buckets merge additively across nodes and time windows to
// compute accurate P50 / P95 / P99 latencies in metrics.db.
const NumHistBuckets = 40

// histUpperMS defines the inclusive upper bound in milliseconds for buckets 0..38;
// bucket 39 is +Inf (>60,000 ms). Spaced logarithmically (~1.35x step) for ~15% max
// relative quantile error with tiny storage (~40-80 bytes varint-encoded).
var histUpperMS = [NumHistBuckets - 1]float64{
	0.5, 0.7, 1.0, 1.4, 2.0, 2.8, 4.0, 5.5, 7.5, 10,
	14, 20, 28, 40, 55, 75, 100, 140, 200, 280,
	400, 550, 750, 1000, 1400, 2000, 2800, 4000, 5500, 7500,
	10000, 14000, 20000, 28000, 38000, 46000, 52000, 56000, 60000,
}

// HistBucketIndex maps a duration in microseconds to its bucket index [0, NumHistBuckets).
func HistBucketIndex(durationUS int64) int {
	if durationUS <= 0 {
		return 0
	}
	ms := float64(durationUS) / 1000.0
	lo, hi := 0, NumHistBuckets-1
	for lo < hi {
		mid := (lo + hi) / 2
		if ms <= histUpperMS[mid] {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return lo
}

// MergeHist adds src into dst and returns a NumHistBuckets slice.
func MergeHist(dst, src []uint32) []uint32 {
	if len(dst) < NumHistBuckets {
		n := make([]uint32, NumHistBuckets)
		copy(n, dst)
		dst = n
	}
	for i := 0; i < len(src) && i < NumHistBuckets; i++ {
		dst[i] += src[i]
	}
	return dst
}

// EncodeHist packs non-zero buckets compactly as (index byte, uvarint count) pairs. The result is
// never nil: it is stored in a NOT NULL column, where nil would fail the whole batch.
func EncodeHist(counts []uint32) []byte {
	out := []byte{}
	var buf [binary.MaxVarintLen32]byte
	for i := 0; i < len(counts) && i < NumHistBuckets; i++ {
		if counts[i] == 0 {
			continue
		}
		out = append(out, byte(i))
		n := binary.PutUvarint(buf[:], uint64(counts[i]))
		out = append(out, buf[:n]...)
	}
	return out
}

// DecodeHist unpacks a blob written by EncodeHist into a NumHistBuckets slice.
func DecodeHist(blob []byte) []uint32 {
	counts := make([]uint32, NumHistBuckets)
	for len(blob) >= 2 {
		idx := int(blob[0])
		blob = blob[1:]
		v, n := binary.Uvarint(blob)
		if n <= 0 {
			break
		}
		blob = blob[n:]
		if idx < NumHistBuckets {
			counts[idx] += uint32(v)
		}
	}
	return counts
}

// HistQuantileMS estimates the q-th quantile (0..1) in milliseconds via linear
// interpolation within the target bucket.
func HistQuantileMS(counts []uint32, q float64) float64 {
	if q < 0 {
		q = 0
	}
	if q > 1 {
		q = 1
	}
	var total uint64
	for i := 0; i < len(counts) && i < NumHistBuckets; i++ {
		total += uint64(counts[i])
	}
	if total == 0 {
		return 0
	}
	target := q * float64(total)
	var cum uint64
	for i := 0; i < len(counts) && i < NumHistBuckets; i++ {
		c := uint64(counts[i])
		if c == 0 {
			continue
		}
		prev := cum
		cum += c
		if float64(cum) >= target {
			if i == NumHistBuckets-1 {
				return histUpperMS[NumHistBuckets-2]
			}
			lower := 0.0
			if i > 0 {
				lower = histUpperMS[i-1]
			}
			upper := histUpperMS[i]
			frac := (target - float64(prev)) / float64(c)
			if frac < 0 {
				frac = 0
			}
			if frac > 1 {
				frac = 1
			}
			return math.Round((lower+frac*(upper-lower))*100) / 100
		}
	}
	return histUpperMS[NumHistBuckets-2]
}
