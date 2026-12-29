// Package staticstore manages persistent storage of static site .site packfiles across three
// selectable backends: local panel disk (default), Berth-managed VaultS3 (internal_s3), and
// external S3-compatible object storage (external_s3).
package staticstore

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	// SystemSettingKey stores the platform-wide static storage default in system_settings.
	SystemSettingKey = "static_storage"

	secretPurpose       = "static-storage"
	secretID            = "external-s3"
	bundleSecretPurpose = "static-bundle-storage"

	// MaxRetainCount caps how many historical .site bundles can be retained per (service, env).
	MaxRetainCount = 50
)

// externalS3Binding is the AEAD-sealed per-bundle external S3 target persisted alongside
// static_bundles so existing bundles remain readable, direct-fetchable, and deletable even
// after external S3 settings change or an org/platform switches backends.
type externalS3Binding struct {
	Endpoint  string `json:"endpoint"`
	Bucket    string `json:"bucket"`
	Region    string `json:"region"`
	AccessKey string `json:"access_key"`
	SecretKey string `json:"secret_key"`
}

var (
	bucketPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	safeIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
)

// InputError reports invalid static storage configuration with a field name.
type InputError struct {
	Field string
	Msg   string
	Code  string
}

func (e *InputError) Error() string { return e.Msg }
func (e *InputError) Unwrap() error { return core.ErrInvalid }

func invalid(field, msg string) error {
	return &InputError{Field: field, Msg: msg, Code: "invalid"}
}

// Sealer encrypts and decrypts S3 secret keys (satisfied by *secrets.Box).
type Sealer interface {
	SealOrgSecret(ctx context.Context, orgID, purpose, id string, value []byte) (ct, nonce []byte, err error)
	OpenOrgSecret(ctx context.Context, orgID, purpose, id string, ct, nonce []byte) ([]byte, error)
	SealSystemSecret(purpose, id string, value []byte) (ct, nonce []byte, err error)
	OpenSystemSecret(purpose, id string, ct, nonce []byte) ([]byte, error)
}

// InternalS3 abstracts Berth's managed VaultS3 manager (satisfied by *objectstorage.Manager).
type InternalS3 interface {
	PrepareStaticBucket(ctx context.Context, orgID, projectID, bucketName string, autoEnable bool, by string) (*core.StaticStoragePrepareResult, error)
	EnsureStaticBucket(ctx context.Context, orgID, projectID, bucketName, by string) error
	VerifyStaticBucket(ctx context.Context, orgID, projectID, bucketName string) error
	PutStaticObject(ctx context.Context, orgID, projectID, bucketName, key string, r io.Reader, size int64) error
	OpenStaticObject(ctx context.Context, orgID, projectID, bucketName, key string) (io.ReadCloser, error)
	DeleteStaticObject(ctx context.Context, orgID, projectID, bucketName, key string) error
}

// ExternalS3 abstracts an external S3 client (default: minio-go with netguard transport).
type ExternalS3 interface {
	BucketExists(ctx context.Context, bucket string) (bool, error)
	Put(ctx context.Context, bucket, key string, r io.Reader, size int64) error
	Get(ctx context.Context, bucket, key string) (io.ReadCloser, error)
	Delete(ctx context.Context, bucket, key string) error
}

// Config configures the static bundle storage manager.
type Config struct {
	// DataDir is the panel data directory; local bundles live in <DataDir>/static-bundles.
	DataDir string
	// AllowHTTP allows http:// external S3 endpoints (development/testing only).
	AllowHTTP bool
	// AllowPrivate allows private/loopback external S3 endpoints (development/testing only).
	AllowPrivate bool
	// LookupIP overrides DNS lookup in netguard (tests).
	LookupIP func(ctx context.Context, host string) ([]netip.Addr, error)
	// LocalAddrs overrides host interface addresses in netguard (tests).
	LocalAddrs func() []netip.Addr
	// ExternalS3Factory overrides the external S3 client builder (tests).
	ExternalS3Factory func(cfg *core.StaticStorageConfig, secretKey string) (ExternalS3, error)
	Now               func() time.Time
	Log               *slog.Logger
}

// ConfigInput is the write payload for platform or org static storage settings.
type ConfigInput struct {
	Backend           core.StaticStorageBackend `json:"backend"`
	OrgID             string                    `json:"org_id,omitempty"`              // platform internal_s3 only
	ProjectID         string                    `json:"project_id,omitempty"`          // internal_s3
	Bucket            string                    `json:"bucket,omitempty"`              // internal_s3 / external_s3
	Endpoint          string                    `json:"endpoint,omitempty"`            // external_s3
	Region            string                    `json:"region,omitempty"`              // external_s3
	Prefix            string                    `json:"prefix,omitempty"`              // internal_s3 / external_s3
	AccessKey         string                    `json:"access_key,omitempty"`          // external_s3
	SecretKey         string                    `json:"secret_key,omitempty"`          // external_s3 (write-only; empty keeps existing)
	RetainCount       int                       `json:"retain_count,omitempty"`
	AutoEnableStorage bool                      `json:"auto_enable_storage,omitempty"` // internal_s3: auto-enable project VaultS3 + create bucket
}

// Manager coordinates bundle storage across local, internal_s3, and external_s3 backends.
type Manager struct {
	cfg        Config
	store      store.Store
	box        Sealer
	internalS3 InternalS3

	trOnce sync.Once
	tr     *http.Transport

	s3Mu      sync.RWMutex
	s3Clients map[[32]byte]*minio.Client
}

