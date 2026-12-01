package core

import (
	"encoding/json"
	"time"
)

// DefaultMaxStaticMB is the platform default static site storage quota per org (1024 MiB).
const DefaultMaxStaticMB = 1024

// DefaultStaticRetainCount is how many live/superseded .site bundles are retained per (service, env).
const DefaultStaticRetainCount = 5

// DefaultStaticBucket is the default VaultS3 bucket name when binding internal_s3.
const DefaultStaticBucket = "static-sites"

// StaticConfig configures a zero-container static site (Kind == ServiceKindStatic).
type StaticConfig struct {
	OutputDir         string               `json:"output_dir,omitempty"`
	BuildCommand      []string             `json:"build_command,omitempty"`
	SPAFallback       bool                 `json:"spa_fallback"`
	CleanURLs         bool                 `json:"clean_urls"`
	NotFoundPage      string               `json:"not_found_page"`
	Redirects         []StaticRedirect     `json:"redirects,omitempty"`
	Headers           []StaticHeader       `json:"headers,omitempty"`
	StorageBackend    StaticStorageBackend `json:"storage_backend,omitempty"`     // "" = inherit org/platform default
	StorageBucket     string               `json:"storage_bucket,omitempty"`      // internal_s3 bucket in service's project
	AutoEnableStorage bool                 `json:"auto_enable_storage,omitempty"` // intent on create/update; not persisted as behavior
}

// DefaultStaticConfig returns a StaticConfig initialized with platform defaults.
// OutputDir is intentionally left empty so repository berth.json static.output_dir
// takes effect unless the service explicitly configures an override (builder falls back to "dist").
func DefaultStaticConfig() *StaticConfig {
	return &StaticConfig{
		SPAFallback:  true,
		CleanURLs:    true,
		NotFoundPage: "/404.html",
	}
}

// UnmarshalJSON defaults SPAFallback and CleanURLs to true when decoding into a zero-value
// StaticConfig (creation / berth.json), while preserving existing field values when merging
// a partial PATCH payload onto an already-populated StaticConfig.
func (c *StaticConfig) UnmarshalJSON(data []byte) error {
	type alias StaticConfig
	aux := alias(*c)
	if c.OutputDir == "" && c.NotFoundPage == "" && len(c.BuildCommand) == 0 &&
		!c.SPAFallback && !c.CleanURLs && len(c.Redirects) == 0 && len(c.Headers) == 0 &&
		c.StorageBackend == "" && c.StorageBucket == "" {
		aux.SPAFallback = true
		aux.CleanURLs = true
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*c = StaticConfig(aux)
	return nil
}

// Defaults fills empty string fields on c with platform defaults.
// OutputDir stays empty when unset so berth.json is not overridden by a default.
func (c *StaticConfig) Defaults() {
	if c.NotFoundPage == "" {
		c.NotFoundPage = "/404.html"
	}
	if c.StorageBackend == StaticStorageInternalS3 && c.StorageBucket == "" {
		c.StorageBucket = DefaultStaticBucket
	}
}

// StaticStoragePrepareResult reports project VaultS3 capability and bucket-binding status
// after configuring internal_s3 static bundle storage.
type StaticStoragePrepareResult struct {
	Status        string `json:"storage_status,omitempty"`
	Enabled       bool   `json:"storage_enabled,omitempty"`
	Bucket        string `json:"bucket,omitempty"`
	BucketBound   bool   `json:"bucket_bound,omitempty"`
	AutoEnabled   bool   `json:"auto_enabled,omitempty"`
	BucketCreated bool   `json:"bucket_created,omitempty"`
	Error         string `json:"storage_error,omitempty"`
}

// StaticRedirect is a declarative redirect or same-site rewrite rule for a static site.
type StaticRedirect struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Status int    `json:"status,omitempty"` // 200, 301, 302 (default), 307, 308, 404
	Force  bool   `json:"force,omitempty"`
}

// StaticHeader attaches custom response headers to paths matching Path.
type StaticHeader struct {
	Path    string            `json:"path"`
	Headers map[string]string `json:"headers"`
}

// StaticStorageBackend selects where canonical .site bundles are stored.
type StaticStorageBackend string

const (
	StaticStorageLocal       StaticStorageBackend = "local"
	StaticStorageInternalS3  StaticStorageBackend = "internal_s3"
	StaticStorageExternalS3  StaticStorageBackend = "external_s3"
)

// ValidStaticStorageBackend reports whether b is a supported static storage backend.
func ValidStaticStorageBackend(b StaticStorageBackend) bool {
	return b == StaticStorageLocal || b == StaticStorageInternalS3 || b == StaticStorageExternalS3
}

// StaticStorageConfig configures where .site bundles are persisted (platform default or org override).
type StaticStorageConfig struct {
	Backend      StaticStorageBackend `json:"backend"`
	OrgID        string               `json:"org_id,omitempty"`     // platform internal_s3: org owning VaultS3 project
	ProjectID    string               `json:"project_id,omitempty"` // internal_s3: project owning VaultS3
	Bucket       string               `json:"bucket,omitempty"`     // internal_s3 / external_s3
	Endpoint     string               `json:"endpoint,omitempty"`   // external_s3
	Region       string               `json:"region,omitempty"`     // external_s3
	Prefix       string               `json:"prefix,omitempty"`     // internal_s3 / external_s3
	AccessKey    string               `json:"access_key,omitempty"` // external_s3
	SecretCipher []byte               `json:"-"`
	SecretNonce  []byte               `json:"-"`
	SecretLast4  string               `json:"secret_last4,omitempty"`
	RetainCount  int                  `json:"retain_count,omitempty"` // 0 = DefaultStaticRetainCount (5)
	UpdatedBy    string               `json:"updated_by,omitempty"`
	UpdatedAt    time.Time            `json:"updated_at,omitzero"`
}

// StaticBundleLocation identifies where a persisted .site packfile lives and, for external_s3,
// carries the AEAD-sealed target snapshot (endpoint, bucket, region, credentials) so existing
// bundles remain readable, direct-fetchable, and deletable after storage settings change.
type StaticBundleLocation struct {
	Backend    StaticStorageBackend
	StorageKey string
	MetaCipher []byte
	MetaNonce  []byte
	SizeBytes  int64
	SHA256     string
}

// StaticBundle records one persisted .site packfile produced by a static deployment.
type StaticBundle struct {
	DeploymentID      string               `json:"deployment_id"`
	OrgID             string               `json:"org_id"`
	ServiceID         string               `json:"service_id"`
	EnvironmentID     string               `json:"environment_id"`
	SHA256            string               `json:"sha256"`
	SizeBytes         int64                `json:"size_bytes"`
	FileCount         int                  `json:"file_count"`
	Backend           StaticStorageBackend `json:"backend"`
	StorageKey        string               `json:"storage_key"`
	StorageMetaCipher []byte               `json:"-"`
	StorageMetaNonce  []byte               `json:"-"`
	CreatedAt         time.Time            `json:"created_at"`
}

// LiveStaticDeployment holds the routing/edge state for one live static service deployment.
type LiveStaticDeployment struct {
	OrgID         string
	ServiceID     string
	EnvironmentID string
	DeploymentID  string
	BundleID      string
	SHA256        string
	SizeBytes     int64
	FileCount     int
	RulesJSON     string
	Static        *StaticConfig
}
