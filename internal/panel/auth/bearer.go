package auth

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"

	"github.com/evumi/berth/internal/core"
)

// Bearer is a request authenticated with an OAuth access token or a CI machine token instead
// of the session cookie. What it may do is the caller's role ∩ Scopes ∩ OrgIDs (and ProjectID
// / AllowCIDRs when set on a machine token).
type Bearer struct {
	User     *core.User
	GrantID  string
	ClientID string
	// Resource is the grant's audience (store.OAuthResourceMCP, store.TokenResourceMachine or "").
	Resource string
	OrgIDs   []string
	// Scopes are the grant's effective scopes at the time of the request: expired high-risk
	// scopes are already gone.
	Scopes []string
	// Machine token fields (set only for bmt_ machine tokens).
	MachineTokenID string
	ProjectID      string
	MachineRole    core.Role
	AllowCIDRs     []netip.Prefix
	// Deploy narrows a machine credential to one service and environment (bdg_ deploy grants).
	Deploy *DeployTarget
	// Single-sandbox scoped token fields (set only for bst_v1. tokens).
	SandboxID           string
	SandboxNodeID       string
	SandboxCaps         []string
	SandboxEpoch        int
	SandboxJTI          string
	SandboxExternalUser string
	// OnAuthenticated is an optional hook called after request-level checks (such as CIDR)
	// pass, e.g. to update throttled last_used_at.
	OnAuthenticated func(context.Context)
}

// DeployTarget is all a GitHub Actions deploy grant can reach.
type DeployTarget struct{ ServiceID, EnvironmentID string }

func (b *Bearer) HasScope(s string) bool { return slices.Contains(b.Scopes, s) }
func (b *Bearer) HasOrg(id string) bool  { return slices.Contains(b.OrgIDs, id) }
func (b *Bearer) IsMachine() bool        { return b != nil && b.MachineTokenID != "" }
func (b *Bearer) IsSandboxToken() bool   { return b != nil && b.SandboxID != "" }
func (b *Bearer) HasSandboxCap(c string) bool {
	return b != nil && slices.Contains(b.SandboxCaps, c)
}

// AllowsIP reports whether addr satisfies b.AllowCIDRs (always true when AllowCIDRs is empty).
func (b *Bearer) AllowsIP(addr netip.Addr, ok bool) bool {
	if len(b.AllowCIDRs) == 0 {
		return true
	}
	if !ok || !addr.IsValid() {
		return false
	}
	addr = addr.Unmap().WithZone("")
	for _, p := range b.AllowCIDRs {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// BearerAuthenticator resolves "Authorization: Bearer <token>". It returns an error wrapping
// core.ErrUnauthorized for a token that is unknown, expired or revoked.
type BearerAuthenticator interface {
	AuthenticateBearer(ctx context.Context, token string) (*Bearer, error)
}

// CompositeBearer dispatches bst_v1. sandbox tokens to Sandbox, bmt_ machine tokens and bdg_
// deploy grants to Machine, and all other bearer tokens to OAuth.
type CompositeBearer struct {
	Machine BearerAuthenticator
	OAuth   BearerAuthenticator
	Sandbox BearerAuthenticator
}

func (c CompositeBearer) AuthenticateBearer(ctx context.Context, token string) (*Bearer, error) {
	if strings.HasPrefix(token, "bst_v1.") {
		if c.Sandbox == nil {
			return nil, fmt.Errorf("sandbox tokens are not accepted here: %w", core.ErrUnauthorized)
		}
		return c.Sandbox.AuthenticateBearer(ctx, token)
	}
	if strings.HasPrefix(token, "bmt_") || strings.HasPrefix(token, "bdg_") {
		if c.Machine == nil {
			return nil, fmt.Errorf("machine tokens are not accepted here: %w", core.ErrUnauthorized)
		}
		return c.Machine.AuthenticateBearer(ctx, token)
	}
	if c.OAuth == nil {
		return nil, fmt.Errorf("bearer tokens are not accepted here: %w", core.ErrUnauthorized)
	}
	return c.OAuth.AuthenticateBearer(ctx, token)
}

const bearerKey ctxKey = 100

// BearerFrom returns the request's OAuth grant, or nil for cookie sessions.
func BearerFrom(ctx context.Context) *Bearer {
	b, _ := ctx.Value(bearerKey).(*Bearer)
	return b
}

// WithBearer is for tests and for code that authenticates by other means.
func WithBearer(ctx context.Context, b *Bearer) context.Context {
	return context.WithValue(WithUser(ctx, b.User), bearerKey, b)
}

type internalDispatchKey struct{}

// WithInternalDispatch marks a request the panel's /mcp endpoint builds and hands to the
// /api/v1 handler in-process. Only such requests accept MCP-audience tokens; the key type is
// unexported, so nothing that arrives over the network can carry the mark.
func WithInternalDispatch(ctx context.Context) context.Context {
	return context.WithValue(ctx, internalDispatchKey{}, true)
}

// IsInternalDispatch reports whether ctx was marked by WithInternalDispatch.
func IsInternalDispatch(ctx context.Context) bool {
	v, _ := ctx.Value(internalDispatchKey{}).(bool)
	return v
}

type preauthBearerKey struct{}

// WithPreauthenticatedBearer attaches a Bearer already authenticated by /mcp to an internal
// dispatch context so /api/v1 skips duplicate DB token lookups across batched MCP calls.
// LoadUser honors it ONLY when IsInternalDispatch(ctx) is also true.
func WithPreauthenticatedBearer(ctx context.Context, b *Bearer) context.Context {
	if b == nil {
		return ctx
	}
	return context.WithValue(ctx, preauthBearerKey{}, b)
}

func preauthenticatedBearer(ctx context.Context) *Bearer {
	if !IsInternalDispatch(ctx) {
		return nil
	}
	b, _ := ctx.Value(preauthBearerKey{}).(*Bearer)
	return b
}

type mcpCallKey struct{}

// MCPCall is the MCP tool call behind an internally dispatched request; the API audits
// changes and high-risk reads made through it as mcp.tool_called.
type MCPCall struct {
	Tool    string
	Command string
}

// WithMCPCall attaches the tool call to an internal dispatch context.
func WithMCPCall(ctx context.Context, c MCPCall) context.Context {
	return context.WithValue(ctx, mcpCallKey{}, c)
}

// MCPCallFrom returns the tool call of an internally dispatched request.
func MCPCallFrom(ctx context.Context) (MCPCall, bool) {
	if !IsInternalDispatch(ctx) {
		return MCPCall{}, false
	}
	c, ok := ctx.Value(mcpCallKey{}).(MCPCall)
	return c, ok
}

// ErrWrongAudience is an MCP-audience token presented outside the /mcp endpoint.
var ErrWrongAudience = fmt.Errorf("this token is only valid for the MCP endpoint: %w", core.ErrUnauthorized)

// bearerToken reports whether the request carries an Authorization header, and its bearer
// token. Any other scheme is reported with an empty token, which no authenticator accepts.
func bearerToken(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	if h == "" {
		return "", false
	}
	scheme, tok, _ := strings.Cut(h, " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return "", true
	}
	return strings.TrimSpace(tok), true
}
