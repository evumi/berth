package coldarchive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/telemetry"
)

const (
	compactedRowGroupRows  = 65536
	maxCompactedPartBytes  = 256 << 20 // stay comfortably under maxExportPartitionBytes (512 MiB)
	maxCompactionBatchRows = 131_072   // 2 full RowGroups; keeps peak sort heap well within GOMEMLIMIT=128MiB
	stageMaxConcurrency    = 8         // bounded parallel S3/decrypt staging workers per query
)

// CompactionReport summarizes the result of a Parquet compaction pass.
type CompactionReport struct {
	OrgSlug               string `json:"org_slug,omitempty"`
	GroupsCompacted       int    `json:"groups_compacted"`
	SourcePartsMerged     int    `json:"source_parts_merged"`
	CompactedPartsWritten int    `json:"compacted_parts_written"`
	RowsCompacted         int64  `json:"rows_compacted"`
	BytesBefore           int64  `json:"bytes_before"`
	BytesAfter            int64  `json:"bytes_after"`
}

// StagedQueryPartitions summarizes verified, decrypted Parquet files prepared for a scoped
// read-only DuckDB query.
type StagedQueryPartitions struct {
	Files          []string
	PartitionCount int
	TotalBytes     int64
	TotalRows      int64
}

// CompactOrg merges micro-batch Parquet parts for one organization into sorted, RowGroup-optimized
// daily Parquet files. When force is false, only (dataset, day_utc) groups with at least
// CompactionMinParts parts (or completed past days with >= 2 parts) are compacted.
func (m *Manager) CompactOrg(ctx context.Context, orgID, orgSlug string, force bool) (CompactionReport, error) {
	if orgID == "" {
		return CompactionReport{}, fmt.Errorf("org_id is required: %w", core.ErrInvalid)
	}
	if err := telemetry.ValidateOrgSlug(orgSlug); err != nil {
		return CompactionReport{}, err
	}
	cfg := core.DefaultTelemetryPlatform()
	if m.cfg.Telemetry != nil {
		var err error
		cfg, err = m.cfg.Telemetry.Settings(ctx)
		if err != nil {
			return CompactionReport{}, err
		}
	}
	unlock := m.lockOrg(orgSlug)
	defer unlock()

	mf, err := loadManifest(m.cfg.DataDir, orgID, orgSlug)
	if err != nil {
		return CompactionReport{}, err
	}
	return m.compactOrgLocked(ctx, orgID, orgSlug, mf, cfg, force)
}

// CompactAll runs Parquet compaction across all organizations in the main store.
func (m *Manager) CompactAll(ctx context.Context) (CompactionReport, error) {
	var total CompactionReport
	if m.cfg.MainStore == nil {
		return total, nil
	}
	orgs, err := m.cfg.MainStore.System().ListOrgs(ctx)
	if err != nil {
		return total, err
	}
	var firstErr error
	for _, o := range orgs {
		if ctx.Err() != nil {
			return total, ctx.Err()
		}
		if o.Slug == "" || telemetry.ValidateOrgSlug(o.Slug) != nil {
			continue
		}
		rep, cerr := m.CompactOrg(ctx, o.ID, o.Slug, false)
		total.GroupsCompacted += rep.GroupsCompacted
		total.SourcePartsMerged += rep.SourcePartsMerged
		total.CompactedPartsWritten += rep.CompactedPartsWritten
		total.RowsCompacted += rep.RowsCompacted
		total.BytesBefore += rep.BytesBefore
		total.BytesAfter += rep.BytesAfter
		if cerr != nil && firstErr == nil {
			firstErr = cerr
		}
	}
	return total, firstErr
}

