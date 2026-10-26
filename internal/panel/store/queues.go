package store

import (
	"context"
	"time"
)

// Queues and alarms (ARCHITECTURE "Queues and alarms"): definitions per environment and the
// environment's platform secrets. Messages live in the project's Valkey, not here.

// Queue is one queue definition of an environment. The name "_alarms" is the environment's
// alarm target (its consumer and path), stored like a queue.
type Queue struct {
	OrgID             string
	ProjectID         string
	EnvironmentID     string
	Name              string
	Mode              string // push | pull
	ConsumerServiceID string // push; "" when the service was deleted (messages wait)
	Path              string
	MaxBatchSize      int
	MaxBatchTimeout   int // seconds
	Concurrency       int
	MaxAttempts       int
	TimeoutSeconds    int
	RetentionSeconds  int
	CreatedBy         string
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// Environment platform secret purposes.
const (
	// SecretSigning is BERTH_SIGNING_SECRET: the Berth-Signature key of platform deliveries.
	SecretSigning = "signing"
	// SecretQueueKey seals the environment's message payloads in Valkey.
	SecretQueueKey = "queue-key"
)

// EnvSecret is a per-environment secret the platform generates, sealed with the org DEK
// (secrets.Box.SealOrgSecret, purpose "env-"+Purpose, id = environment).
type EnvSecret struct {
	OrgID         string
	ProjectID     string
	EnvironmentID string
	Purpose       string
	Cipher        []byte
	Nonce         []byte
	CreatedAt     time.Time
}

// QueueStore is the org-scoped part (embedded in OrgStore).
type QueueStore interface {
	// Queues lists the environment's queues by name (core.ErrNotFound for an environment that
	// is not this org's).
	Queues(ctx context.Context, environmentID string) ([]Queue, error)
	// ProjectQueues lists the queues of every environment of the project.
	ProjectQueues(ctx context.Context, projectID string) ([]Queue, error)
	Queue(ctx context.Context, environmentID, name string) (*Queue, error)
	// CreateQueue inserts q; core.ErrConflict for a taken name, core.ErrQuotaExceeded when the
	// environment has max queues already, core.ErrNotFound for a consumer service that is not
	// the project's.
	CreateQueue(ctx context.Context, q *Queue, max int) error
	// UpdateQueue replaces the mutable fields (mode, consumer, path, limits).
	UpdateQueue(ctx context.Context, q *Queue) error
	DeleteQueue(ctx context.Context, environmentID, name string) error
	// CopyQueues copies the definitions of one environment into another of the same project
	// that has none (a new preview); it returns how many were copied.
	CopyQueues(ctx context.Context, fromEnvID, toEnvID string, at time.Time) (int, error)
	// DeleteEnvQueues removes every queue definition and platform secret of the environment.
	DeleteEnvQueues(ctx context.Context, environmentID string) error

	// EnvSecret is the environment's secret of that purpose (core.ErrNotFound when none).
	EnvSecret(ctx context.Context, environmentID, purpose string) (*EnvSecret, error)
	// CreateEnvSecret stores s unless one exists; either way it returns the stored one.
	CreateEnvSecret(ctx context.Context, s *EnvSecret) (*EnvSecret, error)
}
