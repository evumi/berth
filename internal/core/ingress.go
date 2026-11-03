package core

// TraefikImage is shared by the installer and in-place node promotion.
const TraefikImage = "traefik:v3.5.4@sha256:4df0a50fcf71b454c0d7ad17675776dc8d37359deae3291895bdaa008c1b9972"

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