// Close releases idle HTTP connections held by the shared external S3 transport.
func (m *Manager) Close() {
	if m != nil && m.tr != nil {
		m.tr.CloseIdleConnections()
	}
}

// CheckProjectNotBound returns a conflict error if org or platform internal_s3 static storage
// currently points to projectID.
func (m *Manager) CheckProjectNotBound(ctx context.Context, orgID, projectID string) error {
	if m == nil || m.store == nil || orgID == "" || projectID == "" {
		return nil
	}
	if oc, err := m.store.Org(orgID).OrgStaticStorage(ctx); err == nil && oc.Backend == core.StaticStorageInternalS3 && oc.ProjectID == projectID {
		return fmt.Errorf("cannot delete project while organization static site storage is bound to it: %w", core.ErrConflict)
	}
	if pc, err := m.PlatformConfig(ctx); err == nil && pc.Backend == core.StaticStorageInternalS3 && pc.OrgID == orgID && pc.ProjectID == projectID {
		return fmt.Errorf("cannot delete project while platform static site storage is bound to it: %w", core.ErrConflict)
	}
	return nil
}

// New constructs a staticstore Manager.
func New(cfg Config, st store.Store, box Sealer, internalS3 InternalS3) *Manager {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	return &Manager{
		cfg:        cfg,
		store:      st,
		box:        box,
		internalS3: internalS3,
	}
}

func (m *Manager) localRoot() string {
	return filepath.Join(m.cfg.DataDir, "static-bundles")
}

// storedPlatformConfig is the JSON persisted in system_settings (includes encrypted bytes).
type storedPlatformConfig struct {
	Backend      core.StaticStorageBackend `json:"backend"`
	OrgID        string                    `json:"org_id,omitempty"`
	ProjectID    string                    `json:"project_id,omitempty"`
	Bucket       string                    `json:"bucket,omitempty"`
	Endpoint     string                    `json:"endpoint,omitempty"`
	Region       string                    `json:"region,omitempty"`
	Prefix       string                    `json:"prefix,omitempty"`
	AccessKey    string                    `json:"access_key,omitempty"`
	SecretCipher []byte                    `json:"secret_cipher,omitempty"`
	SecretNonce  []byte                    `json:"secret_nonce,omitempty"`
	SecretLast4  string                    `json:"secret_last4,omitempty"`
	RetainCount  int                       `json:"retain_count,omitempty"`
	UpdatedBy    string                    `json:"updated_by,omitempty"`
	UpdatedAt    time.Time                 `json:"updated_at,omitzero"`
}

func defaultPlatformConfig() *core.StaticStorageConfig {
	return &core.StaticStorageConfig{
		Backend:     core.StaticStorageLocal,
		RetainCount: core.DefaultStaticRetainCount,
	}
}

// PlatformConfig returns the platform-wide static storage default.
func (m *Manager) PlatformConfig(ctx context.Context) (*core.StaticStorageConfig, error) {
	raw, err := m.store.System().SystemSetting(ctx, SystemSettingKey)
	if errors.Is(err, core.ErrNotFound) || len(raw) == 0 {
		return defaultPlatformConfig(), nil
	}
	if err != nil {
		return nil, err
	}
	var sp storedPlatformConfig
	if err := json.Unmarshal(raw, &sp); err != nil {
		return nil, fmt.Errorf("staticstore: decode platform config: %w", err)
	}
	cfg := &core.StaticStorageConfig{
		Backend:      sp.Backend,
		OrgID:        sp.OrgID,
		ProjectID:    sp.ProjectID,
		Bucket:       sp.Bucket,
		Endpoint:     sp.Endpoint,
		Region:       sp.Region,
		Prefix:       sp.Prefix,
		AccessKey:    sp.AccessKey,
		SecretCipher: sp.SecretCipher,
		SecretNonce:  sp.SecretNonce,
		SecretLast4:  sp.SecretLast4,
		RetainCount:  sp.RetainCount,
		UpdatedBy:    sp.UpdatedBy,
		UpdatedAt:    sp.UpdatedAt,
	}
	if cfg.Backend == "" {
		cfg.Backend = core.StaticStorageLocal
	}
	if cfg.RetainCount <= 0 {
		cfg.RetainCount = core.DefaultStaticRetainCount
	}
	return cfg, nil
}

// PutPlatformConfig validates, verifies (or auto-enables VaultS3), seals secrets, and persists the platform default backend.
func (m *Manager) PutPlatformConfig(ctx context.Context, in ConfigInput, by string) (*core.StaticStorageConfig, *core.StaticStoragePrepareResult, error) {
	existing, err := m.PlatformConfig(ctx)
	if err != nil {
		return nil, nil, err
	}
	cfg, plainSecret, prep, err := m.prepareConfig(ctx, "", in, existing, by)
	if err != nil {
		return nil, prep, err
	}
	if cfg.Backend == core.StaticStorageExternalS3 && plainSecret != "" {
		if m.box == nil {
			return nil, nil, errors.New("staticstore: secrets box not configured")
		}
		ct, nonce, err := m.box.SealSystemSecret(secretPurpose, secretID, []byte(plainSecret))
		if err != nil {
			return nil, nil, err
		}
		cfg.SecretCipher = ct
		cfg.SecretNonce = nonce
		cfg.SecretLast4 = secrets.Last4(plainSecret)
	}
	cfg.UpdatedBy = by
	cfg.UpdatedAt = m.cfg.Now().UTC()
	raw, err := json.Marshal(storedPlatformConfig{
		Backend:      cfg.Backend,
		OrgID:        cfg.OrgID,
		ProjectID:    cfg.ProjectID,
		Bucket:       cfg.Bucket,
		Endpoint:     cfg.Endpoint,
		Region:       cfg.Region,
		Prefix:       cfg.Prefix,
		AccessKey:    cfg.AccessKey,
		SecretCipher: cfg.SecretCipher,
		SecretNonce:  cfg.SecretNonce,
		SecretLast4:  cfg.SecretLast4,
		RetainCount:  cfg.RetainCount,
		UpdatedBy:    cfg.UpdatedBy,
		UpdatedAt:    cfg.UpdatedAt,
	})
	if err != nil {
		return nil, nil, err
	}
	if err := m.store.System().PutSystemSetting(ctx, SystemSettingKey, raw); err != nil {
		return nil, nil, err
	}
	return cfg, prep, nil
}

