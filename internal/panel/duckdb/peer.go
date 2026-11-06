package duckdb

import (
	"strings"

	"github.com/evumi/berth/internal/core"
)

// InstanceHostKey holds an instance's own address (InstanceAlias) when its service has
// InstanceAddressing. A container's bridge address is unreachable from other nodes, so an app
// that advertises itself to its peers (a lease holder) advertises this instead.
const InstanceHostKey = "BERTH_INSTANCE_HOST"

// PeerAddressed reports whether the instances of svc must reach each other one by one across
// nodes.
func PeerAddressed(svc *core.Service) bool {
	return svc != nil && svc.InstanceAddressing
}

// InstanceAlias is the DNS label one instance is dialled by in its environment: a network alias
// of its container on its own node, an env proxy alias (to its mesh address) on the others.
// "--" never appears in a slug, and "--m" is a database member's.
func InstanceAlias(slug, instanceID string) string {
	return slug + "--i" + strings.ToLower(strings.TrimPrefix(instanceID, "ins_"))
}
