package core

import (
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"time"
)

// Security events an application reports about its visitors (docs/WAF.md "Events from the
// application"): what it knows and the edge cannot see, such as a third throwaway account.

const (
	WAFEventsPath = "/_berth/security-events"
	// WAFEventsKeyVar is the variable containers get: "<key id>.<secret>".
	WAFEventsKeyVar = "BERTH_SECURITY_EVENTS_KEY"
	// WAFMaxEventKeys per environment: the old one and the new one of a rotation.
	WAFMaxEventKeys          = 2
	WAFMaxEventBody          = 16 << 10
	WAFMaxEventsPerRequest   = 50
	WAFEventRate             = 20  // events a second per key
	WAFEventBurst            = 100 // and at once
	WAFEventTolerance        = 5 * time.Minute
	wafMaxEventCount         = 100
	WAFEventIDsPerEnv        = 10_000 // remembered by a node against replays
	WAFMaxEventsPayloadBytes = 1 << 20
)

// WAFEventKey is a key as the edge gets it, over the mTLS stream.
type WAFEventKey struct {
	ID     string `json:"id"`
	Secret string `json:"secret"`
}

var wafAppEventTypes = []string{"captcha_abuse", "login_failure", "signup_abuse", "invite_limit", "account_anomaly", "plan_violation"}

// WAFAppEventTypes lists the event types; their positions are the bits of a type set.
func WAFAppEventTypes() []string { return slices.Clone(wafAppEventTypes) }

func wafAppEventIndex(t string) int { return slices.Index(wafAppEventTypes, t) }

// WAFAppEvent is one event. It has no room for an account, a mail address or free text.
type WAFAppEvent struct {
	ID       string    `json:"id"`
	At       time.Time `json:"at"`
	Type     string    `json:"type"`
	ClientIP string    `json:"client_ip"`
	Severity string    `json:"severity"`
	Count    int       `json:"count,omitempty"` // 0 is 1
}

var wafEventID = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)

// Validate checks the form only; whether the event is recent is the receiver's to say.
func (e WAFAppEvent) Validate() error {
	bad := func(field, want string) error { return fmt.Errorf("%s %s: %w", field, want, ErrInvalid) }
	switch {
	case !wafEventID.MatchString(e.ID):
		return bad("id", "must be 1-64 letters, digits, dots, colons, dashes or underscores")
	case e.At.IsZero():
		return bad("at", "must be a time")
	case wafAppEventIndex(e.Type) < 0:
		return bad("type", "is not a known event type")
	case e.Units() == 0:
		return bad("severity", "must be low, medium or high")
	case e.Count < 0 || e.Count > wafMaxEventCount:
		return bad("count", fmt.Sprintf("must be 1-%d", wafMaxEventCount))
	}
	if a, err := netip.ParseAddr(e.ClientIP); err != nil || a.Zone() != "" {
		return bad("client_ip", "must be an IP address")
	}
	return nil
}

// Units is what the event counts for; the app signal's weight is the points of one unit.
func (e WAFAppEvent) Units() int {
	n := max(e.Count, 1)
	switch e.Severity {
	case "low":
		return n
	case "medium":
		return 3 * n
	case "high":
		return 6 * n
	}
	return 0
}

// TypeBit is the event's type in a type set.
func (e WAFAppEvent) TypeBit() uint8 { return 1 << max(wafAppEventIndex(e.Type), 0) }

// WAFAppEventNames names the types of a set.
func WAFAppEventNames(set uint8) (out []string) {
	for i, t := range wafAppEventTypes {
		if set&(1<<i) != 0 {
			out = append(out, t)
		}
	}
	return out
}

// WAFAppEventReport is an event one node has accepted, on its way to the others through the panel.
type WAFAppEventReport struct {
	OrgID         string `json:"org_id"`
	EnvironmentID string `json:"environment_id"`
	Host          string `json:"host"` // where the application reported it
	// SignedAt tells a node until when it could be replayed there.
	SignedAt time.Time   `json:"signed_at"`
	Event    WAFAppEvent `json:"event"`
}
