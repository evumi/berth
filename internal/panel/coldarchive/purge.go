package coldarchive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
// SpanCount, ErrorSpanCount, and clearing promoted error fields if no error spans remain).
// Fails closed on malformed SpansJSON when service purges are active.
func (pm purgeMatcher) scrubTrace(r OTelTraceRow) (out OTelTraceRow, modified bool, drop bool) {
	if pm.matchTrace(r) {
		return r, false, true
	}
	if len(pm.services) == 0 || r.SpansJSON == "" || r.SpansJSON == "[]" {
		return r, false, false
	}
	var rawSpans []json.RawMessage
	if err := json.Unmarshal([]byte(r.SpansJSON), &rawSpans); err != nil {
		// Fail closed: cannot prove unparseable span payload contains no deleted-service spans.
		return r, false, true
	}
	if len(rawSpans) == 0 {
		return r, false, false
	}
	kept := make([]json.RawMessage, 0, len(rawSpans))
	var errCount int32
	removed := false
	removedErrSpan := false
	for _, raw := range rawSpans {
		var hdr struct {
			ServiceID string `json:"service_id"`
			Status    string `json:"status"`
		}
		if err := json.Unmarshal(raw, &hdr); err != nil {
			removed = true
			removedErrSpan = true
			continue
		}
		if hdr.ServiceID != "" && pm.services[hdr.ServiceID] {
			removed = true
			if hdr.Status == "error" {
				removedErrSpan = true
			}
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
		return r, false, true
	}
	enc, err := json.Marshal(kept)
	if err != nil {
		return r, false, true
	}
	r.SpansJSON = string(enc)
	r.SpanCount = int32(len(kept))
	r.ErrorSpanCount = errCount
	if errCount == 0 && r.Status == "error" {
		r.Status = "ok"
	}
	if errCount == 0 || removedErrSpan {
		r.ErrorType = ""
		r.ErrorMessage = ""
	}
	return r, true, false
}

func (pm purgeMatcher) matchWAF(r WAFEventRow) bool {
	return (r.ServiceID != "" && pm.services[r.ServiceID]) || (r.ProjectID != "" && pm.projects[r.ProjectID])
}

func (pm purgeMatcher) matchEdge(r EdgeEventRow) bool {
	return r.ServiceID != "" && pm.services[r.ServiceID]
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

func pendingDeleteKey(pd PendingDelete) string {
	return pd.Dataset + "|" + pd.DayUTC + "|" + pd.Part + "|" + pd.RemoteKey
}

func mergePendingDeletes(dst *[]PendingDelete, src []PendingDelete) bool {
	if len(src) == 0 {
		return false
	}
	seen := make(map[string]bool, len(*dst))
	for _, pd := range *dst {
		seen[pendingDeleteKey(pd)] = true
	}
	added := false
	for _, pd := range src {
		k := pendingDeleteKey(pd)
		if !seen[k] {
			*dst = append(*dst, pd)
			seen[k] = true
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

// parsePartSeq extracts the numeric sequence from part-NNNN.parquet[.berth].
func parsePartSeq(name string) int {
	stem := strings.TrimPrefix(strings.TrimSuffix(strings.TrimSuffix(name, ".berth"), ".parquet"), "part-")
	n, err := strconv.Atoi(stem)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// nextRewrittenPartName allocates a fresh part-NNNN.parquet[.berth] filename for (dataset, dayUTC)
// higher than every existing part sequence (including pending deletes) so rewritten partitions never
// collide with or overwrite live files in place.
func nextRewrittenPartName(parts []core.ColdArchivePartition, deletes []PendingDelete, dataset, dayUTC, oldPart string) (string, error) {
	ext := ".parquet"
	if strings.HasSuffix(oldPart, ".parquet.berth") {
		ext = ".parquet.berth"
	}
	maxSeq := parsePartSeq(oldPart)
	for _, p := range parts {
		if p.Dataset == dataset && p.DayUTC == dayUTC {
			if n := parsePartSeq(p.Part); n > maxSeq {
				maxSeq = n
			}
		}
	}
	for _, pd := range deletes {
		if pd.Dataset == dataset && pd.DayUTC == dayUTC {
			if n := parsePartSeq(pd.Part); n > maxSeq {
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

// uploadManifestShadow serializes mf into a private temp file and uploads it to S3 BEFORE
// committing local manifest.json, avoiding a crash window where local PendingPurges clears
// while S3 still holds a stale pre-purge manifest.
func (m *Manager) uploadManifestShadow(ctx context.Context, rem Remote, prefix, orgSlug string, mf *OrgManifest) error {
	tmpDir, err := m.ensureTmpDir()
	if err != nil {
		return err
	}
	tmpPath, err := allocatePrivateTempPath(tmpDir, "manifest-sync-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmpPath)

	clone := *mf
	clone.Version = manifestVersion
	clone.Partitions = slices.Clone(mf.Partitions)
	b, err := json.MarshalIndent(&clone, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(tmpPath, b, 0o600); err != nil {
		return err
	}
	return rem.UploadFile(ctx, manifestRemoteKey(prefix, orgSlug), tmpPath, "")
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

// FlushOrgPendingPurges retries any pending cold archive purges or superseded-part deletes for
// orgSlug (for example after a transient S3 outage or right before a scheduled DR backup).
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
	if len(mf.PendingPurges) == 0 && len(mf.PendingDeletes) == 0 && !mf.RemoteManifestPending {
		return nil
	}
	var cfg core.TelemetryPlatform
	if m.cfg.Telemetry != nil {
		c, cerr := m.cfg.Telemetry.Settings(ctx)
		if cerr != nil {
			return cerr
		}
		cfg = c
	}
	return m.processPendingPurgesLocked(ctx, orgID, orgSlug, mf, cfg, m.cfg.Now().UTC())
}

// fetchRemoteManifest downloads and strictly validates the org's remote S3 manifest.json.
// Returns core.ErrNotFound (wrapped) when the remote manifest object does not exist.
func (m *Manager) fetchRemoteManifest(ctx context.Context, rem Remote, prefix, orgID, orgSlug string) (*OrgManifest, error) {
	rc, err := rem.Download(ctx, manifestRemoteKey(prefix, orgSlug))
	if err != nil {
		return nil, err
	}
	raw, rdErr := io.ReadAll(io.LimitReader(rc, maxRemoteManifestLen+1))
	_ = rc.Close()
	if rdErr != nil {
		return nil, fmt.Errorf("read remote cold archive manifest: %w", rdErr)
	}
	if int64(len(raw)) > maxRemoteManifestLen {
		return nil, fmt.Errorf("remote cold archive manifest exceeds %d bytes: %w", maxRemoteManifestLen, core.ErrInvalid)
	}
	var parsed OrgManifest
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("parse remote cold archive manifest: %w", err)
	}
	if parsed.OrgID != orgID || (parsed.OrgSlug != "" && parsed.OrgSlug != orgSlug) {
		// As after a new installation that was given the old one's bucket. Writing here would
		// replace archives that installation's backup can still read.
		return nil, fmt.Errorf("the bucket holds the archive of another organization with this name (%s): move it away or set another prefix: %w",
			manifestRemoteKey(prefix, orgSlug), core.ErrConflict)
	}
	parsed.OrgSlug = orgSlug
	if parsed.Watermarks == nil {
		parsed.Watermarks = map[string]int64{}
	}
	for i := range parsed.Partitions {
		parsed.Partitions[i].LocalPresent = false
		if err := validatePartitionMeta(parsed.Partitions[i], orgID, orgSlug); err != nil {
			return nil, err
		}
		if parsed.Partitions[i].RemoteSynced || parsed.Partitions[i].RemoteKey != "" {
			wantKey := partitionRemoteKey(prefix, orgSlug, parsed.Partitions[i].Dataset, parsed.Partitions[i].DayUTC, parsed.Partitions[i].Part)
			if parsed.Partitions[i].RemoteKey != wantKey {
				return nil, fmt.Errorf("remote cold archive partition key mismatch: %w", core.ErrConflict)
			}
		}
	}
	for _, pp := range parsed.PendingPurges {
		if strings.TrimSpace(pp.ServiceID) == "" && strings.TrimSpace(pp.ProjectID) == "" {
			return nil, fmt.Errorf("remote cold archive manifest has empty pending_purge: %w", core.ErrInvalid)
		}
	}
	for _, pd := range parsed.PendingDeletes {
		if err := validatePendingDelete(pd, orgSlug); err != nil {
			return nil, err
		}
		if pd.RemoteKey != "" {
			if err := validateRemoteKeyScope(pd.RemoteKey, prefix, true, orgSlug, pd.Dataset, pd.DayUTC, pd.Part); err != nil {
				return nil, err
			}
		}
	}
	parsed.RemoteManifestPending = false
	return &parsed, nil
}

func (m *Manager) purgeColdScope(ctx context.Context, orgID, orgSlug, projectID string, serviceIDs []string) error {
	if err := telemetry.ValidateOrgSlug(orgSlug); err != nil {
		return err
	}
	unlock := m.lockOrg(orgSlug)
	defer unlock()

	var cfg core.TelemetryPlatform
	if m.cfg.Telemetry != nil {
		c, cerr := m.cfg.Telemetry.Settings(ctx)
		if cerr != nil {
			return cerr
		}
		cfg = c
	}
	s3Mode := cfg.ColdArchive.Mode == core.ColdArchiveModeS3 || cfg.ColdArchive.Mode == core.ColdArchiveModeS3Only

	_, statErr := os.Stat(manifestPath(m.cfg.DataDir, orgSlug))
	if errors.Is(statErr, os.ErrNotExist) {
		if !s3Mode {
			return nil
		}
		// After a DR restore (before sync-down), local manifest.json may be absent while S3 still
		// holds cold partitions. Pull remote manifest if present; if S3 is transiently unreachable,
		// seed a placeholder with RemoteManifestPending=true so future sweeps/sync-down pull the
		// real remote manifest BEFORE scrubbing and NEVER overwrite S3 with an empty manifest.
		var mf *OrgManifest
		var remoteErr error
		rem, rerr := m.openRemote(ctx, cfg)
		if rerr != nil || rem == nil {
			remoteErr = rerr
			if remoteErr == nil {
				remoteErr = errors.New("cold archive remote S3 unavailable")
			}
		} else {
			parsed, derr := m.fetchRemoteManifest(ctx, rem, cfg.ColdArchive.S3.Prefix, orgID, orgSlug)
			if derr == nil {
				mf = parsed
			} else if errors.Is(derr, core.ErrNotFound) {
				// Confirmed: neither local nor remote manifest exists for this org.
				return nil
			} else if errors.Is(derr, core.ErrInvalid) || errors.Is(derr, core.ErrConflict) {
				// Remote manifest is corrupted/invalid; fail closed rather than clobbering S3.
				return derr
			} else {
				remoteErr = derr
			}
		}
		now := m.cfg.Now().UTC()
		var incoming []PendingPurge
		for _, sid := range serviceIDs {
			incoming = append(incoming, PendingPurge{ServiceID: sid, RequestedAt: now})
		}
		if projectID != "" {
			incoming = append(incoming, PendingPurge{ProjectID: projectID, RequestedAt: now})
		}
		if mf == nil {
			mf = &OrgManifest{
				Version:               manifestVersion,
				OrgID:                 orgID,
				OrgSlug:               orgSlug,
				Watermarks:            map[string]int64{},
				Partitions:            []core.ColdArchivePartition{},
				RemoteManifestPending: true,
			}
			mergePendingPurges(&mf.PendingPurges, incoming)
			mf.UpdatedAt = now
			if err := saveManifest(m.cfg.DataDir, mf); err != nil {
				return err
			}
			return remoteErr
		}
		mergePendingPurges(&mf.PendingPurges, incoming)
		mf.UpdatedAt = now
		if err := saveManifest(m.cfg.DataDir, mf); err != nil {
			return err
		}
		return m.processPendingPurgesLocked(ctx, orgID, orgSlug, mf, cfg, now)
	}
	if statErr != nil {
		return statErr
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
	return m.processPendingPurgesLocked(ctx, orgID, orgSlug, mf, cfg, now)
}

// drainPendingDeletesLocked removes superseded local files and remote S3 objects recorded in
// mf.PendingDeletes. Any entry whose deletion fails remains in mf.PendingDeletes so retries
// finish cleanly without ever orphaning un-purged files or breaking cold backups.
func (m *Manager) drainPendingDeletesLocked(
	ctx context.Context,
	orgSlug string,
	mf *OrgManifest,
	cfg core.TelemetryPlatform,
	getRemote func() (Remote, error),
	now time.Time,
) (incomplete bool, firstErr error) {
	if len(mf.PendingDeletes) == 0 {
		return false, nil
	}
	archiveRoot := filepath.Join(m.cfg.DataDir, "archive")
	enforcePrefix := cfg.ColdArchive.S3.Endpoint != ""
	var remaining []PendingDelete
	changed := false

	for _, pd := range mf.PendingDeletes {
		if err := validatePendingDelete(pd, orgSlug); err != nil {
			remaining = append(remaining, pd)
			incomplete = true
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if pd.RemoteKey != "" {
			if err := validateRemoteKeyScope(pd.RemoteKey, cfg.ColdArchive.S3.Prefix, enforcePrefix, orgSlug, pd.Dataset, pd.DayUTC, pd.Part); err != nil {
				remaining = append(remaining, pd)
				incomplete = true
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			rem, rerr := getRemote()
			if rerr != nil || rem == nil {
				if rerr == nil {
					rerr = errors.New("cold archive remote S3 unavailable for superseded part cleanup")
				}
				remaining = append(remaining, pd)
				incomplete = true
				if firstErr == nil {
					firstErr = rerr
				}
				continue
			}
			if err := rem.Remove(ctx, pd.RemoteKey); err != nil && !errors.Is(err, core.ErrNotFound) {
				remaining = append(remaining, pd)
				incomplete = true
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			pd.RemoteKey = ""
			changed = true
		}
		if pd.LocalPresent {
			lp := partitionLocalPath(m.cfg.DataDir, orgSlug, pd.Dataset, pd.DayUTC, pd.Part)
			if err := rejectSymlinkComponents(archiveRoot, lp); err != nil {
				remaining = append(remaining, pd)
				incomplete = true
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			if err := os.Remove(lp); err != nil && !errors.Is(err, os.ErrNotExist) {
				remaining = append(remaining, pd)
				incomplete = true
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			_ = os.Remove(filepath.Dir(lp))
			m.plainCache.evictPart(orgSlug, pd.Dataset, pd.DayUTC, pd.Part)
			pd.LocalPresent = false
			changed = true
		}
	}
	if changed {
		mf.PendingDeletes = remaining
		mf.UpdatedAt = now
		if err := saveManifest(m.cfg.DataDir, mf); err != nil {
			incomplete = true
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return incomplete, firstErr
}

// processPendingPurgesLocked rewrites or deletes every cold archive partition containing rows
// matching mf.PendingPurges and drains mf.PendingDeletes. Callers must hold m.lockOrg(orgSlug).
//
// Crash-safety invariants:
//   - Case B (mixed rewrite) writes a NEW part-NNNN file (new derived key & S3 key), records the
//     superseded old part in mf.PendingDeletes in the SAME atomic saveManifest that switches to
//     newPart, and then drains PendingDeletes (retaining failed deletes for durable retry).
//   - Case A (exclusive delete) saves manifest.json per removed partition, and treats confirmed
//     local+remote NotFound during a pending purge retry as already deleted.
//   - In S3 mode, the cleared manifest is uploaded to S3 from a shadow file BEFORE clearing local
//     PendingPurges so a crash never leaves S3 with a stale pre-purge manifest.
func (m *Manager) processPendingPurgesLocked(
	ctx context.Context,
	orgID, orgSlug string,
	mf *OrgManifest,
	cfg core.TelemetryPlatform,
	now time.Time,
) error {
	matcher := newPurgeMatcher(mf.PendingPurges)
	if matcher.empty() && len(mf.PendingDeletes) == 0 && !mf.RemoteManifestPending {
		return nil
	}
	s3Mode := cfg.ColdArchive.Mode == core.ColdArchiveModeS3 || cfg.ColdArchive.Mode == core.ColdArchiveModeS3Only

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

	// If this manifest was seeded locally while S3 was unreachable after a DR restore, pull
	// the authoritative remote manifest BEFORE draining or uploading so we never wipe S3.
	if mf.RemoteManifestPending {
		if !s3Mode {
			mf.RemoteManifestPending = false
			mf.UpdatedAt = now
			if err := saveManifest(m.cfg.DataDir, mf); err != nil {
				return err
			}
		} else {
			rem, rerr := getRemote()
			if rerr != nil || rem == nil {
				if rerr == nil {
					rerr = errors.New("cold archive remote S3 unavailable to hydrate post-DR manifest")
				}
				return rerr
			}
			remoteMF, derr := m.fetchRemoteManifest(ctx, rem, cfg.ColdArchive.S3.Prefix, orgID, orgSlug)
			if derr != nil && !errors.Is(derr, core.ErrNotFound) {
				return derr
			}
			if remoteMF != nil {
				mergePendingPurges(&mf.PendingPurges, remoteMF.PendingPurges)
				mergePendingDeletes(&mf.PendingDeletes, remoteMF.PendingDeletes)
				byKey := make(map[string]core.ColdArchivePartition, len(mf.Partitions)+len(remoteMF.Partitions))
				for _, p := range mf.Partitions {
					byKey[p.Dataset+"|"+p.DayUTC+"|"+p.Part] = p
				}
				for _, rp := range remoteMF.Partitions {
					k := rp.Dataset + "|" + rp.DayUTC + "|" + rp.Part
					if _, ok := byKey[k]; !ok {
						byKey[k] = rp
					}
				}
				mf.Partitions = mf.Partitions[:0]
				for _, p := range byKey {
					mf.Partitions = append(mf.Partitions, p)
				}
				if mf.Watermarks == nil {
					mf.Watermarks = map[string]int64{}
				}
				for ds, wm := range remoteMF.Watermarks {
					if ValidateDataset(ds) == nil && wm > mf.Watermarks[ds] {
						mf.Watermarks[ds] = wm
					}
				}
				matcher = newPurgeMatcher(mf.PendingPurges)
			}
			mf.RemoteManifestPending = false
			mf.UpdatedAt = now
			if err := saveManifest(m.cfg.DataDir, mf); err != nil {
				return err
			}
		}
	}

	var firstErr error
	recordErr := func(e error) {
		if e != nil && firstErr == nil {
			firstErr = e
		}
	}
	delIncomplete, delErr := m.drainPendingDeletesLocked(ctx, orgSlug, mf, cfg, getRemote, now)
	recordErr(delErr)

	if matcher.empty() {
		if !delIncomplete && s3Mode {
			if rem, rerr := getRemote(); rerr == nil && rem != nil {
				_ = m.uploadManifestShadow(ctx, rem, cfg.ColdArchive.S3.Prefix, orgSlug, mf)
			}
		}
		return firstErr
	}

	if len(mf.Partitions) == 0 {
		if delIncomplete {
			return firstErr
		}
		cleared := *mf
		cleared.PendingPurges = nil
		cleared.PendingDeletes = nil
		cleared.UpdatedAt = now
		if s3Mode {
			rem, rerr := getRemote()
			if rerr != nil || rem == nil {
				if rerr == nil {
					rerr = errors.New("cold archive remote S3 unavailable for manifest sync")
				}
				return rerr
			}
			if err := m.uploadManifestShadow(ctx, rem, cfg.ColdArchive.S3.Prefix, orgSlug, &cleared); err != nil {
				return err
			}
		}
		mf.PendingPurges = nil
		mf.PendingDeletes = nil
		mf.UpdatedAt = now
		return saveManifest(m.cfg.DataDir, mf)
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
	incomplete := delIncomplete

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

		src, serr := m.openPartitionReaderWithRemote(ctx, orgID, orgSlug, p, &cfg, getRemote)
		if serr != nil {
			clear(oldPartKey)
			_ = plainTmp.Close()
			_ = os.Remove(plainPath)
			if errors.Is(serr, core.ErrNotFound) || errors.Is(serr, os.ErrNotExist) {
				if _, lerr := os.Stat(oldLocalPath); errors.Is(lerr, os.ErrNotExist) {
					m.plainCache.evictPart(orgSlug, p.Dataset, p.DayUTC, p.Part)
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

		// Fast path: prune untouched partitions via Parquet ColumnIndex/Statistics min/max bounds
		// before decompressing and decoding millions of rows.
		if !parquetMayContainPurge(plainPath, p.Dataset, matcher) {
			_ = os.Remove(plainPath)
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
		case DatasetEdgeEvents:
			scanErr = readParquetRows[EdgeEventRow](plainPath, func(r EdgeEventRow) error {
				totalRows++
				if matcher.matchEdge(r) {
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
				if err := os.Remove(oldLocalPath); err != nil && !errors.Is(err, os.ErrNotExist) {
					incomplete = true
					recordErr(err)
					continue
				}
				_ = os.Remove(filepath.Dir(oldLocalPath))
			}
			m.plainCache.evictPart(orgSlug, p.Dataset, p.DayUTC, p.Part)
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
		// and remote key, record old part in PendingDeletes inside the atomic manifest swap,
		// and drain PendingDeletes so superseded files are never orphaned on crash or S3 error.
		if p.RemoteSynced && p.RemoteKey != "" {
			if err := validateRemoteKeyScope(p.RemoteKey, cfg.ColdArchive.S3.Prefix, enforcePrefix, orgSlug, p.Dataset, p.DayUTC, p.Part); err != nil {
				_ = os.Remove(plainPath)
				incomplete = true
				recordErr(err)
				continue
			}
		}
		newPart, err := m.nextAvailablePartNameLocked(&OrgManifest{Partitions: parts, PendingDeletes: mf.PendingDeletes}, orgSlug, p.Dataset, p.DayUTC, p.Encrypted)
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
		case DatasetEdgeEvents:
			newRows, newSize, newSHA, writeErr = writeParquetFile[EdgeEventRow](outTmp, newPartKey, func(yield func(EdgeEventRow) error) error {
				return readParquetRows[EdgeEventRow](plainPath, func(r EdgeEventRow) error {
					if matcher.matchEdge(r) {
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
		var oldRemoteToDelete string
		if oldP.RemoteSynced && oldP.RemoteKey != "" && oldP.RemoteKey != newRemoteKey {
			oldRemoteToDelete = oldP.RemoteKey
		}
		prevPendingDeletes := slices.Clone(mf.PendingDeletes)
		if oldP.LocalPresent || oldRemoteToDelete != "" {
			mergePendingDeletes(&mf.PendingDeletes, []PendingDelete{{
				Dataset:      oldP.Dataset,
				DayUTC:       oldP.DayUTC,
				Part:         oldP.Part,
				LocalPresent: oldP.LocalPresent,
				RemoteKey:    oldRemoteToDelete,
			}})
		}
		mf.UpdatedAt = now
		if err := saveManifest(m.cfg.DataDir, mf); err != nil {
			parts[i] = oldP
			mf.Partitions = rebuildParts()
			mf.PendingDeletes = prevPendingDeletes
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

		// Manifest now safely points to newPart and durably tracks oldP in PendingDeletes; drain now.
		m.plainCache.evictPart(orgSlug, oldP.Dataset, oldP.DayUTC, oldP.Part)
		drainInc, drainErr := m.drainPendingDeletesLocked(ctx, orgSlug, mf, cfg, getRemote, now)
		if drainInc {
			incomplete = true
		}
		recordErr(drainErr)
		dirty = true
	}

	mf.Partitions = rebuildParts()
	if !incomplete && len(mf.PendingDeletes) == 0 {
		cleared := *mf
		cleared.PendingPurges = nil
		cleared.PendingDeletes = nil
		cleared.UpdatedAt = now
		if s3Mode {
			rem, rerr := getRemote()
			if rerr != nil || rem == nil {
				if rerr == nil {
					rerr = errors.New("cold archive remote S3 unavailable for manifest sync")
				}
				recordErr(rerr)
				return firstErr
			}
			// Upload cleared manifest to S3 FIRST so a crash cannot clear local PendingPurges
			// while S3 still holds a stale pre-purge manifest.
			if err := m.uploadManifestShadow(ctx, rem, cfg.ColdArchive.S3.Prefix, orgSlug, &cleared); err != nil {
				recordErr(err)
				return firstErr
			}
		}
		mf.PendingPurges = nil
		mf.PendingDeletes = nil
		mf.UpdatedAt = now
		if err := saveManifest(m.cfg.DataDir, mf); err != nil {
			return err
		}
	} else if dirty && s3Mode {
		if rem, err := getRemote(); err == nil && rem != nil {
			_ = m.uploadManifestShadow(ctx, rem, cfg.ColdArchive.S3.Prefix, orgSlug, mf)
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
	case DatasetEdgeEvents:
		n, _, _, err := writeParquetFile[EdgeEventRow](dstPath, nil, func(yield func(EdgeEventRow) error) error {
			return readParquetRows[EdgeEventRow](srcPath, func(r EdgeEventRow) error {
				if pm.matchEdge(r) {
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
