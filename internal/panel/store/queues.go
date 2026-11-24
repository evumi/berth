package store

import (
	"context"
	"time"
)

// Queues and alarms (ARCHITECTURE "Queues and alarms"): definitions per environment and the
// environment's queue definitions. Messages live in the project's Valkey, not here.

// Queue is one queue definition of an environment. The name "_alarms" is the environment's
// alarm target (its consumer and path), stored like a queue.
type Queue struct {
	BindingServiceIDs []string // injection bindings; independent from the single push consumer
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
	// RouteToConsumers: in a regional project, a send without a region goes to the nearest cell that
	// has a consumer when the sender's own cell has none (moves data across regions; default off).
	RouteToConsumers bool
	CreatedBy        string
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// SecretQueueKey is the platform secret (env_platform_secrets) whose 32 bytes, hex, seal the
// environment's queue payloads in the project's Valkey.
const SecretQueueKey = "QUEUE_MESSAGE_KEY"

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
	// DeleteEnvQueues removes every queue definition of the environment and its queue key.
	DeleteEnvQueues(ctx context.Context, environmentID string) error
}
