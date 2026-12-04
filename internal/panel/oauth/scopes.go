package oauth

import (
	"slices"
	"time"

	"github.com/evumi/berth/internal/panel/store"
)

// Scope is one grantable permission. A grant's effective permission is the user's role in
// the org ∩ the granted scopes ∩ the orgs bound to the grant.
type Scope struct {
	Name string `json:"name"`
	// HighRisk scopes are never granted by default, expire with the grant's
	// high_risk_expires_at and are audited on every use.
	HighRisk bool `json:"high_risk"`
	// StepUp scopes need the password re-entered on the consent page.
	StepUp bool `json:"step_up"`
	// PlatformAdmin scopes can only be granted by platform admins.
	PlatformAdmin bool `json:"platform_admin"`
	// Default scopes are pre-selected on the consent page.
	Default bool `json:"default"`
	// ReadOnly scopes are kept by the "read only" preset.
	ReadOnly bool `json:"read_only"`
}

const (
	ScopeAccountRead    = "account:read"
	ScopeOrgRead        = "org:read"
	ScopeOrgAdmin       = "org:admin"
	ScopeProjectsRead   = "projects:read"
	ScopeProjectsWrite  = "projects:write"
	ScopeProjectsDelete = "projects:delete"
	ScopeServicesRead   = "services:read"
	ScopeServicesWrite  = "services:write"
	ScopeDeploy         = "deploy"
	// ScopeDeployApprove approves or rejects releases held by a release policy and releases
	// past one. It is never pre-selected, so a token that can deploy cannot approve its own
	// release unless its user chose to let it.
	ScopeDeployApprove     = "deploy:approve"
	ScopeLogsRead          = "logs:read"
	ScopePreviewsAccess    = "previews:access"
	ScopeVariablesRead     = "variables:read"
	ScopeVariablesWrite    = "variables:write"
	ScopeCapabilitiesRead  = "capabilities:read"
	ScopeCapabilitiesWrite = "capabilities:write"
	ScopeCapabilitiesReset = "capabilities:reset"
	ScopeAPITokensWrite    = "api_tokens:write"
	ScopeSandboxesRead     = "sandboxes:read"
	ScopeSandboxesWrite    = "sandboxes:write"
	ScopeSecretsReveal     = "secrets:reveal"
	ScopeDatabasesRead     = "databases:read"
	ScopeDatabasesQuery    = "databases:query"
	ScopeTerminal          = "terminal"
	ScopePlatformAdmin     = "platform:admin"
)

// Catalog is every scope in consent-page order.
var Catalog = []Scope{
	{Name: ScopeAccountRead, Default: true, ReadOnly: true},
	{Name: ScopeOrgRead, Default: true, ReadOnly: true},
	{Name: ScopeOrgAdmin},
	{Name: ScopeProjectsRead, Default: true, ReadOnly: true},
	{Name: ScopeProjectsWrite, Default: true},
	{Name: ScopeProjectsDelete},
	{Name: ScopeServicesRead, Default: true, ReadOnly: true},
	{Name: ScopeServicesWrite, Default: true},
	{Name: ScopeDeploy, Default: true},
	{Name: ScopeDeployApprove},
	{Name: ScopeLogsRead, Default: true, ReadOnly: true},
	{Name: ScopePreviewsAccess, Default: true, ReadOnly: true},
	{Name: ScopeVariablesRead, Default: true, ReadOnly: true},
	{Name: ScopeVariablesWrite, Default: true},
	{Name: ScopeCapabilitiesRead, Default: true, ReadOnly: true},
	{Name: ScopeCapabilitiesWrite},
	{Name: ScopeCapabilitiesReset},
	{Name: ScopeAPITokensWrite},
	{Name: ScopeSandboxesRead, ReadOnly: true},
	{Name: ScopeSecretsReveal, HighRisk: true},
	{Name: ScopeDatabasesRead, HighRisk: true},
	{Name: ScopeDatabasesQuery, HighRisk: true, StepUp: true},
	{Name: ScopeSandboxesWrite, HighRisk: true, StepUp: true},
	{Name: ScopeTerminal, HighRisk: true, StepUp: true},
	{Name: ScopePlatformAdmin, HighRisk: true, PlatformAdmin: true},
}

