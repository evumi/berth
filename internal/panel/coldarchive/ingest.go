package coldarchive

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/format"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/disaster"
	"github.com/evumi/berth/internal/panel/telemetry"
)

const (
	maxMicroBatchBytes   int64 = 64 << 20 // 64 MiB compressed Parquet per micro-batch
	presignGrantTTL            = 5 * time.Minute
	maxActiveGrants            = 4096
)

type pendingUploadGrant struct {
	ID        string
	OrgID     string
	OrgSlug   string
	Dataset   string
	DayUTC    string
	Part      string
	RemoteKey string
	SHA256    string
	SizeBytes int64
	ExpiresAt time.Time
	InFlight  bool
}

// PresignUploadGrant is returned to an ingress node requesting direct S3/R2 micro-batch upload.
// When UsePanelUpload is true (local mode or encrypted mode), the node sends the compressed
// Parquet bytes over mTLS gRPC to berth-panel instead.
type PresignUploadGrant struct {
	GrantID        string    `json:"grant_id,omitempty"`
	URL            string    `json:"url,omitempty"`
	Part           string    `json:"part,omitempty"`
	RemoteKey      string    `json:"remote_key,omitempty"`
	ExpiresAt      time.Time `json:"expires_at,omitempty"`
	UsePanelUpload bool      `json:"use_panel_upload"`
}

// PresignMicroBatch issues a scoped, short-lived presigned PUT URL for an ingress node to upload
// a Zstd Parquet micro-batch directly to S3/R2 without ever handing S3 credentials to agents.
func (m *Manager) PresignMicroBatch(ctx context.Context, orgID, orgSlug, dataset, dayUTC string, sizeBytes int64, sha256Hex string) (PresignUploadGrant, error) {
	if orgID == "" {
		return PresignUploadGrant{}, fmt.Errorf("org_id is required: %w", core.ErrInvalid)
	}
	if err := telemetry.ValidateOrgSlug(orgSlug); err != nil {
		return PresignUploadGrant{}, err
	}
	if err := ValidateDataset(dataset); err != nil {
		return PresignUploadGrant{}, err
	}
	if _, err := ValidateDayUTC(dayUTC); err != nil {
		return PresignUploadGrant{}, err
	}
	if sizeBytes <= 0 || sizeBytes > maxMicroBatchBytes {
		return PresignUploadGrant{}, fmt.Errorf("micro-batch size must be 1 to %d bytes: %w", maxMicroBatchBytes, core.ErrInvalid)
	}
	if err := ValidateSHA256Hex(sha256Hex); err != nil {
		return PresignUploadGrant{}, err
	}

	cfg := core.DefaultTelemetryPlatform()
	if m.cfg.Telemetry != nil {
		var err error
		cfg, err = m.cfg.Telemetry.Settings(ctx)
		if err != nil {
			return PresignUploadGrant{}, err
		}
	}
	ca := cfg.ColdArchive
	if ca.Mode == core.ColdArchiveModeOff {
		return PresignUploadGrant{}, fmt.Errorf("cold archive storage is disabled: %w", core.ErrConflict)
	}
	if dataset == DatasetEdgeEvents && !cfg.RawIngest.Enabled {
		return PresignUploadGrant{}, fmt.Errorf("raw edge parquet ingest is disabled: %w", core.ErrConflict)
	}
	if !slices.Contains(ca.Datasets, dataset) {
		return PresignUploadGrant{}, fmt.Errorf("cold archive dataset %q is disabled: %w", dataset, core.ErrConflict)
	}
	// Local mode or encrypted mode (where panel derives per-partition XChaCha20-Poly1305 keys)
	// uses the mTLS panel relay upload path.
	if (ca.Mode != core.ColdArchiveModeS3 && ca.Mode != core.ColdArchiveModeS3Only) || ca.Encryption == core.ColdArchiveEncEncrypted {
		return PresignUploadGrant{UsePanelUpload: true}, nil
	}

	remote, err := m.openRemote(ctx, cfg)
	if err != nil || remote == nil {
		return PresignUploadGrant{UsePanelUpload: true}, nil
	}
	pr, ok := remote.(PresignRemote)
	if !ok {
		return PresignUploadGrant{UsePanelUpload: true}, nil
	}

	var idBuf [16]byte
	if _, err := rand.Read(idBuf[:]); err != nil {
		return PresignUploadGrant{}, err
	}
	grantID := "pg_" + hex.EncodeToString(idBuf[:])
	now := m.cfg.Now().UTC()
	exp := now.Add(presignGrantTTL)

	// Allocate partName and register the pending grant while still holding lockOrg so two
	// concurrent ingress nodes never receive the same part sequence number.
	unlock := m.lockOrg(orgSlug)
	mf, err := m.loadManifestForWriteLocked(ctx, orgID, orgSlug, cfg)
	if err != nil {
		unlock()
		return PresignUploadGrant{}, err
	}
	partName, err := m.nextAvailablePartNameLocked(mf, orgSlug, dataset, dayUTC, false)
	if err != nil {
		unlock()
		return PresignUploadGrant{}, err
	}
	key := partitionRemoteKey(ca.S3.Prefix, orgSlug, dataset, dayUTC, partName)
	m.grantsMu.Lock()
	m.pruneExpiredGrantsLocked(now)
	if len(m.grants) >= maxActiveGrants {
		m.grantsMu.Unlock()
		unlock()
		return PresignUploadGrant{UsePanelUpload: true}, nil
	}
	m.grants[grantID] = &pendingUploadGrant{
		ID:        grantID,
		OrgID:     orgID,
		OrgSlug:   orgSlug,
		Dataset:   dataset,
		DayUTC:    dayUTC,
		Part:      partName,
		RemoteKey: key,
		SHA256:    sha256Hex,
		SizeBytes: sizeBytes,
		ExpiresAt: exp,
	}
	m.grantsMu.Unlock()
	unlock()

	putURL, err := pr.PresignPut(ctx, key, presignGrantTTL)
	if err != nil {
		m.grantsMu.Lock()
		delete(m.grants, grantID)
		m.grantsMu.Unlock()
		return PresignUploadGrant{UsePanelUpload: true}, nil
	}

	return PresignUploadGrant{
		GrantID:   grantID,
		URL:       putURL,
		Part:      partName,
		RemoteKey: key,
		ExpiresAt: exp,
	}, nil
}

