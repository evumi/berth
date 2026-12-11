package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/mailtmpl"
	"github.com/evumi/berth/internal/panel/sso"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/go-chi/chi/v5"
)

// Account security (docs/API.md "Account security"): the signed-in user's sign-in email,
// password, passkeys and SSO bindings. Every change of a credential needs a recent
// authentication (auth.StepUpWindow), and the last way to sign in can never be removed.

const (
	// stepUpLimit bounds password re-authentications per user and window, like the CLI
	// consent's password step-up.
	stepUpLimit  = 10
	stepUpWindow = 5 * time.Minute
)

func (s *server) securityRoutes(r chi.Router) {
	r.Get("/account/security", s.accountSecurity)
	r.Post("/account/reauth", s.reauthPassword)
	r.Post("/account/reauth/passkey/begin", s.reauthPasskeyBegin)
	r.Post("/account/reauth/passkey/finish", s.reauthPasskeyFinish)
	s.twoFactorRoutes(r)
	r.Patch("/account/profile", s.changeName)
	r.Put("/account/email", s.changeEmail)
	r.Post("/account/password", s.changePassword)
	r.Post("/account/passkeys/begin", s.passkeyRegisterBegin)
	r.Post("/account/passkeys/finish", s.passkeyRegisterFinish)
	r.Patch("/account/passkeys/{passkey}", s.renamePasskey)
	r.Delete("/account/passkeys/{passkey}", s.deletePasskey)
	r.Post("/account/sso/{provider}/link", s.ssoLinkStart)
	r.Delete("/account/sso/{provider}", s.ssoUnlink)
}

// recentAuth fails with auth.ErrReauthRequired unless the session signed in or re-authenticated
// within auth.StepUpWindow. Only browser sessions reach these routes (bearerScopes lists none).
func (s *server) recentAuth(r *http.Request) error {
	h := auth.SessionHashFrom(r.Context())
	if h == nil {
		return auth.ErrReauthRequired
	}
	at, err := s.d.Store.System().SessionAuthAt(r.Context(), h)
	if err != nil {
		return err
	}
	if !auth.RecentlyAuthenticated(at, s.now()) {
		return auth.ErrReauthRequired
	}
	return nil
}

func (s *server) reauthUntil(ctx context.Context) *time.Time {
	h := auth.SessionHashFrom(ctx)
	if h == nil {
		return nil
	}
	at, err := s.d.Store.System().SessionAuthAt(ctx, h)
	if err != nil || !auth.RecentlyAuthenticated(at, s.now()) {
		return nil
	}
	t := at.Add(auth.StepUpWindow).UTC()
	return &t
}

// signInMethods counts the ways the user can sign in now: a password, each passkey and each
// identity of a provider that is enabled. Run it inside the transaction that removes one.
func (s *server) signInMethods(ctx context.Context, st store.Store, u *core.User) (int, error) {
	cur, err := st.System().UserByID(ctx, u.ID)
	if err != nil {
		return 0, err
	}
	n := 0
	if cur.PasswordHash != "" {
		n++
	}
	keys, err := st.System().Passkeys(ctx, u.ID)
	if err != nil {
		return 0, err
	}
	n += len(keys)
	ids, err := st.System().SSOIdentities(ctx, u.ID)
	if err != nil {
		return 0, err
	}
	for _, i := range ids {
		if s.d.SSO != nil && s.d.SSO.IsEnabled(ctx, i.Provider) {
			n++
		}
	}
	return n, nil
}

var errLastMethod = conflict("this is your only way to sign in; add another one first")

type passkeyView struct {
	ID             string     `json:"id"`
	Name           string     `json:"name"`
	RPID           string     `json:"rp_id"`
	Transports     []string   `json:"transports"`
	BackupEligible bool       `json:"backup_eligible"`
	BackupState    bool       `json:"backup_state"`
	CreatedAt      time.Time  `json:"created_at"`
	LastUsedAt     *time.Time `json:"last_used_at"`
}

