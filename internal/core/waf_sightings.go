package core

import (
	"slices"
	"time"
)

// Scan groups (docs/WAF.md "Many addresses, one scan"): several clients that go for the same kind
// of thing in one project within a day. Belonging to one only makes a client's own attacks weigh
// more; it is never a reason by itself.

const (
	WAFScanFiles     = "files"     // secret files and path traversal
	WAFScanPanels    = "panels"    // admin pages and software the application does not run
	WAFScanInjection = "injection" // a CRS attack family
	WAFScanSSRF      = "ssrf"      // URLs that point into a network
)

var wafScanClasses = []string{WAFScanFiles, WAFScanPanels, WAFScanInjection, WAFScanSSRF}

func WAFScanClasses() []string { return slices.Clone(wafScanClasses) }

const (
	// WAFGroupWindow is how long a client counts in a group.
	WAFGroupWindow = 24 * time.Hour
	// WAFMaxGroupClients bounds what a node or the panel remembers of one group.
	WAFMaxGroupClients    = 64
	WAFMaxReportSightings = 500
	WAFMaxSightingBytes   = 256 << 10
)

// WAFSighting says that a client went for something. Nodes pass them on, so that every one of them
// counts the same clients.
type WAFSighting struct {
	OrgID         string    `json:"org_id"`
	ProjectID     string    `json:"project_id"`
	EnvironmentID string    `json:"environment_id"`
	Host          string    `json:"host"`
	Class         string    `json:"class"`
	Client        string    `json:"client"`
	At            time.Time `json:"at"`
}

// Valid checks what does not need the store.
func (s WAFSighting) Valid(now time.Time) bool {
	p, err := ParseWAFClient(s.Client)
	return err == nil && WAFBannable(p.Addr()) && slices.Contains(wafScanClasses, s.Class) && s.OrgID != "" && s.ProjectID != "" && s.EnvironmentID != "" &&
		s.Host != "" && len(s.Host) <= 253 && now.Sub(s.At) < WAFGroupWindow && s.At.Sub(now) < 10*time.Minute
}

// WAFScanGroup is what the panel shows of one.
type WAFScanGroup struct {
	Class   string    `json:"class"`
	Clients int       `json:"clients"` // WAFMaxGroupClients may mean more
	Nodes   int       `json:"nodes"`
	FirstAt time.Time `json:"first_at"`
	LastAt  time.Time `json:"last_at"`
}
