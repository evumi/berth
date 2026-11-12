package core

import "slices"

import "fmt"

// MaxDeploymentRegions bounds Service.DeploymentRegions.
const MaxDeploymentRegions = 16

// RegionError names the offending entry of a deployment region list.
type RegionError struct {
	Index int // -1: the list as a whole
	Msg   string
}

func (e *RegionError) Error() string { return e.Msg }
func (e *RegionError) Unwrap() error { return ErrInvalid }

// NormalizeDeploymentRegions validates a deployment region list and drops repeats, keeping the
// first occurrence and the order. nil becomes an empty list. Existence is the caller's check.
func NormalizeDeploymentRegions(in []string) ([]string, error) {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for i, r := range in {
		if r == "" || !ValidRegion(r) {
			return nil, &RegionError{Index: i, Msg: fmt.Sprintf("%q is not a region: use a lowercase region such as hk, sg or us-west (max 32 characters)", r)}
		}
		if seen[r] {
			continue
		}
		seen[r] = true
		out = append(out, r)
	}
	if len(out) > MaxDeploymentRegions {
		return nil, &RegionError{Index: -1, Msg: fmt.Sprintf("at most %d deployment regions", MaxDeploymentRegions)}
	}
	return out, nil
}

// InRegions reports whether a node with region may run work restricted to regions. An empty
// list (Auto) allows every node; a node without a region is never in a non-empty list.
func InRegions(region string, regions []string) bool {
	if len(regions) == 0 {
		return true
	}
	if slices.Contains(regions, region) {
		return region != ""
	}
	return false
}

// ArchMismatch reports whether an image built for imageArch cannot run on a node of nodeArch
// (GOARCH names: amd64, arm64). Either side unknown ("": a registry image, assumed multi-arch,
// or an older agent) is no mismatch.
func ArchMismatch(imageArch, nodeArch string) bool {
	return imageArch != "" && nodeArch != "" && imageArch != nodeArch
}