func viewPasskey(p store.Passkey) passkeyView {
	v := passkeyView{ID: p.ID, Name: p.Name, RPID: p.RPID, Transports: p.Transports, BackupEligible: p.BackupEligible,
		BackupState: p.BackupState, CreatedAt: p.CreatedAt}
	if v.Transports == nil {
		v.Transports = []string{}
	}
	if !p.LastUsedAt.IsZero() {
		t := p.LastUsedAt
		v.LastUsedAt = &t
	}
	return v
}

type ssoMethodView struct {
	ID      string           `json:"id"`
	Name    string           `json:"name"`
	Enabled bool             `json:"enabled"`
	Linked  *ssoIdentityView `json:"linked"`
}

type ssoIdentityView struct {
	Email      string     `json:"email"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
}

func (s *server) accountSecurity(w http.ResponseWriter, r *http.Request) {
	ctx, u := r.Context(), s.user(r)
	w.Header().Set("Cache-Control", "no-store")
	cur, err := s.d.Store.System().UserByID(ctx, u.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	keys, err := s.d.Store.System().Passkeys(ctx, u.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	idents, err := s.d.Store.System().SSOIdentities(ctx, u.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	items := make([]passkeyView, 0, len(keys))
	for _, k := range keys {
		items = append(items, viewPasskey(k))
	}
	var methods []ssoMethodView
	if s.d.SSO != nil {
		enabled, err := s.d.SSO.Enabled(ctx)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		for _, p := range enabled {
			methods = append(methods, ssoMethodView{ID: p.ID, Name: p.Name, Enabled: true})
		}
	}
	for _, i := range idents {
		v := &ssoIdentityView{Email: i.Email, CreatedAt: i.CreatedAt}
		if !i.LastUsedAt.IsZero() {
			t := i.LastUsedAt
			v.LastUsedAt = &t
		}
		found := false
		for j := range methods {
			if methods[j].ID == i.Provider {
				methods[j].Linked, found = v, true
			}
		}
		if !found {
			// Bound before the provider was disabled: still listed so it can be unbound.
			name := "Google"
			if i.Provider == sso.OIDC {
				name = "OpenID Connect"
			}
			methods = append(methods, ssoMethodView{ID: i.Provider, Name: name, Linked: v})
		}
	}
	if methods == nil {
		methods = []ssoMethodView{}
	}
	tf, err := s.twoFactorStatus(ctx, u.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	rp, ok := s.passkeyRP(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"two_factor":             tf,
		"email":                  cur.Email,
		"name":                   cur.Name,
		"password_set":           cur.PasswordHash != "",
		"reauth_until":           s.reauthUntil(ctx),
		"step_up_window_seconds": int(auth.StepUpWindow / time.Second),
		"passkeys":               map[string]any{"available": ok, "rp_id": rp.ID, "items": items},
		"sso":                    methods,
	})
}

func (s *server) allowStepUp(w http.ResponseWriter, r *http.Request) bool {
	if ok, wait := s.stepUps.allow(s.user(r).ID, s.now()); !ok {
		s.writeError(w, r, rateLimited(w, wait, "too many password attempts; try again in a few minutes"))
		return false
	}
	return true
}

func (s *server) markAuthenticated(r *http.Request) error {
	h := auth.SessionHashFrom(r.Context())
	if h == nil {
		return auth.ErrReauthRequired
	}
	return s.d.Store.System().MarkSessionAuthenticated(r.Context(), h, s.now())
}

func (s *server) reauthPassword(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Password string `json:"password"`
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if !s.allowStepUp(w, r) {
		return
	}
	cur, err := s.d.Store.System().UserByID(r.Context(), s.user(r).ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if cur.PasswordHash == "" || len(in.Password) > auth.MaxPasswordLen {
		s.writeError(w, r, invalid("password", "wrong password"))
		return
	}
	ok, err := auth.VerifyPasswordContext(r.Context(), cur.PasswordHash, in.Password)
	if errors.Is(err, auth.ErrHashCanceled) {
		s.writeError(w, r, err)
		return
	}
	if err != nil || !ok {
		s.writeError(w, r, invalid("password", "wrong password"))
		return
	}
	if err := s.markAuthenticated(r); err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"reauth_until": s.reauthUntil(r.Context())})
}

// changeName changes the display name (users.name), validated like registration. It is not a
// credential, so no step-up; the audit records only that it changed.
func (s *server) changeName(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	name, err := validName("name", in.Name, 100)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	ctx, u := r.Context(), s.user(r)
	cur, err := s.d.Store.System().UserByID(ctx, u.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if cur.Name != name {
		if err := s.d.Store.System().UpdateUserName(ctx, u.ID, name); err != nil {
			s.writeError(w, r, err)
			return
		}
		cur.Name = name
		s.auditTarget(r, "user.name.change", "user:"+u.ID, map[string]any{"user_id": u.ID})
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": cur})
}

// changeEmail changes the sign-in email ("username"): same rules as registration, unique.
// Sessions, memberships and audit entries reference the user id, so nothing else changes.
func (s *server) changeEmail(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Email string `json:"email"`
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	email, err := validEmail("email", in.Email)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.recentAuth(r); err != nil {
		s.writeError(w, r, err)
		return
	}
	ctx, u := r.Context(), s.user(r)
	var old string
	err = s.d.Store.Tx(ctx, func(st store.Store) error {
		cur, err := st.System().UserByID(ctx, u.ID)
		if err != nil {
			return err
		}
		old = cur.Email
		if strings.EqualFold(cur.Email, email) {
			return nil
		}
		if other, err := st.System().UserByEmail(ctx, email); err == nil && other.ID != u.ID {
			return conflict("this email is already used by another account")
		} else if err != nil && !errors.Is(err, core.ErrNotFound) {
			return err
		}
		// The new address is not verified yet, so it must not be one somebody was invited
		// as: taking it would lock the invitee out of their invitation.
		if pending, err := st.System().HasPendingInvitation(ctx, email, s.now()); err != nil {
			return err
		} else if pending {
			// Same answer as a taken address: another org's pending invitation must not be
			// discoverable through this endpoint.
			return conflict("this email is already used by another account")
		}
		if err := st.System().UpdateUserEmail(ctx, u.ID, email); err != nil {
			if errors.Is(err, core.ErrConflict) {
				return conflict("this email is already used by another account")
			}
			return err
		}
		return nil
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !strings.EqualFold(old, email) {
		s.auditTarget(r, "user.email.change", "user:"+u.ID, map[string]any{"user_id": u.ID})
		// The known-device cookie is bound to the email; renew it for the new one.
		now := s.now()
		dexp := now.Add(auth.DeviceTTL)
		auth.SetDeviceCookieAt(w, auth.NewDeviceToken(s.d.DeviceKey, u.ID, email, dexp), now, dexp, s.secure(r))
		s.notifyAccount(old, "Berth · 登录邮箱已修改 / Your sign-in email was changed", emailChangedMail(email, s.now().Format(mailTimeFormat)))
	}
	cur, err := s.d.Store.System().UserByID(ctx, u.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": cur})
}

func (s *server) changePassword(w http.ResponseWriter, r *http.Request) {
	var in struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
		SignOutOthers   *bool  `json:"sign_out_others"`
		// With two-factor on, a code (or recovery code) as well.
		secondFactor
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := validPassword(in.NewPassword); err != nil {
		if e, ok := errors.AsType[*Error](err); ok {
			e.Field = "new_password"
		}
		s.writeError(w, r, err)
		return
	}
	if !s.allowStepUp(w, r) {
		return
	}
	ctx, u := r.Context(), s.user(r)
	cur, err := s.d.Store.System().UserByID(ctx, u.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if cur.PasswordHash == "" {
		// No password yet (signs in with a passkey or SSO only): a recent sign-in stands in
		// for the current password.
		if err := s.recentAuth(r); err != nil {
			s.writeError(w, r, err)
			return
		}
	} else {
		if len(in.CurrentPassword) > auth.MaxPasswordLen {
			s.writeError(w, r, invalid("current_password", "wrong password"))
			return
		}
		ok, perr := auth.VerifyPasswordContext(ctx, cur.PasswordHash, in.CurrentPassword)
		if errors.Is(perr, auth.ErrHashCanceled) {
			s.writeError(w, r, perr)
			return
		}
		if perr != nil || !ok {
			s.writeError(w, r, invalid("current_password", "wrong password"))
			return
		}
	}
	// After the password, so a wrong password never spends a code.
	if !s.requireTwoFactorCode(w, r, in.secondFactor) {
		return
	}
	hash, err := auth.HashPasswordContext(ctx, in.NewPassword)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	others := in.SignOutOthers == nil || *in.SignOutOthers
	keep := auth.SessionHashFrom(ctx)
	if err := s.d.Store.System().ChangePassword(ctx, u.ID, cur.PasswordHash, hash, keep, others, s.now()); err != nil {
		s.writeError(w, r, err)
		return
	}
	// Proving the current password is a fresh authentication of this session.
	if keep != nil {
		_ = s.d.Store.System().MarkSessionAuthenticated(ctx, keep, s.now())
	}
	if others {
		s.termReg.recheck("", u.ID)
	}
	// Passkeys and linked accounts survive a password change (the user is present). Say how
	// many remain, so someone recovering from a compromise checks them too.
	keys, err := s.d.Store.System().Passkeys(ctx, u.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	links, err := s.d.Store.System().SSOIdentities(ctx, u.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditTarget(r, "user.password.change", "user:"+u.ID, map[string]any{"user_id": u.ID, "signed_out_others": others})
	var providers []string
	for _, l := range links {
		if name := providerName(l.Provider); !slices.Contains(providers, name) {
			providers = append(providers, name)
		}
	}
	s.notifyAccount(cur.Email, "Berth · 密码已修改 / Your password was changed",
		passwordChangedMail(s.now().Format(mailTimeFormat), others, len(keys), providers, s.securityURL(ctx, u.ID)))
	writeJSON(w, http.StatusOK, map[string]any{"signed_out_others": others, "passkeys_remaining": len(keys), "linked_accounts_remaining": len(links)})
}


// securityURL is the absolute link to the account security tab, or "" without a public
// origin or an organization to open it under (the page lives below /o/{org}).
func (s *server) securityURL(ctx context.Context, userID string) string {
	origin := s.panelOrigin()
	if !strings.HasPrefix(origin, "https://") && !strings.HasPrefix(origin, "http://") {
		return ""
	}
	orgs, _, err := s.d.Store.System().OrgsForUser(ctx, userID)
	if err != nil || len(orgs) == 0 {
		return ""
	}
	return origin + "/o/" + url.PathEscape(orgs[0].ID) + "/account?tab=security"
}

// notifyAccount sends a security notice when mail is configured. It never blocks or fails
// the change: delivery runs in the background with its own deadline.
func (s *server) notifyAccount(to, subject string, m mailtmpl.Message) {
	if s.d.Mail == nil || to == "" {
		return
	}
	m = s.accountMail(m)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if !s.d.Mail.Configured(ctx) {
			return
		}
		if err := s.d.Mail.SendMessage(ctx, to, subject, m); err != nil {
			s.log.WarnContext(ctx, "account notice not sent", "err", err)
		}
	}()
}

func validPasskeyName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "Passkey"
	}
	if utf8.RuneCountInString(name) > 64 || strings.ContainsFunc(name, isControl) {
		return "", invalid("name", "name is up to 64 characters, without control characters")
	}
	return name, nil
}

func (s *server) renamePasskey(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	name, err := validPasskeyName(in.Name)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	u, id := s.user(r), chi.URLParam(r, "passkey")
	if err := s.d.Store.System().RenamePasskey(r.Context(), u.ID, id, name); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditTarget(r, "user.passkey.rename", "user:"+u.ID, map[string]any{"user_id": u.ID, "passkey_id": id})
	noContent(w)
}

func (s *server) deletePasskey(w http.ResponseWriter, r *http.Request) {
	if err := s.recentAuth(r); err != nil {
		s.writeError(w, r, err)
		return
	}
	ctx, u, id := r.Context(), s.user(r), chi.URLParam(r, "passkey")
	err := s.d.Store.Tx(ctx, func(st store.Store) error {
		keys, err := st.System().Passkeys(ctx, u.ID)
		if err != nil {
			return err
		}
		found := false
		for _, k := range keys {
			found = found || k.ID == id
		}
		if !found {
			return notFound("passkey")
		}
		n, err := s.signInMethods(ctx, st, u)
		if err != nil {
			return err
		}
		if n <= 1 {
			return errLastMethod
		}
		return st.System().DeletePasskey(ctx, u.ID, id)
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditTarget(r, "user.passkey.delete", "user:"+u.ID, map[string]any{"user_id": u.ID, "passkey_id": id})
	noContent(w)
}

func (s *server) ssoUnlink(w http.ResponseWriter, r *http.Request) {
	provider := chi.URLParam(r, "provider")
	if !sso.ValidProvider(provider) {
		s.writeError(w, r, notFound("provider"))
		return
	}
	if err := s.recentAuth(r); err != nil {
		s.writeError(w, r, err)
		return
	}
	ctx, u := r.Context(), s.user(r)
	err := s.d.Store.Tx(ctx, func(st store.Store) error {
		ids, err := st.System().SSOIdentities(ctx, u.ID)
		if err != nil {
			return err
		}
		var linked *store.SSOIdentity
		for i := range ids {
			if ids[i].Provider == provider {
				linked = &ids[i]
			}
		}
		if linked == nil {
			return notFound("linked account")
		}
		n, err := s.signInMethods(ctx, st, u)
		if err != nil {
			return err
		}
		// An identity of a disabled provider is not counted, so it can always go.
		if s.d.SSO != nil && s.d.SSO.IsEnabled(ctx, provider) && n <= 1 {
			return errLastMethod
		}
		return st.System().DeleteSSOIdentity(ctx, u.ID, provider)
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditTarget(r, "user.sso.unlink", "user:"+u.ID, map[string]any{"user_id": u.ID, "provider": provider})
	noContent(w)
}

// putFlow stores a new single-use flow and returns its public id.
func (s *server) putFlow(ctx context.Context, f *store.AuthFlow, ttl time.Duration, data any) (string, error) {
	b, err := json.Marshal(data)
	if err != nil {
		return "", err
	}
	tok, hash := auth.NewToken()
	f.IDHash, f.Data, f.ExpiresAt = hash, b, s.now().Add(ttl)
	return tok, s.d.Store.System().PutAuthFlow(ctx, f)
}

// takeFlow consumes a flow by its public id; an unknown, used or expired one is not found.
func (s *server) takeFlow(ctx context.Context, kind, id string, data any) (*store.AuthFlow, error) {
	if id == "" || len(id) > 128 {
		return nil, notFound("sign-in request")
	}
	f, err := s.d.Store.System().ConsumeAuthFlow(ctx, kind, auth.HashToken(id), s.now())
	if errors.Is(err, core.ErrNotFound) {
		return nil, notFound("sign-in request")
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(f.Data, data); err != nil {
		return nil, err
	}
	return f, nil
}
