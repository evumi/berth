package docker

import (
	"encoding/json"
	"net/netip"
	"sort"
	"strconv"
	"sync"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"

	"github.com/evumi/berth/internal/agentpb"
)

// LabelExternal records a container's database external ports (JSON []ExternalSpec) so the
// BERTH-EXTERNAL rules can be rebuilt from Docker after an agent restart. Agent-owned: a label
// of that name from the panel's label map is dropped.
const LabelExternal = "berth.external"

// External port limits (the panel enforces the same and more: its reserved list).
const (
	maxExternalPorts = 8
	maxExternalCIDRs = 50
	minExternalPort  = 1024
	// Docker's ephemeral range, where backend ports are published: never an external port.
	ephemeralMin = 32768
	ephemeralMax = 60999
)

// ExternalSpec is one external port of a container.
type ExternalSpec struct {
	HostPort       int      `json:"host_port"`
	ContainerPort  int      `json:"container_port"`
	Protocol       string   `json:"protocol,omitempty"` // "" or "tcp", or "udp"
	AllowCIDRs     []string `json:"allow_cidrs,omitempty"`
	RateLimitPPS   int      `json:"rate_limit_pps,omitempty"`
	RateLimitBurst int      `json:"rate_limit_burst,omitempty"`
	// Closed: no source may connect (SetExternalAllowlist of a port being turned off or moved).
	Closed bool `json:"closed,omitempty"`
}

// Proto returns the normalized protocol ("tcp" or "udp").
func (s ExternalSpec) Proto() string {
	if s.Protocol == "udp" {
		return "udp"
	}
	return "tcp"
}

// NormalizeExternalProtocol validates and normalizes an ExternalPort protocol string.
func NormalizeExternalProtocol(proto string) (string, error) {
	switch proto {
	case "", "tcp":
		return "tcp", nil
	case "udp":
		return "udp", nil
	default:
		return "", invalid("external protocol %q must be tcp or udp", proto)
	}
}

// reservedHostPorts are host ports of the agent itself (the edge proxy) that no database may
// publish.
var reservedHostPorts sync.Map // int32 -> struct{}

// ReserveHostPorts marks the agent's own ports; ValidateExternalPorts refuses them.
func ReserveHostPorts(ports ...int) {
	for _, p := range ports {
		if p > 0 {
			reservedHostPorts.Store(int32(p), struct{}{})
		}
	}
}

// ValidateExternalPorts checks RunContainer/SetExternalAllowlist external ports: TCP or UDP
// ports in range, host ports outside the ephemeral range and distinct per protocol, allowlists
// of canonical prefixes, and non-negative rate limits.
func ValidateExternalPorts(ports []*agentpb.ExternalPort) error {
	if len(ports) > maxExternalPorts {
		return invalid("at most %d external ports", maxExternalPorts)
	}
	type protoPort struct {
		proto string
		port  int32
	}
	seen := map[protoPort]bool{}
	for _, p := range ports {
		proto, err := NormalizeExternalProtocol(p.GetProtocol())
		if err != nil {
			return err
		}
		if c := p.GetContainerPort(); c <= 0 || c > 65535 {
			return invalid("external container port %d", c)
		}
		h := p.GetHostPort()
		if h < minExternalPort || h > 65535 || (h >= ephemeralMin && h <= ephemeralMax) {
			return invalid("external host port %d must be %d-65535 and outside %d-%d", h, minExternalPort, ephemeralMin, ephemeralMax)
		}
		key := protoPort{proto: proto, port: h}
		if seen[key] {
			return invalid("duplicate external %s host port %d", proto, h)
		}
		if _, ok := reservedHostPorts.Load(h); ok {
			return invalid("external host port %d is used by the agent (edge proxy)", h)
		}
		seen[key] = true
		if len(p.GetAllowCidrs()) > maxExternalCIDRs {
			return invalid("at most %d allowed ranges per external port", maxExternalCIDRs)
		}
		for _, c := range p.GetAllowCidrs() {
			if _, err := ParseAllowCIDR(c); err != nil {
				return err
			}
		}
		if r := p.GetRateLimitPps(); r < 0 || r > 10000 {
			return invalid("external rate limit %d out of range (0-10000)", r)
		}
		if b := p.GetRateLimitBurst(); b < 0 || b > 10000 {
			return invalid("external rate limit burst %d out of range (0-10000)", b)
		}
	}
	return nil
}

// ParseAllowCIDR parses one allowlist entry, which must be a canonical prefix (host bits
// clear, no zone, IPv4 not mapped into IPv6).
func ParseAllowCIDR(s string) (netip.Prefix, error) {
	p, err := netip.ParsePrefix(s)
	if err != nil || p != p.Masked() || p.Addr().Zone() != "" || p.Addr().Is4In6() {
		return netip.Prefix{}, invalid("allowed range %q is not a canonical CIDR prefix", s)
	}
	return p, nil
}

func specsOf(ports []*agentpb.ExternalPort) []ExternalSpec {
	out := make([]ExternalSpec, 0, len(ports))
	for _, p := range ports {
		proto := ""
		if p.GetProtocol() == "udp" {
			proto = "udp"
		}
		out = append(out, ExternalSpec{
			HostPort:       int(p.GetHostPort()),
			ContainerPort:  int(p.GetContainerPort()),
			Protocol:       proto,
			AllowCIDRs:     append([]string(nil), p.GetAllowCidrs()...),
			RateLimitPPS:   int(p.GetRateLimitPps()),
			RateLimitBurst: int(p.GetRateLimitBurst()),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].HostPort != out[j].HostPort {
			return out[i].HostPort < out[j].HostPort
		}
		return out[i].Proto() < out[j].Proto()
	})
	return out
}

func externalLabel(ports []*agentpb.ExternalPort) string {
	b, _ := json.Marshal(specsOf(ports))
	return string(b)
}

// ParseExternalLabel reads LabelExternal; an empty value is no ports.
func ParseExternalLabel(v string) ([]ExternalSpec, error) {
	if v == "" {
		return nil, nil
	}
	var out []ExternalSpec
	if err := json.Unmarshal([]byte(v), &out); err != nil {
		return nil, invalid("label %s: %v", LabelExternal, err)
	}
	return out, nil
}

// externalHostPorts is the set of external TCP host ports (as Docker prints them) in labels.
func externalHostPorts(labels map[string]string) map[string]bool {
	specs, err := ParseExternalLabel(labels[LabelExternal])
	if err != nil || len(specs) == 0 {
		return nil
	}
	out := make(map[string]bool, len(specs))
	for _, s := range specs {
		if s.Proto() == "tcp" {
			out[strconv.Itoa(s.HostPort)] = true
		}
	}
	return out
}

// publishedExternal lists the requested external host ports Docker actually bound.
func publishedExternal(ins container.InspectResponse, ports []*agentpb.ExternalPort) []int32 {
	if ins.NetworkSettings == nil {
		return nil
	}
	var out []int32
	for _, p := range ports {
		proto := network.TCP
		if p.GetProtocol() == "udp" {
			proto = network.UDP
		}
		port, _ := network.PortFrom(uint16(p.GetContainerPort()), proto)
		want := strconv.Itoa(int(p.GetHostPort()))
		for _, b := range ins.NetworkSettings.Ports[port] {
			if b.HostPort == want {
				out = append(out, p.GetHostPort())
				break
			}
		}
	}
	return out
}