func (m *Manager) compactOrgLocked(ctx context.Context, orgID, orgSlug string, mf *OrgManifest, cfg core.TelemetryPlatform, force bool) (CompactionReport, error) {
	rep := CompactionReport{OrgSlug: orgSlug}
	ca := cfg.ColdArchive
	if ca.Mode == core.ColdArchiveModeOff {
		return rep, nil
	}
	s3Mode := ca.Mode == core.ColdArchiveModeS3 || ca.Mode == core.ColdArchiveModeS3Only
	if mf == nil {
		return rep, nil
	}
	if mf.RemoteManifestPending {
		if s3Mode {
			return rep, nil
		}
		// Local-only mode has no remote bucket manifest to hydrate from; clear the
		// post-DR marker so compaction is never silently disabled after restore.
		mf.RemoteManifestPending = false
		mf.UpdatedAt = m.cfg.Now().UTC()
		if err := saveManifest(m.cfg.DataDir, mf); err != nil {
			return rep, err
		}
	}
	if len(mf.Partitions) < 2 {
		return rep, nil
	}
	minParts := cfg.RawIngest.CompactionMinParts
	if minParts < core.CompactionMinPartsLower {
		minParts = core.CompactionDefaultMinParts
	}
	targetMB := cfg.RawIngest.CompactionTargetMB
	if targetMB < core.CompactionMinTargetMB {
		targetMB = core.CompactionDefaultTargetMB
	}
	targetBytes := min(int64(targetMB)<<20, maxCompactedPartBytes)
	now := m.cfg.Now().UTC()
	todayUTC := now.Format("2006-01-02")

	type groupKey struct {
		dataset string
		dayUTC  string
	}
	groups := map[groupKey][]int{}
	for idx, p := range mf.Partitions {
		if p.Compacted {
			continue
		}
		gk := groupKey{dataset: p.Dataset, dayUTC: p.DayUTC}
		groups[gk] = append(groups[gk], idx)
	}

	keys := make([]groupKey, 0, len(groups))
	for gk, idxs := range groups {
		eligible := len(idxs) >= minParts ||
			(force && len(idxs) >= 2) ||
			(gk.dataset == DatasetEdgeEvents && gk.dayUTC < todayUTC && len(idxs) >= 2)
		if eligible {
			keys = append(keys, gk)
		}
	}
	if len(keys) == 0 {
		return rep, nil
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].dataset != keys[j].dataset {
			return keys[i].dataset < keys[j].dataset
		}
		return keys[i].dayUTC < keys[j].dayUTC
	})

	encrypted := ca.Encryption != core.ColdArchiveEncPlaintext
	var rootKey []byte
	needDecKey := encrypted
	if !needDecKey {
		for _, gk := range keys {
			for _, idx := range groups[gk] {
				if mf.Partitions[idx].Encrypted {
					needDecKey = true
					break
				}
			}
			if needDecKey {
				break
			}
		}
	}
	if needDecKey {
		var err error
		rootKey, err = m.ensureDataKey(ctx, encrypted)
		if err != nil {
			return rep, err
		}
		defer clear(rootKey)
	}
	var remote Remote
	if s3Mode {
		var rerr error
		remote, rerr = m.openRemote(ctx, cfg)
		if rerr != nil {
			return rep, rerr
		}
	}

	pm := newPurgeMatcher(mf.PendingPurges)
	archiveRoot := filepath.Join(m.cfg.DataDir, "archive")
	baseTmpDir, err := m.ensureTmpDir()
	if err != nil {
		return rep, err
	}
	var firstErr error

	for _, gk := range keys {
		if ctx.Err() != nil {
			return rep, ctx.Err()
		}
		// Collect uncompacted parts for (dataset, day_utc) and split into size- and row-bounded
		// compaction batches honoring CompactionTargetMB so peak RAM stays bounded and no output
		// partition can ever exceed maxExportPartitionBytes (512 MiB).
		var allUncompacted []core.ColdArchivePartition
		for _, p := range mf.Partitions {
			if p.Dataset == gk.dataset && p.DayUTC == gk.dayUTC && !p.Compacted {
				allUncompacted = append(allUncompacted, p)
			}
		}
		if len(allUncompacted) < 2 {
			continue
		}
		sort.Slice(allUncompacted, func(i, j int) bool { return allUncompacted[i].Part < allUncompacted[j].Part })

		var batches [][]core.ColdArchivePartition
		var curBatch []core.ColdArchivePartition
		var curBytes, curRows int64
		for _, p := range allUncompacted {
			if len(curBatch) >= 2 && (curBytes+p.SizeBytes > targetBytes || curRows+p.RowCount > maxCompactionBatchRows) {
				batches = append(batches, curBatch)
				curBatch = nil
				curBytes = 0
				curRows = 0
			}
			curBatch = append(curBatch, p)
			curBytes += p.SizeBytes
			curRows += p.RowCount
		}
		if len(curBatch) >= 2 {
			batches = append(batches, curBatch)
		}

		groupMerged := false
		for _, srcParts := range batches {
			if ctx.Err() != nil {
				return rep, ctx.Err()
			}
			// Stage & decrypt source parts into a private dir under <DataDir>/archive/.tmp
			// (never system /tmp tmpfs) so crash leftovers are reaped by cleanupStaleTmp.
			tmpDir, err := os.MkdirTemp(baseTmpDir, "compact-*")
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}

			plainPaths := make([]string, 0, len(srcParts))
			var srcBytes int64
			stageOK := true
			for i, sp := range srcParts {
				srcBytes += sp.SizeBytes
				plainPath := filepath.Join(tmpDir, fmt.Sprintf("src-%04d.parquet", i))
				if err := m.copyPartitionPlainLocked(ctx, orgID, orgSlug, sp, cfg, remote, rootKey, plainPath); err != nil {
					if firstErr == nil {
						firstErr = err
					}
					stageOK = false
					break
				}
				plainPaths = append(plainPaths, plainPath)
			}
			if !stageOK {
				_ = os.RemoveAll(tmpDir)
				continue
			}

			newPartName, err := m.nextAvailablePartNameLocked(mf, orgSlug, gk.dataset, gk.dayUTC, encrypted)
			if err != nil {
				_ = os.RemoveAll(tmpDir)
				if firstErr == nil {
					firstErr = err
				}
				continue
			}

			var partKey []byte
			if encrypted {
				partKey = derivePartitionKey(rootKey, orgID, gk.dataset, gk.dayUTC, newPartName)
			}
			outTmp := filepath.Join(tmpDir, newPartName)
			newRows, newSize, newSHA, minT, maxT, writeErr := writeCompactedDataset(gk.dataset, orgID, plainPaths, pm, outTmp, partKey)
			clear(partKey)
			if writeErr != nil {
				_ = os.RemoveAll(tmpDir)
				if firstErr == nil {
					firstErr = writeErr
				}
				continue
			}
			if newSize > maxExportPartitionBytes {
				_ = os.RemoveAll(tmpDir)
				if firstErr == nil {
					firstErr = fmt.Errorf("compacted partition %s exceeds %d byte reader cap: %w", newPartName, maxExportPartitionBytes, core.ErrConflict)
				}
				continue
			}

			var newPart *core.ColdArchivePartition
			if newRows > 0 {
				dstPath := partitionLocalPath(m.cfg.DataDir, orgSlug, gk.dataset, gk.dayUTC, newPartName)
				if err := rejectSymlinkComponents(archiveRoot, dstPath); err != nil {
					_ = os.RemoveAll(tmpDir)
					if firstErr == nil {
						firstErr = err
					}
					continue
				}
				if err := os.MkdirAll(filepath.Dir(dstPath), 0o700); err != nil {
					_ = os.RemoveAll(tmpDir)
					if firstErr == nil {
						firstErr = err
					}
					continue
				}
				if err := rejectSymlinkComponents(archiveRoot, dstPath); err != nil {
					_ = os.RemoveAll(tmpDir)
					if firstErr == nil {
						firstErr = err
					}
					continue
				}
				if err := os.Chmod(outTmp, 0o600); err != nil {
					_ = os.RemoveAll(tmpDir)
					if firstErr == nil {
						firstErr = err
					}
					continue
				}
				// Same-filesystem atomic rename avoids reading the entire compacted file into RAM.
				if err := os.Rename(outTmp, dstPath); err != nil {
					_ = os.RemoveAll(tmpDir)
					if firstErr == nil {
						firstErr = err
					}
					continue
				}
				_ = syncDir(filepath.Dir(dstPath))

				p := core.ColdArchivePartition{
					OrgID:        orgID,
					OrgSlug:      orgSlug,
					Dataset:      gk.dataset,
					DayUTC:       gk.dayUTC,
					Part:         newPartName,
					Encrypted:    encrypted,
					Compacted:    true,
					RowCount:     newRows,
					SizeBytes:    newSize,
					SHA256:       newSHA,
					MinTime:      minT,
					MaxTime:      maxT,
					LocalPresent: true,
					CreatedAt:    now,
				}
				if s3Mode {
					if remote == nil {
						_ = os.Remove(dstPath)
						_ = os.RemoveAll(tmpDir)
						if firstErr == nil {
							firstErr = errors.New("cold archive remote S3 unavailable for compaction")
						}
						continue
					}
					rk := partitionRemoteKey(ca.S3.Prefix, orgSlug, gk.dataset, gk.dayUTC, newPartName)
					if uerr := remote.UploadFile(ctx, rk, dstPath, newSHA); uerr != nil {
						_ = os.Remove(dstPath)
						_ = os.RemoveAll(tmpDir)
						if firstErr == nil {
							firstErr = uerr
						}
						continue
					}
					p.RemoteKey = rk
					p.RemoteSynced = true
					if ca.Mode == core.ColdArchiveModeS3Only {
						if rmErr := os.Remove(dstPath); rmErr == nil || errors.Is(rmErr, os.ErrNotExist) {
							p.LocalPresent = false
						}
					}
				}
				newPart = &p
			}
			_ = os.RemoveAll(tmpDir)

			// Atomically swap superseded micro-parts for the compacted part in manifest.json and
			// record superseded files in PendingDeletes so crashes never orphan local or S3 files.
			superseded := make(map[string]bool, len(srcParts))
			var deletes []PendingDelete
			for _, sp := range srcParts {
				superseded[sp.Part] = true
				deletes = append(deletes, PendingDelete{
					Dataset:      sp.Dataset,
					DayUTC:       sp.DayUTC,
					Part:         sp.Part,
					LocalPresent: sp.LocalPresent,
					RemoteKey:    sp.RemoteKey,
				})
			}
			nextParts := make([]core.ColdArchivePartition, 0, len(mf.Partitions)-len(srcParts)+1)
			for _, p := range mf.Partitions {
				if p.Dataset == gk.dataset && p.DayUTC == gk.dayUTC && superseded[p.Part] {
					continue
				}
				nextParts = append(nextParts, p)
			}
			if newPart != nil {
				nextParts = append(nextParts, *newPart)
			}
			mf.Partitions = nextParts
			mergePendingDeletes(&mf.PendingDeletes, deletes)
			mf.UpdatedAt = now
			if err := saveManifest(m.cfg.DataDir, mf); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			if remote != nil && !mf.RemoteManifestPending {
				_ = remote.UploadFile(ctx, manifestRemoteKey(ca.S3.Prefix, orgSlug), manifestPath(m.cfg.DataDir, orgSlug), "")
			}
			// Immediately drain PendingDeletes (superseded micro-parts).
			for _, sp := range srcParts {
				m.plainCache.evictPart(orgSlug, sp.Dataset, sp.DayUTC, sp.Part)
			}
			getRemote := func() (Remote, error) { return remote, nil }
			_, _ = m.drainPendingDeletesLocked(ctx, orgSlug, mf, cfg, getRemote, now)

			groupMerged = true
			rep.SourcePartsMerged += len(srcParts)
			if newPart != nil {
				rep.CompactedPartsWritten++
				rep.BytesAfter += newSize
			}
			rep.RowsCompacted += newRows
			rep.BytesBefore += srcBytes
		}
		if groupMerged {
			rep.GroupsCompacted++
		}
	}

	return rep, firstErr
}