func (m *Manager) pruneExpiredGrantsLocked(now time.Time) {
	for id, g := range m.grants {
		if !g.InFlight && now.After(g.ExpiresAt) {
			delete(m.grants, id)
		}
	}
}

func (m *Manager) nextAvailablePartNameLocked(mf *OrgManifest, orgSlug, dataset, dayUTC string, encrypted bool) (string, error) {
	ext := ".parquet"
	if encrypted {
		ext = ".parquet.berth"
	}
	maxSeq := 0
	for _, p := range mf.Partitions {
		if p.Dataset == dataset && p.DayUTC == dayUTC {
			if n := parsePartSeq(p.Part); n > maxSeq {
				maxSeq = n
			}
		}
	}
	for _, pd := range mf.PendingDeletes {
		if pd.Dataset == dataset && pd.DayUTC == dayUTC {
			if n := parsePartSeq(pd.Part); n > maxSeq {
				maxSeq = n
			}
		}
	}
	// Reserve any in-flight presigned grants for the same org/dataset/day so concurrent nodes
	// never collide on part sequence numbers.
	m.grantsMu.Lock()
	now := m.cfg.Now().UTC()
	m.pruneExpiredGrantsLocked(now)
	for _, g := range m.grants {
		if g.OrgSlug == orgSlug && g.Dataset == dataset && g.DayUTC == dayUTC {
			if n := parsePartSeq(g.Part); n > maxSeq {
				maxSeq = n
			}
		}
	}
	m.grantsMu.Unlock()

	nextSeq := maxSeq + 1
	if nextSeq > 99999999 {
		return "", fmt.Errorf("cold archive part sequence overflow for %s/%s: %w", dataset, dayUTC, core.ErrConflict)
	}
	name := fmt.Sprintf("part-%04d%s", nextSeq, ext)
	if err := ValidatePartName(name); err != nil {
		return "", err
	}
	return name, nil
}

