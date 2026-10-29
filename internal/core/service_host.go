package core

import "strings"

// ServiceHostname names a logical service in one deployment environment. Deployment and
// container instance IDs deliberately do not participate. The dotted suffix cannot collide
// with a user-chosen service slug, which is a single DNS label.
func ServiceHostname(serviceID, environmentID string) string {
	return strings.ReplaceAll(serviceID, "_", "-") + "." + strings.ReplaceAll(environmentID, "_", "-") + ".berth.internal"
}