func (m *Manager) copyPartitionPlainLocked(ctx context.Context, orgID, orgSlug string, p core.ColdArchivePartition, cfg core.TelemetryPlatform, remote Remote, rootKey []byte, dstPlainPath string) error {
	var decKey []byte
	if p.Encrypted {
		rk := rootKey
		if len(rk) != 32 {
			loaded, err := m.ensureDataKey(ctx, false)
			if err != nil {
				return err
			}
			rk = loaded
			defer clear(loaded)
		}
		decKey = derivePartitionKey(rk, orgID, p.Dataset, p.DayUTC, p.Part)
		defer clear(decKey)
	}

	var src io.ReadCloser
	archiveRoot := filepath.Join(m.cfg.DataDir, "archive")
	lp := partitionLocalPath(m.cfg.DataDir, orgSlug, p.Dataset, p.DayUTC, p.Part)
	if p.LocalPresent {
		if err := rejectSymlinkComponents(archiveRoot, lp); err != nil {
			return err
		}
		f, err := os.Open(lp)
		if err == nil {
			src = f
		}
	}
	if src == nil {
		if !p.RemoteSynced || p.RemoteKey == "" || remote == nil {
			return fmt.Errorf("cold archive part %s unavailable locally or remotely: %w", p.Part, core.ErrNotFound)
		}
		if err := validateRemoteKeyScope(p.RemoteKey, cfg.ColdArchive.S3.Prefix, true, orgSlug, p.Dataset, p.DayUTC, p.Part); err != nil {
			return err
		}
		rc, err := remote.Download(ctx, p.RemoteKey)
		if err != nil {
			return err
		}
		src = rc
	}
	defer src.Close()

	out, err := os.OpenFile(dstPlainPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	copyErr := copyAndVerifyStream(src, p.SHA256, p.Encrypted, decKey, out)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(dstPlainPath)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(dstPlainPath)
		return closeErr
	}
	return nil
}

