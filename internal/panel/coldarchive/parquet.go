package coldarchive

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/compress/zstd"

	"github.com/evumi/berth/internal/panel/disaster"
)

// writeParquetFile streams rows into a Zstd-compressed Parquet file at dstPath using bounded
// RowGroups (maxRowsPerGroup). If encryptKey is non-nil (32 bytes), the Parquet stream is
// wrapped in Berth's XChaCha20-Poly1305 chunked stream format (.parquet.berth).
// Returns (rowCount, onDiskBytes, sha256Hex, err). If 0 rows are yielded, no file is created.
func writeParquetFile[T any](dstPath string, encryptKey []byte, produce func(yield func(T) error) error) (int64, int64, string, error) {
	return writeParquetFileWithRowGroup[T](dstPath, encryptKey, maxRowsPerGroup, produce)
}

func writeParquetFileWithRowGroup[T any](dstPath string, encryptKey []byte, rowsPerGroup int, produce func(yield func(T) error) error) (int64, int64, string, error) {
	if rowsPerGroup <= 0 {
		rowsPerGroup = maxRowsPerGroup
	}
	dir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, 0, "", err
	}
	tmp, err := os.CreateTemp(dir, ".part-*.tmp")
	if err != nil {
		return 0, 0, "", err
	}
	tmpPath := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	hash := sha256.New()
	var onDisk io.Writer = io.MultiWriter(tmp, hash)
	var encCloser io.Closer
	var pqOut io.Writer = onDisk
	if len(encryptKey) > 0 {
		ew, err := disaster.NewEncryptedWriter(onDisk, encryptKey)
		if err != nil {
			return 0, 0, "", err
		}
		pqOut = ew
		encCloser = ew
	}

	pw := parquet.NewGenericWriter[T](
		pqOut,
		parquet.Compression(&zstd.Codec{Level: zstd.DefaultLevel}),
		parquet.MaxRowsPerRowGroup(int64(rowsPerGroup)),
	)

	var count int64
	buf := make([]T, 0, 256)
	flush := func() error {
		if len(buf) == 0 {
			return nil
		}
		if _, err := pw.Write(buf); err != nil {
			return err
		}
		buf = buf[:0]
		return nil
	}
	err = produce(func(row T) error {
		buf = append(buf, row)
		count++
		if len(buf) >= 256 {
			return flush()
		}
		return nil
	})
	if err != nil {
		return 0, 0, "", err
	}
	if count == 0 {
		return 0, 0, "", nil
	}
	if err := flush(); err != nil {
		return 0, 0, "", err
	}
	if err := pw.Close(); err != nil {
		return 0, 0, "", err
	}
	if encCloser != nil {
		if err := encCloser.Close(); err != nil {
			return 0, 0, "", err
		}
	}
	if err := tmp.Sync(); err != nil {
		return 0, 0, "", err
	}
	st, err := tmp.Stat()
	if err != nil {
		return 0, 0, "", err
	}
	size := st.Size()
	if err := tmp.Close(); err != nil {
		return 0, 0, "", err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return 0, 0, "", err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return 0, 0, "", err
	}
	ok = true
	_ = syncDir(dir)
	return count, size, hex.EncodeToString(hash.Sum(nil)), nil
}

const maxExportPartitionBytes int64 = 512 << 20

