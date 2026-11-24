package core

import "fmt"

// EdgeCachePlatform is the platform setting of the edge response cache (docs/EDGE-CACHE.md),
// stored under the system setting "edge_cache" and pushed to ingress agents in
// ApplyRoutes.edge.cache.
type EdgeCachePlatform struct {
	Enabled     bool `json:"enabled"`
	MemoryMB    int  `json:"memory_mb"`
	DiskMB      int  `json:"disk_mb"` // 0: no disk tier
	MaxObjectMB int  `json:"max_object_mb"`
}

func DefaultEdgeCachePlatform() EdgeCachePlatform {
	return EdgeCachePlatform{Enabled: true, MemoryMB: 256, DiskMB: 2048, MaxObjectMB: 8}
}

func (p EdgeCachePlatform) Validate() error {
	if p.MemoryMB < 16 || p.MemoryMB > 65536 {
		return fmt.Errorf("invalid edge cache memory_mb: %w", ErrInvalid)
	}
	if p.DiskMB < 0 || p.DiskMB > 1<<20 {
		return fmt.Errorf("invalid edge cache disk_mb: %w", ErrInvalid)
	}
	if p.MaxObjectMB < 1 || p.MaxObjectMB > 256 {
		return fmt.Errorf("invalid edge cache max_object_mb: %w", ErrInvalid)
	}
	return nil
}

// ServiceEdgeCache is a service's cache setting: Off keeps its hostnames out of the edge cache.
type ServiceEdgeCache struct {
	Off bool `json:"off"`
}

// Storage bucket cache modes (docs/EDGE-CACHE.md "Storage hosts").
const (
	StorageCacheTTL        = "ttl"        // objects without a Cache-Control of their own get ttl + stale-while-revalidate
	StorageCacheRevalidate = "revalidate" // stored, revalidated with the object's ETag on every request
	StorageCacheOff        = "off"        // the storage host is proxied without a cache
)

// StorageBucketCache is a public bucket's CDN cache setting, kept with the bucket in the
// project's storage document (no migration: a bucket without it has the default). It only
// fills in what an object leaves unsaid; an object's own Cache-Control always wins.
type StorageBucketCache struct {
	Mode        string `json:"mode"`
	TTLSeconds  int    `json:"ttl_seconds"`
	SWRSeconds  int    `json:"swr_seconds"`
	MaxObjectMB int    `json:"max_object_mb"`
}

// DefaultStorageBucketCache is a new public bucket's setting: 60 s fresh, 300 s stale-while-
// revalidate, objects up to 8 MiB.
func DefaultStorageBucketCache() StorageBucketCache {
	return StorageBucketCache{Mode: StorageCacheTTL, TTLSeconds: 60, SWRSeconds: 300, MaxObjectMB: 8}
}

const storageCacheMaxSeconds = 365 * 24 * 3600

func (c StorageBucketCache) Validate() error {
	switch c.Mode {
	case StorageCacheTTL, StorageCacheRevalidate, StorageCacheOff:
	default:
		return fmt.Errorf("invalid storage cache mode (ttl, revalidate or off): %w", ErrInvalid)
	}
	if c.TTLSeconds < 0 || c.TTLSeconds > storageCacheMaxSeconds {
		return fmt.Errorf("invalid storage cache ttl_seconds: %w", ErrInvalid)
	}
	if c.SWRSeconds < 0 || c.SWRSeconds > storageCacheMaxSeconds {
		return fmt.Errorf("invalid storage cache swr_seconds: %w", ErrInvalid)
	}
	if c.MaxObjectMB < 1 || c.MaxObjectMB > 256 {
		return fmt.Errorf("invalid storage cache max_object_mb (1 to 256): %w", ErrInvalid)
	}
	return nil
}

// StorageEdgeHost is a public bucket's download domain as the ingress edge serves it
// (EdgeHost.storage). Only buckets that are public right now have one.
type StorageEdgeHost struct {
	Bucket string
	// Prefix limits the host to the keys under it ("" or ending in "/").
	Prefix string
	Cache  StorageBucketCache
	// Generation names the bucket's public configuration (visibility, CORS, cache settings).
	// It is the host's pseudo deployment id and so part of the cache key: unlike the storage
	// service's own deployment it does not change when a member is upgraded or moved, and it
	// does change, dropping every cached object, when the configuration does.
	Generation string
}