func writeCompactedDataset(dataset, expectedOrgID string, plainPaths []string, pm purgeMatcher, dstPath string, encryptKey []byte) (int64, int64, string, time.Time, time.Time, error) {
	var minT, maxT time.Time
	switch dataset {
	case DatasetEdgeEvents:
		var all []EdgeEventRow
		for _, p := range plainPaths {
			if err := readParquetRows[EdgeEventRow](p, func(r EdgeEventRow) error {
				if r.OrgID != expectedOrgID || pm.matchEdge(r) {
					return nil
				}
				all = append(all, r)
				return nil
			}); err != nil {
				return 0, 0, "", time.Time{}, time.Time{}, err
			}
		}
		if len(all) == 0 {
			return 0, 0, "", time.Time{}, time.Time{}, nil
		}
		sort.Slice(all, func(i, j int) bool {
			if all[i].ServiceID != all[j].ServiceID {
				return all[i].ServiceID < all[j].ServiceID
			}
			if all[i].Host != all[j].Host {
				return all[i].Host < all[j].Host
			}
			return all[i].AtNS < all[j].AtNS
		})
		rows, size, sum, err := writeParquetFileWithRowGroup[EdgeEventRow](dstPath, encryptKey, compactedRowGroupRows, func(yield func(EdgeEventRow) error) error {
			for _, r := range all {
				ts := time.Unix(0, r.AtNS).UTC()
				if minT.IsZero() || ts.Before(minT) {
					minT = ts
				}
				if maxT.IsZero() || ts.After(maxT) {
					maxT = ts
				}
				if err := yield(r); err != nil {
					return err
				}
			}
			return nil
		})
		return rows, size, sum, minT, maxT, err

	case DatasetWAFEvents:
		var all []WAFEventRow
		for _, p := range plainPaths {
			if err := readParquetRows[WAFEventRow](p, func(r WAFEventRow) error {
				if r.OrgID != expectedOrgID || pm.matchWAF(r) {
					return nil
				}
				all = append(all, r)
				return nil
			}); err != nil {
				return 0, 0, "", time.Time{}, time.Time{}, err
			}
		}
		if len(all) == 0 {
			return 0, 0, "", time.Time{}, time.Time{}, nil
		}
		sort.Slice(all, func(i, j int) bool {
			if all[i].ServiceID != all[j].ServiceID {
				return all[i].ServiceID < all[j].ServiceID
			}
			if all[i].Host != all[j].Host {
				return all[i].Host < all[j].Host
			}
			return all[i].AtNS < all[j].AtNS
		})
		rows, size, sum, err := writeParquetFileWithRowGroup[WAFEventRow](dstPath, encryptKey, compactedRowGroupRows, func(yield func(WAFEventRow) error) error {
			for _, r := range all {
				ts := time.Unix(0, r.AtNS).UTC()
				if minT.IsZero() || ts.Before(minT) {
					minT = ts
				}
				if maxT.IsZero() || ts.After(maxT) {
					maxT = ts
				}
				if err := yield(r); err != nil {
					return err
				}
			}
			return nil
		})
		return rows, size, sum, minT, maxT, err

	case DatasetOTelTraces:
		var all []OTelTraceRow
		for _, p := range plainPaths {
			if err := readParquetRows[OTelTraceRow](p, func(r OTelTraceRow) error {
				if r.OrgID != expectedOrgID {
					return nil
				}
				scrubbed, _, drop := pm.scrubTrace(r)
				if drop {
					return nil
				}
				all = append(all, scrubbed)
				return nil
			}); err != nil {
				return 0, 0, "", time.Time{}, time.Time{}, err
			}
		}
		if len(all) == 0 {
			return 0, 0, "", time.Time{}, time.Time{}, nil
		}
		sort.Slice(all, func(i, j int) bool {
			if all[i].ServiceID != all[j].ServiceID {
				return all[i].ServiceID < all[j].ServiceID
			}
			return all[i].StartedAtNS < all[j].StartedAtNS
		})
		rows, size, sum, err := writeParquetFileWithRowGroup[OTelTraceRow](dstPath, encryptKey, compactedRowGroupRows, func(yield func(OTelTraceRow) error) error {
			for _, r := range all {
				ts := time.Unix(0, r.StartedAtNS).UTC()
				if minT.IsZero() || ts.Before(minT) {
					minT = ts
				}
				if maxT.IsZero() || ts.After(maxT) {
					maxT = ts
				}
				if err := yield(r); err != nil {
					return err
				}
			}
			return nil
		})
		return rows, size, sum, minT, maxT, err

	default:
		return 0, 0, "", time.Time{}, time.Time{}, ValidateDataset(dataset)
	}
}

