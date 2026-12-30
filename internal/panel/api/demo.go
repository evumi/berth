package api

import (
	"context"
	"fmt"
	"net/http"
	posixpath "path"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/demo"
)

// DemoManager is what the API needs from internal/panel/demo (*demo.Manager satisfies it).
type DemoManager interface {
	Enabled() bool
	TTL() time.Duration
	DemoUserID() string
	DemoOrgID() string
	IsDemoUser(userID string) bool
	IsDemoOrg(orgID string) bool
	Ensure(ctx context.Context) (*core.User, string, error)
	Status(ctx context.Context) (*demo.Status, error)
	UpdateTTL(ctx context.Context, ttl time.Duration) error
	CleanNow(ctx context.Context) (demo.SweepReport, error)
}

func (s *server) demoEnabled() bool { return s.d.Demo != nil && s.d.Demo.Enabled() }

func (s *server) isDemoUser(userID string) bool {
	return s.demoEnabled() && s.d.Demo.IsDemoUser(userID)
}

func (s *server) demoRestricted(r *http.Request) bool {
	if !s.demoEnabled() {
		return false
	}
	u := s.user(r)
	if u == nil {
		return false
	}
	return !s.isPlatformAdmin(r.Context(), u.ID)
}

// demoLogin is POST /api/v1/auth/demo-login: one-click sign-in into the shared public demo
// account. It skips argon2id password hashing completely, rate-limits strictly by client IP,
// and issues a short-lived DemoSessionTTL session.
func (s *server) demoLogin(w http.ResponseWriter, r *http.Request) {
	if !s.demoEnabled() {
		s.writeError(w, r, notFound("demo mode"))
		return
	}
	if err := requireJSON(r); err != nil {
		s.writeError(w, r, err)
		return
	}
	client := s.limiter.Client(r)
	if !s.demoLoginIPs.Allow(client) {
		w.Header().Set("Retry-After", "60")
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many demo sign-in requests; try again shortly"})
		return
	}
	u, orgID, err := s.d.Demo.Ensure(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.startSessionWithTTL(w, r, u, auth.DemoSessionTTL, false); err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"user":             u,
		"demo_org_id":      orgID,
		"demo_ttl_seconds": int(s.d.Demo.TTL().Seconds()),
	})
}

