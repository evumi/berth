package coldarchive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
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

// scrubTrace drops a trace rooted in a deleted service, and for traces rooted in a surviving
// service strips any child spans in SpansJSON that belonged to a deleted service (updating
// SpanCount and ErrorSpanCount accordingly).
func (pm purgeMatcher) scrubTrace(r OTelTraceRow) (out OTelTraceRow, modified bool, drop bool) {
	if pm.matchTrace(r) {
		return r, false, true
	}
	if len(pm.services) == 0 || r.SpansJSON == "" || r.SpansJSON == "[]" {
		return r, false, false
	}
	var rawSpans []json.RawMessage
	if err := json.Unmarshal([]byte(r.SpansJSON), &rawSpans); err != nil || len(rawSpans) == 0 {
		return r, false, false
	}
	kept := make([]json.RawMessage, 0, len(rawSpans))
	var errCount int32
	removed := false
	for _, raw := range rawSpans {
		var hdr struct {
			ServiceID string `json:"service_id"`
			Status    string `json:"status"`
		}
		if json.Unmarshal(raw, &hdr) == nil && hdr.ServiceID != "" && pm.services[hdr.ServiceID] {
			removed = true
			continue
		}
		if hdr.Status == "error" {
			errCount++
		}
		kept = append(kept, raw)
	}
	if !removed {
		return r, false, false
	}
	if len(kept) == 0 {
		r.SpansJSON = "[]"
	} else if enc, err := json.Marshal(kept); err == nil {
		r.SpansJSON = string(enc)
	}
	r.SpanCount = int32(len(kept))
	r.ErrorSpanCount = errCount
	return r, true, false
}

func (pm purgeMatcher) matchWAF(r WAFEventRow) bool {
	return (r.ServiceID != "" && pm.services[r.ServiceID]) || (r.ProjectID != "" && pm.projects[r.ProjectID])
}

func mergePendingPurges(dst *[]PendingPurge, src []PendingPurge) bool {
	if len(src) == 0 {
		return false
	}
	existing := newPurgeMatcher(*dst)
	added := false
	for _, pp := range src {
		sid := strings.TrimSpace(pp.ServiceID)
		pid := strings.TrimSpace(pp.ProjectID)
		if sid != "" && !existing.services[sid] {
			*dst = append(*dst, PendingPurge{ServiceID: sid, RequestedAt: pp.RequestedAt})
			existing.services[sid] = true
			added = true
		}
		if pid != "" && !existing.projects[pid] {
			*dst = append(*dst, PendingPurge{ProjectID: pid, RequestedAt: pp.RequestedAt})
			existing.projects[pid] = true
			added = true
		}
	}
	return added
}

// validateRemoteKeyScope ensures a partition's remote_key strictly belongs to (orgSlug, dataset,
// dayUTC, part) and cannot cross tenants or traverse S3 prefixes.
func validateRemoteKeyScope(remoteKey, prefix string, enforcePrefix bool, orgSlug, dataset, dayUTC, part string) error {
	if remoteKey == "" || strings.Contains(remoteKey, "\\") || strings.Contains(remoteKey, "..") ||
		strings.HasPrefix(remoteKey, "/") || !fs.ValidPath(remoteKey) {
		return fmt.Errorf("invalid cold archive remote_key: %w", core.ErrConflict)
	}
	if enforcePrefix || strings.TrimSpace(prefix) != "" {
		want := partitionRemoteKey(prefix, orgSlug, dataset, dayUTC, part)
		if remoteKey != want {
			return fmt.Errorf("cold archive partition remote_key mismatch: %w", core.ErrConflict)
		}
		return nil
	}
	rel := fmt.Sprintf("orgs/%s/%s/dt=%s/%s", orgSlug, dataset, dayUTC, part)
	if remoteKey != rel && !strings.HasSuffix(remoteKey, "/"+rel) {
		return fmt.Errorf("cold archive partition remote_key out of org scope: %w", core.ErrConflict)
	}
	return nil
}