// HighRiskTTLs are the lifetimes the consent page offers for high-risk scopes.
var HighRiskTTLs = []time.Duration{time.Hour, 24 * time.Hour, 7 * 24 * time.Hour}

// DefaultHighRiskTTL applies when the approval does not name one.
const DefaultHighRiskTTL = 7 * 24 * time.Hour

// LookupScope returns the catalog entry for name.
func LookupScope(name string) (Scope, bool) {
	i := slices.IndexFunc(Catalog, func(s Scope) bool { return s.Name == name })
	if i < 0 {
		return Scope{}, false
	}
	return Catalog[i], true
}

// EffectiveScopes is what the grant allows at t: high-risk scopes drop out once
// high_risk_expires_at has passed, the rest keep working.
func EffectiveScopes(g *store.OAuthGrant, t time.Time) []string {
	out := make([]string, 0, len(g.Scopes))
	for _, name := range g.Scopes {
		s, ok := LookupScope(name)
		if !ok {
			continue
		}
		if s.HighRisk && !t.Before(g.HighRiskExpiresAt) {
			continue
		}
		out = append(out, name)
	}
	return out
}

// Third-party clients (remote MCP clients registered by metadata document or DCR) get a
// narrower policy than the Berth CLI: no terminal or platform administration at all, and
// high-risk scopes only after the password is re-entered, for at most a day.

// MaxThirdPartyHighRiskTTL bounds the high-risk lifetime a third-party client can be granted.
const MaxThirdPartyHighRiskTTL = 24 * time.Hour

// HighRiskTTLsFor lists the high-risk lifetimes clientID may be granted ("" is the CLI's).
func HighRiskTTLsFor(clientID string) []time.Duration {
	if clientID == "" || !IsThirdParty(clientID) {
		return slices.Clone(HighRiskTTLs)
	}
	return slices.DeleteFunc(slices.Clone(HighRiskTTLs), func(d time.Duration) bool { return d > MaxThirdPartyHighRiskTTL })
}

// CatalogFor is the consent page's catalog for clientID: only grantable scopes, with
// StepUp and Default following the client's policy.
func CatalogFor(clientID string) []Scope {
	if !IsThirdParty(clientID) {
		return slices.Clone(Catalog)
	}
	defaults := MCPDefaultScopes()
	var out []Scope
	for _, s := range Catalog {
		if !GrantableTo(clientID, s.Name) {
			continue
		}
		s.StepUp = NeedsStepUp(clientID, s.Name)
		s.Default = slices.Contains(defaults, s.Name)
		out = append(out, s)
	}
	return out
}

// IsThirdParty reports whether clientID is anything but the Berth CLI.
func IsThirdParty(clientID string) bool { return clientID != ClientID }

// GrantableTo reports whether scope may be granted to clientID.
func GrantableTo(clientID, scope string) bool {
	if !IsThirdParty(clientID) {
		_, ok := LookupScope(scope)
		return ok
	}
	return scope != ScopeTerminal && scope != ScopePlatformAdmin && slices.ContainsFunc(Catalog, func(s Scope) bool { return s.Name == scope })
}

// NeedsStepUp reports whether granting scope to clientID needs the password re-entered.
func NeedsStepUp(clientID, scope string) bool {
	sc, ok := LookupScope(scope)
	if !ok {
		return false
	}
	return sc.StepUp || IsThirdParty(clientID) && sc.HighRisk
}

// MCPDefaultScopes are pre-selected for a third-party client: the default read-only scopes
// and the everyday changes (projects, services, deploys, variables).
func MCPDefaultScopes() []string {
	var out []string
	for _, s := range Catalog {
		switch {
		case s.ReadOnly && s.Default, s.Name == ScopeProjectsWrite, s.Name == ScopeServicesWrite, s.Name == ScopeDeploy, s.Name == ScopeVariablesWrite:
			out = append(out, s.Name)
		}
	}
	return out
}

// GrantableScopes lists the catalog scopes clientID may be granted, in catalog order.
func GrantableScopes(clientID string) []string {
	var out []string
	for _, s := range Catalog {
		if GrantableTo(clientID, s.Name) {
			out = append(out, s.Name)
		}
	}
	return out
}
