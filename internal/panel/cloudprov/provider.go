// Package cloudprov defines the pluggable cloud VM provider interface used by
// internal/panel/machines. Any cloud (GCP, Vultr, AWS, Hetzner, OCI, Proxmox, ...)
// integrates by implementing Provider and registering a Factory in Registry.
package cloudprov

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
)

var (
	ErrNotFound            = errors.New("cloudprov: instance not found")
	ErrInvalidCredentials  = errors.New("cloudprov: invalid credentials")
	ErrQuotaExceeded       = errors.New("cloudprov: cloud provider quota exceeded")
	ErrUnsupportedProvider = errors.New("cloudprov: unsupported provider kind")
)

// Capabilities declares provider billing semantics and feature support so the
// lifecycle manager can tailor cooldown, spot, and tag reconciliation automatically.
type Capabilities struct {
	BillingUnit        core.BillingUnit `json:"billing_unit"`
	MinBillableSeconds int              `json:"min_billable_seconds"`
	SupportsSpot       bool             `json:"supports_spot"`
	SupportsLabels     bool             `json:"supports_labels"`
	SupportsUserData   bool             `json:"supports_user_data"`
	SupportsNestedVirt bool             `json:"supports_nested_virt"`
}

// CreateInstanceRequest describes one cloud VM to provision.
type CreateInstanceRequest struct {
	Name           string            // unique DNS-safe instance name
	Region         string            // cloud region (e.g. us-central1, ewr)
	Zone           string            // optional zone override (e.g. us-central1-a)
	Arch           string            // "amd64" | "arm64"
	InstanceType   string            // cloud plan / machine type
	ImageRef       string            // custom golden image, snapshot, or OS ref
	Spot           bool              // request preemptible/spot pricing when supported
	UserData       string            // cloud-init / startup-script (never contains long-lived secrets)
	Labels         map[string]string // Berth tracking labels (berth-panel, berth-machine, berth-pool)
	ProviderConfig map[string]any    // optional pool-level provider-specific parameters
}

// Instance is a normalized snapshot of a VM reported by a cloud provider.
type Instance struct {
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	Region    string            `json:"region"`
	Zone      string            `json:"zone,omitempty"`
	State     string            `json:"state"` // provider-normalized: creating | running | stopping | stopped | terminated
	PublicIP  string            `json:"public_ip,omitempty"`
	PrivateIP string            `json:"private_ip,omitempty"`
	Labels    map[string]string `json:"labels,omitempty"`
	CreatedAt time.Time         `json:"created_at,omitempty"`
}

// RegionOption describes a provider region for UI catalog selection.
type RegionOption struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// InstanceTypeOption describes a provider VM size/plan for UI catalog selection.
type InstanceTypeOption struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	VCPUs           int    `json:"vcpus"`
	MemoryMB        int    `json:"memory_mb"`
	Arch            string `json:"arch,omitempty"`
	HourlyCostCents int    `json:"hourly_cost_cents,omitempty"`
}

// Provider is the cloud-agnostic VM lifecycle driver contract.
type Provider interface {
	Kind() core.CloudProviderKind
	Capabilities() Capabilities

	Validate(ctx context.Context) error
	CreateInstance(ctx context.Context, req CreateInstanceRequest) (Instance, error)
	GetInstance(ctx context.Context, providerInstanceID string) (Instance, error)
	ListInstances(ctx context.Context, labels map[string]string) ([]Instance, error)
	DeleteInstance(ctx context.Context, providerInstanceID string) error

	ListRegions(ctx context.Context) ([]RegionOption, error)
	ListInstanceTypes(ctx context.Context, region string) ([]InstanceTypeOption, error)
}

// RegionalLister is optionally implemented by providers whose ListInstances API is
// region-scoped (such as AWS EC2 and OCI) so orphan reconciliation can scan every
// region configured across active pools.
type RegionalLister interface {
	ListInstancesInRegion(ctx context.Context, region string, labels map[string]string) ([]Instance, error)
}

// Factory constructs a Provider from non-secret JSON config, decrypted credential bytes, and an HTTP client.
type Factory func(configJSON string, credentials []byte, httpClient *http.Client) (Provider, error)

// Registry maps CloudProviderKind values to Provider factories.
type Registry struct {
	mu        sync.RWMutex
	factories map[core.CloudProviderKind]Factory
}

// NewRegistry returns an empty provider registry.
func NewRegistry() *Registry {
	return &Registry{factories: map[core.CloudProviderKind]Factory{}}
}

// Register adds or replaces a provider factory for kind.
func (r *Registry) Register(kind core.CloudProviderKind, f Factory) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.factories[kind] = f
}

// Build instantiates a registered provider.
func (r *Registry) Build(kind core.CloudProviderKind, configJSON string, credentials []byte, httpClient *http.Client) (Provider, error) {
	r.mu.RLock()
	f, ok := r.factories[kind]
	r.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedProvider, kind)
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return f(configJSON, credentials, httpClient)
}

// Kinds returns all registered provider kinds.
func (r *Registry) Kinds() []core.CloudProviderKind {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]core.CloudProviderKind, 0, len(r.factories))
	for k := range r.factories {
		out = append(out, k)
	}
	return out
}

// Last4 returns the last 4 printable characters of a credential or primary identifier for safe display (Rule 3).
func Last4(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "{") {
		var m map[string]any
		if json.Unmarshal([]byte(s), &m) == nil {
			for _, k := range []string{"api_key", "api_token", "token", "access_key_id", "fingerprint", "client_email"} {
				if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
					s = strings.TrimSpace(v)
					break
				}
			}
		}
	}
	n := len(s)
	if n == 0 {
		return ""
	}
	if n <= 4 {
		return "****"
	}
	return s[n-4:]
}