// CommitPresignedBatch verifies an object uploaded directly by an ingress node via a presigned
// PUT URL (confirming SHA-256, size, Parquet validity, and org_id isolation on every row) before
// committing it to the organization's manifest.
func (m *Manager) CommitPresignedBatch(ctx context.Context, orgID, orgSlug, grantID string) (*core.ColdArchivePartition, error) {
	if orgID == "" || grantID == "" {
		return nil, fmt.Errorf("org_id and grant_id are required: %w", core.ErrInvalid)
	}
	if err := telemetry.ValidateOrgSlug(orgSlug); err != nil {
		return nil, err
	}

	m.grantsMu.Lock()
	g, ok := m.grants[grantID]
	now := m.cfg.Now().UTC()
	if ok && (g.InFlight || now.After(g.ExpiresAt)) {
		if !g.InFlight {
			delete(m.grants, grantID)
		}
		ok = false
	}
	if ok {
		if g.OrgID != orgID || g.OrgSlug != orgSlug {
			m.grantsMu.Unlock()
			return nil, fmt.Errorf("presigned upload grant org mismatch: %w", core.ErrNotFound)
		}
		// Mark InFlight rather than deleting immediately so g.Part stays reserved across
		// verification + manifest commit and no concurrent upload/purge can collide on g.RemoteKey.
		g.InFlight = true
	}
	m.grantsMu.Unlock()
	if !ok {
		return nil, fmt.Errorf("presigned upload grant not found or expired: %w", core.ErrNotFound)
	}
	defer func() {
		m.grantsMu.Lock()
		delete(m.grants, grantID)
		m.grantsMu.Unlock()
	}()

	cfg := core.DefaultTelemetryPlatform()
	if m.cfg.Telemetry != nil {
		var err error
		cfg, err = m.cfg.Telemetry.Settings(ctx)
		if err != nil {
			return nil, err
		}
	}
	remote, err := m.openRemote(ctx, cfg)
	if err != nil || remote == nil {
		if err != nil {
			return nil, err
		}
		return nil, errors.New("cold archive remote S3 unavailable")
	}

	// Stream the uploaded object to a private temp file to verify exact size, SHA-256, Parquet
	// structure, and org_id on every row without buffering multi-MiB payloads on the Go heap.
	tmpDir, err := m.ensureTmpDir()
	if err != nil {
		return nil, err
	}
	tmpFile, err := os.CreateTemp(tmpDir, "verify-presign-*.parquet")
	if err != nil {
		return nil, err
	}
	tmpPath := tmpFile.Name()
	defer func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}()
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return nil, err
	}

	rc, err := remote.Download(ctx, g.RemoteKey)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	written, readErr := io.Copy(io.MultiWriter(tmpFile, h), io.LimitReader(rc, maxMicroBatchBytes+1))
	_ = rc.Close()
	if readErr != nil {
		return nil, fmt.Errorf("read presigned upload for verification: %w", readErr)
	}
	if written != g.SizeBytes {
		_ = remote.Remove(ctx, g.RemoteKey)
		return nil, fmt.Errorf("presigned upload size mismatch: got %d want %d: %w", written, g.SizeBytes, core.ErrInvalid)
	}
	if hex.EncodeToString(h.Sum(nil)) != g.SHA256 {
		_ = remote.Remove(ctx, g.RemoteKey)
		return nil, fmt.Errorf("presigned upload checksum mismatch: %w", core.ErrInvalid)
	}

	rowCount, minT, maxT, err := verifyParquetReaderAt(g.Dataset, orgID, g.DayUTC, tmpFile, written)
	if err != nil {
		_ = remote.Remove(ctx, g.RemoteKey)
		return nil, err
	}
	if rowCount == 0 {
		_ = remote.Remove(ctx, g.RemoteKey)
		return nil, fmt.Errorf("presigned upload contains 0 rows: %w", core.ErrInvalid)
	}

	unlock := m.lockOrg(orgSlug)
	defer unlock()

	mf, err := m.loadManifestForWriteLocked(ctx, orgID, orgSlug, cfg)
	if err != nil {
		return nil, err
	}
	part := core.ColdArchivePartition{
		OrgID:        orgID,
		OrgSlug:      orgSlug,
		Dataset:      g.Dataset,
		DayUTC:       g.DayUTC,
		Part:         g.Part,
		Encrypted:    false,
		Compacted:    false,
		RowCount:     rowCount,
		SizeBytes:    g.SizeBytes,
		SHA256:       g.SHA256,
		MinTime:      minT,
		MaxTime:      maxT,
		LocalPresent: false,
		RemoteKey:    g.RemoteKey,
		RemoteSynced: true,
		CreatedAt:    now,
	}
	// In "s3" (local cache + S3) mode, also move the verified temp file into local cache.
	if cfg.ColdArchive.Mode == core.ColdArchiveModeS3 {
		lp := partitionLocalPath(m.cfg.DataDir, orgSlug, g.Dataset, g.DayUTC, g.Part)
		archiveRoot := filepath.Join(m.cfg.DataDir, "archive")
		if err := movePrivateAtomic(archiveRoot, tmpFile, tmpPath, lp); err == nil {
			part.LocalPresent = true
		}
	}
	mf.Partitions = append(mf.Partitions, part)
	mf.UpdatedAt = now
	if err := saveManifest(m.cfg.DataDir, mf); err != nil {
		return nil, err
	}
	// Never overwrite the remote S3 manifest before post-DR hydration completes.
	if !mf.RemoteManifestPending {
		if err := remote.UploadFile(ctx, manifestRemoteKey(cfg.ColdArchive.S3.Prefix, orgSlug), manifestPath(m.cfg.DataDir, orgSlug), ""); err != nil {
			m.cfg.Log.Warn("cold archive remote manifest sync failed after presigned commit", "org", orgSlug, "err", err)
		}
	}
	return &part, nil
}

