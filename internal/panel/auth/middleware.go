package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// ErrCSRF is returned by RequireCSRF; it wraps core.ErrForbidden.
var ErrCSRF = fmt.Errorf("missing or invalid CSRF token: %w", core.ErrForbidden)

// ErrTwoCredentials is a request with both a session cookie and a bearer token. Picking one
// would let a page the user visits ride their session while presenting someone else's token
// (or the reverse), so it is refused.
var ErrTwoCredentials = errors.New("send either a session cookie or an Authorization header, not both")

type ctxKey int

const (
	userKey ctxKey = iota
	sessionKey
	memberKey
)

// UserFrom returns the authenticated user or nil.
func UserFrom(ctx context.Context) *core.User {
	u, _ := ctx.Value(userKey).(*core.User)
	return u
}

// SessionHashFrom returns the current session's token hash or nil.
func SessionHashFrom(ctx context.Context) []byte {
	h, _ := ctx.Value(sessionKey).([]byte)
	return h
}

// MembershipFrom returns the caller's membership in the org of the current route, or nil.
func MembershipFrom(ctx context.Context) *core.Membership {
	m, _ := ctx.Value(memberKey).(*core.Membership)
	return m
}

// WithUser and WithMembership are for tests and for code that authenticates by other means.
func WithUser(ctx context.Context, u *core.User) context.Context {
	return context.WithValue(ctx, userKey, u)
}
func WithMembership(ctx context.Context, m *core.Membership) context.Context {
	return context.WithValue(ctx, memberKey, m)
}

// Require checks that the caller's membership in the current org has at least level.
// No membership is ErrNotFound (the org is invisible), too low a role is ErrForbidden.
func Require(ctx context.Context, level core.Role) error {
	m := MembershipFrom(ctx)
	if m == nil {
		return fmt.Errorf("org: %w", core.ErrNotFound)
	}
	if !m.Role.Can(level) {
		return fmt.Errorf("requires %s role: %w", level, core.ErrForbidden)
	}
	return nil
}

// Middleware builds the HTTP middleware. OnError writes an error response (the API's mapper).
type Middleware struct {
	Store store.Store
	// Bearer resolves OAuth access tokens and CI machine tokens. Nil: Authorization headers are rejected.
	Bearer BearerAuthenticator
	// ClientAddr resolves the caller's IP address for token CIDR restrictions (nil: default ClientIP).
	ClientAddr func(*http.Request) (netip.Addr, bool)
	// Secure reports whether r reached a TLS panel host and must require __Host- cookies.
	Secure  func(*http.Request) bool
	Now     func() time.Time
	OnError func(w http.ResponseWriter, r *http.Request, err error)
}

func (m *Middleware) secure(r *http.Request) bool {
	return m.Secure != nil && m.Secure(r)
}

func (m *Middleware) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Middleware) fail(w http.ResponseWriter, r *http.Request, err error) {
	if m.OnError != nil {
		m.OnError(w, r, err)
		return
	}
	http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
}

