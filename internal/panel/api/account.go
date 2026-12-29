package api

import (
	"context"
	"errors"
	"net/http"
	"net/mail"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/evumi/berth/internal/core"
	ff "github.com/evumi/berth/internal/flags"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

func validEmail(field, email string) (string, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	a, err := mail.ParseAddress(email)
	if err != nil || a.Address != email || len(email) > 254 {
		return "", invalid(field, "a valid email address is required")
	}
	return email, nil
}

func validPassword(pw string) error {
	if utf8.RuneCountInString(pw) < 8 {
		return invalid("password", "password must be at least 8 characters")
	}
	if len(pw) > auth.MaxPasswordLen {
		return invalid("password", "password is too long")
	}
	return nil
}

func validName(field, name string, max int) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > max || strings.ContainsFunc(name, isControl) {
		return "", invalid(field, field+" is required, up to "+itoa(max)+" characters, without control characters")
	}
	return name, nil
}

func (s *server) getSetup(w http.ResponseWriter, r *http.Request) {
	n, err := s.d.Store.System().CountUsers(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"needs_setup": n == 0})
}

type setupReq struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	Name     string `json:"name"`
	OrgName  string `json:"org_name"`
	OrgSlug  string `json:"org_slug"`
}

func (s *server) postSetup(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.d.Secrets == nil {
		s.writeError(w, r, unavailable("secrets"))
		return
	}
	var req setupReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	email, err := validEmail("email", req.Email)
	if err == nil {
		err = validPassword(req.Password)
	}
	var name, orgName string
	if err == nil {
		name, err = validName("name", req.Name, 100)
	}
	if err == nil {
		orgName, err = validName("org_name", req.OrgName, 100)
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	// Cheap check first so the slow hash does not run for every probe after setup.
	if n, err := s.d.Store.System().CountUsers(ctx); err != nil || n > 0 {
		s.writeError(w, r, firstErr(err, conflict("setup has already been completed")))
		return
	}
	hash, err := auth.HashPasswordContext(ctx, req.Password)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	u := &core.User{ID: ids.New(ids.User), Email: email, Name: name, PasswordHash: hash, CreatedAt: s.now()}
	var org *core.Org
	err = s.d.Store.Tx(ctx, func(st store.Store) error {
		// Re-check inside the transaction: two concurrent setups must not both succeed.
		n, err := st.System().CountUsers(ctx)
		if err != nil {
			return err
		}
		if n > 0 {
			return conflict("setup has already been completed")
		}
		if err := st.System().CreateUser(ctx, u); err != nil {
			return err
		}
		org, err = s.createOrgFor(ctx, st, orgName, u.ID, req.OrgSlug)
		return err
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.startSession(w, r, u); err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"user": u, "org": org})
}

func firstErr(errs ...error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}

// Organization namespaces are chosen once; display-name changes never rename them.
func (s *server) createOrgFor(ctx context.Context, st store.Store, name, ownerID, requested string) (*core.Org, error) {
	manual := strings.ToLower(strings.TrimSpace(requested))
	if manual != "" && !ids.OrgSlug(manual) {
		return nil, invalid("slug", "slug must be 5–8 lowercase letters or digits and cannot be a reserved name")
	}
	for range 5 {
		slug := manual
		if slug == "" {
			slug = ids.Random(6)
			if !ids.OrgSlug(slug) {
				continue
			}
		}
		o := &core.Org{ID: ids.New(ids.Org), Slug: slug, Name: name, CreatedAt: s.now()}
		key, err := s.d.Secrets.NewOrgKey(o.ID)
		if err != nil {
			return nil, err
		}
		err = st.System().CreateOrg(ctx, o, ownerID, key)
		if errors.Is(err, core.ErrConflict) {
			if manual != "" {
				return nil, conflict("organization slug is already in use")
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		return o, nil
	}
	return nil, conflict("could not allocate an org slug; try again")
}

func (s *server) startSession(w http.ResponseWriter, r *http.Request, u *core.User) error {
	return s.startSessionWithTTL(w, r, u, auth.SessionTTL, true)
}

func (s *server) startSessionWithTTL(w http.ResponseWriter, r *http.Request, u *core.User, ttl time.Duration, setDevice bool) error {
	tok, hash := auth.NewToken()
	csrf, _ := auth.NewToken()
	now := s.now()
	exp := now.Add(ttl)
	if err := s.d.Store.Tx(r.Context(), func(st store.Store) error {
		current, err := st.System().UserByID(r.Context(), u.ID)
		if err != nil {
			return err
		}
		// A reset may have revoked sessions while login was computing the password hash.
		if current.PasswordHash != u.PasswordHash {
			return errBadLogin
		}
		if err := st.System().CreateSession(r.Context(), hash, u.ID, exp); err != nil {
			return err
		}
		// A sign-in is a fresh authentication (step-up, security.go).
		return st.System().MarkSessionAuthenticated(r.Context(), hash, now)
	}); err != nil {
		return err
	}
	auth.SetSessionCookiesAt(w, tok, csrf, now, exp, s.secure(r))
	if setDevice {
		// Mark this browser as one that logged in to the account (login limiting, auth/device.go).
		dexp := now.Add(auth.DeviceTTL)
		auth.SetDeviceCookieAt(w, auth.NewDeviceToken(s.d.DeviceKey, u.ID, u.Email, dexp), now, dexp, s.secure(r))
	}
	return nil
}

type loginReq struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

var errBadLogin = &Error{Status: http.StatusUnauthorized, Code: codeUnauthorized, Message: "invalid email or password"}

func (s *server) login(w http.ResponseWriter, r *http.Request) {
	var req loginReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	// No real account has a longer email; refusing it here keeps huge keys out of the limiter.
	if len(req.Email) > auth.MaxEmailLen {
		s.writeError(w, r, errBadLogin)
		return
	}
	_, known := auth.VerifyDeviceToken(s.d.DeviceKey, auth.DeviceTokenFor(r, s.secure(r)), req.Email, s.now())
	if ok, wait := s.limiter.AllowLogin(r, req.Email, known); !ok {
		secs := max(int(wait.Round(time.Second)/time.Second), 1)
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many login attempts; try again later"})
		return
	}
	if len(req.Password) > auth.MaxPasswordLen {
		s.writeError(w, r, errBadLogin)
		return
	}
	u, err := s.d.Store.System().UserByEmail(r.Context(), strings.TrimSpace(req.Email))
	if errors.Is(err, core.ErrNotFound) {
		if derr := auth.DummyVerifyContext(r.Context(), req.Password); errors.Is(derr, auth.ErrHashCanceled) {
			s.writeError(w, r, derr)
			return
		}
		s.writeError(w, r, errBadLogin)
		return
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	ok, err := auth.VerifyPasswordContext(r.Context(), u.PasswordHash, req.Password)
	if errors.Is(err, auth.ErrHashCanceled) {
		s.writeError(w, r, err)
		return
	}
	if err != nil || !ok {
		s.writeError(w, r, errBadLogin)
		return
	}
	// With two-factor on the password is only the first step: no cookies yet (twofactor.go).
	// Legacy rehash is intentionally skipped here so a password-only caller cannot mutate DB
	// state or invalidate an in-flight 2FA challenge fingerprint before the second factor passes.
	if handled, err := s.challengeIfTwoFactor(w, r, u, "password"); err != nil {
		s.writeError(w, r, err)
		return
	} else if handled {
		return
	}
	if err := s.startSession(w, r, u); err != nil {
		// If a concurrent sibling login for the same legacy account transparently migrated its
		// password hash while this request was verifying the old hash, confirm the password still
		// matches the new hash (preserving password-reset rejection) and retry session creation once.
		if errors.Is(err, errBadLogin) && auth.NeedsRehash(u.PasswordHash) {
			if cur, uerr := s.d.Store.System().UserByID(r.Context(), u.ID); uerr == nil && cur.PasswordHash != u.PasswordHash {
				if ok2, verr := auth.VerifyPasswordContext(r.Context(), cur.PasswordHash, req.Password); verr == nil && ok2 {
					u = cur
					err = s.startSession(w, r, u)
				}
			}
		}
		if err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	// Transparently migrate legacy password hashes (e.g. old 64 MiB parameters) to the current
	// DefaultParams using compare-and-swap without revoking existing sessions.
	if auth.NeedsRehash(u.PasswordHash) {
		if newHash, herr := auth.HashPasswordContext(r.Context(), req.Password); herr == nil {
			if cerr := s.d.Store.System().ChangePassword(r.Context(), u.ID, u.PasswordHash, newHash, nil, false, s.now()); cerr == nil {
				u.PasswordHash = newHash
			}
		}
	}
	s.limiter.LoginSucceeded(r, req.Email)
	writeJSON(w, http.StatusOK, map[string]any{"user": u})
}

func (s *server) logout(w http.ResponseWriter, r *http.Request) {
	if h := auth.SessionHashFrom(r.Context()); h != nil {
		if err := s.d.Store.System().DeleteSession(r.Context(), h); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	auth.ClearSessionCookies(w, s.secure(r))
	// Terminals opened with this session end now (they re-check the session).
	s.termReg.recheck("", s.user(r).ID)
	noContent(w)
}

type orgRole struct {
	Org          core.Org             `json:"org"`
	Role         core.Role            `json:"role"`
	AccessScope  core.AccessScope     `json:"access_scope"`
	ProjectRoles map[string]core.Role `json:"project_roles,omitempty"`
	FeatureFlags []string             `json:"feature_flags,omitempty"`
}

func (s *server) me(w http.ResponseWriter, r *http.Request) {
	u := s.user(r)
	orgs, ms, err := s.d.Store.System().OrgsForUser(r.Context(), u.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	b := auth.BearerFrom(r.Context())
	platformAdmin := s.isPlatformAdmin(r.Context(), u.ID)
	allPMs, _ := s.d.Store.System().UserProjectMembershipsAll(r.Context(), u.ID)
	pmsByOrg := make(map[string][]core.ProjectMembership, len(orgs))
	for _, pm := range allPMs {
		pmsByOrg[pm.OrgID] = append(pmsByOrg[pm.OrgID], pm)
	}
	out := make([]orgRole, 0, len(orgs))
	for i := range orgs {
		if b != nil && !b.HasOrg(orgs[i].ID) {
			continue
		}
		var proles map[string]core.Role
		if pms := pmsByOrg[orgs[i].ID]; len(pms) > 0 {
			proles = make(map[string]core.Role, len(pms))
			for _, pm := range pms {
				proles[pm.ProjectID] = pm.Role
			}
		}
		if s.demoEnabled() && !platformAdmin {
			restricted := core.NormalizeRole(ms[i].Role) != core.RoleOwner &&
				core.NormalizeAccessScope(ms[i].AccessScope) == core.ScopeSelectedProjects
			if ps, err := s.d.Store.Org(orgs[i].ID).Projects(r.Context()); err == nil {
				for _, p := range ps {
					if !p.DemoProtected {
						continue
					}
					if !restricted {
						if proles == nil {
							proles = map[string]core.Role{}
						}
						proles[p.ID] = core.RoleViewer
					} else if _, ok := proles[p.ID]; ok {
						proles[p.ID] = core.RoleViewer
					}
				}
			}
		}
		var orgFlags []string
		if s.d.PlatformFlags != nil {
			type effectiveWithAttrs interface {
				EffectiveWithAttrs(ctx context.Context, orgID string, isInternal bool, attrs map[string]string) (map[string]ff.Result, []string, error)
			}
			if fa, ok := s.d.PlatformFlags.(effectiveWithAttrs); ok {
				if _, enabled, ferr := fa.EffectiveWithAttrs(r.Context(), orgs[i].ID, platformAdmin, map[string]string{"org_slug": orgs[i].Slug}); ferr == nil {
					orgFlags = enabled
				}
			} else if _, enabled, ferr := s.d.PlatformFlags.Effective(r.Context(), orgs[i].ID, platformAdmin); ferr == nil {
				orgFlags = enabled
			}
		}
		out = append(out, orgRole{
			Org:          orgs[i],
			Role:         ms[i].Role,
			AccessScope:  core.NormalizeAccessScope(ms[i].AccessScope),
			ProjectRoles: proles,
			FeatureFlags: orgFlags,
		})
	}
	// base_domain and public_ip let the UI preview generated hostnames (GeneratedHostname).
	res := map[string]any{"user": u, "orgs": out, "platform_admin": platformAdmin,
		"base_domain": strings.ToLower(s.d.BaseDomain), "public_ip": s.d.PublicIP,
		"otel_plugin_enabled": s.otelPluginEnabled(r.Context())}
	if s.demoEnabled() {
		res["demo_mode"] = true
		res["demo_user"] = s.isDemoUser(u.ID)
		res["demo_org_id"] = s.d.Demo.DemoOrgID()
		res["demo_ttl_seconds"] = int(s.d.Demo.TTL().Seconds())
	}
	g, err := s.bearerGrant(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if g != nil {
		res["grant"] = g
	}
	writeJSON(w, http.StatusOK, res)
}

type nameReq struct {
	Name string `json:"name"`
}

func (s *server) createOrg(w http.ResponseWriter, r *http.Request) {
	if s.d.Secrets == nil {
		s.writeError(w, r, unavailable("secrets"))
		return
	}
	var req struct {
		Name string `json:"name"`
		Slug string `json:"slug"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	name, err := validName("name", req.Name, 100)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	o, err := s.createOrgFor(r.Context(), s.d.Store, name, s.user(r).ID, req.Slug)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, s.d.Store.Org(o.ID), "org.create", "org:"+o.ID, nil)
	writeJSON(w, http.StatusCreated, o)
}

// firstOrgFinder is implemented by the sqlite SystemStore; see "Contract changes requested".
type firstOrgFinder interface {
	FirstOrgID(ctx context.Context) (string, error)
}

// cachedFirstOrgID returns the immutable first org ID after /setup completes.
func (s *server) cachedFirstOrgID(ctx context.Context) (string, bool) {
	if p := s.firstOrgID.Load(); p != nil && *p != "" {
		return *p, true
	}
	f, ok := s.d.Store.System().(firstOrgFinder)
	if !ok {
		return "", false
	}
	id, err := f.FirstOrgID(ctx)
	if err != nil || id == "" {
		return "", false
	}
	s.firstOrgID.Store(&id)
	return id, true
}

// isPlatformAdmin: owners of the first org (created by /setup) are platform admins.
func (s *server) isPlatformAdmin(ctx context.Context, userID string) bool {
	if b := auth.BearerFrom(ctx); b != nil && b.IsMachine() {
		return false
	}
	id, ok := s.cachedFirstOrgID(ctx)
	if !ok {
		return false
	}
	m, err := s.d.Store.System().Membership(ctx, id, userID)
	return err == nil && m.Role == core.RoleOwner
}

func (s *server) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.isPlatformAdmin(r.Context(), s.user(r).ID) {
			s.writeError(w, r, forbidden("platform admin only"))
			return
		}
		next.ServeHTTP(w, r)
	})
}
