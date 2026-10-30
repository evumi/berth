package auth

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/evumi/berth/internal/core"
)

// Bearer is a request authenticated with an OAuth access token instead of the session
// cookie. What it may do is the user's role ∩ Scopes ∩ OrgIDs.
type Bearer struct {
	User    *core.User
	GrantID string
	OrgIDs  []string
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