// LoadUser attaches the session's user to the context when the cookie is valid. It never
// rejects a missing or stale cookie; use RequireUser for that. A bearer token, unlike a
// cookie, is sent on purpose, so a bad one is an error rather than an anonymous request.
func (m *Middleware) LoadUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := SessionTokenFor(r, m.secure(r))
		if bt, ok := bearerToken(r); ok {
			if tok != "" {
				m.fail(w, r, ErrTwoCredentials)
				return
			}
			var b *Bearer
			var err error
			if pre := preauthenticatedBearer(r.Context()); pre != nil {
				b = pre
			} else {
				if m.Bearer == nil {
					m.fail(w, r, fmt.Errorf("bearer tokens are not accepted here: %w", core.ErrUnauthorized))
					return
				}
				b, err = m.Bearer.AuthenticateBearer(r.Context(), bt)
				if err != nil {
					m.fail(w, r, err)
					return
				}
			}
			// An MCP grant must not become a general API token (RFC 8707 audience).
			if b.Resource == store.OAuthResourceMCP && !IsInternalDispatch(r.Context()) {
				m.fail(w, r, ErrWrongAudience)
				return
			}
			// Machine and single-sandbox tokens must never ride internal MCP dispatch.
			if (b.IsMachine() || b.IsSandboxToken()) && IsInternalDispatch(r.Context()) {
				m.fail(w, r, ErrWrongAudience)
				return
			}
			if len(b.AllowCIDRs) > 0 {
				var addr netip.Addr
				var ok bool
				if m.ClientAddr != nil {
					addr, ok = m.ClientAddr(r)
				} else if a, err := netip.ParseAddr(ClientIP(r)); err == nil {
					addr, ok = a.Unmap().WithZone(""), true
				}
				if !b.AllowsIP(addr, ok) {
					m.fail(w, r, fmt.Errorf("client IP is not allowed for this token: %w", core.ErrForbidden))
					return
				}
			}
			if b.OnAuthenticated != nil {
				b.OnAuthenticated(r.Context())
			}
			next.ServeHTTP(w, r.WithContext(WithBearer(r.Context(), b)))
			return
		}
		if tok == "" || len(tok) > 128 {
			next.ServeHTTP(w, r)
			return
		}
		h := HashToken(tok)
		u, err := m.Store.System().SessionUser(r.Context(), h, m.now())
		if err != nil {
			if !errors.Is(err, core.ErrNotFound) {
				m.fail(w, r, err)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		ctx := context.WithValue(WithUser(r.Context(), u), sessionKey, h)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// RequireUser rejects unauthenticated requests with ErrUnauthorized.
func (m *Middleware) RequireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if UserFrom(r.Context()) == nil {
			m.fail(w, r, fmt.Errorf("login required: %w", core.ErrUnauthorized))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequireCSRF rejects unsafe requests that fail the double-submit check with ErrForbidden.
func (m *Middleware) RequireCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// CSRF rides ambient cookies; a bearer token is never sent by the browser on its own.
		if BearerFrom(r.Context()) == nil && !CheckCSRFFor(r, m.secure(r)) {
			m.fail(w, r, ErrCSRF)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequireMember loads the caller's membership in the org named by orgID(r). Non-members get
// ErrNotFound so org ids cannot be probed. Must run after RequireUser.
func (m *Middleware) RequireMember(orgID func(*http.Request) string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u := UserFrom(r.Context())
			id := orgID(r)
			if u == nil || id == "" {
				m.fail(w, r, fmt.Errorf("org: %w", core.ErrNotFound))
				return
			}
			if b := BearerFrom(r.Context()); b != nil {
				if !b.HasOrg(id) {
					m.fail(w, r, fmt.Errorf("org: %w", core.ErrNotFound))
					return
				}
				if b.IsSandboxToken() {
					// Single-sandbox tokens carry an eng placeholder membership scoped strictly by
					// requireScope to ONLY their single bound sandbox_id and granted capabilities.
					next.ServeHTTP(w, r.WithContext(WithMembership(r.Context(), &core.Membership{
						OrgID:  id,
						UserID: u.ID,
						Role:   core.RoleEng,
					})))
					return
				}
				if b.IsMachine() {
					role := core.NormalizeRole(b.MachineRole)
					if role != core.RoleViewer && role != core.RoleQA && role != core.RoleEng {
						m.fail(w, r, fmt.Errorf("org: %w", core.ErrForbidden))
						return
					}
					next.ServeHTTP(w, r.WithContext(WithMembership(r.Context(), &core.Membership{
						OrgID:  id,
						UserID: u.ID,
						Role:   role,
					})))
					return
				}
			}
			mem, err := m.Store.System().Membership(r.Context(), id, u.ID)
			if err != nil {
				m.fail(w, r, err)
				return
			}
			next.ServeHTTP(w, r.WithContext(WithMembership(r.Context(), mem)))
		})
	}
}

// RequireRole rejects callers whose membership is below level.
func (m *Middleware) RequireRole(level core.Role) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := Require(r.Context(), level); err != nil {
				m.fail(w, r, err)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
