package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/mailer"
	"github.com/evumi/berth/internal/panel/mailtmpl"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/go-chi/chi/v5"
)

type accountPolicy struct {
	AllowRegistration bool `json:"allow_registration"`
}

func readAccountPolicy(ctx context.Context, st store.Store) (accountPolicy, error) {
	var p accountPolicy
	b, err := st.System().SystemSetting(ctx, "account_policy")
	if errors.Is(err, core.ErrNotFound) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	err = json.Unmarshal(b, &p)
	return p, err
}
func (s *server) registrationStatus(w http.ResponseWriter, r *http.Request) {
	if s.demoEnabled() {
		writeJSON(w, 200, accountPolicy{AllowRegistration: false})
		return
	}
	p, err := readAccountPolicy(r.Context(), s.d.Store)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, 200, p)
}
func (s *server) accountSettings(w http.ResponseWriter, r *http.Request) { s.registrationStatus(w, r) }
func (s *server) patchAccountSettings(w http.ResponseWriter, r *http.Request) {
	var p accountPolicy
	if err := decode(w, r, &p, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	b, _ := json.Marshal(p)
	if err := s.d.Store.System().PutSystemSetting(r.Context(), "account_policy", b); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditPlatform(r, "platform.registration.update", map[string]any{"allow_registration": p.AllowRegistration})
	writeJSON(w, 200, p)
}

// Public account actions share the login limiter, including the client/network budgets.
func (s *server) allowAccountAction(w http.ResponseWriter, r *http.Request, key string) bool {
	ok, wait := s.limiter.AllowLogin(r, "account:"+key, false)
	if !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		s.writeError(w, r, &Error{Status: 429, Code: codeRateLimited, Message: "too many attempts; try again later"})
	}
	return ok
}
func (s *server) allowAccountAdmin(w http.ResponseWriter, r *http.Request) bool {
	ok, wait := s.reveals.allow("accounts:"+s.user(r).ID, s.now())
	if !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		s.writeError(w, r, &Error{Status: 429, Code: codeRateLimited, Message: "too many account actions; try again later"})
	}
	return ok
}
func (s *server) register(w http.ResponseWriter, r *http.Request) {
	if s.demoEnabled() {
		s.writeError(w, r, forbidden("registration is disabled in demo mode"))
		return
	}
	if !s.allowAccountAction(w, r, "register") {
		return
	}
	var req setupReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	p, err := readAccountPolicy(r.Context(), s.d.Store)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !p.AllowRegistration {
		s.writeError(w, r, forbidden("registration is disabled"))
		return
	}
	email, err := validEmail("email", req.Email)
	if err == nil {
		err = validPassword(req.Password)
	}
	name, e := validName("name", req.Name, 100)
	err = firstErr(err, e)
	orgName, e := validName("org_name", req.OrgName, 100)
	err = firstErr(err, e)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.Secrets == nil {
		s.writeError(w, r, unavailable("secrets"))
		return
	}
	hash, err := auth.HashPasswordContext(r.Context(), req.Password)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	u := &core.User{ID: ids.New(ids.User), Email: email, Name: name, PasswordHash: hash, CreatedAt: s.now()}
	var org *core.Org
	err = s.d.Store.Tx(r.Context(), func(st store.Store) error {
		p, err := readAccountPolicy(r.Context(), st)
		if err != nil {
			return err
		}
		if !p.AllowRegistration {
			return forbidden("registration is disabled")
		}
		n, err := st.System().CountUsers(r.Context())
		if err != nil {
			return err
		}
		if n == 0 {
			return conflict("complete setup first")
		}
		if err := st.System().CreateUser(r.Context(), u); err != nil {
			return err
		}
		org, err = s.createOrgFor(r.Context(), st, orgName, u.ID, req.OrgSlug)
		return err
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err = s.startSession(w, r, u); err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, 201, map[string]any{"user": u, "org": org})
}
func (s *server) mailSettings(w http.ResponseWriter, r *http.Request) {
	v, err := s.d.Mail.Get(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, 200, v)
}
func (s *server) putMailSettings(w http.ResponseWriter, r *http.Request) {
	var in mailer.Input
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	v, err := s.d.Mail.Save(r.Context(), in)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditPlatform(r, "platform.mail.update", map[string]any{
		"enabled":               v.Enabled,
		"provider":              v.Provider,
		"key_changed":           in.APIKey != nil,
		"smtp_password_changed": in.SMTP != nil && in.SMTP.Password != nil,
	})
	writeJSON(w, 200, v)
}
func (s *server) testMail(w http.ResponseWriter, r *http.Request) {
	if !s.allowAccountAdmin(w, r) {
		return
	}
	cfg, err := s.d.Mail.Get(r.Context())
	if err != nil {
		s.writeError(w, r, unavailable("email delivery; check mail credentials and sender settings"))
		return
	}
	failMsg := "email delivery; check Resend credentials and sender domain"
	if cfg.Provider == mailer.ProviderSMTP {
		failMsg = "email delivery; check SMTP host, TLS settings, credentials and sender address"
	}
	// Test delivery only goes to the authenticated administrator.
	if err := s.d.Mail.SendMessage(r.Context(), s.user(r).Email, "Berth · 测试邮件 / Test email", s.accountMail(testMail(s.panelHost(), cfg.From, cfg.ReplyTo))); err != nil {
		s.writeError(w, r, unavailable(failMsg))
		return
	}
	s.auditPlatform(r, "platform.mail.test", map[string]any{"provider": cfg.Provider})
	noContent(w)
}
func (s *server) listPlatformUsers(w http.ResponseWriter, r *http.Request) {
	limit, err := queryInt(r, "limit", 50, 1, 100)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	offset, err := queryInt(r, "offset", 0, 0, 1000000)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	search := strings.TrimSpace(r.URL.Query().Get("search"))
	if len(search) > 254 {
		s.writeError(w, r, invalid("search", "search is too long"))
		return
	}
	users, err := s.d.Store.System().ListUsers(r.Context(), search, limit+1, offset)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	more := len(users) > limit
	if more {
		users = users[:limit]
	}
	items, err := s.viewPlatformUsers(r.Context(), users)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"items": items, "has_more": more})
}

