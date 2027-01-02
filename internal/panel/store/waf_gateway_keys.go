package store

import (
	"context"
	"time"
)

// WAFGatewayKey is a sealed key of a service's trusted gateway (envsecrets.NewGatewayKey).
type WAFGatewayKey struct {
	ID            string
	OrgID         string
	ProjectID     string
	EnvironmentID string
	ServiceID     string
	Cipher, Nonce []byte
	CreatedBy     string // user ID
	CreatedAt     time.Time
}

// WAFGatewayKeyStore is the org-scoped part (embedded in OrgStore).
type WAFGatewayKeyStore interface {
	// WAFGatewayKeys lists the keys of every service and environment of a project, newest first.
	WAFGatewayKeys(ctx context.Context, projectID string) ([]WAFGatewayKey, error)
	// CreateWAFGatewayKey stores k for its service and environment, which must be of one project.
	// The pair holds core.WAFMaxGatewayKeys; one more is core.ErrConflict.
	CreateWAFGatewayKey(ctx context.Context, k *WAFGatewayKey) error
	// DeleteWAFGatewayKey deletes a key of the project and returns what it was.
	DeleteWAFGatewayKey(ctx context.Context, projectID, id string) (*WAFGatewayKey, error)
}
