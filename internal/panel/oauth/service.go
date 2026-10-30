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
	Now      func() time.Time
	Log      *slog.Logger
}

type Service struct {
	store    Store
	now      func() time.Time
	panelURL func() string
	log      *slog.Logger
	pending  *pendingStore
	key      *signingKey
	crypto   *tokenCrypto
	provider *op.Provider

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
		log:      cfg.Log,
		key:      newSigningKey(cfg.MasterKey),
		crypto:   newTokenCrypto(cfg.MasterKey),
		touched:  map[string]time.Time{},
	}
	if s.now == nil {
		s.now = time.Now
	}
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
		op.WithHttpInterceptors(originInterceptor),
	)
	if err != nil {
		return nil, fmt.Errorf("oauth provider: %w", err)
	}
	s.provider = p
	return s, nil
}

// Issuer is the panel's current URL + Path; it follows panel domain changes.
func (s *Service) Issuer() string { return strings.TrimSuffix(s.panelURL(), "/") + Path }

// Handler serves discovery, authorize, token, device_authorization, userinfo, revoke and keys.
// Mount it at Path + "/".
func (s *Service) Handler() http.Handler { return http.StripPrefix(Path, s.provider) }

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
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func originInterceptor(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o := Origin{IP: auth.ClientIP(r), UserAgent: clip(r.UserAgent(), 200)}
		switch {
		case strings.HasSuffix(r.URL.Path, "/device_authorization") && r.Method == http.MethodPost:
			o.DeviceName = SanitizeDeviceName(r.PostFormValue("device_name"))
		case strings.HasSuffix(r.URL.Path, "/authorize"):
			o.DeviceName = SanitizeDeviceName(r.URL.Query().Get("device_name"))
		}
		next.ServeHTTP(w, r.WithContext(withOrigin(r.Context(), o)))
	})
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
		ttl := a.HighRiskTTL
		if ttl == 0 {
			ttl = DefaultHighRiskTTL
		}
		if !slices.Contains(HighRiskTTLs, ttl) {
			return nil, nil, time.Time{}, &InputError{Field: "high_risk_ttl", Message: "must be 1h, 24h or 168h"}
		}
		highRiskExpires = now.Add(ttl)
	}
	return scopes, orgs, highRiskExpires, nil
}

// Approve creates the grant and lets the waiting client finish signing in.
func (s *Service) Approve(ctx context.Context, id string, a Approval) (*Approved, error) {
	t := s.now()
	scopes, orgs, hrExp, err := NormalizeApproval(a, t)
	if err != nil {
		return nil, err
	}
	p, err := s.pending.beginApproval(id)
	if err != nil {
		return nil, err
	}
	name := SanitizeDeviceName(a.DeviceName)
	if name == "" {
		name = p.Origin.DeviceName
	}
	g := &store.OAuthGrant{UserID: a.UserID, ClientID: p.ClientID, DeviceName: name, Scopes: scopes, OrgIDs: orgs,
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
	return &auth.Bearer{User: u, GrantID: g.ID, OrgIDs: g.OrgIDs, Scopes: EffectiveScopes(g, t)}, nil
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
