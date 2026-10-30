package oauth

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/store"
)

// storage adapts Service to op.Storage. Requests in flight are in s.pending; grants and
// tokens are in the database.
type storage struct{ s *Service }

var (
	_ op.Storage                    = (*storage)(nil)
	_ op.DeviceAuthorizationStorage = (*storage)(nil)
	_ op.CanSetUserinfoFromRequest  = (*storage)(nil)
)

var errNoSecretClients = errors.New("there are no confidential clients")

// --- authorization code flow ---

func (st *storage) CreateAuthRequest(ctx context.Context, req *oidc.AuthRequest, _ string) (op.AuthRequest, error) {
	// Public client: PKCE with S256 is mandatory, plain is not accepted.
	if req.CodeChallenge == "" || req.CodeChallengeMethod != oidc.CodeChallengeMethodS256 {
		return nil, oidc.ErrInvalidRequest().WithDescription("PKCE with code_challenge_method=S256 is required")
	}
	a, err := st.s.pending.addAuth(ctx, req)
	if err != nil {
		return nil, oidc.ErrServerError().WithParent(err).WithDescription("too many sign-ins in progress")
	}
	return a, nil
}

func (st *storage) AuthRequestByID(_ context.Context, id string) (op.AuthRequest, error) {
	return st.s.pending.authByID(id)
}

func (st *storage) AuthRequestByCode(_ context.Context, code string) (op.AuthRequest, error) {
	return st.s.pending.authByCode(code)
}

func (st *storage) SaveAuthCode(_ context.Context, id, code string) error {
	return st.s.pending.saveCode(id, code)
}

func (st *storage) DeleteAuthRequest(_ context.Context, id string) error {
	st.s.pending.remove(id)
	return nil
}

// --- device flow ---

func (st *storage) StoreDeviceAuthorization(ctx context.Context, clientID, deviceCode, userCode string, expires time.Time, scopes []string) error {
	err := st.s.pending.addDevice(ctx, clientID, deviceCode, userCode, expires, scopes)
	// op would answer any storage error with a 500; a full quota is the client's cue to back off.
	if errors.Is(err, core.ErrQuotaExceeded) {
		return oidc.ErrSlowDown().WithParent(err).WithDescription("too many sign-ins in progress; try again later")
	}
	return err
}

func (st *storage) GetDeviceAuthorizatonState(_ context.Context, clientID, deviceCode string) (*op.DeviceAuthorizationState, error) {
	// A little slack so a client polling on the dot is not told to slow down.
	return st.s.pending.deviceState(clientID, deviceCode, PollInterval*4/5)
}

// --- tokens ---

func (st *storage) CreateAccessToken(ctx context.Context, req op.TokenRequest) (string, time.Time, error) {
	grantID, err := st.s.grantFor(req)
	if err != nil {
		return "", time.Time{}, err
	}
	id, tok := st.s.newAccess(grantID, st.s.now())
	if err := st.s.store.CreateOAuthTokens(ctx, tok); err != nil {
		return "", time.Time{}, tokenStoreError(err)
	}
	return id, tok.ExpiresAt, nil
}

func (st *storage) CreateAccessAndRefreshTokens(ctx context.Context, req op.TokenRequest, current string) (string, string, time.Time, error) {
	grantID, err := st.s.grantFor(req)
	if err != nil {
		return "", "", time.Time{}, err
	}
	t := st.s.now()
	id, access := st.s.newAccess(grantID, t)
	refresh, rtok := st.s.newRefresh(grantID, t)
	if current == "" {
		err = st.s.store.CreateOAuthTokens(ctx, access, rtok)
	} else {
		err = st.s.store.RotateOAuthRefresh(ctx, auth.HashToken(current), t, access, rtok)
	}
	if err != nil {
		return "", "", time.Time{}, tokenStoreError(err)
	}
	return id, refresh, access.ExpiresAt, nil
}

func tokenStoreError(err error) error {
	switch {
	case errors.Is(err, core.ErrConflict):
		return oidc.ErrInvalidGrant().WithParent(err).WithDescription("refresh token reused; the grant has been revoked")
	case errors.Is(err, core.ErrNotFound):
		return oidc.ErrInvalidGrant().WithParent(err).WithDescription("the grant has been revoked")
	}
	return err
}

