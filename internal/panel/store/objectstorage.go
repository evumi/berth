package store

import (
	"context"
	"time"
)

// ProjectObjectStorage is the versioned document owned by the objectstorage manager.
// Credentials in Data must be sealed with the org key; this is never an API response.
type ProjectObjectStorage struct {
	OrgID     string
	ProjectID string
	Data      []byte
	UpdatedAt time.Time
}

type ObjectStorageStore interface {
	ObjectStorage(context.Context, string) (*ProjectObjectStorage, error)
	PutObjectStorage(context.Context, *ProjectObjectStorage) error
	DeleteObjectStorage(context.Context, string) error
}

type ObjectStorageSystemStore interface {
	// ObjectStorages is for reconciliation only. Requests use the org-scoped methods.
	ObjectStorages(context.Context) ([]ProjectObjectStorage, error)
}
