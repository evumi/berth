package core

import (
	"fmt"
	"slices"
)

// ValkeyMode is how a project's Valkey (kv, queues, alarms) is laid out across regions
// (docs/proposals/regional-platform-services.md §2.2).
type ValkeyMode string

const (
	// ValkeySingle is one Valkey for the project, whatever regions its members run in (the
	// default; every project that predates regional cells).
	ValkeySingle ValkeyMode = "single"
	// ValkeyRegional is one independent Valkey ("cell") per selected region. The project's
	// original Valkey is the home cell and keeps the alarms; the cells do not replicate.
	ValkeyRegional ValkeyMode = "regional"
)

// Valid reports whether m is a known mode.
func (m ValkeyMode) Valid() bool { return m == ValkeySingle || m == ValkeyRegional }

// MaxValkeyCells bounds the regions of a regional Valkey. Hidden services do not count against
// the tenant quota, so this is the only bound on the resources a project can multiply.
const MaxValkeyCells = 4

// NormalizeValkeyRegions validates the region list of a regional Valkey: well-formed region
// names, repeats dropped (first occurrence and order kept: the order is the fallback order of
// a node whose region has no cell), at least two and at most MaxValkeyCells. Existence of the
// regions is the caller's check.
func NormalizeValkeyRegions(in []string) ([]string, error) {
	out, err := NormalizeDeploymentRegions(in)
	if err != nil {
		return nil, err
	}
	switch {
	case len(out) < 2:
		return nil, &RegionError{Index: -1, Msg: "a regional KV store needs at least two regions; use mode single for one"}
	case len(out) > MaxValkeyCells:
		return nil, &RegionError{Index: -1, Msg: fmt.Sprintf("at most %d regions", MaxValkeyCells)}
	}
	return out, nil
}

// ValkeyCellRegion picks the cell a node uses: the cell in its own region, else the first
// region of order that has a cell (order is the project's region list, home cell included), else
// home. cells lists the regions that have a usable cell.
func ValkeyCellRegion(nodeRegion string, order, cells []string, home string) string {
	if nodeRegion != "" && slices.Contains(cells, nodeRegion) {
		return nodeRegion
	}
	for _, r := range order {
		if slices.Contains(cells, r) {
			return r
		}
	}
	return home
}
