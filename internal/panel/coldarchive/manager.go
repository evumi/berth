package coldarchive

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/otelstore"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/telemetry"
)

const (
	dataKeySettingKey    = "telemetry.cold_archive_data_key"
	dataKeyPurpose       = "telemetry-cold-archive"
	dataKeyID            = "parquet-data-key"
	daySec               = 86400
	maxRemoteManifestLen = 16 << 20
)

// Config configures the coldarchive Manager.
type Config struct {
	DataDir      string
	MainStore    store.Store
	Telemetry    *telemetry.Manager
	OTelStore    *otelstore.Store
	Box          telemetry.SystemSecretBox
	KeyOverride  []byte // Optional explicit 32-byte key (used by offline CLI export/tests)
	RemoteClient func(cfg core.TelemetryColdS3Config, creds telemetry.ColdS3Credentials) (Remote, error)
	Now          func() time.Time
	Log          *slog.Logger
}

type orgLockEntry struct {
	mu   sync.Mutex
	refs int
}

// Manager orchestrates Archive-Before-Prune Parquet cold archiving, S3 incremental upload,
// 3-year retention expiry, single-day trace/WAF lookup, and decrypted Parquet export.
type Manager struct {
	cfg Config

	// orgLocks serialize manifest + partition updates per org slug.
	mu       sync.Mutex
	orgLocks map[string]*orgLockEntry

	grantsMu sync.Mutex
	grants   map[string]*pendingUploadGrant

	keyMu   sync.Mutex
	dataKey []byte

	plainCache *plainParquetCache
}

// New creates a coldarchive Manager.
func New(cfg Config) *Manager {
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.RemoteClient == nil {
		cfg.RemoteClient = func(s3cfg core.TelemetryColdS3Config, creds telemetry.ColdS3Credentials) (Remote, error) {
			return NewS3Remote(s3cfg, creds, s3cfg.AllowHTTP)
		}
	}
	var cacheDir string
	if cfg.DataDir != "" {
		archiveRoot := filepath.Join(cfg.DataDir, "archive")
		cacheDir = filepath.Join(archiveRoot, ".cache")
		// Wipe any leftover decrypted plaintext cache from a prior process lifetime on startup
		// so deleted-org or purged-service plaintext can never survive restarts.
		if rejectSymlinkComponents(archiveRoot, cacheDir) == nil {
			_ = os.RemoveAll(cacheDir)
		}
	}
	return &Manager{
		cfg:        cfg,
		orgLocks:   map[string]*orgLockEntry{},
		grants:     map[string]*pendingUploadGrant{},
		plainCache: newPlainParquetCache(cacheDir, defaultPlainCacheMaxBytes, defaultPlainCacheMaxEntries),
	}
}

func (m *Manager) lockOrg(orgSlug string) func() {
	m.mu.Lock()
	l, ok := m.orgLocks[orgSlug]
	if !ok {
		l = &orgLockEntry{}
		m.orgLocks[orgSlug] = l
	}
	l.refs++
	m.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		m.mu.Lock()
		l.refs--
		if l.refs == 0 && m.orgLocks[orgSlug] == l {
			delete(m.orgLocks, orgSlug)
		}
		m.mu.Unlock()
	}
}

// derivePartitionKey binds encryption to (orgID, dataset, dayUTC, part) via HMAC-SHA256
// so ciphertext copied across orgs, datasets, or days cannot decrypt under another scope.
func derivePartitionKey(rootKey []byte, orgID, dataset, dayUTC, part string) []byte {
	mac := hmac.New(sha256.New, rootKey)
	mac.Write([]byte("berth.coldarchive.v1\x00"))
	mac.Write([]byte(orgID))
	mac.Write([]byte{0})
	mac.Write([]byte(dataset))
	mac.Write([]byte{0})
	mac.Write([]byte(dayUTC))
	mac.Write([]byte{0})
	mac.Write([]byte(part))
	return mac.Sum(nil)
}

