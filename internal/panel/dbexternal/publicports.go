package dbexternal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// PublicPortSettingsKey is the system_settings key for platform public port rules.
const PublicPortSettingsKey = "public_ports"

// PublicPortSettings holds platform admin settings for service public TCP/UDP ports.
type PublicPortSettings struct {
	// AllowedCustomPorts is a comma-separated allowlist of ports or ranges (e.g.
	// "1883,25565,19132,30000-30100") beyond AutoMin..AutoMax (20000-29999) that tenants may
	// request explicitly. Platform reserved ports and <1024 are always refused.
	AllowedCustomPorts string `json:"allowed_custom_public_ports"`
	// DefaultUDPRateLimitPPS is the optional default per-source-IP iptables hashlimit rate
	// (packets/sec) applied to UDP public ports when not overridden (0 disables).
	DefaultUDPRateLimitPPS int `json:"default_udp_rate_limit_pps,omitempty"`
}

// PortRange is an inclusive [Min, Max] host port range.
type PortRange struct {
	Min int
	Max int
}

// Contains reports whether p is inside r.
func (r PortRange) Contains(p int) bool { return p >= r.Min && p <= r.Max }

// Errors specific to service public ports.
var (
	ErrCustomPortNotAllowed = fmt.Errorf("port is outside the auto range (%d-%d) and is not in the platform allowed custom ports: %w", AutoMin, AutoMax, core.ErrInvalid)
	ErrServicePortTaken     = fmt.Errorf("port is already in use on this node: %w", core.ErrConflict)
)

// servicePortRangeError is ErrPortRange with the rule that applies to a service host port
// (the database message, "between 1024 and 65535", would hide the allowlist).
type servicePortRangeError struct{}

func (servicePortRangeError) Error() string {
	return fmt.Sprintf("host_port must be 0 (automatic) or in %d-%d, or a port a platform admin has allowed; ports below %d and above %d are never allowed", AutoMin, AutoMax, MinPort, MaxPort)
}

func (servicePortRangeError) Is(target error) bool {
	return target == ErrPortRange || target == core.ErrInvalid
}

// ParseCustomPortRanges parses a comma-separated list of host ports and inclusive ranges
// (e.g. "1883,25565,19132,30000-30100"). It refuses any port <1024, >65535, in the ephemeral
// range, in the preview gateway range, or in the fixed reserved platform ports (including 22,
// 80, 443, 7000, 7001, 8085, 7300, 7301), and returns the normalized canonical string.
func ParseCustomPortRanges(raw string, pol Policy) ([]PortRange, string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, "", nil
	}
	parts := strings.Split(raw, ",")
	if len(parts) > 100 {
		return nil, "", fmt.Errorf("at most 100 custom port entries are allowed: %w", core.ErrInvalid)
	}
	var ranges []PortRange
	for _, tok := range parts {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			return nil, "", fmt.Errorf("empty entry in allowed custom ports: %w", core.ErrInvalid)
		}
		var lo, hi int
		if a, b, ok := strings.Cut(tok, "-"); ok {
			var err1, err2 error
			lo, err1 = strconv.Atoi(strings.TrimSpace(a))
			hi, err2 = strconv.Atoi(strings.TrimSpace(b))
			if err1 != nil || err2 != nil || lo > hi {
				return nil, "", fmt.Errorf("invalid port range %q: %w", tok, core.ErrInvalid)
			}
			if hi-lo > 10000 {
				return nil, "", fmt.Errorf("port range %q is too wide (max 10000 ports): %w", tok, core.ErrInvalid)
			}
		} else {
			p, err := strconv.Atoi(tok)
			if err != nil {
				return nil, "", fmt.Errorf("invalid port %q: %w", tok, core.ErrInvalid)
			}
			lo, hi = p, p
		}
		for p := lo; p <= hi; p++ {
			if err := pol.Allowed(p); err != nil {
				return nil, "", fmt.Errorf("port %d in %q cannot be allowed: %w", p, tok, err)
			}
		}
		ranges = append(ranges, PortRange{Min: lo, Max: hi})
	}
	sort.Slice(ranges, func(i, j int) bool {
		if ranges[i].Min != ranges[j].Min {
			return ranges[i].Min < ranges[j].Min
		}
		return ranges[i].Max < ranges[j].Max
	})
	merged := make([]PortRange, 0, len(ranges))
	for _, r := range ranges {
		if n := len(merged); n > 0 && r.Min <= merged[n-1].Max+1 {
			if r.Max > merged[n-1].Max {
				merged[n-1].Max = r.Max
			}
			continue
		}
		merged = append(merged, r)
	}
	canon := make([]string, len(merged))
	for i, r := range merged {
		if r.Min == r.Max {
			canon[i] = strconv.Itoa(r.Min)
		} else {
			canon[i] = fmt.Sprintf("%d-%d", r.Min, r.Max)
		}
	}
	return merged, strings.Join(canon, ","), nil
}