// nextRewrittenPartName allocates a fresh part-NNNN.parquet[.berth] filename for (dataset, dayUTC)
// higher than every existing part sequence so rewritten partitions never overwrite live files in place.
func nextRewrittenPartName(parts []core.ColdArchivePartition, dataset, dayUTC, oldPart string) (string, error) {
	ext := ".parquet"
	if strings.HasSuffix(oldPart, ".parquet.berth") {
		ext = ".parquet.berth"
	}
	parseSeq := func(name string) int {
		stem := strings.TrimPrefix(strings.TrimSuffix(strings.TrimSuffix(name, ".berth"), ".parquet"), "part-")
		n, err := strconv.Atoi(stem)
		if err != nil || n < 0 {
			return 0
		}
		return n
	}
	maxSeq := parseSeq(oldPart)
	for _, p := range parts {
		if p.Dataset == dataset && p.DayUTC == dayUTC {
			if n := parseSeq(p.Part); n > maxSeq {
				maxSeq = n
			}
		}
	}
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

func allocatePrivateTempPath(tmpDir, pattern string) (string, error) {
	f, err := os.CreateTemp(tmpDir, pattern)
	if err != nil {
		return "", err
	}
	name := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	if err := os.Chmod(name, 0o600); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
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
	unlock := m.lockOrg(orgSlug)
	defer unlock()

	if _, err := os.Stat(manifestPath(m.cfg.DataDir, orgSlug)); errors.Is(err, os.ErrNotExist) {
		return nil
	}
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
	unlock := m.lockOrg(orgSlug)
	defer unlock()

	if _, err := os.Stat(manifestPath(m.cfg.DataDir, orgSlug)); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	mf, err := loadManifest(m.cfg.DataDir, orgID, orgSlug)
	if err != nil {
		return err
	}
	now := m.cfg.Now().UTC()
	var incoming []PendingPurge
	for _, sid := range serviceIDs {
		incoming = append(incoming, PendingPurge{ServiceID: sid, RequestedAt: now})
	}
	if projectID != "" {
		incoming = append(incoming, PendingPurge{ProjectID: projectID, RequestedAt: now})
	}
	if mergePendingPurges(&mf.PendingPurges, incoming) {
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
//
// Crash-safety invariants:
//   - Case B (mixed rewrite) writes a NEW part-NNNN file (new derived key & S3 key), atomically
//     saves manifest.json pointing to the new part, and only then removes the superseded old part.
//   - Case A (exclusive delete) saves manifest.json per removed partition, and treats confirmed
//     local+remote NotFound during a pending purge retry as already deleted.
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
	s3Mode := cfg.ColdArchive.Mode == core.ColdArchiveModeS3 || cfg.ColdArchive.Mode == core.ColdArchiveModeS3Only
	if len(mf.Partitions) == 0 {
		savedPending := slices.Clone(mf.PendingPurges)
		mf.PendingPurges = nil
		mf.UpdatedAt = now
		if err := saveManifest(m.cfg.DataDir, mf); err != nil {
			return err
		}
		if s3Mode {
			if rem, err := m.openRemote(ctx, cfg); err != nil || rem == nil {
				mf.PendingPurges = savedPending
				_ = saveManifest(m.cfg.DataDir, mf)
				if err != nil {
					return err
				}
				return errors.New("cold archive remote S3 unavailable for manifest sync")
			} else if err := rem.UploadFile(ctx, manifestRemoteKey(cfg.ColdArchive.S3.Prefix, orgSlug), manifestPath(m.cfg.DataDir, orgSlug), ""); err != nil {
				mf.PendingPurges = savedPending
				_ = saveManifest(m.cfg.DataDir, mf)
				return err
			}
		}
		return nil
	}

	tmpDir, err := m.ensureTmpDir()
	if err != nil {
		return err
	}
	archiveRoot := filepath.Join(m.cfg.DataDir, "archive")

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

	parts := slices.Clone(mf.Partitions)
	deleted := make([]bool, len(parts))
	rebuildParts := func() []core.ColdArchivePartition {
		out := make([]core.ColdArchivePartition, 0, len(parts))
		for i, p := range parts {
			if !deleted[i] {
				out = append(out, p)
			}
		}
		return out
	}

	enforcePrefix := cfg.ColdArchive.S3.Endpoint != ""
	dirty := false
	incomplete := false
	var firstErr error
	recordErr := func(e error) {
		if e != nil && firstErr == nil {
			firstErr = e
		}
	}

	for i := range parts {
		p := parts[i]
		if ctx.Err() != nil {
			incomplete = true
			recordErr(ctx.Err())
			continue
		}
		if err := validatePartitionMeta(p, orgID, orgSlug); err != nil {
			incomplete = true
			recordErr(err)
			continue
		}
		oldLocalPath := partitionLocalPath(m.cfg.DataDir, orgSlug, p.Dataset, p.DayUTC, p.Part)
		if err := rejectSymlinkComponents(archiveRoot, oldLocalPath); err != nil {
			incomplete = true
			recordErr(err)
			continue
		}

		// 1. Materialize decrypted plaintext Parquet into private .tmp to inspect & filter rows.
		plainTmp, err := os.CreateTemp(tmpDir, "purge-in-*.parquet")
		if err != nil {
			incomplete = true
			recordErr(err)
			continue
		}
		plainPath := plainTmp.Name()
		_ = os.Chmod(plainPath, 0o600)

		var oldPartKey []byte
		if p.Encrypted {
			rk, kerr := needKey()
			if kerr != nil {
				_ = plainTmp.Close()
				_ = os.Remove(plainPath)
				incomplete = true
				recordErr(kerr)
				continue
			}
			oldPartKey = derivePartitionKey(rk, p.OrgID, p.Dataset, p.DayUTC, p.Part)
		}

		src, serr := m.openPartitionReader(ctx, orgID, orgSlug, p)
		if serr != nil {
			clear(oldPartKey)
			_ = plainTmp.Close()
			_ = os.Remove(plainPath)
			// If both local and remote confirm NotFound (e.g. crash between Case A delete and
			// saveManifest), drop the ghost entry cleanly instead of pinning pending_purges forever.
			if errors.Is(serr, core.ErrNotFound) || errors.Is(serr, os.ErrNotExist) {
				if _, lerr := os.Stat(oldLocalPath); errors.Is(lerr, os.ErrNotExist) {
					deleted[i] = true
					mf.Partitions = rebuildParts()
					mf.UpdatedAt = now
					if saveErr := saveManifest(m.cfg.DataDir, mf); saveErr != nil {
						deleted[i] = false
						mf.Partitions = rebuildParts()
						incomplete = true
						recordErr(saveErr)
					} else {
						dirty = true
					}
					continue
				}
			}
			incomplete = true
			recordErr(serr)
			continue
		}
		copyErr := copyAndVerifyStream(src, p.SHA256, p.Encrypted, oldPartKey, plainTmp)
		_ = src.Close()
		_ = plainTmp.Close()
		clear(oldPartKey)
		if copyErr != nil {
			_ = os.Remove(plainPath)
			incomplete = true
			recordErr(copyErr)
			continue
		}

		// 2. Scan rows to count dropped rows and modified traces (scrubbed child spans).
		var totalRows, droppedRows, scrubbedRows int64
		var scanErr error
		switch p.Dataset {
		case DatasetOTelTraces:
			scanErr = readParquetRows[OTelTraceRow](plainPath, func(r OTelTraceRow) error {
				totalRows++
				_, mod, drop := matcher.scrubTrace(r)
				if drop {
					droppedRows++
				} else if mod {
					scrubbedRows++
				}
				return nil
			})
		case DatasetWAFEvents:
			scanErr = readParquetRows[WAFEventRow](plainPath, func(r WAFEventRow) error {
				totalRows++
				if matcher.matchWAF(r) {
					droppedRows++
				}
				return nil
			})
		default:
			scanErr = fmt.Errorf("unsupported cold archive dataset %q", p.Dataset)
		}
		if scanErr != nil {
			_ = os.Remove(plainPath)
			incomplete = true
			recordErr(scanErr)
			continue
		}

		// Fast path: partition has zero matching rows or child spans -> keep completely untouched.
		if droppedRows == 0 && scrubbedRows == 0 {
			_ = os.Remove(plainPath)
			continue
		}

		// Case A: all rows belonged to deleted service(s)/project -> delete partition and saveManifest.
		if droppedRows >= totalRows {
			_ = os.Remove(plainPath)
			if p.RemoteSynced && p.RemoteKey != "" {
				if err := validateRemoteKeyScope(p.RemoteKey, cfg.ColdArchive.S3.Prefix, enforcePrefix, orgSlug, p.Dataset, p.DayUTC, p.Part); err != nil {
					incomplete = true
					recordErr(err)
					continue
				}
				rem, rerr := getRemote()
				if rerr != nil || rem == nil {
					if rerr == nil {
						rerr = errors.New("cold archive remote S3 unavailable for purge")
					}
					incomplete = true
					recordErr(rerr)
					continue
				}
				if err := rem.Remove(ctx, p.RemoteKey); err != nil && !errors.Is(err, core.ErrNotFound) {
					incomplete = true
					recordErr(err)
					continue
				}
			}
			if p.LocalPresent {
				_ = os.Remove(oldLocalPath)
				_ = os.Remove(filepath.Dir(oldLocalPath))
			}
			deleted[i] = true
			mf.Partitions = rebuildParts()
			mf.UpdatedAt = now
			if err := saveManifest(m.cfg.DataDir, mf); err != nil {
				deleted[i] = false
				mf.Partitions = rebuildParts()
				incomplete = true
				recordErr(err)
				continue
			}
			dirty = true
			continue
		}

		// Case B: partial rewrite — allocate a NEW part-NNNN filename with its own derived key
		// and remote key, atomically commit manifest.json, and only then delete the superseded part.
		if p.RemoteSynced && p.RemoteKey != "" {
			if err := validateRemoteKeyScope(p.RemoteKey, cfg.ColdArchive.S3.Prefix, enforcePrefix, orgSlug, p.Dataset, p.DayUTC, p.Part); err != nil {
				_ = os.Remove(plainPath)
				incomplete = true
				recordErr(err)
				continue
			}
		}
		newPart, err := nextRewrittenPartName(parts, p.Dataset, p.DayUTC, p.Part)
		if err != nil {
			_ = os.Remove(plainPath)
			incomplete = true
			recordErr(err)
			continue
		}
		outTmp, err := allocatePrivateTempPath(tmpDir, "purge-out-*.tmp")
		if err != nil {
			_ = os.Remove(plainPath)
			incomplete = true
			recordErr(err)
			continue
		}
		var newPartKey []byte
		if p.Encrypted {
			rk, kerr := needKey()
			if kerr != nil {
				_ = os.Remove(plainPath)
				_ = os.Remove(outTmp)
				incomplete = true
				recordErr(kerr)
				continue
			}
			newPartKey = derivePartitionKey(rk, p.OrgID, p.Dataset, p.DayUTC, newPart)
		}

		var newRows, newSize int64
		var newSHA string
		var minT, maxT time.Time
		var writeErr error
		switch p.Dataset {
		case DatasetOTelTraces:
			newRows, newSize, newSHA, writeErr = writeParquetFile[OTelTraceRow](outTmp, newPartKey, func(yield func(OTelTraceRow) error) error {
				return readParquetRows[OTelTraceRow](plainPath, func(r OTelTraceRow) error {
					scrubbed, _, drop := matcher.scrubTrace(r)
					if drop {
						return nil
					}
					ts := time.Unix(0, scrubbed.StartedAtNS).UTC()
					if minT.IsZero() || ts.Before(minT) {
						minT = ts
					}
					if maxT.IsZero() || ts.After(maxT) {
						maxT = ts
					}
					return yield(scrubbed)
				})
			})
		case DatasetWAFEvents:
			newRows, newSize, newSHA, writeErr = writeParquetFile[WAFEventRow](outTmp, newPartKey, func(yield func(WAFEventRow) error) error {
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
		clear(newPartKey)
		_ = os.Remove(plainPath)
		if writeErr != nil || newRows == 0 {
			_ = os.Remove(outTmp)
			incomplete = true
			if writeErr != nil {
				recordErr(writeErr)
			}
			continue
		}

		var newRemoteKey string
		var uploadedRemote Remote
		if p.RemoteSynced && p.RemoteKey != "" {
			newRemoteKey = path.Dir(p.RemoteKey) + "/" + newPart
			if err := validateRemoteKeyScope(newRemoteKey, cfg.ColdArchive.S3.Prefix, enforcePrefix, orgSlug, p.Dataset, p.DayUTC, newPart); err != nil {
				_ = os.Remove(outTmp)
				incomplete = true
				recordErr(err)
				continue
			}
			rem, rerr := getRemote()
			if rerr != nil || rem == nil {
				_ = os.Remove(outTmp)
				if rerr == nil {
					rerr = errors.New("cold archive remote S3 unavailable for purge upload")
				}
				incomplete = true
				recordErr(rerr)
				continue
			}
			if err := rem.UploadFile(ctx, newRemoteKey, outTmp, newSHA); err != nil {
				_ = os.Remove(outTmp)
				incomplete = true
				recordErr(err)
				continue
			}
			uploadedRemote = rem
		}

		newLocalPath := partitionLocalPath(m.cfg.DataDir, orgSlug, p.Dataset, p.DayUTC, newPart)
		if p.LocalPresent {
			if err := rejectSymlinkComponents(archiveRoot, newLocalPath); err != nil {
				_ = os.Remove(outTmp)
				if uploadedRemote != nil && newRemoteKey != "" {
					_ = uploadedRemote.Remove(ctx, newRemoteKey)
				}
				incomplete = true
				recordErr(err)
				continue
			}
			if err := os.MkdirAll(filepath.Dir(newLocalPath), 0o700); err != nil {
				_ = os.Remove(outTmp)
				if uploadedRemote != nil && newRemoteKey != "" {
					_ = uploadedRemote.Remove(ctx, newRemoteKey)
				}
				incomplete = true
				recordErr(err)
				continue
			}
			if err := os.Rename(outTmp, newLocalPath); err != nil {
				_ = os.Remove(outTmp)
				if uploadedRemote != nil && newRemoteKey != "" {
					_ = uploadedRemote.Remove(ctx, newRemoteKey)
				}
				incomplete = true
				recordErr(err)
				continue
			}
			_ = syncDir(filepath.Dir(newLocalPath))
		} else {
			_ = os.Remove(outTmp)
		}

		oldP := p
		updatedP := p
		updatedP.Part = newPart
		updatedP.RemoteKey = newRemoteKey
		updatedP.RowCount = newRows
		updatedP.SizeBytes = newSize
		updatedP.SHA256 = newSHA
		updatedP.MinTime = minT
		updatedP.MaxTime = maxT
		parts[i] = updatedP
		mf.Partitions = rebuildParts()
		mf.UpdatedAt = now
		if err := saveManifest(m.cfg.DataDir, mf); err != nil {
			// Roll back manifest slot and remove staged new files; old part remains intact.
			parts[i] = oldP
			mf.Partitions = rebuildParts()
			if oldP.LocalPresent {
				_ = os.Remove(newLocalPath)
			}
			if uploadedRemote != nil && newRemoteKey != "" {
				_ = uploadedRemote.Remove(ctx, newRemoteKey)
			}
			incomplete = true
			recordErr(err)
			continue
		}

		// Manifest now safely points to newPart; remove superseded old local & remote files.
		if oldP.LocalPresent {
			_ = os.Remove(oldLocalPath)
		}
		if uploadedRemote != nil && oldP.RemoteKey != "" && oldP.RemoteKey != newRemoteKey {
			if err := uploadedRemote.Remove(ctx, oldP.RemoteKey); err != nil {
				m.cfg.Log.Warn("cold archive cleanup superseded remote part failed", "org", orgSlug, "key", oldP.RemoteKey, "err", err)
			}
		}
		dirty = true
	}

	mf.Partitions = rebuildParts()
	if !incomplete {
		savedPending := slices.Clone(mf.PendingPurges)
		mf.PendingPurges = nil
		mf.UpdatedAt = now
		if err := saveManifest(m.cfg.DataDir, mf); err != nil {
			return err
		}
		if s3Mode {
			rem, rerr := getRemote()
			if rerr != nil || rem == nil {
				if rerr == nil {
					rerr = errors.New("cold archive remote S3 unavailable for manifest sync")
				}
				recordErr(rerr)
				mf.PendingPurges = savedPending
				_ = saveManifest(m.cfg.DataDir, mf)
			} else if err := rem.UploadFile(ctx, manifestRemoteKey(cfg.ColdArchive.S3.Prefix, orgSlug), manifestPath(m.cfg.DataDir, orgSlug), ""); err != nil {
				recordErr(err)
				mf.PendingPurges = savedPending
				_ = saveManifest(m.cfg.DataDir, mf)
			}
		}
	} else if dirty && s3Mode {
		if rem, err := getRemote(); err == nil && rem != nil {
			_ = rem.UploadFile(ctx, manifestRemoteKey(cfg.ColdArchive.S3.Prefix, orgSlug), manifestPath(m.cfg.DataDir, orgSlug), "")
		}
	}
	return firstErr
}

// filterPlainParquetFile streams a decrypted Parquet file and writes surviving rows (excluding
// any matching pm and scrubbing deleted child spans from trace JSON) into a new plaintext Parquet
// file at dstPath.
func filterPlainParquetFile(dataset, srcPath, dstPath string, pm purgeMatcher) (int64, error) {
	switch dataset {
	case DatasetOTelTraces:
		n, _, _, err := writeParquetFile[OTelTraceRow](dstPath, nil, func(yield func(OTelTraceRow) error) error {
			return readParquetRows[OTelTraceRow](srcPath, func(r OTelTraceRow) error {
				scrubbed, _, drop := pm.scrubTrace(r)
				if drop {
					return nil
				}
				return yield(scrubbed)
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