// OrgConfig returns the effective static storage config for orgID and whether it is an org override.
func (m *Manager) OrgConfig(ctx context.Context, orgID string) (cfg *core.StaticStorageConfig, overridden bool, err error) {
	oc, err := m.store.Org(orgID).OrgStaticStorage(ctx)
	if err == nil {
		oc.OrgID = orgID
		if oc.RetainCount <= 0 {
			oc.RetainCount = core.DefaultStaticRetainCount
		}
		return oc, true, nil
	}
	if !errors.Is(err, core.ErrNotFound) {
		return nil, false, err
	}
	pc, err := m.PlatformConfig(ctx)
	if err != nil {
		return nil, false, err
	}
	return pc, false, nil
}

// PutOrgConfig validates, verifies (or auto-enables VaultS3), seals secrets, and persists an org-level backend override.
func (m *Manager) PutOrgConfig(ctx context.Context, orgID string, in ConfigInput, by string) (*core.StaticStorageConfig, *core.StaticStoragePrepareResult, error) {
	in.OrgID = orgID // Hard Rule 2: org override can never point at another org's VaultS3 project.
	existing, err := m.store.Org(orgID).OrgStaticStorage(ctx)
	if errors.Is(err, core.ErrNotFound) {
		existing = nil
	} else if err != nil {
		return nil, nil, err
	}
	cfg, plainSecret, prep, err := m.prepareConfig(ctx, orgID, in, existing, by)
	if err != nil {
		return nil, prep, err
	}
	if cfg.Backend == core.StaticStorageExternalS3 && plainSecret != "" {
		if m.box == nil {
			return nil, nil, errors.New("staticstore: secrets box not configured")
		}
		ct, nonce, err := m.box.SealOrgSecret(ctx, orgID, secretPurpose, secretID, []byte(plainSecret))
		if err != nil {
			return nil, nil, err
		}
		cfg.SecretCipher = ct
		cfg.SecretNonce = nonce
		cfg.SecretLast4 = secrets.Last4(plainSecret)
	}
	cfg.UpdatedBy = by
	cfg.UpdatedAt = m.cfg.Now().UTC()
	if err := m.store.Org(orgID).PutOrgStaticStorage(ctx, cfg); err != nil {
		return nil, nil, err
	}
	return cfg, prep, nil
}

// PrepareServiceStorage prepares project-scoped internal_s3 storage when a static service
// explicitly binds to its project's managed VaultS3 capability.
func (m *Manager) PrepareServiceStorage(ctx context.Context, orgID, projectID string, sc *core.StaticConfig, by string) (*core.StaticStoragePrepareResult, error) {
	if sc == nil || sc.StorageBackend != core.StaticStorageInternalS3 {
		return nil, nil
	}
	if m.internalS3 == nil {
		return nil, invalid("static.storage_backend", "Managed VaultS3 object storage is not enabled on this panel.")
	}
	bucket := strings.TrimSpace(sc.StorageBucket)
	if bucket == "" {
		bucket = core.DefaultStaticBucket
		sc.StorageBucket = bucket
	}
	if !bucketPattern.MatchString(bucket) {
		return nil, invalid("static.storage_bucket", "Use a valid S3 bucket name: 3–63 lowercase letters, digits, dots or hyphens.")
	}
	return m.internalS3.PrepareStaticBucket(ctx, orgID, projectID, bucket, sc.AutoEnableStorage, by)
}

// DeleteOrgConfig removes an org-level override so the org inherits the platform default.
func (m *Manager) DeleteOrgConfig(ctx context.Context, orgID string) error {
	return m.store.Org(orgID).DeleteOrgStaticStorage(ctx)
}

// RetainCount returns how many historical bundles to keep per (service, env) for orgID.
func (m *Manager) RetainCount(ctx context.Context, orgID string) int {
	cfg, _, err := m.OrgConfig(ctx, orgID)
	if err != nil || cfg == nil || cfg.RetainCount <= 0 {
		return core.DefaultStaticRetainCount
	}
	return cfg.RetainCount
}