// IngestInlineBatch validates, optionally encrypts, stores, and registers a Zstd Parquet
// micro-batch delivered over mTLS gRPC (used in local mode, encrypted mode, or tests).
func (m *Manager) IngestInlineBatch(ctx context.Context, orgID, orgSlug, dataset, dayUTC string, parquetRaw []byte) (*core.ColdArchivePartition, error) {
	if orgID == "" {
		return nil, fmt.Errorf("org_id is required: %w", core.ErrInvalid)
	}
	if err := telemetry.ValidateOrgSlug(orgSlug); err != nil {
		return nil, err
	}
	if err := ValidateDataset(dataset); err != nil {
		return nil, err
	}
	if _, err := ValidateDayUTC(dayUTC); err != nil {
		return nil, err
	}
	if len(parquetRaw) == 0 || int64(len(parquetRaw)) > maxMicroBatchBytes {
		return nil, fmt.Errorf("micro-batch payload must be 1 to %d bytes: %w", maxMicroBatchBytes, core.ErrInvalid)
	}

	rowCount, minT, maxT, err := verifyParquetPayload(dataset, orgID, dayUTC, parquetRaw)
	if err != nil {
		return nil, err
	}
	if rowCount == 0 {
		return nil, fmt.Errorf("micro-batch contains 0 rows: %w", core.ErrInvalid)
	}

	cfg := core.DefaultTelemetryPlatform()
	if m.cfg.Telemetry != nil {
		cfg, err = m.cfg.Telemetry.Settings(ctx)
		if err != nil {
			return nil, err
		}
	}
	ca := cfg.ColdArchive
	if ca.Mode == core.ColdArchiveModeOff {
		return nil, fmt.Errorf("cold archive storage is disabled: %w", core.ErrConflict)
	}
	if dataset == DatasetEdgeEvents && !cfg.RawIngest.Enabled {
		return nil, fmt.Errorf("raw edge parquet ingest is disabled: %w", core.ErrConflict)
	}
	if !slices.Contains(ca.Datasets, dataset) {
		return nil, fmt.Errorf("cold archive dataset %q is disabled: %w", dataset, core.ErrConflict)
	}
	encrypted := ca.Encryption != core.ColdArchiveEncPlaintext

	var rootKey []byte
	if encrypted {
		rootKey, err = m.ensureDataKey(ctx, true)
		if err != nil {
			return nil, err
		}
		defer clear(rootKey)
	}

	unlock := m.lockOrg(orgSlug)
	defer unlock()

	mf, err := m.loadManifestForWriteLocked(ctx, orgID, orgSlug, cfg)
	if err != nil {
		return nil, err
	}
	partName, err := m.nextAvailablePartNameLocked(mf, orgSlug, dataset, dayUTC, encrypted)
	if err != nil {
		return nil, err
	}

	onDiskBytes := parquetRaw
	if encrypted {
		partKey := derivePartitionKey(rootKey, orgID, dataset, dayUTC, partName)
		var encBuf bytes.Buffer
		ew, err := disaster.NewEncryptedWriter(&encBuf, partKey)
		clear(partKey)
		if err != nil {
			return nil, err
		}
		if _, err := ew.Write(parquetRaw); err != nil {
			return nil, err
		}
		if err := ew.Close(); err != nil {
			return nil, err
		}
		onDiskBytes = encBuf.Bytes()
	}

	sum := sha256.Sum256(onDiskBytes)
	sumHex := hex.EncodeToString(sum[:])
	archiveRoot := filepath.Join(m.cfg.DataDir, "archive")
	dstPath := partitionLocalPath(m.cfg.DataDir, orgSlug, dataset, dayUTC, partName)
	if err := writePrivateAtomic(archiveRoot, dstPath, onDiskBytes); err != nil {
		return nil, err
	}

	now := m.cfg.Now().UTC()
	part := core.ColdArchivePartition{
		OrgID:        orgID,
		OrgSlug:      orgSlug,
		Dataset:      dataset,
		DayUTC:       dayUTC,
		Part:         partName,
		Encrypted:    encrypted,
		Compacted:    false,
		RowCount:     rowCount,
		SizeBytes:    int64(len(onDiskBytes)),
		SHA256:       sumHex,
		MinTime:      minT,
		MaxTime:      maxT,
		LocalPresent: true,
		CreatedAt:    now,
	}

	// Best-effort immediate S3/R2 sync when S3 mode is enabled (SweepAll retries if offline).
	var remote Remote
	if ca.Mode == core.ColdArchiveModeS3 || ca.Mode == core.ColdArchiveModeS3Only {
		if r, rerr := m.openRemote(ctx, cfg); rerr == nil && r != nil {
			remote = r
			remoteKey := partitionRemoteKey(ca.S3.Prefix, orgSlug, dataset, dayUTC, partName)
			if uerr := remote.UploadFile(ctx, remoteKey, dstPath, sumHex); uerr == nil {
				part.RemoteKey = remoteKey
				part.RemoteSynced = true
				if ca.Mode == core.ColdArchiveModeS3Only {
					if rmErr := os.Remove(dstPath); rmErr == nil || errors.Is(rmErr, os.ErrNotExist) {
						part.LocalPresent = false
					}
				}
			}
		}
	}

	mf.Partitions = append(mf.Partitions, part)
	mf.UpdatedAt = now
	if err := saveManifest(m.cfg.DataDir, mf); err != nil {
		return nil, err
	}
	if part.RemoteSynced && !mf.RemoteManifestPending && remote != nil {
		_ = remote.UploadFile(ctx, manifestRemoteKey(ca.S3.Prefix, orgSlug), manifestPath(m.cfg.DataDir, orgSlug), "")
	}
	return &part, nil
}

