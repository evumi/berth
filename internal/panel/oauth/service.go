// Package oauth makes the panel an OpenID Provider for the Berth CLI: device flow and
// authorization code + PKCE for sign-in, opaque bto_/btr_ tokens bound to a grant the user
// chose on the consent page (orgs, scopes, high-risk expiry). The protocol endpoints come
// from zitadel/oidc's op package; grants and tokens live in the store.
package oauth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	// ClientID is the one registered client: the Berth CLI, a public native app.
	ClientID = "berth-cli"
	// Path is where Handler is mounted; the issuer is the panel URL + Path.
	Path = "/oauth"
	// ConsentPath is the web page that shows a pending sign-in.
	ConsentPath = "/cli/authorize"

	AccessTTL    = time.Hour
	RefreshTTL   = 30 * 24 * time.Hour
	PollInterval = 5 * time.Second
	// touchEvery throttles last_used_at writes.
	touchEvery    = time.Minute
	maxDeviceName = 64
)

// Store is what the provider needs from the system store.
type Store interface {
	store.OAuthSystemStore
	UserByID(ctx context.Context, id string) (*core.User, error)
}

type Config struct {
	Store     Store
	MasterKey []byte
	// PanelURL is the panel's current base URL (panelurl.Provider.URL).
	PanelURL func() string
	// DCR turns on dynamic client registration at Path+RegisterPath.
	DCR bool
	// MetadataClient fetches client metadata documents (nil: MetadataHTTPClient). Tests
	// pass one that reaches loopback.
	MetadataClient *http.Client
	// ClientIP extracts the client IP for rate limiting (nil: auth.ClientIP).
	ClientIP func(*http.Request) string
	Now      func() time.Time
	Log      *slog.Logger
}

type Service struct {
	store    Store
	now      func() time.Time
	panelURL func() string
	clientIP func(*http.Request) string
	log      *slog.Logger
	pending  *pendingStore
	key      *signingKey
	crypto   *tokenCrypto
	provider *op.Provider
	dcr      bool
	clients  *clientRegistry
	// registrations limits client registrations per IP.
	registrations *windowLimiter

	touchMu sync.Mutex
	touched map[string]time.Time
}

func New(cfg Config) (*Service, error) {
	if cfg.Store == nil || len(cfg.MasterKey) == 0 || cfg.PanelURL == nil {
		return nil, errors.New("oauth: store, master key and panel URL are required")
	}
	s := &Service{
		store:    cfg.Store,
		now:      cfg.Now,
		panelURL: cfg.PanelURL,
		clientIP: cfg.ClientIP,
		log:      cfg.Log,
		key:      newSigningKey(cfg.MasterKey),
		crypto:   newTokenCrypto(cfg.MasterKey),
		touched:  map[string]time.Time{},
		dcr:      cfg.DCR,
	}
	if s.clientIP == nil {
		s.clientIP = auth.ClientIP
	}
	if s.now == nil {
		s.now = time.Now
	}
	s.clients = newClientRegistry(cfg.Store, cfg.MetadataClient, s.now)
	s.registrations = newWindowLimiter(registerPerIP, registerWindow, s.now)
	if s.log == nil {
		s.log = slog.Default()
	}
	s.pending = newPendingStore(s.now)

	supported := slices.Clone(standardScopes)
	for _, sc := range Catalog {
		supported = append(supported, sc.Name)
	}
	config := &op.Config{
		CodeMethodS256:        true,
		GrantTypeRefreshToken: true,
		SupportedScopes:       supported,
		DeviceAuthorization: op.DeviceAuthorizationConfig{
			Lifetime:     pendingTTL,
			PollInterval: PollInterval,
			UserFormPath: ConsentPath,
			UserCode:     op.UserCodeBase20,
		},
	}
	issuer := func(bool) (op.IssuerFromRequest, error) {
		return func(*http.Request) string { return s.Issuer() }, nil
	}
	p, err := op.NewProvider(config, &storage{s}, issuer,
		op.WithCrypto(s.crypto),
		op.WithCustomEndpoints(op.NewEndpoint("authorize"), op.NewEndpoint("token"), op.NewEndpoint("userinfo"),
			op.NewEndpoint("revoke"), op.NewEndpoint("end_session"), op.NewEndpoint("keys")),
		op.WithCustomIntrospectionEndpoint(op.NewEndpoint("introspect")),
		op.WithCustomDeviceAuthorizationEndpoint(op.NewEndpoint("device_authorization")),
		op.WithHttpInterceptors(s.interceptor),
	)
	if err != nil {
		return nil, fmt.Errorf("oauth provider: %w", err)
	}
	s.provider = p
	return s, nil
}

