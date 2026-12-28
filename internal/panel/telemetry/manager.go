package telemetry

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	settingsKey           = "telemetry"
	coldS3CredsKey        = "telemetry.cold_s3_creds"
	coldS3SecretPurpose   = "telemetry-cold-archive"
	coldS3SecretID        = "s3-credentials"
	migrationMarkerKey    = "telemetry.migrated_v1"
	defaultSweepInterval  = 15 * time.Minute
)

// SystemSecretBox seals and opens platform-level secrets (satisfied by *secrets.Box).
type SystemSecretBox interface {
	SealSystemSecret(purpose, id string, value []byte) (cipherText, nonce []byte, err error)
	OpenSystemSecret(purpose, id string, cipherText, nonce []byte) ([]byte, error)
}

// ColdS3Credentials holds decrypted operator S3/R2 credentials for cold archive uploads.
// Never returned in HTTP responses or logs.
type ColdS3Credentials struct {
	AccessKey    string `json:"access_key"`
	SecretKey    string `json:"secret_key"`
	SessionToken string `json:"session_token,omitempty"`
}

// PlatformSettingsInput is accepted by PUT /api/v1/platform/telemetry.
// Omitting or leaving S3AccessKey/S3SecretKey empty retains saved credentials unless
// ClearS3Credentials is true.
type PlatformSettingsInput struct {
	core.TelemetryPlatform
	S3AccessKey        string `json:"s3_access_key,omitempty"`
	S3SecretKey        string `json:"s3_secret_key,omitempty"`
	S3SessionToken     string `json:"s3_session_token,omitempty"`
	ClearS3Credentials bool   `json:"clear_s3_credentials,omitempty"`
}

// PlatformView is returned by GET /api/v1/platform/telemetry.
type PlatformView struct {
	Settings        core.TelemetryPlatform   `json:"settings"`
	SystemHotBytes  int64                    `json:"system_hot_bytes"`
	SystemWarmBytes int64                    `json:"system_warm_bytes"`
	SystemWarmYears []int                    `json:"system_warm_years"`
	OrgStorage      []core.TelemetryOrgUsage `json:"org_storage"`
	MigratedFromDB  bool                     `json:"migrated_from_db"`
}

// OTelUsageSource optionally contributes per-org OTel warm shard disk bytes.
type OTelUsageSource interface {
	OrgWarmBytes(orgSlug string) int64
}

// OTelPurger is optionally satisfied by OTelUsage (*otelstore.Store) so deleting a service or
// project also clears its hot and warm OTel traces, RED rollups, and error tracking data.
type OTelPurger interface {
	DeleteServiceData(ctx context.Context, orgID, orgSlug, serviceID string) error
	DeleteProjectData(ctx context.Context, orgID, orgSlug, projectID string, serviceIDs []string) error
}

// OTelWarmRoller is optionally satisfied by OTelUsage (*otelstore.Store) to flush completed
// OTel daily warm rollups right before a disaster-recovery backup.
type OTelWarmRoller interface {
	RollupWarm(ctx context.Context, orgID, orgSlug string, now time.Time) error
}

// OTelWarmEvictor is optionally satisfied by OTelUsage (*otelstore.Store) so WarmMaxMBPerOrg
// enforces the combined telemetry + OTel warm quota per organization.
type OTelWarmEvictor interface {
	ExpireWarmOverBytes(ctx context.Context, orgID, orgSlug string, maxBytes int64, now time.Time) ([]int, error)
}

// ColdArchiveHook is optionally attached by Phase 4's coldarchive.Manager to enforce
// Archive-Before-Prune watermarks, report cold usage, and purge deleted services/projects.
type ColdArchiveHook interface {
	ColdWatermarkSec(orgSlug, dataset string) int64
	RunOrgArchive(ctx context.Context, orgID, orgSlug string, cfg core.TelemetryPlatform, now time.Time) error
	OrgColdUsage(orgSlug string) (localBytes, remoteBytes int64, partitions int)
	DeleteOrgCold(ctx context.Context, orgSlug string) error
	PurgeServiceCold(ctx context.Context, orgID, orgSlug, serviceID string) error
	PurgeProjectCold(ctx context.Context, orgID, orgSlug, projectID string, serviceIDs []string) error
	FlushOrgPendingPurges(ctx context.Context, orgID, orgSlug string) error
}

// ManagerConfig configures the control-plane telemetry Manager.
type ManagerConfig struct {
	MainStore     store.Store
	Store         *Store
	Box           SystemSecretBox
	OTelUsage     OTelUsageSource
	Cold          ColdArchiveHook
	SweepInterval time.Duration
	Now           func() time.Time
	Log           *slog.Logger
}

// Manager orchestrates platform telemetry retention settings, periodic hot->warm rollups,
// yearly sealing, 3-year expiry, startup backfill from legacy main-store tables, and org cleanup.
type Manager struct {
	cfg      ManagerConfig
	migrated atomic.Bool

	mu                sync.RWMutex
	cold              ColdArchiveHook
	onSettingsChanged func(context.Context, core.TelemetryPlatform)
	runCtx            context.Context
	purgeFlushing     map[string]bool
}

