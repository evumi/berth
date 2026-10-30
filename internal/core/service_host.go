package core

import "strings"

// ServiceHostname preserves the legacy name of a service in one environment. Deployment and
// container instance IDs deliberately do not participate. The dotted suffix cannot collide
// with a user-chosen service slug, which is a single DNS label.
func ServiceHostname(serviceID, environmentID string) string {
	return strings.ReplaceAll(serviceID, "_", "-") + "." + strings.ReplaceAll(environmentID, "_", "-") + ".berth.internal"
}

// ValidEnvironmentDNSCode accepts the stored six-character base32 namespace.
func ValidEnvironmentDNSCode(code string) bool {
	if len(code) != 6 {
		return false
	}
	for _, c := range code {
		if !(c >= 'a' && c <= 'z' || c >= '2' && c <= '7') {
			return false
		}
	}
	return true
}

// ServiceHostname uses a stable environment code rather than its storage ID. Empty codes
// retain the legacy name for old records and peers during an upgrade.
func (e Environment) ServiceHostname(serviceID string) string {
	if !ValidEnvironmentDNSCode(e.DNSCode) || (e.Kind != EnvProduction && e.Kind != EnvPreview) {
		return ServiceHostname(serviceID, e.ID)
	}
	namespace := "env-" + e.DNSCode
	if e.Kind == EnvProduction {
		namespace = "pro." + namespace
	}
	return strings.ReplaceAll(serviceID, "_", "-") + "." + namespace + ".berth.internal"
}

// ServiceHostnames keeps previously issued connection strings working after a redeploy.
func (e Environment) ServiceHostnames(serviceID string) []string {
	current, legacy := e.ServiceHostname(serviceID), ServiceHostname(serviceID, e.ID)
	if current == legacy {
		return []string{legacy}
	}
	return []string{current, legacy}
}

// ValidServiceDNSLabel accepts a scoped service identity with a six-character random suffix.
func ValidServiceDNSLabel(label string) bool {
	if !strings.HasPrefix(label, "svc-") || len(label) > 63 {
		return false
	}
	rest := strings.TrimPrefix(label, "svc-")
	cut := strings.LastIndexByte(rest, '-')
	if cut <= 0 || !ValidEnvironmentDNSCode(rest[cut+1:]) {
		return false
	}
	slug := rest[:cut]
	if slug[0] == '-' || slug[len(slug)-1] == '-' {
		return false
	}
	for _, c := range slug {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// ServiceHostname separates immutable DNS identity from database IDs on legacy services.
func (s Service) ServiceHostname(e Environment) string {
	if !ValidServiceDNSLabel(s.DNSLabel) || !ValidEnvironmentDNSCode(e.DNSCode) || (e.Kind != EnvProduction && e.Kind != EnvPreview) {
		return e.ServiceHostname(s.ID)
	}
	return e.ServiceHostname(s.DNSLabel)
}

// ServiceHostnames retains both earlier hostname formats for saved connection strings.
func (s Service) ServiceHostnames(e Environment) []string {
	out := []string{s.ServiceHostname(e)}
	for _, host := range e.ServiceHostnames(s.ID) {
		found := false
		for _, existing := range out {
			found = found || existing == host
		}
		if !found {
			out = append(out, host)
		}
	}
	return out
}
