package duckdb

import (
	"slices"
	"strings"

	"github.com/evumi/berth/internal/core"
)

// HandoffHostKey is the variable Evumi advertises in its lease record as its own address, so
// other instances can forward to the holder. Berth always sets it (ValidateLeaseSettings refuses
// a user value): the container's own address belongs to its node's bridge and is unreachable
// from other nodes.
const HandoffHostKey = "EVUMI_HANDOFF_HOST"

// InstanceAliasImages are the Evumi image digests reviewed to accept an instance alias as
// HandoffHostKey (0.2.22 and later). Older releases refuse a hostname there and would not start,
// so they keep advertising their container address. Lease analytics needs the object-storage
// variant: the plain image has no httpfs extension and Evumi never installs one at runtime.
var InstanceAliasImages = []string{
	"ghcr.io/evumi/evumi@sha256:a07686d70576e582cf26980eaaa3658670cf5605804f0629fba5df40ad32184d", // 0.2.22
	"ghcr.io/evumi/evumi@sha256:467cd72c33d4671b55dc1744fcc44138573af4448b617ba466307b3f43909eb4", // 0.2.22-object-storage
	"ghcr.io/evumi/evumi@sha256:910a85413905068a055bcf72780c7d9716fd53dd5b8a2455aa25d869347ba9d2", // 0.2.23
	"ghcr.io/evumi/evumi@sha256:e8bf8f1f290adbb6915fa4e73757bfffdc95c9d7da93b0b271d40cc23c5365af", // 0.2.23-object-storage
}

// PeerAddressed reports whether the instances of svc must reach each other one by one across
// nodes: Evumi lease services, whose non-holders forward to the holder's advertised address.
// The app takes part once it keeps nothing on a volume (it runs on several nodes from then on).
func PeerAddressed(svc *core.Service) bool {
	if svc == nil || !slices.Contains(InstanceAliasImages, svc.Source.Image) {
		return false
	}
	if svc.DuckDB != nil && svc.DuckDB.Handoff == LeaseHandoff {
		return true
	}
	return svc.Integration == "evumi" && len(svc.Volumes) == 0 && !svc.VolumeOverlap
}

// InstanceAlias is the DNS label one instance is dialled by in its environment: a network alias
// of its container on its own node, an env proxy alias (to its mesh address) on the others.
// "--" never appears in a slug, and "--m" is a database member's.
func InstanceAlias(slug, instanceID string) string {
	return slug + "--i" + strings.ToLower(strings.TrimPrefix(instanceID, "ins_"))
}