// Links use the configured public origin, never an untrusted request Host. A relative link
// remains usable for copying on a panel without a public URL, but cannot be emailed.
func (s *server) accountLink(path string, values url.Values) string {
	return s.panelOrigin() + path + "#" + values.Encode()
}

// deliverAccountLink emails link when send is set. build runs only then, so a request that
// does not email never loads what the message needs.
func (s *server) deliverAccountLink(r *http.Request, email string, build func() (string, mailtmpl.Message), link string, send bool) string {
	if !send {
		return "not_requested"
	}
	if !strings.HasPrefix(link, "https://") && !strings.HasPrefix(link, "http://") {
		return "failed"
	}
	subject, m := build()
	if err := s.d.Mail.SendMessage(r.Context(), email, subject, s.accountMail(m)); err != nil {
		return "failed"
	}
	return "sent"
}
func (s *server) createPasswordReset(w http.ResponseWriter, r *http.Request) {
	if !s.allowAccountAdmin(w, r) {
		return
	}
	var in struct {
		SendEmail bool `json:"send_email"`
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	u, err := s.d.Store.System().UserByID(r.Context(), chi.URLParam(r, "user"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.isDemoUser(u.ID) {
		s.writeError(w, r, forbidden("the shared demo account does not use password login"))
		return
	}
	token, hash := auth.NewToken()
	expires := s.now().Add(time.Hour)
	if err := s.d.Store.System().PutPasswordReset(r.Context(), u.ID, hash, expires); err != nil {
		s.writeError(w, r, err)
		return
	}
	link := s.accountLink("/reset-password", url.Values{"token": {token}})
	delivery := s.deliverAccountLink(r, u.Email, func() (string, mailtmpl.Message) {
		return "Berth · 重置密码 / Reset your password", passwordResetMail(u.Email, link)
	}, link, in.SendEmail)
	s.auditPlatform(r, "user.password_reset.create", map[string]any{"user_id": u.ID, "delivery": delivery})
	writeJSON(w, 201, map[string]any{"url": link, "expires_at": expires, "delivery": delivery})
}
func (s *server) resetPassword(w http.ResponseWriter, r *http.Request) {
	if !s.allowAccountAction(w, r, "reset") {
		return
	}
	var in struct {
		Token    string `json:"token"`
		Password string `json:"password"`
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if len(in.Token) != 43 {
		s.writeError(w, r, notFound("password reset"))
		return
	}
	if err := validPassword(in.Password); err != nil {
		s.writeError(w, r, err)
		return
	}
	hash, err := auth.HashPasswordContext(r.Context(), in.Password)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	userID, err := s.d.Store.System().ResetPassword(r.Context(), auth.HashToken(in.Token), hash, s.now())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.termReg.recheck("", userID)
	// Attribute this public token-authorized action to the account, without recording the token.
	u, err := s.d.Store.System().UserByID(r.Context(), userID)
	if err == nil {
		s.auditPlatform(r.WithContext(auth.WithUser(r.Context(), u)), "user.password_reset.complete", map[string]any{"user_id": userID})
	}
	auth.ClearSessionCookies(w, s.secure(r))
	noContent(w)
}