// blockDemoAccount prevents visitors signed into the shared public demo account from taking
// over the account (password, email, 2FA, passkeys, SSO), escaping into a new org where they
// would be owner, minting OAuth tokens, or polluting org-wide shared configuration.
func (s *server) blockDemoAccount(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.demoEnabled() {
			next.ServeHTTP(w, r)
			return
		}
		u := s.user(r)
		if u == nil || !s.isDemoUser(u.ID) {
			next.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		cleanPath := posixpath.Clean("/" + strings.TrimPrefix(r.URL.Path, apiPrefix))
		switch {
		case cleanPath == "/account" || strings.HasPrefix(cleanPath, "/account/"):
			s.writeError(w, r, forbidden("account settings cannot be modified on the shared demo account"))
			return
		case cleanPath == "/orgs":
			s.writeError(w, r, forbidden("creating new organizations is disabled in demo mode"))
			return
		case cleanPath == "/oauth" || strings.HasPrefix(cleanPath, "/oauth/"):
			s.writeError(w, r, forbidden("OAuth grants are disabled on the shared demo account"))
			return
		case strings.Contains(cleanPath, "/org-variables"):
			s.writeError(w, r, forbidden("organization variables cannot be modified on the shared demo account"))
			return
		case strings.Contains(cleanPath, "/status-pages"):
			s.writeError(w, r, forbidden("status pages cannot be modified on the shared demo account"))
			return
		case strings.Contains(cleanPath, "/sandboxes/templates"):
			s.writeError(w, r, forbidden("custom sandbox templates cannot be modified on the shared demo account"))
			return
		case strings.Contains(cleanPath, "/sandboxes/") && strings.Contains(cleanPath, "/snapshots"):
			s.writeError(w, r, forbidden("sandbox snapshots are disabled on the shared demo account"))
			return
		case strings.Contains(cleanPath, "/uptime"):
			s.writeError(w, r, forbidden("uptime monitors are disabled on the shared demo account"))
			return
		case strings.Contains(cleanPath, "/alerts/incidents/"):
			s.writeError(w, r, forbidden("alerts cannot be acknowledged on the shared demo account"))
			return
		case strings.Contains(cleanPath, "/alert-silences"):
			s.writeError(w, r, forbidden("alert silences cannot be modified on the shared demo account"))
			return
		case strings.Contains(cleanPath, "/runner-jobs"):
			s.writeError(w, r, forbidden("runner jobs cannot be modified on the shared demo account"))
			return
		case strings.Contains(cleanPath, "/telemetry/"):
			s.writeError(w, r, forbidden("telemetry archive export, compaction, and DuckDB queries are disabled on the shared demo account"))
			return
		case strings.HasSuffix(cleanPath, "/github/connect"):
			s.writeError(w, r, forbidden("GitHub App connections are disabled on the shared demo account"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requireProjectDelete enforces normal owner-only deletion, except in demo mode where the
// demo workspace eng account may delete non-protected temporary projects it created.
func (s *server) requireProjectDelete(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := membership(r)
		if m != nil && core.CanManageOrg(m.Role) {
			next.ServeHTTP(w, r)
			return
		}
		if s.demoEnabled() && m != nil && s.d.Demo.IsDemoOrg(m.OrgID) {
			p, err := s.org(r).Project(r.Context(), chi.URLParam(r, "project"))
			if err != nil {
				s.writeError(w, r, err)
				return
			}
			if p.DemoProtected {
				s.writeError(w, r, forbidden("protected showcase projects can only be deleted by a platform admin"))
				return
			}
			if !core.CanEditArchitecture(s.effectiveRole(r, p.ID)) {
				s.writeError(w, r, forbidden("requires engineer, project admin, or owner role"))
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		s.writeError(w, r, forbidden("requires owner role"))
	})
}

// checkDemoService enforces per-service CPU, memory, replica, and autoscale limits for
// non-platform-admins in demo mode. Pulling arbitrary public Docker images is allowed.
func (s *server) checkDemoService(r *http.Request, svc *core.Service) error {
	if !s.demoRestricted(r) {
		return nil
	}
	if svc.Kind != core.ServiceKindStatic {
		if svc.Resources.MemoryMB > demo.MaxServiceMemoryMB {
			return invalid("resources.memory_mb", fmt.Sprintf("demo mode limits each service to at most %d MB of memory", demo.MaxServiceMemoryMB))
		}
		// The quota counts reservations; a smaller one would let a visitor use several times it.
		if svc.Resources.MemoryRequest() < svc.Resources.MemoryMB {
			return invalid("resources.memory_request_mb", "demo mode reserves each service's whole memory limit; set memory_request_mb to 0")
		}
		if svc.Resources.CPUMilli > demo.MaxServiceCPUMilli {
			return invalid("resources.cpu_milli", fmt.Sprintf("demo mode limits each service to at most %d mCPU", demo.MaxServiceCPUMilli))
		}
		if svc.Replicas > demo.MaxServiceReplicas {
			return invalid("replicas", fmt.Sprintf("demo mode limits each service to %d replica", demo.MaxServiceReplicas))
		}
	}
	if svc.Autoscale != nil {
		return invalid("autoscale", "autoscaling is disabled in demo mode")
	}
	return nil
}

// clampDemoServiceForImport smoothly caps template/compose service specs in demo mode so
// built-in templates and compose files work out of the box within single-VM guardrails.
func (s *server) clampDemoServiceForImport(r *http.Request, svc *core.Service) {
	if !s.demoRestricted(r) {
		return
	}
	if svc.Resources.MemoryMB > demo.MaxServiceMemoryMB {
		svc.Resources.MemoryMB = demo.MaxServiceMemoryMB
	}
	svc.Resources.MemoryRequestMB = 0 // as checkDemoService: the whole limit
	if svc.Resources.CPUMilli > demo.MaxServiceCPUMilli {
		svc.Resources.CPUMilli = demo.MaxServiceCPUMilli
	}
	if svc.Replicas > demo.MaxServiceReplicas {
		svc.Replicas = demo.MaxServiceReplicas
	}
	svc.Autoscale = nil
}

// ---- platform admin demo endpoints (/api/v1/platform/demo) ----

func (s *server) getPlatformDemo(w http.ResponseWriter, r *http.Request) {
	if s.d.Demo == nil {
		writeJSON(w, http.StatusOK, demo.Status{Enabled: false, TTLSeconds: int(demo.DefaultTTL.Seconds())})
		return
	}
	st, err := s.d.Demo.Status(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *server) putPlatformDemo(w http.ResponseWriter, r *http.Request) {
	if !s.demoEnabled() {
		s.writeError(w, r, demo.ErrDisabled)
		return
	}
	var in struct {
		TTLSeconds int `json:"ttl_seconds"`
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.d.Demo.UpdateTTL(r.Context(), time.Duration(in.TTLSeconds)*time.Second); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditPlatform(r, "platform.demo.update", map[string]any{"ttl_seconds": in.TTLSeconds})
	st, err := s.d.Demo.Status(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *server) initPlatformDemo(w http.ResponseWriter, r *http.Request) {
	if !s.demoEnabled() {
		s.writeError(w, r, demo.ErrDisabled)
		return
	}
	if _, _, err := s.d.Demo.Ensure(r.Context()); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditPlatform(r, "platform.demo.init", nil)
	st, err := s.d.Demo.Status(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *server) cleanupPlatformDemo(w http.ResponseWriter, r *http.Request) {
	if !s.demoEnabled() {
		s.writeError(w, r, demo.ErrDisabled)
		return
	}
	rep, err := s.d.Demo.CleanNow(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditPlatform(r, "platform.demo.cleanup", map[string]any{
		"projects_deleted":  rep.ProjectsDeleted,
		"services_deleted":  rep.ServicesDeleted,
		"sandboxes_deleted": rep.SandboxesDeleted,
	})
	writeJSON(w, http.StatusOK, rep)
}
