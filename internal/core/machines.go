package core

import "time"

// CloudProviderKind names a cloud infrastructure driver registered in internal/panel/cloudprov.
type CloudProviderKind string

const (
	CloudProviderGCP     CloudProviderKind = "gcp"
	CloudProviderVultr   CloudProviderKind = "vultr"
	CloudProviderAWS     CloudProviderKind = "aws"
	CloudProviderHetzner CloudProviderKind = "hetzner"
	CloudProviderOCI     CloudProviderKind = "oci"
	CloudProviderFake    CloudProviderKind = "fake"
)

// BootstrapMode decides whether a cloud VM joins the Berth cluster or runs completely isolated.
type BootstrapMode string

const (
	// BootstrapBerthNode installs/enrolls berth-agent as an ephemeral node in the Berth cluster.
	BootstrapBerthNode BootstrapMode = "berth_node"
	// BootstrapStandaloneRunner runs an isolated GitHub Actions VM without berth-agent or mesh access.
	BootstrapStandaloneRunner BootstrapMode = "standalone_runner"
)

// BillingUnit controls idle reclamation timing to match how the cloud provider bills instances.
type BillingUnit string

const (
	BillingSecond BillingUnit = "second" // GCP, AWS EC2 Linux
	BillingHour   BillingUnit = "hour"   // Vultr, Hetzner
)

// ReusePolicy governs whether a standalone runner VM is destroyed immediately after one job
// or may be wiped and reused within its paid billing hour for the same organization's private repos.
type ReusePolicy string

const (
	ReuseEphemeralVM   ReusePolicy = "ephemeral_vm"
	ReuseSameOrgHourly ReusePolicy = "same_org_hourly"
)

// MachineState tracks a cloud VM through its durable Intent-First lifecycle.
type MachineState string

const (
	MachineIntent   MachineState = "intent"
	MachineCreating MachineState = "creating"
	MachineBooting  MachineState = "booting"
	MachineReady    MachineState = "ready"
	MachineDraining MachineState = "draining"
	MachineDeleting MachineState = "deleting"
	MachineDeleted  MachineState = "deleted"
	MachineFailed   MachineState = "failed"
)

// IsTerminal reports whether the machine no longer holds cloud compute.
func (s MachineState) IsTerminal() bool {
	return s == MachineDeleted || s == MachineFailed
}

// CloudProvider is a platform-level cloud account configuration. Credentials are sealed with
// secrets.Box (SealSystemSecret) and never serialized into HTTP responses.
type CloudProvider struct {
	ID                    string            `json:"id"`
	Name                  string            `json:"name"`
	Kind                  CloudProviderKind `json:"kind"`
	ConfigJSON            string            `json:"config_json,omitempty"` // non-secret provider defaults (project_id, etc.)
	CredentialsCiphertext []byte            `json:"-"`
	CredentialsNonce      []byte            `json:"-"`
	CredentialsLast4      string            `json:"credentials_last4"`
	MaxInstances          int               `json:"max_instances"`
	MaxCreatesPerHour     int               `json:"max_creates_per_hour"`
	Enabled               bool              `json:"enabled"`
	LastValidatedAt       time.Time         `json:"last_validated_at,omitzero"`
	LastError             string            `json:"last_error,omitempty"`
	CreatedAt             time.Time         `json:"created_at"`
	UpdatedAt             time.Time         `json:"updated_at"`
}

// MachinePoolRoles lists which Berth workloads may acquire machines from a pool.
type MachinePoolRoles struct {
	Worker  bool `json:"worker"`
	Builder bool `json:"builder"`
	Runner  bool `json:"runner"`
	Sandbox bool `json:"sandbox"`
}

