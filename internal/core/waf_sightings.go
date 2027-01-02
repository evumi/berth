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
	// Tally is set when Class is WAFScanTally.
	Tally *WAFTally `json:"tally,omitempty"`
}

// WAFScanTally marks a sighting that carries a WAFTally. It is no class of a group, so panels and
// agents that do not know it skip it.
const WAFScanTally = "tally"

// WAFTally is what one node counted about a client since it last said so. The other nodes add it
// to their own record of the client in the same environment, so that a few requests through each of
// them are judged together. Source and Seq name it: every node adds one once.
type WAFTally struct {
	Source   string         `json:"source"` // one run of one node's edge
	Seq      uint64         `json:"seq"`    // rises within Source
	Requests uint32         `json:"requests"`
	Refused  uint32         `json:"refused"`
	Counts   map[string]int `json:"counts"` // by signal kind
}

// WAFMaxTally bounds every number of a tally.
const WAFMaxTally = 10_000

// WAFSharedSignal: the kind is part of a tally. Application events and groups reach every node in
// their own way, and routes are hashed differently on each.
func WAFSharedSignal(kind string) bool {
	return kind != WAFSignalApp && kind != WAFSignalGroup && kind != WAFSignalRoutes &&
		slices.ContainsFunc(wafSignalSpecs, func(s WAFSignalSpec) bool { return s.Kind == kind })
}

func (t *WAFTally) valid() bool {
	if t == nil || t.Source == "" || len(t.Source) > 64 || t.Seq == 0 || t.Requests > WAFMaxTally || t.Refused > WAFMaxTally || len(t.Counts) == 0 || len(t.Counts) > len(wafSignalSpecs) {
		return false
	}
	for kind, n := range t.Counts {
		if !WAFSharedSignal(kind) || n < 1 || n > WAFMaxTally {
			return false
		}
	}
	return true
}

// WAFTallyMaxAge is how old a tally may be when it arrives: it counts as of then.
const WAFTallyMaxAge = time.Hour

// ValidTally is Valid for a tally.
func (s WAFSighting) ValidTally(now time.Time) bool {
	return s.Class == WAFScanTally && s.Tally.valid() && s.addressed(now) && now.Sub(s.At) < WAFTallyMaxAge
}

// Valid checks what does not need the store.
func (s WAFSighting) Valid(now time.Time) bool {
	return slices.Contains(wafScanClasses, s.Class) && s.addressed(now)
}

func (s WAFSighting) addressed(now time.Time) bool {
	p, err := ParseWAFClient(s.Client)
	return err == nil && WAFBannable(p.Addr()) && s.OrgID != "" && s.ProjectID != "" && s.EnvironmentID != "" &&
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
