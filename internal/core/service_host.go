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