// NewManager constructs a telemetry Manager.
func NewManager(cfg ManagerConfig) *Manager {
	if cfg.SweepInterval <= 0 {
		cfg.SweepInterval = defaultSweepInterval
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	return &Manager{cfg: cfg, cold: cfg.Cold}
}

// SetColdArchive attaches the Phase 4 cold-archive hook after construction.
func (m *Manager) SetColdArchive(h ColdArchiveHook) {
	m.mu.Lock()
	m.cold = h
	m.mu.Unlock()
}

// SetOnSettingsChanged installs a callback invoked after platform telemetry settings update.
func (m *Manager) SetOnSettingsChanged(fn func(context.Context, core.TelemetryPlatform)) {
	m.mu.Lock()
	m.onSettingsChanged = fn
	m.mu.Unlock()
}

func (m *Manager) coldHook() ColdArchiveHook {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cold
}

// TelemetryStore exposes the underlying sharded SQLite store.
func (m *Manager) TelemetryStore() *Store { return m.cfg.Store }

// IsMigrated reports whether legacy telemetry rows from berth.db/PG have been backfilled.
func (m *Manager) IsMigrated() bool { return m.migrated.Load() }

type sealedCredsRecord struct {
	CipherB64 string `json:"cipher"`
	NonceB64  string `json:"nonce"`
	Last4     string `json:"last4"`
}

// Settings returns the normalized platform-wide telemetry configuration with masked S3 metadata.
func (m *Manager) Settings(ctx context.Context) (core.TelemetryPlatform, error) {
	v := core.DefaultTelemetryPlatform()
	if m.cfg.MainStore == nil {
		return v, nil
	}
	b, err := m.cfg.MainStore.System().SystemSetting(ctx, settingsKey)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return v, err
	}
	if err == nil && len(b) > 0 {
		if err := json.Unmarshal(b, &v); err != nil {
			return v, err
		}
	}
	v, err = core.NormalizeTelemetryPlatform(v)
	if err != nil {
		return v, err
	}
	// Populate non-secret credential presence + last4 from sealed credential record.
	v.ColdArchive.S3.CredentialsConfigured = false
	v.ColdArchive.S3.AccessKeyLast4 = ""
	if cb, cerr := m.cfg.MainStore.System().SystemSetting(ctx, coldS3CredsKey); cerr == nil && len(cb) > 0 {
		var rec sealedCredsRecord
		if json.Unmarshal(cb, &rec) == nil && rec.CipherB64 != "" {
			v.ColdArchive.S3.CredentialsConfigured = true
			v.ColdArchive.S3.AccessKeyLast4 = rec.Last4
		}
	}
	return v, nil
}

