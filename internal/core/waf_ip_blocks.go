package core

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// IP blocks (docs/WAF.md "IP blocks"): addresses somebody decided to keep out. Unlike a custom
// rule a block does not depend on the WAF's log or block mode, or on the WAF plugin: the edge
// answers 403 itself. It shares the ban table, its stream and its file with automatic bans.

// WAFBlockPlatform is the scope of a platform administrator's block: every domain of the
// installation. The other scopes are WAFBan*. It is its own scope ID.
const (
	WAFBlockPlatform   = "platform"
	WAFBlockPlatformID = "*"
)

const (
	WAFMaxOrgBlocks  = 500 // in force; also the platform's own
	WAFMaxNodeBlocks = 20_000
	// WAFMaxBlockMinutes bounds a temporary block; longer than that is a permanent one.
	WAFMaxBlockMinutes     = 366 * 24 * 60
	WAFDefaultBlockMinutes = 60
	WAFMaxBlockReason      = 200
	// The widest range one entry may cover, and what is wide enough to ask twice.
	wafBlockMinBits4, wafBlockWideBits4 = 16, 24
	wafBlockMinBits6, wafBlockWideBits6 = 32, 48
)

// ErrWAFBlockLimit: a new entry does not fit. It is an ErrConflict.
type ErrWAFBlockLimit struct {
	Limit int
	// Platform: of all organizations together, which is what an ingress node holds.
	Platform bool
}

func (e ErrWAFBlockLimit) Error() string {
	if e.Platform {
		return fmt.Sprintf("the ingress nodes hold at most %d IP blocks of all organizations together", e.Limit)
	}
	return fmt.Sprintf("at most %d IP blocks can be in force", e.Limit)
}
func (ErrWAFBlockLimit) Unwrap() error { return ErrConflict }

// WAFIPBlock is one entry of the list.
type WAFIPBlock struct {
	ID            string    `json:"id"`
	OrgID         string    `json:"-"` // empty: the platform's
	ProjectID     string    `json:"project_id,omitempty"`
	EnvironmentID string    `json:"environment_id,omitempty"`
	Scope         string    `json:"scope"`
	ScopeID       string    `json:"-"`
	Address       string    `json:"address"` // WAFClientText: an address, or a range in CIDR notation
	Reason        string    `json:"reason"`
	CreatedBy     string    `json:"created_by,omitempty"` // user ID
	CreatedAt     time.Time `json:"created_at"`
	// ExpiresAt nil: permanent.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	RemovedAt *time.Time `json:"removed_at,omitempty"`
	RemovedBy string     `json:"removed_by,omitempty"`
	// Blocked is how many requests it refused, over all nodes.
	Blocked   int64      `json:"blocked"`
	LastHitAt *time.Time `json:"last_hit_at,omitempty"`
}

// Active: b refuses requests at now.
func (b *WAFIPBlock) Active(now time.Time) bool {
	return b.RemovedAt == nil && (b.ExpiresAt == nil || b.ExpiresAt.After(now))
}

// Covers reports whether b applies to an environment.
func (b *WAFIPBlock) Covers(org, project, env string) bool {
	switch b.Scope {
	case WAFBlockPlatform:
		return true
	case WAFBanOrganization:
		return b.OrgID == org
	case WAFBanProject:
		return b.OrgID == org && b.ProjectID == project
	case WAFBanEnvironment:
		return b.OrgID == org && b.EnvironmentID == env
	}
	return false
}

// Normalize checks a new entry and fills what follows from it. The IDs its scope needs are
// already set and known to belong to the organization.
func (b *WAFIPBlock) Normalize() error {
	p, err := ParseWAFBlock(b.Address)
	if err != nil {
		return err
	}
	b.Address = WAFClientText(p)
	b.Reason = strings.TrimSpace(b.Reason)
	if len(b.Reason) > WAFMaxBlockReason || strings.ContainsFunc(b.Reason, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return fmt.Errorf("reason must be one line of at most %d bytes: %w", WAFMaxBlockReason, ErrInvalid)
	}
	ok := false
	switch b.Scope {
	case WAFBlockPlatform:
		b.ScopeID, ok = WAFBlockPlatformID, b.OrgID == "" && b.ProjectID == "" && b.EnvironmentID == ""
	case WAFBanOrganization:
		b.ScopeID, ok = b.OrgID, b.OrgID != "" && b.ProjectID == "" && b.EnvironmentID == ""
	case WAFBanProject:
		b.ScopeID, ok = b.ProjectID, b.OrgID != "" && b.ProjectID != "" && b.EnvironmentID == ""
	case WAFBanEnvironment:
		b.ScopeID, ok = b.EnvironmentID, b.OrgID != "" && b.ProjectID != "" && b.EnvironmentID != ""
	}
	if !ok {
		return fmt.Errorf("scope %q: %w", b.Scope, ErrInvalid)
	}
	if b.ExpiresAt != nil && (!b.ExpiresAt.After(b.CreatedAt) || b.ExpiresAt.Sub(b.CreatedAt) > WAFMaxBlockMinutes*time.Minute) {
		return fmt.Errorf("expires_at: %w", ErrInvalid)
	}
	return nil
}

// ParseWAFBlock reads the address or range of an entry. Private, shared and special addresses are
// proxies, the mesh or Berth itself, so nothing that touches them can be blocked.
func ParseWAFBlock(s string) (netip.Prefix, error) {
	p, err := ParseIPOrPrefix(strings.TrimSpace(s))
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("%q is not an IP address or a range in CIDR notation: %w", s, ErrInvalid)
	}
	least := wafBlockMinBits4
	if p.Addr().Is6() {
		least = wafBlockMinBits6
	}
	if p.Bits() < least {
		return netip.Prefix{}, fmt.Errorf("a range can be a /%d at the widest: %w", least, ErrInvalid)
	}
	if !WAFBannable(p.Addr()) || slices.ContainsFunc(wafUnbannable, p.Overlaps) {
		return netip.Prefix{}, fmt.Errorf("%s is a private, shared or special address: %w", s, ErrInvalid)
	}
	return p, nil
}

// WAFWideBlock: p can hold many unrelated people.
func WAFWideBlock(p netip.Prefix) bool {
	if p.Addr().Is6() {
		return p.Bits() < wafBlockWideBits6
	}
	return p.Bits() < wafBlockWideBits4
}

// WAFIPBlockFilter selects entries, newest first.
type WAFIPBlockFilter struct {
	// ProjectID: those of the project, its environments and the whole organization. Empty: all.
	ProjectID string
	ActiveAt  time.Time // not zero: only those in force then
	Before    string    // ID of the last one seen
	Limit     int
}