// StagePartitionsForQuery materializes verified, decrypted, and purge-scrubbed Parquet partitions
// for (orgID, orgSlug, dataset) in [fromDay, toDay] into dstDir so an isolated read-only DuckDB
// process can scan them safely without ever accessing S3 credentials, encryption keys, or other orgs.
func (m *Manager) StagePartitionsForQuery(ctx context.Context, orgID, orgSlug, dataset, fromDay, toDay string, maxScanBytes int64, dstDir string) (StagedQueryPartitions, error) {
	return m.stagePartitions(ctx, orgID, orgSlug, dataset, fromDay, toDay, time.Time{}, time.Time{}, maxScanBytes, dstDir)
}

// StagePartitionsForRange materializes verified, decrypted, and purge-scrubbed Parquet partitions
// overlapping [from, to] (inclusive) into dstDir, pruning partitions whose manifest MinTime/MaxTime
// fall completely outside the query window before touching disk or S3.
func (m *Manager) StagePartitionsForRange(ctx context.Context, orgID, orgSlug, dataset string, from, to time.Time, maxScanBytes int64, dstDir string) (StagedQueryPartitions, error) {
	if from.IsZero() || to.IsZero() {
		return StagedQueryPartitions{}, fmt.Errorf("from and to timestamps are required: %w", core.ErrInvalid)
	}
	fromUTC := from.UTC()
	toUTC := to.UTC()
	if fromUTC.After(toUTC) {
		return StagedQueryPartitions{}, fmt.Errorf("from must be <= to: %w", core.ErrInvalid)
	}
	return m.stagePartitions(ctx, orgID, orgSlug, dataset, fromUTC.Format("2006-01-02"), toUTC.Format("2006-01-02"), fromUTC, toUTC, maxScanBytes, dstDir)
}