// ensureDataKey loads or generates the 32-byte XChaCha20-Poly1305 root key used to derive
// per-partition encryption keys for .parquet.berth files. The key is sealed under secrets.Box
// in system_settings so it travels safely in .bdr backups and panel moves without ever being
// uploaded to S3/R2.
func (m *Manager) ensureDataKey(ctx context.Context, create bool) ([]byte, error) {
	if len(m.cfg.KeyOverride) == 32 {
		out := make([]byte, 32)
		copy(out, m.cfg.KeyOverride)
		return out, nil
	}
	m.keyMu.Lock()
	defer m.keyMu.Unlock()
	if len(m.dataKey) == 32 {
		out := make([]byte, 32)
		copy(out, m.dataKey)
		return out, nil
	}
	if m.cfg.MainStore == nil || m.cfg.Box == nil {
		return nil, errors.New("cold archive encryption key store is unavailable")
	}
	raw, err := m.cfg.MainStore.System().SystemSetting(ctx, dataKeySettingKey)
	if err == nil {
		if len(strings.TrimSpace(string(raw))) == 0 {
			return nil, errors.New("empty cold archive encryption key envelope")
		}
		var env struct {
			CT    string `json:"ct"`
			Nonce string `json:"nonce"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("decode cold archive key envelope: %w", err)
		}
		ct, err := base64.StdEncoding.DecodeString(env.CT)
		if err != nil {
			return nil, err
		}
		nonce, err := base64.StdEncoding.DecodeString(env.Nonce)
		if err != nil {
			return nil, err
		}
		key, err := m.cfg.Box.OpenSystemSecret(dataKeyPurpose, dataKeyID, ct, nonce)
		if err != nil {
			return nil, err
		}
		if len(key) != 32 {
			return nil, errors.New("invalid cold archive encryption key length")
		}
		m.dataKey = make([]byte, 32)
		copy(m.dataKey, key)
		return key, nil
	}
	if !errors.Is(err, core.ErrNotFound) {
		return nil, fmt.Errorf("read cold archive encryption key: %w", err)
	}
	if !create {
		return nil, core.ErrNotFound
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	ct, nonce, err := m.cfg.Box.SealSystemSecret(dataKeyPurpose, dataKeyID, key)
	if err != nil {
		clear(key)
		return nil, err
	}
	payload, err := json.Marshal(map[string]string{
		"ct":    base64.StdEncoding.EncodeToString(ct),
		"nonce": base64.StdEncoding.EncodeToString(nonce),
	})
	if err != nil {
		clear(key)
		return nil, err
	}
	if err := m.cfg.MainStore.System().PutSystemSetting(ctx, dataKeySettingKey, payload); err != nil {
		clear(key)
		return nil, err
	}
	m.dataKey = make([]byte, 32)
	copy(m.dataKey, key)
	return key, nil
}

// ColdWatermarkSec implements telemetry.ColdArchiveHook: returns the earliest unarchived UTC
// day start (unix sec) for (orgSlug, dataset). Hot pruning pauses before this boundary in
// pause_prune mode.
func (m *Manager) ColdWatermarkSec(orgSlug, dataset string) int64 {
	if telemetry.ValidateOrgSlug(orgSlug) != nil || ValidateDataset(dataset) != nil {
		return 0
	}
	mf, err := loadManifest(m.cfg.DataDir, "", orgSlug)
	if err != nil || mf == nil {
		return 0
	}
	return mf.Watermarks[dataset]
}

// TracePruneGuard returns a callback suitable for otelstore.Store.SetColdArchiveGuard.
// Fails closed (pauses hot trace pruning) if reading platform settings fails transiently.
func (m *Manager) TracePruneGuard() func(ctx context.Context, orgSlug string) (int64, bool) {
	return func(ctx context.Context, orgSlug string) (int64, bool) {
		if m.cfg.Telemetry == nil {
			return 0, false
		}
		cfg, err := m.cfg.Telemetry.Settings(ctx)
		if err != nil {
			m.cfg.Log.Warn("cold archive trace prune guard failed to read settings; failing closed", "org", orgSlug, "err", err)
			return 0, true
		}
		ca := cfg.ColdArchive
		if ca.Mode == core.ColdArchiveModeOff || ca.OverflowPolicy != core.ColdArchiveOverflowPause {
			return 0, false
		}
		if !slices.Contains(ca.Datasets, DatasetOTelTraces) {
			return 0, false
		}
		return m.ColdWatermarkSec(orgSlug, DatasetOTelTraces), true
	}
}

// OrgColdUsage implements telemetry.ColdArchiveHook.
func (m *Manager) OrgColdUsage(orgSlug string) (localBytes, remoteBytes int64, partitions int) {
	if telemetry.ValidateOrgSlug(orgSlug) != nil {
		return 0, 0, 0
	}
	mf, err := loadManifest(m.cfg.DataDir, "", orgSlug)
	if err != nil || mf == nil {
		return 0, 0, 0
	}
	for _, p := range mf.Partitions {
		if p.LocalPresent {
			localBytes += p.SizeBytes
		}
		if p.RemoteSynced {
			remoteBytes += p.SizeBytes
		}
	}
	return localBytes, remoteBytes, len(mf.Partitions)
}

// DeleteOrgCold implements telemetry.ColdArchiveHook.
func (m *Manager) DeleteOrgCold(ctx context.Context, orgSlug string) error {
	if err := telemetry.ValidateOrgSlug(orgSlug); err != nil {
		return err
	}
	unlock := m.lockOrg(orgSlug)
	defer unlock()

	archiveRoot := filepath.Join(m.cfg.DataDir, "archive")
	orgDir := orgArchiveDir(m.cfg.DataDir, orgSlug)
	if err := rejectSymlinkComponents(archiveRoot, orgDir); err != nil {
		return err
	}

	// Best-effort remote deletion if S3 configured (strictly validated against org scope).
	if m.cfg.Telemetry != nil {
		if cfg, err := m.cfg.Telemetry.Settings(ctx); err == nil && (cfg.ColdArchive.Mode == core.ColdArchiveModeS3 || cfg.ColdArchive.Mode == core.ColdArchiveModeS3Only) {
			if mf, err := loadManifest(m.cfg.DataDir, "", orgSlug); err == nil && mf != nil {
				if remote, err := m.openRemote(ctx, cfg); err == nil && remote != nil {
					for _, p := range mf.Partitions {
						if p.RemoteSynced && p.RemoteKey != "" {
							if validateRemoteKeyScope(p.RemoteKey, cfg.ColdArchive.S3.Prefix, true, orgSlug, p.Dataset, p.DayUTC, p.Part) == nil {
								_ = remote.Remove(ctx, p.RemoteKey)
							}
						}
					}
					for _, pd := range mf.PendingDeletes {
						if pd.RemoteKey != "" {
							if validateRemoteKeyScope(pd.RemoteKey, cfg.ColdArchive.S3.Prefix, true, orgSlug, pd.Dataset, pd.DayUTC, pd.Part) == nil {
								_ = remote.Remove(ctx, pd.RemoteKey)
							}
						}
					}
					_ = remote.Remove(ctx, manifestRemoteKey(cfg.ColdArchive.S3.Prefix, orgSlug))
				}
			}
		}
	}
	m.plainCache.evictOrg(orgSlug)
	return os.RemoveAll(orgDir)
}

func (m *Manager) openRemote(ctx context.Context, cfg core.TelemetryPlatform) (Remote, error) {
	if cfg.ColdArchive.Mode != core.ColdArchiveModeS3 && cfg.ColdArchive.Mode != core.ColdArchiveModeS3Only {
		return nil, nil
	}
	if m.cfg.Telemetry == nil {
		return nil, errors.New("telemetry manager not wired for S3 credentials")
	}
	creds, err := m.cfg.Telemetry.ColdS3Credentials(ctx)
	if err != nil {
		return nil, err
	}
	return m.cfg.RemoteClient(cfg.ColdArchive.S3, creds)
}

// loadManifestForWriteLocked is loadManifest for callers that add partitions. A panel restored
// without its local index, or with that of an older backup (marked by disaster.Restore), must
// first take in the bucket's: replacing that one would forget the partitions only it lists, and
// reuse their names. Callers hold lockOrg(orgSlug).
func (m *Manager) loadManifestForWriteLocked(ctx context.Context, orgID, orgSlug string, cfg core.TelemetryPlatform) (*OrgManifest, error) {
	mode := cfg.ColdArchive.Mode
	_, statErr := os.Stat(manifestPath(m.cfg.DataDir, orgSlug))
	mf, err := loadManifest(m.cfg.DataDir, orgID, orgSlug)
	if err != nil {
		return nil, err
	}
	if mode != core.ColdArchiveModeS3 && mode != core.ColdArchiveModeS3Only {
		if mf.RemoteManifestPending {
			mf.RemoteManifestPending = false
			mf.UpdatedAt = m.cfg.Now().UTC()
			if err := saveManifest(m.cfg.DataDir, mf); err != nil {
				return nil, err
			}
		}
		return mf, nil
	}
	if !errors.Is(statErr, os.ErrNotExist) && !mf.RemoteManifestPending {
		return mf, nil
	}
	remote, err := m.openRemote(ctx, cfg)
	if err == nil && remote == nil {
		err = errors.New("cold archive remote S3 unavailable")
	}
	if err != nil {
		return nil, err
	}
	remoteMF, err := m.fetchRemoteManifest(ctx, remote, cfg.ColdArchive.S3.Prefix, orgID, orgSlug)
	if err == nil {
		m.mergeRemoteManifest(orgSlug, mf, remoteMF)
	} else if !errors.Is(err, core.ErrNotFound) {
		return nil, fmt.Errorf("read remote cold archive index: %w", err)
	}
	// Saved so the bucket is asked once per organization.
	mf.RemoteManifestPending = false
	if err := saveManifest(m.cfg.DataDir, mf); err != nil {
		return nil, err
	}
	return mf, nil
}

// RunOrgArchive implements telemetry.ColdArchiveHook: archives completed UTC days from hot
// traces.db and waf_events into daily Parquet files, syncs incrementally to S3/R2 when enabled,
// enforces 3-year retention expiry, and caps local cache size per org.
func (m *Manager) RunOrgArchive(ctx context.Context, orgID, orgSlug string, cfg core.TelemetryPlatform, now time.Time) error {
	if err := telemetry.ValidateOrgSlug(orgSlug); err != nil {
		return err
	}
	ca := cfg.ColdArchive
	if ca.Mode == core.ColdArchiveModeOff || len(ca.Datasets) == 0 {
		// Even when archiving is off, still flush any pending purges on existing partitions.
		return m.FlushOrgPendingPurges(ctx, orgID, orgSlug)
	}
	if now.IsZero() {
		now = m.cfg.Now().UTC()
	} else {
		now = now.UTC()
	}
	m.cleanupStaleTmp(now)

	unlock := m.lockOrg(orgSlug)
	defer unlock()

	mf, err := m.loadManifestForWriteLocked(ctx, orgID, orgSlug, cfg)
	if err != nil {
		return err
	}
	if len(mf.PendingPurges) > 0 || len(mf.PendingDeletes) > 0 || mf.RemoteManifestPending {
		if perr := m.processPendingPurgesLocked(ctx, orgID, orgSlug, mf, cfg, now); perr != nil {
			m.cfg.Log.Warn("cold archive pending purge retry incomplete", "org", orgSlug, "err", perr)
		}
		if mf.RemoteManifestPending {
			// Do not archive or mirror an unhydrated placeholder manifest to S3 until remote
			// manifest hydration succeeds (avoiding clobbering existing S3 partitions).
			return errors.New("cold archive remote manifest hydration pending; deferring archive sweep")
		}
	}
	archiveRoot := filepath.Join(m.cfg.DataDir, "archive")
	dirty := false

	var encryptKey []byte
	encrypted := ca.Encryption != core.ColdArchiveEncPlaintext
	if encrypted {
		encryptKey, err = m.ensureDataKey(ctx, true)
		if err != nil {
			return fmt.Errorf("cold archive key: %w", err)
		}
		defer clear(encryptKey)
	}

	// Leave a 2-minute midnight grace window so late batches arriving right after 00:00 UTC
	// finish flushing before yesterday's partition is sealed.
	graceNow := now.Add(-2 * time.Minute)
	cutoffToday := time.Date(graceNow.Year(), graceNow.Month(), graceNow.Day(), 0, 0, 0, 0, time.UTC).Unix()
	existingDays := map[string]bool{}
	var localBytesNow int64
	for _, p := range mf.Partitions {
		existingDays[p.Dataset+"|"+p.DayUTC] = true
		if p.LocalPresent {
			localBytesNow += p.SizeBytes
		}
	}
	maxLocalBytes := int64(ca.MaxLocalMBOrg) << 20
	enforcePauseQuota := ca.Mode == core.ColdArchiveModeLocal && ca.OverflowPolicy == core.ColdArchiveOverflowPause && maxLocalBytes > 0

	// 1. Archive completed UTC days for each enabled dataset.
	minUnarchivedDay := make(map[string]int64, len(ca.Datasets))
	for _, dataset := range ca.Datasets {
		minUnarchivedDay[dataset] = cutoffToday
		wm := mf.Watermarks[dataset]
		var days []int64
		switch dataset {
		case DatasetOTelTraces:
			if m.cfg.OTelStore == nil {
				continue
			}
			days, err = m.cfg.OTelStore.TraceDaysBefore(ctx, orgID, orgSlug, wm, cutoffToday)
			if err != nil {
				return err
			}
		case DatasetWAFEvents:
			if m.cfg.Telemetry == nil || m.cfg.Telemetry.TelemetryStore() == nil {
				continue
			}
			days, err = m.cfg.Telemetry.TelemetryStore().WAFEventDaysBefore(ctx, orgID, orgSlug, wm, cutoffToday)
			if err != nil {
				return err
			}
		default:
			continue
		}

		for _, dayStart := range days {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			dayStr := time.Unix(dayStart, 0).UTC().Format("2006-01-02")
			if existingDays[dataset+"|"+dayStr] {
				continue
			}
			// In local + pause_prune mode, stop archiving new days once local quota is reached
			// so the cold watermark stays behind unarchived days and pauses hot pruning.
			if enforcePauseQuota && localBytesNow >= maxLocalBytes {
				m.cfg.Log.Warn("cold archive local quota reached in pause_prune mode; pausing new archives",
					"org", orgSlug, "dataset", dataset, "day", dayStr, "local_bytes", localBytesNow, "max_bytes", maxLocalBytes)
				if dayStart < minUnarchivedDay[dataset] {
					minUnarchivedDay[dataset] = dayStart
				}
				break
			}
			part, err := m.archiveSingleDay(ctx, orgID, orgSlug, dataset, dayStart, dayStr, encrypted, encryptKey, now)
			if err != nil {
				return err
			}
			if part != nil {
				mf.Partitions = append(mf.Partitions, *part)
				existingDays[dataset+"|"+dayStr] = true
				localBytesNow += part.SizeBytes
				dirty = true
			}
		}
	}

	if dirty {
		mf.UpdatedAt = now
		if err := saveManifest(m.cfg.DataDir, mf); err != nil {
			return err
		}
	}

	// 2. Incremental S3/R2 upload for un-synced partitions.
	var remote Remote
	var remoteErr error
	if ca.Mode == core.ColdArchiveModeS3 || ca.Mode == core.ColdArchiveModeS3Only {
		remote, remoteErr = m.openRemote(ctx, cfg)
		if remoteErr != nil {
			m.cfg.Log.Warn("cold archive S3 unavailable", "org", orgSlug, "err", remoteErr)
		} else if remote != nil {
			remoteDirty := false
			lostIdx := map[int]bool{}
			var s3OnlyCleanup []string
			for i := range mf.Partitions {
				p := &mf.Partitions[i]
				if p.RemoteSynced || !p.LocalPresent {
					continue
				}
				localPath := partitionLocalPath(m.cfg.DataDir, orgSlug, p.Dataset, p.DayUTC, p.Part)
				if err := rejectSymlinkComponents(archiveRoot, localPath); err != nil {
					remoteErr = err
					m.cfg.Log.Warn("cold archive symlink rejected before S3 upload", "org", orgSlug, "dataset", p.Dataset, "day", p.DayUTC, "err", err)
					break
				}
				if _, statErr := os.Stat(localPath); errors.Is(statErr, os.ErrNotExist) {
					m.cfg.Log.Warn("cold archive local file missing before S3 upload; dropping stale manifest entry so day can re-archive",
						"org", orgSlug, "dataset", p.Dataset, "day", p.DayUTC, "part", p.Part)
					if dt, derr := ValidateDayUTC(p.DayUTC); derr == nil {
						if cur, ok := minUnarchivedDay[p.Dataset]; !ok || dt.Unix() < cur {
							minUnarchivedDay[p.Dataset] = dt.Unix()
						}
					}
					m.plainCache.evictPart(orgSlug, p.Dataset, p.DayUTC, p.Part)
					lostIdx[i] = true
					remoteDirty = true
					dirty = true
					continue
				}
				key := partitionRemoteKey(ca.S3.Prefix, orgSlug, p.Dataset, p.DayUTC, p.Part)
				if err := remote.UploadFile(ctx, key, localPath, p.SHA256); err != nil {
					if errors.Is(err, os.ErrNotExist) {
						if dt, derr := ValidateDayUTC(p.DayUTC); derr == nil {
							if cur, ok := minUnarchivedDay[p.Dataset]; !ok || dt.Unix() < cur {
								minUnarchivedDay[p.Dataset] = dt.Unix()
							}
						}
						m.plainCache.evictPart(orgSlug, p.Dataset, p.DayUTC, p.Part)
						lostIdx[i] = true
						remoteDirty = true
						dirty = true
						continue
					}
					remoteErr = err
					m.cfg.Log.Warn("cold archive S3 upload failed", "org", orgSlug, "dataset", p.Dataset, "day", p.DayUTC, "err", err)
					break
				}
				p.RemoteKey = key
				p.RemoteSynced = true
				if ca.Mode == core.ColdArchiveModeS3Only {
					s3OnlyCleanup = append(s3OnlyCleanup, p.Dataset+"|"+p.DayUTC+"|"+p.Part)
				}
				remoteDirty = true
				dirty = true
			}
			if len(lostIdx) > 0 {
				kept := make([]core.ColdArchivePartition, 0, len(mf.Partitions)-len(lostIdx))
				for i, p := range mf.Partitions {
					if !lostIdx[i] {
						kept = append(kept, p)
					}
				}
				mf.Partitions = kept
			}
			if remoteDirty {
				// Persist RemoteSynced: true BEFORE deleting s3_only local copies so a crash
				// never leaves an uploaded object missing from manifest.json.
				mf.UpdatedAt = now
				if err := saveManifest(m.cfg.DataDir, mf); err != nil {
					return err
				}
				if len(s3OnlyCleanup) > 0 {
					cleanupSet := make(map[string]bool, len(s3OnlyCleanup))
					for _, k := range s3OnlyCleanup {
						cleanupSet[k] = true
					}
					cleaned := false
					for i := range mf.Partitions {
						p := &mf.Partitions[i]
						if !cleanupSet[p.Dataset+"|"+p.DayUTC+"|"+p.Part] || !p.LocalPresent {
							continue
						}
						lp := partitionLocalPath(m.cfg.DataDir, orgSlug, p.Dataset, p.DayUTC, p.Part)
						if rejectSymlinkComponents(archiveRoot, lp) == nil {
							if err := os.Remove(lp); err == nil || errors.Is(err, os.ErrNotExist) {
								p.LocalPresent = false
								cleaned = true
							}
						}
					}
					if cleaned {
						mf.UpdatedAt = now
						if err := saveManifest(m.cfg.DataDir, mf); err != nil {
							return err
						}
					}
				}
				// Mirror updated manifest.json to S3 so remote bucket is self-describing for DR.
				if err := remote.UploadFile(ctx, manifestRemoteKey(ca.S3.Prefix, orgSlug), manifestPath(m.cfg.DataDir, orgSlug), ""); err != nil {
					m.cfg.Log.Warn("cold archive remote manifest sync failed", "org", orgSlug, "err", err)
					if remoteErr == nil {
						remoteErr = err
					}
				}
			}
		}
	}

	// 3. Advance watermarks only past verified archived (and remote-synced, when configured) days.
	for _, dataset := range ca.Datasets {
		minUnsyncedDay := minUnarchivedDay[dataset]
		if ca.Mode == core.ColdArchiveModeS3 || ca.Mode == core.ColdArchiveModeS3Only {
			for _, p := range mf.Partitions {
				if p.Dataset != dataset || p.RemoteSynced {
					continue
				}
				if dt, err := ValidateDayUTC(p.DayUTC); err == nil && dt.Unix() < minUnsyncedDay {
					minUnsyncedDay = dt.Unix()
				}
			}
		}
		if minUnsyncedDay > mf.Watermarks[dataset] {
			mf.Watermarks[dataset] = minUnsyncedDay
			dirty = true
		}
	}

	// 4. Enforce 3-year retention expiry (default 1095d) across both local and remote partitions.
	retDays := ca.RetentionDays
	if retDays <= 0 {
		retDays = core.TelemetryDefaultColdDays
	}
	cutoffDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -retDays).Format("2006-01-02")
	kept := mf.Partitions[:0]
	for _, p := range mf.Partitions {
		if p.DayUTC < cutoffDay {
			if p.LocalPresent {
				lp := partitionLocalPath(m.cfg.DataDir, orgSlug, p.Dataset, p.DayUTC, p.Part)
				if err := rejectSymlinkComponents(archiveRoot, lp); err != nil {
					m.cfg.Log.Warn("cold archive symlink rejected on expiry delete", "org", orgSlug, "err", err)
					kept = append(kept, p)
					continue
				}
				if err := os.Remove(lp); err == nil || errors.Is(err, os.ErrNotExist) {
					p.LocalPresent = false
					dirty = true
				}
			}
			if p.RemoteSynced && p.RemoteKey != "" {
				if err := validateRemoteKeyScope(p.RemoteKey, ca.S3.Prefix, true, orgSlug, p.Dataset, p.DayUTC, p.Part); err != nil {
					m.cfg.Log.Warn("cold archive remote_key scope mismatch on expiry delete", "org", orgSlug, "err", err)
					kept = append(kept, p)
					continue
				}
				if remote == nil {
					// Keep metadata entry so remote object deletion retries when S3 is reachable.
					kept = append(kept, p)
					continue
				}
				if err := remote.Remove(ctx, p.RemoteKey); err != nil {
					m.cfg.Log.Warn("cold archive remote expiry delete failed; will retry",
						"org", orgSlug, "key", p.RemoteKey, "err", err)
					kept = append(kept, p)
					continue
				}
			}
			m.plainCache.evictPart(orgSlug, p.Dataset, p.DayUTC, p.Part)
			dirty = true
			continue
		}
		kept = append(kept, p)
	}
	mf.Partitions = kept

	// 5. Enforce local cache byte quota per org (max_local_mb_per_org).
	if maxLocalBytes > 0 {
		var localTotal int64
		for _, p := range mf.Partitions {
			if p.LocalPresent {
				localTotal += p.SizeBytes
			}
		}
		if localTotal > maxLocalBytes {
			// Sort candidate indices oldest-first by DayUTC.
			idxs := make([]int, 0, len(mf.Partitions))
			for i, p := range mf.Partitions {
				if p.LocalPresent {
					idxs = append(idxs, i)
				}
			}
			sort.Slice(idxs, func(a, b int) bool {
				return mf.Partitions[idxs[a]].DayUTC < mf.Partitions[idxs[b]].DayUTC
			})
			// Pass 1: evict local copies that are already safely RemoteSynced.
			for _, i := range idxs {
				if localTotal <= maxLocalBytes {
					break
				}
				p := &mf.Partitions[i]
				if p.LocalPresent && p.RemoteSynced {
					lp := partitionLocalPath(m.cfg.DataDir, orgSlug, p.Dataset, p.DayUTC, p.Part)
					if rejectSymlinkComponents(archiveRoot, lp) == nil {
						if err := os.Remove(lp); err == nil || errors.Is(err, os.ErrNotExist) {
							p.LocalPresent = false
							localTotal -= p.SizeBytes
							dirty = true
						}
					}
				}
			}
			// Pass 2: ONLY in local-only mode + fifo_with_alert, evict oldest local partitions.
			// Never delete unsynced partitions in s3/s3_only mode during an S3 outage.
			if localTotal > maxLocalBytes && ca.Mode == core.ColdArchiveModeLocal && ca.OverflowPolicy == core.ColdArchiveOverflowFIFO {
				m.cfg.Log.Warn("cold archive local quota exceeded; applying FIFO eviction",
					"org", orgSlug, "local_bytes", localTotal, "max_bytes", maxLocalBytes)
				drop := map[int]bool{}
				for _, i := range idxs {
					if localTotal <= maxLocalBytes {
						break
					}
					p := &mf.Partitions[i]
					if p.LocalPresent && !p.RemoteSynced {
						lp := partitionLocalPath(m.cfg.DataDir, orgSlug, p.Dataset, p.DayUTC, p.Part)
						if rejectSymlinkComponents(archiveRoot, lp) == nil {
							if err := os.Remove(lp); err == nil || errors.Is(err, os.ErrNotExist) {
								m.plainCache.evictPart(orgSlug, p.Dataset, p.DayUTC, p.Part)
								localTotal -= p.SizeBytes
								drop[i] = true
								dirty = true
							}
						}
					}
				}
				if len(drop) > 0 {
					next := make([]core.ColdArchivePartition, 0, len(mf.Partitions)-len(drop))
					for i, p := range mf.Partitions {
						if !drop[i] {
							next = append(next, p)
						}
					}
					mf.Partitions = next
				}
			}
		}
	}

	if dirty {
		mf.UpdatedAt = now
		if err := saveManifest(m.cfg.DataDir, mf); err != nil {
			return err
		}
		if remote != nil {
			if err := remote.UploadFile(ctx, manifestRemoteKey(ca.S3.Prefix, orgSlug), manifestPath(m.cfg.DataDir, orgSlug), ""); err != nil {
				m.cfg.Log.Warn("cold archive remote manifest sync failed", "org", orgSlug, "err", err)
				if remoteErr == nil {
					remoteErr = err
				}
			}
		}
	}
	if cfg.RawIngest.CompactionEnabled {
		if _, cerr := m.compactOrgLocked(ctx, orgID, orgSlug, mf, cfg, false); cerr != nil && remoteErr == nil {
			remoteErr = cerr
		}
	}
	return remoteErr
}

func (m *Manager) archiveSingleDay(ctx context.Context, orgID, orgSlug, dataset string, dayStart int64, dayStr string, encrypted bool, rootKey []byte, now time.Time) (*core.ColdArchivePartition, error) {
	ext := ".parquet"
	if encrypted {
		ext = ".parquet.berth"
	}
	partName := "part-0001" + ext
	dstPath := partitionLocalPath(m.cfg.DataDir, orgSlug, dataset, dayStr, partName)
	if err := rejectSymlinkComponents(filepath.Join(m.cfg.DataDir, "archive"), dstPath); err != nil {
		return nil, err
	}

	var partKey []byte
	if encrypted {
		partKey = derivePartitionKey(rootKey, orgID, dataset, dayStr, partName)
		defer clear(partKey)
	}

	var (
		rowsCount int64
		sizeBytes int64
		sumHex    string
		minT      time.Time
		maxT      time.Time
		err       error
	)

	switch dataset {
	case DatasetOTelTraces:
		rowsCount, sizeBytes, sumHex, err = writeParquetFile[OTelTraceRow](dstPath, partKey, func(yield func(OTelTraceRow) error) error {
			return m.cfg.OTelStore.ExportTracesInRange(ctx, orgID, orgSlug, dayStart, dayStart+daySec, func(row OTelTraceRow) error {
				ts := time.Unix(0, row.StartedAtNS).UTC()
				if minT.IsZero() || ts.Before(minT) {
					minT = ts
				}
				if maxT.IsZero() || ts.After(maxT) {
					maxT = ts
				}
				return yield(row)
			})
		})
	case DatasetWAFEvents:
		rowsCount, sizeBytes, sumHex, err = writeParquetFile[WAFEventRow](dstPath, partKey, func(yield func(WAFEventRow) error) error {
			return m.cfg.Telemetry.TelemetryStore().ExportWAFEventsInRange(ctx, orgID, orgSlug, dayStart, dayStart+daySec, func(ev core.WAFEvent) error {
				if minT.IsZero() || ev.At.Before(minT) {
					minT = ev.At.UTC()
				}
				if maxT.IsZero() || ev.At.After(maxT) {
					maxT = ev.At.UTC()
				}
				matchesBytes, _ := json.Marshal(ev.Matches)
				return yield(WAFEventRow{
					OrgID:         orgID,
					ProjectID:     ev.ProjectID,
					ServiceID:     ev.ServiceID,
					EnvironmentID: ev.EnvironmentID,
					EventID:       ev.ID,
					AtNS:          ev.At.UTC().UnixNano(),
					RequestID:     ev.RequestID,
					Host:          ev.Host,
					Method:        ev.Method,
					ClientIP:      ev.ClientIP,
					Action:        ev.Action,
					Count:         int32(ev.Count),
					MatchesJSON:   string(matchesBytes),
				})
			})
		})
	default:
		return nil, ValidateDataset(dataset)
	}
	if err != nil {
		return nil, err
	}
	if rowsCount == 0 {
		return nil, nil
	}
	return &core.ColdArchivePartition{
		OrgID:        orgID,
		OrgSlug:      orgSlug,
		Dataset:      dataset,
		DayUTC:       dayStr,
		Part:         partName,
		Encrypted:    encrypted,
		RowCount:     rowsCount,
		SizeBytes:    sizeBytes,
		SHA256:       sumHex,
		MinTime:      minT,
		MaxTime:      maxT,
		LocalPresent: true,
		CreatedAt:    now,
	}, nil
}

// ListOrgPartitions lists cold archive partitions for one organization (optionally filtered by dataset).
func (m *Manager) ListOrgPartitions(ctx context.Context, orgID, orgSlug, dataset string) ([]core.ColdArchivePartition, error) {
	if err := telemetry.ValidateOrgSlug(orgSlug); err != nil {
		return nil, err
	}
	if dataset != "" {
		if err := ValidateDataset(dataset); err != nil {
			return nil, err
		}
	}
	mf, err := loadManifest(m.cfg.DataDir, orgID, orgSlug)
	if err != nil {
		return nil, err
	}
	out := make([]core.ColdArchivePartition, 0, len(mf.Partitions))
	for _, p := range mf.Partitions {
		if dataset != "" && p.Dataset != dataset {
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

// ExportPartition streams one partition (from local disk or on-demand from S3) to dst,
// verifying SHA-256 and decrypting .parquet.berth into plaintext Parquet when decrypt is true.
func (m *Manager) ExportPartition(ctx context.Context, orgID, orgSlug, dataset, dayUTC, partName string, decrypt bool, dst io.Writer) (string, error) {
	if err := telemetry.ValidateOrgSlug(orgSlug); err != nil {
		return "", err
	}
	if err := ValidateDataset(dataset); err != nil {
		return "", err
	}
	if _, err := ValidateDayUTC(dayUTC); err != nil {
		return "", err
	}
	if partName != "" {
		if err := ValidatePartName(partName); err != nil {
			return "", err
		}
	}
	mf, err := loadManifest(m.cfg.DataDir, orgID, orgSlug)
	if err != nil {
		return "", err
	}
	var target *core.ColdArchivePartition
	for i := range mf.Partitions {
		p := &mf.Partitions[i]
		if p.Dataset == dataset && p.DayUTC == dayUTC && (partName == "" || p.Part == partName) {
			target = p
			break
		}
	}
	if target == nil {
		return "", core.ErrNotFound
	}
	if err := validatePartitionMeta(*target, orgID, orgSlug); err != nil {
		return "", err
	}
	if target.SizeBytes > maxExportPartitionBytes {
		return "", fmt.Errorf("cold archive partition exceeds %d byte limit: %w", maxExportPartitionBytes, core.ErrInvalid)
	}

	var partKey []byte
	if target.Encrypted && decrypt {
		rootKey, err := m.ensureDataKey(ctx, false)
		if err != nil {
			return "", err
		}
		partKey = derivePartitionKey(rootKey, target.OrgID, target.Dataset, target.DayUTC, target.Part)
		clear(rootKey)
		defer clear(partKey)
	}

	src, err := m.openPartitionReader(ctx, orgID, orgSlug, *target)
	if err != nil {
		return "", err
	}
	defer src.Close()

	pm := newPurgeMatcher(mf.PendingPurges)
	if !pm.empty() {
		if !decrypt {
			return "", fmt.Errorf("cold archive has pending service purges; retry export after purge completes: %w", core.ErrConflict)
		}
		tmpDir, err := m.ensureTmpDir()
		if err != nil {
			return "", err
		}
		rawTmp, err := os.CreateTemp(tmpDir, "export-raw-*.parquet")
		if err != nil {
			return "", err
		}
		rawPath := rawTmp.Name()
		defer os.Remove(rawPath)
		_ = os.Chmod(rawPath, 0o600)
		copyErr := copyAndVerifyStream(src, target.SHA256, target.Encrypted, partKey, rawTmp)
		_ = rawTmp.Close()
		if copyErr != nil {
			return "", copyErr
		}
		srcOutPath := rawPath
		if parquetMayContainPurge(rawPath, dataset, pm) {
			filteredPath, err := allocatePrivateTempPath(tmpDir, "export-filt-*.parquet")
			if err != nil {
				return "", err
			}
			defer os.Remove(filteredPath)
			n, err := filterPlainParquetFile(dataset, rawPath, filteredPath, pm)
			if err != nil {
				return "", err
			}
			if n == 0 {
				return "", ErrPartitionFilteredEmpty
			}
			srcOutPath = filteredPath
		}
		f, err := os.Open(srcOutPath)
		if err != nil {
			return "", err
		}
		_, copyOutErr := io.Copy(dst, f)
		_ = f.Close()
		if copyOutErr != nil {
			return "", copyOutErr
		}
	} else {
		if err := copyAndVerifyStream(src, target.SHA256, target.Encrypted, partKey, dst); err != nil {
			return "", err
		}
	}
	partStem := strings.TrimSuffix(strings.TrimSuffix(target.Part, ".berth"), ".parquet")
	outName := fmt.Sprintf("%s-%s-%s", orgSlug, dataset, dayUTC)
	if partStem != "" && partStem != "part-0001" {
		outName += "-" + partStem
	}
	if target.Encrypted && !decrypt {
		outName += ".parquet.berth"
	} else {
		outName += ".parquet"
	}
	return outName, nil
}

// ExportPartitionToFile verifies and (optionally) decrypts one partition into a private
// 0600 temporary file under <DataDir>/archive/.tmp so HTTP callers can stream the file
// directly without buffering the entire Parquet payload in memory.
func (m *Manager) ExportPartitionToFile(ctx context.Context, orgID, orgSlug, dataset, dayUTC, partName string, decrypt bool) (filename, tmpPath string, size int64, cleanup func(), err error) {
	dir, err := m.ensureTmpDir()
	if err != nil {
		return "", "", 0, nil, err
	}
	tmp, err := os.CreateTemp(dir, "export-*.parquet")
	if err != nil {
		return "", "", 0, nil, err
	}
	tmpPath = tmp.Name()
	cleanup = func() { _ = os.Remove(tmpPath) }
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return "", "", 0, nil, err
	}
	filename, err = m.ExportPartition(ctx, orgID, orgSlug, dataset, dayUTC, partName, decrypt, tmp)
	if err != nil {
		_ = tmp.Close()
		cleanup()
		return "", "", 0, nil, err
	}
	st, err := tmp.Stat()
	if err != nil {
		_ = tmp.Close()
		cleanup()
		return "", "", 0, nil, err
	}
	size = st.Size()
	if err := tmp.Close(); err != nil {
		cleanup()
		return "", "", 0, nil, err
	}
	return filename, tmpPath, size, cleanup, nil
}

func (m *Manager) ensureTmpDir() (string, error) {
	archiveRoot := filepath.Join(m.cfg.DataDir, "archive")
	tmpDir := filepath.Join(archiveRoot, ".tmp")
	if err := rejectSymlinkComponents(archiveRoot, tmpDir); err != nil {
		return "", err
	}
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		return "", err
	}
	return tmpDir, nil
}

func (m *Manager) cleanupStaleTmp(now time.Time) {
	cutoff := now.Add(-time.Hour)
	for _, sub := range []string{".tmp", ".ducktmp"} {
		dir := filepath.Join(m.cfg.DataDir, "archive", sub)
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			info, err := e.Info()
			if err != nil {
				continue
			}
			if info.ModTime().Before(cutoff) {
				_ = os.RemoveAll(filepath.Join(dir, e.Name()))
			}
		}
	}
	cacheDir := filepath.Join(m.cfg.DataDir, "archive", ".cache")
	if entries, err := os.ReadDir(cacheDir); err == nil {
		for _, e := range entries {
			full := filepath.Join(cacheDir, e.Name())
			if e.IsDir() {
				orgSlug := e.Name()
				if subEntries, serr := os.ReadDir(full); serr == nil {
					for _, fe := range subEntries {
						if m.plainCache.isTracked(orgSlug + "/" + fe.Name()) {
							continue
						}
						info, ierr := fe.Info()
						if ierr != nil {
							continue
						}
						if info.ModTime().Before(cutoff) {
							_ = os.RemoveAll(filepath.Join(full, fe.Name()))
						}
					}
				}
				if !m.plainCache.hasOrgActivity(orgSlug) {
					_ = os.Remove(full)
				}
				continue
			}
			if m.plainCache.isTracked(e.Name()) {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			if info.ModTime().Before(cutoff) {
				_ = os.RemoveAll(full)
			}
		}
	}
}

func (m *Manager) openPartitionReader(ctx context.Context, orgID, orgSlug string, p core.ColdArchivePartition) (io.ReadCloser, error) {
	return m.openPartitionReaderWithRemote(ctx, orgID, orgSlug, p, nil, nil)
}

func (m *Manager) openPartitionReaderWithRemote(
	ctx context.Context,
	orgID, orgSlug string,
	p core.ColdArchivePartition,
	cfg *core.TelemetryPlatform,
	getRemote func() (Remote, error),
) (io.ReadCloser, error) {
	if err := validatePartitionMeta(p, orgID, orgSlug); err != nil {
		return nil, err
	}
	localPath := partitionLocalPath(m.cfg.DataDir, orgSlug, p.Dataset, p.DayUTC, p.Part)
	if err := rejectSymlinkComponents(filepath.Join(m.cfg.DataDir, "archive"), localPath); err != nil {
		return nil, err
	}
	if p.LocalPresent {
		if f, err := os.Open(localPath); err == nil {
			return f, nil
		}
	}
	if p.RemoteSynced && p.RemoteKey != "" {
		var resolvedCfg core.TelemetryPlatform
		if cfg != nil {
			resolvedCfg = *cfg
		} else if m.cfg.Telemetry != nil {
			c, err := m.cfg.Telemetry.Settings(ctx)
			if err != nil {
				return nil, err
			}
			resolvedCfg = c
		} else {
			return nil, core.ErrNotFound
		}
		wantKey := partitionRemoteKey(resolvedCfg.ColdArchive.S3.Prefix, orgSlug, p.Dataset, p.DayUTC, p.Part)
		if p.RemoteKey != wantKey {
			return nil, fmt.Errorf("cold archive partition remote_key mismatch: %w", core.ErrConflict)
		}
		var (
			remote Remote
			err    error
		)
		if getRemote != nil {
			remote, err = getRemote()
		} else {
			remote, err = m.openRemote(ctx, resolvedCfg)
		}
		if err != nil {
			return nil, err
		}
		if remote == nil {
			return nil, errors.New("cold archive remote S3 not configured")
		}
		return remote.Download(ctx, p.RemoteKey)
	}
	return nil, core.ErrNotFound
}

// lookupSession caches settings, root encryption key, and remote S3 handle across all parts
// scanned during a single-day lookup so multi-part days never reload manifest.json or open a
// new S3 client on every part.
type lookupSession struct {
	m            *Manager
	orgID        string
	orgSlug      string
	cfgLoaded    bool
	cfg          core.TelemetryPlatform
	remoteTried  bool
	remote       Remote
	remoteErr    error
	rootKey      []byte
	rootKeyReady bool
}

func (m *Manager) newLookupSession(orgID, orgSlug string) *lookupSession {
	return &lookupSession{m: m, orgID: orgID, orgSlug: orgSlug}
}

func (s *lookupSession) close() {
	if len(s.rootKey) > 0 {
		clear(s.rootKey)
		s.rootKey = nil
	}
}

func (s *lookupSession) ensureCfg(ctx context.Context) (*core.TelemetryPlatform, error) {
	if !s.cfgLoaded {
		if s.m.cfg.Telemetry != nil {
			c, err := s.m.cfg.Telemetry.Settings(ctx)
			if err != nil {
				return nil, err
			}
			s.cfg = c
		} else {
			s.cfg = core.DefaultTelemetryPlatform()
		}
		s.cfgLoaded = true
	}
	return &s.cfg, nil
}

func (s *lookupSession) ensureRemote(ctx context.Context) (Remote, error) {
	if !s.remoteTried {
		s.remoteTried = true
		cfg, err := s.ensureCfg(ctx)
		if err != nil {
			s.remoteErr = err
			return nil, err
		}
		s.remote, s.remoteErr = s.m.openRemote(ctx, *cfg)
	}
	return s.remote, s.remoteErr
}

func (s *lookupSession) ensureRootKey(ctx context.Context) ([]byte, error) {
	if !s.rootKeyReady {
		rk, err := s.m.ensureDataKey(ctx, false)
		if err != nil {
			return nil, err
		}
		s.rootKey = rk
		s.rootKeyReady = true
	}
	return s.rootKey, nil
}

// openPartPlain opens a readable plaintext Parquet file descriptor for a single manifest entry,
// using the bounded decrypted partition cache when possible (opening the fd while the cache entry
// is pinned so concurrent eviction cannot invalidate it) and reusing s's settings, key, and remote
// handle across parts.
func (s *lookupSession) openPartPlain(ctx context.Context, target core.ColdArchivePartition) (*os.File, func(), error) {
	if err := validatePartitionMeta(target, s.orgID, s.orgSlug); err != nil {
		return nil, nil, err
	}
	if target.SizeBytes > maxExportPartitionBytes {
		return nil, nil, fmt.Errorf("cold archive partition exceeds %d byte limit: %w", maxExportPartitionBytes, core.ErrInvalid)
	}
	archiveRoot := filepath.Join(s.m.cfg.DataDir, "archive")
	// Fast path: local plaintext partition already on disk can be read directly.
	if !target.Encrypted && target.LocalPresent {
		lp := partitionLocalPath(s.m.cfg.DataDir, s.orgSlug, target.Dataset, target.DayUTC, target.Part)
		if err := rejectSymlinkComponents(archiveRoot, lp); err != nil {
			return nil, nil, err
		}
		if st, err := os.Lstat(lp); err == nil && st.Mode().IsRegular() && st.Size() <= maxExportPartitionBytes && (target.SizeBytes <= 0 || st.Size() == target.SizeBytes) {
			if f, oerr := os.Open(lp); oerr == nil {
				return f, func() { _ = f.Close() }, nil
			}
		}
	}

	fillPlain := func(dstPath string) error {
		var partKey []byte
		if target.Encrypted {
			rk, err := s.ensureRootKey(ctx)
			if err != nil {
				return err
			}
			partKey = derivePartitionKey(rk, target.OrgID, target.Dataset, target.DayUTC, target.Part)
			defer clear(partKey)
		}
		var cfgPtr *core.TelemetryPlatform
		var getRemote func() (Remote, error)
		if target.RemoteSynced && target.RemoteKey != "" && !target.LocalPresent {
			var err error
			cfgPtr, err = s.ensureCfg(ctx)
			if err != nil {
				return err
			}
			getRemote = func() (Remote, error) { return s.ensureRemote(ctx) }
		} else if target.RemoteSynced && target.RemoteKey != "" {
			getRemote = func() (Remote, error) { return s.ensureRemote(ctx) }
			if s.m.cfg.Telemetry != nil {
				if c, err := s.ensureCfg(ctx); err == nil {
					cfgPtr = c
				}
			}
		}
		src, err := s.m.openPartitionReaderWithRemote(ctx, s.orgID, s.orgSlug, target, cfgPtr, getRemote)
		if err != nil {
			return err
		}
		defer src.Close()
		out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		copyErr := copyAndVerifyStream(src, target.SHA256, target.Encrypted, partKey, out)
		cerr := out.Close()
		if copyErr != nil {
			_ = os.Remove(dstPath)
			return copyErr
		}
		if cerr != nil {
			_ = os.Remove(dstPath)
			return cerr
		}
		return nil
	}

	// Reuse bounded decrypted partition cache so repeated lookups/queries skip re-decrypt & S3 GET.
	// Open the file descriptor while the cache entry is pinned; once opened, POSIX keeps the fd
	// readable even if a concurrent eviction unlinks the cached path.
	if target.SHA256 != "" && target.SizeBytes <= s.m.plainCache.maxBytes {
		if cacheDir, err := s.m.ensureCacheDir(); err == nil && cacheDir != "" {
			key := plainCacheKey{
				orgID:   target.OrgID,
				orgSlug: s.orgSlug,
				dataset: target.Dataset,
				dayUTC:  target.DayUTC,
				part:    target.Part,
				sha256:  target.SHA256,
			}
			var opened *os.File
			used, err := s.m.plainCache.useOrFill(ctx, cacheDir, key, fillPlain, func(cachedPath string) error {
				f, oerr := os.Open(cachedPath)
				if oerr != nil {
					return oerr
				}
				opened = f
				return nil
			})
			if err != nil {
				if opened != nil {
					_ = opened.Close()
				}
				return nil, nil, err
			}
			if used && opened != nil {
				return opened, func() { _ = opened.Close() }, nil
			}
		}
	}

	dir, err := s.m.ensureTmpDir()
	if err != nil {
		return nil, nil, err
	}
	tmpPath, err := allocatePrivateTempPath(dir, "lookup-*.parquet")
	if err != nil {
		return nil, nil, err
	}
	if err := fillPlain(tmpPath); err != nil {
		_ = os.Remove(tmpPath)
		return nil, nil, err
	}
	f, err := os.Open(tmpPath)
	if err != nil {
		_ = os.Remove(tmpPath)
		return nil, nil, err
	}
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmpPath)
	}
	return f, cleanup, nil
}

func (m *Manager) dayPartEntries(orgID, orgSlug, dataset, dayUTC string) ([]core.ColdArchivePartition, purgeMatcher, error) {
	if err := telemetry.ValidateOrgSlug(orgSlug); err != nil {
		return nil, purgeMatcher{}, err
	}
	if err := ValidateDataset(dataset); err != nil {
		return nil, purgeMatcher{}, err
	}
	if _, err := ValidateDayUTC(dayUTC); err != nil {
		return nil, purgeMatcher{}, err
	}
	mf, err := loadManifest(m.cfg.DataDir, orgID, orgSlug)
	if err != nil {
		return nil, purgeMatcher{}, err
	}
	var parts []core.ColdArchivePartition
	for _, p := range mf.Partitions {
		if p.Dataset == dataset && p.DayUTC == dayUTC {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return nil, purgeMatcher{}, core.ErrNotFound
	}
	return parts, newPurgeMatcher(mf.PendingPurges), nil
}

// LookupTrace scans all archived otel-traces Parquet parts for one UTC day for matching
// trace_id (case-insensitive) or request_id (at most 100 rows returned).
func (m *Manager) LookupTrace(ctx context.Context, orgID, orgSlug, dayUTC, traceID, requestID string) ([]OTelTraceRow, error) {
	traceID = strings.ToLower(strings.TrimSpace(traceID))
	requestID = strings.TrimSpace(requestID)
	if traceID == "" && requestID == "" {
		return nil, fmt.Errorf("trace_id or request_id is required: %w", core.ErrInvalid)
	}
	parts, pm, err := m.dayPartEntries(orgID, orgSlug, DatasetOTelTraces, dayUTC)
	if err != nil {
		return nil, err
	}
	sess := m.newLookupSession(orgID, orgSlug)
	defer sess.close()

	out := []OTelTraceRow{}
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
		scanErr := readParquetRowsFromFile[OTelTraceRow](f, func(row OTelTraceRow) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if orgID != "" && row.OrgID != orgID {
				return nil
			}
			scrubbed, _, drop := pm.scrubTrace(row)
			if drop {
				return nil
			}
			if (traceID != "" && strings.ToLower(scrubbed.TraceID) == traceID) || (requestID != "" && scrubbed.RequestID == requestID) {
				rb := estimatedRowBytes(scrubbed)
				if len(out) > 0 && respBytes+rb > maxLookupResponseBytes {
					return io.EOF
				}
				out = append(out, scrubbed)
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

// LookupWAFRequest scans all archived waf-events Parquet parts for one UTC day for matching
// request_id (at most 100 rows returned).
func (m *Manager) LookupWAFRequest(ctx context.Context, orgID, orgSlug, dayUTC, requestID string) ([]WAFEventRow, error) {
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return nil, fmt.Errorf("request_id is required: %w", core.ErrInvalid)
	}
	parts, pm, err := m.dayPartEntries(orgID, orgSlug, DatasetWAFEvents, dayUTC)
	if err != nil {
		return nil, err
	}
	sess := m.newLookupSession(orgID, orgSlug)
	defer sess.close()

	out := []WAFEventRow{}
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
		scanErr := readParquetRowsFromFile[WAFEventRow](f, func(row WAFEventRow) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if orgID != "" && row.OrgID != orgID {
				return nil
			}
			if pm.matchWAF(row) {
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

// mergeRemoteManifest adds what the bucket's index lists to the local one. Either can be the older:
// the local one after a restore, the bucket's while it could not be written.
func (m *Manager) mergeRemoteManifest(orgSlug string, mf, remoteMF *OrgManifest) {
	mergePendingPurges(&mf.PendingPurges, remoteMF.PendingPurges)
	mergePendingDeletes(&mf.PendingDeletes, remoteMF.PendingDeletes)
	pendingDelParts := map[string]bool{}
	for _, pd := range mf.PendingDeletes {
		pendingDelParts[pd.Dataset+"|"+pd.DayUTC+"|"+pd.Part] = true
	}

	// Filter out pending-delete entries from both local and remote manifests, and compare
	// part sequence numbers numerically so neither a stale remote manifest nor a stale local
	// manifest can resurrect a superseded part (e.g. part-0001 vs part-0002 or part-9999 vs part-10000).
	localByKey := map[string]core.ColdArchivePartition{}
	localMaxSeq := map[string]int{}
	for _, p := range mf.Partitions {
		k := p.Dataset + "|" + p.DayUTC + "|" + p.Part
		if pendingDelParts[k] {
			if p.LocalPresent {
				mergePendingDeletes(&mf.PendingDeletes, []PendingDelete{{
					Dataset:      p.Dataset,
					DayUTC:       p.DayUTC,
					Part:         p.Part,
					LocalPresent: true,
				}})
			}
			continue
		}
		localByKey[k] = p
		dk := p.Dataset + "|" + p.DayUTC
		if seq := parsePartSeq(p.Part); seq > localMaxSeq[dk] {
			localMaxSeq[dk] = seq
		}
	}
	remoteByKey := map[string]core.ColdArchivePartition{}
	remoteMaxSeq := map[string]int{}
	for _, rp := range remoteMF.Partitions {
		k := rp.Dataset + "|" + rp.DayUTC + "|" + rp.Part
		if pendingDelParts[k] {
			continue
		}
		remoteByKey[k] = rp
		dk := rp.Dataset + "|" + rp.DayUTC
		if seq := parsePartSeq(rp.Part); seq > remoteMaxSeq[dk] {
			remoteMaxSeq[dk] = seq
		}
	}

	byKey := make(map[string]core.ColdArchivePartition, len(localByKey)+len(remoteByKey))
	for k, lp := range localByKey {
		dk := lp.Dataset + "|" + lp.DayUTC
		if _, onRemote := remoteByKey[k]; !onRemote && remoteMaxSeq[dk] > 0 && localMaxSeq[dk] < remoteMaxSeq[dk] && parsePartSeq(lp.Part) < remoteMaxSeq[dk] {
			// Remote has a strictly newer rewritten part for this day; retire stale local part.
			m.plainCache.evictPart(orgSlug, lp.Dataset, lp.DayUTC, lp.Part)
			if lp.LocalPresent {
				mergePendingDeletes(&mf.PendingDeletes, []PendingDelete{{
					Dataset:      lp.Dataset,
					DayUTC:       lp.DayUTC,
					Part:         lp.Part,
					LocalPresent: true,
				}})
			}
			continue
		}
		byKey[k] = lp
	}
	for k, rp := range remoteByKey {
		dk := rp.Dataset + "|" + rp.DayUTC
		cur, existsLocally := byKey[k]
		if !existsLocally && localMaxSeq[dk] > 0 && remoteMaxSeq[dk] < localMaxSeq[dk] && parsePartSeq(rp.Part) < localMaxSeq[dk] {
			// Local has a strictly newer rewritten part while remote manifest is stale; skip.
			continue
		}
		if existsLocally {
			rp.LocalPresent = cur.LocalPresent
		} else {
			rp.LocalPresent = false
		}
		byKey[k] = rp
	}
	mf.Partitions = mf.Partitions[:0]
	for _, p := range byKey {
		mf.Partitions = append(mf.Partitions, p)
	}
	for ds, wm := range remoteMF.Watermarks {
		if ValidateDataset(ds) == nil && wm > mf.Watermarks[ds] {
			mf.Watermarks[ds] = wm
		}
	}
}

// SyncDownOrg pulls missing RemoteSynced partitions from S3/R2 down into <DataDir>/archive/orgs/<slug>/.
func (m *Manager) SyncDownOrg(ctx context.Context, orgID, orgSlug string, cfg core.TelemetryPlatform) (int, error) {
	if err := telemetry.ValidateOrgSlug(orgSlug); err != nil {
		return 0, err
	}
	if orgID == "" {
		return 0, fmt.Errorf("org_id is required for cold archive sync-down: %w", core.ErrInvalid)
	}
	unlock := m.lockOrg(orgSlug)
	defer unlock()

	remote, err := m.openRemote(ctx, cfg)
	if err != nil || remote == nil {
		if err != nil {
			return 0, err
		}
		return 0, errors.New("cold archive S3 remote is not enabled")
	}

	// Refresh local manifest from remote if available.
	mf, err := loadManifest(m.cfg.DataDir, orgID, orgSlug)
	if err != nil {
		return 0, err
	}
	if remoteMF, err := m.fetchRemoteManifest(ctx, remote, cfg.ColdArchive.S3.Prefix, orgID, orgSlug); err == nil {
		m.mergeRemoteManifest(orgSlug, mf, remoteMF)
		mf.RemoteManifestPending = false
	} else if errors.Is(err, core.ErrNotFound) {
		mf.RemoteManifestPending = false
	} else {
		return 0, fmt.Errorf("download remote cold archive manifest: %w", err)
	}

	archiveRoot := filepath.Join(m.cfg.DataDir, "archive")
	downloaded := 0
	persistProgress := func() {
		if downloaded > 0 {
			mf.UpdatedAt = m.cfg.Now().UTC()
			_ = saveManifest(m.cfg.DataDir, mf)
		}
	}
	for i := range mf.Partitions {
		p := &mf.Partitions[i]
		if err := validatePartitionMeta(*p, orgID, orgSlug); err != nil {
			persistProgress()
			return downloaded, err
		}
		localPath := partitionLocalPath(m.cfg.DataDir, orgSlug, p.Dataset, p.DayUTC, p.Part)
		if err := rejectSymlinkComponents(archiveRoot, localPath); err != nil {
			persistProgress()
			return downloaded, err
		}
		if st, err := os.Lstat(localPath); err == nil && st.Mode().IsRegular() {
			if sum, herr := sha256RegularFile(localPath); herr == nil && sum == p.SHA256 {
				p.LocalPresent = true
				continue
			}
		}
		if !p.RemoteSynced || p.RemoteKey == "" {
			continue
		}
		wantKey := partitionRemoteKey(cfg.ColdArchive.S3.Prefix, orgSlug, p.Dataset, p.DayUTC, p.Part)
		if p.RemoteKey != wantKey {
			persistProgress()
			return downloaded, fmt.Errorf("cold archive partition remote_key mismatch: %w", core.ErrConflict)
		}
		rc, err := remote.Download(ctx, p.RemoteKey)
		if err != nil {
			persistProgress()
			return downloaded, err
		}
		if err := os.MkdirAll(filepath.Dir(localPath), 0o700); err != nil {
			_ = rc.Close()
			persistProgress()
			return downloaded, err
		}
		if err := rejectSymlinkComponents(archiveRoot, localPath); err != nil {
			_ = rc.Close()
			persistProgress()
			return downloaded, err
		}
		tmp, err := os.CreateTemp(filepath.Dir(localPath), ".sync-*.tmp")
		if err != nil {
			_ = rc.Close()
			persistProgress()
			return downloaded, err
		}
		tmpPath := tmp.Name()
		err = copyAndVerifyStream(rc, p.SHA256, false, nil, tmp)
		_ = rc.Close()
		if err == nil {
			err = tmp.Sync()
		}
		cerr := tmp.Close()
		if err != nil || cerr != nil {
			_ = os.Remove(tmpPath)
			persistProgress()
			if err != nil {
				return downloaded, err
			}
			return downloaded, cerr
		}
		if err := os.Chmod(tmpPath, 0o600); err != nil {
			_ = os.Remove(tmpPath)
			persistProgress()
			return downloaded, err
		}
		if err := os.Rename(tmpPath, localPath); err != nil {
			_ = os.Remove(tmpPath)
			persistProgress()
			return downloaded, err
		}
		_ = syncDir(filepath.Dir(localPath))
		p.LocalPresent = true
		downloaded++
	}
	mf.UpdatedAt = m.cfg.Now().UTC()
	if err := saveManifest(m.cfg.DataDir, mf); err != nil {
		return downloaded, err
	}
	if len(mf.PendingPurges) > 0 || len(mf.PendingDeletes) > 0 {
		if err := m.processPendingPurgesLocked(ctx, orgID, orgSlug, mf, cfg, m.cfg.Now().UTC()); err != nil {
			return downloaded, err
		}
	}
	return downloaded, nil
}

func sha256RegularFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// OrgStatus summarizes one organization's cold archive inventory for CLI status output.
type OrgStatus struct {
	OrgID       string           `json:"org_id"`
	OrgSlug     string           `json:"org_slug"`
	Partitions  int              `json:"partitions"`
	LocalBytes  int64            `json:"local_bytes"`
	RemoteBytes int64            `json:"remote_bytes"`
	Watermarks  map[string]int64 `json:"watermarks"`
}

// Status scans <DataDir>/archive/orgs/ and reports per-org archive counts and bytes.
func Status(dataDir string) ([]OrgStatus, error) {
	orgsDir := filepath.Join(dataDir, "archive", "orgs")
	entries, err := os.ReadDir(orgsDir)
	if errors.Is(err, os.ErrNotExist) {
		return []OrgStatus{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]OrgStatus, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() || telemetry.ValidateOrgSlug(e.Name()) != nil {
			continue
		}
		mf, err := loadManifest(dataDir, "", e.Name())
		if err != nil {
			return nil, err
		}
		st := OrgStatus{
			OrgID:      mf.OrgID,
			OrgSlug:    mf.OrgSlug,
			Partitions: len(mf.Partitions),
			Watermarks: mf.Watermarks,
		}
		for _, p := range mf.Partitions {
			if p.LocalPresent {
				st.LocalBytes += p.SizeBytes
			}
			if p.RemoteSynced {
				st.RemoteBytes += p.SizeBytes
			}
		}
		out = append(out, st)
	}
	return out, nil
}