// copyAndVerifyStream streams src to dst, verifying expectedSHA256 (if non-empty) on the raw
// on-disk bytes, capping both raw and output size at maxExportPartitionBytes, and optionally
// decrypting Berth's XChaCha20-Poly1305 stream when encrypted && len(decryptKey) > 0.
func copyAndVerifyStream(src io.Reader, expectedSHA256 string, encrypted bool, decryptKey []byte, dst io.Writer) error {
	rawHash := sha256.New()
	limitedRaw := &io.LimitedReader{R: src, N: maxExportPartitionBytes + 1}
	r := io.TeeReader(limitedRaw, rawHash)
	if encrypted && len(decryptKey) > 0 {
		er, err := disaster.NewEncryptedReader(r, decryptKey)
		if err != nil {
			return err
		}
		n, err := io.Copy(dst, io.LimitReader(er, maxExportPartitionBytes+1))
		if err != nil {
			return err
		}
		if n > maxExportPartitionBytes {
			return fmt.Errorf("cold archive partition exceeds %d byte limit", maxExportPartitionBytes)
		}
		// Drain any trailing bytes so rawHash covers the full authenticated file.
		_, _ = io.Copy(io.Discard, r)
	} else {
		if _, err := io.Copy(dst, r); err != nil {
			return err
		}
	}
	if limitedRaw.N == 0 {
		return fmt.Errorf("cold archive partition exceeds %d byte limit", maxExportPartitionBytes)
	}
	if expectedSHA256 != "" {
		got := hex.EncodeToString(rawHash.Sum(nil))
		if got != expectedSHA256 {
			return fmt.Errorf("cold archive checksum mismatch: got %s want %s", got, expectedSHA256)
		}
	}
	return nil
}

const (
	// maxDecompressedPartitionBytes caps total decompressed row bytes scanned from a single
	// Parquet partition to protect panel memory against Zstd decompression bombs.
	maxDecompressedPartitionBytes int64 = 1 << 30 // 1 GiB
	// maxLookupResponseBytes caps total matched row payload returned by a single HTTP lookup.
	maxLookupResponseBytes int64 = 32 << 20 // 32 MiB
)

func estimatedRowBytes(v any) int64 {
	switch r := v.(type) {
	case OTelTraceRow:
		return int64(256 + len(r.OrgID) + len(r.TraceID) + len(r.RequestID) + len(r.ServiceID) +
			len(r.EnvironmentID) + len(r.DeploymentID) + len(r.RootSpanName) + len(r.HTTPMethod) +
			len(r.HTTPRoute) + len(r.Status) + len(r.ErrorType) + len(r.ErrorMessage) + len(r.SpansJSON))
	case WAFEventRow:
		return int64(192 + len(r.OrgID) + len(r.EventID) + len(r.ProjectID) + len(r.ServiceID) +
			len(r.EnvironmentID) + len(r.RequestID) + len(r.Host) + len(r.Method) +
			len(r.ClientIP) + len(r.Action) + len(r.MatchesJSON))
	case EdgeEventRow:
		return int64(192 + len(r.OrgID) + len(r.ServiceID) + len(r.EnvironmentID) + len(r.NodeID) +
			len(r.RequestID) + len(r.Host) + len(r.Method) + len(r.Path) + len(r.RouteKey) +
			len(r.TrafficClass) + len(r.ReferrerHost) + len(r.VisitorHash))
	default:
		return 256
	}
}

// readParquetRows scans a plaintext Parquet file on disk in bounded batches and invokes match
// for every row. Returning io.EOF from match stops scanning early.
func readParquetRows[T any](parquetPath string, match func(T) error) error {
	f, err := os.Open(parquetPath)
	if err != nil {
		return err
	}
	defer f.Close()
	return readParquetRowsFromFile[T](f, match)
}