func (m *Manager) stagePartitions(ctx context.Context, orgID, orgSlug, dataset, fromDay, toDay string, fromTime, toTime time.Time, maxScanBytes int64, dstDir string) (StagedQueryPartitions, error) {
	var res StagedQueryPartitions
	if orgID == "" {
		return res, fmt.Errorf("org_id is required: %w", core.ErrInvalid)
	}
	if err := telemetry.ValidateOrgSlug(orgSlug); err != nil {
		return res, err
	}
	if err := ValidateDataset(dataset); err != nil {
		return res, err
	}
	if _, err := ValidateDayUTC(fromDay); err != nil {
		return res, err
	}
	if _, err := ValidateDayUTC(toDay); err != nil {
		return res, err
	}
	if fromDay > toDay {
		return res, fmt.Errorf("from day must be <= to day: %w", core.ErrInvalid)
	}

	cfg := core.DefaultTelemetryPlatform()
	if m.cfg.Telemetry != nil {
		if c, cerr := m.cfg.Telemetry.Settings(ctx); cerr == nil {
			cfg = c
		}
	}
	s3Enabled := cfg.ColdArchive.Mode == core.ColdArchiveModeS3 || cfg.ColdArchive.Mode == core.ColdArchiveModeS3Only
	var (
		remoteOnce sync.Once
		remoteInst Remote
	)
	getRemote := func() Remote {
		if !s3Enabled {
			return nil
		}
		remoteOnce.Do(func() {
			remoteInst, _ = m.openRemote(ctx, cfg)
		})
		return remoteInst
	}

	archiveRoot := filepath.Join(m.cfg.DataDir, "archive")
	var (
		cacheDirOnce sync.Once
		cacheDirVal  string
	)
	getCacheDir := func() string {
		cacheDirOnce.Do(func() {
			cacheDirVal, _ = m.ensureCacheDir()
		})
		return cacheDirVal
	}

	// Retry once if a live partition disappeared mid-stage due to concurrent compaction or purge,
	// failing closed rather than returning silently truncated query results.
	for attempt := 0; attempt < 2; attempt++ {
		res = StagedQueryPartitions{}
		if attempt > 0 {
			_ = os.RemoveAll(dstDir)
		}

		unlock := m.lockOrg(orgSlug)
		mf, err := loadManifest(m.cfg.DataDir, orgID, orgSlug)
		unlock()
		if err != nil {
			return res, err
		}
		if mf == nil || len(mf.Partitions) == 0 {
			return res, nil
		}

		pm := newPurgeMatcher(mf.PendingPurges)
		var matching []core.ColdArchivePartition
		for _, p := range mf.Partitions {
			if p.Dataset != dataset || p.DayUTC < fromDay || p.DayUTC > toDay {
				continue
			}
			// Prune partitions strictly disjoint from [fromTime, toTime] using manifest bounds.
			if !fromTime.IsZero() && !p.MaxTime.IsZero() && p.MaxTime.Before(fromTime) {
				continue
			}
			if !toTime.IsZero() && !p.MinTime.IsZero() && p.MinTime.After(toTime) {
				continue
			}
			if err := validatePartitionMeta(p, orgID, orgSlug); err != nil {
				continue
			}
			matching = append(matching, p)
		}
		if len(matching) == 0 {
			return res, nil
		}
		sort.Slice(matching, func(i, j int) bool {
			if matching[i].DayUTC != matching[j].DayUTC {
				return matching[i].DayUTC < matching[j].DayUTC
			}
			return matching[i].Part < matching[j].Part
		})

		var plannedBytes int64
		for _, p := range matching {
			plannedBytes += p.SizeBytes
			if maxScanBytes > 0 && plannedBytes > maxScanBytes {
				return res, fmt.Errorf("query scan size (%d MiB) exceeds max_scan_mb limit (%d MiB): narrow the date range: %w",
					(plannedBytes+(1<<20)-1)/(1<<20), maxScanBytes/(1<<20), core.ErrInvalid)
			}
		}

		if err := os.MkdirAll(dstDir, 0o700); err != nil {
			return res, err
		}

		type stagedPartResult struct {
			file     string
			bytes    int64
			rows     int64
			included bool
			err      error
		}
		results := make([]stagedPartResult, len(matching))
		checkedDirs := make(map[string]bool, 4)
		checkPathSafe := func(fullPath string) (os.FileInfo, error) {
			dir := filepath.Dir(fullPath)
			if !checkedDirs[dir] {
				if err := rejectSymlinkComponents(archiveRoot, dir); err != nil {
					return nil, err
				}
				checkedDirs[dir] = true
			}
			st, err := os.Lstat(fullPath)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return nil, nil
				}
				return nil, err
			}
			if st.Mode()&os.ModeSymlink != 0 {
				return nil, fmt.Errorf("refusing symlink in cold archive path: %w", core.ErrConflict)
			}
			return st, nil
		}

		finalizePlain := func(i int, p core.ColdArchivePartition, srcPlain string, removeSrcOnDone bool) stagedPartResult {
			if removeSrcOnDone {
				defer os.Remove(srcPlain)
			}
			finalPath := filepath.Join(dstDir, fmt.Sprintf("p-%05d.parquet", i))
			keptRows := p.RowCount
			if !pm.empty() && parquetMayContainPurge(srcPlain, dataset, pm) {
				n, ferr := filterPlainParquetFile(dataset, srcPlain, finalPath, pm)
				if ferr != nil {
					return stagedPartResult{err: ferr}
				}
				if n == 0 {
					_ = os.Remove(finalPath)
					return stagedPartResult{}
				}
				keptRows = n
			} else if removeSrcOnDone {
				if err := os.Rename(srcPlain, finalPath); err != nil {
					return stagedPartResult{err: err}
				}
			} else {
				if err := linkOrCopyFile(srcPlain, finalPath); err != nil {
					return stagedPartResult{err: err}
				}
			}
			return stagedPartResult{
				file:     finalPath,
				bytes:    p.SizeBytes,
				rows:     keptRows,
				included: true,
			}
		}

		// Phase 1: resolve already-local plaintext partitions and warm LRU cache hits sequentially
		// (avoiding kernel directory-inode lock contention from concurrent os.Link calls into dstDir).
		// Bypass plainCache completely when the query scan exceeds cache capacity so large scans
		// never thrash .cache.
		allowCacheForQuery := plannedBytes <= m.plainCache.maxBytes
		type slowPart struct {
			idx           int
			p             core.ColdArchivePartition
			plainPath     string
			removeOnDone  bool
			finalPath     string
			finalized     bool
			keptRows      int64
			included      bool
			usePlainCache bool
			cacheKey      plainCacheKey
			err           error
		}
		var slow []slowPart
		for i, p := range matching {
			if ctx.Err() != nil {
				results[i] = stagedPartResult{err: ctx.Err()}
				break
			}
			// Fast path 1: local plaintext Parquet partition -> hardlink (or direct purge filter)
			// with zero file copy and zero SHA-256 re-hash.
			if !p.Encrypted && p.LocalPresent {
				lp := partitionLocalPath(m.cfg.DataDir, orgSlug, p.Dataset, p.DayUTC, p.Part)
				st, err := checkPathSafe(lp)
				if err != nil {
					results[i] = stagedPartResult{err: err}
					continue
				}
				if st != nil && st.Mode().IsRegular() &&
					st.Size() <= maxExportPartitionBytes && (p.SizeBytes <= 0 || st.Size() == p.SizeBytes) {
					results[i] = finalizePlain(i, p, lp, false)
					continue
				}
			}

			// Fast path 2: check bounded decrypted-partition LRU cache hit while pinning the entry
			// so concurrent LRU or explicit eviction cannot unlink it before hardlink/filter finishes.
			cacheDir := getCacheDir()
			useCache := allowCacheForQuery && cacheDir != "" && p.SHA256 != "" && p.SizeBytes <= m.plainCache.maxBytes
			var ck plainCacheKey
			if useCache {
				ck = plainCacheKey{
					orgID:   p.OrgID,
					orgSlug: orgSlug,
					dataset: p.Dataset,
					dayUTC:  p.DayUTC,
					part:    p.Part,
					sha256:  p.SHA256,
				}
				var stagedRes stagedPartResult
				if hit, _ := m.plainCache.usePeek(ck, func(cachedPath string) error {
					stagedRes = finalizePlain(i, p, cachedPath, false)
					return nil
				}); hit {
					results[i] = stagedRes
					continue
				}
			}

			slow = append(slow, slowPart{
				idx:           i,
				p:             p,
				usePlainCache: useCache,
				cacheKey:      ck,
			})
		}

		// Phase 2: download/decrypt cache misses in parallel (up to stageMaxConcurrency workers),
		// hardlinking cached entries into dstDir while pinned so POSIX keeps their inodes alive
		// even if .cache later evicts them.
		var workerErr error
		if len(slow) > 0 {
			bypassCache := !allowCacheForQuery || len(slow) > m.plainCache.maxEntries
			var rootKey []byte
			for j := range slow {
				if slow[j].p.Encrypted {
					rk, kerr := m.ensureDataKey(ctx, false)
					if kerr != nil {
						return res, kerr
					}
					rootKey = rk
					break
				}
			}
			if len(rootKey) > 0 {
				defer clear(rootKey)
			}

			var workerErrMu sync.Mutex
			recordWorkerErr := func(err error) {
				if err == nil {
					return
				}
				workerErrMu.Lock()
				if workerErr == nil {
					workerErr = err
				} else if errors.Is(workerErr, context.Canceled) && !errors.Is(err, context.Canceled) {
					workerErr = err
				}
				workerErrMu.Unlock()
			}

			fetchOne := func(wctx context.Context, sp *slowPart) {
				if wctx.Err() != nil {
					sp.err = wctx.Err()
					return
				}
				if !bypassCache && sp.usePlainCache {
					used, cerr := m.plainCache.useOrFill(wctx, getCacheDir(), sp.cacheKey, func(tmpPath string) error {
						return m.copyPartitionPlainLocked(wctx, orgID, orgSlug, sp.p, cfg, getRemote(), rootKey, tmpPath)
					}, func(cachedPath string) error {
						if pm.empty() {
							finalPath := filepath.Join(dstDir, fmt.Sprintf("p-%05d.parquet", sp.idx))
							if err := linkOrCopyFile(cachedPath, finalPath); err != nil {
								return err
							}
							sp.finalPath = finalPath
							sp.finalized = true
							sp.keptRows = sp.p.RowCount
							sp.included = true
							return nil
						}
						rawPath := filepath.Join(dstDir, fmt.Sprintf("raw-%05d.parquet", sp.idx))
						if err := linkOrCopyFile(cachedPath, rawPath); err != nil {
							return err
						}
						sp.plainPath = rawPath
						sp.removeOnDone = true
						return nil
					})
					if cerr != nil {
						sp.err = cerr
						return
					}
					if used {
						return
					}
				}
				rawPath := filepath.Join(dstDir, fmt.Sprintf("raw-%05d.parquet", sp.idx))
				if err := m.copyPartitionPlainLocked(wctx, orgID, orgSlug, sp.p, cfg, getRemote(), rootKey, rawPath); err != nil {
					sp.err = err
					return
				}
				sp.plainPath = rawPath
				sp.removeOnDone = true
			}

			if len(slow) == 1 {
				fetchOne(ctx, &slow[0])
				if slow[0].err != nil {
					recordWorkerErr(slow[0].err)
				}
			} else {
				wctx, wcancel := context.WithCancel(ctx)
				workers := min(len(slow), stageMaxConcurrency)
				jobs := make(chan int, len(slow))
				for j := range slow {
					jobs <- j
				}
				close(jobs)
				var wg sync.WaitGroup
				wg.Add(workers)
				for w := 0; w < workers; w++ {
					go func() {
						defer wg.Done()
						for j := range jobs {
							fetchOne(wctx, &slow[j])
							if slow[j].err != nil {
								// Record the real error BEFORE cancelling sibling workers so a
								// secondary context.Canceled can never mask the root cause.
								recordWorkerErr(slow[j].err)
								wcancel()
								return
							}
						}
					}()
				}
				wg.Wait()
				wcancel()
			}

			if workerErr != nil {
				for j := range slow {
					sp := &slow[j]
					if sp.removeOnDone && sp.plainPath != "" {
						_ = os.Remove(sp.plainPath)
					}
					if sp.finalized && sp.finalPath != "" {
						_ = os.Remove(sp.finalPath)
					}
				}
			} else {
				for j := range slow {
					sp := &slow[j]
					if sp.err != nil {
						results[sp.idx] = stagedPartResult{err: sp.err}
						continue
					}
					if sp.finalized {
						results[sp.idx] = stagedPartResult{
							file:     sp.finalPath,
							bytes:    sp.p.SizeBytes,
							rows:     sp.keptRows,
							included: sp.included,
						}
						continue
					}
					if sp.plainPath == "" {
						results[sp.idx] = stagedPartResult{err: errors.New("cold archive partition staging produced empty path")}
						continue
					}
					results[sp.idx] = finalizePlain(sp.idx, sp.p, sp.plainPath, sp.removeOnDone)
				}
			}
		}

		retryNeeded := false
		var firstErr error
		if workerErr != nil {
			if (errors.Is(workerErr, core.ErrNotFound) || errors.Is(workerErr, os.ErrNotExist)) && attempt == 0 {
				retryNeeded = true
			} else {
				firstErr = workerErr
			}
		}
		if !retryNeeded {
			for _, r := range results {
				if r.err != nil {
					if (errors.Is(r.err, core.ErrNotFound) || errors.Is(r.err, os.ErrNotExist)) && attempt == 0 {
						retryNeeded = true
						break
					}
					if firstErr == nil || (errors.Is(firstErr, context.Canceled) && !errors.Is(r.err, context.Canceled)) {
						firstErr = r.err
					}
					continue
				}
				if r.included {
					res.Files = append(res.Files, r.file)
					res.PartitionCount++
					res.TotalBytes += r.bytes
					res.TotalRows += r.rows
				}
			}
		}
		if retryNeeded {
			continue
		}
		if firstErr != nil {
			return res, firstErr
		}
		return res, nil
	}
	return res, nil
}
