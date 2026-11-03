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
