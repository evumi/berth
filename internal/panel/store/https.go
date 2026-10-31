package store

import (
	"context"
	"time"
)

// HTTPSConfig is internal storage, never an HTTP response. Provider credentials are sealed.
// Version provides compare-and-swap updates so issuance cannot overwrite a credential edit.
// In org scope (OrgHTTPS), ProjectID is empty. In project scope (ProjectHTTPS), ProjectID is set.
type HTTPSConfig struct {
	DefaultProviderID string
	DBCertificate     bool
	OrgID             string
	ProjectID         string // empty for org scope; set for project scope (backward compat, T1 only)
	Version           int64
	Providers         []DNSProvider
	Requests          []CertificateRequest
}
type DNSProvider struct {
	ID              string
	Name            string
	Kind            string
	Cipher          []byte
	Nonce           []byte
	UpdatedAt       time.Time
	LegacyProjectID string    `json:"legacy_project_id,omitempty"`
	SharedOrgIDs    []string  `json:"shared_org_ids,omitempty"`
	Zones           []string  `json:"zones,omitempty"`
	ZonesAt         time.Time `json:"zones_at,omitempty"`
}
type CertificateRequest struct {
	ID         string
	ProviderID string
	Name       string
	Status     string
	Error      string
	Attempts   int
	RetryAt    time.Time
	UpdatedAt  time.Time
	ProjectID  string `json:"project_id,omitempty"`
}
type HTTPSStore interface {
	// Org-scoped HTTPS config (new in T1)
	OrgHTTPS(context.Context) (*HTTPSConfig, error)
	PutOrgHTTPS(context.Context, *HTTPSConfig) error
	// Project-scoped HTTPS config (deprecated, for backward compat; will be removed in T2)
	ProjectHTTPS(context.Context, string) (*HTTPSConfig, error)
	PutProjectHTTPS(context.Context, *HTTPSConfig) error
}
