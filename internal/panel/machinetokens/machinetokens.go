// Package machinetokens generates and authenticates CI/CD machine tokens (bmt_), deploy hook tokens (bdh_) and deploy grants (bdg_).
package machinetokens

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	MachinePrefix    = "bmt_"
	DeployHookPrefix = "bdh_"
	GrantPrefix      = "bdg_"
	tokenRandomBytes = 32
	tokenEncodedLen  = 43 // base64.RawURLEncoding.EncodedLen(32)
	touchThrottle    = 60 * time.Second
	maxTouchEntries  = 10000
)

// AllowedScopes is the strict allowlist of OAuth scopes a machine token may hold.
// High-privilege, administrative, secret-reveal, terminal, and database-data scopes are excluded.
var AllowedScopes = []string{
	oauth.ScopeOrgRead,
	oauth.ScopeProjectsRead,
	oauth.ScopeProjectsWrite,
	oauth.ScopeServicesRead,
	oauth.ScopeServicesWrite,
	oauth.ScopeDeploy,
	oauth.ScopeLogsRead,
	oauth.ScopeVariablesRead,
	oauth.ScopeVariablesWrite,
	oauth.ScopeCapabilitiesRead,
	oauth.ScopeCapabilitiesWrite,
	oauth.ScopePreviewsAccess,
	oauth.ScopeSandboxesRead,
	oauth.ScopeSandboxesWrite,
}

// AllowedScope reports whether s is permitted for a machine token.
func AllowedScope(s string) bool {
	return slices.Contains(AllowedScopes, s)
}

// NewMachineSecret creates a new bmt_ secret, its SHA-256 hash, and its last 4 characters.
func NewMachineSecret() (secret string, hash []byte, last4 string) {
	return newSecret(MachinePrefix)
}

// NewDeployHookSecret creates a new bdh_ secret, its SHA-256 hash, and its last 4 characters.
func NewDeployHookSecret() (secret string, hash []byte, last4 string) {
	return newSecret(DeployHookPrefix)
}

// NewGrantSecret creates a new bdg_ deploy grant secret and its SHA-256 hash.
func NewGrantSecret() (secret string, hash []byte) {
	secret, hash, _ = newSecret(GrantPrefix)
	return secret, hash
}

func newSecret(prefix string) (secret string, hash []byte, last4 string) {
	b := make([]byte, tokenRandomBytes)
	if _, err := rand.Read(b); err != nil {
		panic("machinetokens: crypto/rand failed: " + err.Error())
	}
	secret = prefix + base64.RawURLEncoding.EncodeToString(b)
	sum := sha256.Sum256([]byte(secret))
	return secret, sum[:], secret[len(secret)-4:]
}

// Hash returns the SHA-256 digest of a raw token string.
func Hash(secret string) []byte {
	sum := sha256.Sum256([]byte(secret))
	return sum[:]
}

