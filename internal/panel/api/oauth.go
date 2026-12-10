package api

// The consent page (/cli/authorize) and the user's list of authorized clients: the Berth CLI
// and third-party (MCP) clients. These routes are cookie-session only: an OAuth access token
// can never approve another sign-in or list grants (scopes.go maps none of them).

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/store"
)

// OAuthService is the panel's OpenID Provider (*oauth.Service).
type OAuthService interface {
	auth.BearerAuthenticator
	Pending(id string) (*oauth.Pending, error)
	PendingByUserCode(code string) (*oauth.Pending, error)
	Approve(ctx context.Context, id string, a oauth.Approval) (*oauth.Approved, error)
	Deny(ctx context.Context, id string) (string, error)
	// ClientInfo describes a client without fetching anything.
	ClientInfo(ctx context.Context, clientID string) oauth.ClientInfo
}

// Looking up user codes is how a phished code would be tried, and step-up is a password
// check: both are limited per user.
const (
	oauthLookupLimit  = 20
	oauthStepUpLimit  = 5
	oauthLimitWindow  = 5 * time.Minute
	oauthMaxBodyBytes = 16 << 10
)

func (s *server) oauthRoutes(r chi.Router) {
	r.Get("/oauth/device", s.oauthDeviceLookup)
	r.Get("/oauth/requests/{request}", s.oauthRequest)
	r.Post("/oauth/requests/{request}/approve", s.oauthApprove)
	r.Post("/oauth/requests/{request}/deny", s.oauthDeny)
	r.Get("/oauth/grants", s.listOAuthGrants)
	r.Delete("/oauth/grants/{grant}", s.revokeOAuthGrant)
}

func (s *server) oauthSvc(w http.ResponseWriter, r *http.Request) OAuthService {
	if s.d.OAuth == nil {
		s.writeError(w, r, unavailable("CLI sign-in"))
		return nil
	}
	return s.d.OAuth
}

func rateLimited(w http.ResponseWriter, wait time.Duration, msg string) error {
	w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
	return &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: msg}
}

type oauthOrgView struct {
	ID   string    `json:"id"`
	Slug string    `json:"slug"`
	Name string    `json:"name"`
	Role core.Role `json:"role"`
}

type oauthRequestView struct {
	Request    *oauth.Pending   `json:"request"`
	ClientName string           `json:"client_name"`
	Client     oauth.ClientInfo `json:"client"`
	// RedirectHost is where the browser goes back to after the decision ("" in the device flow).
	RedirectHost string `json:"redirect_host,omitempty"`
	// Scopes is the catalog this client may be granted, with its step-up and default policy.
	Scopes        []oauth.Scope  `json:"scopes"`
	HighRiskTTLs  []string       `json:"high_risk_ttls"`
	PlatformAdmin bool           `json:"platform_admin"`
	Orgs          []oauthOrgView `json:"orgs"`
}

