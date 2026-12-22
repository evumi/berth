package store

import (
	"context"
	"time"

	"github.com/evumi/berth/internal/core"
)

// NodeCompute holds platform-admin compute role and cost metadata that agents never overwrite.
type NodeCompute struct {
	Runner      bool
	DedicatedCI bool
	CostTier    int
}

// MachineSystemStore manages platform-level cloud providers, elastic machine pools,
// VM instances, leases, and bootstrap token exchanges.
type MachineSystemStore interface {
	// Cloud providers (credentials stored sealed via secrets.Box).
	CreateCloudProvider(ctx context.Context, p *core.CloudProvider) error
	UpdateCloudProvider(ctx context.Context, p *core.CloudProvider) error
	UpdateCloudProviderValidation(ctx context.Context, id string, validatedAt time.Time, errMsg string) error
	CloudProvider(ctx context.Context, id string) (*core.CloudProvider, error)
	ListCloudProviders(ctx context.Context) ([]core.CloudProvider, error)
	DeleteCloudProvider(ctx context.Context, id string) error

	// Machine pools.
	CreateMachinePool(ctx context.Context, p *core.MachinePool) error
	UpdateMachinePool(ctx context.Context, p *core.MachinePool) error
	MachinePool(ctx context.Context, id string) (*core.MachinePool, error)
	ListMachinePools(ctx context.Context) ([]core.MachinePool, error)
	DeleteMachinePool(ctx context.Context, id string) error

	// Machine instances (Intent-First durable lifecycle).
	CreateMachine(ctx context.Context, m *core.MachineInstance) error
	Machine(ctx context.Context, id string) (*core.MachineInstance, error)
	MachineByNodeID(ctx context.Context, nodeID string) (*core.MachineInstance, error)
	MachineByProviderID(ctx context.Context, providerID, providerInstanceID string) (*core.MachineInstance, error)
	ListMachines(ctx context.Context, poolID string, includeDeleted bool) ([]core.MachineInstance, error)
	CountActiveMachinesByPool(ctx context.Context, poolID string) (int, error)
	CountActiveMachinesByProvider(ctx context.Context, providerID string) (int, error)
	CountRecentMachinesByProvider(ctx context.Context, providerID string, since time.Time) (int, error)

	// TransitionMachineState updates state and optional provider/node/ip/timestamps/error fields.
	// If expected is non-empty, the update is CAS-guarded and returns core.ErrConflict on mismatch.
	TransitionMachineState(ctx context.Context, id string, expected, next core.MachineState, upd MachineUpdate) error

	// ConsumeBootstrapToken atomically marks a machine's one-time bootstrap token as used if
	// unexpired and unused, returning the machine. Returns core.ErrNotFound otherwise.
	ConsumeBootstrapToken(ctx context.Context, tokenHash []byte, now time.Time) (*core.MachineInstance, error)

	// MachineByRunnerToken looks up an active standalone runner machine by its runner callback token hash.
	MachineByRunnerToken(ctx context.Context, tokenHash []byte) (*core.MachineInstance, error)

	// FindReusableHourlyMachine finds a ready same_org_hourly standalone runner VM bound to orgID
	// (with no active lease and enough remaining time before its hourly billing boundary).
	FindReusableHourlyMachine(ctx context.Context, poolIDs []string, orgID string, now time.Time, minRemaining time.Duration) (*core.MachineInstance, error)

	// Leases.
	CreateMachineLease(ctx context.Context, l *core.MachineLease) error
	MachineLease(ctx context.Context, id string) (*core.MachineLease, error)
	ReleaseMachineLease(ctx context.Context, id, outcome string, at time.Time) error
	ActiveLeasesByMachine(ctx context.Context, machineID string, now time.Time) ([]core.MachineLease, error)
	ActiveLeasesByNode(ctx context.Context, nodeID string, now time.Time) ([]core.MachineLease, error)
	CountActiveLeasesByNode(ctx context.Context, nodeID string, now time.Time) (int, error)
	ExpireStaleLeases(ctx context.Context, now time.Time) (int64, error)
}

// MachineUpdate holds optional fields applied during TransitionMachineState.
type MachineUpdate struct {
	ProviderInstanceID *string
	NodeID             *string
	PublicIP           *string
	BoundOrgID         *string
	ReusePolicy        *core.ReusePolicy
	RunnerTokenHash    []byte
	ReadyAt            *time.Time
	LastActiveAt       *time.Time
	DeletedAt          *time.Time
	LastError          *string
	IncJobsCompleted   bool
}