// AllowedForService reports whether an ordinary service may explicitly request host port p.
// Ports inside AutoMin..AutoMax are always allowed unless platform-reserved; ports outside
// AutoMin..AutoMax must match custom and pass pol.Allowed (hard-blocking <1024 and platform ports).
func (p Policy) AllowedForService(port int, custom []PortRange) error {
	if err := p.Allowed(port); err != nil {
		if errors.Is(err, ErrPortRange) {
			return servicePortRangeError{}
		}
		return err
	}
	if port >= AutoMin && port <= AutoMax {
		return nil
	}
	for _, r := range custom {
		if r.Contains(port) {
			return nil
		}
	}
	return ErrCustomPortNotAllowed
}

// LoadPublicPortSettings reads the platform public port settings (zero value when unset).
func LoadPublicPortSettings(ctx context.Context, sys store.SystemStore) (PublicPortSettings, error) {
	b, err := sys.SystemSetting(ctx, PublicPortSettingsKey)
	if errors.Is(err, core.ErrNotFound) {
		return PublicPortSettings{}, nil
	}
	if err != nil {
		return PublicPortSettings{}, err
	}
	var s PublicPortSettings
	if err := json.Unmarshal(b, &s); err != nil {
		return PublicPortSettings{}, fmt.Errorf("public port settings: %w", err)
	}
	return s, nil
}

// SavePublicPortSettings validates, normalizes, and stores platform public port settings.
func SavePublicPortSettings(ctx context.Context, sys store.SystemStore, in PublicPortSettings, pol Policy) (PublicPortSettings, error) {
	_, canon, err := ParseCustomPortRanges(in.AllowedCustomPorts, pol)
	if err != nil {
		return PublicPortSettings{}, err
	}
	if in.DefaultUDPRateLimitPPS < 0 || in.DefaultUDPRateLimitPPS > 10000 {
		return PublicPortSettings{}, fmt.Errorf("default_udp_rate_limit_pps must be between 0 and 10000: %w", core.ErrInvalid)
	}
	out := PublicPortSettings{
		AllowedCustomPorts:     canon,
		DefaultUDPRateLimitPPS: in.DefaultUDPRateLimitPPS,
	}
	b, err := json.Marshal(out)
	if err != nil {
		return PublicPortSettings{}, err
	}
	if err := sys.PutSystemSetting(ctx, PublicPortSettingsKey, b); err != nil {
		return PublicPortSettings{}, err
	}
	return out, nil
}

