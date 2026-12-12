package store

import (
	"context"
	"time"

	"github.com/evumi/berth/internal/core"
)

// StaticStore is the org-scoped persistence for zero-container static sites.
type StaticStore interface {
	// ExpiredStaticServices includes sites paused manually before their TTL.
	ExpiredStaticServices(ctx context.Context, now time.Time) ([]string, error)
	// MarkStaticExpired records the current deadline once. Call inside the same
	// transaction that rechecks the TTL, pauses, detaches analytics and audits.
	MarkStaticExpired(ctx context.Context, id string, deadline time.Time) (bool, error)
	SetDeploymentStaticBundle(ctx context.Context, id, bundleID, sha256 string, sizeBytes int64, fileCount int, backend core.StaticStorageBackend, storageKey, rulesJSON string) error
	PutStaticBundle(ctx context.Context, b *core.StaticBundle) error
	StaticBundle(ctx context.Context, deploymentID string) (*core.StaticBundle, error)
	// StaticBundles lists persisted .site bundles newest first. Empty serviceID or environmentID
	// omits that filter; both empty returns every bundle of the org.
	StaticBundles(ctx context.Context, serviceID, environmentID string) ([]core.StaticBundle, error)
	DeleteStaticBundle(ctx context.Context, deploymentID string) error
	OrgStaticBytes(ctx context.Context) (int64, error)

	OrgStaticStorage(ctx context.Context) (*core.StaticStorageConfig, error)
	PutOrgStaticStorage(ctx context.Context, c *core.StaticStorageConfig) error
	DeleteOrgStaticStorage(ctx context.Context) error
}

// StaticSystemStore provides cross-org read access for ingress routing and bundle recovery.
type StaticSystemStore interface {
	AllLiveStaticDeployments(ctx context.Context) ([]core.LiveStaticDeployment, error)
	StaticBundleByID(ctx context.Context, bundleID string) (*core.StaticBundle, error)
	AllStaticBundleIDs(ctx context.Context) ([]string, error)
}