func (m *Manager) prepareConfig(ctx context.Context, orgScope string, in ConfigInput, existing *core.StaticStorageConfig, by string) (*core.StaticStorageConfig, string, *core.StaticStoragePrepareResult, error) {
	if !core.ValidStaticStorageBackend(in.Backend) {
		return nil, "", nil, invalid("backend", "Choose local, internal_s3, or external_s3.")
	}
	retain := in.RetainCount
	if retain == 0 {
		retain = core.DefaultStaticRetainCount
	}
	if retain < 1 || retain > MaxRetainCount {
		return nil, "", nil, invalid("retain_count", fmt.Sprintf("Retain count must be between 1 and %d.", MaxRetainCount))
	}
	prefix := cleanPrefix(in.Prefix)
	if strings.Contains(prefix, "..") || strings.ContainsAny(prefix, "\x00\r\n\\") {
		return nil, "", nil, invalid("prefix", "Invalid key prefix.")
	}
	cfg := &core.StaticStorageConfig{
		Backend:     in.Backend,
		Prefix:      prefix,
		RetainCount: retain,
	}

	switch in.Backend {
	case core.StaticStorageLocal:
		return cfg, "", nil, nil

	case core.StaticStorageInternalS3:
		if m.internalS3 == nil {
			return nil, "", nil, invalid("backend", "Managed VaultS3 object storage is not enabled on this panel.")
		}
		vaultOrg := strings.TrimSpace(in.OrgID)
		if orgScope != "" {
			vaultOrg = orgScope
		}
		if vaultOrg == "" {
			return nil, "", nil, invalid("org_id", "Select the organization owning the VaultS3 project.")
		}
		proj := strings.TrimSpace(in.ProjectID)
		if proj == "" {
			return nil, "", nil, invalid("project_id", "Select a project with VaultS3 object storage.")
		}
		bucket := strings.TrimSpace(in.Bucket)
		if bucket == "" {
			bucket = core.DefaultStaticBucket
		}
		if !bucketPattern.MatchString(bucket) {
			return nil, "", nil, invalid("bucket", "Select a valid VaultS3 bucket name.")
		}
		prep, err := m.internalS3.PrepareStaticBucket(ctx, vaultOrg, proj, bucket, in.AutoEnableStorage, by)
		if err != nil {
			return nil, "", prep, fmt.Errorf("prepare VaultS3 bucket: %w", err)
		}
		cfg.OrgID = vaultOrg
		cfg.ProjectID = proj
		cfg.Bucket = bucket
		return cfg, "", prep, nil

	case core.StaticStorageExternalS3:
		endpoint := strings.TrimRight(strings.TrimSpace(in.Endpoint), "/")
		u, err := url.Parse(endpoint)
		if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
			return nil, "", nil, invalid("endpoint", "Use an S3 endpoint URL without a path, query, or embedded credentials.")
		}
		if u.Scheme != "https" && !(m.cfg.AllowHTTP && u.Scheme == "http") {
			return nil, "", nil, invalid("endpoint", "External S3 endpoint must use https://.")
		}
		if err := m.checkHost(ctx, u.Hostname()); err != nil {
			return nil, "", nil, invalid("endpoint", "External S3 endpoint is not reachable or resolves to a restricted address.")
		}
		bucket := strings.TrimSpace(in.Bucket)
		if !bucketPattern.MatchString(bucket) {
			return nil, "", nil, invalid("bucket", "Enter a valid S3 bucket name.")
		}
		region := strings.TrimSpace(in.Region)
		if region == "" {
			region = "us-east-1"
		}
		accessKey := strings.TrimSpace(in.AccessKey)
		if accessKey == "" {
			return nil, "", nil, invalid("access_key", "Access key is required.")
		}
		secretKey := in.SecretKey
		var verifySecret string
		if secretKey != "" {
			verifySecret = secretKey
		} else if existing != nil && existing.Backend == core.StaticStorageExternalS3 && len(existing.SecretCipher) > 0 {
			// Require re-entering the secret key whenever endpoint or access key changes (prevents SSRF credential exfiltration).
			if normalizeEndpointKey(endpoint) != normalizeEndpointKey(existing.Endpoint) || accessKey != strings.TrimSpace(existing.AccessKey) {
				return nil, "", nil, invalid("secret_key", "Re-enter the S3 secret key when changing the endpoint or access key.")
			}
			cfg.SecretCipher = existing.SecretCipher
			cfg.SecretNonce = existing.SecretNonce
			cfg.SecretLast4 = existing.SecretLast4
			plain, err := m.openSecret(ctx, orgScope, existing)
			if err != nil {
				return nil, "", nil, invalid("secret_key", "Re-enter the S3 secret key.")
			}
			verifySecret = plain
		} else {
			return nil, "", nil, invalid("secret_key", "Secret key is required.")
		}
		cfg.Endpoint = endpoint
		cfg.Bucket = bucket
		cfg.Region = region
		cfg.AccessKey = accessKey

		cli, err := m.newExternalS3(cfg, verifySecret)
		if err != nil {
			return nil, "", nil, invalid("endpoint", "Invalid external S3 configuration.")
		}
		exists, err := cli.BucketExists(ctx, bucket)
		if err != nil {
			return nil, "", nil, &InputError{Field: "endpoint", Msg: "Could not reach external S3 bucket.", Code: "storage_unreachable"}
		}
		if !exists {
			return nil, "", nil, invalid("bucket", "Bucket does not exist in external S3 storage.")
		}
		return cfg, secretKey, nil, nil
	}
	return nil, "", nil, invalid("backend", "Unsupported backend.")
}

func (m *Manager) openSecret(ctx context.Context, orgScope string, cfg *core.StaticStorageConfig) (string, error) {
	if m.box == nil {
		return "", errors.New("staticstore: secrets box not configured")
	}
	var pt []byte
	var err error
	if orgScope != "" {
		pt, err = m.box.OpenOrgSecret(ctx, orgScope, secretPurpose, secretID, cfg.SecretCipher, cfg.SecretNonce)
	} else {
		pt, err = m.box.OpenSystemSecret(secretPurpose, secretID, cfg.SecretCipher, cfg.SecretNonce)
	}
	if err != nil {
		return "", err
	}
	defer clear(pt)
	return string(pt), nil
}