// AssignServicePublicPorts validates, allocates auto ports where needed, and atomically stores
// the service's public ports using the unified (node_id, protocol, host_port) reservation table.
// Ports with ListenerNodeID == "" reserve no node yet and keep their requested or previously
// assigned port until placed.
func AssignServicePublicPorts(ctx context.Context, st store.Store, orgID, serviceID string, ports []core.ServicePublicPort, pol Policy, custom []PortRange) ([]core.ServicePublicPort, error) {
	os := st.Org(orgID)
	if len(ports) == 0 {
		if err := os.SetServicePublicPorts(ctx, serviceID, nil); err != nil {
			return nil, err
		}
		return []core.ServicePublicPort{}, nil
	}
	if len(ports) > core.MaxPublicPortsPerService {
		return nil, fmt.Errorf("at most %d public ports per service: %w", core.MaxPublicPortsPerService, core.ErrInvalid)
	}

	// Pre-validate static fields and explicit requested ports before trying assignments.
	for i := range ports {
		p := &ports[i]
		if p.ContainerPort <= 0 || p.ContainerPort > MaxPort {
			return nil, fmt.Errorf("container_port must be between 1 and %d: %w", MaxPort, core.ErrInvalid)
		}
		if !core.ValidPublicPortProtocol(p.Protocol) {
			return nil, fmt.Errorf("protocol must be tcp or udp: %w", core.ErrInvalid)
		}
		if !core.ValidPublicPortMode(p.Mode) {
			return nil, fmt.Errorf("mode must be direct or forwarded: %w", core.ErrInvalid)
		}
		if p.Mode == core.PublicPortForwarded && p.Protocol != core.PublicPortTCP {
			return nil, fmt.Errorf("forwarded mode is only supported for tcp ports: %w", core.ErrInvalid)
		}
		if p.ProxyProtocol && p.Mode != core.PublicPortForwarded {
			return nil, fmt.Errorf("proxy_protocol is only supported in forwarded mode: %w", core.ErrInvalid)
		}
		if p.RequestedPort != 0 {
			if err := pol.AllowedForService(p.RequestedPort, custom); err != nil {
				return nil, err
			}
		}
	}

	hasAuto := false
	for _, p := range ports {
		if p.RequestedPort == 0 {
			hasAuto = true
			break
		}
	}

	attempts := 1
	if hasAuto {
		attempts = 8
	}

	type npKey struct {
		node  string
		proto core.PublicPortProtocol
	}
	for attempt := range attempts {
		out := make([]core.ServicePublicPort, len(ports))
		copy(out, ports)
		usedByNP := map[npKey][]int{}
		ownByNode := map[string][]int{}

		loadUsed := func(node string, proto core.PublicPortProtocol) ([]int, []int, error) {
			k := npKey{node, proto}
			if u, ok := usedByNP[k]; ok {
				return u, ownByNode[node], nil
			}
			own, ok := ownByNode[node]
			if !ok {
				var err error
				own, err = nodePorts(ctx, st, node)
				if err != nil {
					return nil, nil, err
				}
				ownByNode[node] = own
			}
			var u []int
			if node != "" {
				var err error
				u, err = st.System().PortsInUse(ctx, node, proto, serviceID)
				if err != nil {
					return nil, nil, err
				}
				if proto == core.PublicPortTCP && pol.Draining != nil {
					u = append(u, pol.Draining(node, serviceID)...)
				}
			}
			usedByNP[k] = u
			return u, own, nil
		}

		// Three-pass assignment so slice order cannot cause a newly picked or preserved auto port
		// to collide with an explicit RequestedPort or an existing auto port later in the slice:
		// 1. Explicit RequestedPort != 0
		// 2. Existing valid auto HostPort preserved on attempt 0
		// 3. Auto-pick remaining unassigned entries
		assigned := make([]bool, len(out))
		for i := range out {
			p := &out[i]
			if p.RequestedPort == 0 {
				continue
			}
			used, own, err := loadUsed(p.ListenerNodeID, p.Protocol)
			if err != nil {
				return nil, err
			}
			if contains(own, p.RequestedPort) {
				return nil, ErrPortReserved
			}
			if contains(used, p.RequestedPort) {
				return nil, ErrServicePortTaken
			}
			p.HostPort = p.RequestedPort
			assigned[i] = true
			k := npKey{p.ListenerNodeID, p.Protocol}
			usedByNP[k] = append(usedByNP[k], p.HostPort)
		}
		if attempt == 0 {
			for i := range out {
				p := &out[i]
				if assigned[i] || p.RequestedPort != 0 {
					continue
				}
				used, own, err := loadUsed(p.ListenerNodeID, p.Protocol)
				if err != nil {
					return nil, err
				}
				allUsed := append(append([]int(nil), used...), own...)
				if p.HostPort >= AutoMin && p.HostPort <= AutoMax && pol.Allowed(p.HostPort) == nil && !contains(allUsed, p.HostPort) {
					assigned[i] = true
					k := npKey{p.ListenerNodeID, p.Protocol}
					usedByNP[k] = append(usedByNP[k], p.HostPort)
				}
			}
		}
		for i := range out {
			p := &out[i]
			if assigned[i] {
				continue
			}
			used, own, err := loadUsed(p.ListenerNodeID, p.Protocol)
			if err != nil {
				return nil, err
			}
			allUsed := append(append([]int(nil), used...), own...)
			seed := fmt.Sprintf("%s:%s:%d:%d", serviceID, p.Protocol, p.ContainerPort, i)
			picked, ok := pickForSeed(seed, allUsed, pol, attempt)
			if !ok {
				return nil, ErrNoFreePort
			}
			p.HostPort = picked
			assigned[i] = true
			k := npKey{p.ListenerNodeID, p.Protocol}
			usedByNP[k] = append(usedByNP[k], p.HostPort)
		}

		err := os.SetServicePublicPorts(ctx, serviceID, out)
		if err == nil {
			return out, nil
		}
		if !errors.Is(err, core.ErrConflict) {
			return nil, err
		}
		if !hasAuto {
			return nil, ErrServicePortTaken
		}
	}
	return nil, ErrNoFreePort
}