// ValidFormat reports whether secret has the expected prefix and 256-bit base64url body length.
func ValidFormat(prefix, secret string) bool {
	if !strings.HasPrefix(secret, prefix) || len(secret) != len(prefix)+tokenEncodedLen {
		return false
	}
	for _, r := range secret[len(prefix):] {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// ParseCIDRs validates and normalizes CIDR prefixes (unmapping IPv4-mapped IPv6 prefixes).
func ParseCIDRs(raw []string) ([]netip.Prefix, []string, error) {
	if len(raw) == 0 {
		return nil, []string{}, nil
	}
	prefixes := make([]netip.Prefix, 0, len(raw))
	norm := make([]string, 0, len(raw))
	for _, s := range raw {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid CIDR %q: %w", s, core.ErrInvalid)
		}
		a := p.Addr()
		if a.Is4In6() {
			if p.Bits() < 96 {
				return nil, nil, fmt.Errorf("invalid CIDR %q: %w", s, core.ErrInvalid)
			}
			p = netip.PrefixFrom(a.Unmap(), p.Bits()-96)
		}
		p = p.Masked()
		cs := p.String()
		if !slices.Contains(norm, cs) {
			prefixes = append(prefixes, p)
			norm = append(norm, cs)
		}
	}
	return prefixes, norm, nil
}

// Authenticator authenticates bmt_ bearer tokens and throttles last_used_at updates.
type Authenticator struct {
	Store store.Store
	Now   func() time.Time

	mu        sync.Mutex
	lastTouch map[string]time.Time
}

// New returns a machine token authenticator.
func New(st store.Store, now func() time.Time) *Authenticator {
	if now == nil {
		now = time.Now
	}
	return &Authenticator{
		Store:     st,
		Now:       now,
		lastTouch: map[string]time.Time{},
	}
}

func (a *Authenticator) now() time.Time {
	if a.Now != nil {
		return a.Now().UTC()
	}
	return time.Now().UTC()
}

// GrantScopes are what every deploy grant holds. The API narrows it further to a list of routes.
var GrantScopes = []string{oauth.ScopeDeploy, oauth.ScopeServicesRead, oauth.ScopeLogsRead}

// authenticateGrant resolves a bdg_ deploy grant. It acts as an engineer, limited to the
// service and environment of its trust.
func (a *Authenticator) authenticateGrant(ctx context.Context, token string) (*auth.Bearer, error) {
	bad := fmt.Errorf("invalid or expired deploy grant: %w", core.ErrUnauthorized)
	if !ValidFormat(GrantPrefix, token) {
		return nil, bad
	}
	g, err := a.Store.System().DeployGrantByHash(ctx, Hash(token))
	if errors.Is(err, core.ErrNotFound) || err == nil && !a.now().Before(g.ExpiresAt) {
		return nil, bad
	}
	if err != nil {
		return nil, err
	}
	t, err := a.Store.Org(g.OrgID).DeployTrust(ctx, g.TrustID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, bad
	}
	if err != nil {
		return nil, err
	}
	name := "github:" + t.Repository
	return &auth.Bearer{
		User:           &core.User{ID: "trust:" + t.ID, Email: name, Name: name},
		ClientID:       "deploy-grant",
		Resource:       store.TokenResourceMachine,
		OrgIDs:         []string{t.OrgID},
		Scopes:         slices.Clone(GrantScopes),
		MachineTokenID: g.ID,
		ProjectID:      t.ProjectID,
		MachineRole:    core.RoleEng,
		Deploy:         &auth.DeployTarget{ServiceID: t.ServiceID, EnvironmentID: t.EnvironmentID},
	}, nil
}

// AuthenticateBearer resolves a bmt_ machine token or bdg_ deploy grant into an auth.Bearer.
func (a *Authenticator) AuthenticateBearer(ctx context.Context, token string) (*auth.Bearer, error) {
	if a != nil && a.Store != nil && strings.HasPrefix(token, GrantPrefix) {
		return a.authenticateGrant(ctx, token)
	}
	if a == nil || a.Store == nil || !ValidFormat(MachinePrefix, token) {
		return nil, fmt.Errorf("invalid machine token: %w", core.ErrUnauthorized)
	}
	mt, err := a.Store.System().MachineTokenByHash(ctx, Hash(token))
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return nil, fmt.Errorf("invalid or expired machine token: %w", core.ErrUnauthorized)
		}
		return nil, err
	}
	now := a.now()
	if !mt.Usable(now) {
		return nil, fmt.Errorf("invalid or expired machine token: %w", core.ErrUnauthorized)
	}
	role := core.NormalizeRole(mt.Role)
	if role != core.RoleViewer && role != core.RoleEng && role != core.RoleQA {
		return nil, fmt.Errorf("invalid machine token role: %w", core.ErrUnauthorized)
	}
	mt.Role = role
	// Verify org (and optional project) still exist.
	os := a.Store.Org(mt.OrgID)
	if _, err := os.Get(ctx); err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return nil, fmt.Errorf("invalid machine token: %w", core.ErrUnauthorized)
		}
		return nil, err
	}
	if mt.ProjectID != "" {
		p, err := os.Project(ctx, mt.ProjectID)
		if err != nil {
			if errors.Is(err, core.ErrNotFound) {
				return nil, fmt.Errorf("invalid machine token: %w", core.ErrUnauthorized)
			}
			return nil, err
		}
		if p.Deleting {
			return nil, fmt.Errorf("invalid machine token: %w", core.ErrUnauthorized)
		}
	}

	scopes := make([]string, 0, len(mt.Scopes))
	for _, sc := range mt.Scopes {
		if AllowedScope(sc) {
			scopes = append(scopes, sc)
		}
	}
	cidrs, _, err := ParseCIDRs(mt.AllowCIDRs)
	if err != nil {
		return nil, fmt.Errorf("invalid machine token CIDR policy: %w", core.ErrUnauthorized)
	}

	orgID, tokenID := mt.OrgID, mt.ID
	return &auth.Bearer{
		User: &core.User{
			ID:    "token:" + mt.ID,
			Email: "token:" + mt.Name,
			Name:  mt.Name,
		},
		ClientID:       "machine-token",
		Resource:       store.TokenResourceMachine,
		OrgIDs:         []string{mt.OrgID},
		Scopes:         scopes,
		MachineTokenID: mt.ID,
		ProjectID:      mt.ProjectID,
		MachineRole:    mt.Role,
		AllowCIDRs:     cidrs,
		OnAuthenticated: func(ctx context.Context) {
			a.touchIfDue(ctx, orgID, tokenID, now)
		},
	}, nil
}

func (a *Authenticator) touchIfDue(ctx context.Context, orgID, tokenID string, now time.Time) {
	a.mu.Lock()
	if prev, ok := a.lastTouch[tokenID]; ok && now.Sub(prev) < touchThrottle {
		a.mu.Unlock()
		return
	}
	if len(a.lastTouch) >= maxTouchEntries {
		for k, t := range a.lastTouch {
			if now.Sub(t) >= touchThrottle {
				delete(a.lastTouch, k)
			}
		}
		if len(a.lastTouch) >= maxTouchEntries {
			clear(a.lastTouch)
		}
	}
	a.lastTouch[tokenID] = now
	a.mu.Unlock()

	_ = a.Store.Org(orgID).TouchMachineToken(ctx, tokenID, now)
}