// Issuer is the panel's current URL + Path; it follows panel domain changes.
func (s *Service) Issuer() string { return strings.TrimSuffix(s.panelURL(), "/") + Path }

// Handler serves discovery, authorize, token, device_authorization, userinfo, revoke, keys
// and register. Mount it at Path + "/".
func (s *Service) Handler() http.Handler {
	return http.StripPrefix(Path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case RegisterPath:
			s.register(w, r)
			return
		case "/.well-known/openid-configuration", "/.well-known/oauth-authorization-server":
			s.serveDiscovery(w, r)
			return
		case "/token", "/revoke":
			// Browser-based MCP clients exchange codes from their own origin.
			corsOpen(w)
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		s.provider.ServeHTTP(w, r)
	}))
}

// MCPPath is where the panel serves MCP; the panel URL + MCPPath is the only resource
// (RFC 8707) a token can be bound to.
const MCPPath = "/mcp"

// MCPResource is the resource identifier of the panel's /mcp endpoint.
func (s *Service) MCPResource() string { return strings.TrimSuffix(s.panelURL(), "/") + MCPPath }

// ClientInfo describes a client for the consent page and the list of authorized clients. It
// never fetches: a metadata document client not in the cache is named by its host.
func (s *Service) ClientInfo(ctx context.Context, clientID string) ClientInfo {
	return s.clients.info(ctx, clientID)
}

// resourceFor maps the RFC 8707 resource parameters of a request to a grant audience. The
// CLI may omit it (a general API grant); a third-party client must name /mcp, so it can never
// get a token /api/v1 accepts.
func (s *Service) resourceFor(clientID string, requested []string) (string, error) {
	switch len(requested) {
	case 0:
		if IsThirdParty(clientID) {
			return "", errInvalidTarget("resource=" + s.MCPResource() + " is required")
		}
		return "", nil
	case 1:
		if strings.TrimSuffix(requested[0], "/") == s.MCPResource() {
			return store.OAuthResourceMCP, nil
		}
	}
	return "", errInvalidTarget("the only resource this server issues tokens for is " + s.MCPResource())
}

func errInvalidTarget(desc string) *oidc.Error {
	return &oidc.Error{ErrorType: oidc.InvalidTarget, Description: desc}
}