func (m *Manager) newExternalS3(cfg *core.StaticStorageConfig, secretKey string) (ExternalS3, error) {
	if m.cfg.ExternalS3Factory != nil {
		return m.cfg.ExternalS3Factory(cfg, secretKey)
	}
	u, err := url.Parse(cfg.Endpoint)
	if err != nil || u.Host == "" {
		return nil, invalid("endpoint", "Invalid S3 endpoint.")
	}
	region := cfg.Region
	if region == "" {
		region = "us-east-1"
	}
	// Key cached minio.Client by a SHA-256 fingerprint of endpoint + credentials so plaintext secrets
	// never live as map keys and repeated Put/Open/Delete calls reuse client state and connections.
	fp := externalS3Fingerprint(u.Scheme, u.Host, region, cfg.AccessKey, secretKey)
	m.s3Mu.RLock()
	cli := m.s3Clients[fp]
	m.s3Mu.RUnlock()
	if cli != nil {
		return &minioExternalS3{c: cli}, nil
	}

	cli, err = minio.New(u.Host, &minio.Options{
		Creds:        credentials.NewStaticV4(cfg.AccessKey, secretKey, ""),
		Secure:       u.Scheme == "https",
		Region:       region,
		BucketLookup: minio.BucketLookupPath,
		Transport:    m.transport(),
	})
	if err != nil {
		return nil, err
	}
	m.s3Mu.Lock()
	if m.s3Clients == nil {
		m.s3Clients = make(map[[32]byte]*minio.Client)
	}
	if len(m.s3Clients) >= 64 {
		clear(m.s3Clients)
	}
	m.s3Clients[fp] = cli
	m.s3Mu.Unlock()
	return &minioExternalS3{c: cli}, nil
}

func externalS3Fingerprint(scheme, host, region, accessKey, secretKey string) [32]byte {
	h := sha256.New()
	_, _ = h.Write([]byte(scheme))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(host))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(region))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(accessKey))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(secretKey))
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

type minioExternalS3 struct {
	c *minio.Client
}

func (s *minioExternalS3) BucketExists(ctx context.Context, bucket string) (bool, error) {
	return s.c.BucketExists(ctx, bucket)
}

func (s *minioExternalS3) Put(ctx context.Context, bucket, key string, r io.Reader, size int64) error {
	_, err := s.c.PutObject(ctx, bucket, key, r, size, minio.PutObjectOptions{
		ContentType: "application/vnd.berth.site+zip",
	})
	return err
}

func (s *minioExternalS3) Get(ctx context.Context, bucket, key string) (io.ReadCloser, error) {
	return s.c.GetObject(ctx, bucket, key, minio.GetObjectOptions{})
}

func (s *minioExternalS3) Delete(ctx context.Context, bucket, key string) error {
	err := s.c.RemoveObject(ctx, bucket, key, minio.RemoveObjectOptions{})
	if err != nil && minio.ToErrorResponse(err).Code == "NoSuchKey" {
		return nil
	}
	return err
}

func cleanPrefix(p string) string {
	return strings.Trim(strings.TrimSpace(p), "/")
}

func objectKey(prefix, orgID, bundleID string) string {
	rel := orgID + "/" + bundleID + ".site"
	if prefix != "" {
		return prefix + "/" + rel
	}
	return rel
}

func validateIDs(orgID, bundleID string) error {
	if !safeIDPattern.MatchString(orgID) || !safeIDPattern.MatchString(bundleID) {
		return fmt.Errorf("staticstore: invalid org or bundle id: %w", core.ErrInvalid)
	}
	return nil
}

// DirectUploadTargetForService returns an S3 upload target and sealed bundle location only when
// the service's effective backend resolves to external_s3 (respecting any per-service override).
func (m *Manager) DirectUploadTargetForService(ctx context.Context, orgID, bundleID string, svcStatic *core.StaticConfig) (*agentpb.S3Target, *core.StaticBundleLocation, bool, error) {
	if svcStatic != nil && svcStatic.StorageBackend != "" {
		if svcStatic.StorageBackend != core.StaticStorageExternalS3 {
			return nil, nil, false, nil
		}
		if err := validateIDs(orgID, bundleID); err != nil {
			return nil, nil, false, err
		}
		cfg, secretKey, err := m.resolveExternalS3(ctx, orgID)
		if err != nil {
			return nil, nil, false, invalid("static.storage_backend", "External S3 static storage is not configured for this organization or platform.")
		}
		return m.buildDirectUploadTarget(ctx, orgID, bundleID, cfg, secretKey)
	}
	return m.DirectUploadTarget(ctx, orgID, bundleID)
}

// DirectUploadTarget returns an S3 upload target and sealed bundle location when orgID's effective
// backend is external_s3, letting builders upload directly to external S3 without bouncing through
// the panel.
func (m *Manager) DirectUploadTarget(ctx context.Context, orgID, bundleID string) (*agentpb.S3Target, *core.StaticBundleLocation, bool, error) {
	if err := validateIDs(orgID, bundleID); err != nil {
		return nil, nil, false, err
	}
	cfg, overridden, err := m.OrgConfig(ctx, orgID)
	if err != nil {
		return nil, nil, false, err
	}
	if cfg.Backend != core.StaticStorageExternalS3 {
		return nil, nil, false, nil
	}
	orgScope := ""
	if overridden {
		orgScope = orgID
	}
	secretKey, err := m.openSecret(ctx, orgScope, cfg)
	if err != nil {
		return nil, nil, false, err
	}
	return m.buildDirectUploadTarget(ctx, orgID, bundleID, cfg, secretKey)
}