func (s *server) writeOAuthRequest(w http.ResponseWriter, r *http.Request, p *oauth.Pending) {
	u := s.user(r)
	orgs, ms, err := s.d.Store.System().OrgsForUser(r.Context(), u.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	c := s.d.OAuth.ClientInfo(r.Context(), p.ClientID)
	v := oauthRequestView{Request: p, ClientName: c.Name, Client: c, Scopes: oauth.CatalogFor(p.ClientID),
		PlatformAdmin: s.isPlatformAdmin(r.Context(), u.ID), Orgs: make([]oauthOrgView, len(orgs))}
	if ru, err := url.Parse(p.RedirectURI); err == nil {
		v.RedirectHost = ru.Host
	}
	for _, d := range oauth.HighRiskTTLsFor(p.ClientID) {
		v.HighRiskTTLs = append(v.HighRiskTTLs, ttlString(d))
	}
	for i, o := range orgs {
		v.Orgs[i] = oauthOrgView{ID: o.ID, Slug: o.Slug, Name: o.Name, Role: ms[i].Role}
	}
	writeJSON(w, http.StatusOK, v)
}

// ttlString is "1h", "24h", "168h": what time.ParseDuration reads back.
func ttlString(d time.Duration) string { return strconv.Itoa(int(d.Hours())) + "h" }

func (s *server) oauthDeviceLookup(w http.ResponseWriter, r *http.Request) {
	svc := s.oauthSvc(w, r)
	if svc == nil {
		return
	}
	if ok, wait := s.oauthLookups.allow(s.user(r).ID, s.now()); !ok {
		s.writeError(w, r, rateLimited(w, wait, "too many code lookups; try again in a few minutes"))
		return
	}
	code := r.URL.Query().Get("user_code")
	if len(code) > 16 {
		s.writeError(w, r, notFound("code"))
		return
	}
	p, err := svc.PendingByUserCode(code)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.writeOAuthRequest(w, r, p)
}

func (s *server) oauthRequest(w http.ResponseWriter, r *http.Request) {
	svc := s.oauthSvc(w, r)
	if svc == nil {
		return
	}
	p, err := svc.Pending(chi.URLParam(r, "request"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.writeOAuthRequest(w, r, p)
}

type oauthApproveReq struct {
	Orgs        []string `json:"orgs"`
	Scopes      []string `json:"scopes"`
	HighRiskTTL string   `json:"high_risk_ttl"`
	Password    string   `json:"password"`
	DeviceName  string   `json:"device_name"`
}

func (s *server) oauthApprove(w http.ResponseWriter, r *http.Request) {
	svc := s.oauthSvc(w, r)
	if svc == nil {
		return
	}
	ctx := r.Context()
	u := s.user(r)
	var req oauthApproveReq
	if err := decode(w, r, &req, oauthMaxBodyBytes); err != nil {
		s.writeError(w, r, err)
		return
	}
	// The pending request names the client; its policy decides what may be granted.
	p, err := svc.Pending(chi.URLParam(r, "request"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	a := oauth.Approval{ClientID: p.ClientID, UserID: u.ID, OrgIDs: req.Orgs, Scopes: req.Scopes, DeviceName: req.DeviceName}
	if req.HighRiskTTL != "" {
		d, err := time.ParseDuration(req.HighRiskTTL)
		if err != nil {
			s.writeError(w, r, invalid("high_risk_ttl", "must be one of the offered lifetimes"))
			return
		}
		a.HighRiskTTL = d
	}
	scopes, orgs, _, err := oauth.NormalizeApproval(a, s.now())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	for _, id := range orgs {
		if _, err := s.d.Store.System().Membership(ctx, id, u.ID); err != nil {
			s.writeError(w, r, invalid("orgs", "you are not a member of one of the chosen organizations"))
			return
		}
	}
	stepUp := false
	for _, name := range scopes {
		sc, _ := oauth.LookupScope(name)
		if sc.PlatformAdmin && !s.isPlatformAdmin(ctx, u.ID) {
			s.writeError(w, r, forbidden("only platform admins can grant "+name))
			return
		}
		stepUp = stepUp || oauth.NeedsStepUp(p.ClientID, name)
	}
	if stepUp {
		if req.Password == "" || len(req.Password) > auth.MaxPasswordLen {
			s.writeError(w, r, invalid("password", "enter your password to grant these high-risk permissions"))
			return
		}
		if ok, wait := s.oauthStepUps.allow(u.ID, s.now()); !ok {
			s.writeError(w, r, rateLimited(w, wait, "too many password attempts; try again in a few minutes"))
			return
		}
		ok, err := auth.VerifyPasswordContext(ctx, u.PasswordHash, req.Password)
		if errors.Is(err, auth.ErrHashCanceled) {
			s.writeError(w, r, err)
			return
		}
		if err != nil || !ok {
			s.writeError(w, r, invalid("password", "wrong password"))
			return
		}
	}
	out, err := svc.Approve(ctx, chi.URLParam(r, "request"), a)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	g := out.Grant
	meta := map[string]any{"grant_id": g.ID, "client_id": g.ClientID, "device_name": g.DeviceName, "scopes": g.Scopes}
	if g.Resource != "" {
		meta["resource"] = g.Resource
	}
	if !g.HighRiskExpiresAt.IsZero() {
		meta["high_risk_expires_at"] = g.HighRiskExpiresAt
	}
	for _, id := range g.OrgIDs {
		s.audit(r, s.d.Store.Org(id), "oauth.grant_created", "user:"+u.ID, meta)
	}
	writeJSON(w, http.StatusOK, map[string]any{"grant": s.oauthGrantView(ctx, g), "redirect": out.Redirect})
}

func (s *server) oauthDeny(w http.ResponseWriter, r *http.Request) {
	svc := s.oauthSvc(w, r)
	if svc == nil {
		return
	}
	redirect, err := svc.Deny(r.Context(), chi.URLParam(r, "request"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"redirect": redirect})
}

type oauthGrant struct {
	ID                string           `json:"id"`
	ClientID          string           `json:"client_id"`
	ClientName        string           `json:"client_name"`
	ClientKind        oauth.ClientKind `json:"client_kind"`
	ClientVerified    bool             `json:"client_verified"`
	DeviceName        string           `json:"device_name"`
	Scopes            []string         `json:"scopes"`
	OrgIDs            []string         `json:"org_ids"`
	HighRiskExpiresAt *time.Time       `json:"high_risk_expires_at"`
	Resource          string           `json:"resource"`
	CreatedAt         time.Time        `json:"created_at"`
	LastUsedAt        *time.Time       `json:"last_used_at"`
}

func (s *server) oauthGrantView(ctx context.Context, g *store.OAuthGrant) oauthGrant {
	c := s.oauthClient(ctx, g.ClientID)
	return oauthGrant{ID: g.ID, ClientID: g.ClientID, ClientName: c.Name, ClientKind: c.Kind, ClientVerified: c.Verified, DeviceName: g.DeviceName,
		Scopes: slices.Clone(g.Scopes), OrgIDs: slices.Clone(g.OrgIDs), HighRiskExpiresAt: optTime(g.HighRiskExpiresAt),
		Resource: g.Resource, CreatedAt: g.CreatedAt, LastUsedAt: optTime(g.LastUsedAt)}
}

// oauthClient names a grant's client for people.
func (s *server) oauthClient(ctx context.Context, clientID string) oauth.ClientInfo {
	if s.d.OAuth == nil {
		return oauth.ClientInfo{ID: clientID, Name: clientID}
	}
	return s.d.OAuth.ClientInfo(ctx, clientID)
}

// meGrant is /me's view of the grant behind a bearer request.
type meGrant struct {
	ID                string     `json:"id"`
	ClientID          string     `json:"client_id"`
	ClientName        string     `json:"client_name"`
	Scopes            []string   `json:"scopes"`
	OrgIDs            []string   `json:"org_ids"`
	HighRiskExpiresAt *time.Time `json:"high_risk_expires_at"`
	Resource          string     `json:"resource"`
}

// bearerGrant describes the request's grant, or nil for a cookie session. Scopes are the
// effective ones: expired high-risk scopes are already gone.
func (s *server) bearerGrant(r *http.Request) (*meGrant, error) {
	b := auth.BearerFrom(r.Context())
	if b == nil {
		return nil, nil
	}
	g, err := s.d.Store.System().OAuthGrant(r.Context(), b.GrantID)
	if err != nil {
		return nil, err
	}
	return &meGrant{ID: b.GrantID, ClientID: b.ClientID, ClientName: s.oauthClient(r.Context(), b.ClientID).Name, Scopes: slices.Clone(b.Scopes),
		OrgIDs: slices.Clone(b.OrgIDs), HighRiskExpiresAt: optTime(g.HighRiskExpiresAt), Resource: b.Resource}, nil
}

func (s *server) listOAuthGrants(w http.ResponseWriter, r *http.Request) {
	gs, err := s.d.Store.System().OAuthGrants(r.Context(), s.user(r).ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := make([]oauthGrant, len(gs))
	for i := range gs {
		out[i] = s.oauthGrantView(r.Context(), &gs[i])
	}
	writeJSON(w, http.StatusOK, items(out))
}

func (s *server) revokeOAuthGrant(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := s.user(r)
	id := chi.URLParam(r, "grant")
	sys := s.d.Store.System()
	g, err := sys.OAuthGrant(ctx, id)
	if err != nil || g.UserID != u.ID {
		s.writeError(w, r, notFound("grant"))
		return
	}
	if err := sys.RevokeOAuthGrant(ctx, u.ID, id, s.now()); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.termReg.recheck("", u.ID) // the grant's CLI terminals end now
	for _, org := range g.OrgIDs {
		s.audit(r, s.d.Store.Org(org), "oauth.grant_revoked", "user:"+u.ID, map[string]any{"grant_id": g.ID, "device_name": g.DeviceName})
	}
	noContent(w)
}