// readParquetRowsFromFile scans an already-opened plaintext Parquet file descriptor so callers
// holding a pinned cache file descriptor remain immune to concurrent cache eviction.
func readParquetRowsFromFile[T any](f *os.File, match func(T) error) error {
	st, err := f.Stat()
	if err != nil {
		return err
	}
	pf, err := parquet.OpenFile(f, st.Size())
	if err != nil {
		return err
	}
	r := parquet.NewGenericReader[T](pf)
	defer r.Close()

	batch := make([]T, 64)
	var scannedBytes int64
	for {
		n, err := r.Read(batch)
		for i := 0; i < n; i++ {
			scannedBytes += estimatedRowBytes(batch[i])
			if scannedBytes > maxDecompressedPartitionBytes {
				return fmt.Errorf("cold archive partition exceeds %d byte decompressed scan limit", maxDecompressedPartitionBytes)
			}
			if merr := match(batch[i]); merr != nil {
				if errors.Is(merr, io.EOF) {
					return nil
				}
				return merr
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// parquetMayContainPurge checks Parquet page-level ColumnIndex (falling back to RowGroup
// Statistics) min/max bounds to prove whether a plaintext partition can possibly contain rows
// matching pm. Always fails closed (returns true) for OTel traces (whose nested spans_json may
// reference deleted services), corrupt files, missing column indexes/bounds, or unknown datasets.
func parquetMayContainPurge(parquetPath, dataset string, pm purgeMatcher) bool {
	if pm.empty() {
		return false
	}
	switch dataset {
	case DatasetEdgeEvents:
		if len(pm.services) == 0 {
			return false
		}
	case DatasetWAFEvents:
		if len(pm.services) == 0 && len(pm.projects) == 0 {
			return false
		}
	default:
		// OTel traces can carry deleted service IDs inside spans_json even when root service_id differs.
		return true
	}

	f, err := os.Open(parquetPath)
	if err != nil {
		return true
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return true
	}
	pf, err := parquet.OpenFile(f, st.Size())
	if err != nil {
		return true
	}

	switch dataset {
	case DatasetEdgeEvents:
		return parquetColumnMayContainAny(pf, "service_id", pm.services)
	case DatasetWAFEvents:
		if len(pm.services) > 0 && parquetColumnMayContainAny(pf, "service_id", pm.services) {
			return true
		}
		if len(pm.projects) > 0 && parquetColumnMayContainAny(pf, "project_id", pm.projects) {
			return true
		}
		return false
	default:
		return true
	}
}

func parquetColumnMayContainAny(pf *parquet.File, colName string, targets map[string]bool) bool {
	if len(targets) == 0 {
		return false
	}
	lc, ok := pf.Schema().Lookup(colName)
	if !ok {
		return true
	}
	colIdx := lc.ColumnIndex
	rgs := pf.RowGroups()
	meta := pf.Metadata()

	for rgIdx, rg := range rgs {
		if rg.NumRows() == 0 {
			continue
		}
		chunks := rg.ColumnChunks()
		if colIdx < 0 || colIdx >= len(chunks) {
			return true
		}
		chunk := chunks[colIdx]
		if ci, err := chunk.ColumnIndex(); err == nil && ci != nil && ci.NumPages() > 0 {
			for p := 0; p < ci.NumPages(); p++ {
				if ci.NullPage(p) {
					continue
				}
				minV := ci.MinValue(p)
				maxV := ci.MaxValue(p)
				if minV.IsNull() || maxV.IsNull() {
					return true
				}
				if minV.Kind() != parquet.ByteArray || maxV.Kind() != parquet.ByteArray {
					return true
				}
				minS := string(minV.ByteArray())
				maxS := string(maxV.ByteArray())
				if minS > maxS {
					return true
				}
				for id := range targets {
					if id >= minS && id <= maxS {
						return true
					}
				}
			}
			continue
		}

		// Fallback to RowGroup column chunk statistics if page-level ColumnIndex is absent.
		if meta == nil || rgIdx >= len(meta.RowGroups) || colIdx >= len(meta.RowGroups[rgIdx].Columns) {
			return true
		}
		stats := meta.RowGroups[rgIdx].Columns[colIdx].MetaData.Statistics
		if len(stats.MinValue) == 0 || len(stats.MaxValue) == 0 {
			return true
		}
		minS := string(stats.MinValue)
		maxS := string(stats.MaxValue)
		if minS > maxS {
			return true
		}
		for id := range targets {
			if id >= minS && id <= maxS {
				return true
			}
		}
	}
	return false
}
