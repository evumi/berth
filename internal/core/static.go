package core

import (
	"encoding/json"
	"time"
)

const (
	TriggerStaticUpload = "upload"
	TriggerStaticCLI    = "cli"
	TriggerStaticMCP    = "mcp"
	MaxStaticTTL        = 365 * 24 * time.Hour
)

// IsUploadStatic includes sites created before direct uploads had their own source type.
func (s *Service) IsUploadStatic() bool {
	return s.Kind == ServiceKindStatic && (s.Source.Type == SourceStatic || s.Source.Type == SourceGit && s.Source.RepoURL == "")
}

func (s *Service) StaticExpired(now time.Time) bool {
	return s.Kind == ServiceKindStatic && s.Static != nil && s.Static.ExpiresAt != nil && !s.Static.ExpiresAt.After(now)
}

// DefaultMaxStaticSites bounds zero-container services independently of compute.
const DefaultMaxStaticSites = 100

// DefaultMaxStaticMB is the platform default static site storage quota per org (1024 MiB).
const DefaultMaxStaticMB = 1024

// DefaultStaticRetainCount is how many live/superseded .site bundles are retained per (service, env).
const DefaultStaticRetainCount = 5

// DefaultStaticBucket is the default VaultS3 bucket name when binding internal_s3.
const DefaultStaticBucket = "static-sites"

// StaticProxyRoute refers to a sibling HTTP service, never a caller-supplied URL.
type StaticProxyRoute struct {
	Prefix      string `json:"prefix"`
	ServiceID   string `json:"service_id"`
	StripPrefix bool   `json:"strip_prefix,omitempty"`
}

// StaticProxyTarget is checked on save and again at render time. A static
// service cannot target another artifact, a database or a platform endpoint.
func (s *Service) StaticProxyTarget(target *Service) bool {
	return target != nil && target.ID != s.ID && target.OrgID == s.OrgID && target.ProjectID == s.ProjectID &&
		target.Kind == ServiceHTTP && target.Source.Type != SourceDatabase && target.Platform == "" && !target.Deleting
}

// StaticConfig configures a zero-container static site (Kind == ServiceKindStatic).
type StaticConfig struct {
	ArtifactKind      string               `json:"artifact_kind,omitempty"`
	Title             string               `json:"title,omitempty"`
	Description       string               `json:"description,omitempty"`
	Tags              []string             `json:"tags,omitempty"`
	ProxyRoutes       []StaticProxyRoute   `json:"proxy_routes,omitempty"`
	StateEnabled      bool                 `json:"state_enabled,omitempty"`
	StatePublicWrite  bool                 `json:"state_public_write,omitempty"`
	OutputDir         string               `json:"output_dir,omitempty"`
	BuildCommand      []string             `json:"build_command,omitempty"`
	SPAFallback       bool                 `json:"spa_fallback"`
	CleanURLs         bool                 `json:"clean_urls"`
	NotFoundPage      string               `json:"not_found_page"`
	DirectoryListing  bool                 `json:"directory_listing,omitempty"`
	AutoViewer        bool                 `json:"auto_viewer,omitempty"`
	AutoEvumi         *bool                `json:"auto_evumi,omitempty"` // nil follows provider availability and TTL
	ExpiresAt         *time.Time           `json:"expires_at,omitempty"`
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
	if c.ArtifactKind == "" && c.Title == "" && c.Description == "" && len(c.Tags) == 0 && len(c.ProxyRoutes) == 0 && !c.StateEnabled && !c.StatePublicWrite && c.OutputDir == "" && c.NotFoundPage == "" && len(c.BuildCommand) == 0 &&
		!c.SPAFallback && !c.CleanURLs && len(c.Redirects) == 0 && len(c.Headers) == 0 &&
		c.StorageBackend == "" && c.StorageBucket == "" && !c.DirectoryListing && !c.AutoViewer && c.ExpiresAt == nil && c.AutoEvumi == nil {
		aux.SPAFallback = true
		aux.CleanURLs = true
	}
	// JSON decoding reuses slice elements, including nested maps. PATCH
	// replaces supplied rules wholesale, so never decode over existing ones.
	if len(aux.Redirects) != 0 || len(aux.Headers) != 0 || len(aux.Tags) != 0 || len(aux.ProxyRoutes) != 0 {
		var fields struct {
			Tags        json.RawMessage `json:"tags"`
			ProxyRoutes json.RawMessage `json:"proxy_routes"`
			Redirects   json.RawMessage `json:"redirects"`
			Headers     json.RawMessage `json:"headers"`
		}
		if err := json.Unmarshal(data, &fields); err != nil {
			return err
		}
		if fields.Tags != nil {
			aux.Tags = nil
		}
		if fields.ProxyRoutes != nil {
			aux.ProxyRoutes = nil
		}
		if fields.Redirects != nil {
			aux.Redirects = nil
		}
		if fields.Headers != nil {
			aux.Headers = nil
		}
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
	StaticStorageLocal      StaticStorageBackend = "local"
	StaticStorageInternalS3 StaticStorageBackend = "internal_s3"
	StaticStorageExternalS3 StaticStorageBackend = "external_s3"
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
