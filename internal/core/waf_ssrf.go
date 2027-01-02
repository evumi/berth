package core

// The engine's own rules for SSRF, in the range events report and exclusions accept.
const (
	WAFRuleSSRFMetadata = 999911 // a cloud metadata service or link-local address
	WAFRuleSSRFPrivate  = 999912 // a private, shared or loopback address
	WAFRuleSSRFEncoded  = 999913 // such an address in an unusual spelling
	WAFRuleSSRFScheme   = 999914 // file:, gopher: and the like
	WAFRuleSSRFCallback = 999915 // a service that reports server-side callbacks
)

const (
	WAFSSRFOff   = "off"
	WAFSSRFLog   = "log"
	WAFSSRFBlock = "block"
)

func validSSRFMode(m string) bool {
	return m == "" || m == WAFSSRFOff || m == WAFSSRFLog || m == WAFSSRFBlock
}

// SSRFMode is the mode with its default filled in.
func (p WAFProfile) SSRFMode() string {
	if p.SSRF == "" {
		return WAFSSRFLog
	}
	return p.SSRF
}

// WAFSSRFSignal: the rule is a reason for attack detection even when the request succeeded. A
// private address alone is not: a developer's own callback looks like that.
func WAFSSRFSignal(rule int) bool {
	return rule >= WAFRuleSSRFMetadata && rule <= WAFRuleSSRFCallback && rule != WAFRuleSSRFPrivate
}
