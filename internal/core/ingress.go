package core

import (
	"net"
	"net/netip"
	"time"
)

// HealthUserAgent is the User-Agent of every health probe Berth controls: the agent's start-up
// and runtime checks, the edge proxy's active checks and Traefik's (through its headers
// option). An app can leave requests with it out of its access log.
const HealthUserAgent = "berth-health/1"

// TraefikImage is shared by the installer, in-place node promotion and agent upgrades.
const TraefikImage = "traefik:v3.8.3@sha256:1b619d8d1a5b81c0669c88bb131d09e8fbf578f5105e6d4bc516121ef7db0a09"

// PreviousTraefikImages lists earlier Berth-pinned Traefik images that an upgraded agent may
// replace in place with TraefikImage. Containers on any other image are left alone.
var PreviousTraefikImages = []string{
	"traefik:v3.5.4@sha256:4df0a50fcf71b454c0d7ad17675776dc8d37359deae3291895bdaa008c1b9972",
}

func ValidIngressPhase(s string) bool {
	switch s {
	case "", "preparing", "plugins", "routes", "opening", "verifying", "activating", "rolling_back", "ready", "failed":
		return true
	}
	return false
}

func (n Node) PreparingIngress() bool {
	return !n.Ingress && n.IngressPhase != "" && n.IngressPhase != "failed"
}

// LoopbackBackend reports whether an instance's BackendAddr (host:port) is bound to a loopback
// or unspecified address: a container published on 127.0.0.1 is reachable only from the node
// that runs it, never from another ingress node over the mesh. Agents of this release publish
// on the mesh IP and report that; legacy instances created before the node joined the mesh
// keep reporting loopback until the agent is upgraded or the service is redeployed.
func LoopbackBackend(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	if host == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && (ip.IsLoopback() || ip.IsUnspecified())
}

// Backend verification states of a hostname (IngressHostname.State).
const (
	// IngressServed: every routed instance of the hostname's service answered the candidate's
	// health check over the mesh.
	IngressServed = "served"
	// IngressPartial: some did. The hostname can be switched, with the warning that part of
	// its capacity is not reachable from this node.
	IngressPartial = "partial"
	// IngressUnserved: none did. Switching the hostname here would make it fail.
	IngressUnserved = "unserved"
	// IngressUnchecked: never verified from this node (a hostname that appeared after the last
	// check).
	IngressUnchecked = "unchecked"
)

// Reasons an IngressBackend is not ok.
const (
	// IngressLoopbackOnNode: the instance is published on a loopback address of another node,
	// so no other node can dial it. Not dialled. Fixed by the migrate-backend action (the
	// container is recreated on the node's mesh address) or a redeploy of the service.
	IngressLoopbackOnNode = "loopback_on_node"
	// IngressUnreachable: the candidate node could not connect (dial error in Detail).
	IngressUnreachable = "unreachable"
	// IngressUnhealthy: connected, but the health check failed (HTTP status in Detail).
	IngressUnhealthy = "unhealthy"
	// IngressAgentUnavailable: the candidate node's agent did not answer the check.
	IngressAgentUnavailable = "agent_unavailable"
)

// TriggerMigrate is the Deployment.Trigger of the migrate-backend action: the live image is
// reused and only the instances published on loopback are recreated, on their own nodes.
const TriggerMigrate = "migrate"

// How the migrate-backend action would recreate an instance (IngressBackend.Migrate).
const (
	// MigrateRolling: one replica at a time, the others keep serving, no downtime.
	MigrateRolling = "rolling"
	// MigrateRestart: a single-copy stateful service (volumes without overlap, a database) is
	// stopped and started once. The action needs an explicit confirmation.
	MigrateRestart = "restart"
)

// IngressBackend is one routed instance of a hostname's service as verified from one ingress
// node: whether that node could reach it, and if not, why and what fixes it.
type IngressBackend struct {
	OrgID         string `json:"org_id"`
	ServiceID     string `json:"service_id"`
	Service       string `json:"service"`
	EnvironmentID string `json:"environment_id"`
	InstanceID    string `json:"instance_id"`
	NodeID        string `json:"node"`
	NodeName      string `json:"node_name,omitempty"`
	Addr          string `json:"addr"`
	OK            bool   `json:"ok"`
	Reason        string `json:"reason,omitempty"`
	Detail        string `json:"detail,omitempty"`
	Hint          string `json:"hint,omitempty"`
	// Migrate is how POST /orgs/{org}/services/{service}/migrate-backend would recreate this
	// instance (MigrateRolling, MigrateRestart), "" when the action does not apply: the
	// instance is reachable, or its node itself publishes on loopback (no mesh address).
	Migrate string `json:"migrate,omitempty"`
}

// IngressHostname is the backend verification of one public hostname from one ingress node,
// persisted on the node row (nodes.ingress_backends) by the ingress manager.
type IngressHostname struct {
	Host      string           `json:"host"`
	State     string           `json:"state"`
	CheckedAt time.Time        `json:"checked_at"`
	Instances []IngressBackend `json:"instances"`
}

// HostnameState folds instance results into a hostname state.
func HostnameState(insts []IngressBackend) string {
	ok := 0
	for _, i := range insts {
		if i.OK {
			ok++
		}
	}
	switch {
	case len(insts) > 0 && ok == len(insts):
		return IngressServed
	case ok > 0:
		return IngressPartial
	default:
		return IngressUnserved
	}
}