func writePrivateAtomic(archiveRoot, dstPath string, data []byte) error {
	if err := rejectSymlinkComponents(archiveRoot, dstPath); err != nil {
		return err
	}
	dir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := rejectSymlinkComponents(archiveRoot, dstPath); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".ingest-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return err
	}
	ok = true
	_ = syncDir(dir)
	return nil
}

func movePrivateAtomic(archiveRoot string, tmpFile *os.File, tmpPath, dstPath string) error {
	if err := rejectSymlinkComponents(archiveRoot, dstPath); err != nil {
		return err
	}
	dir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := rejectSymlinkComponents(archiveRoot, dstPath); err != nil {
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return err
	}
	_ = syncDir(dir)
	return nil
}

// verifyParquetPayload opens raw Parquet bytes in memory, verifies structural integrity and
// enforces that EVERY row carries OrgID == expectedOrgID and falls within expectedDayUTC.
func verifyParquetPayload(dataset, expectedOrgID, expectedDayUTC string, raw []byte) (rowCount int64, minT, maxT time.Time, err error) {
	return verifyParquetReaderAt(dataset, expectedOrgID, expectedDayUTC, bytes.NewReader(raw), int64(len(raw)))
}

var (
	edgeEventsSchema = parquet.SchemaOf(EdgeEventRow{})
	wafEventsSchema  = parquet.SchemaOf(WAFEventRow{})
	otelTracesSchema = parquet.SchemaOf(OTelTraceRow{})
)

func expectedDatasetSchema(dataset string) (*parquet.Schema, string, int64, error) {
	switch dataset {
	case DatasetEdgeEvents:
		return edgeEventsSchema, "at_ns", 192, nil
	case DatasetWAFEvents:
		return wafEventsSchema, "at_ns", 192, nil
	case DatasetOTelTraces:
		return otelTracesSchema, "started_at_ns", 256, nil
	default:
		return nil, "", 0, ValidateDataset(dataset)
	}
}

func validateParquetFooterDecompressedSize(meta *format.FileMetaData) error {
	if meta == nil {
		return nil
	}
	var metaUncompressed int64
	for _, rgMeta := range meta.RowGroups {
		if rgMeta.TotalByteSize < 0 || rgMeta.TotalByteSize > maxDecompressedPartitionBytes {
			return fmt.Errorf("invalid parquet row group byte size: %w", core.ErrInvalid)
		}
		var rgColSum int64
		for _, col := range rgMeta.Columns {
			sz := col.MetaData.TotalUncompressedSize
			if sz < 0 {
				return fmt.Errorf("invalid parquet column byte size: %w", core.ErrInvalid)
			}
			if sz > maxDecompressedPartitionBytes-rgColSum {
				return fmt.Errorf("parquet payload exceeds decompressed safety cap: %w", core.ErrInvalid)
			}
			rgColSum += sz
		}
		rgBytes := max(rgMeta.TotalByteSize, rgColSum)
		if rgBytes > maxDecompressedPartitionBytes-metaUncompressed {
			return fmt.Errorf("parquet payload exceeds decompressed safety cap: %w", core.ErrInvalid)
		}
		metaUncompressed += rgBytes
	}
	return nil
}