func pickForSeed(seed string, used []int, pol Policy, attempt int) (int, bool) {
	taken := map[int]bool{}
	for _, p := range used {
		taken[p] = true
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(seed))
	span := AutoMax - AutoMin + 1
	start := (int(h.Sum32()%uint32(span)) + attempt*97) % span
	for i := range span {
		p := AutoMin + (start+i)%span
		if !taken[p] && pol.Allowed(p) == nil {
			return p, true
		}
	}
	return 0, false
}

// PublicTCPHost is the platform DNS A-record name for a service with public TCP/UDP ports:
// <org slug>-<service DNS label>.tcp.<base domain>.
func PublicTCPHost(baseDomain, orgSlug, dnsLabel string) (string, error) {
	if baseDomain == "" || orgSlug == "" || dnsLabel == "" {
		return "", ErrPlatformHostUnavailable
	}
	return orgSlug + "-" + dnsLabel + ".tcp." + baseDomain, nil
}

// ServiceRunPorts converts a service's direct public ports into RunContainer.external_ports.
func ServiceRunPorts(ports []core.ServicePublicPort, defaultUDPRateLimit int) []*agentpb.ExternalPort {
	var out []*agentpb.ExternalPort
	for _, p := range ports {
		if p.Mode != core.PublicPortDirect || p.HostPort <= 0 || p.ContainerPort <= 0 {
			continue
		}
		ep := &agentpb.ExternalPort{
			ContainerPort: int32(p.ContainerPort),
			HostPort:      int32(p.HostPort),
			AllowCidrs:    append([]string(nil), p.AllowCIDRs...),
			Protocol:      string(p.Protocol),
		}
		if p.Protocol == core.PublicPortUDP {
			pps := p.RateLimitPPS
			if pps <= 0 {
				pps = defaultUDPRateLimit
			}
			if pps > 0 {
				ep.RateLimitPps = int32(pps)
			}
		}
		out = append(out, ep)
	}
	return out
}

// HasDirectPorts reports whether any port in ports uses direct mode.
func HasDirectPorts(ports []core.ServicePublicPort) bool {
	for _, p := range ports {
		if p.Mode == core.PublicPortDirect {
			return true
		}
	}
	return false
}

// HasUDPPorts reports whether any port in ports uses UDP.
func HasUDPPorts(ports []core.ServicePublicPort) bool {
	for _, p := range ports {
		if p.Protocol == core.PublicPortUDP {
			return true
		}
	}
	return false
}

// HasForwardedPorts reports whether any port in ports uses forwarded mode.
func HasForwardedPorts(ports []core.ServicePublicPort) bool {
	for _, p := range ports {
		if p.Mode == core.PublicPortForwarded {
			return true
		}
	}
	return false
}

// DirectNode returns the pinned node ID shared by direct ports, or "".
func DirectNode(ports []core.ServicePublicPort) string {
	for _, p := range ports {
		if p.Mode == core.PublicPortDirect && p.ListenerNodeID != "" {
			return p.ListenerNodeID
		}
	}
	return ""
}

// FirstTCPContainerPort returns the first TCP public port's container port, or 0 if none.
func FirstTCPContainerPort(ports []core.ServicePublicPort) int {
	for _, p := range ports {
		if p.Protocol == core.PublicPortTCP && p.ContainerPort > 0 {
			return p.ContainerPort
		}
	}
	return 0
}

// SamePorts checks whether two slices describe the same (protocol, host_port, container_port, mode) set.
func SameDirectPorts(a, b []core.ServicePublicPort) bool {
	type k struct {
		proto core.PublicPortProtocol
		host  int
		cont  int
	}
	keys := func(ps []core.ServicePublicPort) []k {
		var ks []k
		for _, p := range ps {
			if p.Mode == core.PublicPortDirect {
				ks = append(ks, k{p.Protocol, p.HostPort, p.ContainerPort})
			}
		}
		sort.Slice(ks, func(i, j int) bool {
			if ks[i].proto != ks[j].proto {
				return ks[i].proto < ks[j].proto
			}
			if ks[i].host != ks[j].host {
				return ks[i].host < ks[j].host
			}
			return ks[i].cont < ks[j].cont
		})
		return ks
	}
	return slices.Equal(keys(a), keys(b))
}