// PutSettings validates and saves platform telemetry settings and seals any provided S3 credentials.
func (m *Manager) PutSettings(ctx context.Context, in PlatformSettingsInput) (core.TelemetryPlatform, error) {
	if m.cfg.MainStore == nil {
		return core.TelemetryPlatform{}, errors.New("telemetry: main store unavailable")
	}
	norm, err := core.NormalizeTelemetryPlatform(in.TelemetryPlatform)
	if err != nil {
		return norm, err
	}

	prevCfg, err := m.Settings(ctx)
	if err != nil {
		return norm, err
	}
	hasCreds := prevCfg.ColdArchive.S3.CredentialsConfigured

	ak := strings.TrimSpace(in.S3AccessKey)
	sk := strings.TrimSpace(in.S3SecretKey)
	st := strings.TrimSpace(in.S3SessionToken)

	// Validate all credential & endpoint invariants BEFORE performing any DB write or delete.
	if !in.ClearS3Credentials && (ak != "" || sk != "") && (ak == "" || sk == "") {
		return norm, fmt.Errorf("both s3_access_key and s3_secret_key are required: %w", core.ErrInvalid)
	}
	// Prevent credential exfiltration by changing the S3 endpoint or bucket (including via a
	// two-PUT clear-then-repoint sequence) while reusing sealed keys.
	prevEP := strings.TrimRight(prevCfg.ColdArchive.S3.Endpoint, "/")
	nextEP := strings.TrimRight(norm.ColdArchive.S3.Endpoint, "/")
	prevBucket := strings.TrimSpace(prevCfg.ColdArchive.S3.Bucket)
	nextBucket := strings.TrimSpace(norm.ColdArchive.S3.Bucket)
	if hasCreds && !in.ClearS3Credentials && ak == "" && sk == "" {
		if nextEP != "" && !strings.EqualFold(prevEP, nextEP) {
			return norm, fmt.Errorf("re-enter S3 credentials when changing cold_archive.s3.endpoint: %w", core.ErrInvalid)
		}
		if nextBucket != "" && !strings.EqualFold(prevBucket, nextBucket) {
			return norm, fmt.Errorf("re-enter S3 credentials when changing cold_archive.s3.bucket: %w", core.ErrInvalid)
		}
	}
	nextHasCreds := hasCreds
	if in.ClearS3Credentials {
		nextHasCreds = false
	} else if ak != "" && sk != "" {
		nextHasCreds = true
	}
	if (norm.ColdArchive.Mode == core.ColdArchiveModeS3 || norm.ColdArchive.Mode == core.ColdArchiveModeS3Only) && !nextHasCreds {
		return norm, fmt.Errorf("cold_archive S3 credentials are required for %s mode: %w", norm.ColdArchive.Mode, core.ErrInvalid)
	}

	var sealedRec []byte
	if !in.ClearS3Credentials && ak != "" && sk != "" {
		if m.cfg.Box == nil {
			return norm, errors.New("telemetry: secrets box unavailable")
		}
		raw, err := json.Marshal(ColdS3Credentials{AccessKey: ak, SecretKey: sk, SessionToken: st})
		if err != nil {
			return norm, err
		}
		ct, nonce, err := m.cfg.Box.SealSystemSecret(coldS3SecretPurpose, coldS3SecretID, raw)
		clear(raw)
		if err != nil {
			return norm, fmt.Errorf("seal cold archive credentials: %w", err)
		}
		sealedRec, err = json.Marshal(sealedCredsRecord{
			CipherB64: base64.StdEncoding.EncodeToString(ct),
			NonceB64:  base64.StdEncoding.EncodeToString(nonce),
			Last4:     secrets.Last4(ak),
		})
		if err != nil {
			return norm, err
		}
	}

	if in.ClearS3Credentials {
		if err := m.cfg.MainStore.System().DeleteSystemSetting(ctx, coldS3CredsKey); err != nil && !errors.Is(err, core.ErrNotFound) {
			return norm, err
		}
	} else if len(sealedRec) > 0 {
		if err := m.cfg.MainStore.System().PutSystemSetting(ctx, coldS3CredsKey, sealedRec); err != nil {
			return norm, err
		}
	}

	// Never persist computed credential mask flags inside the settings JSON blob.
	toSave := norm
	toSave.ColdArchive.S3.CredentialsConfigured = false
	toSave.ColdArchive.S3.AccessKeyLast4 = ""
	b, err := json.Marshal(toSave)
	if err != nil {
		return norm, err
	}
	if err := m.cfg.MainStore.System().PutSystemSetting(ctx, settingsKey, b); err != nil {
		return norm, err
	}
	// Keep OTelPlatform.WarmRetentionDays synchronized with TelemetryPlatform.OTelWarmDays
	// even on fresh panels where the "otel" setting has not been persisted yet.
	var op core.OTelPlatform
	var syncOTel bool
	ob, oerr := m.cfg.MainStore.System().SystemSetting(ctx, "otel")
	if oerr == nil && len(ob) > 0 {
		if json.Unmarshal(ob, &op) == nil {
			syncOTel = true
		}
	} else if errors.Is(oerr, core.ErrNotFound) {
		op = core.DefaultOTelPlatform()
		syncOTel = true
	}
	if syncOTel {
		op.WarmRetentionDays = max(norm.OTelWarmDays, op.RetentionDays)
		if opNorm, nerr := core.NormalizeOTelPlatform(op); nerr == nil {
			if synced, merr := json.Marshal(opNorm); merr == nil {
				_ = m.cfg.MainStore.System().PutSystemSetting(ctx, "otel", synced)
			}
		}
	}
	updated, err := m.Settings(ctx)
	if err != nil {
		return updated, err
	}
	m.mu.RLock()
	cb := m.onSettingsChanged
	m.mu.RUnlock()
	if cb != nil {
		cb(ctx, updated)
	}
	return updated, nil
}

// ColdS3Credentials decrypts the sealed S3/R2 cold archive credentials for internal uploader use only.
func (m *Manager) ColdS3Credentials(ctx context.Context) (ColdS3Credentials, error) {
	if m.cfg.MainStore == nil || m.cfg.Box == nil {
		return ColdS3Credentials{}, core.ErrNotFound
	}
	b, err := m.cfg.MainStore.System().SystemSetting(ctx, coldS3CredsKey)
	if err != nil {
		return ColdS3Credentials{}, err
	}
	var rec sealedCredsRecord
	if err := json.Unmarshal(b, &rec); err != nil || rec.CipherB64 == "" {
		return ColdS3Credentials{}, core.ErrNotFound
	}
	ct, err := base64.StdEncoding.DecodeString(rec.CipherB64)
	if err != nil {
		return ColdS3Credentials{}, err
	}
	nonce, err := base64.StdEncoding.DecodeString(rec.NonceB64)
	if err != nil {
		return ColdS3Credentials{}, err
	}
	plain, err := m.cfg.Box.OpenSystemSecret(coldS3SecretPurpose, coldS3SecretID, ct, nonce)
	if err != nil {
		return ColdS3Credentials{}, err
	}
	defer clear(plain)
	var creds ColdS3Credentials
	if err := json.Unmarshal(plain, &creds); err != nil {
		return ColdS3Credentials{}, err
	}
	return creds, nil
}

