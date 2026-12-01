package docker

import (
	"net/netip"
	"strconv"
	"strings"

	"github.com/moby/moby/api/types/container"

	"github.com/evumi/berth/internal/agentpb"
)

// LabelExtraPorts records a container's RunContainer.extra_ports (comma-separated container
// ports) so the listing and event paths never take one of them for the backend port.
const LabelExtraPorts = "berth.extra_ports"

// MaxExtraPorts bounds RunContainer.extra_ports, covering D2 replication ports and forwarded
// TCP public ports (up to core.MaxPublicPortsPerService = 8).
const MaxExtraPorts = 8

func validateExtraPorts(req *agentpb.RunContainer) error {
	xs := req.GetExtraPorts()
	if len(xs) == 0 {
		return nil
	}
	if req.GetNetwork() == "" || req.GetContainerPort() <= 0 {
		return invalid("extra ports need a network and a container port")
	}
	if len(xs) > MaxExtraPorts {
		return invalid("more than %d extra ports", MaxExtraPorts)
	}
	seen := map[int32]bool{req.GetContainerPort(): true}
	for _, p := range xs {
		if p < 1 || p > 65535 {
			return invalid("extra port %d", p)
		}
		if seen[p] {
			return invalid("extra port %d listed twice", p)
		}
		seen[p] = true
	}
	for _, e := range req.GetExternalPorts() {
		if e.GetProtocol() != "udp" && e.GetContainerPort() != req.GetContainerPort() && seen[e.GetContainerPort()] {
			return invalid("extra port %d is also an external port", e.GetContainerPort())
		}
	}
	return nil
}

func extraPortsLabel(ports []int32) string {
	s := make([]string, len(ports))
	for i, p := range ports {
		s[i] = strconv.Itoa(int(p))
	}
	return strings.Join(s, ",")
}

// extraPortSet reads LabelExtraPorts; a malformed entry is skipped.
func extraPortSet(labels map[string]string) map[int32]bool {
	v := labels[LabelExtraPorts]
	if v == "" {
		return nil
	}
	out := map[int32]bool{}
	for f := range strings.SplitSeq(v, ",") {
		if n, err := strconv.Atoi(f); err == nil && n > 0 && n <= 65535 {
			out[int32(n)] = true
		}
	}
	return out
}

// ExtraAddrsOf is the published address of every extra port of a listed container (container
// port -> backendIP:host port), nil when it has none.
func ExtraAddrsOf(c container.Summary, backendIP netip.Addr) map[int32]string {
	extra := extraPortSet(c.Labels)
	var out map[int32]string
	for _, p := range c.Ports {
		cp := int32(p.PrivatePort)
		if !extra[cp] || p.PublicPort == 0 || p.Type != "tcp" || (p.IP.IsValid() && p.IP != backendIP) {
			continue
		}
		if out == nil {
			out = map[int32]string{}
		}
		out[cp] = netip.AddrPortFrom(backendIP, p.PublicPort).String()
	}
	return out
}

// inspectedExtraAddrs is ExtraAddrsOf for an inspected container; nil until every extra port
// is bound.
func inspectedExtraAddrs(ins container.InspectResponse, backendIP netip.Addr) map[int32]string {
	if ins.Config == nil {
		return nil
	}
	var out map[int32]string
	for p := range extraPortSet(ins.Config.Labels) {
		a, ok := backendAddr(ins, p, backendIP)
		if !ok || a == "" {
			return nil
		}
		if out == nil {
			out = map[int32]string{}
		}
		out[p] = a
	}
	return out
}

// extraBackendAddrs reads the published address of every extra port, in order; false until
// all of them are bound.
func extraBackendAddrs(ins container.InspectResponse, ports []int32, backendIP netip.Addr) ([]string, bool) {
	out := make([]string, 0, len(ports))
	for _, p := range ports {
		a, ok := backendAddr(ins, p, backendIP)
		if !ok || a == "" {
			return nil, false
		}
		out = append(out, a)
	}
	return out, true
}
