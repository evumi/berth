package store

import (
	"context"
	"time"

	"github.com/evumi/berth/internal/core"
)

// WAFIPBlockStore holds the IP blocks of one organization (embedded in OrgStore) or the
// platform's own (SystemStore.PlatformIPBlocks). Neither sees the other's.
type WAFIPBlockStore interface {
	WAFIPBlocks(ctx context.Context, f core.WAFIPBlockFilter) ([]core.WAFIPBlock, error)
	WAFIPBlock(ctx context.Context, id string) (*core.WAFIPBlock, error)
	// CreateWAFIPBlock stores an entry. core.ErrConflict: the same address is in force in the
	// same scope, or there are core.WAFMaxOrgBlocks of them.
	CreateWAFIPBlock(ctx context.Context, b *core.WAFIPBlock) error
	// RemoveWAFIPBlock ends an entry; it stays as history. core.ErrConflict: not in force.
	RemoveWAFIPBlock(ctx context.Context, id, by string, at time.Time) (*core.WAFIPBlock, error)
	AddWAFIPBlockHits(ctx context.Context, id string, n int64, at time.Time) error
	// PruneWAFIPBlocks deletes entries that ended before the cutoff.
	PruneWAFIPBlocks(ctx context.Context, before time.Time) error
}