// View returns the platform telemetry settings and combined per-org/system disk footprint.
func (m *Manager) View(ctx context.Context) (*PlatformView, error) {
	cfg, err := m.Settings(ctx)
	if err != nil {
		return nil, err
	}
	out := &PlatformView{
		Settings:        cfg,
		SystemWarmYears: []int{},
		OrgStorage:      []core.TelemetryOrgUsage{},
		MigratedFromDB:  m.migrated.Load(),
	}
	if m.cfg.Store != nil {
		hb, wb, yrs, err := m.cfg.Store.SystemUsage()
		if err == nil {
			out.SystemHotBytes = hb
			out.SystemWarmBytes = wb
			out.SystemWarmYears = yrs
		}
	}
	if m.cfg.MainStore == nil {
		return out, nil
	}
	orgs, err := m.cfg.MainStore.System().ListOrgs(ctx)
	if err != nil {
		return nil, err
	}
	cold := m.coldHook()
	for _, o := range orgs {
		if ValidateOrgSlug(o.Slug) != nil {
			continue
		}
		var u core.TelemetryOrgUsage
		u.OrgID = o.ID
		u.OrgSlug = o.Slug
		u.WarmYears = []int{}
		if m.cfg.Store != nil {
			if su, err := m.cfg.Store.OrgUsage(ctx, o.ID, o.Slug); err == nil {
				u = su
			}
		}
		if m.cfg.OTelUsage != nil {
			u.OTelWarmBytes = m.cfg.OTelUsage.OrgWarmBytes(o.Slug)
		}
		if cold != nil {
			u.ColdLocalBytes, u.ColdRemoteBytes, u.ColdPartitions = cold.OrgColdUsage(o.Slug)
		}
		u.TotalBytes = u.HotBytes + u.WarmBytes + u.OTelWarmBytes + u.ColdLocalBytes
		if u.TotalBytes > 0 || u.ColdRemoteBytes > 0 || len(u.WarmYears) > 0 {
			out.OrgStorage = append(out.OrgStorage, u)
		}
	}
	sort.Slice(out.OrgStorage, func(i, j int) bool {
		if out.OrgStorage[i].TotalBytes != out.OrgStorage[j].TotalBytes {
			return out.OrgStorage[i].TotalBytes > out.OrgStorage[j].TotalBytes
		}
		return out.OrgStorage[i].OrgSlug < out.OrgStorage[j].OrgSlug
	})
	return out, nil
}

// DeleteOrg removes an organization's local telemetry/ and cold archive files.
func (m *Manager) DeleteOrg(ctx context.Context, orgSlug string) error {
	if ValidateOrgSlug(orgSlug) != nil {
		return nil
	}
	var err1, err2 error
	if m.cfg.Store != nil {
		err1 = m.cfg.Store.DeleteOrg(ctx, orgSlug)
	}
	if cold := m.coldHook(); cold != nil {
		err2 = cold.DeleteOrgCold(ctx, orgSlug)
	}
	return errors.Join(err1, err2)
}

func (m *Manager) resolveOrgSlug(ctx context.Context, orgID string) (string, error) {
	if m.cfg.MainStore == nil || orgID == "" {
		return "", nil
	}
	org, err := m.cfg.MainStore.Org(orgID).Get(ctx)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return "", nil
		}
		return "", err
	}
	if ValidateOrgSlug(org.Slug) != nil {
		return "", nil
	}
	return org.Slug, nil
}