func (m *Manager) buildDirectUploadTarget(ctx context.Context, orgID, bundleID string, cfg *core.StaticStorageConfig, secretKey string) (*agentpb.S3Target, *core.StaticBundleLocation, bool, error) {
	ct, nonce, err := m.sealExternalS3Binding(ctx, orgID, bundleID, cfg, secretKey)
	if err != nil {
		return nil, nil, false, err
	}
	key := objectKey(cfg.Prefix, orgID, bundleID)
	return &agentpb.S3Target{
			Endpoint:  cfg.Endpoint,
			Bucket:    cfg.Bucket,
			Region:    cfg.Region,
			AccessKey: cfg.AccessKey,
			SecretKey: secretKey,
		}, &core.StaticBundleLocation{
			Backend:    core.StaticStorageExternalS3,
			StorageKey: key,
			MetaCipher: ct,
			MetaNonce:  nonce,
		}, true, nil
}

// DirectFetchTarget returns an S3 target when bundle is stored in external_s3, allowing ingress
// nodes to download directly from external S3 (falling back to panel FetchStaticBundle on failure).
func (m *Manager) DirectFetchTarget(ctx context.Context, bundle *core.StaticBundle) (*agentpb.S3Target, string, bool, error) {
	if bundle == nil || bundle.Backend != core.StaticStorageExternalS3 {
		return nil, "", false, nil
	}
	cfg, secretKey, err := m.resolveBundleExternalS3(ctx, bundle)
	if err != nil {
		return nil, "", false, err
	}
	return &agentpb.S3Target{
		Endpoint:  cfg.Endpoint,
		Bucket:    cfg.Bucket,
		Region:    cfg.Region,
		AccessKey: cfg.AccessKey,
		SecretKey: secretKey,
	}, bundle.StorageKey, true, nil
}

// PutFile persists a validated .site packfile from localPath into orgID's effective backend.
// If expectedSHA256 is non-empty, PutFile verifies the file hash before storing.
func (m *Manager) PutFile(ctx context.Context, orgID, bundleID, localPath, expectedSHA256 string) (*core.StaticBundleLocation, error) {
	return m.PutFileForService(ctx, orgID, "", bundleID, localPath, expectedSHA256, nil, "")
}

// PutFileForService persists a validated .site packfile respecting any per-service storage
// override (such as project-scoped internal_s3) before falling back to org/platform defaults.
// When internal_s3 is used, it ensures project VaultS3 is ready and the target bucket exists.
func (m *Manager) PutFileForService(ctx context.Context, orgID, projectID, bundleID, localPath, expectedSHA256 string, svcStatic *core.StaticConfig, by string) (*core.StaticBundleLocation, error) {
	if err := validateIDs(orgID, bundleID); err != nil {
		return nil, err
	}
	size, sum, err := hashFile(localPath)
	if err != nil {
		return nil, fmt.Errorf("staticstore: hash bundle: %w", err)
	}
	if expectedSHA256 != "" && !strings.EqualFold(sum, expectedSHA256) {
		return nil, fmt.Errorf("staticstore: bundle sha256 mismatch (got %s, want %s): %w", sum, expectedSHA256, core.ErrInvalid)
	}

	var cfg *core.StaticStorageConfig
	var overridden bool
	if svcStatic != nil && svcStatic.StorageBackend != "" {
		switch svcStatic.StorageBackend {
		case core.StaticStorageLocal:
			cfg = &core.StaticStorageConfig{Backend: core.StaticStorageLocal}
		case core.StaticStorageInternalS3:
			bucket := strings.TrimSpace(svcStatic.StorageBucket)
			if bucket == "" {
				bucket = core.DefaultStaticBucket
			}
			if projectID == "" {
				return nil, errors.New("staticstore: project id required for service internal_s3")
			}
			cfg = &core.StaticStorageConfig{
				Backend:   core.StaticStorageInternalS3,
				OrgID:     orgID,
				ProjectID: projectID,
				Bucket:    bucket,
			}
			overridden = true
		case core.StaticStorageExternalS3:
			extCfg, extOverridden, extErr := m.resolveExternalS3Config(ctx, orgID)
			if extErr != nil {
				return nil, invalid("static.storage_backend", "External S3 static storage is not configured for this organization or platform.")
			}
			cfg = extCfg
			overridden = extOverridden
		}
	}
	if cfg == nil {
		cfg, overridden, err = m.OrgConfig(ctx, orgID)
		if err != nil {
			return nil, err
		}
	}
	switch cfg.Backend {
	case core.StaticStorageLocal:
		rel := orgID + "/" + bundleID + ".site"
		dst, err := m.localPath(rel)
		if err != nil {
			return nil, err
		}
		if err := copyFileAtomic(localPath, dst); err != nil {
			return nil, fmt.Errorf("staticstore: write local bundle: %w", err)
		}
		return &core.StaticBundleLocation{
			Backend:    core.StaticStorageLocal,
			StorageKey: rel,
			SizeBytes:  size,
			SHA256:     sum,
		}, nil

	case core.StaticStorageInternalS3:
		if m.internalS3 == nil {
			return nil, errors.New("staticstore: VaultS3 backend not available")
		}
		vaultOrg := cfg.OrgID
		if overridden || vaultOrg == "" {
			vaultOrg = orgID
		}
		// Ensure VaultS3 finished provisioning and the target bucket exists before upload.
		if err := m.internalS3.EnsureStaticBucket(ctx, vaultOrg, cfg.ProjectID, cfg.Bucket, by); err != nil {
			return nil, fmt.Errorf("staticstore: ensure internal_s3 bucket: %w", err)
		}
		f, err := os.Open(localPath)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		key := objectKey(cfg.Prefix, orgID, bundleID)
		if err := m.internalS3.PutStaticObject(ctx, vaultOrg, cfg.ProjectID, cfg.Bucket, key, f, size); err != nil {
			return nil, fmt.Errorf("staticstore: put internal_s3: %w", err)
		}
		// Encode vaultOrg/project/bucket/key so reads/deletes continue working even if settings change later.
		locator := vaultOrg + "/" + cfg.ProjectID + "/" + cfg.Bucket + "/" + key
		return &core.StaticBundleLocation{
			Backend:    core.StaticStorageInternalS3,
			StorageKey: locator,
			SizeBytes:  size,
			SHA256:     sum,
		}, nil

	case core.StaticStorageExternalS3:
		orgScope := ""
		if overridden {
			orgScope = orgID
		}
		secretKey, err := m.openSecret(ctx, orgScope, cfg)
		if err != nil {
			return nil, err
		}
		ct, nonce, err := m.sealExternalS3Binding(ctx, orgID, bundleID, cfg, secretKey)
		if err != nil {
			return nil, err
		}
		cli, err := m.newExternalS3(cfg, secretKey)
		if err != nil {
			return nil, err
		}
		f, err := os.Open(localPath)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		key := objectKey(cfg.Prefix, orgID, bundleID)
		if err := cli.Put(ctx, cfg.Bucket, key, f, size); err != nil {
			return nil, fmt.Errorf("staticstore: put external_s3: %w", err)
		}
		return &core.StaticBundleLocation{
			Backend:    core.StaticStorageExternalS3,
			StorageKey: key,
			MetaCipher: ct,
			MetaNonce:  nonce,
			SizeBytes:  size,
			SHA256:     sum,
		}, nil
	}
	return nil, fmt.Errorf("staticstore: unsupported backend %q", cfg.Backend)
}