// Run purges expired tokens until ctx ends.
func (s *Service) Run(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		if n, err := s.store.PurgeOAuthTokens(ctx, s.now()); err != nil && ctx.Err() == nil {
			s.log.ErrorContext(ctx, "purge oauth tokens", "err", err)
		} else if n > 0 {
			s.log.InfoContext(ctx, "purged oauth tokens", "count", n)
		}
		if n, err := s.store.PurgeOAuthClients(ctx, s.now().Add(-clientUnusedAfter)); err != nil && ctx.Err() == nil {
			s.log.ErrorContext(ctx, "purge oauth clients", "err", err)
		} else if n > 0 {
			s.log.InfoContext(ctx, "purged unused oauth clients", "count", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// interceptor runs in front of op. It records who is asking (the consent page shows it) and
// the RFC 8707 resource parameters, which op does not read. A third-party authorize request
// without a scope gets the MCP defaults (op refuses an empty scope) and always offline_access,
// so it receives a refresh token.
func (s *Service) interceptor(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o := Origin{IP: s.clientIP(r), UserAgent: clip(r.UserAgent(), 200)}
		var resource []string
		switch {
		case strings.HasSuffix(r.URL.Path, "/device_authorization") && r.Method == http.MethodPost:
			o.DeviceName = SanitizeDeviceName(r.PostFormValue("device_name"))
		case strings.HasSuffix(r.URL.Path, "/authorize"):
			if err := r.ParseForm(); err == nil {
				o.DeviceName = SanitizeDeviceName(r.Form.Get("device_name"))
				resource = r.Form["resource"]
				if id := r.Form.Get("client_id"); id != "" && IsThirdParty(id) {
					scopes := strings.Fields(r.Form.Get("scope"))
					if len(catalogScopes(scopes)) == 0 {
						scopes = append(scopes, MCPDefaultScopes()...)
					}
					if !slices.Contains(scopes, oidc.ScopeOfflineAccess) {
						scopes = append(scopes, oidc.ScopeOfflineAccess)
					}
					r.Form.Set("scope", strings.Join(scopes, " "))
				}
			}
		case strings.HasSuffix(r.URL.Path, "/token") && r.Method == http.MethodPost:
			if err := r.ParseForm(); err == nil {
				resource = r.PostForm["resource"]
			}
		}
		ctx := withOrigin(r.Context(), o)
		ctx = context.WithValue(ctx, resourceKey{}, slices.Clone(resource))
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

type resourceKey struct{}

func resourcesFrom(ctx context.Context) []string {
	v, _ := ctx.Value(resourceKey{}).([]string)
	return v
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// SanitizeDeviceName keeps a client-supplied label printable and short.
func SanitizeDeviceName(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	return clip(strings.TrimSpace(s), maxDeviceName)
}

// Pending returns a sign-in the user can still approve or deny.
func (s *Service) Pending(id string) (*Pending, error) { return s.pending.get(id) }

// PendingByUserCode finds a device sign-in by the code shown in the terminal.
func (s *Service) PendingByUserCode(code string) (*Pending, error) {
	return s.pending.byUserCode(code)
}

// InputError is an approval the consent page should not have sent.
type InputError struct {
	Field   string
	Message string
}

func (e *InputError) Error() string { return e.Field + ": " + e.Message }

// Approval is the user's decision on the consent page. The caller has already checked that
// the user is a member of every org, may grant platform:admin and re-entered the password
// for step-up scopes.
type Approval struct {
	// ClientID is the client asking; Approve takes it from the pending request.
	ClientID    string
	UserID      string
	OrgIDs      []string
	Scopes      []string
	HighRiskTTL time.Duration
	DeviceName  string
}

// Approved tells the consent page what to do next.
type Approved struct {
	Grant *store.OAuthGrant
	// Redirect is where the browser goes next in the browser flow ("" for the device flow,
	// where the CLI picks the tokens up on its next poll).
	Redirect string
}

// NormalizeApproval validates and deduplicates scopes and orgs and works out the high-risk
// expiry.
func NormalizeApproval(a Approval, now time.Time) (scopes, orgs []string, highRiskExpires time.Time, err error) {
	highRisk := false
	for _, name := range a.Scopes {
		sc, ok := LookupScope(name)
		if !ok {
			return nil, nil, time.Time{}, &InputError{Field: "scopes", Message: "unknown scope " + name}
		}
		if a.ClientID != "" && !GrantableTo(a.ClientID, name) {
			return nil, nil, time.Time{}, &InputError{Field: "scopes", Message: name + " cannot be granted to this client"}
		}
		if !slices.Contains(scopes, name) {
			scopes = append(scopes, name)
		}
		highRisk = highRisk || sc.HighRisk
	}
	if len(scopes) == 0 {
		return nil, nil, time.Time{}, &InputError{Field: "scopes", Message: "choose at least one permission"}
	}
	for _, id := range a.OrgIDs {
		if id != "" && !slices.Contains(orgs, id) {
			orgs = append(orgs, id)
		}
	}
	if len(orgs) == 0 {
		return nil, nil, time.Time{}, &InputError{Field: "orgs", Message: "choose at least one organization"}
	}
	if highRisk {
		ttls := HighRiskTTLsFor(a.ClientID)
		ttl := a.HighRiskTTL
		if ttl == 0 {
			ttl = ttls[len(ttls)-1]
		}
		if !slices.Contains(ttls, ttl) {
			msg := "must be 1h, 24h or 168h"
			if IsThirdParty(a.ClientID) && a.ClientID != "" {
				msg = "must be 1h or 24h for this client"
			}
			return nil, nil, time.Time{}, &InputError{Field: "high_risk_ttl", Message: msg}
		}
		highRiskExpires = now.Add(ttl)
	}
	return scopes, orgs, highRiskExpires, nil
}

// Approve creates the grant and lets the waiting client finish signing in.
func (s *Service) Approve(ctx context.Context, id string, a Approval) (*Approved, error) {
	t := s.now()
	p, err := s.pending.beginApproval(id)
	if err != nil {
		return nil, err
	}
	a.ClientID = p.ClientID
	scopes, orgs, hrExp, err := NormalizeApproval(a, t)
	if err != nil {
		s.pending.abortApproval(id)
		return nil, err
	}
	name := SanitizeDeviceName(a.DeviceName)
	if name == "" {
		name = p.Origin.DeviceName
	}
	if name == "" && IsThirdParty(p.ClientID) {
		name = s.ClientInfo(ctx, p.ClientID).Name
	}
	g := &store.OAuthGrant{UserID: a.UserID, ClientID: p.ClientID, DeviceName: name, Resource: p.Resource, Scopes: scopes, OrgIDs: orgs,
		HighRiskExpiresAt: hrExp, CreatedAt: t}
	if err := s.store.CreateOAuthGrant(ctx, g); err != nil {
		s.pending.abortApproval(id)
		return nil, err
	}
	s.pending.finishApproval(id, a.UserID, g.ID, scopes)
	out := &Approved{Grant: g}
	if p.Kind == KindBrowser {
		out.Redirect = op.AuthCallbackURL(s.provider)(op.ContextWithIssuer(ctx, s.Issuer()), id)
	}
	return out, nil
}

// Deny ends the sign-in. In the browser flow it returns where to send the browser: back to
// the CLI's loopback listener with error=access_denied.
func (s *Service) Deny(_ context.Context, id string) (redirect string, err error) {
	a, err := s.pending.deny(id)
	if err != nil || a == nil {
		return "", err
	}
	u, err := url.Parse(a.redirectURI)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("error", "access_denied")
	q.Set("error_description", "the user denied the request")
	if a.state != "" {
		q.Set("state", a.state)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

var errBadToken = fmt.Errorf("invalid or expired access token: %w", core.ErrUnauthorized)

// AuthenticateBearer implements auth.BearerAuthenticator.
func (s *Service) AuthenticateBearer(ctx context.Context, token string) (*auth.Bearer, error) {
	if !strings.HasPrefix(token, AccessPrefix) || len(token) > 128 {
		return nil, errBadToken
	}
	t := s.now()
	g, err := s.grantForToken(ctx, auth.HashToken(token), store.OAuthAccess, t)
	if err != nil {
		return nil, err
	}
	u, err := s.store.UserByID(ctx, g.UserID)
	if err != nil {
		return nil, notFoundAs(err, errBadToken)
	}
	s.touch(ctx, g.ID, t)
	return &auth.Bearer{User: u, GrantID: g.ID, ClientID: g.ClientID, Resource: g.Resource, OrgIDs: g.OrgIDs, Scopes: EffectiveScopes(g, t)}, nil
}

func notFoundAs(err, as error) error {
	if errors.Is(err, core.ErrNotFound) {
		return as
	}
	return err
}

// grantForToken loads the live grant of an unexpired token of the given kind.
func (s *Service) grantForToken(ctx context.Context, hash []byte, kind store.OAuthTokenKind, t time.Time) (*store.OAuthGrant, error) {
	tok, err := s.store.OAuthToken(ctx, hash, t)
	if err != nil {
		return nil, notFoundAs(err, errBadToken)
	}
	if tok.Kind != kind {
		return nil, errBadToken
	}
	g, err := s.store.OAuthGrant(ctx, tok.GrantID)
	if err != nil {
		return nil, notFoundAs(err, errBadToken)
	}
	return g, nil
}

func (s *Service) touch(ctx context.Context, grantID string, t time.Time) {
	s.touchMu.Lock()
	last, ok := s.touched[grantID]
	due := !ok || t.Sub(last) >= touchEvery
	if due {
		s.touched[grantID] = t
		if len(s.touched) > 10000 {
			clear(s.touched)
		}
	}
	s.touchMu.Unlock()
	if !due {
		return
	}
	if err := s.store.TouchOAuthGrant(ctx, grantID, t); err != nil && !errors.Is(err, core.ErrNotFound) {
		s.log.WarnContext(ctx, "touch oauth grant", "err", err)
	}
}

// touchClient keeps a registered client in use, so the 30-day cleanup leaves it alone.
func (s *Service) touchClient(ctx context.Context, id string) {
	t := s.now()
	key := "client:" + id
	s.touchMu.Lock()
	last, ok := s.touched[key]
	due := !ok || t.Sub(last) >= time.Hour
	if due {
		s.touched[key] = t
	}
	s.touchMu.Unlock()
	if !due {
		return
	}
	if err := s.store.TouchOAuthClient(ctx, id, t); err != nil && !errors.Is(err, core.ErrNotFound) {
		s.log.WarnContext(ctx, "touch oauth client", "err", err)
	}
}

// newAccess mints an access token. The returned ID is what op wraps into "bto_<id>".
func (s *Service) newAccess(grantID string, t time.Time) (string, *store.OAuthToken) {
	id := randomID(32)
	return id, &store.OAuthToken{Hash: auth.HashToken(AccessPrefix + id), GrantID: grantID, Kind: store.OAuthAccess,
		CreatedAt: t, ExpiresAt: t.Add(AccessTTL)}
}

func (s *Service) newRefresh(grantID string, t time.Time) (string, *store.OAuthToken) {
	tok := RefreshPrefix + randomID(32)
	return tok, &store.OAuthToken{Hash: auth.HashToken(tok), GrantID: grantID, Kind: store.OAuthRefresh,
		CreatedAt: t, ExpiresAt: t.Add(RefreshTTL)}
}

// grantFor finds the grant behind any token request op hands to storage.
func (s *Service) grantFor(req op.TokenRequest) (string, error) {
	var id string
	switch r := req.(type) {
	case *authRequest:
		id = r.grantID
	case *refreshRequest:
		id = r.grantID
	case *op.DeviceAuthorizationState:
		id, _ = s.pending.takeIssued(r)
	}
	if id == "" {
		return "", oidc.ErrInvalidGrant().WithDescription("the sign-in was not approved")
	}
	return id, nil
}