// PurgeService removes all hot, warm (including sealed past-year shards), OTel, and cold
// Parquet archive data belonging to serviceID within orgID.
func (m *Manager) PurgeService(ctx context.Context, orgID, serviceID string) error {
	serviceID = strings.TrimSpace(serviceID)
	if orgID == "" || serviceID == "" {
		return nil
	}
	slug, err := m.resolveOrgSlug(ctx, orgID)
	if err != nil || slug == "" {
		return err
	}
	var errs []error
	if m.cfg.Store != nil {
		if err := m.cfg.Store.DeleteServiceData(ctx, orgID, slug, serviceID); err != nil {
			m.cfg.Log.Warn("purge telemetry hot/warm service data", "org", slug, "service", serviceID, "err", err)
			errs = append(errs, err)
		}
	}
	if purger, ok := m.cfg.OTelUsage.(OTelPurger); ok && purger != nil {
		if err := purger.DeleteServiceData(ctx, orgID, slug, serviceID); err != nil {
			m.cfg.Log.Warn("purge otel hot/warm service data", "org", slug, "service", serviceID, "err", err)
			errs = append(errs, err)
		}
	}
	if cold := m.coldHook(); cold != nil {
		// Bound inline cold-archive scrubbing so large S3 histories never stall service deletion;
		// PurgeServiceCold persists PendingPurges first (immediately hiding rows on reads) and
		// SweepAll / PrepareBackup finish any remaining partitions asynchronously.
		coldCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if err := cold.PurgeServiceCold(coldCtx, orgID, slug, serviceID); err != nil {
			m.cfg.Log.Warn("purge cold archive service data (durable retry queued)", "org", slug, "service", serviceID, "err", err)
			m.scheduleColdPurgeFlush(orgID, slug)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// PurgeProject removes all hot, warm (including sealed past-year shards), OTel, and cold
// Parquet archive data belonging to projectID and its serviceIDs within orgID.
func (m *Manager) PurgeProject(ctx context.Context, orgID, projectID string, serviceIDs []string) error {
	projectID = strings.TrimSpace(projectID)
	svcs := dedupNonEmpty(serviceIDs)
	if orgID == "" || (projectID == "" && len(svcs) == 0) {
		return nil
	}
	slug, err := m.resolveOrgSlug(ctx, orgID)
	if err != nil || slug == "" {
		return err
	}
	var errs []error
	if m.cfg.Store != nil {
		if err := m.cfg.Store.DeleteProjectData(ctx, orgID, slug, projectID, svcs); err != nil {
			m.cfg.Log.Warn("purge telemetry hot/warm project data", "org", slug, "project", projectID, "err", err)
			errs = append(errs, err)
		}
	}
	if purger, ok := m.cfg.OTelUsage.(OTelPurger); ok && purger != nil {
		if err := purger.DeleteProjectData(ctx, orgID, slug, projectID, svcs); err != nil {
			m.cfg.Log.Warn("purge otel hot/warm project data", "org", slug, "project", projectID, "err", err)
			errs = append(errs, err)
		}
	}
	if cold := m.coldHook(); cold != nil {
		coldCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if err := cold.PurgeProjectCold(coldCtx, orgID, slug, projectID, svcs); err != nil {
			m.cfg.Log.Warn("purge cold archive project data (durable retry queued)", "org", slug, "project", projectID, "err", err)
			m.scheduleColdPurgeFlush(orgID, slug)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// PrepareBackup flushes completed daily warm rollups and any pending cold-archive purges right
// before a disaster-recovery backup so warm shards are up to date and free of deleted services.
func (m *Manager) PrepareBackup(ctx context.Context) error {
	if m.cfg.Store == nil || m.cfg.MainStore == nil {
		return nil
	}
	prepCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	now := m.cfg.Now().UTC()
	var errs []error
	if err := m.cfg.Store.RollupNodeMetrics(prepCtx, now); err != nil {
		errs = append(errs, err)
	}
	orgs, err := m.cfg.MainStore.System().ListOrgs(prepCtx)
	if err != nil {
		errs = append(errs, err)
		return errors.Join(errs...)
	}
	cold := m.coldHook()
	otelRoller, _ := m.cfg.OTelUsage.(OTelWarmRoller)
	for _, o := range orgs {
		if prepCtx.Err() != nil {
			errs = append(errs, prepCtx.Err())
			break
		}
		if ValidateOrgSlug(o.Slug) != nil {
			continue
		}
		if err := m.cfg.Store.RollupEdgeTrafficDaily(prepCtx, o.ID, o.Slug, now); err != nil {
			errs = append(errs, err)
		}
		if err := m.cfg.Store.RollupServiceMetrics(prepCtx, o.ID, o.Slug, now); err != nil {
			errs = append(errs, err)
		}
		if err := m.cfg.Store.RollupHTTPMetrics(prepCtx, o.ID, o.Slug, now); err != nil {
			errs = append(errs, err)
		}
		if err := m.cfg.Store.RollupWAFDaily(prepCtx, o.ID, o.Slug, now); err != nil {
			errs = append(errs, err)
		}
		if otelRoller != nil {
			if err := otelRoller.RollupWarm(prepCtx, o.ID, o.Slug, now); err != nil {
				errs = append(errs, err)
			}
		}
		if cold != nil {
			if err := cold.FlushOrgPendingPurges(prepCtx, o.ID, o.Slug); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// Run performs startup backfill from legacy main-store tables, drains any persisted cold
// archive pending purges, then runs periodic rollup / seal / prune / cold-archive sweeps
// until ctx is cancelled.
func (m *Manager) Run(ctx context.Context) {
	m.mu.Lock()
	m.runCtx = ctx
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.runCtx = nil
		m.mu.Unlock()
	}()

	if err := m.BackfillFromMainStore(ctx); err != nil {
		m.cfg.Log.Warn("telemetry startup backfill failed; dual-read stays active", "err", err)
	}
	m.flushPendingColdPurgesAll(ctx)
	tick := time.NewTicker(m.cfg.SweepInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			m.SweepAll(ctx)
		}
	}
}

func (m *Manager) flushPendingColdPurgesAll(ctx context.Context) {
	cold := m.coldHook()
	if cold == nil || m.cfg.MainStore == nil {
		return
	}
	orgs, err := m.cfg.MainStore.System().ListOrgs(ctx)
	if err != nil {
		return
	}
	for _, o := range orgs {
		if ctx.Err() != nil {
			return
		}
		if ValidateOrgSlug(o.Slug) != nil {
			continue
		}
		if err := cold.FlushOrgPendingPurges(ctx, o.ID, o.Slug); err != nil {
			m.cfg.Log.Warn("telemetry startup flush pending cold purges failed", "org", o.Slug, "err", err)
		}
	}
}

func (m *Manager) scheduleColdPurgeFlush(orgID, slug string) {
	m.mu.Lock()
	cold := m.cold
	runCtx := m.runCtx
	if cold == nil || runCtx == nil || runCtx.Err() != nil {
		m.mu.Unlock()
		return
	}
	if m.purgeFlushing == nil {
		m.purgeFlushing = make(map[string]bool)
	}
	if m.purgeFlushing[orgID] {
		m.mu.Unlock()
		return
	}
	m.purgeFlushing[orgID] = true
	m.mu.Unlock()

	go func() {
		defer func() {
			m.mu.Lock()
			delete(m.purgeFlushing, orgID)
			m.mu.Unlock()
		}()
		flushCtx, cancel := context.WithTimeout(runCtx, 5*time.Minute)
		defer cancel()
		if err := cold.FlushOrgPendingPurges(flushCtx, orgID, slug); err != nil {
			m.cfg.Log.Warn("async cold archive pending purge flush failed", "org", slug, "err", err)
		}
	}()
}

// SweepAll runs rollup, cold archive, sealing, hot prune, and 3-year warm expiry across
// system and all organizations.
func (m *Manager) SweepAll(ctx context.Context) {
	if m.cfg.Store == nil || m.cfg.MainStore == nil {
		return
	}
	cfg, err := m.Settings(ctx)
	if err != nil {
		m.cfg.Log.Warn("telemetry load settings", "err", err)
		return
	}
	now := m.cfg.Now().UTC()

	// System node metrics rollup, seal, hot prune, and warm expiry.
	if err := m.cfg.Store.PruneNodeMetrics(ctx, core.TelemetryDefaultMetrics1mDays, cfg.Metrics1hDays, now); err != nil {
		m.cfg.Log.Warn("telemetry prune system node metrics", "err", err)
	}
	if _, err := m.cfg.Store.SealSystemPastYears(ctx, now); err != nil {
		m.cfg.Log.Warn("telemetry seal system shards", "err", err)
	}
	if _, err := m.cfg.Store.ExpireSystemOldYears(ctx, cfg.MetricsWarmDays, now); err != nil {
		m.cfg.Log.Warn("telemetry expire system shards", "err", err)
	}

	// Per-org sweep.
	orgs, err := m.cfg.MainStore.System().ListOrgs(ctx)
	if err != nil {
		m.cfg.Log.Warn("telemetry list orgs", "err", err)
		return
	}
	wafRetainDays := core.DefaultWAFPlatform().RetentionDays
	if wb, werr := m.cfg.MainStore.System().SystemSetting(ctx, "waf"); werr == nil && len(wb) > 0 {
		var wp core.WAFPlatform
		if json.Unmarshal(wb, &wp) == nil && wp.RetentionDays > 0 {
			wafRetainDays = wp.RetentionDays
		}
	}

	maxWarmDays := max(cfg.EdgeWarmDays, max(cfg.MetricsWarmDays, cfg.WAFWarmDays))
	cold := m.coldHook()

	for _, o := range orgs {
		if ctx.Err() != nil {
			return
		}
		if ValidateOrgSlug(o.Slug) != nil {
			continue
		}
		// Run Phase 4 cold archive BEFORE hot pruning when enabled (Archive-Before-Prune).
		// Even when mode is off, flush any durable pending purges left from prior cold partitions.
		if cold != nil {
			if cfg.ColdArchive.Mode != core.ColdArchiveModeOff {
				if err := cold.RunOrgArchive(ctx, o.ID, o.Slug, cfg, now); err != nil {
					m.cfg.Log.Warn("telemetry cold archive failed", "org", o.ID, "err", err)
				}
			} else if err := cold.FlushOrgPendingPurges(ctx, o.ID, o.Slug); err != nil {
				m.cfg.Log.Warn("telemetry flush pending cold purges failed", "org", o.ID, "err", err)
			}
		}

		if err := m.cfg.Store.pruneEdgeTraffic(ctx, o.ID, o.Slug, cfg.EdgeHotDays, now, false); err != nil {
			m.cfg.Log.Warn("telemetry prune edge traffic", "org", o.ID, "err", err)
		}
		if err := m.cfg.Store.pruneServiceMetrics(ctx, o.ID, o.Slug, core.TelemetryDefaultMetrics1mDays, cfg.Metrics1hDays, now, false); err != nil {
			m.cfg.Log.Warn("telemetry prune service metrics", "org", o.ID, "err", err)
		}
		if err := m.cfg.Store.pruneHTTPMetrics(ctx, o.ID, o.Slug, core.TelemetryDefaultMetrics1mDays, cfg.Metrics1hDays, now, false); err != nil {
			m.cfg.Log.Warn("telemetry prune http metrics", "org", o.ID, "err", err)
		}

		var coldWAFWM int64
		pauseWAF := cold != nil &&
			cfg.ColdArchive.Mode != core.ColdArchiveModeOff &&
			cfg.ColdArchive.OverflowPolicy == core.ColdArchiveOverflowPause &&
			slices.Contains(cfg.ColdArchive.Datasets, core.ColdDatasetWAFEvents)
		if pauseWAF {
			coldWAFWM = cold.ColdWatermarkSec(o.Slug, core.ColdDatasetWAFEvents)
		}
		wafBefore := now.Add(-time.Duration(wafRetainDays) * 24 * time.Hour)
		if err := m.cfg.Store.pruneWAFEvents(ctx, o.ID, o.Slug, wafBefore, coldWAFWM, pauseWAF, now, false); err != nil {
			m.cfg.Log.Warn("telemetry prune waf events", "org", o.ID, "err", err)
		}
		// Coalesce incremental_vacuum + WAL checkpoint to once per org after all 4 hot prunes.
		if err := m.cfg.Store.ReclaimOrgHot(ctx, o.ID, o.Slug); err != nil {
			m.cfg.Log.Warn("telemetry reclaim org hot db", "org", o.ID, "err", err)
		}

		if _, err := m.cfg.Store.SealPastYears(ctx, o.ID, o.Slug, now); err != nil {
			m.cfg.Log.Warn("telemetry seal org shards", "org", o.ID, "err", err)
		}
		if _, err := m.cfg.Store.ExpireOldYears(ctx, o.ID, o.Slug, maxWarmDays, now); err != nil {
			m.cfg.Log.Warn("telemetry expire org shards", "org", o.ID, "err", err)
		}
		if cfg.WarmMaxMBPerOrg > 0 {
			maxWarmBytes := int64(cfg.WarmMaxMBPerOrg) << 20
			var otelWarm int64
			if m.cfg.OTelUsage != nil {
				otelWarm = m.cfg.OTelUsage.OrgWarmBytes(o.Slug)
			}
			telBudget := max(maxWarmBytes-otelWarm, 0)
			if evicted, err := m.cfg.Store.ExpireWarmOverBytes(ctx, o.ID, o.Slug, telBudget, now); err != nil {
				m.cfg.Log.Warn("telemetry warm quota eviction failed", "org", o.ID, "err", err)
			} else if len(evicted) > 0 {
				m.cfg.Log.Warn("telemetry evicted oldest warm year shards due to warm_max_mb_per_org quota",
					"org", o.ID, "years", evicted, "max_mb", cfg.WarmMaxMBPerOrg)
			}
			if evictor, ok := m.cfg.OTelUsage.(OTelWarmEvictor); ok && evictor != nil {
				telUsage, _ := m.cfg.Store.OrgUsage(ctx, o.ID, o.Slug)
				otelBudget := max(maxWarmBytes-telUsage.WarmBytes, 0)
				if evicted, err := evictor.ExpireWarmOverBytes(ctx, o.ID, o.Slug, otelBudget, now); err != nil {
					m.cfg.Log.Warn("otel warm quota eviction failed", "org", o.ID, "err", err)
				} else if len(evicted) > 0 {
					m.cfg.Log.Warn("otel evicted oldest warm year shards due to warm_max_mb_per_org quota",
						"org", o.ID, "years", evicted, "max_mb", cfg.WarmMaxMBPerOrg)
				}
			}
		}
	}

	m.cfg.Store.SweepIdle()
}

// BackfillFromMainStore copies any pre-existing hot telemetry rows from the legacy berth.db/PG
// tables into <DataDir>/telemetry/ once on first startup, rolls up completed days, and records
// telemetry.migrated_v1 so subsequent restarts skip backfill cleanly. Per-org and system markers
// in hot.db make partial retries idempotent without double-counting edge traffic.
func (m *Manager) BackfillFromMainStore(ctx context.Context) error {
	if m.cfg.Store == nil || m.cfg.MainStore == nil {
		m.migrated.Store(true)
		return nil
	}
	if _, err := m.cfg.MainStore.System().SystemSetting(ctx, migrationMarkerKey); err == nil {
		m.migrated.Store(true)
		return nil
	} else if !errors.Is(err, core.ErrNotFound) {
		return err
	}

	now := m.cfg.Now().UTC()
	sys := m.cfg.MainStore.System()

	// 1. Node metrics (last 7 days).
	if !m.cfg.Store.IsSystemBackfilled(ctx) {
		nodes, err := sys.ListNodes(ctx)
		if err != nil {
			return err
		}
		since7d := now.Add(-7 * 24 * time.Hour)
		sysHadData := false
		for _, n := range nodes {
			pts, err := sys.NodeMetrics(ctx, n.ID, since7d)
			if err != nil {
				return err
			}
			if len(pts) > 0 {
				if err := m.cfg.Store.PutNodeMetrics(ctx, pts); err != nil {
					return err
				}
				sysHadData = true
			}
		}
		if sysHadData {
			if err := m.cfg.Store.RollupNodeMetrics(ctx, now); err != nil {
				return err
			}
			if err := m.cfg.Store.MarkSystemBackfilled(ctx, now); err != nil {
				return err
			}
		}
	}

	// 2. Per-org metrics, HTTP metrics, Edge traffic, and WAF events.
	orgs, err := sys.ListOrgs(ctx)
	if err != nil {
		return err
	}
	since7d := now.Add(-7 * 24 * time.Hour)
	since30d := now.Add(-31 * 24 * time.Hour)

	for _, o := range orgs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if ValidateOrgSlug(o.Slug) != nil {
			continue
		}
		if m.cfg.Store.IsOrgBackfilled(ctx, o.ID, o.Slug) {
			continue
		}
		orgHadData := false
		var orgEdgeBuckets []core.EdgeTrafficBucket
		os := m.cfg.MainStore.Org(o.ID)
		projects, err := os.Projects(ctx)
		if err != nil {
			return err
		}
		for _, p := range projects {
			// Backfill all legacy WAF events (paged up to the 100k legacy cap).
			before := ""
			for page := 0; page < 500; page++ {
				evs, err := os.WAFEvents(ctx, core.WAFEventFilter{ProjectID: p.ID, Before: before, Limit: 200})
				if err != nil {
					return err
				}
				if len(evs) == 0 {
					break
				}
				if err := m.cfg.Store.AddWAFEvents(ctx, o.ID, o.Slug, evs); err != nil {
					return err
				}
				orgHadData = true
				before = evs[len(evs)-1].ID
				if len(evs) < 200 {
					break
				}
			}

			envs, err := os.Environments(ctx, p.ID)
			if err != nil {
				return err
			}
			svcs, err := os.Services(ctx, p.ID)
			if err != nil {
				return err
			}
			for _, svc := range svcs {
				for _, env := range envs {
					if env.CapabilityScope {
						continue
					}
					// Collect legacy edge traffic hourly (last 30d); merged once atomically per org.
					eb, err := os.EdgeTraffic(ctx, svc.ID, env.ID, since30d, now.Add(time.Hour))
					if err != nil {
						return err
					}
					if len(eb) > 0 {
						orgEdgeBuckets = append(orgEdgeBuckets, eb...)
						orgHadData = true
					}
					// Backfill container metrics (last 7d).
					ins, err := os.ServiceInstances(ctx, svc.ID, env.ID)
					if err != nil {
						return err
					}
					if len(ins) > 0 {
						ids := make([]string, len(ins))
						for i, in := range ins {
							ids[i] = in.ID
						}
						mpts, err := os.Metrics(ctx, ids, since7d)
						if err != nil {
							return err
						}
						if len(mpts) > 0 {
							samples := make([]ServiceMetricSample, 0, len(mpts))
							for _, mp := range mpts {
								samples = append(samples, ServiceMetricSample{
									InstanceID: mp.InstanceID, ServiceID: svc.ID, EnvironmentID: env.ID,
									NodeID: mp.NodeID, At: mp.At, CPUMilli: mp.CPUMilli, MemoryMB: mp.MemoryMB,
									NetRxBytes: mp.NetRxBytes, NetTxBytes: mp.NetTxBytes,
								})
							}
							if err := m.cfg.Store.PutServiceMetrics(ctx, o.ID, o.Slug, samples); err != nil {
								return err
							}
							orgHadData = true
						}
					}
					// Backfill HTTP metrics (last 7d at 1m resolution).
					hpts, err := os.HTTPMetrics(ctx, svc.ID, env.ID, since7d, time.Minute)
					if err != nil {
						return err
					}
					if len(hpts) > 0 {
						for i := range hpts {
							hpts[i].ServiceID = svc.ID
							hpts[i].EnvironmentID = env.ID
							if hpts[i].NodeID == "" {
								hpts[i].NodeID = "backfill"
							}
							if hpts[i].Router == "" {
								hpts[i].Router = "backfill"
							}
							if hpts[i].Seconds <= 0 {
								hpts[i].Seconds = 60
							}
							if hpts[i].LastSample.IsZero() {
								hpts[i].LastSample = hpts[i].At
							}
						}
						if err := m.cfg.Store.PutHTTPMetrics(ctx, o.ID, o.Slug, hpts); err != nil {
							return err
						}
						orgHadData = true
					}
				}
			}
		}
		if len(orgEdgeBuckets) > 0 {
			if err := m.cfg.Store.BackfillOrgEdgeTraffic(ctx, o.ID, o.Slug, orgEdgeBuckets, now); err != nil {
				return err
			}
		}
		if orgHadData {
			if err := m.cfg.Store.RollupEdgeTrafficDaily(ctx, o.ID, o.Slug, now); err != nil {
				return err
			}
			if err := m.cfg.Store.RollupServiceMetrics(ctx, o.ID, o.Slug, now); err != nil {
				return err
			}
			if err := m.cfg.Store.RollupHTTPMetrics(ctx, o.ID, o.Slug, now); err != nil {
				return err
			}
			if err := m.cfg.Store.RollupWAFDaily(ctx, o.ID, o.Slug, now); err != nil {
				return err
			}
			if err := m.cfg.Store.MarkOrgBackfilled(ctx, o.ID, o.Slug, now); err != nil {
				return err
			}
		}
	}

	marker, _ := json.Marshal(map[string]any{"migrated_at": now.Format(time.RFC3339)})
	if err := sys.PutSystemSetting(ctx, migrationMarkerKey, marker); err != nil {
		return err
	}
	m.migrated.Store(true)
	return nil
}