func validateParquetSchema(got, want *parquet.Schema) error {
	if got == nil || want == nil {
		return fmt.Errorf("missing parquet schema: %w", core.ErrInvalid)
	}
	for _, colPath := range want.Columns() {
		wantCol, ok := want.Lookup(colPath...)
		if !ok || wantCol.Node == nil {
			continue
		}
		gotCol, ok := got.Lookup(colPath...)
		if !ok || gotCol.Node == nil || !gotCol.Node.Leaf() {
			return fmt.Errorf("parquet payload missing column %q: %w", strings.Join(colPath, "."), core.ErrInvalid)
		}
		if gotCol.Node.Type().Kind() != wantCol.Node.Type().Kind() {
			return fmt.Errorf("parquet column %q has physical type %s, want %s: %w",
				strings.Join(colPath, "."), gotCol.Node.Type().Kind(), wantCol.Node.Type().Kind(), core.ErrInvalid)
		}
		if gotCol.MaxRepetitionLevel != wantCol.MaxRepetitionLevel ||
			gotCol.MaxDefinitionLevel != wantCol.MaxDefinitionLevel ||
			gotCol.Node.Repeated() != wantCol.Node.Repeated() ||
			gotCol.Node.Optional() != wantCol.Node.Optional() ||
			gotCol.Node.Required() != wantCol.Node.Required() {
			return fmt.Errorf("parquet column %q repetition/optionality mismatch: %w", strings.Join(colPath, "."), core.ErrInvalid)
		}
	}
	return nil
}