// Open streams a persisted .site packfile from whichever backend recorded it.
func (m *Manager) Open(ctx context.Context, bundle *core.StaticBundle) (io.ReadCloser, error) {
	if bundle == nil {
		return nil, core.ErrNotFound
	}
	switch bundle.Backend {
	case core.StaticStorageLocal, "":
		p, err := m.localPath(bundle.StorageKey)
		if err != nil {
			return nil, err
		}
		f, err := os.Open(p)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, core.ErrNotFound
		}
		return f, err

	case core.StaticStorageInternalS3:
		if m.internalS3 == nil {
			return nil, errors.New("staticstore: VaultS3 backend not available")
		}
		vaultOrg, proj, bucket, key, err := parseInternalS3Locator(bundle.StorageKey)
		if err != nil {
			return nil, err
		}
		return m.internalS3.OpenStaticObject(ctx, vaultOrg, proj, bucket, key)

	case core.StaticStorageExternalS3:
		cfg, secretKey, err := m.resolveBundleExternalS3(ctx, bundle)
		if err != nil {
			return nil, err
		}
		cli, err := m.newExternalS3(cfg, secretKey)
		if err != nil {
			return nil, err
		}
		return cli.Get(ctx, cfg.Bucket, bundle.StorageKey)
	}
	return nil, fmt.Errorf("staticstore: unsupported backend %q", bundle.Backend)
}

// Delete removes a persisted .site packfile from its storage backend (idempotent if already gone).
func (m *Manager) Delete(ctx context.Context, bundle *core.StaticBundle) error {
	if bundle == nil || bundle.StorageKey == "" {
		return nil
	}
	switch bundle.Backend {
	case core.StaticStorageLocal, "":
		p, err := m.localPath(bundle.StorageKey)
		if err != nil {
			return err
		}
		err = os.Remove(p)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err

	case core.StaticStorageInternalS3:
		if m.internalS3 == nil {
			return nil
		}
		vaultOrg, proj, bucket, key, err := parseInternalS3Locator(bundle.StorageKey)
		if err != nil {
			return err
		}
		return m.internalS3.DeleteStaticObject(ctx, vaultOrg, proj, bucket, key)

	case core.StaticStorageExternalS3:
		cfg, secretKey, err := m.resolveBundleExternalS3(ctx, bundle)
		if err != nil {
			return err
		}
		cli, err := m.newExternalS3(cfg, secretKey)
		if err != nil {
			return err
		}
		return cli.Delete(ctx, cfg.Bucket, bundle.StorageKey)
	}
	return nil
}

func (m *Manager) sealExternalS3Binding(ctx context.Context, orgID, bundleID string, cfg *core.StaticStorageConfig, secretKey string) (ct, nonce []byte, err error) {
	if m.box == nil {
		return nil, nil, errors.New("staticstore: secrets box not configured")
	}
	region := cfg.Region
	if region == "" {
		region = "us-east-1"
	}
	raw, err := json.Marshal(externalS3Binding{
		Endpoint:  cfg.Endpoint,
		Bucket:    cfg.Bucket,
		Region:    region,
		AccessKey: cfg.AccessKey,
		SecretKey: secretKey,
	})
	if err != nil {
		return nil, nil, err
	}
	defer clear(raw)
	return m.box.SealOrgSecret(ctx, orgID, bundleSecretPurpose, bundleID, raw)
}

