package core

import "time"

// PublicPortProtocol is the transport protocol of a service public port.
type PublicPortProtocol string

const (
	PublicPortTCP PublicPortProtocol = "tcp"
	PublicPortUDP PublicPortProtocol = "udp"
)

// ValidPublicPortProtocol reports whether p is tcp or udp.
func ValidPublicPortProtocol(p PublicPortProtocol) bool {
	return p == PublicPortTCP || p == PublicPortUDP
}

// PublicPortMode controls how a service public port is exposed on the node.
type PublicPortMode string

const (
	// PublicPortDirect publishes the port directly on the container's worker node via Docker
	// and filters sources in BERTH-EXTERNAL iptables chains (single replica, pinned node, recreate).
	PublicPortDirect PublicPortMode = "direct"
	// PublicPortForwarded listens on the dataplane L4 TCP forwarder (TCP only) and balances
	// across healthy instances locally or over the mesh (multi-replica, zero-downtime).
	PublicPortForwarded PublicPortMode = "forwarded"
)

// ValidPublicPortMode reports whether m is direct or forwarded.
func ValidPublicPortMode(m PublicPortMode) bool {
	return m == PublicPortDirect || m == PublicPortForwarded
}

// MaxPublicPortsPerService bounds how many public ports one service may expose.
const MaxPublicPortsPerService = 8

// ServicePublicPort is one public TCP or UDP port configured on a non-database service.
type ServicePublicPort struct {
	ID             string             `json:"id"`
	OrgID          string             `json:"-"`
	ServiceID      string             `json:"service_id"`
	ContainerPort  int                `json:"container_port"`
	Protocol       PublicPortProtocol `json:"protocol"`
	RequestedPort  int                `json:"requested_port"` // 0 = auto
	HostPort       int                `json:"host_port"`
	Mode           PublicPortMode     `json:"mode"`
	AllowCIDRs     []string           `json:"allow_cidrs"`
	ProxyProtocol  bool               `json:"proxy_protocol"`
	ListenerNodeID string             `json:"listener_node_id"`
	RateLimitPPS   int                `json:"rate_limit_pps,omitempty"`
	CreatedAt      time.Time          `json:"created_at"`
	UpdatedAt      time.Time          `json:"updated_at"`
}

// PublicPortHold records a direct public port a live container instance publishes on a node.
type PublicPortHold struct {
	InstanceID    string
	OrgID         string
	ServiceID     string
	NodeID        string
	Protocol      PublicPortProtocol
	HostPort      int
	ContainerPort int
	CreatedAt     time.Time
}

// NodePortReservation is one unified (node, protocol, host_port) reservation across database
// external access and ordinary service public ports.
type NodePortReservation struct {
	NodeID        string
	Protocol      PublicPortProtocol
	HostPort      int
	OrgID         string
	ServiceID     string
	ContainerPort int
	Mode          string
	CreatedAt     time.Time
}
