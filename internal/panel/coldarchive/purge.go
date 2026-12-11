package coldarchive

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/telemetry"
)

type purgeMatcher struct {
	services map[string]bool
	projects map[string]bool
}

func newPurgeMatcher(list []PendingPurge) purgeMatcher {
	m := purgeMatcher{
		services: make(map[string]bool, len(list)),
		projects: make(map[string]bool, len(list)),
	}
	for _, pp := range list {
		if id := strings.TrimSpace(pp.ServiceID); id != "" {
			m.services[id] = true
		}
		if id := strings.TrimSpace(pp.ProjectID); id != "" {
			m.projects[id] = true
		}
	}
	return m
}

func (pm purgeMatcher) empty() bool {
	return len(pm.services) == 0 && len(pm.projects) == 0
}

func (pm purgeMatcher) matchTrace(r OTelTraceRow) bool {
	return r.ServiceID != "" && pm.services[r.ServiceID]
}

func (pm purgeMatcher) matchWAF(r WAFEventRow) bool {
	return (r.ServiceID != "" && pm.services[r.ServiceID]) || (r.ProjectID != "" && pm.projects[r.ProjectID])
}

// PurgeServiceCold implements telemetry.ColdArchiveHook: durably queues serviceID for purge
// and immediately scrubs all matching rows from local and S3/R2 cold Parquet partitions.
func (m *Manager) PurgeServiceCold(ctx context.Context, orgID, orgSlug, serviceID string) error {
	serviceID = strings.TrimSpace(serviceID)
	if serviceID == "" {
		return nil
	}
	return m.purgeColdScope(ctx, orgID, orgSlug, "", []string{serviceID})
}

// PurgeProjectCold implements telemetry.ColdArchiveHook: durably queues projectID and its
// services for purge and immediately scrubs matching rows from local and S3/R2 cold partitions.
func (m *Manager) PurgeProjectCold(ctx context.Context, orgID, orgSlug, projectID string, serviceIDs []string) error {
	projectID = strings.TrimSpace(projectID)
	var svcs []string
	for _, id := range serviceIDs {
		if id = strings.TrimSpace(id); id != "" {
			svcs = append(svcs, id)
		}
	}
	if projectID == "" && len(svcs) == 0 {
		return nil
	}
	return m.purgeColdScope(ctx, orgID, orgSlug, projectID, svcs)
}

// FlushOrgPendingPurges retries any pending cold archive purges for orgSlug (for example after
// a transient S3 outage or right before a scheduled DR backup).
func (m *Manager) FlushOrgPendingPurges(ctx context.Context, orgID, orgSlug string) error {
	if err := telemetry.ValidateOrgSlug(orgSlug); err != nil {
		return err
	}
	if _, err := os.Stat(manifestPath(m.cfg.DataDir, orgSlug)); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	unlock := m.lockOrg(orgSlug)
	defer unlock()

	mf, err := loadManifest(m.cfg.DataDir, orgID, orgSlug)
	if err != nil {
		return err
	}
	if len(mf.PendingPurges) == 0 {
		return nil
	}
	var cfg core.TelemetryPlatform
	if m.cfg.Telemetry != nil {
		if c, cerr := m.cfg.Telemetry.Settings(ctx); cerr == nil {
			cfg = c
		}
	}
	return m.processPendingPurgesLocked(ctx, orgID, orgSlug, mf, cfg, m.cfg.Now().UTC())
}