func (m *Manager) resolveBundleExternalS3(ctx context.Context, bundle *core.StaticBundle) (*core.StaticStorageConfig, string, error) {
	if len(bundle.StorageMetaCipher) > 0 {
		if m.box == nil {
			return nil, "", errors.New("staticstore: secrets box not configured")
		}
		pt, err := m.box.OpenOrgSecret(ctx, bundle.OrgID, bundleSecretPurpose, bundle.DeploymentID, bundle.StorageMetaCipher, bundle.StorageMetaNonce)
		if err != nil {
			return nil, "", fmt.Errorf("staticstore: open bundle storage binding: %w", err)
		}
		defer clear(pt)
		var b externalS3Binding
		if err := json.Unmarshal(pt, &b); err != nil {
			return nil, "", fmt.Errorf("staticstore: decode bundle storage binding: %w", err)
		}
		if b.Endpoint == "" || b.Bucket == "" || b.AccessKey == "" || b.SecretKey == "" {
			return nil, "", errors.New("staticstore: incomplete bundle storage binding")
		}
		region := b.Region
		if region == "" {
			region = "us-east-1"
		}
		return &core.StaticStorageConfig{
			Backend:   core.StaticStorageExternalS3,
			Endpoint:  b.Endpoint,
			Bucket:    b.Bucket,
			Region:    region,
			AccessKey: b.AccessKey,
		}, b.SecretKey, nil
	}
	// Fallback for legacy bundles persisted before per-bundle storage bindings were recorded.
	return m.resolveExternalS3(ctx, bundle.OrgID)
}

func (m *Manager) resolveExternalS3Config(ctx context.Context, orgID string) (*core.StaticStorageConfig, bool, error) {
	if oc, err := m.store.Org(orgID).OrgStaticStorage(ctx); err == nil && oc.Backend == core.StaticStorageExternalS3 {
		return oc, true, nil
	}
	pc, err := m.PlatformConfig(ctx)
	if err != nil {
		return nil, false, err
	}
	if pc.Backend != core.StaticStorageExternalS3 {
		return nil, false, errors.New("staticstore: external_s3 is not configured")
	}
	return pc, false, nil
}

func (m *Manager) resolveExternalS3(ctx context.Context, orgID string) (*core.StaticStorageConfig, string, error) {
	cfg, overridden, err := m.resolveExternalS3Config(ctx, orgID)
	if err != nil {
		return nil, "", err
	}
	orgScope := ""
	if overridden {
		orgScope = orgID
	}
	sec, err := m.openSecret(ctx, orgScope, cfg)
	return cfg, sec, err
}

func normalizeEndpointKey(raw string) string {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(raw), "/"))
	if err != nil {
		return strings.ToLower(strings.TrimSpace(raw))
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		return scheme + "://" + host + ":" + port
	}
	return scheme + "://" + host
}

func parseInternalS3Locator(locator string) (vaultOrg, projectID, bucket, key string, err error) {
	parts := strings.SplitN(locator, "/", 4)
	if len(parts) != 4 || parts[0] == "" || parts[1] == "" || parts[2] == "" || parts[3] == "" {
		return "", "", "", "", fmt.Errorf("staticstore: malformed internal_s3 storage key")
	}
	return parts[0], parts[1], parts[2], parts[3], nil
}

func (m *Manager) localPath(rel string) (string, error) {
	if m.cfg.DataDir == "" {
		return "", errors.New("staticstore: data dir not configured")
	}
	cleaned := filepath.Clean(filepath.FromSlash(rel))
	if cleaned == "." || cleaned == ".." || filepath.IsAbs(cleaned) || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("staticstore: invalid local storage path: %w", core.ErrInvalid)
	}
	root := m.localRoot()
	full := filepath.Join(root, cleaned)
	relCheck, err := filepath.Rel(root, full)
	if err != nil || strings.HasPrefix(relCheck, "..") {
		return "", fmt.Errorf("staticstore: path escapes root: %w", core.ErrInvalid)
	}
	return full, nil
}

func hashFile(path string) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

func copyFileAtomic(src, dst string) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	// Same-filesystem fast path: hard-link src to a private temp entry and atomically
	// rename into dst without copying bundle bytes. Falls back to full copy on EXDEV
	// or filesystems without hard-link support.
	if fi, err := os.Lstat(src); err == nil && fi.Mode().IsRegular() {
		var rnd [8]byte
		if _, rerr := rand.Read(rnd[:]); rerr == nil {
			linkTmp := filepath.Join(dir, ".bundle-link-"+hex.EncodeToString(rnd[:])+".tmp")
			if err := os.Link(src, linkTmp); err == nil {
				if err := os.Chmod(linkTmp, 0o600); err != nil {
					_ = os.Remove(linkTmp)
				} else if err := os.Rename(linkTmp, dst); err == nil {
					// rename keeps the old name when dst already is this inode.
					_ = os.Remove(linkTmp)
					return nil
				} else {
					_ = os.Remove(linkTmp)
				}
			}
		}
	}

	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp, err := os.CreateTemp(dir, ".bundle-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	ok = true
	return nil
}