// MachinePool defines a homogeneous template and scaling policy for elastic cloud machines.
type MachinePool struct {
	ID                 string           `json:"id"`
	Name               string           `json:"name"`
	ProviderID         string           `json:"provider_id"`
	BootstrapMode      BootstrapMode    `json:"bootstrap_mode"`
	Roles              MachinePoolRoles `json:"roles"`
	Region             string           `json:"region"`
	Arch               string           `json:"arch"` // "amd64" | "arm64"
	InstanceType       string           `json:"instance_type"`
	ImageRef           string           `json:"image_ref"` // golden image / snapshot / OS ID
	Spot               bool             `json:"spot"`
	BillingUnit        BillingUnit      `json:"billing_unit"`
	CostTier           int              `json:"cost_tier"` // higher than static free nodes (0)
	HourlyCostCents    int              `json:"hourly_cost_cents"`
	MinInstances       int              `json:"min_instances"`
	MaxInstances       int              `json:"max_instances"`
	IdleTTLSeconds     int              `json:"idle_ttl_seconds"`
	MaxLifetimeSeconds int              `json:"max_lifetime_seconds"`
	BootTimeoutSeconds int              `json:"boot_timeout_seconds"`
	ReusePolicy        ReusePolicy      `json:"reuse_policy"`
	ProviderConfigJSON string           `json:"provider_config_json,omitempty"` // zone, network, ssh_key_ids, etc.
	Enabled            bool             `json:"enabled"`
	CreatedAt          time.Time        `json:"created_at"`
	UpdatedAt          time.Time        `json:"updated_at"`
}

// MachineInstance is one concrete cloud VM created and tracked by internal/panel/machines.
type MachineInstance struct {
	ID                 string        `json:"id"`
	PoolID             string        `json:"pool_id"`
	ProviderID         string        `json:"provider_id"`
	ProviderInstanceID string        `json:"provider_instance_id,omitempty"`
	NodeID             string        `json:"node_id,omitempty"`
	Name               string        `json:"name"`
	Region             string        `json:"region"`
	Arch               string        `json:"arch"`
	PublicIP           string        `json:"public_ip,omitempty"`
	State              MachineState  `json:"state"`
	BootstrapMode      BootstrapMode `json:"bootstrap_mode"`
	ReusePolicy        ReusePolicy   `json:"reuse_policy"`
	// BoundOrgID locks a same_org_hourly standalone runner VM to a single organization for its entire life.
	BoundOrgID         string    `json:"bound_org_id,omitempty"`
	BootstrapTokenHash []byte    `json:"-"`
	BootstrapExpiresAt time.Time `json:"-"`
	BootstrapUsedAt    time.Time `json:"-"`
	// RunnerTokenHash authenticates standalone runner callbacks (claim/complete) for this VM only.
	RunnerTokenHash []byte    `json:"-"`
	HourlyCostCents int       `json:"hourly_cost_cents"`
	JobsCompleted   int       `json:"jobs_completed"`
	CreatedAt       time.Time `json:"created_at"`
	ReadyAt         time.Time `json:"ready_at,omitzero"`
	LastActiveAt    time.Time `json:"last_active_at,omitzero"`
	ExpiresAt       time.Time `json:"expires_at,omitzero"`
	DeletedAt       time.Time `json:"deleted_at,omitzero"`
	LastError       string    `json:"last_error,omitempty"`
}

// MachineLease records a workload's active hold on either a static node or an elastic cloud machine.
type MachineLease struct {
	ID          string    `json:"id"`
	MachineID   string    `json:"machine_id,omitempty"`
	NodeID      string    `json:"node_id,omitempty"`
	PoolID      string    `json:"pool_id,omitempty"`
	Consumer    string    `json:"consumer"` // "builder" | "worker" | "github_runner" | "sandbox"
	ConsumerRef string    `json:"consumer_ref"`
	OrgID       string    `json:"org_id,omitempty"`
	AcquiredAt  time.Time `json:"acquired_at"`
	ExpiresAt   time.Time `json:"expires_at"`
	ReleasedAt  time.Time `json:"released_at,omitzero"`
	Outcome     string    `json:"outcome,omitempty"`
}

// CloudKillSwitch pauses all automatic cloud provisioning when tripped.
type CloudKillSwitch struct {
	Paused    bool      `json:"paused"`
	Reason    string    `json:"reason,omitempty"`
	UpdatedBy string    `json:"updated_by,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitzero"`
}
