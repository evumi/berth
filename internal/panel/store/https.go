package store

import (
	"context"
	"time"
)

// HTTPSConfig is internal storage, never an HTTP response. Provider credentials are sealed.
// Version provides compare-and-swap updates so issuance cannot overwrite a credential edit.
type HTTPSConfig struct {
	DefaultProviderID string
	OrgID             string
	ProjectID         string
	Version           int64
	Providers         []DNSProvider
	Requests          []CertificateRequest
}
type DNSProvider struct {
	ID        string
	Name      string
	Kind      string
	Cipher    []byte
	Nonce     []byte
	UpdatedAt time.Time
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
}
type HTTPSStore interface {
	ProjectHTTPS(context.Context, string) (*HTTPSConfig, error)
	PutProjectHTTPS(context.Context, *HTTPSConfig) error
}