func (m *Manager) purgeColdScope(ctx context.Context, orgID, orgSlug, projectID string, serviceIDs []string) error {
	if err := telemetry.ValidateOrgSlug(orgSlug); err != nil {
		return err
	}
	if _, err := os.Stat(manifestPath(m.cfg.DataDir, orgSlug)); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	unlock := m.lockOrg(orgSlug)
	defer unlock()

	mf, err := loadManifest(m.cfg.DataDir, orgID, orgSlug)
	if err != nil {
		return err
	}
	now := m.cfg.Now().UTC()
	existing := newPurgeMatcher(mf.PendingPurges)
	added := false
	for _, sid := range serviceIDs {
		if !existing.services[sid] {
			mf.PendingPurges = append(mf.PendingPurges, PendingPurge{ServiceID: sid, RequestedAt: now})
			existing.services[sid] = true
			added = true
		}
	}
	if projectID != "" && !existing.projects[projectID] {
		mf.PendingPurges = append(mf.PendingPurges, PendingPurge{ProjectID: projectID, RequestedAt: now})
		existing.projects[projectID] = true
		added = true
	}
	if added {
		mf.UpdatedAt = now
		if err := saveManifest(m.cfg.DataDir, mf); err != nil {
			return err
		}
	}

	var cfg core.TelemetryPlatform
	if m.cfg.Telemetry != nil {
		if c, cerr := m.cfg.Telemetry.Settings(ctx); cerr == nil {
			cfg = c
		}
	}
	return m.processPendingPurgesLocked(ctx, orgID, orgSlug, mf, cfg, now)
}