func verifyParquetReaderAt(dataset, expectedOrgID, expectedDayUTC string, ra io.ReaderAt, size int64) (rowCount int64, minT, maxT time.Time, err error) {
	dayStart, derr := ValidateDayUTC(expectedDayUTC)
	if derr != nil {
		return 0, time.Time{}, time.Time{}, derr
	}
	wantSchema, tsColName, minRowEstimate, serr := expectedDatasetSchema(dataset)
	if serr != nil {
		return 0, time.Time{}, time.Time{}, serr
	}

	dayStartNS := dayStart.UnixNano()
	dayEndNS := dayStart.Add(24 * time.Hour).UnixNano()

	// Skip PageIndex/ColumnIndex parsing during ingest verification; we validate the full schema
	// upfront and scan org_id + timestamp columns.
	pf, err := parquet.OpenFile(ra, size, parquet.SkipPageIndex(true))
	if err != nil {
		return 0, time.Time{}, time.Time{}, fmt.Errorf("invalid parquet payload: %w", core.ErrInvalid)
	}

	// Enforce decompressed safety cap upfront from footer metadata before reading any pages.
	if err := validateParquetFooterDecompressedSize(pf.Metadata()); err != nil {
		return 0, time.Time{}, time.Time{}, err
	}

	schema := pf.Schema()
	if err := validateParquetSchema(schema, wantSchema); err != nil {
		return 0, time.Time{}, time.Time{}, err
	}
	orgCol, ok := schema.Lookup("org_id")
	if !ok || orgCol.MaxRepetitionLevel != 0 {
		return 0, time.Time{}, time.Time{}, fmt.Errorf("parquet payload missing org_id column: %w", core.ErrInvalid)
	}
	tsCol, ok := schema.Lookup(tsColName)
	if !ok || tsCol.MaxRepetitionLevel != 0 {
		return 0, time.Time{}, time.Time{}, fmt.Errorf("parquet payload missing %s column: %w", tsColName, core.ErrInvalid)
	}

	expectedOrgBytes := []byte(expectedOrgID)
	valBuf := make([]parquet.Value, 1024)
	i64Buf := make([]int64, 1024)
	var (
		hasMinMax      bool
		minNS, maxNS   int64
		scannedEst     int64
		scannedRawSize int64
	)

	for _, rg := range pf.RowGroups() {
		rgRows := rg.NumRows()
		if rgRows < 0 {
			return 0, time.Time{}, time.Time{}, fmt.Errorf("invalid parquet row group row count: %w", core.ErrInvalid)
		}
		if rgRows == 0 {
			continue
		}
		chunks := rg.ColumnChunks()
		if orgCol.ColumnIndex < 0 || orgCol.ColumnIndex >= len(chunks) ||
			tsCol.ColumnIndex < 0 || tsCol.ColumnIndex >= len(chunks) {
			return 0, time.Time{}, time.Time{}, fmt.Errorf("parquet row group missing required column chunks: %w", core.ErrInvalid)
		}

		// 1. Scan ONLY org_id column chunk and verify every row equals expectedOrgID.
		orgPages := chunks[orgCol.ColumnIndex].Pages()
		var orgSeen int64
		for {
			pg, perr := orgPages.ReadPage()
			if perr == io.EOF {
				break
			}
			if perr != nil {
				_ = orgPages.Close()
				return 0, time.Time{}, time.Time{}, fmt.Errorf("read %s parquet org_id page: %w", dataset, core.ErrInvalid)
			}
			pgSize := pg.Size()
			if pgSize < 0 || pgSize > maxDecompressedPartitionBytes-scannedRawSize {
				_ = orgPages.Close()
				return 0, time.Time{}, time.Time{}, fmt.Errorf("parquet payload exceeds decompressed safety cap: %w", core.ErrInvalid)
			}
			scannedRawSize += pgSize
			if pg.NumNulls() > 0 {
				_ = orgPages.Close()
				return 0, time.Time{}, time.Time{}, fmt.Errorf("parquet payload contains foreign org_id: %w", core.ErrInvalid)
			}
			vr := pg.Values()
			for {
				n, verr := vr.ReadValues(valBuf)
				for i := 0; i < n; i++ {
					v := valBuf[i]
					if v.IsNull() {
						_ = orgPages.Close()
						return 0, time.Time{}, time.Time{}, fmt.Errorf("parquet payload contains foreign org_id: %w", core.ErrInvalid)
					}
					k := v.Kind()
					if (k != parquet.ByteArray && k != parquet.FixedLenByteArray) || !bytes.Equal(v.ByteArray(), expectedOrgBytes) {
						_ = orgPages.Close()
						return 0, time.Time{}, time.Time{}, fmt.Errorf("parquet payload contains foreign org_id: %w", core.ErrInvalid)
					}
					orgSeen++
					estDelta := minRowEstimate + int64(len(expectedOrgBytes))
					if estDelta > maxDecompressedPartitionBytes-scannedEst {
						_ = orgPages.Close()
						return 0, time.Time{}, time.Time{}, fmt.Errorf("parquet payload exceeds decompressed safety cap: %w", core.ErrInvalid)
					}
					scannedEst += estDelta
				}
				if verr == io.EOF {
					break
				}
				if verr != nil {
					_ = orgPages.Close()
					return 0, time.Time{}, time.Time{}, fmt.Errorf("read %s parquet org_id values: %w", dataset, core.ErrInvalid)
				}
			}
		}
		_ = orgPages.Close()
		if orgSeen != rgRows {
			return 0, time.Time{}, time.Time{}, fmt.Errorf("parquet org_id row count mismatch: %w", core.ErrInvalid)
		}

		// 2. Scan ONLY timestamp column chunk (int64) and verify every row falls within expectedDayUTC.
		tsPages := chunks[tsCol.ColumnIndex].Pages()
		var tsSeen int64
		for {
			pg, perr := tsPages.ReadPage()
			if perr == io.EOF {
				break
			}
			if perr != nil {
				_ = tsPages.Close()
				return 0, time.Time{}, time.Time{}, fmt.Errorf("read %s parquet timestamp page: %w", dataset, core.ErrInvalid)
			}
			pgSize := pg.Size()
			if pgSize < 0 || pgSize > maxDecompressedPartitionBytes-scannedRawSize {
				_ = tsPages.Close()
				return 0, time.Time{}, time.Time{}, fmt.Errorf("parquet payload exceeds decompressed safety cap: %w", core.ErrInvalid)
			}
			scannedRawSize += pgSize
			if pg.NumNulls() > 0 {
				_ = tsPages.Close()
				return 0, time.Time{}, time.Time{}, fmt.Errorf("parquet row contains null timestamp: %w", core.ErrInvalid)
			}
			vr := pg.Values()
			if i64r, ok := vr.(parquet.Int64Reader); ok {
				for {
					n, verr := i64r.ReadInt64s(i64Buf)
					for i := 0; i < n; i++ {
						ns := i64Buf[i]
						if ns < dayStartNS || ns >= dayEndNS {
							_ = tsPages.Close()
							ts := time.Unix(0, ns).UTC()
							return 0, time.Time{}, time.Time{}, fmt.Errorf("parquet row timestamp %s outside declared day_utc %s: %w", ts.Format(time.RFC3339), expectedDayUTC, core.ErrInvalid)
						}
						if !hasMinMax {
							minNS, maxNS = ns, ns
							hasMinMax = true
						} else {
							if ns < minNS {
								minNS = ns
							}
							if ns > maxNS {
								maxNS = ns
							}
						}
						tsSeen++
					}
					if verr == io.EOF {
						break
					}
					if verr != nil {
						_ = tsPages.Close()
						return 0, time.Time{}, time.Time{}, fmt.Errorf("read %s parquet timestamp values: %w", dataset, core.ErrInvalid)
					}
				}
			} else {
				for {
					n, verr := vr.ReadValues(valBuf)
					for i := 0; i < n; i++ {
						v := valBuf[i]
						if v.IsNull() || v.Kind() != parquet.Int64 {
							_ = tsPages.Close()
							return 0, time.Time{}, time.Time{}, fmt.Errorf("parquet row contains invalid timestamp type: %w", core.ErrInvalid)
						}
						ns := v.Int64()
						if ns < dayStartNS || ns >= dayEndNS {
							_ = tsPages.Close()
							ts := time.Unix(0, ns).UTC()
							return 0, time.Time{}, time.Time{}, fmt.Errorf("parquet row timestamp %s outside declared day_utc %s: %w", ts.Format(time.RFC3339), expectedDayUTC, core.ErrInvalid)
						}
						if !hasMinMax {
							minNS, maxNS = ns, ns
							hasMinMax = true
						} else {
							if ns < minNS {
								minNS = ns
							}
							if ns > maxNS {
								maxNS = ns
							}
						}
						tsSeen++
					}
					if verr == io.EOF {
						break
					}
					if verr != nil {
						_ = tsPages.Close()
						return 0, time.Time{}, time.Time{}, fmt.Errorf("read %s parquet timestamp values: %w", dataset, core.ErrInvalid)
					}
				}
			}
		}
		_ = tsPages.Close()
		if tsSeen != rgRows {
			return 0, time.Time{}, time.Time{}, fmt.Errorf("parquet timestamp row count mismatch: %w", core.ErrInvalid)
		}
		if rgRows > math.MaxInt64-rowCount {
			return 0, time.Time{}, time.Time{}, fmt.Errorf("parquet row count overflow: %w", core.ErrInvalid)
		}
		rowCount += rgRows
	}

	if hasMinMax {
		minT = time.Unix(0, minNS).UTC()
		maxT = time.Unix(0, maxNS).UTC()
	}
	return rowCount, minT, maxT, nil
}