// refreshRequest is a refresh_token grant; its scopes are the grant's effective scopes now,
// so an expired high-risk scope is not renewed.
type refreshRequest struct {
	grantID  string
	userID   string
	clientID string
	authTime time.Time
	scopes   []string
}

func (r *refreshRequest) GetAMR() []string          { return []string{"pwd"} }
func (r *refreshRequest) GetAudience() []string     { return []string{r.clientID} }
func (r *refreshRequest) GetAuthTime() time.Time    { return r.authTime }
func (r *refreshRequest) GetClientID() string       { return r.clientID }
func (r *refreshRequest) GetScopes() []string       { return r.scopes }
func (r *refreshRequest) GetSubject() string        { return r.userID }
func (r *refreshRequest) SetCurrentScopes([]string) {}

func (st *storage) TokenRequestByRefreshToken(ctx context.Context, token string) (op.RefreshTokenRequest, error) {
	if !strings.HasPrefix(token, RefreshPrefix) {
		return nil, op.ErrInvalidRefreshToken
	}
	t := st.s.now()
	// A spent refresh token still resolves here: RotateOAuthRefresh is what detects the
	// replay and revokes the grant.
	g, err := st.s.grantForToken(ctx, auth.HashToken(token), store.OAuthRefresh, t)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", op.ErrInvalidRefreshToken, err)
	}
	return &refreshRequest{grantID: g.ID, userID: g.UserID, clientID: g.ClientID, authTime: g.CreatedAt,
		scopes: tokenScopes([]string{oidc.ScopeOpenID, oidc.ScopeOfflineAccess}, EffectiveScopes(g, t))}, nil
}

// TerminateSession is end_session. CLI sign-out revokes its refresh token instead, so an ID
// token (which is not a secret) cannot be used to end someone's grants.
func (st *storage) TerminateSession(context.Context, string, string) error { return nil }

// RevokeToken revokes the whole grant for a refresh token (sign-out) and just the token for
// an access token. Unknown tokens succeed, as RFC 7009 asks.
func (st *storage) RevokeToken(ctx context.Context, tokenOrID, _, _ string) *oidc.Error {
	t := st.s.now()
	if strings.HasPrefix(tokenOrID, RefreshPrefix) {
		g, err := st.s.grantForToken(ctx, auth.HashToken(tokenOrID), store.OAuthRefresh, t)
		if err != nil {
			if errors.Is(err, core.ErrUnauthorized) {
				return nil
			}
			return oidc.ErrServerError().WithParent(err)
		}
		if err := st.s.store.RevokeOAuthGrant(ctx, g.UserID, g.ID, t); err != nil && !errors.Is(err, core.ErrNotFound) {
			return oidc.ErrServerError().WithParent(err)
		}
		return nil
	}
	if err := st.s.store.DeleteOAuthToken(ctx, auth.HashToken(AccessPrefix+tokenOrID)); err != nil {
		return oidc.ErrServerError().WithParent(err)
	}
	return nil
}

func (st *storage) GetRefreshTokenInfo(ctx context.Context, _ string, token string) (string, string, error) {
	if !strings.HasPrefix(token, RefreshPrefix) {
		return "", "", op.ErrInvalidRefreshToken
	}
	g, err := st.s.grantForToken(ctx, auth.HashToken(token), store.OAuthRefresh, st.s.now())
	if err != nil {
		return "", "", op.ErrInvalidRefreshToken
	}
	return g.UserID, token, nil
}

// --- keys ---

func (st *storage) SigningKey(context.Context) (op.SigningKey, error) { return st.s.key, nil }
func (st *storage) SignatureAlgorithms(context.Context) ([]jose.SignatureAlgorithm, error) {
	return []jose.SignatureAlgorithm{jose.EdDSA}, nil
}
func (st *storage) KeySet(context.Context) ([]op.Key, error) {
	return []op.Key{publicKey{st.s.key}}, nil
}

// --- clients and claims ---

func (st *storage) GetClientByClientID(_ context.Context, id string) (op.Client, error) {
	if id != ClientID {
		return nil, fmt.Errorf("client %q: %w", id, core.ErrNotFound)
	}
	return cliClient{}, nil
}

func (st *storage) AuthorizeClientIDSecret(context.Context, string, string) error {
	return errNoSecretClients
}

func (st *storage) SetUserinfoFromScopes(context.Context, *oidc.UserInfo, string, string, []string) error {
	return nil
}

