package auth

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/evumi/berth/internal/core"
)

// Bearer is a request authenticated with an OAuth access token instead of the session
// cookie. What it may do is the user's role ∩ Scopes ∩ OrgIDs.
type Bearer struct {
	User     *core.User
	GrantID  string
	ClientID string
	// Resource is the grant's audience (store.OAuthResourceMCP or "").
	Resource string
	OrgIDs   []string
	// Scopes are the grant's effective scopes at the time of the request: expired high-risk
	// scopes are already gone.
	Scopes []string
}

func (b *Bearer) HasScope(s string) bool { return slices.Contains(b.Scopes, s) }
func (b *Bearer) HasOrg(id string) bool  { return slices.Contains(b.OrgIDs, id) }

// BearerAuthenticator resolves "Authorization: Bearer <token>". It returns an error wrapping
// core.ErrUnauthorized for a token that is unknown, expired or revoked.
type BearerAuthenticator interface {
	AuthenticateBearer(ctx context.Context, token string) (*Bearer, error)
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
