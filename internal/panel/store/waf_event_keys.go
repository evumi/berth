package store

import (
	"context"
	"time"
)

// WAFEventKey is a sealed key of an environment's security events (envsecrets.NewEventKey).
type WAFEventKey struct {
	ID            string
	OrgID         string
	ProjectID     string
	EnvironmentID string
	Cipher, Nonce []byte
	CreatedBy     string // user ID
	CreatedAt     time.Time
}

// WAFEventKeyStore is the org-scoped part (embedded in OrgStore).
type WAFEventKeyStore interface {
	// WAFEventKeys lists the keys of every environment of a project, newest first.
	WAFEventKeys(ctx context.Context, projectID string) ([]WAFEventKey, error)
	// CreateWAFEventKey stores k for its environment, which names the project. An environment
	// holds core.WAFMaxEventKeys; one more is core.ErrConflict.
	CreateWAFEventKey(ctx context.Context, k *WAFEventKey) error
	// DeleteWAFEventKey deletes a key of the project and returns what it was.
	DeleteWAFEventKey(ctx context.Context, projectID, id string) (*WAFEventKey, error)
}