func setUserinfo(info *oidc.UserInfo, u *core.User, scopes []string) {
	info.Subject = u.ID
	if slices.Contains(scopes, oidc.ScopeEmail) {
		info.Email = u.Email
		info.EmailVerified = true
	}
	if slices.Contains(scopes, oidc.ScopeProfile) {
		info.Name = u.Name
	}
}

func (st *storage) SetUserinfoFromRequest(ctx context.Context, info *oidc.UserInfo, req op.IDTokenRequest, scopes []string) error {
	u, err := st.s.store.UserByID(ctx, req.GetSubject())
	if err != nil {
		return err
	}
	setUserinfo(info, u, scopes)
	return nil
}

// SetUserinfoFromToken serves /userinfo: the access token alone decides who this is.
func (st *storage) SetUserinfoFromToken(ctx context.Context, info *oidc.UserInfo, tokenID, _, _ string) error {
	g, err := st.s.grantForToken(ctx, auth.HashToken(AccessPrefix+tokenID), store.OAuthAccess, st.s.now())
	if err != nil {
		return err
	}
	u, err := st.s.store.UserByID(ctx, g.UserID)
	if err != nil {
		return err
	}
	setUserinfo(info, u, []string{oidc.ScopeEmail, oidc.ScopeProfile})
	return nil
}

func (st *storage) SetIntrospectionFromToken(ctx context.Context, resp *oidc.IntrospectionResponse, tokenID, _, clientID string) error {
	t := st.s.now()
	g, err := st.s.grantForToken(ctx, auth.HashToken(AccessPrefix+tokenID), store.OAuthAccess, t)
	if err != nil {
		return err
	}
	resp.Active = true
	resp.Scope = EffectiveScopes(g, t)
	resp.ClientID = g.ClientID
	resp.Subject = g.UserID
	resp.TokenType = oidc.BearerToken
	return nil
}

func (st *storage) GetPrivateClaimsFromScopes(context.Context, string, string, []string) (map[string]any, error) {
	return nil, nil
}

func (st *storage) GetKeyByIDAndClientID(context.Context, string, string) (*jose.JSONWebKey, error) {
	return nil, fmt.Errorf("client keys: %w", core.ErrNotFound)
}

func (st *storage) ValidateJWTProfileScopes(context.Context, string, []string) ([]string, error) {
	return nil, errors.New("jwt profile grant is not supported")
}

func (st *storage) Health(context.Context) error { return nil }

// cliClient is the Berth CLI: a public native client that signs in with the device flow or
// with authorization code + PKCE on a loopback redirect (any port, RFC 8252).
type cliClient struct{}

func (cliClient) GetID() string { return ClientID }
func (cliClient) RedirectURIs() []string {
	return []string{"http://127.0.0.1/callback", "http://[::1]/callback"}
}
func (cliClient) PostLogoutRedirectURIs() []string    { return nil }
func (cliClient) ApplicationType() op.ApplicationType { return op.ApplicationTypeNative }
func (cliClient) AuthMethod() oidc.AuthMethod         { return oidc.AuthMethodNone }
func (cliClient) ResponseTypes() []oidc.ResponseType {
	return []oidc.ResponseType{oidc.ResponseTypeCode}
}
func (cliClient) GrantTypes() []oidc.GrantType {
	return []oidc.GrantType{oidc.GrantTypeCode, oidc.GrantTypeRefreshToken, oidc.GrantTypeDeviceCode}
}
func (cliClient) LoginURL(id string) string           { return ConsentPath + "?request=" + url.QueryEscape(id) }
func (cliClient) AccessTokenType() op.AccessTokenType { return op.AccessTokenTypeBearer }
func (cliClient) IDTokenLifetime() time.Duration      { return AccessTTL }
func (cliClient) DevMode() bool                       { return false }
func (cliClient) RestrictAdditionalIdTokenScopes() func([]string) []string {
	return func(s []string) []string { return s }
}
func (cliClient) RestrictAdditionalAccessTokenScopes() func([]string) []string {
	return func(s []string) []string { return s }
}
func (cliClient) IsScopeAllowed(s string) bool {
	_, ok := LookupScope(s)
	return ok
}
func (cliClient) IDTokenUserinfoClaimsAssertion() bool { return false }
func (cliClient) ClockSkew() time.Duration             { return 0 }
