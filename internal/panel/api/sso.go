package api

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/sso"
	"github.com/evumi/berth/internal/panel/store"
)

// SSO sign-in (docs/API.md "Account security"). Authorization code flow with PKCE, state and
// nonce; state lives server side (auth_flows) and is bound to the browser that started the
// flow by an HttpOnly cookie. Signing in only resolves an identity a signed-in user bound
// before: an unbound identity is refused, and emails are never used to find or create users.

const (
	flowSSO          = "sso"
	ssoFlowTTL       = 10 * time.Minute
	ssoBindingCookie     = "berth_sso"
	hostSSOBindingCookie = "__Host-berth_sso"
	ssoModeLogin     = "login"
	ssoModeLink      = "link"
)

type ssoFlow struct {
	Mode     string `json:"mode"`
	Provider string `json:"provider"`
	Verifier string `json:"verifier"`
	Nonce    string `json:"nonce"`
	Redirect string `json:"redirect"`
	Next     string `json:"next"`
}

// ssoBase is the panel origin SSO callbacks use: the configured panel URL, so the redirect
// URI registered at the provider is stable. Without one, the request's own origin.
func (s *server) ssoBase(r *http.Request) string {
	if s.d.PanelURL != nil {
		if u := strings.TrimSuffix(s.d.PanelURL.URL(), "/"); u != "" {
			return u
		}
	}
	if s.d.PanelOrigin != "" {
		return strings.TrimSuffix(s.d.PanelOrigin, "/")
	}
	scheme := "http"
	if s.secure(r) {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func ssoCallbackURL(base, provider string) string {
	return base + apiPrefix + "/auth/sso/" + provider + "/callback"
}

// onSSOHost reports whether r reached the panel at the host of its SSO base, where the
// browser's cookies and the provider's redirect meet.
func (s *server) onSSOHost(r *http.Request) bool {
	u, err := url.Parse(s.ssoBase(r))
	return err == nil && strings.EqualFold(u.Host, r.Host)
}

// safeNext keeps a post-sign-in destination on this panel: a path, never another origin.
func safeNext(next string) string {
	if next == "" || len(next) > 2048 || !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") ||
		strings.ContainsAny(next, "\\\r\n\t") {
		return "/"
	}
	if u, err := url.Parse(next); err != nil || u.Host != "" || u.Scheme != "" {
		return "/"
	}
	return next
}

func (s *server) setSSOBinding(w http.ResponseWriter, r *http.Request, token string) {
	secure := s.secure(r)
	name, path := ssoBindingCookie, apiPrefix+"/auth/sso/"
	if secure {
		name, path = hostSSOBindingCookie, "/"
	}
	http.SetCookie(w, &http.Cookie{Name: name, Value: token, Path: path, MaxAge: int(ssoFlowTTL / time.Second),
		HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode})
}

func (s *server) clearSSOBinding(w http.ResponseWriter, r *http.Request) {
	secure := s.secure(r)
	http.SetCookie(w, &http.Cookie{Name: ssoBindingCookie, Value: "", Path: apiPrefix + "/auth/sso/", MaxAge: -1, Expires: time.Unix(0, 0),
		HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode})
	if secure {
		http.SetCookie(w, &http.Cookie{Name: hostSSOBindingCookie, Value: "", Path: "/", MaxAge: -1, Expires: time.Unix(0, 0),
			HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	}
}

// beginSSO creates the flow and the browser binding and returns the provider's URL.
func (s *server) beginSSO(w http.ResponseWriter, r *http.Request, provider string, f *store.AuthFlow, data ssoFlow) (string, error) {
	state, stateHash := auth.NewToken()
	nonce, _ := auth.NewToken()
	binding, bindingHash := auth.NewToken()
	redirect := ssoCallbackURL(s.ssoBase(r), provider)
	start, err := s.d.SSO.Begin(r.Context(), provider, redirect, state, nonce)
	if err != nil {
		return "", err
	}
	data.Provider, data.Verifier, data.Nonce, data.Redirect = provider, start.Verifier, nonce, redirect
	b, err := json.Marshal(data)
	if err != nil {
		return "", err
	}
	// The state is the flow id: the provider returns it, the server keeps only its hash.
	f.Kind, f.IDHash, f.BindingHash, f.Data, f.ExpiresAt = flowSSO, stateHash, bindingHash, b, s.now().Add(ssoFlowTTL)
	if err := s.d.Store.System().PutAuthFlow(r.Context(), f); err != nil {
		return "", err
	}
	s.setSSOBinding(w, r, binding)
	return start.URL, nil
}

// signInMethodsPublic is GET /auth/methods: what the sign-in page may offer.
func (s *server) signInMethodsPublic(w http.ResponseWriter, r *http.Request) {
	providers := []sso.Public{}
	if s.d.SSO != nil {
		p, err := s.d.SSO.Enabled(r.Context())
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		providers = p
	}
	_, passkeys := s.passkeyRP(r)
	emailCode := s.d.Mail != nil && s.d.Mail.Configured(r.Context())
	resp := map[string]any{
		"passkeys":   passkeys,
		"sso":        providers,
		"email_code": emailCode,
		"demo_mode":  s.demoEnabled(),
	}
	if s.demoEnabled() {
		resp["demo_ttl_seconds"] = int(s.d.Demo.TTL().Seconds())
	}
	writeJSON(w, http.StatusOK, resp)
}

// ssoLoginStart is a top-level navigation from the sign-in page (GET, no CSRF header): it
// redirects to the provider, or back to the sign-in page with sso_error.
func (s *server) ssoLoginStart(w http.ResponseWriter, r *http.Request) {
	provider := chi.URLParam(r, "provider")
	next := safeNext(r.URL.Query().Get("next"))
	fail := func(code string) {
		http.Redirect(w, r, withQuery("/login", "sso_error", code), http.StatusFound)
	}
	if s.d.SSO == nil || !sso.ValidProvider(provider) {
		fail("unavailable")
		return
	}
	if !s.onSSOHost(r) {
		// Start where the callback will land, so the binding cookie is there.
		http.Redirect(w, r, s.ssoBase(r)+r.URL.RequestURI(), http.StatusFound)
		return
	}
	if ok, _ := s.flowStarts.allow(s.limiter.Client(r), s.now()); !ok {
		fail("rate_limited")
		return
	}
	to, err := s.beginSSO(w, r, provider, &store.AuthFlow{}, ssoFlow{Mode: ssoModeLogin, Next: next})
	if err != nil {
		if !errors.Is(err, sso.ErrNotConfigured) {
			s.log.WarnContext(r.Context(), "sso start failed", "provider", provider, "err", err)
		}
		fail("unavailable")
		return
	}
	http.Redirect(w, r, to, http.StatusFound)
}

// ssoLinkStart (signed in, recent authentication) returns the provider URL that binds the
// identity to the current user.
func (s *server) ssoLinkStart(w http.ResponseWriter, r *http.Request) {
	provider := chi.URLParam(r, "provider")
	var in struct {
		ReturnTo string `json:"return_to"`
		// With two-factor on, a code (or recovery code): signing in through SSO skips the
		// second factor, so linking an identity is as sensitive as turning it off.
		secondFactor
	}
	if err := decodeOptional(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.SSO == nil || !sso.ValidProvider(provider) || !s.d.SSO.IsEnabled(r.Context(), provider) {
		s.writeError(w, r, sso.ErrNotConfigured)
		return
	}
	if err := s.recentAuth(r); err != nil {
		s.writeError(w, r, err)
		return
	}
	if !s.onSSOHost(r) {
		s.writeError(w, r, conflict("open the panel at "+s.ssoBase(r)+" to link an account"))
		return
	}
	ctx, u := r.Context(), s.user(r)
	if ids, err := s.d.Store.System().SSOIdentities(ctx, u.ID); err != nil {
		s.writeError(w, r, err)
		return
	} else {
		for _, i := range ids {
			if i.Provider == provider {
				s.writeError(w, r, conflict("an account of this provider is already linked; unlink it first"))
				return
			}
		}
	}
	if !s.requireTwoFactorCode(w, r, in.secondFactor) {
		return
	}
	to, err := s.beginSSO(w, r, provider, &store.AuthFlow{UserID: u.ID, SessionHash: auth.SessionHashFrom(ctx)},
		ssoFlow{Mode: ssoModeLink, Next: safeNext(in.ReturnTo)})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"url": to})
}

// ssoCallback is where the provider sends the browser back.
func (s *server) ssoCallback(w http.ResponseWriter, r *http.Request) {
	ctx, provider, q := r.Context(), chi.URLParam(r, "provider"), r.URL.Query()
	w.Header().Set("Cache-Control", "no-store")
	toLogin := func(code string) {
		http.Redirect(w, r, withQuery("/login", "sso_error", code), http.StatusFound)
	}
	// Callbacks are bounded per client like flow starts (a short window, its own budget), not
	// by the login backoff: links, unlinks and cancelled attempts are not failed logins, and
	// one key for every client would lock out a whole NAT. A sign-in is charged to the
	// account's login budget once the identity is known.
	if ok, _ := s.flowStarts.allow("sso-callback:"+s.limiter.Client(r), s.now()); !ok {
		toLogin("rate_limited")
		return
	}
	state := q.Get("state")
	if s.d.SSO == nil || state == "" || len(state) > 128 {
		toLogin("expired")
		return
	}
	var data ssoFlow
	f, err := s.takeFlow(ctx, flowSSO, state, &data)
	s.clearSSOBinding(w, r)
	if err != nil {
		toLogin("expired")
		return
	}
	back := func(code string) {
		if data.Mode == ssoModeLink {
			http.Redirect(w, r, withQuery(safeNext(data.Next), "sso_error", code), http.StatusFound)
			return
		}
		toLogin(code)
	}
	binding := auth.UniqueCookie(r, hostSSOBindingCookie, ssoBindingCookie, s.secure(r))
	if binding == "" || subtle.ConstantTimeCompare(auth.HashToken(binding), f.BindingHash) != 1 || data.Provider != provider {
		back("mismatch")
		return
	}
	if q.Get("error") != "" {
		back("cancelled")
		return
	}
	code := q.Get("code")
	if code == "" || len(code) > 4096 {
		back("failed")
		return
	}
	claims, err := s.d.SSO.Finish(ctx, provider, data.Redirect, code, data.Verifier, data.Nonce)
	if err != nil {
		s.log.InfoContext(ctx, "sso callback rejected", "provider", provider, "err", err)
		back("failed")
		return
	}
	if data.Mode == ssoModeLink {
		s.ssoFinishLink(w, r, f, data, claims)
		return
	}
	ident, err := s.d.Store.System().SSOIdentityBySubject(ctx, provider, claims.Issuer, claims.Subject)
	if errors.Is(err, core.ErrNotFound) {
		// Never fall back to the email: the user must sign in and bind this identity first.
		toLogin("unbound")
		return
	}
	if err != nil {
		s.log.ErrorContext(ctx, "sso identity lookup", "err", err)
		toLogin("failed")
		return
	}
	u, err := s.d.Store.System().UserByID(ctx, ident.UserID)
	if err != nil {
		toLogin("failed")
		return
	}
	_, known := auth.VerifyDeviceToken(s.d.DeviceKey, auth.DeviceTokenFor(r, s.secure(r)), u.Email, s.now())
	if !s.limitedRedirectKnown(w, r, u.Email, known) {
		return
	}
	if err := s.startSession(w, r, u); err != nil {
		toLogin("failed")
		return
	}
	s.limiter.LoginSucceeded(r, u.Email)
	_ = s.d.Store.System().TouchSSOIdentity(ctx, ident.ID, s.now())
	s.auditTarget(r.WithContext(auth.WithUser(ctx, u)), "user.login", "user:"+u.ID, map[string]any{"user_id": u.ID, "method": "sso", "provider": provider})
	http.Redirect(w, r, safeNext(data.Next), http.StatusFound)
}

func (s *server) ssoFinishLink(w http.ResponseWriter, r *http.Request, f *store.AuthFlow, data ssoFlow, claims *sso.Claims) {
	ctx, back := r.Context(), safeNext(data.Next)
	u := s.user(r)
	// The flow belongs to the session that started it; another browser or account gets nothing.
	if u == nil || s.isDemoUser(u.ID) || u.ID != f.UserID || subtle.ConstantTimeCompare(auth.SessionHashFrom(ctx), f.SessionHash) != 1 {
		http.Redirect(w, r, withQuery(back, "sso_error", "mismatch"), http.StatusFound)
		return
	}
	ident := &store.SSOIdentity{ID: ids.New("sid"), UserID: u.ID, Provider: data.Provider, Issuer: claims.Issuer,
		Subject: claims.Subject, Email: claims.Email, CreatedAt: s.now()}
	if err := s.d.Store.System().CreateSSOIdentity(ctx, ident); err != nil {
		code := "failed"
		if errors.Is(err, core.ErrConflict) {
			code = "taken"
		}
		http.Redirect(w, r, withQuery(back, "sso_error", code), http.StatusFound)
		return
	}
	s.auditTarget(r, "user.sso.link", "user:"+u.ID, map[string]any{"user_id": u.ID, "provider": data.Provider})
	http.Redirect(w, r, withQuery(back, "sso", "linked"), http.StatusFound)
}

func (s *server) limitedRedirectKnown(w http.ResponseWriter, r *http.Request, key string, known bool) bool {
	if ok, _ := s.limiter.AllowLogin(r, key, known); !ok {
		http.Redirect(w, r, withQuery("/login", "sso_error", "rate_limited"), http.StatusFound)
		return false
	}
	return true
}

// ---- platform configuration (platform admins) ----

func (s *server) ssoSettings(w http.ResponseWriter, r *http.Request) {
	if s.d.SSO == nil {
		s.writeError(w, r, unavailable("SSO"))
		return
	}
	list, err := s.d.SSO.List(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	base := s.ssoBase(r)
	callbacks := map[string]string{}
	for _, id := range sso.Providers {
		callbacks[id] = ssoCallbackURL(base, id)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"providers": list, "callback_urls": callbacks})
}

func (s *server) putSSOSettings(w http.ResponseWriter, r *http.Request) {
	if s.d.SSO == nil {
		s.writeError(w, r, unavailable("SSO"))
		return
	}
	if !s.allowAccountAdmin(w, r) {
		return
	}
	provider := chi.URLParam(r, "provider")
	var in sso.Input
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	v, err := s.d.SSO.Save(r.Context(), provider, in)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditPlatform(r, "platform.sso.update", map[string]any{"provider": provider, "enabled": v.Enabled, "key_changed": in.ClientSecret != nil})
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, v)
}