// LookupEdgeRequest scans all archived edge-events Parquet parts for one UTC day for matching
// request_id (at most 100 rows returned).
func (m *Manager) LookupEdgeRequest(ctx context.Context, orgID, orgSlug, dayUTC, requestID string) ([]EdgeEventRow, error) {
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return nil, fmt.Errorf("request_id is required: %w", core.ErrInvalid)
	}
	parts, pm, err := m.dayPartEntries(orgID, orgSlug, DatasetEdgeEvents, dayUTC)
	if err != nil {
		return nil, err
	}
	sess := m.newLookupSession(orgID, orgSlug)
	defer sess.close()

	out := []EdgeEventRow{}
	var respBytes int64
	for _, part := range parts {
		if len(out) >= 100 || respBytes >= maxLookupResponseBytes {
			break
		}
		f, cleanup, err := sess.openPartPlain(ctx, part)
		if err != nil {
			if errors.Is(err, core.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		scanErr := readParquetRowsFromFile[EdgeEventRow](f, func(row EdgeEventRow) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if orgID != "" && row.OrgID != orgID {
				return nil
			}
			if pm.matchEdge(row) {
				return nil
			}
			if row.RequestID == requestID {
				rb := estimatedRowBytes(row)
				if len(out) > 0 && respBytes+rb > maxLookupResponseBytes {
					return io.EOF
				}
				out = append(out, row)
				respBytes += rb
				if len(out) >= 100 || respBytes >= maxLookupResponseBytes {
					return io.EOF
				}
			}
			return nil
		})
		cleanup()
		if scanErr != nil {
			return nil, scanErr
		}
	}
	return out, nil
}