// processPendingPurgesLocked rewrites or deletes every cold archive partition containing rows
// matching mf.PendingPurges. Callers must hold m.lockOrg(orgSlug).
func (m *Manager) processPendingPurgesLocked(
	ctx context.Context,
	orgID, orgSlug string,
	mf *OrgManifest,
	cfg core.TelemetryPlatform,
	now time.Time,
) error {
	matcher := newPurgeMatcher(mf.PendingPurges)
	if matcher.empty() {
		return nil
	}
	if len(mf.Partitions) == 0 {
		mf.PendingPurges = nil
		mf.UpdatedAt = now
		return saveManifest(m.cfg.DataDir, mf)
	}

	tmpDir, err := m.ensureTmpDir()
	if err != nil {
		return err
	}

	var rootKey []byte
	var keyLoaded bool
	needKey := func() ([]byte, error) {
		if !keyLoaded {
			k, err := m.ensureDataKey(ctx, false)
			if err != nil {
				return nil, err
			}
			rootKey = k
			keyLoaded = true
		}
		return rootKey, nil
	}
	defer func() {
		if len(rootKey) > 0 {
			clear(rootKey)
		}
	}()

	var remote Remote
	var remoteAttempted bool
	var remoteInitErr error
	getRemote := func() (Remote, error) {
		if !remoteAttempted {
			remoteAttempted = true
			remote, remoteInitErr = m.openRemote(ctx, cfg)
		}
		return remote, remoteInitErr
	}

	kept := make([]core.ColdArchivePartition, 0, len(mf.Partitions))
	dirty := false
	incomplete := false
	var firstErr error
	recordErr := func(e error) {
		if e != nil && firstErr == nil {
			firstErr = e
		}
	}

	for _, p := range mf.Partitions {
		if ctx.Err() != nil {
			kept = append(kept, p)
			incomplete = true
			recordErr(ctx.Err())
			continue
		}
		if err := validatePartitionMeta(p, orgID, orgSlug); err != nil {
			kept = append(kept, p)
			incomplete = true
			recordErr(err)
			continue
		}

		// 1. Materialize decrypted plaintext Parquet into private .tmp to inspect & filter rows.
		plainTmp, err := os.CreateTemp(tmpDir, "purge-in-*.parquet")
		if err != nil {
			kept = append(kept, p)
			incomplete = true
			recordErr(err)
			continue
		}
		plainPath := plainTmp.Name()
		_ = os.Chmod(plainPath, 0o600)

		var partKey []byte
		if p.Encrypted {
			rk, kerr := needKey()
			if kerr != nil {
				_ = plainTmp.Close()
				_ = os.Remove(plainPath)
				kept = append(kept, p)
				incomplete = true
				recordErr(kerr)
				continue
			}
			partKey = derivePartitionKey(rk, p.OrgID, p.Dataset, p.DayUTC, p.Part)
		}

		src, serr := m.openPartitionReader(ctx, orgID, orgSlug, p)
		if serr != nil {
			clear(partKey)
			_ = plainTmp.Close()
			_ = os.Remove(plainPath)
			kept = append(kept, p)
			incomplete = true
			recordErr(serr)
			continue
		}
		copyErr := copyAndVerifyStream(src, p.SHA256, p.Encrypted, partKey, plainTmp)
		_ = src.Close()
		_ = plainTmp.Close()
		if copyErr != nil {
			clear(partKey)
			_ = os.Remove(plainPath)
			kept = append(kept, p)
			incomplete = true
			recordErr(copyErr)
			continue
		}

		// 2. Scan rows to count matches.
		var totalRows, matchedRows int64
		var scanErr error
		switch p.Dataset {
		case DatasetOTelTraces:
			scanErr = readParquetRows[OTelTraceRow](plainPath, func(r OTelTraceRow) error {
				totalRows++
				if matcher.matchTrace(r) {
					matchedRows++
				}
				return nil
			})
		case DatasetWAFEvents:
			scanErr = readParquetRows[WAFEventRow](plainPath, func(r WAFEventRow) error {
				totalRows++
				if matcher.matchWAF(r) {
					matchedRows++
				}
				return nil
			})
		default:
			scanErr = fmt.Errorf("unsupported cold archive dataset %q", p.Dataset)
		}
		if scanErr != nil {
			clear(partKey)
			_ = os.Remove(plainPath)
			kept = append(kept, p)
			incomplete = true
			recordErr(scanErr)
			continue
		}

		// Fast path: partition has zero matching rows -> keep completely untouched.
		if matchedRows == 0 {
			clear(partKey)
			_ = os.Remove(plainPath)
			kept = append(kept, p)
			continue
		}

		localPath := partitionLocalPath(m.cfg.DataDir, orgSlug, p.Dataset, p.DayUTC, p.Part)

		// Case A: all rows in this partition belonged to deleted service(s)/project -> delete partition.
		if matchedRows >= totalRows {
			clear(partKey)
			_ = os.Remove(plainPath)
			if p.RemoteSynced && p.RemoteKey != "" {
				rem, rerr := getRemote()
				if rerr != nil || rem == nil {
					if rerr == nil {
						rerr = errors.New("cold archive remote S3 unavailable for purge")
					}
					kept = append(kept, p)
					incomplete = true
					recordErr(rerr)
					continue
				}
				if err := rem.Remove(ctx, p.RemoteKey); err != nil {
					kept = append(kept, p)
					incomplete = true
					recordErr(err)
					continue
				}
			}
			if p.LocalPresent {
				_ = os.Remove(localPath)
				_ = os.Remove(filepath.Dir(localPath))
			}
			dirty = true
			continue
		}

		// Case B: partial rewrite — keep surviving rows, re-encrypt if needed, replace S3 + local atomically.
		outTmp := filepath.Join(tmpDir, fmt.Sprintf("purge-out-%d-%s", now.UnixNano(), p.Part))
		var newRows, newSize int64
		var newSHA string
		var minT, maxT time.Time
		var writeErr error

		switch p.Dataset {
		case DatasetOTelTraces:
			newRows, newSize, newSHA, writeErr = writeParquetFile[OTelTraceRow](outTmp, partKey, func(yield func(OTelTraceRow) error) error {
				return readParquetRows[OTelTraceRow](plainPath, func(r OTelTraceRow) error {
					if matcher.matchTrace(r) {
						return nil
					}
					ts := time.Unix(0, r.StartedAtNS).UTC()
					if minT.IsZero() || ts.Before(minT) {
						minT = ts
					}
					if maxT.IsZero() || ts.After(maxT) {
						maxT = ts
					}
					return yield(r)
				})
			})
		case DatasetWAFEvents:
			newRows, newSize, newSHA, writeErr = writeParquetFile[WAFEventRow](outTmp, partKey, func(yield func(WAFEventRow) error) error {
				return readParquetRows[WAFEventRow](plainPath, func(r WAFEventRow) error {
					if matcher.matchWAF(r) {
						return nil
					}
					ts := time.Unix(0, r.AtNS).UTC()
					if minT.IsZero() || ts.Before(minT) {
						minT = ts
					}
					if maxT.IsZero() || ts.After(maxT) {
						maxT = ts
					}
					return yield(r)
				})
			})
		}
		clear(partKey)
		_ = os.Remove(plainPath)
		if writeErr != nil || newRows == 0 {
			_ = os.Remove(outTmp)
			kept = append(kept, p)
			incomplete = true
			if writeErr != nil {
				recordErr(writeErr)
			}
			continue
		}

		if p.RemoteSynced && p.RemoteKey != "" {
			rem, rerr := getRemote()
			if rerr != nil || rem == nil {
				_ = os.Remove(outTmp)
				if rerr == nil {
					rerr = errors.New("cold archive remote S3 unavailable for purge upload")
				}
				kept = append(kept, p)
				incomplete = true
				recordErr(rerr)
				continue
			}
			if err := rem.UploadFile(ctx, p.RemoteKey, outTmp, newSHA); err != nil {
				_ = os.Remove(outTmp)
				kept = append(kept, p)
				incomplete = true
				recordErr(err)
				continue
			}
		}

		if p.LocalPresent {
			if err := os.MkdirAll(filepath.Dir(localPath), 0o700); err != nil {
				_ = os.Remove(outTmp)
				kept = append(kept, p)
				incomplete = true
				recordErr(err)
				continue
			}
			if err := os.Rename(outTmp, localPath); err != nil {
				_ = os.Remove(outTmp)
				kept = append(kept, p)
				incomplete = true
				recordErr(err)
				continue
			}
			_ = syncDir(filepath.Dir(localPath))
		} else {
			_ = os.Remove(outTmp)
		}

		p.RowCount = newRows
		p.SizeBytes = newSize
		p.SHA256 = newSHA
		p.MinTime = minT
		p.MaxTime = maxT
		kept = append(kept, p)
		dirty = true
	}

	mf.Partitions = kept
	if !incomplete {
		mf.PendingPurges = nil
		dirty = true
	}
	if dirty {
		mf.UpdatedAt = now
		if err := saveManifest(m.cfg.DataDir, mf); err != nil {
			return err
		}
		if cfg.ColdArchive.Mode == core.ColdArchiveModeS3 || cfg.ColdArchive.Mode == core.ColdArchiveModeS3Only {
			if rem, err := getRemote(); err == nil && rem != nil {
				_ = rem.UploadFile(ctx, manifestRemoteKey(cfg.ColdArchive.S3.Prefix, orgSlug), manifestPath(m.cfg.DataDir, orgSlug), "")
			}
		}
	}
	return firstErr
}

// filterPlainParquetFile streams a decrypted Parquet file and writes surviving rows (excluding
// any matching pm) into a new plaintext Parquet file at dstPath.
func filterPlainParquetFile(dataset, srcPath, dstPath string, pm purgeMatcher) (int64, error) {
	switch dataset {
	case DatasetOTelTraces:
		n, _, _, err := writeParquetFile[OTelTraceRow](dstPath, nil, func(yield func(OTelTraceRow) error) error {
			return readParquetRows[OTelTraceRow](srcPath, func(r OTelTraceRow) error {
				if pm.matchTrace(r) {
					return nil
				}
				return yield(r)
			})
		})
		return n, err
	case DatasetWAFEvents:
		n, _, _, err := writeParquetFile[WAFEventRow](dstPath, nil, func(yield func(WAFEventRow) error) error {
			return readParquetRows[WAFEventRow](srcPath, func(r WAFEventRow) error {
				if pm.matchWAF(r) {
					return nil
				}
				return yield(r)
			})
		})
		return n, err
	default:
		return 0, fmt.Errorf("unsupported cold archive dataset %q", dataset)
	}
}
